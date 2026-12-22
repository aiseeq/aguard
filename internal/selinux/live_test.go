package selinux

import (
	"os"
	"testing"
	"time"
)

// TestLiveInspect — примета команды на живом клиенте, только чтение /proc: запускать из Bash агента с
// AGUARD_LIVE_SELINUX=1. Проверяет, что версия claude или codex не сменила способ запуска команд.
func TestLiveInspect(t *testing.T) {
	if os.Getenv("AGUARD_LIVE_SELINUX") == "" {
		t.Skip("живая проверка: AGUARD_LIVE_SELINUX=1 из Bash агента")
	}
	f := &Finder{Root: "/proc", UID: os.Getuid()}
	o := f.Inspect(Denial{PID: os.Getpid(), At: time.Now()})
	if o.Command == nil {
		t.Fatalf("команда агента не найдена: %+v", o)
	}
	tree, err := f.tree(*o.Command)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.stoppable(tree); err != nil {
		t.Fatalf("команда не прошла проверку перед остановкой: %v", err)
	}
	t.Logf("unit %s, корень %+v, процессов %d, команда %.200q", o.Unit, *o.Command, len(tree), o.Line)
}
