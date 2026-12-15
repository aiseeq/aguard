package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/pressuredelete"
	"golang.org/x/sys/unix"
)

func TestCleanOldPreservesNewFiles(t *testing.T) {
	root := t.TempDir()
	nested := filepath.Join(root, "nested")
	empty := filepath.Join(root, "empty")
	if err := os.Mkdir(nested, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(empty, 0o700); err != nil {
		t.Fatal(err)
	}
	old := filepath.Join(nested, "old")
	newer := filepath.Join(root, "new")
	for _, p := range []string{old, newer} {
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now()
	oldTime := now.Add(-48 * time.Hour)
	if err := os.Chtimes(old, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}
	c := cleanOld(root, now.Add(-24*time.Hour), os.Getuid())
	if c.failed != 0 || c.files != 1 {
		t.Fatalf("cleaned = %+v", c)
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatalf("old file remains: %v", err)
	}
	if _, err := os.Stat(newer); err != nil {
		t.Fatalf("new file removed: %v", err)
	}
	if _, err := os.Stat(empty); !os.IsNotExist(err) {
		t.Fatalf("empty folder remains: %v", err)
	}
}

func TestEligibleForCleanOldChecksUIDAndAtime(t *testing.T) {
	cutoff := time.Unix(100, 0)
	old := unix.Stat_t{Uid: 17, Mode: unix.S_IFREG, Mtim: unix.Timespec{Sec: 50}, Atim: unix.Timespec{Sec: 50}}
	if !eligibleForCleanOld(&old, 17, cutoff) {
		t.Fatal("old owned regular file was rejected")
	}
	foreign := old
	foreign.Uid = 18
	if eligibleForCleanOld(&foreign, 17, cutoff) {
		t.Fatal("foreign uid file was eligible")
	}
	accessed := old
	accessed.Atim.Sec = 101
	if eligibleForCleanOld(&accessed, 17, cutoff) {
		t.Fatal("recently accessed file was eligible")
	}
}

func TestCleanOldSharesPacerAcrossRoots(t *testing.T) {
	now := time.Unix(1000, 0)
	dirty, psi := int64(2), 2.0
	cfg := pressuredelete.Config{BatchFiles: 2, DirtyBytes: 1, PSIFullAvg10: 1, WaitMax: time.Second, PollInterval: time.Second,
		Now: func() time.Time { return now }, ReadMemInfo: func() (int64, error) { return dirty, nil }, ReadPSI: func() (float64, error) { return psi, nil },
		Sleep: func(_ context.Context, d time.Duration) error { now = now.Add(d); dirty, psi = 0, 0; return nil },
	}
	pacer := pressuredelete.New(cfg)
	for range 2 {
		root := t.TempDir()
		file := filepath.Join(root, "old")
		if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		old := time.Unix(10, 0)
		if err := os.Chtimes(file, old, old); err != nil {
			t.Fatal(err)
		}
		if got := cleanOldWithPacer(context.Background(), root, time.Unix(100, 0), os.Getuid(), pacer); got.files != 1 {
			t.Fatalf("cleaned = %+v", got)
		}
	}
	pacer.Flush()
	if got := pacer.Stats(); got.Files != 2 || got.Batches != 1 || got.Waits != 1 {
		t.Fatalf("shared pacer stats = %+v", got)
	}
}

func TestCleanOldWaitCancellationCountedOnce(t *testing.T) {
	root := t.TempDir()
	for i := range 2 {
		file := filepath.Join(root, fmt.Sprintf("old-%d", i))
		if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		old := time.Unix(10, 0)
		if err := os.Chtimes(file, old, old); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cfg := pressuredelete.Config{BatchFiles: 1, DirtyBytes: 1, PSIFullAvg10: 1, WaitMax: time.Second, PollInterval: time.Second,
		ReadMemInfo: func() (int64, error) { return 2, nil }, ReadPSI: func() (float64, error) { return 2, nil },
		Sleep: func(context.Context, time.Duration) error { cancel(); return context.Canceled },
	}
	c := cleanOldWithConfig(ctx, root, time.Unix(100, 0), os.Getuid(), cfg)
	if c.failed != 1 || !errors.Is(c.first, context.Canceled) {
		t.Fatalf("cancellation count = %+v, want one error", c)
	}
}

func TestCleanOldParentSymlinkSwapStaysInsideOpenedTree(t *testing.T) {
	root, neighbor := t.TempDir(), t.TempDir()
	sub := filepath.Join(root, "sub")
	if err := os.Mkdir(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	first, second := filepath.Join(sub, "a"), filepath.Join(sub, "b")
	outside := filepath.Join(neighbor, "b")
	for _, path := range []string{first, second, outside} {
		if err := os.WriteFile(path, []byte("old"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	old := time.Now().Add(-2 * time.Hour)
	for _, path := range []string{first, second, outside} {
		if err := os.Chtimes(path, old, old); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now()
	dirty, psi := int64(10), 2.0
	swapped := false
	cfg := pressuredelete.Config{BatchFiles: 1, DirtyBytes: 1, PSIFullAvg10: 1, WaitMax: time.Second, PollInterval: time.Second,
		Now: func() time.Time { return now }, ReadMemInfo: func() (int64, error) { return dirty, nil }, ReadPSI: func() (float64, error) { return psi, nil },
		Sleep: func(_ context.Context, d time.Duration) error {
			if !swapped {
				swapped = true
				if err := os.Rename(sub, filepath.Join(root, "sub-old")); err != nil {
					return err
				}
				if err := os.Symlink(neighbor, sub); err != nil {
					return err
				}
			}
			dirty, psi = 0, 0
			now = now.Add(d)
			return nil
		},
	}
	c := cleanOldWithConfig(context.Background(), root, time.Now().Add(-time.Hour), os.Getuid(), cfg)
	if c.files != 2 || c.waits != 1 {
		t.Fatalf("cleaned=%+v", c)
	}
	if _, err := os.Stat(outside); err != nil {
		t.Fatalf("neighbor file was removed: %v", err)
	}
}

func TestCleanOldRechecksFileAfterPressureWait(t *testing.T) {
	root := t.TempDir()
	first, refreshed := filepath.Join(root, "a-old"), filepath.Join(root, "b-refresh")
	for _, path := range []string{first, refreshed} {
		if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	old := time.Now().Add(-2 * time.Hour)
	for _, path := range []string{first, refreshed} {
		if err := os.Chtimes(path, old, old); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now()
	dirty, psi := int64(10), 2.0
	cfg := pressuredelete.Config{BatchFiles: 1, DirtyBytes: 1, PSIFullAvg10: 1, WaitMax: time.Second, PollInterval: time.Second,
		Now:         func() time.Time { return now },
		ReadMemInfo: func() (int64, error) { return dirty, nil },
		ReadPSI:     func() (float64, error) { return psi, nil },
		Sleep: func(_ context.Context, d time.Duration) error {
			if err := os.Chtimes(refreshed, now, now); err != nil {
				return err
			}
			dirty, psi = 0, 0
			now = now.Add(d)
			return nil
		},
	}
	c := cleanOldWithConfig(context.Background(), root, time.Now().Add(-time.Hour), os.Getuid(), cfg)
	if c.files != 1 || c.waits != 1 {
		t.Fatalf("cleaned = %+v", c)
	}
	if _, err := os.Stat(first); !os.IsNotExist(err) {
		t.Fatalf("old file remains: %v", err)
	}
	if _, err := os.Stat(refreshed); err != nil {
		t.Fatalf("refreshed file removed: %v", err)
	}
}

func TestCleanOldStopsOnUnavailablePressureSource(t *testing.T) {
	root := t.TempDir()
	old := time.Now().Add(-48 * time.Hour)
	for _, name := range []string{"a", "b", "c"} {
		p := filepath.Join(root, name)
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, old, old); err != nil {
			t.Fatal(err)
		}
	}
	cfg := pressuredelete.Config{BatchFiles: 1, DirtyBytes: 1, PSIFullAvg10: 1, WaitMax: 0,
		ReadMemInfo: func() (int64, error) { return 0, nil },
		ReadPSI:     func() (float64, error) { return 0, errors.New("PSI unavailable") },
	}
	c := cleanOldWithConfig(context.Background(), root, time.Now().Add(-time.Hour), os.Getuid(), cfg)
	if c.files != 1 || c.failed == 0 || !errors.Is(c.first, pressuredelete.ErrPressureRead) {
		t.Fatalf("cleaned=%+v", c)
	}
	if _, err := os.Lstat(filepath.Join(root, "a")); !os.IsNotExist(err) {
		t.Fatalf("completed unlink was not preserved: %v", err)
	}
	for _, name := range []string{"b", "c"} {
		if _, err := os.Lstat(filepath.Join(root, name)); err != nil {
			t.Fatalf("continued after unavailable pressure source, %s gone: %v", name, err)
		}
	}
}

func TestRemoveOldDirsRespectsSyntheticOwner(t *testing.T) {
	root := t.TempDir()
	owned := filepath.Join(root, "owned")
	if err := os.Mkdir(owned, 0o700); err != nil {
		t.Fatal(err)
	}
	var c cleaned
	calls := 0
	removeOldDirsWith(context.Background(), []string{owned}, os.Getuid()+1, &c, func(string, int) error {
		calls++
		return nil
	})
	if calls != 0 {
		t.Fatal("attempted to remove a directory with a different uid")
	}
	if _, err := os.Lstat(owned); err != nil {
		t.Fatalf("directory with different uid was removed: %v", err)
	}
}
