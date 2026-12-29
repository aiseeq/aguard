package queue

import (
	"strings"
	"testing"
	"time"
)

// Приёмка, третий заход: дефекты второго ревью queue-order-guard. Написана мастером, боец её не правит.

// Тикет самого админа: админ мёртв, идёт лиду, а не теряется молча.
func TestHighOwnAdminDead(t *testing.T) {
	w := newWorld(ModeOn)
	s := seeded(w)
	own := tick("HIGH", "открыт")
	own.Master = "git-admin"
	w.live["git-admin"] = false
	if ns := step(s, []Ticket{own}, w); !has(ns, KindHighAdmin, "lead") {
		t.Fatalf("%+v", ns)
	}
}

// Тикет самого админа, он жив и не берёт: через 4 ч строка лиду.
func TestHighOwnAdminNotTaken(t *testing.T) {
	w := newWorld(ModeOn)
	s := seeded(w)
	own := tick("HIGH", "открыт")
	own.Master = "git-admin"
	ts := []Ticket{own}
	step(s, ts, w)
	w.now = w.now.Add(4*time.Hour + time.Minute)
	if ns := step(s, ts, w); !has(ns, KindHighAdmin, "lead") {
		t.Fatalf("%+v", ns)
	}
}

// Лид уже получил CRIT как последний живой: поднялся мастер — копии лиду не будет.
func TestCritLeadGotItNoCopyLater(t *testing.T) {
	w := newWorld(ModeOn)
	s := seeded(w)
	w.live["m-master"], w.live["git-admin"] = false, false
	ts := []Ticket{tick("CRIT", "открыт")}
	if ns := step(s, ts, w); !has(ns, KindCrit, "lead") {
		t.Fatalf("%+v", ns)
	}
	w.live["m-master"] = true
	if ns := step(s, ts, w); len(ns) != 0 {
		t.Fatalf("%+v", ns)
	}
}

// Письмо о CRIT дошло, потом сессии закрылись: «никто не доступен» в журнале было бы ложью.
func TestCritSentThenAllGoneSilent(t *testing.T) {
	w := newWorld(ModeOn)
	s := seeded(w)
	ts := []Ticket{tick("CRIT", "открыт")}
	step(s, ts, w)
	w.live = map[string]bool{}
	if ns := step(s, ts, w); len(ns) != 0 {
		t.Fatalf("%+v", ns)
	}
}

// Взятый HIGH вернулся в «открыт»: 4 ч считаются заново, иначе админу ложное «не взят за 4 ч». Журнал не обновляется без смены статуса.
func TestHighReturnedRestartsClock(t *testing.T) {
	w := newWorld(ModeOn)
	s := seeded(w)
	high := tick("HIGH", "открыт")
	step(s, []Ticket{high}, w)
	taken := tick("HIGH", "в работе")
	step(s, []Ticket{taken}, w)
	marks := func() string {
		p := t.TempDir() + "/state.json"
		if err := s.Save(p); err != nil {
			t.Fatal(err)
		}
		loaded, err := LoadState(p)
		if err != nil {
			t.Fatal(err)
		}
		return strings.Join([]string{loaded.Tickets[high.Key].Prio, loaded.Tickets[high.Key].Seen.Format(time.RFC3339)}, " ")
	}
	before := marks()
	w.now = w.now.Add(5 * time.Hour)
	step(s, []Ticket{taken}, w)
	if after := marks(); after != before {
		t.Fatalf("состояние меняется на каждый проход, пока тикет взят: %s, %s", before, after)
	}
	if ns := step(s, []Ticket{high}, w); has(ns, KindHighAdmin, "git-admin") {
		t.Fatalf("вернулся только что: %+v", ns)
	}
	w.now = w.now.Add(4*time.Hour + time.Minute)
	if ns := step(s, []Ticket{high}, w); !has(ns, KindHighAdmin, "git-admin") {
		t.Fatalf("4 ч от возврата: %+v", ns)
	}
}

// Заказчик ждёт и закрытый HIGH и CRIT, а не только MED и LOW.
func TestBackOnHighAndCrit(t *testing.T) {
	for _, prio := range []string{"HIGH", "CRIT"} {
		w := newWorld(ModeOn)
		w.live["c-master"], w.free["c-master"] = true, true
		s := seeded(w)
		tk := tick(prio, "готово")
		tk.Back = "c-master"
		if ns := step(s, []Ticket{tk}, w); !has(ns, KindBack, "c-master") {
			t.Errorf("%s: %+v", prio, ns)
		}
	}
}

// Мастер ведёт «открытый» HIGH без tk start (заметки в журнале): запись мастера моложе 4 ч — админу «не взят» нет;
// старше 4 ч или запись не мастера — тревога, как раньше (aguard-high-not-taken-false, случаи 07.11).
func TestHighMasterNoteCountsAsTaken(t *testing.T) {
	w := newWorld(ModeOn)
	s := seeded(w)
	high := tick("HIGH", "открыт")
	step(s, []Ticket{high}, w)
	w.now = w.now.Add(4*time.Hour + time.Minute)
	noted := high
	noted.MasterNote = w.now.Add(-highWait + time.Minute)
	if ns := step(s, []Ticket{noted}, w); has(ns, KindHighAdmin, "git-admin") {
		t.Fatalf("заметка мастера 3 ч 59 мин назад: %+v", ns)
	}
	noted.MasterNote = w.now.Add(-highWait - time.Minute)
	if ns := step(s, []Ticket{noted}, w); !has(ns, KindHighAdmin, "git-admin") {
		t.Fatalf("заметка мастера старше 4 ч: %+v", ns)
	}
	// Запись из будущего (сдвиг часов) не глушит тревогу: новое состояние, тот же срок.
	s = seeded(w)
	w.now = w.now.Add(-4*time.Hour - time.Minute)
	step(s, []Ticket{high}, w)
	w.now = w.now.Add(4*time.Hour + time.Minute)
	noted.MasterNote = w.now.Add(time.Hour)
	if ns := step(s, []Ticket{noted}, w); !has(ns, KindHighAdmin, "git-admin") {
		t.Fatalf("заметка мастера из будущего глушит тревогу: %+v", ns)
	}
}

func TestHighWorkerNoteCountsAsTaken(t *testing.T) {
	for _, tc := range []struct {
		name      string
		noteAge   time.Duration
		author    string
		wantAlert bool
	}{
		{name: "fresh worker note", noteAge: highWait - time.Minute, author: "worker"},
		{name: "old worker note", noteAge: highWait + time.Minute, author: "worker", wantAlert: true},
		{name: "future worker note", noteAge: -time.Minute, author: "worker", wantAlert: true},
		{name: "fresh aguard note", noteAge: highWait - time.Minute, author: "aguard", wantAlert: true},
		// tick() — тикет x: боец подписывает заметку worker-<ММДД-ЧЧММ>-<задача> (high-taken-worker-id-note-1229, письмо 29.12).
		{name: "fresh worker id note", noteAge: highWait - time.Minute, author: "worker-1229-0202-x"},
		{name: "fresh revision worker id note", noteAge: highWait - time.Minute, author: "worker-1229-0202-rev-x"},
		{name: "old worker id note", noteAge: highWait + time.Minute, author: "worker-1229-0202-x", wantAlert: true},
		{name: "future worker id note", noteAge: -time.Minute, author: "worker-1229-0202-x", wantAlert: true},
		{name: "worker of other task", noteAge: highWait - time.Minute, author: "worker-1229-0202-other", wantAlert: true},
		{name: "worker of task ending with slug", noteAge: highWait - time.Minute, author: "worker-1229-0202-other-x", wantAlert: true},
		{name: "worker id without time", noteAge: highWait - time.Minute, author: "worker-x", wantAlert: true},
		{name: "fresh tk note", noteAge: highWait - time.Minute, author: "tk", wantAlert: true},
		{name: "fresh other session note", noteAge: highWait - time.Minute, author: "other-master", wantAlert: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWorld(ModeOn)
			s := seeded(w)
			high := tick("HIGH", "открыт")
			step(s, []Ticket{high}, w)
			w.now = w.now.Add(5 * time.Hour)
			high.MasterNote = w.now.Add(-highWait - time.Minute)
			high.ActorNotes = map[string]time.Time{
				tc.author: w.now.Add(-tc.noteAge),
			}
			notices := step(s, []Ticket{high}, w)
			got := has(notices, KindHighAdmin, "git-admin")
			if got != tc.wantAlert {
				t.Fatalf("high_admin=%v, want %v; notices=%+v", got, tc.wantAlert, notices)
			}
		})
	}
}

// Несколько бойцов тикета: письмо снимает самая свежая запись, старая и будущая соседние ей не мешают.
func TestHighFreshestWorkerNoteCounts(t *testing.T) {
	w := newWorld(ModeOn)
	s := seeded(w)
	high := tick("HIGH", "открыт")
	step(s, []Ticket{high}, w)
	w.now = w.now.Add(5 * time.Hour)
	high.ActorNotes = map[string]time.Time{
		"worker":                 w.now.Add(-highWait - time.Hour),
		"worker-1228-2100-x":     w.now.Add(-highWait - time.Minute),
		"worker-1229-0202-rev-x": w.now.Add(-highWait + time.Minute),
		"worker-1229-0300-x":     w.now.Add(time.Minute),
	}
	if ns := step(s, []Ticket{high}, w); has(ns, KindHighAdmin, "git-admin") {
		t.Fatalf("свежая запись одного из бойцов: %+v", ns)
	}
}

func TestHighLiveWorkerCountsAsTaken(t *testing.T) {
	for _, tc := range []struct {
		name string
		jobs []WorkerJob
		want bool
	}{
		{name: "slug", jobs: []WorkerJob{{Task: "x", Master: "m-master"}}, want: true},
		{name: "revision slug", jobs: []WorkerJob{{Task: "rev-x", Master: "m-master"}}, want: true},
		{name: "no live task"},
		{name: "other master", jobs: []WorkerJob{{Task: "x", Master: "other-master"}}},
		{name: "other slug", jobs: []WorkerJob{{Task: "other", Master: "m-master"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWorld(ModeOn)
			s := seeded(w)
			high := tick("HIGH", "открыт")
			step(s, []Ticket{high}, w)
			w.now = w.now.Add(5 * time.Hour)
			high.MasterNote = w.now.Add(-5 * time.Hour)
			v := w.view()
			v.WorkerJobs = func() []WorkerJob { return tc.jobs }
			notices := s.Step([]Ticket{high}, v)
			got := has(notices, KindHighAdmin, "git-admin")
			wantNotice := !tc.want
			if got != wantNotice {
				t.Fatalf("high_admin=%v, want %v; notices=%+v", got, wantNotice, notices)
			}
		})
	}
}
