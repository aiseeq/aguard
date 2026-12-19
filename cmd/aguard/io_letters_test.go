package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/ioroute"
	"github.com/aiseeq/aguard/internal/iowatch"
	"github.com/aiseeq/akit/v2/proc"
	"github.com/aiseeq/akit/v2/session"
)

// testIOService — служба io теста: при уборке её контекст отменяется, а начатые письма дописываются до того, как
// TempDir удаляет папку состояния (иначе письмо в io/letters роняет уборку теста под нагрузкой).
func testIOService(t *testing.T, a *app) *ioService {
	t.Helper()
	s, _ := newCancelableTestIOService(t, a)
	return s
}

func newCancelableTestIOService(t *testing.T, a *app) (*ioService, context.CancelFunc) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	s := newIOService(ctx, a)
	t.Cleanup(func() {
		cancel()
		s.leadLetters.pending.Wait()
		s.letters.Wait()
	})
	return s, cancel
}

func newLetterTestService(t *testing.T, a *app) (*ioService, context.CancelFunc) {
	t.Helper()
	cfg, err := a.config()
	if err != nil {
		t.Fatal(err)
	}
	s, cancel := newCancelableTestIOService(t, a)
	s.cfg = cfg.IO
	s.setRoute(cfg.IO)
	return s, cancel
}

func letterTestApp(t *testing.T) (*app, *ticketTestLogBuffer) {
	t.Helper()
	a, _ := testIOApp(t)
	var log ticketTestLogBuffer
	a.log = slog.New(slog.NewTextHandler(&log, nil))
	writeIOFile(t, a.cfgPath, "lead = \"lead\"\nsend_auth = false\n[io]\nmode = \"alert\"\nday_start_hour = 0\n")
	a.reg = session.Registry{Dir: t.TempDir(), ProcRoot: "/proc"}
	return a, &log
}

func stopLetterTestService(s *ioService, cancel context.CancelFunc, now time.Time) {
	cancel() // тот же путь отмены контекста, что и у SIGTERM
	ticketsDone := make(chan struct{})
	close(ticketsDone)
	s.shutdown(ticketsDone, now)
}

func letterFiles(t *testing.T, a *app) []string {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(a.dir("io"), "letters", "*.json"))
	if err != nil {
		t.Fatal(err)
	}
	return paths
}

func awaitIOTestLetter(t *testing.T, receiver <-chan string, text string) {
	t.Helper()
	select {
	case msg := <-receiver:
		if !strings.Contains(msg, text) {
			t.Fatalf("письмо без %q: %q", text, msg)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("письмо %q не пришло", text)
	}
}

func noIOTestLetter(t *testing.T, receiver <-chan string) {
	t.Helper()
	select {
	case msg := <-receiver:
		t.Fatalf("лишнее письмо: %q", msg)
	case <-time.After(50 * time.Millisecond):
	}
}

// Письмо лиду ждёт конца паузы, SIGTERM, загрузка: письмо уходит ровно один раз и только после паузы.
func TestIOLeadLetterPauseAcrossStop(t *testing.T) {
	t.Run("машинный случай", func(t *testing.T) {
		testLeadLetterPauseAcrossStop(t, func(at time.Time) iowatch.Case {
			c := alertCase(at, 12000)
			c.Culprits = nil
			return c
		})
	})
	t.Run("фриз пользователя", func(t *testing.T) {
		testLeadLetterPauseAcrossStop(t, func(at time.Time) iowatch.Case {
			return iowatch.Case{Start: at, End: at, DurMS: 3000, UserFreeze: &iowatch.UserFreeze{Sources: []iowatch.UserFreezeSource{{Kind: "kwin", At: at}}}}
		})
	})
}

func testLeadLetterPauseAcrossStop(t *testing.T, newCase func(time.Time) iowatch.Case) {
	t.Helper()
	a, _ := letterTestApp(t)
	lead := liveNamed(t, a, "lead")["lead"]
	s, cancel := newLetterTestService(t, a)
	now := time.Now()
	first, second := newCase(now.Add(-66*time.Minute)), newCase(now.Add(-16*time.Minute))
	route := func(c iowatch.Case) {
		s.cases = append(s.cases, c)
		s.routeReadyMachineCases(c.End.Add(userFreezeOverlapWindow))
		s.routeReadyUserFreezes(c.End.Add(userFreezeOverlapWindow))
	}
	route(first)
	awaitIOTestLetter(t, lead, "хозяина виновника нет")
	route(second)
	if got := s.cases[1]; !got.AlertRouted && (got.UserFreeze == nil || !got.UserFreeze.Routed) || s.route.Pending() != 1 {
		t.Fatal("второй случай должен ждать конца паузы")
	}
	due := first.End.Add(s.cfg.AlertEvery.D())
	stopped := due.Add(-time.Minute)
	s.cover.Mark(stopped, s.cfg.Mode)
	stopLetterTestService(s, cancel, stopped)
	noIOTestLetter(t, lead)

	after, cancelAfter := newLetterTestService(t, a)
	after.load()
	after.act(after.route.Tick(due.Add(-time.Nanosecond)))
	noIOTestLetter(t, lead)
	// В простой пауза кончилась, и к запуску окно серии тоже истекло.
	after.cover.Mark(now, after.cfg.Mode)
	after.act(after.route.Tick(now))
	awaitIOTestLetter(t, lead, "после паузы писем")
	stopLetterTestService(after, cancelAfter, now)

	again, cancelAgain := newLetterTestService(t, a)
	again.load()
	again.act(again.route.Tick(now.Add(time.Second)))
	stopLetterTestService(again, cancelAgain, now.Add(time.Second))
	noIOTestLetter(t, lead)
}

func TestIOLeadLetterOfflineAcrossStop(t *testing.T) {
	a, log := letterTestApp(t)
	s, cancel := newLetterTestService(t, a)
	at := time.Now().Add(-time.Minute)
	s.cases = []iowatch.Case{{Start: at, End: at, DurMS: 3000, UserFreeze: &iowatch.UserFreeze{}}}
	s.routeReadyUserFreezes(time.Now())
	s.letters.Wait()
	if !strings.Contains(log.String(), "сессии lead нет") {
		t.Fatalf("нет отказа доставки: %s", log.String())
	}
	stopLetterTestService(s, cancel, time.Now())
	if got := len(letterFiles(t, a)); got != 1 {
		t.Fatalf("после отказа и остановки файлов %d, нужно 1", got)
	}

	lead := liveNamed(t, a, "lead")["lead"]
	after, cancelAfter := newLetterTestService(t, a)
	after.load()
	awaitIOTestLetter(t, lead, "фриз пользователя")
	stopLetterTestService(after, cancelAfter, time.Now())
	if got := len(letterFiles(t, a)); got != 0 {
		t.Fatalf("после доставки осталось файлов: %d", got)
	}
	again, cancelAgain := newLetterTestService(t, a)
	again.load()
	stopLetterTestService(again, cancelAgain, time.Now())
	noIOTestLetter(t, lead)
}

func TestIOLeadLetterExpiredOnLoad(t *testing.T) {
	a, log := letterTestApp(t)
	lead := liveNamed(t, a, "lead")["lead"]
	writeIOFile(t, filepath.Join(a.dir("io"), "letters", "old.json"),
		`{"to":"lead","why":"без хозяина","message":"фриз вчера","at":"2000-01-01T00:00:00Z"}`)
	s, cancel := newLetterTestService(t, a)
	s.load()
	stopLetterTestService(s, cancel, time.Now())
	noIOTestLetter(t, lead)
	if got := len(letterFiles(t, a)); got != 0 || !strings.Contains(log.String(), "письмо о давнем фризе") {
		t.Fatalf("просроченное письмо: файлов %d, журнал %s", got, log.String())
	}
}

func TestIOLeadLetterStopDuringSend(t *testing.T) {
	a, _ := letterTestApp(t)
	s, cancel := newLetterTestService(t, a)
	socket := filepath.Join(t.TempDir(), "lead.sock")
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: socket, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	if err := listener.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	pid := os.Getpid()
	stat, err := proc.ReadStat("/proc", pid)
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(session.Info{Pid: pid, ProcStart: stat.Start, Name: "lead", SocketPath: socket})
	if err != nil {
		t.Fatal(err)
	}
	writeIOFile(t, filepath.Join(a.reg.Dir, strconv.Itoa(pid)+".json"), string(data))
	now := time.Now()
	s.sendLeadLetter(s.cfg, ioroute.WhyAfter, strings.Repeat("фриз", 1<<18), 0, now) // больше буфера сокета: отправка стоит
	conn, err := listener.AcceptUnix()
	if err != nil {
		t.Fatal(err)
	}
	during := len(letterFiles(t, a))
	cancel()
	if err := conn.Close(); err != nil { // полный кадр не прочитан, отправка завершится отказом
		t.Fatal(err)
	}
	stopLetterTestService(s, cancel, now)
	if after := len(letterFiles(t, a)); during != 1 || after != 1 {
		t.Fatalf("файлов в момент отправки %d, после отмены %d, нужно по 1", during, after)
	}
}

func TestIOLeadLetterRetriesAfterQuiet(t *testing.T) {
	a, log := letterTestApp(t)
	lead := liveNamed(t, a, "lead")["lead"]
	s, cancel := newLetterTestService(t, a)
	s.leadLetters.retryAfter = 100 * time.Millisecond
	quiet, err := json.Marshal(quietState{Until: time.Now().Add(time.Hour), Why: "test"})
	if err != nil {
		t.Fatal(err)
	}
	writeIOFile(t, a.quietPath(), string(quiet))
	s.sendLeadLetter(s.cfg, ioroute.WhyNoOwner, "фриз после тишины", 3000, time.Now())
	s.letters.Wait()
	if got := len(letterFiles(t, a)); got != 1 || !strings.Contains(log.String(), "не отправил") {
		t.Fatalf("тишина не отложила письмо: файлов %d, журнал %s", got, log.String())
	}
	if err := os.Remove(a.quietPath()); err != nil {
		t.Fatal(err)
	}
	awaitIOTestLetter(t, lead, "фриз после тишины")
	stopLetterTestService(s, cancel, time.Now())
	if got := len(letterFiles(t, a)); got != 0 {
		t.Fatalf("после повтора осталось файлов: %d", got)
	}
	noIOTestLetter(t, lead)
}

func TestIOLeadLetterLimitAndLogMode(t *testing.T) {
	a, log := letterTestApp(t)
	s, cancel := newLetterTestService(t, a)
	logCfg := s.cfg
	logCfg.Mode = iowatch.ModeLog
	s.sendLeadLetter(logCfg, ioroute.WhyNoOwner, "пробное письмо", 3000, time.Now())
	s.letters.Wait()
	if _, err := os.Stat(filepath.Join(a.dir("io"), "letters")); !os.IsNotExist(err) || !strings.Contains(log.String(), "написал бы") {
		t.Fatalf("письмо в log: stat %v, журнал %s", err, log.String())
	}

	for range ioTicketRetryMax + 1 {
		s.sendLeadLetter(s.cfg, ioroute.WhyNoOwner, "фриз", 3000, time.Now())
	}
	stopLetterTestService(s, cancel, time.Now())
	if got := len(letterFiles(t, a)); got != ioTicketRetryMax || !strings.Contains(log.String(), "level=WARN msg=\"aguard io: писем в ожидании больше предела") {
		t.Fatalf("предел писем: файлов %d, журнал %s", got, log.String())
	}
}

// Обрыв на первой же доставке не держит на диске больше предела: он действует до прохода по загруженной очереди.
func TestIOTicketQueueLimitedOnLoad(t *testing.T) {
	a, _ := letterTestApp(t)
	tickets := &ioTicketer{a: a, dir: filepath.Join(a.dir("io"), "tickets"), queue: make(chan ioTicketJob)}
	for range ioTicketRetryMax + 3 {
		tickets.save(&ioTicketJob{class: "fs", cases: []ioroute.Case{{}}, tk: "/nonexistent/tk", lead: "lead"})
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	tickets.run(ctx)
	got, err := filepath.Glob(filepath.Join(tickets.dir, "*.json"))
	if err != nil || len(got) != ioTicketRetryMax {
		t.Fatalf("файлов %d, ждали %d: %v", len(got), ioTicketRetryMax, err)
	}
}

// Файл письма не записался — письмо всё равно уходит.
func TestIOLeadLetterSentWhenFileFails(t *testing.T) {
	a, log := letterTestApp(t)
	lead := liveNamed(t, a, "lead")["lead"]
	s, cancel := newLetterTestService(t, a)
	if err := os.MkdirAll(a.dir("io"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(a.dir("io"), "letters"), []byte("не папка"), 0o600); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	s.sendLeadLetter(s.cfg, ioroute.WhyMachine, "письмо без файла", 0, now)
	awaitIOTestLetter(t, lead, "письмо без файла")
	stopLetterTestService(s, cancel, now)
	if !strings.Contains(log.String(), "письмо о фризе не сохранено") {
		t.Fatalf("сбой записи не в журнале: %s", log.String())
	}
}

// Пауза кончилась между последним проходом маршрута и остановкой: письмо уходит после загрузки.
func TestIOLeadLetterPauseEndsAtStop(t *testing.T) {
	a, _ := letterTestApp(t)
	lead := liveNamed(t, a, "lead")["lead"]
	s, cancel := newLetterTestService(t, a)
	now := time.Now()
	first := alertCase(now.Add(-66*time.Minute), 12000)
	second := alertCase(now.Add(-16*time.Minute), 12000)
	first.Culprits, second.Culprits = nil, nil
	s.cases = []iowatch.Case{first}
	s.routeReadyMachineCases(first.End.Add(userFreezeOverlapWindow))
	awaitIOTestLetter(t, lead, "хозяина виновника нет")
	s.cases = append(s.cases, second)
	s.routeReadyMachineCases(second.End.Add(userFreezeOverlapWindow))
	stopped := first.End.Add(s.cfg.AlertEvery.D() + time.Second)
	s.cover.Mark(stopped, s.cfg.Mode)
	stopLetterTestService(s, cancel, stopped)
	after, cancelAfter := newLetterTestService(t, a)
	after.load()
	after.act(after.route.Tick(now))
	awaitIOTestLetter(t, lead, "после паузы писем")
	stopLetterTestService(after, cancelAfter, now)
	noIOTestLetter(t, lead)
}

// Запись на маршрут — несколько КиБ: длинный список случаев в письме и тикете сокращён, их число осталось.
func TestIOJobFilesStaySmall(t *testing.T) {
	a, _ := letterTestApp(t)
	s, cancel := newLetterTestService(t, a)
	now := time.Now()
	var cases []ioroute.Case
	for i := range 200 {
		cases = append(cases, ioroute.Case{Start: now.Add(time.Duration(i) * time.Second), End: now, DurMS: 3000, Owner: "dream-master", Class: "go", Text: fmt.Sprintf("случай %d %s", i, strings.Repeat("\"\\\n\x01&<я", 1000))})
	}
	s.act([]ioroute.Action{{Kind: ioroute.Letter, To: s.cfg.Lead, Why: ioroute.WhyAfter, Cases: cases},
		{Kind: ioroute.Ticket, Owner: "dream-master", Class: "go", Cases: cases}})
	s.letters.Wait()
	var job ioTicketJob
	select {
	case job = <-s.tickets.queue:
	case <-time.After(3 * time.Second):
		t.Fatal("тикет не пришёл в очередь")
	}
	s.tickets.save(&job)
	if text := ioTicketText(job, "", ""); !strings.Contains(text, "случай 199 ") || strings.Contains(text, "случай 189 ") || !strings.Contains(text, "и ещё 190 раньше") || !strings.Contains(ioTicketNote(job), "ещё 200:") {
		t.Errorf("текст тикета: %s", text)
	}
	if saved := s.tickets.saved(); len(saved) != 1 || saved[0].count() != 200 {
		t.Errorf("тикет из файла: %+v", saved)
	}
	stopLetterTestService(s, cancel, now)
	for _, path := range append(letterFiles(t, a), job.file) {
		if st, err := os.Stat(path); err != nil || st.Size() > 10<<10 {
			t.Errorf("файл %s: %v, %v", path, st, err)
		}
	}
	if len(letterFiles(t, a)) != 1 {
		t.Error("письмо не в файле")
	}
}

// Битые задания не копятся: остаётся одна копия на папку.
func TestIOBrokenJobsKeepOneCopy(t *testing.T) {
	a, log := letterTestApp(t)
	dir := filepath.Join(a.dir("io"), "letters")
	for _, name := range []string{"1.json", "2.json"} {
		writeIOFile(t, filepath.Join(dir, name), "{")
	}
	s, cancel := newLetterTestService(t, a)
	s.load()
	stopLetterTestService(s, cancel, time.Now())
	names, err := filepath.Glob(filepath.Join(dir, "*"))
	if err != nil || len(names) != 1 || filepath.Base(names[0]) != "broken.bad" || strings.Count(log.String(), "файл отложен") != 2 {
		t.Fatalf("после загрузки: %v (%v), журнал %s", names, err, log.String())
	}
}
