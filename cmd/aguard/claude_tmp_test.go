package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/config"
	"github.com/aiseeq/aguard/internal/policy"
	"github.com/aiseeq/aguard/internal/prune"
	"github.com/aiseeq/akit/v2/proc"
	"github.com/aiseeq/akit/v2/session"
)

// TestClaudeTmpPassDryRunLive runs the daemon's claude-tmp pass with its own hooks (live sessions,
// tickets, transcripts, /proc) in log mode: read-only counts of what glint-probes and claude-1000/s would lose.
func TestClaudeTmpPassDryRunLive(t *testing.T) {
	if os.Getenv("AGUARD_CLAUDE_TMP_DRY_RUN") != "1" {
		t.Skip("set AGUARD_CLAUDE_TMP_DRY_RUN=1 for a read-only pass over the live claude-tmp")
	}
	if want := os.Getenv("AGUARD_CLAUDE_TMP_DRY_RUN_MACHINE"); want != "" {
		id, err := os.ReadFile("/etc/machine-id")
		if got := strings.TrimSpace(string(id)); err != nil || got != want {
			t.Fatalf("live dry run must read the disk of machine %s, runs on %q (%v)", want, got, err)
		}
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(config.Path(home), home, os.Getuid())
	if err != nil {
		// A live config written for a newer aguard: defaults are enough here, the pass sets its own modes.
		t.Logf("live config not loaded (%v); defaults used", err)
		cfg = config.Default(home)
		cfg.ClaudeTmp.Home, cfg.ClaudeTmp.Projects = home, filepath.Join(home, ".claude", "projects")
		cfg.ClaudeTmp.Root = filepath.Join(home, ".cache", "claude-tmp", fmt.Sprintf("claude-%d", os.Getuid()))
	}
	now := time.Now()
	c := cfg.ClaudeTmp
	c.Mode, c.OutsideMode, c.Window = prune.ModeLog, prune.ModeLog, "00:00-23:59"
	if !prune.InWindow(c.Window, now) {
		t.Skip("23:59 is outside the dry-run window")
	}
	a := &app{uid: os.Getuid(), stateDir: t.TempDir()}
	h := a.claudeTmpHooks(&cfg)
	h.Now, h.Yield = func() time.Time { return now }, nil
	r := prune.Run(t.Context(), c, h)
	if r.Err != nil {
		t.Fatal(r.Err)
	}
	type area struct {
		entries, remove int
		bytes           int64
		reasons         map[string]int
	}
	glint, scratch := area{reasons: map[string]int{}}, area{reasons: map[string]int{}}
	count := func(a *area, item prune.Candidate) {
		a.entries++
		a.reasons[item.Reason]++
		if item.Reason == "удалил бы" {
			a.remove++
			a.bytes += item.Bytes
		}
	}
	for _, item := range r.Outside {
		if strings.HasPrefix(item.ID, "glint-probes/") {
			count(&glint, item)
			if item.Reason != "свежее порога" {
				t.Logf("glint-probes old: %s reason %q bytes %d", item.ID, item.Reason, item.Bytes)
			}
		}
	}
	for _, item := range r.Items {
		if strings.HasPrefix(item.ID, "claude-1000/s/") {
			count(&scratch, item)
			if item.Reason == "удалил бы" {
				t.Logf("s/ would remove: %s changed %s bytes %d", item.ID, now.Add(-item.Age).Format(time.RFC3339), item.Bytes)
			}
		}
	}
	t.Logf("glint-probes: would remove %d of %d entries, %.2f GiB; reasons %v", glint.remove, glint.entries, float64(glint.bytes)/(1<<30), glint.reasons)
	t.Logf("claude-1000/s: would remove %d of %d dirs, %.2f GiB; reasons %v", scratch.remove, scratch.entries, float64(scratch.bytes)/(1<<30), scratch.reasons)
}

func TestClaudeTmpConfigUsesSharedRemoveSettings(t *testing.T) {
	cfg := config.Default(t.TempDir())
	cfg.Remove.BatchFiles = 37
	cfg.Remove.DirtyBytes = 123456
	cfg.Remove.PSIFullAvg10 = 0.75
	cfg.Remove.WaitMax = policy.Duration(17 * time.Second)
	got := claudeTmpConfig(&cfg).Remove
	if got.BatchFiles != 37 || got.DirtyBytes != 123456 || got.PSIFullAvg10 != 0.75 || got.WaitMax != 17*time.Second {
		t.Fatalf("claude-tmp remove config = %+v", got)
	}
}

func TestClaudeTmpLiveIncludesRegistryOnlySession(t *testing.T) {
	registryDir := t.TempDir()
	stat, err := proc.ReadStat("/proc", os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	const id = "00000000-0000-4000-8000-000000000003"
	data, err := json.Marshal(session.Info{Pid: os.Getpid(), ProcStart: stat.Start, SessionID: id})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(registryDir, fmt.Sprintf("%d.json", os.Getpid())), data, 0600); err != nil {
		t.Fatal(err)
	}
	a := &app{uid: os.Getuid(), reg: session.Registry{Dir: registryDir, ProcRoot: "/proc"}}
	live, err := a.claudeTmpLive()
	if err != nil {
		t.Fatal(err)
	}
	if !live[id] {
		t.Fatal("session alive only in the registry was omitted")
	}
}

// Процесс, переживший свою сессию, её папку не держит; живой CLAUDE_PID держит.
func TestRunningSessions(t *testing.T) {
	snap := func(procs ...*proc.Proc) *proc.Snapshot {
		s := &proc.Snapshot{Procs: map[int]*proc.Proc{}}
		for _, p := range procs {
			if p.UID == 0 {
				p.UID = os.Getuid()
			}
			s.Procs[p.Pid] = p
		}
		return s
	}
	child := func(pid, session int, start uint64) *proc.Proc {
		return &proc.Proc{Pid: pid, Session: session, SessionID: "Session-A", Start: start}
	}
	boxed := func(p *proc.Proc, pids ...int) *proc.Proc {
		p.PidNS, p.NSpid = 7, pids
		return p
	}
	for _, c := range []struct {
		name string
		snap *proc.Snapshot
		live bool
	}{
		{"CLAUDE_PID жив", snap(&proc.Proc{Pid: 10, Start: 5}, child(20, 10, 7)), true},
		{"сессии нет, процесс остался", snap(child(20, 10, 7)), false},
		{"pid сессии занял другой процесс", snap(&proc.Proc{Pid: 10, Start: 9}, child(20, 10, 7)), false},
		{"pid занят, есть и процесс моложе занявшего", snap(&proc.Proc{Pid: 10, Start: 9}, child(20, 10, 7), child(21, 10, 11)), false},
		{"сессия продолжена под другим pid", snap(child(20, 10, 7), &proc.Proc{Pid: 11, Start: 8}, child(21, 11, 9)), true},
		{"CLAUDE_PID неизвестен", snap(child(20, 0, 7)), true},
		{"песочница: claude жив", snap(boxed(&proc.Proc{Pid: 900, Start: 5}, 900, 10), boxed(child(20, 10, 7), 20, 40)), true},
		{"песочница: claude умер, его pid на хосте чужой", snap(&proc.Proc{Pid: 10, Start: 1, UID: 65534}, boxed(child(20, 10, 7), 20, 40)), false},
		{"процесс без сессии", snap(&proc.Proc{Pid: 20, Start: 7}), false},
	} {
		if got := runningSessions(c.snap); got["session-a"] != c.live || !c.live && len(got) != 0 {
			t.Errorf("%s: %v", c.name, got)
		}
	}
}

// Сессии нет в реестре: папку держит только процесс, назвавший её.
func TestClaudeTmpLiveSeesUnregisteredSession(t *testing.T) {
	cmd := exec.Command("cat")
	cmd.Env = []string{"CLAUDE_CODE_SESSION_ID=Unregistered-Session", "CLAUDE_PID=" + strconv.Itoa(os.Getpid())}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = stdin.Close(); _ = cmd.Wait() })
	a := &app{uid: os.Getuid(), reg: session.Registry{Dir: t.TempDir(), ProcRoot: "/proc"}}
	if live, err := a.claudeTmpLive(); err != nil || !live["unregistered-session"] {
		t.Fatalf("live=%v err=%v", live, err)
	}
}

func TestClaudeTmpTranscriptAgeDryRun(t *testing.T) {
	if os.Getenv("AGUARD_CLAUDE_TMP_DRY_RUN") != "1" {
		t.Skip("set AGUARD_CLAUDE_TMP_DRY_RUN=1 for read-only live transcript/process counts")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(config.Path(home), home, os.Getuid())
	if err != nil {
		t.Fatal(err)
	}
	projects := cfg.ClaudeTmp.Projects
	if projects == "" {
		projects = filepath.Join(home, ".claude", "projects")
	}
	if _, err := os.Stat(projects); errors.Is(err, fs.ErrNotExist) {
		t.Skipf("live Claude projects are unavailable: %s", projects)
	} else if err != nil {
		t.Fatal(err)
	}
	a := &app{uid: os.Getuid()}
	live, err := a.claudeTmpLive()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	var sessions int
	var buckets [4]struct {
		count int
		bytes int64
	}
	for _, project := range mustReadDir(t, projects) {
		if !project.IsDir() || project.Type()&fs.ModeSymlink != 0 {
			continue
		}
		projectPath := filepath.Join(projects, project.Name())
		for _, transcript := range mustReadDir(t, projectPath) {
			if transcript.IsDir() || transcript.Type()&fs.ModeSymlink != 0 || !strings.HasSuffix(transcript.Name(), ".jsonl") {
				continue
			}
			info, err := transcript.Info()
			if err != nil {
				t.Fatal(err)
			}
			age := now.Sub(info.ModTime())
			if age < 0 || age >= 168*time.Hour {
				continue
			}
			id := strings.TrimSuffix(transcript.Name(), ".jsonl")
			if live[strings.ToLower(id)] || live[id] {
				continue
			}
			sessions++
			sessionPath := filepath.Join(cfg.ClaudeTmp.Root, project.Name(), id)
			bytes, err := readTreeBytes(sessionPath)
			if err != nil && !errors.Is(err, fs.ErrNotExist) {
				t.Fatal(err)
			}
			for i, threshold := range []time.Duration{24, 48, 72, 168} {
				if age < threshold*time.Hour {
					buckets[i].count++
					buckets[i].bytes += bytes
				}
			}
		}
	}
	t.Logf("transcripts <168h without process: %d", sessions)
	for i, threshold := range []int{24, 48, 72, 168} {
		t.Logf("transcript age < %dh: %d sessions, %.3f GiB", threshold, buckets[i].count, float64(buckets[i].bytes)/(1<<30))
	}
}

func mustReadDir(t *testing.T, path string) []fs.DirEntry {
	t.Helper()
	entries, err := os.ReadDir(path)
	if err != nil {
		t.Fatal(err)
	}
	return entries
}

func readTreeBytes(root string) (int64, error) {
	var size int64
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if info.Mode().IsRegular() {
			size += info.Size()
		}
		return nil
	})
	if err != nil {
		return size, fmt.Errorf("measure %s: %w", root, err)
	}
	return size, nil
}

func TestClaudeTmpFailureBackoffAndNightlyMailDedupe(t *testing.T) {
	now := time.Date(2026, 11, 20, 3, 0, 0, 0, time.Local)
	state := claudeTmpFailureState{Window: "night-1", LastAttempt: now, Mailed: map[string]time.Time{}}
	if claudeTmpRetryAllowed(state, "night-1", now.Add(59*time.Minute)) {
		t.Fatal("failure retried before one hour")
	}
	if !claudeTmpRetryAllowed(state, "night-1", now.Add(time.Hour)) {
		t.Fatal("failure retry remained blocked after one hour")
	}
	if !claudeTmpShouldMail(&state, "night-1", "cause-a", now) {
		t.Fatal("first cause should mail")
	}
	if claudeTmpShouldMail(&state, "night-1", "cause-a", now.Add(time.Hour)) {
		t.Fatal("same cause mailed twice in one night")
	}
	if !claudeTmpShouldMail(&state, "night-1", "cause-b", now.Add(time.Hour)) {
		t.Fatal("distinct cause should mail once")
	}
	if !claudeTmpShouldMail(&state, "night-2", "cause-a", now.Add(24*time.Hour)) {
		t.Fatal("new night should permit a fresh cause alert")
	}
}

func TestCorruptClaudeTmpFailureStateResetsAndWarns(t *testing.T) {
	path := filepath.Join(t.TempDir(), "failure-state.json")
	if err := os.WriteFile(path, []byte("{bad json"), 0o600); err != nil {
		t.Fatal(err)
	}
	warnings := 0
	state, err := loadClaudeTmpFailureState(path, func(error) { warnings++ })
	if err != nil {
		t.Fatal(err)
	}
	if warnings != 1 || state.Window != "" || !state.LastAttempt.IsZero() || state.Mailed == nil {
		t.Fatalf("corrupt state reset: state=%+v warnings=%d", state, warnings)
	}
}

// TestClaudeTmpSkipLineNamesAge: a skipped claude-1000 entry carries its measured age.
func TestClaudeTmpSkipLineNamesAge(t *testing.T) {
	var logs bytes.Buffer
	a := &app{log: slog.New(slog.NewTextHandler(&logs, nil))}
	a.logClaudeTmpReport(prune.Report{Items: []prune.Candidate{
		{Path: "/c/claude-1000/s/123456789012", ID: "claude-1000/s/123456789012", Bytes: 7, Age: 400*time.Hour + 20*time.Minute, Reason: "свежее порога"},
	}})
	if !strings.Contains(logs.String(), "age=400h0m0s") {
		t.Fatalf("skip line misses age:\n%s", logs.String())
	}
}
