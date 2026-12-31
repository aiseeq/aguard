package queue

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

// Приёмка long-work-letter-1229. Дни: 24.12.2026 — четверг, 26–27.12 — выходные.

func stallTicket(slug, prio, diff string) Ticket {
	return Ticket{Key: "p/" + slug, Project: "p", Dir: "/h/git/p", Slug: slug, Title: "Дело " + slug, Prio: prio, Diff: diff,
		Status: StatusWorking, Executor: "p-master", Master: "p-master", Admin: "git-admin", Created: at("2026-12-01T09:00:00+01:00")}
}

// stallFile — тикет с журналом из строк «27 13:51 note — p-master: …» декабря 2026.
func stallFile(t Ticket, now time.Time, lines ...string) WorkFile {
	var b strings.Builder
	b.WriteString("# Дело\n\nСтатус: в работе\n\n## Журнал\n")
	for _, l := range lines {
		b.WriteString("- 2026-12-" + l + "\n")
	}
	return ReadWork(t, now, WorkCopy{Body: b.String()})
}

func idle(*WorkFile) bool { return false }

func sinceOf(t *testing.T, works []Work, slug string) string {
	t.Helper()
	i := slices.IndexFunc(works, func(w Work) bool { return w.Ticket.Slug == slug })
	if i < 0 {
		t.Fatalf("дела %s нет: %v", slug, works)
	}
	if works[i].Since.IsZero() {
		return ""
	}
	return works[i].Since.Format("02.01")
}

func TestStalledSince(t *testing.T) {
	now := at("2026-12-29T12:00:00+01:00")
	for _, c := range []struct {
		name        string
		own, others []string
		want        string
	}{
		{"два дня другой работы после шага", []string{"27 13:51 note — p-master: шаг"},
			[]string{"28 10:00 note — p-master: шаг", "29 09:00 note — p-master: шаг"}, "29.12"},
		{"после шага только запуски бойцов", []string{"27 13:51 note — p-master: шаг",
			"28 11:00 note — worker: worker 1228-1100-a: боец terra HUNT, задача a", "29 08:00 note — worker: worker 1228-1100-a: продолжение, раунд 2"},
			[]string{"28 10:00 note — p-master: шаг", "29 09:00 note — p-master: шаг"}, "29.12"},
		{"шаг вчера вечером, другое — вчера же и сегодня", []string{"28 22:00 note — p-master: шаг"},
			[]string{"28 23:00 note — p-master: шаг", "29 09:00 note — p-master: шаг"}, ""},
		{"выходные без работы не считаются", []string{"25 18:00 note — p-master: шаг"},
			[]string{"25 19:00 note — p-master: шаг", "28 10:00 note — p-master: шаг"}, ""},
		{"исход бойца — шаг", []string{"27 13:51 note — p-master: шаг", "29 08:00 note — worker: worker 1228-1100-a: находки-подтверждены; учтены"},
			[]string{"28 10:00 note — p-master: шаг", "29 09:00 note — p-master: шаг"}, ""},
		{"коммит — шаг", []string{"27 13:51 note — p-master: шаг", "28 08:00 note — graft: 08:00 CET graft commit 99b33c9d082d on main: fix"},
			[]string{"28 10:00 note — p-master: шаг", "29 09:00 note — p-master: шаг"}, ""},
		{"tk, aguard, админ и авторазблокировка — не шаги", []string{"27 13:51 note — p-master: шаг", "28 08:00 note — tk: проверка: x",
			"28 08:01 note — aguard: письмо", "28 08:02 note — git-admin: вопрос", "28 08:03 разблокирован — p-master — b: закрыт"},
			[]string{"28 10:00 note — p-master: шаг", "29 09:00 note — p-master: шаг"}, "29.12"},
		{"ждёт и снова в работе — ответ мастера", []string{"27 13:51 note — p-master: шаг", "29 08:00 ждёт — p-master — 30.12: ответ", "29 08:00 в работе — p-master"},
			[]string{"28 10:00 note — p-master: шаг", "29 09:00 note — p-master: шаг"}, ""},
	} {
		files := []WorkFile{stallFile(stallTicket("a", "HIGH", "ARCH"), now, c.own...), stallFile(stallTicket("b", "HIGH", "DO"), now, c.others...)}
		if got := sinceOf(t, Works(files, idle), "a"); got != c.want {
			t.Errorf("%s: стоит с %q, нужно %q", c.name, got, c.want)
		}
	}
}

// Закрытие чужими руками с сессией мастера — шаг мастера: приёмку ведёт он.
func TestReadWorkCheckerSession(t *testing.T) {
	now := at("2026-12-29T12:00:00+01:00")
	w := stallFile(stallTicket("a", "HIGH", ""), now, "28 08:03 готово — worker-1228-ask (session p-master): принято", "28 08:04 готово — reviewer (session x-master): принято",
		"28 09:00 готово — fresh:aa7a5aca (session p-master): принято")
	if len(w.Steps) != 2 || w.Steps[1].Format("02.01 15:04") != "28.12 09:00" || w.Steps[0].Format("02.01 15:04") != "28.12 08:03" {
		t.Fatalf("шаги %v", w.Steps)
	}
}

// Имя с двоеточием читается целиком: письмо о передаче дела называет исполнителя.
func TestReadWorkAuthorWithColon(t *testing.T) {
	now := at("2026-12-29T12:00:00+01:00")
	w := stallFile(stallTicket("a", "HIGH", ""), now, "28 08:03 готово — fresh:aa7a5aca (session dream-master): принято")
	if past := w.Until(now); past.Ticket.Executor != "fresh:aa7a5aca" {
		t.Fatalf("автор %q", past.Ticket.Executor)
	}
}

// Записи, которые tk составил сам, о связи с другим тикетом, — не шаги, хотя подписаны мастером; его записка — шаг.
func TestReadWorkSkipsRecordsOfTK(t *testing.T) {
	now := at("2026-12-29T12:00:00+01:00")
	const raised, renamed = "28 08:00 note — p-master: приоритет MED → HIGH: блокирует git/x/b", "28 08:00 переименован — p-master: 20261220-1000-MED-DO-a.md → 20261220-1000-HIGH-DO-a.md"
	for _, c := range []struct {
		step    bool
		records []string
	}{
		{false, []string{"28 08:00 note — p-master: блокирует git/x/b"}},
		{false, []string{"28 08:00 note — p-master: заблокирован b"}},
		{false, []string{raised, renamed}},
		{false, []string{"28 08:00 note — p-master: связь с b снята"}},
		{false, []string{"28 08:00 note — p-master: заблокированный git/x/b закрыт, приоритет не менялся: понизь, если не нужен"}},
		{false, []string{"28 08:00 note — p-master: заблокированный git/x/b понижен, приоритет не менялся: понизь, если не нужен"}},
		{false, []string{"28 08:00 note — p-master: заблокированный b перенесён в SRV-12"}},
		{false, []string{"28 08:00 note — p-master: блокирующий SRV-12 вне tk: подними в трекере"}},
		{false, []string{"28 08:00 note — p-master: блокирующий git/x/b закрыт"}},
		{false, []string{"28 08:00 разблокирован — p-master — git/x/b: закрыт"}},
		{true, []string{"28 08:00 note — p-master: проверил, блокирует git/x/b только замер"}},
		{true, []string{"28 08:00 note — p-master: заблокирован b, пока делаю вторую часть"}},
		{true, []string{"28 08:00 note — p-master: блокирует git/x/b\n  разобрал, чем именно"}},
		{true, []string{renamed}},
	} {
		records := append([]string{"27 13:51 note — p-master: шаг"}, c.records...)
		w := stallFile(stallTicket("a", "HIGH", "DO"), now, records...)
		if got := len(w.Steps) > 1; got != c.step {
			t.Errorf("%q: шаг %v, нужно %v", c.records, got, c.step)
		}
	}
}

// Подъём приоритета и переименование узнаются в паре и тогда, когда они лежат в ветке, а в основном дереве есть запись
// той же минуты.
func TestReadWorkTKPairInBranch(t *testing.T) {
	now := at("2026-12-29T12:00:00+01:00")
	body := func(lines ...string) WorkCopy {
		return WorkCopy{Body: "# Дело\n\n## Журнал\n- 2026-12-" + strings.Join(lines, "\n- 2026-12-") + "\n"}
	}
	const step, raised, other, renamed = "27 13:51 note — p-master: шаг", "28 08:00 note — p-master: приоритет MED → HIGH: блокирует b",
		"28 08:00 note — x-master: вопрос", "28 08:00 переименован — p-master: 1-MED-a.md → 1-HIGH-a.md"
	for name, copies := range map[string][2]WorkCopy{
		"в ветке": {body(step, other), body(step, raised, renamed)},
		"подъём уже влит, рядом чужая": {body(step, raised, other), body(step, raised, renamed)},
	} {
		if w := ReadWork(stallTicket("a", "HIGH", "DO"), now, copies[0], copies[1]); len(w.Steps) != 1 {
			t.Errorf("%s: шаги %v", name, w.Steps)
		}
	}
}

func TestReadWorkSeparateJournal(t *testing.T) {
	now := at("2027-01-02T12:00:00+01:00")
	journal := "# Журнал\n### Исходы (27.12 13:51)\nтекст (01.01 10:00)\n### Итог 2 (27.12 (28.12 09:10))\n### С поясом (29.12 07:00 CET)\n### С годом (30.12.2026, 08:15)\n### Без часов (31.12)\n### Новый год (01.01 00:10)\n```\n### код (02.01 11:00)\n```\n"
	w := ReadWork(stallTicket("a", "HIGH", ""), now, WorkCopy{Body: "# Дело\n", Journal: journal})
	var got []string
	for _, s := range w.Steps {
		got = append(got, s.Format("2006-01-02 15:04"))
	}
	want := []string{"2026-12-27 13:51", "2026-12-28 09:10", "2026-12-29 07:00", "2026-12-30 08:15", "2027-01-01 00:10"}
	if !slices.Equal(got, want) {
		t.Fatalf("шаги %v, нужно %v", got, want)
	}
}

func TestWorkLiveIn(t *testing.T) {
	now := at("2026-12-29T12:00:00+01:00")
	w := stallFile(stallTicket("a", "HIGH", ""), now, "28 11:00 note — worker: worker 1228-1100-w-other-name: боец terra HUNT, задача w-other-name")
	for _, c := range []struct {
		job  WorkerJob
		want bool
	}{
		{WorkerJob{ID: "1228-1100-w-other-name", Task: "w-other-name", Master: "p-master"}, true},
		{WorkerJob{ID: "1229-0900-a", Task: "a", Master: "p-master"}, true},
		{WorkerJob{ID: "1229-0900-rev-a", Task: "rev-a", Master: "p-master"}, true},
		{WorkerJob{ID: "1229-0900-a", Task: "a", Master: "x-master"}, false},
		{WorkerJob{ID: "1229-0900-b", Task: "b", Master: "p-master"}, false},
	} {
		if got := w.LiveIn([]WorkerJob{c.job}); got != c.want {
			t.Errorf("%+v: %v", c.job, got)
		}
	}
}

// stallView — живые мастер и админ; дела works стоят, планка пропускает HIGH.
func stallView(now string, works ...Work) View {
	return View{Now: at(now), Lead: "lead", Alive: func(string) bool { return true }, Serious: func(string) bool { return true },
		Passes: func(t Ticket) bool { return t.Prio == "HIGH" || t.Prio == "CRIT" },
		Works: func(_ string, begun []Ticket) ([]Work, bool) {
			var out []Work
			for _, w := range works {
				if slices.ContainsFunc(begun, func(t Ticket) bool { return t.Key == w.Ticket.Key }) {
					out = append(out, w)
				}
			}
			return out, true
		}}
}

func stalledWork(slug, prio, diff, since string) Work {
	day := at("2026-12-" + since + "T00:00:00+01:00")
	return Work{Ticket: new(stallTicket(slug, prio, diff)), Step: day.AddDate(0, 0, -2), Since: day}
}

func ticketsOf(works []Work) []Ticket {
	var out []Ticket
	for _, w := range works {
		out = append(out, *w.Ticket)
	}
	return out
}

// stallRound — проход с доставкой: дела письма мастеру и дела строк админу.
func stallRound(s *State, now string, works ...Work) (letter, admin []string) {
	v := stallView(now, works...)
	s.init()
	for _, n := range s.stallNotices(ticketsOf(works), v) {
		s.Confirm(n, v)
		if n.Kind == KindStalledAdmin {
			admin = append(admin, n.To+":"+n.Key)
			continue
		}
		for _, w := range n.Stalled {
			letter = append(letter, w.Ticket.Slug)
		}
	}
	return letter, admin
}

func TestStalledLetterOrderAndRest(t *testing.T) {
	works := []Work{stalledWork("hunt-late", "HIGH", "HUNT", "29"), stalledWork("arch-old", "HIGH", "ARCH", "20"), stalledWork("arch-new", "HIGH", "ARCH", "27"),
		stalledWork("crit", "CRIT", "DO", "15"), stalledWork("med", "MED", "ARCH", "29"), {Ticket: new(stallTicket("moving", "CRIT", "ARCH"))}}
	busy := stalledWork("busy", "CRIT", "ARCH", "29")
	busy.Busy = true
	works = append(works, busy)
	works[2].Ticket.Journal = true
	var s State
	v := stallView("2026-12-29T10:00:00+01:00", works...)
	s.init()
	ns := s.stallNotices(ticketsOf(works), v)
	if len(ns) != 1 || ns[0].To != "p-master" {
		t.Fatalf("письма %+v", ns)
	}
	line := ns[0].Line
	rows := strings.Split(line, "\n")
	for i, want := range []string{"tk release", "1. p/crit (CRIT DO)", "2. p/arch-new (HIGH ARCH)", "3. p/arch-old (HIGH ARCH)", "Стоят ещё: 1."} {
		if i >= len(rows) || !strings.Contains(rows[i], want) {
			t.Errorf("строка %d: нет %q в\n%s", i, want, line)
		}
	}
	if !strings.Contains(rows[2], "последний шаг 25.12") || !strings.Contains(rows[2], "вместо release — tk wait со сроком") || strings.Contains(rows[1], "журнальный") {
		t.Errorf("дата и журнальный:\n%s", line)
	}
}

func TestStalledLowAfterMed(t *testing.T) {
	works := []Work{stalledWork("low", "LOW", "ARCH", "29"), stalledWork("med", "MED", "DO", "20")}
	if got := stalledInOrder(works, nil); len(got) != 2 || got[0].Ticket.Slug != "med" {
		t.Errorf("первым должно идти med: %v", got)
	}
}

func TestStalledPlank(t *testing.T) {
	med := stalledWork("med", "MED", "HUNT", "29")
	var s State
	if letter, _ := stallRound(&s, "2026-12-29T10:00:00+01:00", med); letter != nil {
		t.Errorf("MED при планке HIGH: %v", letter)
	}
	v := stallView("2026-12-29T10:00:00+01:00", med)
	v.Passes = func(Ticket) bool { return true }
	if ns := s.stallNotices(ticketsOf([]Work{med}), v); len(ns) != 1 {
		t.Errorf("MED при планке LOW: %v", ns)
	}
}

func TestStalledOnceADayThenAdmin(t *testing.T) {
	a, b := stalledWork("a", "HIGH", "ARCH", "28"), stalledWork("b", "HIGH", "HUNT", "28")
	var s State
	check := func(now, wantLetter, wantAdmin string, works ...Work) {
		t.Helper()
		letter, admin := stallRound(&s, now, works...)
		if got := strings.Join(letter, ","); got != wantLetter {
			t.Errorf("%s: в письме %q, нужно %q", now, got, wantLetter)
		}
		if got := strings.Join(admin, ","); got != wantAdmin {
			t.Errorf("%s: админу %q, нужно %q", now, got, wantAdmin)
		}
	}
	check("2026-12-28T09:59:00+01:00", "", "", a)
	check("2026-12-28T10:00:00+01:00", "a", "", a)
	check("2026-12-28T18:00:00+01:00", "", "", a, b)
	check("2026-12-29T10:00:00+01:00", "a,b", "", a, b)
	check("2026-12-30T10:00:00+01:00", "b,a", "git-admin:p/a", a, b) // о деле a админ узнал, место прежде у b
	check("2026-12-31T10:00:00+01:00", "a,b", "git-admin:p/b", a, b)
	a.Step = at("2026-12-31T12:00:00+01:00") // шаг: счёт заново
	a.Since = at("2027-01-03T00:00:00+01:00")
	check("2027-01-03T10:00:00+01:00", "a,b", "", a, b)
	check("2027-01-04T10:00:00+01:00", "a,b", "", a, b)
	check("2027-01-05T10:00:00+01:00", "a,b", "git-admin:p/a", a, b)
}

// Между двумя письмами о деле было письмо без него — подряд их не два.
func TestStalledSeriesBrokenByLetterWithout(t *testing.T) {
	low := stalledWork("low", "HIGH", "DO", "20")
	var top []Work
	for i := range stallShown {
		top = append(top, stalledWork(fmt.Sprintf("top%d", i), "CRIT", "ARCH", "28"))
	}
	var s State
	stallRound(&s, "2026-12-28T10:00:00+01:00", low)
	stallRound(&s, "2026-12-29T10:00:00+01:00", append(top, low)...)
	stallRound(&s, "2026-12-30T10:00:00+01:00", low)
	if _, admin := stallRound(&s, "2026-12-31T10:00:00+01:00", low); admin != nil {
		t.Errorf("админу: %v", admin)
	}
	if _, admin := stallRound(&s, "2027-01-02T10:00:00+01:00", low); len(admin) != 1 { // день без письма серию не рвёт
		t.Errorf("после двух писем подряд админу: %v", admin)
	}
}

func TestStalledSilent(t *testing.T) {
	a := stalledWork("a", "HIGH", "ARCH", "28")
	const now = "2026-12-29T10:00:00+01:00"
	for name, change := range map[string]func(*View, *Ticket){
		"пауза мастера":       func(v *View, _ *Ticket) { v.Paused = func(string) bool { return true } },
		"мастера нет":         func(v *View, _ *Ticket) { v.Alive = func(n string) bool { return n != "p-master" } },
		"бойцы не прочитаны":  func(v *View, _ *Ticket) { v.Works = func(string, []Ticket) ([]Work, bool) { return nil, false } },
		"ведёт не мастер":     func(_ *View, t *Ticket) { t.Executor = "x-master" },
		"тикет ждёт":          func(_ *View, t *Ticket) { t.Status = "ждёт" },
		"открытый не трогать": func(_ *View, t *Ticket) { t.Status = "открыт" },
	} {
		var s State
		s.init()
		v, ticket := stallView(now, a), *a.Ticket
		change(&v, &ticket)
		if ns := s.stallNotices([]Ticket{ticket}, v); len(ns) != 0 {
			t.Errorf("%s: %v", name, ns)
		}
	}
}

// Заморозка запрещает работу без мастера; живому письмо идёт: sc2go заморожен, а мастер в нём работает.
func TestStalledFrozenWithLiveMaster(t *testing.T) {
	a := stalledWork("a", "HIGH", "ARCH", "28")
	var s State
	s.init()
	v := stallView("2026-12-29T10:00:00+01:00", a)
	v.Frozen = func(string) (bool, error) { return true, nil }
	if ns := s.stallNotices([]Ticket{*a.Ticket}, v); len(ns) != 1 {
		t.Fatalf("письма %v", ns)
	}
}

// Дважды названный CRIT уступает место другим CRIT, но не HIGH.
func TestStalledToldKeepsPriority(t *testing.T) {
	crit := stalledWork("crit", "CRIT", "DO", "20")
	works := []Work{crit, stalledWork("h1", "HIGH", "ARCH", "28"), stalledWork("h2", "HIGH", "ARCH", "28"), stalledWork("h3", "HIGH", "ARCH", "28")}
	var s State
	for _, day := range []string{"28", "29", "30"} {
		if letter, _ := stallRound(&s, "2026-12-"+day+"T10:00:00+01:00", works...); len(letter) != stallShown || letter[0] != "crit" {
			t.Errorf("%s.12: %v", day, letter)
		}
	}
}

// Письмо не ушло — повтор через час, а не в каждый проход; стоящих дел утром нет — днём они ещё могут появиться.
func TestStalledRetry(t *testing.T) {
	a := stalledWork("a", "HIGH", "ARCH", "29")
	var s State
	s.init()
	ts := []Ticket{*a.Ticket}
	if ns := s.stallNotices(ts, stallView("2026-12-29T10:00:00+01:00", a)); len(ns) != 1 {
		t.Fatalf("первое: %v", ns)
	}
	if ns := s.stallNotices(ts, stallView("2026-12-29T10:30:00+01:00", a)); len(ns) != 0 {
		t.Fatalf("повтор раньше часа: %v", ns)
	}
	if ns := s.stallNotices(ts, stallView("2026-12-29T11:00:00+01:00", Work{Ticket: a.Ticket})); len(ns) != 0 {
		t.Fatalf("дело не стоит: %v", ns)
	}
	if ns := s.stallNotices(ts, stallView("2026-12-29T12:00:00+01:00", a)); len(ns) != 1 {
		t.Fatalf("после полудня дело встало: %v", ns)
	}
}
