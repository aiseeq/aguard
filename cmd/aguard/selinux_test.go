package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/cpuwatch"
	"github.com/aiseeq/aguard/internal/policy"
	"github.com/aiseeq/aguard/internal/selinux"
	"github.com/aiseeq/aguard/internal/testutil"
	"github.com/aiseeq/akit/v2/proc"
	"github.com/aiseeq/akit/v2/session"
)

const (
	selinuxAgents   = "/user.slice/user-1000.slice/user@1000.service/agents.slice/"
	selinuxSession  = "agent-demo-master-90.scope"
	selinuxFighter1 = "worker-job-job-7.service"
)

// selinuxRig — наблюдатель с подставными журналом, письмами и снятием бойца; процессы и остановка настоящие.
type selinuxRig struct {
	t    *testing.T
	a    *app
	w    *selinuxWatch
	cfg  selinux.Config
	unit string // unit всех процессов

	mu      sync.Mutex
	feed    *io.PipeWriter
	opened  []string // курсоры запусков журнала
	letters []selinuxLetter
	removed []string
	sendErr map[string]error
	seq     int
	done    chan struct{}
}

type selinuxLetter struct{ to, msg string }

func newSelinuxRig(t *testing.T, unit string, change func(*selinux.Config)) *selinuxRig {
	t.Helper()
	a := testSigguardApp(t.TempDir())
	a.uid, a.quietRuntime = os.Getuid(), &quietRuntime{afterBoot: 45 * time.Minute}
	a.sigPause = func(ctx context.Context, _ time.Duration) bool { return ctx.Err() == nil }
	a.sigAlive = func() (map[string]session.Info, error) {
		return map[string]session.Info{
			"lead": {Name: "lead"}, "demo-master": {Name: "demo-master"},
			"machine-master": {Name: "machine-master", SessionID: "d87b1de5-9368-446c-91d4-910b27a264f2"},
		}, nil
	}
	jobs := &cpuwatch.Jobs{Dir: filepath.Join(a.home, "jobs")}
	if err := os.MkdirAll(filepath.Join(jobs.Dir, "job-7"), 0o700); err != nil {
		t.Fatal(err)
	}
	job := `{"id":"job-7","master":"demo-master","unit":"worker-job-job-7"}`
	if err := os.WriteFile(filepath.Join(jobs.Dir, "job-7", "job.json"), []byte(job), 0o600); err != nil {
		t.Fatal(err)
	}
	a.sigJobs = jobs
	r := &selinuxRig{t: t, a: a, w: a.newSelinuxWatch(), cfg: selinux.Default(), unit: unit, sendErr: map[string]error{}, done: make(chan struct{})}
	r.cfg.Lead, r.cfg.Window = "lead", policy.Duration(100*time.Millisecond)
	if change != nil {
		change(&r.cfg)
	}
	r.w.config = func() (selinux.Config, error) { r.mu.Lock(); defer r.mu.Unlock(); return r.cfg, nil }
	r.w.finder.Cgroup = func(pid int) (string, error) {
		if pid == 1 {
			return "/init.scope", nil
		}
		return selinuxAgents + r.unit, nil
	}
	r.w.journal.source = func(_ context.Context, cursor string, _ time.Time) (io.ReadCloser, error) {
		rd, wr := io.Pipe()
		r.mu.Lock()
		r.feed, r.opened = wr, append(r.opened, cursor)
		r.mu.Unlock()
		return rd, nil
	}
	r.w.docker = selinuxDocker{
		list: func(context.Context) ([]selinux.Container, error) { return nil, nil },
		kill: func(_ context.Context, id string) error {
			t.Errorf("остановка контейнера %s", id)
			return nil
		},
		want: func(string) (string, error) { return "", nil },
	}
	r.w.stopFighter = func(_ context.Context, unit string, _ time.Time) error {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.removed = append(r.removed, unit)
		return nil
	}
	r.w.send = func(_ map[string]session.Info, to string, _ bool, msg string) error {
		r.mu.Lock()
		defer r.mu.Unlock()
		if err := r.sendErr[to]; err != nil {
			return err
		}
		r.letters = append(r.letters, selinuxLetter{to, msg})
		return nil
	}
	return r
}

func (r *selinuxRig) start() context.CancelFunc {
	ctx, cancel := context.WithCancel(r.t.Context())
	go func() { defer close(r.done); r.w.run(ctx) }()
	stop := func() { cancel(); <-r.done }
	r.t.Cleanup(stop)
	r.wait("журнал открыт", func() bool { return r.feed != nil })
	return stop
}

func (r *selinuxRig) wait(what string, ok func() bool) {
	r.t.Helper()
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		r.mu.Lock()
		done := ok()
		r.mu.Unlock()
		if done {
			return
		}
	}
	r.t.Fatalf("не дождался: %s; письма %+v, сняты %v", what, r.letters, r.removed)
}

// sent ждёт n писем и убеждается, что лишнее не пришло.
func (r *selinuxRig) sent(n int) []selinuxLetter {
	r.t.Helper()
	r.wait(strconv.Itoa(n)+" писем", func() bool { return len(r.letters) >= n })
	time.Sleep(2 * r.cfg.Window.D())
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.letters) != n {
		r.t.Fatalf("писем %d, ожидалось %d: %+v", len(r.letters), n, r.letters)
	}
	return slices.Clone(r.letters)
}

// sentSeries — письма одной серии бойца job-7: одно, а если боец снят уже после него, то и второе, о снятии. Укладывается
// ли серия в окно первого письма, зависит от скорости машины.
func (r *selinuxRig) sentSeries(removed bool) []selinuxLetter {
	r.t.Helper()
	const stop = "worker stop job-7 --other-master"
	r.wait("письма серии", func() bool {
		return len(r.letters) > 0 && (!removed || strings.Contains(r.letters[len(r.letters)-1].msg, stop))
	})
	time.Sleep(2 * r.cfg.Window.D())
	r.mu.Lock()
	defer r.mu.Unlock()
	last := len(r.letters) - 1
	if last > 1 || last == 1 && !removed {
		r.t.Fatalf("писем %d, боец снят: %v: %+v", len(r.letters), removed, r.letters)
	}
	for i, l := range r.letters {
		if strings.Contains(l.msg, stop) != (removed && i == last) {
			r.t.Errorf("письмо %d из %d, боец снят: %v: %s", i+1, len(r.letters), removed, l.msg)
		}
	}
	return slices.Clone(r.letters)
}

var selinuxPID = regexp.MustCompile(`pid=\d+`)

// record — настоящая запись журнала о программе comm, перенесённая на процесс pid и момент at.
func (r *selinuxRig) record(comm string, pid int, at time.Time) string {
	r.t.Helper()
	f, err := os.Open(filepath.Join("testdata", "selinux-avc.jsonl"))
	if err != nil {
		r.t.Fatal(err)
	}
	defer f.Close()
	for s := bufio.NewScanner(f); s.Scan(); {
		var rec map[string]string
		if err := json.Unmarshal(s.Bytes(), &rec); err != nil {
			r.t.Fatal(err)
		}
		if !strings.Contains(rec["MESSAGE"], `comm="`+comm+`"`) {
			continue
		}
		r.seq++
		rec["MESSAGE"] = selinuxPID.ReplaceAllString(rec["MESSAGE"], "pid="+strconv.Itoa(pid))
		rec["__SEQNUM"], rec["__CURSOR"] = strconv.Itoa(r.seq), "c-"+strconv.Itoa(r.seq)
		stamp := strconv.FormatInt(at.UnixMicro(), 10)
		rec["__REALTIME_TIMESTAMP"], rec["_SOURCE_REALTIME_TIMESTAMP"] = stamp, stamp
		b, err := json.Marshal(rec)
		if err != nil {
			r.t.Fatal(err)
		}
		return string(b) + "\n"
	}
	r.t.Fatalf("в фикстуре нет отказа %s", comm)
	return ""
}

func (r *selinuxRig) write(lines ...string) {
	r.t.Helper()
	r.mu.Lock()
	feed := r.feed
	r.mu.Unlock()
	for _, line := range lines {
		if _, err := io.WriteString(feed, line); err != nil {
			r.t.Fatal(err)
		}
	}
}

func (r *selinuxRig) deny(comm string, pid int) {
	r.t.Helper()
	r.write(r.record(comm, pid, time.Now()))
}

// selinuxCommand ждёт, пока корень команды запустит потомка, и отдаёт обоих.
func selinuxCommand(t *testing.T, root int) (rootStat, child proc.Stat, childPID int) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		st, err := proc.ReadStat("/proc", root)
		if err != nil || st.Sid != root {
			continue
		}
		entries, err := os.ReadDir("/proc")
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			pid, err := strconv.Atoi(e.Name())
			if err != nil || pid == root {
				continue
			}
			if c, err := proc.ReadStat("/proc", pid); err == nil && c.Ppid == root && c.Comm == "sleep" {
				return st, c, pid
			}
		}
	}
	t.Fatalf("команда %d не запустила потомка", root)
	return
}

func selinuxRunning(pid int, start string) bool {
	st, err := proc.ReadStat("/proc", pid)
	return err == nil && st.Start == start && st.State != "Z" && st.State != "X"
}

func has(t *testing.T, msg string, parts ...string) {
	t.Helper()
	for _, p := range parts {
		if !strings.Contains(msg, p) {
			t.Errorf("в письме нет %q:\n%s", p, msg)
		}
	}
}

// k.test: 2006 отказов одной команды сессии — команда остановлена, письмо одно, клиент и соседняя команда живы.
func TestSelinuxAvalancheStopsSessionCommand(t *testing.T) {
	t.Parallel()
	tree := testutil.StartAgentTree(t, "sleep 71; true", "sleep 72; true")
	root, child, pid := selinuxCommand(t, tree.Commands[0])
	next, _, _ := selinuxCommand(t, tree.Commands[1])
	client, err := proc.ReadStat("/proc", tree.Client)
	if err != nil {
		t.Fatal(err)
	}
	r := newSelinuxRig(t, selinuxSession, nil)
	stop := r.start()
	for range 2006 {
		r.deny("k.test", pid)
	}
	l := r.sent(1)[0]
	if l.to != "demo-master" {
		t.Errorf("письмо ушло %s", l.to)
	}
	has(t, l.msg, "k.test", "действие write", `"task"`, "init_t", "сессия demo-master", "sleep 71", "Остановлено", "TaskStop")
	if selinuxRunning(tree.Commands[0], root.Start) || selinuxRunning(pid, child.Start) {
		t.Error("команда или её потомок живы")
	}
	if !selinuxRunning(tree.Client, client.Start) || !selinuxRunning(tree.Commands[1], next.Start) {
		t.Error("остановлен клиент или соседняя команда")
	}
	stop()
	total := int64(0)
	for _, rec := range flushSigguardActivity(t, r.a) {
		if rec.Watcher == "selinux" && rec.Kind == "series" {
			total = max(total, rec.Max)
		}
	}
	if total != 2006 || len(r.letters) != 1 || len(r.removed) != 0 {
		t.Errorf("в учёте отказов %d, писем %d, снято бойцов %d", total, len(r.letters), len(r.removed))
	}
	r.w.finder.Stop("", selinux.Process{PID: tree.Commands[1], Start: next.Start})
}

// rg и wfor у бойца: команда остановлена, боец жив, письмо его мастеру.
func TestSelinuxSingleDenialKeepsFighter(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ comm, action string }{{"rg", "map"}, {"wfor", "watch"}} {
		t.Run(tc.comm, func(t *testing.T) {
			tree := testutil.StartAgentTree(t, "sleep 73; true")
			root, child, pid := selinuxCommand(t, tree.Commands[0])
			client, err := proc.ReadStat("/proc", tree.Client)
			if err != nil {
				t.Fatal(err)
			}
			r := newSelinuxRig(t, selinuxFighter1, nil)
			r.start()
			r.deny(tc.comm, pid)
			l := r.sent(1)[0]
			if l.to != "demo-master" || len(r.removed) != 0 {
				t.Errorf("письмо %s, сняты %v", l.to, r.removed)
			}
			has(t, l.msg, tc.comm, "действие "+tc.action, "боец job-7", "Остановлено", "боец жив")
			if selinuxRunning(tree.Commands[0], root.Start) || selinuxRunning(pid, child.Start) || !selinuxRunning(tree.Client, client.Start) {
				t.Error("команда жива или остановлен клиент бойца")
			}
		})
	}
}

// dbus-broker: системная служба пишет в файл задачи machine-master — только письмо лиду, с названной сессией.
func TestSelinuxSystemServiceOnlyLetter(t *testing.T) {
	t.Parallel()
	r := newSelinuxRig(t, selinuxSession, nil)
	r.w.finder.Cgroup = func(int) (string, error) { return "/system.slice/dbus-broker.service", nil }
	r.w.stop = func(_ string, p selinux.Process, _ ...selinux.Process) selinux.Report {
		t.Errorf("остановка %+v", p)
		return selinux.Report{}
	}
	r.start()
	r.deny("dbus-broker", os.Getpid())
	l := r.sent(1)[0]
	if l.to != "lead" || len(r.removed) != 0 {
		t.Errorf("письмо %s, сняты %v", l.to, r.removed)
	}
	has(t, l.msg, "dbus-broker", "append", "файл сессии machine-master", "Ничего не остановлено", "не из cgroup агентов")
}

// Процесс исчез до обработки или его pid занял процесс моложе отказа: письмо лиду, никто не остановлен.
func TestSelinuxGoneOrReusedPID(t *testing.T) {
	t.Parallel()
	tree := testutil.StartAgentTree(t, "sleep 74; true")
	root, child, pid := selinuxCommand(t, tree.Commands[0])
	for name, tc := range map[string]struct {
		pid int
		at  time.Time
	}{
		"исчез":            {1 << 30, time.Now()},
		"pid занят другим": {pid, time.Now().Add(-5 * time.Minute)},
	} {
		t.Run(name, func(t *testing.T) {
			r := newSelinuxRig(t, selinuxSession, nil)
			r.w.journal.since = tc.at.Add(-time.Second)
			r.start()
			r.write(r.record("rg", tc.pid, tc.at))
			l := r.sent(1)[0]
			if l.to != "lead" {
				t.Errorf("письмо %s", l.to)
			}
			has(t, l.msg, "Хозяин не найден", "завершился до обработки")
		})
	}
	if !selinuxRunning(tree.Commands[0], root.Start) || !selinuxRunning(pid, child.Start) {
		t.Error("остановлена чужая команда")
	}
}

// Процесс исчез, но цель отказа лежит во временной папке живой сессии: письмо ей (отказ pasta 23.12.2026 14:48).
func TestSelinuxGoneNamesScratchpadSession(t *testing.T) {
	t.Parallel()
	r := newSelinuxRig(t, selinuxSession, nil)
	r.start()
	const number = "295765928301" // sha256 от id machine-master, посчитано отдельно
	record := r.record("pasta", 1<<30, time.Now())
	r.write(strings.Replace(record, "/s/877991833950/", "/s/"+number+"/", 1))
	l := r.sent(1)[0]
	if l.to != "machine-master" {
		t.Errorf("письмо %s", l.to)
	}
	has(t, l.msg, "Хозяин не найден", "файл сессии machine-master", "Ничего не остановлено", "найдите у себя")
}

// Отказы одной программы в папках двух сессий — два письма; исчезнувшая системная служба — письмо лиду.
func TestSelinuxGoneLettersPerSession(t *testing.T) {
	t.Parallel()
	r := newSelinuxRig(t, selinuxSession, nil)
	alive := r.w.a.sigAlive
	r.w.a.sigAlive = func() (map[string]session.Info, error) {
		m, err := alive()
		m["demo-master"] = session.Info{Name: "demo-master", SessionID: "0a1b2c3d-0000-4000-8000-000000000001"}
		return m, err
	}
	r.start()
	for i, number := range []string{"295765928301", "693341847950"} {
		record := r.record("pasta", 1<<30+i, time.Now())
		r.write(strings.Replace(record, "/s/877991833950/", "/s/"+number+"/", 1))
	}
	r.deny("dbus-broker", 1<<30+2)
	var to []string
	for _, l := range r.sent(3) {
		to = append(to, l.to)
	}
	slices.Sort(to)
	if !slices.Equal(to, []string{"demo-master", "lead", "machine-master"}) {
		t.Errorf("письма: %v", to)
	}
}

// Серия бойца: на пороге он снимается целиком, один раз и одним письмом.
func TestSelinuxFighterSeries(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ denials, removed int }{{19, 0}, {20, 1}, {200, 1}} {
		tree := testutil.StartAgentTree(t, "sleep 75; true")
		_, _, pid := selinuxCommand(t, tree.Commands[0])
		r := newSelinuxRig(t, selinuxFighter1, nil)
		r.start()
		for range tc.denials {
			r.deny("k.test", pid)
		}
		r.sentSeries(tc.removed > 0)
		if len(r.removed) != tc.removed {
			t.Errorf("отказов %d: снятий %v", tc.denials, r.removed)
		}
	}
}

// Повтор: команда начата после остановки прежней — боец снят. Две команды разом — один случай, боец жив.
func TestSelinuxFighterRepeat(t *testing.T) {
	t.Parallel()
	r := newSelinuxRig(t, selinuxFighter1, nil)
	r.start()
	both := testutil.StartAgentTree(t, "sleep 76; true", "sleep 77; true")
	_, _, first := selinuxCommand(t, both.Commands[0])
	_, _, second := selinuxCommand(t, both.Commands[1])
	r.deny("rg", first)
	r.sent(1)
	r.deny("rg", second)
	r.sent(2)
	if len(r.removed) != 0 {
		t.Fatalf("боец снят за команды, запущенные разом: %v", r.removed)
	}
	again := testutil.StartAgentTree(t, "sleep 78; true")
	_, _, third := selinuxCommand(t, again.Commands[0])
	r.deny("rg", third)
	l := r.sent(3)[2]
	if !slices.Equal(r.removed, []string{selinuxFighter1}) {
		t.Fatalf("снятия: %v", r.removed)
	}
	has(t, l.msg, "повтор после остановки", "worker stop job-7 --other-master")
}

// Боец не снялся: две попытки и отдельное письмо.
func TestSelinuxFighterNotRemoved(t *testing.T) {
	t.Parallel()
	r := newSelinuxRig(t, selinuxFighter1, nil)
	tries := 0
	r.w.stopFighter = func(context.Context, string, time.Time) error {
		tries++
		r.wait("первое письмо", func() bool { return len(r.letters) > 0 }) // иначе письмо о снятии сольётся с ним
		return errors.New("worker сломан")
	}
	r.start()
	tree := testutil.StartAgentTree(t, "sleep 79; true")
	_, _, pid := selinuxCommand(t, tree.Commands[0])
	for range 30 {
		r.deny("k.test", pid)
	}
	l := r.sent(2)
	if tries != 2 {
		t.Errorf("попыток %d", tries)
	}
	has(t, l[1].msg, "НЕ снят после двух попыток", "worker сломан")
}

// Обрыв журнала: чтение продолжается с курсора, повторно отданные записи не дают ни писем, ни отказов в счёте.
func TestSelinuxJournalRestart(t *testing.T) {
	t.Parallel()
	r := newSelinuxRig(t, selinuxSession, nil)
	stop := r.start()
	old := r.record("rg", 1<<30, time.Now().Add(-time.Hour)) // старше старта демона
	first, second := r.record("rg", 1<<30, time.Now()), r.record("rg", 1<<30, time.Now())
	r.write(old, first, second)
	r.sent(1)
	r.mu.Lock()
	feed := r.feed
	r.mu.Unlock()
	_ = feed.Close()
	r.wait("второй запуск", func() bool { return len(r.opened) == 2 })
	r.write(old, first, second)
	_ = r.feed.CloseWithError(errSigguardCursorSeek)
	r.wait("третий запуск", func() bool { return len(r.opened) == 3 })
	r.write(old, first, second)
	r.deny("wfor", 1<<30+1)
	l := r.sent(2)
	has(t, l[0].msg, "Отказов к этому письму: 2")
	has(t, l[1].msg, "wfor")
	if !slices.Equal(r.opened, []string{"", "c-3", ""}) {
		t.Errorf("курсоры запусков: %q", r.opened)
	}
	stop()
}

// worker-*-command.scope — вся команда бойца в своём unit: он и останавливается, через systemd.
func TestSelinuxCommandScope(t *testing.T) {
	t.Parallel()
	r := newSelinuxRig(t, "worker-7-command.scope", nil)
	var units []string
	r.w.stopUnit = func(_ context.Context, unit string) error { units = append(units, unit); return nil }
	r.w.stop = func(_ string, p selinux.Process, _ ...selinux.Process) selinux.Report {
		t.Errorf("сигнал %+v", p)
		return selinux.Report{}
	}
	r.start()
	r.deny("rg", os.Getpid())
	l := r.sent(1)[0]
	if !slices.Equal(units, []string{"worker-7-command.scope"}) || l.to != "lead" || len(r.removed) != 0 {
		t.Errorf("остановлены unit %v, письмо %s, сняты %v", units, l.to, r.removed)
	}
	has(t, l.msg, "весь unit worker-7-command.scope")
}

// Тишина: команда остановлена сразу, письмо прошло сквозь неё в сокет сессии.
func TestSelinuxPassesQuiet(t *testing.T) {
	t.Parallel()
	r := newSelinuxRig(t, selinuxSession, nil)
	writeQuietState(t, r.a, time.Now().Add(time.Hour))
	got := liveNamed(t, r.a, "demo-master")["demo-master"]
	r.a.sigAlive = nil
	r.w.send = r.a.newSelinuxWatch().send
	tree := testutil.StartAgentTree(t, "sleep 80; true")
	root, _, pid := selinuxCommand(t, tree.Commands[0])
	r.start()
	r.deny("k.test", pid)
	select {
	case msg := <-got:
		has(t, msg, "k.test", "Остановлено")
	case <-time.After(20 * time.Second):
		t.Fatal("письмо в тишину не дошло")
	}
	if selinuxRunning(tree.Commands[0], root.Start) {
		t.Error("команда жива")
	}
}

// Письмо хозяину не дошло — уходит лиду.
func TestSelinuxLetterFallsBackToLead(t *testing.T) {
	t.Parallel()
	r := newSelinuxRig(t, selinuxSession, nil)
	r.sendErr["demo-master"] = errors.New("сокет закрыт")
	tree := testutil.StartAgentTree(t, "sleep 81; true")
	_, _, pid := selinuxCommand(t, tree.Commands[0])
	r.start()
	r.deny("rg", pid)
	l := r.sent(1)[0]
	if l.to != "lead" {
		t.Errorf("письмо %s", l.to)
	}
	has(t, l.msg, "Хозяину demo-master не доставлено")
}

func TestSelinuxModes(t *testing.T) {
	t.Parallel()
	for mode, letters := range map[string]int{selinux.ModeAlert: 1, selinux.ModeLog: 0} {
		tree := testutil.StartAgentTree(t, "sleep 82; true")
		root, _, pid := selinuxCommand(t, tree.Commands[0])
		r := newSelinuxRig(t, selinuxFighter1, func(c *selinux.Config) { c.Mode = mode })
		r.start()
		for range 30 {
			r.deny("k.test", pid)
		}
		l := r.sent(letters)
		if letters > 0 {
			has(t, l[0].msg, "остановка выключена")
		}
		if len(r.removed) != 0 || !selinuxRunning(tree.Commands[0], root.Start) {
			t.Errorf("%s: остановка в режиме без остановок", mode)
		}
		r.w.finder.Stop("", selinux.Process{PID: tree.Commands[0], Start: root.Start})
	}
}

// Задержка от строки в журнале до остановленной команды.
func TestSelinuxStopLatency(t *testing.T) {
	var worst time.Duration
	for range 5 {
		tree := testutil.StartAgentTree(t, "sleep 83; true")
		_, child, pid := selinuxCommand(t, tree.Commands[0])
		r := newSelinuxRig(t, selinuxSession, nil)
		r.start()
		line := r.record("k.test", pid, time.Now())
		begin := time.Now()
		r.write(line)
		frozen := time.Duration(0)
		for {
			st, err := proc.ReadStat("/proc", pid)
			if err != nil || st.Start != child.Start || st.State == "Z" {
				break
			}
			if frozen == 0 && st.State == "T" {
				frozen = time.Since(begin)
			}
			time.Sleep(time.Millisecond)
		}
		took := time.Since(begin)
		t.Logf("до заморозки %s, до завершения %s", frozen, took)
		worst = max(worst, took)
	}
	if worst > 2*time.Second {
		t.Errorf("остановка заняла %s, цель до 2 с", worst)
	}
}

// Строка запуска уходит в письмо SELinux без значений секретов.
func TestSelinuxLetterHidesSecrets(t *testing.T) {
	const value = "vydumano1"
	s := &selinuxSeries{origin: selinux.Origin{Line: "tool bearer " + value + " x"}}
	if got := (&selinuxWatch{}).letter(s).Command; got != "tool bearer [скрыто:token] x" {
		t.Errorf("строка запуска в письме: %q", got)
	}
}

// Отказ по файлу из временной папки сессии: серия своя у каждой сессии, а письмо называет сессию — живую по имени,
// умершую по id, если он есть в пути.
func TestSelinuxScratchpadSession(t *testing.T) {
	const live, dead = "11111111-1111-4111-8111-111111111111", "22222222-2222-4222-8222-222222222222"
	const user, service = "unconfined_u:unconfined_r:container_t:s0", "system_u:system_r:system_dbusd_t:s0"
	tmp := "/home/u/.cache/claude-tmp/claude-1000/"
	alive := map[string]session.Info{"alpha-master": {SessionID: live}, "без-id": {}}
	const upper = "AAAAAAAA-AAAA-4AAA-8AAA-AAAAAAAAAAAA"
	alive["upper-master"] = session.Info{SessionID: upper}
	w := &selinuxWatch{a: &app{home: t.TempDir()}}
	for _, c := range []struct{ name, context, target, key, owner, hint string }{
		{"номер сессии заглавными", user, tmp + "-home-u-git-alpha/" + strings.ToLower(upper) + "/x", strings.ToLower(upper), "upper-master", "файл сессии upper-master"},
		{"номер живой сессии", user, tmp + "s/" + session.ScratchpadNumber(live) + "/scratchpad/x", session.ScratchpadNumber(live), "alpha-master", "файл сессии alpha-master"},
		{"номер умершей", user, tmp + "s/" + session.ScratchpadNumber(dead) + "/x", session.ScratchpadNumber(dead), "", ""},
		{"прежняя раскладка, живая", user, tmp + "-home-u-git-alpha/" + live + "/x", live, "alpha-master", "файл сессии alpha-master"},
		{"прежняя раскладка, умершая", user, tmp + "-home-u-git-alpha/" + dead + "/x", dead, "", "файл сессии " + dead + " проекта -home-u-git-alpha, среди живых её нет"},
		{"удалённая папка", user, tmp + "-home-u-git-alpha/" + dead + " (deleted)", dead, "", "файл сессии " + dead + " проекта -home-u-git-alpha, среди живых её нет"},
		{"системная служба", service, tmp + "s/" + session.ScratchpadNumber(live) + "/x", "", "", "файл сессии alpha-master"},
		{"папка проекта без сессии", user, tmp + "-home-u-git-alpha/x", "", "", ""},
		{"чужой файл", user, "/home/u/x", "", "", ""},
	} {
		d := selinux.Denial{Comm: "cat", SContext: c.context, Target: c.target}
		if got, want := selinuxKey(d, selinux.Origin{Unknown: true}), strings.TrimSpace("без хозяина cat "+c.key); got != want {
			t.Errorf("%s: серия %q, ждали %q", c.name, got, want)
		}
		if got := scratchSession(scratchOwner(d), alive); got != c.owner {
			t.Errorf("%s: хозяин %q, ждали %q", c.name, got, c.owner)
		}
		if got := w.hint(c.target, alive); got != c.hint {
			t.Errorf("%s: подсказка %q, ждали %q", c.name, got, c.hint)
		}
	}
}
