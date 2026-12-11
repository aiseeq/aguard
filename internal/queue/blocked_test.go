package queue

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// HIGH открыт 5 ч без записей мастера, мастер поставил перед ним другой тикет (tk set X --blocks Y): пока блокер движется
// («в работе» у живого исполнителя, «ждёт» до срока), письма админу «не взят» нет; блокер закрыт, отклонён, открыт и не взят,
// журнальный, у мёртвого исполнителя, ждёт без срока или после него, из чужой папки — письмо как раньше. Случай 23.11 10:06.
func TestHighAdminBlockedByMoving(t *testing.T) {
	blocker := func(status, executor, dir string) Ticket {
		b := tick("MED", status)
		b.Key, b.Slug, b.Executor, b.Dir = "m/20261104-0900-y", "y", executor, dir
		return b
	}
	overdue := func(b Ticket) Ticket { b.Overdue = true; return b }
	due := func(b Ticket) Ticket { b.WaitDue = true; return b }
	journal := func(b Ticket) Ticket { b.Journal = true; return b }
	cases := []struct {
		name   string
		block  Ticket
		letter bool
	}{
		{"в-работе", blocker("в работе", "m-master", "/h/m"), false},
		{"ждёт-у-исполнителя", due(blocker("ждёт", "m-master", "/h/m")), false},
		{"ждёт-без-срока", blocker("ждёт", "m-master", "/h/m"), true},
		{"готово", blocker("готово", "m-master", "/h/m"), true},
		{"отклонён", blocker("отклонён", "m-master", "/h/m"), true},
		{"открыт", blocker("открыт", "m-master", "/h/m"), true},
		{"ждёт-без-исполнителя-до-срока", due(blocker("ждёт", "", "/h/m")), false},
		{"ждёт-просрочен", overdue(due(blocker("ждёт", "m-master", "/h/m"))), true},
		{"исполнитель-мёртв", blocker("в работе", "dead-master", "/h/m"), true},
		{"журнальный", journal(blocker("в работе", "m-master", "/h/m")), true},
		{"другая-папка", blocker("в работе", "m-master", "/h/other"), true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w := newWorld(ModeOn)
			w.live["git-admin"], w.free["git-admin"], w.free["m-master"] = true, true, true
			s := seeded(w)
			x := tick("HIGH", "открыт")
			x.Dir = "/h/m"
			x.BlockedBy = []string{"z", "y"} // движется второй
			ts := []Ticket{x, c.block}
			if ns := step(s, ts, w); !has(ns, KindHigh, "m-master") {
				t.Fatalf("первое письмо мастеру идёт и заблокированному: %+v", ns)
			}
			w.now = w.now.Add(5 * time.Hour)
			if ns := step(s, ts, w); has(ns, KindHighAdmin, "git-admin") != c.letter {
				t.Fatalf("письмо админу = %v, ждали %v: %+v", !c.letter, c.letter, ns)
			}
		})
	}
	t.Run("блокер-закрылся-позже", func(t *testing.T) {
		w := newWorld(ModeOn)
		w.live["git-admin"], w.free["git-admin"] = true, true
		s := seeded(w)
		x := tick("HIGH", "открыт")
		x.Dir = "/h/m"
		x.BlockedBy = []string{"y"}
		b := blocker("в работе", "m-master", "/h/m")
		step(s, []Ticket{x, b}, w)
		w.now = w.now.Add(5 * time.Hour)
		if ns := step(s, []Ticket{x, b}, w); has(ns, KindHighAdmin, "git-admin") {
			t.Fatalf("блокер в работе — без письма: %+v", ns)
		}
		b.Status = "готово"
		w.now = w.now.Add(time.Minute)
		if ns := step(s, []Ticket{x, b}, w); has(ns, KindHighAdmin, "git-admin") {
			t.Fatalf("через минуту после закрытия блокера письма нет: %+v", ns)
		}
		w.now = w.now.Add(4 * time.Hour)
		if ns := step(s, []Ticket{x, b}, w); !has(ns, KindHighAdmin, "git-admin") {
			t.Fatalf("через 4 ч после закрытия блокера письмо есть: %+v", ns)
		}
	})
}

func TestHighAdminChainInheritsMovingBlocker(t *testing.T) {
	w := newWorld(ModeOn)
	w.live["git-admin"], w.live["worker-a"] = true, true
	s := seeded(w)
	a := tick("HIGH", "в работе")
	a.Key, a.Slug, a.Dir, a.Executor = "a/20261210-a", "a", "/h/git/a", "worker-a"
	b := tick("HIGH", "открыт")
	b.Key, b.Slug, b.Dir, b.BlockedBy = "b/20261210-b", "b", "/h/work/b", []string{"git/a/a"}
	c := tick("HIGH", "открыт")
	c.Key, c.Slug, c.Dir, c.BlockedBy = "c/20261210-c", "c", "/h/git/c", []string{"work/b/b"}
	w.home = "/h"
	ts := []Ticket{c, b, a} // обратный порядок: одного прохода по списку мало
	step(s, ts, w)
	w.now = w.now.Add(5 * time.Hour)
	if ns := step(s, ts, w); len(highAdminKeys(ns)) != 0 {
		t.Fatalf("живой исполнитель A должен удерживать письма по B и C: %+v", ns)
	}

	w.live["worker-a"] = false
	step(s, ts, w) // с этого момента B начинает новый срок ожидания
	w.now = w.now.Add(4*time.Hour - time.Minute)
	if ns := step(s, ts, w); len(highAdminKeys(ns)) != 0 {
		t.Fatalf("до четырёх часов после остановки A письма нет: %+v", ns)
	}
	w.now = w.now.Add(2 * time.Minute)
	ns := step(s, ts, w)
	keys := highAdminKeys(ns)
	if len(keys) != 1 || keys[0] != b.Key {
		t.Fatalf("после четырёх часов ровно B получает письмо, получено %v: %+v", keys, ns)
	}
}

// Случай 10.12 19:44: блокер открыт, но мастер ведёт его заметками — по нему письма нет, и по зависимому тоже.
func TestHighAdminOpenTakenBlockerHoldsDependent(t *testing.T) {
	setup := func() (*world, *State, Ticket, Ticket) {
		w := newWorld(ModeOn)
		w.live["git-admin"] = true
		y := tick("HIGH", "открыт")
		y.Key, y.Slug = "m/20261210-y", "y"
		x := tick("HIGH", "открыт")
		x.Key, x.Slug, x.BlockedBy = "m/20261210-x", "x", []string{"y"}
		return w, seeded(w), x, y
	}
	t.Run("запись мастера", func(t *testing.T) {
		w, s, x, y := setup()
		step(s, []Ticket{x, y}, w)
		y.MasterNote = w.now.Add(20 * time.Minute)
		w.now = w.now.Add(highWait + 10*time.Minute)
		if ns := step(s, []Ticket{x, y}, w); len(highAdminKeys(ns)) != 0 {
			t.Fatalf("блокер взят: писем нет, получено %+v", ns)
		}
		w.now = w.now.Add(20 * time.Minute)
		if keys := highAdminKeys(step(s, []Ticket{x, y}, w)); len(keys) != 1 || keys[0] != y.Key {
			t.Fatalf("запись старше 4 ч: ровно одно письмо, по блокеру, получено %v", keys)
		}
	})
	t.Run("живой боец", func(t *testing.T) {
		w, s, x, y := setup()
		step(s, []Ticket{x, y}, w)
		w.now = w.now.Add(highWait + 10*time.Minute)
		v := w.view()
		v.WorkerJobs = func() []WorkerJob { return []WorkerJob{{Task: "y", Master: y.Master}} }
		if ns := s.Step([]Ticket{x, y}, v); len(highAdminKeys(ns)) != 0 {
			t.Fatalf("блокером занят боец: писем нет, получено %+v", ns)
		}
	})
}

// Блокер моложе 4 ч и никем не взят: письмо будет по нему, когда выйдет его срок, а не по зависимому раньше.
func TestHighAdminYoungOpenBlockerHoldsDependent(t *testing.T) {
	w := newWorld(ModeOn)
	w.live["git-admin"] = true
	s := seeded(w)
	x := tick("HIGH", "открыт")
	x.Key, x.Slug, x.BlockedBy = "m/20261210-x", "x", []string{"y"}
	x.Created = w.now
	step(s, []Ticket{x}, w)
	w.now = w.now.Add(2 * time.Hour)
	y := tick("HIGH", "открыт")
	y.Key, y.Slug, y.Created = "m/20261210-y", "y", w.now
	ts := []Ticket{x, y}
	step(s, ts, w)
	w.now = w.now.Add(3 * time.Hour)
	if keys := highAdminKeys(step(s, ts, w)); len(keys) != 0 {
		t.Fatalf("блокеру 3 ч: писем нет, получено %v", keys)
	}
	w.now = w.now.Add(time.Hour)
	if keys := highAdminKeys(step(s, ts, w)); len(keys) != 1 || keys[0] != y.Key {
		t.Fatalf("блокеру 4 ч: ровно одно письмо, по нему, получено %v", keys)
	}
}

func TestHighAdminOverdueWaitDoesNotInheritMovement(t *testing.T) {
	w := newWorld(ModeOn)
	w.live["git-admin"], w.live["worker-a"] = true, true
	s := seeded(w)
	a := tick("HIGH", "в работе")
	a.Key, a.Slug, a.Executor = "m/20261210-a", "a", "worker-a"
	b := tick("HIGH", "ждёт")
	b.Key, b.Slug, b.BlockedBy = "m/20261210-b", "b", []string{"a"}
	b.WaitDue, b.Overdue = true, true
	c := tick("HIGH", "открыт")
	c.Key, c.Slug, c.BlockedBy = "m/20261210-c", "c", []string{"b"}
	ts := []Ticket{a, b, c}
	step(s, ts, w)
	w.now = w.now.Add(5 * time.Hour)
	if ns := step(s, ts, w); !has(ns, KindHighAdmin, "git-admin") || !slices.Contains(highAdminKeys(ns), c.Key) {
		t.Fatalf("просроченное ожидание B не удерживает письмо по C: %+v", ns)
	}
}

func TestHighAdminOnlyAtHeadOfBlockedHighChain(t *testing.T) {
	w := newWorld(ModeOn)
	w.live["git-admin"], w.free["git-admin"] = true, true
	s := seeded(w)
	a := tick("HIGH", "открыт")
	a.Key, a.Slug = "m/20261104-0950-a", "a"
	b := tick("HIGH", "открыт")
	b.Key, b.Slug, b.BlockedBy = "m/20261104-0951-b", "b", []string{"a"}
	step(s, []Ticket{a, b}, w)
	w.now = w.now.Add(5 * time.Hour)
	ns := step(s, []Ticket{a, b}, w)
	var adminKeys []string
	for _, n := range ns {
		if n.Kind == KindHighAdmin {
			adminKeys = append(adminKeys, n.Key)
		}
	}
	if len(adminKeys) != 1 || adminKeys[0] != a.Key {
		t.Fatalf("письмо только по голове цепочки %q, получено %v: %+v", a.Key, adminKeys, ns)
	}
}

func TestHighAdminGraceResetsWhenTakenAndReopened(t *testing.T) {
	w := newWorld(ModeOn)
	w.live["git-admin"], w.free["git-admin"] = true, true
	s := seeded(w)
	x := tick("HIGH", "открыт")
	x.BlockedBy = []string{"y"}
	b := tick("MED", "в работе")
	b.Key, b.Slug, b.Executor = "m/20261104-0900-y", "y", "m-master"
	step(s, []Ticket{x, b}, w)
	w.now = w.now.Add(5 * time.Hour)
	b.Status = "готово"
	step(s, []Ticket{x, b}, w)
	w.now = w.now.Add(3*time.Hour + 59*time.Minute)
	x.Started = true
	step(s, []Ticket{x, b}, w)
	w.now = w.now.Add(2 * time.Minute)
	step(s, []Ticket{x, b}, w)
	x.Started = false
	if ns := step(s, []Ticket{x, b}, w); has(ns, KindHighAdmin, "git-admin") {
		t.Fatalf("после переоткрытия срок начался заново: %+v", ns)
	}
	w.now = w.now.Add(4*time.Hour + time.Minute)
	if ns := step(s, []Ticket{x, b}, w); !has(ns, KindHighAdmin, "git-admin") {
		t.Fatalf("после нового срока письмо админу есть: %+v", ns)
	}
}

func TestHighJournalDoesNotBlockAdminChain(t *testing.T) {
	w := newWorld(ModeOn)
	w.live["git-admin"], w.free["git-admin"] = true, true
	s := seeded(w)
	a := tick("HIGH", "открыт")
	a.Key, a.Slug, a.Journal = "m/20261104-0950-a", "a", true
	b := tick("HIGH", "открыт")
	b.Key, b.Slug, b.BlockedBy = "m/20261104-0951-b", "b", []string{"a"}
	step(s, []Ticket{a, b}, w)
	w.now = w.now.Add(5 * time.Hour)
	if ns := step(s, []Ticket{a, b}, w); !has(ns, KindHighAdmin, "git-admin") {
		t.Fatalf("журнальный блокер не удерживает письмо зависимого HIGH: %+v", ns)
	}
}

func TestHighLegacyStateGetsUnblockedGraceOnFirstCheck(t *testing.T) {
	w := newWorld(ModeOn)
	w.live["git-admin"], w.free["git-admin"] = true, true
	x := tick("HIGH", "открыт")
	x.BlockedBy = []string{"y"}
	b := tick("MED", "готово")
	b.Key, b.Slug = "m/20261104-0900-y", "y"
	s := &State{Tickets: map[string]*ticketState{
		x.Key: {Prio: "HIGH", Seen: w.now.Add(-12 * time.Hour)},
	}}
	if ns := step(s, []Ticket{x, b}, w); has(ns, KindHighAdmin, "git-admin") {
		t.Fatalf("старое состояние получает льготу при первой оценке: %+v", ns)
	}
	w.now = w.now.Add(4*time.Hour - time.Minute)
	if ns := step(s, []Ticket{x, b}, w); has(ns, KindHighAdmin, "git-admin") {
		t.Fatalf("до конца льготного срока письма нет: %+v", ns)
	}
	w.now = w.now.Add(2 * time.Minute)
	if ns := step(s, []Ticket{x, b}, w); !has(ns, KindHighAdmin, "git-admin") {
		t.Fatalf("после льготного срока письмо есть: %+v", ns)
	}
}

func TestHighAdminWeekendGraceStartsFromWorkday(t *testing.T) {
	loc := time.FixedZone("UTC", 0)
	w := newWorld(ModeOn)
	w.now = time.Date(2026, 11, 6, 10, 0, 0, 0, loc) // Friday
	w.rest = Rest{Roots: []string{"/h/m"}, Zone: loc}
	w.live["git-admin"], w.free["git-admin"] = true, true
	s := seeded(w)
	x := tick("HIGH", "открыт")
	x.Dir, x.BlockedBy = "/h/m", []string{"y"}
	b := tick("MED", "в работе")
	b.Key, b.Slug, b.Dir, b.Executor = "m/20261104-0900-y", "y", "/h/m", "m-master"
	step(s, []Ticket{x, b}, w)
	b.Status = "готово"
	w.now = time.Date(2026, 11, 6, 11, 0, 0, 0, loc)
	step(s, []Ticket{x, b}, w)
	w.now = time.Date(2026, 11, 7, 10, 0, 0, 0, loc) // субботний проход переносит Seen на понедельник
	step(s, []Ticket{x, b}, w)
	w.now = time.Date(2026, 11, 9, 0, 0, 0, 0, loc) // Monday, rest moves Seen to now
	if ns := step(s, []Ticket{x, b}, w); has(ns, KindHighAdmin, "git-admin") {
		t.Fatalf("после выходных срок начинается заново: %+v", ns)
	}
	w.now = w.now.Add(3*time.Hour + 59*time.Minute)
	if ns := step(s, []Ticket{x, b}, w); has(ns, KindHighAdmin, "git-admin") {
		t.Fatalf("в первые четыре рабочих часа письма нет: %+v", ns)
	}
	w.now = w.now.Add(2 * time.Minute)
	if ns := step(s, []Ticket{x, b}, w); !has(ns, KindHighAdmin, "git-admin") {
		t.Fatalf("после четырёх рабочих часов письмо есть: %+v", ns)
	}
}

func TestHighAdminChainDoesNotMuteForLogOnlyHead(t *testing.T) {
	w := newWorld(ModeLog)
	w.live["git-admin"] = true
	a := tick("HIGH", "открыт")
	a.Key, a.Slug = "m/20261104-0950-a", "a"
	b := tick("HIGH", "открыт")
	b.Key, b.Slug, b.BlockedBy = "m/20261104-0951-b", "b", []string{"a"}
	s := &State{Tickets: map[string]*ticketState{
		a.Key: {Prio: "HIGH", Seen: w.now.Add(-5 * time.Hour), Admin: mark{At: w.now.Add(-time.Hour), Mode: ModeLog}, HighChecked: true},
		b.Key: {Prio: "HIGH", Seen: w.now.Add(-5 * time.Hour), HighChecked: true},
	}}
	ns := s.Step([]Ticket{a, b}, w.view())
	if !has(ns, KindHighAdmin, "git-admin") {
		t.Fatalf("зависимый получает письмо при журнальной отметке головы: %+v", ns)
	}
}

func TestHighAdminChainDoesNotMuteForFrozenDeadHead(t *testing.T) {
	w := newWorld(ModeOn)
	w.home = "/h"
	w.live["git-admin"], w.live["dead-master"] = true, false
	a := tick("HIGH", "открыт")
	a.Key, a.Slug, a.Dir, a.Master = "a/20261104-0950-a", "a", "/h/git/frozen", "dead-master"
	b := tick("HIGH", "открыт")
	b.Key, b.Slug, b.Dir, b.Master, b.BlockedBy = "b/20261104-0951-b", "b", "/h/git/main", "dead-master", []string{"git/frozen/a"}
	s := &State{Tickets: map[string]*ticketState{
		b.Key: {Prio: "HIGH", Seen: w.now.Add(-5 * time.Hour), HighChecked: true},
	}}
	v := w.view()
	v.Frozen = func(dir string) (bool, error) { return dir == a.Dir, nil }
	ns := s.Step([]Ticket{a, b}, v)
	if !has(ns, KindHighAdmin, "git-admin") || len(ns) != 1 || ns[0].Key != b.Key {
		t.Fatalf("зависимый получает письмо, замороженная голова — нет: %+v", ns)
	}
}

func TestHighAdminDeadMasterChainSendsOnlyHeadNotice(t *testing.T) {
	w := newWorld(ModeOn)
	w.live["dead-master"] = false
	w.live["git-admin"] = true
	a := tick("HIGH", "открыт")
	a.Key, a.Slug, a.Master = "m/20261104-0950-a", "a", "dead-master"
	b := tick("HIGH", "открыт")
	b.Key, b.Slug, b.Master, b.BlockedBy = "m/20261104-0951-b", "b", "dead-master", []string{"a"}
	s := &State{Tickets: map[string]*ticketState{
		a.Key: {Prio: "HIGH", Seen: w.now.Add(-5 * time.Hour), HighChecked: true},
		b.Key: {Prio: "HIGH", Seen: w.now.Add(-5 * time.Hour), HighChecked: true},
	}}
	ns := s.Step([]Ticket{a, b}, w.view())
	var keys []string
	for _, n := range ns {
		if n.Kind == KindHighAdmin {
			keys = append(keys, n.Key)
		}
	}
	if len(keys) != 1 || keys[0] != a.Key {
		t.Fatalf("одно письмо по голове цепочки %q, получено %v: %+v", a.Key, keys, ns)
	}
}

func TestHighAdminPreviousPassConfirmMutesDependent(t *testing.T) {
	w := newWorld(ModeOn)
	w.live["git-admin"] = true
	s := seeded(w)
	a := tick("HIGH", "открыт")
	a.Key, a.Slug = "m/20261104-0950-a", "a"
	b := tick("HIGH", "открыт")
	b.Key, b.Slug, b.BlockedBy = "m/20261104-0951-b", "b", []string{"a"}
	step(s, []Ticket{a, b}, w)
	w.now = w.now.Add(5 * time.Hour)
	ns := s.Step([]Ticket{a, b}, w.view())
	var headNotice *Notice
	for i := range ns {
		if ns[i].Kind == KindHighAdmin && ns[i].Key == a.Key {
			headNotice = &ns[i]
		}
	}
	if headNotice == nil {
		t.Fatalf("первый проход должен выдать письмо по голове A: %+v", ns)
	}
	s.Confirm(*headNotice, w.view())
	if ns = s.Step([]Ticket{a, b}, w.view()); has(ns, KindHighAdmin, "git-admin") {
		t.Fatalf("подтверждённое в прошлом проходе письмо по A глушит письмо B: %+v", ns)
	}
}

func TestHighAdminConfirmUnsentDoesNotMuteDependent(t *testing.T) {
	w := newWorld(ModeOn)
	s := seeded(w)
	a := tick("HIGH", "открыт")
	a.Key, a.Slug = "m/20261104-0950-a", "a"
	step(s, []Ticket{a}, w)
	n := Notice{Kind: KindHighAdmin, Key: a.Key, Serious: true, To: "git-admin"}
	s.ConfirmUnsent(n, w.view())
	if !s.Tickets[a.Key].HighAdminSentAt.IsZero() {
		t.Fatalf("ConfirmUnsent записал подтверждённую доставку: %+v", s.Tickets[a.Key])
	}
}

func TestHighAdminStateSaveLoadPreservesWaitFields(t *testing.T) {
	w := newWorld(ModeOn)
	at := w.now.Add(-time.Hour)
	s := &State{Seeded: true, Tickets: map[string]*ticketState{
		"m/task": {HighWaiting: true, HighUnblockedAt: at, HighChecked: true, HighAdminSentAt: at.Add(time.Minute)},
	}}
	path := filepath.Join(t.TempDir(), "state.json")
	if err := s.Save(path); err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadState(path)
	if err != nil {
		t.Fatal(err)
	}
	got := loaded.Tickets["m/task"]
	if got == nil || !got.HighWaiting || !got.HighUnblockedAt.Equal(at) || !got.HighChecked || !got.HighAdminSentAt.Equal(at.Add(time.Minute)) {
		t.Fatalf("поля HIGH не пережили Save/Load: %+v", got)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(b, &raw); err != nil {
		t.Fatal(err)
	}
	var tickets map[string]json.RawMessage
	if err := json.Unmarshal(raw["tickets"], &tickets); err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(tickets["m/task"], &fields); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"high_waiting", "high_unblocked_at", "high_checked", "high_admin_sent_at"} {
		if _, ok := fields[name]; !ok {
			t.Errorf("в state.json отсутствует поле %q: %s", name, b)
		}
	}
}

func TestHighAdminCycleSendsNotice(t *testing.T) {
	w := newWorld(ModeOn)
	w.live["git-admin"] = true
	s := seeded(w)
	a := tick("HIGH", "открыт")
	a.Key, a.Slug, a.BlockedBy = "m/20261104-0950-a", "a", []string{"b"}
	b := tick("HIGH", "открыт")
	b.Key, b.Slug, b.BlockedBy = "m/20261104-0951-b", "b", []string{"a"}
	step(s, []Ticket{a, b}, w)
	w.now = w.now.Add(5 * time.Hour)
	ns := step(s, []Ticket{a, b}, w)
	var keys []string
	for _, n := range ns {
		if n.Kind == KindHighAdmin {
			keys = append(keys, n.Key)
		}
	}
	if !slices.Contains(keys, a.Key) {
		t.Fatalf("в цикле A ↔ B должно уйти письмо по A при обходе с B, получено %v: %+v", keys, ns)
	}
}

func TestHighAdminCycleSuppressedCandidateDoesNotMuteTail(t *testing.T) {
	w := newWorld(ModeOn)
	w.live["git-admin"] = true
	s := seeded(w)
	a := tick("HIGH", "открыт")
	a.Key, a.Slug, a.BlockedBy = "m/20261104-0950-a", "a", []string{"b"}
	b := tick("HIGH", "открыт")
	b.Key, b.Slug, b.BlockedBy = "m/20261104-0951-b", "b", []string{"a"}
	c := tick("HIGH", "открыт")
	c.Key, c.Slug, c.BlockedBy = "m/20261104-0952-c", "c", []string{"b"}
	ts := []Ticket{a, b, c}
	step(s, ts, w)
	s.Tickets[a.Key].Seen = w.now.Add(-5 * time.Hour)
	s.Tickets[b.Key].Seen = w.now.Add(-5 * time.Hour)
	s.Tickets[a.Key].HighUnblockedAt = w.now.Add(-5 * time.Hour)
	s.Tickets[b.Key].HighUnblockedAt = w.now.Add(-5 * time.Hour)
	s.Tickets[c.Key].Seen = w.now.Add(-3 * time.Hour)
	s.Tickets[c.Key].HighUnblockedAt = w.now.Add(-3 * time.Hour)
	s.Tickets[a.Key].Admin, s.Tickets[b.Key].Admin, s.Tickets[c.Key].Admin = mark{}, mark{}, mark{}
	ns := s.Step(ts, w.view())
	var cycle *Notice
	for i := range ns {
		if ns[i].Kind == KindHighAdmin {
			if cycle != nil {
				t.Fatalf("первый проход отправил несколько писем: %+v", ns)
			}
			cycle = &ns[i]
		}
	}
	if cycle == nil || cycle.Key != a.Key {
		t.Fatalf("первый проход цикла должен отправить A, получено %+v", ns)
	}
	s.Confirm(*cycle, w.view())
	w.now = w.now.Add(2 * time.Hour)
	ns = s.Step(ts, w.view())
	if !has(ns, KindHighAdmin, "git-admin") || len(highAdminKeys(ns)) != 1 || highAdminKeys(ns)[0] != c.Key {
		t.Fatalf("подавленный B не должен глушить C; цикл не повторяется: %+v", ns)
	}
}

func TestHighAdminCycleExternalConfirmedBlockerSuppressesCycle(t *testing.T) {
	w := newWorld(ModeOn)
	w.live["git-admin"] = true
	s := seeded(w)
	a := tick("HIGH", "открыт")
	a.Key, a.Slug, a.BlockedBy = "m/20261104-0950-a", "a", []string{"b", "c"}
	b := tick("HIGH", "открыт")
	b.Key, b.Slug, b.BlockedBy = "m/20261104-0951-b", "b", []string{"a"}
	c := tick("HIGH", "открыт")
	c.Key, c.Slug = "m/20261104-0952-c", "c"
	ts := []Ticket{a, b, c}
	step(s, ts, w)
	for _, ticket := range ts[:2] {
		s.Tickets[ticket.Key].Seen = w.now.Add(-5 * time.Hour)
		s.Tickets[ticket.Key].HighUnblockedAt = w.now.Add(-5 * time.Hour)
		s.Tickets[ticket.Key].Admin = mark{}
	}
	s.Tickets[c.Key].HighAdminSentAt = w.now
	ns := s.Step(ts, w.view())
	for _, key := range highAdminKeys(ns) {
		if key == a.Key {
			t.Fatalf("подтверждённый внешний блокер должен подавить письмо A: %+v", ns)
		}
	}
}

func TestHighAdminThreeTicketCycleMakesProgress(t *testing.T) {
	w := newWorld(ModeOn)
	w.live["git-admin"] = true
	s := seeded(w)
	a := tick("HIGH", "открыт")
	a.Key, a.Slug, a.BlockedBy = "m/20261104-0950-a", "a", []string{"b"}
	b := tick("HIGH", "открыт")
	b.Key, b.Slug, b.BlockedBy = "m/20261104-0951-b", "b", []string{"c"}
	c := tick("HIGH", "открыт")
	c.Key, c.Slug, c.BlockedBy = "m/20261104-0952-c", "c", []string{"a"}
	ts := []Ticket{a, b, c}
	step(s, ts, w)
	for pass := range 3 {
		for _, ticket := range ts {
			st := s.Tickets[ticket.Key]
			st.Seen = w.now.Add(-10 * time.Hour)
			st.HighUnblockedAt = w.now.Add(-10 * time.Hour)
			st.Admin = mark{}
		}
		ns := step(s, ts, w)
		confirmedInCycle := false
		for _, ticket := range ts {
			if previouslySentHighAdmin(s.Tickets[ticket.Key]) {
				confirmedInCycle = true
			}
		}
		if len(highAdminKeys(ns)) == 0 && !confirmedInCycle {
			t.Fatalf("проход %d не отправил и не сохранил подтверждённое письмо в цикле: %+v", pass+1, ns)
		}
		w.now = w.now.Add(5 * time.Hour)
	}
}

func TestHighAdminIntersectingCyclesMakeProgress(t *testing.T) {
	w := newWorld(ModeOn)
	w.live["git-admin"] = true
	s := seeded(w)
	a := tick("HIGH", "открыт")
	a.Key, a.Slug, a.BlockedBy = "m/20261104-0950-a", "a", []string{"b"}
	b := tick("HIGH", "открыт")
	b.Key, b.Slug, b.BlockedBy = "m/20261104-0951-b", "b", []string{"a", "c"}
	c := tick("HIGH", "открыт")
	c.Key, c.Slug, c.BlockedBy = "m/20261104-0952-c", "c", []string{"b"}
	ts := []Ticket{a, b, c}
	step(s, ts, w)
	for _, ticket := range ts {
		st := s.Tickets[ticket.Key]
		st.Seen = w.now.Add(-5 * time.Hour)
		st.HighUnblockedAt = w.now.Add(-5 * time.Hour)
		st.Admin = mark{}
	}
	ns := s.Step(ts, w.view())
	if len(highAdminKeys(ns)) == 0 {
		t.Fatalf("пересекающиеся циклы A ↔ B и B ↔ C должны отправить хотя бы одно письмо: %+v", ns)
	}
}

func highAdminKeys(ns []Notice) []string {
	var keys []string
	for _, n := range ns {
		if n.Kind == KindHighAdmin {
			keys = append(keys, n.Key)
		}
	}
	return keys
}

func TestHighAdminSeedMarkDoesNotMuteDependent(t *testing.T) {
	w := newWorld(ModeOn)
	w.live["git-admin"] = true
	s := &State{}
	a := tick("HIGH", "открыт")
	a.Key, a.Slug = "m/20261104-0950-a", "a"
	if ns := step(s, []Ticket{a}, w); has(ns, KindHighAdmin, "git-admin") {
		t.Fatalf("посев головы не отправляет письмо: %+v", ns)
	}
	if !s.Tickets[a.Key].Admin.At.Equal(w.now) {
		t.Fatalf("посев отметил Admin: %+v", s.Tickets[a.Key])
	}
	b := tick("HIGH", "открыт")
	b.Key, b.Slug, b.BlockedBy = "m/20261104-0951-b", "b", []string{"a"}
	step(s, []Ticket{a, b}, w)
	w.now = w.now.Add(4*time.Hour + time.Minute)
	if ns := step(s, []Ticket{a, b}, w); !has(ns, KindHighAdmin, "git-admin") {
		t.Fatalf("письмо по зависимому после четырёх часов: %+v", ns)
	}
}

func TestHighAdminPriorPeriodMarkDoesNotMuteDependent(t *testing.T) {
	w := newWorld(ModeOn)
	w.live["git-admin"] = true
	s := seeded(w)
	a := tick("HIGH", "открыт")
	a.Key, a.Slug = "m/20261104-0950-a", "a"
	step(s, []Ticket{a}, w)
	w.now = w.now.Add(5 * time.Hour)
	if ns := step(s, []Ticket{a}, w); !has(ns, KindHighAdmin, "git-admin") {
		t.Fatalf("голова получила настоящее письмо: %+v", ns)
	}
	a.Status, a.Executor = "в работе", "m-master"
	step(s, []Ticket{a}, w)
	w.now = w.now.Add(time.Minute)
	a.Status, a.Executor = "открыт", ""
	step(s, []Ticket{a}, w)
	b := tick("HIGH", "открыт")
	b.Key, b.Slug, b.BlockedBy = "m/20261104-0951-b", "b", []string{"a"}
	step(s, []Ticket{a, b}, w)
	w.now = w.now.Add(4*time.Hour + time.Minute)
	if ns := step(s, []Ticket{a, b}, w); !has(ns, KindHighAdmin, "git-admin") {
		t.Fatalf("старое письмо головы не глушит письмо нового периода по B: %+v", ns)
	}
}

func TestHighAdminWaitResetsAcrossPriorityExit(t *testing.T) {
	w := newWorld(ModeOn)
	w.live["git-admin"], w.free["git-admin"] = true, true
	s := seeded(w)
	x := tick("HIGH", "открыт")
	x.BlockedBy = []string{"y"}
	b := tick("MED", "в работе")
	b.Key, b.Slug, b.Executor = "m/20261104-0900-y", "y", "m-master"
	step(s, []Ticket{x, b}, w)
	w.now = w.now.Add(5 * time.Hour)
	x.Prio = "CRIT"
	b.Status = "готово"
	step(s, []Ticket{x, b}, w)
	st := s.Tickets[x.Key]
	if st.HighWaiting || !st.HighUnblockedAt.IsZero() || st.HighChecked {
		t.Fatalf("при выходе из HIGH очищены ожидание и признак проверки: %+v", st)
	}
	w.now = w.now.Add(time.Hour)
	x.Prio = "HIGH"
	if ns := step(s, []Ticket{x, b}, w); has(ns, KindHighAdmin, "git-admin") {
		t.Fatalf("после возврата в HIGH таймер начинается заново: %+v", ns)
	}
	w.now = w.now.Add(4*time.Hour - time.Minute)
	if ns := step(s, []Ticket{x, b}, w); has(ns, KindHighAdmin, "git-admin") {
		t.Fatalf("до нового четырёхчасового срока письма нет: %+v", ns)
	}
	w.now = w.now.Add(2 * time.Minute)
	if ns := step(s, []Ticket{x, b}, w); !has(ns, KindHighAdmin, "git-admin") {
		t.Fatalf("после нового срока письмо есть: %+v", ns)
	}
}

func TestHighAdminCrossProjectBlockers(t *testing.T) {
	home := "/srv/u7"
	makeWorld := func() *world {
		w := newWorld(ModeOn)
		w.home = home
		w.live["git-admin"], w.free["git-admin"], w.free["m-master"] = true, true, true
		return w
	}
	check := func(t *testing.T, ref, status string, includeBlocker, moving, wantLetter, wantMissing bool) {
		t.Helper()
		w := makeWorld()
		s := seeded(w)
		x := tick("HIGH", "открыт")
		x.Dir, x.BlockedBy = home+"/git/main", []string{ref}
		ts := []Ticket{x}
		if includeBlocker {
			b := tick("MED", status)
			b.Key, b.Project, b.Slug, b.Dir, b.Executor = "other/20261124-1057-slug-x", "other", "slug-x", home+"/git/other", "other-master"
			if !moving {
				b.Executor = ""
			}
			w.live["other-master"] = true
			ts = append(ts, b)
		}
		step(s, ts, w)
		w.now = w.now.Add(5 * time.Hour)
		var admin Notice
		for _, n := range step(s, ts, w) {
			if n.Kind == KindHighAdmin {
				admin = n
			}
		}
		if (admin.Kind == KindHighAdmin) != wantLetter {
			t.Fatalf("письмо админу = %v, ждали %v: %+v", admin.Kind == KindHighAdmin, wantLetter, admin)
		}
		if wantLetter && strings.Contains(admin.Line, "связь "+ref+" не найдена") != wantMissing || !wantMissing && strings.Contains(admin.Line, "не найдена") {
			t.Fatalf("строка письма = %q, пометка не найдена = %v", admin.Line, wantMissing)
		}
	}
	t.Run("git движется по slug", func(t *testing.T) {
		check(t, "git/other/slug-x", "в работе", true, true, false, false)
	})
	t.Run("git закрыт", func(t *testing.T) {
		check(t, "git/other/slug-x", "готово", true, false, true, false)
	})
	t.Run("git не найден", func(t *testing.T) {
		check(t, "git/other/slug-x", "", false, false, true, true)
	})
	if dir, id, ok := blockerLocation("work/project/task", Ticket{}, home); !ok || dir != home+"/work/project" || id != "task" {
		t.Fatalf("work-ссылка разобрана как %q, %q, %v", dir, id, ok)
	}
}

// Старый state.json: у головы отметка Admin ModeOn без подтверждённой доставки (посев прежней версией, режим log) —
// зависимый не глушится (ревью 4).
func TestHighAdminLegacyAdminMarkDoesNotMuteDependent(t *testing.T) {
	w := newWorld(ModeOn)
	w.live["git-admin"] = true
	s := seeded(w)
	a := tick("HIGH", "открыт")
	a.Key, a.Slug = "m/20261104-0950-a", "a"
	step(s, []Ticket{a}, w)
	st := s.Tickets[a.Key]
	st.Admin = mark{At: w.now, Mode: ModeOn}
	st.HighAdminSentAt = time.Time{}
	b := tick("HIGH", "открыт")
	b.Key, b.Slug, b.BlockedBy = "m/20261104-0951-b", "b", []string{"a"}
	step(s, []Ticket{a, b}, w)
	w.now = w.now.Add(4*time.Hour + time.Minute)
	if ns := step(s, []Ticket{a, b}, w); !has(ns, KindHighAdmin, "git-admin") {
		t.Fatalf("отметка Admin без доставки не глушит письмо по B: %+v", ns)
	}
}
