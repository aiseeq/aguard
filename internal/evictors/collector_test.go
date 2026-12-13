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
