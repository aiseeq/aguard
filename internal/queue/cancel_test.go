package queue

import (
	"strings"
	"testing"
	"time"
)

func cancelTicket() Ticket {
	t := tick("MED", "в работе")
	t.Executor = "executor-a"
	return t
}

func TestCancelNotifiesOtherAuthorOnceAndKeepsBackNotice(t *testing.T) {
	w := newWorld(ModeOn)
	w.live["executor-a"], w.free["executor-a"] = true, true
	w.free["git-admin"] = true
	s := seeded(w)
	tk := cancelTicket()
	step(s, []Ticket{tk}, w)
	tk.Status, tk.CancelAuthor, tk.CancelReason, tk.CancelJournalRead = "отклонён", "executor-b", "пользователь отменил задачу", true
	tk.Back = "git-admin"
	ns := step(s, []Ticket{tk}, w)
	var cancel, back bool
	for _, n := range ns {
		if n.Kind == KindCancel && n.To == "executor-a" {
			cancel = n.Line == "aguard: отменён m/x — пользователь отменил задачу; бойцов по нему остановить"
		}
		if n.Kind == KindBack && n.To == "git-admin" && strings.HasPrefix(n.Line, "aguard: закрыт m/x (отклонён)") {
			back = true
		}
	}
	if !cancel || !back {
		t.Fatalf("отмена исполнителю и закрытие заказчику: %+v", ns)
	}
	if ns := step(s, []Ticket{tk}, w); len(ns) != 0 {
		t.Fatalf("повтор после подтверждения: %+v", ns)
	}
}

func TestCancelByExecutorIsSilent(t *testing.T) {
	w := newWorld(ModeOn)
	w.live["executor-a"], w.free["executor-a"] = true, true
	s := seeded(w)
	tk := cancelTicket()
	step(s, []Ticket{tk}, w)
	tk.Status, tk.CancelAuthor, tk.CancelReason, tk.CancelJournalRead = "отклонён", "executor-a", "сам отказался", true
	if ns := step(s, []Ticket{tk}, w); has(ns, KindCancel, "executor-a") {
		t.Fatalf("исполнитель отменил сам: %+v", ns)
	}
}

func TestUnreadableCancelJournalSendsWithUnknownAuthor(t *testing.T) {
	w := newWorld(ModeOn)
	w.live["executor-a"], w.free["executor-a"] = true, true
	s := seeded(w)
	tk := cancelTicket()
	step(s, []Ticket{tk}, w)
	tk.Status, tk.CancelJournalRead = "отклонён", true // парсер сообщил WARN и оставил автора неизвестным
	ns := step(s, []Ticket{tk}, w)
	if len(ns) != 1 || ns[0].Kind != KindCancel || ns[0].To != "executor-a" || !strings.Contains(ns[0].Line, "причина не указана") {
		t.Fatalf("неизвестный автор и причина не должны блокировать письмо: %+v", ns)
	}
}

func TestCancelWaitsUntilJournalRead(t *testing.T) {
	w := newWorld(ModeOn)
	w.live["executor-a"], w.free["executor-a"] = true, true
	s := seeded(w)
	tk := cancelTicket()
	step(s, []Ticket{tk}, w)
	tk.Status = "отклонён"
	if ns := step(s, []Ticket{tk}, w); has(ns, KindCancel, "executor-a") {
		t.Fatalf("отмена до чтения журнала: %+v", ns)
	}
	tk.CancelJournalRead, tk.CancelAuthor = true, "executor-b"
	if ns := step(s, []Ticket{tk}, w); !has(ns, KindCancel, "executor-a") {
		t.Fatalf("отмена после чтения журнала: %+v", ns)
	}
}

func TestUnknownAuthorIsNotSameAsMissingRecipient(t *testing.T) {
	w := newWorld(ModeOn)
	s := seeded(w)
	tk := cancelTicket()
	tk.Master = ""
	step(s, []Ticket{tk}, w)
	tk.Status, tk.CancelJournalRead = "отклонён", true
	step(s, []Ticket{tk}, w)
	w.now = w.now.Add(7 * 24 * time.Hour)
	if ns := step(s, []Ticket{tk}, w); !has(ns, KindCancelLost, "") {
		t.Fatalf("неизвестный автор при пустом получателе должен дойти до срока: %+v", ns)
	}
}

func TestTransferredByOtherAuthorNotifiesExecutor(t *testing.T) {
	w := newWorld(ModeOn)
	w.live["executor-a"], w.free["executor-a"] = true, true
	s := seeded(w)
	tk := cancelTicket()
	step(s, []Ticket{tk}, w)
	tk.Status, tk.CancelAuthor, tk.CancelReason, tk.CancelJournalRead = StatusTransferred, "executor-b", "перенос отменён пользователем", true
	if ns := step(s, []Ticket{tk}, w); !has(ns, KindCancel, "executor-a") {
		t.Fatalf("перенос чужой рукой: %+v", ns)
	}
}

func TestTransferredWithoutAuthorLogsOnceAndDoesNotEmail(t *testing.T) {
	w := newWorld(ModeOn)
	s := seeded(w)
	tk := cancelTicket()
	step(s, []Ticket{tk}, w)
	tk.Status, tk.CancelJournalRead = StatusTransferred, true
	ns := step(s, []Ticket{tk}, w)
	if len(ns) != 1 || ns[0].Kind != KindCancelUnknown || ns[0].To != "" {
		t.Fatalf("автор переноса неизвестен: %+v", ns)
	}
	if ns := step(s, []Ticket{tk}, w); len(ns) != 0 {
		t.Fatalf("строка об неизвестном авторе не повторяется: %+v", ns)
	}
}

func TestWorkingTicketFallsBackToProjectMaster(t *testing.T) {
	w := newWorld(ModeOn)
	w.live["executor-a"], w.free["executor-a"] = true, true
	s := seeded(w)
	tk := tick("LOW", "в работе")
	tk.Executor = ""
	tk.Master = "executor-a"
	step(s, []Ticket{tk}, w)
	tk.Status, tk.CancelAuthor, tk.CancelJournalRead = "отклонён", "executor-b", true
	if ns := step(s, []Ticket{tk}, w); !has(ns, KindCancel, "executor-a") {
		t.Fatalf("LOW без поля исполнителя запоминает мастера проекта: %+v", ns)
	}
}

func TestWaitingTicketTracksExecutor(t *testing.T) {
	w := newWorld(ModeOn)
	w.live["executor-a"], w.free["executor-a"] = true, true
	s := seeded(w)
	tk := cancelTicket()
	tk.Status = "ждёт"
	step(s, []Ticket{tk}, w)
	tk.Status, tk.CancelAuthor, tk.CancelJournalRead = "отклонён", "executor-b", true
	if ns := step(s, []Ticket{tk}, w); !has(ns, KindCancel, "executor-a") {
		t.Fatalf("отмена после «ждёт»: %+v", ns)
	}
}

func TestWaitingTicketWithoutExecutorDoesNotFallbackOrNotify(t *testing.T) {
	w := newWorld(ModeOn)
	s := seeded(w)
	tk := tick("MED", "ждёт")
	tk.Master = "m-master"
	step(s, []Ticket{tk}, w)
	if st := s.Tickets[tk.Key]; st != nil {
		t.Fatalf("отложенный без исполнителя не должен создавать состояние: %+v", st)
	}
	tk.Status, tk.CancelAuthor, tk.CancelJournalRead = "отклонён", "lead", true
	if ns := step(s, []Ticket{tk}, w); has(ns, KindCancel, "m-master") {
		t.Fatalf("отмена тикета, который никто не взял: %+v", ns)
	}
}

func TestWaitingTicketWithoutExecutorIsSkippedInFrozenDeadProject(t *testing.T) {
	w := newWorld(ModeOn)
	w.live["m-master"] = false
	s := seeded(w)
	v := w.view()
	v.Frozen = func(string) (bool, error) { return true, nil }
	tk := tick("MED", "ждёт")
	tk.Dir = "/m"
	s.ProjectWakes[tk.Dir] = ProjectWake{Ticket: "m/old"}
	s.Wakes[tk.Master] = Wake{Ticket: "m/old"}
	active := map[string]bool{}
	st, eligible := s.prepareTicket(tk, v, true, active)
	if eligible || st != nil || s.Tickets[tk.Key] != nil || len(s.ProjectWakes) != 0 || len(s.Wakes) != 0 {
		t.Fatalf("отложенный без исполнителя в замороженном проекте не создаёт состояние: state=%+v eligible=%v", st, eligible)
	}
}

func TestWaitingHighWithoutExecutorCreatesState(t *testing.T) {
	w := newWorld(ModeOn)
	s := seeded(w)
	tk := tick("HIGH", "ждёт")
	if _, eligible := s.prepareTicket(tk, w.view(), true, map[string]bool{}); !eligible {
		t.Fatal("HIGH «ждёт» без исполнителя сохраняет обычное состояние")
	}
	if s.Tickets[tk.Key] == nil {
		t.Fatal("состояние HIGH «ждёт» не создано")
	}
}

func TestReopenedTicketCanNotifyBackAgain(t *testing.T) {
	w := newWorld(ModeOn)
	w.free["git-admin"] = true
	s := seeded(w)
	tk := tick("MED", "готово")
	tk.Back = "git-admin"
	if ns := step(s, []Ticket{tk}, w); !has(ns, KindBack, "git-admin") {
		t.Fatalf("первое закрытие уведомляет заказчика: %+v", ns)
	}
	tk.Status = "в работе"
	step(s, []Ticket{tk}, w)
	tk.Status = "готово"
	if ns := step(s, []Ticket{tk}, w); !has(ns, KindBack, "git-admin") {
		t.Fatalf("после переоткрытия второе закрытие снова уведомляет заказчика: %+v", ns)
	}
}

// HIGH открыт → отклонён без заказчика, не будучи в работе → взят → отпущен: мастер снова получает строку HIGH,
// как до запоминания исполнителя (запись отклонённого не из работы не держится).
func TestHighRejectedThenReleasedNotifiesMasterAgain(t *testing.T) {
	w := newWorld(ModeOn)
	w.free["m-master"] = true
	s := seeded(w)
	high := freshHigh(w, time.Hour)
	if ns := step(s, []Ticket{high}, w); !has(ns, KindHigh, "m-master") {
		t.Fatalf("первое открытие HIGH: %+v", ns)
	}
	high.Status = "отклонён"
	step(s, []Ticket{high}, w)
	high.Status = "в работе"
	step(s, []Ticket{high}, w)
	high.Status = "открыт"
	if ns := step(s, []Ticket{high}, w); !has(ns, KindHigh, "m-master") {
		t.Fatalf("HIGH снова открыт после отклонения и взятия: %+v", ns)
	}
}

func TestWorkingMEDThenOldHighOpenDoesNotNotifyAdmin(t *testing.T) {
	w := newWorld(ModeOn)
	w.live["executor-a"], w.free["m-master"] = true, true
	s := seeded(w)
	tk := tick("MED", "в работе")
	tk.Executor = "executor-a"
	step(s, []Ticket{tk}, w)
	w.now = w.now.Add(5 * time.Hour)
	tk.Status, tk.Prio = "открыт", "HIGH"
	if ns := step(s, []Ticket{tk}, w); has(ns, KindHighAdmin, "git-admin") {
		t.Fatalf("прошлая работа считается взятием и сбрасывает старый Seen: %+v", ns)
	}
}

func TestFrozenDeadMasterWorkingTicketDropsWakesAndKeepsState(t *testing.T) {
	w := newWorld(ModeOn)
	w.live["m-master"] = false
	s := seeded(w)
	v := w.view()
	v.Frozen = func(string) (bool, error) { return true, nil }
	tk := cancelTicket()
	tk.Dir = "/m"
	s.ProjectWakes[tk.Dir] = ProjectWake{Ticket: "m/old"}
	s.Wakes[tk.Master] = Wake{Ticket: "m/old"}
	active := map[string]bool{}
	st, eligible := s.prepareTicket(tk, v, true, active)
	if !eligible || st == nil || !st.Working || s.Tickets[tk.Key] != st {
		t.Fatalf("working тикет продолжает обработку после очистки wake: state=%+v eligible=%v", st, eligible)
	}
	if len(s.ProjectWakes) != 0 || len(s.Wakes) != 0 {
		t.Fatalf("замороженный проект очистил wake даже для working тикета: project=%+v sessions=%+v", s.ProjectWakes, s.Wakes)
	}
}

func TestFrozenDeadMasterNonworkingTicketRemainsSkipped(t *testing.T) {
	w := newWorld(ModeOn)
	w.live["m-master"] = false
	s := seeded(w)
	v := w.view()
	v.Frozen = func(string) (bool, error) { return true, nil }
	tk := tick("HIGH", "открыт")
	active := map[string]bool{}
	st, eligible := s.prepareTicket(tk, v, true, active)
	if eligible || st != nil || s.Tickets[tk.Key] != nil {
		t.Fatalf("неработающий тикет замороженного проекта не получает state: state=%+v eligible=%v", st, eligible)
	}
}

func TestDeadExecutorFallsBackToProjectMaster(t *testing.T) {
	w := newWorld(ModeOn)
	w.live["project-master"], w.free["project-master"] = true, false // занятый мастер тоже получает отмену сразу
	s := seeded(w)
	tk := cancelTicket()
	tk.Master, tk.Executor = "project-master", "dead-executor"
	step(s, []Ticket{tk}, w)
	w.live["dead-executor"] = false
	tk.Status, tk.CancelAuthor, tk.CancelJournalRead = "отклонён", "other-author", true
	if ns := step(s, []Ticket{tk}, w); !has(ns, KindCancel, "project-master") {
		t.Fatalf("мёртвый исполнитель: %+v", ns)
	}
}

func TestDeadExecutorDoesNotNotifyMasterWhoCancelled(t *testing.T) {
	w := newWorld(ModeOn)
	w.live["project-master"], w.free["project-master"] = true, true
	s := seeded(w)
	tk := cancelTicket()
	tk.Master, tk.Executor = "project-master", "dead-executor"
	step(s, []Ticket{tk}, w)
	w.live["dead-executor"] = false
	tk.Status, tk.CancelAuthor, tk.CancelJournalRead = "отклонён", "project-master", true
	if ns := step(s, []Ticket{tk}, w); has(ns, KindCancel, "project-master") {
		t.Fatalf("мастер сам отменил: %+v", ns)
	}
}

func TestCancelWaitsThroughProjectRest(t *testing.T) {
	w := newWorld(ModeOn)
	w.now = at("2026-11-07T10:00:00+01:00")
	w.rest = cyRest("/h/work")
	w.live["executor-a"], w.free["executor-a"] = true, true
	s := seeded(w)
	tk := cancelTicket()
	tk.Dir = "/h/work/project"
	step(s, []Ticket{tk}, w)
	tk.Status, tk.CancelAuthor, tk.CancelJournalRead = "отклонён", "executor-b", true
	if ns := step(s, []Ticket{tk}, w); has(ns, KindCancel, "executor-a") {
		t.Fatalf("в день отдыха письмо отложено: %+v", ns)
	}
	w.now = at("2026-11-09T10:00:00+01:00")
	if ns := step(s, []Ticket{tk}, w); !has(ns, KindCancel, "executor-a") {
		t.Fatalf("после дня отдыха письмо идёт: %+v", ns)
	}
}

// Снятый вопрос пользователю (q-…) в день отдыха — письмо исполнителю сразу: карточка вопроса уже в доке.
func TestCancelQuestionInRestGoes(t *testing.T) {
	w := newWorld(ModeOn)
	w.now = at("2026-11-07T10:00:00+01:00")
	w.rest = cyRest("/h/work")
	w.live["executor-a"], w.free["executor-a"] = true, true
	s := seeded(w)
	tk := cancelTicket()
	tk.Dir, tk.Slug = "/h/work", "q-release-tree"
	step(s, []Ticket{tk}, w)
	tk.Status, tk.CancelAuthor, tk.CancelJournalRead = "отклонён", "executor-b", true
	if ns := step(s, []Ticket{tk}, w); !has(ns, KindCancel, "executor-a") {
		t.Fatalf("снятый вопрос в день отдыха — письмо сразу: %+v", ns)
	}
}

func TestCancelReachesBusyExecutorAndReportsExpiredDelivery(t *testing.T) {
	w := newWorld(ModeOn)
	w.live["executor-a"], w.free["executor-a"] = true, false
	s := seeded(w)
	tk := cancelTicket()
	step(s, []Ticket{tk}, w)
	tk.Status, tk.CancelAuthor, tk.CancelJournalRead = "отклонён", "executor-b", true
	if ns := step(s, []Ticket{tk}, w); !has(ns, KindCancel, "executor-a") {
		t.Fatalf("занятому исполнителю отмена уходит на первом проходе: %+v", ns)
	}
	if ns := step(s, []Ticket{tk}, w); has(ns, KindCancel, "executor-a") {
		t.Fatalf("отмену не повторять: %+v", ns)
	}

	s2 := seeded(w)
	tk2 := cancelTicket()
	step(s2, []Ticket{tk2}, w)
	tk2.Status, tk2.CancelAuthor, tk2.CancelJournalRead = "отклонён", "executor-b", true
	// Ни исполнителя, ни мастера в сети: письму некуда уйти, через 7 суток — KindCancelLost.
	w.live["executor-a"], w.free["executor-a"], w.live["m-master"] = false, false, false
	step(s2, []Ticket{tk2}, w)
	w.now = w.now.Add(7 * 24 * time.Hour)
	if ns := step(s2, []Ticket{tk2}, w); !has(ns, KindCancelLost, "") {
		t.Fatalf("просроченная доставка должна попасть в журнал: %+v", ns)
	}
	if ns := step(s2, []Ticket{tk2}, w); has(ns, KindCancelLost, "") {
		t.Fatalf("просроченную доставку не повторять: %+v", ns)
	}
}

func TestCancelSeedDoesNotNotifyAlreadyClosedTicket(t *testing.T) {
	w := newWorld(ModeOn)
	w.free["git-admin"] = true
	s := &State{}
	tk := cancelTicket()
	tk.Status, tk.CancelAuthor, tk.CancelReason, tk.CancelJournalRead, tk.Back = "отклонён", "executor-b", "до запуска", true, "git-admin"
	if ns := step(s, []Ticket{tk}, w); len(ns) != 0 {
		t.Fatalf("закрытый до первого прохода засевается молча: %+v", ns)
	}
	if ns := step(s, []Ticket{tk}, w); len(ns) != 0 {
		t.Fatalf("посев закрытия сохраняется: %+v", ns)
	}
}

func TestCancelNeedsRememberedExecutor(t *testing.T) {
	w := newWorld(ModeOn)
	s := &State{Seeded: true}
	tk := cancelTicket()
	tk.Status, tk.CancelAuthor, tk.CancelJournalRead = "отклонён", "executor-b", true
	if ns := step(s, []Ticket{tk}, w); has(ns, KindCancel, "executor-a") {
		t.Fatalf("без сохранённого исполнителя письма нет: %+v", ns)
	}
}

func TestCancelAfterReopenCanNotifyAgain(t *testing.T) {
	w := newWorld(ModeOn)
	w.live["executor-a"], w.free["executor-a"] = true, true
	s := seeded(w)
	tk := tick("HIGH", "в работе")
	tk.Executor = "executor-a"
	step(s, []Ticket{tk}, w)
	tk.Status, tk.CancelAuthor, tk.CancelJournalRead = "отклонён", "executor-b", true
	if ns := step(s, []Ticket{tk}, w); !has(ns, KindCancel, "executor-a") {
		t.Fatalf("первая отмена: %+v", ns)
	}
	w.now = w.now.Add(8 * 24 * time.Hour)
	tk.Status, tk.CancelJournalRead = "открыт", false
	w.free["m-master"] = false
	step(s, []Ticket{tk}, w)
	tk.Status = "в работе"
	step(s, []Ticket{tk}, w)
	tk.Status, tk.CancelAuthor, tk.CancelJournalRead = "отклонён", "executor-c", true
	if ns := step(s, []Ticket{tk}, w); !has(ns, KindCancel, "executor-a") {
		t.Fatalf("повторная отмена после переоткрытия: %+v", ns)
	}
}

func TestOpenAfterWorkClearsWorkingHistory(t *testing.T) {
	w := newWorld(ModeOn)
	w.live["executor-a"], w.free["executor-a"] = true, true
	s := seeded(w)
	tk := tick("HIGH", "в работе")
	tk.Executor = "executor-a"
	step(s, []Ticket{tk}, w)
	tk.Status = "открыт"
	w.free["m-master"] = false
	step(s, []Ticket{tk}, w)
	tk.Status, tk.CancelAuthor, tk.CancelJournalRead = "отклонён", "executor-b", true
	if ns := step(s, []Ticket{tk}, w); has(ns, KindCancel, "executor-a") {
		t.Fatalf("отмена после возврата в открыто не считается переходом из работы: %+v", ns)
	}
}

func TestRejectedWithoutWorkDoesNotCreateState(t *testing.T) {
	w := newWorld(ModeOn)
	s := seeded(w)
	tk := tick("MED", "отклонён")
	if ns := step(s, []Ticket{tk}, w); len(ns) != 0 {
		t.Fatalf("отклонён без истории работы: %+v", ns)
	}
	if _, exists := s.Tickets[tk.Key]; exists {
		t.Fatalf("лишнее состояние создано: %+v", s.Tickets[tk.Key])
	}
}

func TestCancelJournalIsReadOnlyForTrackedPendingRejection(t *testing.T) {
	w := newWorld(ModeOn)
	s := seeded(w)
	tk := cancelTicket()
	if s.NeedsCancelJournal(Ticket{Key: tk.Key, Status: "отклонён"}) {
		t.Fatal("отклонён без состояния не требует чтения файла")
	}
	step(s, []Ticket{tk}, w)
	tk.Status = "отклонён"
	if !s.NeedsCancelJournal(tk) {
		t.Fatal("для перехода из работы журнал нужно прочитать")
	}
	s.RememberCancelJournal(tk.Key, "other-author", "отменить")
	if s.NeedsCancelJournal(tk) {
		t.Fatal("после чтения журнал не перечитывается на каждом проходе")
	}
	author, reason, ok := s.CancelJournal(tk.Key)
	if !ok || author != "other-author" || reason != "отменить" {
		t.Fatalf("сохранённые сведения журнала: %q %q %v", author, reason, ok)
	}
	tk.Status = "в работе"
	step(s, []Ticket{tk}, w)
	if _, _, ok := s.CancelJournal(tk.Key); ok || !s.NeedsCancelJournal(Ticket{Key: tk.Key, Status: "отклонён"}) {
		t.Fatal("возврат в работу сбрасывает кеш автора и причины журнала")
	}
}

func TestNeedsCancelJournalRequiresWorkingAndUnsentState(t *testing.T) {
	s := seeded(newWorld(ModeOn))
	tk := Ticket{Key: "p/x", Status: "отклонён"}
	s.Tickets[tk.Key] = &ticketState{Executor: "exec", Working: false}
	if s.NeedsCancelJournal(tk) {
		t.Fatal("без истории работы файл тикета читать не нужно")
	}
	s.Tickets[tk.Key].Working, s.Tickets[tk.Key].CancelSent = true, true
	if s.NeedsCancelJournal(tk) {
		t.Fatal("после отправки файл тикета перечитывать не нужно")
	}
}

func TestNeedsCancelJournalForPendingBackNotice(t *testing.T) {
	s := seeded(newWorld(ModeOn))
	tk := Ticket{Key: "p/x", Status: "отклонён", Back: "back", Slug: "x"}
	s.Tickets[tk.Key] = &ticketState{}
	if !s.NeedsCancelJournal(tk) {
		t.Fatal("автора нужно прочитать для ожидающего письма заказчику")
	}
	tk.Slug = "q-x"
	if s.NeedsCancelJournal(tk) {
		t.Fatal("журнал отклонения q-тикета для письма заказчику читать не нужно")
	}
	tk.Slug = "x"
	s.Tickets[tk.Key].BackSent = true
	if s.NeedsCancelJournal(tk) {
		t.Fatal("после письма заказчику журнал повторно читать не нужно")
	}
}

func TestDeliveredWakeCancellationLifecycle(t *testing.T) {
	w := newWorld(ModeOn)
	w.live["m-master"], w.free["m-master"] = true, true
	tk := tick("MED", "открыт")
	tk.Dir = "/m"
	view := w.view()
	view.WakeFree = func(string) bool { return true }
	view.Session = func(string) string { return "session-1" }
	view.Next = func(string, string) (Ticket, bool, error) { return tk, true, nil }
	s := seeded(w)
	view = w.view()
	view.WakeFree = func(string) bool { return true }
	view.Session = func(string) string { return "session-1" }
	view.Next = func(string, string) (Ticket, bool, error) { return tk, true, nil }
	ns := s.Step([]Ticket{tk}, view)
	if !has(ns, KindWake, "m-master") {
		t.Fatalf("будильник мастеру: %+v", ns)
	}
	s.Confirm(ns[0], view)
	if d, ok := s.Delivered[tk.Key]; !ok || d.To != "m-master" {
		t.Fatalf("подтверждённая доставка не сохранена отдельно: %+v", s.Delivered)
	}
	if _, ok := s.Tickets[tk.Key]; ok {
		t.Fatalf("будильник MED создал ticketState: %+v", s.Tickets[tk.Key])
	}

	rejected := tk
	rejected.Status = "отклонён"
	if !s.NeedsCancelJournal(rejected) {
		t.Fatal("доставленный MED требует чтения журнала отклонения")
	}
	s.RememberCancelJournal(tk.Key, "other-author", "проверка причины")
	author, reason, ok := s.CancelJournal(tk.Key)
	if !ok || author != "other-author" || reason != "проверка причины" {
		t.Fatalf("журнал доставки закеширован отдельно: %q %q %v", author, reason, ok)
	}
	rejected.CancelAuthor, rejected.CancelReason, rejected.CancelJournalRead = author, reason, true
	view.Alive = func(name string) bool { return name == "m-master" }
	ns = s.Step([]Ticket{rejected}, view)
	if len(ns) != 1 || ns[0].Kind != KindCancel || ns[0].To != "m-master" || !strings.Contains(ns[0].Line, "проверка причины") {
		t.Fatalf("отмена доставленного тикета мастеру: %+v", ns)
	}
	s.Confirm(ns[0], view)
	view.Next = func(string, string) (Ticket, bool, error) { return Ticket{}, false, nil }
	if ns := s.Step([]Ticket{rejected}, view); len(ns) != 0 {
		t.Fatalf("повтор отмены: %+v", ns)
	}
}

func TestLogOnlyWakeDoesNotCreateDelivery(t *testing.T) {
	s := State{}
	v := newWorld(ModeOn).view()
	n := Notice{Kind: KindWake, Key: "m/x", To: "m-master", Session: "session-1", Serious: true}
	s.ConfirmUnsent(n, v)
	if len(s.Delivered) != 0 {
		t.Fatalf("логовое письмо записано как доставленное: %+v", s.Delivered)
	}
	if s.Wakes["m-master"].Ticket != n.Key {
		t.Fatalf("обычная wake-отметка не сохранена: %+v", s.Wakes)
	}
}

func TestDeliveredWakeCancellationByDeadRecipientIsSilent(t *testing.T) {
	w := newWorld(ModeOn)
	w.live["m-master"], w.free["m-master"] = true, true
	tk := tick("MED", "открыт")
	tk.Dir = "/m"
	view := w.view()
	view.WakeFree = func(string) bool { return true }
	view.Session = func(string) string { return "session-1" }
	view.Next = func(string, string) (Ticket, bool, error) { return tk, true, nil }
	s := seeded(w)
	ns := s.Step([]Ticket{tk}, view)
	s.Confirm(ns[0], view)
	w.live["m-master"] = false
	tk.Status, tk.CancelAuthor, tk.CancelJournalRead = "отклонён", "m-master", true
	view.Next = func(string, string) (Ticket, bool, error) { return Ticket{}, false, nil }
	if ns := s.Step([]Ticket{tk}, view); has(ns, KindCancel, "m-master") {
		t.Fatalf("мёртвый адресат сам отменил, мастеру писать нельзя: %+v", ns)
	}
	w.live["m-master"] = true
	if ns := s.Step([]Ticket{tk}, w.view()); has(ns, KindCancel, "m-master") {
		t.Fatalf("получатель доставки отклонил сам, мастеру не писать: %+v", ns)
	}
}

func TestUndeliveredOrNonFirstOpenTicketDoesNotNotifyOnRejection(t *testing.T) {
	w := newWorld(ModeOn)
	w.live["m-master"], w.free["m-master"] = true, true
	tk := tick("MED", "открыт")
	tk.Dir = "/m"
	view := w.view()
	view.WakeFree = func(string) bool { return true }
	view.Session = func(string) string { return "session-1" }
	view.Next = func(string, string) (Ticket, bool, error) { return tk, true, nil }
	s := seeded(w)
	// Passer-by was not the first tk next ticket, so the confirmed wake has a different key.
	first := tk
	first.Key = "m/first"
	view.Next = func(string, string) (Ticket, bool, error) { return first, true, nil }
	ns := s.Step([]Ticket{tk}, view)
	s.Confirm(ns[0], view)
	tk.Status, tk.CancelAuthor, tk.CancelJournalRead = "отклонён", "other-author", true
	if ns := s.Step([]Ticket{tk}, view); has(ns, KindCancel, "m-master") {
		t.Fatalf("не первый тикет не должен уведомлять: %+v", ns)
	}

	unsent := &State{Seeded: true}
	open := tk
	open.Status = "открыт"
	view.Next = func(string, string) (Ticket, bool, error) { return open, true, nil }
	ns = unsent.Step([]Ticket{open}, view)
	if !has(ns, KindWake, "m-master") {
		t.Fatalf("ожидаемый неподтверждённый будильник: %+v", ns)
	}
	view.Alive = func(name string) bool { return name == "m-master" }
	view.Next = func(string, string) (Ticket, bool, error) { return Ticket{}, false, nil }
	if ns := unsent.Step([]Ticket{tk}, view); has(ns, KindCancel, "m-master") {
		t.Fatalf("неподтверждённая доставка не должна уведомлять: %+v", ns)
	}
}

func TestCritCopyDoesNotChangeDeliveredRecipient(t *testing.T) {
	w := newWorld(ModeOn)
	tk := tick("MED", "отклонён")
	tk.CancelAuthor, tk.CancelReason, tk.CancelJournalRead = "other-author", "причина", true
	s := seeded(w)
	view := w.view()
	s.Confirm(Notice{Kind: KindCrit, Key: tk.Key, To: "m-master", Serious: true}, view)
	s.Confirm(Notice{Kind: KindCritCopy, Key: tk.Key, To: "lead", Serious: true}, view)
	if d := s.Delivered[tk.Key]; d.To != "m-master" {
		t.Fatalf("копия лида перезаписала адресата: %+v", d)
	}
	if ns := step(s, []Ticket{tk}, w); !has(ns, KindCancel, "m-master") || has(ns, KindCancel, "lead") {
		t.Fatalf("отмена должна идти мастеру, не лиду: %+v", ns)
	}
}

func TestDeliveredCancellationFallsBackWhenRecipientDies(t *testing.T) {
	w := newWorld(ModeOn)
	tk := tick("MED", "отклонён")
	tk.CancelAuthor, tk.CancelReason, tk.CancelJournalRead = "other-author", "причина", true
	s := seeded(w)
	s.Confirm(Notice{Kind: KindCrit, Key: tk.Key, To: "lead", Serious: true}, w.view())
	w.live["lead"] = false
	if ns := step(s, []Ticket{tk}, w); !has(ns, KindCancel, "m-master") {
		t.Fatalf("мертвый получатель должен переключиться на мастера проекта: %+v", ns)
	}
}

func TestDeliveredWakeIsClearedOnReopenAndCanNotifyAgain(t *testing.T) {
	w := newWorld(ModeOn)
	w.live["m-master"], w.free["m-master"] = true, true
	tk := tick("MED", "открыт")
	tk.Dir = "/m"
	view := w.view()
	view.WakeFree = func(string) bool { return true }
	view.Session = func(string) string { return "session-1" }
	view.Next = func(string, string) (Ticket, bool, error) { return tk, true, nil }
	s := seeded(w)
	ns := s.Step([]Ticket{tk}, view)
	s.Confirm(ns[0], view)
	tk.Status, tk.CancelAuthor, tk.CancelJournalRead = "отклонён", "other-author", true
	ns = s.Step([]Ticket{tk}, view)
	s.Confirm(ns[0], view)
	tk.Status = "открыт"
	if _, ok := s.Delivered[tk.Key]; ok {
		t.Fatalf("переоткрытие сбросило доставку: %+v", s.Delivered[tk.Key])
	}
	ns = s.Step([]Ticket{tk}, view)
	if !has(ns, KindWake, "m-master") {
		t.Fatalf("переоткрытие получает новый будильник в той же сессии: %+v", ns)
	}
	s.Confirm(ns[0], view)
	view.Next = func(string, string) (Ticket, bool, error) { return Ticket{}, false, nil }
	tk.Status, tk.CancelAuthor, tk.CancelJournalRead = "отклонён", "other-author", true
	if ns := s.Step([]Ticket{tk}, view); !has(ns, KindCancel, "m-master") {
		t.Fatalf("повторно отклонённый доставленный тикет уведомляет: %+v", ns)
	}
}

func TestDeliveredMEDPromotedToHighStartsHighClockAtPromotion(t *testing.T) {
	w := newWorld(ModeOn)
	w.free["m-master"] = true
	tk := tick("MED", "открыт")
	tk.Dir = "/m"
	view := w.view()
	view.WakeFree = func(string) bool { return true }
	view.Session = func(string) string { return "session-1" }
	view.Next = func(string, string) (Ticket, bool, error) { return tk, true, nil }
	s := seeded(w)
	ns := s.Step([]Ticket{tk}, view)
	if !has(ns, KindWake, "m-master") {
		t.Fatalf("MED получил будильник: %+v", ns)
	}
	s.Confirm(ns[0], view)
	w.now = w.now.Add(5 * time.Hour)
	tk.Prio = "HIGH"
	if ns := step(s, []Ticket{tk}, w); !has(ns, KindHigh, "m-master") || has(ns, KindHighAdmin, "git-admin") {
		t.Fatalf("HIGH начинает отсчёт при повышении приоритета: %+v", ns)
	}
}

func TestReviewStatusDoesNotTrackExecutor(t *testing.T) {
	w := newWorld(ModeOn)
	s := seeded(w)
	tk := tick("MED", "на проверке")
	if ns := step(s, []Ticket{tk}, w); len(ns) != 0 {
		t.Fatalf("на проверке без истории: %+v", ns)
	}
	if _, exists := s.Tickets[tk.Key]; exists {
		t.Fatalf("для «на проверке» состояние создано: %+v", s.Tickets[tk.Key])
	}
}

func TestCompletedTicketIsNotCancellation(t *testing.T) {
	w := newWorld(ModeOn)
	w.live["executor-a"], w.free["executor-a"] = true, true
	s := seeded(w)
	tk := tick("MED", "готово")
	tk.Back = "git-admin"
	w.free[tk.Back] = true
	s.Tickets[tk.Key] = &ticketState{Executor: "executor-a", Working: true}
	if ns := step(s, []Ticket{tk}, w); has(ns, KindCancel, "executor-a") {
		t.Fatalf("готово не является отменой: %+v", ns)
	}
}

func TestSeededClosedTicketReturnsIneligible(t *testing.T) {
	w := newWorld(ModeOn)
	s := &State{}
	s.init()
	tk := tick("MED", "отклонён")
	tk.Back = "git-admin"
	active := map[string]bool{}
	st, eligible := s.prepareTicket(tk, w.view(), false, active)
	if eligible || st == nil || !st.BackSent {
		t.Fatalf("старое закрытие засеяно без обработки: state=%+v eligible=%v", st, eligible)
	}
}

// Получатель доставки — не мастер проекта; он мёртв и отклонил тикет сам: мастеру проекта не писать.
func TestDeliveredCancelledByDeadNonMasterRecipientIsSilent(t *testing.T) {
	w := newWorld(ModeOn)
	w.live["m-master"] = true
	tk := tick("MED", "отклонён")
	tk.CancelAuthor, tk.CancelReason, tk.CancelJournalRead = "lead", "сам снял", true
	s := seeded(w)
	s.Confirm(Notice{Kind: KindCrit, Key: tk.Key, To: "lead", Serious: true}, w.view())
	w.live["lead"] = false
	if ns := step(s, []Ticket{tk}, w); has(ns, KindCancel, "m-master") {
		t.Fatalf("получатель доставки отклонил сам — мастеру не писать: %+v", ns)
	}
}

// Доставленный тикет взяли в работу, потом отклонил чужой: одно письмо об отмене (путь Working), не два.
func TestDeliveredThenTakenCancelsOnce(t *testing.T) {
	w := newWorld(ModeOn)
	w.live["m-master"] = true
	tk := tick("MED", "открыт")
	s := seeded(w)
	s.Confirm(Notice{Kind: KindWake, Key: tk.Key, To: "m-master", Session: "session-1", Serious: true}, w.view())
	tk.Status, tk.Executor = "в работе", "m-master"
	step(s, []Ticket{tk}, w)
	tk.Status, tk.CancelAuthor, tk.CancelReason, tk.CancelJournalRead = "отклонён", "other-author", "причина", true
	cancels := 0
	for range 3 {
		for _, n := range step(s, []Ticket{tk}, w) {
			if n.Kind == KindCancel {
				cancels++
			}
		}
	}
	if cancels != 1 {
		t.Fatalf("писем об отмене %d, нужно одно", cancels)
	}
}

func TestLogOnlyDeliveredCancellationIsRecordedOnce(t *testing.T) {
	w := newWorld(ModeOn)
	tk := tick("MED", "открыт")
	s := seeded(w)
	s.Confirm(Notice{Kind: KindWake, Key: tk.Key, To: "m-master", Session: "session-1", Serious: true}, w.view())

	w.mode = ModeLog
	tk.Status, tk.CancelAuthor, tk.CancelReason, tk.CancelJournalRead = "отклонён", "other-author", "причина", true
	cancels := 0
	for range 3 {
		for _, n := range s.Step([]Ticket{tk}, w.view()) {
			if n.Kind == KindCancel {
				cancels++
				s.ConfirmUnsent(n, w.view())
			}
		}
		w.now = w.now.Add(time.Minute)
	}
	if cancels != 1 {
		t.Fatalf("логовых строк об отмене %d, нужно одну", cancels)
	}
	if d, ok := s.Delivered[tk.Key]; !ok || !d.CancelSent {
		t.Fatalf("логовая отмена не помечена завершённой: %+v", s.Delivered[tk.Key])
	}
}

func TestDeliveredReopenClearsUnsentCancellation(t *testing.T) {
	w := newWorld(ModeOn)
	tk := tick("MED", "отклонён")
	tk.CancelAuthor, tk.CancelReason, tk.CancelJournalRead = "other-author", "причина", true
	s := seeded(w)
	s.Confirm(Notice{Kind: KindWake, Key: tk.Key, To: "m-master", Serious: true}, w.view())
	ns := s.Step([]Ticket{tk}, w.view())
	if !has(ns, KindCancel, "m-master") {
		t.Fatalf("ожидается отмена доставленного тикета: %+v", ns)
	}
	s.ConfirmUnsent(ns[0], w.view())
	if d, ok := s.Delivered[tk.Key]; !ok || !d.CancelSent {
		t.Fatalf("неотправленная отмена должна остаться помеченной в доставке: %+v", s.Delivered[tk.Key])
	}
	tk.Status = "открыт"
	s.Step([]Ticket{tk}, w.view())
	if _, ok := s.Delivered[tk.Key]; ok {
		t.Fatalf("переоткрытие не сняло доставку после неотправленной отмены: %+v", s.Delivered[tk.Key])
	}
}

func TestDeliveredTransferredReopenAfterUnreadableCancelJournal(t *testing.T) {
	w := newWorld(ModeOn)
	tk := tick("MED", StatusTransferred)
	s := seeded(w)
	s.Delivered[tk.Key] = delivery{To: "m-master", CancelAt: w.now}
	s.Wakes["m-master"] = Wake{Ticket: tk.Key, At: w.now, Session: "session-1"}

	tk.Status, tk.CancelJournalRead = "открыт", false
	ns := s.Step([]Ticket{tk}, w.view())
	if len(ns) != 0 {
		t.Fatalf("переоткрытие после переноса не должно отправлять уведомления: %+v", ns)
	}
	if _, ok := s.Delivered[tk.Key]; ok {
		t.Fatalf("переоткрытие не сняло доставку: %+v", s.Delivered[tk.Key])
	}
	if _, ok := s.Wakes["m-master"]; ok {
		t.Fatalf("переоткрытие не сняло будильник: %+v", s.Wakes["m-master"])
	}
}

func TestLogOnlyDeliveredCancellationExpiresAfterSevenDays(t *testing.T) {
	w := newWorld(ModeOn)
	tk := tick("MED", "отклонён")
	tk.CancelAuthor, tk.CancelReason, tk.CancelJournalRead = "other-author", "причина", true
	s := seeded(w)
	s.Confirm(Notice{Kind: KindWake, Key: tk.Key, To: "m-master", Serious: true}, w.view())

	ns := s.Step([]Ticket{tk}, w.view())
	if !has(ns, KindCancel, "m-master") {
		t.Fatalf("ожидается отмена: %+v", ns)
	}
	s.ConfirmUnsent(ns[0], w.view())
	d, ok := s.Delivered[tk.Key]
	if !ok || !d.CancelSent || d.CancelAt.IsZero() {
		t.Fatalf("логовая отмена должна хранить время и признак завершения: %+v", d)
	}
	w.now = d.CancelAt.Add(7 * 24 * time.Hour)
	ns = s.Step([]Ticket{tk}, w.view())
	if !has(ns, KindCancelLost, "") || has(ns, KindCancel, "m-master") {
		t.Fatalf("логовая отмена должна завершиться cancel_lost без письма: %+v", ns)
	}
	if _, ok := s.Delivered[tk.Key]; ok {
		t.Fatalf("просроченная доставка осталась в состоянии: %+v", s.Delivered[tk.Key])
	}
}

func TestDeliveredReadyClearsDelivery(t *testing.T) {
	w := newWorld(ModeOn)
	tk := tick("MED", "готово")
	s := seeded(w)
	s.Confirm(Notice{Kind: KindWake, Key: tk.Key, To: "m-master", Serious: true}, w.view())
	s.Step([]Ticket{tk}, w.view())
	if _, ok := s.Delivered[tk.Key]; ok {
		t.Fatalf("готово не сняло доставку: %+v", s.Delivered[tk.Key])
	}
}

func TestCleanupDeliveredRemovesMissingTicket(t *testing.T) {
	s := State{Delivered: map[string]delivery{"m/missing": {To: "m-master"}}}
	s.Step(nil, newWorld(ModeOn).view())
	if _, ok := s.Delivered["m/missing"]; ok {
		t.Fatalf("доставка пропавшего из прохода тикета осталась: %+v", s.Delivered)
	}
}

func TestFirstDeliveredNoticeIsNotOverwritten(t *testing.T) {
	w := newWorld(ModeOn)
	s := State{}
	firstAt := w.now
	s.Confirm(Notice{Kind: KindWake, Key: "m/x", To: "first", Serious: true}, w.view())
	w.now = w.now.Add(time.Minute)
	s.Confirm(Notice{Kind: KindCrit, Key: "m/x", To: "second", Serious: true}, w.view())
	d := s.Delivered["m/x"]
	if d.To != "first" || !d.At.Equal(firstAt) {
		t.Fatalf("первая доставка перезаписана: %+v", d)
	}
}

func TestCritCopyAloneDoesNotCreateDelivery(t *testing.T) {
	w := newWorld(ModeOn)
	s := State{}
	s.Confirm(Notice{Kind: KindCritCopy, Key: "m/x", To: "lead", Serious: true}, w.view())
	if len(s.Delivered) != 0 {
		t.Fatalf("crit_copy записан как доставка: %+v", s.Delivered)
	}
}

// Снятие CRIT в день отдыха по-прежнему ждёт конца отдыха: исключение — только вопрос (q-…), ревью q-weekend-gate 05.12.
func TestCancelCritInRestWaits(t *testing.T) {
	w := newWorld(ModeOn)
	w.now = at("2026-11-07T10:00:00+01:00")
	w.rest = cyRest("/h/work")
	w.live["executor-a"], w.free["executor-a"] = true, true
	s := seeded(w)
	tk := cancelTicket()
	tk.Dir, tk.Prio = "/h/work/project", "CRIT"
	step(s, []Ticket{tk}, w)
	tk.Status, tk.CancelAuthor, tk.CancelJournalRead = "отклонён", "executor-b", true
	if ns := step(s, []Ticket{tk}, w); has(ns, KindCancel, "executor-a") {
		t.Fatalf("снятие CRIT в день отдыха отложено: %+v", ns)
	}
}

// Будильник по вопросу q-MED доставлен в день отдыха, вопрос снят до взятия — письмо о снятии сразу, а не после отдыха.
func TestDeliveredQuestionCancelInRestGoes(t *testing.T) {
	w := newWorld(ModeOn)
	w.now = at("2026-11-07T10:00:00+01:00")
	w.rest = cyRest("/m")
	w.live["m-master"], w.free["m-master"] = true, true
	tk := tick("MED", "открыт")
	tk.Dir, tk.Slug = "/m", "q-release-tree"
	s := seeded(w)
	view := w.view()
	view.WakeFree = func(string) bool { return true }
	view.Session = func(string) string { return "session-1" }
	view.Next = func(string, string) (Ticket, bool, error) { return tk, true, nil }
	ns := s.Step([]Ticket{tk}, view)
	if !has(ns, KindWake, "m-master") {
		t.Fatalf("вопрос в день отдыха будит мастера: %+v", ns)
	}
	s.Confirm(ns[0], view)
	if _, ok := s.Delivered[tk.Key]; !ok {
		t.Fatalf("доставка не сохранена: %+v", s.Delivered)
	}
	rejected := tk
	rejected.Status, rejected.CancelAuthor, rejected.CancelJournalRead = "отклонён", "other-author", true
	view.Alive = func(name string) bool { return name == "m-master" }
	view.Next = func(string, string) (Ticket, bool, error) { return Ticket{}, false, nil }
	if ns := s.Step([]Ticket{rejected}, view); !has(ns, KindCancel, "m-master") {
		t.Fatalf("снятие доставленного вопроса в день отдыха — сразу: %+v", ns)
	}
}
