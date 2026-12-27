package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/queue"
	"github.com/aiseeq/akit/v2/session"
)

// Приёмка, пятый заход: находка проверки 1104-1119. Написана мастером.

func (b *queueBench) futureGate(t *testing.T, at time.Time) {
	t.Helper()
	gate, err := queue.ReadGate(b.c.Queue.Gate)
	if err != nil {
		t.Fatal(err)
	}
	gate.At = at
	if err := gate.Write(b.c.Queue.Gate); err != nil {
		t.Fatal(err)
	}
}

// Метка gate.json в будущем (часы сдвинулись): tk next считает файл сломанным, проход его переписывает в тот же раз.
func TestQueueGateFromFuture(t *testing.T) {
	t.Run("файл переписан, строки о смене нет", func(t *testing.T) {
		b := newQueueBench(t, "[]", "[]")
		b.c.Queue.Level = queue.LevelMed
		b.round(t)
		lines := b.journal(t, "gate")
		now := time.Now()
		b.futureGate(t, now.Add(time.Hour))
		open, err := gateOpen(b.a.queueGatePass(b.c, now, false))
		if err != nil {
			t.Fatal(err)
		}
		gate, err := queue.ReadGate(b.c.Queue.Gate)
		if err != nil {
			t.Fatal(err)
		}
		if gate.At.After(now) || len(open) == 0 {
			t.Fatalf("метка %s при %s, open %v", gate.At, now, open)
		}
		if n := b.journal(t, "gate"); n != lines {
			t.Fatalf("строк о смене: %d, было %d", n, lines)
		}
	})
}

func gateOpen(g queue.Gate, err error) ([]string, error) { return g.Open, err }

// Ступень корня меняет только настройка, без пересборки и без изменения общих ворот: за один проход карта доходит до gate.json.
func TestQueueGateOpenByRoot(t *testing.T) {
	b := newQueueBench(t, "[]", "[]")
	b.round(t)
	gate, err := queue.ReadGate(b.c.Queue.Gate)
	if err != nil {
		t.Fatal(err)
	}
	if gate.OpenByRoot == nil || len(gate.OpenByRoot) != 0 {
		t.Fatalf("без пространств — пустой объект: %v", gate.OpenByRoot)
	}
	root := filepath.Join(b.dir, "work")
	b.c.Queue.Spaces = map[string]queue.Level{root: queue.LevelHigh}
	b.round(t)
	gate, err = queue.ReadGate(b.c.Queue.Gate)
	if err != nil {
		t.Fatal(err)
	}
	if pairs, ok := gate.OpenByRoot[root]; !ok || len(pairs) != 0 || len(gate.Open) != 0 {
		t.Fatalf("HIGH: %+v", gate)
	}
	b.c.Queue.Spaces[root] = queue.LevelMed
	lines := b.journal(t, "gate")
	b.round(t)
	gate, err = queue.ReadGate(b.c.Queue.Gate)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(gate.OpenByRoot[root], "MED-DO") || slices.Contains(gate.OpenByRoot[root], "LOW-DO") || len(gate.Open) != 0 {
		t.Fatalf("MED: %+v", gate)
	}
	if n := b.journal(t, "gate"); n != lines+1 {
		t.Fatalf("смена ступени не в журнале: %d, было %d", n, lines)
	}
}

// Файл ворот старого формата без поля переписывается сразу: новый tk без поля видит только CRIT и HIGH.
func TestQueueGateOldFormatRewritten(t *testing.T) {
	b := newQueueBench(t, "[]", "[]")
	b.round(t)
	raw, err := os.ReadFile(b.c.Queue.Gate)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	delete(m, "open_by_root")
	raw, err = json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(b.c.Queue.Gate, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	b.round(t)
	if gate, err := queue.ReadGate(b.c.Queue.Gate); err != nil || gate.OpenByRoot == nil {
		t.Fatalf("поле не появилось: %+v %v", gate, err)
	}
}

func TestQueueTransfers(t *testing.T) {
	b := newQueueBench(t, "[]", "[]")
	if _, err := b.a.cachedQueueTickets(context.Background(), b.c, time.Now()); err != nil {
		t.Fatal(err)
	}
	tasks := filepath.Join(b.dir, "git", "p", "docs", "tasks")
	body := `{"at":"2026-11-04T10:00:00+01:00","slug":"x","stem":"20261104-1000-HIGH-x","back":"lead","key":"TRK-7","url":"https://x/TRK-7"}
{"at":"2026-11-04T10:00:00+01:00","slug":"nb","stem":"20261104-1001-MED-nb","back":"","key":"TRK-8","url":"https://x/TRK-8"}
{"at":"2026-11-04T10:00:00+01:00","slug":"by","stem":"20261104-1003-MED-by","back":"","key":"TRK-10","by":"other-author"}
не json
{"slug":"nokey","stem":"20261104-1002-MED-nokey","back":"lead"}
{"slug":"badstem","stem":"bad","back":"lead","key":"TRK-9"}
`
	if err := os.WriteFile(filepath.Join(tasks, ".transferred.jsonl"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := b.a.queueTransfers(b.c, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || got[0].Key != "p/20261104-1000-x" || got[0].Back != "lead" || got[0].Transfer != "TRK-7 https://x/TRK-7" ||
		got[0].Status != queue.StatusTransferred || got[0].Dir != filepath.Join(b.dir, "git", "p") || got[2].CancelAuthor != "other-author" {
		t.Fatalf("%+v", got)
	}
	cached, err := b.a.cachedQueueTickets(context.Background(), b.c, time.Now().Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	full, err := b.a.queueTickets(context.Background(), b.c)
	if err != nil || !reflect.DeepEqual(cached, full) || len(cached) != 3 {
		t.Fatalf("переносы через проектный кеш: err=%v cached=%+v full=%+v", err, cached, full)
	}
}

// Битая строка в середине и оборванная последняя: целые записи прочитаны, предупреждение называет строку; без key —
// slug. Пустой и отсутствующий файл — пусто без ошибки.
func TestReadQueueTransfersBrokenLines(t *testing.T) {
	b := newQueueBench(t, "[]", "[]")
	log := b.captureLog()
	path := filepath.Join(t.TempDir(), ".transferred.jsonl")
	if got, err := b.a.readQueueTransfers(path); err != nil || len(got) != 0 {
		t.Fatalf("файла нет: %+v %v", got, err)
	}
	for _, c := range []struct {
		body  string
		slugs []string
		warns []string
	}{
		{"", nil, nil},
		{`{"slug":"a","stem":"s-a","key":"TRK-1"}
не json
{"slug":"nokey","stem":"s-n"}
{"slug":"nostem","key":"TRK-3"}
{"slug":"b","stem":"s-b","key":"TRK-2"}
{"slug":"c","stem":"s-c","ke`, []string{"a", "b"}, []string{"line=2", "line=6", "slug=nokey", "slug=nostem"}},
	} {
		if err := os.WriteFile(path, []byte(c.body), 0o644); err != nil {
			t.Fatal(err)
		}
		log.Reset()
		got, err := b.a.readQueueTransfers(path)
		var slugs []string
		for _, r := range got {
			slugs = append(slugs, r.Slug)
		}
		if err != nil || !slices.Equal(slugs, c.slugs) {
			t.Errorf("%q: %v %v, нужно %v", c.body, slugs, err, c.slugs)
		}
		if n := strings.Count(log.String(), "битая строка переноса"); n != len(c.warns) {
			t.Errorf("%q: предупреждений %d: %s", c.body, n, log)
		}
		for _, w := range c.warns {
			if !strings.Contains(log.String(), w) || !strings.Contains(log.String(), path) {
				t.Errorf("%q: нет %q: %s", c.body, w, log)
			}
		}
	}
}

// GIT_DIR и GIT_INDEX_FILE чужого репозитория в окружении ответа о своём тикете не меняют.
func TestTicketFileTrackedIgnoresForeignRepoVariables(t *testing.T) {
	dir, foreign := t.TempDir(), t.TempDir()
	file := filepath.Join(dir, "ticket.md")
	if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"init", "-q", dir}, {"init", "-q", foreign}, {"-C", dir, "add", "ticket.md"}} {
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	t.Setenv("GIT_DIR", filepath.Join(foreign, ".git"))
	t.Setenv("GIT_INDEX_FILE", filepath.Join(foreign, ".git", "index"))
	if ok, err := ticketFileTracked(context.Background(), dir, file); err != nil || !ok {
		t.Fatalf("свой тикет отслеживается: %v %v", ok, err)
	}
}

func TestQueueTasksProject(t *testing.T) {
	dirs := []string{"/h/docs"}
	for tasks, want := range map[string]string{
		"/h/git/p/docs/tasks": "/h/git/p",
		"/h/git/docs/tasks":   "/h/git",
		"/h/docs/tasks":       "/h/docs",
		"/h/docs/docs/tasks":  "/h/docs",
	} {
		if got := queueTasksProject(tasks, dirs); got != want {
			t.Errorf("%s: %s, нужно %s", tasks, got, want)
		}
	}
}

// Поля от демона доходят до View и списка тикетов: без этого правила молча не действуют при зелёных тестах логики.
func TestQueueWiring(t *testing.T) {
	b := newQueueBench(t, `[{"repo":"p","prio":"HIGH","status":"открыт","path":"docs/tasks/20261104-1000-HIGH-j.md","slug":"j","title":"журнал","journal":true}]`, "[]")
	b.c.Queue.RestCrit, b.c.Queue.RestZone, b.c.Queue.RestHolidays = []string{"/h/work"}, "Europe/Nicosia", "CY"
	if err := b.c.Queue.Validate("/h"); err != nil {
		t.Fatal(err)
	}
	v := queueView(t.Context(), b.c, nil, nil, time.Now(), b.a, nil, nil)
	if v.Home == "" || v.Home != b.a.home {
		t.Fatalf("View.Home = %q, демон %q: межпроектные блокеры не разберутся", v.Home, b.a.home)
	}
	if !slices.Equal(v.Rest.Roots, []string{"/h/work"}) || v.Rest.Zone.String() != "Europe/Nicosia" || len(v.Rest.Holidays) == 0 {
		t.Fatalf("View: %+v", v)
	}
	tasks := filepath.Join(b.dir, "git", "p", "docs", "tasks")
	line := `{"slug":"x","stem":"20261104-1100-HIGH-x","back":"lead","key":"TRK-7","url":"https://x/TRK-7"}` + "\n"
	if err := os.WriteFile(filepath.Join(tasks, ".transferred.jsonl"), []byte(line), 0o644); err != nil {
		t.Fatal(err)
	}
	ts, err := b.a.queueTickets(context.Background(), b.c)
	if err != nil {
		t.Fatal(err)
	}
	var journal, transfer bool
	for _, x := range ts {
		journal = journal || x.Slug == "j" && x.Journal
		transfer = transfer || x.Slug == "x" && x.Transfer != ""
	}
	if !journal || !transfer {
		t.Fatalf("журнал %v, перенос %v: %+v", journal, transfer, ts)
	}
}

func TestQueueViewLiveWorkerJobSuppressesHighAdmin(t *testing.T) {
	b := newQueueBench(t, "[]", "[]")
	b.a.workerJobsDir, b.a.workerUnitsDir = t.TempDir(), t.TempDir()
	unit := "worker-round-1208-1821-live-task-1"
	if err := os.MkdirAll(filepath.Join(b.a.workerUnitsDir, unit+".service"), 0o700); err != nil {
		t.Fatal(err)
	}
	jobDir := filepath.Join(b.a.workerJobsDir, "1208-1821-live-task")
	if err := os.MkdirAll(jobDir, 0o700); err != nil {
		t.Fatal(err)
	}
	job := `{"id":"1208-1821-live-task","task":"live-task","master":"m-master","unit":"worker-round-1208-1821-live-task"}`
	if err := os.WriteFile(filepath.Join(jobDir, "job.json"), []byte(job), 0o600); err != nil {
		t.Fatal(err)
	}

	start := time.Date(2026, 12, 8, 18, 0, 0, 0, time.UTC)
	alive := map[string]session.Info{"m-master": {}, "git-admin": {}, "lead": {}}
	v := queueView(t.Context(), b.c, alive, fakeJudge{}, start, b.a, nil, nil)
	jobs := v.WorkerJobs()
	if len(jobs) != 1 || jobs[0] != (queue.WorkerJob{Task: "live-task", Master: "m-master"}) {
		t.Fatalf("queueView.WorkerJobs = %+v, want live task/master", jobs)
	}
	ticket := queue.Ticket{Key: "p/high", Project: "p", Slug: "live-task", Prio: "HIGH", Status: "открыт", Master: "m-master", Admin: "git-admin", Created: start.Add(-5 * time.Hour)}
	state := &queue.State{Seeded: true}
	state.Step([]queue.Ticket{ticket}, v)
	v.Now = start.Add(4*time.Hour + time.Minute)
	if notices := state.Step([]queue.Ticket{ticket}, v); queueHas(notices, queue.KindHighAdmin, "git-admin") {
		t.Fatalf("HIGH админу отправлен при живой задаче worker: %+v", notices)
	}

	if err := os.Remove(filepath.Join(b.a.workerUnitsDir, unit+".service")); err != nil {
		t.Fatal(err)
	}
	v = queueView(t.Context(), b.c, alive, fakeJudge{}, start, b.a, nil, nil)
	state = &queue.State{Seeded: true}
	state.Step([]queue.Ticket{ticket}, v)
	v.Now = start.Add(4*time.Hour + time.Minute)
	if notices := state.Step([]queue.Ticket{ticket}, v); !queueHas(notices, queue.KindHighAdmin, "git-admin") {
		t.Fatalf("без живого unit письмо HIGH админу отсутствует: %+v", notices)
	}
}

// Файл переносов не прочитался: ошибка как у tk ls, список остаётся прошлым, отметки доставки не стираются и письма не повторяются.
func TestQueueTransfersReadError(t *testing.T) {
	b := newQueueBench(t, "[]", "[]")
	if _, err := b.a.cachedQueueTickets(context.Background(), b.c, time.Now()); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(b.dir, "git", "p", "docs", "tasks", ".transferred.jsonl")
	if err := os.Mkdir(path, 0o755); err != nil { // каталог вместо файла: ошибка чтения и у root
		t.Fatal(err)
	}
	_, err := b.a.queueTickets(context.Background(), b.c)
	var listErr queueListError
	if !errors.As(err, &listErr) {
		t.Fatalf("ошибка: %v", err)
	}
	if err := os.WriteFile(filepath.Join(filepath.Dir(path), "20261121-1200-HIGH-change.md"), []byte("change"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := b.a.cachedQueueTickets(context.Background(), b.c, time.Now().Add(time.Minute)); err != nil {
		t.Fatalf("ошибка переноса должна сохранить последний кеш: %v", err)
	}
}

// Замороженный проект файл не читает, в том числе папка из dirs.
func TestQueueTransfersSkip(t *testing.T) {
	b := newQueueBench(t, "[]", "[]")
	if _, err := b.a.cachedQueueTickets(context.Background(), b.c, time.Now()); err != nil {
		t.Fatal(err)
	}
	line := `{"slug":"x","stem":"20261104-1100-HIGH-x","back":"lead","key":"TRK-7"}` + "\n"
	path := filepath.Join(b.dir, "docs", "tasks", ".transferred.jsonl")
	if err := os.WriteFile(path, []byte(line), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := b.a.queueTransfers(b.c, nil)
	if err != nil || len(got) != 1 {
		t.Fatalf("без skip: %+v %v", got, err)
	}
	b.c.Queue.Skip = []string{filepath.Join(b.dir, "docs")}
	got, err = b.a.queueTransfers(b.c, nil)
	if err != nil || len(got) != 0 {
		t.Fatalf("skip: %+v %v", got, err)
	}
	cached, err := b.a.cachedQueueTickets(context.Background(), b.c, time.Now().Add(time.Minute))
	if err != nil || len(cached) != 0 {
		t.Fatalf("skip через кеш: %+v %v", cached, err)
	}
	table, err := b.a.namesTable("queue")
	if err != nil {
		t.Fatal(err)
	}
	projected, err := b.a.queueTicketsProject(context.Background(), b.c, filepath.Join(b.dir, "docs"), table, []string{path})
	if err != nil || len(projected) != 0 {
		t.Fatalf("skip через новый путь проекта: %+v %v", projected, err)
	}
}

// Заметка о тикете, файл которого ушёл при переносе, закрыта: иначе tk note падал бы каждые 30 с навсегда.
func TestQueueNoteTransferred(t *testing.T) {
	b := newQueueBench(t, "[]", "[]")
	ts := []queue.Ticket{{Key: "p/x", Slug: "x", Dir: b.dir, Transfer: "TRK-7"}}
	if err := b.a.queueTicketNote(context.Background(), filepath.Join(b.dir, "нет-такого-tk"), ts, queue.PendingNote{Key: "p/x", Line: "строка"}); err != nil {
		t.Fatal(err)
	}
}

// Файл старого формата при сломанном входе: новый tk покажет только CRIT и HIGH, письма считают так же.
func TestQueuePreviousGateOldFormat(t *testing.T) {
	b := newQueueBench(t, "[]", "[]")
	body := fmt.Sprintf(`{"at":%q,"live":[],"open":["MED-DO"],"lane":[]}`, time.Now().Format(time.RFC3339))
	if err := os.WriteFile(b.c.Queue.Gate, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := b.a.previousQueueGate(b.c.Queue.Gate, time.Now()); len(got.Open) != 0 {
		t.Fatalf("%+v", got)
	}
}

// Смена только карты видна в журнале: иначе строка «ворота изменились» с тем же open ничего не объясняет.
func TestQueueGateJournalNamesRoots(t *testing.T) {
	got := formatOpenByRoot(map[string][]string{"/h/b": {"MED-DO", "LOW-DO"}, "/h/a": {}})
	if got != "; по корням: /h/a=-, /h/b=MED-DO,LOW-DO" {
		t.Fatal(got)
	}
	if formatOpenByRoot(nil) != "" {
		t.Fatal("без корней — без хвоста")
	}
}

// Корень отдыха на ступени HIGH: open_by_root в пятницу и субботу одинаково пуст, меняется только crit_only — gate.json
// переписан в первый же проход субботы, а не через час по возрасту, и строка о смене называет причину (находка проверки
// work-holiday-gate). Даты в прошлом: файл моложе часа по своему mtime, переписать его может только смена. Строку
// ищем в журнале субботы: журнал пятницы ротация уже сжала.
func TestQueueGateCritOnlyChange(t *testing.T) {
	b := newQueueBench(t, "[]", "[]")
	work := filepath.Join(b.dir, "work")
	b.c.Queue.Spaces = map[string]queue.Level{work: queue.LevelHigh}
	b.c.Queue.RestCrit, b.c.Queue.RestZone, b.c.Queue.RestHolidays = []string{work}, "Europe/Nicosia", "CY"
	if err := b.c.Queue.Validate(b.dir); err != nil {
		t.Fatal(err)
	}
	friday, err := time.Parse(time.RFC3339, "2026-11-06T12:00:00+01:00")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.a.queueGatePass(b.c, friday, false); err != nil {
		t.Fatal(err)
	}
	if _, err := b.a.queueGatePass(b.c, friday.Add(24*time.Hour), false); err != nil {
		t.Fatal(err)
	}
	gate, err := queue.ReadGate(b.c.Queue.Gate)
	if err != nil {
		t.Fatal(err)
	}
	if gate.CritOnly[work] != "суббота" || len(gate.OpenByRoot[work]) != 0 {
		t.Fatalf("суббота не дошла до gate.json: %+v", gate)
	}
	names, err := filepath.Glob(filepath.Join(b.a.dir("queue"), "20*.jsonl*"))
	if err != nil {
		t.Fatal(err)
	}
	var all strings.Builder
	for _, name := range names {
		data, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		all.Write(data)
	}
	if !strings.Contains(all.String(), "только CRIT: "+work+" (суббота)") {
		t.Fatalf("строка о смене без причины: %s", all.String())
	}
}

// Тикет под git: заметка очереди не пишется — иначе незакоммиченная правка в trunk проекта срывает graft merge ветки,
// которая меняет тот же файл (queue-note-dirty-trunk, sc2demu 05.12 03:17). Тикет в репо, но вне git — пишется.
func TestQueueNoteSkipsTrackedTicket(t *testing.T) {
	b := newQueueBench(t, "[]", "[]")
	notes, _ := b.noteTk(t)
	repo := filepath.Join(b.dir, "repo")
	tracked, untracked := "docs/tasks/20261205-0000-HIGH-a.md", "docs/tasks/20261205-0001-HIGH-b.md"
	for _, p := range []string{tracked, untracked} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(repo, p)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repo, p), []byte("# t\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	git := func(args ...string) string {
		cmd := exec.Command("git", append([]string{"-C", repo, "-c", "user.name=t", "-c", "user.email=t@t", "-c", "commit.gpgsign=false"}, args...)...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
		return string(out)
	}
	git("init", "-q")
	git("add", tracked)
	git("commit", "-q", "-m", "t")
	ts := []queue.Ticket{{Key: "p/a", Slug: "a", Dir: repo, Path: tracked}, {Key: "p/b", Slug: "b", Dir: repo, Path: untracked}}
	if err := b.a.queueTicketNote(context.Background(), b.c.Queue.Tk, ts, queue.PendingNote{Key: "p/a", Line: "строка"}); err != nil {
		t.Fatal(err)
	}
	if n := noteCount(t, notes); n != 0 {
		t.Fatalf("заметка в тикет под git: %d", n)
	}
	if status := git("status", "--porcelain", "--", tracked); status != "" {
		t.Fatalf("trunk грязный: %q", status)
	}
	if err := b.a.queueTicketNote(context.Background(), b.c.Queue.Tk, ts, queue.PendingNote{Key: "p/b", Line: "строка"}); err != nil {
		t.Fatal(err)
	}
	if n := noteCount(t, notes); n != 1 {
		t.Fatalf("заметка в тикет вне git: %d", n)
	}
	// git не ответил: заметки нет, строка в журнале демона, ждущая заметка снимается, а не повторяется каждый проход.
	log := b.captureLog()
	gone := []queue.Ticket{{Key: "p/c", Slug: "c", Dir: filepath.Join(b.dir, "нет-папки"), Path: tracked}}
	if err := b.a.queueTicketNote(context.Background(), b.c.Queue.Tk, gone, queue.PendingNote{Key: "p/c", Line: "строка"}); err != nil {
		t.Fatalf("ошибка git повторяла бы заметку: %v", err)
	}
	if n := noteCount(t, notes); n != 1 {
		t.Fatalf("заметка при ошибке git: %d", n)
	}
	if !strings.Contains(log.String(), "не узнать, под git ли тикет") {
		t.Fatalf("нет строки в журнале: %s", log)
	}
}
