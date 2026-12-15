package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/pressuredelete"
)

func TestCleanOldPreservesNewAndForeignFiles(t *testing.T) {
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
	foreign := filepath.Join(nested, "foreign")
	for _, p := range []string{old, newer, foreign} {
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now()
	oldTime := now.Add(-48 * time.Hour)
	if err := os.Chtimes(old, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(foreign, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}
	if os.Getuid() != 0 {
		t.Skip("creating a foreign-owned fixture requires root")
	}
	if err := os.Chown(foreign, 65534, -1); err != nil {
		t.Fatalf("create foreign-owned fixture: %v", err)
	}
	foreignOwned := true
	c := cleanOld(root, now.Add(-24*time.Hour), os.Getuid())
	wantFiles := 2
	if foreignOwned {
		wantFiles = 1
	}
	if c.failed != 0 || c.files != wantFiles {
		t.Fatalf("cleaned = %+v", c)
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatalf("old file remains: %v", err)
	}
	if _, err := os.Stat(newer); err != nil {
		t.Fatalf("new file removed: %v", err)
	}
	if foreignOwned {
		if _, err := os.Stat(foreign); err != nil {
			t.Fatalf("foreign file removed: %v", err)
		}
	}
	if _, err := os.Stat(empty); !os.IsNotExist(err) {
		t.Fatalf("empty folder remains: %v", err)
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
