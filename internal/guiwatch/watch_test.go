package guiwatch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/policy"
)

func TestFreshUserJournalFiles(t *testing.T) {
	dir := t.TempDir()
	start := time.Date(2026, 11, 1, 12, 0, 0, 0, time.Local)
	files := []struct {
		name  string
		mtime time.Time
	}{
		{"user-1000@old.journal", start.Add(-time.Second)},
		{"user-1000-active.journal", start.Add(-time.Hour)},
		{"user-1000@fresh.journal", start},
		{"user-1000@abcdef.journal", start.Add(time.Second)},
		{"system.journal", start.Add(time.Second)},
		{"user-no-uid.journal", start.Add(time.Second)},
	}
	for _, file := range files {
		path := filepath.Join(dir, file.name)
		if err := os.WriteFile(path, nil, 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, file.mtime, file.mtime); err != nil {
			t.Fatal(err)
		}
	}
	got, err := freshJournalFiles(dir, start, userJournalFile)
	if err != nil {
		t.Fatalf("select fresh journal files: %v", err)
	}
	want := []string{filepath.Join(dir, "user-1000-active.journal"), filepath.Join(dir, "user-1000@abcdef.journal"), filepath.Join(dir, "user-1000@fresh.journal")}
	if !slices.Equal(got, want) {
		t.Fatalf("fresh journal files = %v, want %v", got, want)
	}
}

func fixture(t *testing.T) (string, string, int, time.Time) {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, "out")
	pid := 4321
	base := filepath.Join(root, fmt.Sprint(pid))
	task := filepath.Join(base, "task", fmt.Sprint(pid))
	if err := os.MkdirAll(task, 0700); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(base, "stat"), statLine("S", 100))
	write(t, filepath.Join(base, "cmdline"), "/fake/victim\x00")
	write(t, filepath.Join(task, "stat"), statLine("S", 100))
	write(t, filepath.Join(task, "schedstat"), "0 0 0\n")
	write(t, filepath.Join(task, "wchan"), "ep_poll\n")
	write(t, filepath.Join(root, "thread-self", "schedstat"), "0 0 0\n")
	return root, dir, pid, time.Now()
}

func write(t *testing.T, path, value string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(value), 0600); err != nil {
		t.Fatal(err)
	}
}

func stubJournalctl(t *testing.T) {
	t.Helper()
	bin := t.TempDir()
	write(t, filepath.Join(bin, "journalctl"), "#!/bin/sh\nexit 0\n")
	if err := os.Chmod(filepath.Join(bin, "journalctl"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
}

func storedFileSizesForTest(w *Watcher) (int64, map[string]int64, error) {
	total, all, err := w.scanStoredFiles()
	if err != nil {
		return 0, nil, err
	}
	files := make(map[string]int64)
	for path, size := range all {
		if id, ok := storedSliceID(w.Dir, path); ok {
			files[id] = size
		}
	}
	return total, files, nil
}

func rewrite(t *testing.T, path, value string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_TRUNC, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.WriteString(value); err != nil {
		t.Fatal(err)
	}
	if err = f.Close(); err != nil {
		t.Fatal(err)
	}
}

func statLine(state string, start int) string {
	return statLineCPU(state, start, 0)
}

func statLineCPU(state string, start, cpu int) string {
	f := make([]string, 20)
	f[0], f[1], f[11], f[19] = state, "1", fmt.Sprint(cpu), fmt.Sprint(start)
	for i := range f {
		if f[i] == "" {
			f[i] = "0"
		}
	}
	return fmt.Sprintf("4321 (victim) %s\n", strings.Join(f, " "))
}

func setupState(t *testing.T, root, dir string, pid int) (*Watcher, *targetState) {
	t.Helper()
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	watcher := New(root, dir, Default(), []Target{{Name: "victim", PID: pid, Main: true}})
	state, err := watcher.newState(Target{Name: "victim", PID: pid, Start: 100, Main: true})
	if err != nil {
		t.Fatal(err)
	}
	watcher.states[pid] = state
	t.Setenv("PATH", filepath.Dir(os.Args[0]))
	return watcher, state
}

func TestInterval250msDStallProducesSingleSlice(t *testing.T) {
	root, dir, pid, at := fixture(t)
	w, s := setupState(t, root, dir, pid)
	defer w.closeAll()
	w.Config.Interval = policy.Duration(250 * time.Millisecond)
	statPath := filepath.Join(root, fmt.Sprint(pid), "task", fmt.Sprint(pid), "stat")
	if err := w.sample(s, at.Add(-250*time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	rewrite(t, statPath, statLine("D", 100))
	if err := w.sample(s, at); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 4; i++ {
		if err := w.sample(s, at.Add(time.Duration(i)*250*time.Millisecond)); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.finishAll(at.Add(1200*time.Millisecond), false); err != nil {
		t.Fatal(err)
	}
	if len(w.document.Slices) != 1 || w.document.Slices[0].Kind != "D" || w.document.Slices[0].DurationMS < 1200 || w.document.Slices[0].DurationMS > 1450 {
		t.Fatalf("expected one D slice between 1.2s and 1.45s, got %#v", w.document.Slices)
	}
}

func TestInterval250msSamplerGapThreshold(t *testing.T) {
	root, _, _, at := fixture(t)
	w := New(root, filepath.Join(root, "out"), Default(), nil)
	w.Config.Interval = policy.Duration(250 * time.Millisecond)
	defer w.closeAll()
	var elapsed time.Duration
	w.clock = func() (time.Duration, time.Duration, error) { return elapsed, elapsed, nil }
	if err := w.checkClock(at); err != nil {
		t.Fatal(err)
	}
	elapsed = 350 * time.Millisecond
	if err := w.checkClock(at.Add(elapsed)); err != nil {
		t.Fatal(err)
	}
	if len(w.document.Slices) != 0 {
		t.Fatalf("350ms interval recorded sampler gap: %#v", w.document.Slices)
	}
	elapsed = 950 * time.Millisecond
	if err := w.checkClock(at.Add(elapsed)); err != nil {
		t.Fatal(err)
	}
	if len(w.document.Slices) != 1 || w.document.Slices[0].Kind != "sampler_gap" || w.document.Slices[0].DurationMS != 600 {
		t.Fatalf("600ms pause did not record sampler gap: %#v", w.document.Slices)
	}
}

func TestInterval250msSleepSeriesDoesNotSplit(t *testing.T) {
	root, dir, pid, at := fixture(t)
	w, s := setupState(t, root, dir, pid)
	defer w.closeAll()
	for i, offset := range []time.Duration{0, 250, 600, 850, 1200} {
		w.trackSleep(s, Sample{State: "S", Wchan: "hrtimer_nanosleep"}, at.Add(offset*time.Millisecond))
		if i > 0 && len(w.sleepStats) != 1 {
			t.Fatalf("sleep series split at step %d: %#v", i, w.sleepStats)
		}
	}
	if len(w.sleepCurrent) != 1 || w.sleepCurrent[pid].since != at {
		t.Fatalf("sleep was not kept as one series: %#v", w.sleepCurrent)
	}
}

func TestInterval250msStallsRespectActualDuration(t *testing.T) {
	for _, duration := range []time.Duration{800 * time.Millisecond, 1100 * time.Millisecond, 1200 * time.Millisecond} {
		t.Run(duration.String(), func(t *testing.T) {
			root, dir, pid, at := fixture(t)
			w, s := setupState(t, root, dir, pid)
			defer w.closeAll()
			w.Config.Interval = policy.Duration(250 * time.Millisecond)
			statPath := filepath.Join(root, fmt.Sprint(pid), "task", fmt.Sprint(pid), "stat")
			if err := w.sample(s, at); err != nil {
				t.Fatal(err)
			}
			end := at.Add(10 * time.Millisecond).Add(duration)
			for sampleAt := at.Add(250 * time.Millisecond); sampleAt.Before(end); sampleAt = sampleAt.Add(250 * time.Millisecond) {
				rewrite(t, statPath, statLine("D", 100))
				if err := w.sample(s, sampleAt); err != nil {
					t.Fatal(err)
				}
			}
			if err := w.finishAll(end, false); err != nil {
				t.Fatal(err)
			}
			want := duration >= time.Second
			if got := len(w.document.Slices) == 1; got != want {
				t.Fatalf("D duration %s: got %d slices, want detected=%v", duration, len(w.document.Slices), want)
			}
			if want && w.document.Slices[0].DurationMS > duration.Milliseconds()+250 {
				t.Fatalf("reported duration %dms exceeds actual duration %dms by more than one interval", w.document.Slices[0].DurationMS, duration.Milliseconds())
			}
		})
	}
}

func TestInterval250msEarlyTickerSamplesEveryTick(t *testing.T) {
	root, dir, pid, at := fixture(t)
	w, s := setupState(t, root, dir, pid)
	defer w.closeAll()
	w.lastDiscover = at
	if err := w.sample(s, at); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 40; i++ {
		tickAt := at.Add(time.Duration(i) * 2499 * time.Millisecond / 10)
		if err := w.step(tickAt); err != nil {
			t.Fatal(err)
		}
		if !s.sampled.Equal(tickAt) {
			t.Fatalf("tick %d at %s skipped sample; last sample %s", i, tickAt.Sub(at), s.sampled.Sub(at))
		}
	}
}

func TestLongestSleepUsesSamplingGapLimit(t *testing.T) {
	at := time.Now()
	d := Document{Slices: []Slice{{Target: "victim", Start: at, Samples: []Sample{
		{AtMS: 0, State: "S", Wchan: "wait_event"},
		{AtMS: 520, State: "S", Wchan: "wait_event"},
		{AtMS: 1120, State: "S", Wchan: "wait_event"},
	}}}}
	if got := LongestSleep(d); got != 520*time.Millisecond {
		t.Fatalf("LongestSleep=%s, want 520ms across tolerated gap and split after 600ms", got)
	}
}

func TestInterval250msSleepGapTolerance(t *testing.T) {
	for _, tc := range []struct {
		gap       time.Duration
		continues bool
	}{{520 * time.Millisecond, true}, {600 * time.Millisecond, false}} {
		t.Run(tc.gap.String(), func(t *testing.T) {
			root, dir, pid, at := fixture(t)
			w, s := setupState(t, root, dir, pid)
			defer w.closeAll()
			w.trackSleep(s, Sample{State: "S", Wchan: "wait_event"}, at)
			w.trackSleep(s, Sample{State: "S", Wchan: "wait_event"}, at.Add(tc.gap))
			got := w.sleepCurrent[pid].since.Equal(at)
			if got != tc.continues {
				t.Fatalf("gap %s: continues=%v, want %v", tc.gap, got, tc.continues)
			}
		})
	}
}

func TestRendererSleepUsesRendererInterval(t *testing.T) {
	root, dir, pid, at := fixture(t)
	w, s := setupState(t, root, dir, pid)
	defer w.closeAll()
	w.Config.Interval = policy.Duration(250 * time.Millisecond)
	w.Config.RendererEvery = policy.Duration(time.Second)
	s.Main = false
	for i := range 3 {
		w.trackSleep(s, Sample{State: "S", Wchan: "wait_event"}, at.Add(time.Duration(i)*time.Second))
	}
	if len(w.sleepCurrent) != 1 || !w.sleepCurrent[pid].since.Equal(at) {
		t.Fatalf("renderer sleep split with 1s sampling interval: %#v", w.sleepCurrent)
	}
}

func TestDStallProducesSlice(t *testing.T) {
	root, dir, pid, at := fixture(t)
	w, s := setupState(t, root, dir, pid)
	defer w.closeAll()
	statPath := filepath.Join(root, fmt.Sprint(pid), "task", fmt.Sprint(pid), "stat")
	if err := w.sample(s, at); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 31; i++ {
		rewrite(t, statPath, statLine("D", 100))
		if err := w.sample(s, at.Add(time.Duration(i)*50*time.Millisecond)); err != nil {
			t.Fatal(err)
		}
	}
	if len(w.document.Slices) != 1 || w.document.Slices[0].Kind != "D" || w.document.Slices[0].DurationMS < 1000 {
		t.Fatalf("expected D slice >=1s, got %#v", w.document.Slices)
	}
}

func TestSleepingFutexAndEpollNeverTrigger(t *testing.T) {
	for _, channel := range []string{"ep_poll", "futex_wait_queue"} {
		t.Run(channel, func(t *testing.T) {
			root, dir, pid, at := fixture(t)
			w, s := setupState(t, root, dir, pid)
			defer w.closeAll()
			base := filepath.Join(root, fmt.Sprint(pid), "task", fmt.Sprint(pid))
			rewrite(t, filepath.Join(base, "wchan"), channel+"\n")
			if err := w.sample(s, at); err != nil {
				t.Fatal(err)
			}
			for i := 1; i <= 200; i++ {
				if err := w.sample(s, at.Add(time.Duration(i)*50*time.Millisecond)); err != nil {
					t.Fatal(err)
				}
			}
			if len(w.document.Slices) != 0 {
				t.Fatalf("sleeping S triggered a slice: %#v", w.document.Slices)
			}
			if got := s.ring[len(s.ring)-1].Wchan; got != channel {
				t.Fatalf("wchan=%q, want %q", got, channel)
			}
		})
	}
}

func TestPIDReuseCreatesFreshHistory(t *testing.T) {
	root, dir, pid, _ := fixture(t)
	w, _ := setupState(t, root, dir, pid)
	defer w.closeAll()
	old := w.states[pid]
	old.ring = []Sample{{At: time.Now()}}
	rewrite(t, filepath.Join(root, fmt.Sprint(pid), "stat"), statLine("S", 101))
	if err := w.discover(); err != nil {
		t.Fatal(err)
	}
	if w.states[pid] == old || w.states[pid].Start != 101 || len(w.states[pid].ring) != 0 {
		t.Fatalf("PID reuse inherited state: %#v", w.states[pid])
	}
}

func TestSuspendClosesEpisodeAtBoundary(t *testing.T) {
	root, dir, pid, at := fixture(t)
	w, s := setupState(t, root, dir, pid)
	defer w.closeAll()
	s.episode = &episode{start: at, end: at.Add(time.Second), kind: "D", detected: true}
	w.boottime, w.monotonic = time.Second, time.Second
	w.lastAny = at.Add(time.Second)
	w.clock = func() (time.Duration, time.Duration, error) { return 5 * time.Second, 2 * time.Second, nil }
	if err := w.step(at.Add(4 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if len(w.document.Slices) != 1 || !w.document.Slices[0].Suspend || w.document.Slices[0].DurationMS != 1000 {
		t.Fatalf("suspend slice boundary wrong: %#v", w.document.Slices)
	}
}

func TestSamplerGapAndThrottle(t *testing.T) {
	root, dir, _, at := fixture(t)
	w := New(root, dir, Default(), nil)
	w.now = func() time.Time { return at.Add(time.Second) }
	w.recordSamplerGap(at.Add(time.Second), 400*time.Millisecond)
	if got := w.document.Slices[0].Kind; got != "sampler_gap" {
		t.Fatalf("kind=%s", got)
	}
	w.Config.MaxPerHour = 1
	s := &targetState{Target: Target{Name: "x", PID: 9}}
	w.now = func() time.Time { return at.Add(time.Second) }
	e := &episode{start: at, end: at.Add(time.Second), kind: "stopped"}
	w.writeSlice(s, e)
	e2 := &episode{start: at.Add(2 * time.Second), end: at.Add(3 * time.Second), kind: "stopped"}
	w.writeSlice(&targetState{Target: Target{Name: "y", PID: 10}}, e2)
	if w.document.Suppressed != 2 {
		t.Fatalf("suppressed=%d, want 2 including sampler_gap", w.document.Suppressed)
	}
}

func TestGapJoinsStallIntervals(t *testing.T) {
	root, dir, pid, at := fixture(t)
	w, s := setupState(t, root, dir, pid)
	defer w.closeAll()
	w.judge(s, "stopped", at)
	w.judge(s, "stopped", at.Add(750*time.Millisecond))
	w.judge(s, "", at.Add(800*time.Millisecond))
	w.judge(s, "stopped", at.Add(1*time.Second))
	w.judge(s, "stopped", at.Add(1*time.Second+750*time.Millisecond))
	if s.episode == nil || !s.episode.detected {
		t.Fatal("two stop intervals with a short gap did not form an episode")
	}
	w.judge(s, "", at.Add(2100*time.Millisecond))
	w.judge(s, "", at.Add(7*time.Second))
	if len(w.document.Slices) != 1 || w.document.Slices[0].DurationMS < 1700 {
		t.Fatalf("gap should produce one joined slice: %#v", w.document.Slices)
	}
}

func TestSleepingSIsNeverBusy(t *testing.T) {
	if got := sampleKind("S", 50_000_000, 0, 50*time.Millisecond); got != "" {
		t.Fatalf("S classified as %q", got)
	}
}

func TestBusyAndQueueStallsProduceSlices(t *testing.T) {
	for _, tc := range []struct {
		name      string
		runDelta  uint64
		waitDelta uint64
		want      string
	}{
		{name: "busy", runDelta: 50_000_000, waitDelta: 0, want: "busy"},
		{name: "queue", runDelta: 5_000_000, waitDelta: 45_000_000, want: "queue"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, dir, pid, at := fixture(t)
			w, s := setupState(t, root, dir, pid)
			defer w.closeAll()
			base := filepath.Join(root, fmt.Sprint(pid), "task", fmt.Sprint(pid))
			rewrite(t, filepath.Join(base, "stat"), statLine("R", 100))
			if err := w.sample(s, at); err != nil {
				t.Fatal(err)
			}
			var run, wait uint64
			for i := 1; i <= 30; i++ {
				run += tc.runDelta
				wait += tc.waitDelta
				rewrite(t, filepath.Join(base, "schedstat"), fmt.Sprintf("%d %d 0\n", run, wait))
				if err := w.sample(s, at.Add(time.Duration(i)*50*time.Millisecond)); err != nil {
					t.Fatal(err)
				}
			}
			if len(w.document.Slices) != 1 {
				t.Fatalf("slices=%#v, want one", w.document.Slices)
			}
			got := w.document.Slices[0]
			if got.Kind != tc.want || got.DurationMS < 1400 || got.DurationMS > 1600 {
				t.Fatalf("slice=%#v, want %s around 1.5s", got, tc.want)
			}
		})
	}
}

func TestWatchUsesCurrentTimeInsteadOfTickerTimestamp(t *testing.T) {
	root, dir, _, at := fixture(t)
	w := New(root, dir, Default(), []Target{{Name: "victim", PID: 4321, Main: true}})
	ticks := make(chan time.Time, 2)
	w.newTicker = func(time.Duration) watchTick { return watchTick{C: ticks} }
	clockCalls := make(chan struct{}, 2)
	w.clock = func() (time.Duration, time.Duration, error) {
		clockCalls <- struct{}{}
		return 0, 0, nil
	}
	w.now = func() time.Time { return at.Add(2 * time.Second) }
	ticks <- at
	ticks <- at.Add(time.Second)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- w.Watch(ctx) }()
	for range 2 {
		select {
		case <-clockCalls:
		case err := <-done:
			cancel()
			t.Fatalf("Watch exited early: %v", err)
		case <-time.After(time.Second):
			cancel()
			t.Fatal("Watch did not process ticker events")
		}
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	for _, s := range w.document.Slices {
		if s.Kind == "sampler_gap" {
			t.Fatalf("ticker timestamp produced a false sampler gap: %#v", s)
		}
	}
}

func TestClosingEpisodeDoesNotBlockNewOne(t *testing.T) {
	root, dir, pid, at := fixture(t)
	w, s := setupState(t, root, dir, pid)
	defer w.closeAll()
	w.Config.MinStall = policy.Duration(50 * time.Millisecond)
	w.judge(s, "D", at)
	w.judge(s, "D", at.Add(time.Second))
	w.judge(s, "", at.Add(time.Second+time.Millisecond))
	w.judge(s, "", at.Add(1400*time.Millisecond))
	if s.episode != nil {
		t.Fatal("first episode should be closing")
	}
	w.judge(s, "D", at.Add(1500*time.Millisecond))
	if s.episode == nil {
		t.Fatal("second episode was ignored during context")
	}
}

func TestQuietGapDoesNotExtendConfirmedEnd(t *testing.T) {
	root, dir, pid, at := fixture(t)
	w, s := setupState(t, root, dir, pid)
	defer w.closeAll()
	w.judge(s, "D", at)
	w.judge(s, "D", at.Add(time.Second))
	w.judge(s, "", at.Add(1100*time.Millisecond))
	w.judge(s, "", at.Add(1450*time.Millisecond))
	if len(s.closing) != 1 || !s.closing[0].end.Equal(at.Add(time.Second)) {
		t.Fatalf("end extended through gap: %#v", s.closing)
	}
}

func TestSamplerGapClosesAndResetsEpisode(t *testing.T) {
	root, dir, pid, at := fixture(t)
	w, s := setupState(t, root, dir, pid)
	defer w.closeAll()
	s.sampled = at.Add(time.Second)
	s.episode = &episode{start: at, end: at.Add(time.Second), kind: "D", detected: true}
	if err := w.recordSamplerGap(at.Add(2*time.Second), 400*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	if s.episode != nil || !s.sampled.IsZero() {
		t.Fatalf("gap retained episode/baseline: %#v", s)
	}
}

func TestSleepStatisticsPersistWithoutSlices(t *testing.T) {
	root, dir, pid, at := fixture(t)
	w, s := setupState(t, root, dir, pid)
	defer w.closeAll()
	for i := 0; i <= 100; i++ {
		w.trackSleep(s, Sample{State: "S", Wchan: "hrtimer_nanosleep"}, at.Add(time.Duration(i)*50*time.Millisecond))
	}
	r := w.sleepCurrent[pid]
	w.finishSleep(r, at.Add(5*time.Second))
	if err := w.saveSleeps(); err != nil {
		t.Fatal(err)
	}
	d, err := ReadReport(dir, at.Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Slices) != 0 || len(d.Sleeps) != 1 || d.Sleeps[0].Date != at.Format("2006-01-02") || d.Sleeps[0].LongestMS < 4900 || d.Sleeps[0].Over5SMS != 1 {
		t.Fatalf("sleep report: %#v", d)
	}
}

func TestPruneKeepsOpenEpisodeSliceByStableID(t *testing.T) {
	root, dir, pid, at := fixture(t)
	w, s := setupState(t, root, dir, pid)
	defer w.closeAll()
	now := at.Add(16 * 24 * time.Hour)
	w.now = func() time.Time { return now }
	w.document.Slices = []Slice{
		{ID: "expired", Target: "old", Start: at, End: at.Add(time.Hour)},
		{ID: "open", Target: "victim", PID: pid, Starttime: 100, Start: now.Add(-time.Hour), End: now.Add(-time.Second), Samples: []Sample{{AtMS: -5000, State: "D"}}},
	}
	e := &episode{start: now.Add(-time.Hour), end: now, kind: "D", detected: true, sliceID: "open"}
	s.ring = []Sample{{At: now, AtMS: 0, State: "D"}}
	if err := w.prune(); err != nil {
		t.Fatal(err)
	}
	if len(w.document.Slices) != 1 || w.document.Slices[0].ID != e.sliceID {
		t.Fatalf("prune invalidated open slice ID: %#v, episode=%q", w.document.Slices, e.sliceID)
	}
	if err := w.writeSlice(s, e); err != nil {
		t.Fatal(err)
	}
	if len(w.document.Slices) != 1 || w.document.Slices[0].ID != "open" || w.document.Slices[0].End.Before(now) {
		t.Fatalf("update missed the open slice after prune: %#v", w.document.Slices)
	}
}

func TestStormMergeRequiresSameStarttime(t *testing.T) {
	root, dir, _, at := fixture(t)
	stubJournalctl(t)
	w := New(root, dir, Default(), nil)
	defer w.closeAll()
	w.now = func() time.Time { return at.Add(time.Second) }
	for _, st := range []uint64{100, 101} {
		e := &episode{start: at, end: at.Add(time.Second), kind: "D"}
		s := &targetState{Target: Target{Name: "victim", PID: 4321, Start: st}}
		if err := w.writeSlice(s, e); err != nil {
			t.Fatal(err)
		}
	}
	if len(w.document.Slices) != 2 {
		t.Fatalf("different process generations merged: %#v", w.document.Slices)
	}
}

func TestSuppressedCountedOncePerEpisode(t *testing.T) {
	root, dir, _, at := fixture(t)
	w := New(root, dir, Default(), nil)
	w.Config.MaxPerHour = 1
	w.now = func() time.Time { return at.Add(3 * time.Second) }
	for i := range 2 {
		w.document.Slices = append(w.document.Slices, Slice{Target: fmt.Sprint(i), Start: at, End: at.Add(time.Second)})
	}
	e := &episode{start: at, end: at.Add(time.Second), kind: "D"}
	s := &targetState{Target: Target{Name: "x", PID: 5, Start: 1}}
	_ = w.writeSlice(s, e)
	_ = w.writeSlice(s, e)
	if w.document.Suppressed != 1 {
		t.Fatalf("suppressed=%d", w.document.Suppressed)
	}
}

func TestSamplerGapUsesHourlyLimit(t *testing.T) {
	root, dir, _, at := fixture(t)
	w := New(root, dir, Default(), nil)
	w.Config.MaxPerHour = 1
	w.now = func() time.Time { return at }
	w.document.Slices = append(w.document.Slices, Slice{Start: at, End: at})
	if err := w.recordSamplerGap(at, 400*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	if len(w.document.Slices) != 1 || w.document.Suppressed != 1 {
		t.Fatalf("gap bypassed cap: %#v", w.document)
	}
}

func TestSuspendKeepsClosingEndAndResetsBasis(t *testing.T) {
	root, dir, pid, at := fixture(t)
	w, s := setupState(t, root, dir, pid)
	defer w.closeAll()
	e := &episode{start: at, end: at.Add(time.Second), kind: "D", detected: true, closing: true}
	s.closing = []*episode{e}
	s.sampled = at.Add(3 * time.Second)
	if err := w.finishAll(at.Add(20*time.Second), true); err != nil {
		t.Fatal(err)
	}
	if !w.document.Slices[0].End.Equal(e.end) || w.document.Slices[0].Suspend || !s.sampled.IsZero() {
		t.Fatalf("closing episode changed at suspend: %#v", w.document.Slices[0])
	}
}

func TestLongEpisodeUpdateRetainsSamplesPastRing(t *testing.T) {
	root, dir, _, at := fixture(t)
	stubJournalctl(t)
	w := New(root, dir, Default(), nil)
	defer w.closeAll()
	w.now = func() time.Time { return at.Add(40 * time.Second) }
	old := Slice{ID: "stable", Target: "v", PID: 1, Starttime: 8, Start: at, End: at.Add(time.Second), Samples: []Sample{{AtMS: -5000, State: "D"}}}
	w.document.Slices = []Slice{old}
	e := &episode{start: at, end: at.Add(40 * time.Second), kind: "D", detected: true, sliceID: "stable"}
	s := &targetState{Target: Target{Name: "v", PID: 1, Start: 8}, ring: []Sample{{At: at.Add(39 * time.Second), AtMS: 39000, State: "D"}}}
	if err := w.writeSlice(s, e); err != nil {
		t.Fatal(err)
	}
	if len(w.document.Slices[0].Samples) != 2 || w.document.Slices[0].Samples[0].AtMS != -5000 {
		t.Fatalf("old context lost: %#v", w.document.Slices[0].Samples)
	}
}

func TestMaxBytesCountsOnDiskFilesAndPrettyJSON(t *testing.T) {
	t.Run("other files count", func(t *testing.T) {
		root, dir, _, at := fixture(t)
		w := New(root, dir, Default(), nil)
		w.now = func() time.Time { return at }
		w.document.Slices = []Slice{{Target: "v", Kind: "D", Start: at, End: at}}
		w.document.Slices[0].ID = "bounded"
		pretty, err := json.MarshalIndent(w.document.Slices[0], "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		journal := strings.Repeat("j", 300)
		if err := os.MkdirAll(filepath.Join(dir, "slices"), 0700); err != nil {
			t.Fatal(err)
		}
		write(t, filepath.Join(dir, "slices", "bounded.json"), string(pretty))
		write(t, filepath.Join(dir, "journal-extra.json"), journal)
		w.Config.MaxBytes = int64(len(pretty) + len(journal) - 1)
		if err := w.prune(); err != nil {
			t.Fatal(err)
		}
		if len(w.document.Slices) != 0 {
			t.Fatalf("slice retained when pretty JSON plus journal exceeds cap: %#v", w.document.Slices)
		}
	})

	t.Run("pretty JSON counts", func(t *testing.T) {
		root, dir, _, at := fixture(t)
		w := New(root, dir, Default(), nil)
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		w.now = func() time.Time { return at }
		w.document.Slices = []Slice{{ID: "pretty", Target: "v", Kind: "D", Start: at, End: at}}
		pretty, err := json.MarshalIndent(w.document.Slices[0], "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		compact, err := json.Marshal(w.document.Slices[0])
		if err != nil {
			t.Fatal(err)
		}
		if len(pretty) <= len(compact)+10 {
			t.Fatalf("fixture lacks useful pretty/compact boundary: %d/%d", len(pretty), len(compact))
		}
		if err := os.MkdirAll(filepath.Join(dir, "slices"), 0700); err != nil {
			t.Fatal(err)
		}
		write(t, filepath.Join(dir, "slices", "pretty.json"), string(pretty))
		w.Config.MaxBytes = int64(len(compact) + (len(pretty)-len(compact))/2)
		if err := w.prune(); err != nil {
			t.Fatal(err)
		}
		if len(w.document.Slices) != 0 {
			t.Fatalf("slice retained when pretty JSON exceeds cap: %#v", w.document.Slices)
		}
	})
}

func TestMaxBytesDoesNotCountReplacedSlicesJSONTwice(t *testing.T) {
	_, dir, _, at := fixture(t)
	w := New("/proc", dir, Default(), nil)
	w.now = func() time.Time { return at }
	w.document.Slices = []Slice{{ID: "current", Target: "v", Kind: "D", Start: at, End: at}}
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	pretty, err := json.MarshalIndent(w.document.Slices[0], "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	journal := strings.Repeat("j", 200)
	oldSlices := strings.Repeat("o", len(pretty)+100)
	write(t, filepath.Join(dir, "slices.json"), oldSlices)
	if err := os.MkdirAll(filepath.Join(dir, "slices"), 0700); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(dir, "slices", "current.json"), string(pretty))
	write(t, filepath.Join(dir, "journal-current.json"), journal)
	w.Config.MaxBytes = int64(len(pretty) + len(journal))
	if w.Config.MaxBytes != int64(len(pretty)+len(journal)) {
		t.Fatal("test fixture cap must equal stored slice and journal size")
	}
	if err := w.save(); err != nil {
		t.Fatal(err)
	}
	if len(w.document.Slices) != 1 {
		t.Fatalf("new document was pruned using replaced slices.json size: %#v", w.document.Slices)
	}
}

func TestSnapshotCapturesPSIErrors(t *testing.T) {
	root, _, _, at := fixture(t)
	w := New(root, filepath.Join(root, "out"), Default(), nil)
	s := &targetState{Target: Target{Name: "v", PID: 4321, Start: 100}}
	item := w.makeSlice(s, &episode{start: at, end: at.Add(time.Second), kind: "D"}, false)
	if len(item.Errors) < 3 {
		t.Fatalf("PSI errors hidden: %#v", item.Errors)
	}
}

// Виновник рывка часто рождается уже после базы: его время — целиком внутри эпизода. Занятый заново PID — тоже новый.
func TestSliceTopCountsProcessesBornAfterBaseline(t *testing.T) {
	root, dir, pid, at := fixture(t)
	w, s := setupState(t, root, dir, pid)
	defer w.closeAll()
	idle, reused, born := filepath.Join(root, "50", "stat"), filepath.Join(root, "51", "stat"), filepath.Join(root, "52", "stat")
	write(t, idle, statLineCPU("S", 10, 9000))
	write(t, reused, statLineCPU("R", 11, 9000))
	w.now = func() time.Time { return at }
	if err := w.judgeFromSample(s, "D", at, at); err != nil {
		t.Fatal(err)
	}
	rewrite(t, reused, statLineCPU("R", 500, 7))
	write(t, born, statLineCPU("R", 501, 30))
	w.now = func() time.Time { return at.Add(time.Second) }
	if err := w.judgeFromSample(s, "D", at.Add(time.Second), at); err != nil {
		t.Fatal(err)
	}
	if len(w.document.Slices) != 1 {
		t.Fatalf("срезов %d, want 1", len(w.document.Slices))
	}
	got := map[int]uint64{}
	for _, p := range w.document.Slices[0].Top {
		got[p.PID] = p.CPUMS
	}
	if want := map[int]uint64{51: 70, 52: 300}; !maps.Equal(got, want) {
		t.Fatalf("top = %v, want %v", got, want)
	}
}

// Обход ради поиска целей счётчиков не хранит; фриз, начавшийся сразу после него, всё равно получает полную базу.
func TestEpisodeRightAfterDiscoveryScanGetsBaseline(t *testing.T) {
	root, dir, pid, at := fixture(t)
	w, s := setupState(t, root, dir, pid)
	defer w.closeAll()
	w.PIDs = nil
	rewrite(t, filepath.Join(root, fmt.Sprint(pid), "stat"), statLineCPU("D", 100, 40))
	w.now = func() time.Time { return at }
	if err := w.scanTop(false); err != nil {
		t.Fatal(err)
	}
	if len(w.top) != 0 {
		t.Fatalf("обход поиска целей сохранил счётчики: %v", w.top)
	}
	if err := w.judgeFromSample(s, "D", at, at); err != nil {
		t.Fatal(err)
	}
	if base, ok := s.episode.topBase[pid]; !ok || base.ticks != 40 {
		t.Fatalf("база эпизода %v, want pid %d с 40 тиками", s.episode.topBase, pid)
	}
}

func TestSliceTopContainsCPUBetweenEpisodeBaselineAndSlice(t *testing.T) {
	root, dir, pid, at := fixture(t)
	w, s := setupState(t, root, dir, pid)
	defer w.closeAll()
	w.now = func() time.Time { return at }
	if err := w.judgeFromSample(s, "D", at, at); err != nil {
		t.Fatal(err)
	}
	rewrite(t, filepath.Join(root, fmt.Sprint(pid), "stat"), statLineCPU("D", 100, 20))
	w.now = func() time.Time { return at.Add(time.Second) }
	if err := w.judgeFromSample(s, "D", at.Add(time.Second), at); err != nil {
		t.Fatal(err)
	}
	if len(w.document.Slices) != 1 || len(w.document.Slices[0].Top) == 0 || w.document.Slices[0].Top[0].PID != pid {
		t.Fatalf("slice top missed process CPU since baseline: %#v", w.document.Slices)
	}
}

func TestSliceTopAtExactMinStallDoesNotMissSecondScan(t *testing.T) {
	root, dir, pid, at := fixture(t)
	w, s := setupState(t, root, dir, pid)
	defer w.closeAll()
	baseAt := at.Add(250 * time.Millisecond)
	w.now = func() time.Time { return at }
	if err := w.judgeFromSample(s, "D", at, at); err != nil {
		t.Fatal(err)
	}
	// A later start baseline near the one second detection boundary used to be suppressed by the one second scan cap.
	w.now = func() time.Time { return baseAt }
	if err := w.scanTop(true); err != nil {
		t.Fatal(err)
	}
	rewrite(t, filepath.Join(root, fmt.Sprint(pid), "stat"), statLineCPU("D", 100, 30))
	// Simulate a periodic scan after the episode baseline; slice creation must bypass this one second gate.
	w.lastTop = at.Add(750 * time.Millisecond)
	w.now = func() time.Time { return at.Add(time.Second) }
	if err := w.judgeFromSample(s, "D", at.Add(time.Second), at); err != nil {
		t.Fatal(err)
	}
	if len(w.document.Slices) != 1 || len(w.document.Slices[0].Top) == 0 {
		t.Fatalf("exact-min-stall slice has empty top: %#v", w.document.Slices)
	}
}

func TestTopStopsAfterSliceAndDuringEpisodeTail(t *testing.T) {
	root, dir, pid, at := fixture(t)
	w, s := setupState(t, root, dir, pid)
	defer w.closeAll()
	w.now = func() time.Time { return at }
	if err := w.judgeFromSample(s, "D", at, at); err != nil {
		t.Fatal(err)
	}
	w.now = func() time.Time { return at.Add(time.Second) }
	if err := w.judgeFromSample(s, "D", at.Add(time.Second), at); err != nil {
		t.Fatal(err)
	}
	if w.hasEpisode() {
		t.Fatal("episode with a recorded slice still keeps top tracking active")
	}
	last := w.lastTop
	w.topTracking = true // step carries this value from the preceding active episode.
	w.now = func() time.Time { return at.Add(2 * time.Second) }
	if err := w.judgeFromSample(s, "D", at.Add(2*time.Second), at); err != nil {
		t.Fatal(err)
	}
	if !w.lastTop.Equal(last) {
		t.Fatalf("top scan continued after slice: got %v, want %v", w.lastTop, last)
	}
	w.topTracking = w.hasEpisode()
	if err := w.judgeFromSample(s, "", at.Add(2500*time.Millisecond), at); err != nil {
		t.Fatal(err)
	}
	if !w.lastTop.Equal(last) {
		t.Fatalf("episode tail triggered top scan: got %v, want %v", w.lastTop, last)
	}
}

func TestConcurrentEpisodeGetsIndependentTopWindow(t *testing.T) {
	root, dir, pid, at := fixture(t)
	w, first := setupState(t, root, dir, pid)
	defer w.closeAll()
	second := &targetState{Target: Target{Name: "victim2", PID: pid, Start: 100}}
	w.now = func() time.Time { return at }
	if err := w.judgeFromSample(first, "D", at, at); err != nil {
		t.Fatal(err)
	}
	rewrite(t, filepath.Join(root, fmt.Sprint(pid), "stat"), statLineCPU("D", 100, 40))
	w.now = func() time.Time { return at.Add(time.Second) }
	if err := w.judgeFromSample(first, "D", at.Add(time.Second), at); err != nil {
		t.Fatal(err)
	}
	if err := w.judgeFromSample(second, "D", at.Add(2*time.Second), at.Add(2*time.Second)); err != nil {
		t.Fatal(err)
	}
	if second.episode == nil || second.episode.topBase[pid].ticks != 40 {
		t.Fatalf("second episode did not capture its own baseline: %#v", second.episode)
	}
	rewrite(t, filepath.Join(root, fmt.Sprint(pid), "stat"), statLineCPU("D", 100, 55))
	w.now = func() time.Time { return at.Add(3 * time.Second) }
	if err := w.judgeFromSample(second, "D", at.Add(3*time.Second), at.Add(2*time.Second)); err != nil {
		t.Fatal(err)
	}
	var secondSlice *Slice
	for i := range w.document.Slices {
		if w.document.Slices[i].Target == "victim2" {
			secondSlice = &w.document.Slices[i]
		}
	}
	if secondSlice == nil || len(secondSlice.Top) == 0 || secondSlice.Top[0].CPUMS == 0 {
		t.Fatalf("second episode top includes another episode's baseline: %#v", w.document.Slices)
	}
}

func TestSuppressedEpisodeDoesNotScanAndRetriesAfterLimit(t *testing.T) {
	root, dir, pid, at := fixture(t)
	w, s := setupState(t, root, dir, pid)
	defer w.closeAll()
	w.Config.MaxPerHour = 1
	w.document.Slices = []Slice{{ID: "full", Target: "other", PID: 7, Start: at, End: at}}
	w.now = func() time.Time { return at }
	if err := w.judgeFromSample(s, "D", at, at); err != nil {
		t.Fatal(err)
	}
	w.now = func() time.Time { return at.Add(time.Second) }
	if err := w.judgeFromSample(s, "D", at.Add(time.Second), at); err != nil {
		t.Fatal(err)
	}
	if !w.lastTop.IsZero() {
		t.Fatalf("suppressed episode scanned processes at %v", w.lastTop)
	}
	w.document.Slices[0].End = at.Add(-time.Hour)
	w.now = func() time.Time { return at.Add(2 * time.Second) }
	if err := w.judgeFromSample(s, "D", at.Add(2*time.Second), at); err != nil {
		t.Fatal(err)
	}
	rewrite(t, filepath.Join(root, fmt.Sprint(pid), "stat"), statLineCPU("D", 100, 20))
	w.now = func() time.Time { return at.Add(3 * time.Second) }
	if err := w.judgeFromSample(s, "D", at.Add(3*time.Second), at); err != nil {
		t.Fatal(err)
	}
	if w.lastTop.IsZero() || len(w.document.Slices) < 2 || len(w.document.Slices[len(w.document.Slices)-1].Top) == 0 {
		t.Fatalf("episode did not take baseline then save top after limit cleared: lastTop=%v slices=%#v", w.lastTop, w.document.Slices)
	}
}

func TestConcurrentWritersMergeSlicesUnderLock(t *testing.T) {
	root, dir, _, at := fixture(t)
	w1 := New(root, dir, Default(), nil)
	w2 := New(root, dir, Default(), nil)
	w1.now = func() time.Time { return at }
	w2.now = w1.now
	for i, w := range []*Watcher{w1, w2} {
		w.document.Slices = []Slice{{ID: fmt.Sprint("id", i), Target: fmt.Sprint(i), Start: at, End: at}}
		if err := w.save(); err != nil {
			t.Fatal(err)
		}
	}
	d, err := ReadReport(dir, at.Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Slices) != 2 {
		t.Fatalf("concurrent write lost slice: %#v", d.Slices)
	}
}

func TestMaxBytesRemovesOldestSliceFromOtherWatcher(t *testing.T) {
	_, dir, _, at := fixture(t)
	first := New("/proc", dir, Default(), nil)
	second := New("/proc", dir, Default(), nil)
	first.now = func() time.Time { return at.Add(time.Minute) }
	second.now = func() time.Time { return at }
	second.document.Slices = []Slice{{ID: "other-old", Target: "other", PID: 2, Kind: "D", Start: at.Add(-time.Hour), End: at.Add(-time.Minute)}}
	if err := second.save(); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(dir, "journal-other-old.json"), strings.Repeat("j", 128))
	first.document.Slices = []Slice{{ID: "first-new", Target: "first", PID: 1, Kind: "D", Start: at, End: at}}
	if err := first.save(); err != nil {
		t.Fatal(err)
	}
	first.document.Slices = append(first.document.Slices, second.document.Slices[0])
	total, files, err := storedFileSizesForTest(first)
	if err != nil {
		t.Fatal(err)
	}
	oldSize := files["other-old"]
	info, err := os.Stat(filepath.Join(dir, "journal-other-old.json"))
	if err != nil {
		t.Fatal(err)
	}
	remaining := total - oldSize - info.Size()
	first.Config.MaxBytes = (remaining*10 + 8) / 9
	first.lastMaxBytesCheck = time.Time{}
	if err := first.prune(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(slicePath(dir, "other-old")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("old slice from second watcher remains: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "journal-other-old.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("old slice journal remains: %v", err)
	}
	if len(first.document.Slices) != 1 || first.document.Slices[0].ID != "first-new" {
		t.Fatalf("memory did not drop the removed foreign slice: %#v", first.document.Slices)
	}
}

func TestConfigReloadRequestsRestart(t *testing.T) {
	root, dir, _, at := fixture(t)
	w := New(root, dir, Default(), nil)
	w.clock = func() (time.Duration, time.Duration, error) { return time.Second, time.Second, nil }
	changed := Default()
	changed.Interval = policy.Duration(100 * time.Millisecond)
	w.ReloadConfig = func() (Config, error) { return changed, nil }
	if err := w.checkClock(at); !errors.Is(err, ErrConfigChanged) {
		t.Fatalf("config change error=%v", err)
	}
}

func TestReportReturnsCorruptFileError(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "slices"), 0700); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(dir, "slices", "broken.json"), "{")
	if _, err := ReadReport(dir, time.Time{}); err == nil {
		t.Fatal("corrupt report silently accepted")
	}
}

func TestLoadMigratesLegacySlicesAndSuppressed(t *testing.T) {
	_, dir, _, at := fixture(t)
	legacy := Document{Version: 1, Suppressed: 4, Slices: []Slice{{ID: "legacy", Target: "old", Start: at, End: at.Add(time.Second)}}}
	b, err := json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(dir, "slices.json"), string(b))
	w := New("/proc", dir, Default(), nil)
	if err := w.load(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "slices.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("legacy file remains: %v", err)
	}
	d, err := ReadReport(dir, at.Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Slices) != 1 || d.Slices[0].ID != "legacy" || d.Suppressed != 4 {
		t.Fatalf("migrated report = %#v", d)
	}
	if err := New("/proc", dir, Default(), nil).load(); err != nil {
		t.Fatalf("second startup: %v", err)
	}
}

func TestReportMtimeWindowFilter(t *testing.T) {
	dir := t.TempDir()
	since := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	writeSliceFile := func(id string, item Slice, mtime time.Time) {
		t.Helper()
		path := slicePath(dir, id)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		data, err := json.Marshal(item)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, mtime, mtime); err != nil {
			t.Fatal(err)
		}
	}

	insideMargin := Slice{ID: "inside-margin", Target: "victim", Kind: "D", Start: since, End: since.Add(time.Minute)}
	writeSliceFile(insideMargin.ID, insideMargin, since.Add(-23*time.Hour))
	write(t, slicePath(dir, "old-broken"), "{")
	if err := os.Chtimes(slicePath(dir, "old-broken"), since.Add(-25*time.Hour), since.Add(-25*time.Hour)); err != nil {
		t.Fatal(err)
	}

	report, err := ReadReport(dir, since)
	if err != nil {
		t.Fatalf("read report with old broken slice: %v", err)
	}
	if len(report.Slices) != 1 || report.Slices[0].ID != insideMargin.ID {
		t.Fatalf("report slices = %#v, want only %q", report.Slices, insideMargin.ID)
	}
}

func TestWatcherSliceMtimeIsNotBeforeEnd(t *testing.T) {
	root, dir, _, _ := fixture(t)
	stubJournalctl(t)
	w := New(root, dir, Default(), nil)
	defer w.closeAll()
	s := &targetState{Target: Target{Name: "victim", PID: 4321, Start: 100}}
	e := &episode{start: time.Now().Add(-time.Hour), end: time.Now().Add(-time.Second), kind: "D"}
	if err := w.writeSlice(s, e); err != nil {
		t.Fatalf("write slice: %v", err)
	}
	if len(w.document.Slices) != 1 {
		t.Fatalf("written slices = %d, want 1", len(w.document.Slices))
	}
	path := slicePath(dir, w.document.Slices[0].ID)
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat written slice: %v", err)
	}
	if info.ModTime().Before(w.document.Slices[0].End) {
		t.Fatalf("slice mtime %s is before end %s", info.ModTime(), w.document.Slices[0].End)
	}
}

func TestInterruptedLegacyMigrationIsIdempotentAndReportDeduplicates(t *testing.T) {
	_, dir, _, at := fixture(t)
	legacy := Document{Version: 1, Slices: []Slice{
		{Target: "old", PID: 42, Kind: "sampler_gap", Start: at, End: at.Add(time.Second)},
		{Target: "old", PID: 42, Kind: "sampler_gap", Start: at.Add(time.Minute), End: at.Add(time.Minute + time.Second)},
	}}
	b, err := json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(dir, "slices.json"), string(b))
	if err := os.MkdirAll(filepath.Join(dir, "slices"), DirectoryMode); err != nil {
		t.Fatal(err)
	}
	first := legacy.Slices[0]
	first.ID = stableSliceID(first)
	if err := writeJSONAtomic(slicePath(dir, first.ID), first); err != nil {
		t.Fatal(err)
	}
	before, err := ReadReport(dir, at.Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(before.Slices) != len(legacy.Slices) {
		t.Fatalf("report before retry has %d slices, want %d", len(before.Slices), len(legacy.Slices))
	}
	if err := New("/proc", dir, Default(), nil).load(); err != nil {
		t.Fatal(err)
	}
	after, err := ReadReport(dir, at.Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(after.Slices) != len(legacy.Slices) {
		t.Fatalf("report after retry has %d slices, want %d", len(after.Slices), len(legacy.Slices))
	}
	if after.Slices[0].ID != stableSliceID(legacy.Slices[0]) || after.Slices[1].ID != stableSliceID(legacy.Slices[1]) {
		t.Fatalf("migration IDs are not deterministic: %#v", after.Slices)
	}
}

func TestPruneRemovesExpiredSliceAndJournalFiles(t *testing.T) {
	_, dir, _, at := fixture(t)
	w := New("/proc", dir, Default(), nil)
	w.now = func() time.Time { return at.Add(15 * 24 * time.Hour) }
	w.document.Slices = []Slice{{ID: "expired", Target: "old", Start: at, End: at.Add(time.Hour)}}
	if err := os.MkdirAll(filepath.Join(dir, "slices"), 0700); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(dir, "slices", "expired.json"), `{}`)
	write(t, filepath.Join(dir, "journal-expired.json"), `[]`)
	if err := w.prune(); err != nil {
		t.Fatal(err)
	}
	if len(w.document.Slices) != 0 {
		t.Fatalf("expired slice retained: %#v", w.document.Slices)
	}
	for _, p := range []string{filepath.Join(dir, "slices", "expired.json"), filepath.Join(dir, "journal-expired.json")} {
		if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s remains: %v", p, err)
		}
	}
}

// Журнал, записанный после удаления своего среза, уходит по сроку, свежий остаётся.
func TestPruneRemovesOldJournalWithoutSlice(t *testing.T) {
	_, dir, _, _ := fixture(t)
	w := New("/proc", dir, Default(), nil)
	now := time.Now()
	w.now = func() time.Time { return now }
	for name, age := range map[string]time.Duration{"old": w.Config.Keep.D() + time.Minute, "fresh": w.Config.Keep.D() - time.Minute} {
		path := filepath.Join(dir, "journal-"+name+".json")
		write(t, path, `[]`)
		if err := os.Chtimes(path, now.Add(-age), now.Add(-age)); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.prune(); err != nil {
		t.Fatal(err)
	}
	if got, err := filepath.Glob(filepath.Join(dir, "journal-*")); err != nil || len(got) != 1 || filepath.Base(got[0]) != "journal-fresh.json" {
		t.Fatalf("остались %v, %v", got, err)
	}
}

func TestPruneChecksMaxBytesAtMostOncePerMinute(t *testing.T) {
	_, dir, _, at := fixture(t)
	w := New("/proc", dir, Default(), nil)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	now := at
	w.now = func() time.Time { return now }
	if err := w.save(); err != nil {
		t.Fatal(err)
	}
	if !w.lastMaxBytesCheck.Equal(at) {
		t.Fatalf("first max_bytes check at %s, want %s", w.lastMaxBytesCheck, at)
	}

	now = at.Add(30 * time.Second)
	if err := w.save(); err != nil {
		t.Fatal(err)
	}
	if !w.lastMaxBytesCheck.Equal(at) {
		t.Fatalf("max_bytes check repeated before a minute: %s", w.lastMaxBytesCheck)
	}

	now = at.Add(time.Minute)
	if err := w.save(); err != nil {
		t.Fatal(err)
	}
	if !w.lastMaxBytesCheck.Equal(now) {
		t.Fatalf("max_bytes check not repeated after a minute: %s", w.lastMaxBytesCheck)
	}
}

func TestPruneUsesCachedSizesAndScansAtMostDaily(t *testing.T) {
	_, dir, _, at := fixture(t)
	w := New("/proc", dir, Default(), nil)
	w.now = func() time.Time { return at }
	write(t, filepath.Join(dir, "journal-one.json"), "journal")
	write(t, slicePath(dir, "one"), `{}`)
	infoCalls := 0
	w.fileInfo = func(ent os.DirEntry) (os.FileInfo, error) {
		infoCalls++
		return ent.Info()
	}
	if err := w.prune(); err != nil {
		t.Fatal(err)
	}
	perScan := infoCalls
	if perScan == 0 {
		t.Fatal("initial prune did not scan files")
	}
	for minute := 1; minute < 60; minute++ {
		w.now = func() time.Time { return at.Add(time.Duration(minute) * time.Minute) }
		if err := w.prune(); err != nil {
			t.Fatal(err)
		}
	}
	if infoCalls != perScan {
		t.Fatalf("Info calls before daily scan=%d, want %d", infoCalls, perScan)
	}
	w.now = func() time.Time { return at.Add(time.Hour) }
	if err := w.prune(); err != nil {
		t.Fatal(err)
	}
	if infoCalls != perScan {
		t.Fatalf("hourly prune scanned %d entries; want no full scan", infoCalls-perScan)
	}
	w.now = func() time.Time { return at.Add(23 * time.Hour) }
	if err := w.prune(); err != nil {
		t.Fatal(err)
	}
	if infoCalls != perScan {
		t.Fatalf("23-hour prune scanned %d entries; want no full scan", infoCalls-perScan)
	}
	w.now = func() time.Time { return at.Add(24 * time.Hour) }
	if err := w.prune(); err != nil {
		t.Fatal(err)
	}
	if infoCalls != perScan*2 {
		t.Fatalf("Info calls in one day=%d, want %d (two scans of %d entries)", infoCalls, perScan*2, perScan)
	}
}

func TestPruneDailyScanReconcilesExternalFileChanges(t *testing.T) {
	_, dir, _, at := fixture(t)
	w := New("/proc", dir, Default(), nil)
	w.now = func() time.Time { return at }
	write(t, filepath.Join(dir, "journal-external.json"), strings.Repeat("a", 10))
	write(t, slicePath(dir, "external"), strings.Repeat("b", 20))
	if err := w.prune(); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir, "journal-external.json")); err != nil {
		t.Fatal(err)
	}
	write(t, slicePath(dir, "external"), strings.Repeat("c", 35))
	w.now = func() time.Time { return at.Add(24 * time.Hour) }
	if err := w.prune(); err != nil {
		t.Fatal(err)
	}
	total, _, err := storedFileSizesForTest(w)
	if err != nil {
		t.Fatal(err)
	}
	w.storageMu.Lock()
	cached := w.storedSizeTotal
	w.storageMu.Unlock()
	if cached != total {
		t.Fatalf("cached external size=%d, scanned size=%d", cached, total)
	}
	if _, ok := w.storedSizes[filepath.Join(dir, "journal-external.json")]; ok {
		t.Fatal("externally removed journal remains in size cache")
	}
}

func TestMaxBytesTracksNewSliceWrittenBeforePrune(t *testing.T) {
	_, dir, _, at := fixture(t)
	w := New("/proc", dir, Default(), nil)
	w.now = func() time.Time { return at }
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := w.refreshStoredSizes(); err != nil {
		t.Fatal(err)
	}
	w.document.Slices = []Slice{{ID: "oversized", Target: "v", Kind: "D", Start: at, End: at, Errors: []string{strings.Repeat("x", 500)}}}
	w.Config.MaxBytes = 100
	if err := w.save(); err != nil {
		t.Fatal(err)
	}
	if len(w.document.Slices) != 0 {
		t.Fatalf("new oversized slice retained: %#v", w.document.Slices)
	}
	if _, err := os.Stat(slicePath(dir, "oversized")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("oversized slice file exists: %v", err)
	}
}

func TestMaxBytesRefreshesSizesBeforeDeletingSlice(t *testing.T) {
	_, dir, _, at := fixture(t)
	w := New("/proc", dir, Default(), nil)
	w.now = func() time.Time { return at }
	w.document.Slices = []Slice{{ID: "large", Target: "v", Kind: "D", Start: at, End: at}}
	write(t, slicePath(dir, "large"), strings.Repeat("x", 500))
	if err := w.refreshStoredSizes(); err != nil {
		t.Fatal(err)
	}
	// Внешнее удаление после обхода не должно привести к удалению по завышенному счёту.
	if err := os.Remove(slicePath(dir, "large")); err != nil {
		t.Fatal(err)
	}
	w.Config.MaxBytes = 100
	if err := w.pruneByMaxBytes(); err != nil {
		t.Fatal(err)
	}
	if len(w.document.Slices) != 1 {
		t.Fatalf("slice pruned using stale size after external removal: %#v", w.document.Slices)
	}
}

func pruneStorageFixture(t *testing.T, at time.Time) (*Watcher, Slice) {
	t.Helper()
	_, dir, _, _ := fixture(t)
	if err := os.MkdirAll(filepath.Join(dir, "slices"), 0700); err != nil {
		t.Fatal(err)
	}
	w := New("/proc", dir, Default(), nil)
	w.now = func() time.Time { return at }
	item := Slice{ID: "candidate", Target: "v", Kind: "D", Start: at.Add(-time.Minute), End: at, Errors: []string{strings.Repeat("s", 200)}}
	b, err := json.MarshalIndent(item, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	write(t, slicePath(dir, item.ID), string(b))
	w.document.Slices = []Slice{item}
	if err := w.refreshStoredSizes(); err != nil {
		t.Fatal(err)
	}
	w.lastMaxBytesCheck = at
	return w, item
}

func TestJournalOverwriteUpdatesSizeAndPrunes(t *testing.T) {
	at := time.Now()
	w, item := pruneStorageFixture(t, at)
	journal := filepath.Join(w.Dir, "journal-"+item.ID+".json")
	write(t, journal, "[]")
	if err := w.refreshStoredSizes(); err != nil {
		t.Fatal(err)
	}
	initial, _, _ := storedFileSizesForTest(w)
	w.Config.MaxBytes = initial + 100
	bin := filepath.Join(t.TempDir(), "bin")
	if err := os.MkdirAll(bin, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "journalctl"), []byte("#!/bin/sh\nprintf '%0400d' 0\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	w.JournalDirError = "test fixture"
	w.queueJournal(item.ID, at, at.Add(time.Second))
	w.journalWG.Wait()
	total, _, err := storedFileSizesForTest(w)
	if err != nil {
		t.Fatal(err)
	}
	w.storageMu.Lock()
	cached := w.storedSizeTotal
	w.storageMu.Unlock()
	if cached != total || cached <= w.Config.MaxBytes {
		t.Fatalf("overwritten journal cached size=%d, disk size=%d, cap=%d", cached, total, w.Config.MaxBytes)
	}
	w.now = func() time.Time { return at.Add(time.Minute) }
	if err := w.prune(); err != nil {
		t.Fatal(err)
	}
	if len(w.document.Slices) != 0 {
		t.Fatalf("slice not pruned after journal overwrite grew beyond cap: %#v", w.document.Slices)
	}
}

func TestGrowingTrackedFileReplacesOldSize(t *testing.T) {
	at := time.Now()
	w, _ := pruneStorageFixture(t, at)
	path := filepath.Join(w.Dir, "other.log")
	write(t, path, strings.Repeat("a", 10))
	if err := w.refreshStoredSizes(); err != nil {
		t.Fatal(err)
	}
	oldTotal := w.storedSizeTotal
	write(t, path, strings.Repeat("b", 80))
	if err := w.trackStoredPath(path); err != nil {
		t.Fatal(err)
	}
	total, _, err := storedFileSizesForTest(w)
	if err != nil {
		t.Fatal(err)
	}
	w.storageMu.Lock()
	cached := w.storedSizeTotal
	w.storageMu.Unlock()
	if cached != total || cached != oldTotal-10+80 {
		t.Fatalf("replacement size cached=%d, disk=%d, want %d", cached, total, oldTotal-10+80)
	}
	w.Config.MaxBytes = total - 1
	w.now = func() time.Time { return at.Add(time.Minute) }
	if err := w.prune(); err != nil {
		t.Fatal(err)
	}
	if len(w.document.Slices) != 0 {
		t.Fatalf("slice not pruned after tracked file growth: %#v", w.document.Slices)
	}
}

func TestSaveSleepsTracksGrowthAndPrunes(t *testing.T) {
	at := time.Now()
	w, _ := pruneStorageFixture(t, at)
	date := at.Format("2006-01-02")
	path := filepath.Join(w.Dir, "sleeps-"+date+".json")
	write(t, path, "[]")
	if err := w.refreshStoredSizes(); err != nil {
		t.Fatal(err)
	}
	w.sleepStats["v|wchan"] = &SleepStat{Date: date, Target: "v", Wchan: strings.Repeat("sleep", 30)}
	if err := w.saveSleeps(); err != nil {
		t.Fatal(err)
	}
	total, _, err := storedFileSizesForTest(w)
	if err != nil {
		t.Fatal(err)
	}
	w.storageMu.Lock()
	cached := w.storedSizeTotal
	w.storageMu.Unlock()
	if cached != total {
		t.Fatalf("sleeps size cached=%d, disk=%d", cached, total)
	}
	w.Config.MaxBytes = total - 1
	w.now = func() time.Time { return at.Add(time.Minute) }
	if err := w.prune(); err != nil {
		t.Fatal(err)
	}
	if len(w.document.Slices) != 0 {
		t.Fatalf("slice not pruned after sleeps file growth: %#v", w.document.Slices)
	}
}

func TestPruneForgetsRemovedSliceAndJournalSizes(t *testing.T) {
	at := time.Now()
	w, item := pruneStorageFixture(t, at)
	journal := filepath.Join(w.Dir, "journal-"+item.ID+".json")
	write(t, journal, strings.Repeat("j", 100))
	if err := w.refreshStoredSizes(); err != nil {
		t.Fatal(err)
	}
	w.Config.MaxBytes = w.storedSizeTotal - 1
	w.now = func() time.Time { return at.Add(time.Minute) }
	if err := w.prune(); err != nil {
		t.Fatal(err)
	}
	w.storageMu.Lock()
	defer w.storageMu.Unlock()
	for _, path := range []string{slicePath(w.Dir, item.ID), journal} {
		if _, ok := w.storedSizes[path]; ok {
			t.Errorf("removed path remains in size cache: %s", path)
		}
	}
}

func TestPruneByKeepForgetsRemovedSliceAndJournalSizes(t *testing.T) {
	at := time.Now()
	w, item := pruneStorageFixture(t, at)
	item.End = at.Add(-w.Config.Keep.D() - time.Minute)
	w.document.Slices[0] = item
	write(t, slicePath(w.Dir, item.ID), "{}")
	journal := filepath.Join(w.Dir, "journal-"+item.ID+".json")
	write(t, journal, "[]")
	if err := w.refreshStoredSizes(); err != nil {
		t.Fatal(err)
	}
	if err := w.pruneByKeep(at); err != nil {
		t.Fatal(err)
	}
	if len(w.document.Slices) != 0 {
		t.Fatalf("expired slice retained: %#v", w.document.Slices)
	}
	w.storageMu.Lock()
	defer w.storageMu.Unlock()
	for _, path := range []string{slicePath(w.Dir, item.ID), journal} {
		if _, ok := w.storedSizes[path]; ok {
			t.Errorf("expired path remains in size cache: %s", path)
		}
	}
}

func TestStoredSizeScanIndexesTopLevelFiles(t *testing.T) {
	at := time.Now()
	w, _ := pruneStorageFixture(t, at)
	path := filepath.Join(w.Dir, "state.log")
	write(t, path, "old")
	if err := w.refreshStoredSizes(); err != nil {
		t.Fatal(err)
	}
	if _, ok := w.storedSizes[path]; !ok {
		t.Fatalf("top-level regular file %s missing from stored-size map", path)
	}
	write(t, path, "longer replacement")
	if err := w.trackStoredPath(path); err != nil {
		t.Fatal(err)
	}
	total, _, err := storedFileSizesForTest(w)
	if err != nil {
		t.Fatal(err)
	}
	cached, _ := w.cachedStoredSizes()
	if cached != total {
		t.Fatalf("tracked replacement total=%d, scanned total=%d", cached, total)
	}
}

func TestStoredSizeScanSkipsFileVanishedBeforeInfo(t *testing.T) {
	at := time.Now()
	w, item := pruneStorageFixture(t, at)
	w.fileInfo = func(ent os.DirEntry) (os.FileInfo, error) {
		if ent.Name() == item.ID+".json" {
			return nil, os.ErrNotExist
		}
		return ent.Info()
	}
	total, files, err := storedFileSizesForTest(w)
	if err != nil {
		t.Fatal(err)
	}
	if total != 0 || len(files) != 0 {
		t.Fatalf("vanished file counted: total=%d files=%v", total, files)
	}
}

func TestLoadInitializesStoredSizeCache(t *testing.T) {
	at := time.Now()
	w, _ := pruneStorageFixture(t, at)
	infoCalls := 0
	w.fileInfo = func(ent os.DirEntry) (os.FileInfo, error) {
		infoCalls++
		return ent.Info()
	}
	if err := w.load(); err != nil {
		t.Fatal(err)
	}
	if infoCalls == 0 || w.storedSizes == nil || !w.lastStoredSizeScan.Equal(at) {
		t.Fatalf("load did not prime stored sizes: infos=%d scan=%s map=%v", infoCalls, w.lastStoredSizeScan, w.storedSizes)
	}
}

func TestTrackStoredPathIgnoresFileVanishingAfterWrite(t *testing.T) {
	at := time.Now()
	w, item := pruneStorageFixture(t, at)
	path := slicePath(w.Dir, item.ID)
	w.fileStat = func(got string) (os.FileInfo, error) {
		if got == path {
			_ = os.Remove(got)
			return nil, os.ErrNotExist
		}
		return os.Stat(got)
	}
	write(t, path, "rewritten, then removed")
	if err := w.trackStoredPath(path); err != nil {
		t.Fatalf("vanished path tracking error: %v", err)
	}
	w.storageMu.Lock()
	_, tracked := w.storedSizes[path]
	w.storageMu.Unlock()
	if tracked {
		t.Fatalf("vanished path remains in size cache: %s", path)
	}
}

func TestSaveAndWatchIgnoreFileVanishingAfterWrite(t *testing.T) {
	t.Run("save", func(t *testing.T) {
		at := time.Now()
		w, item := pruneStorageFixture(t, at)
		item.Errors = append(item.Errors, "save update")
		w.document.Slices[0] = item
		w.markSliceDirty(item.ID)
		vanishOnStat := func(path string) (os.FileInfo, error) {
			if path == slicePath(w.Dir, item.ID) {
				_ = os.Remove(path)
				return nil, os.ErrNotExist
			}
			return os.Stat(path)
		}
		w.fileStat = vanishOnStat
		if err := w.save(); err != nil {
			t.Fatalf("save failed after written file vanished: %v", err)
		}
		w.storageMu.Lock()
		_, tracked := w.storedSizes[slicePath(w.Dir, item.ID)]
		w.storageMu.Unlock()
		if tracked {
			t.Fatal("save retained the vanished path in its size cache")
		}
	})

	t.Run("Watch", func(t *testing.T) {
		at := time.Now()
		w, item := pruneStorageFixture(t, at)
		w.fileStat = func(path string) (os.FileInfo, error) {
			if path == slicePath(w.Dir, item.ID) {
				_ = os.Remove(path)
				return nil, os.ErrNotExist
			}
			return os.Stat(path)
		}
		w.newTicker = func(time.Duration) watchTick {
			item.Errors = append(item.Errors, "watch update")
			w.document.Slices[0] = item
			w.markSliceDirty(item.ID)
			return watchTick{stop: func() {}}
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if err := w.Watch(ctx); err != nil {
			t.Fatalf("Watch failed after written file vanished: %v", err)
		}
		w.storageMu.Lock()
		_, tracked := w.storedSizes[slicePath(w.Dir, item.ID)]
		w.storageMu.Unlock()
		if tracked {
			t.Fatal("Watch retained the vanished path in its size cache")
		}
	})
}

func TestPruneKeepsExpiredCleanupWhenDailyScanFails(t *testing.T) {
	at := time.Now()
	w, expired := pruneStorageFixture(t, at)
	expired.End = at.Add(-w.Config.Keep.D() - time.Minute)
	w.document.Slices[0] = expired
	write(t, slicePath(w.Dir, expired.ID), "{}")
	write(t, slicePath(w.Dir, "unexpired"), "{}")
	w.document.Slices = append(w.document.Slices, Slice{ID: "unexpired", Start: at, End: at})
	if err := w.refreshStoredSizes(); err != nil {
		t.Fatal(err)
	}
	w.fileInfo = func(ent os.DirEntry) (os.FileInfo, error) {
		if ent.Name() == "unexpired.json" {
			return nil, errors.New("injected Info failure")
		}
		return ent.Info()
	}
	w.now = func() time.Time { return at.Add(24 * time.Hour) }
	if err := w.prune(); err == nil {
		t.Fatal("expected daily scan error")
	}
	if len(w.document.Slices) != 1 || w.document.Slices[0].ID != "unexpired" {
		t.Fatalf("expired slice was not removed before scan failure: %#v", w.document.Slices)
	}
	if _, err := os.Stat(slicePath(w.Dir, expired.ID)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expired file remains after scan error: %v", err)
	}
}

func hysteresisFixture(t *testing.T, n int) (*Watcher, time.Time) {
	t.Helper()
	_, dir, _, at := fixture(t)
	if err := os.MkdirAll(filepath.Join(dir, "slices"), 0700); err != nil {
		t.Fatal(err)
	}
	w := New("/proc", dir, Default(), nil)
	w.now = func() time.Time { return at }
	items := make([]Slice, 0, n+1)
	tiny := Slice{ID: "tiny", Target: "v", Kind: "D", Start: at.Add(-time.Hour), End: at.Add(-time.Hour)}
	items = append(items, tiny)
	for i := range n {
		items = append(items, Slice{ID: fmt.Sprintf("large-%03d", i), Target: "v", Kind: "D", Start: at.Add(time.Duration(i) * time.Minute), End: at.Add(time.Duration(i) * time.Minute), Errors: []string{strings.Repeat("x", 1000)}})
	}
	for _, item := range items {
		b, err := json.MarshalIndent(item, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		write(t, slicePath(dir, item.ID), string(b))
	}
	w.document.Slices = items
	if err := w.refreshStoredSizes(); err != nil {
		t.Fatal(err)
	}
	w.lastMaxBytesCheck = at
	return w, at
}

func TestMaxBytesPruneLeavesRoomBelowLimit(t *testing.T) {
	w, at := hysteresisFixture(t, 40)
	total, _, err := storedFileSizesForTest(w)
	if err != nil {
		t.Fatal(err)
	}
	w.Config.MaxBytes = total - 1
	infoCalls := 0
	w.fileInfo = func(ent os.DirEntry) (os.FileInfo, error) {
		infoCalls++
		return ent.Info()
	}
	w.now = func() time.Time { return at.Add(time.Minute) }
	if err := w.prune(); err != nil {
		t.Fatal(err)
	}
	if w.storedSizeTotal > w.Config.MaxBytes-w.Config.MaxBytes/10 {
		t.Fatalf("prune left %d bytes above hysteresis target %d", w.storedSizeTotal, w.Config.MaxBytes-w.Config.MaxBytes/10)
	}
	if w.storedSizeTotal <= w.Config.MaxBytes*80/100 {
		t.Fatalf("fixture did not leave a near-limit history after prune: %d/%d", w.storedSizeTotal, w.Config.MaxBytes)
	}
	sizeAfterClean := w.storedSizeTotal
	callsAfterPrune := infoCalls
	remaining := len(w.document.Slices)
	for i := range 5 {
		id := fmt.Sprintf("recent-%02d", i)
		item := Slice{ID: id, Target: "v", Kind: "D", Start: at.Add(time.Hour + time.Duration(i)*time.Minute), End: at.Add(time.Hour), Errors: []string{strings.Repeat("y", 300)}}
		w.document.Slices = append(w.document.Slices, item)
		w.markSliceDirty(id)
		w.now = func() time.Time { return at.Add(time.Duration(i+2) * time.Minute) }
		if err := w.save(); err != nil {
			t.Fatal(err)
		}
	}
	if len(w.document.Slices) != remaining+5 {
		t.Fatalf("slices removed before reaching cap: got %d want %d", len(w.document.Slices), remaining+5)
	}
	if growth := w.storedSizeTotal - sizeAfterClean; growth <= 0 || growth*10 >= w.Config.MaxBytes {
		t.Fatalf("test growth %d must be positive and below 10%% of cap %d", growth, w.Config.MaxBytes)
	}
	if infoCalls != callsAfterPrune {
		t.Fatalf("scan repeated after prune with reserve: before=%d after=%d", callsAfterPrune, infoCalls)
	}
}

func TestMaxBytesMinuteCheckDoesNotScanBetween90And100Percent(t *testing.T) {
	at := time.Now()
	w, _ := pruneStorageFixture(t, at)
	total, _, err := storedFileSizesForTest(w)
	if err != nil {
		t.Fatal(err)
	}
	w.Config.MaxBytes = total + total/20
	if total*100 < w.Config.MaxBytes*90 || total >= w.Config.MaxBytes {
		t.Fatalf("fixture usage %d/%d is not between 90%% and 100%%", total, w.Config.MaxBytes)
	}
	infoCalls := 0
	w.fileInfo = func(ent os.DirEntry) (os.FileInfo, error) {
		infoCalls++
		return ent.Info()
	}
	w.now = func() time.Time { return at.Add(time.Minute) }
	if err := w.prune(); err != nil {
		t.Fatal(err)
	}
	if infoCalls != 0 {
		t.Fatalf("minute check scanned at %d/%d bytes (between 90%% and 100%%)", total, w.Config.MaxBytes)
	}
	if len(w.document.Slices) != 1 {
		t.Fatalf("minute check deleted below-limit history: %d slices", len(w.document.Slices))
	}
}

func TestSamplerGapUsesThreadSelfWaitDelta(t *testing.T) {
	root, dir, _, at := fixture(t)
	w := New(root, dir, Default(), nil)
	w.clock = func() (time.Duration, time.Duration, error) { return time.Second, time.Second, nil }
	path := filepath.Join(root, "thread-self", "schedstat")
	rewrite(t, path, "0 1000000 0\n")
	if err := w.checkClock(at); err != nil {
		t.Fatal(err)
	}
	rewrite(t, path, "0 3000000 0\n")
	w.clock = func() (time.Duration, time.Duration, error) { return 2 * time.Second, 2 * time.Second, nil }
	if err := w.checkClock(at.Add(600 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	if len(w.document.Slices) != 1 || w.document.Slices[0].SelfWaitMS != 2 {
		t.Fatalf("self wait delta=%#v", w.document.Slices)
	}
	rewrite(t, path, "malformed\n")
	w.lastAny = at.Add(time.Second)
	if err := w.checkClock(at.Add(time.Second)); err == nil {
		t.Fatal("schedstat read error was hidden")
	}
}

func TestJournalCollectionDoesNotBlockCaller(t *testing.T) {
	root, dir, _, at := fixture(t)
	w := New(root, dir, Default(), nil)
	defer w.closeAll()
	fake := filepath.Join(root, "bin")
	if err := os.MkdirAll(fake, 0700); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(fake, "journalctl"), "#!/bin/sh\n/bin/sleep 0.3\n")
	if err := os.Chmod(filepath.Join(fake, "journalctl"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", fake)
	started := time.Now()
	w.queueJournal("async", at, at.Add(time.Second))
	if time.Since(started) > 50*time.Millisecond {
		t.Fatal("journal command blocked sampler")
	}
}

func TestMergedEpisodeKeepsCounterAndSamples(t *testing.T) {
	root, dir, _, at := fixture(t)
	stubJournalctl(t)
	w := New(root, dir, Default(), nil)
	defer w.closeAll()
	w.now = func() time.Time { return at.Add(10 * time.Second) }
	old := Slice{ID: "original", Target: "victim", PID: 4321, Starttime: 100, Start: at, End: at.Add(time.Second), Samples: []Sample{{AtMS: -1000, State: "D"}}}
	w.document.Slices = []Slice{old}
	s := &targetState{Target: Target{Name: "victim", PID: 4321, Start: 100}, ring: []Sample{{At: at.Add(2 * time.Second), State: "D"}}}
	e := &episode{start: at.Add(2 * time.Second), end: at.Add(3 * time.Second), kind: "D"}
	if err := w.writeSlice(s, e); err != nil {
		t.Fatal(err)
	}
	got := w.document.Slices[0]
	if got.Merged != 1 || len(got.Samples) != 2 || got.ID != "original" {
		t.Fatalf("merge lost history or count: %#v", got)
	}
}

// Слияние двух эпизодов D по 10 с с паузой 8 с: каждый сэмпл слитого среза (Start+AtMS) — на моменте опроса с тем же
// состоянием, без дублей. Опросы второго эпизода сдвинуты на 37 мс от сетки первого, как у настоящего таймера: отсчёт AtMS
// от начала нового эпизода ставит их на моменты, где опроса не было (тикет merge-atms).
func TestMergedSliceSamplesOnTimeline(t *testing.T) {
	root, dir, _, at := fixture(t)
	stubJournalctl(t)
	w := New(root, dir, Default(), nil)
	defer w.closeAll()
	ctx := w.Config.Context.D()
	state := func(m time.Time) string {
		if !m.Before(at) && !m.After(at.Add(10*time.Second)) || !m.Before(at.Add(18*time.Second)) && !m.After(at.Add(28*time.Second)) {
			return "D"
		}
		return "S"
	}
	polls := map[time.Time]string{}
	var old []Sample
	for m := at.Add(-ctx); !m.After(at.Add(10*time.Second + ctx)); m = m.Add(100 * time.Millisecond) {
		polls[m] = state(m)
		old = append(old, Sample{At: m, AtMS: m.Sub(at).Milliseconds(), State: state(m)})
	}
	var ring []Sample
	for m := at.Add(10*time.Second + ctx + 37*time.Millisecond); !m.After(at.Add(28*time.Second + ctx)); m = m.Add(100 * time.Millisecond) {
		polls[m] = state(m)
		ring = append(ring, Sample{At: m, State: state(m)})
	}
	w.now = func() time.Time { return at.Add(28*time.Second + ctx) }
	w.document.Slices = []Slice{{ID: "first", Target: "victim", PID: 4321, Starttime: 100, Start: at, End: at.Add(10 * time.Second), Samples: old}}
	s := &targetState{Target: Target{Name: "victim", PID: 4321, Start: 100}, ring: ring}
	if err := w.writeSlice(s, &episode{start: at.Add(18 * time.Second), end: at.Add(28 * time.Second), kind: "D"}); err != nil {
		t.Fatal(err)
	}
	got := w.document.Slices[0]
	if got.Merged != 1 || len(got.Samples) != len(polls) {
		t.Fatalf("слияние %d, сэмплов %d, опросов %d", got.Merged, len(got.Samples), len(polls))
	}
	seen := map[int64]bool{}
	for _, x := range got.Samples {
		m := got.Start.Add(time.Duration(x.AtMS) * time.Millisecond)
		st, ok := polls[m]
		if !ok || st != x.State || seen[x.AtMS] {
			t.Fatalf("сэмпл AtMS %d (%s): опрос %v, состояние опроса %q, дубль %v", x.AtMS, x.State, ok, st, seen[x.AtMS])
		}
		seen[x.AtMS] = true
	}
}

func TestMergedCountSurvivesLaterSliceUpdateOnDisk(t *testing.T) {
	root, dir, _, at := fixture(t)
	w := New(root, dir, Default(), nil)
	defer w.closeAll()
	w.now = func() time.Time { return at.Add(10 * time.Second) }
	stubJournalctl(t)
	old := Slice{ID: "original", Target: "victim", PID: 4321, Starttime: 100, Start: at, End: at.Add(time.Second)}
	w.document.Slices = []Slice{old}
	s := &targetState{Target: Target{Name: "victim", PID: 4321, Start: 100}, ring: []Sample{{At: at.Add(2 * time.Second), State: "D"}}}
	merged := &episode{start: at.Add(2 * time.Second), end: at.Add(3 * time.Second), kind: "D"}
	if err := w.writeSlice(s, merged); err != nil {
		t.Fatal(err)
	}
	update := &episode{start: at.Add(2 * time.Second), end: at.Add(4 * time.Second), kind: "D", detected: true, sliceID: merged.sliceID}
	s.ring = append(s.ring, Sample{At: at.Add(4 * time.Second), AtMS: 4000, State: "D"})
	if err := w.writeSlice(s, update); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(dir, "slices", "original.json"))
	if err != nil {
		t.Fatal(err)
	}
	var saved Slice
	if err := json.Unmarshal(b, &saved); err != nil {
		t.Fatal(err)
	}
	if saved.Merged != 1 {
		t.Fatalf("later update lost merged counter on disk: %#v", saved)
	}
}

func TestTargetSummaryReportedOnDiscovery(t *testing.T) {
	root, dir, pid, _ := fixture(t)
	w, s := setupState(t, root, dir, pid)
	s.close()
	w.states = map[int]*targetState{}
	var line string
	var missing []string
	w.OnTargets = func(summary string, m []string) { line, missing = summary, m }
	if err := w.discover(); err != nil {
		t.Fatal(err)
	}
	// заданные -pid цели: строка о них, свои цели (kwin…) не «отсутствуют»
	if line != fmt.Sprintf("цели: victim pid %d", pid) || len(missing) != 0 {
		t.Fatalf("заданные цели: %q, отсутствуют %v", line, missing)
	}
	own := New(root, dir, Default(), nil)
	defer own.closeAll()
	own.OnTargets = func(summary string, m []string) { line, missing = summary, m }
	if err := own.discover(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(line, "цели:") || !strings.Contains(line, "рендереров 0") || !strings.Contains(line, "kwin отсутствует") || len(missing) != 4 {
		t.Fatalf("свои цели: %q, отсутствуют %v", line, missing)
	}
}

func TestTargetSummaryGivenPIDGone(t *testing.T) {
	root, dir, _, _ := fixture(t)
	w := New(root, dir, Default(), []Target{{Name: "gone", PID: 999999, Main: true}})
	defer w.closeAll()
	var line string
	var missing []string
	w.OnTargets = func(summary string, m []string) { line, missing = summary, m }
	if err := w.discover(); err != nil {
		t.Fatal(err)
	}
	if line != "цели: gone отсутствует" || len(missing) != 1 || missing[0] != "gone" {
		t.Fatalf("исчезнувшая заданная цель: %q, отсутствуют %v", line, missing)
	}
}

func TestTopScanAlsoDiscoversTargets(t *testing.T) {
	root, dir, pid, _ := fixture(t)
	rewrite(t, filepath.Join(root, fmt.Sprint(pid), "stat"), strings.Replace(statLine("S", 100), "(victim)", "(kwin_wayland)", 1))
	w := New(root, dir, Default(), nil)
	defer w.closeAll()
	_, _, _, targets, err := w.readTopProcesses(true, false)
	if err != nil {
		t.Fatal(err)
	}
	if got := targets[pid]; got.Name != "kwin" || got.Start != 100 {
		t.Fatalf("top scan target=%+v, want kwin with starttime 100", got)
	}
}

func procFixtureStat(pid, ppid, start int, comm string) []byte {
	fields := make([]string, 20)
	fields[0], fields[1], fields[19] = "S", fmt.Sprint(ppid), fmt.Sprint(start)
	for i := range fields {
		if fields[i] == "" {
			fields[i] = "0"
		}
	}
	return fmt.Appendf(nil, "%d (%s) %s\n", pid, comm, strings.Join(fields, " "))
}

func addChromeFixture(t *testing.T, root string, pid, ppid, start int, args ...string) {
	t.Helper()
	base := filepath.Join(root, fmt.Sprint(pid))
	write(t, filepath.Join(base, "stat"), string(procFixtureStat(pid, ppid, start, "chrome")))
	write(t, filepath.Join(base, "cmdline"), strings.Join(append([]string{"/opt/google/chrome/chrome"}, args...), "\x00")+"\x00")
	task := filepath.Join(base, "task", fmt.Sprint(pid))
	write(t, filepath.Join(task, "stat"), string(procFixtureStat(pid, ppid, start, "chrome")))
	write(t, filepath.Join(task, "schedstat"), "0 0 0\n")
	write(t, filepath.Join(task, "wchan"), "0\n")
}

func TestChromeTargetsExcludeHeadlessAndRequireBrowserAncestor(t *testing.T) {
	root, dir, _, _ := fixture(t)
	addChromeFixture(t, root, 100, 1, 10, "--profile-directory=Default") // аргументы через NUL, как у не переписавшего cmdline
	addChromeFixture(t, root, 101, 100, 11, "--type=zygote")
	addChromeFixture(t, root, 102, 101, 12, "--type=gpu-process")
	addChromeFixture(t, root, 103, 101, 13, "--type=renderer")
	addChromeFixture(t, root, 200, 1, 20, "--headless")
	addChromeFixture(t, root, 201, 200, 21, "--type=zygote", "--headless")
	addChromeFixture(t, root, 202, 201, 22, "--type=gpu-process", "--headless")
	addChromeFixture(t, root, 203, 201, 23, "--type=renderer")
	addChromeFixture(t, root, 300, 999, 30, "--type=renderer")
	w := New(root, dir, Default(), nil)
	defer w.closeAll()
	wanted, err := w.findTargets()
	if err != nil {
		t.Fatal(err)
	}
	for _, pid := range []int{100, 102, 103} {
		if _, ok := wanted[pid]; !ok {
			t.Errorf("user Chrome process %d missing from targets", pid)
		}
	}
	for _, pid := range []int{101, 200, 201, 202, 203, 300} {
		if _, ok := wanted[pid]; ok {
			t.Errorf("non-user Chrome process %d unexpectedly targeted", pid)
		}
	}
}

func TestChromeTargetSummaryStableAndRendererCountDoesNotAnnounce(t *testing.T) {
	w := New("", "", Default(), nil)
	var calls int
	var last string
	w.OnTargets = func(summary string, _ []string) { calls++; last = summary }
	w.states = map[int]*targetState{
		20: {Target: Target{Name: "chrome", PID: 20, Start: 2, Main: true}},
		10: {Target: Target{Name: "chrome", PID: 10, Start: 1, Main: true}},
		30: {Target: Target{Name: "chrome-gpu", PID: 30, Start: 3, Main: true}},
		40: {Target: Target{Name: "chrome-renderer", PID: 40}},
	}
	for i := range 100 {
		w.reportTargets()
		if !strings.Contains(w.targetSummary, "chrome pid 10, chrome pid 20") {
			t.Fatalf("call %d: unstable target order: %q", i, w.targetSummary)
		}
	}
	if calls != 1 || !strings.Contains(last, "chrome pid 10, chrome pid 20") {
		t.Fatalf("unstable target summary: calls=%d summary=%q", calls, last)
	}
	w.states[41] = &targetState{Target: Target{Name: "chrome-renderer", PID: 41}}
	w.reportTargets()
	if calls != 1 || !strings.Contains(w.targetSummary, "рендереров 2") {
		t.Fatalf("renderer count change announced or omitted: calls=%d summary=%q", calls, w.targetSummary)
	}
	w.states[10] = &targetState{Target: Target{Name: "chrome", PID: 11, Start: 1, Main: true}}
	w.reportTargets()
	if calls != 2 {
		t.Fatalf("main target change did not announce: calls=%d", calls)
	}
}

func TestThreadReadErrorsAreKeptForSlice(t *testing.T) {
	root, _, pid, at := fixture(t)
	w, s := setupState(t, root, filepath.Join(root, "out"), pid)
	defer w.closeAll()
	rewrite(t, filepath.Join(root, fmt.Sprint(pid), "task", fmt.Sprint(pid), "schedstat"), "broken\n")
	if err := w.sample(s, at); err != nil {
		t.Fatal(err)
	}
	item := w.makeSlice(s, &episode{start: at, end: at, kind: "D"}, false)
	if len(item.Errors) == 0 || !strings.Contains(item.Errors[len(item.Errors)-1], "schedstat") {
		t.Fatalf("schedstat error missing from slice: %#v", item.Errors)
	}
}

// Процесс умер между открытием и чтением /proc/<pid>/stat: чтение даёт ESRCH, это «исчез», а не сбой сторожа.
func TestProcGoneTreatsESRCHAsVanished(t *testing.T) {
	esrch := &fs.PathError{Op: "read", Path: "/proc/1/stat", Err: syscall.ESRCH}
	if !procGone(esrch) || !procUnreadable(esrch) {
		t.Fatalf("ESRCH not treated as vanished process")
	}
	if !procUnreadable(&fs.PathError{Op: "open", Path: "/proc/1/stat", Err: fs.ErrPermission}) {
		t.Fatalf("permission denied not treated as unreadable")
	}
	if procGone(&fs.PathError{Op: "open", Path: "/proc/1/stat", Err: fs.ErrPermission}) || procUnreadable(errors.New("io")) {
		t.Fatalf("other errors treated as vanished")
	}
}

// Отчёт читает срезы без блокировки: чистка демона может удалить файл между чтением каталога и чтением файла.
// Пропавший файл — удалённый срез, не ошибка отчёта (висячая ссылка воспроизводит это окно детерминированно).
func TestReportSkipsSliceRemovedDuringRead(t *testing.T) {
	dir := t.TempDir()
	at := time.Now()
	if err := os.MkdirAll(filepath.Join(dir, "slices"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := writeJSONAtomic(slicePath(dir, "kept"), Slice{ID: "kept", Target: "v", Start: at, End: at}); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dir, "gone"), slicePath(dir, "removed")); err != nil {
		t.Fatal(err)
	}
	d, err := ReadReport(dir, at.Add(-time.Hour))
	if err != nil {
		t.Fatalf("removed slice broke the report: %v", err)
	}
	if len(d.Slices) != 1 || d.Slices[0].ID != "kept" {
		t.Fatalf("slices = %#v, want only kept", d.Slices)
	}
}

// Слияние сэмплов среза (обновление в памяти и слияние с файлом на диске) склеивает пересекающиеся окна:
// дубли не соседние. На машине 01.11 файл среза вырос до 14,6 МБ — 105 817 сэмплов, из них уникальных 129.
func TestDedupeSamplesRemovesOverlapOfMergedWindows(t *testing.T) {
	merged := []Sample{{AtMS: 0}, {AtMS: 50}, {AtMS: 100}}
	for range 10 { // десять сохранений: каждое склеивает старое с новым окном
		merged = dedupeSamples(append(merged, Sample{AtMS: 50}, Sample{AtMS: 100}, Sample{AtMS: 150}))
		merged = dedupeSamples(append(slices.Clone(merged), merged...))
	}
	got := make([]int64, 0, len(merged))
	for _, s := range merged {
		got = append(got, s.AtMS)
	}
	if want := []int64{0, 50, 100, 150}; !slices.Equal(got, want) {
		t.Fatalf("samples after merges = %v, want %v", got, want)
	}
}

// TestCloseAllWaitsJournalCollection — closeAll дожидается сбора журнала среза: иначе остановка демона теряет сбор
// последнего эпизода, а тест чистит TempDir, пока горутина пишет journal-<id>.json (тикет gui-journal-flake).
func TestCloseAllWaitsJournalCollection(t *testing.T) {
	root, dir, pid, at := fixture(t)
	w, _ := setupState(t, root, dir, pid)
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "journalctl"), []byte("#!/bin/sh\n/usr/bin/sleep 0.3\necho collected\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	w.queueJournal("wait-check", at, at.Add(time.Second))
	w.closeAll()
	if _, err := os.Stat(filepath.Join(dir, "journal-wait-check.json")); err != nil {
		t.Fatalf("closeAll returned before the journal collection finished: %v", err)
	}
}
