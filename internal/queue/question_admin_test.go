package queue

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// cardWorld — q-тикет открыт, его заказчик и админ пространства живы и свободны.
func cardWorld() (*world, *State, Ticket) {
	w := newWorld(ModeOn)
	for _, name := range []string{"git-admin", "x-master"} {
		w.live[name], w.free[name] = true, true
	}
	s := seeded(w)
	t := tick("MED", "открыт")
	// в очереди пространства мастер и админ — одна сессия (queueOwners)
	t.Slug, t.Master, t.Admin, t.Back = "q-answer", "git-admin", "git-admin", "x-master"
	step(s, []Ticket{t}, w)
	t.Status, t.ClosedBy, t.Check = "готово", "x-master", "«б» (tl 1:2)"
	return w, s, t
}

func cards(ns []Notice) (out []Notice) {
	for _, n := range ns {
		if n.Kind == KindCardClosed {
			out = append(out, n)
		}
	}
	return out
}

func TestCardClosedLetter(t *testing.T) {
	w, s, tk := cardWorld()
	ns := step(s, []Ticket{tk}, w)
	got := cards(ns)
	if len(ns) != 2 || len(got) != 1 || got[0].To != "git-admin" {
		t.Fatalf("письмо админу и письмо заказчику: %+v", ns)
	}
	for _, want := range []string{"q-answer (готово), закрыл x-master — сними карточку", "«б» (tl 1:2)"} {
		if !strings.Contains(got[0].Line, want) {
			t.Errorf("нет %q: %s", want, got[0].Line)
		}
	}
	if ns = step(s, []Ticket{tk}, w); len(ns) != 0 {
		t.Errorf("повтор: %+v", ns)
	}
	tk.Status, tk.ClosedBy = "открыт", ""
	step(s, []Ticket{tk}, w)
	tk.Status, tk.ClosedBy = "готово", "x-master"
	if ns = step(s, []Ticket{tk}, w); len(cards(ns)) != 1 {
		t.Errorf("переоткрыт и закрыт снова — новое письмо: %+v", ns)
	}
}

func TestCardClosedLetterNotNeeded(t *testing.T) {
	for name, set := range map[string]func(*Ticket){
		"закрыл админ":         func(t *Ticket) { t.ClosedBy = "session git-admin" },
		"отклонил админ":       func(t *Ticket) { t.Status, t.CancelAuthor, t.CancelJournalRead = "отклонён", "git-admin", true },
		"заказчик — сам админ": func(t *Ticket) { t.Back = "git-admin" },
		"админа нет":           func(t *Ticket) { t.Admin = "" },
		"не q-тикет":           func(t *Ticket) { t.Slug = "answer" },
	} {
		w, s, tk := cardWorld()
		set(&tk)
		for range 2 {
			if ns := step(s, []Ticket{tk}, w); len(cards(ns)) != 0 {
				t.Errorf("%s: %+v", name, ns)
			}
		}
	}
}

// Админ занят — заказчику письмо уходит, админское ждёт, в том числе через перезапуск демона.
func TestCardClosedLetterWaits(t *testing.T) {
	w, s, tk := cardWorld()
	w.free["git-admin"] = false
	if ns := step(s, []Ticket{tk}, w); len(ns) != 1 || ns[0].Kind != KindBack {
		t.Fatalf("только заказчику: %+v", ns)
	}
	data, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	restarted := &State{}
	if err := json.Unmarshal(data, restarted); err != nil {
		t.Fatal(err)
	}
	w.free["git-admin"] = true
	if ns := step(restarted, []Ticket{tk}, w); len(ns) != 1 || len(cards(ns)) != 1 {
		t.Fatalf("после перезапуска: %+v", ns)
	}
}

// Закрытые до выкатки: ни на посеве, ни по состоянию прежнего демона.
func TestCardClosedLetterOldTickets(t *testing.T) {
	w, _, tk := cardWorld()
	for name, s := range map[string]*State{
		"посев":             {},
		"прежнее состояние": {Seeded: true, Tickets: map[string]*ticketState{tk.Key: {Closed: w.now.Add(-time.Hour), BackSent: true}}},
	} {
		if ns := step(s, []Ticket{tk}, w); len(ns) != 0 {
			t.Errorf("%s: %+v", name, ns)
		}
	}
}

// Отклонён q-тикет — журнал читают, пока админу не написали: отклонил ли он сам.
func TestCardClosedReadsCancelJournal(t *testing.T) {
	w, s, tk := cardWorld()
	tk.Status, tk.ClosedBy = "отклонён", ""
	if !s.NeedsCancelJournal(tk) {
		t.Error("до первого прохода")
	}
	w.free["git-admin"] = false
	step(s, []Ticket{tk}, w)
	if !s.NeedsCancelJournal(tk) {
		t.Error("письмо админу ждёт")
	}
	w.free["git-admin"] = true
	step(s, []Ticket{tk}, w)
	if s.NeedsCancelJournal(tk) {
		t.Error("письмо ушло")
	}
}
