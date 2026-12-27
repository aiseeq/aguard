package main

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/cllog"
)

func TestQueueRestartJournalBeforeView(t *testing.T) {
	home := t.TempDir()
	at := time.Date(2026, 12, 27, 21, 0, 0, 0, time.UTC)
	path := cllog.Path(home)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	log := cllog.Line(at.Add(-time.Minute), "fiction-master pid=123: "+cllog.Restart("session-test", "2.1.3")) +
		cllog.Line(at.Add(-30*time.Second), "other-master pid=124: "+cllog.Restart("session-other", "2.1.3")) +
		cllog.Line(at.Add(-20*time.Second), "other-master pid=124 2.1.3→2.1.3 act: готов") +
		cllog.Line(at.Add(-20*time.Second), "cancel-master pid=125: "+cllog.Restart("session-cancel", "2.1.3")) +
		cllog.Line(at.Add(-4*time.Minute), "late-master pid=126: "+cllog.Restart("session-late", "2.1.3")) +
		cllog.Line(at.Add(-10*time.Second), "cancel-master pid=125: "+cllog.Cancelled(errors.New("процесс завершился")))
	if err := os.WriteFile(path, []byte(log), 0o600); err != nil {
		t.Fatal(err)
	}
	a := &app{home: home}
	active := a.queueRestarting(at, 3*time.Minute)
	if len(active) != 1 || active["fiction-master"].IsZero() {
		t.Fatalf("активные перезапуски: %+v", active)
	}
}
