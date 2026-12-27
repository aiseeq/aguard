package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/queue"
	"github.com/aiseeq/aguard/internal/restart"
)

// Приёмка прохода queue, четвёртый заход: находки независимой проверки. Написана мастером, боец её не правит.

const queueCritJSON = `[{"repo":"p","slug":"c","status":"открыт","prio":"CRIT","title":"t","path":"docs/tasks/20261103-1200-CRIT-c.md"}]`

const queueHighJSON = `[{"repo":"p","slug":"c","status":"открыт","prio":"HIGH","title":"t","path":"docs/tasks/20261103-1200-HIGH-c.md"}]`

func (b *queueBench) captureLog() *strings.Builder {
	var log strings.Builder
	b.a.log = slog.New(slog.NewTextHandler(&log, nil))
	return &log
}

func (b *queueBench) statePath() string { return filepath.Join(b.a.dir("queue"), "state.json") }

// Битый state.json не останавливает CRIT: файл отложен для разбора, проход идёт с пустого состояния, предупреждение в журнале.
func TestQueueBrokenStateSetAside(t *testing.T) {
	b := newQueueBench(t, queueCritJSON, "[]")
	const garbage = "{не json"
	if err := os.WriteFile(b.statePath(), []byte(garbage), 0o600); err != nil {
		t.Fatal(err)
	}
	log := b.captureLog()
	b.round(t)
	if n := b.journal(t, queue.KindUnreachable); n != 1 {
		t.Fatalf("CRIT не прошёл через битое состояние, журнал: %d", n)
	}
	if !strings.Contains(log.String(), "состояние") {
		t.Fatalf("нет предупреждения: %s", log)
	}
	aside, err := filepath.Glob(b.statePath() + ".*")
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, name := range aside {
		data, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		found = found || string(data) == garbage
	}
	if !found {
		t.Fatalf("битый файл не отложен: %v", aside)
	}
	loaded, err := queue.LoadState(b.statePath())
	if err != nil {
		t.Fatalf("новое состояние: %v", err)
	}
	if !loaded.Seeded {
		t.Fatal("новое состояние не записано")
	}
	b.round(t)
	if n := b.journal(t, queue.KindUnreachable); n != 1 {
		t.Fatalf("повтор после восстановления: %d", n)
	}
}

func (b *queueBench) breakTk(t *testing.T) {
	t.Helper()
	broken := filepath.Join(b.dir, "tk-broken")
	if err := os.WriteFile(broken, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	b.c.Queue.Tk = broken
}

func ageQueueProjects(b *queueBench, at time.Time) {
	for project, entry := range b.a.queueCache.Projects {
		entry.ScannedAt = at
		b.a.queueCache.Projects[project] = entry
	}
	b.a.queueCache.ScannedAt = at
}

// tk ls сломан, список устарел или папки изменились: письма идут по последнему удачному списку, а не останавливаются.
func TestQueueTkFailUsesLastList(t *testing.T) {
	for name, outdate := range map[string]func(*testing.T, *queueBench){
		"кеш старше 10 мин": func(_ *testing.T, b *queueBench) {
			ageQueueProjects(b, time.Now().Add(-11*time.Minute))
		},
		"папка изменилась": func(t *testing.T, b *queueBench) {
			name := filepath.Join(b.dir, "git", "p", "docs", "tasks", "20261104-1000-LOW-new.md")
			if err := os.WriteFile(name, nil, 0o644); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			b := newQueueBench(t, queueCritJSON, "[]")
			b.round(t)
			if n := b.journal(t, queue.KindUnreachable); n != 1 {
				t.Fatalf("первый проход: %d", n)
			}
			b.breakTk(t)
			outdate(t, b)
			if err := os.Remove(b.statePath()); err != nil { // CRIT снова считается: видно, что список тот же
				t.Fatal(err)
			}
			log := b.captureLog()
			b.round(t)
			if n := b.journal(t, queue.KindUnreachable); n != 2 {
				t.Fatalf("проход остановился без списка: %d", n)
			}
			if !strings.Contains(log.String(), "tk ls") {
				t.Fatalf("нет предупреждения: %s", log)
			}
		})
	}
}

// Смена Lead/таблицы владельцев требует нового полного списка, но ошибка tk не стирает последний удачный.
func TestQueueTkFailAfterOwnersChangeUsesLastList(t *testing.T) {
	b := newQueueBench(t, queueCritJSON, "[]")
	now := time.Now()
	previous, err := b.a.cachedQueueTickets(context.Background(), b.c, now)
	if err != nil || len(previous) != 1 {
		t.Fatalf("первый список: tickets=%+v err=%v", previous, err)
	}
	b.c.Lead = "new-lead"
	b.breakTk(t)
	log := b.captureLog()
	got, err := b.a.cachedQueueTickets(context.Background(), b.c, now.Add(time.Minute))
	if err != nil || !reflect.DeepEqual(got, previous) {
		t.Fatalf("ошибка tk после смены владельцев потеряла прошлый список: tickets=%+v previous=%+v err=%v", got, previous, err)
	}
	if !strings.Contains(log.String(), "tk ls") {
		t.Fatalf("при смене владельцев не попытались обновить список: %s", log)
	}
}

// Удачного списка ещё не было: состояние не трогаем, пустой список не стирает отметки.
func TestQueueTkFailNoListKeepsState(t *testing.T) {
	b := newQueueBench(t, queueCritJSON, "[]")
	b.round(t)
	before, err := os.ReadFile(b.statePath())
	if err != nil {
		t.Fatal(err)
	}
	fresh := *b.a
	fresh.queueCache = queueTicketCache{}
	b.a = &fresh
	b.breakTk(t)
	b.round(t)
	after, err := os.ReadFile(b.statePath())
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Fatalf("состояние без списка изменилось:\n%s\n%s", before, after)
	}
}

// noteTk — tk со списком bench, команда note пишет строку в notes.log; пока есть файл note-fail, она падает.
func (b *queueBench) noteTk(t *testing.T) (notes, fail string) {
	t.Helper()
	notes, fail = filepath.Join(b.dir, "notes.log"), filepath.Join(b.dir, "note-fail")
	body := fmt.Sprintf("#!/bin/sh\nif [ \"$1\" = note ]; then\n [ -e %s ] && { echo занято >&2; exit 1; }\n echo \"$2 $3\" >> %s\n exit 0\nfi\nexec %s \"$@\"\n", fail, notes, b.c.Queue.Tk)
	wrapper := filepath.Join(b.dir, "tk-notes")
	if err := os.WriteFile(wrapper, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	b.c.Queue.Tk = wrapper
	return notes, fail
}

// sentHigh — состояние после письма: строка HIGH уже ушла, запись в журнал тикета ещё не сделана.
func (b *queueBench) sentHigh(t *testing.T, serious bool) {
	t.Helper()
	tickets, err := b.a.queueTickets(context.Background(), b.c)
	if err != nil {
		t.Fatal(err)
	}
	yes := func(string) bool { return true }
	view := queue.View{Now: time.Now(), Lead: "lead", Alive: yes, Free: yes, Serious: func(string) bool { return serious }}
	state := queue.State{Seeded: true}
	sent := 0
	for _, n := range state.Step(tickets, view) {
		if n.Kind == queue.KindHigh {
			state.Confirm(n, view)
			sent++
		}
	}
	if sent != 1 {
		t.Fatalf("строк HIGH: %d", sent)
	}
	if err := state.Save(b.statePath()); err != nil {
		t.Fatal(err)
	}
}

func noteCount(t *testing.T, path string) int {
	t.Helper()
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Count(string(data), "\n")
}

// Письмо ушло, tk note упал: запись в журнал тикета повторяется на следующих проходах, переживает рестарт и делается один раз.
func TestQueueTicketNoteRetried(t *testing.T) {
	b := newQueueBench(t, queueHighJSON, "[]")
	notes, fail := b.noteTk(t)
	if err := os.WriteFile(fail, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	b.sentHigh(t, true)
	log := b.captureLog()
	b.round(t)
	if n := noteCount(t, notes); n != 0 {
		t.Fatalf("записей при упавшем tk: %d", n)
	}
	if !strings.Contains(log.String(), "tk note") {
		t.Fatalf("нет предупреждения: %s", log)
	}
	fresh := *b.a
	fresh.queueCache = queueTicketCache{}
	b.a = &fresh
	if err := os.Remove(fail); err != nil {
		t.Fatal(err)
	}
	b.round(t)
	if n := noteCount(t, notes); n != 1 {
		t.Fatalf("после починки tk: %d", n)
	}
	b.round(t)
	if n := noteCount(t, notes); n != 1 {
		t.Fatalf("повтор записи: %d", n)
	}
}

// Режим журнала письма не шлёт, и в журнал тикета писать нечего.
func TestQueueLogModeNoTicketNote(t *testing.T) {
	b := newQueueBench(t, queueHighJSON, "[]")
	notes, _ := b.noteTk(t)
	b.sentHigh(t, false)
	b.round(t)
	if n := noteCount(t, notes); n != 0 {
		t.Fatalf("запись в журнал тикета без письма: %d", n)
	}
}

// Тикет исчез из списка: ждущая запись снимается, а не повторяется вечно.
func TestQueueTicketNoteGoneTicket(t *testing.T) {
	b := newQueueBench(t, queueHighJSON, "[]")
	notes, fail := b.noteTk(t)
	if err := os.WriteFile(fail, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	b.sentHigh(t, true)
	b.round(t)
	if err := os.WriteFile(filepath.Join(b.dir, "git.json"), []byte("[]"), 0o644); err != nil {
		t.Fatal(err)
	}
	b.a.queueCache = queueTicketCache{}
	if err := os.Remove(fail); err != nil {
		t.Fatal(err)
	}
	b.round(t)
	if n := noteCount(t, notes); n != 0 {
		t.Fatalf("запись в исчезнувший тикет: %d", n)
	}
	state, err := queue.LoadState(b.statePath())
	if err != nil {
		t.Fatal(err)
	}
	if len(state.Tickets) != 0 {
		t.Fatalf("след тикета в состоянии: %+v", state.Tickets)
	}
}

// Сухой прогон ничего не пишет: битое состояние остаётся на месте, а CRIT он всё равно показывает.
func TestQueueDryRunBrokenStateUntouched(t *testing.T) {
	b := newQueueBench(t, queueCritJSON, "[]")
	const garbage = "{не json"
	if err := os.WriteFile(b.statePath(), []byte(garbage), 0o600); err != nil {
		t.Fatal(err)
	}
	out := &strings.Builder{}
	b.a.out = out
	if err := b.a.queueRound(context.Background(), b.c, restart.NewJudge(b.dir), true); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(b.statePath())
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != garbage {
		t.Fatalf("сухой прогон изменил состояние: %s", data)
	}
	aside, err := filepath.Glob(b.statePath() + ".*")
	if err != nil {
		t.Fatal(err)
	}
	if len(aside) != 0 {
		t.Fatalf("сухой прогон отложил файл: %v", aside)
	}
	if !strings.Contains(out.String(), queue.KindUnreachable) {
		t.Fatalf("CRIT не показан: %s", out)
	}
}

func TestQueueDryRunLegacyWakeMigrationLeavesStateUntouched(t *testing.T) {
	b := newQueueBench(t, queueCritJSON, "[]")
	const legacy = `{"wakes":{"master":{"ticket":"p/old","at":"2026-12-14T09:04:00Z","mode":"on","session":"old","stuck":true}}}`
	if err := os.WriteFile(b.statePath(), []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := b.a.queueRound(context.Background(), b.c, restart.NewJudge(b.dir), true); err != nil {
		t.Fatal(err)
	}
	after, err := os.ReadFile(b.statePath())
	if err != nil || string(after) != legacy {
		t.Fatalf("dry-run changed legacy state: %q, err=%v", after, err)
	}
}

func TestQueuePassPersistsWakeMigrationWithoutOtherChanges(t *testing.T) {
	b := newQueueBench(t, "[]", "[]")
	const legacy = `{"seeded":true,"wakes":{"master":{"ticket":"p/old","at":"2026-12-14T09:04:00Z","mode":"on","session":"old","stuck":true}}}`
	if err := os.WriteFile(b.statePath(), []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := b.a.queueRound(context.Background(), b.c, restart.NewJudge(b.dir), false); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(b.statePath())
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		WakeFormat int                   `json:"wake_format"`
		Wakes      map[string]queue.Wake `json:"wakes"`
	}
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	wake := got.Wakes["master"]
	if got.WakeFormat != 2 || wake.Ticket != "p/old" || !wake.MasterDelivered || !wake.StuckDelivered {
		t.Fatalf("проход сохранил мигрированную запись без прочих изменений: %s", data)
	}
}

func TestQueueFailedStateSaveDoesNotSkipNotificationPass(t *testing.T) {
	b := newQueueBench(t, queueCritJSON, "[]")
	const legacy = `{"wakes":{"master":{"ticket":"p/old","at":"2026-12-14T09:04:00Z","mode":"on","session":"old","stuck":true}}}`
	if err := os.WriteFile(b.statePath(), []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	sawMigratedPass := false
	b.a.queueStateSave = func(state *queue.State, _ string) error {
		sawMigratedPass = state.Seeded && state.WakeFormat == 2 && state.WakeMigrated()
		return errors.New("injected state write failure")
	}
	err := b.a.queueRound(context.Background(), b.c, restart.NewJudge(b.dir), false)
	if err == nil || !sawMigratedPass {
		t.Fatalf("end-of-pass save error=%v, migrated pass reached save=%v", err, sawMigratedPass)
	}
	if n := b.journal(t, queue.KindUnreachable); n != 1 {
		t.Fatalf("notification pass did not record its notice before failed save: %d", n)
	}
	if b.a.queueUnsaved == nil || !b.a.queueUnsaved.WakeMigrated() {
		t.Fatal("failed save did not retain the migrated state for the next pass")
	}
}

// tk ответил мусором вместо JSON: это тоже сбой списка, письма идут по последнему удачному.
func TestQueueTkGarbageUsesLastList(t *testing.T) {
	b := newQueueBench(t, queueCritJSON, "[]")
	b.round(t)
	garbage := filepath.Join(b.dir, "tk-garbage")
	if err := os.WriteFile(garbage, []byte("#!/bin/sh\necho не json\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	b.c.Queue.Tk = garbage
	ageQueueProjects(b, time.Now().Add(-11*time.Minute))
	if err := os.Remove(b.statePath()); err != nil {
		t.Fatal(err)
	}
	b.round(t)
	if n := b.journal(t, queue.KindUnreachable); n != 2 {
		t.Fatalf("проход остановился без списка: %d", n)
	}
}

// Исполнитель доходит от tk ls: по нему «взят» отличается от «не взят».
func TestQueueTicketExecutor(t *testing.T) {
	b := newQueueBench(t, `[{"repo":"p","slug":"c","status":"ждёт","prio":"LOW","title":"t","executor":"p-master","overdue":true,"path":"docs/tasks/20261103-1205-LOW-c.md"}]`, "[]")
	ts, err := b.a.queueTickets(context.Background(), b.c)
	if err != nil {
		t.Fatal(err)
	}
	if len(ts) != 1 || ts[0].Executor != "p-master" {
		t.Fatalf("%+v", ts)
	}
}

// Письма считают open по самому gate.json, как tk next: файл не записан — MED и LOW нет, хоть слово пользователя их открыло.
func TestQueueLettersReadGateFile(t *testing.T) {
	t.Run("файл не записан", func(t *testing.T) {
		b := newQueueBench(t, "[]", "[]")
		b.c.Queue.Level = queue.LevelMed
		block := filepath.Join(b.dir, "file")
		if err := os.WriteFile(block, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		b.c.Queue.Gate = filepath.Join(block, "gate.json")
		open, err := gateOpen(b.a.queueGatePass(b.c, time.Now(), false))
		if err != nil {
			t.Fatal(err)
		}
		if len(open) != 0 {
			t.Fatalf("письма видят пары мимо файла: %v", open)
		}
	})
	t.Run("файл свежий", func(t *testing.T) {
		b := newQueueBench(t, "[]", "[]")
		b.c.Queue.Level = queue.LevelMed
		open, err := gateOpen(b.a.queueGatePass(b.c, time.Now(), false))
		if err != nil {
			t.Fatal(err)
		}
		gate, err := queue.ReadGate(b.c.Queue.Gate)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Join(open, ",") != strings.Join(gate.Open, ",") || len(open) == 0 {
			t.Fatalf("письма %v, файл %v", open, gate.Open)
		}
	})
	t.Run("сухой прогон показывает расчёт и не пишет", func(t *testing.T) {
		b := newQueueBench(t, "[]", "[]")
		b.c.Queue.Level = queue.LevelMed
		open, err := gateOpen(b.a.queueGatePass(b.c, time.Now(), true))
		if err != nil {
			t.Fatal(err)
		}
		if len(open) == 0 || b.gateExists() {
			t.Fatalf("open %v, файл есть: %v", open, b.gateExists())
		}
	})
}

// state.json не пишется (диск полон, права): отметки живут в памяти демона, письма не идут потоком каждые 30 с.
func TestQueueStateWriteFailNoFlood(t *testing.T) {
	b := newQueueBench(t, queueCritJSON, "[]")
	dir := b.a.dir("queue")
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chmod(dir, 0o700); err != nil {
			t.Error(err)
		}
	})
	log := b.captureLog()
	ctx := context.Background()
	judge := restart.NewJudge(b.dir)
	if err := b.a.queueRound(ctx, b.c, judge, false); err == nil {
		t.Fatal("запись состояния в закрытую папку прошла: тест ничего не проверяет")
	}
	if err := b.a.queueRound(ctx, b.c, judge, false); err == nil {
		t.Fatal("второй проход: ошибка записи не показана")
	}
	if n := strings.Count(log.String(), "kind="+queue.KindUnreachable); n != 1 {
		t.Fatalf("строк за два прохода: %d\n%s", n, log)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := b.a.queueRound(ctx, b.c, judge, false); err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(log.String(), "kind="+queue.KindUnreachable); n != 1 {
		t.Fatalf("после починки повтор: %d", n)
	}
	loaded, err := queue.LoadState(b.statePath())
	if err != nil {
		t.Fatal(err)
	}
	if len(loaded.Tickets) != 1 {
		t.Fatalf("отметки из памяти не записаны: %+v", loaded.Tickets)
	}
}

// «*» в live: новый проект с папкой задач под корнем — в списке прохода сам, проект без папки задач и skip — нет,
// явное имя вне корней остаётся (queue-live-allowlist).
func TestQueueLiveAllFindsNewProject(t *testing.T) {
	b := newQueueBench(t, "[]", "[]")
	for _, d := range []string{"git/fresh/docs/tasks", "git/notes", "git/frozen/docs/tasks"} {
		if err := os.MkdirAll(filepath.Join(b.dir, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	b.c.Queue.Live = []string{queue.LiveAll, "aisee"}
	b.c.Queue.Skip = []string{filepath.Join(b.dir, "git", "frozen")}
	got, err := queueLive(&b.c.Queue)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"aisee", "docs", "fresh", "p"}; !slices.Equal(got, want) {
		t.Fatalf("live %v, ждали %v", got, want)
	}
	if err := b.a.queueRound(context.Background(), b.c, restart.NewJudge(b.dir), false); err != nil {
		t.Fatal(err)
	}
	gate, err := queue.ReadGate(b.c.Queue.Gate)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(gate.Live, "fresh") || slices.Contains(gate.Live, queue.LiveAll) {
		t.Fatalf("gate.json live: %v", gate.Live)
	}
	if !slices.Equal(b.c.Queue.Live, []string{queue.LiveAll, "aisee"}) {
		t.Fatalf("проход переписал конфиг: %v", b.c.Queue.Live)
	}
}

// «*» доходит до писем и опроса трекера развёрнутым: проект p под git_roots опрашивается `tk external`, хотя по имени
// в live его нет (проверка 10.11: передача исходного конфига в queueNotices выживала).
func TestQueueLiveAllReachesNotices(t *testing.T) {
	b := newQueueBench(t, "[]", "[]")
	_, calls := b.externalTk(t, extHigh)
	b.c.Queue.Live = []string{queue.LiveAll}
	b.round(t)
	if n := callCount(t, calls); n != 1 {
		t.Fatalf("опросов трекера проекта p: %d, ждали 1", n)
	}
}

// Отсутствующий корень передаётся чтению задач, чтобы оно сообщило о его отсутствии.
func TestQueueTaskReposMissingRoot(t *testing.T) {
	root := filepath.Join(t.TempDir(), "missing")
	got, err := queueTaskRepos(root)
	if err != nil || !slices.Equal(got, []string{root}) {
		t.Fatalf("корень задач %v, ошибка %v; ждали [%s]", got, err, root)
	}
}

// Находка проектов для «*»: обычный файл docs/tasks или docs — не проект и не сбой; нечитаемый корень или папка docs —
// ошибка прохода, а не молча урезанный live.
func TestQueueLiveAllFindErrors(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root читает папки без прав")
	}
	b := newQueueBench(t, "[]", "[]")
	mk := func(rel string, file bool) string {
		p := filepath.Join(b.dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if file {
			if err := os.WriteFile(p, nil, 0o644); err != nil {
				t.Fatal(err)
			}
		} else if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
		return p
	}
	mk("git/tasksfile/docs/tasks", true)
	mk("git/docsfile/docs", true)
	b.c.Queue.Live = []string{queue.LiveAll}
	got, err := queueLive(&b.c.Queue)
	if err != nil || !slices.Equal(got, []string{"docs", "p"}) {
		t.Fatalf("live %v, %v; ждали [docs p]", got, err)
	}
	for name, path := range map[string]string{"корень": filepath.Join(b.dir, "git"), "docs": mk("git/locked/docs", false)} {
		if err := os.Chmod(path, 0); err != nil {
			t.Fatal(err)
		}
		_, err := queueLive(&b.c.Queue)
		if err := os.Chmod(path, 0o755); err != nil {
			t.Fatal(err)
		}
		if !errors.Is(err, fs.ErrPermission) {
			t.Fatalf("%s без прав: %v, ждали ошибку доступа", name, err)
		}
	}
}

// Время последней записи мастера в журнале (tk ls --json, actors) доходит до очереди; чужие записи не в счёт,
// битое время — WARN и нуль (письмо админу пойдёт, как без заметки).
func TestQueueTicketMasterNote(t *testing.T) {
	list := `[{"repo":"p","slug":"c","status":"открыт","prio":"HIGH","title":"t","actors":{"p-master":"2026-11-10 14:30","git-admin":"2026-11-10 15:00"},"path":"docs/tasks/20261103-1205-HIGH-c.md"},` +
		`{"repo":"p","slug":"d","status":"открыт","prio":"HIGH","title":"t","actors":{"git-admin":"2026-11-10 15:00"},"path":"docs/tasks/20261103-1206-HIGH-d.md"},` +
		`{"repo":"p","slug":"e","status":"открыт","prio":"HIGH","title":"t","actors":{"p-master":"10.11 14:30"},"path":"docs/tasks/20261103-1207-HIGH-e.md"}]`
	b := newQueueBench(t, list, "[]")
	log := b.captureLog()
	ts, err := b.a.queueTickets(context.Background(), b.c)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]time.Time{"c": time.Date(2026, 11, 10, 14, 30, 0, 0, time.Local), "d": {}, "e": {}}
	if len(ts) != len(want) {
		t.Fatalf("%+v", ts)
	}
	for _, tk := range ts {
		if tk.Master != "p-master" || !tk.MasterNote.Equal(want[tk.Slug]) {
			t.Errorf("%s: мастер %s, запись %v", tk.Slug, tk.Master, tk.MasterNote)
		}
		if tk.Slug == "c" && (!tk.ActorNotes["p-master"].Equal(want["c"]) || tk.ActorNotes["git-admin"].IsZero()) {
			t.Errorf("%s: записи авторов не разобраны: %+v", tk.Slug, tk.ActorNotes)
		}
		if tk.Slug == "e" && len(tk.ActorNotes) != 0 {
			t.Errorf("битое время попало в записи авторов: %+v", tk.ActorNotes)
		}
	}
	if !strings.Contains(log.String(), "время записи автора в журнале тикета") || strings.Count(log.String(), "WARN") != 1 {
		t.Fatalf("ожидался один WARN на битое время автора: %s", log)
	}
}

func TestQueueTicketCancelJournalFields(t *testing.T) {
	// Сокращённые строки используют реальную форму tk ls --json --root:
	// корневой репозиторий даёт repo + <repo>/docs/tasks/..., а docs-root — repo:null и docs/tasks/....
	gitList := `[{"repo":"aguard","slug":"cancel","status":"отклонён","prio":"MED","executor":"","why":"не причина отмены","actors":{"aguard-master":"2026-11-10 14:30","lead":"2026-11-10 14:30"},"path":"aguard/docs/tasks/20261103-1205-MED-cancel.md"}]`
	docsList := `[{"repo":null,"slug":"docs-cancel","status":"отклонён","prio":"MED","path":"docs/tasks/20261103-1206-MED-docs-cancel.md"}]`
	b := newQueueBench(t, gitList, docsList)
	gitFile := filepath.Join(b.dir, "git", "aguard", "docs", "tasks", "20261103-1205-MED-cancel.md")
	docsFile := filepath.Join(b.dir, "docs", "tasks", "20261103-1206-MED-docs-cancel.md")
	body := "## Причина\nПочему у тикета такой приоритет.\n\n## Журнал\n" +
		"- 2026-11-10 14:30 открыт — aguard-master\n" +
		"- 2026-11-10 14:31 отклонён — lead — остановить — по просьбе пользователя\n" +
		"- 2026-11-10 14:32 note — someone — дополнительный комментарий\n" +
		"  - продолжение текста, не запись журнала\n" +
		"  - 2026-11-15 17:28 отклонён — x — y\n\n## Заметки\n" +
		"- 2026-11-10 14:33 отклонён — wrong — это не журнал тикета\n"
	for _, path := range []string{gitFile, docsFile} {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	ts, err := b.a.queueTickets(context.Background(), b.c)
	if err != nil {
		t.Fatal(err)
	}
	if len(ts) != 2 {
		t.Fatalf("список тикетов: %+v", ts)
	}
	for _, ticket := range ts {
		author, reason, err := readCancelJournal(ticket)
		if err != nil || author != "lead" || reason != "остановить — по просьбе пользователя" {
			t.Fatalf("%s: журнал даёт последнюю запись «отклонён», независимо от actors/note: автор=%q причина=%q err=%v", ticket.Key, author, reason, err)
		}
	}
}

// Отмена ищется во всех разделах «## Журнал», но не в блоке кода и не в чужом разделе; цитата заголовка внутри записи
// журнал не обрывает.
func TestParseCancelJournal(t *testing.T) {
	const fence, first = "```", "## Журнал\n- 2026-11-01 10:00 отклонён — a — первая\n"
	for name, tc := range map[string]struct{ body, author, reason, err string }{
		"второй журнал":    {first + "\n## Заметки\nтекст\n\n## Журнал\n- 2026-11-02 10:00 отклонён — b — вторая — с тире\n", "b", "вторая — с тире", ""},
		"блок кода":        {first + "\n## Заметки\n" + fence + "\n## Журнал\n- 2026-11-03 10:00 отклонён — c — пример\n" + fence + "\n", "a", "первая", ""},
		"чужой раздел":     {first + "\n## Заметки\n- 2026-11-03 10:00 отклонён — c — чужое\n", "a", "первая", ""},
		"цитата заголовка": {first + "- 2026-11-01 11:00 note — a — цитата:\n      ## Приёмка\n- 2026-11-04 10:00 отклонён — d — итог\n", "d", "итог", ""},
		"невозможная дата": {first + "- 2026-11-31 10:00 отклонён — e — битая\n", "a", "первая", ""},
		"нет записи":       {"## Журнал\n- 2026-11-01 10:00 готово — a — x\n", "", "", "нет записи"},
		"без причины":      {"## Журнал\n- 2026-11-01 10:00 отклонён — a\n", "", "", "неизвестный формат"},
		"без автора":       {"## Журнал\n- 2026-11-01 10:00 отклонён —  — причина\n", "", "", "автор последней записи журнала пуст"},
	} {
		author, reason, err := parseCancelJournal([]byte(tc.body), "отклонён")
		if author != tc.author || reason != tc.reason || (err == nil) != (tc.err == "") || err != nil && !strings.Contains(err.Error(), tc.err) {
			t.Errorf("%s: %q %q %v", name, author, reason, err)
		}
	}
}

func TestQueueReadCancelJournalRejectsNonLocalPath(t *testing.T) {
	dir := t.TempDir()
	project := filepath.Join(dir, "project")
	if err := os.MkdirAll(project, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "outside.md"), []byte("## Журнал\n- 2026-11-03 12:10 отклонён — lead — причина\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ticket := queue.Ticket{Dir: project, Path: "../outside.md", Status: "отклонён"}
	if _, _, err := readCancelJournal(ticket); err == nil {
		t.Fatal("путь за пределами папки проекта принят")
	}
}

func TestQueueCancelJournalReadsOnlyTrackedPendingRejections(t *testing.T) {
	b := newQueueBench(t, "[]", "[]")
	log := b.captureLog()
	state := queue.State{Seeded: true}
	ticket := queue.Ticket{Key: "p/20261103-1205-x", Dir: b.dir, Path: "tasks/missing.md", Status: "отклонён"}
	b.a.queueCancelJournals(&state, []queue.Ticket{ticket})
	if strings.Contains(log.String(), "журнал отмены тикета") {
		t.Fatalf("непрочитанный тикет без истории вызвал чтение файла: %s", log)
	}
}

func TestQueueFirstSeenRejectedByBackReadsJournalBeforeStep(t *testing.T) {
	b := newQueueBench(t, "[]", "[]")
	ticket := queue.Ticket{Key: "p/20261207-1200-reject", Project: "p", Slug: "reject", Title: "title", Prio: "MED",
		Status: "отклонён", Back: "back", Dir: b.dir, Path: "tasks/reject.md"}
	writeCancelAuthorJournal(t, ticket, "session back")

	state := queue.State{Seeded: true}
	tickets := []queue.Ticket{ticket}
	b.a.queueCancelJournals(&state, tickets)
	if !tickets[0].CancelJournalRead || tickets[0].CancelAuthor != "session back" {
		t.Fatalf("первый проход не прочитал автора до Step: %+v", tickets[0])
	}
	notices := state.Step(tickets, queue.View{Now: time.Now(), Alive: func(string) bool { return true }, Free: func(string) bool { return true }})
	if len(notices) != 0 || !state.Tickets[ticket.Key].BackSent {
		t.Fatalf("первое отклонение заказчиком должно подавить письмо: notices=%+v state=%+v", notices, state.Tickets[ticket.Key])
	}
}

func TestQueueCancelJournalAuthorSurvivesUntilBackDecision(t *testing.T) {
	b := newQueueBench(t, "[]", "[]")
	ticket := queue.Ticket{Key: "p/20261207-1201-reject", Project: "p", Slug: "reject", Title: "title", Prio: "MED",
		Status: "отклонён", Back: "back-old", Dir: b.dir, Path: "tasks/reject.md"}
	writeCancelAuthorJournal(t, ticket, "session back-new")

	state := queue.State{Seeded: true}
	tickets := []queue.Ticket{ticket}
	b.a.queueCancelJournals(&state, tickets)
	first := state.Step(tickets, queue.View{Now: time.Now(), Alive: func(string) bool { return false }, Free: func(string) bool { return true }})
	if len(first) != 0 {
		t.Fatalf("письмо ждёт доступного заказчика: %+v", first)
	}
	rememberQueueCancelJournals(&state, tickets)
	if author, _, ok := state.CancelJournal(ticket.Key); !ok || author != "session back-new" {
		t.Fatalf("автор не сохранён после создания состояния: %q %v", author, ok)
	}
	if err := os.Remove(filepath.Join(ticket.Dir, filepath.FromSlash(ticket.Path))); err != nil {
		t.Fatal(err)
	}

	second := ticket
	second.Back, second.CancelAuthor, second.CancelReason, second.CancelJournalRead = "back-new", "", "", false
	pass2 := []queue.Ticket{second}
	b.a.queueCancelJournals(&state, pass2)
	if !pass2[0].CancelJournalRead || pass2[0].CancelAuthor != "session back-new" {
		t.Fatalf("автор не восстановлен из кеша во втором проходе: %+v", pass2[0])
	}
	notices := state.Step(pass2, queue.View{Now: time.Now().Add(time.Minute), Alive: func(string) bool { return true }, Free: func(string) bool { return true }})
	if len(notices) != 0 || !state.Tickets[ticket.Key].BackSent {
		t.Fatalf("новый Back совпал с автором отклонения: notices=%+v state=%+v", notices, state.Tickets[ticket.Key])
	}
}

func TestQueueNoticesRemembersFirstSeenRejectedBackAuthor(t *testing.T) {
	const ticketsJSON = `[{"repo":"p","slug":"reject","status":"отклонён","prio":"MED","title":"title","path":"docs/tasks/20261207-1202-reject.md","back":"back"}]`
	b := newQueueBench(t, ticketsJSON, "[]")
	ticket := queue.Ticket{Key: "p/20261207-1202-reject", Project: "p", Slug: "reject", Title: "title", Prio: "MED",
		Status: "отклонён", Back: "back", Dir: filepath.Join(b.dir, "git", "p"), Path: "docs/tasks/20261207-1202-reject.md"}
	writeCancelAuthorJournal(t, ticket, "session back")
	ctx := context.Background()
	judge := restart.NewJudge(b.dir)
	now := time.Now()
	if err := b.a.queueNotices(ctx, b.c, judge, false, now); err != nil {
		t.Fatal(err)
	}
	if n := b.journal(t, queue.KindBack); n != 0 {
		t.Fatalf("занятому/недоступному заказчику письмо ушло в первом проходе: %d", n)
	}
	state, err := queue.LoadState(b.statePath())
	if err != nil {
		t.Fatal(err)
	}
	if author, _, ok := state.CancelJournal(ticket.Key); !ok || author != "session back" {
		t.Fatalf("queueNotices не сохранил автора после первого Step: %q %v", author, ok)
	}
	if err := os.Remove(filepath.Join(ticket.Dir, filepath.FromSlash(ticket.Path))); err != nil {
		t.Fatal(err)
	}
	if err := b.a.queueNotices(ctx, b.c, judge, false, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if n := b.journal(t, queue.KindBack); n != 0 {
		t.Fatalf("после удаления журнала queueNotices отправил письмо самому автору отклонения: %d", n)
	}
	state, err = queue.LoadState(b.statePath())
	if err != nil {
		t.Fatal(err)
	}
	if author, _, ok := state.CancelJournal(ticket.Key); !ok || author != "session back" {
		t.Fatalf("второй проход потерял сохранённого автора: %q %v", author, ok)
	}
}

func writeCancelAuthorJournal(t *testing.T, ticket queue.Ticket, author string) {
	t.Helper()
	path := filepath.Join(ticket.Dir, filepath.FromSlash(ticket.Path))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	body := fmt.Sprintf("## Журнал\n- 2026-12-07 12:00 отклонён — %s — причина\n", author)
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestQueueCancelJournalResultIsCachedAndErrorsClearPartialFields(t *testing.T) {
	b := newQueueBench(t, "[]", "[]")
	state := queue.State{Seeded: true}
	work := queue.Ticket{Key: "p/20261103-1205-x", Prio: "MED", Status: "в работе", Executor: "exec", Master: "master"}
	state.Step([]queue.Ticket{work}, queue.View{Now: time.Now()})
	ticket := queue.Ticket{Key: work.Key, Dir: b.dir, Path: "tasks/cancel.md", Status: "отклонён"}
	path := filepath.Join(ticket.Dir, filepath.FromSlash(ticket.Path))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("## Журнал\n- 2026-11-03 12:10 отклонён — lead — отменить\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	log := b.captureLog()
	b.a.queueCancelJournals(&state, []queue.Ticket{ticket})
	if author, reason, ok := state.CancelJournal(ticket.Key); !ok || author != "lead" || reason != "отменить" {
		t.Fatalf("прочитанный журнал не кеширован: %q %q %v", author, reason, ok)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	b.a.queueCancelJournals(&state, []queue.Ticket{ticket})
	if strings.Contains(log.String(), "журнал отмены тикета") {
		t.Fatalf("кешированный файл перечитан: %s", log)
	}

	bad := []byte("## Журнал\n- invalid-date 12:10 отклонён — lead — причина невалидной даты\n")
	if err := os.WriteFile(path, bad, 0o644); err != nil {
		t.Fatal(err)
	}
	work.Status = "в работе"
	state.Step([]queue.Ticket{work}, queue.View{Now: time.Now().Add(time.Minute)})
	log.Reset()
	b.a.queueCancelJournals(&state, []queue.Ticket{ticket})
	if author, reason, ok := state.CancelJournal(ticket.Key); !ok || author != "" || reason != "" {
		t.Fatalf("ошибка разбора сохранила частичного автора: %q %q %v", author, reason, ok)
	}
	if !strings.Contains(log.String(), "журнал отмены тикета") {
		t.Fatalf("ошибка журнала не дала WARN: %s", log)
	}
}

func TestQueueJournalReadDoesNotMutateTicketCache(t *testing.T) {
	b := newQueueBench(t, "[]", "[]")
	ticket := queue.Ticket{Key: "p/20261103-1205-x", Dir: b.dir, Path: "tasks/cancel.md", Status: "отклонён"}
	path := filepath.Join(ticket.Dir, filepath.FromSlash(ticket.Path))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("## Журнал\n- 2026-11-03 12:10 отклонён — lead — отменить\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	b.a.queueCache.Tickets = []queue.Ticket{ticket}
	state := queue.State{Seeded: true}
	work := ticket
	work.Status, work.Executor = "в работе", "exec"
	state.Step([]queue.Ticket{work}, queue.View{Now: time.Now()})
	current := queueNoticeTickets(b.a.queueCache.Tickets, nil)
	b.a.queueCancelJournals(&state, current)
	cached := b.a.queueCache.Tickets[0]
	if cached.CancelJournalRead || cached.CancelAuthor != "" || cached.CancelReason != "" {
		t.Fatalf("чтение журнала изменило кеш: %+v", cached)
	}
}

// Связь «заблокирован» (tk ls --json, blocked_by) доходит до очереди: по ней письмо админу «не взят» ждёт блокер в работе.
func TestQueueTicketBlockedBy(t *testing.T) {
	list := `[{"repo":"p","slug":"c","status":"открыт","prio":"HIGH","title":"t","blocked_by":["d"],"due":"2026-11-30T10:00:00+01:00","path":"docs/tasks/20261103-1205-HIGH-c.md"},` +
		`{"repo":"p","slug":"d","status":"ждёт","prio":"MED","title":"t","executor":"p-master","overdue":true,"due":"2026-11-03T13:00:00+01:00","path":"docs/tasks/20261103-1206-MED-d.md"}]`
	b := newQueueBench(t, list, "[]")
	ts, err := b.a.queueTickets(context.Background(), b.c)
	if err != nil {
		t.Fatal(err)
	}
	if len(ts) != 2 || len(ts[0].BlockedBy) != 1 || ts[0].BlockedBy[0] != "d" || ts[1].BlockedBy != nil || ts[0].Overdue || !ts[1].Overdue || !ts[0].WaitDue || !ts[1].WaitDue {
		t.Fatalf("%+v", ts)
	}
}

// Ответ пользователя из tk done --check (tk ls --json, check) доходит до тикета очереди: из него письмо заказчику
// о закрытии q-тикета (q-close-carry-answer).
func TestQueueTicketCheck(t *testing.T) {
	list := `[{"repo":"p","slug":"q-x","status":"готово","prio":"MED","title":"t","back":"c-master","check":"«а» (tl 27d21ddd:61023)","path":"docs/tasks/20261103-1205-MED-q-x.md"}]`
	b := newQueueBench(t, list, "[]")
	ts, err := b.a.queueTickets(context.Background(), b.c)
	if err != nil {
		t.Fatal(err)
	}
	if len(ts) != 1 || ts[0].Check != "«а» (tl 27d21ddd:61023)" {
		t.Fatalf("%+v", ts)
	}
}
