package transcriptrotate

import (
	"context"
	"errors"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/aiseeq/aguard/internal/testutil"
)

func TestTrashWaitsForLock(t *testing.T) {
	a := &Act{Dir: t.TempDir()}
	path := filepath.Join(a.Dir, "trash.lock")
	lock := func(ctx context.Context) error {
		unlock, err := a.lockTrash(ctx)
		if err == nil {
			unlock()
		}
		return err
	}
	testutil.WriterWaits(t, path, func() error { return lock(context.Background()) })
	testutil.HoldLock(t, path, syscall.LOCK_EX)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := lock(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("отмена: %v", err)
	}
}
