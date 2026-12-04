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

func TestAccountFiltersTicketAlreadySentInTicketStore(t *testing.T) {
	c := traceConfig(t, "/home/u")
	path := "/w/already-sent"
	trace := Trace{Path: path, Class: ClassWorktree, Word: "check", Note: "check: conflict", Owner: "owner"}
	s := &State{Traces: map[string]Trace{path: trace}}
	got := s.AccountWithTickets(c, time.Now(), []Trace{trace}, 0, "/home/u", func(string) bool { return true },
		func(string) string { return "admin" }, map[string]bool{path: true}, nil)
	if len(got) != 0 {
		t.Fatalf("Account повторно выдал отправленный след: %+v", got)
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
	if got := s.AccountWithTickets(c, now.Add(time.Hour), []Trace{kept}, 0, "/home/u", exists, admin, sent, nil); len(got) != 0 {
		t.Fatalf("полный обход заново учёл сохранённый след: %+v", got)
	}
}
