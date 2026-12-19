package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/cpuwatch"
	"github.com/aiseeq/aguard/internal/orphans"
	"github.com/aiseeq/akit/v2/proc"
)

func applyOrphansProgress(trees []orphans.Tree, measures map[string]orphans.Measurement, st *orphans.State, now time.Time, awake, window time.Duration) {
	orphans.ApplyProgress(trees, measures, st, now, awake, window, "test-boot")
}

func writeFakeProcFile(t *testing.T, path, value string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(value), 0o600); err != nil {
		t.Fatal(err)
	}
}

func fakeProcStat(pid int, start, utime, stime uint64, childTicks ...uint64) string {
	f := make([]string, 20)
	for i := range f {
		f[i] = "0"
	}
	f[0], f[11], f[12], f[19] = "S", fmt.Sprint(utime), fmt.Sprint(stime), fmt.Sprint(start)
	if len(childTicks) > 0 {
		f[13] = fmt.Sprint(childTicks[0])
	}
	if len(childTicks) > 1 {
		f[14] = fmt.Sprint(childTicks[1])
	}
	return fmt.Sprintf("%d (worker) %s\n", pid, strings.Join(f, " "))
}

func TestOrphanMeasurementsReadsMatchingProcessCounters(t *testing.T) {
	root := t.TempDir()
	now := time.Unix(1_700_000_000, 0)
	writeFakeProcFile(t, filepath.Join(root, "stat"), "btime 1000000000\n")
	writeFakeProcFile(t, filepath.Join(root, "321", "stat"), fakeProcStat(321, 77, 3000, 3000))
	writeFakeProcFile(t, filepath.Join(root, "321", "io"), "rchar: 1200000\nwchar: 1000000\n")
	p := &proc.Proc{Pid: 321, Start: 77, StartRaw: "77", Comm: "worker"}
	tree := orphans.Tree{Root: p, Members: []*proc.Proc{p}}
	m := orphanMeasurements([]orphans.Tree{tree}, &proc.Snapshot{Procs: map[int]*proc.Proc{321: p}}, root, t.TempDir(), now, nil, nil)[tree.RootKey()]
	got := m.Counters[processCounterKey(321, 77)]
	if !m.Known || got.CPU != 60 || got.IO != 2_200_000 {
		t.Fatalf("измерение %+v, известность %v", got, m.Known)
	}
}

func TestOrphanMeasurementsMissingTreeMemberMakesClosingSampleUnknown(t *testing.T) {
	root := t.TempDir()
	now := time.Unix(1_700_000_000, 0)
	parent := &proc.Proc{Pid: 321, Ppid: 1, Start: 77, StartRaw: "77", Comm: "worker"}
	child := &proc.Proc{Pid: 322, Ppid: parent.Pid, Start: 88, StartRaw: "88", Comm: "child"}
	writeFakeProcFile(t, filepath.Join(root, "stat"), "btime 1000000000\n")
	writeFakeProcFile(t, filepath.Join(root, "321", "stat"), fakeProcStat(parent.Pid, parent.Start, 0, 0))
	writeFakeProcFile(t, filepath.Join(root, "321", "io"), "rchar: 0\nwchar: 0\n")
	tree := orphans.Tree{Root: parent, Members: []*proc.Proc{parent, child}, Verdict: orphans.Reap}
	snap := &proc.Snapshot{Procs: map[int]*proc.Proc{parent.Pid: parent, child.Pid: child}}
	m := orphanMeasurements([]orphans.Tree{tree}, snap, root, t.TempDir(), now, nil, nil)[tree.RootKey()]
	if m.Known {
		t.Fatalf("пропавший потомок не сделал замер неизвестным: %+v", m)
	}
}

func TestOrphanChildCPUProgressMakesTreeBusy(t *testing.T) {
	root := t.TempDir()
	cgroupRoot := t.TempDir()
	now := time.Unix(1_700_000_000, 0)
	writeFakeProcFile(t, filepath.Join(root, "stat"), "btime 1000000000\n")
	p := &proc.Proc{Pid: 321, Start: 77, StartRaw: "77", Comm: "bash", StartAt: now.Add(-2 * time.Hour)}
	tree := orphans.Tree{Root: p, Members: []*proc.Proc{p}, Verdict: orphans.Reap, DeadBy: now.Add(-2 * time.Hour)}
	snap := &proc.Snapshot{Procs: map[int]*proc.Proc{321: p}}
	st := &orphans.State{}
	write := func(child uint64) {
		writeFakeProcFile(t, filepath.Join(root, "321", "stat"), fakeProcStat(321, 77, 0, 0, child, 0))
		writeFakeProcFile(t, filepath.Join(root, "321", "io"), "rchar: 0\nwchar: 0\n")
	}
	write(0)
	m := orphanMeasurements([]orphans.Tree{tree}, snap, root, cgroupRoot, now, nil, nil)
	trees := []orphans.Tree{tree}
	applyOrphansProgress(trees, m, st, now, time.Hour, time.Hour)
	write(6000) // 60 секунд по 100 тиков в секунду
	trees[0].Verdict = orphans.Reap
	m = orphanMeasurements(trees, snap, root, cgroupRoot, now.Add(time.Hour), nil, nil)
	applyOrphansProgress(trees, m, st, now.Add(time.Hour), 2*time.Hour, time.Hour)
	if trees[0].Verdict != orphans.Busy || st.LastWindow[tree.RootKey()].CPU != 60 {
		t.Fatalf("прирост CPU детей не учтён: verdict=%v, окно=%+v", trees[0].Verdict, st.LastWindow[tree.RootKey()])
	}
}

func TestOrphanCstimeProgressAndAwakeWindow(t *testing.T) {
	procRoot, cgroupRoot := t.TempDir(), t.TempDir()
	start := time.Unix(1_700_000_000, 0)
	p := &proc.Proc{Pid: 322, Start: 88, StartRaw: "88", Comm: "bash", StartAt: start.Add(-3 * time.Hour)}
	tree := orphans.Tree{Root: p, Members: []*proc.Proc{p}, Verdict: orphans.Reap, DeadBy: start.Add(-3 * time.Hour)}
	snap := &proc.Snapshot{Procs: map[int]*proc.Proc{p.Pid: p}}
	st := &orphans.State{}
	write := func(userTicks, childTicks uint64, io uint64) {
		writeFakeProcFile(t, filepath.Join(procRoot, "stat"), "btime 1000000000\n")
		writeFakeProcFile(t, filepath.Join(procRoot, "322", "stat"), fakeProcStat(322, 88, userTicks, 0, 0, childTicks))
		writeFakeProcFile(t, filepath.Join(procRoot, "322", "io"), fmt.Sprintf("rchar: %d\nwchar: 0\n", io))
	}
	measureAt := func(at time.Time) map[string]orphans.Measurement {
		return orphanMeasurements([]orphans.Tree{tree}, snap, procRoot, cgroupRoot, at, nil, nil)
	}
	awake := 10 * time.Hour
	write(0, 0, 0)
	trees := []orphans.Tree{tree}
	applyOrphansProgress(trees, measureAt(start), st, start, awake, time.Hour)

	// Растёт только cstime: 60 секунд дочернего CPU за окно.
	write(0, 6000, 0)
	measure := measureAt(start.Add(time.Hour))
	applyOrphansProgress(trees, measure, st, start.Add(time.Hour), awake+time.Hour, time.Hour)
	if trees[0].Verdict != orphans.Busy || st.LastWindow[tree.RootKey()].CPU != 60 {
		t.Fatalf("рост cstime не учтён: verdict=%v, окно=%+v", trees[0].Verdict, st.LastWindow[tree.RootKey()])
	}

	// Стенное время прошло на час, но 5 минут бодрствования ещё не закрывают окно.
	st = &orphans.State{}
	trees[0].Verdict = orphans.Reap
	write(0, 0, 0)
	applyOrphansProgress(trees, measureAt(start), st, start, awake, time.Hour)
	write(400, 0, 204800) // 4 секунды CPU и 200 КиБ IO за пять минут.
	measure = measureAt(start.Add(time.Hour))
	trees[0].Verdict = orphans.Reap
	applyOrphansProgress(trees, measure, st, start.Add(time.Hour), awake+5*time.Minute, time.Hour)
	if trees[0].Verdict == orphans.Reap || st.Windows[tree.RootKey()].Awake != awake {
		t.Fatalf("стенные часы преждевременно закрыли окно: verdict=%v, base=%+v", trees[0].Verdict, st.Windows[tree.RootKey()])
	}
	trees[0].Verdict = orphans.Reap
	applyOrphansProgress(trees, measure, st, start.Add(2*time.Hour), awake+time.Hour, time.Hour)
	if trees[0].Verdict != orphans.Reap {
		t.Fatalf("полный час бодрствования без дальнейшего прироста: %v (%s)", trees[0].Verdict, trees[0].Reason)
	}
}

func TestOrphanAwakeClockResetWaits(t *testing.T) {
	procRoot, cgroupRoot := t.TempDir(), t.TempDir()
	start := time.Unix(1_700_000_000, 0)
	p := &proc.Proc{Pid: 323, Start: 99, StartRaw: "99", Comm: "worker", StartAt: start.Add(-4 * time.Hour)}
	tree := orphans.Tree{Root: p, Members: []*proc.Proc{p}, Verdict: orphans.Reap, DeadBy: start.Add(-4 * time.Hour)}
	snap := &proc.Snapshot{Procs: map[int]*proc.Proc{p.Pid: p}}
	writeFakeProcFile(t, filepath.Join(procRoot, "stat"), "btime 1000000000\n")
	writeFakeProcFile(t, filepath.Join(procRoot, "323", "stat"), fakeProcStat(323, 99, 0, 0))
	writeFakeProcFile(t, filepath.Join(procRoot, "323", "io"), "rchar: 0\nwchar: 0\n")
	measure := orphanMeasurements([]orphans.Tree{tree}, snap, procRoot, cgroupRoot, start, nil, nil)
	st := &orphans.State{Windows: map[string]orphans.WindowBase{
		tree.RootKey(): {At: start.Add(-2 * time.Hour), Awake: 8 * time.Hour, BootID: "test-boot", Known: true, Counters: map[string]orphans.Counters{}},
	}}
	trees := []orphans.Tree{tree}
	applyOrphansProgress(trees, measure, st, start, 2*time.Hour, time.Hour)
	if trees[0].Verdict != orphans.Wait || st.Windows[tree.RootKey()].Awake != 2*time.Hour {
		t.Fatalf("после перезагрузки база не сброшена: verdict=%v, base=%+v", trees[0].Verdict, st.Windows[tree.RootKey()])
	}
}

func TestOrphanMeasurementsPermissionMakesProgressUnknown(t *testing.T) {
	root := t.TempDir()
	now := time.Unix(1_700_000_000, 0)
	writeFakeProcFile(t, filepath.Join(root, "stat"), "btime 1000000000\n")
	writeFakeProcFile(t, filepath.Join(root, "321", "stat"), fakeProcStat(321, 77, 0, 0))
	p := &proc.Proc{Pid: 321, Start: 77, StartRaw: "77", Comm: "worker"}
	tree := orphans.Tree{Root: p, Members: []*proc.Proc{p}}
	readIO := func(string, *cpuwatch.Process) error {
		return fmt.Errorf("чтение io: %w", &os.PathError{Op: "open", Path: "io", Err: syscall.EACCES})
	}
	m := orphanMeasurements([]orphans.Tree{tree}, &proc.Snapshot{Procs: map[int]*proc.Proc{321: p}}, root, t.TempDir(), now, readIO, nil)[tree.RootKey()]
	if m.Known {
		t.Fatal("ошибка доступа к io должна сделать замер неизвестным")
	}
}

func TestContainerOrphanMeasurementUsesCgroupScope(t *testing.T) {
	cgroupRoot := t.TempDir()
	id := strings.Repeat("a", 64)
	path := filepath.Join(cgroupRoot, "user.slice", "libpod-"+id+".scope")
	writeFakeProcFile(t, filepath.Join(path, "cpu.stat"), "usage_usec 40000000\n")
	root := &proc.Proc{Pid: 100, StartRaw: "100", Comm: "conmon"}
	child := &proc.Proc{Pid: 101, Ppid: 100, Cgroup: "/user.slice/libpod-" + id + ".scope/container/system.slice/task.service"}
	tree := orphans.Tree{Root: root, Members: []*proc.Proc{root}, Container: id}
	m := orphanMeasurements([]orphans.Tree{tree}, &proc.Snapshot{Procs: map[int]*proc.Proc{101: child}}, t.TempDir(), cgroupRoot, time.Now(), nil, nil)[tree.RootKey()]
	if !m.Known || m.Counters["cgroup:"+id].CPU != 40 {
		t.Fatalf("контейнерное измерение %+v", m)
	}
	child.Cgroup = ""
	m = orphanMeasurements([]orphans.Tree{tree}, &proc.Snapshot{Procs: map[int]*proc.Proc{101: child}}, t.TempDir(), cgroupRoot, time.Now(), nil, nil)[tree.RootKey()]
	if m.Known {
		t.Fatal("без cgroup замер должен быть неизвестен")
	}
}

func TestContainerOrphanMissingCPUStatIsUnknownAndBusy(t *testing.T) {
	cgroupRoot := t.TempDir()
	id := strings.Repeat("b", 64)
	path := filepath.Join(cgroupRoot, "user.slice", "libpod-"+id+".scope")
	root := &proc.Proc{Pid: 100, StartRaw: "100", Comm: "conmon", StartAt: time.Unix(1_700_000_000, 0)}
	child := &proc.Proc{Pid: 101, Ppid: 100, Cgroup: "/user.slice/libpod-" + id + ".scope/container/system.slice/task.service"}
	tree := orphans.Tree{Root: root, Members: []*proc.Proc{root}, Container: id, DeadBy: root.StartAt.Add(-time.Hour), Verdict: orphans.Reap}
	snap := &proc.Snapshot{Procs: map[int]*proc.Proc{101: child}}
	now := root.StartAt.Add(time.Hour)
	writeFakeProcFile(t, filepath.Join(path, "cpu.stat"), "usage_usec 1000000\n")
	first := orphanMeasurements([]orphans.Tree{tree}, snap, t.TempDir(), cgroupRoot, now, nil, nil)[tree.RootKey()]
	st := &orphans.State{}
	trees := []orphans.Tree{tree}
	applyOrphansProgress(trees, map[string]orphans.Measurement{tree.RootKey(): first}, st, now, time.Hour, time.Hour)
	if err := os.Remove(filepath.Join(path, "cpu.stat")); err != nil {
		t.Fatal(err)
	}
	current := orphanMeasurements(trees, snap, t.TempDir(), cgroupRoot, now.Add(time.Hour), nil, nil)[tree.RootKey()]
	if current.Known {
		t.Fatal("отсутствующий cpu.stat должен давать неизвестный замер")
	}
	trees[0].Verdict = orphans.Reap
	applyOrphansProgress(trees, map[string]orphans.Measurement{tree.RootKey(): current}, st, now.Add(time.Hour), 2*time.Hour, time.Hour)
	if trees[0].Verdict != orphans.Busy {
		t.Fatalf("неизвестный замер контейнера: %v", trees[0].Verdict)
	}
}

func TestContainerProgressVerdictsAndLinksPasta(t *testing.T) {
	for _, tc := range []struct {
		name string
		last int64
		want orphans.Verdict
	}{
		{name: "growing", last: 51_000_000, want: orphans.Busy},
		{name: "stopped", last: 1_000_000, want: orphans.Reap},
	} {
		t.Run(tc.name, func(t *testing.T) {
			procRoot, cgroupRoot := t.TempDir(), t.TempDir()
			id := strings.Repeat("c", 64)
			path := filepath.Join(cgroupRoot, "user.slice", "libpod-"+id+".scope")
			writeFakeProcFile(t, filepath.Join(path, "cpu.stat"), "usage_usec 1000000\n")
			now := time.Unix(1_700_000_000, 0)
			conmon := &proc.Proc{Pid: 100, StartRaw: "100", StartAt: now.Add(-2 * time.Hour), Comm: "conmon"}
			child := &proc.Proc{Pid: 101, Ppid: 100, Cgroup: "/user.slice/libpod-" + id + ".scope/task.service"}
			snap := &proc.Snapshot{Procs: map[int]*proc.Proc{101: child}}
			session := orphans.SessionKey{Pid: 555, ID: "dead"}
			container := orphans.Tree{Root: conmon, Members: []*proc.Proc{conmon}, Container: id, Session: session, DeadBy: now.Add(-2 * time.Hour), Verdict: orphans.Reap}
			pasta := &proc.Proc{Pid: 200, StartRaw: "200", Comm: "pasta", StartAt: now.Add(-2 * time.Hour)}
			pastaTree := orphans.Tree{Root: pasta, Members: []*proc.Proc{pasta}, Session: session, Verdict: orphans.Reap}
			st := &orphans.State{}
			trees := []orphans.Tree{container, pastaTree}
			measure := orphanMeasurements(trees[:1], snap, procRoot, cgroupRoot, now, nil, nil)
			applyOrphansProgress(trees[:1], measure, st, now, time.Hour, time.Hour)
			writeFakeProcFile(t, filepath.Join(path, "cpu.stat"), fmt.Sprintf("usage_usec %d\n", tc.last))
			measure = orphanMeasurements(trees[:1], snap, procRoot, cgroupRoot, now.Add(time.Hour), nil, nil)
			trees[0].Verdict = orphans.Reap
			applyOrphansProgress(trees, measure, st, now.Add(time.Hour), 2*time.Hour, time.Hour)
			if trees[0].Verdict != tc.want {
				t.Fatalf("контейнер: %v (%s), ожидался %v", trees[0].Verdict, trees[0].Reason, tc.want)
			}
			if tc.want == orphans.Busy && (trees[1].Verdict != orphans.Skip || !strings.Contains(trees[1].Reason, "контейнер работает")) {
				t.Fatalf("pasta при работающем контейнере: %v (%s)", trees[1].Verdict, trees[1].Reason)
			}
		})
	}
}
