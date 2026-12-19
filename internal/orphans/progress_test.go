package orphans

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/aiseeq/akit/v2/proc"
)

func applyProgress(trees []Tree, measures map[string]Measurement, st *State, now time.Time, awake, window time.Duration) {
	ApplyProgress(trees, measures, st, now, awake, window, "test-boot")
}

func TestPlanUsesLaterOfDeadSessionAndRootStart(t *testing.T) {
	s := snap(mkProc(200, 1807, "graft", 99.9994, 100))
	s.Procs[200].StartAt = now.Add(-2 * time.Second)
	seen := map[string]time.Time{SessionKey{Pid: 100, ID: sid}.String(): now.Add(-6 * time.Hour)}
	tr := only(t, Plan(s, testCfg(t), seen))
	if tr.Verdict == Reap {
		t.Fatalf("молодой корень получил Reap при мёртвой сессии старше шести часов: %s", tr.Reason)
	}
}

func TestProgressWindowSeedsThenReapsWithoutGrowth(t *testing.T) {
	st := &State{}
	key := "200@20000"
	trees := []Tree{{Root: mkProc(200, 1807, "worker", 2, 100), Members: []*proc.Proc{mkProc(200, 1807, "worker", 2, 100)}, Verdict: Reap}}
	trees[0].Root.StartRaw = "20000"
	trees[0].Members[0].StartRaw = "20000"
	trees[0].Members[0].Start = 20000
	trees[0].Root.Start = 20000
	trees[0].Root.StartAt = now.Add(-2 * time.Hour)
	trees[0].DeadBy = now.Add(-5 * time.Hour)
	trees[0].Members[0].StartAt = trees[0].Root.StartAt
	base := map[string]Measurement{trees[0].RootKey(): {Known: true, Counters: map[string]Counters{key: {CPU: 10, IO: 200}}}}
	applyProgress(trees, base, st, now, time.Hour, time.Hour)
	if trees[0].Verdict != Wait {
		t.Fatalf("первое появление: %v, ожидался Wait", trees[0].Verdict)
	}
	trees[0].Verdict = Reap
	applyProgress(trees, base, st, now.Add(30*time.Minute), time.Hour+30*time.Minute, time.Hour)
	if trees[0].Verdict != Wait {
		t.Fatalf("окно закрылось раньше часа от первого замера: %v (%s)", trees[0].Verdict, trees[0].Reason)
	}
	trees[0].Verdict = Reap
	applyProgress(trees, base, st, now.Add(time.Hour), 2*time.Hour, time.Hour)
	if trees[0].Verdict != Reap {
		t.Fatalf("окно без прироста: %v (%s), ожидался Reap", trees[0].Verdict, trees[0].Reason)
	}
}

func TestInvalidAwakeResetsProgressWindow(t *testing.T) {
	for _, invalidAwake := range []time.Duration{-time.Hour, 0} {
		t.Run(invalidAwake.String(), func(t *testing.T) {
			p := mkProc(200, 1807, "worker", 2, 100)
			p.StartRaw = "20000"
			tree := Tree{Root: p, Members: []*proc.Proc{p}, Verdict: Reap, DeadBy: now.Add(-5 * time.Hour)}
			key := tree.RootKey()
			st := &State{Windows: map[string]WindowBase{key: {
				At: now.Add(-time.Hour), Awake: invalidAwake, BootID: "test-boot", Known: true,
				Counters: map[string]Counters{"200@20000": {}},
			}}}
			trees := []Tree{tree}
			measurement := Measurement{Known: true, Counters: map[string]Counters{"200@20000": {}}}
			applyProgress(trees, map[string]Measurement{key: measurement}, st, now, time.Hour, time.Hour)
			if trees[0].Verdict != Wait || st.Windows[key].Awake != time.Hour {
				t.Fatalf("база %s не сброшена: verdict=%v, base=%+v", invalidAwake, trees[0].Verdict, st.Windows[key])
			}
		})
	}
}

func TestProgressCountsNewMemberAndIO(t *testing.T) {
	root := mkProc(200, 1807, "worker", 2, 100)
	root.StartRaw, root.Start = "20000", 20000
	tree := Tree{Root: root, Members: []*proc.Proc{root}, Verdict: Wait}
	st := &State{}
	k := tree.RootKey()
	base := Measurement{Known: true, Counters: map[string]Counters{"200@20000": {}}}
	applyProgress([]Tree{tree}, map[string]Measurement{k: base}, st, now, time.Hour, time.Hour)
	if !st.Windows[k].At.Equal(now) {
		t.Fatalf("база окна %v", st.Windows[k].At)
	}
	newMember := Measurement{Known: true, Counters: map[string]Counters{
		"200@20000": {}, "201@20100": {CPU: 60},
	}}
	trees := []Tree{tree}
	trees[0].Verdict = Wait
	applyProgress(trees, map[string]Measurement{k: newMember}, st, now.Add(time.Hour), 2*time.Hour, time.Hour)
	if trees[0].Verdict != Busy {
		t.Fatalf("новый работавший член: %v (%s)", trees[0].Verdict, trees[0].Reason)
	}
	if st.LastWindow[k].CPU != 60 {
		t.Fatalf("прирост CPU %.1f", st.LastWindow[k].CPU)
	}

	st = &State{}
	tree.Verdict = Wait
	trees = []Tree{tree}
	applyProgress(trees, map[string]Measurement{k: base}, st, now, time.Hour, time.Hour)
	ioWork := Measurement{Known: true, Counters: map[string]Counters{"200@20000": {CPU: .1, IO: 2 << 20}}}
	trees[0].Verdict = Wait
	applyProgress(trees, map[string]Measurement{k: ioWork}, st, now.Add(time.Hour), 2*time.Hour, time.Hour)
	if trees[0].Verdict != Busy || st.LastWindow[k].IO != 2<<20 {
		t.Fatalf("IO прогресс: %v, %+v", trees[0].Verdict, st.LastWindow[k])
	}
}

func TestProgressThresholdsScaleToWindowLength(t *testing.T) {
	base := WindowBase{Known: true, Counters: map[string]Counters{"p": {}}}
	current := Measurement{Known: true, Counters: map[string]Counters{"p": {CPU: 1}}}
	result := compareWindow(base, current, now, time.Minute)
	if result.Progress != "yes" {
		t.Fatalf("1 CPU second in a one minute window should exceed the scaled threshold: %+v", result)
	}
	current.Counters["p"] = Counters{CPU: 0.5}
	result = compareWindow(base, current, now, time.Minute)
	if result.Progress != "none" {
		t.Fatalf("noise below the scaled threshold classified as progress: %+v", result)
	}
}

func TestUnknownProgressIsBusy(t *testing.T) {
	p := mkProc(200, 1807, "worker", 2, 100)
	p.StartRaw = "20000"
	tree := Tree{Root: p, Members: []*proc.Proc{p}, Verdict: Wait}
	st := &State{}
	trees := []Tree{tree}
	applyProgress(trees, map[string]Measurement{tree.RootKey(): {Known: true}}, st, now, time.Hour, time.Hour)
	trees[0].Verdict = Wait
	applyProgress(trees, map[string]Measurement{tree.RootKey(): {Known: false}}, st, now.Add(time.Hour), 2*time.Hour, time.Hour)
	if trees[0].Verdict != Busy {
		t.Fatalf("неизвестный прогресс: %v", trees[0].Verdict)
	}
}

func TestExitedMemberDoesNotAffectRemainingMemberDelta(t *testing.T) {
	p := mkProc(200, 1807, "worker", 2, 100)
	p.StartRaw = "20000"
	tree := Tree{Root: p, Members: []*proc.Proc{p}, Verdict: Wait}
	key := tree.RootKey()
	st := &State{}
	trees := []Tree{tree}
	base := Measurement{Known: true, Counters: map[string]Counters{
		"200@20000": {CPU: 50, IO: 500}, "201@20100": {CPU: 10, IO: 100},
	}}
	applyProgress(trees, map[string]Measurement{key: base}, st, now, time.Hour, time.Hour)
	trees[0].Verdict = Reap
	current := Measurement{Known: true, Counters: map[string]Counters{"201@20100": {CPU: 15, IO: 105}}}
	applyProgress(trees, map[string]Measurement{key: current}, st, now.Add(time.Hour), 2*time.Hour, time.Hour)
	got := st.LastWindow[key]
	if trees[0].Verdict != Reap || got.CPU != 5 || got.IO != 5 {
		t.Fatalf("ушедший член исказил прирост: verdict=%v, результат=%+v", trees[0].Verdict, got)
	}
}

func TestUnknownIntermediateSampleMakesWindowUnknown(t *testing.T) {
	p := mkProc(200, 1807, "worker", 2, 100)
	p.StartRaw = "20000"
	tree := Tree{Root: p, Members: []*proc.Proc{p}, Verdict: Wait}
	key := tree.RootKey()
	st := &State{}
	trees := []Tree{tree}
	known := Measurement{Known: true, Counters: map[string]Counters{"200@20000": {}}}
	applyProgress(trees, map[string]Measurement{key: known}, st, now, time.Hour, time.Hour)
	trees[0].Verdict = Wait
	applyProgress(trees, map[string]Measurement{key: {Known: false}}, st, now.Add(30*time.Minute), time.Hour+30*time.Minute, time.Hour)
	trees[0].Verdict = Wait
	applyProgress(trees, map[string]Measurement{key: known}, st, now.Add(time.Hour), 2*time.Hour, time.Hour)
	if trees[0].Verdict != Busy || st.LastWindow[key].Progress != "unknown" {
		t.Fatalf("неизвестный замер внутри окна потерян: verdict=%v, результат=%+v", trees[0].Verdict, st.LastWindow[key])
	}
}

func TestNewIdleMembersDoNotCountAsProgress(t *testing.T) {
	p := mkProc(200, 1807, "worker", 2, 100)
	p.StartRaw = "20000"
	tree := Tree{Root: p, Members: []*proc.Proc{p}, Verdict: Reap}
	key := tree.RootKey()
	st := &State{}
	trees := []Tree{tree}
	base := Measurement{Known: true, Counters: map[string]Counters{"200@20000": {}}}
	applyProgress(trees, map[string]Measurement{key: base}, st, now, time.Hour, time.Hour)
	current := Measurement{Known: true, Counters: map[string]Counters{"200@20000": {}}}
	for minute := range 60 {
		current.Counters[fmt.Sprintf("%d@%d", 300+minute, 30000+minute)] = Counters{}
	}
	applyProgress(trees, map[string]Measurement{key: current}, st, now.Add(time.Hour), 2*time.Hour, time.Hour)
	if trees[0].Verdict != Reap || st.LastWindow[key].CPU != 0 || st.LastWindow[key].IO != 0 {
		t.Fatalf("нулевые новые члены сочтены прогрессом: verdict=%v, результат=%+v", trees[0].Verdict, st.LastWindow[key])
	}
}

func TestProgressWindowTransfersBaseAndRequiresFullQuietWindow(t *testing.T) {
	p := mkProc(200, 1807, "worker", 2, 100)
	p.StartRaw = "20000"
	tree := Tree{Root: p, Members: []*proc.Proc{p}, Verdict: Reap, DeadBy: now.Add(-5 * time.Hour)}
	key := tree.RootKey()
	st := &State{}
	trees := []Tree{tree}
	base := Measurement{Known: true, Counters: map[string]Counters{"200@20000": {}}}
	applyProgress(trees, map[string]Measurement{key: base}, st, now, time.Hour, time.Hour)
	working := Measurement{Known: true, Counters: map[string]Counters{"200@20000": {CPU: 40}}}
	trees[0].Verdict = Reap
	applyProgress(trees, map[string]Measurement{key: working}, st, now.Add(time.Hour), 2*time.Hour, time.Hour)
	if trees[0].Verdict != Busy || !st.Windows[key].At.Equal(now.Add(time.Hour)) {
		t.Fatalf("окно с прогрессом не перенесло базу: verdict=%v, base=%+v", trees[0].Verdict, st.Windows[key])
	}
	trees[0].Verdict = Reap
	applyProgress(trees, map[string]Measurement{key: working}, st, now.Add(90*time.Minute), time.Hour+90*time.Minute, time.Hour)
	if trees[0].Verdict == Reap {
		t.Fatal("после прекращения прогресса снятие назначено до полного тихого окна")
	}
	trees[0].Verdict = Reap
	applyProgress(trees, map[string]Measurement{key: working}, st, now.Add(2*time.Hour), 3*time.Hour, time.Hour)
	if trees[0].Verdict != Reap || st.LastWindow[key].Progress != "none" {
		t.Fatalf("полное окно без прогресса: verdict=%v, итог=%+v", trees[0].Verdict, st.LastWindow[key])
	}
}

func TestProgressWindowAfterLockWaitNeedsFullNewWindow(t *testing.T) {
	p := mkProc(200, 1807, "worker", 2, 100)
	p.StartRaw = "20000"
	p.Start = 20000
	p.StartAt = now.Add(-5 * time.Hour)
	tree := Tree{Root: p, Members: []*proc.Proc{p}, Verdict: Reap, DeadBy: now.Add(-5 * time.Hour)}
	key := tree.RootKey()
	st := &State{LockSince: map[string]time.Time{key: now.Add(-time.Hour)}, BusyReason: map[string]string{}}
	locks := LockSnapshot{known: true}
	measures := map[string]Measurement{key: {Known: true, Counters: map[string]Counters{"200@20000": {}}}}
	trees := []Tree{tree}
	locks.Apply(trees, st, measures, now, 2*time.Hour, time.Hour, "test-boot")
	if trees[0].Verdict != Wait || !st.Windows[key].At.Equal(now) {
		t.Fatalf("окно после замка не началось: verdict=%v, base=%+v", trees[0].Verdict, st.Windows[key])
	}
	trees[0].Verdict = Reap
	applyProgress(trees, measures, st, now.Add(55*time.Minute), 2*time.Hour+55*time.Minute, time.Hour)
	if trees[0].Verdict != Wait {
		t.Fatalf("дерево снялось до полного нового часа: %v", trees[0].Verdict)
	}
	trees[0].Verdict = Reap
	applyProgress(trees, measures, st, now.Add(time.Hour), 3*time.Hour, time.Hour)
	if trees[0].Verdict != Reap {
		t.Fatalf("дерево не снялось после полного нового часа: %v (%s)", trees[0].Verdict, trees[0].Reason)
	}
}

func TestOldStateWithoutWindowLoadsAndWaits(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	if err := os.WriteFile(path, []byte(`{"seen":{},"logged":{},"windows":{"200@20000":{"at":"2026-12-01T00:00:00Z","counters":{},"known":true}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	st, err := LoadState(path)
	if err != nil {
		t.Fatal(err)
	}
	p := mkProc(200, 1807, "worker", 2, 100)
	p.StartRaw = "20000"
	tree := Tree{Root: p, Members: []*proc.Proc{p}, Verdict: Reap, DeadBy: now.Add(-5 * time.Hour)}
	trees := []Tree{tree}
	awake := 5 * time.Hour
	applyProgress(trees, map[string]Measurement{tree.RootKey(): {Known: true}}, st, now, awake, time.Hour)
	if trees[0].Verdict != Wait || st.Windows[tree.RootKey()].Awake != awake {
		t.Fatalf("старый формат без времени бодрствования: verdict=%v, base=%+v; ожидался Wait с новой базой", trees[0].Verdict, st.Windows[tree.RootKey()])
	}
}

func TestProgressClockResetSeedsNewWindowAndWaits(t *testing.T) {
	p := mkProc(200, 1807, "worker", 2, 100)
	p.StartRaw = "20000"
	tree := Tree{Root: p, Members: []*proc.Proc{p}, Verdict: Reap, DeadBy: now.Add(-5 * time.Hour)}
	key := tree.RootKey()
	st := &State{Windows: map[string]WindowBase{
		key: {At: now.Add(-5 * time.Hour), Awake: 9 * time.Hour, BootID: "test-boot", Known: true, Counters: map[string]Counters{"200@20000": {}}},
	}}
	awake := 2 * time.Hour
	trees := []Tree{tree}
	applyProgress(trees, map[string]Measurement{key: {Known: true}}, st, now, awake, time.Hour)
	if trees[0].Verdict != Wait || st.Windows[key].Awake != awake {
		t.Fatalf("перезагрузка не сбросила окно: verdict=%v, base=%+v", trees[0].Verdict, st.Windows[key])
	}
}

func TestProgressWindowResetsWhenBootChanges(t *testing.T) {
	for _, tc := range []struct {
		name       string
		baseBootID string
		wantReset  bool
	}{
		{name: "different boot", baseBootID: "old-boot", wantReset: true},
		{name: "same boot continues", baseBootID: "current-boot"},
		{name: "old state without boot id", wantReset: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := mkProc(200, 1807, "worker", 2, 100)
			p.StartRaw = "20000"
			tree := Tree{Root: p, Members: []*proc.Proc{p}, Verdict: Reap, DeadBy: now.Add(-5 * time.Hour)}
			key := tree.RootKey()
			oldAt := now.Add(-time.Hour)
			st := &State{Windows: map[string]WindowBase{key: {
				At: oldAt, Awake: time.Hour, BootID: tc.baseBootID, Known: true,
			}}}
			trees := []Tree{tree}
			ApplyProgress(trees, map[string]Measurement{key: {Known: true}}, st, now, 2*time.Hour, 3*time.Hour, "current-boot")
			if tc.wantReset {
				if trees[0].Verdict != Wait || trees[0].Reason != "окно прогресса сброшено после перезагрузки или старого состояния" || !st.Windows[key].At.Equal(now) {
					t.Fatalf("окно не сброшено: verdict=%v, reason=%q, base=%+v", trees[0].Verdict, trees[0].Reason, st.Windows[key])
				}
			} else if !st.Windows[key].At.Equal(oldAt) || trees[0].Reason == "окно прогресса сброшено после перезагрузки или старого состояния" {
				t.Fatalf("окно с тем же boot_id не продолжилось: verdict=%v, reason=%q, base=%+v", trees[0].Verdict, trees[0].Reason, st.Windows[key])
			}
		})
	}
}

func TestProgressWindowResetDropsPreviousResult(t *testing.T) {
	p := mkProc(200, 1807, "worker", 2, 100)
	p.StartRaw = "20000"
	tree := Tree{Root: p, Members: []*proc.Proc{p}, Verdict: Reap, DeadBy: now.Add(-5 * time.Hour)}
	key := tree.RootKey()
	st := &State{
		Windows:    map[string]WindowBase{key: {At: now.Add(-time.Hour), Awake: time.Hour, BootID: "old-boot", Known: true}},
		LastWindow: map[string]WindowResult{key: {At: now.Add(-time.Hour), Progress: "yes"}},
	}
	measure := map[string]Measurement{key: {Known: true}}
	trees := []Tree{tree}

	ApplyProgress(trees, measure, st, now, 2*time.Hour, time.Hour, "new-boot")
	if trees[0].Verdict != Wait {
		t.Fatalf("смена boot_id не сбросила окно: verdict=%v, reason=%q", trees[0].Verdict, trees[0].Reason)
	}
	if _, ok := st.LastWindow[key]; ok {
		t.Fatal("результат старого окна пережил сброс")
	}

	trees[0].Verdict = Wait
	// база после сброса — awake 2 ч: 2 ч 30 мин — окно ещё не закрыто, но и не откат awake.
	ApplyProgress(trees, measure, st, now.Add(30*time.Minute), 2*time.Hour+30*time.Minute, time.Hour, "new-boot")
	if trees[0].Verdict == Busy {
		t.Fatalf("до закрытия нового окна применён результат прошлого окна: %+v", trees[0])
	}
}

func TestProgressWindowContinuesWhenCurrentBootIDUnavailable(t *testing.T) {
	p := mkProc(200, 1807, "worker", 2, 100)
	p.StartRaw = "20000"
	tree := Tree{Root: p, Members: []*proc.Proc{p}, Verdict: Reap, DeadBy: now.Add(-5 * time.Hour)}
	key := tree.RootKey()
	oldAt := now.Add(-time.Hour)
	st := &State{Windows: map[string]WindowBase{key: {
		At: oldAt, Awake: time.Hour, BootID: "stored-boot", Known: true,
		Counters: map[string]Counters{"200@20000": {}},
	}}}
	trees := []Tree{tree}
	ApplyProgress(trees, map[string]Measurement{key: {Known: true}}, st, now, 2*time.Hour, time.Hour, "")
	if trees[0].Verdict != Reap || trees[0].Reason == "окно прогресса сброшено после перезагрузки или старого состояния" {
		t.Fatalf("при неизвестном текущем boot_id окно не закрылось по awake: verdict=%v, reason=%q", trees[0].Verdict, trees[0].Reason)
	}
	if st.LastWindow[key].Progress != "none" || !st.LastWindow[key].At.Equal(now) {
		t.Fatalf("окно не закрылось с ожидаемым результатом: %+v", st.LastWindow[key])
	}
}
