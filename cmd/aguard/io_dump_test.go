package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// aguard io dump -h — справка без снимка: код 0, текст справки, ни одного вызова systemctl; лишний аргумент — отказ
// тоже без вызова; обычный вызов доходит до systemctl. systemctl в дочернем процессе — заглушка стража команд
// (internal/testutil): она пишет вызов и отвечает ошибкой, так что живой демон тест не трогает. Случаи без вызова
// наследуют страж пакета — вызов уронил бы пакет; обычному вызову дочерний процесс ставит свой страж.
func TestIODumpHelpDoesNotSignal(t *testing.T) {
	if args := os.Getenv("AGUARD_TEST_IO_DUMP_ARGS"); args != "" {
		os.Args = append([]string{"aguard"}, strings.Split(args, "\x1f")...)
		main()
		return
	}
	for _, c := range []struct {
		name   string
		args   []string
		ok     bool
		want   string
		signal bool
	}{
		{"-h", []string{"io", "dump", "-h"}, true, "Использование: aguard io dump", false},
		{"--help", []string{"io", "dump", "--help"}, true, "Использование: aguard io dump", false},
		{"лишний аргумент", []string{"io", "dump", "хвост"}, false, "лишние аргументы", false},
		{"без аргументов", []string{"io", "dump"}, false, "systemctl MainPID", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			env, tmp := os.Environ(), t.TempDir()
			if c.signal {
				env = append(withoutCommandGuardEnv(env), "TMPDIR="+tmp)
			}
			cmd := exec.Command(os.Args[0], "-test.run=^TestIODumpHelpDoesNotSignal$")
			cmd.Env = append(env, "HOME="+t.TempDir(), "AGUARD_TEST_IO_DUMP_ARGS="+strings.Join(c.args, "\x1f"))
			out, err := cmd.CombinedOutput()
			if c.ok && err != nil {
				t.Fatalf("нужен код 0, получено %v; вывод: %s", err, out)
			}
			if ee, isExit := errors.AsType[*exec.ExitError](err); !c.ok && (!isExit || ee.ExitCode() == 0) {
				t.Fatalf("нужен ненулевой код выхода, получено %v; вывод: %s", err, out)
			}
			if !strings.Contains(string(out), c.want) {
				t.Fatalf("в выводе нет %q: %s", c.want, out)
			}
			if !c.signal {
				return // вызов systemctl здесь записал бы страж пакета, и пакет упал бы
			}
			logs, err := filepath.Glob(filepath.Join(tmp, "aguard-test-commands-*", "calls.log"))
			if err != nil || len(logs) != 1 {
				t.Fatalf("журнал стража дочернего процесса: %v %v", logs, err)
			}
			calls, err := os.ReadFile(logs[0])
			if err != nil || !strings.Contains(string(calls), "systemctl --user show -p MainPID") {
				t.Fatalf("обычный вызов не дошёл до systemctl: %q %v", calls, err)
			}
		})
	}
}
