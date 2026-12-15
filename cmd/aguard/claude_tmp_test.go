package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/config"
	"github.com/aiseeq/aguard/internal/policy"
	"github.com/aiseeq/aguard/internal/prune"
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
	// The transcript index goes to a temporary state dir: two passes give the bytes of a first and of a next night.
	a := &app{uid: os.Getuid(), stateDir: t.TempDir()}
	h := a.claudeTmpHooks(&cfg)
	h.Now, h.Yield = func() time.Time { return now }, nil
	var r prune.Report
	for pass := 1; pass <= 2; pass++ {
		var refs *prune.References
		hooks := h
		hooks.References = func(ctx context.Context, since time.Time, pause func(context.Context) error) (*prune.References, error) {
			var err error
			refs, err = h.References(ctx, since, pause)
			return refs, err
		}
		started := time.Now()
		r = prune.Run(t.Context(), c, hooks)
		if r.Err != nil {
			t.Fatal(r.Err)
		}
		if refs != nil {
			t.Logf("pass %d: transcript bytes read %d in %s", pass, refs.TranscriptBytesRead(), time.Since(started).Round(time.Second))
		}
	}
	if info, err := os.Stat(filepath.Join(a.dir("claude-tmp"), "transcripts.json")); err == nil {
		t.Logf("transcript index: %d bytes", info.Size())
	}
	ownerless, ownerlessBytes := r.OwnerlessScratchpads()
	t.Logf("claude-1000/s without owner: %d dirs, %d bytes", ownerless, ownerlessBytes)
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
	live, err := a.claudeTmpLive(&cfg)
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

// TestClaudeTmpSummaryCountsOwnerlessScratchpads: the pass line names how many s/<N> stay without an owner and their bytes.
func TestClaudeTmpSummaryCountsOwnerlessScratchpads(t *testing.T) {
	var logs bytes.Buffer
	a := &app{log: slog.New(slog.NewTextHandler(&logs, nil))}
	a.logClaudeTmpReport(prune.Report{Items: []prune.Candidate{
		{Path: "/c/claude-1000/s/123456789012", ID: "claude-1000/s/123456789012", Bytes: 7, Reason: prune.ReasonScratchpadNoOwner, Ownerless: true},
		{Path: "/c/claude-1000/s/210987654321", ID: "claude-1000/s/210987654321", Bytes: 5, Reason: "свежее порога", Ownerless: true},
		{Path: "/c/claude-1000/s/333333333333", ID: "claude-1000/s/333333333333", Bytes: 9, Reason: "свежее порога"},
	}})
	if !strings.Contains(logs.String(), "s/ без хозяина 2, 12 байт") {
		t.Fatalf("summary misses ownerless scratchpads:\n%s", logs.String())
	}
}

// TestClaudeTmpSkipLineNamesAge: a skipped claude-1000 entry carries its age, so a mention hold past two terms is visible in the journal.
func TestClaudeTmpSkipLineNamesAge(t *testing.T) {
	var logs bytes.Buffer
	a := &app{log: slog.New(slog.NewTextHandler(&logs, nil))}
	a.logClaudeTmpReport(prune.Report{Items: []prune.Candidate{
		{Path: "/c/claude-1000/s/123456789012", ID: "claude-1000/s/123456789012", Bytes: 7, Age: 400*time.Hour + 20*time.Minute, Reason: "упоминание в свежем транскрипте"},
	}})
	if !strings.Contains(logs.String(), "age=400h0m0s") {
		t.Fatalf("skip line misses age:\n%s", logs.String())
	}
}
