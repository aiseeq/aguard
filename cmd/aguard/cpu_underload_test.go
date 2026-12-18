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
	"github.com/aiseeq/aguard/internal/orphans"
)

// Один настоящий запуск RemoteScript на искусственных /proc, /sys и HOME.
// Ответ воспроизводим в каждом тике, включая повторный запрос задач при Over.
func pcSnapshot(t *testing.T, scenario string, la int) string {
	t.Helper()
	root := t.TempDir()
	var stat, locks strings.Builder
	for i := range 32 {
		fmt.Fprintf(&stat, "cpu%d 1 0 0 1\n", i)
		cpuWrite(t, filepath.Join(root, "sys", fmt.Sprintf("cpu%d/topology/core_cpus_list", i)), fmt.Sprintf("%d,%d\n", i%16, i%16+16))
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
	if got, err := orphans.ReadLiveGraftTickets(filepath.Join(root, "proc"), cache); err != nil || got != want {
		t.Fatalf("local queue=%d, want %d, err=%v", got, want, err)
	}

	limits := filepath.Join(root, "config/akit/pressure.yaml")
	quiet := filepath.Join(root, "state/akit/quiet-until")
	half := filepath.Join(root, "state/akit/half-until")
	const future = "2027-01-01T00:00:00Z"
	const expired = "2026-01-01T00:00:00Z"
	switch scenario {
	case "default":
	case "pressure_read_failure", "over_pressure":
		if err := os.MkdirAll(limits, 0o700); err != nil {
			t.Fatal(err)
		}
	case "explicit_zero":
		cpuWrite(t, limits, "runnable: 0\n")
	case "over_yaml_comment":
		cpuWrite(t, limits, "runnable: 12\n##tasks\n")
	default:
		cpuWrite(t, limits, "runnable: 12\n")
	}
	switch scenario {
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
	if scenario == "no_access_quiet_dir" || scenario == "no_access_pressure_dir" {
		blocked := filepath.Dir(quiet)
		if scenario == "no_access_pressure_dir" {
			blocked = filepath.Dir(limits)
		}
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
	cmd.Env = append(os.Environ(), "HOME="+root, "XDG_CONFIG_HOME="+root+"/config", "XDG_STATE_HOME="+root+"/state")
	script := strings.NewReplacer("/proc/", "./proc/", "/sys/devices/system/cpu/", "./sys/").Replace(cpuwatch.RemoteScript)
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
		{"positive", 11, 1, 0}, {"settle-only", 11, 0, 0}, {"mixed", 11, 1, 0},
		{"empty", 11, 0, 0}, {"dead", 11, 0, 0}, {"quiet", 11, 0, 0}, {"half", 11, 0, 0},
		{"expired", 11, 1, 0}, {"pressure_read_failure", 13, 0, 0}, {"empty_quiet", 11, 0, 0},
		{"empty_half", 11, 0, 0}, {"missing_sections", 11, 0, 0}, {"missing_middle", 11, 0, 0},
		{"ssh_error", 11, 0, 0}, {"restore", 11, 1, 0}, {"explicit_zero", 11, 0, 0},
		{"default", 13, 1, 0}, {"off", 11, 0, 0}, {"equality", 12, 0, 0}, {"over", 32, 0, 1},
		{"over_pressure", 32, 0, 1}, {"over_quiet", 32, 0, 1}, {"over_missing", 32, 0, 1},
		{"over_middle", 32, 0, 1}, {"interrupted", 11, 0, 0},
		{"no_access_pressure_dir", 13, 0, 0}, {"no_access_quiet_dir", 11, 0, 0},
		{"over_store_error", 32, 0, 1}, {"over_yaml_comment", 32, 0, 1},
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
						raw = strings.Replace(raw, "pressure.yaml\tOK", "pressure.yaml\tERROR", 1)
					}
				}
				a.cpuRoundHost(t.Context(), &cfg, &cpuwatch.Resolver{}, h)
				sshErr = nil
				if tc.name == "interrupted" {
					raw = strings.Replace(raw, "pressure.yaml\tERROR", "pressure.yaml\tOK", 1)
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
			if tc.name == "mixed" && !strings.Contains(log, "живых талонов 2") {
				t.Fatalf("remote queue differs from local\n%s", log)
			}
		})
	}
}

// When an overloaded first reply triggers another SSH call, use the complete
// second sample for diagnostics, including any error in its underload data.
func TestCPUUnderloadDryUsesCurrentPCReply(t *testing.T) {
	var logs, out strings.Builder
	a := cpuApp(t, &logs)
	a.out = &out
	cfg := cpuwatch.Default(a.home)
	local := a.cpuHosts(&cfg)[0]
	local.root = t.TempDir()
	cpuWrite(t, filepath.Join(local.root, "stat"), "cpu0 1\nprocs_running 1\n")
	cpuWrite(t, filepath.Join(local.root, "loadavg"), "0.00 0 0 1/1 1\n")

	good := pcSnapshot(t, "positive", 11)
	first := strings.Replace(good, "11.00", "32.00", 1)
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
	if !strings.Contains(out.String(), "pc: LA1 11.00, порог 12.00 (физических ядер 16 / runnable 12), живых талонов 1, quiet/half=false, underload=true") {
		t.Fatalf("diagnostics: %s", out.String())
	}
	out.Reset()
	second = strings.Replace(good, "tickets\tOK", "tickets\tERROR", 1)
	if err := a.cpuUnderloadDry(t.Context(), &cfg); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "pc: замер недогрузки не удался") || !strings.Contains(out.String(), "tickets") || strings.Contains(out.String(), "pc: LA1") {
		t.Fatalf("diagnostics after error: %s", out.String())
	}
	if _, err := os.Stat(filepath.Join(a.dir("cpu"), "proc-pc")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unexpected PC sample on disk: %v", err)
	}
}
