package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/disk"
	"github.com/aiseeq/aguard/internal/testutil"
)

func TestCommandsWaitForLock(t *testing.T) {
	a, _ := quietObservedApp(t)
	dir, at := t.TempDir(), time.Now().Truncate(time.Second)
	approvals := filepath.Join(dir, "approvals")
	testutil.WriterWaits(t, approvals+".lock", func() error {
		_, err := a.appendCodexApproval(approvals, at.Format(time.RFC3339)+"\tfixture", at, "fixture")
		return err
	})
	ran := false
	testutil.WriterWaits(t, filepath.Join(dir, ".decisions.lock"), func() error {
		return withFileLock(filepath.Join(dir, ".decisions.lock"), func() error { ran = true; return nil })
	})
	if !ran {
		t.Error("работа под замком не выполнена")
	}
	state := filepath.Join(dir, "disk", "state.json")
	if err := os.MkdirAll(filepath.Dir(state), 0o700); err != nil {
		t.Fatal(err)
	}
	testutil.WriterWaits(t, disk.RoundStatePath(state)+".lock", func() error { return a.saveDiskFrequentState(&disk.State{}, state) })
}

func TestCodexLockBusy(t *testing.T) {
	path := filepath.Join(t.TempDir(), "codex.lock")
	unlock := testutil.HoldLock(t, path, syscall.LOCK_SH)
	if _, err := codexLock(path); err == nil || !strings.Contains(err.Error(), "проход codex уже идёт в другом процессе") {
		t.Fatalf("занято: %v", err)
	}
	unlock()
	release, err := codexLock(path)
	if err != nil {
		t.Fatal(err)
	}
	release()
	testutil.HoldLock(t, path, syscall.LOCK_EX|syscall.LOCK_NB)
}

// Срок вышел — «идёт другой замер», отмена команды — её ошибка, файл замка доступен другим учёткам.
func TestBenchLock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bench.lock")
	lock := func(ctx context.Context, wait time.Duration) error {
		unlock, err := realBenchBackend{}.Lock(ctx, path, wait)
		if err == nil {
			err = unlock()
		}
		return err
	}
	testutil.WriterWaits(t, path, func() error { return lock(context.Background(), time.Minute) })
	unlock := testutil.HoldLock(t, path, syscall.LOCK_EX)
	for _, wait := range []time.Duration{0, 5 * time.Millisecond} {
		if err := lock(context.Background(), wait); err == nil || err.Error() != "идёт другой замер" {
			t.Errorf("срок %s вышел: %v", wait, err)
		}
	}
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if err := lock(canceled, time.Minute); !errors.Is(err, context.Canceled) {
		t.Errorf("команда отменена: %v", err)
	}
	expired, cancel := context.WithTimeout(context.Background(), time.Millisecond)
	defer cancel()
	if err := lock(expired, time.Minute); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("вышел срок самой команды: %v", err)
	}
	unlock()
	if err := lock(context.Background(), 0); err != nil {
		t.Errorf("замок свободен, а срок 0: %v", err)
	}
}
