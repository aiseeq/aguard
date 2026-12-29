package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/activity"
	"github.com/aiseeq/aguard/internal/cpuwatch"
	"github.com/aiseeq/aguard/internal/policy"
	"github.com/aiseeq/aguard/internal/record"
	"github.com/aiseeq/aguard/internal/report"
	"github.com/aiseeq/aguard/internal/track"
	"github.com/aiseeq/akit/v2/proc"
	"github.com/aiseeq/akit/v2/session"
)

func TestTmpWorkerJobOwnerAndLiveUnit(t *testing.T) {
	root, units := t.TempDir(), t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "J"), 0o700); err != nil {
		t.Fatal(err)
	}
	job := filepath.Join(root, "J", "job.json")
	if err := os.WriteFile(job, []byte(`{"id":"J","master":"alpha-master","unit":"worker-J"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(units, "worker-J-2.service"), 0o700); err != nil {
		t.Fatal(err)
	}
	live := &liveSessions{jobs: &cpuwatch.Jobs{Dir: root, Units: []string{units}},
		byName: map[string]session.Info{"alpha-master": {Name: "alpha-master", Cwd: "/home/u/work/project"}}}
	// Первый unit умер, но папку использует повторный запуск того же задания.
	jobInfo, ok, err := live.WorkerByUnit("worker-J.service")
	if err != nil || !ok || !jobInfo.Live || jobInfo.ID != "J" || jobInfo.Master != "alpha-master" ||
		jobInfo.Cwd != "/home/u/work/project" {
		t.Fatalf("задание worker: %+v, %v, %v", jobInfo, ok, err)
	}
	if err := os.Remove(filepath.Join(units, "worker-J-2.service")); err != nil {
		t.Fatal(err)
	}
	jobInfo, ok, err = live.WorkerByUnit("worker-J-2.service")
	if err != nil || !ok || jobInfo.Live {
		t.Fatalf("завершённое задание worker: %+v, %v, %v", jobInfo, ok, err)
	}
	if err := os.WriteFile(job, []byte(`{"id":"J","unit":"worker-J"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	live.jobs = &cpuwatch.Jobs{Dir: root, Units: []string{units}}
	if jobInfo, ok, err := live.WorkerByUnit("worker-J.service"); err != nil || ok || jobInfo.Master != "" {
		t.Fatalf("задание без заказчика: %+v, %v, %v", jobInfo, ok, err)
	}
}

func TestTmpCacheRemovalSummaryOnlyAfterWork(t *testing.T) {
	var log bytes.Buffer
	a := &app{log: slog.New(slog.NewTextHandler(&log, nil))}
	cfg := policy.Default(t.TempDir())
	a.caches(context.Background(), &cfg, nil, false)
	if strings.Contains(log.String(), "сводка пакетного удаления кешей") {
		t.Fatalf("empty cache pass logged a removal summary: %s", log.String())
	}
	log.Reset()
	a.caches(context.Background(), &cfg, nil, true)
	if strings.Contains(log.String(), "сводка пакетного удаления кешей") {
		t.Fatalf("dry cache pass logged a removal summary: %s", log.String())
	}
}

func TestTmpLitterLogStats(t *testing.T) {
	recs := []report.Rec{
		{Path: "/tmp/claude-tmp/com.google.Chrome.IeF6Cl", Bytes: 0, Life: 48 * time.Hour},
		{Path: "/tmp/claude-tmp/com.google.Chrome.EWtYC1", Bytes: 10, Life: 12 * time.Hour},
		{Path: "/tmp/claude-tmp/worker-tests-123", Bytes: 0, Life: 36 * time.Hour},
		{Path: "/tmp/claude-tmp/worker-tests-123456", Bytes: 0, Life: 24 * time.Hour},
		{Path: "/tmp/claude-tmp/large-123", Bytes: 1 << 20, Life: 72 * time.Hour},
	}
	got := tmpLitterLogText(recs)
	want := "малых живых записей старше суток 2, шаблон /tmp/claude-tmp/com.google.Chrome.XXXXXX (2)"
	if got != want {
		t.Fatalf("litter log text = %q, want %q", got, want)
	}
}

func TestTmpRoundResolvesWorkerJobForRouting(t *testing.T) {
	a, log := quietObservedApp(t)
	a.out = &bytes.Buffer{}
	a.tmpFactorForTest = func() float64 { return 1 }
	a.uid = os.Getuid()
	a.workerJobsDir, a.workerUnitsDir = t.TempDir(), t.TempDir()
	if err := os.MkdirAll(filepath.Join(a.workerJobsDir, "J"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(a.workerJobsDir, "J", "job.json"),
		[]byte(`{"id":"J","master":"alpha-master","unit":"worker-J"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(a.workerUnitsDir, "worker-J-2.service"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(a.workerJobsDir, "K"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(a.workerJobsDir, "K", "job.json"), []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	stat, err := proc.ReadStat("/proc", os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	a.reg = session.Registry{Dir: filepath.Join(t.TempDir(), "sessions"), ProcRoot: "/proc"}
	if err := os.MkdirAll(a.reg.Dir, 0o700); err != nil {
		t.Fatal(err)
	}
	info, err := json.Marshal(session.Info{Pid: os.Getpid(), ProcStart: stat.Start, Name: "alpha-master",
		Cwd: "/home/u/work/project", SocketPath: "@tmp-round-no-send"})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(a.reg.Dir, fmt.Sprint(os.Getpid())+".json"), info, 0o600); err != nil {
		t.Fatal(err)
	}

	now := time.Now()
	run, track := t.TempDir(), t.TempDir()
	owner := &record.Owner{Proc: record.Proc{Pid: os.Getpid(), Comm: "go", UID: os.Getuid(),
		Cgroup: "/user.slice/user-1000.slice/user@1000.service/app.slice/worker-J.service"}}
	brokenOwner := &record.Owner{Proc: record.Proc{Pid: os.Getpid(), Comm: "go", UID: os.Getuid(),
		Cgroup: "/user.slice/user-1000.slice/user@1000.service/app.slice/worker-K.service"}}
	snapshot, err := json.Marshal(record.State{Updated: now, Entries: []record.Entry{
		{Path: "/tmp/w-J-go", UID: os.Getuid(), Born: now.Add(-10 * time.Minute), Bytes: 1 << 30, Owner: owner},
		{Path: "/tmp/w-K-go", UID: os.Getuid(), Born: now.Add(-10 * time.Minute), Bytes: 1 << 30, Owner: brokenOwner},
		{Path: "/tmp/worker-tests-123", UID: os.Getuid(), Born: now.Add(-26 * time.Hour), Bytes: 0},
	}})
	if err != nil {
		t.Fatal(err)
	}
	cfg := policy.Default(a.home)
	cfg.Mode, cfg.Lead = policy.ModeObserve, "lead"
	cfg.RunDir, cfg.TrackDir = run, track
	cfg.Policy.MinEntry, cfg.Policy.MinOwner, cfg.Policy.BudgetGBM = 1, 1, 1
	for _, dir := range []string{run, track} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, record.StateFile), snapshot, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := a.tmpRound(&cfg, true); err != nil {
		t.Fatal(err)
	}
	if out := a.out.(*bytes.Buffer).String(); !strings.Contains(out, "=== отложено: alpha-master") ||
		!strings.Contains(out, "задание J идёт, папку уберёт worker") ||
		!strings.Contains(out, "не названные: строка без действия, отдельным письмом не шлётся") || strings.Contains(out, "сводка lead") {
		t.Fatalf("tmpRound неверно отложил живое задание без действия: %s", out)
	}
	if !strings.Contains(log.String(), "часть заданий worker не прочиталась") {
		t.Fatalf("ошибка job.json не записана в журнал: %s", log.String())
	}
	if !strings.Contains(log.String(), "малых живых записей старше суток 1, шаблон /tmp/worker-tests-N (1)") {
		t.Fatalf("tmpRound не записал актуальные возраст и полный шаблон: %s", log.String())
	}
	a.out = &bytes.Buffer{}
	if err := a.tmpSendTest(&cfg, "alpha-master", true); err != nil {
		t.Fatal(err)
	}
	sendTestText := a.out.(*bytes.Buffer).String()
	lineAt := strings.Index(sendTestText, "задание J идёт, папку уберёт worker")
	if lineAt < 0 {
		t.Fatalf("send-test не показал живое задание: %s", sendTestText)
	}
	lineEnd := strings.IndexByte(sendTestText[lineAt:], '\n')
	if lineEnd < 0 || strings.Contains(sendTestText[lineAt:lineAt+lineEnd], "rm -rf") {
		t.Fatalf("send-test предложил удалить живую папку: %s", sendTestText)
	}
	workerItem := policy.Item{Entry: record.Entry{Path: "/tmp/w-J-go", Born: now.Add(-10 * time.Minute)}}
	workerKey := policy.EntryKey(&workerItem)
	if err := os.MkdirAll(filepath.Dir(a.tmpStatePath()), 0o700); err != nil {
		t.Fatal(err)
	}
	state := &policy.UserState{Mode: cfg.Mode, Alerts: map[string]*policy.AlertState{
		workerKey: {LastTarget: "alpha-master", LastSent: now.Add(-2 * time.Hour), LastBytes: 1 << 30},
	}}
	if err := a.saveUserState(state); err != nil {
		t.Fatal(err)
	}
	if err := a.tmpRound(&cfg, false); err != nil {
		t.Fatal(err)
	}
	if got := a.loadUserState().Alerts[workerKey].LastBytes; got != 1<<30 {
		t.Fatalf("tmpRound потерял last_bytes при записи/чтении состояния: %d", got)
	}
	if err := a.saveUserState(&policy.UserState{Mode: cfg.Mode}); err != nil {
		t.Fatal(err)
	}
	a.out = &bytes.Buffer{}
	if err := a.tmpReport(&cfg, 0); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(a.out.(*bytes.Buffer).String(), "без срока (попутно)") {
		t.Fatalf("tmp report не показал пустой NextAt как попутный: %s", a.out.(*bytes.Buffer).String())
	}
	if err := a.act.Flush(time.Now(), activityKeep); err != nil {
		t.Fatal(err)
	}
	noted := false
	if _, err := activity.NewStore(a.dir("activity")).Read(time.Time{}, func(r *activity.Record) {
		noted = noted || r.Watcher == "tmp" && r.Kind == "worker_lookup_failed"
	}); err != nil {
		t.Fatal(err)
	}
	if !noted {
		t.Fatal("ошибка поиска задания не попала в учёт")
	}
}

func TestTmpfilesDirectoryQuotedFields(t *testing.T) {
	cases := []struct {
		line, want, reason, wantErr string
	}{
		{`d "/tmp/double" 0700 - - -`, "/tmp/double", "", ""},
		{`d '/tmp/single' 0700 - - -`, "/tmp/single", "", ""},
		{`d "/tmp/with space" 0700 - - -`, "/tmp/with space", "", ""},
		{`d /tmp/"a b" 0700 - - -`, "/tmp/a b", "", ""},
		{`d "/tmp/a"x 0700 - - -`, "/tmp/ax", "", ""},
		{`d /tmp/with\x20escape 0700 - - -`, "/tmp/with escape", "", ""},
		{`d /tmp/a\040b 0700 - - -`, "/tmp/a b", "", ""},
		{`d /tmp/\xc3\xa9 0700 - - -`, "/tmp/é", "", ""},
		{`d /tmp/\303\251 0700 - - -`, "/tmp/é", "", ""},
		{`d /tmp/a\sX 0700 - - -`, "/tmp/a X", "", ""},
		{"d\t/tmp/tab\t0700\t-\t-\t-", "/tmp/tab", "", ""},
		{`d /tmp/arg-quote 0700 - - - "arg`, "/tmp/arg-quote", "", ""},
		{`d /tmp/arg-escape 0700 - - - \q`, "/tmp/arg-escape", "", ""},
		{`'' /tmp/empty-type 0700 - - -`, "", "пустой тип правила", ""},
		{`d '' 0700 - - -`, "", "пустой путь", ""},
		{`d /tmp/nul\x00path 0700 - - -`, "", "", "escape даёт NUL"},
		{`d /tmp/nul\u0000path 0700 - - -`, "", "", "escape даёт NUL"},
		{`d /tmp/nul\000path 0700 - - -`, "", "", "escape даёт NUL"},
		{`d /tmp/nul-mode 07\x0000 - - -`, "", "", "escape даёт NUL"},
		{`d "/tmp/in\x20quotes" 0700 - - -`, "/tmp/in quotes", "", ""},
		{`d$ /tmp/purge 0700 - - -`, "/tmp/purge", "", ""},
		{`d /tmp/a\4x 0700 - - -`, "", "", `неверная C escape-последовательность \4`},
		{`d /tmp/a\777 0700 - - -`, "", "", `неверная C escape-последовательность \7`},
		{`d /tmp/a\08 0700 - - -`, "", "", `неверная C escape-последовательность \0`},
		{`d /tmp/a\ud800 0700 - - -`, "", "", "недопустимый Unicode escape"},
		{`d /tmp/a\q 0700 - - -`, "", "", `неизвестная C escape-последовательность \q`},
		{`d /tmp/a\x4 0700 - - -`, "", "", `неверная C escape-последовательность \x`},
		{`d /tmp/a'b 0700 - - -`, "", "", "незакрытая кавычка"},
	}
	for _, tc := range cases {
		t.Run(tc.line, func(t *testing.T) {
			got, reason, err := tmpfilesDirectory(tc.line)
			if tc.wantErr != "" {
				if err == nil || err.Error() != tc.wantErr {
					t.Fatalf("ошибка разбора = %v, ожидалась %q", err, tc.wantErr)
				}
				return
			}
			if err != nil || reason != tc.reason || got != tc.want {
				t.Fatalf("tmpfilesDirectory(%q) = %q, %q, %v; ожидалось %q, %q", tc.line, got, reason, err, tc.want, tc.reason)
			}
		})
	}
}

func TestTmpfilesDirectoryConfiguredRootsAndTmpDefault(t *testing.T) {
	if got, reason, err := tmpfilesDirectory("d /var/tmp/old 0700 - - -"); err != nil || got != "" || reason != "путь вне корня сводки tmp" {
		t.Fatalf("обычный tmpfiles parser неожиданно принял /var/tmp: path=%q reason=%q err=%v", got, reason, err)
	}
	if got, reason, err := tmpfilesDirectory("d /tmp/old 0700 - - -"); err != nil || got != "/tmp/old" || reason != "" {
		t.Fatalf("обычный tmpfiles parser изменил /tmp: path=%q reason=%q err=%v", got, reason, err)
	}
	if got, reason, err := tmpfilesDirectoryIn("d /var/tmp/old 0700 - - -", []string{"/tmp", "/var/tmp"}); err != nil || got != "/var/tmp/old" || reason != "" {
		t.Fatalf("настроенный tmpfiles parser не принял /var/tmp: path=%q reason=%q err=%v", got, reason, err)
	}
}

func TestTmpfilesEscapeTruncatedHex(t *testing.T) {
	if _, _, err := tmpfilesEscape(`\x4`, 0); err == nil || err.Error() != `неполная C escape-последовательность \x` {
		t.Fatalf("обрезанный \\x4: ожидалась ошибка неполного escape, получили %v", err)
	}
}

func TestTmpConfigLogsEscapeParseReason(t *testing.T) {
	a, logs := quietObservedApp(t)
	a.log = slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	dir := t.TempDir()
	conf := filepath.Join(dir, "bad.conf")
	if err := os.WriteFile(conf, []byte(`d /tmp/bad\q 0700 - - - \q`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := policy.Default(a.home)
	cfg.TmpfilesDir = dir
	got := a.tmpConfig(&cfg)
	if got.Ignored("/tmp/bad") {
		t.Fatal("путь с неизвестным escape не должен попадать в ignore")
	}
	if out := logs.String(); !strings.Contains(out, "reason=\"неизвестная C escape-последовательность") ||
		strings.Contains(out, "не удалось проверить путь") {
		t.Fatalf("журнал не содержит причину разбора: %s", out)
	}
}

type tmpPlanLive struct{ target policy.Target }

func (l tmpPlanLive) ByPid(pid int, _ string) (policy.Target, bool) {
	return l.target, pid == l.target.Pid
}

func (l tmpPlanLive) ByName(name string) (policy.Target, bool) {
	return l.target, name == l.target.Name
}

func (tmpPlanLive) WorkerByUnit(string) (policy.WorkerJob, bool, error) {
	return policy.WorkerJob{}, false, nil
}
func (tmpPlanLive) WorkerByPid(int, time.Time) (policy.WorkerJob, bool, error) {
	return policy.WorkerJob{}, false, nil
}

func (tmpPlanLive) ProcAlive(int, string) bool { return false }

func TestTmpLiveCreatorProcessBlocksEscalation(t *testing.T) {
	child := exec.Command("sleep", "60")
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_, _ = proc.StopChild(child.Process.Pid, 0, func() error {
			return proc.SignalChild(child.Process.Pid, syscall.SIGKILL)
		})
		_ = child.Wait()
	}()
	creatorProc, err := proc.ReadStat("/proc", child.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	creatorSession, err := proc.ReadStat("/proc", os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	creator := policy.Target{Name: "shop-master", Pid: os.Getpid(), Socket: "@no-send"}
	admin := policy.Target{Name: "work-admin", Pid: 12, Socket: "@admin-no-send"}
	lead := policy.Target{Name: "lead", Pid: 13, Socket: "@lead-no-send"}
	reg := session.Registry{Dir: t.TempDir(), ProcRoot: "/proc"}
	info, err := json.Marshal(session.Info{Pid: creator.Pid, ProcStart: creatorSession.Start,
		Name: creator.Name, SocketPath: creator.Socket})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(reg.Dir, fmt.Sprint(creator.Pid)+".json"), info, 0o600); err != nil {
		t.Fatal(err)
	}
	live := &liveSessions{reg: reg, byName: map[string]session.Info{
		admin.Name: {Name: admin.Name, SocketPath: admin.Socket},
		lead.Name:  {Name: lead.Name, SocketPath: lead.Socket},
	}}
	c := policy.Default("/home/u")
	c.Lead = lead.Name
	c.Escalation.After = 1
	c.Escalation.Admins["/home/u"] = admin.Name
	it := policy.Item{Entry: record.Entry{Path: "/tmp/live-creator", Born: time.Now().Add(-time.Hour),
		Bytes: 1 << 30, Owner: &record.Owner{
			Proc: record.Proc{Pid: child.Process.Pid, Start: creatorProc.Start},
			Session: &record.Session{Pid: creator.Pid, Name: creator.Name, Cwd: "/home/u",
				ProcStart: creatorSession.Start},
		}}, Class: policy.ClassSession}
	state := &policy.UserState{Alerts: map[string]*policy.AlertState{
		policy.EntryKey(&it): {Sent: 1},
	}}
	send, _ := c.Plan(time.Now(), []policy.Group{{Items: []policy.Item{it}}}, live, state, 1)
	if len(send) != 1 || send[0].Target.Name != creator.Name {
		t.Fatalf("живой процесс создателя поднят выше: %+v", send)
	}
}

// Реестр сессий отдаёт папку проекта: без неё запись прежней беседы ушла бы админу.
func TestLiveSessionsRestartedCreator(t *testing.T) {
	live := &liveSessions{reg: session.Registry{Dir: t.TempDir(), ProcRoot: t.TempDir()}, byName: map[string]session.Info{
		"shop-master": {Pid: 31, Name: "shop-master", Cwd: "/home/u/shop", SocketPath: "@no-send"},
		"lead":        {Pid: 13, Name: "lead", Cwd: "/home/u", SocketPath: "@lead-no-send"},
	}}
	c := policy.Default("/home/u")
	c.Lead = "lead"
	it := policy.Item{Entry: record.Entry{Path: "/tmp/r3", Born: time.Now().Add(-time.Hour), Bytes: 1 << 30,
		Owner: &record.Owner{Session: &record.Session{Pid: 21, Name: "shop-master", Cwd: "/home/u/shop", ProcStart: "1"}}},
		Class: policy.ClassSession}
	send, _ := c.Plan(time.Now(), []policy.Group{{Items: []policy.Item{it}}}, live, &policy.UserState{}, 1)
	if len(send) != 1 || send[0].Target.Pid != 31 || send[0].Lines[0].Rel != policy.RelOwn {
		t.Fatalf("запись прежней беседы: %+v", send)
	}
}

func TestPrintDryWorkerDeferredReasons(t *testing.T) {
	now := time.Date(2026, 11, 14, 12, 0, 0, 0, time.UTC)
	target := policy.Target{Name: "alpha-master", Pid: 42}
	live := tmpPlanLive{target: target}
	worker := func(path string, size int64) policy.Item {
		return policy.Item{Entry: record.Entry{Path: path, Born: now.Add(-time.Hour), Bytes: size},
			WorkerLive: true, WorkerMaster: target.Name, WorkerJobID: "J"}
	}
	newConfig := func() policy.Config {
		c := policy.Default("/home/u")
		c.Lead = target.Name
		return c
	}
	printPlan := func(t *testing.T, c *policy.Config, groups []policy.Group, st *policy.UserState) string {
		t.Helper()
		send, deferred := c.Plan(now, groups, live, st, 1)
		out := &bytes.Buffer{}
		(&app{out: out}).printDry(c, groups, send, deferred, now)
		return out.String()
	}

	t.Run("unnamed and no send uses its cause", func(t *testing.T) {
		c := newConfig()
		item := worker("/tmp/worker-A", 100<<20)
		out := printPlan(t, &c, []policy.Group{{Items: []policy.Item{item}}}, &policy.UserState{})
		if !strings.Contains(out, "не названные: строка без действия, отдельным письмом не шлётся") ||
			!strings.Contains(out, "строки живых заданий отложены") {
			t.Fatalf("dry-run неверно описал неназванную строку: %s", out)
		}
	})
	t.Run("full summary says it did not fit", func(t *testing.T) {
		c := newConfig()
		c.Policy.MaxListed = 1
		owner := &record.Owner{Proc: record.Proc{UID: 1000, Comm: "go"}, Session: &record.Session{
			Pid: target.Pid, Name: target.Name, Cwd: "/home/u", ProcStart: "start",
		}}
		action := c.Items([]record.Entry{{Path: "/tmp/action", UID: 1000, Born: now.Add(-time.Hour), Bytes: 1 << 30, Owner: owner}}, 1000)
		item := worker("/tmp/worker-A", 100<<20)
		out := printPlan(t, &c, []policy.Group{{Items: action}, {Items: []policy.Item{item}}}, &policy.UserState{})
		if !strings.Contains(out, "не поместились в сводку: уйдут, когда в ней будет место") ||
			strings.Contains(out, "строка без действия") || strings.Contains(out, "повтор при росте") {
			t.Fatalf("dry-run неверно описал переполненную сводку: %s", out)
		}
	})
	t.Run("named repeat prints prior size and no expired time", func(t *testing.T) {
		c := newConfig()
		item := worker("/tmp/worker-A", 100<<20)
		key := policy.EntryKey(&item)
		st := &policy.UserState{Alerts: map[string]*policy.AlertState{
			key: {LastTarget: target.Name, LastSent: now.Add(-2 * time.Hour), LastBytes: 100 << 20},
		}}
		out := printPlan(t, &c, []policy.Group{{Items: []policy.Item{item}}}, st)
		if !strings.Contains(out, "названные: повтор при росте в 4 раза или давлении") ||
			!strings.Contains(out, "при прошлом письме 100 МБ") || strings.Contains(out, "не раньше") {
			t.Fatalf("dry-run неверно описал отложенный повтор: %s", out)
		}
	})
	t.Run("named and unnamed workers name both causes", func(t *testing.T) {
		c := newConfig()
		a, b := worker("/tmp/worker-A", 100<<20), worker("/tmp/worker-B", 100<<20)
		st := &policy.UserState{Alerts: map[string]*policy.AlertState{
			policy.EntryKey(&a): {LastTarget: target.Name, LastSent: now.Add(-5 * time.Minute), LastBytes: 100 << 20},
		}}
		out := printPlan(t, &c, []policy.Group{{Items: []policy.Item{a}}, {Items: []policy.Item{b}}}, st)
		if !strings.Contains(out, "названные: повтор") || !strings.Contains(out, "не названные: строка без действия") ||
			strings.Count(out, "без действия") != 1 {
			t.Fatalf("dry-run не различил причины отложенных строк: %s", out)
		}
	})
	t.Run("unnamed worker beside ladder repeat is not said to be known", func(t *testing.T) {
		c := newConfig()
		item := worker("/tmp/worker-A", 100<<20)
		ordinary := policy.Item{Entry: record.Entry{Path: "/tmp/ordinary", Born: now.Add(-time.Hour), Bytes: 1 << 30}, Class: policy.ClassNonAgent}
		key := policy.EntryKey(&ordinary)
		st := &policy.UserState{Alerts: map[string]*policy.AlertState{
			key: {First: target.Pid, Sent: c.Escalation.After, LastTarget: target.Name, LastSent: now.Add(-5 * time.Minute)},
		}}
		out := printPlan(t, &c, []policy.Group{{Items: []policy.Item{ordinary}}, {Items: []policy.Item{item}}}, st)
		if !strings.Contains(out, "строки лестницы уже получали") ||
			!strings.Contains(out, "живые задания: не названные: строка без действия") || strings.Contains(out, "уже получал(а) эти записи") {
			t.Fatalf("dry-run неверно разделил причины лестницы и worker: %s", out)
		}
	})
}

func TestTmpRoundAndReportHonorUserTmpfiles(t *testing.T) {
	a, logs := quietObservedApp(t)
	a.log = slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	a.out = &bytes.Buffer{}
	a.uid = os.Getuid()
	a.procDir = t.TempDir()
	stat, err := proc.ReadStat("/proc", os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	a.reg = session.Registry{Dir: filepath.Join(t.TempDir(), "sessions"), ProcRoot: "/proc"}
	if err := os.MkdirAll(a.reg.Dir, 0o700); err != nil {
		t.Fatal(err)
	}
	info, err := json.Marshal(session.Info{Pid: os.Getpid(), ProcStart: stat.Start, Name: "lead", SocketPath: "@tmp-config-test"})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(a.reg.Dir, fmt.Sprint(os.Getpid())+".json"), info, 0o600); err != nil {
		t.Fatal(err)
	}

	configDir := filepath.Join(a.home, ".config", "user-tmpfiles.d")
	if err := os.MkdirAll(configDir, 0o700); err != nil {
		t.Fatal(err)
	}
	content := "# rules\n\nd! /tmp/from-d 0700 - - - -\nD /tmp/from-D 0700 - - - -\nv /tmp/from-v 0700 - - - -\nq /tmp/from-q 0700 - - - -\nQ /tmp/from-Q 0700 - - - -\nL+ /tmp/from-link - - - - /tmp/from-d\nd /tmp/%h/from-spec 0700 - - - -\nd relative-path 0700 - - - -\nd \"/tmp/from-quoted\" 0700 - - - -\n\nd /tmp/from-arg-quote 0700 - - - \"arg\n\nd /tmp/from-arg-escape 0700 - - - \\q\n"
	confPath := filepath.Join(configDir, "custom.conf")
	if err := os.WriteFile(confPath, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	// Сводки сравниваются целиком, а возраст в них — от часов прохода: часы прохода фиксированы.
	a.now = func() time.Time { return now }
	paths := []string{"/tmp/from-d", "/tmp/from-D", "/tmp/from-v", "/tmp/from-q", "/tmp/from-Q",
		"/tmp/from-link", "/tmp/%h/from-spec", "relative-path", "/var/tmp/outside", "/tmp/from-quoted", "/tmp/from-arg-quote", "/tmp/from-arg-escape", "/tmp/neighbor", "/tmp/from-d2"}
	entries := make([]record.Entry, 0, len(paths))
	for _, path := range paths {
		entries = append(entries, record.Entry{Path: path, Born: now.Add(-time.Hour), Bytes: 20 << 20})
	}
	run, track := t.TempDir(), t.TempDir()
	stateBytes, err := json.Marshal(record.State{Updated: now, Entries: entries})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(run, record.StateFile), stateBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(track, record.StateFile), stateBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(track, record.OwnersFile), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := policy.Default(a.home)
	cfg.RunDir, cfg.TrackDir, cfg.Lead = run, track, "lead"
	cfg.Policy.MinEntry, cfg.Policy.MinOwner, cfg.Policy.BudgetGBM, cfg.Policy.MaxListed = 1, 1, 0.01, 25
	if err := a.tmpRound(&cfg, true); err != nil {
		t.Fatal(err)
	}
	hasPath := func(output, path string) bool { return strings.Contains(output, path+" —") }
	summary := a.out.(*bytes.Buffer).String()
	for _, path := range []string{"/tmp/from-d", "/tmp/from-D", "/tmp/from-v", "/tmp/from-q", "/tmp/from-Q", "/tmp/from-quoted", "/tmp/from-arg-quote", "/tmp/from-arg-escape"} {
		if hasPath(summary, path) {
			t.Errorf("путь из правила каталога попал в сводку: %s\n%s", path, summary)
		}
	}
	for _, path := range []string{"/tmp/from-link", "/tmp/%h/from-spec", "relative-path", "/tmp/neighbor", "/tmp/from-d2"} {
		if !hasPath(summary, path) {
			t.Errorf("путь не из применимого правила отсутствует в сводке: %s", path)
		}
	}
	if hasPath(summary, "/var/tmp/outside") {
		t.Errorf("путь вне настроенных корней попал в сводку: %s", summary)
	}

	a.out = &bytes.Buffer{}
	if err := a.tmpReport(&cfg, 0); err != nil {
		t.Fatal(err)
	}
	reportText := a.out.(*bytes.Buffer).String()
	if !strings.Contains(reportText, "живых 6 ") {
		t.Fatalf("tmp report должен учитывать шесть записей трекера без правила каталога: %s", reportText)
	}
	a.out = &bytes.Buffer{}
	if err := a.tmpSendTest(&cfg, "lead", true); err != nil {
		t.Fatal(err)
	}
	sendTestText := a.out.(*bytes.Buffer).String()
	if strings.Contains(sendTestText, "/tmp/from-d —") || !strings.Contains(sendTestText, "/tmp/from-d2 —") {
		t.Fatalf("tmp send-test не применил user-tmpfiles.d: %s", sendTestText)
	}

	if !strings.Contains(logs.String(), `reason="спецификатор %"`) || !strings.Contains(logs.String(), `text="d /tmp/%h/from-spec 0700 - - - -"`) ||
		!strings.Contains(logs.String(), `reason="путь не абсолютный"`) || !strings.Contains(logs.String(), `text="d relative-path 0700 - - - -"`) {
		t.Fatalf("пропуск спецификатора не записан с причиной и строкой: %s", logs.String())
	}

	// d /tmp — корень сводки: строка пропускается, сводка та же, что без правил.
	summaryWith := func(conf string) string {
		t.Helper()
		if err := os.WriteFile(confPath, []byte(conf), 0o600); err != nil {
			t.Fatal(err)
		}
		a.out = &bytes.Buffer{}
		if err := a.tmpRound(&cfg, true); err != nil {
			t.Fatal(err)
		}
		return a.out.(*bytes.Buffer).String()
	}
	baseline := summaryWith("")
	logs.Reset()
	rootSummary := summaryWith("d /tmp 0700 - - - -\n")
	if rootSummary != baseline {
		t.Errorf("правило d /tmp изменило сводку:\n%s\nбез правил:\n%s", rootSummary, baseline)
	}
	if !strings.Contains(baseline, "/tmp/") {
		t.Fatalf("сводка без правил пуста — проверка корня ничего не доказывает:\n%s", baseline)
	}
	if !strings.Contains(logs.String(), `reason="корень сводки tmp"`) {
		t.Errorf("пропуск d /tmp без причины в журнале: %s", logs.String())
	}
}

// Запись без born исключается с WARN, остальные записи снимка остаются (tmp-measure-after-cleanup).
func TestTmpSnapshotDropsEntryWithoutBornWithWarn(t *testing.T) {
	a, log := quietObservedApp(t)
	run, track := t.TempDir(), t.TempDir()
	now := time.Now()
	b, _ := json.Marshal(record.State{Updated: now, Entries: []record.Entry{
		{Path: "/tmp/noborn", Bytes: 10},
		{Path: "/tmp/ok", Bytes: 20, Born: now.Add(-time.Hour)},
	}})
	if err := os.WriteFile(filepath.Join(run, record.StateFile), b, 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := a.snapshot(&policy.Config{RunDir: run, TrackDir: track})
	if err != nil {
		t.Fatal(err)
	}
	if len(s.Entries) != 1 || s.Entries[0].Path != "/tmp/ok" {
		t.Fatalf("записи снимка: %+v", s.Entries)
	}
	if out := log.String(); !strings.Contains(out, "level=WARN") || !strings.Contains(out, "/tmp/noborn") {
		t.Fatalf("ожидался WARN о записи без born: %s", out)
	}
}

func TestTmpSnapshotDecodesOnlyNewestMtimeCopy(t *testing.T) {
	a, _ := quietObservedApp(t)
	run, track := t.TempDir(), t.TempDir()
	runPath, diskPath := filepath.Join(run, record.StateFile), filepath.Join(track, record.StateFile)
	updated := time.Now().Truncate(time.Second)
	writeState := func(path, entry string, stateTime, mtime time.Time) {
		t.Helper()
		state := record.State{Updated: stateTime, Entries: []record.Entry{{Path: entry, Bytes: 42, Born: stateTime.Add(-time.Hour)}}}
		b, err := json.Marshal(state)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, b, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, mtime, mtime); err != nil {
			t.Fatal(err)
		}
	}
	writeState(runPath, "/tmp/run-generation", updated, updated)
	// save пишет на диск позже, но Updated у двух копий одного поколения совпадает.
	writeState(diskPath, "/tmp/disk-copy", updated, updated.Add(5*time.Second))
	got, err := a.snapshot(&policy.Config{RunDir: run, TrackDir: track})
	if err != nil || len(got.Entries) != 1 || got.Entries[0].Path != "/tmp/run-generation" {
		t.Fatalf("snapshot from fresh /run copy = %+v, %v", got, err)
	}
	if err := os.WriteFile(diskPath, []byte("must not decode"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(diskPath, updated.Add(5*time.Second), updated.Add(5*time.Second)); err != nil {
		t.Fatal(err)
	}
	got, err = a.snapshot(&policy.Config{RunDir: run, TrackDir: track})
	if err != nil || len(got.Entries) != 1 || got.Entries[0].Path != "/tmp/run-generation" {
		t.Fatalf("bad unselected disk copy changed result = %+v, %v", got, err)
	}
	// В допуске 29 секунд берём /run, за допуском 31 секунда выбираем диск.
	diskUpdated := updated.Add(29 * time.Second)
	writeState(diskPath, "/tmp/disk-29s", diskUpdated, diskUpdated)
	got, err = a.snapshot(&policy.Config{RunDir: run, TrackDir: track})
	if err != nil || len(got.Entries) != 1 || got.Entries[0].Path != "/tmp/run-generation" {
		t.Fatalf("snapshot with disk mtime +29s = %+v, %v", got, err)
	}
	diskUpdated = updated.Add(31 * time.Second)
	writeState(diskPath, "/tmp/disk-31s", diskUpdated, diskUpdated)
	got, err = a.snapshot(&policy.Config{RunDir: run, TrackDir: track})
	if err != nil || len(got.Entries) != 1 || got.Entries[0].Path != "/tmp/disk-31s" {
		t.Fatalf("snapshot with disk mtime +31s = %+v, %v", got, err)
	}
	if err := os.Remove(runPath); err != nil {
		t.Fatal(err)
	}
	got, err = a.snapshot(&policy.Config{RunDir: run, TrackDir: track})
	if err != nil || len(got.Entries) != 1 || got.Entries[0].Path != "/tmp/disk-31s" {
		t.Fatalf("snapshot from disk fallback = %+v, %v", got, err)
	}
}

func TestRevTmpMemorySnapshotMatchesFile(t *testing.T) {
	runDir, diskDir := t.TempDir(), t.TempDir()
	now := time.Now()
	fileState := record.State{Updated: now.Add(-time.Minute), Roots: []string{"/tmp"}, Entries: []record.Entry{
		{Path: "/tmp/a", Born: now.Add(-time.Hour), Owner: &record.Owner{Proc: record.Proc{Pid: 4, Args: "file"}, Chain: []record.Link{}}},
		{Path: "/tmp/noborn"},
	}}
	raw, err := json.Marshal(fileState)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(runDir, record.StateFile), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(diskDir, record.StateFile), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	expected, err := record.ReadState(filepath.Join(runDir, record.StateFile))
	if err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	a := &app{log: slog.New(slog.NewTextHandler(&logs, nil))}
	track.PublishSnapshot(runDir, &record.State{Updated: now, Roots: []string{"/tmp"}, Entries: []record.Entry{
		{Path: "/tmp/a", Born: now.Add(-time.Hour), Owner: &record.Owner{Proc: record.Proc{Pid: 4, Args: "file"}, Chain: []record.Link{}}},
		{Path: "/tmp/noborn"},
	}})
	got, err := a.snapshot(&policy.Config{RunDir: runDir, TrackDir: diskDir})
	if err != nil {
		t.Fatal(err)
	}
	expected.Updated = got.Updated // наблюдатель получает поколение новее файлового снимка
	wantJSON, _ := json.Marshal(expected)
	gotJSON, _ := json.Marshal(got)
	if !reflect.DeepEqual(gotJSON, wantJSON) {
		t.Fatalf("memory observer differs from file:\n got %s\nwant %s", gotJSON, wantJSON)
	}
	if !strings.Contains(logs.String(), "/tmp/noborn") {
		t.Fatalf("missing no-born warning: %s", logs.String())
	}
}

func TestTmpRejectsEmptyMemorySnapshot(t *testing.T) {
	runDir := t.TempDir()
	track.PublishSnapshot(runDir, &record.State{})
	a := &app{log: slog.New(slog.DiscardHandler)}
	if _, err := a.snapshot(&policy.Config{RunDir: runDir, TrackDir: t.TempDir()}); err == nil {
		t.Fatal("empty in-memory snapshot accepted")
	}
}

func TestTmpReadsNewestMemorySnapshot(t *testing.T) {
	runDir, trackDir := t.TempDir(), t.TempDir()
	now := time.Now()
	fileBytes, err := json.Marshal(record.State{Updated: now, Entries: []record.Entry{{Path: "/tmp/file-copy", Born: now}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(runDir, record.StateFile), fileBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	track.PublishSnapshot(runDir, &record.State{Updated: now.Add(time.Minute), Entries: []record.Entry{{Path: "/tmp/memory-copy", Born: now}}})
	a := &app{log: slog.New(slog.DiscardHandler)}
	got, err := a.snapshot(&policy.Config{RunDir: runDir, TrackDir: trackDir})
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Entries) != 1 || got.Entries[0].Path != "/tmp/memory-copy" {
		t.Fatalf("snapshot = %+v", got.Entries)
	}
}
