package ioroute

import (
	"testing"
	"time"
)

var t0 = time.Date(2026, 11, 8, 12, 0, 0, 0, time.UTC)

func testConfig() Config {
	return Config{UrgentMin: 10 * time.Second, SeriesN: 3, SeriesWindow: 15 * time.Minute, Repeat: time.Hour,
		MachineN: 6, MachineOwners: 3, CrossWindow: 24 * time.Hour, Lead: "lead"}
}

func at(min float64, sec int64, owner, class string) Case {
	end := t0.Add(time.Duration(min * float64(time.Minute)))
	return Case{Start: end.Add(-time.Duration(sec) * time.Second), End: end, DurMS: sec * 1000, Owner: owner, Class: class}
}

func alive(names ...string) func(string) bool {
	m := map[string]bool{}
	for _, n := range names {
		m[n] = true
	}
	return func(s string) bool { return m[s] }
}

func letters(acts []Action) []Action {
	var out []Action
	for _, a := range acts {
		if a.Kind == Letter {
			out = append(out, a)
		}
	}
	return out
}

func tickets(acts []Action) []Action {
	var out []Action
	for _, a := range acts {
		if a.Kind == Ticket {
			out = append(out, a)
		}
	}
	return out
}

// Одиночный короткий фриз пробы агента (как 08.11 13:12, 4 с) — тикет его хозяину, писем нет.
func TestShortCaseTicketNoLetter(t *testing.T) {
	r := New(testConfig())
	acts := r.Route(at(0, 4, "dream-master", "go"), alive("dream-master", "lead"))
	if len(letters(acts)) != 0 || len(tickets(acts)) != 1 || tickets(acts)[0].Owner != "dream-master" || tickets(acts)[0].Class != "go" {
		t.Fatalf("акты %+v", acts)
	}
}

func TestWrapperNormalizationIsConsistentAcrossLeafAndCross(t *testing.T) {
	for _, tc := range []struct {
		wrapper string
		leaf    bool
		cross   bool
	}{
		{"python3.12", true, false},
		{"python3", false, true},
	} {
		t.Run(tc.wrapper, func(t *testing.T) {
			wrappers := []string{tc.wrapper}
			if got := IsWrapper("python3.12", wrappers); got != tc.leaf {
				t.Errorf("IsWrapper(%q) = %v, want %v", "python3.12", got, tc.leaf)
			}
			cfg := testConfig()
			cfg.Wrappers = wrappers
			r := New(cfg)
			for i, owner := range []string{"alice", "bob"} {
				c := at(float64(i), 3, owner, TicketClass("python3.12"))
				var hasCross bool
				for _, a := range r.Route(c, alive("alice", "bob", "lead")) {
					hasCross = hasCross || a.Why == WhyCross
				}
				if i == 1 && hasCross != tc.cross {
					t.Errorf("crossCheck wrapper %q produced cross=%v, want %v", tc.wrapper, hasCross, tc.cross)
				}
			}
		})
	}
}

func TestEmptyWrapperNeverMatchesEmptyClass(t *testing.T) {
	if IsWrapper("", []string{""}) {
		t.Fatal("empty wrapper matched an empty process class")
	}
	if IsWrapper("!!!", []string{"!!!"}) {
		t.Fatal("wrapper normalizing to empty matched an empty process class")
	}
	cfg := testConfig()
	cfg.Wrappers = []string{""}
	r := New(cfg)
	for _, owner := range []string{"alice", "bob"} {
		c := at(0, 3, owner, "")
		for _, a := range r.Route(c, alive("alice", "bob", "lead")) {
			if a.Why == WhyCross {
				t.Fatalf("empty class emitted cross action: %+v", a)
			}
		}
	}
}

func TestNoTicketRetainsCrossAndSuppressesDelayedTickets(t *testing.T) {
	cfg := testConfig()
	r := New(cfg)
	c := at(0, 12, "alice", "db")
	c.NoTicket = true
	for _, a := range r.Route(c, alive("alice", "lead")) {
		if a.Kind == Ticket {
			t.Fatalf("immediate ticket: %+v", a)
		}
	}
	c.End = c.End.Add(time.Second)
	for _, a := range r.Route(c, alive("alice", "lead")) {
		if a.Kind == Ticket {
			t.Fatalf("ticket during pause: %+v", a)
		}
	}
	for _, a := range r.Tick(c.End.Add(2 * cfg.Repeat)) {
		if a.Kind == Ticket {
			t.Fatalf("delayed ticket: %+v", a)
		}
	}
	c.Owner, c.End = "bob", c.End.Add(2*time.Hour)
	r.Route(c, alive("bob", "lead"))
	if got := r.Owners("db"); len(got) != 2 || got[0] != "alice" || got[1] != "bob" {
		t.Fatalf("cross owners = %v", got)
	}
}

// Длинный фриз — письмо хозяину сразу, лиду ничего.
func TestLongCaseLetterOwner(t *testing.T) {
	r := New(testConfig())
	acts := r.Route(at(0, 12, "dream-master", "go"), alive("dream-master", "lead"))
	l := letters(acts)
	if len(l) != 1 || l[0].To != "dream-master" || l[0].Why != WhyUrgent || len(tickets(acts)) != 0 {
		t.Fatalf("акты %+v", acts)
	}
}

func TestTicketOwnerDoesNotRedirectLettersOrSeries(t *testing.T) {
	cfg := testConfig()
	cfg.CrossWindow = 0
	cfg.Repeat = 0
	r := New(cfg)
	ownerAlive := alive("shop-master", "akit-master", "lead")
	c := at(0, 12, "shop-master", "tl")
	c.TicketOwner = "akit-master"
	acts := r.Route(c, ownerAlive)
	if l := letters(acts); len(l) != 1 || l[0].To != "shop-master" {
		t.Fatalf("срочное письмо не хозяину cgroup: %+v", acts)
	}
	r = New(cfg)
	for i, minute := range []float64{0, 1} {
		c = at(minute, 3, "shop-master", "tl")
		c.TicketOwner = []string{"akit-master", "other-tool-master"}[i]
		acts = r.Route(c, ownerAlive)
		if len(letters(acts)) != 0 {
			t.Fatalf("серия сменила хозяина на инструмент: %+v", acts)
		}
	}
	c = at(2, 3, "shop-master", "tl")
	c.TicketOwner = "third-tool-master"
	acts = r.Route(c, ownerAlive)
	if l := letters(acts); len(l) != 1 || l[0].To != "shop-master" {
		t.Fatalf("серийное письмо не хозяину cgroup: %+v", acts)
	}
}

func TestTicketOwnerRoutesTicketsAndCrossCheck(t *testing.T) {
	cfg := testConfig()
	r := New(cfg)
	first := at(0, 3, "host-a", "tl")
	first.TicketOwner = "akit-master"
	acts := r.Route(first, alive("host-a", "host-b", "akit-master", "lead"))
	if tk := tickets(acts); len(tk) != 1 || tk[0].Owner != "akit-master" {
		t.Fatalf("тикет не владельцу инструмента: %+v", acts)
	}
	second := at(60, 3, "host-b", "tl")
	second.TicketOwner = "akit-master"
	if l := letters(r.Route(second, alive("host-a", "host-b", "akit-master", "lead"))); len(l) != 0 {
		t.Fatalf("один владелец тикета сочтён разными хозяевами класса: %+v", l)
	}
	third := at(120, 3, "host-c", "tl")
	third.TicketOwner = "other-tool-master"
	if l := letters(r.Route(third, alive("host-a", "host-b", "host-c", "akit-master", "other-tool-master", "lead"))); len(l) != 1 || l[0].Why != WhyCross {
		t.Fatalf("cross не учёл владельца тикета: %+v", l)
	}
	if got := r.Owners("tl"); len(got) != 2 || got[0] != "akit-master" || got[1] != "other-tool-master" {
		t.Fatalf("владельцы cross %v", got)
	}
}

func TestCrossCheckSkipsConfiguredWrappers(t *testing.T) {
	cfg := testConfig()
	cfg.Wrappers = []string{"Bash"}
	for _, tc := range []struct {
		class     string
		wantCross bool
	}{
		{class: "bash", wantCross: false},
		{class: "go", wantCross: true},
	} {
		t.Run(tc.class, func(t *testing.T) {
			r := New(cfg)
			first := at(0, 3, "host-a", tc.class)
			acts := r.Route(first, alive("host-a", "host-b", "lead"))
			if len(tickets(acts)) != 1 || len(letters(acts)) != 0 {
				t.Fatalf("первый случай изменил тикет хозяину или отправил письмо: %+v", acts)
			}
			second := at(60, 3, "host-b", tc.class)
			acts = r.Route(second, alive("host-a", "host-b", "lead"))
			if len(tickets(acts)) != 1 {
				t.Errorf("тикет хозяину пропал: %+v", acts)
			}
			gotCross := false
			for _, act := range letters(acts) {
				gotCross = gotCross || act.To == "lead" && act.Why == WhyCross
			}
			if gotCross != tc.wantCross {
				t.Errorf("cross письмо лиду = %v, want %v; actions: %+v", gotCross, tc.wantCross, acts)
			}
		})
	}
}

func TestTicketOwnerWithoutCgroupOwnerGetsTicket(t *testing.T) {
	c := at(0, 3, "", "tl")
	c.TicketOwner = "akit-master"
	acts := New(testConfig()).Route(c, alive("akit-master", "lead"))
	if tk := tickets(acts); len(tk) != 1 || tk[0].Owner != "akit-master" || tk[0].Class != "tl" {
		t.Fatalf("без хозяина cgroup тикет не инструменту: %+v", acts)
	}
	for _, act := range acts {
		if act.Kind == Summary {
			t.Fatalf("случай с TicketOwner ушёл в сводку: %+v", acts)
		}
	}
	c = at(1, 12, "", "tl")
	c.TicketOwner = "akit-master"
	acts = New(testConfig()).Route(c, alive("akit-master", "lead"))
	if tk := tickets(acts); len(tk) != 1 || tk[0].Owner != "akit-master" {
		t.Fatalf("срочный случай без хозяина cgroup не тикетован инструменту: %+v", acts)
	}
	if l := letters(acts); len(l) != 1 || l[0].To != "lead" || l[0].Why != WhyNoOwner {
		t.Fatalf("срочное письмо без хозяина cgroup изменилось: %+v", acts)
	}
}

func TestTicketOwnerVictimRoute(t *testing.T) {
	c := at(0, 12, "shop-master", "tl")
	c.TicketOwner = "akit-master"
	c.Victim = true
	acts := New(testConfig()).Route(c, alive("shop-master", "akit-master", "lead"))
	if tk := tickets(acts); len(tk) != 1 || tk[0].Owner != "akit-master" {
		t.Fatalf("жертва получила не тикет владельца инструмента: %+v", acts)
	}
	if l := letters(acts); len(l) != 1 || l[0].To != "lead" || l[0].Why != WhyVictim {
		t.Fatalf("письмо о жертве лиду: %+v", acts)
	}
}

func TestTicketOwnerOfflineRoute(t *testing.T) {
	c := at(0, 12, "shop-master", "tl")
	c.TicketOwner = "akit-master"
	acts := New(testConfig()).Route(c, alive("lead"))
	if tk := tickets(acts); len(tk) != 1 || tk[0].Owner != "akit-master" {
		t.Fatalf("offline тикет не владельцу инструмента: %+v", acts)
	}
	if l := letters(acts); len(l) != 1 || l[0].To != "lead" || l[0].Why != WhyOffline {
		t.Fatalf("offline письмо лиду: %+v", acts)
	}
}

func TestTicketOwnerAfterLetterPause(t *testing.T) {
	r := New(testConfig())
	first := at(0, 12, "shop-master", "tl")
	first.TicketOwner = "akit-master"
	acts := r.Route(first, alive("shop-master", "akit-master", "lead"))
	if l := letters(acts); len(l) != 1 || l[0].To != "shop-master" {
		t.Fatalf("первое письмо хозяину cgroup: %+v", acts)
	}
	pending := at(1, 12, "shop-master", "tl")
	pending.TicketOwner = "akit-master"
	if acts := r.Route(pending, alive("shop-master", "akit-master", "lead")); len(acts) != 0 {
		t.Fatalf("случай в паузе не отложен: %+v", acts)
	}
	acts = r.Tick(t0.Add(61 * time.Minute))
	if tk := tickets(acts); len(tk) != 1 || tk[0].Owner != "akit-master" || len(tk[0].Cases) != 1 {
		t.Fatalf("после паузы тикет не владельцу инструмента: %+v", acts)
	}
}

func TestTicketOwnerWithoutCgroupOwnerAfterLetterPause(t *testing.T) {
	r := New(testConfig())
	first := at(0, 12, "", "tl")
	first.TicketOwner = "akit-master"
	acts := r.Route(first, alive("akit-master", "lead"))
	if tk := tickets(acts); len(tk) != 1 || tk[0].Owner != "akit-master" {
		t.Fatalf("срочный случай без хозяина cgroup: %+v", acts)
	}
	if l := letters(acts); len(l) != 1 || l[0].To != "lead" || l[0].Why != WhyNoOwner {
		t.Fatalf("первое письмо лиду: %+v", acts)
	}

	pending := at(1, 12, "", "tl")
	pending.TicketOwner = "akit-master"
	acts = r.Route(pending, alive("akit-master", "lead"))
	if tk := tickets(acts); len(tk) != 1 || tk[0].Owner != "akit-master" {
		t.Fatalf("случай в паузе не получил немедленный тикет: %+v", acts)
	}
	if len(letters(acts)) != 0 {
		t.Fatalf("письмо лиду не отложено до конца паузы: %+v", acts)
	}
	acts = r.Tick(t0.Add(61 * time.Minute))
	if tk := tickets(acts); len(tk) != 0 {
		t.Fatalf("после паузы повторная заметка владельцу инструмента: %+v", acts)
	}
}

// Серия: третий случай от 2 с за 15 мин — письмо; первые два — тикеты.
func TestSeriesThirdLetter(t *testing.T) {
	r := New(testConfig())
	a := alive("akit-master")
	for i, m := range []float64{0, 5} {
		if l := letters(r.Route(at(m, 3, "akit-master", "rg"), a)); len(l) != 0 {
			t.Fatalf("случай %d: письмо %+v", i, l)
		}
	}
	if l := letters(r.Route(at(10, 3, "akit-master", "rg"), a)); len(l) != 1 || l[0].To != "akit-master" {
		t.Fatalf("третий: %+v", l)
	}
	// Вне окна серия начинается заново.
	r2 := New(testConfig())
	r2.Route(at(0, 3, "akit-master", "rg"), a)
	r2.Route(at(5, 3, "akit-master", "rg"), a)
	if l := letters(r2.Route(at(21, 3, "akit-master", "rg"), a)); len(l) != 0 {
		t.Fatalf("за окном: %+v", l)
	}
}

// Шторм: письмо, затем случаи в паузе копятся; конец паузы при идущем вреде — одно письмо со всеми, при кончившемся — тикет.
func TestStormPendingAfterPause(t *testing.T) {
	r := New(testConfig())
	a := alive("dream-master")
	if l := letters(r.Route(at(0, 12, "dream-master", "adream"), a)); len(l) != 1 {
		t.Fatalf("первое: %+v", l)
	}
	for m := 1.0; m <= 59; m++ {
		if l := letters(r.Route(at(m, 3, "dream-master", "adream"), a)); len(l) != 0 {
			t.Fatalf("в паузе %v: письмо %+v", m, l)
		}
	}
	if r.Pending() == 0 {
		t.Fatal("в паузе ничего не ждёт")
	}
	if acts := r.Tick(t0.Add(59 * time.Minute)); len(acts) != 0 {
		t.Fatalf("до конца паузы: %+v", acts)
	}
	acts := r.Tick(t0.Add(60 * time.Minute))
	if l := letters(acts); len(l) != 1 || l[0].Why != WhyAfter || len(l[0].Cases) < 50 {
		t.Fatalf("конец паузы: %+v", acts)
	}

	r2 := New(testConfig())
	r2.Route(at(0, 12, "dream-master", "adream"), a)
	r2.Route(at(2, 12, "dream-master", "adream"), a)
	acts = r2.Tick(t0.Add(61 * time.Minute)) // вред кончился 59 мин назад
	if len(letters(acts)) != 0 || len(tickets(acts)) != 1 || len(tickets(acts)[0].Cases) != 1 {
		t.Fatalf("кончившийся шторм: %+v", acts)
	}
}

// Хозяин не в сети: вред сейчас — лиду письмо, хозяину тикет.
func TestOfflineOwner(t *testing.T) {
	r := New(testConfig())
	acts := r.Route(at(0, 12, "graft-master", "go"), alive("lead"))
	l, tk := letters(acts), tickets(acts)
	if len(l) != 1 || l[0].To != "lead" || l[0].Why != WhyOffline || len(tk) != 1 || tk[0].Owner != "graft-master" {
		t.Fatalf("акты %+v", acts)
	}
}

// Без хозяина: длинный — лиду письмо, одиночный короткий — только в сводку; серия одного класса (шторм службы) — лиду.
func TestNoOwner(t *testing.T) {
	r := New(testConfig())
	a := alive("lead")
	if l := letters(r.Route(at(0, 12, "", "plocate-updatedb"), a)); len(l) != 1 || l[0].To != "lead" || l[0].Why != WhyNoOwner {
		t.Fatalf("длинный: %+v", l)
	}
	r = New(testConfig())
	for m := 0.0; m < 2; m++ {
		acts := r.Route(at(m, 3, "", "plocate-updatedb"), a)
		if len(acts) != 1 || acts[0].Kind != Summary {
			t.Fatalf("короткий %v: %+v", m, acts)
		}
	}
	if acts := r.Route(at(2, 3, "", "snapperd"), a); len(acts) != 1 || acts[0].Kind != Summary {
		t.Fatalf("другой класс серию не продолжает: %+v", acts)
	}
	if l := letters(r.Route(at(3, 3, "", "plocate-updatedb"), a)); len(l) != 1 || l[0].To != "lead" || l[0].Why != WhyNoOwner {
		t.Fatalf("шторм службы: %+v", l)
	}
}

// Лид — сам хозяин: письмо ему, даже если реестр его не видит.
func TestLeadOwner(t *testing.T) {
	r := New(testConfig())
	l := letters(r.Route(at(0, 12, "lead", "go"), alive()))
	if len(l) != 1 || l[0].To != "lead" || l[0].Why != WhyUrgent {
		t.Fatalf("акты %+v", l)
	}
}

// Общий вред: 6 коротких случаев за 15 мин от 3 хозяев — одно письмо лиду, следующее — не раньше Repeat.
func TestMachineWide(t *testing.T) {
	r := New(testConfig())
	a := alive("a", "b", "c", "lead")
	owners := []string{"a", "b", "c", "d", "e", "f"}
	var got []Action
	for i, o := range owners {
		got = append(got, letters(r.Route(at(float64(i), 3, o, "x"+o), a))...)
	}
	if len(got) != 1 || got[0].To != "lead" || got[0].Why != WhyMachine || len(got[0].Cases) != 6 {
		t.Fatalf("письма %+v", got)
	}
	for i, o := range owners {
		if l := letters(r.Route(at(float64(10+i), 3, o, "y"+o), a)); len(l) != 0 {
			t.Fatalf("повтор до Repeat: %+v", l)
		}
	}
	// Один хозяин с серией — не общий вред.
	r = New(testConfig())
	got = nil
	for i := range 6 {
		got = append(got, letters(r.Route(at(float64(i), 3, "a", "x"), a))...)
	}
	for _, l := range got {
		if l.Why == WhyMachine {
			t.Fatalf("один хозяин дал общий вред: %+v", got)
		}
	}
}

// Класс у двух хозяев за сутки — письмо лиду раз в сутки на класс; общий класс (session) не сверяется.
func TestCrossOwners(t *testing.T) {
	r := New(testConfig())
	a := alive("a", "b", "c", "lead")
	if l := letters(r.Route(at(0, 3, "a", "go"), a)); len(l) != 0 {
		t.Fatalf("первый хозяин: %+v", l)
	}
	l := letters(r.Route(at(60, 3, "b", "go"), a))
	if len(l) != 1 || l[0].To != "lead" || l[0].Why != WhyCross || l[0].Class != "go" {
		t.Fatalf("второй хозяин: %+v", l)
	}
	if l := letters(r.Route(at(120, 3, "c", "go"), a)); len(l) != 0 {
		t.Fatalf("третий в те же сутки: %+v", l)
	}
	g := at(0, 3, "a", "session")
	g.Generic = true
	r = New(testConfig())
	r.Route(g, a)
	g = at(60, 3, "b", "session")
	g.Generic = true
	if l := letters(r.Route(g, a)); len(l) != 0 {
		t.Fatalf("общий класс: %+v", l)
	}
}

// Перезапуск: два случая до него (Seed), третий после — серия продолжается, письмо; письмо до перезапуска держит паузу.
func TestSeedRestoresSeries(t *testing.T) {
	r := New(testConfig())
	r.Seed([]Case{at(0, 3, "akit-master", "rg"), at(5, 3, "akit-master", "rg")}, t0.Add(6*time.Minute))
	if l := letters(r.Route(at(10, 3, "akit-master", "rg"), alive("akit-master"))); len(l) != 1 {
		t.Fatalf("после перезапуска: %+v", l)
	}
	r = New(testConfig())
	r.Seed([]Case{at(0, 12, "akit-master", "rg")}, t0.Add(time.Minute))
	if l := letters(r.Route(at(10, 12, "akit-master", "rg"), alive("akit-master"))); len(l) != 0 {
		t.Fatalf("пауза после перезапуска забыта: %+v", l)
	}
}

// Читающая главная (возможна жертва): срочное — лиду и тикет хозяину, хозяину письма нет; несрочное — тикет.
func TestVictimOwner(t *testing.T) {
	r := New(testConfig())
	c := at(0, 12, "dream-master", "fuse-overlayfs")
	c.Victim = true
	acts := r.Route(c, alive("dream-master", "lead"))
	l, tk := letters(acts), tickets(acts)
	if len(l) != 1 || l[0].To != "lead" || l[0].Why != WhyVictim || len(tk) != 1 || tk[0].Owner != "dream-master" {
		t.Fatalf("срочное: %+v", acts)
	}
	c = at(30, 3, "dream-master", "fuse-overlayfs")
	c.Victim = true
	if acts := r.Route(c, alive("dream-master", "lead")); len(letters(acts)) != 0 || len(tickets(acts)) != 1 {
		t.Fatalf("несрочное: %+v", acts)
	}
}

// Срочное жертвы или хозяина не в сети — тикет сразу; письмо лиду в паузе, вред к её концу кончился — второй
// заметки того же случая нет.
func TestPendingTicketedNoDoubleNote(t *testing.T) {
	for _, victim := range []bool{true, false} {
		r := New(testConfig())
		a := alive("lead")
		if victim {
			a = alive("lead", "dream-master")
		}
		r.Route(at(0, 12, "", "plocate"), a) // письмо лиду — пауза
		c := at(1, 12, "dream-master", "fuse")
		c.Victim = victim
		if tk := tickets(r.Route(c, a)); len(tk) != 1 {
			t.Fatalf("victim=%v: тикет сразу: %+v", victim, tk)
		}
		if r.Pending() != 1 {
			t.Fatalf("victim=%v: ждёт %d", victim, r.Pending())
		}
		if acts := r.Tick(t0.Add(2 * time.Hour)); len(tickets(acts)) != 0 {
			t.Fatalf("victim=%v: вторая заметка: %+v", victim, acts)
		}
	}
}

// Перезапуск после конца паузы (находка проверки alert-async 08.11): сделанное прежним демоном по концу паузы —
// тикет (вред кончился) или письмо «после паузы» — новый не повторяет; пауза, идущая на перезапуске, ждёт как прежде.
func TestSeedAfterPauseNoRepeat(t *testing.T) {
	a := alive("x")
	seed := []Case{at(0, 12, "x", "c"), at(10, 3, "x", "c"), at(20, 3, "x", "c")}
	r := New(testConfig())
	r.Seed(seed[:1], t0.Add(30*time.Minute)) // письмо 12:00, перезапуск в паузе
	r.Route(seed[1], a)
	r.Route(seed[2], a)
	if r.Pending() != 0 { // 2-й и 3-й — не срочные: тикеты, не ждут
		t.Fatalf("ждёт %d", r.Pending())
	}
	// А: письмо 12:00, срочные 12:10 и 12:20 в паузе; живой демон в 13:00 отдал тикет; перезапуск в 13:30 — ничего.
	long := []Case{at(0, 12, "x", "c"), at(10, 12, "x", "c"), at(20, 12, "x", "c")}
	r = New(testConfig())
	r.Seed(long, t0.Add(90*time.Minute))
	if acts := r.Tick(t0.Add(91 * time.Minute)); len(acts) != 0 || r.Pending() != 0 {
		t.Fatalf("А: повтор после перезапуска %+v, ждёт %d", acts, r.Pending())
	}
	// Б: письмо 12:00, случай 12:55, в 13:00 письмо «после паузы»; перезапуск в 13:05 — не повторяется.
	r = New(testConfig())
	r.Seed([]Case{at(0, 12, "x", "c"), at(55, 12, "x", "c")}, t0.Add(65*time.Minute))
	if acts := r.Tick(t0.Add(66 * time.Minute)); len(acts) != 0 {
		t.Fatalf("Б: повтор письма %+v", acts)
	}
	// В: письма ушли в 13:00 и 14:00 (концы пауз), случаи между ними; перезапуск в 14:01 — не повторяется.
	r = New(testConfig())
	r.Seed([]Case{at(0, 12, "x", "c"), at(55, 12, "x", "c"), at(65, 12, "x", "c"), at(117, 12, "x", "c")}, t0.Add(121*time.Minute))
	if acts := r.Tick(t0.Add(126 * time.Minute)); len(acts) != 0 || r.Pending() != 0 {
		t.Fatalf("В: повтор письма %+v, ждёт %d", acts, r.Pending())
	}
	// Перезапуск внутри паузы: ждавшее уходит по её концу.
	r = New(testConfig())
	r.Seed(long, t0.Add(30*time.Minute))
	if acts := r.Tick(t0.Add(60 * time.Minute)); len(tickets(acts)) != 1 || len(tickets(acts)[0].Cases) != 2 {
		t.Fatalf("в паузе: %+v", acts)
	}
}

// Засев повторяет тогдашнее решение по Offline случая: хозяин был не в сети — тикет ушёл при случае, по концу паузы
// лиду второй заметки нет; был в сети и с тех пор вышел — его случай в паузе дойдёт заметкой, а пауза лида не
// выдумывается (находки Н1, Н2 проверки 2 alert-async).
func TestSeedOfflineTicketed(t *testing.T) {
	off := at(1, 12, "graft-master", "go")
	off.Offline = true
	r := New(testConfig())
	r.Seed([]Case{at(0, 12, "", "plocate"), off}, t0.Add(2*time.Minute))
	if r.Pending() != 1 {
		t.Fatalf("ждёт %d", r.Pending())
	}
	if acts := r.Tick(t0.Add(2 * time.Hour)); len(acts) != 0 {
		t.Fatalf("вторая заметка: %+v", acts)
	}
	r = New(testConfig())
	r.Seed([]Case{at(0, 12, "graft-master", "go"), at(1, 12, "graft-master", "go")}, t0.Add(2*time.Minute))
	if l := letters(r.Route(at(3, 12, "", "plocate"), alive("lead"))); len(l) != 1 || l[0].To != "lead" {
		t.Fatalf("пауза лида выдумана: %+v", l)
	}
	if tk := tickets(r.Tick(t0.Add(2 * time.Hour))); len(tk) != 1 || tk[0].Owner != "graft-master" || len(tk[0].Cases) != 1 {
		t.Fatalf("случай в паузе хозяина не дошёл: %+v", tk)
	}
}
