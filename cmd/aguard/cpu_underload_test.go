package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/cpuwatch"
	"github.com/aiseeq/aguard/internal/graftqueue"
)

// Один настоящий запуск RemoteScript на искусственных /proc и HOME.
// Ответ воспроизводим в каждом тике, включая повторный запрос задач при Over.
func pcSnapshot(t *testing.T, scenario string, la int) string {
	t.Helper()
	root := t.TempDir()
	var stat, locks strings.Builder
	for i := range 32 {
		fmt.Fprintf(&stat, "cpu%d 1 0 0 1\n", i)
	}
	cpuWrite(t, filepath.Join(root, "proc/stat"), stat.String()+"procs_running 1\n")
	cpuWrite(t, filepath.Join(root, "proc/loadavg"), fmt.Sprintf("%d.00 0 0 1/2 1\n", la))
	cache := filepath.Join(root, ".cache/graft")
	if err := os.MkdirAll(cache, 0o700); err != nil {
		t.Fatal(err)
	}
	add := func(base string, n int, held bool) {
		path := filepath.Join(cache, fmt.Sprintf("%s.queue.%020d.id.lticket", base, n))
		cpuWrite(t, path, "")
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if held {
			fmt.Fprintf(&locks, "%d: FLOCK ADVISORY WRITE -1 00:00:%d 0 EOF\n", n, info.Sys().(*syscall.Stat_t).Ino)
		}
	}
	want := 1
	switch scenario {
	case "empty":
		want = 0
	case "dead":
		add("load.lock", 1, false)
		want = 0
	case "settle-only":
		add("load.settle.lock", 1, true)
		want = 0
	case "mixed":
		add("load.lock", 1, true)
		add("load.lock", 2, true)
		add("load.lock", 3, false)
		add("load.settle.lock", 4, true)
		want = 2
	default:
		add("load.lock", 1, true)
	}
	cpuWrite(t, filepath.Join(root, "proc/locks"), locks.String())
	if got, err := graftqueue.ReadLiveGraftTickets(filepath.Join(root, "proc"), cache); err != nil || got != want {
		t.Fatalf("local queue=%d, want %d, err=%v", got, want, err)
	}

	quiet := filepath.Join(root, "state/akit/quiet-until")
	half := filepath.Join(root, "state/akit/half-until")
	const future = "2027-01-01T00:00:00Z"
	const expired = "2026-01-01T00:00:00Z"
	switch scenario {
	case "quiet_read_failure", "over_quiet_dir":
		if err := os.MkdirAll(quiet, 0o700); err != nil {
			t.Fatal(err)
		}
	case "over_marker":
		cpuWrite(t, quiet, expired+"\n##tasks\n")
	case "quiet", "no_access_quiet_dir":
		cpuWrite(t, quiet, future)
	case "half":
		cpuWrite(t, half, future)
	case "expired":
		cpuWrite(t, quiet, expired)
		cpuWrite(t, half, expired)
	case "empty_quiet", "over_quiet":
		cpuWrite(t, quiet, "")
	case "empty_half":
		cpuWrite(t, half, "")
	}
	if scenario == "no_access_quiet_dir" {
		blocked := filepath.Dir(quiet)
		if err := os.Chmod(blocked, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := os.Chmod(blocked, 0o700); err != nil {
				t.Error(err)
			}
		})
	}
	cmd := exec.Command("sh", "-s", "load")
	cmd.Dir = root
	cmd.Env = append(os.Environ(), "HOME="+root, "XDG_STATE_HOME="+root+"/state")
	if strings.HasSuffix(scenario, "python_dies") {
		// Python упал посреди первой записи, не закончив строку.
		bin := filepath.Join(root, "bin")
		cpuWrite(t, filepath.Join(bin, "python3"), "#!/bin/sh\nprintf 'locks\\tOK\\tMCw'\nexit 1\n")
		if err := os.Chmod(filepath.Join(bin, "python3"), 0o700); err != nil {
			t.Fatal(err)
		}
		cmd.Env = append(cmd.Env, "PATH="+bin+":"+os.Getenv("PATH"))
	}
	script := strings.ReplaceAll(cpuwatch.RemoteScript, "/proc/", "./proc/")
	cmd.Stdin = strings.NewReader(script)
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

func TestCPUUnderloadReview(t *testing.T) {
	for _, tc := range []struct {
		name            string
		la, under, over int
	}{
		{"positive", 7, 1, 0}, {"settle-only", 7, 0, 0}, {"mixed", 7, 1, 0},
		{"empty", 7, 0, 0}, {"dead", 7, 0, 0}, {"quiet", 7, 0, 0}, {"half", 7, 0, 0},
		{"expired", 7, 1, 0}, {"quiet_read_failure", 7, 0, 0}, {"empty_quiet", 7, 0, 0},
		{"empty_half", 7, 0, 0}, {"missing_sections", 7, 0, 0}, {"missing_middle", 7, 0, 0},
		{"ssh_error", 7, 0, 0}, {"restore", 7, 1, 0}, {"python_dies", 7, 0, 0},
		{"below_cores_only", 15, 0, 0}, {"off", 7, 0, 0}, {"equality", 8, 0, 0}, {"over", 49, 0, 1},
		{"over_quiet_dir", 49, 0, 1}, {"over_quiet", 49, 0, 1}, {"over_missing", 49, 0, 1},
		{"over_middle", 49, 0, 1}, {"interrupted", 7, 0, 0},
		{"over_python_dies", 49, 0, 1}, {"no_access_quiet_dir", 7, 0, 0},
		{"over_store_error", 49, 0, 1}, {"over_marker", 49, 0, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logs strings.Builder
			a := cpuApp(t, &logs)
			cfg := cpuwatch.Default(a.home)
			cfg.Mode, cfg.Lead = cpuwatch.ModeLog, "lead"
			cfg.Underload = tc.name != "off"
			h := a.cpuHosts(&cfg)[1]
			if tc.name == "over_store_error" {
				if err := os.MkdirAll(filepath.Join(a.dir("cpu"), "proc-pc", "underload"), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(filepath.Join(a.dir("cpu"), "proc-pc", "underload"), 0o500); err != nil {
					t.Fatal(err)
				}
			}
			raw := pcSnapshot(t, tc.name, tc.la)
			now := time.Date(2026, 12, 17, 15, 0, 0, 0, time.UTC)
			a.cpuRoundNow = func() time.Time { return now }
			var sshErr error
			a.cpuRemoteRead = func(context.Context, *cpuHost, bool) ([]byte, error) {
				return []byte(raw), sshErr
			}
			for minute := range 12 {
				if minute == 5 {
					switch tc.name {
					case "restore":
						a.cpu = nil
						h = a.cpuHosts(&cfg)[1]
					case "ssh_error":
						sshErr = errors.New("ssh failed")
					case "missing_sections", "over_missing":
						base, _, _ := strings.Cut(raw, "##underload/v2\n")
						raw = base + "##tasks\n##end\n"
					case "missing_middle", "over_middle":
						before, tickets, _ := strings.Cut(raw, "tickets\t")
						_, after, _ := strings.Cut(tickets, "\n")
						raw = before + after
					case "interrupted":
						raw = strings.Replace(raw, "locks\tOK", "locks\tERROR", 1)
					}
				}
				a.cpuRoundHost(t.Context(), &cfg, &cpuwatch.Resolver{}, h)
				sshErr = nil
				if tc.name == "interrupted" {
					raw = strings.Replace(raw, "locks\tERROR", "locks\tOK", 1)
				}
				now = now.Add(time.Minute)
			}
			log := logs.String()
			under := strings.Count(log, "низкая загрузка")
			over := strings.Count(log, "pc перегружен")
			lead := strings.Count(log, "session=lead")
			t.Logf("would_send under=%d over=%d lead=%d", under, over, lead)
			if under != tc.under || over != tc.over || lead != tc.under+tc.over || h.win.Down {
				t.Fatalf("want under=%d over=%d, down=%v\n%s", tc.under, tc.over, h.win.Down, log)
			}
			failed, recovered := 0, 0
			switch tc.name {
			case "quiet_read_failure", "empty_quiet", "empty_half", "python_dies", "no_access_quiet_dir", "missing_sections",
				"missing_middle", "over_quiet_dir", "over_quiet", "over_missing", "over_middle", "over_python_dies", "over_marker":
				failed = 1
			case "interrupted":
				failed, recovered = 1, 1
			}
			if strings.Count(log, "замер недогрузки pc не удался") != failed || strings.Count(log, "замер недогрузки снова идёт") != recovered {
				t.Fatalf("want %d failure and %d recovery lines\n%s", failed, recovered, log)
			}
			if tc.name == "mixed" && !strings.Contains(log, "живых талонов 2") {
				t.Fatalf("remote queue differs from local\n%s", log)
			}
		})
	}
}

// Порог берётся из настройки и один на ноут и PC.
func TestCPUUnderloadBelowAppliesToEveryHost(t *testing.T) {
	var logs strings.Builder
	a := cpuApp(t, &logs)
	cfg := cpuwatch.Default(a.home)
	cfg.Mode = cpuwatch.ModeLog
	at := time.Date(2026, 12, 18, 17, 0, 0, 0, time.UTC)
	for _, h := range a.cpuHosts(&cfg) {
		for _, tc := range []struct {
			below, la float64
			want      bool
		}{{12, 13, false}, {10, 11, false}, {12, 11, true}} {
			logs.Reset()
			cfg.UnderloadBelow = tc.below
			s := &cpuwatch.Sample{OverloadRatio: cpuwatch.DefaultOverloadRatio, Underload: cpuwatch.UnderloadSample{At: at, Avg1: tc.la, Queued: 1}}
			a.cpuRoundUnderload(&cfg, h, s, at)
			if got := strings.Contains(logs.String(), "below=12"); got != tc.want {
				t.Errorf("%s: порог %g, LA %g: недогрузка=%v, хотим %v\n%s", h.win.Name, tc.below, tc.la, got, tc.want, logs.String())
			}
		}
	}
}

// Underload diagnostics use the first PC reply, independently of the overload snapshot call.
func TestCPUUnderloadDryUsesFirstPCReply(t *testing.T) {
	var logs, out strings.Builder
	a := cpuApp(t, &logs)
	a.out = &out
	cfg := cpuwatch.Default(a.home)
	local := a.cpuHosts(&cfg)[0]
	local.root = t.TempDir()
	cpuWrite(t, filepath.Join(local.root, "stat"), "cpu0 1\nprocs_running 1\n")
	cpuWrite(t, filepath.Join(local.root, "loadavg"), "0.00 0 0 1/1 1\n")
	cpuWrite(t, filepath.Join(local.root, "locks"), "")
	if err := os.MkdirAll(filepath.Join(local.root, ".cache/graft"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(a.home, ".cache/graft"), 0o700); err != nil {
		t.Fatal(err)
	}

	good := pcSnapshot(t, "positive", 7)
	first := strings.Replace(good, "7.00", "49.00", 1)
	second := good
	a.cpuRemoteRead = func(_ context.Context, _ *cpuHost, tasks bool) ([]byte, error) {
		if tasks {
			return []byte(second), nil
		}
		return []byte(first), nil
	}
	if err := a.cpuUnderloadDry(t.Context(), &cfg); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "pc: LA1 49.00, порог 8, живых талонов 1, quiet/half=false, underload=false") {
		t.Fatalf("diagnostics: %s", out.String())
	}
	out.Reset()
	second = strings.Replace(good, "tickets\tOK", "tickets\tERROR", 1)
	if err := a.cpuUnderloadDry(t.Context(), &cfg); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "pc: LA1 49.00, порог 8, живых талонов 1, quiet/half=false, underload=false") {
		t.Fatalf("diagnostics after error: %s", out.String())
	}
	if _, err := os.Stat(filepath.Join(a.dir("cpu"), "proc-pc")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unexpected PC sample on disk: %v", err)
	}
}
