package cpuwatch

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/akit/v2/pressure"
)

const userSlice = "/user.slice/user-1000.slice/user@1000.service"

func TestWorkerScopeJobIDsDoesNotTreatScopeAsJob(t *testing.T) {
	if got := JobIDs("worker-io-2230260.scope"); got != nil {
		t.Fatalf("worker io scope became job id: %v", got)
	}
}

func TestWorkerScopeReadsOnlyDateWindowCandidates(t *testing.T) {
	oldLocal := time.Local
	time.Local = time.UTC
	t.Cleanup(func() { time.Local = oldLocal })
	root := t.TempDir()
	for _, dir := range []string{"1120-1200-old", "1126-1200-in-window", "1127-1200-future"} {
		write(t, filepath.Join(root, dir, "job.json"), `{"pid":8}`)
	}
	jobs := &Jobs{Dir: root}
	born := time.Date(2026, 11, 27, 11, 0, 0, 0, time.UTC)
	if _, err := jobs.ByPidBorn(7, born); err != nil {
		t.Fatal(err)
	}
	if jobs.JobJSONReads != 2 {
		t.Fatalf("прочитано job.json вне окна или пропущен кандидат: %d", jobs.JobJSONReads)
	}
}

func write(t *testing.T, path, s string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(s), 0o600); err != nil {
		t.Fatal(err)
	}
}

// fakeProc — /proc с процессами: pid → состояния потоков, comm, cgroup, окружение.
type fakeProc struct {
	states string
	comm   string
	cgroup string
	env    string
}

func makeProc(t *testing.T, procs map[string]fakeProc) string {
	root := t.TempDir()
	write(t, filepath.Join(root, "stat"), "cpu  1 2 3\ncpu0 1 2 3\ncpu1 1 2 3\nprocs_running 5\n")
	for pid, p := range procs {
		for i, st := range p.states {
			tid := pid + "0" + string(rune('0'+i))
			write(t, filepath.Join(root, pid, "task", tid, "stat"), tid+" ("+p.comm+") "+string(st)+" 1 2 3")
		}
		write(t, filepath.Join(root, pid, "comm"), p.comm+"\n")
		write(t, filepath.Join(root, pid, "cgroup"), "0::"+p.cgroup+"\n")
		write(t, filepath.Join(root, pid, "environ"), p.env)
	}
	return root
}

func TestReadTasks(t *testing.T) {
	root := makeProc(t, map[string]fakeProc{
		"10": {states: "RRS", comm: "go) R x", cgroup: userSlice + "/app.slice/worker-a.service", env: "A=1\x00CLAUDE_PID=77\x00"},
		"11": {states: "SS", comm: "idle", cgroup: "/system.slice/x.service"},
		"12": {states: "R", comm: "ssh-run", cgroup: "/user.slice/user-1000.slice/session-3.scope", env: "SSH_CONNECTION=1.2.3.4 50123 5.6.7.8 22\x00"},
		"13": {states: "R", comm: "odd", cgroup: "/x", env: "CLAUDE_PID=abc\x00"},
	})
	got, err := ReadTasks(root)
	if err == nil || !strings.Contains(err.Error(), `CLAUDE_PID "abc"`) {
		t.Errorf("кривой CLAUDE_PID не замечен: %v", err)
	}
	if len(got) != 3 || got[2].Pid != 13 || got[2].Cgroup != "/x" {
		t.Fatalf("процесс с кривым окружением выпал из замера: %+v", got)
	}
	got = got[:2]
	slices.SortFunc(got, func(a, b Task) int { return a.Pid - b.Pid })
	want := []Task{
		{Pid: 10, N: 2, Comm: "go) R x", Cgroup: userSlice + "/app.slice/worker-a.service", Claude: 77},
		{Pid: 12, N: 1, Comm: "ssh-run", Cgroup: "/user.slice/user-1000.slice/session-3.scope", SSH: "1.2.3.4 50123 5.6.7.8 22"},
	}
	if !slices.Equal(got, want) {
		t.Errorf("ReadTasks:\n got %+v\nwant %+v", got, want)
	}
}

func TestParseRemote(t *testing.T) {
	raw := "##stat\ncpu  1\ncpu0 1\ncpu1 1\nprocs_running 9\n##loadavg\n3.10 2.25 0.75 9/700 4242\n##tasks\n" +
		"4\t200\tcompile\t" + userSlice + "/app.slice/farm-x.0123456789abcdef.scope\t\t\t2000\t3\t600\t10\t20\tcompile -j\t\t\t\t\n" +
		"1\t100\tsh\t/user.slice/user-1000.slice/session-9.scope\t\t10.0.0.1 40000 10.0.0.2 22\t1000\t2\t120\t\t\t\t\t\t\t\n##end\n"
	s, err := ParseRemote([]byte(raw), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	s.OverloadRatio = DefaultOverloadRatio
	tasks := s.Tasks
	if len(tasks) != 2 || tasks[0].Pid != 100 || tasks[0].SSH != "10.0.0.1 40000 10.0.0.2 22" || tasks[1].N != 4 || tasks[1].Comm != "compile" || tasks[1].Remote.Age != 10*time.Minute || !tasks[1].Remote.IOKnown {
		t.Errorf("задачи: %+v", tasks)
	}
	if s.Load.Avg1 != 3.1 || s.Load.Avg5 != 2.25 || s.Runnable != 8 || s.Threads != 2 || !s.Over() {
		t.Errorf("3.1 за минуту и 8 готовых при 2 потоках — перегрузка: %+v", s)
	}
	// без аргумента tasks раздел пуст
	if empty, err := ParseRemote([]byte(strings.SplitAfter(raw, "##tasks\n")[0]+"##end\n"), time.Now()); err != nil || empty.Tasks != nil {
		t.Errorf("пустой раздел задач: %+v, %v", empty, err)
	}
	for _, bad := range []string{
		strings.Replace(raw, "##end\n", "", 1),
		strings.Replace(raw, "##loadavg\n", "", 1),
		strings.Replace(raw, "1000\t2\t120\t\t\t", "1000\t2\t120", 1),
	} {
		if _, err := ParseRemote([]byte(bad), time.Now()); err == nil {
			t.Errorf("оборванный вывод принят: %q", bad)
		}
	}
}

func testJobs(t *testing.T) *Jobs {
	dir, units := t.TempDir(), t.TempDir()
	// живой unit — папка cgroup <unit>.service, повтор — <unit>-<n>.service
	for _, u := range []string{"worker-1027-2233-r-t04-1", "worker-1027-2330-tk-triage", "worker-1027-2338-tk-triage", "worker-1027-2207-r-t07-1"} {
		if err := os.MkdirAll(filepath.Join(units, u+".service"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	write(t, filepath.Join(dir, "1027-2233-r-t04", "job.json"),
		`{"id":"1027-2233-r-t04","dir":"/w/glint/r-t04","task":"r-t04","master":"glint-master","unit":"worker-1027-2233-r-t04"}`)
	// то же дерево у другого мастера, unit не работает — на PC работает не он (в status.json фаза без конца — не довод)
	write(t, filepath.Join(dir, "1027-2300-r-t04", "job.json"),
		`{"id":"1027-2300-r-t04","dir":"/w/other/r-t04","task":"r-t04","master":"old-master","unit":"worker-1027-2300-r-t04"}`)
	write(t, filepath.Join(dir, "1027-2300-r-t04", "status.json"), `{"phase":"запуск"}`)
	// одно дерево у двух мастеров, оба живы — чей поток, не узнать
	write(t, filepath.Join(dir, "1027-2330-tk-triage", "job.json"),
		`{"id":"1027-2330-tk-triage","dir":"/w/sc2go/tk-triage","task":"tk-triage","master":"sc2go-master","unit":"worker-1027-2330-tk-triage"}`)
	write(t, filepath.Join(dir, "1027-2338-tk-triage", "job.json"),
		`{"id":"1027-2338-tk-triage","dir":"/w/sc2demu/tk-triage","task":"tk-triage","master":"sc2demu-master","unit":"worker-1027-2338-tk-triage"}`)
	write(t, filepath.Join(dir, "1027-2207-r-t07-1", "job.json"),
		`{"id":"1027-2207-r-t07-1","dir":"/w/glint/r-t07","task":"r-t07-1","master":"glint-master","unit":"worker-1027-2207-r-t07-1"}`)
	return &Jobs{Dir: dir, Units: []string{units}}
}

func TestOwner(t *testing.T) {
	r := &Resolver{Jobs: testJobs(t), Sessions: func(pid int) (string, error) {
		switch pid {
		case 77:
			return "graft-master", nil
		case 79:
			return "", errors.New("реестр не читается")
		}
		return "", nil
	}}
	write(t, filepath.Join(r.Jobs.Dir, "1027-0000-broken", "job.json"), "{")
	for _, c := range []struct {
		t    Task
		want Owner
	}{
		{Task{Cgroup: userSlice + "/agents.slice/agent-lead-666971.scope"}, Owner{Master: "lead", Kind: KindSession}},
		{Task{Cgroup: userSlice + "/agents.slice/agent-lead-666971-r1.scope"}, Owner{Master: "lead", Kind: KindSession}},
		{Task{Cgroup: userSlice + "/app.slice/worker-1027-2233-r-t04.service"}, Owner{Master: "glint-master", Kind: KindWorker, Label: "r-t04"}},
		{Task{Cgroup: userSlice + "/app.slice/worker-1027-2233-r-t04-2.service"}, Owner{Master: "glint-master", Kind: KindWorker, Label: "r-t04"}},
		{Task{Cgroup: userSlice + "/app.slice/worker-1027-2207-r-t07-1.service"}, Owner{Master: "glint-master", Kind: KindWorker, Label: "r-t07-1"}},
		{Task{Cgroup: userSlice + "/app.slice/worker-gone.service"}, Owner{Kind: KindWorker, Label: "worker-gone"}},
		{Task{Cgroup: userSlice + "/app.slice/farm-w-chain-attempt-1.c38ddf753936.scope"}, Owner{Master: farmMaster, Kind: KindFarm}},
		{Task{Cgroup: userSlice + "/app.slice/app-konsole.scope", Claude: 77}, Owner{Master: "graft-master", Kind: KindSession}},
		{Task{Cgroup: userSlice + "/app.slice/app-konsole.scope", Claude: 78}, Owner{Kind: KindOther, Label: "app-konsole.scope"}},
		{Task{Cgroup: "/system.slice/tmpguard-track.service"}, Owner{Kind: KindSystem}},
		{Task{Cgroup: "/"}, Owner{Kind: KindSystem}},
	} {
		if got := r.Owner(&c.t); got != c.want {
			t.Errorf("Owner(%s, CLAUDE_PID=%d) = %+v, хотим %+v", c.t.Cgroup, c.t.Claude, got, c.want)
		}
	}
	if err := r.Err(); err != nil {
		t.Fatalf("сбоев не было: %v", err)
	}
	// сбой поиска: поток без мастера, сбой — в Err
	for _, c := range []Task{
		{Cgroup: userSlice + "/app.slice/app-konsole.scope", Claude: 79},
		{Cgroup: userSlice + "/app.slice/worker-1027-0000-broken.service"},
	} {
		if got := r.Owner(&c); got.Master != "" {
			t.Errorf("при сбое поиска мастер %+v", got)
		}
	}
	if err := r.Err(); err == nil || !strings.Contains(err.Error(), "реестр не читается") || !strings.Contains(err.Error(), "job.json") {
		t.Errorf("Err: %v", err)
	}
}

func TestOwnerGraftHeavyTaskLabel(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "git", "shop"), 0o700); err != nil {
		t.Fatal(err)
	}
	heavy := t.TempDir()
	if err := os.WriteFile(filepath.Join(heavy, "graft-heavy-123.scope"), []byte("shop:e2e-admin\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	r := &Resolver{Home: dir, GraftHeavyDir: heavy, MasterForRepo: func(string) (string, error) { return "shop-master", nil }}
	cgroup := userSlice + "/agents.slice/agents-graft.slice/graft-heavy-123.scope"
	got := r.Owner(&Task{Cgroup: cgroup})
	if got.Master != "shop-master" || got.Label != "shop:e2e-admin" {
		t.Fatalf("known graft owner = %+v", got)
	}
	if err := os.WriteFile(filepath.Join(heavy, "graft-heavy-124.scope"), []byte("shop:\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got = r.Owner(&Task{Cgroup: userSlice + "/agents.slice/agents-graft.slice/graft-heavy-124.scope"})
	if got.Master != "shop-master" {
		t.Fatalf("empty task repo owner = %+v", got)
	}
}

func TestOwnerGraftHeavyFallsBackToLaunchingSession(t *testing.T) {
	procRoot := t.TempDir()
	heavy := t.TempDir()
	const pid = 2532477
	scope := userSlice + "/agents.slice/agents-graft.slice/graft-heavy-2532477.scope"
	write(t, filepath.Join(heavy, "graft-heavy-2532477.scope"), "tree:exec:go\n")
	write(t, filepath.Join(procRoot, "2532477", "stat"), "2532477 (graft) S 120 1 1 1 0 0 0 0 0 0 0 0 0 0 0 0 0 0 1\n")
	write(t, filepath.Join(procRoot, "2532477", "cgroup"), "0::"+scope+"\n")
	write(t, filepath.Join(procRoot, "120", "stat"), "120 (session) S 1 1 1 1 0 0 0 0 0 0 0 0 0 0 0 0 0 0 1\n")
	write(t, filepath.Join(procRoot, "120", "cgroup"), "0::"+userSlice+"/agents.slice/agent-glint-master-99.scope\n")
	r := &Resolver{Home: t.TempDir(), GraftHeavyDir: heavy, ProcRoot: procRoot,
		MasterForRepo: func(string) (string, error) { return "", nil }}
	got := r.Owner(&Task{Pid: pid, Cgroup: scope})
	if got.Master != "glint-master" || got.Label != "tree:exec:go" {
		t.Fatalf("graft owner with unknown repo mapping = %+v", got)
	}
}

func TestOwnerGraftHeavyFindsWorkerJobParent(t *testing.T) {
	procRoot := t.TempDir()
	heavy := t.TempDir()
	jobsDir := t.TempDir()
	const pid = 2532477
	scope := userSlice + "/agents.slice/agents-graft.slice/graft-heavy-2532477.scope"
	worker := userSlice + "/app.slice/worker-job-2026-1205-cpu-owner.service"
	write(t, filepath.Join(heavy, "graft-heavy-2532477.scope"), "tree:exec:go\n")
	write(t, filepath.Join(procRoot, "2532477", "stat"), "2532477 (graft) S 120 1 1 1 0 0 0 0 0 0 0 0 0 0 0 0 0 0 1\n")
	write(t, filepath.Join(procRoot, "2532477", "cgroup"), "0::"+scope+"\n")
	write(t, filepath.Join(procRoot, "120", "stat"), "120 (worker) S 1 1 1 1 0 0 0 0 0 0 0 0 0 0 0 0 0 0 1\n")
	write(t, filepath.Join(procRoot, "120", "cgroup"), "0::"+worker+"\n")
	write(t, filepath.Join(jobsDir, "2026-1205-cpu-owner", "job.json"), `{"id":"2026-1205-cpu-owner","task":"разбор CPU","master":"cpu-master","unit":"worker-job-2026-1205-cpu-owner"}`)
	r := &Resolver{Home: t.TempDir(), GraftHeavyDir: heavy, ProcRoot: procRoot,
		Jobs: &Jobs{Dir: jobsDir}, MasterForRepo: func(string) (string, error) { return "", nil }}
	got := r.Owner(&Task{Pid: pid, Cgroup: scope})
	if got.Master != "cpu-master" || got.Kind != KindWorker || got.Label != "разбор CPU" {
		t.Fatalf("graft owner through worker job = %+v", got)
	}
}

func TestOwnerGraftHeavyWithoutLiveOwnerHasDistinctLabel(t *testing.T) {
	procRoot := t.TempDir()
	heavy := t.TempDir()
	const pid = 2532477
	scope := userSlice + "/agents.slice/agents-graft.slice/graft-heavy-2532477.scope"
	write(t, filepath.Join(heavy, "graft-heavy-2532477.scope"), "tree:exec:go\n")
	r := &Resolver{Home: t.TempDir(), GraftHeavyDir: heavy, ProcRoot: procRoot,
		MasterForRepo: func(string) (string, error) { return "", nil }}
	got := r.Owner(&Task{Pid: pid, Cgroup: scope})
	if got.Master != "" || got.Label != "graft-heavy без хозяина" {
		t.Fatalf("owner for an exited graft scope = %+v", got)
	}
}

func TestRemoteOwner(t *testing.T) {
	// ноут: ssh pid 500 держит сокет с локальным портом 40000 (0x9C40), его scope — сессия shop-master
	laptop := t.TempDir()
	write(t, filepath.Join(laptop, "net", "tcp"), "  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode\n"+
		"   0: 0100000A:9C40 0200000A:0016 01 00000000:00000000 00:00000000 00000000  1000        0 4242 1 0000000000000000 20 4 30 10 -1\n")
	write(t, filepath.Join(laptop, "500", "comm"), "ssh\n")
	write(t, filepath.Join(laptop, "500", "cgroup"), "0::"+userSlice+"/agents.slice/agent-shop-master-123.scope\n")
	write(t, filepath.Join(laptop, "500", "environ"), "")
	if err := os.MkdirAll(filepath.Join(laptop, "500", "fd"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("socket:[4242]", filepath.Join(laptop, "500", "fd", "3")); err != nil {
		t.Fatal(err)
	}
	r := &Resolver{Jobs: testJobs(t), ProcRoot: laptop}
	// битое задание не лишает владельцев остальных: они в ответе, сбой — в Err; файлы worker в папке заданий
	// (.prune.stamp) — не задания и не сбой
	write(t, filepath.Join(r.Jobs.Dir, "1027-0000-broken", "job.json"), "{")
	write(t, filepath.Join(r.Jobs.Dir, ".prune.stamp"), "")
	for _, c := range []struct {
		t    Task
		want Owner
	}{
		{Task{Cgroup: userSlice + "/app.slice/worker-r-t04.0123456789abcdef.scope"}, Owner{Master: "glint-master", Kind: KindWorker, Label: "r-t04"}},
		{Task{Cgroup: userSlice + "/app.slice/worker-nojob.0123456789abcdef.scope"}, Owner{Kind: KindWorker, Label: "worker-nojob.0123456789abcdef.scope"}},
		{Task{Cgroup: userSlice + "/app.slice/worker-tk-triage.0123456789abcdef.scope"},
			Owner{Kind: KindWorker, Label: "worker-tk-triage.0123456789abcdef.scope (sc2demu-master или sc2go-master)"}},
		{Task{Cgroup: userSlice + "/app.slice/farm-w-chain.0123456789abcdef.scope"}, Owner{Master: farmMaster, Kind: KindFarm}},
		{Task{Cgroup: "/user.slice/user-1000.slice/session-9.scope", SSH: "10.0.0.1 40000 10.0.0.2 22"}, Owner{Master: "shop-master", Kind: KindSession}},
		{Task{Cgroup: "/user.slice/user-1000.slice/session-9.scope", SSH: "10.0.0.1 40001 10.0.0.2 22"}, Owner{Kind: KindOther, Label: "session-9.scope"}},
		{Task{Cgroup: "/user.slice/user-1000.slice/app-graft.slice/graft-heavy-42.scope/child", SSH: "10.0.0.1 40000 10.0.0.2 22"}, Owner{Master: "shop-master", Kind: KindSession}},
		{Task{Cgroup: "/system.slice/ollama.service"}, Owner{Kind: KindSystem}},
	} {
		if got := r.RemoteOwner(&c.t); got != c.want {
			t.Errorf("RemoteOwner(%s, %q) = %+v, хотим %+v", c.t.Cgroup, c.t.SSH, got, c.want)
		}
	}
	if err := r.Err(); err == nil || !strings.Contains(err.Error(), "job.json") || strings.Contains(err.Error(), "stamp") {
		t.Errorf("в Err — только сбой битого задания: %v", err)
	}
}

var (
	glintWorker = Owner{Master: "glint-master", Kind: KindWorker, Label: "r-t04"}
	glintSess   = Owner{Master: "glint-master", Kind: KindSession}
	leadSess    = Owner{Master: "lead", Kind: KindSession}
	desktop     = Owner{Kind: KindOther, Label: "app-konsole.scope"}
)

// sample — замер: load average за минуту и готовые к работе задачи в момент снимка при 22 потоках, потоки по
// владельцам (владелец закодирован в cgroup).
func sample(at time.Time, avg1 float64, runnable int, by map[Owner]int) *Sample {
	s := &Sample{At: at, Load: pressure.LoadAvg{Avg1: avg1}, Runnable: runnable, Threads: 22, OverloadRatio: 1}
	for o, n := range by {
		s.Tasks = append(s.Tasks, Task{N: n, Comm: "go", Cgroup: o.Master + "|" + o.Kind + "|" + o.Label})
	}
	return s
}

func TestOverloadRatioBoundary(t *testing.T) {
	for _, tc := range []struct {
		name    string
		threads int
		avg1    float64
		want    bool
	}{
		{"laptop below", 22, 22.97, false},
		{"laptop equal", 22, 33, false},
		{"laptop above", 22, 33.1, true},
		{"pc equal", 32, 48, false},
		{"pc above", 32, 48.1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &Sample{Threads: tc.threads, Load: pressure.LoadAvg{Avg1: tc.avg1}, OverloadRatio: DefaultOverloadRatio}
			if got := s.Over(); got != tc.want {
				t.Errorf("Over() at LA1 %.2f with %d threads = %v, want %v", tc.avg1, tc.threads, got, tc.want)
			}
		})
	}
	s := &Sample{Threads: 22, Load: pressure.LoadAvg{Avg1: 22.1}, OverloadRatio: 1}
	if !s.Over() || s.OverloadThreshold() != 22 {
		t.Errorf("custom ratio was ignored: threshold=%v over=%v", s.OverloadThreshold(), s.Over())
	}
}

func byCgroup(t *Task) Owner {
	f := strings.Split(t.Cgroup, "|")
	return Owner{Master: f[0], Kind: f[1], Label: f[2]}
}

func TestJudge(t *testing.T) {
	start := time.Date(2026, 10, 27, 22, 0, 0, 0, time.UTC)
	var h Host
	heavy := map[Owner]int{glintWorker: 24, glintSess: 4, leadSess: 2, desktop: 2}
	if v := h.Judge(sample(start.Add(-2*time.Minute), 21.9, 30, heavy), byCgroup); v.Over || v.Loads != nil {
		t.Fatalf("load average за минуту ниже потоков — не перегрузка и владельцы не разбираются: %+v", v)
	}
	// Мгновенные готовые задачи сами не начинают серию при низком LA.
	if v := h.Judge(sample(start.Add(-time.Minute), 21, 30, map[Owner]int{glintSess: 1, desktop: 2}), byCgroup); v.Over {
		t.Fatalf("низкий load average — не перегрузка: %+v", v)
	}
	if v := h.Judge(sample(start, 22, 30, heavy), byCgroup); v.Over {
		t.Fatalf("load average равный числу потоков не перегрузка: %+v", v)
	}
	v := h.Judge(sample(start.Add(time.Minute), 22.01, 30, heavy), byCgroup)
	if !v.Over || !v.Started || !v.Since.Equal(start.Add(time.Minute)) || v.Avg1 != 22.01 || v.Runnable != 30 || v.Threads != 22 {
		t.Fatalf("load average за минуту дошёл до потоков — начало перегрузки: %+v", v)
	}
	if v.Long(start.Add(9*time.Minute), 10*time.Minute) || !v.Long(v.Since, 0) {
		t.Error("письма — когда перегрузка держится подряд не меньше after")
	}
	at := start.Add(11 * time.Minute)
	v = h.Judge(sample(at, 30, 36, map[Owner]int{glintWorker: 32, glintSess: 4}), byCgroup)
	if !v.Over || v.Started || !v.Since.Equal(start.Add(time.Minute)) || !v.Long(at, 10*time.Minute) {
		t.Fatalf("перегрузка держится 10 минут подряд: %+v", v)
	}
	rc := v.Recipients(0.25)
	if len(rc) != 1 || rc[0].Name != "glint-master" || rc[0].N != 36 {
		t.Fatalf("адресаты — по снимку: %+v", rc)
	}
	if !h.Due("glint-master", at, 30*time.Minute) || !h.First("glint-master") {
		t.Fatal("первое письмо мастеру в перегрузку")
	}
	h.Sent("glint-master", at)
	h.Sent("сводка:lead", at)
	if h.Due("glint-master", at.Add(29*time.Minute), 10*time.Minute) || h.Due("glint-master", at.Add(30*time.Minute), 10*time.Minute) ||
		h.First("glint-master") || !h.Due("lead", at, 30*time.Minute) {
		t.Error("повтор внутри эпизода запрещён, сводка лиду и письмо ему как мастеру — порознь")
	}
	if told := h.Told(); !slices.Equal(told, []string{"glint-master"}) {
		t.Errorf("написал за перегрузку — без служебных ключей: %v", told)
	}
	msg := MasterMessage(HostLocal, &v, &rc[0], at, true)
	for _, part := range []string{"ноут перегружен 10 мин подряд", "load average за минуту 30.00 при пороге 22.00, сейчас готовых к работе задач 36 при 22 потоках",
		"Твоих сейчас 36: боец r-t04 — 32 (go 32); сессия — 4 (go 4)", "worker run --pc"} {
		if !strings.Contains(msg, part) {
			t.Errorf("письмо мастеру без %q: %s", part, msg)
		}
	}
	if msg := MasterMessage("pc", &v, &rc[0], at, false); !strings.Contains(msg, "pc всё ещё перегружен") || strings.Contains(msg, "worker run --pc") {
		t.Errorf("повторное письмо о PC: %s", msg)
	}
	lead := LeadMessage("pc", &v, h.Told(), at)
	for _, part := range []string{"pc перегружен 10 мин подряд", "load average за минуту 30.00 при пороге 22.00", "сейчас готовых к работе задач 36 при 22 потоках (по процессам 36)",
		"Чьи: glint-master 36.", "Написал за перегрузку: glint-master."} {
		if !strings.Contains(lead, part) {
			t.Errorf("сводка лиду без %q: %s", part, lead)
		}
	}
	// Высокий LA продолжает серию при низком runnable; низкий LA завершает её при высоком runnable.
	at = at.Add(time.Minute)
	if v = h.Judge(sample(at, 30, 3, heavy), byCgroup); !v.Over || !v.Since.Equal(start.Add(time.Minute)) {
		t.Errorf("низкий runnable не рвёт серию: %+v", v)
	}
	at = at.Add(time.Minute)
	if v = h.Judge(sample(at, 21, 30, heavy), byCgroup); v.Over || !v.Ended.Equal(start.Add(time.Minute)) || v.Lasted != 12*time.Minute || v.Loads != nil {
		t.Errorf("низкий LA завершает серию, даже если runnable высок: %+v", v)
	}
	if h.Due("glint-master", at, time.Minute) {
		t.Error("вне перегрузки писем нет")
	}
	// новая перегрузка сразу после конца: длительность с нуля, repeat — от прошлого письма
	at = at.Add(time.Minute)
	if v = h.Judge(sample(at, 25, 30, heavy), byCgroup); !v.Started || !v.Since.Equal(at) || v.Long(at, 10*time.Minute) {
		t.Fatalf("новая перегрузка — с этого замера: %+v", v)
	}
	if !h.First("glint-master") || len(h.Told()) != 0 || h.Due("glint-master", at, 10*time.Minute) {
		t.Error("письмо 2 минуты назад в прошлую перегрузку: в этой ещё не писали, но повтор раньше repeat")
	}
}

func TestJudgeLAOverloadStreakWithRunnableFluctuations(t *testing.T) {
	start := time.Date(2026, 10, 31, 10, 0, 0, 0, time.UTC)
	var h Host
	var firstLong time.Time
	for i := range 60 {
		runnable := 30
		if i%10 < 7 {
			runnable = 40
		}
		at := start.Add(time.Duration(i) * time.Minute)
		s := sample(at, 40, runnable, nil)
		s.Threads = 32
		v := h.Judge(s, byCgroup)
		if v.Long(at, 10*time.Minute) && firstLong.IsZero() {
			firstLong = at
		}
	}
	if firstLong.IsZero() || firstLong.After(start.Add(15*time.Minute)) {
		t.Fatalf("60 минут высокого LA с меняющимся runnable должны достичь порога к 15-й минуте, получили %v", firstLong)
	}
}

func TestDefaultOverloadAlertTiming(t *testing.T) {
	c := Default("/home/test")
	if c.After.D() != 0 || c.Repeat.D() != 10*time.Minute || c.UnderloadAfter.D() != 10*time.Minute || c.UnderloadRepeat.D() != 30*time.Minute {
		t.Fatalf("cpu default overload=%v/%v, underload=%v/%v; want 0/10m and 10m/30m", c.After.D(), c.Repeat.D(), c.UnderloadAfter.D(), c.UnderloadRepeat.D())
	}
}

// Подряд — это без пропусков: сбой замера или пауза демона (сон машины) обрывают серию.
func TestJudgeGap(t *testing.T) {
	start := time.Date(2026, 10, 28, 10, 0, 0, 0, time.UTC)
	h := Host{Every: time.Minute}
	h.Judge(sample(start, 30, 30, nil), byCgroup)
	h.Judge(sample(start.Add(time.Minute), 30, 30, nil), byCgroup)
	h.Break() // ssh упал
	at := start.Add(2 * time.Minute)
	if v := h.Judge(sample(at, 30, 30, nil), byCgroup); !v.Ended.Equal(start) || v.Lasted != time.Minute || !v.Started || !v.Since.Equal(at) {
		t.Errorf("сбой замера — новая серия с этого замера, прошлая длилась до последнего замера: %+v", v)
	}
	at = at.Add(30 * time.Minute) // демон не замерял полчаса
	if v := h.Judge(sample(at, 30, 30, nil), byCgroup); !v.Started || !v.Since.Equal(at) || v.Long(at, 10*time.Minute) || v.Lasted != 0 {
		t.Errorf("пропуск дольше двух интервалов — новая серия, длительность прошлой без пропуска: %+v", v)
	}
	at = at.Add(2 * time.Minute) // замер запоздал, но не дольше двух интервалов
	if v := h.Judge(sample(at, 30, 30, nil), byCgroup); v.Started || !v.Since.Equal(at.Add(-2*time.Minute)) {
		t.Errorf("запоздавший замер серию не рвёт: %+v", v)
	}
}

// Мастеру пишется по числу его готовых задач в снимке против потоков машины, а не по доле от всех готовых.
func TestRecipientsShare(t *testing.T) {
	for _, c := range []struct {
		by   map[Owner]int
		want int
	}{
		{map[Owner]int{glintSess: 1, desktop: 2}, 0},  // треть готовых, но одна задача
		{map[Owner]int{glintSess: 1, desktop: 20}, 0}, // перегрузку дают не мастера
		{map[Owner]int{glintSess: 5, desktop: 20}, 0}, // 5 < 0.25 × 22
		{map[Owner]int{glintSess: 6, desktop: 20}, 1},
	} {
		var h Host
		v := h.Judge(sample(time.Now(), 30, 30, c.by), byCgroup)
		if rc := v.Recipients(0.25); len(rc) != c.want {
			t.Errorf("%v: адресаты %+v, хотим %d", c.by, rc, c.want)
		}
	}
}

func TestConfig(t *testing.T) {
	c := Default("/home/u")
	if err := c.Validate("/home/u"); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []func(*Config){
		func(c *Config) { c.Mode = "act" },
		func(c *Config) { c.Interval = 0 },
		func(c *Config) { c.Repeat = 0 },
		func(c *Config) { c.UnderloadRepeat = 0 },
		func(c *Config) { c.Notify = 0 },
		func(c *Config) { c.After = -1 },
		func(c *Config) { c.Notify = 2 },
		func(c *Config) { c.SpinnerAfter = 0 },
		func(c *Config) { c.SpinnerCPU = 0 },
		func(c *Config) { c.SpinnerCPU = 1.1 },
		func(c *Config) { c.SpinnerIO = 0 },
	} {
		c := Default("/home/u")
		bad(&c)
		if c.Validate("/home/u") == nil {
			t.Errorf("принят неверный раздел %+v", c)
		}
	}
}

// Готовые кончились между чтением числа и обходом потоков: сводка говорит об этом, а не «Чьи: .».
func TestLeadMessageEmpty(t *testing.T) {
	var h Host
	at := time.Date(2026, 10, 28, 10, 0, 0, 0, time.UTC)
	v := h.Judge(sample(at, 30, 30, nil), byCgroup)
	if msg := LeadMessage(HostLocal, &v, nil, at); !strings.Contains(msg, "Чьи: в снимке готовых потоков нет.") {
		t.Errorf("сводка при пустом снимке: %s", msg)
	}
}

func TestFirstOverloadMessageOmitsZeroDuration(t *testing.T) {
	at := time.Now()
	h := Host{Name: HostLocal}
	s := &Sample{At: at, Threads: 22, Load: pressure.LoadAvg{Avg1: 33.1}, OverloadRatio: DefaultOverloadRatio}
	v := h.Judge(s, byCgroup)
	master := MasterMessage(HostLocal, &v, &Master{Name: "master"}, at, true)
	lead := LeadMessage(HostLocal, &v, nil, at)
	for name, message := range map[string]string{"master": master, "lead": lead} {
		if strings.Contains(message, "0 мин подряд") || !strings.Contains(message, "пороге 33.00") {
			t.Errorf("first %s message should omit zero duration and name threshold: %s", name, message)
		}
	}
}

func TestLeadMessageUsesTopEightCPUOwnersAndRemainder(t *testing.T) {
	loads := []Load{
		{Owner: Owner{Master: "alpha", Kind: KindSession, Label: "session"}, CPU: .58},
		{Owner: Owner{Master: "alpha", Kind: KindWorker, Label: "worker"}, CPU: .45},
		{Owner: Owner{Master: "beta", Kind: KindWorker, Label: "job"}, CPU: .9},
		{Owner: Owner{Kind: KindOther, Label: "review.scope"}, CPU: .8},
		{Owner: Owner{Kind: KindSystem}, CPU: .7},
		{Owner: Owner{Kind: KindOther, Label: "graft-heavy.scope"}, CPU: .6},
		{Owner: Owner{Kind: KindOther, Label: "lex.scope"}, CPU: .5},
		{Owner: Owner{Kind: KindOther, Label: "build.scope"}, CPU: .4},
		{Owner: Owner{Kind: KindOther, Label: "tail.scope"}, CPU: .3},
		{Owner: Owner{Kind: KindOther, Label: "omitted.scope"}, CPU: .2},
	}
	v := Verdict{UseCPU: true, Loads: loads}
	msg := LeadMessage("host", &v, nil, time.Now())
	want := "Чьи: alpha 1.03 ядра, beta 0.90 ядра, прочее review.scope 0.80 ядра, система 0.70 ядра, прочее graft-heavy.scope 0.60 ядра, прочее lex.scope 0.50 ядра, прочее build.scope 0.40 ядра, прочее tail.scope 0.30 ядра, остальные 0.20 ядра."
	if !strings.Contains(msg, want) {
		t.Fatalf("сводка лиду должна объединять CPU мастера и показывать человекочитаемый топ-8 с остатком:\nwant: %s\ngot:  %s", want, msg)
	}
}

func TestGraftTaskLabelsOnlyIncludeGraftHeavyLoads(t *testing.T) {
	now := time.Now()
	loads := []Load{
		{Owner: Owner{Master: "shop-master", Kind: KindOther, Label: "dbus-:1.45-org.a11y.atspi.Registry@0.service"}},
		{Owner: Owner{Master: "shop-master", Kind: KindOther, Label: "shop:gate", GraftHeavy: true}},
		{Owner: Owner{Master: "other-master", Kind: KindOther, Label: "shop:other", GraftHeavy: true}},
	}
	v := &Verdict{Since: now.Add(-time.Minute), Loads: loads, Started: true}
	m := Master{Name: "shop-master", N: 2, Parts: loads[:2]}

	masterMessage := MasterMessage("ноут", v, &m, now, true)
	masterLabels := strings.SplitN(masterMessage, "Задачи graft: ", 2)
	if len(masterLabels) != 2 || masterLabels[1] != "shop:gate." {
		t.Errorf("письмо мастеру должно включать только graft-heavy задачи его мастера: %s", masterMessage)
	}
	leadMessage := LeadMessage("ноут", v, nil, now)
	leadLabels := strings.SplitN(leadMessage, "Задачи graft: ", 2)
	if len(leadLabels) != 2 || leadLabels[1] != "shop:gate, shop:other." {
		t.Errorf("сводка лиду должна включать только graft-heavy задачи: %s", leadMessage)
	}
}

func TestGraftTaskLabelInMasterAndLeadMessages(t *testing.T) {
	now := time.Now()
	load := Load{Owner: Owner{Master: "shop-master", Kind: KindOther, Label: "shop:e2e-admin", GraftHeavy: true}, N: 2, CPU: 1}
	v := &Verdict{Since: now.Add(-time.Minute), Loads: []Load{load}, Threads: 4, Runnable: 5, Avg1: 6, Threshold: 6, Started: true}
	m := Master{Name: "shop-master", N: 2, Parts: []Load{load}}
	for label, message := range map[string]string{
		"master": MasterMessage("ноут", v, &m, now, true),
		"lead":   LeadMessage("ноут", v, nil, now),
	} {
		if !strings.Contains(message, "shop:e2e-admin") {
			t.Errorf("%s message omitted graft task kind: %s", label, message)
		}
	}
}

func TestLeadMessageSortsMasterAndUnownedCPUTogether(t *testing.T) {
	loads := make([]Load, 0, 10)
	for i := range 9 {
		loads = append(loads, Load{Owner: Owner{Master: fmt.Sprintf("master-%02d", i), Kind: KindSession}, CPU: .05})
	}
	loads = append(loads, Load{Owner: Owner{Kind: KindOther, Label: "heavy.scope"}, CPU: 1.9})
	v := Verdict{UseCPU: true, Loads: loads}
	msg := LeadMessage("host", &v, nil, time.Now())
	want := "Чьи: прочее heavy.scope 1.90 ядра, master-00 0.05 ядра, master-01 0.05 ядра, master-02 0.05 ядра, master-03 0.05 ядра, master-04 0.05 ядра, master-05 0.05 ядра, master-06 0.05 ядра, остальные 0.10 ядра."
	if !strings.Contains(msg, want) {
		t.Fatalf("крупный неизвестный владелец должен сортироваться вместе с мастерами и попасть в топ-8:\nwant: %s\ngot:  %s", want, msg)
	}
}

// id задания по unit бойца: повтор — сначала имя целиком, потом без хвоста -<n>; хвост не число или с нуля — не
// повтор; службы worker-settle и worker-prune и не worker-* — не боец.
func TestJobIDs(t *testing.T) {
	for unit, want := range map[string][]string{
		"worker-1107-1220-dream-page-dups.service":   {"1107-1220-dream-page-dups"},
		"worker-1107-1220-dream-page-dups-1.service": {"1107-1220-dream-page-dups-1", "1107-1220-dream-page-dups"},
		"worker-1107-1220-dups-x.service":            {"1107-1220-dups-x"},
		"worker-1107-1220-dups-0.service":            {"1107-1220-dups-0"},
		"worker-12":                                  {"12"},
		"worker-settle.service":                      nil,
		"worker-prune.service":                       nil,
		// имена llmark worker с 12.11 (3ab3552): jobUnit и roundUnit
		"worker-job-1113-0946-confirm-sudo-cached.service": {"1113-0946-confirm-sudo-cached"},
		"worker-round-1111-2150-runsh-g4-7.service":        {"1111-2150-runsh-g4"},
		"worker-round-1110-1118-2026-11-10-3.service":      {"1110-1118-2026-11-10"},
		"foo.service": nil,
	} {
		if got := JobIDs(unit); !slices.Equal(got, want) {
			t.Errorf("%s: %q, ждали %q", unit, got, want)
		}
	}
}

func TestUnescapeUnit(t *testing.T) {
	for in, want := range map[string]string{
		"worker-1111-2248-symlink-guard-tails.service":                        "worker-1111-2248-symlink-guard-tails.service",
		`worker-1112-0123-\xd0\xbf\xd1\x80\xd0\xbe\xd0\xb1\xd0\xb0-x.service`: "worker-1112-0123-проба-x.service",
		`worker-1112-0123-\xd0\xbf\xd1\x80\xd1\`:                              "worker-1112-0123-пр",
		`worker-1112-0123-\xd0\xbf\xd1\x80\xd1\x`:                             "worker-1112-0123-пр",
		`worker-1112-0123-\xd0\xbf\xd1\x80\xd1\x8`:                            "worker-1112-0123-пр",
		`worker-1112-0123-\xd0\xbf\xd1`:                                       "worker-1112-0123-п",
		`worker-1112-0123-\xd0\xbf\x2`:                                        "worker-1112-0123-п",
		`worker-1112-0123-ab\`:                                                "worker-1112-0123-ab",
		`a\zz`:                                                                `a\zz`,
	} {
		if got := UnescapeUnit(in); got != want {
			t.Errorf("UnescapeUnit(%q) = %q, want %q", in, got, want)
		}
	}
	if ids := JobIDs(`worker-1112-0123-\xd0\xbf\xd1\x80\xd0\xbe\xd0\xb1\xd0\xb0-3.service`); !slices.Equal(ids, []string{"1112-0123-проба-3", "1112-0123-проба"}) {
		t.Errorf("JobIDs escaped = %q", ids)
	}
}

func TestByUnitPrefix(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	writeUnitJob(t, dir, "1112-0123-проба-kill-пустышки", now, "alpha-master")
	writeUnitJob(t, dir, "1112-0124-другое", now, "beta-master")
	ask := "1112-0123-проба-kill-пустышки-ask" // вопрос worker ask с тем же началом: без unit, не боец
	if err := os.MkdirAll(filepath.Join(dir, ask), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ask, "job.json"), []byte(`{"id":"`+ask+`","master":"gamma-master"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	jobs := &Jobs{Dir: dir}
	j, err := jobs.ByUnitPrefix(`worker-1112-0123-\xd0\xbf\xd1\x80\xd0\xbe\xd0\xb1\xd0\xb0-kill-\xd0\xbf\xd1\x83\xd1\`)
	if err != nil || j == nil || j.ID != "1112-0123-проба-kill-пустышки" {
		t.Fatalf("ByUnitPrefix = %+v, %v", j, err)
	}
	for _, unit := range []string{"worker-1112-01", "worker-1112-0125-x", "agent-1112-0123-проба", "worker-1112-0123-проба-kill-пустышки.scope"} {
		if j, err := jobs.ByUnitPrefix(unit); err != nil || j != nil {
			t.Errorf("ByUnitPrefix(%q) = %+v, %v, want nil", unit, j, err)
		}
	}
}

func TestPartsShowsProcessRemainder(t *testing.T) {
	three := Load{Owner: Owner{Kind: KindSession}, N: 3, Comms: []Comm{{Name: "rg", N: 1, Procs: 1}, {Name: "graft", N: 1, Procs: 1}, {Name: "claude", N: 1, Procs: 1}}}
	four := Load{Owner: three.Owner, N: 5, Comms: append(append([]Comm{}, three.Comms...), Comm{Name: "grep", N: 2, Procs: 2})}
	if got := parts([]Load{three}); strings.Contains(got, "ещё") {
		t.Fatalf("exactly three commands have no remainder: %q", got)
	}
	got := parts([]Load{four})
	if !strings.Contains(got, "rg 1, graft 1, claude 1, ещё 2 процесса") {
		t.Fatalf("parts = %q", got)
	}
}

func TestPartsRemainderCountsProcessesNotThreads(t *testing.T) {
	owner := func(*Task) Owner { return Owner{Master: "alpha-master", Kind: KindSession} }
	var tasks []Task
	for _, n := range []int{20, 19, 18} {
		tasks = append(tasks, Task{N: n, Comm: fmt.Sprintf("top-%d", n)})
	}
	tasks = append(tasks, Task{N: 3, Comm: "scan"}, Task{N: 3, Comm: "scan"})
	loads := Owners(tasks, owner)
	if len(loads) != 1 {
		t.Fatalf("Owners = %+v", loads)
	}
	var scan Comm
	for _, c := range loads[0].Comms {
		if c.Name == "scan" {
			scan = c
		}
	}
	if scan.Procs != 2 || scan.N != 6 {
		t.Fatalf("scan process/thread counts = %+v", scan)
	}
	got := parts(loads)
	if !strings.Contains(got, "ещё 2 процесса") || strings.Contains(got, "ещё 6") {
		t.Fatalf("parts counts threads instead of processes: %s", got)
	}
}

func TestRussianCountForms(t *testing.T) {
	for n, want := range map[int]string{1: "процесс", 2: "процесса", 4: "процесса", 5: "процессов", 11: "процессов", 21: "процесс", 22: "процесса"} {
		if got := russianCount(n, "процесс", "процесса", "процессов"); got != want {
			t.Errorf("russianCount(%d)=%q, want %q", n, got, want)
		}
	}
}

func TestSpinnerRemainderUsesRussianPlural(t *testing.T) {
	for n, want := range map[int]string{1: "ещё 1 долгий процесс", 2: "ещё 2 долгих процесса", 5: "ещё 5 долгих процессов"} {
		spinners := make([]Spinner, 5+n)
		for i := range spinners {
			spinners[i] = Spinner{Pid: i + 1, Owner: Owner{Master: "alpha-master"}}
		}
		msg := MasterMessage(HostLocal, &Verdict{Spinners: spinners}, &Master{Name: "alpha-master"}, time.Now(), true)
		if !strings.Contains(msg, want) {
			t.Errorf("remainder %d missing %q: %s", n, want, msg)
		}
	}
}

func TestHumanBytesThresholds(t *testing.T) {
	for n, want := range map[int64]string{1023: "1023 Б", 1024: "1 КБ", 1 << 20: "1.0 МБ"} {
		if got := humanBytes(n); got != want {
			t.Errorf("humanBytes(%d)=%q, want %q", n, got, want)
		}
	}
}

func TestReadProcessesUsesProcRoot(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "stat"), "btime 1000\n")
	dir := filepath.Join(root, "321")
	fields := make([]string, 20)
	for i := range fields {
		fields[i] = "0"
	}
	fields[0], fields[11], fields[12], fields[19] = "S", "10", "20", "9876"
	write(t, filepath.Join(dir, "stat"), "321 (pipe-reader) "+strings.Join(fields, " ")+"\n")
	write(t, filepath.Join(dir, "comm"), "pipe-reader\n")
	write(t, filepath.Join(dir, "cmdline"), "pipe-reader\x00--input\x00")
	write(t, filepath.Join(dir, "environ"), "CLAUDE_PID=0\x00")
	write(t, filepath.Join(dir, "io"), "rchar: 12\nwchar: 34\nread_bytes: 0\nwrite_bytes: 0\n")
	write(t, filepath.Join(dir, "cgroup"), "0::/user.slice/alpha-master\n")
	ps, err := ReadProcessStats(root, time.Unix(1200, 0))
	if err != nil || len(ps) != 1 {
		t.Fatalf("ReadProcessStats = %+v, %v", ps, err)
	}
	if ps[0].Pid != 321 || ps[0].Start != 9876 || ps[0].CPU != 0.3 || ps[0].Age < 101*time.Second || ps[0].Age > 102*time.Second {
		t.Fatalf("process = %+v", ps[0])
	}
	if err := ReadProcessIO(root, &ps[0]); err != nil {
		t.Fatal(err)
	}
	if err := ReadProcessOwner(root, &ps[0]); err != nil {
		t.Fatal(err)
	}
	if !ps[0].IOKnown || ps[0].Rchar != 12 || ps[0].Wchar != 34 || ps[0].Cmdline != "pipe-reader --input" {
		t.Fatalf("details = %+v", ps[0])
	}
}

func TestReadProcessStatsSkipsMalformedProcessAndKeepsOthers(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "stat"), "btime 1000\n")
	write(t, filepath.Join(root, "111", "stat"), "111 (broken) S 1\n")
	fields := make([]string, 20)
	for i := range fields {
		fields[i] = "0"
	}
	fields[0], fields[19] = "S", "123"
	write(t, filepath.Join(root, "222", "stat"), "222 (reader) "+strings.Join(fields, " ")+"\n")
	got, err := ReadProcessStats(root, time.Unix(1100, 0))
	if err == nil || len(got) != 1 || got[0].Pid != 222 {
		t.Fatalf("one bad proc entry stopped scan: processes=%+v err=%v", got, err)
	}
}

func TestReadProcessIOStarttimeAndCounters(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "123")
	fields := make([]string, 20)
	for i := range fields {
		fields[i] = "0"
	}
	fields[19] = "77"
	write(t, filepath.Join(dir, "stat"), "123 (reader) "+strings.Join(fields, " ")+"\n")
	write(t, filepath.Join(dir, "io"), "rchar: 15\nwchar: 0\n")
	p := Process{Task: Task{Pid: 123}, Start: 76}
	if err := ReadProcessIO(root, &p); !IsTransientProcessError(err) {
		t.Fatalf("pid reuse error=%v", err)
	}
	p.Start = 77
	if err := ReadProcessIO(root, &p); err != nil || !p.IOKnown || p.Rchar != 15 || p.Wchar != 0 {
		t.Fatalf("valid IO=%+v err=%v", p, err)
	}
	for _, io := range [][]byte{[]byte("rchar: 15\n"), []byte("wchar: 0\n")} {
		if _, _, err := parseProcIO(io); err == nil {
			t.Errorf("accepted incomplete io %q", io)
		}
	}
}

func TestProcessStatExpectedReadErrorsAreSkipped(t *testing.T) {
	now := time.Now()
	boot := now.Add(-time.Hour)
	root := t.TempDir()
	if _, ok, err := readProcessStat(filepath.Join(root, "404"), boot, now); err != nil || ok {
		t.Fatalf("gone stat: ok=%v err=%v", ok, err)
	}
	if !skipUnreadableStat(fs.ErrPermission) || !skipUnreadableStat(os.ErrNotExist) || skipUnreadableStat(errors.New("bad stat")) {
		t.Fatal("stat read error classification changed")
	}
	if !IsTransientProcessError(fs.ErrPermission) || !IsTransientProcessError(os.ErrNotExist) || IsTransientProcessError(errors.New("malformed CLAUDE_PID")) {
		t.Fatal("candidate error classification changed")
	}
}

// TestByUnitNewNames — задание по unit настоящего вида llmark worker (worker-job-<id>, worker-round-<id>-<n>), целым
// именем и обрезком agent-signal-guard.
func TestByUnitNewNames(t *testing.T) {
	dir := t.TempDir()
	write := func(id, unit, master string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Join(dir, id), 0o700); err != nil {
			t.Fatal(err)
		}
		body := `{"id":"` + id + `","master":"` + master + `","unit":"` + unit + `"}`
		if err := os.WriteFile(filepath.Join(dir, id, "job.json"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("1113-0946-confirm-sudo-cached", "worker-job-1113-0946-confirm-sudo-cached", "graft-master")
	write("1111-2150-runsh-g4", "worker-round-1111-2150-runsh-g4-7", "dream-master")
	for unit, want := range map[string]string{
		"worker-job-1113-0946-confirm-sudo-cached.service": "graft-master",
		"worker-round-1111-2150-runsh-g4-7.service":        "dream-master",
	} {
		j, err := (&Jobs{Dir: dir}).ByUnit(unit)
		if err != nil || j == nil || j.Master != want {
			t.Errorf("ByUnit(%q) = %+v, %v, ждали %s", unit, j, err, want)
		}
	}
	for unit, want := range map[string]string{
		"worker-job-1113-0946-confirm-sud":   "graft-master",
		"worker-round-1111-2150-runsh-g4-7.": "dream-master",
	} {
		j, err := (&Jobs{Dir: dir}).ByUnitPrefix(unit)
		if err != nil || j == nil || j.Master != want {
			t.Errorf("ByUnitPrefix(%q) = %+v, %v, ждали %s", unit, j, err, want)
		}
	}
}

func TestByDirLatestCleanAndMissing(t *testing.T) {
	state := t.TempDir()
	project := filepath.Join(t.TempDir(), "project")
	now := time.Now()
	writeJob := func(ago time.Duration, suffix string, created time.Time, dir string) string {
		t.Helper()
		id := now.Add(-ago).Format("0102-1504") + "-" + suffix
		body := fmt.Sprintf(`{"id":%q,"dir":%q,"master":%q,"created":%q}`, id, dir, suffix+"-master", created.Format(time.RFC3339Nano))
		write(t, filepath.Join(state, id, "job.json"), body)
		return id
	}
	writeJob(2*time.Hour, "older", now.Add(-2*time.Hour), project+string(os.PathSeparator))
	newestID := writeJob(time.Hour, "newer", now.Add(-time.Hour), project+string(os.PathSeparator))
	removedID := now.Add(-3*time.Hour).Format("0102-1504") + "-removed"
	if err := os.MkdirAll(filepath.Join(state, removedID), 0o700); err != nil {
		t.Fatal(err)
	}

	jobs := &Jobs{Dir: state}
	for _, dir := range []string{project, project + string(os.PathSeparator)} {
		got, err := jobs.ByDir(dir)
		if err != nil || got == nil || got.ID != newestID {
			t.Errorf("ByDir(%q) = %+v, %v; хотим %s", dir, got, err, newestID)
		}
	}
	if got, err := jobs.ByDir(filepath.Join(project, "absent")); err != nil || got != nil {
		t.Errorf("ByDir для отсутствующего задания = %+v, %v", got, err)
	}
}

func TestByDirReturnsReadErrorOnlyOnce(t *testing.T) {
	state := t.TempDir()
	now := time.Now()
	project := filepath.Join(t.TempDir(), "project")
	id := now.Add(-time.Hour).Format("0102-1504") + "-broken"
	write(t, filepath.Join(state, id, "job.json"), "{")
	jobs := &Jobs{Dir: state}
	if _, err := jobs.ByDir(project); err == nil {
		t.Fatal("первый поиск не вернул ошибку повреждённого job.json")
	}
	if _, err := jobs.ByDir(project); err != nil {
		t.Fatalf("повторный поиск повторил ошибку: %v", err)
	}
}

func TestByDirSkipsOldFolders(t *testing.T) {
	state := t.TempDir()
	project := filepath.Join(t.TempDir(), "project")
	id := time.Now().Add(-8*24*time.Hour).Format("0102-1504") + "-old"
	write(t, filepath.Join(state, id, "job.json"), "{")
	if got, err := (&Jobs{Dir: state}).ByDir(project); err != nil || got != nil {
		t.Fatalf("старое задание попало в поиск: %+v, %v", got, err)
	}
}

func TestRecentJobDirWindowAndYearBoundary(t *testing.T) {
	now := time.Date(2026, time.January, 2, 12, 0, 0, 0, time.Local)
	for name, want := range map[string]bool{
		time.Date(2025, time.December, 26, 13, 0, 0, 0, time.Local).Format("0102-1504") + "-inside":  true,
		time.Date(2025, time.December, 26, 11, 0, 0, 0, time.Local).Format("0102-1504") + "-outside": false,
		"1231-2300-year-boundary":                          true,
		now.Add(time.Hour).Format("0102-1504") + "-future": false,
	} {
		if got := recentJobDir(name, now); got != want {
			t.Errorf("recentJobDir(%q) = %v, хотим %v", name, got, want)
		}
	}
}

func TestWorkerScopeBrokenJobDoesNotHideMatch(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "1127-1830-broken", "job.json"), `{`)
	write(t, filepath.Join(root, "1127-1821-ask", "job.json"),
		`{"id":"1127-1821-ask","master":"ask","pid":7,"created":"2026-11-27T18:21:14+01:00"}`)
	born := time.Date(2026, 11, 27, 18, 40, 0, 0, time.FixedZone("CET", 3600))
	job, err := (&Jobs{Dir: root}).ByPidBorn(7, born)
	if job == nil || job.ID != "1127-1821-ask" {
		t.Fatalf("битое соседнее задание скрыло подходящее: job=%+v err=%v", job, err)
	}
	if err == nil {
		t.Fatal("сбой чтения битого задания потерян")
	}
}

func TestWorkerScopeSecondPidReusesReadJobs(t *testing.T) {
	root := t.TempDir()
	for _, dir := range []string{"1127-1800-a", "1127-1810-b", "1127-1820-c"} {
		write(t, filepath.Join(root, dir, "job.json"), `{"master":"m","pid":1,"created":"2026-11-27T18:00:00+01:00"}`)
	}
	jobs := &Jobs{Dir: root}
	born := time.Date(2026, 11, 27, 18, 30, 0, 0, time.FixedZone("CET", 3600))
	for _, pid := range []int{7, 8} {
		if _, err := jobs.ByPidBorn(pid, born); err != nil {
			t.Fatal(err)
		}
	}
	if jobs.JobJSONReads != 3 {
		t.Fatalf("второй pid перечитал job.json: прочитано %d, папок 3", jobs.JobJSONReads)
	}
}

func TestWorkerScopeLookupStopsAfterMatchingMinute(t *testing.T) {
	oldLocal := time.Local
	time.Local = time.FixedZone("worker-local", 3600)
	t.Cleanup(func() { time.Local = oldLocal })
	root := t.TempDir()
	local := time.FixedZone("worker-local", 3600)
	for i := range 12 {
		dir := fmt.Sprintf("1127-181%d-old-%02d", 9-i/10, i)
		write(t, filepath.Join(root, dir, "job.json"), `{"pid":8}`)
	}
	for i, created := range []string{"2026-11-27T18:21:12+01:00", "2026-11-27T18:21:48+01:00", "2026-11-27T18:21:20+01:00"} {
		dir := fmt.Sprintf("1127-1821-same-%d", i)
		pid := 8
		if i == 1 || i == 2 {
			pid = 7
		}
		write(t, filepath.Join(root, dir, "job.json"), fmt.Sprintf(`{"id":%q,"pid":%d,"master":"m","created":%q}`, dir, pid, created))
	}
	jobs := &Jobs{Dir: root}
	job, err := jobs.ByPidBorn(7, time.Date(2026, 11, 27, 18, 22, 0, 0, local))
	if err != nil {
		t.Fatal(err)
	}
	if job == nil || job.ID != "1127-1821-same-1" {
		t.Fatalf("нашлось не самое позднее подходящее задание: %+v", job)
	}
	if jobs.JobJSONReads != 3 {
		t.Fatalf("прочитано %d job.json, хотим только 3 папки той же минуты", jobs.JobJSONReads)
	}
}

func TestWorkerScopeLookupUsesLocalFolderMinute(t *testing.T) {
	oldLocal := time.Local
	time.Local = time.FixedZone("worker-local", 2*60*60)
	t.Cleanup(func() { time.Local = oldLocal })
	root := t.TempDir()
	write(t, filepath.Join(root, "1127-2021-utc-born", "job.json"),
		`{"id":"1127-2021-utc-born","pid":7,"master":"m","created":"2026-11-27T18:21:40Z"}`)
	born := time.Date(2026, 11, 27, 18, 22, 0, 0, time.UTC)
	job, err := (&Jobs{Dir: root}).ByPidBorn(7, born)
	if err != nil {
		t.Fatal(err)
	}
	if job == nil || job.ID != "1127-2021-utc-born" {
		t.Fatalf("не найдено задание с локальным именем папки: %+v", job)
	}
}

func TestWorkerScopeLookupKeepsMatchWithBrokenStatus(t *testing.T) {
	oldLocal := time.Local
	time.Local = time.FixedZone("worker-local", 3600)
	t.Cleanup(func() { time.Local = oldLocal })
	root := t.TempDir()
	dir := "1127-1821-bad-status"
	write(t, filepath.Join(root, dir, "job.json"),
		`{"id":"1127-1821-bad-status","pid":7,"master":"m","created":"2026-11-27T18:21:40+01:00"}`)
	write(t, filepath.Join(root, dir, "status.json"), `{`)
	job, err := (&Jobs{Dir: root}).ByPidBorn(7, time.Date(2026, 11, 27, 18, 22, 0, 0, time.FixedZone("CET", 3600)))
	if job == nil || job.ID != dir || !job.Ended.IsZero() {
		t.Fatalf("битый статус должен сохранить задание как незавершённое: job=%+v err=%v", job, err)
	}
	if err == nil {
		t.Fatal("ошибка чтения status.json не возвращена вызывающему")
	}
}

func TestWorkerScopeLookupRechecksPidForLaterBorn(t *testing.T) {
	oldLocal := time.Local
	time.Local = time.FixedZone("worker-local", 3600)
	t.Cleanup(func() { time.Local = oldLocal })
	root := t.TempDir()
	for dir, created := range map[string]string{
		"1127-1819-older": "2026-11-27T18:19:20+01:00",
		"1127-1821-newer": "2026-11-27T18:21:20+01:00",
	} {
		write(t, filepath.Join(root, dir, "job.json"),
			fmt.Sprintf(`{"id":%q,"pid":7,"master":"m","created":%q}`, dir, created))
	}
	jobs := &Jobs{Dir: root}
	first, err := jobs.ByPidBorn(7, time.Date(2026, 11, 27, 18, 20, 0, 0, time.Local))
	if err != nil {
		t.Fatal(err)
	}
	if first == nil || first.ID != "1127-1819-older" {
		t.Fatalf("первый born не нашёл старое задание: %+v", first)
	}
	later, err := jobs.ByPidBorn(7, time.Date(2026, 11, 27, 18, 22, 0, 0, time.Local))
	if err != nil {
		t.Fatal(err)
	}
	if later == nil || later.ID != "1127-1821-newer" {
		t.Fatalf("повторный born потерял самое позднее задание: %+v", later)
	}
}

func TestWorkerScopeLookupYearFromLocalBorn(t *testing.T) {
	oldLocal := time.Local
	time.Local = time.FixedZone("worker-local", 3600)
	t.Cleanup(func() { time.Local = oldLocal })
	root := t.TempDir()
	write(t, filepath.Join(root, "0101-0020-newyear", "job.json"),
		`{"id":"0101-0020-newyear","master":"ask","pid":7,"created":"2027-01-01T00:20:00+01:00"}`)
	write(t, filepath.Join(root, "0101-0020-newyear", "status.json"), `{"ended":"2027-01-01T01:00:00+01:00"}`)
	born := time.Date(2026, 12, 31, 23, 30, 0, 0, time.UTC) // местное 01.01.2027 00:30
	job, err := (&Jobs{Dir: root}).ByPidBorn(7, born)
	if err != nil || job == nil || job.ID != "0101-0020-newyear" {
		t.Fatalf("born в UTC накануне местного Нового года не нашёл задание: job=%+v err=%v", job, err)
	}
}

// Прежде допустимый конфиг с interval дольше умолчания repeat (10 мин) не отвергается целиком (повторная приёмка
// 1221-2231, HIGH): письмо и так одно на эпизод.
func TestValidateIntervalLongerThanRepeat(t *testing.T) {
	c := Default("/home/u")
	c.Interval = c.Repeat + c.Repeat/2 // 15 мин при repeat 10 мин
	if err := c.Validate("/home/u"); err != nil {
		t.Fatalf("interval 15m при repeat по умолчанию: %v", err)
	}
	c.Repeat = 0
	if c.Validate("/home/u") == nil {
		t.Fatal("repeat 0 должен отвергаться")
	}
}
