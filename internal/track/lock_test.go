package track

import (
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/aiseeq/aguard/internal/testutil"
)

func TestLockWriterBusy(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "writer.lock")
	unlock := testutil.HoldLock(t, path, syscall.LOCK_SH)
	if _, err := lockWriter(dir); err == nil || !strings.Contains(err.Error(), "уже пишет другой экземпляр") {
		t.Fatalf("занято: %v", err)
	}
	unlock()
	release, err := lockWriter(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := release(); err != nil {
		t.Fatal(err)
	}
	testutil.HoldLock(t, path, syscall.LOCK_EX|syscall.LOCK_NB)
}
