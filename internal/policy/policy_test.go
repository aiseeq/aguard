package policy

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/record"
	"github.com/aiseeq/akit/v2/pressure"
)

const (
	me    = 1000
	home  = "/home/u"
	gib   = int64(1 << 30)
	mib   = int64(1 << 20)
	sLead = "lead"
)

var t0 = time.Date(2026, 10, 19, 12, 0, 0, 0, time.UTC)

func cfg() Config { return Default(home) }

func sess(pid int, name, cwd string) *record.Session {
	return &record.Session{Pid: pid, Name: name, Cwd: cwd, ID: name + "-id", ProcStart: "100", Via: "ppid"}
}

// entry — запись размером bytes, прожившая age с постоянным размером.
func entry(path string, bytes int64, age time.Duration, o *record.Owner) record.Entry {
	return record.Entry{
		Path: path, Dir: true, UID: me, Born: t0.Add(-age), Owner: o,
		Bytes: bytes, MaxBytes: bytes, Files: 3, ByteSec: float64(bytes) * age.Seconds(), MeasuredAt: t0,
	}
}

func sessionOwner(s *record.Session, comm string, chain ...record.Link) *record.Owner {
	return &record.Owner{Proc: record.Proc{Pid: 5000, Comm: comm, Args: comm + " arg", UID: me, State: record.ProcOK},
		Chain: append(chain, record.Link{Pid: s.Pid, Comm: "claude"}), Session: s}
}

func plainOwner(comm string, uid int) *record.Owner {
	return &record.Owner{Proc: record.Proc{Pid: 7000, Comm: comm, UID: uid, State: record.ProcOK}}
}

func TestParseSize(t *testing.T) {
	cases := map[string]int64{"500K": 500 << 10, "5MB": 5 << 20, "1G": 1 << 30, "1.5GiB": 3 << 29, "42": 42}
	for in, want := range cases {
		got, err := ParseSize(in)
		if err != nil || got != want {
			t.Errorf("ParseSize(%q) = %d, %v; хотим %d", in, got, err, want)
		}
	}
	if _, err := ParseSize("много"); err == nil {
		t.Error("ParseSize(много): ждали ошибку")
	}
}

func TestClassify(t *testing.T) {
	c := cfg()
	lead := sess(10, sLead, home)
	cases := []struct {
		name, path string
		o          *record.Owner
		fileUID    int
		want       Class
		fighter    string
	}{
		{"сессия сама", "/tmp/a", &record.Owner{Proc: record.Proc{Pid: 10, Comm: "claude", UID: me}, Session: lead}, me, ClassSession, ""},
		{"инструмент сессии", "/tmp/a", sessionOwner(lead, "mkdir", record.Link{Pid: 20, Comm: "bash"}), me, ClassSession, ""},
		{"боец opencode", "/tmp/a", sessionOwner(lead, "go", record.Link{Pid: 21, Comm: "opencode.exe"}, record.Link{Pid: 20, Comm: "bash"}), me, ClassFighter, "opencode.exe"},
		{"боец claude -p", "/tmp/a", sessionOwner(lead, "node", record.Link{Pid: 22, Comm: "claude"}), me, ClassFighter, "claude"},
		{"не агент", "/tmp/a", plainOwner("plasmashell", me), me, ClassNonAgent, ""},
		{"uid неизвестен, по файлу", "/tmp/a", plainOwner("x", -1), me, ClassNonAgent, ""},
		{"чужая учётка", "/tmp/a", plainOwner("systemd", 0), 0, ClassOtherUID, ""},
		{"кеш", "/tmp/playwright-transform-cache-1000", plainOwner("node", me), me, ClassCache, ""},
		{"кеш в claude-tmp", "/tmp/claude-tmp/playwright-transform-cache-1000", sessionOwner(lead, "node"), me, ClassCache, ""},
		{"без создателя", "/tmp/old", nil, me, ClassUnknown, ""},
	}
	for _, tc := range cases {
		got, f := c.Classify(tc.path, tc.o, tc.fileUID, me)
		if got != tc.want || f != tc.fighter {
			t.Errorf("%s: %s/%q; хотим %s/%q", tc.name, got, f, tc.want, tc.fighter)
		}
	}
	if !c.Ignored("/tmp/.X11-unix") || c.Ignored("/tmp/x") {
		t.Error("ignore работает неверно")
	}
}

func TestMatchAnyDoubleStarIncludesDotDotName(t *testing.T) {
	if !matchAny([]string{"/tmp/root/**"}, "/tmp/root/..x") {
		t.Fatal("шаблон /tmp/root/** должен включать потомка /tmp/root/..x")
	}
	if !matchAny([]string{"/tmp/root/**"}, "/tmp/root/..x/child") {
		t.Fatal("шаблон /tmp/root/** должен включать вложенного потомка /tmp/root/..x/child")
	}
}

func TestOverThresholds(t *testing.T) {
	c := cfg()
	lead := sess(10, sLead, home)
	shop := sess(11, "shop-master", home+"/work/shop")
	entries := []record.Entry{
		entry("/tmp/big-short", gib, 15*time.Minute, sessionOwner(shop, "go")),            // 15 ГБ·мин — сверх
		entry("/tmp/mid-long", 100*mib, 3*time.Hour, sessionOwner(lead, "go")),            // ≈17.6 — сверх
		entry("/tmp/small-day", 10*mib, 10*time.Hour, plainOwner("chrome", me)),           // ≈5.9 — ниже
		entry("/tmp/tiny-forever", 512<<10, 1000*time.Hour, plainOwner("chrome", me)),     // меньше min_entry
		entry("/tmp/.cache", 5*gib, 100*time.Hour, nil),                                   // кеш не в сводках
		entry("/tmp/two-small-a", 3*mib, 100*time.Hour, sessionOwner(lead, "touch")),      // по 17.6, но сумма
		entry("/tmp/claude-tmp/fresh", 2*gib, 2*time.Minute, sessionOwner(shop, "cargo")), // 4 ГБ·мин, тянет сумму shop
	}
	items := c.Items(entries, me)
	groups := c.Over(t0, items, 1)
	got := map[string]float64{}
	for _, g := range groups {
		got[g.Key] = g.GBMin
	}
	if _, ok := got["s:shop-master-id"]; !ok {
		t.Errorf("shop сверх порога, группы: %v", got)
	}
	if v := got["s:lead-id"]; v < 30 {
		t.Errorf("lead: сумма двух записей ≈35 ГБ·мин, получили %v", v)
	}
	if _, ok := got["c:chrome"]; ok {
		t.Error("chrome ниже порога, а попал в сводку")
	}
	if _, ok := got["e:/tmp/.cache"]; ok {
		t.Error("кеш попал в сводку")
	}
	for _, g := range groups {
		if g.Key == "s:shop-master-id" && g.Items[0].Entry.Path != "/tmp/big-short" {
			t.Errorf("записи не по убыванию меры: %s первой", g.Items[0].Entry.Path)
		}
	}
	// под давлением порог ×0.25: 10 МБ на 10 ч (≈5.9) уже сверх 3
	under := c.Over(t0, items, c.Pressure.Factor)
	found := false
	for _, g := range under {
		found = found || g.Key == "c:chrome"
	}
	if !found {
		t.Error("под давлением chrome должен попасть в сводку")
	}
	// min_owner: одна запись 2 МБ на сутки (≈2.8) с бюджетом 1 — отсекается суммой 5 МБ
	c.Policy.BudgetGBM = 1
	if g := c.Over(t0, c.Items([]record.Entry{entry("/tmp/x", 2*mib, 24*time.Hour, plainOwner("vim", me))}, me), 1); len(g) != 0 {
		t.Error("сумма меньше min_owner не должна давать сводку")
	}
}

func TestCurrentSizeAgeMeasure(t *testing.T) {
	c := cfg()
	c.Policy.BudgetGBM = 100
	c.Policy.MinOwner = Size(5 * mib)
	owner := plainOwner("worker", me)
	cases := []struct {
		name     string
		bytes    int64
		age      time.Duration
		maxBytes int64
		byteSec  float64
		want     bool
	}{
		{"убрана до 47 МиБ", 47 * mib, 24 * time.Hour, 14 * gib / 10, 1607 * GiBMin, false},
		{"690 МиБ после уборки", 690 * mib, 3 * time.Hour, 14 * gib / 10, 1200 * GiBMin, true},
		{"142 МиБ, 11 ч", 142 * mib, 11 * time.Hour, 142 * mib, 1, false},
		{"142 МиБ, 13 ч", 142 * mib, 13 * time.Hour, 142 * mib, 1, true},
		{"10 МиБ, 6 суток", 10 * mib, 6 * 24 * time.Hour, 10 * mib, 1, false},
		{"10 МиБ, 8 суток", 10 * mib, 8 * 24 * time.Hour, 10 * mib, 1, true},
		{"всплеск у старой записи", 50 * mib, 7 * 24 * time.Hour, 50 * mib, 0.01, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := entry("/tmp/measure", tc.bytes, tc.age, owner)
			e.MaxBytes, e.ByteSec = tc.maxBytes, tc.byteSec
			groups := c.Over(t0, c.Items([]record.Entry{e}, me), 1)
			if got := len(groups) != 0; got != tc.want {
				t.Fatalf("сводка = %v, ожидалось %v; мера %.1f ГБ·мин", got, tc.want, float64(tc.bytes)*tc.age.Seconds()/GiBMin)
			}
		})
	}
}

func TestPressureFactor(t *testing.T) {
	c := cfg()
	if f := c.Factor(pressure.Memory{PSISomeAvg60: 0.1, SwapUsedPct: 10}); f != 1 {
		t.Errorf("без давления factor=%v", f)
	}
	if f := c.Factor(pressure.Memory{SwapUsedPct: 60}); f != c.Pressure.Factor {
		t.Errorf("своп 60%%: factor=%v", f)
	}
	if f := c.Factor(pressure.Memory{PSISomeAvg60: 7}); f != c.Pressure.Factor {
		t.Errorf("PSI 7: factor=%v", f)
	}
}

// fakeLive — живые сессии по pid и имени.
type fakeLive struct {
	byPid  map[int]Target
	byName map[string]Target
	worker map[string]WorkerJob
	proc   map[int]string
}

func (f *fakeLive) WorkerByUnit(unit string) (WorkerJob, bool, error) {
	j, ok := f.worker[unit]
	return j, ok, nil
}

func (f *fakeLive) WorkerByPid(int, time.Time) (WorkerJob, bool, error) {
	return WorkerJob{}, false, nil
}

func (f *fakeLive) ByPid(pid int, _ string) (Target, bool) { t, ok := f.byPid[pid]; return t, ok }
func (f *fakeLive) ByName(n string) (Target, bool)         { t, ok := f.byName[n]; return t, ok }
func (f *fakeLive) ProcAlive(pid int, start string) bool   { return f.proc[pid] == start && start != "" }

func newLive(ts ...Target) *fakeLive {
	f := &fakeLive{byPid: map[int]Target{}, byName: map[string]Target{}, worker: map[string]WorkerJob{}, proc: map[int]string{}}
	for _, t := range ts {
		f.byPid[t.Pid] = t
		f.byName[t.Name] = t
	}
	return f
}

func TestSmallEntryDoesNotEscalateWhenAnotherEntryHoldsThreshold(t *testing.T) {
	c := cfg()
	c.Policy.BudgetGBM = 12
	c.Policy.MinOwner = Size(1)
	c.Escalation.After = 1
	c.Escalation.Admins[home] = tAdmin.Name
	creator := sess(11, "shop-master", home)
	big := entry("/tmp/big", gib, 20*time.Minute, sessionOwner(creator, "go"))
	small := entry("/tmp/small", mib, 24*time.Hour, sessionOwner(creator, "go"))
	groups := c.Over(t0, c.Items([]record.Entry{small, big}, me), 1)
	if len(groups) != 1 || !groups[0].Items[0].HoldsThreshold || groups[0].Items[1].HoldsThreshold {
		t.Fatalf("threshold holders = %+v", groups)
	}
	live := newLive(tLead, tShop, tAdmin)
	state := &UserState{Alerts: map[string]*AlertState{}}
	for _, it := range groups[0].Items {
		state.Alerts[EntryKey(&it)] = &AlertState{Sent: 1, Told: map[int]Told{11: {N: 1, At: t0.Add(-time.Hour)}}}
	}
	send, _ := c.Plan(t0, groups, live, state, 1)
	if len(send) != 2 {
		t.Fatalf("send summaries = %v", targets(send))
	}
	got := map[string]string{}
	for _, sum := range send {
		for _, line := range sum.Lines {
			got[line.Item.Entry.Path] = sum.Target.Name
		}
	}
	if got["/tmp/big"] != tAdmin.Name || got["/tmp/small"] != tShop.Name {
		t.Fatalf("entry destinations = %v", got)
	}
	for _, sum := range send {
		if sum.Target.Name == tAdmin.Name {
			msg := c.Message(&sum, t0, false)
			if !strings.Contains(msg, "у владельца 21 ГБ·мин при пороге 12 ГБ·мин") {
				t.Fatalf("owner measure absent from mail: %s", msg)
			}
		}
	}
	pressureGroups := c.Over(t0, c.Items([]record.Entry{small, big}, me), 0.5)
	pressureSend, _ := c.Plan(t0, pressureGroups, live, &UserState{}, 0.5)
	for i := range pressureSend {
		if pressureSend[i].Target.Name == tShop.Name {
			msg := c.Message(&pressureSend[i], t0, false)
			if !strings.Contains(msg, "у владельца 21 ГБ·мин при пороге 6.0 ГБ·мин") {
				t.Fatalf("порог под давлением в письме неверен: %s", msg)
			}
		}
	}
}

// Уведомления, пока запись удерживали у хозяина, в счёт не входят: сняли удержание — сначала две сводки ему.
func TestSmallEntryUsesTopRepeatThenCountsFromOwner(t *testing.T) {
	c := cfg()
	c.Policy.BudgetGBM = 12
	c.Policy.MinOwner = Size(1)
	c.Escalation.After = 2
	c.Escalation.TopRepeat = Duration(30 * time.Minute)
	c.Escalation.Admins[home] = tAdmin.Name
	creator := sess(11, "shop-master", home)
	smallEntry := entry("/tmp/small-repeat", mib, 24*time.Hour, sessionOwner(creator, "go"))
	groups := c.Over(t0, c.Items([]record.Entry{smallEntry, entry("/tmp/big-repeat", gib, 20*time.Minute,
		sessionOwner(creator, "go"))}, me), 1)
	live := newLive(tLead, tShop, tAdmin)
	state := &UserState{}
	sends := 0
	for i := range 6 {
		send, _ := c.Plan(t0.Add(time.Duration(i)*5*time.Minute), groups, live, state, 1)
		for _, sum := range send {
			for _, line := range sum.Lines {
				if line.Item.Entry.Path == smallEntry.Path {
					sends++
					if sum.Target.Name != tShop.Name {
						t.Fatalf("малая запись ушла %s", sum.Target.Name)
					}
				}
			}
		}
	}
	key := EntryKey(&Item{Entry: smallEntry})
	if sends != 1 || state.Alerts[key].Sent != 0 {
		t.Fatalf("уведомления/ступени малой записи = %d/%d, want 1/0", sends, state.Alerts[key].Sent)
	}
	for gi := range groups {
		for ii := range groups[gi].Items {
			if groups[gi].Items[ii].Entry.Path == smallEntry.Path {
				groups[gi].Items[ii].HoldsThreshold = true
			}
		}
	}
	var sequence []string
	for i := range 3 {
		send, _ := c.Plan(t0.Add(31*time.Minute+time.Duration(i)*5*time.Minute), groups, live, state, 1)
		for _, sum := range send {
			for _, line := range sum.Lines {
				if line.Item.Entry.Path == smallEntry.Path {
					sequence = append(sequence, sum.Target.Name)
				}
			}
		}
	}
	want := []string{tShop.Name, tShop.Name, tAdmin.Name}
	if len(sequence) != len(want) {
		t.Fatalf("после снятия удержания ступени = %v, want %v", sequence, want)
	}
	for i := range want {
		if sequence[i] != want[i] {
			t.Fatalf("после снятия удержания ступени = %v, want %v", sequence, want)
		}
	}
}

func TestThresholdHeldEntryUsesTopRepeatWithOtherCreatorAction(t *testing.T) {
	c := cfg()
	c.Policy.BudgetGBM = 12
	c.Policy.MinOwner = Size(1)
	c.Escalation.After = 1
	c.Escalation.TopRepeat = Duration(30 * time.Minute)
	owner := sessionOwner(sess(11, "shop-master", home), "go")
	held := c.Items([]record.Entry{entry("/tmp/held-by-threshold", mib, 24*time.Hour, owner)}, me)[0]
	held.ThresholdKnown, held.HoldsThreshold = true, false
	anchor := c.Items([]record.Entry{entry("/tmp/creator-action", gib, time.Hour, owner)}, me)[0]
	groups := []Group{{Items: []Item{held, anchor}}}
	live := newLive(tLead, tShop, tAdmin)
	heldState := &AlertState{}
	state := &UserState{Alerts: map[string]*AlertState{EntryKey(&held): heldState}}
	notices := 0
	for i := range 2 {
		state.Alerts[EntryKey(&anchor)] = &AlertState{}
		send, _ := c.Plan(t0.Add(time.Duration(i)*5*time.Minute), groups, live, state, 1)
		for _, sum := range send {
			for _, line := range sum.Lines {
				if line.Item.Entry.Path == held.Entry.Path {
					notices++
				}
			}
		}
	}
	if notices != 1 {
		t.Fatalf("удержанная запись отправлена %d раз при двух действиях создателю; want 1", notices)
	}
}

func TestOverOrdersEqualMeasuresByPath(t *testing.T) {
	c := cfg()
	c.Policy.BudgetGBM = 1
	c.Policy.MinOwner = Size(1)
	owner := sessionOwner(sess(11, "shop-master", home), "go")
	entries := []record.Entry{
		entry("/tmp/z-equal", gib, time.Minute, owner),
		entry("/tmp/a-equal", gib, time.Minute, owner),
	}
	groups := c.Over(t0, c.Items(entries, me), 1)
	if len(groups) != 1 || len(groups[0].Items) != 2 {
		t.Fatalf("Over groups = %+v, want one group with two entries", groups)
	}
	if got := groups[0].Items[0].Entry.Path; got != "/tmp/a-equal" {
		t.Fatalf("первая запись при равной мере = %q, want /tmp/a-equal", got)
	}
	if got := groups[0].Items[1].Entry.Path; got != "/tmp/z-equal" {
		t.Fatalf("вторая запись при равной мере = %q, want /tmp/z-equal", got)
	}
}

func TestLiveCreatorProcessBlocksEscalation(t *testing.T) {
	c := cfg()
	c.Escalation.After = 1
	creator := sess(11, "shop-master", home)
	it := c.Items([]record.Entry{entry("/tmp/live-creator", gib, time.Hour,
		sessionOwner(creator, "go"))}, me)[0]
	it.Entry.Owner.Proc.Start = "12345"
	live := newLive(tLead, tShop, tAdmin)
	live.proc[it.Entry.Owner.Proc.Pid] = it.Entry.Owner.Proc.Start
	state := &UserState{Alerts: map[string]*AlertState{EntryKey(&it): {Sent: 1, Told: map[int]Told{11: {N: 1, At: t0.Add(-time.Hour)}}}}}
	send, _ := c.Plan(t0, []Group{{Items: []Item{it}}}, live, state, 1)
	if len(send) != 1 || send[0].Target.Name != tShop.Name {
		t.Fatalf("live creator process escalated: %v", targets(send))
	}
}

// Создатель жив, но внутри записи ничего не держит (graft merge в очереди, go test): запись занята им, rm не
// предлагается. Процесс самой сессии, боец, умерший создатель и чужой процесс с тем же pid занятостью не считаются.
func TestMarkLiveCreators(t *testing.T) {
	creator := sess(11, "shop-master", home)
	for _, tc := range []struct {
		name, comm, start, alive string
		session, ignore, busy    bool
	}{
		{name: "живой создатель", comm: "graft", start: "12345", alive: "12345", busy: true},
		{name: "создатель умер", comm: "graft", start: "12345"},
		{name: "pid занят другим процессом", comm: "graft", start: "12345", alive: "99999"},
		{name: "время старта неизвестно", comm: "graft", alive: "12345"},
		{name: "создатель — сама сессия", comm: "claude", start: "12345", alive: "12345", session: true},
		{name: "создатель — боец", comm: "codex", start: "12345", alive: "12345"},
		{name: "запись /var/tmp", comm: "graft", start: "12345", alive: "12345", ignore: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := cfg()
			it := c.Items([]record.Entry{entry("/tmp/graft-merge-1", gib, time.Hour, sessionOwner(creator, tc.comm))}, me)[0]
			if tc.session {
				it.Entry.Owner.Proc.Pid = creator.Pid
			}
			it.Entry.Owner.Proc.Start, it.IgnoreCreatorLive = tc.start, tc.ignore
			pid := it.Entry.Owner.Proc.Pid
			live := newLive(tLead, tShop)
			live.proc[pid] = tc.alive
			groups := []Group{{Items: []Item{it}}}
			c.MarkLiveCreators(groups, live)
			if got := groups[0].Items[0].Busy; got != tc.busy {
				t.Fatalf("занята = %v, ждали %v", got, tc.busy)
			}
			st := &UserState{}
			send, _ := c.Plan(t0, groups, live, st, 1)
			if len(send) != 1 {
				t.Fatalf("сводок %d, ждали 1", len(send))
			}
			// Занятая запись остаётся у создателя; свободная, включая запись живого бойца, копит письма до следующей ступени.
			for key, as := range st.Alerts {
				if (as.Sent == 0) != tc.busy {
					t.Fatalf("%s: писем к ступени %d при занятости %v", key, as.Sent, tc.busy)
				}
			}
			msg := c.Message(&send[0], t0, false)
			busyText := fmt.Sprintf("занята: %s (pid %d)", tc.comm, pid)
			if strings.Contains(msg, busyText) != tc.busy || strings.Contains(msg, "rm -rf") == tc.busy {
				t.Fatalf("текст сводки не про занятость = %v: %s", tc.busy, msg)
			}
		})
	}
}

// mktemp и mkdir создают папку для вызвавшего их скрипта и сразу завершаются: пока скрипт жив, папка занята им,
// даже если путь лежит только в его переменной (18 папок replay-probe-* 19.12). Остаток умершего go — не занятость.
func TestMarkLiveCreatorsCountsCallerOfMktemp(t *testing.T) {
	creator := sess(11, "shop-master", home)
	const caller = 6000
	for _, tc := range []struct {
		name, comm   string
		parent       record.Link
		alive        string
		ignore, busy bool
	}{
		{name: "mktemp, скрипт жив", comm: "mktemp", parent: record.Link{Pid: caller, Comm: "bash", Start: "77"}, alive: "77", busy: true},
		{name: "mkdir, скрипт жив", comm: "mkdir", parent: record.Link{Pid: caller, Comm: "bash", Start: "77"}, alive: "77", busy: true},
		{name: "скрипт завершился", comm: "mktemp", parent: record.Link{Pid: caller, Comm: "bash", Start: "77"}},
		{name: "pid скрипта занят другим", comm: "mktemp", parent: record.Link{Pid: caller, Comm: "bash", Start: "77"}, alive: "99"},
		{name: "прежняя запись без времени старта", comm: "mktemp", parent: record.Link{Pid: caller, Comm: "bash"}, alive: "77"},
		{name: "вызвал боец", comm: "mktemp", parent: record.Link{Pid: caller, Comm: "codex", Start: "77"}, alive: "77"},
		{name: "вызвала сама сессия", comm: "mktemp", parent: record.Link{Pid: creator.Pid, Comm: "node", Start: "77"}, alive: "77"},
		{name: "остаток go под живым скриптом", comm: "go", parent: record.Link{Pid: caller, Comm: "bash", Start: "77"}, alive: "77"},
		{name: "запись /var/tmp", comm: "mktemp", parent: record.Link{Pid: caller, Comm: "bash", Start: "77"}, alive: "77", ignore: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := cfg()
			it := c.Items([]record.Entry{entry("/tmp/claude-tmp/replay-probe-1", gib, time.Hour, sessionOwner(creator, tc.comm, tc.parent))}, me)[0]
			it.Entry.Owner.Proc.Start, it.IgnoreCreatorLive = "55", tc.ignore
			live := newLive(tLead, tShop)
			live.proc[tc.parent.Pid] = tc.alive
			groups := []Group{{Items: []Item{it}}}
			c.MarkLiveCreators(groups, live)
			got := groups[0].Items[0]
			if got.Busy != tc.busy || tc.busy && (got.BusyPid != caller || got.BusyCommand != "bash") {
				t.Fatalf("занята = %v (%s, pid %d), ждали %v", got.Busy, got.BusyCommand, got.BusyPid, tc.busy)
			}
			st := &UserState{}
			send, _ := c.Plan(t0, groups, live, st, 1)
			if len(send) != 1 {
				t.Fatalf("сводок %d, ждали 1", len(send))
			}
			// Занятая запись остаётся у создателя, свободная копит письма до следующей ступени.
			for key, as := range st.Alerts {
				if (as.Sent == 0) != tc.busy {
					t.Fatalf("%s: писем к ступени %d при занятости %v", key, as.Sent, tc.busy)
				}
			}
			if msg := c.Message(&send[0], t0, false); strings.Contains(msg, "rm -rf") == tc.busy {
				t.Fatalf("совет удалить при занятости %v: %s", tc.busy, msg)
			}
		})
	}
}

// Держатель, найденный по открытым файлам, точнее создателя: его и называем.
func TestMarkLiveCreatorsKeepsFoundHolder(t *testing.T) {
	c := cfg()
	it := c.Items([]record.Entry{entry("/tmp/held", gib, time.Hour, sessionOwner(sess(11, "shop-master", home), "go"))}, me)[0]
	it.Entry.Owner.Proc.Start = "12345"
	it.Busy, it.BusyCommand, it.BusyPid = true, "pkg.test", 77
	live := newLive(tLead, tShop)
	live.proc[it.Entry.Owner.Proc.Pid] = "12345"
	groups := []Group{{Items: []Item{it}}}
	c.MarkLiveCreators(groups, live)
	if got := groups[0].Items[0]; got.BusyPid != 77 || got.BusyCommand != "pkg.test" {
		t.Fatalf("держатель заменён создателем: %s (pid %d)", got.BusyCommand, got.BusyPid)
	}
}

func TestCreatorSessionProcessDoesNotBlockEscalation(t *testing.T) {
	c := cfg()
	c.Escalation.After = 1
	c.Escalation.Admins[home] = tAdmin.Name
	creator := sess(11, "shop-master", home)
	it := c.Items([]record.Entry{entry("/tmp/session-creator", gib, time.Hour,
		sessionOwner(creator, "go"))}, me)[0]
	it.Entry.Owner.Proc.Pid = creator.Pid
	it.Entry.Owner.Proc.Start = creator.ProcStart
	live := newLive(tLead, tShop, tAdmin)
	live.proc[creator.Pid] = creator.ProcStart
	state := &UserState{Alerts: map[string]*AlertState{EntryKey(&it): {Sent: 1, Told: map[int]Told{11: {N: 1, At: t0.Add(-time.Hour)}}}}}
	send, _ := c.Plan(t0, []Group{{Items: []Item{it}}}, live, state, 1)
	if len(send) != 1 || send[0].Target.Name != tAdmin.Name {
		t.Fatalf("процесс-сессия ошибочно удержал запись: %v", targets(send))
	}
}

var (
	tLead  = Target{Name: sLead, Pid: 10, Socket: "/s/10.sock"}
	tShop  = Target{Name: "shop-master", Pid: 11, Socket: "/s/11.sock"}
	tAdmin = Target{Name: "work-admin", Pid: 12, Socket: "/s/12.sock"}
)

func targets(sums []Summary) []string {
	var out []string
	for _, s := range sums {
		out = append(out, s.Target.Key())
	}
	return out
}

func TestPlanEscalation(t *testing.T) {
	c := cfg()
	shop := sess(11, "shop-master", home+"/work/shop")
	groups := c.Over(t0, c.Items([]record.Entry{entry("/tmp/claude-tmp/big", gib, time.Hour, sessionOwner(shop, "go"))}, me), 1)
	live := newLive(tLead, tShop, tAdmin)
	st := &UserState{}
	want := []string{"shop-master", "shop-master", "work-admin", "work-admin", "lead"}
	now := t0
	for round, w := range want {
		sums, _ := c.Plan(now, groups, live, st, 1)
		if got := targets(sums); len(got) != 1 || got[0] != w {
			t.Fatalf("сводка %d: адресаты %v, хотим %s", round+1, got, w)
		}
		rel := sums[0].Lines[0].Rel
		switch {
		case w == "shop-master" && rel != RelOwn, w != "shop-master" && rel != RelIgnored:
			t.Errorf("сводка %d: отношение %v", round+1, rel)
		}
		now = now.Add(5 * time.Minute)
	}
	// верхняя ступень уже знает — повтор не раньше top_repeat
	sums, deferred := c.Plan(now, groups, live, st, 1)
	if len(sums) != 0 {
		t.Errorf("лиду повтор через 5 мин: %v", targets(sums))
	}
	// отложенное видно: dry-run покажет, о чём и когда будет повтор
	if len(deferred) != 1 || deferred[0].Target.Name != sLead || Count(deferred) != 1 ||
		!deferred[0].NextAt.Equal(now.Add(-5*time.Minute).Add(30*time.Minute)) {
		t.Errorf("отложенная сводка: %+v", deferred)
	}
	if sums, _ := c.Plan(now.Add(31*time.Minute), groups, live, st, 1); len(sums) != 1 || sums[0].Target.Name != sLead {
		t.Errorf("через 30 мин лиду повтор: %v", targets(sums))
	}
	// запись ниже порога (давление спало), но не убрана — счётчики живы:
	// под давлением снова не новая, лиду — по top_repeat
	c.Plan(now, nil, live, st, 1)
	st.Forget(c.Items([]record.Entry{entry("/tmp/claude-tmp/big", gib, time.Hour, sessionOwner(shop, "go"))}, me))
	if sums, _ := c.Plan(now.Add(5*time.Minute), groups, live, st, 1); len(sums) != 0 {
		t.Errorf("запись ниже порога забыта, повтор: %v", targets(sums))
	}
	// запись убрали — состояние забыто
	st.Forget(nil)
	if len(st.Alerts) != 0 {
		t.Errorf("состояние убранной записи не забыто: %v", st.Alerts)
	}
}

// Владелец graft merge не проверен — запись поднимается по ступеням, как незанятая, но готового rm в сводке нет.
func TestPlanEscalatesUnverifiedMergeOwner(t *testing.T) {
	c := cfg()
	c.Lead = sLead
	known := entry("/tmp/graft-merge-7", gib, time.Hour, sessionOwner(sess(11, "shop-master", home+"/work/shop"), "go"))
	for _, tc := range []struct {
		entry record.Entry
		to    []string
	}{
		{known, []string{"shop-master", "shop-master", "work-admin"}},
		{entry("/tmp/graft-merge-7", gib, time.Hour, nil), []string{sLead}},
	} {
		groups := c.Over(t0, c.Items([]record.Entry{tc.entry}, me), 1)
		groups[0].Items[0].OwnerUnverified = errors.New("нет перевода строки")
		st, now := &UserState{}, t0
		for round, want := range tc.to {
			sums, _ := c.Plan(now, groups, newLive(tLead, tShop, tAdmin), st, 1)
			if got := targets(sums); len(got) != 1 || got[0] != want {
				t.Fatalf("сводка %d: адресаты %v, ждали %s", round+1, got, want)
			}
			msg := c.Message(&sums[0], now, false)
			if strings.Contains(msg, "rm -rf") || !strings.Contains(msg, "владелец graft merge не проверен (нет перевода строки): убедиться") {
				t.Fatalf("сводка %d: %s", round+1, msg)
			}
			now = now.Add(5 * time.Minute)
		}
	}
}

func TestBusyEntryRepeatsWithActionsAndStaysAtCreator(t *testing.T) {
	c := cfg()
	c.Lead = sLead
	c.Escalation.After = 2
	c.Escalation.TopRepeat = Duration(30 * time.Minute)
	shop := sess(11, "shop-master", home+"/work/shop")
	c.Escalation.Admins[home+"/work"] = tAdmin.Name
	entries := []record.Entry{
		entry("/tmp/held", gib, time.Hour, sessionOwner(shop, "go")),
		entry("/tmp/action", gib, time.Hour, sessionOwner(shop, "go")),
	}
	items := c.Items(entries, me)
	groups := c.Over(t0, items, 1)
	if len(groups) != 1 || len(groups[0].Items) != 2 {
		t.Fatalf("over groups: %+v", groups)
	}
	for gi := range groups {
		for ii := range groups[gi].Items {
			if groups[gi].Items[ii].Entry.Path == "/tmp/held" {
				groups[gi].Items[ii].Busy = true
				groups[gi].Items[ii].BusyCommand = "go"
				groups[gi].Items[ii].BusyPid = 99
			}
		}
	}
	state := &UserState{}
	live := newLive(tLead, tShop, tAdmin)
	busySends, actionSends := 0, 0
	for i := range 6 {
		send, _ := c.Plan(t0.Add(time.Duration(i)*5*time.Minute), groups, live, state, 1)
		for si := range send {
			for li := range send[si].Lines {
				if send[si].Lines[li].Item.Entry.Path == "/tmp/held" {
					busySends++
				}
				if send[si].Lines[li].Item.Entry.Path == "/tmp/action" {
					actionSends++
				}
			}
		}
	}
	if busySends > actionSends || busySends > 3 {
		t.Fatalf("занятая/обычная запись: писем %d/%d; занятая чаще нормы", busySends, actionSends)
	}
	var occupied Item
	for i := range groups[0].Items {
		if groups[0].Items[i].Entry.Path == "/tmp/held" {
			occupied = groups[0].Items[i]
		}
	}
	key := EntryKey(&occupied)
	state = &UserState{Alerts: map[string]*AlertState{key: {Told: map[int]Told{11: {N: 2}, 12: {N: 2}},
		Sent: 4, LastTarget: tLead.Key(), LastSent: t0.Add(-time.Hour),
	}}}
	send, _ := c.Plan(t0, []Group{{Items: []Item{occupied}}}, live, state, 1)
	if len(send) != 1 || send[0].Target.Key() != tShop.Key() || state.Alerts[key].Sent != 4 {
		t.Fatalf("занятая запись выше создателя или вырос счётчик: send=%v state=%+v", targets(send), state.Alerts[key])
	}
}

func TestBusyDeadOwnerMessageDoesNotRecommendRemoval(t *testing.T) {
	c := cfg()
	c.Lead = sLead
	owner := sessionOwner(sess(999, "ended-master", home), "go")
	item := Item{Entry: entry("/tmp/busy-dead", gib, time.Hour, owner), Class: ClassSession, Busy: true,
		BusyCommand: "worker", BusyPid: 90}
	send, _ := c.Plan(t0, []Group{{Items: []Item{item}}}, newLive(tLead), &UserState{}, 1)
	if len(send) != 1 {
		t.Fatalf("сводки нет: %v", send)
	}
	msg := c.Message(&send[0], t0, false)
	if strings.Contains(msg, "уберите за неё") || strings.Contains(msg, "Ненужное удалите") ||
		!strings.Contains(msg, "занята: worker (pid 90)") {
		t.Fatalf("неверная сводка занятой записи мёртвого создателя: %s", msg)
	}
}

func TestLiveWorkerJobTmpRouting(t *testing.T) {
	c := cfg()
	c.Policy.BudgetGBM = 1
	c.Policy.MinOwner = Size(1)
	c.Escalation.After = 2
	master := Target{Name: "alpha-master", Pid: 14, Socket: "/s/14.sock"}
	admin := Target{Name: "work-admin", Pid: 12, Socket: "/s/12.sock"}
	live := newLive(tLead, master, admin)
	live.worker["worker-J-2.service"] = WorkerJob{ID: "J", Master: master.Name, Cwd: home + "/work/project", Live: true}
	c.Escalation.Admins[home+"/work"] = admin.Name
	owner := plainOwner("go", me)
	owner.Proc.Cgroup = "/user.slice/user-1000.slice/user@1000.service/app.slice/worker-J-2.service"
	e := entry("/tmp/w-J-go", gib, 10*time.Minute, owner)
	items := c.Items([]record.Entry{e}, me)
	if err := ResolveWorkerJobs(items, live); err != nil {
		t.Fatal(err)
	}
	groups := c.Over(t0, items, 1)
	if len(groups) != 1 || groups[0].Key != "w:alpha-master" {
		t.Fatalf("группировка живого задания: %+v", groups)
	}
	st := &UserState{}
	sums, _ := c.Plan(t0, groups, live, st, 0.5)
	if got := targets(sums); len(got) != 1 || got[0] != "alpha-master" {
		t.Fatalf("живое задание адресовано %v", got)
	}
	msg := c.Message(&sums[0], t0, false)
	if !strings.Contains(msg, "задание J идёт, папку уберёт worker") ||
		!strings.Contains(msg, "1.0 ГБ") || !strings.Contains(msg, "возраст 10 мин") ||
		strings.Contains(msg, "rm -rf") || strings.Contains(msg, "work-admin") || strings.Contains(msg, "lead") {
		t.Fatalf("неверное письмо живого задания: %s", msg)
	}
	if sums, deferred := c.Plan(t0.Add(30*time.Minute), groups, live, st, 0.5); len(sums) != 0 || len(deferred) != 1 {
		t.Fatalf("повтор раньше срока: send=%v deferred=%v", targets(sums), targets(deferred))
	}
	if sums, _ := c.Plan(t0.Add(61*time.Minute), groups, live, st, 0.5); len(sums) != 1 {
		t.Fatalf("повтор под давлением через час отсутствует: %v", targets(sums))
	}
	if st.Alerts[EntryKey(&items[0])].Sent != 0 {
		t.Fatal("письма об идущем задании не должны расходовать ступени эскалации")
	}

	live.worker["worker-J-2.service"] = WorkerJob{ID: "J", Master: master.Name, Cwd: home + "/work/project"}
	if err := ResolveWorkerJobs(items, live); err != nil {
		t.Fatal(err)
	}
	endedAt := t0.Add(62 * time.Minute)
	groups = c.Over(endedAt, items, 1)
	sums, _ = c.Plan(endedAt, groups, live, st, 1)
	if got := targets(sums); len(got) != 1 || got[0] != master.Name ||
		!strings.Contains(c.Message(&sums[0], endedAt, false), "rm -rf") {
		t.Fatalf("завершённое задание не перешло на обычную лестницу: %v", targets(sums))
	}
	st = &UserState{}
	for i := range 3 {
		sums, _ = c.Plan(t0.Add(time.Duration(i)*c.Interval.D()), groups, live, st, 1)
	}
	if got := targets(sums); len(got) != 1 || got[0] != admin.Name {
		t.Fatalf("после двух сводок адресат %v, хотим админа", got)
	}

	// Разные заказчики не складывают меру друг с другом.
	other := plainOwner("go", me)
	other.Proc.Cgroup = "/app.slice/worker-K.service"
	live.worker["worker-K.service"] = WorkerJob{ID: "K", Master: "akit-master", Live: true}
	two := c.Items([]record.Entry{entry("/tmp/w-J-go", gib, 10*time.Minute, owner),
		entry("/tmp/w-K-go", gib, 10*time.Minute, other)}, me)
	if err := ResolveWorkerJobs(two, live); err != nil {
		t.Fatal(err)
	}
	if got := c.Over(t0, two, 1); len(got) != 2 {
		t.Fatalf("заказчики должны иметь отдельные пороги: %+v", got)
	}
}

func TestFinishedWorkerJobTmpSummaryBelongsToMaster(t *testing.T) {
	c := cfg()
	c.Policy.BudgetGBM = 1
	c.Policy.MinOwner = Size(1)
	master := Target{Name: "alpha-master", Pid: 14, Socket: "/s/14.sock"}
	live := newLive(tLead, master)
	unit := "worker-job-2026-1207-owner.service"
	live.worker[unit] = WorkerJob{ID: "2026-1207-owner", Master: master.Name}
	owner := plainOwner("worker", me)
	owner.Proc.Cgroup = "/user.slice/agents.slice/" + unit
	items := c.Items([]record.Entry{entry("/tmp/worker-owned", gib, time.Hour, owner)}, me)
	if err := ResolveWorkerJobs(items, live); err != nil {
		t.Fatal(err)
	}
	groups := c.Over(t0, items, 1)
	sums, _ := c.Plan(t0, groups, live, &UserState{}, 1)
	if got := targets(sums); len(got) != 1 || got[0] != master.Name {
		t.Fatalf("завершённое задание адресовано %v", got)
	}
	msg := c.Message(&sums[0], t0, false)
	if strings.Contains(msg, "Записи не агентов") || sums[0].Lines[0].Rel != RelFighter {
		t.Fatalf("строка worker не отнесена к мастеру: rel=%v message=%s", sums[0].Lines[0].Rel, msg)
	}
}

// Подпись записи бойца по ступеням: мастер в сети — его бойцы, дальше по лестнице — «не убрал»; мастера нет — «завершилась».
func TestFinishedWorkerJobRelationByMaster(t *testing.T) {
	c := cfg()
	it := Item{Class: ClassNonAgent, WorkerMaster: "alpha-master"}
	master := Target{Name: "alpha-master", Pid: 14, Socket: "/s/14.sock"}
	for name, tc := range map[string]struct {
		live *fakeLive
		want []Relation
	}{
		"в сети": {newLive(tLead, master), []Relation{RelFighter, RelIgnored}},
		"вышел":  {newLive(tLead), []Relation{RelDeadOwner}},
	} {
		steps, _, alive := c.ladder(&it, tc.live)
		var got []Relation
		for _, s := range steps {
			got = append(got, relation(&it, s, alive))
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("%s: %v, нужно %v", name, got, tc.want)
		}
	}
}

func TestVarTmpWorkerLiveCreatorDoesNotSuppressUnheldEntry(t *testing.T) {
	c := cfg()
	master := Target{Name: "alpha-master", Pid: 14, Socket: "/s/14.sock"}
	live := newLive(master)
	live.worker["worker-J.service"] = WorkerJob{ID: "J", Master: master.Name, Cwd: home + "/work/project", Live: true}
	item := Item{
		Entry:        entry("/var/tmp/old-worker-entry", gib, 9*24*time.Hour, nil),
		WorkerMaster: master.Name, WorkerCwd: home + "/work/project", WorkerJobID: "J",
		WorkerLive: true, IgnoreCreatorLive: true,
	}
	groups := []Group{{Key: "worker-J", Class: ClassUnknown, Items: []Item{item}}}
	send, _ := c.Plan(t0, groups, live, &UserState{}, 1)
	if len(send) != 1 || len(send[0].Lines) != 1 {
		t.Fatalf("неудерживаемая запись /var/tmp подавлена живым заданием: %+v", send)
	}
	line := send[0].Lines[0]
	if line.Item.Entry.Path != item.Entry.Path || line.Rel == RelWorkerLive || strings.Contains(c.Message(&send[0], t0, false), "задание J идёт") {
		t.Fatalf("запись /var/tmp ушла в маршрут живого задания: %+v", line)
	}

	tmp := item
	tmp.Entry.Path = "/tmp/live-worker-entry"
	tmp.IgnoreCreatorLive = false
	tmpState := &UserState{}
	tmpSend, tmpDeferred := c.Plan(t0, []Group{{Key: "worker-J", Class: ClassUnknown, Items: []Item{tmp}}}, live, tmpState, 1)
	if len(tmpSend) != 0 || len(tmpDeferred) != 1 || tmpDeferred[0].Lines[0].Rel != RelWorkerLive {
		t.Fatalf("маршрут живого /tmp изменился: send=%+v deferred=%+v", tmpSend, tmpDeferred)
	}
}

func TestLiveWorkerRepeatPolicy(t *testing.T) {
	c := cfg()
	master := Target{Name: "alpha-master", Pid: 14, Socket: "/s/14.sock"}
	live := newLive(tLead, master)
	makeLive := func(bytes int64) Group {
		return Group{Key: "w:alpha-master", Items: []Item{{Entry: entry("/tmp/w-job", bytes, time.Hour, plainOwner("go", me)),
			WorkerLive: true, WorkerMaster: master.Name, WorkerJobID: "J"}}}
	}
	withAction := func() Group {
		owner := sessionOwner(sess(14, master.Name, home), "go")
		items := c.Items([]record.Entry{entry("/tmp/action", gib, time.Hour, owner)}, me)
		return Group{Key: "action", Items: items}
	}
	assertCounts := func(name string, send, deferred []Summary, wantSend, wantDeferred int) {
		t.Helper()
		if len(send) != wantSend || len(deferred) != wantDeferred {
			t.Fatalf("%s: send=%d deferred=%d; хотим %d/%d", name, len(send), len(deferred), wantSend, wantDeferred)
		}
	}

	t.Run("initial without action defers", func(t *testing.T) {
		st := &UserState{}
		for i := range 2 {
			send, deferred := c.Plan(t0.Add(time.Duration(i)*time.Minute), []Group{makeLive(gib)}, live, st, 1)
			assertCounts("pass", send, deferred, 0, 1)
			if !st.Alerts[EntryKey(&makeLive(gib).Items[0])].LastSent.IsZero() {
				t.Fatal("отложенная неназванная строка изменила LastSent")
			}
		}
	})
	t.Run("action summary carries live row once", func(t *testing.T) {
		st := &UserState{}
		send, _ := c.Plan(t0, []Group{makeLive(gib), withAction()}, live, st, 1)
		assertCounts("first", send, nil, 1, 0)
		if len(send[0].Lines) != 2 {
			t.Fatalf("first summary lines=%d, want action and worker", len(send[0].Lines))
		}
		if got := st.Alerts[EntryKey(&makeLive(gib).Items[0])].LastBytes; got != gib {
			t.Fatalf("первая отправка запомнила %d байт, хотим %d", got, gib)
		}
		send, deferred := c.Plan(t0.Add(5*time.Minute), []Group{makeLive(gib), withAction()}, live, st, 1)
		assertCounts("second", send, deferred, 1, 1)
		for _, line := range send[0].Lines {
			if line.Rel == RelWorkerLive {
				t.Fatal("named worker row repeated without growth or pressure")
			}
		}
	})
	t.Run("repeat remembers latest size", func(t *testing.T) {
		st := &UserState{Alerts: map[string]*AlertState{
			EntryKey(&makeLive(100 * mib).Items[0]): {LastSent: t0, LastTarget: master.Name, LastBytes: 100 * mib},
		}}
		send, _ := c.Plan(t0.Add(61*time.Minute), []Group{makeLive(400 * mib)}, live, st, 1)
		assertCounts("growth", send, nil, 1, 0)
		if got := st.Alerts[EntryKey(&makeLive(100 * mib).Items[0])].LastBytes; got != 400*mib {
			t.Fatalf("после повтора last_bytes=%d, want %d", got, 400*mib)
		}
		msg := c.Message(&send[0], t0.Add(61*time.Minute), false)
		if !strings.Contains(msg, "при прошлом письме 100 МБ") {
			t.Fatalf("повтор не объясняет прежний размер: %s", msg)
		}
		send, deferred := c.Plan(t0.Add(122*time.Minute), []Group{makeLive(400 * mib)}, live, st, 1)
		assertCounts("same size after hour", send, deferred, 0, 1)
	})
	t.Run("MaxListed controls whether row was named", func(t *testing.T) {
		for _, maxListed := range []int{1, 2} {
			name := "room available"
			if maxListed == 1 {
				name = "full summary"
			}
			t.Run(name, func(t *testing.T) {
				subCfg := c
				subCfg.Policy.MaxListed = maxListed
				st := &UserState{}
				send, deferred := subCfg.Plan(t0, []Group{withAction(), makeLive(gib)}, live, st, 1)
				key := EntryKey(&makeLive(gib).Items[0])
				if maxListed == 1 {
					assertCounts("full summary", send, deferred, 1, 1)
					if !st.Alerts[key].LastSent.IsZero() {
						t.Fatal("непоказанная строка обновила LastSent")
					}
				} else {
					assertCounts("space available", send, deferred, 1, 0)
					if st.Alerts[key].LastSent.IsZero() {
						t.Fatal("показанная строка не обновила LastSent")
					}
				}
			})
		}
	})
	t.Run("repeat-only summary does not name another live row", func(t *testing.T) {
		a := makeLive(400 * mib).Items[0]
		b := makeLive(100 * mib).Items[0]
		b.Entry.Path = "/tmp/w-job-B"
		st := &UserState{Alerts: map[string]*AlertState{
			EntryKey(&a): {LastSent: t0.Add(-2 * time.Hour), LastTarget: master.Name, LastBytes: 100 * mib},
		}}
		send, deferred := c.Plan(t0, []Group{{Items: []Item{a}}, {Items: []Item{b}}}, live, st, 1)
		assertCounts("repeat A and defer B", send, deferred, 1, 1)
		if len(send[0].Lines) != 1 || send[0].Lines[0].Item.Entry.Path != a.Entry.Path {
			t.Fatalf("неназванная B попала к повтору A: %+v", send)
		}
		if !st.Alerts[EntryKey(&b)].LastSent.IsZero() {
			t.Fatal("отложенная B изменила LastSent")
		}
	})
	t.Run("pressure interval", func(t *testing.T) {
		st := &UserState{}
		send, _ := c.Plan(t0, []Group{makeLive(gib)}, live, st, 0.5)
		assertCounts("first", send, nil, 1, 0)
		for _, d := range []time.Duration{30 * time.Minute} {
			send, deferred := c.Plan(t0.Add(d), []Group{makeLive(gib)}, live, st, 0.5)
			assertCounts("too soon", send, deferred, 0, 1)
		}
		send, _ = c.Plan(t0.Add(61*time.Minute), []Group{makeLive(gib)}, live, st, 0.5)
		assertCounts("after hour", send, nil, 1, 0)
	})
	t.Run("growth threshold and interval", func(t *testing.T) {
		for _, tc := range []struct {
			name  string
			after time.Duration
			bytes int64
			want  int
		}{{"400MB after 61m", 61 * time.Minute, 400 * mib, 1}, {"399MB", 61 * time.Minute, 399 * mib, 0}, {"400MB before hour", 59 * time.Minute, 400 * mib, 0}} {
			t.Run(tc.name, func(t *testing.T) {
				st := &UserState{Alerts: map[string]*AlertState{EntryKey(&makeLive(100 * mib).Items[0]): {LastSent: t0, LastTarget: master.Name, LastBytes: 100 * mib}}}
				send, _ := c.Plan(t0.Add(tc.after), []Group{makeLive(tc.bytes)}, live, st, 1)
				assertCounts(tc.name, send, nil, tc.want, 0)
			})
		}
	})
	t.Run("seed legacy state", func(t *testing.T) {
		item := makeLive(100 * mib).Items[0]
		st := &UserState{Alerts: map[string]*AlertState{EntryKey(&item): {LastSent: t0, LastTarget: master.Name}}}
		send, deferred := c.Plan(t0.Add(2*time.Hour), []Group{makeLive(400 * mib)}, live, st, 1)
		assertCounts("seed", send, deferred, 0, 1)
		if got := st.Alerts[EntryKey(&item)].LastBytes; got != 400*mib {
			t.Fatalf("seeded last_bytes=%d, want %d", got, 400*mib)
		}
	})
}

func TestWorkerJobWithoutMasterFallsBackToLead(t *testing.T) {
	c := cfg()
	c.Policy.MinEntry, c.Policy.MinOwner, c.Policy.BudgetGBM = 1, 1, 1
	owner := plainOwner("go", me)
	owner.Proc.Cgroup = "/app.slice/worker-J.service"
	items := c.Items([]record.Entry{entry("/tmp/w-J-go", gib, 10*time.Minute, owner)}, me)
	live := newLive(tLead)
	live.worker["worker-J.service"] = WorkerJob{ID: "J"}
	if err := ResolveWorkerJobs(items, live); err != nil {
		t.Fatal(err)
	}
	if items[0].OwnerKey != "c:go" || items[0].WorkerMaster != "" {
		t.Fatalf("нет заказчика — запись должна остаться обычной: %+v", items[0])
	}
	sums, _ := c.Plan(t0, c.Over(t0, items, 1), live, &UserState{}, 1)
	if got := targets(sums); len(got) != 1 || got[0] != sLead {
		t.Fatalf("без заказчика адресат %v, хотим лида", got)
	}
}

func TestPlanDeadCreatorAndLadderGaps(t *testing.T) {
	c := cfg()
	shop := sess(11, "shop-master", home+"/work/shop")
	gitS := sess(13, "llmark-master", home+"/git/llmark")
	lead := sess(10, sLead, home)
	admin := sess(12, "work-admin", home+"/work")
	entries := []record.Entry{
		entry("/tmp/dead", gib, time.Hour, sessionOwner(shop, "go")),
		entry("/tmp/git-dead", gib, time.Hour, sessionOwner(gitS, "go", record.Link{Pid: 30, Comm: "opencode"})),
		entry("/tmp/user", gib, time.Hour, plainOwner("chrome", me)),
		entry("/tmp/root", gib, time.Hour, plainOwner("systemd", 0)),
		entry("/tmp/legacy", gib, time.Hour, nil),
		entry("/tmp/lead-own", gib, time.Hour, sessionOwner(lead, "go")),
		entry("/tmp/admin-own", gib, time.Hour, sessionOwner(admin, "go")),
	}
	entries[3].UID = 0
	groups := c.Over(t0, c.Items(entries, me), 1)
	// shop и git-admin мертвы; work-admin и лид живы
	live := newLive(tLead, tAdmin)
	sums, _ := c.Plan(t0, groups, live, &UserState{}, 1)
	where := map[string]string{}
	rels := map[string]Relation{}
	for _, s := range sums {
		for _, l := range s.Lines {
			where[l.Item.Entry.Path] = s.Target.Key()
			rels[l.Item.Entry.Path] = l.Rel
		}
	}
	expect := map[string]struct {
		to  string
		rel Relation
	}{
		"/tmp/dead":      {"work-admin", RelDeadOwner}, // создатель мёртв → админ ~/work
		"/tmp/git-dead":  {"lead", RelDeadOwner},       // git-admin мёртв → лид
		"/tmp/user":      {"lead", RelNonAgent},
		"/tmp/root":      {"lead", RelOtherUID},
		"/tmp/legacy":    {"lead", RelNoCreator},
		"/tmp/lead-own":  {"lead", RelOwn},
		"/tmp/admin-own": {"work-admin", RelOwn},
	}
	for p, w := range expect {
		if where[p] != w.to || rels[p] != w.rel {
			t.Errorf("%s: %s/%v, хотим %s/%v", p, where[p], rels[p], w.to, w.rel)
		}
	}
	// админ сам себе создатель: следующая ступень сразу лид (без дубля)
	st := &UserState{}
	g := c.Over(t0, c.Items([]record.Entry{entry("/tmp/admin-own", gib, time.Hour, sessionOwner(admin, "go"))}, me), 1)
	var seq []string
	for i := range 4 {
		sums, _ := c.Plan(t0.Add(time.Duration(i)*5*time.Minute), g, live, st, 1)
		for _, s := range sums {
			seq = append(seq, s.Target.Key())
		}
	}
	if strings.Join(seq, ",") != "work-admin,work-admin,lead" {
		t.Errorf("лестница админа: %v", seq)
	}
	// лида нет — сводки не-агентам некому слать
	if s, d := c.Plan(t0, c.Over(t0, c.Items(entries[2:3], me), 1), newLive(), &UserState{}, 1); len(s)+len(d) != 0 {
		t.Errorf("без лида сводок быть не должно: %v", targets(s))
	}
}

// Беседу мастера перезапустили: pid другой, имя и папка проекта те же — запись по-прежнему его.
func TestPlanRestartedCreatorSuccessor(t *testing.T) {
	c := cfg()
	shop := sess(21, "shop-master", home+"/work/shop")
	successor := func(cwd string) Target {
		return Target{Name: "shop-master", Pid: 31, Socket: "/s/31.sock", Cwd: cwd}
	}
	fighter := record.Link{Pid: 30, Comm: "opencode"}
	for _, tc := range []struct {
		name  string
		owner *record.Owner
		live  *fakeLive
		to    string
		rel   Relation
	}{
		{"преемник", sessionOwner(shop, "go"), newLive(tLead, tAdmin, successor(home+"/work/shop")), "shop-master", RelOwn},
		{"боец прежней беседы", sessionOwner(shop, "go", fighter), newLive(tLead, tAdmin, successor(home+"/work/shop")), "shop-master", RelFighter},
		{"преемника нет", sessionOwner(shop, "go"), newLive(tLead, tAdmin), "work-admin", RelDeadOwner},
		{"другая папка", sessionOwner(shop, "go"), newLive(tLead, tAdmin, successor(home+"/work/other")), "work-admin", RelDeadOwner},
		{"папка создателя неизвестна", sessionOwner(sess(21, "shop-master", ""), "go"), newLive(tLead, tAdmin, successor("")), "lead", RelDeadOwner},
	} {
		t.Run(tc.name, func(t *testing.T) {
			groups := c.Over(t0, c.Items([]record.Entry{entry("/tmp/r3", gib, time.Hour, tc.owner)}, me), 1)
			sums, _ := c.Plan(t0, groups, tc.live, &UserState{}, 1)
			if len(sums) != 1 || len(sums[0].Lines) != 1 {
				t.Fatalf("сводки: %+v", sums)
			}
			if got := sums[0]; got.Target.Key() != tc.to || got.Lines[0].Rel != tc.rel {
				t.Errorf("%s/%v, хотим %s/%v", got.Target.Key(), got.Lines[0].Rel, tc.to, tc.rel)
			}
		})
	}
}

// Сводки прежней беседе и админу преемнику не засчитываются: он получает свои, и только потом запись идёт выше.
func TestPlanSuccessorCountsAfresh(t *testing.T) {
	c := cfg()
	owner := sessionOwner(sess(21, "shop-master", home+"/work/shop"), "go")
	groups := c.Over(t0, c.Items([]record.Entry{entry("/tmp/r3", gib, time.Hour, owner)}, me), 1)
	key := EntryKey(&groups[0].Items[0])
	successor := func(pid int) *fakeLive {
		return newLive(tLead, tAdmin, Target{Name: "shop-master", Pid: pid, Socket: "/s/x.sock", Cwd: home + "/work/shop"})
	}
	for name, before := range map[string]AlertState{
		"две сводки прежней беседе": {Sent: 2, LastTarget: "shop-master", LastSent: t0},
		"сводки ушли админу":        {Sent: 3, LastTarget: "work-admin", LastSent: t0},
		"запись была занята":        {LastTarget: "shop-master", LastSent: t0},
	} {
		t.Run(name, func(t *testing.T) {
			st := &UserState{Alerts: map[string]*AlertState{key: &before}}
			var seq []string
			for i, live := range []*fakeLive{successor(31), successor(31), successor(31), successor(41)} {
				sums, _ := c.Plan(t0.Add(time.Duration(i+1)*5*time.Minute), groups, live, st, 1)
				for _, s := range sums {
					text := c.Message(&s, t0, false)
					if s.Target.Pid != tAdmin.Pid && (s.Lines[0].Rel != RelOwn || strings.Contains(text, "завершившейся")) {
						t.Errorf("письмо хозяину: %s", text)
					}
					seq = append(seq, s.Target.Key())
				}
			}
			if got := strings.Join(seq, ","); got != "shop-master,shop-master,work-admin,shop-master" {
				t.Errorf("адресаты: %s", got)
			}
		})
	}
}

// Процесс-создатель был жив и закончился (случай 23.12 с graft-merge): хозяин получает обычные сводки, админ — после них.
func TestPlanAfterCreatorProcessEnds(t *testing.T) {
	c := cfg()
	c.Escalation.TopRepeat = Duration(30 * time.Minute)
	owner := sessionOwner(sess(11, "shop-master", home+"/work/shop"), "graft")
	groups := c.Over(t0, c.Items([]record.Entry{entry("/tmp/graft-merge-1", gib, time.Hour, owner)}, me), 1)
	item := &groups[0].Items[0]
	live, st := newLive(tLead, tShop, tAdmin), &UserState{}
	run := func(from time.Time, n int) (got []string) {
		for i := range n {
			sums, _ := c.Plan(from.Add(time.Duration(i)*31*time.Minute), groups, live, st, 1)
			for j := range sums {
				got = append(got, sums[j].Target.Name)
				text := c.Message(&sums[j], t0, false)
				if admin := sums[j].Target.Name == tAdmin.Name; admin != strings.Contains(text, "не убранные за 2 сводки") {
					t.Errorf("письмо %s: %s", sums[j].Target.Name, text)
				}
			}
		}
		return got
	}
	item.Busy, item.BusyCommand, item.BusyPid = true, "graft", 77
	if got := strings.Join(run(t0, 5), ","); got != "shop-master,shop-master,shop-master,shop-master,shop-master" {
		t.Fatalf("пока занята: %s", got)
	}
	item.Busy = false
	if got := strings.Join(run(t0.Add(3*time.Hour), 3), ","); got != "shop-master,shop-master,work-admin" {
		t.Fatalf("после конца процесса: %s", got)
	}
}

// Хозяин закрылся после своих сводок: лестница стала короче, и следующая сводка идёт админу, а не сразу лиду.
func TestPlanOwnerClosedAfterSummaries(t *testing.T) {
	c := cfg()
	c.Escalation.TopRepeat = Duration(time.Minute)
	for name, s := range map[string]struct {
		pid  int
		live *fakeLive
	}{
		"создатель": {11, newLive(tLead, tShop, tAdmin)},
		"преемник":  {21, newLive(tLead, tAdmin, Target{Name: "shop-master", Pid: 31, Socket: "/s/x.sock", Cwd: home + "/work/shop"})},
	} {
		t.Run(name, func(t *testing.T) {
			owner := sessionOwner(sess(s.pid, "shop-master", home+"/work/shop"), "go")
			groups := c.Over(t0, c.Items([]record.Entry{entry("/tmp/r3", gib, time.Hour, owner)}, me), 1)
			st, closed := &UserState{}, newLive(tLead, tAdmin)
			var seq []string
			for i, live := range []*fakeLive{s.live, s.live, closed, closed, closed} {
				sums, _ := c.Plan(t0.Add(time.Duration(i)*5*time.Minute), groups, live, st, 1)
				for j := range sums {
					seq = append(seq, sums[j].Target.Name)
					if i >= 2 && sums[j].Lines[0].Rel != RelDeadOwner {
						t.Errorf("после закрытия: %v", sums[j].Lines[0].Rel)
					}
				}
			}
			if got := strings.Join(seq, ","); got != "shop-master,shop-master,work-admin,work-admin,lead" {
				t.Errorf("адресаты: %s", got)
			}
		})
	}
}

// Состав живых адресатов меняется как угодно: каждый получает свои две сводки по порядку ступеней, и ни одного не
// минуют. Число сводок в письме — столько, сколько получил нынешний хозяин.
func TestPlanStepsComeAndGo(t *testing.T) {
	again := tShop
	again.Pid, again.Cwd = 21, home+"/work/shop"
	all, noOwner, noAdmin := newLive(tLead, tShop, tAdmin), newLive(tLead, tAdmin), newLive(tLead, tShop)
	restarted, onlyLead, onlyOwner, nobody := newLive(tLead, again, tAdmin), newLive(tLead), newLive(tShop), newLive()
	for name, s := range map[string]struct {
		live []*fakeLive
		want string
		told string
	}{
		"хозяин вернулся":                  {[]*fakeLive{all, noOwner, all, all, all, all}, "shop-master,work-admin,shop-master,work-admin,lead,lead", "2,2,2"},
		"хозяин перезапущен после лида":    {[]*fakeLive{all, all, all, all, all, restarted, restarted, restarted}, "shop-master,shop-master,work-admin,work-admin,lead,shop-master,shop-master,lead", "2,2,2,2"},
		"не было никого":                   {[]*fakeLive{all, all, nobody, all, all, all}, "shop-master,shop-master,work-admin,work-admin,lead", "2,2,2"},
		"админ вернулся без хозяина":       {[]*fakeLive{onlyLead, onlyLead, noOwner, noOwner, noOwner}, "lead,lead,work-admin,work-admin,lead", ""},
		"админ вернулся при живом хозяине": {[]*fakeLive{noAdmin, noAdmin, noAdmin, noAdmin, all, all, all}, "shop-master,shop-master,lead,lead,work-admin,work-admin,lead", "2,2,2,2,2"},
		"долго был только хозяин":          {[]*fakeLive{onlyOwner, onlyOwner, onlyOwner, onlyOwner, all}, "shop-master,shop-master,shop-master,shop-master,work-admin", "4"},
	} {
		t.Run(name, func(t *testing.T) {
			c := cfg()
			c.Escalation.TopRepeat = Duration(time.Minute)
			groups := c.Over(t0, c.Items([]record.Entry{entry("/tmp/r3", gib, time.Hour, sessionOwner(sess(11, "shop-master", home+"/work/shop"), "go"))}, me), 1)
			st := &UserState{}
			var seq, told []string
			for i, live := range s.live {
				sums, _ := c.Plan(t0.Add(time.Duration(i)*5*time.Minute), groups, live, st, 1)
				for j := range sums {
					seq = append(seq, sums[j].Target.Name)
					if sums[j].Lines[0].Rel == RelIgnored {
						told = append(told, fmt.Sprint(sums[j].Lines[0].Sent))
					}
				}
			}
			if got := strings.Join(seq, ","); got != s.want {
				t.Errorf("адресаты: %s, ждали %s", got, s.want)
			}
			if got := strings.Join(told, ","); got != s.told {
				t.Errorf("сводок хозяину в письмах: %s, ждали %s", got, s.told)
			}
		})
	}
}

// Пауза между повторами верхней ступени считается для самого адресата: чужие сводки её не сокращают, а перезапущенная
// беседа не наследует паузу прежней.
func TestPlanTopRepeatIsPerRecipient(t *testing.T) {
	again := tShop
	again.Pid, again.Cwd = 21, home+"/work/shop"
	all, noAdmin := newLive(tLead, tShop, tAdmin), newLive(tLead, tShop)
	onlyOwner, onlyAgain := newLive(tShop), newLive(again)
	for name, s := range map[string]struct {
		live func(minute int) *fakeLive
		want string
	}{
		"админ вернулся между сводками лиду": {func(m int) *fakeLive {
			if m <= 40 {
				return noAdmin
			}
			return all
		}, "0 shop-master 11,5 shop-master 11,10 lead 10,40 lead 10,45 work-admin 12,50 work-admin 12,70 lead 10"},
		"единственный хозяин перезапущен": {func(m int) *fakeLive {
			if m < 10 {
				return onlyOwner
			}
			return onlyAgain
		}, "0 shop-master 11,5 shop-master 11,10 shop-master 21,15 shop-master 21,45 shop-master 21,75 shop-master 21"},
	} {
		t.Run(name, func(t *testing.T) {
			c := cfg()
			c.Escalation.TopRepeat = Duration(30 * time.Minute)
			groups := c.Over(t0, c.Items([]record.Entry{entry("/tmp/r3", gib, time.Hour, sessionOwner(sess(11, "shop-master", home+"/work/shop"), "go"))}, me), 1)
			st := &UserState{}
			var got []string
			for m := 0; m <= 75; m += 5 {
				sums, _ := c.Plan(t0.Add(time.Duration(m)*time.Minute), groups, s.live(m), st, 1)
				for i := range sums {
					got = append(got, fmt.Sprintf("%d %s %d", m, sums[i].Target.Name, sums[i].Target.Pid))
				}
			}
			if strings.Join(got, ",") != s.want {
				t.Errorf("сводки: %s, ждали %s", strings.Join(got, ","), s.want)
			}
		})
	}
}

// Недоставленная сводка откатывается к копии состояния по значению: Plan не меняет счёт в самой копии.
func TestPlanKeepsCopiedCount(t *testing.T) {
	c := cfg()
	groups := c.Over(t0, c.Items([]record.Entry{entry("/tmp/r3", gib, time.Hour, sessionOwner(sess(11, "shop-master", home), "go"))}, me), 1)
	key := EntryKey(&groups[0].Items[0])
	st := &UserState{Alerts: map[string]*AlertState{key: {Sent: 1, Told: map[int]Told{11: {N: 1, At: t0.Add(-time.Hour)}}}}}
	before := *st.Alerts[key]
	if sums, _ := c.Plan(t0, groups, newLive(tLead, tShop, tAdmin), st, 1); len(sums) != 1 || st.Alerts[key].Told[11].N != 2 {
		t.Fatalf("сводки: %v, состояние %+v", targets(sums), st.Alerts[key])
	}
	if before.Told[11].N != 1 {
		t.Errorf("счёт в копии изменился: %+v", before)
	}
}

func TestAdminLongestPrefix(t *testing.T) {
	c := cfg()
	c.Escalation.Admins[home+"/work/shop"] = "shop-admin"
	if a := c.adminFor(home + "/work/shop/sub"); a != "shop-admin" {
		t.Errorf("длинный префикс: %q", a)
	}
	if a := c.adminFor(home + "/workshop"); a != "" {
		t.Errorf("/workshop не под /work: %q", a)
	}
}

func TestMessage(t *testing.T) {
	c := cfg()
	shop := sess(11, "shop-master", home+"/work/shop")
	lead := sess(10, sLead, home)
	sum := Summary{Target: tLead, Factor: 1, Lines: []Line{
		{Item: Item{Entry: entry("/tmp/claude-tmp/own", 1536*mib, 25*time.Minute, sessionOwner(lead, "go")), Class: ClassSession}, Rel: RelOwn},
		{Item: Item{Entry: entry("/tmp/oc", 300*mib, 3*time.Hour, sessionOwner(lead, "node")), Class: ClassFighter, Fighter: "opencode"}, Rel: RelFighter},
		{Item: Item{Entry: entry("/tmp/x y", 20*mib, 50*time.Hour, sessionOwner(shop, "go")), Class: ClassSession}, Rel: RelDeadOwner, CreatorName: "shop-master"},
		{Item: Item{Entry: entry("/tmp/legacy", 2*gib, 72*time.Hour, nil), Class: ClassUnknown}, Rel: RelNoCreator},
	}}
	msg := c.Message(&sum, t0, false)
	for _, want := range []string{
		"tmpfs, то есть оперативка",
		"Ваши записи:\n1. /tmp/claude-tmp/own — 1.5 ГБ, файлов 3, возраст 25 мин, мера 38 ГБ·мин; создал: go arg (pid 5000), сессия lead",
		"rm -rf /tmp/claude-tmp/own , если не нужна; нужную — mv /tmp/claude-tmp/own в scratchpad на диске",
		"Записи ваших бойцов:\n2. /tmp/oc",
		", боец opencode",
		"Записи завершившейся сессии shop-master",
		"'/tmp/x y'",
		"возраст 2 д 2 ч",
		"Записи без известного создателя",
		"неизвестно (запись старше сторожа)",
		"Порог 12 ГБ·мин на владельца (1 ГБ на 12 мин ≈ 100 МБ на 2 ч 2 мин ≈ 10 МБ на 20 ч 28 мин)",
		"сессия-создатель, админ пространства, lead",
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("в сводке нет %q:\n%s", want, msg)
		}
	}
	if strings.Contains(msg, "—\n") || strings.Contains(msg, "**") {
		t.Error("в сводке разметка")
	}
	if strings.HasPrefix(msg, TestMark) {
		t.Error("пометка теста в боевой сводке")
	}
	if !strings.HasPrefix(c.Message(&sum, t0, true), TestMark) {
		t.Error("нет пометки теста")
	}
	c.Policy.MaxListed = 2
	sum.Pressure, sum.Factor = true, 0.25
	short := c.Message(&sum, t0, false)
	if !strings.Contains(short, "И ещё записей: 2") || strings.Contains(short, "/tmp/legacy") {
		t.Errorf("обрезка списка:\n%s", short)
	}
	if !strings.Contains(short, "ужесточён до ×0.25") {
		t.Error("нет пометки давления")
	}
}

func TestMessageVarTmpUsesDiskAgeTextAndTmpKeepsMemoryText(t *testing.T) {
	c := cfg()
	lastModified := t0.Add(-9 * 24 * time.Hour)
	varTmp := Summary{Target: tLead, Lines: []Line{{Item: Item{
		Entry: entry("/var/tmp/old", gib, 20*24*time.Hour, nil), DiskBacked: true, DiskLastModified: lastModified,
	}, Rel: RelNoCreator}}}
	got := c.Message(&varTmp, t0, false)
	if !strings.Contains(got, "не менялась 9 д, занимает 1.0 ГБ на диске") || strings.Contains(got, "оператив") ||
		strings.Contains(got, "ГБ·мин") || strings.Contains(got, "давлен") {
		t.Fatalf("текст /var/tmp должен описывать диск и возраст:\n%s", got)
	}
	tmp := Summary{Target: tLead, Lines: []Line{{Item: Item{Entry: entry("/tmp/old", gib, time.Hour, nil)}, Rel: RelNoCreator}}}
	if got := c.Message(&tmp, t0, false); !strings.Contains(got, "оперативка") || !strings.Contains(got, "ГБ·мин") {
		t.Fatalf("текст /tmp изменился:\n%s", got)
	}
}

func TestPlanOnlyMarksListedRowsAndDrainsPendingRowsNextSummary(t *testing.T) {
	c := cfg()
	c.Policy.MaxListed = 15
	live := newLive(tLead)
	items := make([]Item, 20)
	for i := range items {
		items[i] = Item{Entry: entry(fmt.Sprintf("/tmp/item-%02d", i), gib, time.Hour, plainOwner("go", me)),
			Class: ClassNonAgent, OwnerKey: "writer"}
	}
	items[19].Entry.Path = "/var/tmp/unlisted"
	items[19].DiskBacked = true
	group := []Group{{Key: "writer", Class: ClassNonAgent, Items: items}}
	st := &UserState{}
	send, deferred := c.Plan(t0, group, live, st, 1)
	if len(send) != 1 || len(send[0].Lines) != 15 || countLines(deferred) != 5 {
		t.Fatalf("первая сводка отправлено/отложено = %d/%d, want 15/5", countLines(send), countLines(deferred))
	}
	if send[0].Unlisted != 5 || send[0].UnlistedVarTmp != 1 {
		t.Fatalf("неучтённый хвост сводки: unlisted=%d varTmp=%d, want 5/1", send[0].Unlisted, send[0].UnlistedVarTmp)
	}
	if msg := c.Message(&send[0], t0, false); !strings.Contains(msg, "И ещё записей: 5") {
		t.Fatalf("сводка не сообщает о непоказанном хвосте из пяти записей:\n%s", msg)
	}
	for i := range items {
		got := st.Alerts[EntryKey(&items[i])].Sent
		want := 0
		if i < 15 {
			want = 1
		}
		if got != want {
			t.Fatalf("строка %d отмечена %d раз, want %d", i, got, want)
		}
	}
	send, _ = c.Plan(t0.Add(time.Minute), group, live, st, 1)
	listed := map[string]bool{}
	for _, sum := range send {
		for _, line := range sum.Lines {
			listed[line.Item.Entry.Path] = true
		}
	}
	for i := 15; i < 20; i++ {
		if !listed[items[i].Entry.Path] || st.Alerts[EntryKey(&items[i])].Sent != 1 {
			t.Fatalf("отложенная строка %s не попала в следующую сводку", items[i].Entry.Path)
		}
	}
}

func countLines(sums []Summary) int {
	total := 0
	for i := range sums {
		total += len(sums[i].Lines)
	}
	return total
}

func TestHumanFormats(t *testing.T) {
	bytesCases := map[int64]string{512: "512 Б", 1536: "1.5 КБ", 350 * mib: "350 МБ", 12 * gib / 10: "1.2 ГБ", -58 * mib: "-58 МБ", -512: "-512 Б"}
	for in, want := range bytesCases {
		if got := HumanBytes(in); got != want {
			t.Errorf("HumanBytes(%d) = %q, хотим %q", in, got, want)
		}
	}
	ageCases := map[time.Duration]string{40 * time.Second: "40 с", 25 * time.Minute: "25 мин", 3 * time.Hour: "3 ч",
		190 * time.Minute: "3 ч 10 мин", 52 * time.Hour: "2 д 4 ч", 48 * time.Hour: "2 д"}
	for in, want := range ageCases {
		if got := HumanAge(in); got != want {
			t.Errorf("HumanAge(%v) = %q, хотим %q", in, got, want)
		}
	}
}

// TestCreatorTextNamesSession: процесс сессии в «создал» — её имя, не командная строка claude
// (10.11: «claude --settings …/git-master.json» прочли как сессию git-master).
func TestCreatorTextNamesSession(t *testing.T) {
	s := sess(24573, "akit-master", home+"/git/akit")
	self := &record.Owner{Proc: record.Proc{Pid: 24573, Comm: "claude",
		Args: "/home/aisee/.local/bin/claude --settings /home/aisee/.config/cl/settings/git-master.json", UID: me}, Session: s}
	child := &record.Owner{Proc: record.Proc{Pid: 5, Comm: "mkdir", Args: "mkdir", UID: me}, Session: s}
	noName := &record.Owner{Proc: record.Proc{Pid: 5, Comm: "mkdir", Args: "mkdir", UID: me}, Session: sess(24573, "", "")}
	noSess := &record.Owner{Proc: record.Proc{Pid: 5, Comm: "mkdir", Args: "mkdir", UID: me}}
	for _, c := range []struct {
		o    *record.Owner
		want string
	}{
		{self, "сессия akit-master (pid 24573)"},
		{child, "mkdir (pid 5), сессия akit-master"},
		{noName, "mkdir (pid 5)"},
		{noSess, "mkdir (pid 5)"},
		{nil, "неизвестно (запись старше сторожа)"},
	} {
		if got := CreatorText(c.o); got != c.want {
			t.Errorf("CreatorText = %q, want %q", got, c.want)
		}
	}
}

// Команда создателя уходит в письмо: значений секретов в ней нет, и обрезка не оставляет их части.
func TestCreatorTextHidesSecrets(t *testing.T) {
	const value = "vydumano1"
	text := func(args string) string {
		return CreatorText(&record.Owner{Proc: record.Proc{Pid: 5, Args: args, UID: me}})
	}
	for _, c := range []struct{ args, want string }{
		{"sshpass -p " + value + " ssh host", "sshpass -p [скрыто:password] ssh host (pid 5)"},
		{"curl -u bot:" + value + " https://x", "curl -u bot:[скрыто:password] https://x (pid 5)"},
		{"tool bearer " + value + " x", "tool bearer [скрыто:token] x (pid 5)"},
		{"tar -cf a.tar dir", "tar -cf a.tar dir (pid 5)"},
	} {
		if got := text(c.args); got != c.want {
			t.Errorf("CreatorText = %q, want %q", got, c.want)
		}
	}
	key := "AKIA" + strings.Repeat("A1B2", 4) // такой ключ маска узнаёт только целиком: после обрезки она бы его пропустила
	for pad := 60; pad < 90; pad++ {
		if got := text(strings.Repeat("я", pad) + " run " + key + " x"); strings.Contains(got, key[:2]) {
			t.Errorf("после %d символов видна часть секрета: %q", pad, got)
		}
	}
}

// Службы самого worker и его ограничитель диска — не бойцы, хотя начинаются с worker-.
func TestWorkerUnitOnlyFighters(t *testing.T) {
	for unit, want := range map[string]string{
		"worker-job-1207-owner.service":     "worker-job-1207-owner.service",
		"worker-round-1207-owner-2.service": "worker-round-1207-owner-2.service",
		"worker-settle.service":             "",
		"worker-prune.service":              "",
		"worker-io-42.scope":                "",
	} {
		if got := workerUnit("/user.slice/agents.slice/" + unit); got != want {
			t.Errorf("%s: %q, ждали %q", unit, got, want)
		}
	}
}

func TestPCDiskValidate(t *testing.T) {
	good := PCDiskConfig{Path: "/mnt/a", Folders: []string{"/mnt/a/u"}, Low: 100, Urgent: 40, Tell: "m"}
	if err := good.validate(); err != nil {
		t.Fatal(err)
	}
	if err := (&PCDiskConfig{}).validate(); err != nil {
		t.Fatalf("выключенный раздел: %v", err)
	}
	for name, spoil := range map[string]func(*PCDiskConfig){
		"path":    func(c *PCDiskConfig) { c.Path = "mnt/a" },
		"folders": func(c *PCDiskConfig) { c.Folders = nil },
		"slash":   func(c *PCDiskConfig) { c.Folders = []string{"/mnt/a/"} },
		"limits":  func(c *PCDiskConfig) { c.Urgent = c.Low },
		"tell":    func(c *PCDiskConfig) { c.Tell = "" },
	} {
		c := good
		spoil(&c)
		if c.validate() == nil {
			t.Errorf("%s: негодная настройка принята: %+v", name, c)
		}
	}
}
