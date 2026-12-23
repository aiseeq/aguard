package main

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/activity"
	"github.com/aiseeq/aguard/internal/ceiling"
	"github.com/aiseeq/akit/v2/session"
)

func scenarioScope(t *testing.T, slice, unit, events string) {
	dir := filepath.Join(slice, unit)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	for name, value := range map[string]string{"memory.stat": "file 0\nshmem 0\n", "memory.current": "0\n", "memory.max": "1073741824\n", "memory.events": events} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
}

func scenarioApp(home string) *app {
	return &app{home: home, log: slog.New(slog.DiscardHandler), act: activity.New(filepath.Join(home, "act"), time.Now()),
		ceilingAlive: map[string]session.Info{}, ceilingAliveAt: time.Now().Add(time.Hour),
		ceilingJournalSource: emptyCeilingJournalSource(),
	}
}

// сбой set-property не даёт второго письма о том же снятии
func TestCeilingSetFailureNoDuplicateNotice(t *testing.T) {
	home := t.TempDir()
	slice := filepath.Join(home, "cg")
	unit := "agent-demo-1.scope"
	scenarioScope(t, slice, unit, "oom_kill 1\n")
	if err := ceiling.Write(ceiling.StatePath(home, unit), ceiling.State{Unit: unit, Base: 2 << 30, By: "cl", OOMSeen: true, OOM: 0}); err != nil {
		t.Fatal(err)
	}
	old := ceilingSetProperty
	ceilingSetProperty = func(string, int64) error { return errors.New("unit not loaded") }
	t.Cleanup(func() { ceilingSetProperty = old })
	sent := 0
	a := scenarioApp(home)
	a.ceilingJournalSource = func(context.Context, string, time.Time) ([]oomVictim, time.Time, error) {
		return []oomVictim{{PID: 5, Name: "grow", RSS: 1 << 30}}, time.Now(), nil
	}
	a.ceilingNoticeSend = func(ceiling.State, []oomVictim, int64, int64, int64, map[string]session.Info, error) error {
		sent++
		return nil
	}
	for range 3 {
		if err := a.ceilingIteration(context.Background(), context.Background(), slice, 0, nil); err != nil {
			t.Fatal(err)
		}
	}
	t.Logf("notices for one OOM over 3 passes: %d", sent)
	if sent != 1 {
		t.Errorf("duplicate notices: %d", sent)
	}
}

// scope вернулся — отметка его пропажи (MissingAt) снимается
func TestCeilingMissingAtClearedOnReturn(t *testing.T) {
	home := t.TempDir()
	slice := filepath.Join(home, "cg")
	unit := "agent-demo-2.scope"
	path := ceiling.StatePath(home, unit)
	if err := ceiling.Write(path, ceiling.State{Unit: unit, Base: 1 << 30, By: "cl"}); err != nil {
		t.Fatal(err)
	}
	old := ceilingSetProperty
	ceilingSetProperty = func(string, int64) error { return nil }
	t.Cleanup(func() { ceilingSetProperty = old })
	a := scenarioApp(home)
	a.ceilingJournalSource = emptyCeilingJournalSource()
	if err := a.ceilingIteration(context.Background(), context.Background(), slice, 0, nil); err != nil {
		t.Fatal(err)
	}
	scenarioScope(t, slice, unit, "oom_kill 0\n")
	if err := a.ceilingIteration(context.Background(), context.Background(), slice, 0, nil); err != nil {
		t.Fatal(err)
	}
	st, err := ceiling.Read(path)
	if err != nil {
		t.Fatal(err)
	}
	if !st.MissingAt.IsZero() || st.MissingAttempts != 0 {
		t.Errorf("MissingAt survived: %+v", st)
	}
}

// scope исчез, письмо не уходит: попытки ограничены, состояние удаляется
func TestCeilingGoneSendFailureBounded(t *testing.T) {
	home := t.TempDir()
	unit := "agent-demo-3.scope"
	path := ceiling.StatePath(home, unit)
	if err := ceiling.Write(path, ceiling.State{Unit: unit, Base: 1 << 30, By: "cl", OOMSeen: true, OOM: 2, OOMNotified: 1}); err != nil {
		t.Fatal(err)
	}
	queries, sends := 0, 0
	a := scenarioApp(home)
	a.ceilingJournalSource = func(context.Context, string, time.Time) ([]oomVictim, time.Time, error) {
		queries++
		return []oomVictim{{PID: 5, Name: "grow", RSS: 1 << 30}}, time.Now(), nil
	}
	a.ceilingNoticeSend = func(_ ceiling.State, _ []oomVictim, count int64, _, _ int64, _ map[string]session.Info, _ error) error {
		sends++
		return errors.New("сессии demo нет")
	}
	for i := range 20 {
		cur, err := ceiling.Read(path)
		if err != nil {
			t.Logf("state removed after %d passes, journal queries=%d sends=%d", i, queries, sends)
			return
		}
		// сдвиг времени: последний опрос «раньше секунды назад»
		cur.MissingCheckAt = cur.MissingCheckAt.Add(-2 * time.Second)
		a.ceilingGone(context.Background(), path, cur)
	}
	t.Errorf("state never removed: queries=%d", queries)
}

// письмо в живом scope ушло без имён (журнал ещё не дописан), имена пришли позже — при исчезновении scope второго письма о том же нет
func TestCeilingGoneNoSecondLetterForCountedVictims(t *testing.T) {
	home := t.TempDir()
	unit := "agent-demo-4.scope"
	path := ceiling.StatePath(home, unit)
	notifiedAt := time.Now().Add(-10 * time.Second)
	if err := ceiling.Write(path, ceiling.State{Unit: unit, Base: 1 << 30, By: "cl", OOMSeen: true, OOM: 1, OOMNotified: 1}); err != nil {
		t.Fatal(err)
	}
	var counts []int64
	a := scenarioApp(home)
	a.ceilingJournalSource = func(context.Context, string, time.Time) ([]oomVictim, time.Time, error) {
		// строка ядра получена journald после fetchedAt первого письма
		return []oomVictim{{PID: 5, Name: "grow", RSS: 1 << 30}}, notifiedAt.Add(50 * time.Millisecond), nil
	}
	a.ceilingNoticeSend = func(_ ceiling.State, _ []oomVictim, count int64, _, _ int64, _ map[string]session.Info, _ error) error {
		counts = append(counts, count)
		return nil
	}
	cur, _ := ceiling.Read(path)
	a.ceilingGone(context.Background(), path, cur)
	t.Logf("letters after scope gone for an already-notified OOM: %v", counts)
	if len(counts) != 0 {
		t.Errorf("second letter for the same OOM, count=%v", counts)
	}
}

// SaveObserved не затирает ClaudePID, записанный cl между Read и записью наблюдателя
func TestCeilingObserverKeepsClaudePID(t *testing.T) {
	home := t.TempDir()
	unit := "agent-demo-5.scope"
	path := ceiling.StatePath(home, unit)
	if err := ceiling.Write(path, ceiling.State{Unit: unit, Base: 1 << 30, By: "cl", ClaudePID: 100}); err != nil {
		t.Fatal(err)
	}
	observed, _ := ceiling.Read(path)                                                                               // наблюдатель прочёл в начале прохода
	if _, err := ceiling.Update(path, func(s *ceiling.State) error { s.ClaudePID = 777; return nil }); err != nil { // cl: updateScopeClaudePID
		t.Fatal(err)
	}
	observed.OOMCursor = "observer cursor"
	if _, err := ceiling.SaveObserved(path, observed); err != nil {
		t.Fatal(err)
	}
	got, _ := ceiling.Read(path)
	t.Logf("ClaudePID after race: %d", got.ClaudePID)
	if got.ClaudePID != 777 {
		t.Errorf("cl's ClaudePID lost: %d", got.ClaudePID)
	}
}

// memory.current меняется почти каждый проход — состояние от этого не переписывается
func TestCeilingStateNotRewrittenWhenCurrentMoves(t *testing.T) {
	home := t.TempDir()
	slice := filepath.Join(home, "cg")
	unit := "agent-demo-6.scope"
	scenarioScope(t, slice, unit, "oom_kill 0\n")
	path := ceiling.StatePath(home, unit)
	if err := ceiling.Write(path, ceiling.State{Unit: unit, Base: 1 << 30, By: "cl"}); err != nil {
		t.Fatal(err)
	}
	a := scenarioApp(home)
	writes := 0
	var lastIno uint64
	for i := range 5 {
		if err := os.WriteFile(filepath.Join(slice, unit, "memory.current"), []byte(strings.Repeat("1", i+1)+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := a.ceilingIteration(context.Background(), context.Background(), slice, 0, nil); err != nil {
			t.Fatal(err)
		}
		fi, _ := os.Stat(path)
		ino := fi.Sys().(*syscall.Stat_t).Ino
		if ino != lastIno {
			writes++
			lastIno = ino
		}
	}
	t.Logf("state rewrites over 5 passes with moving memory.current: %d", writes)
}

func TestCeilingMemoryStatCacheThresholds(t *testing.T) {
	t.Run("current delta", func(t *testing.T) {
		a := scenarioApp(t.TempDir())
		path := filepath.Join(t.TempDir(), "memory.stat")
		if err := os.WriteFile(path, []byte("file 0\nshmem 0\n"), 0600); err != nil {
			t.Fatal(err)
		}
		reads := 0
		oldRead := ceilingReadStat
		ceilingReadStat = func(path string) (map[string]int64, error) { reads++; return oldRead(path) }
		t.Cleanup(func() { ceilingReadStat = oldRead })
		at := time.Unix(100, 0)
		first, err := a.ceilingMemoryStat("unit", path, 10<<20, false, at)
		if err != nil {
			t.Fatal(err)
		}
		for _, delta := range []int64{(1 << 20) - 1, 1 << 20} {
			if delta == 1<<20 { // новое базовое значение: ровно порог от первого чтения
				if _, err := a.ceilingMemoryStat("unit", path, (10<<20)+delta, false, at.Add(time.Second)); err != nil {
					t.Fatal(err)
				}
				if reads != 2 {
					t.Fatalf("read count at >=1 MiB delta = %d, want 2", reads)
				}
				break
			}
			got, err := a.ceilingMemoryStat("unit", path, (10<<20)+delta, false, at.Add(time.Second))
			if err != nil {
				t.Fatal(err)
			}
			if reads != 1 || got["shmem"] != first["shmem"] {
				t.Fatalf("read count below threshold=%d, values=%v", reads, got)
			}
		}
	})
	t.Run("five seconds", func(t *testing.T) {
		a := scenarioApp(t.TempDir())
		path := filepath.Join(t.TempDir(), "memory.stat")
		if err := os.WriteFile(path, []byte("file 0\nshmem 0\n"), 0600); err != nil {
			t.Fatal(err)
		}
		reads := 0
		oldRead := ceilingReadStat
		ceilingReadStat = func(path string) (map[string]int64, error) { reads++; return oldRead(path) }
		t.Cleanup(func() { ceilingReadStat = oldRead })
		at := time.Unix(200, 0)
		for _, elapsed := range []time.Duration{0, 5*time.Second - time.Nanosecond, 5 * time.Second} {
			if _, err := a.ceilingMemoryStat("unit", path, 10<<20, false, at.Add(elapsed)); err != nil {
				t.Fatal(err)
			}
		}
		if reads != 2 {
			t.Fatalf("read count after 5 seconds=%d, want 2", reads)
		}
	})
}

func TestCeilingShmemGrowthWithCurrentRaisesLimitSameRound(t *testing.T) {
	home := t.TempDir()
	slice, unit := filepath.Join(home, "cg"), "agent-shmem-1.scope"
	scenarioScope(t, slice, unit, "oom_kill 0\n")
	path := filepath.Join(slice, unit)
	if err := ceiling.Write(ceiling.StatePath(home, unit), ceiling.State{Unit: unit, Base: 128 << 20, By: "cl"}); err != nil {
		t.Fatal(err)
	}
	var set []int64
	old := ceilingSetProperty
	ceilingSetProperty = func(_ string, n int64) error { set = append(set, n); return nil }
	t.Cleanup(func() { ceilingSetProperty = old })
	a := scenarioApp(home)
	if err := a.ceilingIteration(context.Background(), context.Background(), slice, 0, nil); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(path, "memory.stat"), []byte("file 0\nshmem 33554432\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(path, "memory.current"), []byte("33554432\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := a.ceilingIteration(context.Background(), context.Background(), slice, 0, nil); err != nil {
		t.Fatal(err)
	}
	want := ceiling.Target(128<<20, 32<<20)
	if len(set) != 2 || set[1] != want {
		t.Fatalf("set-property calls=%v, want immediate target %d", set, want)
	}
}

func TestCeilingStateChangeVisibleNextRound(t *testing.T) {
	home := t.TempDir()
	slice, unit := filepath.Join(home, "cg"), "agent-state-1.scope"
	scenarioScope(t, slice, unit, "oom_kill 0\n")
	statePath := ceiling.StatePath(home, unit)
	if err := ceiling.Write(statePath, ceiling.State{Unit: unit, Base: 128 << 20, By: "cl"}); err != nil {
		t.Fatal(err)
	}
	var set []int64
	old := ceilingSetProperty
	ceilingSetProperty = func(_ string, n int64) error { set = append(set, n); return nil }
	t.Cleanup(func() { ceilingSetProperty = old })
	a := scenarioApp(home)
	if err := a.ceilingIteration(context.Background(), context.Background(), slice, 0, nil); err != nil {
		t.Fatal(err)
	}
	if err := a.ceilingIteration(context.Background(), context.Background(), slice, 0, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := ceiling.Update(statePath, func(st *ceiling.State) error { st.Base = 256 << 20; return nil }); err != nil {
		t.Fatal(err)
	}
	if err := a.ceilingIteration(context.Background(), context.Background(), slice, 0, nil); err != nil {
		t.Fatal(err)
	}
	if len(set) != 3 || set[2] != ceiling.Target(256<<20, 0) {
		t.Fatalf("set-property calls=%v, want updated base target %d", set, ceiling.Target(256<<20, 0))
	}
}

// диагностика на реальном журнале ядра (CEILING_KERN_JSON — выгрузка journalctl -k -o json): сколько жертв нашлось по pid без заголовка
func TestCeilingRealKernelLinesVictimsByPID(t *testing.T) {
	path := os.Getenv("CEILING_KERN_JSON")
	if path == "" {
		t.Skip("CEILING_KERN_JSON не задан")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	units := map[string]bool{}
	killed := 0
	for l := range strings.SplitSeq(string(raw), "\n") {
		if strings.Contains(l, "Killed process") {
			killed++
		}
		if m := oomTaskMemcgRE.FindStringSubmatch(l); m != nil {
			units[filepath.Base(strings.TrimSuffix(m[1], `"`))] = true
		}
	}
	total := 0
	for u := range units {
		v, _, err := parseCeilingOOMJSON(string(raw), u, time.Time{})
		if err != nil {
			t.Fatal(err)
		}
		total += len(v)
	}
	t.Logf("Killed process lines=%d, victims attributed by header or remembered PID=%d (units %d)", killed, total, len(units))
}

// история pid scope ограничена, карты scope чистятся с его исчезновением
func TestCeilingPIDHistoryBoundedAndCleared(t *testing.T) {
	home := t.TempDir()
	slice := filepath.Join(home, "cg")
	unit := "agent-demo-7.scope"
	scenarioScope(t, slice, unit, "oom_kill 0\n")
	if err := os.WriteFile(filepath.Join(slice, unit, "cgroup.procs"), []byte("11\n12\n13\n14\n15\n16\n17\n18\n19\n20\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := ceiling.Write(ceiling.StatePath(home, unit), ceiling.State{Unit: unit, Base: 1 << 30, By: "cl"}); err != nil {
		t.Fatal(err)
	}
	a := scenarioApp(home)
	a.ceilingJournalSource = emptyCeilingJournalSource()
	for range 1000 {
		if err := a.ceilingIteration(context.Background(), context.Background(), slice, 0, nil); err != nil {
			t.Fatal(err)
		}
	}
	t.Logf("after 1000 passes (200 s at 200 ms) with 10 pids: len(ceilingPIDs)=%d", len(a.ceilingPIDs[unit]))
	if err := os.RemoveAll(filepath.Join(slice, unit)); err != nil {
		t.Fatal(err)
	}
	for range 10 {
		cur, err := ceiling.Read(ceiling.StatePath(home, unit))
		if err != nil {
			break
		}
		cur.MissingCheckAt = cur.MissingCheckAt.Add(-2 * time.Second)
		a.ceilingGone(context.Background(), ceiling.StatePath(home, unit), cur)
	}
	_, gone := os.Stat(ceiling.StatePath(home, unit))
	t.Logf("state removed=%v; maps after scope gone: pids=%d baseline=%v cursors=%v", gone != nil, len(a.ceilingPIDs[unit]), len(a.ceilingBaseline), len(a.ceilingCursors))
	if len(a.ceilingPIDs[unit]) > 10 {
		t.Errorf("pid history unbounded: %d", len(a.ceilingPIDs[unit]))
	}
	if gone == nil || len(a.ceilingPIDs) != 0 || len(a.ceilingBaseline) != 0 || len(a.ceilingCursors) != 0 || len(a.ceilingLimits) != 0 || len(a.ceilingShmem) != 0 || len(a.ceilingNotified) != 0 || len(a.ceilingUnpersisted) != 0 || len(a.ceilingSeedRetries) != 0 || len(a.ceilingStatCache) != 0 || len(a.ceilingStateCache) != 0 {
		t.Errorf("scope maps survived removal: pids=%v baseline=%v cursors=%v limits=%v shmem=%v notified=%v unpersisted=%v retries=%v stat=%v state=%v", a.ceilingPIDs, a.ceilingBaseline, a.ceilingCursors, a.ceilingLimits, a.ceilingShmem, a.ceilingNotified, a.ceilingUnpersisted, a.ceilingSeedRetries, a.ceilingStatCache, a.ceilingStateCache)
	}
}

// повторные чтения журнала ядра для засева идут не чаще срока
func TestCeilingSeedJournalRetriesAreRateLimited(t *testing.T) {
	home := t.TempDir()
	slice, unit := filepath.Join(home, "cg"), "agent-demo-8.scope"
	scenarioScope(t, slice, unit, "oom_kill 0\n")
	if err := ceiling.Write(ceiling.StatePath(home, unit), ceiling.State{Unit: unit, Base: 1 << 30, By: "cl"}); err != nil {
		t.Fatal(err)
	}
	a := scenarioApp(home)
	queries := 0
	a.ceilingJournalSource = func(context.Context, string, time.Time) ([]oomVictim, time.Time, error) {
		queries++
		return nil, time.Time{}, errors.New("journal unavailable")
	}
	for range 100 {
		if err := a.ceilingIteration(context.Background(), context.Background(), slice, 0, nil); err != nil {
			t.Fatal(err)
		}
	}
	if queries != 1 || a.ceilingSeedRetries[unit].Attempts != 1 {
		t.Fatalf("seed journal retries were not delayed: queries=%d retries=%+v", queries, a.ceilingSeedRetries[unit])
	}
}

// У потолка ядро отдаёт место под shmem, вытесняя file-кеш: shmem растёт, memory.current стоит (замер 28.11, scope
// MemoryMax=300M: +150 МиБ shmem, current в пределах 1,2 МиБ). Потолок поднимается в том же раунде, а не через 5 с кеша.
func TestCeilingShmemGrowthAtMaxRaisesLimitSameRound(t *testing.T) {
	home := t.TempDir()
	slice, unit := filepath.Join(home, "cg"), "agent-atmax-1.scope"
	scenarioScope(t, slice, unit, "oom_kill 0\n")
	path := filepath.Join(slice, unit)
	files := map[string]string{"memory.max": "134217728\n", "memory.current": "133693440\n", "memory.stat": "file 104857600\nshmem 0\n"}
	for name, value := range files {
		if err := os.WriteFile(filepath.Join(path, name), []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := ceiling.Write(ceiling.StatePath(home, unit), ceiling.State{Unit: unit, Base: 128 << 20, By: "cl"}); err != nil {
		t.Fatal(err)
	}
	var set []int64
	oldSet, oldNow := ceilingSetProperty, ceilingNow
	ceilingSetProperty = func(_ string, n int64) error { set = append(set, n); return nil }
	at := time.Unix(1000, 0)
	ceilingNow = func() time.Time { return at }
	t.Cleanup(func() { ceilingSetProperty, ceilingNow = oldSet, oldNow })
	a := scenarioApp(home)
	if err := a.ceilingIteration(context.Background(), context.Background(), slice, 0, nil); err != nil {
		t.Fatal(err)
	}
	if len(set) != 0 {
		t.Fatalf("первый раунд у потолка без shmem сменил потолок: %v", set)
	}
	if err := os.WriteFile(filepath.Join(path, "memory.stat"), []byte("file 37748736\nshmem 67108864\n"), 0600); err != nil {
		t.Fatal(err)
	}
	at = at.Add(200 * time.Millisecond)
	if err := a.ceilingIteration(context.Background(), context.Background(), slice, 0, nil); err != nil {
		t.Fatal(err)
	}
	if want := ceiling.Target(128<<20, 64<<20); len(set) != 1 || set[0] != want {
		t.Fatalf("set-property = %v, want %d в том же раунде", set, want)
	}
}
