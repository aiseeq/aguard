package iowatch

import (
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/evictors"
)

func retryTree(t *testing.T, root string) (Roots, string, func(string, int, int)) {
	t.Helper()
	roots := Roots{Proc: root + "/proc", Cgroup: root + "/cg", Block: root + "/block"}
	writeFile(t, roots.Proc+"/meminfo", "MemAvailable: 100000 kB\nDirty: 0 kB\nWriteback: 0 kB\nSwapTotal: 100000 kB\nSwapFree: 90000 kB\n")
	writeFile(t, roots.Block+"/nvme0n1/dev", "259:0\n")
	if e := os.MkdirAll(roots.Block+"/nvme0n1/holders", 0700); e != nil {
		t.Fatal(e)
	}
	prefix := fmt.Sprintf("/user.slice/user-%d.slice/", os.Getuid())
	write := func(p string, an, sw int) {
		d := roots.Cgroup + prefix + p + "/"
		for k, v := range map[string]string{
			"cgroup.procs": "42\n", "io.pressure": "some total=0\nfull total=0\n",
			"memory.pressure":     "some total=0\nfull total=0\n",
			"memory.stat":         fmt.Sprintf("anon %d\n", an<<20),
			"memory.swap.current": fmt.Sprintln(sw << 20),
		} {
			writeFile(t, d+k, v)
		}
	}
	return roots, prefix, write
}

func TestPriceRetry(t *testing.T) {
	root := t.TempDir()
	roots, prefix, write := retryTree(t, root)
	a := evictors.NewAggregate()
	at := time.Unix(1800000000, 0)
	r, e := NewDetailReader(roots, "nvme0n1")
	if e != nil {
		t.Fatal(e)
	}
	pass := func(i int, fail bool) {
		step, skip, err := r.Read(at.Add(time.Duration(i) * time.Second))
		if (err != nil) != fail || skip != nil {
			t.Fatalf("pass %d: %v, %v", i, err, skip)
		}
		if err == nil {
			a.Add(step.TakeEvictorInterval())
		}
	}
	write("a", 1, 0)
	write("v", 1, 0)
	pass(0, false)
	write("a", 9, 0)
	write("v", 1, 8)
	pass(1, false)
	r.Close()
	f := root + "/evictors.json"
	if e := evictors.Save(f, a); e != nil {
		t.Fatal(e)
	}
	a, e = evictors.Load(f, at)
	if e != nil {
		t.Fatal(e)
	}
	if e = os.RemoveAll(roots.Cgroup + prefix + "v"); e != nil {
		t.Fatal(e)
	}
	r, e = NewDetailReader(roots, "nvme0n1")
	if e != nil {
		t.Fatal(e)
	}
	defer r.Close()
	// A regular file can be opened and rewound but fails the PID directory read.
	r.processes.dir, e = os.Open(roots.Proc + "/meminfo")
	if e != nil {
		t.Fatal(e)
	}
	pass(2, true)
	seeded, _ := a.TimedRows(at, at.Add(time.Minute), -1)
	if len(seeded) != 1 || len(seeded[0].Victims) != 1 || seeded[0].Victims[0].Matched != 8<<20 {
		t.Fatalf("lost link before first success: %+v", seeded)
	}
	r.processes.dir.Close()
	r.processes.dir = nil
	pass(3, false)
	rows, _ := a.TimedRows(at, at.Add(time.Minute), -1)
	if len(rows) != 1 || rows[0].Matched != 8<<20 || len(rows[0].Victims) != 0 {
		t.Fatalf("first successful pass did not clear old victim: %+v", rows)
	}
	pass(4, false)
	write("v", 1, 12)
	pass(15, false)
	writeFile(t, roots.Cgroup+prefix+"v/memory.stat", "anon 1048576\npswpin 300\n")
	st, _, e := r.Read(at.Add(16 * time.Second))
	if e != nil {
		t.Fatal(e)
	}
	a.Add(st.TakeEvictorInterval())
	rec := NewRecorder(Default())
	rec.Detail(st)
	ev := rec.FreezeEvidence(at, at.Add(time.Minute))
	rows, _ = a.FreezeRows(at, at.Add(time.Minute), ev.SwapInPaths)
	if ev.SwapInPaths[prefix+"v"] != 300 || len(rows) != 1 || len(rows[0].Victims) != 0 {
		t.Fatalf("returned: swap-in=%v, rows=%+v", ev.SwapInPaths, rows)
	}
}

func TestReviewFirstSuccess(t *testing.T) {
	for _, warm := range []bool{false, true} {
		t.Run(fmt.Sprintf("warm=%t", warm), func(t *testing.T) {
			roots, _, write := retryTree(t, t.TempDir())
			r, err := NewDetailReader(roots, "nvme0n1")
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			at := time.Unix(1800000000, 0)
			a := evictors.NewAggregate()
			pass := func(i int, fail bool) {
				t.Helper()
				st, skip, err := r.ReadWithEvictors(at.Add(time.Duration(i) * time.Second))
				if (err != nil) != fail || skip != nil {
					t.Fatalf("pass %d: %v, %v", i, err, skip)
				}
				if err == nil {
					a.Add(st.TakeEvictorInterval())
				}
			}
			write("a", 1, 0)
			write("v", 1, 0)
			if warm {
				pass(0, false)
				r.processes.dir.Close()
			}
			r.processes.dir, err = os.Open(roots.Proc + "/meminfo")
			if err != nil {
				t.Fatal(err)
			}
			pass(2, true)
			r.processes.dir.Close()
			r.processes.dir = nil
			write("a", 9, 0)
			write("v", 1, 8)
			pass(3, false)
			if rows, _ := a.TimedRows(at, at.Add(time.Minute), -1); len(rows) != 0 {
				t.Fatalf("first successful result already has matches: %+v", rows)
			}
			write("a", 11, 0)
			write("v", 1, 11)
			pass(4, false)
			if rows, _ := a.TimedRows(at, at.Add(time.Minute), -1); len(rows) != 1 || rows[0].Matched != 2<<20 {
				t.Fatalf("lost next interval: %+v", rows)
			}
		})
	}
}

func TestUserFreezeLegacySnapshotAddsOnlyNewSeconds(t *testing.T) {
	at := time.Unix(1800000000, 0)
	saved := &UserFreezeEvidence{From: at.Add(-20 * time.Second), To: at.Add(20 * time.Second),
		CgroupSwapIn: []Ranked{{Name: "chrome", Value: 300}}}
	rec := NewRecorder(Default())
	for _, sec := range []int{20, 21} {
		rec.Detail(Step{At: at.Add(time.Duration(sec) * time.Second), Cgroups: []Cgroup{{Path: "/chrome", SwapIn: 22}}})
	}
	for range 2 {
		saved = rec.ExtendFreezeEvidence(saved.From, at.Add(25*time.Second), saved)
		if !saved.Partial || len(saved.CgroupSwapIn) != 1 || saved.CgroupSwapIn[0].Value != 322 || saved.SwapInPaths["/chrome"] != 22 {
			t.Fatalf("legacy ranking and known path evidence: %+v", saved)
		}
	}
}

func TestFreezeWindowCapacityEviction(t *testing.T) {
	at := time.Unix(1800000000, 0)
	rec := NewRecorder(Default())
	rec.ring = &Ring{records: make([]Record, 2), window: time.Hour}
	rec.Step(Step{At: at})
	rec.Detail(Step{At: at.Add(time.Second)})
	to := at.Add(2 * time.Second)
	if rec.FreezeEvidence(at, to).Partial {
		t.Fatal("full ring still contains the requested start")
	}
	rec.Detail(Step{At: to})
	whole, tail := rec.FreezeEvidence(at, to), rec.FreezeEvidence(at.Add(time.Second), to)
	if whole == nil || !whole.Partial || tail == nil || tail.Partial {
		t.Fatal("capacity eviction should only affect the window containing the evicted second")
	}
}

func TestUserFreezeGapClone(t *testing.T) {
	uf := &UserFreeze{}
	uf.SwapInGaps = map[string]bool{"/chrome": true}
	uf.SwapInAfter = map[string]int64{"/other": 42}
	uf.SwapInNext = map[string]int64{"/other": 123}
	cases := []Case{{UserFreeze: uf}}
	cloned := CloneCases(cases)
	delete(cases[0].UserFreeze.SwapInGaps, "/chrome")
	delete(cases[0].UserFreeze.SwapInAfter, "/other")
	delete(cases[0].UserFreeze.SwapInNext, "/other")
	got := cloned[0].UserFreeze
	if !got.SwapInGaps["/chrome"] || got.SwapInAfter["/other"] != 42 || got.SwapInNext["/other"] != 123 {
		t.Fatal("saved exclusion shared between snapshots")
	}
}
