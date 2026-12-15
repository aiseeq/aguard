package pressuredelete

import (
	"context"
	"errors"
	"testing"
	"time"
)

func testConfig(now *time.Time, dirty *int64, psi *float64, sleep func(context.Context, time.Duration) error) Config {
	return Config{BatchFiles: 2, DirtyBytes: 64, PSIFullAvg10: 1, WaitMax: 3 * time.Second, PollInterval: time.Second, Now: func() time.Time { return *now }, ReadMemInfo: func() (int64, error) { return *dirty, nil }, ReadPSI: func() (float64, error) { return *psi, nil }, Sleep: sleep}
}

func TestPacerBatchAndPressureWait(t *testing.T) {
	now := time.Unix(0, 0)
	dirty := int64(100)
	psi := 3.0
	sleeps := 0
	p := New(testConfig(&now, &dirty, &psi, func(_ context.Context, d time.Duration) error {
		sleeps++
		now = now.Add(d)
		if sleeps == 2 {
			dirty = 0
			psi = 0
		}
		return nil
	}))
	p.Done(1)
	if err := p.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	if p.Stats().Batches != 0 {
		t.Fatal(p.Stats())
	}
	p.Done(1)
	if err := p.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	s := p.Stats()
	if s.Files != 2 || s.Batches != 1 || s.Waits != 1 || s.WaitLimit != 0 || s.Waited != 2*time.Second {
		t.Fatalf("stats %+v", s)
	}
}

func TestPacerRequiresBothPressureSignalsBelowThreshold(t *testing.T) {
	for _, tc := range []struct {
		name  string
		dirty int64
		psi   float64
	}{
		{name: "dirty", dirty: 65, psi: 0},
		{name: "dirty equal threshold", dirty: 64, psi: 0},
		{name: "psi", dirty: 0, psi: 1.1},
		{name: "equal thresholds", dirty: 64, psi: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Unix(0, 0)
			dirty, psi := tc.dirty, tc.psi
			sleeps := 0
			p := New(testConfig(&now, &dirty, &psi, func(_ context.Context, d time.Duration) error {
				sleeps++
				now = now.Add(d)
				dirty, psi = 0, 0
				return nil
			}))
			p.Done(2)
			if err := p.Tick(context.Background()); err != nil {
				t.Fatal(err)
			}
			if sleeps != 1 || p.Stats().Waits != 1 {
				t.Fatalf("sleeps=%d stats=%+v", sleeps, p.Stats())
			}
		})
	}
}

func TestPacerWaitsWhenEitherPressureSignalIsAtOrAboveThreshold(t *testing.T) {
	for _, tc := range []struct {
		name  string
		dirty int64
		psi   float64
	}{
		{name: "dirty high", dirty: 11, psi: 0},
		{name: "psi equal", dirty: 0, psi: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Unix(0, 0)
			p := New(Config{BatchFiles: 1, DirtyBytes: 10, PSIFullAvg10: 1, WaitMax: time.Second, PollInterval: time.Second,
				Now: func() time.Time { return now }, ReadMemInfo: func() (int64, error) { return tc.dirty, nil },
				ReadPSI: func() (float64, error) { return tc.psi, nil },
				Sleep:   func(_ context.Context, d time.Duration) error { now = now.Add(d); return nil },
			})
			p.Done(1)
			if err := p.Tick(context.Background()); err != nil {
				t.Fatal(err)
			}
			if s := p.Stats(); s.WaitLimit != 1 || s.Waits != 1 {
				t.Fatalf("stats=%+v", s)
			}
		})
	}
}

func TestPacerDoesNotCountAWaitWhenPressureIsAlreadyClear(t *testing.T) {
	now := time.Unix(0, 0)
	dirty, psi := int64(0), 0.0
	sleeps := 0
	p := New(testConfig(&now, &dirty, &psi, func(context.Context, time.Duration) error {
		sleeps++
		return nil
	}))
	p.Done(2)
	if err := p.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	if sleeps != 0 || p.Stats().Waits != 0 || p.Stats().Waited != 0 {
		t.Fatalf("sleeps=%d stats=%+v", sleeps, p.Stats())
	}
}

func TestPacerWaitLimitAndClampedSleep(t *testing.T) {
	now := time.Unix(0, 0)
	dirty := int64(100)
	psi := 3.0
	var requested []time.Duration
	c := testConfig(&now, &dirty, &psi, func(_ context.Context, d time.Duration) error {
		requested = append(requested, d)
		now = now.Add(d)
		return nil
	})
	c.WaitMax = 2500 * time.Millisecond
	p := New(c)
	p.Done(2)
	if err := p.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	s := p.Stats()
	if s.WaitLimit != 1 || s.Waited != 2500*time.Millisecond || len(requested) != 3 || requested[2] != 500*time.Millisecond {
		t.Fatalf("stats=%+v sleeps=%v", s, requested)
	}
}

func TestPacerCancellation(t *testing.T) {
	now := time.Unix(0, 0)
	dirty := int64(100)
	psi := 3.0
	ctx, cancel := context.WithCancel(context.Background())
	p := New(testConfig(&now, &dirty, &psi, func(context.Context, time.Duration) error { cancel(); return ctx.Err() }))
	p.Done(2)
	if err := p.Tick(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("Tick error %v", err)
	}
}

func TestPacerAccountsForBadProcUntilLimit(t *testing.T) {
	now := time.Unix(0, 0)
	p := New(Config{BatchFiles: 1, WaitMax: time.Second, PollInterval: time.Second, Now: func() time.Time { return now }, ReadMemInfo: func() (int64, error) { return 0, errors.New("bad meminfo") }, ReadPSI: func() (float64, error) { return 0, nil }, Sleep: func(_ context.Context, d time.Duration) error { now = now.Add(d); return nil }})
	p.Done(1)
	err := p.Tick(context.Background())
	s := p.Stats()
	if !errors.Is(err, errPressureRead) || s.PressureReadErrors != 2 || s.WaitLimit != 1 {
		t.Fatalf("err=%v stats=%+v", err, s)
	}
}

func TestPacerCountsRecoveredProcReadErrors(t *testing.T) {
	now := time.Unix(0, 0)
	dirty := int64(100)
	psi := 2.0
	reads := 0
	p := New(testConfig(&now, &dirty, &psi, func(_ context.Context, d time.Duration) error {
		now = now.Add(d)
		return nil
	}))
	p.cfg.ReadMemInfo = func() (int64, error) {
		reads++
		if reads == 1 {
			return 0, errors.New("transient meminfo failure")
		}
		return dirty, nil // readable again, but pressure remains above threshold
	}
	p.Done(2)
	if err := p.Tick(context.Background()); err != nil {
		t.Fatalf("recovered source should end at the wait limit, got %v", err)
	}
	if s := p.Stats(); s.PressureReadErrors != 1 || s.WaitLimit != 1 {
		t.Fatalf("stats=%+v", s)
	}
}

func TestParseDirtyWritebackRequiresBoth(t *testing.T) {
	if _, err := parseDirtyWriteback(""); err == nil {
		t.Fatal("empty meminfo accepted")
	}
	n, err := parseDirtyWriteback("Dirty: 2 kB\nWriteback: 3 kB\n")
	if err != nil || n != 5*1024 {
		t.Fatalf("n=%d err=%v", n, err)
	}
	if _, err := parseDirtyWriteback("Dirty: 5 MB\nWriteback: 3 kB\n"); err == nil {
		t.Fatal("malformed Dirty unit accepted")
	}
}
