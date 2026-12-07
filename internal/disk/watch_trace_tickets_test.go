package disk

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestLoadIgnoresLegacyTraceTicketFields(t *testing.T) {
	dir := t.TempDir()
	statePath := filepath.Join(dir, "state.json")
	if err := os.WriteFile(statePath, []byte(`{"sizes":{},"trace_tickets":{"/w/a":true}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(statePath); err != nil {
		t.Fatalf("старый state.json: %v", err)
	}
	if err := os.WriteFile(RoundStatePath(statePath), []byte(`{"free":[],"trace_tickets":{"/w/a":true}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := LoadRound(statePath); err != nil {
		t.Fatalf("старый round.json: %v", err)
	}
}

func TestAccountRateLimitsUnsentTicketTraceLog(t *testing.T) {
	c := traceConfig(t, "/home/u")
	path := "/w/logged"
	trace := Trace{Path: path, Class: ClassWorktree, Word: "check", Note: "check: conflict", Owner: "owner"}
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	s := &State{}
	exists := func(string) bool { return true }
	admin := func(string) string { return "admin" }
	call := func(at time.Time) []Record {
		return s.AccountWithTickets(c, at, []Trace{trace}, 0, "/home/u", exists, admin, nil, nil)
	}
	if got := call(now); len(got) != 1 {
		t.Fatalf("первая строка следа: %+v", got)
	}
	if got := call(now.Add(time.Hour)); len(got) != 1 || !got[0].SkipLog {
		t.Fatalf("тот же след должен остаться для маршрута, но не повториться в журнале: %+v", got)
	}
	if got := call(now.Add(24 * time.Hour)); len(got) != 1 || got[0].SkipLog {
		t.Fatalf("строка следа не повторилась через сутки: %+v", got)
	}
	trace.Note = "check: другой конфликт"
	if got := call(now.Add(25 * time.Hour)); len(got) != 1 || got[0].SkipLog {
		t.Fatalf("смена следа не записана сразу: %+v", got)
	}
}

func TestTraceLogSuppressionSurvivesWalkStateReload(t *testing.T) {
	c := traceConfig(t, "/home/u")
	path := "/w/reloaded"
	trace := Trace{Path: path, Born: time.Date(2026, 12, 2, 8, 0, 0, 0, time.UTC), Class: ClassWorktree,
		Word: "check", Note: "check: conflict", Owner: "owner"}
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	exists := func(string) bool { return true }
	admin := func(string) string { return "admin" }
	original := &State{}
	first := original.AccountWithTickets(c, now, []Trace{trace}, 0, "/home/u", exists, admin, nil, nil)
	if len(first) != 1 || first[0].SkipLog {
		t.Fatalf("первая строка следа: %+v", first)
	}

	statePath := filepath.Join(t.TempDir(), "state.json")
	if err := original.SaveWalk(statePath); err != nil {
		t.Fatal(err)
	}
	restarted, err := Load(statePath)
	if err != nil {
		t.Fatal(err)
	}
	got := restarted.AccountWithTickets(c, now.Add(time.Hour), []Trace{trace}, 0, "/home/u", exists, admin, nil, nil)
	if len(got) != 1 || !got[0].SkipLog {
		t.Fatalf("после загрузки через час строка повторилась в журнале: %+v", got)
	}
	got = restarted.AccountWithTickets(c, now.Add(24*time.Hour), []Trace{trace}, 0, "/home/u", exists, admin, nil, nil)
	if len(got) != 1 || got[0].SkipLog {
		t.Fatalf("через сутки строка не попала в журнал: %+v", got)
	}
}

func TestTraceLogSuppressionResetsForRecreatedBorn(t *testing.T) {
	c := traceConfig(t, "/home/u")
	path := "/w/recreated"
	trace := Trace{Path: path, Born: time.Date(2026, 12, 2, 8, 0, 0, 0, time.UTC), Class: ClassWorktree,
		Word: "check", Note: "check: conflict", Owner: "owner"}
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	s := &State{}
	exists := func(string) bool { return true }
	admin := func(string) string { return "admin" }
	if got := s.AccountWithTickets(c, now, []Trace{trace}, 0, "/home/u", exists, admin, nil, nil); len(got) != 1 {
		t.Fatalf("первая строка следа: %+v", got)
	}
	trace.Born = trace.Born.Add(2 * time.Hour)
	got := s.AccountWithTickets(c, now.Add(time.Hour), []Trace{trace}, 0, "/home/u", exists, admin, nil, nil)
	if len(got) != 1 || got[0].SkipLog {
		t.Fatalf("пересозданный worktree должен сразу дать новую строку журнала: %+v", got)
	}
}

func TestAccountFiltersTicketAlreadySentInTicketStore(t *testing.T) {
	c := traceConfig(t, "/home/u")
	path := "/w/already-sent"
	trace := Trace{Path: path, Class: ClassWorktree, Word: "check", Note: "check: conflict", Owner: "owner"}
	s := &State{Traces: map[string]Trace{path: trace}}
	got := s.AccountWithTickets(c, time.Now(), []Trace{trace}, 0, "/home/u", func(string) bool { return true },
		func(string) string { return "admin" }, func(p string, _ time.Time) bool { return p == path }, nil)
	if len(got) != 0 {
		t.Fatalf("Account повторно выдал отправленный след: %+v", got)
	}
}

func TestAccountAllowsRecreatedTraceWithNewBornAfterTicket(t *testing.T) {
	c := traceConfig(t, "/home/u")
	path := "/w/recreated-after-ticket"
	born := time.Date(2026, 12, 2, 8, 0, 0, 0, time.UTC)
	trace := Trace{Path: path, Born: born, Class: ClassWorktree, Word: "check", Note: "check: conflict", Owner: "owner"}
	s := &State{Traces: map[string]Trace{path: trace}}
	tickets := &TicketState{
		TraceTickets:    map[string]bool{path: true},
		TraceTicketBorn: map[string]time.Time{path: born},
	}
	now := born.Add(time.Hour)
	admin := func(string) string { return "admin" }
	got := s.AccountWithTickets(c, now, []Trace{trace}, 0, "/home/u", func(string) bool { return true }, admin,
		tickets.TraceTicketSent, nil)
	if len(got) != 0 {
		t.Fatalf("тот же след повторно выдал тикет: %+v", got)
	}

	trace.Born = born.Add(2 * time.Hour)
	got = s.AccountWithTickets(c, now.Add(time.Hour), []Trace{trace}, 0, "/home/u", func(string) bool { return true }, admin,
		tickets.TraceTicketSent, nil)
	if len(got) != 1 || got[0].Kind != KindTrace || !got[0].Since.Equal(trace.Born) {
		t.Fatalf("новое рождение по тому же пути не выдало строку trace: %+v", got)
	}
	if !tickets.Add(c, got) {
		t.Fatal("тикет нового следа не попал в очередь")
	}
	if pending := tickets.Due(now.Add(2 * time.Hour)); len(pending) != 1 || len(pending[0].Recs) != 1 || !pending[0].Recs[0].Trace.Born.Equal(trace.Born) {
		t.Fatalf("в очереди нет тикета нового следа: %+v", pending)
	}
}

func TestLegacyPathOnlyTraceTicketMarkSuppressesSameTrace(t *testing.T) {
	c := traceConfig(t, "/home/u")
	path := "/w/legacy-mark"
	trace := Trace{Path: path, Born: time.Date(2026, 12, 2, 8, 0, 0, 0, time.UTC), Class: ClassWorktree,
		Word: "check", Note: "check: conflict", Owner: "owner"}
	s := &State{Traces: map[string]Trace{path: trace}}
	tickets := &TicketState{TraceTickets: map[string]bool{path: true}}
	got := s.AccountWithTickets(c, time.Now(), []Trace{trace}, 0, "/home/u", func(string) bool { return true },
		func(string) string { return "admin" }, tickets.TraceTicketSent, nil)
	if len(got) != 0 {
		t.Fatalf("старая отметка без Born повторно выдала тикет: %+v", got)
	}
}

// Ревью 6, MED: след, не увиденный обходом, который эту запись не знает (неполный список, не прочиталось, нет вердикта),
// из учтённых не уходит: ни trace_gone, ни повторной строки trace в следующем полном обходе.
func TestAccountKeepsTracesUnknownToWalk(t *testing.T) {
	c := traceConfig(t, "/home/u")
	now := time.Now()
	kept := Trace{Path: "/w/unknown", Class: ClassWorktree, Word: "check", Note: "check: conflict", Owner: "owner"}
	gone := Trace{Path: "/w/gone", Class: ClassWorktree, Word: "check", Note: "check: conflict", Owner: "owner"}
	s := &State{Traces: map[string]Trace{kept.Path: kept, gone.Path: gone}}
	exists := func(string) bool { return false }
	admin := func(string) string { return "admin" }
	unknown := func(path string) bool { return path == kept.Path }
	got := s.AccountWithTickets(c, now, nil, 0, "/home/u", exists, admin, nil, unknown)
	if len(got) != 1 || got[0].Kind != KindTraceGone || got[0].Path != gone.Path {
		t.Fatalf("неизвестный обходу след исчез или известный не исчез: %+v", got)
	}
	if _, ok := s.Traces[kept.Path]; !ok {
		t.Fatalf("неизвестный обходу след убран из учтённых: %+v", s.Traces)
	}
	sent := map[string]bool{kept.Path: true}
	if got := s.AccountWithTickets(c, now.Add(time.Hour), []Trace{kept}, 0, "/home/u", exists, admin,
		func(p string, _ time.Time) bool { return sent[p] }, nil); len(got) != 0 {
		t.Fatalf("полный обход заново учёл сохранённый след: %+v", got)
	}
}
