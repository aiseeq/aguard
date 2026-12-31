package testutil

import (
	"bufio"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// AgentTree — подставной клиент claude (bash под этим именем) и его команды.
type AgentTree struct {
	Client   int
	Commands []int // корни команд в порядке запуска
}

// StartAgentTree запускает подставного клиента и под ним каждую команду так, как Claude Code запускает Bash: прямой
// потомок, свой сеанс, снимок оболочки в командной строке. Команды должны завершаться сами, если тест их не остановит.
func StartAgentTree(t *testing.T, commands ...string) AgentTree {
	t.Helper()
	return StartAgentTreeOutput(t, ">/dev/null 2>&1", commands...)
}

// StartAgentTreeOutput — StartAgentTree, где вывод команд направлен перенаправлением оболочки redirect.
func StartAgentTreeOutput(t *testing.T, redirect string, commands ...string) AgentTree {
	t.Helper()
	dir := t.TempDir()
	snapshots := filepath.Join(dir, ".claude", "shell-snapshots")
	if err := os.MkdirAll(snapshots, 0o700); err != nil {
		t.Fatal(err)
	}
	snapshot := filepath.Join(snapshots, "snapshot-bash-test.sh")
	if err := os.WriteFile(snapshot, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	client := filepath.Join(dir, "claude")
	if err := os.Symlink("/bin/bash", client); err != nil {
		t.Fatal(err)
	}
	args := []string{"-c", `for c in "$@"; do setsid /bin/bash -c "$c" </dev/null ` + redirect + ` & echo $!; done; read -r _ || true`, "claude"}
	for _, c := range commands {
		args = append(args, "source "+snapshot+" 2>/dev/null || true && eval '"+strings.ReplaceAll(c, "'", `'\''`)+"' < /dev/null && pwd -P >| /dev/null")
	}
	cmd := exec.Command(client, args...)
	in, err := cmd.StdinPipe() // закрыт — клиент выходит сам
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := errors.Join(in.Close(), cmd.Wait()); err != nil {
			t.Errorf("подставной claude: %v", err)
		}
	})
	tree := AgentTree{Client: cmd.Process.Pid}
	scanner := bufio.NewScanner(out)
	for range commands {
		if !scanner.Scan() {
			t.Fatalf("подставной claude не назвал pid команды: %v", scanner.Err())
		}
		pid, err := strconv.Atoi(scanner.Text())
		if err != nil {
			t.Fatal(err)
		}
		tree.Commands = append(tree.Commands, pid)
	}
	return tree
}

// AskTree — подставные worker и codex под ним, как у `worker ask` и `worker run --fg`.
type AskTree struct {
	Worker, Codex int
	Commands      []int        // корни команд в порядке запуска
	EndCodex      func() error // codex выходит сам
}

// StartAskTree запускает worker, под ним codex, а под тем — каждую команду так, как это делает Codex: свой сеанс и
// CODEX_TOOL_CALL_ID в окружении. graceful — worker по SIGTERM завершает codex, как ask; иначе выходит один, как --fg.
func StartAskTree(t *testing.T, graceful bool, commands ...string) AskTree {
	t.Helper()
	dir := t.TempDir()
	worker, codex := filepath.Join(dir, "worker"), filepath.Join(dir, "codex")
	if err := errors.Join(os.Symlink("/bin/bash", worker), os.Symlink("/bin/bash", codex)); err != nil {
		t.Fatal(err)
	}
	trap := ""
	if graceful {
		trap = `trap 'kill "$c"; wait "$c"; exit 143' TERM; `
	}
	args := []string{"-c", trap + `"$0" -c "$@" <&0 & c=$!; wait "$c"; true`, codex,
		`echo $$; for c in "$@"; do CODEX_TOOL_CALL_ID=call_1 setsid /bin/bash -c "$c" </dev/null >/dev/null 2>&1 & echo $!; done; read -r _ || true`, "codex"}
	cmd := exec.Command(worker, append(args, commands...)...)
	in, err := cmd.StdinPipe() // закрыт — codex выходит сам
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	end := sync.OnceValue(in.Close)
	t.Cleanup(func() {
		err := errors.Join(end(), cmd.Wait())
		if exit := (*exec.ExitError)(nil); err != nil && !errors.As(err, &exit) { // остановленный worker — не сбой
			t.Errorf("подставной worker: %v", err)
		}
	})
	pids := make([]int, 0, len(commands)+1)
	for scanner := bufio.NewScanner(out); len(pids) <= len(commands); {
		if !scanner.Scan() {
			t.Fatalf("подставной codex не назвал pid: %v", scanner.Err())
		}
		pid, err := strconv.Atoi(scanner.Text())
		if err != nil {
			t.Fatal(err)
		}
		pids = append(pids, pid)
	}
	return AskTree{Worker: cmd.Process.Pid, Codex: pids[0], Commands: pids[1:], EndCodex: end}
}
