package cpuwatch

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/graftowner"
	"github.com/aiseeq/aguard/internal/names"
)

// runScript — RemoteScript через sh по поддельному /proc в root/p; arg — аргумент скрипта (load или tasks).
func runScript(t *testing.T, root, arg string) []byte {
	t.Helper()
	return runScriptEnv(t, root, arg, nil)
}

func runScriptEnv(t *testing.T, root, arg string, extra []string) []byte {
	t.Helper()
	cmd := exec.Command("sh", "-s", arg)
	cmd.Dir = root
	for i := range 16 {
		path := filepath.Join(root, "s", fmt.Sprintf("cpu%d", i), "topology", "core_cpus_list")
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(fmt.Sprintf("%d\n", i)), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	runtimeDir := filepath.Join(root, "runtime")
	if err := os.MkdirAll(filepath.Join(runtimeDir, "graft", "heavy"), 0o700); err != nil {
		t.Fatal(err)
	}
	cmd.Env = append(os.Environ(), "XDG_RUNTIME_DIR="+runtimeDir)
	cmd.Env = append(cmd.Env, extra...)
	script := strings.ReplaceAll(RemoteScript, "/proc/", "./p/")
	script = strings.ReplaceAll(script, "/sys/devices/system/cpu/", "./s/")
	cmd.Stdin = strings.NewReader(script)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("sh: %v", err)
	}
	return out
}

func TestRemoteScriptReportsUnreadableAkitFilesAsErrors(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("permission fixture requires an unprivileged user")
	}
	for _, name := range []string{"pressure.yaml", "quiet-until"} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			home := filepath.Join(root, "home")
			config := filepath.Join(root, "config")
			state := filepath.Join(root, "state")
			if err := os.MkdirAll(filepath.Join(home, ".cache", "graft"), 0o700); err != nil {
				t.Fatal(err)
			}
			write(t, filepath.Join(root, "p", "stat"), "cpu 1 0 0 1 0 0 0 0 0 0\nprocs_running 1\nprocs_blocked 0\n")
			write(t, filepath.Join(root, "p", "loadavg"), "11.00 0 0 1/2 1\n")
			write(t, filepath.Join(root, "p", "locks"), "")
			path, blocked := filepath.Join(config, "akit", name), filepath.Join(config, "akit")
			if name == "quiet-until" {
				path, blocked = filepath.Join(state, "akit", name), filepath.Join(state, "akit")
			}
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte("2026-12-18T00:00:00Z\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(blocked, 0); err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := os.Chmod(blocked, 0o700); err != nil {
					t.Errorf("restore fixture permissions: %v", err)
				}
			}()
			extra := []string{"HOME=" + home, "XDG_CONFIG_HOME=" + config, "XDG_STATE_HOME=" + state}
			raw := runScriptEnv(t, root, "load", extra)
			parsedRoot := t.TempDir()
			if _, err := ParseRemote(raw, parsedRoot); err != nil {
				t.Fatal(err)
			}
			if _, err := ReadUnderloadFacts(parsedRoot, "", time.Now()); err == nil {
				t.Fatalf("unreadable %s was treated as an absent file", name)
			}
		})
	}
}

func TestRemoteScriptFramesAkitContents(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "home")
	config := filepath.Join(root, "config")
	if err := os.MkdirAll(filepath.Join(home, ".cache", "graft"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(config, "akit"), 0o700); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(config, "akit", "pressure.yaml"), "runnable: 12\n##tasks\n")
	var stat strings.Builder
	stat.WriteString("cpu 1 0 0 1 0 0 0 0 0 0\n")
	for i := range 32 {
		fmt.Fprintf(&stat, "cpu%d 1 0 0 1 0 0 0 0 0 0\n", i)
	}
	stat.WriteString("procs_running 1\nprocs_blocked 0\n")
	write(t, filepath.Join(root, "p", "stat"), stat.String())
	write(t, filepath.Join(root, "p", "loadavg"), "32.00 0 0 1/2 1\n")
	write(t, filepath.Join(root, "p", "locks"), "")
	raw := runScriptEnv(t, root, "load", []string{"HOME=" + home, "XDG_CONFIG_HOME=" + config})
	parsedRoot := t.TempDir()
	tasks, err := ParseRemote(raw, parsedRoot)
	if err != nil {
		t.Fatalf("marker in YAML broke overload parsing: %v", err)
	}
	if len(tasks) != 0 {
		t.Fatalf("forged task escaped YAML: %+v", tasks)
	}
	var load Sample
	if err := load.ReadLoad(parsedRoot); err != nil || !load.Over() {
		t.Fatalf("Over verdict: sample=%+v err=%v", load, err)
	}
	facts, err := ReadUnderloadFacts(parsedRoot, "", time.Now())
	if err != nil || facts.Runnable != 12 {
		t.Fatalf("framed pressure.yaml: facts=%+v err=%v", facts, err)
	}
}

func TestRemoteGraftHeavySnapshotOwners(t *testing.T) {
	root := t.TempDir()
	runtimeDir := filepath.Join(root, "runtime", "graft", "heavy")
	p := filepath.Join(root, "p")
	write(t, filepath.Join(p, "stat"), "cpu  1 2 3\ncpu0 1 2 3\nprocs_running 5\n")
	write(t, filepath.Join(p, "loadavg"), "2.50 2.25 0.75 5/700 4242\n")
	write(t, filepath.Join(p, "uptime"), "7200.00 100.00\n")
	const scopes = "429523 510394 849355 662829 612038"
	wantCwd := map[int]string{}
	for i, pid := range strings.Fields(scopes) {
		scope := "graft-heavy-" + pid + ".scope"
		cwd := fmt.Sprintf("/home/aisee/sc2/gotest/s%d/sc2go/bot/lines", i+2)
		pidNum, _ := strconv.Atoi(pid)
		wantCwd[pidNum] = cwd
		write(t, filepath.Join(runtimeDir, scope), "sc2go:test:lines\n")
		write(t, filepath.Join(p, pid, "task", pid, "stat"), pid+" (lines.test) R 1 2 3")
		write(t, filepath.Join(p, pid, "comm"), "lines.test\n")
		cgroup := "0::/user.slice/app-graft.slice/" + scope
		if i == 0 {
			cgroup += "/child"
		}
		write(t, filepath.Join(p, pid, "cgroup"), cgroup+"\n")
		write(t, filepath.Join(p, pid, "stat"), pid+" (lines.test) R 1 2 3 4 5 6 7 8 9 10 1200 300 15 16 17 18 19 20 1000\n")
		write(t, filepath.Join(p, pid, "cmdline"), "lines.test\x00")
		if err := os.MkdirAll(filepath.Join(p, pid), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(cwd, filepath.Join(p, pid, "cwd")); err != nil {
			t.Fatal(err)
		}
	}
	// A real project directory lets graftowner.Resolve exercise the same repo lookup as production.
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, "git", "sc2go"), 0o700); err != nil {
		t.Fatal(err)
	}
	parsed, err := ParseRemote(runScript(t, root, "tasks"), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	resolver := &Resolver{Home: home, MasterForRepo: func(string) (string, error) { return "sc2go-master", nil }}
	loads := Owners(parsed, resolver.RemoteOwner)
	if len(parsed) != 5 || len(loads) != 1 || loads[0].Owner.Master != "sc2go-master" || loads[0].Owner.Label != "sc2go:test:lines" || loads[0].N != 5 {
		t.Fatalf("snapshot owners: tasks=%+v loads=%+v", parsed, loads)
	}
	for _, task := range parsed {
		if task.GraftKind != "sc2go:test:lines" || task.Cwd != wantCwd[task.Pid] {
			t.Errorf("task %d metadata: kind=%q cwd=%q", task.Pid, task.GraftKind, task.Cwd)
		}
	}
}

func TestRemoteGraftHeavySnapshotWithoutKindUsesCwd(t *testing.T) {
	root := t.TempDir()
	p := filepath.Join(root, "p")
	write(t, filepath.Join(p, "stat"), "cpu  1 2 3\nprocs_running 1\n")
	write(t, filepath.Join(p, "loadavg"), "1.00 1.00 1.00 1/1 1\n")
	write(t, filepath.Join(p, "uptime"), "7200.00 100.00\n")
	pid, scope, cwd := "429523", "graft-heavy-429523.scope", "/home/aisee/git/sc2go/bot/lines"
	write(t, filepath.Join(p, pid, "task", pid, "stat"), pid+" (lines.test) R 1 2 3")
	write(t, filepath.Join(p, pid, "comm"), "lines.test\n")
	write(t, filepath.Join(p, pid, "cgroup"), "0::/user.slice/app-graft.slice/"+scope+"\n")
	write(t, filepath.Join(p, pid, "stat"), pid+" (lines.test) R 1 2 3 4 5 6 7 8 9 10 1200 300 15 16 17 18 19 20 1000\n")
	write(t, filepath.Join(p, pid, "cmdline"), "lines.test\x00")
	if err := os.MkdirAll(filepath.Join(p, pid), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(cwd, filepath.Join(p, pid, "cwd")); err != nil {
		t.Fatal(err)
	}
	parsed, err := ParseRemote(runScript(t, root, "tasks"), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, "git", "sc2go"), 0o700); err != nil {
		t.Fatal(err)
	}
	loads := Owners(parsed, (&Resolver{Home: home, MasterForRepo: func(string) (string, error) { return "sc2go-master", nil }}).RemoteOwner)
	if len(loads) != 1 || loads[0].Owner.Master != "sc2go-master" {
		t.Fatalf("missing kind fallback: tasks=%+v loads=%+v", parsed, loads)
	}
}

func TestRemoteGraftHeavyAiseeKindSnapshotUsesProjectRepo(t *testing.T) {
	// Exact review snapshot: aisee:exec:env is unresolved locally, but PC reports
	// the repository found by walking from each slot cwd to its .git directory.
	var raw strings.Builder
	raw.WriteString("##stat\ncpu 1\n##loadavg\n36.50 1 1 5/5 1\n##tasks\n")
	for i, pid := range []int{429523, 510394, 849355, 662829, 612038} {
		fmt.Fprintf(&raw, "1\t%d\tlines.test\t/…/graft-heavy-%d.scope/child\t\t\t100\t3\t60\t\t\tlines.test\t/home/aisee/sc2/gotest/s%d/sc2go/bot/lines\taisee:exec:env\tsc2go\n", pid, pid, i+2)
	}
	raw.WriteString("##end\n")
	tasks, err := ParseRemote([]byte(raw.String()), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, "git", "sc2go"), 0o700); err != nil {
		t.Fatal(err)
	}
	resolver := &Resolver{Home: home, MasterForRepo: func(dir string) (string, error) {
		if filepath.Base(dir) != "sc2go" {
			t.Errorf("repo lookup dir = %q", dir)
		}
		return "sc2go-master", nil
	}}
	loads := Owners(tasks, resolver.RemoteOwner)
	if len(tasks) != 5 || len(loads) != 1 || loads[0].Owner.Master != "sc2go-master" || loads[0].N != 5 {
		t.Fatalf("aisee exec snapshot: tasks=%+v loads=%+v", tasks, loads)
	}
}

func TestRemoteGraftHeavyRepoUsesNamesTableAndKindStillResolves(t *testing.T) {
	home := t.TempDir()
	for _, repo := range []string{"sc2demu", "demu"} {
		if err := os.MkdirAll(filepath.Join(home, "git", repo), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	r := &Resolver{Home: home, MasterForRepo: func(dir string) (string, error) {
		if filepath.Base(dir) == "sc2demu" {
			return "demu-master", nil
		}
		return "", nil
	}}
	for _, task := range []Task{
		{Cgroup: "/app-graft.slice/graft-heavy-12.scope", Cwd: "/home/aisee/git/sc2demu", RemoteRepo: "sc2demu"},
		{Cgroup: "/app-graft.slice/graft-heavy-13.scope/child", GraftKind: "sc2demu:exec:bash"},
	} {
		if got := r.RemoteOwner(&task); got.Master != "demu-master" || !got.GraftHeavy {
			t.Errorf("RemoteOwner(%+v) = %+v", task, got)
		}
	}
}

func TestRemoteGraftHeavyLFcwdDoesNotBreakNeighbor(t *testing.T) {
	root := t.TempDir()
	p := filepath.Join(root, "p")
	write(t, filepath.Join(p, "stat"), "cpu 1\nprocs_running 2\n")
	write(t, filepath.Join(p, "loadavg"), "1 1 1 2/2 1\n")
	write(t, filepath.Join(p, "uptime"), "100 0\n")
	for _, item := range []struct{ pid, cgroup, cwd string }{
		{"41", "/app-graft.slice/graft-heavy-41.scope", "/home/aisee/git/bad\nname"},
		{"42", "/app-graft.slice/graft-heavy-42.scope", "/home/aisee/git/sc2go"},
	} {
		write(t, filepath.Join(p, item.pid, "task", item.pid, "stat"), item.pid+" (task) R 1 2 3")
		write(t, filepath.Join(p, item.pid, "comm"), "task\n")
		write(t, filepath.Join(p, item.pid, "cgroup"), "0::"+item.cgroup+"\n")
		write(t, filepath.Join(p, item.pid, "stat"), item.pid+" (task) R 1 2 3 4 5 6 7 8 9 10 1 1 1 1 1 1 1 1 100\n")
		write(t, filepath.Join(p, item.pid, "cmdline"), "task\x00")
		if err := os.Symlink(item.cwd, filepath.Join(p, item.pid, "cwd")); err != nil {
			t.Fatal(err)
		}
	}
	tasks, err := ParseRemote(runScript(t, root, "tasks"), t.TempDir())
	if err != nil || len(tasks) != 2 {
		t.Fatalf("snapshot with LF cwd: tasks=%+v err=%v", tasks, err)
	}
	if tasks[0].Cwd != "/home/aisee/git/bad name" || tasks[1].Pid != 42 {
		t.Fatalf("sanitized task rows: %+v", tasks)
	}
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, "git", "sc2go"), 0o700); err != nil {
		t.Fatal(err)
	}
	owners := Owners(tasks, (&Resolver{Home: home, MasterForRepo: func(dir string) (string, error) {
		if filepath.Base(dir) == "sc2go" {
			return "sc2go-master", nil
		}
		return "", nil
	}}).RemoteOwner)
	found := false
	for _, owner := range owners {
		if owner.Owner.Master == "sc2go-master" && owner.N == 1 {
			found = true
		}
	}
	if !found {
		t.Fatalf("valid neighbor owner lost after LF cwd: %+v", owners)
	}
}

func TestRemoteGraftHeavyScriptToRecipients(t *testing.T) {
	for _, withKind := range []bool{true, false} {
		for _, runnable := range []int{8, 7} {
			name := fmt.Sprintf("kind=%v/runnable=%d", withKind, runnable)
			t.Run(name, func(t *testing.T) {
				root := t.TempDir()
				p := filepath.Join(root, "p")
				var stat strings.Builder
				stat.WriteString("cpu 1 2 3\n")
				for i := range 32 {
					fmt.Fprintf(&stat, "cpu%d 1 2 3\n", i)
				}
				fmt.Fprintf(&stat, "procs_running %d\n", runnable)
				write(t, filepath.Join(p, "stat"), stat.String())
				write(t, filepath.Join(p, "loadavg"), fmt.Sprintf("36.50 1 1 %d/32 1\n", runnable))
				write(t, filepath.Join(p, "uptime"), "7200.00 100.00\n")
				runtimeDir := filepath.Join(root, "runtime", "graft", "heavy")
				counts := []int{2, 2, 2, 1, 1}
				if runnable == 7 {
					counts = []int{2, 2, 1, 1, 1}
				}
				for i, pid := range []int{429523, 510394, 849355, 662829, 612038} {
					scope := fmt.Sprintf("graft-heavy-%d.scope", pid)
					cwd := filepath.Join(root, fmt.Sprintf("slot-%d", i+2), "sc2go", "bot", "lines")
					if err := os.MkdirAll(cwd, 0o700); err != nil {
						t.Fatal(err)
					}
					git := filepath.Join(root, fmt.Sprintf("slot-%d", i+2), "sc2go", ".git")
					if i%2 == 0 {
						if err := os.Mkdir(git, 0o700); err != nil {
							t.Fatal(err)
						}
					} else {
						write(t, git, "gitdir: ../.git/worktrees/slot\n")
					}
					if withKind {
						write(t, filepath.Join(runtimeDir, scope), "aisee:exec:env\n")
					}
					cgroup := "/user.slice/app-graft.slice/" + scope
					for tid := 0; tid < counts[i]; tid++ {
						write(t, filepath.Join(p, fmt.Sprint(pid), "task", fmt.Sprint(pid+tid), "stat"), fmt.Sprintf("%d (lines.test) R 1 2 3\n", pid+tid))
					}
					write(t, filepath.Join(p, fmt.Sprint(pid), "comm"), "lines.test\n")
					write(t, filepath.Join(p, fmt.Sprint(pid), "cgroup"), "0::"+cgroup+"\n")
					write(t, filepath.Join(p, fmt.Sprint(pid), "stat"), fmt.Sprintf("%d (lines.test) R 1 2 3 4 5 6 7 8 9 10 1200 300 15 16 17 18 19 20 1000\n", pid))
					write(t, filepath.Join(p, fmt.Sprint(pid), "cmdline"), "lines.test\x00")
					if err := os.Symlink(cwd, filepath.Join(p, fmt.Sprint(pid), "cwd")); err != nil {
						t.Fatal(err)
					}
				}
				for pid := 1; pid <= 24; pid++ {
					base := filepath.Join(p, fmt.Sprint(700000+pid))
					write(t, filepath.Join(base, "task", fmt.Sprint(700000+pid), "stat"), fmt.Sprintf("%d (idle) R 1 2 3\n", 700000+pid))
					write(t, filepath.Join(base, "comm"), "idle\n")
					write(t, filepath.Join(base, "cgroup"), "0::/system.slice/unowned.service\n")
					write(t, filepath.Join(base, "stat"), fmt.Sprintf("%d (idle) R 1 2 3 4 5 6 7 8 9 10 1200 300 15 16 17 18 19 20 1000\n", 700000+pid))
					write(t, filepath.Join(base, "cmdline"), "idle\x00")
				}
				sampleRoot := t.TempDir()
				tasks, err := ParseRemote(runScript(t, root, "tasks"), sampleRoot)
				if err != nil {
					t.Fatal(err)
				}
				if len(tasks) != 29 {
					t.Fatalf("parsed %d task rows, want 29", len(tasks))
				}
				for _, task := range tasks {
					if task.Comm == "lines.test" {
						if task.RemoteRepo != "sc2go" {
							t.Errorf("15th field repo for pid %d = %q", task.Pid, task.RemoteRepo)
						}
						wantKind := ""
						if withKind {
							wantKind = "aisee:exec:env"
						}
						if task.GraftKind != wantKind {
							t.Errorf("kind field for pid %d = %q, want %q", task.Pid, task.GraftKind, wantKind)
						}
					}
				}
				home := t.TempDir()
				if err := os.MkdirAll(filepath.Join(home, "work", "sc2go"), 0o700); err != nil {
					t.Fatal(err)
				}
				table := map[string]string{filepath.Join(home, "work", "sc2go"): "sc2go-master"}
				resolver := &Resolver{Home: home, MasterForRepo: func(dir string) (string, error) { return names.For(dir, home, table), nil }}
				var sampleData Sample
				if err := sampleData.ReadLoad(sampleRoot); err != nil {
					t.Fatal(err)
				}
				sampleData.Tasks = tasks
				verdict := (&Host{}).Judge(&sampleData, resolver.RemoteOwner)
				recipients := verdict.Recipients(0.25)
				if runnable == 8 {
					if len(recipients) != 1 || recipients[0].Name != "sc2go-master" || recipients[0].N != 8 {
						t.Fatalf("8/32 recipients = %+v, loads=%+v", recipients, verdict.Loads)
					}
				} else if len(recipients) != 0 {
					t.Fatalf("7/32 recipients = %+v, loads=%+v", recipients, verdict.Loads)
				}
			})
		}
	}
}

func TestRemoteGraftHeavyRepoFromWorkAndUnknownFallsThroughToSSH(t *testing.T) {
	home := t.TempDir()
	workRepo := filepath.Join(home, "work", "reports")
	if err := os.MkdirAll(workRepo, 0o700); err != nil {
		t.Fatal(err)
	}
	table := map[string]string{workRepo: "office-master"}
	r := &Resolver{Home: home, MasterForRepo: func(dir string) (string, error) { return names.For(dir, home, table), nil }}
	known := Task{Cgroup: "/app-graft.slice/graft-heavy-12.scope", GraftKind: "reports:test"}
	if got := r.RemoteOwner(&known); got.Master != "office-master" || !got.GraftHeavy {
		t.Fatalf("work checkout owner = %+v", got)
	}

	// Reuse the real SSH socket fixture shape: the remote heavy task's local port
	// still identifies the laptop session when its repo does not exist locally.
	laptop := t.TempDir()
	write(t, filepath.Join(laptop, "net", "tcp"), "  sl local_address rem_address st tx_queue rx_queue tr tm->when retrnsmt uid timeout inode\n"+
		"   0: 0100000A:9C40 0200000A:0016 01 00000000:00000000 00:00000000 00000000 1000 0 4242 1\n")
	write(t, filepath.Join(laptop, "500", "comm"), "ssh\n")
	write(t, filepath.Join(laptop, "500", "cgroup"), "0::"+userSlice+"/agents.slice/agent-shop-master-123.scope\n")
	if err := os.MkdirAll(filepath.Join(laptop, "500", "fd"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("socket:[4242]", filepath.Join(laptop, "500", "fd", "3")); err != nil {
		t.Fatal(err)
	}
	r.ProcRoot = laptop
	unknown := Task{Cgroup: "/app-graft.slice/graft-heavy-42.scope", GraftKind: "unknown:exec:env", RemoteRepo: "unknown", SSH: "10.0.0.1 40000 10.0.0.2 22"}
	if got := r.RemoteOwner(&unknown); got.Master != "shop-master" || got.Kind != KindSession {
		t.Fatalf("unknown repo SSH fallback = %+v", got)
	}
}

func TestRemoteGraftHeavyScopePIDUsesDigitsAndNestedComponent(t *testing.T) {
	if component := graftHeavyComponent("/app-graft.slice/sub/graft-heavy-42.scope/child"); component != "graft-heavy-42.scope" {
		t.Fatalf("nested scope component = %q", component)
	}
	for _, scope := range []struct {
		path string
		pid  int
		ok   bool
	}{
		{"/app-graft.slice/sub/graft-heavy-42.scope", 42, true},
		{"graft-heavy-0.scope", 0, false},
		{"graft-heavy-42x.scope", 0, false},
		{"graft-heavy-[42].scope", 0, false},
	} {
		pid, ok := graftowner.ScopePID(scope.path)
		if pid != scope.pid || ok != scope.ok {
			t.Errorf("ScopePID(%q) = %d, %v", scope.path, pid, ok)
		}
	}
}

func TestParseRemoteEndMarkerIsStandaloneAtEnd(t *testing.T) {
	row := "1\t7\tname##end\t/app-graft.slice/graft-heavy-7.scope\t\t\t1\t0\t1\t\t\tcmd\t\t\tname##end\n"
	full := []byte("##stat\ncpu 1\n##loadavg\n1 1 1 1/1 1\n##tasks\n" + row + "##end\n")
	tasks, err := ParseRemote(full, t.TempDir())
	if err != nil || len(tasks) != 1 || tasks[0].RemoteRepo != "name##end" {
		t.Fatalf("embedded marker row = %+v, %v", tasks, err)
	}
	if _, err := ParseRemote(bytes.TrimSuffix(full, []byte("##end\n")), t.TempDir()); err == nil {
		t.Fatal("truncated snapshot without standalone final marker was accepted")
	}
}

func TestRemoteScriptFindsGitRootBeforeSanitizingTab(t *testing.T) {
	root := t.TempDir()
	p := filepath.Join(root, "p")
	cwd := filepath.Join(root, "tab\tparent", "sc2go", "bot")
	if err := os.MkdirAll(filepath.Join(cwd, "..", ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	pid, scope := 41, "graft-heavy-41.scope"
	write(t, filepath.Join(p, "stat"), "cpu 1\ncpu0 1\nprocs_running 1\n")
	write(t, filepath.Join(p, "loadavg"), "1 1 1 1/1 1\n")
	write(t, filepath.Join(p, "uptime"), "100 0\n")
	write(t, filepath.Join(p, fmt.Sprint(pid), "task", fmt.Sprint(pid), "stat"), "41 (task) R 1 2 3\n")
	write(t, filepath.Join(p, fmt.Sprint(pid), "comm"), "task\n")
	write(t, filepath.Join(p, fmt.Sprint(pid), "cgroup"), "0::/app-graft.slice/"+scope+"\n")
	write(t, filepath.Join(p, fmt.Sprint(pid), "stat"), "41 (task) R 1 2 3 4 5 6 7 8 9 10 1 1 1 1 1 1 1 1 100\n")
	write(t, filepath.Join(p, fmt.Sprint(pid), "cmdline"), "task\x00")
	if err := os.Symlink(cwd, filepath.Join(p, fmt.Sprint(pid), "cwd")); err != nil {
		t.Fatal(err)
	}
	tasks, err := ParseRemote(runScript(t, root, "tasks"), t.TempDir())
	if err != nil || len(tasks) != 1 || tasks[0].RemoteRepo != "sc2go" || !strings.Contains(tasks[0].Cwd, "tab parent") {
		t.Fatalf("TAB cwd metadata = %+v, %v", tasks, err)
	}
}

func TestRemoteScriptCgroupScopeMatchDoesNotExpandGlobs(t *testing.T) {
	root := t.TempDir()
	p := filepath.Join(root, "p")
	// If the shell splits the cgroup and expands pathname patterns, this invalid
	// scope would turn into the valid-looking directory below.
	if err := os.Mkdir(filepath.Join(root, "graft-heavy-4.scope"), 0o700); err != nil {
		t.Fatal(err)
	}
	cwd := filepath.Join(root, "project", "sub")
	if err := os.MkdirAll(filepath.Join(root, "project", ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cwd, 0o700); err != nil {
		t.Fatal(err)
	}
	pid := 42
	write(t, filepath.Join(p, "stat"), "cpu 1\ncpu0 1\nprocs_running 1\n")
	write(t, filepath.Join(p, "loadavg"), "1 1 1 1/1 1\n")
	write(t, filepath.Join(p, "uptime"), "100 0\n")
	write(t, filepath.Join(p, fmt.Sprint(pid), "task", fmt.Sprint(pid), "stat"), "42 (task) R 1 2 3\n")
	write(t, filepath.Join(p, fmt.Sprint(pid), "comm"), "task\n")
	write(t, filepath.Join(p, fmt.Sprint(pid), "cgroup"), "0::/app-graft.slice/graft-heavy-[42].scope\n")
	write(t, filepath.Join(p, fmt.Sprint(pid), "stat"), "42 (task) R 1 2 3 4 5 6 7 8 9 10 1 1 1 1 1 1 1 1 100\n")
	write(t, filepath.Join(p, fmt.Sprint(pid), "cmdline"), "task\x00")
	if err := os.Symlink(cwd, filepath.Join(p, fmt.Sprint(pid), "cwd")); err != nil {
		t.Fatal(err)
	}
	tasks, err := ParseRemote(runScript(t, root, "tasks"), t.TempDir())
	if err != nil || len(tasks) != 1 {
		t.Fatalf("snapshot = %+v, %v", tasks, err)
	}
	if tasks[0].RemoteRepo != "" {
		t.Fatalf("invalid scope caused graft-only repo search: task=%+v", tasks[0])
	}
	if _, ok := graftowner.ScopePID(tasks[0].Cgroup); ok {
		t.Fatalf("invalid nested scope recognized: %q", tasks[0].Cgroup)
	}
}

// Скрипт замера PC: без tasks потоки не обходит; cgroup — только строка v2, имя процесса с табуляцией не рвёт строку.
func TestRemoteScript(t *testing.T) {
	root := t.TempDir()
	p := filepath.Join(root, "p")
	write(t, filepath.Join(p, "stat"), "cpu  1 2 3\ncpu0 1 2 3\ncpu1 1 2 3\nprocs_running 3\n")
	write(t, filepath.Join(p, "loadavg"), "2.50 2.25 0.75 9/700 4242\n")
	write(t, filepath.Join(p, "uptime"), "7200.00 100.00\n")
	stat := "R 1 2 3 4 5 6 7 8 9 10 1200 300 15 16 17 18 19 20 1000"
	write(t, filepath.Join(p, "10", "stat"), "10 (go x) "+stat+"\n")
	write(t, filepath.Join(p, "10", "task", "1001", "stat"), "1001 (go x) R 1 2 3")
	write(t, filepath.Join(p, "10", "task", "1002", "stat"), "1002 (go x) S 1 2 3")
	write(t, filepath.Join(p, "10", "comm"), "go\tx\n")
	write(t, filepath.Join(p, "10", "cgroup"), "1:name=systemd:/old\n0::"+userSlice+"/app.slice/farm-x.0123456789abcdef.scope\n")
	write(t, filepath.Join(p, "10", "environ"), "A=1\x00CLAUDE_PID=77\x00SSH_CONNECTION=10.0.0.1 40000 10.0.0.2 22\x00")
	write(t, filepath.Join(p, "10", "io"), "rchar: 100\nwchar: 200\n")
	write(t, filepath.Join(p, "10", "cmdline"), strings.Repeat("x", 350)+"\x00"+strings.Repeat("y", 100))
	write(t, filepath.Join(p, "11", "task", "1101", "stat"), "1101 (idle) S 1 2 3")
	write(t, filepath.Join(p, "11", "comm"), "idle\n")

	tasks, err := ParseRemote(runScript(t, root, "tasks"), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	want := Task{Pid: 10, N: 1, Comm: "go x", Cgroup: userSlice + "/app.slice/farm-x.0123456789abcdef.scope", Claude: 77,
		SSH: "10.0.0.1 40000 10.0.0.2 22", Remote: &RemoteStats{Start: 1000, CPU: 15, Age: 7190 * time.Second,
			Rchar: 100, Wchar: 200, IOKnown: true, Cmdline: strings.Repeat("x", 300)}}
	if len(tasks) != 1 || !reflect.DeepEqual(tasks[0], want) {
		t.Errorf("готовые потоки:\n got %+v\nwant %+v", tasks, want)
	}

	dir := t.TempDir()
	if tasks, err := ParseRemote(runScript(t, root, "load"), dir); err != nil || tasks != nil {
		t.Errorf("без tasks потоки не обходятся: %+v, %v", tasks, err)
	}
	var s Sample
	if err := s.ReadLoad(dir); err != nil || s.Load.Avg1 != 2.5 || s.Runnable != 2 || s.Threads != 2 {
		t.Errorf("load average и готовые: %+v, %v", s, err)
	}
}

// Due только спрашивает: отметка — Sent после отправки, и не дошедшее письмо уходит на следующем замере, а не через
// repeat.
func TestDueUntilSent(t *testing.T) {
	var h Host
	at := time.Date(2026, 10, 28, 10, 0, 0, 0, time.UTC)
	h.Judge(sample(at, 30, 30, nil), byCgroup)
	if !h.Due("glint-master", at, 30*time.Minute) || !h.Due("glint-master", at.Add(time.Minute), 30*time.Minute) {
		t.Error("письмо не ушло — адресат всё ещё ждёт его")
	}
	h.Sent("glint-master", at.Add(time.Minute))
	if h.Due("glint-master", at.Add(2*time.Minute), 30*time.Minute) {
		t.Error("после отправки — не раньше repeat")
	}
}
