package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/cpuwatch"
	"github.com/aiseeq/aguard/internal/orphans"
	"github.com/aiseeq/aguard/internal/policy"
	"github.com/aiseeq/akit/v2/proc"
	"github.com/aiseeq/akit/v2/session"
)

func TestOrphansRoundActCallsStopOnlyForReap(t *testing.T) {
	for _, tc := range []struct {
		name      string
		awake     time.Duration
		cpuTicks  uint64
		ioErr     bool
		lock      bool
		noLocks   bool
		graft     bool
		wantStops int
		wantBusy  bool
	}{
		{name: "no progress", awake: 2 * time.Hour, wantStops: 1},
		{name: "progress", awake: 2 * time.Hour, cpuTicks: 3700, wantBusy: true},
		{name: "unknown measurement", awake: 2 * time.Hour, ioErr: true, wantBusy: true},
		{name: "waiting for lock", awake: 2 * time.Hour, lock: true},
		{name: "unknown lock measurement", awake: 2 * time.Hour, noLocks: true},
		{name: "graft wait not visible after quiet window", awake: 2 * time.Hour, graft: true, wantBusy: true},
		{name: "window incomplete", awake: 90 * time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := quietTestApp(t)
			a.stateDir = filepath.Join(a.home, "state")
			a.procDir, a.cgroupDir = t.TempDir(), t.TempDir()
			if err := os.MkdirAll(a.dir("orphans"), 0o700); err != nil {
				t.Fatal(err)
			}
			now := time.Unix(1_800_000_000, 0)
			awake := tc.awake
			p := &proc.Proc{Pid: 12345, UID: os.Getuid(), Session: 555, SessionID: "dead-session", Comm: "worker", Args: "worker", Start: 77, StartRaw: "77", StartAt: now.Add(-2 * time.Hour)}
			writeFakeProcFile(t, filepath.Join(a.procDir, "stat"), "btime 1000000000\n")
			writeFakeProcFile(t, filepath.Join(a.procDir, "12345", "stat"), fakeProcStat(12345, 77, tc.cpuTicks, 0))
			writeFakeProcFile(t, filepath.Join(a.procDir, "12345", "io"), "rchar: 0\nwchar: 0\n")
			if tc.graft {
				if err := os.MkdirAll(filepath.Join(a.procDir, "12345", "fd"), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink("/usr/bin/graft", filepath.Join(a.procDir, "12345", "exe")); err != nil {
					t.Fatal(err)
				}
			}
			locks := ""
			if tc.lock {
				locks = "1: -> FLOCK ADVISORY WRITE 12345 08:01:42 17 0 EOF\n"
			}
			if !tc.noLocks {
				writeFakeProcFile(t, filepath.Join(a.procDir, "locks"), locks)
			}
			a.orphansNow = func() time.Time { return now }
			a.orphansAwake = func() time.Duration { return awake }
			a.orphansSnapshot = func(_ string, _ int, at time.Time) (*proc.Snapshot, error) {
				return &proc.Snapshot{Now: at, Procs: map[int]*proc.Proc{p.Pid: p}}, nil
			}
			a.orphansAlive = func() (map[string]session.Info, error) { return map[string]session.Info{}, nil }
			if tc.ioErr {
				a.orphansIO = func(string, *cpuwatch.Process) error { return errors.New("unknown IO") }
			}
			st := &orphans.State{
				Seen: map[string]time.Time{(orphans.SessionKey{Pid: 555, ID: "dead-session"}).String(): now.Add(-5 * time.Hour)},
				Windows: map[string]orphans.WindowBase{"12345@77": {
					At: now.Add(-time.Hour), Awake: time.Hour, BootID: "test-boot", Known: true,
					Counters: map[string]orphans.Counters{"12345@77": {}},
				}},
			}
			if tc.graft {
				st.LockSince = map[string]time.Time{"12345@77": now.Add(-time.Hour)}
			}
			if err := st.Save(a.orphansState()); err != nil {
				t.Fatal(err)
			}
			stops := 0
			a.orphansStop = func(_ context.Context, trees []*orphans.Tree, _ time.Duration, _ string) []orphans.Outcome {
				stops++
				if len(trees) != 1 || trees[0].Verdict != orphans.Reap {
					t.Fatalf("Stop получил неверный план: %+v", trees)
				}
				return nil
			}
			cfg := orphans.Default(a.home)
			cfg.Mode = orphans.ModeAct
			if err := a.orphansRound(t.Context(), &cfg, false); err != nil {
				t.Fatal(err)
			}
			if stops != tc.wantStops {
				t.Fatalf("Stop вызван %d раз, ожидалось %d", stops, tc.wantStops)
			}
			loaded, err := orphans.LoadState(a.orphansState())
			if err != nil {
				t.Fatal(err)
			}
			if got := !loaded.Busy["12345@77"].IsZero(); got != tc.wantBusy {
				t.Fatalf("Busy отмечен %v, ожидалось %v", got, tc.wantBusy)
			}
		})
	}
}

func TestOrphansActWaitedLockRequiresFreshFullWindow(t *testing.T) {
	a := quietTestApp(t)
	a.stateDir = filepath.Join(a.home, "state")
	a.procDir, a.cgroupDir = t.TempDir(), t.TempDir()
	if err := os.MkdirAll(a.dir("orphans"), 0o700); err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1_800_000_000, 0)
	awake := 2 * time.Hour
	p := &proc.Proc{Pid: 12345, UID: os.Getuid(), Session: 555, SessionID: "dead-session", Comm: "worker", Args: "worker", Start: 77, StartRaw: "77", StartAt: now.Add(-3 * time.Hour)}
	writeFakeProcFile(t, filepath.Join(a.procDir, "stat"), "btime 1000000000\n")
	writeFakeProcFile(t, filepath.Join(a.procDir, "12345", "stat"), fakeProcStat(12345, 77, 0, 0))
	writeFakeProcFile(t, filepath.Join(a.procDir, "12345", "io"), "rchar: 0\nwchar: 0\n")
	locksPath := filepath.Join(a.procDir, "locks")
	writeFakeProcFile(t, locksPath, "1: -> FLOCK ADVISORY WRITE 12345 08:01:42 17 0 EOF\n")
	a.orphansNow = func() time.Time { return now }
	a.orphansAwake = func() time.Duration { return awake }
	a.orphansSnapshot = func(_ string, _ int, at time.Time) (*proc.Snapshot, error) {
		return &proc.Snapshot{Now: at, Procs: map[int]*proc.Proc{p.Pid: p}}, nil
	}
	a.orphansAlive = func() (map[string]session.Info, error) { return map[string]session.Info{}, nil }
	key := "12345@77"
	st := &orphans.State{
		Seen:    map[string]time.Time{(orphans.SessionKey{Pid: 555, ID: "dead-session"}).String(): now.Add(-5 * time.Hour)},
		Windows: map[string]orphans.WindowBase{key: {At: now.Add(-55 * time.Minute), Awake: awake - 55*time.Minute, BootID: "test-boot", Known: true, Counters: map[string]orphans.Counters{key: {}}}},
	}
	if err := st.Save(a.orphansState()); err != nil {
		t.Fatal(err)
	}
	stops := 0
	a.orphansStop = func(context.Context, []*orphans.Tree, time.Duration, string) []orphans.Outcome { stops++; return nil }
	cfg := orphans.Default(a.home)
	cfg.Mode = orphans.ModeAct
	if err := a.orphansRound(t.Context(), &cfg, false); err != nil {
		t.Fatal(err)
	}
	loaded, err := orphans.LoadState(a.orphansState())
	if err != nil || !loaded.Windows[key].At.Equal(now) {
		t.Fatalf("замок не перезапустил окно: base=%+v err=%v", loaded.Windows[key], err)
	}
	if stops != 0 {
		t.Fatalf("Stop вызван во время ожидания: %d", stops)
	}

	if err := os.WriteFile(locksPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	now = now.Add(5 * time.Minute)
	awake += 5 * time.Minute
	if err := a.orphansRound(t.Context(), &cfg, false); err != nil {
		t.Fatal(err)
	}
	if stops != 0 {
		t.Fatalf("закрытие старого окна вызвало Stop: %d", stops)
	}

	now = now.Add(time.Hour)
	awake += time.Hour
	if err := a.orphansRound(t.Context(), &cfg, false); err != nil {
		t.Fatal(err)
	}
	if stops != 1 {
		t.Fatalf("после полного окна без замка Stop вызван %d раз, ожидался 1", stops)
	}
}

func TestOrphansRoundDoesNotReadLocksWithoutTrees(t *testing.T) {
	a := quietTestApp(t)
	a.stateDir = filepath.Join(a.home, "state")
	a.procDir, a.cgroupDir = t.TempDir(), t.TempDir()
	if err := os.MkdirAll(a.dir("orphans"), 0o700); err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	a.log = slog.New(slog.NewTextHandler(&logs, nil))
	a.orphansNow = func() time.Time { return time.Unix(1_800_000_000, 0) }
	a.orphansAwake = func() time.Duration { return time.Hour }
	a.orphansSnapshot = func(_ string, _ int, at time.Time) (*proc.Snapshot, error) {
		return &proc.Snapshot{Now: at, Procs: map[int]*proc.Proc{}}, nil
	}
	cfg := orphans.Default(a.home)
	if err := a.orphansRound(t.Context(), &cfg, false); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(logs.String(), "ожидание замка неизвестно") {
		t.Fatalf("без деревьев пытался читать /proc/locks: %s", logs.String())
	}
	if _, err := os.Stat(filepath.Join(a.procDir, "locks")); !os.IsNotExist(err) {
		t.Fatalf("тестовый /proc/locks неожиданно прочитан/создан: %v", err)
	}
}

func TestOrphansLockReadWarningAndWaitDoesNotNotify(t *testing.T) {
	var logs bytes.Buffer
	a := quietTestApp(t)
	a.log = slog.New(slog.NewTextHandler(&logs, nil))
	warnOrphanLocks(a, errors.New("parse proc locks"))
	if !strings.Contains(logs.String(), "ожидание замка неизвестно") {
		t.Fatalf("нет предупреждения об ошибке чтения: %s", logs.String())
	}

	_, _, trees, info, state, now := busyOrphanFixture(t)
	trees[0].Verdict = orphans.Wait
	trees[0].Reason = "окно прогресса ещё не закрыто"
	called := false
	a.orphansBusySend = func(session.Info, bool, string) error { called = true; return nil }
	cfg := &orphans.Config{Lead: "lead"}
	alive := map[string]session.Info{"lead": {Pid: 44, Name: "lead", SocketPath: "unused"}}
	a.orphansBusyAct(cfg, trees, info, alive, &state, now)
	if called {
		t.Fatal("письмо отправлено для Wait")
	}
}

func newLongLockWaitRound(t *testing.T, unknown bool) (*app, *orphans.Config, *time.Time, *time.Duration, *int, string) {
	t.Helper()
	a := quietTestApp(t)
	a.stateDir = filepath.Join(a.home, "state")
	a.procDir, a.cgroupDir = t.TempDir(), t.TempDir()
	if err := os.MkdirAll(a.dir("orphans"), 0o700); err != nil {
		t.Fatal(err)
	}
	clock := time.Unix(1_800_000_000, 0)
	awake := 100 * time.Hour
	root := &proc.Proc{Pid: 12345, UID: os.Getuid(), Session: 555, SessionID: "dead-session", Comm: "worker", Args: "worker", Start: 77, StartRaw: "77", StartAt: clock.Add(-200 * time.Hour)}
	child := &proc.Proc{Pid: 12346, Ppid: root.Pid, UID: os.Getuid(), Session: root.Session, SessionID: root.SessionID, Comm: "child", Args: "child", Start: 78, StartRaw: "78", StartAt: root.StartAt.Add(time.Second)}
	writeFakeProcFile(t, filepath.Join(a.procDir, "stat"), "btime 1000000000\n")
	for _, p := range []*proc.Proc{root, child} {
		writeFakeProcFile(t, filepath.Join(a.procDir, fmt.Sprint(p.Pid), "stat"), fakeProcStat(p.Pid, p.Start, 0, 0))
		writeFakeProcFile(t, filepath.Join(a.procDir, fmt.Sprint(p.Pid), "io"), "rchar: 0\nwchar: 0\n")
	}
	locksPath := filepath.Join(a.procDir, "locks")
	if !unknown {
		writeFakeProcFile(t, locksPath, "1: -> POSIX ADVISORY WRITE 12346 08:01:42 17 0 EOF\n")
	}
	a.orphansNow = func() time.Time { return clock }
	a.orphansAwake = func() time.Duration { return awake }
	a.orphansSnapshot = func(_ string, _ int, at time.Time) (*proc.Snapshot, error) {
		return &proc.Snapshot{Now: at, Procs: map[int]*proc.Proc{root.Pid: root, child.Pid: child}}, nil
	}
	a.orphansAlive = func() (map[string]session.Info, error) {
		return map[string]session.Info{"lead": {Pid: 44, Name: "lead", SocketPath: "injected"}}, nil
	}
	sends := 0
	a.orphansBusySend = func(_ session.Info, _ bool, message string) error {
		sends++
		if unknown && !strings.Contains(message, "ожидание замка неизвестно") {
			t.Errorf("для неизвестного замера ушло неверное письмо: %s", message)
		}
		if !unknown && !strings.Contains(message, "ждёт замка, снимать — решение мастера") {
			t.Errorf("для ожидающего дерева ушло неверное письмо: %s", message)
		}
		return nil
	}
	key := "12345@77"
	st := &orphans.State{
		Seen:    map[string]time.Time{(orphans.SessionKey{Pid: 555, ID: "dead-session"}).String(): clock.Add(-100 * time.Hour)},
		Windows: map[string]orphans.WindowBase{key: {At: clock.Add(-2 * time.Hour), Awake: awake - 2*time.Hour, BootID: "test-boot", Known: true, Counters: map[string]orphans.Counters{key: {}}}},
	}
	if err := st.Save(a.orphansState()); err != nil {
		t.Fatal(err)
	}
	cfg := orphans.Default(a.home)
	cfg.Mode = orphans.ModeAct
	cfg.MinDead = policy.Duration(time.Hour)
	return a, &cfg, &clock, &awake, &sends, locksPath
}

func TestOrphansLongLockWaitNotifiesWithoutStoppingAndPersistsAcrossRounds(t *testing.T) {
	a, cfg, now, awake, sends, _ := newLongLockWaitRound(t, false)
	stops := 0
	a.orphansStop = func(context.Context, []*orphans.Tree, time.Duration, string) []orphans.Outcome { stops++; return nil }
	for _, elapsed := range []time.Duration{0, time.Hour, 25 * time.Hour, 50 * time.Hour} {
		*now = time.Unix(1_800_000_000, 0).Add(elapsed)
		*awake = 100*time.Hour + elapsed
		if err := a.orphansRound(t.Context(), cfg, false); err != nil {
			t.Fatal(err)
		}
		st, err := orphans.LoadState(a.orphansState())
		if err != nil {
			t.Fatal(err)
		}
		if elapsed == 0 && !st.LockSince["12345@77"].Equal(*now) {
			t.Fatalf("ожидание не записано в JSON состояние: %+v", st.LockSince)
		}
	}
	if stops != 0 {
		t.Fatalf("Stop вызван %d раз за длительное ожидание", stops)
	}
	if *sends != 3 {
		t.Fatalf("за 50 часов отправлено %d писем, ожидалось 3: на пороге и через каждые 24 часа", *sends)
	}
}

func TestOrphansInterruptedLockWaitStartsNewTimer(t *testing.T) {
	a, cfg, now, awake, sends, locksPath := newLongLockWaitRound(t, false)
	stops := 0
	a.orphansStop = func(context.Context, []*orphans.Tree, time.Duration, string) []orphans.Outcome { stops++; return nil }
	base := time.Unix(1_800_000_000, 0)
	for _, elapsed := range []time.Duration{0, 30 * time.Minute} {
		*now, *awake = base.Add(elapsed), 100*time.Hour+elapsed
		if elapsed != 0 {
			if err := os.WriteFile(locksPath, nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if err := a.orphansRound(t.Context(), cfg, false); err != nil {
			t.Fatal(err)
		}
	}
	st, err := orphans.LoadState(a.orphansState())
	if err != nil || !st.LockSince["12345@77"].IsZero() {
		t.Fatalf("известное отсутствие ожидания не сбросило таймер: since=%v err=%v", st.LockSince["12345@77"], err)
	}
	if err := os.WriteFile(locksPath, []byte("1: -> POSIX ADVISORY WRITE 12346 08:01:42 17 0 EOF\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, elapsed := range []time.Duration{31 * time.Minute, 90 * time.Minute, 91 * time.Minute} {
		*now, *awake = base.Add(elapsed), 100*time.Hour+elapsed
		if err := a.orphansRound(t.Context(), cfg, false); err != nil {
			t.Fatal(err)
		}
		if elapsed == 90*time.Minute && *sends != 0 {
			t.Fatalf("письмо ушло до полного нового min_dead: %d", *sends)
		}
	}
	if stops != 0 || *sends != 1 {
		t.Fatalf("после нового полного часа: Stop=%d писем=%d, ожидались 0 и 1", stops, *sends)
	}
}

func TestOrphansUnknownLockMeasurementWaitsFiftyHoursThenNotifies(t *testing.T) {
	a, cfg, now, awake, sends, _ := newLongLockWaitRound(t, true)
	stops := 0
	a.orphansStop = func(context.Context, []*orphans.Tree, time.Duration, string) []orphans.Outcome { stops++; return nil }
	base := time.Unix(1_800_000_000, 0)
	for _, elapsed := range []time.Duration{0, time.Hour, 25 * time.Hour, 50 * time.Hour} {
		*now, *awake = base.Add(elapsed), 100*time.Hour+elapsed
		if err := a.orphansRound(t.Context(), cfg, false); err != nil {
			t.Fatal(err)
		}
	}
	if stops != 0 || *sends != 3 {
		t.Fatalf("неизвестное ожидание за 50 часов: Stop=%d писем=%d, ожидались 0 и 3", stops, *sends)
	}
}

func TestOrphansProgressBusyIsReplacedByLockReasonAndRecovers(t *testing.T) {
	for _, unknown := range []bool{false, true} {
		name := "waiter"
		if unknown {
			name = "unknown lock sample"
		}
		t.Run(name, func(t *testing.T) {
			a, cfg, now, awake, _, locksPath := newLongLockWaitRound(t, false)
			if err := os.WriteFile(locksPath, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			// Close the seeded window with real CPU progress, establishing the old Busy reason.
			writeFakeProcFile(t, filepath.Join(a.procDir, "12345", "stat"), fakeProcStat(12345, 77, 3700, 0))
			var messages []string
			a.orphansBusySend = func(_ session.Info, _ bool, message string) error {
				messages = append(messages, message)
				return nil
			}
			stops := 0
			a.orphansStop = func(_ context.Context, trees []*orphans.Tree, _ time.Duration, _ string) []orphans.Outcome {
				stops++
				if len(trees) != 1 || trees[0].Verdict != orphans.Reap {
					t.Fatalf("Stop получил неверный план: %+v", trees)
				}
				return nil
			}
			base := *now
			if err := a.orphansRound(t.Context(), cfg, false); err != nil {
				t.Fatal(err)
			}
			if len(messages) != 1 || !strings.Contains(messages[0], "kill -TERM") {
				t.Fatalf("не отправлено исходное письмо о прогрессе: %q", messages)
			}

			if unknown {
				if err := os.Remove(locksPath); err != nil {
					t.Fatal(err)
				}
			} else if err := os.WriteFile(locksPath, []byte("1: -> POSIX ADVISORY WRITE 12346 08:01:42 17 0 EOF\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			for elapsed := 5 * time.Minute; elapsed <= 3*time.Hour; elapsed += 5 * time.Minute {
				*now, *awake = base.Add(elapsed), 100*time.Hour+elapsed
				if err := a.orphansRound(t.Context(), cfg, false); err != nil {
					t.Fatal(err)
				}
			}
			if stops != 0 {
				t.Fatalf("Stop вызван во время ожидания: %d", stops)
			}
			if len(messages) != 1 {
				t.Fatalf("смена причины до 24 часов повторила письмо: %d", len(messages))
			}
			*now, *awake = base.Add(24*time.Hour), 121*time.Hour
			if err := a.orphansRound(t.Context(), cfg, false); err != nil {
				t.Fatal(err)
			}
			if len(messages) != 2 {
				t.Fatalf("письмо об ожидании через 24 часа: %d, ожидалось 2 всего", len(messages))
			}
			want := "ждёт замка, снимать — решение мастера"
			if unknown {
				want = "ожидание замка неизвестно"
			}
			if !strings.Contains(messages[1], want) || strings.Contains(messages[1], "kill -TERM") || strings.Contains(messages[1], "podman ") {
				t.Fatalf("письмо не заменило старую причину на безопасную: %s", messages[1])
			}

			// Once the lock wait ends, a fresh complete progress window can reap the tree.
			if err := os.WriteFile(locksPath, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			*now, *awake = base.Add(24*time.Hour+5*time.Minute), 121*time.Hour+5*time.Minute
			if err := a.orphansRound(t.Context(), cfg, false); err != nil {
				t.Fatal(err)
			}
			for elapsed := 5 * time.Minute; elapsed <= time.Hour; elapsed += 5 * time.Minute {
				*now, *awake = base.Add(24*time.Hour+5*time.Minute+elapsed), 121*time.Hour+5*time.Minute+elapsed
				if err := a.orphansRound(t.Context(), cfg, false); err != nil {
					t.Fatal(err)
				}
			}
			if stops != 1 {
				t.Fatalf("после полного окна без ожидания Stop=%d, ожидался 1", stops)
			}
		})
	}
}
