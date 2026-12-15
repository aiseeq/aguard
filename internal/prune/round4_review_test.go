package prune

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/pressuredelete"
)

func reviewScratchWorld(t *testing.T, flipLive bool, cancelInSleep bool, psiErr bool) (string, Report, int) {
	c, now := world(t)
	old := now.Add(-10 * 24 * time.Hour)
	future := now.Add(10 * 24 * time.Hour)
	scratch := filepath.Join(c.Root, "s", "444444444444")
	makeProbe(t, scratch, old)
	for _, n := range []string{"data2", "data3"} {
		p := filepath.Join(scratch, n)
		if err := os.WriteFile(p, []byte("payload"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, old, old); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chtimes(scratch, old, old); err != nil {
		t.Fatal(err)
	}
	ownScratchpads(t, c, deadSession, old, "444444444444")
	c.Mode, c.OutsideMode, c.Window = ModeAct, ModeAct, windowAround(future)
	h := dryRunHooks(c, emptyProcRoot(t), future)
	live := false
	liveCalls := 0
	h.Live = func(context.Context) (map[string]bool, error) {
		liveCalls++
		return map[string]bool{deadSession: live, oldID: true, otherID: true}, nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	clock := time.Unix(1000, 0)
	pressureHigh := true
	c.Remove = pressuredelete.Config{BatchFiles: 1, DirtyBytes: 10, PSIFullAvg10: 1, WaitMax: 5 * time.Second, PollInterval: time.Second,
		Now:         func() time.Time { return clock },
		ReadMemInfo: func() (int64, error) { return 0, nil },
		ReadPSI: func() (float64, error) {
			if psiErr {
				return 0, errors.New("no psi")
			}
			if pressureHigh {
				return 5, nil
			}
			return 0, nil
		},
		Sleep: func(_ context.Context, d time.Duration) error {
			clock = clock.Add(d)
			pressureHigh = false
			if flipLive {
				live = true
			}
			if cancelInSleep {
				cancel()
				return context.Canceled
			}
			return nil
		},
	}
	r := Run(ctx, c, h)
	entries, _ := os.ReadDir(scratch)
	return scratch, r, len(entries)
}

func TestReviewScratchpadControlRemoved(t *testing.T) {
	scratch, r, _ := reviewScratchWorld(t, false, false, false)
	if exists(t, scratch) {
		t.Fatalf("control: scratchpad not removed; err=%v items=%+v outside=%+v", r.Err, r.Items, r.Outside)
	}
	t.Logf("control removal stats %+v err=%v", r.Removal, r.Err)
}

func TestReviewScratchpadOwnerLiveAfterPause(t *testing.T) {
	scratch, r, left := reviewScratchWorld(t, true, false, false)
	if !exists(t, scratch) || left != 2 {
		t.Fatalf("left=%d exists=%v outside=%+v", left, exists(t, scratch), r.Outside)
	}
	for _, it := range r.Outside {
		if it.Removed {
			t.Fatalf("removed marked: %+v", it)
		}
		t.Logf("item %s reason=%q removed=%v", it.ID, it.Reason, it.Removed)
	}
	t.Logf("err=%v stats=%+v", r.Err, r.Removal)
}

func TestReviewScratchpadCancelInPause(t *testing.T) {
	_, r, left := reviewScratchWorld(t, false, true, false)
	if !errors.Is(r.Err, context.Canceled) || left != 2 {
		t.Fatalf("err=%v left=%d", r.Err, left)
	}
}

func TestReviewScratchpadPSIUnavailable(t *testing.T) {
	_, r, left := reviewScratchWorld(t, false, false, true)
	if !errors.Is(r.Err, pressuredelete.ErrPressureRead) || left != 2 {
		t.Fatalf("err=%v left=%d stats=%+v", r.Err, left, r.Removal)
	}
}
