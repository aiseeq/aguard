package evictors

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func TestCollectorDeterministicPairs(t *testing.T) {
	end := time.Date(2026, 12, 13, 7, 30, 0, 0, time.Local)
	start := end.Add(-24 * time.Hour)
	var first string
	for i := range 64 {
		tr := NewTracker(0, 0)
		a := NewAggregate()
		g := []Group{{Path: "/z"}, {Path: "/a"}, {Path: "/candidate", Session: true}, {Path: "/second"}}
		sample := func(at time.Time) {
			order := slices.Clone(g)
			if i%2 == 0 {
				slices.Reverse(order)
			}
			a.Add(tr.Sample(at, order))
		}
		sample(start.Add(-time.Minute))
		g[1].Swap = 50 << 20
		g[2].Anon = 50 << 20
		sample(start.Add(-time.Nanosecond))
		g[0].Swap = 10 << 20
		g[1].Swap += 8 << 20
		g[2].Swap = 9 << 20
		g[2].Anon += 8 << 20
		g[3].Anon = 3 << 20
		sample(start)
		g[0].Swap += 1 << 20
		g[2].Anon += 4 << 20
		sample(end)
		g[1].Swap += 40 << 20
		g[2].Anon += 40 << 20
		sample(end.Add(time.Nanosecond))
		snapshot, _ := a.Snapshot()
		if len(a.Hours[0].Swaps) != 2 {
			t.Fatalf("one list per sample: %+v", a.Hours[0])
		}
		a.Hours[0].SwapPaths[0] = "/changed"
		a.Hours[0].Swaps[1][0][1] = 0
		a.Hours[0].Swaps[1] = nil
		data, err := json.Marshal(snapshot.Hours)
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			first = string(data)
		} else if first != string(data) {
			t.Fatalf("non-deterministic aggregate: %s", data)
		}
		rows, missing := snapshot.TimedRows(start, end, 15)
		if missing || len(rows) != 2 || rows[0].Matched != 9<<20 || rows[0].Cgroup != "/candidate" ||
			!slices.Equal(rows[0].Victims, []Victim{{"/z", 9 << 20, end}, {"/a", 8 << 20, start}}) ||
			!slices.Equal(rows[1].Victims, []Victim{{"/a", 3 << 20, start}, {"/candidate", 3 << 20, start}, {"/z", 3 << 20, start}}) {
			t.Fatalf("pair totals and times: %+v", rows)
		}
		if noEvidence, _ := snapshot.FreezeRows(start, end, nil); len(noEvidence[0].Victims) != 0 {
			t.Fatalf("inferred swap-in from growth: %+v", noEvidence)
		}
		snapshot.Prune(end.Add(28 * time.Hour))
		for _, h := range snapshot.Hours {
			if len(h.Swaps)+len(h.SwapPaths) != 0 {
				t.Fatal("victim history retained after pruning matches")
			}
		}
	}
}

func TestCollectorMissingAndOwnSwap(t *testing.T) {
	tr := NewTracker(0, 0)
	at := time.Now()
	g := []Group{{Path: "/app"}, {Path: "/candidate"}}
	tr.Sample(at, g)
	g[0].SwapMissing = true
	g[0].Swap = 10 << 20
	g[1].Anon = 10 << 20
	if got := tr.Sample(at.Add(time.Second), g); got == nil || len(got.Changes) != 0 || len(got.Swaps) != 0 {
		t.Fatalf("invalid sample: %+v", got)
	}
	g[0].SwapMissing = false
	g[0].Swap = 20 << 20
	g[1].Anon += 10 << 20
	g[1].Swap = 5 << 20
	if got := tr.Sample(at.Add(2*time.Second), g); got == nil || len(got.Changes) != 0 || len(got.Swaps) != 0 {
		t.Fatalf("missing baseline or own swap: %+v", got)
	}
	g[0].Swap += 1 << 20
	g[1].Anon += 1 << 20
	got := tr.Sample(at.Add(3*time.Second), g)
	if got == nil || len(got.Changes) != 1 || got.Changes[0].OtherSwap != 1<<20 {
		t.Fatalf("recovery: %+v", got)
	}
}

func TestCollectorLegacyAndUnknownSample(t *testing.T) {
	path := filepath.Join(t.TempDir(), "evictors.json")
	const old = `[{"at":"2026-12-13T07:00:00Z","rows":[{"cgroup":"/old","matched_swap":10,"intervals":1},{"cgroup":"/timed","intervals":1,"matches":[{"at":1797145200000000000,"bytes":10}]}]}]`
	if err := os.WriteFile(path, []byte(old), 0600); err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1797145200, 0)
	a, err := Load(path, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(a.Report(now.Add(-time.Hour), 15).Rows) != 2 {
		t.Fatal("lost old rows")
	}
	for _, sample := range []int{0, -1, 1, 2} {
		h := &a.Hours[0]
		h.Rows[1].Matches[0].Sample = sample
		h.Swaps = [][][2]int64{{{-1, 42}, {1, 42}}}
		h.SwapPaths = []string{"/chrome"}
		rows, missing := a.TimedRows(now.Add(-time.Hour), now, 15)
		if !missing || len(rows) != 1 || rows[0].Matched != 10 || len(rows[0].Victims) != 0 {
			t.Fatalf("legacy rows %+v, missing=%v", rows, missing)
		}
	}
}

func TestCollectorForgetsDisappearedGroup(t *testing.T) {
	tr := NewTracker(0, 0)
	at := time.Unix(1800000000, 0)
	g := []Group{{Path: "/agent"}, {Path: "/browser", Swap: 2 << 20}}
	tr.Sample(at, g)
	tr.Sample(at.Add(time.Second), g[:1])
	g[0].Anon, g[1].Swap = 8<<20, 10<<20
	if got := tr.Sample(at.Add(2*time.Second), g); got == nil || len(got.Changes) != 0 || len(got.Swaps) != 0 {
		t.Fatalf("first counter after absence is a baseline: %+v", got)
	}
	g[0].Anon, g[1].Swap = 10<<20, 13<<20
	got := tr.Sample(at.Add(3*time.Second), g)
	if got == nil || len(got.Changes) != 1 || got.Changes[0].Anon != 2<<20 || got.Changes[0].OtherSwap != 3<<20 {
		t.Fatalf("next reading must use the new baseline: %+v", got)
	}
}

func TestCollectorSwapResetDoesNotOffsetGrowth(t *testing.T) {
	tr := NewTracker(0, 0)
	at := time.Unix(1800000000, 0)
	g := []Group{{Path: "/reset", Swap: 16 << 20}, {Path: "/browser"}, {Path: "/agent"}}
	tr.Sample(at, g)
	g[0].Swap, g[1].Swap, g[2].Anon = 0, 8<<20, 8<<20
	got := tr.Sample(at.Add(time.Second), g)
	if got == nil || len(got.Changes) != 1 || got.Changes[0].Path != "/agent" ||
		got.Changes[0].OtherSwap != 8<<20 || got.Changes[0].Sessions != 1 ||
		len(got.Swaps) != 1 || got.Swaps[0].path != "/browser" {
		t.Fatalf("expected only the browser's positive delta: %+v", got)
	}
}

func TestCollectorForgetsVictimsAcrossHours(t *testing.T) {
	at := time.Unix(1800000000, 0).Truncate(time.Hour)
	start := at.Add(-time.Minute)
	tr := NewTracker(0, 0)
	a := NewAggregate()
	g := []Group{{Path: "/agent"}, {Path: "/kept"}, {Path: "/gone"}}
	a.Add(tr.Sample(start, g))
	for _, when := range []time.Time{start.Add(time.Second), at} {
		g[0].Anon += 10 << 20
		g[1].Swap += 2 << 20
		g[2].Swap += 8 << 20
		a.Add(tr.Sample(when, g))
	}
	before, rev := a.Snapshot()
	a.MarkSaved(rev)
	// A missing counter still identifies a live leaf. The other path vanishes
	// in a quiet interval, which must be persisted even without new matches.
	g[1].SwapMissing = true
	a.Add(tr.Sample(at.Add(time.Second), g[:2]))
	if !a.Dirty() {
		t.Fatal("forgetting a victim did not trigger a save")
	}
	rows, _ := before.TimedRows(start, at, -1)
	if len(rows) != 1 || len(rows[0].Victims) != 2 || rows[0].Victims[0].Matched != 16<<20 {
		t.Fatalf("in-flight snapshot changed: %+v", rows)
	}
	path := filepath.Join(t.TempDir(), "evictors.json")
	if err := Save(path, a); err != nil {
		t.Fatal(err)
	}
	a, err := Load(path, at.Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	rows, _ = a.TimedRows(start, at, -1)
	if len(rows) != 1 || rows[0].Matched != 20<<20 || !slices.Equal(rows[0].Victims, []Victim{{"/kept", 4 << 20, at}}) {
		t.Fatalf("old links after reload: %+v", rows)
	}
	var gaps FreezeGaps
	a.RememberGaps(start, at, at.Add(time.Second), 0, &gaps)
	if kept := gaps.ContinuousSwapIn(at, at.Add(time.Second), map[string]int64{"/gone": 300, "/kept": 400}); len(kept) != 1 || kept["/kept"] != 400 {
		t.Fatalf("gap not persisted before path returned: %v", kept)
	}
	g[1].SwapMissing = false
	a.Add(tr.Sample(at.Add(2*time.Second), g))
	end := at.Add(3 * time.Second)
	g[2].Swap += 3 << 20
	g[0].Anon += 3 << 20
	a.Add(tr.Sample(end, g))
	rows, _ = a.FreezeRows(start, end, map[string]int64{"/gone": 300})
	if len(rows) != 1 || rows[0].Matched != 23<<20 || !slices.Equal(rows[0].Victims, []Victim{{"/gone", 3 << 20, end}}) {
		t.Fatalf("returning victim inherited earlier matches: %+v", rows)
	}
}

func TestCollectorReconcilesPersistedVictimsOnSeed(t *testing.T) {
	at := time.Unix(1800000000, 0)
	g := []Group{{Path: "/agent"}, {Path: "/browser"}, {Path: "/kept"}, {Path: "/other"}}
	tr := NewTracker(0, 0)
	a := NewAggregate()
	a.Add(tr.Sample(at.Add(-time.Second), g))
	g[0].Anon, g[1].Swap, g[3].Swap = 9<<20, 8<<20, 1<<20
	a.Add(tr.Sample(at, g))
	tr = NewTracker(0, 0)
	a.Add(tr.Sample(at.Add(time.Second), g[:3]))
	rows, _ := a.TimedRows(at, at, -1)
	if len(rows) != 1 || !slices.Equal(rows[0].Victims, []Victim{{"/browser", 8 << 20, at}}) {
		t.Fatalf("wrong victims on restart: %+v", rows)
	}
	// Group count stays constant while one path disappears and another grows.
	g[1] = Group{Path: "/new"}
	g[0].Anon += 2 << 20
	g[2].Swap = 2 << 20
	end := at.Add(2 * time.Second)
	a.Add(tr.Sample(end, g[:3]))
	rows, _ = a.TimedRows(at, end, -1)
	if len(rows) != 1 || rows[0].Matched != 11<<20 || !slices.Equal(rows[0].Victims, []Victim{{"/kept", 2 << 20, end}}) {
		t.Fatalf("wrong victims after replacement: %+v", rows)
	}
	_, rev := a.Snapshot()
	a.MarkSaved(rev)
	a.Add(tr.Sample(end.Add(time.Second), g[1:3]))
	if !a.Dirty() || a.gaps["/agent"] != end.Add(time.Second).UnixNano() {
		t.Fatal("disappearance must be saved even before the first match")
	}
}

// The wall clock can move backwards between two contributions in one hour.
func TestVerifyTime(t *testing.T) {
	b := time.Unix(1800000000, 0).Truncate(time.Hour)
	a := NewAggregate()
	tr := NewTracker(0, 0)
	g := []Group{{Path: "/C"}, {Path: "/A"}, {Path: "/B"}}
	a.Add(tr.Sample(b, g))
	g[0].Anon, g[1].Swap = 5<<20, 5<<20
	a.Add(tr.Sample(b.Add(20*time.Second), g))
	g[0].Anon += 5 << 20
	g[2].Swap = 5 << 20
	a.Add(tr.Sample(b.Add(10*time.Second), g))
	rows, _ := a.FreezeRows(b, b.Add(time.Minute), map[string]int64{"/B": 512})
	if len(rows) != 1 || !rows[0].At.Equal(b.Add(20*time.Second)) || len(rows[0].Victims) != 1 ||
		!rows[0].Victims[0].At.Equal(b.Add(10*time.Second)) {
		t.Fatalf("B inherited the time of A: %+v", rows)
	}
}

func TestCollectorGapWindow(t *testing.T) {
	at := time.Unix(1800000000, 0)
	tr := NewTracker(0, 0)
	a := NewAggregate()
	g := []Group{{Path: "/agent"}, {Path: "/stable"}, {Path: "/browser"}}
	// The first browser did not contribute any swap growth. It could still
	// have supplied all the swap-in pages in the recorder's window.
	a.Add(tr.Sample(at.Add(-time.Second), g))
	a.Add(tr.Sample(at, g[:2]))
	a.Add(tr.Sample(at.Add(time.Second), g))
	g[0].Anon, g[1].Swap, g[2].Swap = 9<<20, 3<<20, 6<<20
	end := at.Add(2 * time.Second)
	a.Add(tr.Sample(end, g))
	snap, _ := a.Snapshot()
	path := filepath.Join(t.TempDir(), "evictors.json")
	if err := Save(path, snap); err != nil {
		t.Fatal(err)
	}
	loaded, err := Load(path, end)
	if err != nil {
		t.Fatal(err)
	}
	raw := map[string]int64{"/browser": 512, "/stable": 100}
	for _, agg := range []*Aggregate{a, snap, loaded} {
		for _, tc := range []struct {
			from, to time.Time
			want     int64
		}{
			{at.Add(-time.Second), at, 0},
			{at.Add(-time.Second), end, 0},
			{at, end, 512},
			{at.Add(-time.Second), at.Add(-time.Nanosecond), 512},
		} {
			var gaps FreezeGaps
			agg.RememberGaps(tc.from, tc.from, tc.to, 0, &gaps)
			got := gaps.ContinuousSwapIn(tc.from, tc.to, raw)
			if got["/browser"] != tc.want || got["/stable"] != 100 || raw["/browser"] != 512 {
				t.Fatalf("window (%v, %v]: filtered=%v raw=%v", tc.from, tc.to, got, raw)
			}
		}
	}
	a.Prune(end.Add(28 * time.Hour))
	if len(a.gaps) != 0 || len(a.gapRevision) != 0 || len(a.Hours[0].SwapGaps) != 0 || len(snap.Hours[0].SwapGaps) != 1 {
		t.Fatal("gap retention or snapshot isolation")
	}
}

func TestCollectorDiscardedAbsence(t *testing.T) {
	tr := NewTracker(0, 0)
	a := NewAggregate()
	at := time.Unix(1800000000, 0)
	g := []Group{{Path: "/worker"}, {Path: "/browser"}}
	a.Add(tr.Sample(at, g))
	g[0].Anon, g[1].Swap = 8<<20, 8<<20
	a.Add(tr.Sample(at.Add(time.Second), g))
	tr.Sample(at.Add(2*time.Second), g[:1]) // failed detail, no Add
	a.Add(tr.Sample(at.Add(3*time.Second), g))
	rows, _ := a.TimedRows(at, at.Add(time.Minute), -1)
	if len(rows) != 1 || len(rows[0].Victims) != 1 || len(a.gaps) != 0 {
		t.Fatalf("a discarded pass erased a link: %+v", rows)
	}
}

func TestCollectorGroupReadingGap(t *testing.T) {
	for _, omitted := range []bool{false, true} {
		tr := NewTracker(0, 0)
		at := time.Unix(1800000000, 0)
		g := []Group{{Path: "/other"}, {Path: "/stable"}, {Path: "/worker", Anon: 128 << 20}}
		tr.Sample(at, g)
		for tick := 1; tick <= 3; tick++ {
			g[0].Swap += 8 << 20
			g[1].Anon += 2 << 20
			g[2].Anon += 3 << 20
			g[2].Swap += 4 << 20
			g[2].SwapMissing = tick == 1
			sample := g
			if omitted && tick == 1 {
				sample = g[:2]
			}
			in := tr.Sample(at.Add(time.Duration(tick)*time.Second), sample)
			if tick < 3 {
				if len(in.Changes) != 1 || in.Changes[0].Path != "/stable" || in.Changes[0].OtherSwap != 8<<20 ||
					len(in.Swaps) != 1 || in.Swaps[0].path != "/other" {
					t.Fatalf("omitted=%t tick=%d: invalid group affected the interval: %+v", omitted, tick, in)
				}
			} else if len(in.Changes) != 2 || in.Changes[1].Path != "/worker" || in.Changes[1].Anon != 3<<20 ||
				in.Changes[0].OtherSwap != 12<<20 || in.Changes[1].OtherSwap != 8<<20 {
				t.Fatalf("omitted=%t: expected both deltas after recovery: %+v", omitted, in)
			}
		}
	}
}

func TestCollectorGapOnlyHour(t *testing.T) {
	at := time.Unix(1800000000, 0).Truncate(time.Hour)
	a := NewAggregate()
	tr := NewTracker(0, 0)
	g := []Group{{Path: "/browser"}, {Path: "/other"}}
	a.Add(tr.Sample(at.Add(-time.Second), g))
	if !a.Dirty() || len(a.Hours) != 0 {
		t.Fatal("seed must persist paths without creating an hour")
	}
	a.Add(tr.Sample(at, g[:1]))
	snap, rev := a.Snapshot()
	a.MarkSaved(rev)
	a.Add(tr.Sample(at.Add(time.Second), nil))
	if !a.Dirty() || len(a.Hours) != 1 || len(a.Hours[0].SwapGaps) != 2 ||
		len(snap.Hours) != 1 || len(snap.Hours[0].SwapGaps) != 1 || len(a.Report(at, 15).Rows) != 0 {
		t.Fatalf("gap-only hour: %+v, snapshot: %+v", a.Hours, snap.Hours)
	}
	_, rev = a.Snapshot()
	a.MarkSaved(rev)
	a.Prune(at.Add(25 * time.Hour))
	if a.Dirty() || len(a.Hours) != 1 || len(a.gaps) != 2 {
		t.Fatal("lost gaps in the spare hour")
	}
	a.Prune(at.Add(26 * time.Hour))
	if !a.Dirty() || len(a.gaps) != 0 || len(a.Hours) != 0 {
		t.Fatalf("gap-only hour not pruned: %+v", a.Hours)
	}
}

func TestCollectorPersistsNewPathsBeforeFirstMatch(t *testing.T) {
	at := time.Unix(1800000000, 0)
	a := NewAggregate()
	tr := NewTracker(0, 0)
	groups := []Group{{Path: "/agent"}, {Path: "/browser"}}
	a.Add(tr.Sample(at, groups[:1]))
	path := filepath.Join(t.TempDir(), "evictors.json")
	if err := Save(path, a); err != nil {
		t.Fatal(err)
	}
	a.Add(tr.Sample(at.Add(time.Second), groups[:1]))
	if a.Dirty() {
		t.Fatal("unchanged paths triggered a save")
	}
	a.Add(tr.Sample(at.Add(2*time.Second), groups))
	if !a.Dirty() {
		t.Fatal("new path did not trigger a save")
	}
	snap, rev := a.Snapshot()
	a.Add(tr.Sample(at.Add(3*time.Second), groups[:1]))
	if err := Save(path, snap); err != nil {
		t.Fatal(err)
	}
	a.MarkSaved(rev)
	if !a.Dirty() {
		t.Fatal("in-flight save acknowledged a later disappearance")
	}
	loaded, err := Load(path, at.Add(4*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if len(loaded.Hours) != 0 || loaded.Dirty() || len(loaded.present) != 2 {
		t.Fatalf("metadata-only snapshot: %+v", loaded)
	}
	loaded.Add(tr.Sample(at.Add(5*time.Second), groups[:1]))
	if loaded.gaps["/browser"] != at.Add(5*time.Second).UnixNano() || len(loaded.gaps) != 1 {
		t.Fatalf("first pass after restart: %+v", loaded.gaps)
	}
}

func TestFreezeRowsRecoverSavedTotalWithoutRevivingGap(t *testing.T) {
	at := time.Unix(1800000000, 0)
	tr := NewTracker(0, 0)
	a := NewAggregate()
	groups := []Group{{Path: "/worker"}, {Path: "/browser"}, {Path: "/other"}}
	a.Add(tr.Sample(at, groups))
	groups[0].Anon, groups[1].Swap = 8<<20, 8<<20
	a.Add(tr.Sample(at.Add(time.Second), groups))
	stale, _ := a.Snapshot()
	groups[0].Anon, groups[1].Swap = 16<<20, 16<<20
	a.Add(tr.Sample(at.Add(2*time.Second), groups))
	end := at.Add(3 * time.Second)
	swapIn := map[string]int64{"/browser": 512}
	saved, _ := a.FreezeRows(at, end, swapIn)
	if len(saved) != 1 || len(saved[0].Victims) != 1 {
		t.Fatalf("saved: %+v", saved)
	}
	for _, visible := range []bool{true, false} {
		if !visible {
			stale.Add(tr.Sample(end, groups[:1]))
		}
		var gaps FreezeGaps
		stale.RememberGaps(at, at, end, 0, &gaps)
		rows, _ := stale.FreezeRows(at, end, gaps.ContinuousSwapIn(at, end, swapIn), saved...)
		if len(rows) != 1 || rows[0].Matched != 16<<20 || !rows[0].At.Equal(at.Add(2*time.Second)) || (len(rows[0].Victims) > 0) != visible || visible && rows[0].Victims[0].Matched != 16<<20 {
			t.Fatalf("visible=%t, recovered: %+v", visible, rows)
		}
	}
}

// A save started before the gap can finish after it. The old file can
// acquire matches for the returning group after restart, under the same name.
func TestFreezeRowsBeforeWindowGap(t *testing.T) {
	at := time.Unix(1800000000, 0)
	since := at.Add(-time.Minute)
	tr := NewTracker(0, 0)
	a := NewAggregate()
	g := []Group{{Path: "/worker"}, {Path: "/browser"}}
	a.Add(tr.Sample(since, g))
	g[0].Anon, g[1].Swap = 8<<20, 8<<20
	a.Add(tr.Sample(at.Add(-time.Second), g))
	stale, rev := a.Snapshot()
	a.Add(tr.Sample(at, g[:1]))
	a.MarkSaved(rev)
	end := at.Add(2 * time.Second)
	var gaps FreezeGaps
	a.RememberGaps(since, at, end, 0, &gaps)
	excluded, after := gaps.SwapInGaps, gaps.SwapInAfter
	if excluded["/browser"] || after["/browser"] != at.UnixNano() {
		t.Fatalf("gap at excluded left boundary: %v %v", excluded, after)
	}
	stale.Add(tr.Sample(at.Add(time.Second), g))
	g[0].Anon, g[1].Swap = 11<<20, 11<<20
	stale.Add(tr.Sample(end, g))
	rows, _ := stale.FreezeRowsAfter(since, end, map[string]int64{"/browser": 512}, after)
	if len(rows) != 1 || rows[0].Matched != 11<<20 || !slices.Equal(rows[0].Victims, []Victim{{"/browser", 3 << 20, end}}) {
		t.Fatalf("only the new instance should be linked: %+v", rows)
	}
	_, rev = a.Snapshot()
	a.MarkSaved(rev)
	var persisted FreezeGaps
	a.RememberGaps(since, at, end, 0, &persisted)
	if saved := persisted.SwapInAfter; len(saved) != 0 {
		t.Fatalf("already persisted gaps copied into a new freeze: %v", saved)
	}
	a.Prune(end)
	if len(a.gapRevision) != 0 || a.gaps["/browser"] != at.UnixNano() {
		t.Fatal("only the pending revision should be cleared after save")
	}
}

// After the aggregate clears a path, the absence of a pair no longer shows
// whether the freeze itself retained the gap for a later extension.
func TestFreezeGapExtension(t *testing.T) {
	from := time.Unix(1800000000, 0)
	to := from.Add(40 * time.Second)
	const step = 10 * time.Second
	since := from.Add(-time.Hour)
	left, right := from.Add(-step), to.Add(step)
	a := NewAggregate()
	a.gaps = map[string]int64{
		"/before":  left.UnixNano(),
		"/left":    left.Add(time.Nanosecond).UnixNano(),
		"/end":     to.UnixNano(),
		"/right":   right.UnixNano(),
		"/beyond":  right.Add(time.Nanosecond).UnixNano(),
		"/expired": since.Add(-time.Nanosecond).UnixNano(),
	}
	a.gapRevision = map[string]uint64{"/expired": 1}
	var gaps FreezeGaps
	a.RememberGaps(since, from, to, step, &gaps)
	if !gaps.SwapInGaps["/end"] ||
		len(gaps.SwapInAfter) != 1 || gaps.SwapInAfter["/left"] != a.gaps["/left"] ||
		len(gaps.SwapInNext) != 1 || gaps.SwapInNext["/right"] != right.UnixNano() {
		t.Fatalf("extension limits: %+v", gaps)
	}
	raw := map[string]int64{"/left": 10, "/right": 20}
	if got := gaps.ContinuousSwapIn(left.Add(time.Nanosecond), right.Add(-time.Nanosecond), raw); len(got) != 2 {
		t.Fatalf("excluded before extension reached gap: %v", got)
	}
	// A second disappearance cannot postpone the first exclusion.
	a.gaps["/end"] = right.UnixNano()
	a.gaps["/right"] = right.Add(time.Second).UnixNano()
	a.RememberGaps(since, from, to.Add(time.Second), step, &gaps)
	if _, duplicate := gaps.SwapInNext["/end"]; duplicate {
		t.Fatal("stored another gap for an already excluded path")
	}
	if got := gaps.ContinuousSwapIn(left, right, raw); len(got) != 0 {
		t.Fatalf("included after extension reached gap: %v", got)
	}
}

func TestFreezeSavedVictimGap(t *testing.T) {
	at := time.Unix(1800000000, 0)
	end := at.Add(time.Second)
	old := TimedRow{Cgroup: "/worker", At: end, Matched: 11 << 20, Victims: []Victim{
		{"/old", 8 << 20, at},
		{"/new", 3 << 20, end},
	}}
	pages := map[string]int64{"/old": 512, "/new": 10}
	after := map[string]int64{"/old": at.UnixNano(), "/new": at.UnixNano()}
	rows, _ := NewAggregate().FreezeRowsAfter(at, end, pages, after, old)
	if len(rows) != 1 || rows[0].Matched != old.Matched || !slices.Equal(rows[0].Victims, old.Victims[1:]) {
		t.Fatalf("saved total and contributions after the gap: %+v", rows)
	}
}
