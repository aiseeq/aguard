package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/config"
	"github.com/aiseeq/aguard/internal/cpuwatch"
	"github.com/aiseeq/aguard/internal/iowatch"
	"github.com/aiseeq/aguard/internal/policy"
	"github.com/aiseeq/aguard/internal/testutil"
	"github.com/aiseeq/akit/v2/pressure"
	"github.com/aiseeq/akit/v2/session"
)

// cpuApp — app наблюдателя cpu на временной папке: реестр сессий пуст, журнал — в logs, graft подставной, с пустой
// очередью: настоящий брал бы её общий замок.
func cpuApp(t *testing.T, logs *strings.Builder) *app {
	t.Setenv("PATH", testutil.FakeCommand(t, "graft", fakeQueue("empty")))
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "sessions"), 0o700); err != nil {
		t.Fatal(err)
	}
	return &app{home: dir, stateDir: filepath.Join(dir, "state"), uid: 1000,
		reg: session.Registry{Dir: filepath.Join(dir, "sessions"), ProcRoot: dir}, log: slog.New(slog.NewTextHandler(logs, nil))}
}

func TestCpuRoundCgroupDetailOwnerLetter(t *testing.T) {
	var logs strings.Builder
	a := cpuApp(t, &logs)
	cfg := cpuwatch.Default(a.home)
	cfg.Mode, cfg.Hosts, cfg.Lead = cpuwatch.ModeLog, nil, "lead"
	cfg.Workers = filepath.Join(a.home, "worker")
	for id, master := range map[string]string{"short": "worker-master", "stale": "stale-master"} {
		job := fmt.Sprintf(`{"id":%q,"dir":"/tmp","task":%q,"master":%q,"unit":%q}`, id, id, master, "worker-"+id)
		cpuWrite(t, filepath.Join(cfg.Workers, id, "job.json"), job)
	}
	fs := filepath.Join(a.home, "cgroupfs")
	a.cgroupDir = fs
	h := a.cpuHosts(&cfg)[0]
	wantRoot := filepath.Join(fs, "user.slice", "user-1000.slice", "user@1000.service")
	if h.cgroup != wantRoot {
		t.Fatalf("локальный cgroup root = %q, want %q", h.cgroup, wantRoot)
	}
	proc := filepath.Join(a.home, "proc")
	a.procDir = proc
	h.root = proc
	writeCPUProc(t, proc, "/user.slice/user-1000.slice/user@1000.service/app.slice/worker-short.service")
	cpuStatWrite(t, h.cgroup, "", 0)
	cpuStatWrite(t, h.cgroup, "app.slice", 0)
	pg := filepath.Join(fs, "system.slice", "docker-"+strings.Repeat("a1", 32)+".scope")
	cpuStatWrite(t, fs, "", 0)
	cpuStatWrite(t, pg, "", 0)
	a.dockerPS = func() ([]byte, error) { return []byte(strings.Repeat("a1", 32) + " shop-test-pg\n"), nil }
	base := time.Now().Add(-time.Minute).Truncate(time.Second)
	owner := func(*cpuwatch.Task) cpuwatch.Owner { return cpuwatch.Owner{} }
	if _, ready, err := h.cpuUsage.Sample(h.cgroup, base, owner, nil); err != nil || ready {
		t.Fatalf("CPU base: ready=%v err=%v", ready, err)
	}
	h.cpuDetailAt = base
	cpuStatWrite(t, fs, "", 1_100_000_000)
	cpuStatWrite(t, pg, "", 500_000_000)
	cpuStatWrite(t, h.cgroup, "", 400_000_000)
	cpuStatWrite(t, h.cgroup, "app.slice", 400_000_000)
	io := testIOService(t, a)
	io.rec = iowatch.NewRecorder(iowatch.Default())
	io.detail(iowatch.Step{At: base.Add(-time.Second), Cgroups: []iowatch.Cgroup{{Path: "/user.slice/user-1000.slice/user@1000.service/app.slice/worker-stale.service", CPUUS: 400_000_000}}})
	io.detail(iowatch.Step{At: base.Add(30 * time.Second), Cgroups: []iowatch.Cgroup{{Path: "/user.slice/user-1000.slice/user@1000.service/app.slice/worker-short.service", CPUUS: 400_000_000}}})
	now := time.Now()
	h.win.Restore(cpuwatch.State{Since: now.Add(-11 * time.Minute), Last: now.Add(-time.Minute)})
	h.strayAt = now
	a.strayRead = func(context.Context, *cpuHost) ([]byte, error) { return []byte("##procs\n##strays\n##end\n"), nil }
	before := time.Now()
	if err := a.cpuRound(context.Background(), &cfg); err != nil {
		t.Fatal(err)
	}
	after := time.Now()
	// cpuRound берёт time.Now() сам: интервал — от базы до момента внутри прохода, не ровно 60 с.
	interval := h.cpuUsage.IntervalSeconds()
	if lo, hi := before.Sub(base).Seconds(), after.Sub(base).Seconds(); interval < lo || interval > hi {
		t.Fatalf("интервал замера %.3f с, want в пределах прохода [%.3f, %.3f]", interval, lo, hi)
	}
	wantCPU := fmt.Sprintf("%.2f", 400/interval)
	if !strings.Contains(logs.String(), "session=worker-master") || !strings.Contains(logs.String(), "по CPU за интервал замера "+wantCPU) || !strings.Contains(logs.String(), fmt.Sprintf("interval_s=%.3f", interval)) || !strings.Contains(logs.String(), "worker-master/short="+wantCPU) {
		t.Fatalf("10 мин перегрузки по коротким процессам должны написать мастеру, снимок из 4 потоков — пояснение:\n%s", logs.String())
	}
	for _, want := range []string{
		fmt.Sprintf(`owners="shop-test-pg=%.2f,worker-master/short=`, 500/interval),
		fmt.Sprintf("не приписано=%.2f", 200/interval),
		fmt.Sprintf("Чьи: контейнер shop-test-pg %.2f ядра, worker-master ", 500/interval),
		fmt.Sprintf("не приписано %.2f ядра", 200/interval),
	} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("контейнер и неприписанный остаток: нет %q в\n%s", want, logs.String())
		}
	}
}

func cpuWrite(t *testing.T, path, data string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
}

func cpuStatWrite(t *testing.T, root, rel string, n int64) {
	t.Helper()
	cpuWrite(t, filepath.Join(root, rel, "cpu.stat"), fmt.Sprintf("usage_usec %d\nuser_usec 0\nsystem_usec 0\n", n))
}

func writeCPUProc(t *testing.T, root, cgroup string) {
	writeCPUProcN(t, root, cgroup, 4)
}

func writeCPUProcN(t *testing.T, root, cgroup string, count int) {
	t.Helper()
	var stat strings.Builder
	stat.WriteString("cpu 1 1 1 1\nbtime 1000\nprocs_running 30\n")
	for i := range 22 {
		fmt.Fprintf(&stat, "cpu%d 1 1 1 1\n", i)
	}
	cpuWrite(t, filepath.Join(root, "stat"), stat.String())
	cpuWrite(t, filepath.Join(root, "loadavg"), "34.00 34.00 34.00 30/100 1\n")
	for i := range count {
		pid := 123 + i
		dir := filepath.Join(root, "123")
		tid := fmt.Sprint(pid)
		cpuWrite(t, filepath.Join(dir, "task", tid, "stat"), tid+" (sh) R 1 2 3 4 5 6 7 8 9 10 11 12 13 14 15 16 17 18 19\n")
	}
	cpuWrite(t, filepath.Join(root, "123", "comm"), "sh\n")
	cpuWrite(t, filepath.Join(root, "123", "cgroup"), "0::"+cgroup+"\n")
	cpuWrite(t, filepath.Join(root, "123", "environ"), "")
}

func TestCPUShareLogTopEightAndRemainder(t *testing.T) {
	loads := make([]cpuwatch.Load, 10)
	for i := range loads {
		loads[i] = cpuwatch.Load{Owner: cpuwatch.Owner{Master: fmt.Sprintf("m%d", i), Kind: cpuwatch.KindSession, Label: fmt.Sprintf("scope-%d", i)}, CPU: float64(10 - i)}
	}
	got := cpuwatch.CPUShareSummary(loads, 0)
	if strings.Count(got, "=") != 9 || !strings.Contains(got, "m0/scope-0=10.00") || !strings.Contains(got, "прочие=3.00") {
		t.Fatalf("top 8 с метками и сумма остальных: %s", got)
	}
}

func TestCPUResolverUsesNamesTable(t *testing.T) {
	var logs strings.Builder
	a := cpuApp(t, &logs)
	for _, repo := range []string{"demo", "board", "custom"} {
		if err := os.MkdirAll(filepath.Join(a.home, "git", repo), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(a.home, "work", "board"), 0o700); err != nil {
		t.Fatal(err)
	}
	// Use the same table lookup path as io; the explicit names also exercise table overrides.
	cpuWrite(t, filepath.Join(a.home, ".config", "cl", "names.tsv"), "~/git/demo\tlab-master\n~/work/board\tledger-master\n~/git/custom\tcustom-renamed\n")
	cfg := cpuwatch.Default(a.home)
	r := a.cpuResolver(&cfg)
	for _, test := range []struct{ dir, want string }{
		{filepath.Join(a.home, "git", "demo"), "lab-master"},
		{filepath.Join(a.home, "work", "board"), "ledger-master"},
		{filepath.Join(a.home, "git", "custom"), "custom-renamed"},
	} {
		got, err := r.MasterForRepo(test.dir)
		if err != nil || got != test.want {
			t.Errorf("MasterForRepo(%q) = %q, %v; want %q", test.dir, got, err, test.want)
		}
	}
}

// Папка проектов не читается — ошибка, а не пустой ответ: иначе процесс без родителя сошёл бы за «без проекта».
func TestCPUResolverProjectUnreadHome(t *testing.T) {
	var logs strings.Builder
	a := cpuApp(t, &logs)
	projects := filepath.Join(a.home, "git")
	cpuWrite(t, filepath.Join(projects, "demo", "README"), "")
	if err := os.Chmod(projects, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(projects, 0o700) })
	cfg := cpuwatch.Default(a.home)
	if got, err := a.cpuResolver(&cfg).Project(a.home); err == nil {
		t.Errorf("закрытая папка проектов: %+v без ошибки", got)
	}
}

// Процесс без родителя на ноутбуке относится к тому же проекту, что и в учёте ресурсов: по .git рабочего дерева и по
// сессии временной папки. У процесса PC виден только путь.
func TestStrayOwnerUsesProjectMap(t *testing.T) {
	const id = "11111111-1111-4111-8111-111111111111"
	var logs strings.Builder
	a := cpuApp(t, &logs)
	demo := filepath.Join(a.home, "git", "demo")
	cpuWrite(t, filepath.Join(demo, "README"), "")
	cpuWrite(t, filepath.Join(a.home, ".cache/worktrees/demo-rel/.git"), "gitdir: "+demo+"/.git/worktrees/demo-rel\n")
	cpuWrite(t, filepath.Join(a.home, "bad/README"), "")
	if err := os.Symlink(".git", filepath.Join(a.home, "bad/.git")); err != nil { // ссылка на саму себя
		t.Fatal(err)
	}
	cpuWrite(t, filepath.Join(session.ProjectsDir(a.home), session.ProjectFolder(demo), id+".jsonl"), "{}\n")
	pad := filepath.Join(a.home, ".cache/claude-tmp/claude-1000/s", session.ScratchpadNumber(id), "scratchpad")
	cfg := cpuwatch.Default(a.home)
	cfg.Workers = filepath.Join(a.home, "jobs")
	r := a.cpuResolver(&cfg)
	for _, c := range []struct {
		cwd    string
		remote bool
		want   string
	}{
		{filepath.Join(a.home, ".cache/worktrees/demo-rel/x"), false, "demo-master"},
		{filepath.Join(a.home, ".cache/worktrees/demo-rel/x"), true, "demo-rel-master"},
		{pad, false, "demo-master"},
		{pad, true, ""},
		{filepath.Join(a.home, "git/gone/x"), false, "gone-master"},
		{"/usr/share", false, ""},
	} {
		if got := r.StrayOwner(c.remote, &cpuwatch.Detail{Pid: 7, Cwd: c.cwd, Cgroup: "/user.slice/x.scope"}, "bash"); got.Master != c.want {
			t.Errorf("%s, PC %v: %+v, ждали %q", c.cwd, c.remote, got, c.want)
		}
	}
	if err := r.Err(); err != nil {
		t.Fatal(err)
	}
	if got := r.StrayOwner(false, &cpuwatch.Detail{Pid: 7, Cwd: filepath.Join(a.home, "bad"), Cgroup: "/user.slice/x.scope"}, "bash"); got.Master != "" || r.Err() == nil {
		t.Errorf("непрочитанный .git: %+v, ошибка %v", got, r.Err())
	}
}

func TestCPUTrackingBaseAndReadErrorFallBackToSnapshot(t *testing.T) {
	for _, mode := range []string{"baseline", "error"} {
		t.Run(mode, func(t *testing.T) {
			var logs strings.Builder
			a := cpuApp(t, &logs)
			cfg := cpuwatch.Default(a.home)
			cfg.Mode, cfg.Hosts, cfg.Lead = cpuwatch.ModeLog, nil, "lead"
			cfg.Workers = filepath.Join(a.home, "worker")
			cpuWrite(t, filepath.Join(cfg.Workers, "short", "job.json"), `{"id":"short","dir":"/tmp","task":"short","master":"worker-master","unit":"worker-short"}`)
			mount := filepath.Join(a.home, "cgroupfs")
			a.cgroupDir = mount
			h := a.cpuHosts(&cfg)[0]
			proc := filepath.Join(a.home, "proc")
			h.root = proc
			writeCPUProcN(t, proc, "/user.slice/user-1000.slice/user@1000.service/app.slice/worker-short.service", 6)
			cpuStatWrite(t, h.cgroup, "", 0)
			cpuStatWrite(t, h.cgroup, "app.slice", 0)
			if mode == "error" {
				cpuWrite(t, filepath.Join(h.cgroup, "cpu.stat"), "usage_usec broken\n")
			}
			now := time.Now()
			h.win.Restore(cpuwatch.State{Since: now.Add(-11 * time.Minute), Last: now.Add(-time.Minute)})
			h.strayAt = now
			a.strayRead = func(context.Context, *cpuHost) ([]byte, error) { return []byte("##procs\n##strays\n##end\n"), nil }
			if err := a.cpuRound(context.Background(), &cfg); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(logs.String(), "session=worker-master") {
				t.Fatalf("%s: без CPU дельты применяется снимок из 6 готовых задач:\n%s", mode, logs.String())
			}
			if !strings.Contains(logs.String(), `owners="по снимку" snapshot_threads=6 runnable=29`) || strings.Contains(logs.String(), `owners="worker-master/short=0.00"`) {
				t.Fatalf("%s: журнал без готовой CPU-дельты должен явно указывать снимок и число потоков:\n%s", mode, logs.String())
			}
		})
	}
}

func TestCPUDetailCursorReadsLateTimestampOnce(t *testing.T) {
	var logs strings.Builder
	a := cpuApp(t, &logs)
	base := time.Now().Truncate(time.Second)
	cursor := base.Add(-time.Minute)
	a.saveCPUDetail(iowatch.Step{At: base.Add(-10 * time.Second), Cgroups: []iowatch.Cgroup{{Path: "/cg/old", CPUUS: 11}}})
	first := a.cpuDetailDeltas(&cursor, base)
	if first["/cg/old"] != 11 {
		t.Fatalf("первый проход: %v", first)
	}
	// Поступила после прошлого замера, хотя её время раньше его; она лежит после последней прочитанной записи.
	a.saveCPUDetail(iowatch.Step{At: base.Add(-5 * time.Second), Cgroups: []iowatch.Cgroup{{Path: "/cg/late", CPUUS: 23}}})
	second := a.cpuDetailDeltas(&cursor, base.Add(time.Minute))
	if second["/cg/late"] != 23 || second["/cg/old"] != 0 {
		t.Fatalf("поздняя запись должна читаться отдельно от уже выданной: %v", second)
	}
	third := a.cpuDetailDeltas(&cursor, base.Add(2*time.Minute))
	if len(third) != 0 {
		t.Fatalf("прочитанные записи не должны учитываться повторно: %v", third)
	}
}

func TestCPUActSnapshotJournalForBaselineAndPC(t *testing.T) {
	for _, host := range []string{"ноут", "pc"} {
		t.Run(host, func(t *testing.T) {
			var logs strings.Builder
			a := cpuApp(t, &logs)
			cfg := cpuwatch.Default(a.home)
			cfg.After = policy.Duration(0)
			now := time.Now()
			v := cpuwatch.Verdict{Over: true, Started: true, Since: now.Add(-time.Minute), Runnable: 29, Threads: 22,
				Loads: []cpuwatch.Load{{Owner: cpuwatch.Owner{Master: "master", Kind: cpuwatch.KindSession}, N: 7}}}
			a.cpuAct(&cfg, &cpuwatch.Host{Name: host}, &v, now)
			if !strings.Contains(logs.String(), `owners="по снимку" snapshot_threads=7 runnable=29`) || strings.Contains(logs.String(), "interval_s=") {
				t.Fatalf("снимок без CPU дельты должен журналироваться явно: %s", logs.String())
			}
		})
	}
}

// cpuSample — замер при 22 потоках: load average за минуту, готовые сейчас и готовые потоки по мастерам.
func cpuSample(at time.Time, avg1 float64, runnable int, by map[string]int) *cpuwatch.Sample {
	s := &cpuwatch.Sample{At: at, Load: pressure.LoadAvg{Avg1: avg1}, Runnable: runnable, Threads: 22, OverloadRatio: 1}
	for m, n := range by {
		s.Tasks = append(s.Tasks, cpuwatch.Task{N: n, Comm: "go", Cgroup: m})
	}
	return s
}

func cpuOwner(t *cpuwatch.Task) cpuwatch.Owner {
	return cpuwatch.Owner{Master: t.Cgroup, Kind: cpuwatch.KindSession}
}

// Реальные времена двух волн из 21.12 дают сигналы на 17:56 и 18:08; длинный эпизод не повторяет письмо, а новый
// эпизод через 3 минуты подавляется межэпизодным repeat.
func TestCpuOverloadFirstSampleEpisodesAndRetro(t *testing.T) {
	var logs strings.Builder
	a := cpuApp(t, &logs)
	loaded, err := config.Load(filepath.Join("..", "..", "deploy", "config.example.toml"), a.home, 1000)
	if err != nil {
		t.Fatal(err)
	}
	cfg := loaded.Cpu
	cfg.Mode, cfg.Lead = cpuwatch.ModeLog, "lead"
	h := cpuwatch.Host{Name: cpuwatch.HostLocal}
	var signalTimes []string
	act := func(at time.Time, avg float64) string {
		logs.Reset()
		v := h.Judge(cpuSample(at, avg, 30, nil), cpuOwner)
		a.cpuAct(&cfg, &h, &v, at)
		out := logs.String()
		if strings.Contains(out, "написал бы") {
			signalTimes = append(signalTimes, at.Format("15:04:05"))
		}
		return out
	}
	start := time.Date(2026, 12, 21, 17, 55, 0, 0, time.Local)
	if out := act(start, 22); strings.Contains(out, "написал бы") {
		t.Fatalf("LA1 равен потокам — письма нет:\n%s", out)
	}
	first := time.Date(2026, 12, 21, 17, 56, 21, 0, time.Local) // журнал: load1=35.41, threads=22
	if out := act(first, 35.41); !strings.Contains(out, "session=lead") {
		t.Fatalf("первая волна 21.12: сигнал сразу в 17:56:\n%s", out)
	}
	if out := act(time.Date(2026, 12, 21, 18, 4, 37, 0, time.Local), 17.35); strings.Contains(out, "написал бы") {
		t.Fatalf("журнальная запись конца первой волны завершает эпизод:\n%s", out)
	}
	second := time.Date(2026, 12, 21, 18, 8, 40, 0, time.Local) // журнал: load1=29.74, threads=22
	if out := act(second, 29.74); !strings.Contains(out, "session=lead") {
		t.Fatalf("вторая волна 21.12: отдельный сигнал в 18:08:\n%s", out)
	}
	if out := act(time.Date(2026, 12, 21, 18, 14, 44, 0, time.Local), 16.33); strings.Contains(out, "написал бы") {
		t.Fatalf("журнальная запись конца второй волны завершает эпизод:\n%s", out)
	}
	if got, want := strings.Join(signalTimes, ","), "17:56:21,18:08:40"; got != want {
		t.Fatalf("ретро 21.12: сигналы %s, want %s", got, want)
	}

	long := cpuwatch.Host{Name: cpuwatch.HostLocal}
	logs.Reset()
	longAct := func(at time.Time, avg float64) string {
		logs.Reset()
		v := long.Judge(cpuSample(at, avg, 30, nil), cpuOwner)
		a.cpuAct(&cfg, &long, &v, at)
		return logs.String()
	}
	longStart := time.Date(2026, 12, 21, 19, 0, 0, 0, time.Local)
	if out := longAct(longStart, 30); !strings.Contains(out, "написал бы") {
		t.Fatalf("длинный эпизод шлёт с первого замера:\n%s", out)
	}
	if out := longAct(longStart.Add(31*time.Minute), 73.65); strings.Contains(out, "написал бы") {
		t.Fatalf("эпизод дольше 30 минут не повторяет письмо:\n%s", out)
	}

	flap := cpuwatch.Host{Name: cpuwatch.HostLocal, Every: time.Minute}
	flapAct := func(at time.Time, avg float64) string {
		logs.Reset()
		v := flap.Judge(cpuSample(at, avg, 30, nil), cpuOwner)
		a.cpuAct(&cfg, &flap, &v, at)
		return logs.String()
	}
	if out := flapAct(start, 23); !strings.Contains(out, "написал бы") {
		t.Fatalf("первый эпизод дребезга должен сигналить:\n%s", out)
	}
	flapAct(start.Add(time.Minute), 22)
	if out := flapAct(start.Add(3*time.Minute), 23); strings.Contains(out, "написал бы") {
		t.Fatalf("эпизод через 3 минуты подавлен repeat:\n%s", out)
	}
}

// Письма cpuAct: с первого замера по умолчанию и один раз за эпизод каждому; сводка лиду и письмо ему же как мастеру
// — порознь; в сводке — все, кому писали за перегрузку; длительность кончившейся — без пропуска замеров.
func TestCpuAct(t *testing.T) {
	var logs strings.Builder
	a := cpuApp(t, &logs)
	cfg := cpuwatch.Default(a.home)
	cfg.Mode, cfg.Lead = cpuwatch.ModeLog, "lead"
	h := cpuwatch.Host{Name: cpuwatch.HostLocal} // замеры реже, чем раз в минуту: серию рвёт только Break
	start := time.Date(2026, 10, 28, 10, 0, 0, 0, time.UTC)
	act := func(at time.Time, s *cpuwatch.Sample) {
		v := h.Judge(s, cpuOwner)
		a.cpuAct(&cfg, &h, &v, at)
	}
	heavy := map[string]int{"lead": 20, "glint-master": 10}

	act(start, cpuSample(start, 30, 30, heavy))
	if !strings.Contains(logs.String(), "session=glint-master") {
		t.Fatalf("первый замер перегрузки — сразу письмо мастеру:\n%s", logs.String())
	}

	at := start.Add(10 * time.Minute)
	logs.Reset()
	act(at, cpuSample(at, 30, 30, heavy))
	if strings.Contains(logs.String(), "написал бы") {
		t.Errorf("внутри эпизода повторов нет даже после repeat:\n%s", logs.String())
	}

	// Внутри эпизода письма не повторяются даже после 30 минут.
	at = start.Add(40 * time.Minute)
	logs.Reset()
	act(at, cpuSample(at, 30, 30, map[string]int{"lead": 20, "glint-master": 1}))
	if strings.Contains(logs.String(), "написал бы") {
		t.Errorf("один адресат — одно письмо за эпизод:\n%s", logs.String())
	}

	// замер не удался, следующий — через 2 минуты: прошлая перегрузка длилась до последнего удачного замера
	h.Break()
	at = start.Add(42 * time.Minute)
	logs.Reset()
	act(at, cpuSample(at, 30, 30, heavy))
	if !strings.Contains(logs.String(), "перегрузка кончилась") || !strings.Contains(logs.String(), "lasted=40m0s") ||
		!strings.Contains(logs.String(), "load1=30 runnable=30 threads=22") {
		t.Errorf("длительность без пропуска — 40 минут:\n%s", logs.String())
	}
}

// Сбой замера в проходе рвёт перегрузку «подряд», а интервал проход отдаёт окну машины.
func TestCpuRoundBreak(t *testing.T) {
	var logs strings.Builder
	a := cpuApp(t, &logs)
	cfg := cpuwatch.Default(a.home)
	cfg.Mode, cfg.Hosts, cfg.Lead = cpuwatch.ModeLog, nil, "lead"
	h := &cpuHost{root: filepath.Join(a.home, "absent"), state: filepath.Join(a.dir("cpu"), "local.json"),
		win: cpuwatch.Host{Name: cpuwatch.HostLocal}}
	a.cpu = map[string]*cpuHost{"": h}
	start := time.Date(2026, 10, 28, 10, 0, 0, 0, time.UTC)
	h.win.Judge(cpuSample(start, 30, 30, nil), cpuOwner)
	if err := a.cpuRound(context.Background(), &cfg); err != nil {
		t.Fatal(err)
	}
	if !h.win.Down || !strings.Contains(logs.String(), "не удался") {
		t.Fatalf("сбой замера не замечен:\n%s", logs.String())
	}
	if h.win.Every != cfg.Interval.D() {
		t.Errorf("интервал окна %v, хотим %v", h.win.Every, cfg.Interval.D())
	}
	at := start.Add(time.Minute)
	if v := h.win.Judge(cpuSample(at, 30, 30, nil), cpuOwner); !v.Started || !v.Ended.Equal(start) {
		t.Errorf("после сбоя замера перегрузка — новая серия: %+v", v)
	}
}

func TestCpuUnderloadActLeadAfterAndRepeat(t *testing.T) {
	var logs strings.Builder
	a := cpuApp(t, &logs)
	cfg := cpuwatch.Default(a.home)
	cfg.Mode, cfg.Lead, cfg.After, cfg.Repeat = cpuwatch.ModeLog, "lead", policy.Duration(10*time.Minute), policy.Duration(30*time.Minute)
	at := time.Date(2026, 12, 17, 15, 0, 0, 0, time.UTC)
	h := cpuwatch.Host{Name: "pc", Every: 15 * time.Minute}
	sample := cpuwatch.UnderloadSample{At: at, Avg1: 7.6, Queued: 48}
	if v := h.JudgeUnderload(sample, cfg.UnderloadBelow); !v.Started {
		t.Fatalf("series did not start: %+v", v)
	}
	sample.At = at.Add(10 * time.Minute)
	v := h.JudgeUnderload(sample, cfg.UnderloadBelow)
	a.cpuUnderloadAct(&cfg, &h, v, sample.At)
	first := logs.String()
	if strings.Count(first, "написал бы") != 1 || !strings.Contains(first, "session=lead") || !strings.Contains(first, "LA1 7.60 меньше порога 8, живых талонов 48") {
		t.Fatalf("after did not produce one lead alert: %s", first)
	}
	sample.At = at.Add(11 * time.Minute)
	v = h.JudgeUnderload(sample, cfg.UnderloadBelow)
	a.cpuUnderloadAct(&cfg, &h, v, sample.At)
	if strings.Count(logs.String(), "написал бы") != 1 {
		t.Fatalf("repeat fired early: %s", logs.String())
	}
	sample.At = at.Add(40 * time.Minute)
	v = h.JudgeUnderload(sample, cfg.UnderloadBelow)
	a.cpuUnderloadAct(&cfg, &h, v, sample.At)
	if strings.Count(logs.String(), "написал бы") != 2 {
		t.Fatalf("repeat did not fire: %s", logs.String())
	}
}

func TestCPUStateReadsOldWindowWithoutUnderloadFields(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	old := `{"version":1,"window":{"since":"2026-12-17T14:00:00Z","last":"2026-12-17T14:01:00Z"}}`
	if err := os.WriteFile(path, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	var h cpuHost
	if err := loadCPUHostState(path, &h); err != nil {
		t.Fatal(err)
	}
	state := h.win.State()
	if state.Since.IsZero() || !state.UnderSince.IsZero() || !state.UnderSent.IsZero() {
		t.Fatalf("old state did not load cleanly: %+v", state)
	}
}

// Пробник показывает сводку лиду такой, какой она уйдёт: с теми, кому написано строкой выше (cpu-dry-told).
func TestCpuDryLettersLeadNamesRecipients(t *testing.T) {
	cfg := cpuwatch.Default(t.TempDir())
	cfg.Lead = "lead"
	now := time.Date(2026, 10, 31, 15, 3, 0, 0, time.UTC)
	h := cpuwatch.Host{Name: "pc"}
	v := h.Judge(cpuSample(now, 33.9, 43, map[string]int{"sc2go-master": 20, "demu-master": 10, "chooks-master": 1}), cpuOwner)
	var out strings.Builder
	cpuDryLetters(&out, &cfg, &h, &v, now)
	if !strings.Contains(out.String(), "Написал за перегрузку: demu-master, sc2go-master") {
		t.Fatalf("сводка лиду без адресатов:\n%s", out.String())
	}
	if strings.Contains(out.String(), "никому") {
		t.Fatalf("в сводке «никому» при письмах строкой выше:\n%s", out.String())
	}
}

// Проход демона сам сохраняет окно, удачный и неудачный, а новый процесс читает его при старте.
func TestCpuRoundPersistsWindow(t *testing.T) {
	var logs strings.Builder
	a := cpuApp(t, &logs)
	cfg := cpuwatch.Default(a.home)
	cfg.Mode, cfg.Hosts, cfg.Lead = cpuwatch.ModeLog, nil, "lead"
	state := filepath.Join(a.dir("cpu"), "local.json")
	h := &cpuHost{root: filepath.Join(a.home, "absent"), state: state, win: cpuwatch.Host{Name: cpuwatch.HostLocal}}
	a.cpu = map[string]*cpuHost{"": h}
	start := time.Now().Add(-time.Minute).Truncate(time.Second)
	h.win.Judge(cpuSample(start, 30, 30, nil), cpuOwner)
	if err := a.cpuRound(context.Background(), &cfg); err != nil { // замер не удался: сохранён и сбой
		t.Fatal(err)
	}

	next := *a // новый процесс: окна в памяти нет, файл тот же
	next.cpu = map[string]*cpuHost{}
	loaded := next.cpuHosts(&cfg)
	if len(loaded) != 1 || loaded[0].state != state {
		t.Fatalf("машины нового процесса: %+v", loaded)
	}
	if got := loaded[0].win.State(); !got.Since.Equal(start) || !got.Broken {
		t.Fatalf("новый процесс не прочитал окно: %+v", got)
	}

	root := filepath.Join(a.home, "proc") // замер удался, load average ниже потоков: серия кончилась и это сохранено
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{
		"loadavg": "1.00 1.00 1.00 1/100 1\n",
		"stat":    "cpu  1 1 1 1\ncpu0 1 1 1 1\ncpu1 1 1 1 1\nprocs_running 2\n",
	} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	h.root = root
	if err := a.cpuRound(context.Background(), &cfg); err != nil {
		t.Fatal(err)
	}
	var after cpuwatch.Host
	if err := loadCPUState(state, &after); err != nil {
		t.Fatal(err)
	}
	if got := after.State(); !got.Since.IsZero() || got.Broken || got.Last.IsZero() {
		t.Fatalf("удачный проход не сохранил окно: %+v", got)
	}

	if err := os.WriteFile(state, []byte("{"), 0o600); err != nil { // битый файл: окно с нуля и запись в журнал
		t.Fatal(err)
	}
	logs.Reset()
	broken := *a
	broken.cpu = map[string]*cpuHost{}
	if got := broken.cpuHosts(&cfg)[0].win.State(); !got.Since.IsZero() || !strings.Contains(logs.String(), "не прочитано") {
		t.Fatalf("битое состояние: окно %+v, журнал:\n%s", got, logs.String())
	}

	cfg.Hosts = []string{"pc"} // у машины по ssh своё окно: файлы не перемешиваются
	remote := next.cpuHosts(&cfg)
	if want := filepath.Join(a.dir("cpu"), "host-pc.json"); remote[len(remote)-1].state != want {
		t.Errorf("файл окна pc: %q, хотим %q", remote[len(remote)-1].state, want)
	}
}

// Активная серия сквозь настоящие проходы: cpuRound сохраняет её, новый процесс читает через cpuHosts, продолжает и
// пишет письмо, а третий процесс видит отметку письма и раньше repeat не пишет.
func TestCpuRoundContinuesActiveSeriesAfterRestart(t *testing.T) {
	var logs strings.Builder
	a := cpuApp(t, &logs)
	cfg := cpuwatch.Default(a.home)
	cfg.Mode, cfg.Hosts, cfg.Lead = cpuwatch.ModeLog, nil, "lead"
	root := filepath.Join(a.home, "proc")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{
		"loadavg": "34.00 1.00 1.00 30/100 1\n",
		"stat":    "cpu  1 1 1 1\ncpu0 1 1 1 1\ncpu1 1 1 1 1\nprocs_running 30\n",
	} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	state := filepath.Join(a.dir("cpu"), "local.json")
	now := time.Now().Truncate(time.Second)
	since := now.Add(-11 * time.Minute)
	first := &cpuHost{root: root, state: state, win: cpuwatch.Host{Name: cpuwatch.HostLocal}}
	first.win.Restore(cpuwatch.State{Since: since, Last: now.Add(-time.Minute)})
	a.cpu = map[string]*cpuHost{"": first}
	want := cfg.After
	cfg.After = policy.Duration(time.Hour) // до рестарта серия короче after: писем ещё нет
	if err := a.cpuRound(context.Background(), &cfg); err != nil {
		t.Fatal(err)
	}
	if got := first.win.State(); !got.Since.Equal(since) || strings.Contains(logs.String(), "написал бы") {
		t.Fatalf("проход оборвал серию или написал раньше after: %+v\n%s", got, logs.String())
	}
	cfg.After = want

	restart := func() *cpuHost {
		next := *a
		next.cpu = map[string]*cpuHost{}
		hosts := next.cpuHosts(&cfg)
		if len(hosts) != 1 {
			t.Fatalf("машины нового процесса: %+v", hosts)
		}
		hosts[0].root = root
		next.cpu[""] = hosts[0]
		logs.Reset()
		if err := next.cpuRound(context.Background(), &cfg); err != nil {
			t.Fatal(err)
		}
		return hosts[0]
	}
	saved := restart()
	if got := saved.win.State(); !got.Since.Equal(since) {
		t.Fatalf("новый процесс продолжает активную серию с её начала: %+v", got)
	}
	var onDisk cpuwatch.Host
	if err := loadCPUState(state, &onDisk); err != nil {
		t.Fatal(err)
	}
	if got := onDisk.State(); !got.Since.Equal(since) || got.Sent["log:"+leadKey+"lead"].IsZero() {
		t.Fatalf("активная серия и отметка сводки лиду не на диске: %+v", got)
	}
	if !strings.Contains(logs.String(), "написал бы") {
		t.Fatalf("первый проход после after сверх 10 минут пишет лиду:\n%s", logs.String())
	}
	restart()
	if strings.Contains(logs.String(), "написал бы") {
		t.Fatalf("после второго рестарта письмо раньше repeat:\n%s", logs.String())
	}
}

// Рестарт во время длинного эпизода не повторяет уже отправленные письма.
func TestCpuLetterAfterRestart(t *testing.T) {
	var logs strings.Builder
	a := cpuApp(t, &logs)
	cfg := cpuwatch.Default(a.home)
	cfg.Mode, cfg.Lead = cpuwatch.ModeLog, "lead"
	path := filepath.Join(a.dir("cpu"), "local.json")
	start := time.Date(2026, 10, 31, 10, 0, 0, 0, time.UTC)
	heavy := map[string]int{"glint-master": 10, "akit-master": 10} // двое мастеров — и сводка лиду
	h := cpuwatch.Host{Name: cpuwatch.HostLocal, Every: time.Minute}
	round := func(i int) string {
		at := start.Add(time.Duration(i) * time.Minute)
		logs.Reset()
		v := h.Judge(cpuSample(at, 30, 30, heavy), cpuOwner)
		a.cpuAct(&cfg, &h, &v, at)
		return logs.String()
	}
	if out := round(0); !strings.Contains(out, "session=glint-master") || !strings.Contains(out, "session=lead") {
		t.Fatalf("первый замер сразу шлёт мастерам и сводку:\n%s", out)
	}
	for i := 1; i <= 31; i++ { // включая отметку позже прежнего repeat в 30 минут
		if out := round(i); strings.Contains(out, "написал бы") {
			t.Fatalf("минута %d: повтор внутри эпизода:\n%s", i, out)
		}
	}
	if err := saveCPUState(path, &h); err != nil {
		t.Fatal(err)
	}
	h = cpuwatch.Host{Name: cpuwatch.HostLocal, Every: time.Minute} // новый процесс
	if err := loadCPUState(path, &h); err != nil {
		t.Fatal(err)
	}
	if out := round(32); strings.Contains(out, "написал бы") {
		t.Fatalf("после рестарта тот же эпизод не отправляет повтор:\n%s", out)
	}
	if err := saveCPUState(path, &h); err != nil {
		t.Fatal(err)
	}
	h = cpuwatch.Host{Name: cpuwatch.HostLocal, Every: time.Minute} // второй рестарт: отметки писем тоже с диска
	if err := loadCPUState(path, &h); err != nil {
		t.Fatal(err)
	}
	if out := round(33); strings.Contains(out, "написал бы") {
		t.Fatalf("после второго рестарта тот же эпизод не отправляет повтор:\n%s", out)
	}
}

// Лид получает сводку при любом числе мастеров, включая одного мастера и себя как мастера.
func TestCpuLeadOnlyWithoutSingleOwner(t *testing.T) {
	start := time.Date(2026, 10, 28, 10, 0, 0, 0, time.UTC)
	for _, heavy := range []map[string]int{nil, {"glint-master": 20}, {"glint-master": 10, "akit-master": 10}, {"lead": 20}} {
		var logs strings.Builder
		a := cpuApp(t, &logs)
		cfg := cpuwatch.Default(a.home)
		cfg.Mode, cfg.Lead = cpuwatch.ModeLog, "lead"
		h := cpuwatch.Host{Name: cpuwatch.HostLocal}
		v := h.Judge(cpuSample(start, 30, 30, heavy), cpuOwner)
		a.cpuAct(&cfg, &h, &v, start)
		out := logs.String()
		if !strings.Contains(out, "session=lead") {
			t.Errorf("сводки лиду нет при owners=%v:\n%s", heavy, out)
		}
		for name := range heavy {
			if name != "lead" && !strings.Contains(out, "session="+name) {
				t.Errorf("нет письма мастеру %s:\n%s", name, out)
			}
		}
	}
}

func TestCpuOverloadUsesFirstLoadForLocalAndPC(t *testing.T) {
	start := time.Date(2026, 12, 21, 17, 56, 0, 0, time.UTC)
	t.Run("local first load", func(t *testing.T) {
		var logs strings.Builder
		a := cpuApp(t, &logs)
		h := &cpuHost{root: filepath.Join(a.home, "proc"), win: cpuwatch.Host{Name: cpuwatch.HostLocal}}
		writeCPUProc(t, h.root, "/user.slice/user-1000.slice/user@1000.service/app.slice/worker-short.service")
		cpuWrite(t, filepath.Join(h.root, "loadavg"), "33.10 0 0 30/100 1\n")
		cfg := cpuwatch.Default(a.home)
		s, err := a.cpuSample(context.Background(), h, start, false, &cfg)
		if err != nil || s.Load.Avg1 != 33.1 || !s.Over() {
			t.Fatalf("first local LA1 was not retained: sample=%+v err=%v", s, err)
		}
		v := h.win.Judge(s, cpuOwner)
		cfg = cpuwatch.Default(a.home)
		cfg.Mode, cfg.Lead = cpuwatch.ModeLog, "lead"
		a.cpuAct(&cfg, &h.win, &v, start)
		if !strings.Contains(logs.String(), "session=lead") {
			t.Fatalf("local first sample did not signal: %s", logs.String())
		}
	})
	for _, second := range []struct {
		name string
		err  error
	}{{name: "lower load"}, {name: "read error", err: errors.New("snapshot failed")}} {
		t.Run("PC "+second.name, func(t *testing.T) {
			var logs strings.Builder
			a := cpuApp(t, &logs)
			h := &cpuHost{ssh: "pc", win: cpuwatch.Host{Name: "pc"}}
			calls := 0
			a.cpuRemoteRead = func(context.Context, *cpuHost, bool) ([]byte, error) {
				calls++
				if calls == 1 {
					return []byte(pcSnapshot(t, "positive", 49)), nil
				}
				if second.err != nil {
					return nil, second.err
				}
				return []byte(pcSnapshot(t, "positive", 11)), nil
			}
			cfg := cpuwatch.Default(a.home)
			s, err := a.cpuSample(context.Background(), h, start, false, &cfg)
			if err != nil || calls != 2 || s.Load.Avg1 != 49 || !s.Over() {
				t.Fatalf("first PC LA1 was not retained: sample=%+v calls=%d err=%v", s, calls, err)
			}
			v := h.win.Judge(s, cpuOwner)
			cfg = cpuwatch.Default(a.home)
			cfg.Mode, cfg.Lead = cpuwatch.ModeLog, "lead"
			a.cpuAct(&cfg, &h.win, &v, start)
			if !strings.Contains(logs.String(), "session=lead") {
				t.Fatalf("PC first sample did not signal: %s", logs.String())
			}
			if second.err != nil && !strings.Contains(logs.String(), "Снимок готовых задач недоступен") {
				t.Fatalf("missing snapshot was not annotated: %s", logs.String())
			}
		})
	}
}

func TestCpuSampleUsesConfiguredOverloadRatio(t *testing.T) {
	start := time.Date(2026, 12, 21, 17, 56, 0, 0, time.UTC)
	var logs strings.Builder
	a := cpuApp(t, &logs)
	cfg := cpuwatch.Default(a.home)
	cfg.OverloadRatio = 1.2
	h := &cpuHost{root: filepath.Join(a.home, "proc"), win: cpuwatch.Host{Name: cpuwatch.HostLocal}}
	writeCPUProc(t, h.root, "/user.slice/user-1000.slice/user@1000.service/app.slice/worker-short.service")
	cpuWrite(t, filepath.Join(h.root, "loadavg"), "26.5 0 0 30/100 1\n")
	s, err := a.cpuSample(context.Background(), h, start, false, &cfg)
	if err != nil || !s.Over() || s.OverloadThreshold() != 26.4 {
		t.Fatalf("configured local threshold not applied: sample=%+v threshold=%v err=%v", s, s.OverloadThreshold(), err)
	}

	pc := &cpuHost{ssh: "pc", win: cpuwatch.Host{Name: "pc"}}
	a.cpuRemoteRead = func(context.Context, *cpuHost, bool) ([]byte, error) {
		return []byte(pcSnapshot(t, "positive", 39)), nil
	}
	s, err = a.cpuSample(context.Background(), pc, start, false, &cfg)
	if err != nil || !s.Over() || s.OverloadThreshold() != 38.4 {
		t.Fatalf("configured PC threshold not applied: sample=%+v threshold=%v err=%v", s, s.OverloadThreshold(), err)
	}
}

func TestCpuRoundUsesConfiguredOverloadRatioForLocalAndPC(t *testing.T) {
	start := time.Date(2026, 12, 23, 17, 56, 0, 0, time.UTC)
	for _, host := range []struct {
		name    string
		threads int
		load    int
	}{
		{name: "local", threads: 22, load: 30},
		{name: "pc", threads: 32, load: 40},
	} {
		for _, ratio := range []struct {
			value float64
			want  bool
		}{{value: 1.2, want: true}, {value: 3, want: false}} {
			t.Run(fmt.Sprintf("%s ratio %g", host.name, ratio.value), func(t *testing.T) {
				var logs strings.Builder
				a := cpuApp(t, &logs)
				cfg := cpuwatch.Default(a.home)
				cfg.Mode, cfg.OverloadRatio = cpuwatch.ModeLog, ratio.value
				h := &cpuHost{state: filepath.Join(t.TempDir(), "cpu.json"), win: cpuwatch.Host{Name: host.name}}
				if host.name == "local" {
					h.root = filepath.Join(t.TempDir(), "proc")
					writeCPUProcN(t, h.root, "", 4)
					cpuWrite(t, filepath.Join(h.root, "loadavg"), fmt.Sprintf("%d.00 0 0 1/100 1\n", host.load))
				} else {
					h.ssh = "pc"
					a.cpuRemoteRead = func(context.Context, *cpuHost, bool) ([]byte, error) {
						return []byte(pcSnapshot(t, "positive", host.load)), nil
					}
				}
				a.cpuRoundNow = func() time.Time { return start }
				a.cpuRoundHost(context.Background(), &cfg, a.cpuResolver(&cfg), h)
				if got := !h.win.State().Since.IsZero(); got != ratio.want {
					t.Fatalf("cpuRound overload=%v at ratio=%g, want %v (threads=%d load=%d)", got, ratio.value, ratio.want, host.threads, host.load)
				}
			})
		}
	}
}

func TestCPUWindowSurvivesRestartAndKeepsRepeat(t *testing.T) {
	start := time.Date(2026, 10, 31, 10, 0, 0, 0, time.UTC)
	path := filepath.Join(t.TempDir(), "cpu", "local.json")
	h := cpuwatch.Host{Name: cpuwatch.HostLocal, Every: time.Minute}
	for i := range 10 {
		at := start.Add(time.Duration(i) * time.Minute)
		if v := h.Judge(cpuSample(at, 40, 30, nil), cpuOwner); !v.Over {
			t.Fatalf("замер %d: LA должен держать серию: %+v", i, v)
		}
	}
	h.Sent("lead", start.Add(5*time.Minute))
	if err := saveCPUState(path, &h); err != nil {
		t.Fatal(err)
	}
	var restored cpuwatch.Host
	if err := loadCPUState(path, &restored); err != nil {
		t.Fatal(err)
	}
	restored.Every = time.Minute
	at := start.Add(10 * time.Minute)
	v := restored.Judge(cpuSample(at, 40, 30, nil), cpuOwner)
	if !v.Long(at, 10*time.Minute) || !v.Since.Equal(start) {
		t.Fatalf("после рестарта серия продолжается от исходного времени: %+v", v)
	}
	if restored.Due("lead", at, 30*time.Minute) {
		t.Fatal("рестарт не должен сбрасывать интервал повторного письма")
	}
	if restored.Due("lead", start.Add(35*time.Minute), 30*time.Minute) {
		t.Fatal("repeat не разрешает повтор внутри того же эпизода даже после истечения интервала")
	}
}

func TestCPUStateGapAfterRestartAndCorruptState(t *testing.T) {
	start := time.Date(2026, 10, 31, 10, 0, 0, 0, time.UTC)
	path := filepath.Join(t.TempDir(), "cpu", "local.json")
	h := cpuwatch.Host{Name: cpuwatch.HostLocal, Every: time.Minute}
	h.Judge(cpuSample(start, 40, 30, nil), cpuOwner)
	if err := saveCPUState(path, &h); err != nil {
		t.Fatal(err)
	}
	var restored cpuwatch.Host
	if err := loadCPUState(path, &restored); err != nil {
		t.Fatal(err)
	}
	restored.Every = time.Minute
	at := start.Add(4 * time.Minute)
	v := restored.Judge(cpuSample(at, 40, 30, nil), cpuOwner)
	if !v.Started || !v.Ended.Equal(start) || !v.Since.Equal(at) {
		t.Fatalf("пропуск больше двух интервалов после рестарта рвёт старую серию: %+v", v)
	}
	if err := os.WriteFile(path, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	var empty cpuwatch.Host
	if err := loadCPUState(path, &empty); err == nil {
		t.Fatal("битое состояние должно вернуть ошибку для журнала")
	}
	if v := empty.Judge(cpuSample(at, 40, 30, nil), cpuOwner); !v.Started || !v.Since.Equal(at) {
		t.Fatalf("после битого состояния окно начинается с нуля: %+v", v)
	}
}

// Проход демона, а не только проба -dry-run: compile без хозяина считается мастеру своего scope graft-heavy.
func TestCpuRoundRemoteHeavyScopeInheritsOwner(t *testing.T) {
	var logs strings.Builder
	a := cpuApp(t, &logs)
	if err := os.MkdirAll(filepath.Join(a.home, "git", "sc2go"), 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := cpuwatch.Default(a.home)
	cfg.Mode, cfg.Lead, cfg.After, cfg.Notify = cpuwatch.ModeLog, "lead", 0, 0.5
	const scope = "/app-graft.slice/graft-heavy-42.scope/child"
	raw := "##stat\ncpu0 1\ncpu1 1\ncpu2 1\ncpu3 1\nprocs_running 6\n##loadavg\n9.00 9.00 9.00 6/9 1\n##tasks\n" +
		"5\t101\tcompile\t" + scope + "\t\t\t1\t1\t1\t\t\tcompile\t/tmp/go-build1\t\t\t\n" +
		"1\t102\tlines.test\t" + scope + "\t\t\t1\t1\t1\t\t\tlines.test\t/home/aisee/git/sc2go\t\tsc2go\t\n##end\n"
	a.cpuRemoteRead = func(context.Context, *cpuHost, bool) ([]byte, error) { return []byte(raw), nil }
	r := &cpuwatch.Resolver{Home: a.home, MasterForRepo: func(string) (string, error) { return "sc2go-master", nil }}
	a.cpuRoundHost(t.Context(), &cfg, r, a.cpuHosts(&cfg)[1])
	// одна lines.test — 1 из 4 потоков, ниже notify: письмо мастеру выходит только вместе с compile
	if !strings.Contains(logs.String(), "session=sc2go-master") {
		t.Fatalf("compile не отнесён к мастеру scope:\n%s", logs.String())
	}
}

// Режим log («написал бы») не отмечает адресатов настоящих писем: после переключения на alert посреди эпизода письмо
// лиду и мастеру ещё должно (повторная приёмка 1221-2231, MED).
func TestCpuLogModeDoesNotSilenceAlert(t *testing.T) {
	var logs strings.Builder
	a := cpuApp(t, &logs)
	cfg := cpuwatch.Default(a.home)
	cfg.Mode, cfg.Lead = cpuwatch.ModeLog, "lead"
	h := cpuwatch.Host{Name: cpuwatch.HostLocal}
	at := time.Date(2026, 12, 21, 17, 56, 21, 0, time.Local)
	v := h.Judge(cpuSample(at, 35.41, 30, nil), cpuOwner)
	a.cpuAct(&cfg, &h, &v, at)
	if !strings.Contains(logs.String(), "написал бы") {
		t.Fatalf("режим log: «написал бы» на первом замере:\n%s", logs.String())
	}
	later := at.Add(time.Minute)
	if h.Due("log:"+leadKey+"lead", later, cfg.Repeat.D()) {
		t.Fatal("режим log: второй «написал бы» лиду в том же эпизоде")
	}
	if !h.Due(leadKey+"lead", later, cfg.Repeat.D()) {
		t.Fatal("после log настоящее письмо лиду в этом эпизоде должно")
	}
}

const (
	boxID    = "a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1"
	boxScope = "/system.slice/docker-" + boxID + ".scope"
)

// boxPS — строка docker ps о контейнере box, созданном через after после старта клиента boxClientProc.
func boxPS(after time.Duration, compose string) string {
	return boxID + " box " + time.Unix(1100, 0).Add(after).Format("2006-01-02 15:04:05 -0700 MST") + " " + compose + "\n"
}

// boxClientProc — живой процесс docker с командой argv в сессии session; загрузка — 1000, старт — 1100.
func boxClientProc(t *testing.T, root, session, argv string) {
	t.Helper()
	dir := filepath.Join(root, "900")
	cpuWrite(t, filepath.Join(dir, "comm"), "docker\n")
	cpuWrite(t, filepath.Join(dir, "stat"), "900 (docker) S 1 1 1 0 -1 0 0 0 0 0 1 1 0 0 20 0 1 0 10000 0 0\n")
	cpuWrite(t, filepath.Join(dir, "cmdline"), strings.ReplaceAll(argv, " ", "\x00")+"\x00")
	cpuWrite(t, filepath.Join(dir, "cgroup"), "0::/user.slice/user-1000.slice/user@1000.service/agents.slice/agent-"+session+"-900.scope\n")
	cpuWrite(t, filepath.Join(dir, "environ"), "")
}

// Перегрузка готовыми задачами контейнера на ноутбуке: письмо получает мастер, чей docker run его поднял или чья папка у
// compose; чужой logs мастера не даёт, а без мастера контейнер назван одному лиду. Молчащий docker письма не отменяет.
func TestCpuRoundContainerSnapshotLetter(t *testing.T) {
	const lead = "session=lead"
	for name, c := range map[string]struct {
		argv, ps string
		psErr    error
		want     []string // в журнале писем
		master   string
	}{
		"docker run":        {argv: "docker run --rm --name box image", ps: boxPS(time.Second, ""), master: "shop-master", want: []string{lead}},
		"чужой docker logs": {argv: "docker logs -f box", ps: boxPS(time.Second, ""), want: []string{lead, "контейнер box 30"}},
		"чужой docker wait": {argv: "docker wait box", ps: boxPS(time.Second, ""), want: []string{lead, "контейнер box 30"}},
		"имя заняли заново": {argv: "docker run --name box image", ps: boxPS(time.Hour, ""), want: []string{lead, "контейнер box 30"}},
		"compose":           {argv: "docker logs -f box", ps: boxPS(0, "HOME/git/forge/deploy"), master: "forge-master", want: []string{lead}},
		"compose без папки": {argv: "docker logs -f box", ps: boxPS(0, "/srv/media"), want: []string{lead, "контейнер box 30"}},
		"docker молчит": {argv: "docker run --name box image", psErr: errors.New("срок вышел"),
			want: []string{lead, "контейнер " + boxID[:12] + " 30", "docker ps: срок вышел"}},
	} {
		t.Run(name, func(t *testing.T) {
			var logs strings.Builder
			a := cpuApp(t, &logs)
			if err := os.MkdirAll(filepath.Join(a.home, "git", "forge"), 0o700); err != nil {
				t.Fatal(err)
			}
			cfg := cpuwatch.Default(a.home)
			cfg.Mode, cfg.Hosts, cfg.Lead, cfg.After = cpuwatch.ModeLog, nil, "lead", 0
			proc := filepath.Join(a.home, "proc")
			a.procDir = proc
			h := a.cpuHosts(&cfg)[0]
			h.root, h.cgroup, h.strayAt = proc, "", time.Now()
			writeCPUProcN(t, proc, boxScope, 30)
			boxClientProc(t, proc, "shop-master", c.argv)
			a.dockerPS = func() ([]byte, error) { return []byte(strings.Replace(c.ps, "HOME", a.home, 1)), c.psErr }
			if err := a.cpuRound(t.Context(), &cfg); err != nil {
				t.Fatal(err)
			}
			for _, want := range c.want {
				if !strings.Contains(logs.String(), want) {
					t.Errorf("нет %q в\n%s", want, logs.String())
				}
			}
			wantBoxLetters(t, logs.String(), c.master)
		})
	}
}

// wantBoxLetters — письмо мастеру master и ни одному другому; пусто — только лиду.
func wantBoxLetters(t *testing.T, logs, master string) {
	t.Helper()
	for _, m := range []string{"shop-master", "forge-master", "games-master"} {
		if got := strings.Contains(logs, "session="+m); got != (m == master) {
			t.Errorf("письмо %s: %v, хозяин %q\n%s", m, got, master, logs)
		}
	}
	if master != "" && !strings.Contains(logs, "box") {
		t.Errorf("контейнер в письме не назван:\n%s", logs)
	}
}

// То же на PC: контейнеры приходят вторым вызовом ssh вместе со снимком, пробный прогон называет их так же.
func TestCpuRoundRemoteContainerLetter(t *testing.T) {
	for name, c := range map[string]struct {
		docker, master, want string
	}{
		"docker run": {"container\t\t" + boxPS(time.Second, "") + boxRemoteClient("run --name box image", "HOME/git/shop"), "shop-master", "box"},
		"чужой logs": {"container\t\t" + boxPS(time.Second, "") + boxRemoteClient("logs -f box", "HOME/git/shop"), "", "контейнер box 30"},
		"compose":    {"container\t\t" + boxPS(0, "HOME/git/forge"), "forge-master", "box"},
		"настройка":  {"container\t\t" + boxPS(0, ""), "games-master", "box"},
		"сбой":       {"error\t124\n", "", "контейнер " + boxID[:12] + " 30"},
	} {
		t.Run(name, func(t *testing.T) {
			var logs, out strings.Builder
			a := cpuApp(t, &logs)
			a.out = &out
			for _, repo := range []string{"shop", "forge"} {
				if err := os.MkdirAll(filepath.Join(a.home, "git", repo), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			cfg := cpuwatch.Default(a.home)
			cfg.Mode, cfg.Lead, cfg.After = cpuwatch.ModeLog, "lead", 0
			if c.master == "games-master" {
				cfg.Containers = map[string]string{"b*x": c.master}
			}
			head := "##stat\ncpu0 1\ncpu1 1\ncpu2 1\ncpu3 1\nbtime 1000\nprocs_running 31\n##loadavg\n49.00 9.00 9.00 6/9 1\n##tasks\n"
			full := head + "30\t123\tgame\t" + boxScope + "\t\t\t1\t1\t1\t\t\tgame\t\t\t\t\n##docker\n" + strings.ReplaceAll(c.docker, "HOME", a.home) + "##end\n"
			a.cpuRemoteRead = func(_ context.Context, _ *cpuHost, all bool) ([]byte, error) {
				if all {
					return []byte(full), nil
				}
				return []byte(head + "##end\n"), nil
			}
			a.strayRead = func(context.Context, *cpuHost) ([]byte, error) { return []byte("##procs\n##strays\n##end\n"), nil }
			pc := a.cpuHosts(&cfg)[1]
			a.cpuRoundHost(t.Context(), &cfg, a.cpuResolver(&cfg), pc)
			if !strings.Contains(logs.String(), "session=lead") || !strings.Contains(logs.String(), c.want) {
				t.Errorf("сводка лиду без %q:\n%s", c.want, logs.String())
			}
			wantBoxLetters(t, logs.String(), c.master)

			quiet := filepath.Join(a.home, "proc")
			cpuWrite(t, filepath.Join(quiet, "stat"), "cpu 1 2 3 4\ncpu0 1 2 3 4\nprocs_running 0\nbtime 1000\n")
			cpuWrite(t, filepath.Join(quiet, "loadavg"), "0.00 0.00 0.00 0/1 1\n")
			a.cpu[""].root, a.cpu[""].cgroup = quiet, ""
			if err := a.cpuDry(t.Context(), &cfg); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(out.String(), c.want) {
				t.Errorf("пробный прогон без %q:\n%s", c.want, out.String())
			}
		})
	}
}

// boxRemoteClient — строка снимка PC о клиенте docker с аргументами args в рабочей папке cwd.
func boxRemoteClient(args, cwd string) string {
	return "client\tdocker\x1f" + strings.ReplaceAll(args, " ", "\x1f") + "\x1f\t0\t900\tdocker\t/app-graft.slice/graft-heavy-42.scope\t\t\t10000\t1\t1\t\t\tdocker\t" + cwd + "\t\t\t\n"
}

// Доли CPU: контейнер получает того же мастера, что и в снимке, и письмо за ядра контейнера идёт ему.
func TestCpuRoundContainerCPUShareLetter(t *testing.T) {
	for argv, master := range map[string]string{"docker run --name box image": "shop-master", "docker logs -f box": ""} {
		t.Run(argv, func(t *testing.T) {
			var logs strings.Builder
			a := cpuApp(t, &logs)
			cfg := cpuwatch.Default(a.home)
			cfg.Mode, cfg.Hosts, cfg.Lead, cfg.After = cpuwatch.ModeLog, nil, "lead", 0
			fs, proc := filepath.Join(a.home, "cgroupfs"), filepath.Join(a.home, "proc")
			a.cgroupDir, a.procDir = fs, proc
			h := a.cpuHosts(&cfg)[0]
			h.root, h.strayAt = proc, time.Now()
			writeCPUProcN(t, proc, "/user.slice/x.scope", 4) // в снимке контейнера нет: виден только по CPU
			boxClientProc(t, proc, "shop-master", argv)
			a.dockerPS = func() ([]byte, error) { return []byte(boxPS(time.Second, "")), nil }
			step := func(machine, box int64) {
				cpuStatWrite(t, fs, "", machine)
				cpuStatWrite(t, fs, boxScope, box)
				cpuStatWrite(t, h.cgroup, "", 0)
			}
			step(0, 0)
			base := time.Now().Add(-time.Minute)
			if _, ready, err := h.cpuUsage.Sample(h.cgroup, base, cpuOwner, nil); err != nil || ready {
				t.Fatalf("база: %v, %v", ready, err)
			}
			h.cpuDetailAt = base
			step(1_100_000_000, 900_000_000)
			if err := a.cpuRound(t.Context(), &cfg); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(logs.String(), "session=lead") || !strings.Contains(logs.String(), "ядра") {
				t.Fatalf("письма по долям CPU нет:\n%s", logs.String())
			}
			wantBoxLetters(t, logs.String(), master)
			if master == "" && !strings.Contains(logs.String(), "контейнер box ") {
				t.Errorf("контейнер лиду не назван:\n%s", logs.String())
			}
		})
	}
}
