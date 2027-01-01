package cpuwatch

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/graftowner"
	"github.com/aiseeq/aguard/internal/testutil"
	"github.com/aiseeq/akit/v2/sessionname"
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
	runtimeDir := filepath.Join(root, "runtime")
	if err := os.MkdirAll(filepath.Join(runtimeDir, "graft", "heavy"), 0o700); err != nil {
		t.Fatal(err)
	}
	cmd.Env = append(os.Environ(), "XDG_RUNTIME_DIR="+runtimeDir, "PATH="+testutil.FakeCommand(t, "graft", `echo '{"waits":[]}'`))
	cmd.Env = append(cmd.Env, extra...)
	script := strings.ReplaceAll(RemoteScript, "/proc/", "./p/")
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
	for _, name := range []string{"quiet-until", "half-until"} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			home := filepath.Join(root, "home")
			state := filepath.Join(root, "state")
			write(t, filepath.Join(root, "p", "stat"), "cpu 1 0 0 1 0 0 0 0 0 0\nprocs_running 1\nprocs_blocked 0\n")
			write(t, filepath.Join(root, "p", "loadavg"), "11.00 0 0 1/2 1\n")
			path, blocked := filepath.Join(state, "akit", name), filepath.Join(state, "akit")
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte("2026-12-18T00:00:00Z\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if name == "half-until" {
				// quiet-until проверяется первым в том же каталоге.
				blocked = path
			}
			if err := os.Chmod(blocked, 0); err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := os.Chmod(blocked, 0o700); err != nil {
					t.Errorf("restore fixture permissions: %v", err)
				}
			}()
			extra := []string{"HOME=" + home, "XDG_STATE_HOME=" + state}
			raw := runScriptEnv(t, root, "load", extra)
			sample, err := ParseRemote(raw, time.Now())
			if err != nil {
				t.Fatal(err)
			}
			if sample.UnderloadErr == nil || !strings.Contains(sample.UnderloadErr.Error(), name) {
				t.Fatalf("want read failure for %s, got %v", name, sample.UnderloadErr)
			}
		})
	}
}

// На машине с cgroup v1 рядом с v2 область ждущего — в строке 0::, где бы та ни стояла.
func TestRemoteScriptFindsWaitingScopeInAnyCgroupLine(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "p", "stat"), "cpu 1 0 0 1 0 0 0 0 0 0\nprocs_running 1\n")
	write(t, filepath.Join(root, "p", "loadavg"), "1.00 0 0 1/2 1\n")
	write(t, filepath.Join(root, "p", "41", "cgroup"), "2:cpu:/batch\n0::/app/graft-heavy-42.scope\n")
	write(t, filepath.Join(root, "p", "43", "cgroup"), "0::/app/graft-heavy-42.scope\n2:cpu:/batch\n")
	write(t, filepath.Join(root, "runtime", "systemd", "transient", "graft-heavy-42.scope"), "[Unit]\nDescription=worker pc tree=/x\n")
	graft := testutil.FakeCommand(t, "graft", `echo '{"waits":[{"pid":41},{"pid":43},{"pid":44}]}'`)
	raw := string(runScriptEnv(t, root, "load", []string{"HOME=" + root, "PATH=" + graft}))
	_, rest, _ := strings.Cut(raw, "\nqueue\tOK\t")
	encoded, _, ok := strings.Cut(rest, "\n")
	answer, err := base64.StdEncoding.DecodeString(encoded)
	if !ok || err != nil {
		t.Fatalf("нет очереди: %v\n%s", err, raw)
	}
	const want = `{"waits": [{"pid": 41, "scope": "worker pc tree=/x"}, {"pid": 43, "scope": "worker pc tree=/x"}, {"pid": 44, "scope": ""}], "now": "`
	if !strings.HasPrefix(string(answer), want) {
		t.Fatalf("очередь:\n%s\nнужно:\n%s", answer, want)
	}
}

func TestRemoteScriptFramesAkitContents(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "home")
	state := filepath.Join(root, "state")
	if err := os.MkdirAll(filepath.Join(state, "akit"), 0o700); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(state, "akit", "quiet-until"), "2026-12-18T00:00:00Z\n##tasks\n")
	var stat strings.Builder
	stat.WriteString("cpu 1 0 0 1 0 0 0 0 0 0\n")
	for i := range 32 {
		fmt.Fprintf(&stat, "cpu%d 1 0 0 1 0 0 0 0 0 0\n", i)
	}
	stat.WriteString("procs_running 1\nprocs_blocked 0\n")
	write(t, filepath.Join(root, "p", "stat"), stat.String())
	write(t, filepath.Join(root, "p", "loadavg"), "49.00 0 0 1/2 1\n")
	raw := runScriptEnv(t, root, "load", []string{"HOME=" + home, "XDG_STATE_HOME=" + state})
	sample, err := ParseRemote(raw, time.Now())
	if err == nil {
		sample.OverloadRatio = DefaultOverloadRatio
	}
	if err != nil {
		t.Fatalf("marker in akit file broke overload parsing: %v", err)
	}
	if len(sample.Tasks) != 0 || !sample.Over() {
		t.Fatalf("forged tasks or lost Over: %+v", sample)
	}
	if sample.UnderloadErr == nil || !strings.Contains(sample.UnderloadErr.Error(), "quiet") {
		t.Fatalf("framed quiet-until: %+v", sample)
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
		write(t, filepath.Join(p, pid, "task", pid, "stat"), pid+" (lines.test) R 1 2 3 4 5 6 7 8 9 10 11 12 13 14 15 16 17 18 19")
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
	sample, err := ParseRemote(runScript(t, root, "tasks"), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	parsed := sample.Tasks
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
	home := t.TempDir()
	pid, scope, cwd := "429523", "graft-heavy-429523.scope", filepath.Join(home, "git/sc2go/bot/lines")
	write(t, filepath.Join(p, pid, "task", pid, "stat"), pid+" (lines.test) R 1 2 3 4 5 6 7 8 9 10 11 12 13 14 15 16 17 18 19")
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
	sample, err := ParseRemote(runScript(t, root, "tasks"), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	parsed := sample.Tasks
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
	raw.WriteString("##stat\ncpu 1\nprocs_running 1\n##loadavg\n36.50 1 1 5/5 1\n##tasks\n")
	for i, pid := range []int{429523, 510394, 849355, 662829, 612038} {
		fmt.Fprintf(&raw, "1\t%d\tlines.test\t/…/graft-heavy-%d.scope/child\t\t\t100\t3\t60\t\t\tlines.test\t/home/aisee/sc2/gotest/s%d/sc2go/bot/lines\taisee:exec:env\tsc2go\t\n", pid, pid, i+2)
	}
	raw.WriteString("##end\n")
	sample, err := ParseRemote([]byte(raw.String()), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	tasks := sample.Tasks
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
		{Cgroup: "/app-graft.slice/graft-heavy-12.scope", Cwd: "/home/aisee/git/sc2demu", RemoteRoot: "/home/aisee/git/sc2demu"},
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
	home := t.TempDir()
	for _, item := range []struct{ pid, cgroup, cwd string }{
		{"41", "/app-graft.slice/graft-heavy-41.scope", home + "/git/bad\nname"},
		{"42", "/app-graft.slice/graft-heavy-42.scope", home + "/git/sc2go"},
	} {
		write(t, filepath.Join(p, item.pid, "task", item.pid, "stat"), item.pid+" (task) R 1 2 3 4 5 6 7 8 9 10 11 12 13 14 15 16 17 18 19")
		write(t, filepath.Join(p, item.pid, "comm"), "task\n")
		write(t, filepath.Join(p, item.pid, "cgroup"), "0::"+item.cgroup+"\n")
		write(t, filepath.Join(p, item.pid, "stat"), item.pid+" (task) R 1 2 3 4 5 6 7 8 9 10 1 1 1 1 1 1 1 1 100\n")
		write(t, filepath.Join(p, item.pid, "cmdline"), "task\x00")
		if err := os.Symlink(item.cwd, filepath.Join(p, item.pid, "cwd")); err != nil {
			t.Fatal(err)
		}
	}
	sample, err := ParseRemote(runScript(t, root, "tasks"), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	tasks := sample.Tasks
	if len(tasks) != 2 {
		t.Fatalf("snapshot with LF cwd: tasks=%+v err=%v", tasks, err)
	}
	if tasks[0].Cwd != home+"/git/bad name" || tasks[1].Pid != 42 {
		t.Fatalf("sanitized task rows: %+v", tasks)
	}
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
				write(t, filepath.Join(p, "loadavg"), fmt.Sprintf("49.50 1 1 %d/32 1\n", runnable))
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
						write(t, filepath.Join(p, fmt.Sprint(pid), "task", fmt.Sprint(pid+tid), "stat"), fmt.Sprintf("%d (lines.test) R 1 2 3 4 5 6 7 8 9 10 11 12 13 14 15 16 17 18 19\n", pid+tid))
					}
					write(t, filepath.Join(p, fmt.Sprint(pid), "comm"), "lines.test\n")
					write(t, filepath.Join(p, fmt.Sprint(pid), "cgroup"), "0::"+cgroup+"\n")
					write(t, filepath.Join(p, fmt.Sprint(pid), "stat"), fmt.Sprintf("%d (lines.test) R 1 2 3 4 5 6 7 8 9 10 1200 300 15 16 17 18 19 20 1000\n", pid))
					write(t, filepath.Join(p, fmt.Sprint(pid), "cmdline"), "lines.test\x00")
					if err := os.Symlink(cwd, filepath.Join(p, fmt.Sprint(pid), "cwd")); err != nil {
						t.Fatal(err)
					}
				}
				// 24 чужих потока. Доля считается по потокам, а каждый процесс стоит скрипту десятков запусков утилит, поэтому
				// по процессу на поток — в одном случае (снимок из 29 процессов доходит целиком), в остальных процессов два.
				idle := []int{23, 1}
				if withKind && runnable == 8 {
					idle = slices.Repeat([]int{1}, 24)
				}
				for i, threads := range idle {
					pid := 700001 + 100*i
					base := filepath.Join(p, fmt.Sprint(pid))
					for tid := pid; tid < pid+threads; tid++ {
						write(t, filepath.Join(base, "task", fmt.Sprint(tid), "stat"), fmt.Sprintf("%d (idle) R 1 2 3 4 5 6 7 8 9 10 11 12 13 14 15 16 17 18 19\n", tid))
					}
					write(t, filepath.Join(base, "comm"), "idle\n")
					write(t, filepath.Join(base, "cgroup"), "0::/system.slice/unowned.service\n")
					write(t, filepath.Join(base, "stat"), fmt.Sprintf("%d (idle) R 1 2 3 4 5 6 7 8 9 10 1200 300 15 16 17 18 19 20 1000\n", pid))
					write(t, filepath.Join(base, "cmdline"), "idle\x00")
				}
				sampleData, err := ParseRemote(runScript(t, root, "tasks"), time.Now())
				if err != nil {
					t.Fatal(err)
				}
				sampleData.OverloadRatio = DefaultOverloadRatio
				tasks := sampleData.Tasks
				if want := 5 + len(idle); len(tasks) != want {
					t.Fatalf("parsed %d task rows, want %d", len(tasks), want)
				}
				threads := 0
				for _, task := range tasks {
					threads += task.N
				}
				if threads != 24+runnable {
					t.Fatalf("потоков в снимке %d, want %d", threads, 24+runnable)
				}
				for _, task := range tasks {
					if task.Comm == "lines.test" {
						if want := strings.TrimSuffix(task.Cwd, "/bot/lines"); task.RemoteRoot != want || filepath.Base(want) != "sc2go" {
							t.Errorf("15th field root for pid %d = %q", task.Pid, task.RemoteRoot)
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
				resolver := &Resolver{Home: home, MasterForRepo: func(dir string) (string, error) { return sessionname.For(dir, home, table), nil }}
				verdict := (&Host{}).Judge(sampleData, resolver.RemoteOwner)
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
	r := &Resolver{Home: home, MasterForRepo: func(dir string) (string, error) { return sessionname.For(dir, home, table), nil }}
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
	unknown := Task{Cgroup: "/app-graft.slice/graft-heavy-42.scope", GraftKind: "unknown:exec:env", RemoteRoot: "/home/aisee/git/unknown", SSH: "10.0.0.1 40000 10.0.0.2 22"}
	if got := r.RemoteOwner(&unknown); got.Master != "shop-master" || got.Kind != KindSession {
		t.Fatalf("unknown repo SSH fallback = %+v", got)
	}
}

func TestRemoteGraftHeavyInheritsSingleOwnerWithinScope(t *testing.T) {
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, "git", "sc2go"), 0o700); err != nil {
		t.Fatal(err)
	}
	r := &Resolver{Home: home, MasterForRepo: func(string) (string, error) { return "sc2go-master", nil }}
	tasks := []Task{
		{Pid: 101, N: 1, Comm: "compile", Cgroup: "/app-graft.slice/graft-heavy-42.scope/child"},
		{Pid: 102, N: 1, Comm: "lines.test", Cgroup: "/app-graft.slice/graft-heavy-42.scope/child", RemoteRoot: "/home/aisee/git/sc2go"},
		{Pid: 105, N: 1, Comm: "linker", Cgroup: "/app-graft.slice/graft-heavy-42.scope/child", RemoteRoot: "/home/aisee/git/sc2go"},
	}
	loads := Owners(tasks, r.RemoteOwnerFor(tasks))
	var total int
	for _, load := range loads {
		total += load.N
	}
	if len(loads) != 2 || total != 3 {
		t.Fatalf("inherited scope owner: %+v", loads)
	}
	if got := r.RemoteOwnerFor(tasks)(&tasks[2]); got.Master != "sc2go-master" || got.Label != "linker" {
		t.Fatalf("established same-master owner was overwritten: %+v", got)
	}

	unknown := []Task{
		{Pid: 103, N: 1, Comm: "compile", Cgroup: "/user.slice/app-graft.slice/graft-heavy-43.scope/child"},
		{Pid: 104, N: 1, Comm: "unknown", Cgroup: "/user.slice/app-graft.slice/graft-heavy-43.scope/child"},
	}
	loads = Owners(unknown, r.RemoteOwnerFor(unknown))
	if len(loads) != 1 || loads[0].Owner.Master != "" || loads[0].Owner.Kind != KindOther || loads[0].N != 2 {
		t.Fatalf("unresolved scope acquired an owner: %+v", loads)
	}
}

func TestRemoteGraftHeavyDoesNotInheritAcrossDifferentMasters(t *testing.T) {
	home := t.TempDir()
	for _, repo := range []string{"sc2go", "sc2demu"} {
		if err := os.MkdirAll(filepath.Join(home, "git", repo), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	r := &Resolver{Home: home, MasterForRepo: func(dir string) (string, error) {
		if filepath.Base(dir) == "sc2go" {
			return "sc2go-master", nil
		}
		return "sc2demu-master", nil
	}}
	tasks := []Task{
		{Pid: 111, N: 1, Comm: "compile", Cgroup: "/user.slice/app-graft.slice/graft-heavy-44.scope/child"},
		{Pid: 112, N: 1, Comm: "lines.test", Cgroup: "/user.slice/app-graft.slice/graft-heavy-44.scope/child", RemoteRoot: "/home/aisee/git/sc2go"},
		{Pid: 113, N: 1, Comm: "demu.test", Cgroup: "/user.slice/app-graft.slice/graft-heavy-44.scope/child", RemoteRoot: "/home/aisee/git/sc2demu"},
	}
	loads := Owners(tasks, r.RemoteOwnerFor(tasks))
	if len(loads) != 3 {
		t.Fatalf("ambiguous scope unexpectedly merged: %+v", loads)
	}
	if got := r.RemoteOwnerFor(tasks)(&tasks[0]); got.Master != "" {
		t.Fatalf("unresolved process inherited in ambiguous scope: %+v", got)
	}
}

func TestRemoteWorkerScopesUseLiveJobsByNameOrID(t *testing.T) {
	root, jobsDir := t.TempDir(), t.TempDir()
	units := filepath.Join(root, "agents.slice")
	unit := "worker-job-1218-0721-frontier-tort3"
	for _, liveUnit := range []string{unit + ".service", "worker-job-1218-0721-other.service", "worker-job-1218-0721-cache.service"} {
		if err := os.MkdirAll(filepath.Join(units, liveUnit), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	write(t, filepath.Join(jobsDir, "1218-0721-frontier-tort3", "job.json"),
		`{"id":"1218-0721-frontier-tort3","dir":"/home/aisee/run/w-frontier-tort3","task":"w-frontier-tort3","master":"sc2demu-master","unit":"`+unit+`"}`)
	write(t, filepath.Join(jobsDir, "1218-0721-other", "job.json"),
		`{"id":"1218-0721-other","dir":"/home/aisee","task":"unrelated-job","master":"sc2demu-master","unit":"worker-job-1218-0721-other"}`)
	write(t, filepath.Join(jobsDir, "1218-0721-cache", "job.json"),
		`{"id":"1218-0721-cache","dir":"/home/aisee/.cache/worktrees/sc2demu","task":"cache-task","master":"sc2demu-master","unit":"worker-job-1218-0721-cache"}`)
	r := &Resolver{Jobs: &Jobs{Dir: jobsDir, Units: []string{units}}}
	liveJobs, err := r.Jobs.LiveJobs()
	if err != nil || len(liveJobs) != 3 {
		t.Fatalf("live worker jobs = %+v, err=%v", liveJobs, err)
	}
	for _, task := range []Task{
		{Cgroup: "/user.slice/worker-w-frontier-tort3.793059c332a544f5-command.scope"},
		{Cgroup: "/user.slice/worker-ssh-45823bab-a16b-4c00-98c4-c3ab7ef04d1b.scope", RemoteJobID: "1218-0721-frontier-tort3", Cwd: "/home/aisee/sc2/gotest/sN/sc2go"},
	} {
		if got := r.RemoteOwner(&task); got.Master != "sc2demu-master" || got.Kind != KindWorker || got.Label != "w-frontier-tort3" {
			t.Errorf("RemoteOwner(%+v) = %+v", task, got)
		}
	}
	cacheTask := Task{Cgroup: "/user.slice/worker-ssh-6ed8b234-3f6b-4c78-8f3c-8f9d29f0458b.scope", RemoteJobID: "1218-0721-cache", Cwd: "/home/aisee/.cache/worktrees/sc2demu/pkg"}
	if got := r.RemoteOwner(&cacheTask); got.Master != "sc2demu-master" || got.Label != "cache-task" {
		t.Fatalf("exact job id did not resolve: %+v", got)
	}
	unknownID := Task{Cgroup: "/user.slice/worker-ssh-6ed8b234-3f6b-4c00-98c4-c3ab7ef04d1b.scope", RemoteJobID: "1218-0721-unknown", Cwd: "/home/aisee/run/w-frontier-tort3/sc2demu"}
	if got := r.RemoteOwner(&unknownID); got.Master != "" {
		t.Fatalf("unknown worker job id acquired a foreign master: %+v", got)
	}
	noID := Task{Cgroup: "/user.slice/worker-ssh-1193f106-1c13-4cf8-9bc5-3c2b5085dc93.scope", Cwd: "/home/aisee/sc2go"}
	if got := r.RemoteOwner(&noID); got.Master != "" {
		t.Fatalf("Dir=/home/aisee acquired a foreign worker process: %+v", got)
	}
	// Имя дерева совпало с живым чужим заданием, а номер в Description — другой, уже законченный: мастер — по номеру.
	write(t, filepath.Join(jobsDir, "1217-0900-w-frontier-tort3", "job.json"),
		`{"id":"1217-0900-w-frontier-tort3","dir":"/home/aisee/old/w-frontier-tort3","task":"old-tort3","master":"old-master","unit":"worker-job-1217-0900-w-frontier-tort3"}`)
	for _, scope := range []string{"worker-w-frontier-tort3.793059c332a544f5.scope", "worker-w-frontier-tort3.793059c332a544f5-command.scope"} {
		ended := Task{Cgroup: "/user.slice/" + scope, RemoteJobID: "1217-0900-w-frontier-tort3"}
		if got := r.RemoteOwner(&ended); got.Master != "old-master" || got.Label != "old-tort3" {
			t.Fatalf("ended job took the master of a live job with the same tree name: %+v", got)
		}
	}
	wrongTree := Task{Cgroup: "/user.slice/worker-not-a-task.793059c332a544f5.scope", Cwd: "/home/aisee/.cache/worktrees/sc2demu/pkg"}
	if got := r.RemoteOwner(&wrongTree); got.Master != "" {
		t.Fatalf("worker tree scope acquired a cwd-derived master: %+v", got)
	}
}

// Разовый `worker pc` без номера задания называет дерево: хозяин — задание именно этого дерева, иначе мастер проекта.
func TestRemoteTreeNamesOwner(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "home", "alice")
	const id = "1218-0721-run"
	unit := "worker-job-" + id
	if err := os.MkdirAll(filepath.Join(root, "units", unit+".service"), 0o700); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(root, "jobs", id, "job.json"),
		`{"id":"`+id+`","dir":"`+filepath.Join(home, ".cache/worktrees/shop/run")+`","task":"fix","master":"lead","unit":"`+unit+`"}`)
	r := &Resolver{Home: home, Jobs: &Jobs{Dir: filepath.Join(root, "jobs"), Units: []string{filepath.Join(root, "units")}},
		MasterForRepo: func(repo string) (string, error) { return filepath.Base(repo) + "-master", nil }}
	for _, dir := range []string{"git/shop", "git/demo"} {
		if err := os.MkdirAll(filepath.Join(home, dir), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for tree, want := range map[string]Owner{
		filepath.Join(home, ".cache/worktrees/shop/run"):    {Master: "lead", Kind: KindWorker, Label: "fix"},
		filepath.Join(home, ".cache/worktrees/demo/run"):    {Master: "demo-master", Kind: KindOther, Label: "worker pc run"},
		"/tmp/claude-tmp/graft-merge-1/run":                 {Kind: KindWorker, Label: "worker-run.793059c332a544f5-command.scope"},
		filepath.Join(home, ".cache/worktrees/nowhere/run"): {Kind: KindWorker, Label: "worker-run.793059c332a544f5-command.scope"},
	} {
		task := Task{Cgroup: "/user.slice/worker-run.793059c332a544f5-command.scope", RemoteTree: tree}
		if got := r.RemoteOwner(&task); got != want {
			t.Errorf("%s: %+v, ожидалось %+v", tree, got, want)
		}
	}
	if len(r.errs) > 0 {
		t.Fatal(r.errs)
	}
}

func TestRemoteScriptReadsOnlyExactWorkerDescription(t *testing.T) {
	root := t.TempDir()
	p := filepath.Join(root, "p")
	runtimeDir := filepath.Join(root, "runtime")
	goodScope := "worker-ssh-12345678-1234-1234-1234-123456789abc.scope"
	badScope := "worker-ssh-abcdefab-1234-1234-1234-123456789abc.scope"
	wrongDescriptionScope := "worker-ssh-badc0ffe-1234-1234-1234-123456789abc.scope"
	for i, tc := range []struct{ scope, description string }{
		{goodScope, "Description=worker job 1215-1623-w-explicit-defense ssh\n"},
		{badScope, "Description=worker job 1215-1623-w-explicit-defense ssh\nDescription=untrusted junk\n"},
		{wrongDescriptionScope, "Description=not a worker task\n"},
		{"worker-w-frontier-tort3.793059c332a544f5.scope", "[Unit]\nDescription=worker job 1215-1548-w-frontier-tort3\n\n[Scope]\n"},
		{"worker-w-frontier-tort3.793059c332a544f5-command.scope", "Description=worker job 1215-1548-w-frontier-tort3 command\n"},
		{"worker-aguard.41c8bad4ec6c421a.scope", "Description=worker pc\n"},
		{"worker-aguard.41c8bad4ec6c421b-command.scope", "Description=worker pc tree=/home/aisee/git/aguard command\n"},
	} {
		pid := 51 + i
		write(t, filepath.Join(p, fmt.Sprint(pid), "task", fmt.Sprint(pid), "stat"), fmt.Sprintf("%d (worker) R 1 2 3 4 5 6 7 8 9 10 11 12 13 14 15 16 17 18 19\n", pid))
		write(t, filepath.Join(p, fmt.Sprint(pid), "comm"), "worker\n")
		write(t, filepath.Join(p, fmt.Sprint(pid), "cgroup"), "0::/user.slice/"+tc.scope+"\n")
		write(t, filepath.Join(p, fmt.Sprint(pid), "stat"), fmt.Sprintf("%d (worker) R 1 2 3 4 5 6 7 8 9 10 1 1 1 1 1 1 1 1 100\n", pid))
		write(t, filepath.Join(p, fmt.Sprint(pid), "cmdline"), "worker\x00")
		write(t, filepath.Join(runtimeDir, "systemd", "transient", tc.scope), tc.description)
	}
	write(t, filepath.Join(p, "stat"), "cpu 1\ncpu0 1\nprocs_running 2\n")
	write(t, filepath.Join(p, "loadavg"), "1 1 1 1/1 1\n")
	write(t, filepath.Join(p, "uptime"), "100 0\n")
	sample, err := ParseRemote(runScript(t, root, "tasks"), time.Now())
	if err != nil {
		t.Fatalf("noisy worker description broke snapshot parsing: %v", err)
	}
	var ids, trees []string
	for _, task := range sample.Tasks {
		ids = append(ids, task.RemoteJobID)
		trees = append(trees, task.RemoteTree)
	}
	want := []string{"1215-1623-w-explicit-defense", "", "", "1215-1548-w-frontier-tort3", "1215-1548-w-frontier-tort3", "", ""}
	if !slices.Equal(ids, want) {
		t.Fatalf("worker job ids from transient descriptions: %q, want %q", ids, want)
	}
	if want := []string{"", "", "", "", "", "", "/home/aisee/git/aguard"}; !slices.Equal(trees, want) {
		t.Fatalf("деревья из подписей worker pc: %q, ожидались %q", trees, want)
	}
}

func TestRemoteGraftHeavyProjectRepoTrimsTrailingNewlineFromCwd(t *testing.T) {
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, "git", "sc2go"), 0o700); err != nil {
		t.Fatal(err)
	}
	r := &Resolver{Home: home, MasterForRepo: func(string) (string, error) { return "sc2go-master", nil }}
	task := Task{Cgroup: "/app-graft.slice/graft-heavy-45.scope", Cwd: filepath.Join(home, "git/sc2go") + "\n"}
	if got := r.RemoteOwner(&task); got.Master != "sc2go-master" {
		t.Fatalf("trailing newline in cwd prevented repo attribution: %+v", got)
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
	row := "1\t7\tname##end\t/app-graft.slice/graft-heavy-7.scope\t\t\t1\t0\t1\t\t\tcmd\t\t\tname##end\t\n"
	full := []byte("##stat\ncpu 1\nprocs_running 1\n##loadavg\n1 1 1 1/1 1\n##tasks\n" + row + "##end\n")
	sample, err := ParseRemote(full, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	tasks := sample.Tasks
	if len(tasks) != 1 || tasks[0].RemoteRoot != "name##end" {
		t.Fatalf("embedded marker row = %+v, %v", tasks, err)
	}
	if _, err := ParseRemote(bytes.TrimSuffix(full, []byte("##end\n")), time.Now()); err == nil {
		t.Fatal("truncated snapshot without standalone final marker was accepted")
	}
}

func TestRemoteScriptFindsGitRootBeforeSanitizingTab(t *testing.T) {
	root := t.TempDir()
	p := filepath.Join(root, "p")
	cwd := filepath.Join(root, "tab\tparent", "sc2go", "bot")
	for _, repo := range []string{filepath.Join(cwd, ".."), root} { // .git выше — чужой: имя даёт ближайший репозиторий
		if err := os.MkdirAll(filepath.Join(repo, ".git"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(cwd, 0o700); err != nil {
		t.Fatal(err)
	}
	pid, scope := 41, "graft-heavy-41.scope"
	write(t, filepath.Join(p, "stat"), "cpu 1\ncpu0 1\nprocs_running 1\n")
	write(t, filepath.Join(p, "loadavg"), "1 1 1 1/1 1\n")
	write(t, filepath.Join(p, "uptime"), "100 0\n")
	write(t, filepath.Join(p, fmt.Sprint(pid), "task", fmt.Sprint(pid), "stat"), "41 (task) R 1 2 3 4 5 6 7 8 9 10 11 12 13 14 15 16 17 18 19\n")
	write(t, filepath.Join(p, fmt.Sprint(pid), "comm"), "task\n")
	write(t, filepath.Join(p, fmt.Sprint(pid), "cgroup"), "0::/app-graft.slice/"+scope+"\n")
	write(t, filepath.Join(p, fmt.Sprint(pid), "stat"), "41 (task) R 1 2 3 4 5 6 7 8 9 10 1 1 1 1 1 1 1 1 100\n")
	write(t, filepath.Join(p, fmt.Sprint(pid), "cmdline"), "task\x00")
	if err := os.Symlink(cwd, filepath.Join(p, fmt.Sprint(pid), "cwd")); err != nil {
		t.Fatal(err)
	}
	sample, err := ParseRemote(runScript(t, root, "tasks"), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	tasks := sample.Tasks
	if len(tasks) != 1 || tasks[0].RemoteRoot != filepath.Join(root, "tab parent", "sc2go") || !strings.Contains(tasks[0].Cwd, "tab parent") {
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
	write(t, filepath.Join(p, fmt.Sprint(pid), "task", fmt.Sprint(pid), "stat"), "42 (task) R 1 2 3 4 5 6 7 8 9 10 11 12 13 14 15 16 17 18 19\n")
	write(t, filepath.Join(p, fmt.Sprint(pid), "comm"), "task\n")
	write(t, filepath.Join(p, fmt.Sprint(pid), "cgroup"), "0::/app-graft.slice/graft-heavy-[42].scope\n")
	write(t, filepath.Join(p, fmt.Sprint(pid), "stat"), "42 (task) R 1 2 3 4 5 6 7 8 9 10 1 1 1 1 1 1 1 1 100\n")
	write(t, filepath.Join(p, fmt.Sprint(pid), "cmdline"), "task\x00")
	if err := os.Symlink(cwd, filepath.Join(p, fmt.Sprint(pid), "cwd")); err != nil {
		t.Fatal(err)
	}
	sample, err := ParseRemote(runScript(t, root, "tasks"), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	tasks := sample.Tasks
	if len(tasks) != 1 {
		t.Fatalf("snapshot = %+v, %v", tasks, err)
	}
	if tasks[0].RemoteRoot != "" {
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
	write(t, filepath.Join(p, "10", "task", "1001", "stat"), "1001 (go x) R 1 2 3 4 5 6 7 8 9 10 11 12 13 14 15 16 17 18 19")
	write(t, filepath.Join(p, "10", "task", "1002", "stat"), "1002 (go x) S 1 2 3 4 5 6 7 8 9 10 11 12 13 14 15 16 17 18 19")
	write(t, filepath.Join(p, "10", "comm"), "go\tx\n")
	write(t, filepath.Join(p, "10", "cgroup"), "1:name=systemd:/old\n0::"+userSlice+"/app.slice/farm-x.0123456789abcdef.scope\n")
	write(t, filepath.Join(p, "10", "environ"), "A=1\x00CLAUDE_PID=77\x00SSH_CONNECTION=10.0.0.1 40000 10.0.0.2 22\x00")
	write(t, filepath.Join(p, "10", "io"), "rchar: 100\nwchar: 200\n")
	write(t, filepath.Join(p, "10", "cmdline"), strings.Repeat("x", 350)+"\x00"+strings.Repeat("y", 100))
	write(t, filepath.Join(p, "11", "task", "1101", "stat"), "1101 (idle) S 1 2 3 4 5 6 7 8 9 10 11 12 13 14 15 16 17 18 19")
	write(t, filepath.Join(p, "11", "comm"), "idle\n")

	sample, err := ParseRemote(runScript(t, root, "tasks"), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	tasks := sample.Tasks
	want := Task{Pid: 10, N: 1, Comm: "go x", Cgroup: userSlice + "/app.slice/farm-x.0123456789abcdef.scope", Claude: 77,
		SSH: "10.0.0.1 40000 10.0.0.2 22", Remote: &RemoteStats{Start: 1000, CPU: 15, Age: 7190 * time.Second,
			Rchar: 100, Wchar: 200, IOKnown: true, Cmdline: strings.Repeat("x", 300)}}
	if len(tasks) != 1 || !reflect.DeepEqual(tasks[0], want) {
		t.Errorf("готовые потоки:\n got %+v\nwant %+v", tasks, want)
	}

	s, err := ParseRemote(runScript(t, root, "load"), time.Now())
	if err != nil || s.Tasks != nil || s.Load.Avg1 != 2.5 || s.Runnable != 2 || s.Threads != 2 {
		t.Errorf("без tasks: %+v, %v", s, err)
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
		t.Error("после отправки — повторов в одном эпизоде нет")
	}
}
