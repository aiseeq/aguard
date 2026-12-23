package resourcedays

import (
	"fmt"
	"maps"
	"math"
	"math/rand/v2"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var start = time.Date(2026, 12, 1, 23, 50, 0, 0, time.UTC)

func snap(seconds int64, groups ...map[string]Group) Snapshot {
	s := Snapshot{Boot: "one", Busy: seconds * 1e6, Groups: map[string]Group{"/": {Inode: 1, CPU: seconds * 1e6}}}
	for _, more := range groups {
		maps.Copy(s.Groups, more)
	}
	return s
}

func resolve(_, path string) Owner {
	return Owner{Project: "git/" + strings.TrimSuffix(filepath.Base(path), ".scope"), Part: "тесты"}
}

func row(t *testing.T, rows []Row, host, project, part string) Row {
	t.Helper()
	var found []Row
	for _, r := range rows {
		if r.Host == host && r.Project == project && r.Part == part {
			found = append(found, r)
		}
	}
	if len(found) != 1 {
		t.Fatalf("%s %q %q: %d rows", host, project, part, len(found))
	}
	return found[0]
}

func check(t *testing.T, got *float64, want float64) {
	t.Helper()
	if got == nil {
		t.Fatalf("missing metric, want %g", want)
	}
	if math.Abs(*got-want) > 1e-12 {
		t.Fatalf("got %.15g, want %.15g", *got, want)
	}
}

func dayOf(samples ...Snapshot) *Day {
	d := NewDay(start.Format(time.DateOnly))
	for i, s := range samples {
		d.Sample(start.Add(time.Duration(i)*time.Minute), "laptop", s, resolve)
	}
	return d
}

func TestNewSubtreeFromZero(t *testing.T) {
	d := dayOf(snap(500), snap(560, map[string]Group{
		"/new.slice":         {Inode: 2, CPU: 60e6},
		"/new.slice/B.scope": {Inode: 3, CPU: 60e6},
	}))
	check(t, row(t, d.Rows(), "laptop", "git/B", "тесты").CPU, 60./3600)
	check(t, row(t, d.Rows(), "laptop", "", "").CPU, 0)
}

func TestDeadChildUnderSlice(t *testing.T) {
	d := dayOf(snap(80, map[string]Group{
		"/x.slice":         {Inode: 2, CPU: 70e6},
		"/x.slice/A.scope": {Inode: 3, CPU: 40e6},
		"/x.slice/B.scope": {Inode: 4, CPU: 30e6},
	}), snap(120, map[string]Group{
		"/x.slice":         {Inode: 2, CPU: 110e6},
		"/x.slice/A.scope": {Inode: 3, CPU: 50e6},
	}))
	check(t, row(t, d.Rows(), "laptop", "", "").CPU, 30./3600)
	check(t, row(t, d.Rows(), "laptop", "git/A", "").CPU, 10./3600)
}

func TestChildrenOverParentClipped(t *testing.T) {
	d := dayOf(snap(0), snap(60, map[string]Group{
		"/a.slice":         {Inode: 2, CPU: 80e6},
		"/a.slice/B.scope": {Inode: 3, CPU: 60e6},
		"/a.slice/C.scope": {Inode: 4, CPU: 20e6},
		"/D.scope":         {Inode: 5, CPU: 40e6},
	}))
	for project, seconds := range map[string]float64{"git/B": 30, "git/C": 10, "git/D": 20, "": 0, "*": 60} {
		check(t, row(t, d.Rows(), "laptop", project, "").CPU, seconds/3600)
	}
}

func TestCounterResetAndReboot(t *testing.T) {
	child := func(n int64, ino uint64) map[string]Group {
		return map[string]Group{"/A.scope": {Inode: ino, CPU: n * 1e6}}
	}
	last := snap(1000, child(800, 3))
	last.Boot = "two"
	d := dayOf(snap(100, child(50, 2)), snap(110, child(3, 2)), snap(120, child(6, 3)), snap(2, child(1, 3)), last)
	r := row(t, d.Rows(), "laptop", "*", "")
	check(t, r.CPU, 20./3600)
	check(t, r.Proc, 20./3600)
	check(t, row(t, d.Rows(), "laptop", "git/A", "").CPU, 6./3600)
	if r.Hours != 3./60 {
		t.Fatal(r.Hours)
	}
}

func TestSumEqualsRoot(t *testing.T) {
	rng := rand.New(rand.NewPCG(42, 73))
	for range 100 {
		before := snap(1000)
		after := snap(1001 + rng.Int64N(100))
		paths := []string{"/"}
		for i := range 80 {
			unit := fmt.Sprintf("%d.scope", i)
			if rng.IntN(3) == 0 {
				unit += ".slice"
			}
			path := filepath.Join(paths[rng.IntN(len(paths))], unit)
			paths = append(paths, path)
			g := Group{Inode: uint64(i + 2), CPU: rng.Int64N(10e6)}
			if rng.IntN(2) == 0 {
				before.Groups[path] = g
			}
			g.CPU += rng.Int64N(20e6)
			after.Groups[path] = g
		}
		var sum float64
		for _, r := range dayOf(before, after).Rows() {
			if r.Host == "laptop" && r.Part == "" && r.Project != "*" {
				if *r.CPU < 0 {
					t.Fatal(r)
				}
				sum += *r.CPU
			}
		}
		check(t, &sum, float64(after.Groups["/"].CPU-before.Groups["/"].CPU)/3.6e9)
	}
}

func TestProcStatBusyWithoutIdle(t *testing.T) {
	const recorded = "cpu  287502871 11689973 126899942 689512585 23523031 11903008 8064737 0 0 0\n"
	for _, tc := range []struct {
		stat  string
		steal int64
	}{
		{recorded, 0}, {strings.Replace(recorded, " 0 0 0", " 73 31 13", 1), 73},
	} {
		got, err := BusyUsec(tc.stat + "cpu0 1 2 3 4 5 6 7 8 9 10\n")
		want := (287502871 + 11689973 + 126899942 + 11903008 + 8064737 + tc.steal) * 10000
		if err != nil || got != want {
			t.Fatalf("got %d, want %d: %v", got, want, err)
		}
	}
}

func TestProjectRAMAndHours(t *testing.T) {
	d := NewDay(start.Format(time.DateOnly))
	sample := func(minute int, a, b int64) {
		d.Sample(start.Add(time.Duration(minute)*time.Minute), "laptop", snap(int64(minute), map[string]Group{
			"/A.scope": {Inode: 2, RAM: new(a * 1e9)},
			"/B.scope": {Inode: 3, RAM: new(b * 1e9)},
		}), func(_, path string) Owner { return Owner{Project: "git/P", Part: path} })
	}
	sample(0, 99, 99)
	sample(1, 4, 2)
	sample(3, 1, 3)
	r := row(t, d.Rows(), "laptop", "git/P", "")
	check(t, r.Avg, 14./3)
	check(t, r.Peak, 6)
	check(t, &r.Hours, 3./60)
	check(t, row(t, d.Rows(), "laptop", "git/P", "/B.scope").Peak, 3)
}

func TestDiskLayersAndIndependentDevices(t *testing.T) {
	raw := func(io string) Snapshot {
		r := Raw{Boot: "one", Stat: "cpu 1 2 3 4 5 6 7 8", Disks: [][]string{{"8:0", "252:0", "252:2"}, {"8:1", "252:2"}},
			Groups: map[string]RawGroup{"/": {Inode: 1, CPU: new("usage_usec 1\n"), IO: &io}}}
		s, err := r.Parse()
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	before := raw("8:0 rbytes=100 wbytes=0\n252:0 rbytes=5 wbytes=40\n8:1 rbytes=10 wbytes=90")
	after := raw("8:0 rbytes=107 wbytes=9\n252:0 rbytes=15 wbytes=45\n8:1 rbytes=13 wbytes=92\n252:2 rbytes=500 wbytes=500")
	r := row(t, dayOf(before, after).Rows(), "laptop", "*", "")
	check(t, r.Read, 13e-9)
	check(t, r.Write, 11e-9)
}

func TestOwnerLifetimeAndMissingControllers(t *testing.T) {
	d := NewDay(start.Format(time.DateOnly))
	calls := 0
	for i, ino := range []uint64{2, 2, 3} {
		cur := snap(int64(i)*10, map[string]Group{
			"/A.scope": {Inode: ino, CPU: 5e6},
			"/B.scope": {Inode: 4, RAM: new(int64(4e9))},
		})
		d.Sample(start.Add(time.Duration(i)*time.Minute), "laptop", cur, func(_, path string) Owner {
			if path == "/B.scope" {
				return Owner{Project: "git/B"}
			}
			calls++
			return Owner{Project: fmt.Sprintf("git/A%d", calls)}
		})
	}
	if calls != 2 {
		t.Fatalf("%d owner lookups", calls)
	}
	r := row(t, d.Rows(), "laptop", "git/A2", "")
	check(t, r.CPU, 5./3600)
	if r.Avg != nil || r.Read != nil {
		t.Fatalf("missing counters reported as zero: %+v", r)
	}
}

// Последние секунды закрытой области — её хозяину, а не родителю; в базе следующего шага её уже нет.
func TestEndedScopeTailGoesToOwner(t *testing.T) {
	const consumed = `"MESSAGE_ID":"` + unitConsumed + `",`
	ended, err := parseEnded(`{` + consumed + `"USER_UNIT":"A.scope","CPU_USAGE_NSEC":"3000000000"}
{` + consumed + `"USER_UNIT":"A.scope","CPU_USAGE_NSEC":"9000000000"}
{` + consumed + `"USER_UNIT":"B.scope","CPU_USAGE_NSEC":"99000000000"}
{` + consumed + `"USER_UNIT":"gone.scope","CPU_USAGE_NSEC":"5000000000"}
{` + consumed + `"USER_UNIT":"mute.scope"}
`)
	if err != nil {
		t.Fatal(err)
	}
	before := snap(10, map[string]Group{
		"/A.scope": {Inode: 2, CPU: 4e6}, "/A.scope/child": {Inode: 3, CPU: 4e6}, "/B.scope": {Inode: 4, CPU: 1e6},
		"/slice": {Inode: 5}, "/slice/gone.scope": {Inode: 6},
	})
	after := snap(20, map[string]Group{"/B.scope": {Inode: 4, CPU: 2e6}})
	after.Ended = ended
	d := dayOf(before, after, snap(21, map[string]Group{"/B.scope": {Inode: 4, CPU: 2e6}}))
	rows := d.Rows()
	check(t, row(t, rows, "laptop", "git/A", "").CPU, 5./3600)      // 9 с итога без 4 с, учтённых раньше
	check(t, row(t, rows, "laptop", "git/A", "тесты").CPU, 5./3600) // часть сохранилась
	check(t, row(t, rows, "laptop", "git/B", "").CPU, 1./3600)      // живая область считается по своему счётчику
	check(t, row(t, rows, "laptop", "", "ядро").CPU, 5./3600)       // 11 с корня без областей
	check(t, row(t, rows, "laptop", "*", "").CPU, 11./3600)
}

// Итог больше прироста родителя не создаёт расхода, которого машина не тратила.
func TestEndedScopeStaysWithinParent(t *testing.T) {
	after := snap(12)
	after.Ended = map[string]End{"A.scope": {CPU: 50e6}}
	rows := dayOf(snap(10, map[string]Group{"/A.scope": {Inode: 2}}), after).Rows()
	check(t, row(t, rows, "laptop", "git/A", "").CPU, 2./3600)
	check(t, row(t, rows, "laptop", "*", "").CPU, 2./3600)
}

func TestParseEndedRejectsBroken(t *testing.T) {
	for _, bad := range []string{"-- No entries --\n", `{"USER_UNIT":"A.scope","CPU_USAGE_NSEC":"много"}`} {
		if got, err := parseEnded(bad); err == nil {
			t.Errorf("%q: %v", bad, got)
		}
	}
}

// Область worker, прожившая меньше шага, идёт хозяину из подписи один раз, сколько бы шагов её итог ни был в журнале.
func TestUnseenWorkerScopeCountedOnce(t *testing.T) {
	const started = `{"MESSAGE_ID":"` + unitStarted + `","USER_UNIT":"`
	const consumed = `{"MESSAGE_ID":"` + unitConsumed + `","USER_UNIT":"`
	ended, err := parseEnded(started + `worker-a.scope","MESSAGE":"Started worker-a.scope - worker pc tree=/x/my.demo command."}
` + started + `graft-heavy-1.scope","MESSAGE":"Started graft-heavy-1.scope."}
` + consumed + `worker-a.scope","CPU_USAGE_NSEC":"3000000000"}
` + consumed + `graft-heavy-1.scope","CPU_USAGE_NSEC":"2000000000"}
`)
	if err != nil {
		t.Fatal(err)
	}
	if got := ended["worker-a.scope"]; got != (End{CPU: 3e6, Description: "worker pc tree=/x/my.demo command"}) {
		t.Fatalf("подпись: %+v", got)
	}
	at := func(seconds int64, ended map[string]End) Snapshot {
		s := snap(seconds, map[string]Group{"/agents.slice": {Inode: 2, CPU: seconds * 1e6}})
		s.Ended = ended
		return s
	}
	rows := dayOf(at(10, map[string]End{}), at(20, ended), at(30, ended)).Rows()
	check(t, row(t, rows, "laptop", "git/worker-a", "").CPU, 3./3600)
	check(t, row(t, rows, "laptop", "*", "").CPU, 20./3600)
	for _, r := range rows {
		if r.Project == "git/graft-heavy-1" {
			t.Errorf("область без подписи отнесена: %+v", r)
		}
	}
	// После старта службы прежнего журнала нет: что уже посчитано, неизвестно, и шаг пропускается.
	for _, r := range dayOf(at(10, nil), at(20, ended)).Rows() {
		if r.Project == "git/worker-a" {
			t.Errorf("посчитано без прежнего журнала: %+v", r)
		}
	}
}

// Область, видимая обходу, считается по своему счётчику, а её итог из журнала добавляет только хвост: ни прирост, ни
// хвост не считаются дважды, в каком бы порядке ни пришли обход и журнал.
func TestSeenWorkerScopeNotCountedTwice(t *testing.T) {
	const w = "/agents.slice/worker-a.scope"
	total := map[string]End{"worker-a.scope": {CPU: 100e6, Description: "worker pc tree=/x"}}
	at := func(seconds int64, ended map[string]End, groups map[string]Group) Snapshot {
		s := snap(seconds, map[string]Group{"/agents.slice": {Inode: 2, CPU: seconds * 1e6}}, groups)
		s.Ended = ended
		return s
	}
	none, live := map[string]End{}, map[string]Group{w: {Inode: 5, CPU: 90e6}}
	for _, tc := range []struct {
		name  string
		steps []Snapshot
		want  float64
	}{
		{"закрылась между обходом и журналом", []Snapshot{at(1000, none, nil), at(1200, total, live), at(1400, total, nil), at(1600, total, nil)}, 100},
		{"до закрытия учтено 90 с", []Snapshot{at(1000, none, live), at(1200, total, nil), at(1400, total, nil)}, 10},
	} {
		check(t, row(t, dayOf(tc.steps...).Rows(), "laptop", "git/worker-a", "").CPU, tc.want/3600)
		if t.Failed() {
			t.Fatal(tc.name)
		}
	}
}

// Итог прошлого запуска службы новому запуску не приписывается; сообщение с непечатным знаком снимка не отменяет.
func TestParseEndedRestartAndBytes(t *testing.T) {
	ended, err := parseEnded(`{"MESSAGE_ID":"` + unitConsumed + `","USER_UNIT":"a.service","CPU_USAGE_NSEC":"33000000000","MESSAGE":[1,2]}
{"MESSAGE_ID":"` + unitConsumed + `","USER_UNIT":"b.service","CPU_USAGE_NSEC":"5000000000","MESSAGE":[1,2]}
{"MESSAGE_ID":"` + unitStarted + `","USER_UNIT":"a.service","MESSAGE":[1,2]}
`)
	if err != nil || len(ended) != 1 || ended["b.service"].CPU != 5e6 {
		t.Fatalf("итоги %+v, %v", ended, err)
	}
}
