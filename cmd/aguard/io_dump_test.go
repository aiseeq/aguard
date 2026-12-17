package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// aguard io dump -h — справка без снимка: службе не уходит ни одного вызова systemctl, лишний аргумент — отказ
// тоже без сигнала. Настоящий systemctl подменён записывающим скриптом, так что живой демон тест не трогает.
func TestIODumpHelpDoesNotSignal(t *testing.T) {
	if args := os.Getenv("AGUARD_TEST_IO_DUMP_ARGS"); args != "" {
		os.Args = append([]string{"aguard"}, strings.Split(args, "\x1f")...)
		main()
		return
	}
	for _, c := range []struct {
		name string
		args []string
		want string
	}{
		{"-h", []string{"io", "dump", "-h"}, "help requested"},
		{"--help", []string{"io", "dump", "--help"}, "help requested"},
		{"лишний аргумент", []string{"io", "dump", "хвост"}, "лишние аргументы"},
	} {
		t.Run(c.name, func(t *testing.T) {
			home, bin := t.TempDir(), t.TempDir()
			calls := filepath.Join(bin, "calls")
			script := "#!/bin/sh\necho \"$@\" >> " + calls + "\nexit 1\n"
			if err := os.WriteFile(filepath.Join(bin, "systemctl"), []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command(os.Args[0], "-test.run=^TestIODumpHelpDoesNotSignal$")
			cmd.Env = append(os.Environ(), "HOME="+home, "PATH="+bin, "AGUARD_TEST_IO_DUMP_ARGS="+strings.Join(c.args, "\x1f"))
			out, err := cmd.CombinedOutput()
			if ee, ok := errors.AsType[*exec.ExitError](err); !ok || ee.ExitCode() == 0 {
				t.Fatalf("нужен ненулевой код выхода, получено %v; вывод: %s", err, out)
			}
			if !strings.Contains(string(out), c.want) {
				t.Fatalf("в выводе нет %q: %s", c.want, out)
			}
			if got, err := os.ReadFile(calls); err == nil {
				t.Fatalf("systemctl вызван: %s", got)
			} else if !errors.Is(err, os.ErrNotExist) {
				t.Fatal(err)
			}
		})
	}
}
