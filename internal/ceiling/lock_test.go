package ceiling

import (
	"path/filepath"
	"testing"

	"github.com/aiseeq/aguard/internal/testutil"
)

func TestStateWaitsForLock(t *testing.T) {
	dir := t.TempDir()
	path, lock := filepath.Join(dir, "unit.json"), filepath.Join(dir, ".ceiling.lock")
	testutil.WriterWaits(t, lock, func() error { return Write(path, State{}) })
	testutil.WriterWaits(t, lock, func() error { _, err := Update(path, func(*State) error { return nil }); return err })
	testutil.ReaderWaits(t, lock, func() error { _, err := Read(path); return err })
}
