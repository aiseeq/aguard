package queue

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/testutil"
	"github.com/aiseeq/akit/v2/session"
)

func TestPauseWaitsForLock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "paused")
	testutil.WriterWaits(t, path+".lock", func() error {
		_, err := PauseMaster(path, session.Info{Name: "fixture-master", Pid: 42, ProcStart: "start"}, "test", time.Time{}, time.Now())
		return err
	})
}
