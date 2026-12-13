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
			!slices.Equal(rows[0].Victims, []Victim{{Cgroup: "/z", Matched: 9 << 20, At: end}, {Cgroup: "/a", Matched: 8 << 20, At: start}}) ||
			!slices.Equal(rows[1].Victims, []Victim{{Cgroup: "/a", Matched: 3 << 20, At: start}, {Cgroup: "/candidate", Matched: 3 << 20, At: start}, {Cgroup: "/z", Matched: 3 << 20, At: start}}) {
			t.Fatalf("pair totals and times: %+v", rows)
		}
		if noEvidence, _ := snapshot.FreezeRows(start, end, nil); len(noEvidence[0].Victims) != 0 {
			t.Fatalf("inferred swap-in from growth: %+v", noEvidence)
		}
		snapshot.Prune(end.Add(28 * time.Hour))
		for _, h := range snapshot.Hours {
			if len(h.Swaps)+len(h.SwapPaths)+len(h.SwapIDs) != 0 {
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
	if got := tr.Sample(at.Add(time.Second), g); got != nil {
		t.Fatalf("invalid sample: %+v", got)
	}
	g[0].SwapMissing = false
	g[0].Swap = 20 << 20
	g[1].Anon += 10 << 20
	g[1].Swap = 5 << 20
	if got := tr.Sample(at.Add(2*time.Second), g); got != nil {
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
	if got := tr.Sample(at.Add(2*time.Second), g); got != nil {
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

// A replacement between samples must not inherit the swap or anon baseline.
func TestCollectorInstanceCounters(t *testing.T) {
	tr := NewTracker(0, 0)
	at := time.Unix(1800000000, 0)
	g := []Group{
		{Path: "/browser", Instance: Instance{Inode: 42}, Swap: 2 << 20, Anon: 12 << 20},
		{Path: "/other"},
		{Path: "/agent"},
	}
	tr.Sample(at, g)
	g[0].Instance.Inode = 43
	g[0].Anon, g[0].Swap = 3<<20, 10<<20
	g[1].Swap = 2 << 20
	g[2].Anon = 8 << 20
	got := tr.Sample(at.Add(time.Second), g)
	if got == nil || len(got.Changes) != 2 || got.Changes[0].OtherSwap != 2<<20 ||
		got.Changes[1].Path != "/browser" || got.Changes[1].OtherSwap != 2<<20 ||
		!got.Changes[1].Candidate || got.Changes[1].Anon != 3<<20 {
		t.Fatalf("carried old counters into replacement: %+v", got)
	}
}

func TestCollectorInstanceDictionaryAndLegacyHour(t *testing.T) {
	at := time.Unix(1800000000, 0)
	tr := NewTracker(0, 0)
	g := []Group{{Path: "/agent"}, {Path: "/browser"}}
	a := NewAggregate()
	tr.Sample(at, g)
	add := func(id Instance, swap int64) {
		at = at.Add(time.Second)
		g[1].Instance = id
		g[1].Swap = swap
		g[0].Anon += 2 << 20
		a.Add(tr.Sample(at, g))
	}
	add(Instance{}, 2<<20)
	// The old format persisted paths but no directory identities.
	a.Hours[0].SwapIDs = nil
	first := Instance{Inode: 42}
	second := Instance{Inode: 43}
	for _, id := range []Instance{first, second} {
		add(id, 0)
		add(id, 2<<20)
		add(id, 4<<20)
	}
	snap, _ := a.Snapshot()
	if !slices.Equal(a.Hours[0].SwapIDs, []Instance{{}, first, second}) {
		t.Fatalf("expected aligned dictionary with one entry per instance: %+v", a.Hours[0])
	}
	a.Hours[0].SwapIDs[2] = first
	start := at.Add(-time.Minute)
	rows, missing := snap.FreezeRows(start, at, map[string][]Instance{"/browser": {{}, second}})
	if missing || len(rows) != 1 || rows[0].Matched != 10<<20 || len(rows[0].Victims) != 1 ||
		rows[0].Victims[0].Instance != second || rows[0].Victims[0].Matched != 4<<20 || !rows[0].Victims[0].At.Equal(at) {
		t.Fatalf("wrong instance or old path-only data matched: %+v", rows)
	}
	for range 16 {
		rows, _ = snap.FreezeRows(start, at, map[string][]Instance{"/browser": {second, first}})
		if len(rows[0].Victims) != 2 || rows[0].Victims[0].Instance != first || rows[0].Victims[1].Instance != second {
			t.Fatalf("merged or unordered instances: %+v", rows[0])
		}
	}
}

func TestCollectorBootBoundary(t *testing.T) {
	at := time.Unix(1800000000, 0)
	const browser = "/browser"
	id := Instance{Inode: 42}
	g := []Group{{Path: "/worker"}, {Path: browser, Instance: id}}
	add := func(a *Aggregate, n int64) {
		tr := NewTracker(0, 0)
		tr.Sample(at, g)
		g[0].Anon += n
		g[1].Swap += n
		a.Add(tr.Sample(at.Add(time.Second), g))
	}
	for _, tc := range []struct {
		from, to string
		want     int64
	}{
		{"same", "same", 11 << 20},
		{"old", "new", 2 << 20},
		{"", "", 2 << 20},
		{"", "known", 2 << 20},
	} {
		a := NewAggregate()
		a.StartBoot(tc.from)
		add(a, 9<<20)
		path := filepath.Join(t.TempDir(), "evictors.json")
		snapshot, _ := a.Snapshot()
		if err := Save(path, snapshot); err != nil {
			t.Fatal(err)
		}
		b, err := Load(path, at)
		if err != nil {
			t.Fatal(err)
		}
		b.StartBoot(tc.to)
		add(b, 2<<20)
		rows, _ := b.FreezeRows(at, at.Add(time.Minute), map[string][]Instance{browser: {id}})
		if len(rows) != 1 || rows[0].Matched != 11<<20 || len(rows[0].Victims) != 1 || rows[0].Victims[0].Matched != tc.want {
			t.Fatalf("boot %q to %q: %+v", tc.from, tc.to, rows)
		}
		b.Prune(at.Add(28 * time.Hour))
		if b.Hours[0].SwapBootID != "" {
			t.Fatal("boot ID retained after pruning")
		}
	}
}
