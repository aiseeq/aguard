package track

import (
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/record"
	"github.com/aiseeq/akit/v2/proc"
)

// sleeper — живой процесс с окружением env вне репозитория. Start возвращается, пока execve ещё не выставил окружение новой
// программы: environ в этот миг пуст или не читается (permission denied), поэтому ждём последнюю из переменных.
func sleeper(t *testing.T, env ...string) (pid int, start string) {
	t.Helper()
	cmd := exec.Command("sleep", "30")
	cmd.Dir, cmd.Env = t.TempDir(), env
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pid = cmd.Process.Pid
	t.Cleanup(func() {
		_, _ = proc.StopChild(pid, 0, func() error { return cmd.Process.Kill() })
		_ = cmd.Wait()
	})
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(time.Millisecond) {
		data, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "environ"))
		if err == nil && strings.Contains(string(data), env[len(env)-1]) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("окружение процесса не появилось: %v", err)
		}
	}
	st, err := proc.ReadStat("/proc", pid)
	if err != nil {
		t.Fatal(err)
	}
	return pid, st.Start
}

func TestRemoteScopeMemory(t *testing.T) {
	runtime := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", runtime)
	dir := filepath.Join(runtime, "systemd/transient")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	unit := filepath.Join(dir, "x.scope")
	if err := os.WriteFile(unit, []byte("[Unit]\nDescription=worker job fictional\n"), 0600); err != nil {
		t.Fatal(err)
	}
	r := newResolver(newTombs(time.Minute, slog.New(slog.DiscardHandler)), slog.New(slog.DiscardHandler))
	owner := &record.Owner{Proc: record.Proc{Cgroup: "/x.scope/x-command.scope"}}
	if got := r.remoteOwner(owner); got == nil || got.Scope != "worker job fictional" {
		t.Fatalf("nested scope: %+v", got)
	}
	if err := os.Remove(unit); err != nil {
		t.Fatal(err)
	}
	if got := r.remoteOwner(owner); got == nil || got.Scope != "worker job fictional" {
		t.Fatalf("cached scope: %+v", got)
	}
	owner.Proc.Cgroup = "/never-seen.scope"
	if got := r.remoteOwner(owner); got != nil {
		t.Fatalf("unknown scope: %+v", got)
	}
	if err := os.WriteFile(filepath.Join(dir, "y.scope"), []byte("[Unit]\nDescription=worker pc tree=/h/git/a%%b\n"), 0600); err != nil {
		t.Fatal(err)
	}
	owner.Proc.Cgroup = "/y.scope"
	if got := r.remoteOwner(owner); got == nil || got.Scope != "worker pc tree=/h/git/a%b" {
		t.Fatalf("doubled percent: %+v", got)
	}
}

// Общее соединение ssh кладёт команды разных сессий в один session-N.scope: ушедшему процессу чужой номер не достаётся,
// а в scope одной задачи признаки остаются.
func TestRemoteSharedSessionScopeIsNotRemembered(t *testing.T) {
	runtime := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", runtime)
	if err := os.MkdirAll(filepath.Join(runtime, "graft/heavy"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(runtime, "graft/heavy/graft-heavy-7.scope"), []byte("test"), 0o600); err != nil {
		t.Fatal(err)
	}
	pid, start := sleeper(t, "CLAUDE_CODE_SESSION_ID=session-of-first")
	lg := slog.New(slog.DiscardHandler)
	r := newResolver(newTombs(time.Minute, lg), lg)
	for scope, want := range map[string]string{"/user.slice/session-5.scope": "", "/user.slice/graft-heavy-7.scope": "session-of-first"} {
		first := r.remoteOwner(&record.Owner{Proc: record.Proc{Pid: pid, Start: start, Cgroup: scope}})
		if first == nil || first.SessionID != "session-of-first" {
			t.Fatalf("%s, живой: %+v", scope, first)
		}
		got := ""
		if gone := r.remoteOwner(&record.Owner{Proc: record.Proc{Pid: 99999999, Cgroup: scope}}); gone != nil {
			got = gone.SessionID
		}
		if got != want {
			t.Fatalf("%s, ушедший: сессия %q, нужна %q", scope, got, want)
		}
	}
}

// Вид работы graft пишется только по scope, чьё имя узнаёт общий разбор akit: с PID на конце.
func TestRemoteGraftKindNeedsHeavyScopeName(t *testing.T) {
	runtime := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", runtime)
	dir := filepath.Join(runtime, "graft/heavy")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	lg := slog.New(slog.DiscardHandler)
	r := newResolver(newTombs(time.Minute, lg), lg)
	for scope, want := range map[string]string{"graft-heavy-42.scope": "test", "graft-heavy-x.scope": ""} {
		if err := os.WriteFile(filepath.Join(dir, scope), []byte("test"), 0o600); err != nil {
			t.Fatal(err)
		}
		got := ""
		if o := r.remoteOwner(&record.Owner{Proc: record.Proc{Pid: 99999999, Cgroup: "/user.slice/" + scope}}); o != nil {
			got = o.GraftKind
		}
		if got != want {
			t.Errorf("%s: вид работы %q, нужен %q", scope, got, want)
		}
	}
}

func TestRemoteDisabled(t *testing.T) {
	lg := slog.New(slog.DiscardHandler)
	r := newResolver(newTombs(time.Minute, lg), lg)
	if o := r.Owner(os.Getpid(), -1); o.Remote != nil {
		t.Fatalf("ordinary tracker: %+v", o.Remote)
	}
}

func TestRemoteFromLiveAncestor(t *testing.T) {
	pid, start := sleeper(t, "CLAUDE_CODE_SESSION_ID=fictional-session", "WORKER_JOB=fictional-job")
	lg := slog.New(slog.DiscardHandler)
	r := newResolver(newTombs(time.Minute, lg), lg)
	owner := &record.Owner{Proc: record.Proc{Pid: 99999999}, Chain: []record.Link{{Pid: pid, Start: start}}}
	got := r.remoteOwner(owner)
	if got == nil || got.SessionID != "fictional-session" || got.Job != "fictional-job" {
		t.Fatalf("ancestor: %+v", got)
	}
}
