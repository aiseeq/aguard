package disk

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func routeConfig() Config {
	c := Default()
	c.Lead = "lead"
	return c
}

func TestTicketBatchOncePerDay(t *testing.T) {
	c := routeConfig()
	ts, err := LoadTickets(t.TempDir() + "/нет.json")
	if err != nil {
		t.Fatal(err)
	}
	t0 := time.Date(2026, 11, 10, 10, 0, 0, 0, time.Local)
	var recs []Record
	for i := range 20 {
		recs = append(recs, Record{Kind: KindStale, Path: fmt.Sprintf("/home/u/.cache/s%02d", i), Owner: "dream-master",
			Bytes: 2 << 30, Since: t0.Add(-72 * time.Hour), At: t0})
	}
	if !ts.Add(&c, recs) {
		t.Fatal("находки не добавились")
	}
	due := ts.Due(t0)
	if len(due) != 1 || due[0].Class != TicketStale || due[0].Owner != "dream-master" || len(due[0].Recs) != 20 {
		t.Fatalf("тикетов %d: %+v", len(due), due)
	}
	note := due[0].Note("/home/u")
	for i := range 20 {
		if !strings.Contains(note, fmt.Sprintf("~/.cache/s%02d (2.0 ГБ) не менялась с 07.11 10:00", i)) {
			t.Fatalf("в заметке нет s%02d:\n%s", i, note)
		}
	}
	if text := due[0].Text("/home/u", "", ""); strings.Count(text, "\n- ~/.cache/s") != 20 {
		t.Fatalf("в тексте нового тикета не все 20:\n%s", text)
	}
	ts.Done(&due[0], t0, true)
	ts.Add(&c, []Record{{Kind: KindGrew, Path: "/g", Owner: "dream-master", Bytes: 9 << 30, Delta: 6 << 30},
		{Kind: KindStale, Path: "/home/u/.cache/s99", Owner: "dream-master", Bytes: 2 << 30}})
	if got := ts.Due(t0.Add(time.Hour)); len(got) != 1 || got[0].Class != TicketGrew {
		t.Fatalf("другой класс того же хозяина ждать не должен: %+v", got)
	}
	if got := ts.Due(t0.Add(24*time.Hour - time.Second)); len(got) != 1 || got[0].Class != TicketGrew {
		t.Fatalf("stale раньше суток: %+v", got)
	}
	if got := ts.Due(t0.Add(24 * time.Hour)); len(got) != 2 || got[1].Class != TicketStale || len(got[1].Recs) != 1 {
		t.Fatalf("через сутки stale должен уйти: %+v", got)
	}
}

// tk упал — находки ждут, повтор через час; класс тикета следа — от trace_min.
func TestLoadTicketsMigratesAlertNextWithoutPending(t *testing.T) {
	path := t.TempDir() + "/tickets.json"
	oldNext := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	data := fmt.Sprintf(`{"next":{"disk-trace-alert owner":%q}}`, oldNext.Format(time.RFC3339Nano))
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	ts, err := LoadTickets(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := ts.Next[ticketKey(TicketTrace, "owner")]; !got.Equal(oldNext) {
		t.Fatalf("пауза старого alert не перенесена без очереди: got %v, want %v", got, oldNext)
	}
	if _, ok := ts.Next[ticketKey(TicketTraceAlert, "owner")]; ok {
		t.Fatal("старый ключ disk-trace-alert остался")
	}
}

func TestTicketRetryAndTraceMin(t *testing.T) {
	c := routeConfig()
	ts, err := LoadTickets(t.TempDir() + "/нет.json")
	if err != nil {
		t.Fatal(err)
	}
	t0 := time.Date(2026, 11, 10, 10, 0, 0, 0, time.Local)
	ts.Add(&c, []Record{{Kind: KindTrace, Path: "/small", Owner: "x", Bytes: 1<<30 - 1}, {Kind: KindTrace, Path: "/big", Owner: "", Bytes: 1 << 30}})
	due := ts.Due(t0)
	if len(due) != 1 || due[0].Class != TicketTrace || due[0].Owner != "lead" || due[0].Recs[0].Path != "/big" {
		t.Fatalf("след меньше trace_min в тикет не идёт, без хозяина — лиду: %+v", due)
	}
	ts.Done(&due[0], t0, false)
	if got := ts.Due(t0.Add(time.Hour - time.Second)); len(got) != 0 {
		t.Fatalf("повтор раньше часа: %+v", got)
	}
	if got := ts.Due(t0.Add(time.Hour)); len(got) != 1 {
		t.Fatalf("повтора через час нет: %+v", got)
	}
}

func TestTraceModeRoutesOnlyTicketableWorktrees(t *testing.T) {
	c := routeConfig()
	c.Mode, c.TraceMode, c.TraceMin = ModeLog, ModeAlert, 1<<30
	check := Trace{Path: "/w/check", Class: ClassWorktree, Word: "check", Note: "check: conflicts"}
	dirty := Trace{Path: "/w/dirty", Class: ClassWorktree, Word: "in work", Note: "in work: 1 uncommitted change"}
	ordinary := Trace{Path: "/w/ordinary", Class: ClassWorktree, Word: "would remove", Note: "would remove: merged"}
	ordinary.Bytes = 2 << 30
	scratch := Trace{Path: "/scratch", Class: ClassScratchpad}
	recs := []Record{
		{Kind: KindTrace, Path: check.Path, Owner: "owner", Bytes: 1 << 20, Trace: &check},
		{Kind: KindTrace, Path: dirty.Path, Owner: "owner", Bytes: 1 << 20, Trace: &dirty},
		{Kind: KindTrace, Path: ordinary.Path, Owner: "owner", Bytes: ordinary.Bytes, Trace: &ordinary},
		{Kind: KindTrace, Path: scratch.Path, Owner: "owner", Bytes: 2 << 30, Trace: &scratch},
		{Kind: KindTrace, Path: "/w/large", Owner: "owner", Bytes: 2 << 30},
	}
	ts, err := LoadTickets(t.TempDir() + "/tickets.json")
	if err != nil {
		t.Fatal(err)
	}
	ts.Add(&c, recs)
	due := ts.Due(time.Now())
	if len(due) != 1 || due[0].Class != TicketTrace || len(due[0].Recs) != 5 {
		t.Fatalf("worktree и прочие следы должны быть в одной очереди: %+v", due)
	}
	regular := due[0].Recs
	regularPaths := map[string]bool{}
	alertCount := 0
	for _, r := range regular {
		if r.Trace != nil && worktreeTicket(r.Trace) {
			alertCount++
		} else {
			regularPaths[r.Path] = true
		}
	}
	if alertCount != 2 || len(regularPaths) != 3 || !regularPaths["/w/large"] || !regularPaths[ordinary.Path] || !regularPaths[scratch.Path] {
		t.Errorf("обычная batch=%+v", regular)
	}
	c.TraceMode = ModeLog
	if got := c.TicketClass(&recs[0]); got != TicketTrace {
		t.Errorf("тикетный check потерян в trace_mode=log: %q", got)
	}
}

func TestTraceQueuesShareDailyPause(t *testing.T) {
	c := routeConfig()
	t0 := time.Date(2026, 12, 3, 10, 0, 0, 0, time.Local)
	ts, err := LoadTickets(filepath.Join(t.TempDir(), "tickets.json"))
	if err != nil {
		t.Fatal(err)
	}
	trace := Trace{Path: "/w/check", Class: ClassWorktree, Word: "check", Note: "check: conflict"}
	recs := []Record{
		{Kind: KindTrace, Path: "/w/large", Owner: "owner", Bytes: 2 << 30},
		{Kind: KindTrace, Path: trace.Path, Owner: "owner", Trace: &trace},
	}
	ts.Add(&c, recs)
	due := ts.Due(t0)
	if len(due) != 1 || len(due[0].Recs) != 2 {
		t.Fatalf("обычный и тикетный следы не объединились: %+v", due)
	}
	ts.Done(&due[0], t0, true)
	ts.Add(&c, recs)
	if got := ts.Due(t0.Add(23 * time.Hour)); len(got) != 0 {
		t.Fatalf("общий disk-trace повторился раньше суток: %+v", got)
	}
	if got := ts.Due(t0.Add(24 * time.Hour)); len(got) != 1 || len(got[0].Recs) != 2 {
		t.Fatalf("общая пауза не истекла через сутки: %+v", got)
	}

	// Историческая alert-очередь и обычная очередь одного хозяина делят тот же Next.
	legacy := &TicketState{
		Next:    map[string]time.Time{},
		Pending: map[string][]Record{ticketKey(TicketTrace, "owner"): {{Kind: KindTrace, Path: "/w/ordinary"}}},
	}
	alert := TicketBatch{Class: TicketTraceAlert, Owner: "owner", Recs: []Record{{Kind: KindTrace, Path: "/w/check"}}}
	legacy.Done(&alert, t0, true)
	if got := legacy.Due(t0.Add(23 * time.Hour)); len(got) != 0 {
		t.Fatalf("обычная очередь не разделила паузу alert: %+v", got)
	}
	if got := legacy.Due(t0.Add(24 * time.Hour)); len(got) != 1 || got[0].Class != TicketTrace {
		t.Fatalf("общая alert-пауза не истекла через сутки: %+v", got)
	}
}

// Сверка с полным обходом: исчезнувший тикетный след снимает отметку и свою ждущую находку, но не паузу хозяина
// (ревью 5, MED route.go:340) и не нетикетные находки очереди (ревью 5, MED route.go:333); след, ставший
// нетикетным, уходит из очереди, но отметку держит; неизвестное обходу (nil, Unknown) не трогается.
func TestReconcileTicketTraces(t *testing.T) {
	c := routeConfig()
	now := time.Date(2026, 12, 3, 10, 0, 0, 0, time.Local)
	gone := Trace{Path: "/w/gone", Class: ClassWorktree, Word: "check", Note: "check: conflict"}
	merged := Trace{Path: "/w/merged", Class: ClassWorktree, Word: "check", Note: "check: conflict"}
	unread := Trace{Path: "/w/unread", Class: ClassWorktree, Word: "check", Note: "check: conflict"}
	kept := Trace{Path: "/w/kept", Class: ClassWorktree, Word: "in work", Note: "in work: 1 uncommitted change"}
	ordinary := Trace{Path: "/w/ordinary", Class: ClassWorktree, Word: "would remove", Note: "would remove: merged", Bytes: 2 << 30}
	key := ticketKey(TicketTrace, "owner")
	pause := now.Add(12 * time.Hour)
	fresh := func() *TicketState {
		ts := &TicketState{Next: map[string]time.Time{key: pause}, Pending: map[string][]Record{}, TraceTickets: map[string]bool{}}
		for _, tr := range []Trace{gone, merged, unread, kept, ordinary} {
			ts.Pending[key] = append(ts.Pending[key], Record{Kind: KindTrace, Path: tr.Path, Owner: "owner", Bytes: tr.Bytes, Trace: &tr})
		}
		ts.Pending[ticketKey(TicketStale, "owner")] = []Record{{Kind: KindStale, Path: "/w/gone", Owner: "owner", Bytes: 2 << 30}}
		ts.TraceTickets["/w/sent-gone"], ts.TraceTickets["/w/sent-merged"], ts.TraceTickets["/w/sent-unread"] = true, true, true
		return ts
	}
	ts := fresh()
	if ts.Reconcile(nil) || len(ts.TraceTickets) != 3 || len(ts.Pending[key]) != 5 {
		t.Fatalf("без обхода сверка что-то сняла: %+v", ts)
	}
	nowMerged := merged
	nowMerged.Word, nowMerged.Note = "would remove", "would remove: merged"
	walk := &TraceWalk{
		Current: map[string]Trace{merged.Path: nowMerged, kept.Path: kept, ordinary.Path: ordinary, "/w/sent-merged": nowMerged},
		Unknown: map[string]bool{unread.Path: true, "/w/sent-unread": true},
	}
	if !ts.Reconcile(walk) {
		t.Fatal("сверка не сообщила об изменении")
	}
	var paths []string
	for _, r := range ts.Pending[key] {
		paths = append(paths, r.Path)
	}
	if want := []string{unread.Path, kept.Path, ordinary.Path}; !slices.Equal(paths, want) {
		t.Fatalf("очередь после сверки %v, нужно %v", paths, want)
	}
	if len(ts.Pending[ticketKey(TicketStale, "owner")]) != 1 {
		t.Fatalf("сверка тронула очередь другого класса: %+v", ts.Pending)
	}
	if want := map[string]bool{"/w/sent-merged": true, "/w/sent-unread": true}; !maps.Equal(ts.TraceTickets, want) {
		t.Fatalf("отметки после сверки %v, нужно %v", ts.TraceTickets, want)
	}
	if got := ts.Next[key]; !got.Equal(pause) {
		t.Fatalf("чистка пакета сняла паузу: %v", got)
	}
	if ts.Reconcile(walk) {
		t.Fatal("повторная сверка без перемен сообщила об изменении")
	}

	// Пауза хозяина держится и после того, как ушла последняя тикетная находка пакета.
	ts = &TicketState{Next: map[string]time.Time{key: pause}, Pending: map[string][]Record{
		key: {{Kind: KindTrace, Path: gone.Path, Owner: "owner", Trace: &gone}}}, TraceTickets: map[string]bool{}}
	if !ts.Reconcile(&TraceWalk{}) || len(ts.Pending) != 0 {
		t.Fatalf("исчезнувший след остался в очереди: %+v", ts.Pending)
	}
	other := Trace{Path: "/w/other", Class: ClassWorktree, Word: "check", Note: "check: conflict"}
	ts.Add(&c, []Record{{Kind: KindTrace, Path: other.Path, Owner: "owner", Trace: &other}})
	if due := ts.Due(now.Add(time.Hour)); len(due) != 0 {
		t.Fatalf("новая находка хозяина ушла в паузу после чистки пакета: %+v", due)
	}
	if due := ts.Due(pause); len(due) != 1 || due[0].Recs[0].Path != other.Path {
		t.Fatalf("после паузы находка не ушла: %+v", due)
	}
}

// Знание обхода: не прочиталось или graft не ответил — путь неизвестен; не узнали, какие записи — worktree, — обхода
// для сверки нет.
func TestKnownTraces(t *testing.T) {
	current := map[string]Trace{"/w/a": {Path: "/w/a"}}
	usage := map[string]Usage{"/w/a": {}, "/w/unread": {Unread: 1}, "/w/err": {Err: errors.New("stat")}, "/w/b": {}}
	f := &Facts{Verdicts: map[string]Verdict{"/w/b": {Word: "check"}, "/w/nograft": {Word: NoVerdict}},
		Unjudged: map[string]bool{"/w/silent": true}}
	want := map[string]bool{"/w/unread": true, "/w/err": true, "/w/nograft": true, "/w/silent": true}
	w := KnownTraces(current, usage, f)
	if w == nil || !maps.Equal(w.Unknown, want) {
		t.Fatalf("неизвестные пути: %+v", w)
	}
	unknown := UnknownTo(true, usage, f)
	for _, path := range []string{"/w/a", "/w/b", "/w/unread", "/w/err", "/w/nograft", "/w/silent", "/w/absent"} {
		if unknown(path) != want[path] {
			t.Errorf("UnknownTo(%s) = %v", path, unknown(path))
		}
	}
	if !UnknownTo(false, usage, f)("/w/a") {
		t.Error("неполный список записей: путь считается известным")
	}
	current["/w/later"] = Trace{}
	if _, ok := w.Current["/w/later"]; ok {
		t.Fatal("знание обхода делит карту следов с состоянием")
	}
	const numbered, uuid = "/c/claude-tmp/claude-1000/s/12", "/c/claude-tmp/claude-1000/-x/11111111-1111-4111-8111-111111111111"
	usage[numbered], usage[uuid] = Usage{}, Usage{}
	if unknown := UnknownTo(true, usage, f); !unknown(numbered) || unknown(uuid) {
		t.Error("без индекса транскриптов неизвестны s/<N> и только они")
	}
	f.Owned = map[string]bool{}
	if UnknownTo(true, usage, f)(numbered) {
		t.Error("индекс есть, а s/<N> неизвестен")
	}
	f.Partial = true
	if !UnknownTo(true, usage, f)("/w/a") {
		t.Error("неполные вердикты: путь считается известным")
	}
	if w := KnownTraces(current, usage, f); w != nil {
		t.Fatalf("неполные вердикты дали обход для сверки: %+v", w)
	}
}

func TestWorktreeTraceTicketText(t *testing.T) {
	c := routeConfig()
	c.TraceMin = 1 << 30
	trace := Trace{Path: "/work/topic", Class: ClassWorktree, Kind: TraceDiverged, Word: "check",
		Producer: "topic/feature", Note: "check: has uncommitted changes", Bytes: 1 << 20}
	r := Record{Kind: KindTrace, Path: trace.Path, Owner: "owner", Bytes: trace.Bytes, Trace: &trace}
	if got := c.TicketClass(&r); got != TicketTrace {
		t.Fatalf("малый worktree check не стал тикетом: %q", got)
	}
	b := TicketBatch{Class: TicketTrace, Owner: "owner", Recs: []Record{r}}
	for name, text := range map[string]string{"ticket": b.Text("/home/u", "", ""), "note": b.Note("/home/u")} {
		for _, part := range []string{"/work/topic", "topic/feature", "check", "uncommitted changes"} {
			if !strings.Contains(text, part) {
				t.Errorf("%s не содержит %q: %s", name, part, text)
			}
		}
	}
	if text := b.Text("/home/u", "", ""); !strings.Contains(text, "закоммитить, снять (dev-process, git.md) или graft worktree archive") {
		t.Errorf("тикет не предлагает решение мастеру: %s", text)
	}
}

// passRecords — проход Pass и обработка его находок, как в демоне (diskRound → diskRoute).

func TestTicketAddReplacesSamePath(t *testing.T) {
	c := routeConfig()
	ts, err := LoadTickets(t.TempDir() + "/нет.json")
	if err != nil {
		t.Fatal(err)
	}
	t0 := time.Date(2026, 11, 10, 10, 0, 0, 0, time.Local)
	ts.Add(&c, []Record{{Kind: KindStale, Path: "/a", Owner: "x", Bytes: 2 << 30}, {Kind: KindStale, Path: "/b", Owner: "x", Bytes: 3 << 30}})
	ts.Add(&c, []Record{{Kind: KindStale, Path: "/a", Owner: "x", Bytes: 4 << 30}})
	due := ts.Due(t0)
	if len(due) != 1 || len(due[0].Recs) != 2 {
		t.Fatalf("находки: %+v", due)
	}
	byPath := map[string]int64{}
	for _, r := range due[0].Recs {
		byPath[r.Path] = r.Bytes
	}
	if byPath["/a"] != 4<<30 || byPath["/b"] != 3<<30 {
		t.Fatalf("замена прежней находки пути: %v", byPath)
	}
}

// Ровный рост одной записи 2,5 ГБ/мин час подряд (проверка 10.11 12:09: 31 письмо, по одному на обход по тревоге):
// ранний повтор — по удвоению роста эпизода с первого письма, писем — по логарифму роста, не на каждый обход.

func TestTicketTextClosesOnFix(t *testing.T) {
	b := &TicketBatch{Class: TicketStale, Owner: "life-master"}
	text := b.Text("/home/u", "disk-stale-life-2", "")
	for _, want := range []string{"Прежний тикет класса: disk-stale-life-2 (закрыт)", "тикет закрывается сразу", "новый тикет со ссылкой на этот"} {
		if !strings.Contains(text, want) {
			t.Fatalf("нет %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "после правки — без новых находок") {
		t.Fatalf("приёмка с окном наблюдения:\n%s", text)
	}
}

// Fresh: отсеивается только stale, названная в тексте тикета той же строкой What (путь, размер, «не менялась с») и не
// менявшаяся после закрытия; путь — префикс названного с пробелом, другое время изменения — новые; grew и trace —
// всегда новые (их Since — не последнее изменение).
func TestTicketBatchFreshStaleOnly(t *testing.T) {
	home := "/h"
	closed := time.Date(2026, 11, 18, 11, 21, 0, 0, time.Local)
	before := closed.Add(-time.Hour)
	stale := func(p string, since time.Time) Record {
		return Record{Kind: KindStale, Path: p, Bytes: 2 << 30, Since: since}
	}
	tr := Record{Kind: KindTrace, Path: "/h/t/run", Bytes: 3 << 30, Since: before, Trace: &Trace{Path: "/h/t/run", Kind: TraceLeft, Bytes: 3 << 30}}
	gr := Record{Kind: KindGrew, Path: "/h/g", Bytes: 9 << 30, Delta: 2 << 30, Since: before}
	var body strings.Builder
	inMinute := closed.Add(30 * time.Second) // изменилась после закрытия в ту же минуту: строка What та же
	for _, r := range []Record{stale("/h/s", before), stale("/h/a b", before), tr, gr, stale("/h/g", before), stale("/h/t/run", before),
		stale("/h/var/s", before), stale("/h/m", inMinute)} {
		body.WriteString("- " + r.What(home) + "\n")
	}
	b := TicketBatch{Class: TicketStale, Owner: "x", Recs: []Record{
		stale("/h/s", before),
		stale("/h/s", closed),
		stale("/h/a", before),
		tr,
		gr,
		stale("/h/s", before.Add(-time.Hour)), // изменилась до разбора, но не так, как названо: строка другая
		stale("/var/s", before),               // «- ~/var/s (» в тексте — не она: суффикс чужого пути
		stale("/h/m", inMinute),
	}}
	f, dropped := b.Fresh(home, closed, body.String())
	if len(f.Recs) != 7 || f.Recs[0].Since != closed || f.Recs[1].Path != "/h/a" || f.Recs[4].Since != before.Add(-time.Hour) ||
		len(f.Settled) != 1 || f.Settled[0].Since != before || strings.Join(dropped, ",") != "~/s" {
		t.Fatalf("новые %+v, разобраны %+v, отсеяны %v", f.Recs, f.Settled, dropped)
	}
	text := f.Text(home, "disk-stale", "")
	if !strings.Contains(text, "Находки (7)") || !strings.Contains(text, "Без изменений с закрытия disk-stale — разобраны там, не находки (1):\n- ~/s (") {
		t.Fatalf("текст:\n%s", text)
	}
	// Следующий повтор сверяется с новым тикетом: разобранная запись названа в нём только списком Settled.
	next := (&TicketBatch{Class: TicketStale, Recs: f.Recs[2:], Settled: f.Settled}).Text(home, "disk-stale", "")
	if g, d := (&TicketBatch{Class: TicketStale, Recs: []Record{stale("/h/s", before)}}).Fresh(home, closed, next); len(g.Recs) != 0 || len(d) != 1 {
		t.Fatalf("цепочка: новые %+v, отсеяны %v", g.Recs, d)
	}
}

// staleNamed: размер не сверяется (мера менялась без изменения записи), время изменения — в той же строке или пункте
// заметки, а не в соседнем; путь назван дважды — достаточно одного совпадения.
func TestStaleNamed(t *testing.T) {
	a := time.Date(2026, 11, 15, 10, 0, 0, 0, time.Local)
	b := a.Add(time.Hour)
	note := "aguard disk: ещё 2: ~/x (1.0 ГБ) не менялась с 15.11 10:00 — остаток временного?; ~/y (2.0 ГБ) не менялась с 15.11 11:00 — остаток временного?;\n"
	twice := "- ~/z (1.0 ГБ) не менялась с 15.11 10:00 — x\n- ~/z (1.1 ГБ (без учёта сжатия)) не менялась с 15.11 11:00 — x\n"
	for _, tc := range []struct {
		name, body, path string
		since            time.Time
		want             bool
	}{
		{"другой размер, то же время", "- ~/x (4.2 ГБ (без учёта сжатия)) не менялась с 15.11 10:00 — x\n", "~/x", a, true},
		{"время соседнего пункта заметки", note, "~/x", b, false},
		{"свой пункт заметки", note, "~/y", b, true},
		{"второе упоминание", twice, "~/z", b, true},
		{"время другой строки", "- ~/x (1.0 ГБ) не менялась с 15.11 10:00\n- ~/w (1.0 ГБ) не менялась с 15.11 11:00\n", "~/x", b, false},
	} {
		if got := staleNamed(tc.body, tc.path, tc.since); got != tc.want {
			t.Errorf("%s: %v, ждали %v", tc.name, got, tc.want)
		}
	}
}
