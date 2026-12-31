package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/config"
	"github.com/aiseeq/aguard/internal/policy"
	"github.com/aiseeq/aguard/internal/record"
	"github.com/aiseeq/aguard/internal/tmpexport"
	"github.com/aiseeq/akit/v2/proc"
	"github.com/aiseeq/akit/v2/session"
	"github.com/aiseeq/akit/v2/shellcmd"
)

const pcTestJob = "1201-1000-alpha-task"

// pcBench — сторож с двумя живыми сессиями, alpha-master и lead, и ответом PC из памяти.
type pcBench struct {
	t     *testing.T
	a     *app
	log   *bytes.Buffer
	cfg   config.Config
	now   time.Time
	reply *tmpexport.Reply
	err   error
	asked []*tmpexport.Request
}

func newPCBench(t *testing.T) *pcBench {
	t.Helper()
	a, log := quietObservedApp(t)
	b := &pcBench{t: t, a: a, log: log, cfg: config.Default(a.home), now: time.Now()}
	a.uid = os.Getuid()
	a.projects = filepath.Join(a.home, ".claude", "projects")
	a.workerJobsDir, a.workerUnitsDir = t.TempDir(), t.TempDir()
	a.reg = session.Registry{Dir: t.TempDir(), ProcRoot: "/proc"}
	b.session(os.Getpid(), "alpha-master", "11111111-aaaa", "/home/u/git/alpha")
	b.session(os.Getppid(), "lead", "22222222-bbbb", "/home/u")
	b.cfg.Tmp.PC, b.cfg.Tmp.Lead = "farbox", "lead"
	b.cfg.Tmp.Policy.BudgetGBM = 100
	b.cfg.Cpu.Workers = a.workerJobsDir
	b.reply = &tmpexport.Reply{At: b.now, Snapshot: record.State{Updated: b.now, LastFull: b.now}}
	a.tmpPCAsk = func(_ context.Context, host string, req *tmpexport.Request) (*tmpexport.Reply, error) {
		if host != "farbox" {
			t.Errorf("спросили %q", host)
		}
		b.asked = append(b.asked, req)
		return b.reply, b.err
	}
	if err := os.MkdirAll(a.dir("tmp"), 0o700); err != nil {
		t.Fatal(err)
	}
	return b
}

func (b *pcBench) write(path string, v any) {
	b.t.Helper()
	data, err := json.Marshal(v)
	if err == nil {
		err = os.MkdirAll(filepath.Dir(path), 0o700)
	}
	if err == nil {
		err = os.WriteFile(path, data, 0o600)
	}
	if err != nil {
		b.t.Fatal(err)
	}
}

func (b *pcBench) session(pid int, name, id, cwd string) {
	b.t.Helper()
	stat, err := proc.ReadStat("/proc", pid)
	if err != nil {
		b.t.Fatal(err)
	}
	b.write(filepath.Join(b.a.reg.Dir, strconv.Itoa(pid)+".json"),
		session.Info{Pid: pid, ProcStart: stat.Start, Name: name, SessionID: id, Cwd: cwd, SocketPath: "@pc-test-no-send"})
}

func (b *pcBench) job(id, master string) {
	b.write(filepath.Join(b.a.workerJobsDir, id, "job.json"), map[string]string{"id": id, "master": master, "unit": "worker-" + id})
}

// entry — запись PC размером gb и возрастом age; remote nil — создатель известен, а признаков задачи нет.
func (b *pcBench) entry(path string, gb float64, age time.Duration, remote *record.Remote) {
	b.reply.Snapshot.Entries = append(b.reply.Snapshot.Entries, record.Entry{Path: path, UID: os.Getuid(),
		Born: b.now.Add(-age), Bytes: int64(gb * (1 << 30)),
		// PID живого процесса ноутбука: на PC под этим номером другой процесс, и живым создателя он не делает
		Owner: &record.Owner{Proc: record.Proc{Pid: os.Getpid(), Start: b.start(), Comm: "probe", UID: os.Getuid()}, Remote: remote}})
}

func (b *pcBench) start() string {
	stat, err := proc.ReadStat("/proc", os.Getpid())
	if err != nil {
		b.t.Fatal(err)
	}
	return stat.Start
}

// round — проход в observe; в ответе — тексты сводок этого прохода.
func (b *pcBench) round() string {
	b.t.Helper()
	path := filepath.Join(b.a.dir("tmp"), "pc-last-summaries.txt")
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		b.t.Fatal(err)
	}
	if err := b.a.tmpPCRound(context.Background(), &b.cfg, false); err != nil {
		b.t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		b.t.Fatal(err)
	}
	return string(data)
}

// last — тексты сводок последнего прохода, где они были.
func (b *pcBench) last() string {
	data, err := os.ReadFile(filepath.Join(b.a.dir("tmp"), "pc-last-summaries.txt"))
	if err != nil {
		b.t.Fatal(err)
	}
	return string(data)
}

// pcLetter — текст сводки адресату to; нет такой — пусто.
func pcLetter(texts, to string) string {
	for part := range strings.SplitSeq(texts, "=== ") {
		head, body, _ := strings.Cut(part, "\n")
		if strings.Contains(head, " "+to+",") {
			return body
		}
	}
	return ""
}

func TestTmpPCOwnerSources(t *testing.T) {
	for _, c := range []struct {
		name   string
		remote *record.Remote
		to     string
	}{
		{"WORKER_JOB", &record.Remote{Job: pcTestJob}, "alpha-master"},
		{"подпись scope", &record.Remote{Scope: "worker job " + pcTestJob + " ssh"}, "alpha-master"},
		{"задание главнее сессии", &record.Remote{Job: pcTestJob, SessionID: "22222222-bbbb"}, "alpha-master"},
		{"живая сессия", &record.Remote{SessionID: "11111111-aaaa"}, "alpha-master"},
		{"завершённая сессия", &record.Remote{SessionID: "33333333-cccc"}, "alpha-master"},
		{"неизвестная сессия", &record.Remote{SessionID: "44444444-dddd"}, "lead"},
		{"неизвестное задание", &record.Remote{Job: "1201-1100-gone"}, "lead"},
		{"признаков нет", nil, "lead"},
	} {
		t.Run(c.name, func(t *testing.T) {
			b := newPCBench(t)
			b.job(pcTestJob, "alpha-master")
			if err := os.MkdirAll(filepath.Join(b.a.home, "git", "alpha"), 0o700); err != nil {
				t.Fatal(err)
			}
			b.write(filepath.Join(b.a.projects, "-p", "33333333-cccc.jsonl"), map[string]string{"cwd": filepath.Join(b.a.home, "git", "alpha")})
			b.entry("/tmp/probe-1", 1, 3*time.Hour, c.remote)
			texts := b.round()
			if !strings.Contains(pcLetter(texts, c.to), "/tmp/probe-1") {
				t.Fatalf("письма %s нет: %s\n%s", c.to, texts, b.log)
			}
			if n := strings.Count(texts, "=== "); n != 1 {
				t.Fatalf("писем %d: %s", n, texts)
			}
		})
	}
}

// Два файла по 60 ГБ·мин одного мастера вместе переходят порог 100: хозяин находится до группировки.
func TestTmpPCGroupsByResolvedOwner(t *testing.T) {
	b := newPCBench(t)
	b.job(pcTestJob, "alpha-master")
	b.entry("/tmp/half-1", 1, time.Hour, &record.Remote{Job: pcTestJob})
	b.entry("/tmp/half-2", 1, time.Hour, &record.Remote{SessionID: "11111111-aaaa"})
	b.entry("/tmp/alone", 1, time.Hour, nil)
	texts := b.round()
	got := pcLetter(texts, "alpha-master")
	if !strings.Contains(got, "/tmp/half-1") || !strings.Contains(got, "/tmp/half-2") || strings.Contains(texts, "/tmp/alone") {
		t.Fatalf("сводки: %s", texts)
	}
	if !strings.Contains(got, "ssh farbox 'rm -rf /tmp/half-1'") || strings.Contains(got, "если нет — rm") {
		t.Fatalf("команда уборки не для PC: %s", got)
	}
}

func TestTmpPCBusyEntryIsNotToBeRemoved(t *testing.T) {
	for _, live := range []string{"держит процесс PC", "идёт задание"} {
		t.Run(live, func(t *testing.T) {
			b := newPCBench(t)
			b.job(pcTestJob, "alpha-master")
			b.entry("/tmp/held", 1, 3*time.Hour, &record.Remote{Job: pcTestJob})
			if live == "идёт задание" {
				if err := os.Mkdir(filepath.Join(b.a.workerUnitsDir, "worker-"+pcTestJob+".service"), 0o700); err != nil {
					t.Fatal(err)
				}
			} else {
				b.reply.Holders = map[string]tmpexport.Holder{"/tmp/held": {Pid: 77, Command: "bench"}}
			}
			got := pcLetter(b.round(), "alpha-master")
			if !strings.Contains(got, "не удалять, пока занята") || strings.Contains(got, "rm -rf") || strings.Contains(got, "pid 0") {
				t.Fatalf("занятая запись: %s", got)
			}
		})
	}
}

// Отказ PC и неполный ответ пишутся раз, уход — раз, а ступени переживают отказ.
func TestTmpPCFailureIsReportedOnceAndKeepsAlerts(t *testing.T) {
	b := newPCBench(t)
	b.entry("/tmp/probe-1", 1, 3*time.Hour, &record.Remote{SessionID: "11111111-aaaa"})
	if b.round() == "" {
		t.Fatal("первой сводки нет")
	}
	sent := func() int {
		st, err := b.a.loadTmpPCState()
		if err != nil {
			t.Fatal(err)
		}
		for _, al := range st.Alerts {
			return al.Sent
		}
		return 0
	}
	if sent() != 1 {
		t.Fatalf("ступень %d", sent())
	}
	good := b.reply
	b.err = errors.New("ssh farbox: таймаут 1")
	for range 3 {
		if got := b.round(); got != "" {
			t.Fatalf("сводка без ответа PC: %s", got)
		}
		b.err = errors.New("ssh farbox: таймаут 2") // мелочь в тексте ошибки — та же неполадка
	}
	b.err = nil
	b.reply = &tmpexport.Reply{At: b.now, Snapshot: record.State{Updated: b.now.Add(-time.Hour), LastFull: b.now, Entries: good.Snapshot.Entries}}
	if got := b.round(); got != "" {
		t.Fatalf("сводка по старому снимку: %s", got)
	}
	if sent() != 1 {
		t.Fatalf("ступень после отказа %d", sent())
	}
	b.reply = good
	if b.round() == "" || sent() != 2 {
		t.Fatalf("после восстановления ступень %d", sent())
	}
	log := b.log.String()
	for what, want := range map[string]int{"farbox не ответил": 1, "неполно: снимок старый": 1, "слежение за PC восстановилось": 1} {
		// «was=» при восстановлении называет прошлую неполадку ещё раз, другими словами
		if n := strings.Count(log, what); n != want {
			t.Errorf("%q в журнале %d раз, ожидалось %d:\n%s", what, n, want, log)
		}
	}
}

// По негодному снимку писем нет, ступени целы, а неполадка записана, даже если PC о ней промолчал.
func TestTmpPCUnusableSnapshotKeepsAlerts(t *testing.T) {
	for name, spoil := range map[string]func(*tmpexport.Reply){
		"пустой ответ":        func(r *tmpexport.Reply) { *r = tmpexport.Reply{} },
		"нет времени ответа":  func(r *tmpexport.Reply) { r.At = time.Time{} },
		"старый снимок":       func(r *tmpexport.Reply) { r.Snapshot.Updated = r.At.Add(-time.Hour) },
		"корень без метки":    func(r *tmpexport.Reply) { r.Snapshot.UnmarkedRoots = []string{"/tmp"} },
		"замер не закончился": func(r *tmpexport.Reply) { r.Snapshot.LastFull = time.Time{} },
	} {
		t.Run(name, func(t *testing.T) {
			b := newPCBench(t)
			b.entry("/tmp/probe-1", 1, 3*time.Hour, &record.Remote{SessionID: "11111111-aaaa"})
			if b.round() == "" {
				t.Fatal("первой сводки нет")
			}
			before, err := b.a.loadTmpPCState()
			if err != nil {
				t.Fatal(err)
			}
			bad := *b.reply
			spoil(&bad)
			bad.Snapshot.Entries = nil
			b.reply = &bad
			if got := b.round() + b.round(); got != "" {
				t.Fatalf("сводка по негодному снимку: %s", got)
			}
			after, err := b.a.loadTmpPCState()
			if err != nil {
				t.Fatal(err)
			}
			if len(before.Alerts) != 1 || !reflect.DeepEqual(before.Alerts, after.Alerts) || after.Problem == "" {
				t.Fatalf("ступени: было %+v, стало %+v, неполадка %q", before.Alerts, after.Alerts, after.Problem)
			}
			if n := strings.Count(b.log.String(), "level=WARN"); n != 1 {
				t.Fatalf("предупреждений %d: %s", n, b.log)
			}
		})
	}
}

// Удалённое задание не отдаёт запись мастеру папки: в том же дереве работали и другие.
func TestTmpPCGoneJobDoesNotGuessByFolder(t *testing.T) {
	b := newPCBench(t)
	dir := filepath.Join(b.a.home, "git", "alpha")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	b.entry("/tmp/known", 1, 3*time.Hour, nil)
	b.entry("/tmp/gone", 1, 3*time.Hour, &record.Remote{Job: "1201-1100-gone", Root: dir})
	for i := range b.reply.Snapshot.Entries {
		b.reply.Snapshot.Entries[i].Owner.Proc.Cwd = dir
	}
	texts := b.round()
	if !strings.Contains(pcLetter(texts, "alpha-master"), "/tmp/known") || !strings.Contains(pcLetter(texts, "lead"), "/tmp/gone") ||
		strings.Contains(pcLetter(texts, "alpha-master"), "/tmp/gone") {
		t.Fatalf("сводки: %s", texts)
	}
}

// PC не смог проверить, идёт ли graft merge: письмо велит сначала это узнать, как и на ноутбуке.
func TestTmpPCUnverifiedMergeIsNamed(t *testing.T) {
	b := newPCBench(t)
	b.entry("/tmp/graft-merge-7", 1, 3*time.Hour, nil)
	b.reply.Unverified = map[string]string{"/tmp/graft-merge-7": "метка не читается"}
	if got := b.round(); !strings.Contains(got, "метка не читается") {
		t.Fatalf("сводка молчит о непроверенном merge: %s", got)
	}
}

func TestTmpPCCleanupCommandQuotesPath(t *testing.T) {
	b := newPCBench(t)
	b.entry("/tmp/a b'c", 1, 3*time.Hour, nil)
	inner := shellcmd.Quote("rm -rf " + shellcmd.Quote("/tmp/a b'c"))
	if got := b.round(); !strings.Contains(got, "ssh farbox "+inner) {
		t.Fatalf("нет команды %s: %s", inner, got)
	}
}

// Проходы ноутбука и PC идут параллельно на одном app: проверяет -race.
func TestTmpPCRunsAlongsideLaptopRound(t *testing.T) {
	b := newPCBench(t)
	b.cfg.Tmp.RunDir, b.cfg.Tmp.TrackDir = t.TempDir(), t.TempDir()
	b.write(filepath.Join(b.cfg.Tmp.RunDir, record.StateFile), &b.reply.Snapshot)
	b.entry("/tmp/probe-1", 1, 3*time.Hour, &record.Remote{SessionID: "33333333-cccc"})
	b.a.log = slog.New(slog.DiscardHandler)
	var wg sync.WaitGroup
	for range 3 {
		wg.Go(func() {
			if err := b.a.tmpPCRound(context.Background(), &b.cfg, false); err != nil {
				t.Error(err)
			}
		})
		wg.Go(func() {
			if err := b.a.tmpRoundContext(context.Background(), &b.cfg.Tmp, false); err != nil {
				t.Error(err)
			}
		})
		wg.Wait()
	}
}

func TestTmpPCVarTmpSeedsThenNamesOnce(t *testing.T) {
	b := newPCBench(t)
	old := tmpexport.VarKey{Path: "/var/tmp/old", Ino: 1}
	fresh := tmpexport.VarKey{Path: "/var/tmp/fresh", Ino: 2}
	set := func(keys ...tmpexport.VarKey) {
		v := &tmpexport.VarTmp{Present: keys, Eligible: keys}
		for _, k := range keys {
			v.Entries = append(v.Entries, tmpexport.VarEntry{LastModified: b.now.Add(-200 * time.Hour),
				Entry: record.Entry{Path: k.Path, UID: os.Getuid(), Ino: k.Ino, Born: b.now.Add(-200 * time.Hour), Bytes: 1 << 30}})
		}
		b.reply.VarTmp = v
	}
	clock := b.now
	b.a.now = func() time.Time { return clock }
	next := func(d time.Duration) string {
		clock = clock.Add(d)
		b.reply.At, b.reply.Snapshot.Updated = clock, clock
		return b.round()
	}
	set(old)
	if got := next(0); got != "" || !b.asked[0].VarTmp {
		t.Fatalf("засев назвал старое: %s", got)
	}
	set(old, fresh)
	if got := next(time.Hour); got != "" || b.asked[1].VarTmp {
		t.Fatalf("обход раньше суток: %s", got)
	}
	if got := pcLetter(next(25*time.Hour), "lead"); !strings.Contains(got, "/var/tmp/fresh") || strings.Contains(got, "/var/tmp/old") {
		t.Fatalf("после засева: %s", got)
	}
	if got := pcLetter(b.last(), "lead"); strings.Contains(got, "перенести из /tmp") {
		t.Fatalf("совет про /tmp у записи на диске: %s", got)
	}
	b.cfg.Tmp.Mode = policy.ModeAlert // сокет сессии ненастоящий: письмо не уходит, и обход повторяется, не дожидаясь суток
	next(25 * time.Hour)
	if next(5 * time.Minute); !b.asked[len(b.asked)-1].VarTmp {
		t.Fatal("недоставленное не идёт на повтор")
	}
}

func TestTmpPCCleansOnlyInAlert(t *testing.T) {
	b := newPCBench(t)
	b.round()
	b.cfg.Tmp.Mode = policy.ModeAlert
	b.round()
	if err := b.a.tmpPCRound(context.Background(), &b.cfg, true); err != nil {
		t.Fatal(err)
	}
	if b.asked[0].Clean || !b.asked[1].Clean || b.asked[2].Clean {
		t.Fatalf("чистка: observe %v, alert %v, пробный проход %v", b.asked[0].Clean, b.asked[1].Clean, b.asked[2].Clean)
	}
	b.cfg.Tmp.PC = ""
	b.round()
	if len(b.asked) != 3 {
		t.Fatal("PC не задан, а его спросили")
	}
}

// Сессию продолжили из другой папки: папку даёт последний изменённый транскрипт, где бы в нём ни стояла запись с cwd.
func TestTmpPCTranscriptCwd(t *testing.T) {
	const id = "33333333-cccc"
	projects := t.TempDir()
	older, newer := filepath.Join(projects, "-a", id+".jsonl"), filepath.Join(projects, "-b", id+".jsonl")
	cpuWrite(t, older, `{"cwd":"/old"}`+"\n")
	cpuWrite(t, newer, strings.Repeat("{}\n", 60)+`{"cwd":"/new"}`+"\n")
	past := time.Now().Add(-time.Hour)
	if err := os.Chtimes(older, past, past); err != nil {
		t.Fatal(err)
	}
	for asked, want := range map[string]string{id: "/new", "44444444-dddd": "", "*": "", "": ""} {
		if got, err := transcriptCwd(projects, asked); err != nil || got != want {
			t.Errorf("%q: %q, %v, ждали %q", asked, got, err, want)
		}
	}
}
