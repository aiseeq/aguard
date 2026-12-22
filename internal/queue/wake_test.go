package queue

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type wakeWorld struct {
	view    View
	state   State
	ts      []Ticket
	first   Ticket
	found   bool
	err     error
	calls   int
	turn    bool
	session string
}

func newWakeWorld() *wakeWorld {
	w := &wakeWorld{state: State{Seeded: true}, found: true, session: "session-1"}
	w.ts = []Ticket{{Key: "p/base", Project: "p", Dir: "/p", Master: "master", Admin: "admin", Prio: "MED", Status: "открыт"}}
	w.first = w.ts[0]
	w.first.Key = "p/first"
	w.view = View{Now: time.Date(2026, 11, 4, 12, 0, 0, 0, time.UTC), Lead: "lead", Serious: func(string) bool { return true }, Alive: func(string) bool { return true }, Free: func(string) bool { return true }, WakeFree: func(string) bool { return true }}
	w.view.Log = slog.New(slog.DiscardHandler)
	w.view.Next = func(string, string) (Ticket, bool, error) { w.calls++; return w.first, w.found, w.err }
	w.view.Session = func(string) string { return w.session }
	w.view.TurnAfter = func(string, time.Time) bool { return w.turn }
	return w
}
func (w *wakeWorld) step() []Notice { return w.state.Step(w.ts, w.view) }
func (w *wakeWorld) confirm(ns []Notice) {
	for _, n := range ns {
		w.state.Confirm(n, w.view)
	}
}
func (w *wakeWorld) confirmUnsent(ns []Notice) {
	for _, n := range ns {
		w.state.ConfirmUnsent(n, w.view)
	}
}
func TestWakeFreeMasterWithWork(t *testing.T) {
	w := newWakeWorld()
	ns := w.step()
	if !has(ns, KindWake, "master") || len(w.state.Wakes) != 0 {
		t.Fatalf("письмо и состояние: %+v %+v", ns, w.state.Wakes)
	}
	wantLine := "есть работа: tk next. Первый тикет не взять: ждёт внешнего (срок, человек, чужой тикет) — tk wait <X> --until <когда и чего>; ждёт своего тикета ID — tk set <ID> --blocks <X>, X — первый; просто не сейчас — оставь открытым, но админу уйдёт «встал». Пауза по словам пользователя: aguard queue pause --by <имя> [--reason '<его слова>'] [--until <срок>]; без срока — до конца начатого, --until — только срок из слов пользователя"
	if ns[0].Line != wantLine {
		t.Fatalf("строка письма: %q, ожидалось %q", ns[0].Line, wantLine)
	}
	w.confirm(ns)
	if w.state.Wakes["master"].Ticket != "p/first" {
		t.Fatal(w.state.Wakes)
	}
}

func TestWakePauseSuppressesAllSignalsAndClearsMark(t *testing.T) {
	w := newWakeWorld()
	w.view.Paused = func(master string) bool { return master == "master" }
	w.state.init()
	w.state.Wakes["master"] = Wake{Ticket: "p/first", Session: "session-1", MasterDelivered: true, Stuck: true, StuckDelivered: true}
	crit := w.ts[0]
	crit.Prio, crit.Key = "CRIT", "p/critical"
	w.ts = append(w.ts, crit)
	ns := w.step()
	for _, n := range ns {
		if n.Kind == KindWake || n.Kind == KindWakeRearm || n.Kind == KindWakeStuck {
			t.Fatalf("сигнал будильника на паузе: %+v", ns)
		}
	}
	if len(w.state.Wakes) != 0 || !has(ns, KindCrit, "master") {
		t.Fatalf("пауза должна снять будильник, сохранив CRIT: notices=%+v wakes=%+v", ns, w.state.Wakes)
	}
}

func TestWakeResumeSendsWakeOnFirstPass(t *testing.T) {
	w := newWakeWorld()
	paused := true
	w.view.Paused = func(master string) bool { return paused }
	w.state.init()
	w.state.Wakes["master"] = Wake{Ticket: "p/first", Session: "session-1", MasterDelivered: true, Stuck: true, StuckDelivered: true}
	if ns := w.step(); len(ns) != 0 || len(w.state.Wakes) != 0 {
		t.Fatalf("на паузе отметка должна быть снята: notices=%+v wakes=%+v", ns, w.state.Wakes)
	}
	paused = false
	ns := w.step()
	if !has(ns, KindWake, "master") {
		t.Fatal("после снятия паузы нужен новый будильник сразу", ns)
	}
}

func TestPausedAdminGetsNoOffers(t *testing.T) {
	w := freezeWorld()
	w.view.Paused = func(master string) bool { return master == "admin" }
	w.view.Alive = func(name string) bool { return name == "admin" }
	if ns := w.step(); has(ns, KindWakeAdmin, "admin") {
		t.Fatal("админу на паузе предложили проект", ns)
	}
}
func TestWakeBusyMasterSkipped(t *testing.T) {
	w := newWakeWorld()
	w.view.Free = func(string) bool { return false }
	if ns := w.step(); len(ns) != 0 || w.calls != 0 {
		t.Fatalf("%+v вызовов %d", ns, w.calls)
	}
}
func TestWakeNotWakeFreeSkipped(t *testing.T) {
	w := newWakeWorld()
	w.view.WakeFree = func(string) bool { return false }
	if ns := w.step(); len(ns) != 0 || w.calls != 0 {
		t.Fatalf("%+v вызовов %d", ns, w.calls)
	}
}

// Первым стоит тикет, взятый другим исполнителем (бойцом): будить не о чем.
func TestWakeFirstTakenByOtherSkipped(t *testing.T) {
	w := newWakeWorld()
	w.first.Status, w.first.Executor = "в работе", "worker-1"
	if ns := w.step(); len(ns) != 0 {
		t.Fatal(ns)
	}
	w.first.Executor = "master"
	if ns := w.step(); !has(ns, KindWake, "master") {
		t.Fatal("свой «в работе» будит", ns)
	}
}
func TestWakeEmptyOrErrorNoLetter(t *testing.T) {
	w := newWakeWorld()
	w.confirm(w.step())
	original := w.state.Wakes["master"]
	w.err, w.found = errors.New("ошибка"), false // как настоящий nextForQueue: found ложно, а отметку трогать нельзя
	if ns := w.step(); len(ns) != 0 || w.state.Wakes["master"] != original {
		t.Fatal(ns, w.state.Wakes)
	}
	w.err = nil
	if ns := w.step(); len(ns) != 0 || len(w.state.Wakes) != 0 {
		t.Fatal(ns, w.state.Wakes)
	}
}
func TestWakeSameFirstEscalatesOnce(t *testing.T) {
	w := newWakeWorld()
	w.confirm(w.step())
	w.turn = true
	ns := w.step()
	if len(ns) != 1 || !has(ns, KindWakeStuck, "admin") {
		t.Fatal(ns)
	}
	if !has(w.step(), KindWakeStuck, "admin") {
		t.Fatal("нет повтора при недоставке")
	}
	w.confirm(ns)
	if len(w.step()) != 0 || !w.state.Wakes["master"].Stuck {
		t.Fatal("сигнал повторился")
	}
	w.view.Now = w.view.Now.Add(wakeRearmAfter)
	ns = w.step()
	if len(ns) != 1 || !has(ns, KindWakeRearm, "master") {
		t.Fatal("после срока мастер должен получить новое письмо", ns)
	}
	prior := w.state.Wakes["master"]
	w.confirm(ns)
	updated := w.state.Wakes["master"]
	if !updated.Stuck || !updated.At.Equal(prior.At) || updated.Mode != prior.Mode || updated.RearmAt.IsZero() {
		t.Fatal("подтверждение перевзвода меняет только RearmAt", prior, updated)
	}
	if ns = w.step(); len(ns) != 0 {
		t.Fatal("админу повторно не отправлять по той же паре тикет/сессия", ns)
	}
}

func TestWakeStuckRearmsScenarioOwnWorkingTicket(t *testing.T) {
	w := newWakeWorld()
	w.view.Now = time.Date(2026, 12, 14, 9, 4, 0, 0, time.Local)
	w.first.Status, w.first.Executor = "в работе", "master"
	first := w.step()
	if len(first) != 1 || !has(first, KindWake, "master") {
		t.Fatal("свободному мастеру с его тикетом «в работе» уходит письмо", first)
	}
	w.confirm(first)
	w.turn = true
	stuck := w.step()
	if len(stuck) != 1 || !has(stuck, KindWakeStuck, "admin") {
		t.Fatal("после хода админу уходит «встал»", stuck)
	}
	w.confirm(stuck)
	w.view.Now = time.Date(2026, 12, 14, 10, 3, 59, 0, time.Local)
	if ns := w.step(); len(ns) != 0 {
		t.Fatal("до часа от письма перевзвода нет", ns)
	}
	w.view.Now = time.Date(2026, 12, 14, 10, 4, 0, 0, time.Local)
	rearm := w.step()
	if len(rearm) != 1 || !has(rearm, KindWakeRearm, "master") {
		t.Fatal("через час свободному мастеру снова уходит работа", rearm)
	}
	w.confirm(rearm)
	w.view.Now = time.Date(2026, 12, 14, 10, 7, 0, 0, time.Local)
	if ns := w.step(); len(ns) != 0 {
		t.Fatal("второго «встал» админу по тому же тикету/сессии нет", ns)
	}
}

func TestWakeRearmDeadlineStartsAtWakeNotAdminSignal(t *testing.T) {
	w := newWakeWorld()
	w.confirm(w.step())
	started := w.state.Wakes["master"].At
	w.turn = true
	w.view.Now = started.Add(20 * time.Minute)
	stuck := w.step()
	if len(stuck) != 1 || !has(stuck, KindWakeStuck, "admin") {
		t.Fatal("после хода сигнал админу", stuck)
	}
	w.confirm(stuck)
	w.view.Now = started.Add(wakeRearmAfter - time.Nanosecond)
	if ns := w.step(); len(ns) != 0 {
		t.Fatal("час отсчитывается от письма мастеру, не от сигнала админу", ns)
	}
	w.view.Now = started.Add(wakeRearmAfter)
	if ns := w.step(); len(ns) != 1 || !has(ns, KindWakeRearm, "master") {
		t.Fatal("перевзвод ровно через час от письма мастеру", ns)
	}
}

func TestWakeFailedRearmDeliveryDoesNotMoveDeadline(t *testing.T) {
	w := newWakeWorld()
	w.confirm(w.step())
	w.turn = true
	stuck := w.step()
	w.confirm(stuck)
	initial := w.state.Wakes["master"].At
	w.view.Now = initial.Add(wakeRearmAfter)
	rearm := w.step()
	if len(rearm) != 1 || !has(rearm, KindWakeRearm, "master") {
		t.Fatal("пора перевзводить", rearm)
	}
	w.confirmUnsent(rearm)
	if got := w.state.Wakes["master"].At; !got.Equal(initial) {
		t.Fatalf("неудачная доставка сдвинула срок: %s, исходный %s", got, initial)
	}
	if !w.state.Wakes["master"].RearmAt.IsZero() {
		t.Fatalf("неудачная доставка записала RearmAt: %s", w.state.Wakes["master"].RearmAt)
	}
	if again := w.step(); len(again) != 1 || !has(again, KindWakeRearm, "master") {
		t.Fatal("после отказа доставки перевзвод надо повторить", again)
	}
}

func TestWakeRearmsEachHourButStuckIsDeliveredOnce(t *testing.T) {
	w := newWakeWorld()
	w.confirm(w.step())
	w.turn = true
	w.confirm(w.step())
	for i := range 2 {
		w.view.Now = maxTime(w.state.Wakes["master"].At, w.state.Wakes["master"].RearmAt).Add(time.Hour)
		rearm := w.step()
		if len(rearm) != 1 || !has(rearm, KindWakeRearm, "master") {
			t.Fatalf("перевзвод %d: %+v", i+1, rearm)
		}
		wantRearmAt := w.view.Now
		w.confirm(rearm)
		if got := w.state.Wakes["master"].RearmAt; !got.Equal(wantRearmAt) {
			t.Fatalf("перевзвод %d сохраняет абсолютное время подтверждения: %s, ожидалось %s", i+1, got, wantRearmAt)
		}
		w.view.Now = w.state.Wakes["master"].RearmAt.Add(time.Hour - 5*time.Minute)
		if ns := w.step(); len(ns) != 0 {
			t.Fatalf("после перевзвода %d прошло лишь 55 минут", i+1)
		}
		w.view.Now = w.state.Wakes["master"].RearmAt.Add(time.Hour)
		ns := w.step()
		if len(ns) != 1 || !has(ns, KindWakeRearm, "master") {
			t.Fatalf("перевзвод %d по сроку от RearmAt: %+v", i+1, ns)
		}
		w.confirm(ns)
		if ns := w.step(); len(ns) != 0 {
			t.Fatalf("повторное «встал» %d: %+v", i+1, ns)
		}
	}
}

func (w *wakeWorld) reload(t *testing.T) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "state.json")
	if err := w.state.Save(path); err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadState(path)
	if err != nil {
		t.Fatal(err)
	}
	w.state = loaded
}

func (w *wakeWorld) expect(t *testing.T, kind, to string, serious bool) []Notice {
	t.Helper()
	ns := w.step()
	if len(ns) != 1 || !has(ns, kind, to) || ns[0].Serious != serious {
		t.Fatalf("ожидалось одно %s для %q (serious=%v), получено %+v", kind, to, serious, ns)
	}
	return ns
}

func TestWakeLogStuckCanDeliverAfterModeTurnsOn(t *testing.T) {
	for _, tc := range []struct {
		name    string
		serious bool
	}{
		{"projectLog", false},
		{"seriousButUnsent", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWakeWorld()
			w.view.Serious = func(string) bool { return tc.serious }
			w.confirmUnsent(w.expect(t, KindWake, "master", tc.serious))
			w.view.Serious = func(string) bool { return false }
			lastTurn := w.view.Now.Add(time.Minute)
			w.view.TurnAfter = func(_ string, at time.Time) bool { return lastTurn.After(at) }
			w.view.Now = lastTurn
			w.confirmUnsent(w.expect(t, KindWakeStuck, "admin", false))
			w.reload(t)
			if ns := w.step(); len(ns) != 0 {
				t.Fatal("записанный в log «встал» не повторяется", ns)
			}

			w.view.Serious = func(string) bool { return true }
			w.view.Now = lastTurn.Add(time.Hour)
			w.confirm(w.expect(t, KindWake, "master", true))
			w.reload(t)
			w.view.Now = w.view.Now.Add(2 * time.Hour)
			if ns := w.step(); len(ns) != 0 {
				t.Fatal("ход до настоящего письма не даёт ни сигнала, ни перевзвода", ns)
			}
			lastTurn = w.view.Now
			w.confirm(w.expect(t, KindWakeStuck, "admin", true))
			for range 3 {
				w.confirm(w.expect(t, KindWakeRearm, "master", true))
				if ns := w.step(); len(ns) != 0 {
					t.Fatal("после перевзвода админу не повторять сигнал", ns)
				}
				w.view.Now = w.view.Now.Add(time.Hour + time.Minute)
				lastTurn = w.view.Now
			}
		})
	}
}

func TestWakeOnLogStuckDeliveredOnceAfterModeTurnsOn(t *testing.T) {
	w := newWakeWorld()
	w.confirm(w.expect(t, KindWake, "master", true))
	w.turn = true
	w.view.Serious = func(string) bool { return false }
	w.confirmUnsent(w.expect(t, KindWakeStuck, "admin", false))
	w.reload(t)
	if ns := w.step(); len(ns) != 0 {
		t.Fatal("повторная запись в log", ns)
	}

	w.view.Serious = func(string) bool { return true }
	w.expect(t, KindWakeStuck, "admin", true) // отказ отправки, подтверждения нет
	w.confirm(w.expect(t, KindWakeStuck, "admin", true))
	w.reload(t)
	if ns := w.step(); len(ns) != 0 {
		t.Fatal("после доставки повторного «встал» нет", ns)
	}
	w.view.Now = w.view.Now.Add(time.Hour)
	w.confirm(w.expect(t, KindWakeRearm, "master", true))
	if ns := w.step(); len(ns) != 0 {
		t.Fatal("повторный сигнал после перевзвода", ns)
	}
}

func TestWakeLoggedStuckWaitsForRecipientAcrossRestart(t *testing.T) {
	w := newWakeWorld()
	w.confirm(w.expect(t, KindWake, "master", true))
	lastTurn := w.view.Now.Add(time.Minute)
	w.view.TurnAfter = func(_ string, at time.Time) bool { return lastTurn.After(at) }
	w.view.Now = lastTurn
	w.confirmUnsent(w.expect(t, KindWakeStuck, "admin", true))
	w.view.Alive = func(name string) bool { return name == "master" }
	w.view.Now = lastTurn.Add(2 * time.Hour)
	w.expect(t, KindUnreachable, "", true)
	w.reload(t)
	if ns := w.step(); len(ns) != 0 {
		t.Fatal("до возвращения адресата нет ни повторной строки, ни перевзвода", ns)
	}
	w.view.Alive = func(string) bool { return true }
	w.confirm(w.expect(t, KindWakeStuck, "admin", true))
	w.confirm(w.expect(t, KindWakeRearm, "master", true))
	if ns := w.step(); len(ns) != 0 {
		t.Fatal("после возвращения адресата сигнал доставляется один раз", ns)
	}
}

func TestWakeGlobalLogOverdueRearmHasNoNotice(t *testing.T) {
	w := newWakeWorld()
	w.confirm(w.step())
	w.turn = true
	w.confirm(w.step())
	w.view.Now = w.state.Wakes["master"].At.Add(2 * wakeRearmAfter)
	w.view.Serious = func(string) bool { return false } // queue.mode=log: перевзвод не создаёт ни письма, ни записи
	for i := range 3 {
		if ns := w.step(); len(ns) != 0 {
			t.Fatalf("глобальный log, проход %d должен быть тихим: %+v", i+1, ns)
		}
	}
	w.view.Serious = func(string) bool { return true }
	w.confirm(w.expect(t, KindWakeRearm, "master", true))
	if ns := w.step(); len(ns) != 0 {
		t.Fatal("после возврата в on перевзвод только один", ns)
	}
}

func TestWakeRearmConfirmationPreservesNoOne(t *testing.T) {
	w := newWakeWorld()
	w.state.Wakes = map[string]Wake{"master": {Ticket: w.first.Key, At: w.view.Now.Add(-2 * time.Hour), Mode: ModeOn, MasterDelivered: true, Session: w.session, Stuck: true, StuckDelivered: true, NoOne: true}}
	ns := w.step()
	if len(ns) != 1 || !has(ns, KindWakeRearm, "master") || !ns[0].Serious {
		t.Fatal("боевой перевзвод", ns)
	}
	w.confirm(ns)
	got := w.state.Wakes["master"]
	if !got.NoOne || !got.StuckDelivered || got.RearmAt.IsZero() {
		t.Fatalf("перевзвод не теряет ожидание NoOne: %+v", got)
	}
}

func TestWakeRearmConfirmationRequiresDeliveredStuck(t *testing.T) {
	w := newWakeWorld()
	w.state.Wakes = map[string]Wake{"master": {Ticket: w.first.Key, At: w.view.Now.Add(-2 * time.Hour), Mode: ModeOn, MasterDelivered: true, Session: w.session, Stuck: true}}
	w.state.Confirm(Notice{To: "master", Kind: KindWakeRearm, Key: w.first.Key, Session: w.session, Serious: true}, w.view)
	if got := w.state.Wakes["master"].RearmAt; !got.IsZero() {
		t.Fatalf("подтверждение перевзвода требует доставленный сигнал админу: %s", got)
	}
}

func TestWakeNoRecipientWaitsWithoutRepeatingUnreachable(t *testing.T) {
	w := newWakeWorld()
	w.view.Alive = func(name string) bool { return name == "master" }
	w.confirm(w.step())
	w.turn = true
	if ns := w.step(); len(ns) != 1 || !has(ns, KindUnreachable, "") {
		t.Fatal("без адресата одна запись недоступности", ns)
	}
	if ns := w.step(); len(ns) != 0 {
		t.Fatal("не повторять запись при каждом проходе", ns)
	}
	w.view.Now = w.state.Wakes["master"].At.Add(3 * wakeRearmAfter)
	if ns := w.step(); len(ns) != 0 {
		t.Fatal("ожидающий сигнал не заменяется перевзводом мастера", ns)
	}
	w.view.Alive = func(string) bool { return true }
	if ns := w.step(); len(ns) != 1 || !has(ns, KindWakeStuck, "admin") {
		t.Fatal("при возвращении адресата сигнал становится доступен", ns)
	}
}

func TestWakeOldStuckStateMigratesAndRearmsAfterDeadline(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	data := `{"wakes":{"master":{"ticket":"p/first","at":"2026-12-14T09:04:00Z","mode":"on","session":"session-1","stuck":true}}}`
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := LoadState(path)
	if err != nil {
		t.Fatal(err)
	}
	if s.WakeFormat != wakeFormatCurrent || !s.Wakes["master"].StuckDelivered {
		t.Fatalf("legacy stuck/on запись мигрирует в формат %d: %+v", wakeFormatCurrent, s)
	}
	afterLoad, err := os.ReadFile(path)
	if err != nil || !bytes.Equal([]byte(data), afterLoad) {
		t.Fatalf("LoadState не должен менять файл: %q, err=%v", afterLoad, err)
	}
	if !s.WakeMigrated() {
		t.Fatal("загрузчик сообщает обычному сохранению о миграции")
	}
	if err := s.Save(path); err != nil {
		t.Fatal(err)
	}
	var persisted struct {
		WakeFormat int `json:"wake_format"`
	}
	b, err := os.ReadFile(path)
	if err != nil || json.Unmarshal(b, &persisted) != nil || persisted.WakeFormat != wakeFormatCurrent {
		t.Fatalf("результат миграции сохранён с форматом %d: %s, err=%v", wakeFormatCurrent, b, err)
	}
	w := newWakeWorld()
	w.state = s
	w.view.Now = time.Date(2026, 12, 14, 10, 4, 0, 0, time.UTC)
	if ns := w.step(); len(ns) != 1 || !has(ns, KindWakeRearm, "master") {
		t.Fatal("мигрированная старая запись перевзводится после срока", ns)
	}
	if got := w.state.Wakes["master"]; !got.Stuck || !got.StuckDelivered {
		t.Fatalf("миграция помечает доставленный legacy stuck: %+v", got)
	}
}

func TestWakeOldLogStuckMigrationDoesNotInferDelivery(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	data := `{"wakes":{"master":{"ticket":"p/first","at":"2026-12-14T09:04:00Z","mode":"log","session":"session-1","stuck":true}}}`
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := LoadState(path)
	if err != nil {
		t.Fatal(err)
	}
	got := s.Wakes["master"]
	if s.WakeFormat != wakeFormatCurrent || !s.WakeMigrated() || !got.Stuck || got.Mode != ModeLog {
		t.Fatalf("legacy stuck/log запись мигрирует без изменения режима: %+v", s)
	}
	if got.MasterDelivered || got.StuckDelivered {
		t.Fatalf("режим log не подтверждает ни одну доставку: %+v", got)
	}
	w := newWakeWorld()
	w.state = s
	w.turn = true
	w.expect(t, KindWake, "master", true)
}

func TestWakeFormatOnePreservesPendingStuck(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	data := `{"wake_format":1,"wakes":{"master":{"ticket":"p/first","at":"2026-12-14T09:04:00Z","mode":"on","session":"session-1","stuck":true}}}`
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := LoadState(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := s.Wakes["master"]; !s.WakeMigrated() || s.WakeFormat != wakeFormatCurrent || !got.MasterDelivered || got.StuckDelivered {
		t.Fatalf("формат 1 не выводит факт доставки из stuck/on: %+v", s)
	}
	w := newWakeWorld()
	w.state = s
	w.view.Now = time.Date(2026, 12, 14, 10, 4, 0, 0, time.UTC)
	if ns := w.step(); len(ns) != 0 {
		t.Fatal("без хода и доставки «встал» перевзвода нет", ns)
	}
	w.reload(t)
	w.turn = true
	w.confirm(w.expect(t, KindWakeStuck, "admin", true))
	w.expect(t, KindWakeRearm, "master", true)
}

// Формат 1 уже записывал доставку «встал» отдельно: миграция её сохраняет, и после срока, сохранения и повторной
// загрузки админ «встал» второй раз не получает — мастеру уходит только перевзвод (ревью 1217-0938).
func TestWakeFormatOneKeepsDeliveredStuckAcrossSave(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	data := `{"wake_format":1,"wakes":{"master":{"ticket":"p/first","at":"2026-12-14T09:04:00Z","mode":"on","session":"session-1","stuck":true,"stuck_delivered":true}}}`
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := LoadState(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := s.Wakes["master"]; !s.WakeMigrated() || !got.MasterDelivered || !got.StuckDelivered {
		t.Fatalf("формат 1 сохраняет доставленный «встал»: %+v", got)
	}
	if err := s.Save(path); err != nil {
		t.Fatal(err)
	}
	if s, err = LoadState(path); err != nil {
		t.Fatal(err)
	}
	w := newWakeWorld()
	w.state = s
	w.turn = true
	w.view.Now = time.Date(2026, 12, 14, 10, 4, 0, 0, time.UTC)
	if ns := w.step(); len(ns) != 1 || !has(ns, KindWakeRearm, "master") {
		t.Fatal("после срока только перевзвод мастеру, без второго «встал»", ns)
	}
}

func TestWakeFormatSurvivesSaveAndLoad(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	s := State{WakeFormat: wakeFormatCurrent, Wakes: map[string]Wake{"master": {Ticket: "p/first", Mode: ModeOn, Stuck: true}}}
	if err := s.Save(path); err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadState(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := loaded.Wakes["master"]; loaded.WakeMigrated() || loaded.WakeFormat != wakeFormatCurrent || got.MasterDelivered || got.StuckDelivered {
		t.Fatalf("текущий формат не выводит доставку из mode и stuck: %+v", loaded)
	}
}
func TestWakeNoTurnNoEscalation(t *testing.T) {
	w := newWakeWorld()
	w.confirm(w.step())
	if ns := w.step(); len(ns) != 0 {
		t.Fatal(ns)
	}
}
func TestWakeNewFirstLettersAgain(t *testing.T) {
	w := newWakeWorld()
	w.confirm(w.step())
	w.turn = true
	w.confirm(w.step())
	w.first.Key = "p/second"
	ns := w.step()
	if !has(ns, KindWake, "master") {
		t.Fatal(ns)
	}
	w.confirm(ns)
	if w.state.Wakes["master"].Stuck || w.state.Wakes["master"].StuckDelivered {
		t.Fatal("смена первого тикета снимает отметки старого сигнала", w.state.Wakes)
	}
	if !w.state.Wakes["master"].RearmAt.IsZero() {
		t.Fatal("смена первого тикета снимает срок перевзвода", w.state.Wakes)
	}
}
func TestWakeNewSessionLettersAgain(t *testing.T) {
	w := newWakeWorld()
	w.confirm(w.step())
	w.turn = true
	w.confirm(w.step())
	w.session = "session-2"
	ns := w.step()
	if len(ns) != 1 || !has(ns, KindWake, "master") {
		t.Fatal(ns)
	}
	w.confirm(ns)
	if w.state.Wakes["master"].Stuck || w.state.Wakes["master"].StuckDelivered {
		t.Fatal("смена сессии снимает отметки старого сигнала", w.state.Wakes)
	}
}

func TestWakeStaleSessionStuckConfirmationIsIgnored(t *testing.T) {
	w := newWakeWorld()
	w.state.Wakes = map[string]Wake{"master": {Ticket: w.first.Key, At: w.view.Now, Mode: ModeOn, MasterDelivered: true, Session: "session-2"}}
	w.state.Confirm(Notice{Kind: KindWakeStuck, Master: "master", Key: w.first.Key, Session: "session-1", Serious: true}, w.view)
	got := w.state.Wakes["master"]
	if got.Stuck || got.StuckDelivered {
		t.Fatalf("устаревший сигнал другой сессии не меняет запись: %+v", got)
	}
}

func TestWakeStaleSessionRearmConfirmationIsIgnored(t *testing.T) {
	w := newWakeWorld()
	w.state.Wakes = map[string]Wake{"master": {Ticket: w.first.Key, At: w.view.Now.Add(-2 * time.Hour), Mode: ModeOn, MasterDelivered: true, Session: "session-2", Stuck: true, StuckDelivered: true}}
	w.state.Confirm(Notice{To: "master", Kind: KindWakeRearm, Key: w.first.Key, Session: "session-1", Serious: true}, w.view)
	got := w.state.Wakes["master"]
	if !got.RearmAt.IsZero() {
		t.Fatalf("устаревшая сессия не подтверждает перевзвод: %+v", got)
	}
}

func TestWakeRearmConfirmationRequiresMatchingTicket(t *testing.T) {
	w := newWakeWorld()
	w.state.Wakes = map[string]Wake{"master": {Ticket: w.first.Key, At: w.view.Now.Add(-2 * time.Hour), Mode: ModeOn, MasterDelivered: true, Session: w.session, Stuck: true, StuckDelivered: true}}
	w.state.Confirm(Notice{To: "master", Kind: KindWakeRearm, Key: "p/other", Session: w.session, Serious: true}, w.view)
	if got := w.state.Wakes["master"].RearmAt; !got.IsZero() {
		t.Fatalf("чужой тикет не подтверждает перевзвод: %+v", w.state.Wakes["master"])
	}
}

func TestWakeBlockedFirstIsNotWorkOrStuck(t *testing.T) {
	w := newWakeWorld()
	w.first.BlockedBy = []string{"blocker"}
	w.first.CanTake = true
	w.ts = append(w.ts, Ticket{Key: "p/blocker", Project: "p", Dir: "/p", Slug: "blocker", Master: "master", Status: "открыт"})
	w.view.WakeCandidates = func(string, string) ([]Ticket, error) { return []Ticket{w.first}, nil }
	w.state.Wakes = map[string]Wake{}
	w.state.Wakes["master"] = Wake{Ticket: w.first.Key, Session: w.session, At: w.view.Now.Add(-time.Hour)}
	w.turn = true
	if ns := w.step(); len(ns) != 0 {
		t.Fatal("заблокированный тикет не будит", ns, w.state.Wakes)
	}
	if _, exists := w.state.Wakes["master"]; exists {
		t.Fatal("запись старого будильника снята для заблокированного тикета", w.state.Wakes)
	}
}

func TestWakeBlockedFirstWithoutCandidatesClearsWake(t *testing.T) {
	w := newWakeWorld()
	w.first.BlockedBy = []string{"blocker"}
	w.ts = append(w.ts, Ticket{Key: "p/blocker", Project: "p", Dir: "/p", Slug: "blocker", Master: "master", Status: "открыт"})
	w.state.Wakes = map[string]Wake{}
	w.state.Wakes["master"] = Wake{Ticket: w.first.Key, Session: w.session, At: w.view.Now.Add(-time.Hour)}
	if ns := w.step(); len(ns) != 0 {
		t.Fatal("заблокированный первый тикет не будит", ns)
	}
	if _, exists := w.state.Wakes["master"]; exists {
		t.Fatal("запись будильника снята без списка кандидатов", w.state.Wakes)
	}
}

func TestWakeBlockedFirstUsesExternalAlsoAfterLocalCandidates(t *testing.T) {
	w := newWakeWorld()
	w.view.Home = "/home"
	w.first.BlockedBy = []string{"blocker"}
	w.ts = append(w.ts, Ticket{Key: "p/blocker", Project: "p", Dir: "/p", Slug: "blocker", Master: "master", Status: "открыт"})
	also := Ticket{Key: "p/JIRA-7", Project: "p", Dir: "/p", Slug: "JIRA-7", Status: "открыт", External: true, CanTake: true}
	w.first.WakeAlso = &also
	w.view.WakeCandidates = func(string, string) ([]Ticket, error) { return nil, nil }
	ns := w.step()
	if len(ns) != 1 || ns[0].Kind != KindWake || ns[0].Key != "p/JIRA-7" || !strings.Contains(ns[0].Line, "есть работа") {
		t.Fatalf("письмо по also: %+v", ns)
	}
}

func TestWakeBlockedFirstWithoutAlsoHasNoLetter(t *testing.T) {
	w := newWakeWorld()
	w.first.BlockedBy = []string{"blocker"}
	w.ts = append(w.ts, Ticket{Key: "p/blocker", Project: "p", Dir: "/p", Slug: "blocker", Master: "master", Status: "открыт"})
	w.view.WakeCandidates = func(string, string) ([]Ticket, error) { return nil, nil }
	if ns := w.step(); len(ns) != 0 {
		t.Fatalf("без also письмо неожиданно создано: %+v", ns)
	}
}

// Свободный локальный кандидат идёт раньше also: tk next ставит локальную группу выше внешней.
func TestWakeBlockedFirstPrefersLocalCandidateOverAlso(t *testing.T) {
	w := newWakeWorld()
	w.view.Home = "/home"
	w.first.BlockedBy = []string{"blocker"}
	w.ts = append(w.ts, Ticket{Key: "p/blocker", Project: "p", Dir: "/p", Slug: "blocker", Master: "master", Status: "открыт"})
	also := Ticket{Key: "p/JIRA-7", Project: "p", Dir: "/p", Slug: "JIRA-7", Status: "открыт", External: true, CanTake: true}
	w.first.WakeAlso = &also
	free := Ticket{Key: "p/free", Project: "p", Dir: "/p", Slug: "free", Status: "открыт", CanTake: true}
	w.view.WakeCandidates = func(string, string) ([]Ticket, error) { return []Ticket{free}, nil }
	if ns := w.step(); len(ns) != 1 || ns[0].Kind != KindWake || ns[0].Key != free.Key {
		t.Fatalf("письмо должно быть по локальному кандидату, не по also: %+v", ns)
	}
}

func TestWakeBlockedFirstClosedBlockerLetters(t *testing.T) {
	w := newWakeWorld()
	w.first.BlockedBy = []string{"blocker"}
	w.ts = append(w.ts, Ticket{Key: "p/blocker", Project: "p", Dir: "/p", Slug: "blocker", Master: "master", Status: "готово"})
	if ns := w.step(); !has(ns, KindWake, "master") {
		t.Fatal("закрытый блокер не держит тикет", ns)
	}
}

func TestWakeBlockedFirstSelectsNextTakeableCandidate(t *testing.T) {
	w := newWakeWorld()
	w.view.Home = "/home"
	w.first.BlockedBy = []string{"work/other/project-blocker"}
	w.ts = append(w.ts, Ticket{Key: "other/project-blocker", Project: "other", Dir: "/home/work/other", Slug: "project-blocker", Status: "открыт"})
	free := Ticket{Key: "p/free", Project: "p", Dir: "/p", Slug: "free", Status: "открыт", CanTake: true}
	w.view.WakeCandidates = func(string, string) ([]Ticket, error) {
		return []Ticket{{Key: "p/not-takeable", CanTake: false}, free}, nil
	}
	if ns := w.step(); len(ns) != 1 || ns[0].Kind != KindWake || ns[0].Key != free.Key {
		t.Fatal("письмо должно быть по свободному следующему тикету", ns)
	}
}

func TestWakeBlockedFirstCrossProjectBlockerBlocks(t *testing.T) {
	w := newWakeWorld()
	w.view.Home = "/home"
	w.first.BlockedBy = []string{"work/other/project-blocker"}
	w.first.CanTake = true
	w.ts = append(w.ts, Ticket{Key: "other/project-blocker", Project: "other", Dir: "/home/work/other", Slug: "project-blocker", Status: "открыт"})
	w.view.WakeCandidates = func(string, string) ([]Ticket, error) { return []Ticket{w.first}, nil }
	if ns := w.step(); len(ns) != 0 {
		t.Fatal("открытый блокер из другого проекта удерживает первый тикет", ns)
	}
	if _, exists := w.state.Wakes["master"]; exists {
		t.Fatal("запись будильника снята", w.state.Wakes)
	}
}

func TestWakeBlockedByMissingLinkDoesNotBlock(t *testing.T) {
	w := newWakeWorld()
	w.first.BlockedBy = []string{"not-in-pass"}
	if ns := w.step(); !has(ns, KindWake, "master") {
		t.Fatal("ссылка без тикета прохода не держит", ns)
	}
}
func TestWakeDeadProjectNone(t *testing.T) {
	w := newWakeWorld()
	w.view.Alive = func(string) bool { return false }
	if ns := w.step(); len(ns) != 0 || len(w.state.Wakes) != 0 || w.calls != 0 {
		t.Fatal(ns)
	}
}
func TestWakeHighSameRoundOneLetter(t *testing.T) {
	w := newWakeWorld()
	w.ts[0].Prio = "HIGH"
	w.ts[0].Created = w.view.Now
	if ns := w.step(); !has(ns, KindHigh, "master") || has(ns, KindWake, "master") || w.calls != 0 {
		t.Fatal(ns)
	}
}
func TestWakeWeekendOnlyCrit(t *testing.T) {
	w := newWakeWorld()
	w.view.Now = time.Date(2026, 11, 7, 12, 0, 0, 0, time.UTC)
	w.view.Rest = cyRest("/p")
	if ns := w.step(); len(ns) != 0 {
		t.Fatal(ns)
	}
	w.first.Prio = "CRIT"
	if ns := w.step(); !has(ns, KindWake, "master") {
		t.Fatal(ns)
	}
}

// Вопрос пользователю (q-…) в день отдыха будит, как CRIT: ответ «а» на карточку 39 дока вопросов ~/work, 23.11.
func TestWakeWeekendQuestion(t *testing.T) {
	w := newWakeWorld()
	w.view.Now = time.Date(2026, 11, 7, 12, 0, 0, 0, time.UTC)
	w.view.Rest = cyRest("/p")
	w.first.Slug = "q-release-tree"
	if ns := w.step(); !has(ns, KindWake, "master") {
		t.Fatal(ns)
	}
	w.first.Slug = "release-q-tree"
	if ns := w.step(); has(ns, KindWake, "master") {
		t.Fatal("q- не в начале имени — не вопрос", ns)
	}
}
func TestWakeLogModeThenLive(t *testing.T) {
	w := newWakeWorld()
	live := false
	w.view.Serious = func(string) bool { return live }
	ns := w.step()
	w.confirmUnsent(ns)
	if len(w.step()) != 0 {
		t.Fatal("повтор log")
	}
	live = true
	if ns = w.step(); !has(ns, KindWake, "master") || !ns[0].Serious {
		t.Fatal(ns)
	}
}
func TestWakeStatePersists(t *testing.T) {
	w := newWakeWorld()
	w.confirm(w.step())
	w.turn = true
	w.confirm(w.step())
	path := filepath.Join(t.TempDir(), "state.json")
	if err := w.state.Save(path); err != nil {
		t.Fatal(err)
	}
	s, err := LoadState(path)
	if err != nil {
		t.Fatal(err)
	}
	w.state = s
	if !w.state.Wakes["master"].Stuck || len(w.step()) != 0 {
		t.Fatal(w.state.Wakes)
	}
	w.view.Now = w.view.Now.Add(wakeRearmAfter)
	ns := w.step()
	if !has(ns, KindWakeRearm, "master") {
		t.Fatal("после загрузки stuck запись перевзводится", ns)
	}
	w.confirm(ns)
	path = filepath.Join(t.TempDir(), "rearmed.json")
	if err := w.state.Save(path); err != nil {
		t.Fatal(err)
	}
	s, err = LoadState(path)
	if err != nil {
		t.Fatal(err)
	}
	w.state = s
	w.view.Now = w.view.Now.Add(3 * time.Minute)
	if ns := w.step(); len(ns) != 0 || !w.state.Wakes["master"].Stuck {
		t.Fatal("после перезапуска админ не получает повторный сигнал", ns, w.state.Wakes)
	}
}

// Письмо велит запустить tk next: спрашивать надо папку, где мастер его запустит.
func TestWakeAsksProjectOfMasterCwd(t *testing.T) {
	w := newWakeWorld()
	other := w.ts[0]
	other.Project, other.Dir, other.Key = "a", "/a", "a/base"
	w.ts = append([]Ticket{other}, w.ts...)
	var asked []string
	w.view.Next = func(_, dir string) (Ticket, bool, error) { asked = append(asked, dir); return w.first, true, nil }
	w.view.Cwd = func(string) string { return "/p/sub" }
	if ns := w.step(); !has(ns, KindWake, "master") || len(asked) != 1 || asked[0] != "/p" {
		t.Fatal(ns, asked)
	}
	asked = nil
	w.view.Cwd = func(string) string { return "/elsewhere" }
	if w.step(); len(asked) != 1 || asked[0] != "/a" {
		t.Fatal("вне проектов — устойчивый порядок", asked)
	}
}

func TestWakeBusyKinds(t *testing.T) {
	for _, kind := range []string{KindCrit, KindCritCopy, KindHigh, KindHighAdmin, KindWake, KindWakeRearm, KindWakeStuck} {
		if !wakeBusy([]Notice{{To: "m", Kind: kind}})["m"] {
			t.Errorf("%s не будит", kind)
		}
	}
	if wakeBusy([]Notice{{To: "m", Kind: KindBack}})["m"] {
		t.Error("строка о закрытом — не повод молчать")
	}
}

// У настоящего ответа tk next поля Admin нет: сигнал идёт админу проекта, а не лиду.
func TestWakeStuckGoesToProjectAdmin(t *testing.T) {
	w := newWakeWorld()
	w.first.Admin = ""
	w.confirm(w.step())
	w.turn = true
	if ns := w.step(); len(ns) != 1 || !has(ns, KindWakeStuck, "admin") {
		t.Fatal(ns)
	}
}

// Доставлять некому (мастер и админ — один лид): строка в журнал один раз, а не каждый проход.
// Получатели вернулись — сигнал о вставшем мастере всё-таки уходит, один.
func TestWakeSignalAfterRecipientsReturn(t *testing.T) {
	w := newWakeWorld()
	back := false
	w.view.Alive = func(n string) bool { return n == "master" || back }
	w.confirm(w.step())
	w.turn = true
	ns := w.step()
	if len(ns) != 1 || ns[0].Kind != KindUnreachable {
		t.Fatal(ns)
	}
	path := filepath.Join(t.TempDir(), "state.json") // отметка переживает рестарт демона: строка не повторится
	if err := w.state.Save(path); err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadState(path)
	if err != nil {
		t.Fatal(err)
	}
	w.state = loaded
	if ns = w.step(); len(ns) != 0 {
		t.Fatal("строка после рестарта", ns)
	}
	back = true
	ns = w.step()
	if !has(ns, KindWakeStuck, "admin") {
		t.Fatal("вернувшемуся админу", ns)
	}
	w.confirm(ns)
	if ns = w.step(); len(ns) != 0 {
		t.Fatal("повтор", ns)
	}
}

// Проект известен только по папке: последний тикет исчез из tk ls, а будить мастера и админа всё равно надо.
func TestWakeProjectsWithoutListedTickets(t *testing.T) {
	w := newWakeWorld()
	projects := w.ts
	w.ts, w.view.Projects = nil, func() []Ticket { return projects }
	if ns := w.step(); !has(ns, KindWake, "master") {
		t.Fatal("мастеру", ns)
	}
	a := freezeWorld()
	projects = a.ts
	a.ts, a.view.Projects = nil, func() []Ticket { return projects }
	if ns := a.step(); !has(ns, KindWakeAdmin, "admin") {
		t.Fatal("админу", ns)
	}
}

func TestWakeNoOneToSignalOnce(t *testing.T) {
	w := newWakeWorld()
	w.ts[0].Master, w.ts[0].Admin, w.first.Admin = "lead", "lead", "lead"
	w.confirm(w.step())
	w.turn = true
	ns := w.step()
	if len(ns) != 1 || ns[0].Kind != KindUnreachable || !strings.Contains(ns[0].Line, "некому сообщить") {
		t.Fatal(ns)
	}
	if ns = w.step(); len(ns) != 0 {
		t.Fatal("повтор", ns)
	}
}

func TestWakeOwnInWorkAnyCase(t *testing.T) {
	w := newWakeWorld()
	w.first.Status, w.first.Executor = "в работе", "MASTER"
	if ns := w.step(); !has(ns, KindWake, "master") {
		t.Fatal(ns)
	}
}

func TestWakeMastersIndependent(t *testing.T) {
	w := newWakeWorld()
	other := w.ts[0]
	other.Project, other.Dir, other.Master, other.Key = "q", "/q", "other", "q/base"
	w.ts = append(w.ts, other)
	w.view.Next = func(name, dir string) (Ticket, bool, error) {
		return Ticket{Key: filepath.Base(dir) + "/first", Admin: "admin"}, name != "other" || w.found, nil
	}
	ns := w.step()
	if len(ns) != 2 || !has(ns, KindWake, "master") || !has(ns, KindWake, "other") {
		t.Fatal(ns)
	}
	w.confirm(ns)
	w.found = false
	w.step()
	if _, kept := w.state.Wakes["master"]; kept == false || len(w.state.Wakes) != 1 {
		t.Fatal("пустая очередь одного сняла отметку другого", w.state.Wakes)
	}
}

// «После письма мастер работал» — по времени отметки письма: ход до письма не делает мастера вставшим.
func TestWakeTurnBeforeLetterNoStuck(t *testing.T) {
	w := newWakeWorld()
	turnAt := w.view.Now.Add(-30 * time.Minute)
	w.view.TurnAfter = func(_ string, at time.Time) bool { return turnAt.After(at) }
	w.confirm(w.step())
	if got := w.state.Wakes["master"].At; !got.Equal(w.view.Now) {
		t.Fatalf("отметка письма %s, проход %s", got, w.view.Now)
	}
	w.view.Now = w.view.Now.Add(5 * time.Minute)
	if ns := w.step(); len(ns) != 0 {
		t.Fatal("ход до письма принят за ход после", ns)
	}
	turnAt = w.view.Now.Add(-time.Minute)
	if ns := w.step(); len(ns) != 1 || !has(ns, KindWakeStuck, "admin") {
		t.Fatal("ход после письма — сигнал «встал»", ns)
	}
}
