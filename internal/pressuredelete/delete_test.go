package pressuredelete

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestDeleteBatchesWaitsAndRemovesEmptyDirectories(t *testing.T) {
	root := t.TempDir()
	for i := range 5 {
		if err := os.WriteFile(filepath.Join(root, string(rune('a'+i))), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Unix(0, 0)
	pressureDirty, pressurePSI := int64(10), 10.0
	var naps int
	cfg := Config{BatchFiles: 2, DirtyBytes: 5, PSIFullAvg10: 1, WaitMax: 3 * time.Second, PollInterval: time.Second,
		ReadMemInfo: func() (int64, error) { return pressureDirty, nil }, ReadPSI: func() (float64, error) { return pressurePSI, nil }, Now: func() time.Time { return now },
		Sleep: func(_ context.Context, d time.Duration) error {
			naps++
			now = now.Add(d)
			if naps == 2 {
				pressureDirty, pressurePSI = 0, 0
			}
			return nil
		},
	}
	s := Delete(context.Background(), []string{root}, cfg, nil)
	if s.Files != 5 || s.Batches != 3 || s.Waits != 2 || s.WaitLimit != 0 {
		t.Fatalf("stats = %+v", s)
	}
	if naps != 2 {
		t.Fatalf("sleep calls = %d, want 2", naps)
	}
	if _, err := os.Stat(root); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("root remains: %v", err)
	}
}

func TestDeleteWaitLimit(t *testing.T) {
	root := t.TempDir()
	for i := range 3 {
		if err := os.WriteFile(filepath.Join(root, string(rune('a'+i))), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Unix(0, 0)
	cfg := Config{BatchFiles: 1, DirtyBytes: 0, PSIFullAvg10: 0, WaitMax: 2 * time.Second, PollInterval: time.Second,
		ReadMemInfo: func() (int64, error) { return 1, nil }, ReadPSI: func() (float64, error) { return 1, nil }, Now: func() time.Time { return now }, Sleep: func(_ context.Context, d time.Duration) error { now = now.Add(d); return nil }}
	s := Delete(context.Background(), []string{root}, cfg, nil)
	if s.Waits != 2 || s.WaitLimit != 2 {
		t.Fatalf("stats = %+v", s)
	}
}

func TestDeleteWaitsUntilBothThresholdsPass(t *testing.T) {
	root := t.TempDir()
	for i := range 2 {
		if err := os.WriteFile(filepath.Join(root, string(rune('a'+i))), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	dirty, psi := int64(0), 5.0
	now := time.Unix(0, 0)
	sleeps := 0
	cfg := Config{BatchFiles: 1, DirtyBytes: 64, PSIFullAvg10: 1, WaitMax: 3 * time.Second, PollInterval: time.Second,
		ReadMemInfo: func() (int64, error) { return dirty, nil }, ReadPSI: func() (float64, error) { return psi, nil }, Now: func() time.Time { return now },
		Sleep: func(_ context.Context, d time.Duration) error {
			sleeps++
			now = now.Add(d)
			dirty = 1
			if sleeps == 2 {
				psi = 0
			}
			return nil
		}}
	s := Delete(context.Background(), []string{root}, cfg, nil)
	if s.Waits != 1 || s.WaitLimit != 0 || sleeps != 2 {
		t.Fatalf("stats=%+v sleeps=%d", s, sleeps)
	}
}

func TestDeleteCancellationStopsWaiting(t *testing.T) {
	root := t.TempDir()
	for i := range 2 {
		if err := os.WriteFile(filepath.Join(root, string(rune('a'+i))), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cfg := Config{BatchFiles: 1, DirtyBytes: 0, PSIFullAvg10: 0, WaitMax: time.Minute, PollInterval: time.Second,
		ReadMemInfo: func() (int64, error) { return 1, nil }, ReadPSI: func() (float64, error) { return 1, nil }, Sleep: func(context.Context, time.Duration) error { cancel(); return ctx.Err() }}
	s := Delete(ctx, []string{root}, cfg, nil)
	if len(s.Errors) == 0 || !errors.Is(s.Errors[0], context.Canceled) {
		t.Fatalf("errors = %v", s.Errors)
	}
	if s.Files != 1 {
		t.Fatalf("removed %d files before cancellation", s.Files)
	}
}

func TestDeleteContinuesAfterFileError(t *testing.T) {
	root := t.TempDir()
	for _, n := range []string{"a", "b", "c"} {
		if err := os.WriteFile(filepath.Join(root, n), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	bad := filepath.Join(root, "b")
	cfg := Config{BatchFiles: 2, DirtyBytes: 1 << 20, PSIFullAvg10: 1, WaitMax: time.Second, RemoveFile: func(p string) error {
		if p == bad {
			return errors.New("injected")
		}
		return os.Remove(p)
	}}
	s := Delete(context.Background(), []string{root}, cfg, nil)
	if s.Files != 2 || len(s.Errors) != 1 || s.Batches != 2 {
		t.Fatalf("stats = %+v", s)
	}
	if _, err := os.Stat(filepath.Join(root, "a")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a remains: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "c")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("c remains: %v", err)
	}
}

func TestReadPressureParsers(t *testing.T) {
	if n, err := parseDirtyWriteback("MemTotal: 1 kB\nDirty: 4 kB\nWriteback: 5 kB\n"); err != nil || n != 9*1024 {
		t.Fatalf("dirty=%d err=%v", n, err)
	}
	if n, err := parsePSIFullAvg10("some avg10=4.00 avg60=2.00 avg300=1.00 total=1\nfull avg10=0.75 avg60=0.50 avg300=0.25 total=1\n"); err != nil || n != 0.75 {
		t.Fatalf("psi=%v err=%v", n, err)
	}
}
