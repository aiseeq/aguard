package pressuredelete

import (
	"context"
	"errors"
	"testing"
	"time"
)

// Errors in an earlier wait must not turn a later wait into a read error.
func TestReviewReadErrorsScopedToCurrentWait(t *testing.T) {
	now := time.Unix(0, 0)
	fail := true
	p := New(Config{BatchFiles: 1, DirtyBytes: 10, PSIFullAvg10: 1, WaitMax: 2 * time.Second, PollInterval: time.Second,
		Now:         func() time.Time { return now },
		ReadMemInfo: func() (int64, error) { return 100, nil },
		ReadPSI: func() (float64, error) {
			if fail {
				return 0, errors.New("psi")
			}
			return 5, nil
		},
		Sleep: func(_ context.Context, d time.Duration) error { now = now.Add(d); return nil },
	})
	p.Done(1)
	if err := p.Tick(context.Background()); !errors.Is(err, ErrPressureRead) {
		t.Fatalf("first wait: %v", err)
	}
	fail = false
	p.Done(1)
	if err := p.Tick(context.Background()); err != nil {
		t.Fatalf("second wait with readable high pressure should be limit, got %v", err)
	}
	if s := p.Stats(); s.WaitLimit != 2 {
		t.Fatalf("stats %+v", s)
	}
}

// Source fails then recovers (high pressure) before the deadline: limit, not read error.
func TestReviewRecoveredSourceBeforeDeadline(t *testing.T) {
	now := time.Unix(0, 0)
	reads := 0
	p := New(Config{BatchFiles: 1, DirtyBytes: 10, PSIFullAvg10: 1, WaitMax: 3 * time.Second, PollInterval: time.Second,
		Now:         func() time.Time { return now },
		ReadMemInfo: func() (int64, error) { return 100, nil },
		ReadPSI: func() (float64, error) {
			reads++
			if reads <= 2 {
				return 0, errors.New("psi")
			}
			return 5, nil
		},
		Sleep: func(_ context.Context, d time.Duration) error { now = now.Add(d); return nil },
	})
	p.Done(1)
	if err := p.Tick(context.Background()); err != nil {
		t.Fatalf("got %v", err)
	}
	if s := p.Stats(); s.WaitLimit != 1 || s.PressureReadErrors != 2 {
		t.Fatalf("stats %+v", s)
	}
}

// Sleep never asked beyond remaining time; slow sleeps are clamped in Waited.
func TestReviewSleepNotBeyondRemaining(t *testing.T) {
	now := time.Unix(0, 0)
	var asked []time.Duration
	p := New(Config{BatchFiles: 1, DirtyBytes: 10, PSIFullAvg10: 1, WaitMax: 1700 * time.Millisecond, PollInterval: time.Second,
		Now:         func() time.Time { return now },
		ReadMemInfo: func() (int64, error) { return 100, nil },
		ReadPSI:     func() (float64, error) { return 5, nil },
		Sleep: func(_ context.Context, d time.Duration) error {
			asked = append(asked, d)
			now = now.Add(d + 300*time.Millisecond) // oversleep
			return nil
		},
	})
	p.Done(1)
	if err := p.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	elapsed := time.Duration(0)
	for _, d := range asked {
		if d <= 0 || elapsed+d > 1700*time.Millisecond+300*time.Millisecond*time.Duration(len(asked)) {
			t.Fatalf("asked %v", asked)
		}
		elapsed += d
	}
	if got := p.Stats().Waited; got > 1700*time.Millisecond {
		t.Fatalf("waited %v, exceeds 1.7s (asked %v)", got, asked)
	}
	if asked[len(asked)-1] > 1700*time.Millisecond-1300*time.Millisecond {
		t.Fatalf("last sleep exceeds remaining: %v", asked)
	}
}

func TestReviewParseUnits(t *testing.T) {
	for _, s := range []string{"Dirty: 5 MB\nWriteback: 0 kB\n", "Dirty: 5\nWriteback: 0 kB\n", "Dirty: -5 kB\nWriteback: 0 kB\n", "Dirty: 5 kB\nWriteback: 0 MB\n"} {
		if _, err := parseDirtyWriteback(s); err == nil {
			t.Errorf("accepted %q", s)
		}
	}
	if _, err := parsePSIFullAvg10("some avg10=0.00\n"); err == nil {
		t.Error("PSI without full accepted")
	}
}
