package queue

import (
	"testing"
	"time"
)

func TestRestartGraceDefersHighUntilDeadline(t *testing.T) {
	w := newWorld(ModeOn)
	w.live["m-master"] = false
	w.RestartGrace = 3 * time.Minute
	w.RestartAt = map[string]time.Time{"m-master": w.now.Add(-time.Minute)}
	s := &State{}
	tickets := []Ticket{freshHigh(w, time.Hour)}
	if ns := s.Step(tickets, w.view()); len(ns) != 0 {
		t.Fatalf("письмо во время перезапуска: %+v", ns)
	}
	w.now = w.now.Add(4 * time.Minute)
	if ns := step(s, tickets, w); !has(ns, KindHighAdmin, "git-admin") {
		t.Fatalf("письмо после срока: %+v", ns)
	}
	w.now = w.now.Add(time.Minute)
	if ns := step(s, tickets, w); len(ns) != 0 {
		t.Fatalf("повтор: %+v", ns)
	}
}

func TestRestartGraceDefersCritAndCopyUntilMasterReturns(t *testing.T) {
	w := newWorld(ModeOn)
	w.live["m-master"] = false
	w.RestartGrace = 3 * time.Minute
	w.RestartAt = map[string]time.Time{"m-master": w.now.Add(-time.Second)}
	s := &State{}
	crit := tick("CRIT", "открыт")
	if ns := s.Step([]Ticket{crit}, w.view()); len(ns) != 0 {
		t.Fatalf("CRIT во время перезапуска: %+v", ns)
	}
	w.live["m-master"] = true
	w.RestartAt = nil // запись Up в журнале cl закрывает перезапуск
	ns := step(s, []Ticket{crit}, w)
	if len(ns) != 1 || !has(ns, KindCrit, "m-master") || has(ns, KindCritCopy, "lead") {
		t.Fatalf("CRIT после подъёма: %+v", ns)
	}
}

func TestRestartGraceDoesNotHideCritAfterDeadline(t *testing.T) {
	w := newWorld(ModeOn)
	w.live["m-master"] = false
	w.RestartGrace = 3 * time.Minute
	w.RestartAt = map[string]time.Time{"m-master": w.now.Add(-3 * time.Minute)}
	ns := step(&State{}, []Ticket{tick("CRIT", "открыт")}, w)
	if !has(ns, KindCrit, "git-admin") {
		t.Fatalf("CRIT после срока: %+v", ns)
	}
}

// Внешняя задача в работе: перезапуск мастера письма не даёт, а после срока оно одно.
func TestRestartGraceExternalStarted(t *testing.T) {
	w := newWorld(ModeOn)
	s := seeded(w)
	w.live["m-master"] = false
	w.RestartGrace = 3 * time.Minute
	w.RestartAt = map[string]time.Time{"m-master": w.now}
	ts := []Ticket{extTicket("HIGH", "In Progress")}
	if ns := step(s, ts, w); len(ns) != 0 {
		t.Fatalf("письмо во время перезапуска: %+v", ns)
	}
	total := 0
	for range 5 {
		w.now = w.now.Add(time.Minute)
		total += count(step(s, ts, w), KindHighAdmin)
	}
	if total != 1 {
		t.Fatalf("писем после срока %d, want 1", total)
	}
}

// Перезапуск со сроком 0 выключен: письмо уходит сразу.
func TestRestartGraceOff(t *testing.T) {
	w := newWorld(ModeOn)
	w.live["m-master"] = false
	w.RestartAt = map[string]time.Time{"m-master": w.now}
	if ns := step(&State{}, []Ticket{freshHigh(w, time.Hour)}, w); !has(ns, KindHighAdmin, "git-admin") {
		t.Fatalf("письмо: %+v", ns)
	}
}

func TestRestartGraceKeepsFrozenTicketMarks(t *testing.T) {
	w := newWorld(ModeOn)
	w.free["m-master"] = true
	s := &State{}
	ticket := tick("CRIT", "открыт")
	high := freshHigh(w, time.Hour)
	high.Key, high.Slug = "m/20261104-0951-y", "y"
	tickets := []Ticket{ticket, high}
	if ns := step(s, tickets, w); !has(ns, KindCrit, "m-master") || !has(ns, KindHigh, "m-master") {
		t.Fatalf("первое CRIT: %+v", ns)
	}
	highAt := s.Tickets[high.Key].High.At
	w.live["m-master"] = false
	w.RestartGrace = 3 * time.Minute
	w.RestartAt = map[string]time.Time{"m-master": w.now}
	v := w.view()
	v.Frozen = func(string) (bool, error) { return true, nil }
	if ns := s.Step(tickets, v); len(ns) != 0 {
		t.Fatalf("замороженный тикет во время перезапуска: %+v", ns)
	}
	w.live["m-master"] = true
	w.RestartAt = nil
	if ns := s.Step(tickets, w.view()); len(ns) != 0 {
		t.Fatalf("повтор после подъёма: %+v", ns)
	}
	if !s.Tickets[high.Key].High.At.Equal(highAt) {
		t.Fatalf("срок HIGH сброшен: было %v, стало %v", highAt, s.Tickets[high.Key].High.At)
	}
}
