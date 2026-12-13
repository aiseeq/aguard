package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/iowatch"
)

func historyAnswer(t *testing.T, a iowatch.Answer) iowatch.Answer {
	t.Helper()
	var buf bytes.Buffer
	if err := a.StreamJSON(&buf); err != nil {
		t.Fatal(err)
	}
	var got iowatch.Answer
	if err := json.Unmarshal(buf.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	return got
}

func TestIOHistoryProfiles(t *testing.T) {
	a, _ := testIOApp(t)
	s := testIOService(t, a)
	s.cfg = iowatch.Default()
	now := time.Now().Round(0)
	at := now.Add(-time.Hour)
	profiles := []iowatch.Profile{
		{Kind: "expired", End: now.Add(-s.cfg.ProfilesKeep.D() - 1)},
		{Kind: "x", Name: "a", End: at},
		{Kind: "y", Name: "b", End: at},
		{Kind: "x", Name: "c", End: at.Add(time.Second)},
	}
	if err := iowatch.SaveProfiles(s.profilesPath, profiles); err != nil {
		t.Fatal(err)
	}
	if err := s.loadProfiles(now); err != nil {
		t.Fatal(err)
	}
	if len(s.ended) != 0 || len(s.profileArchive.rows) != 3 {
		t.Fatal("loaded full profiles or retained expired rows")
	}
	s.ended = []iowatch.Profile{{Kind: "x", Name: "d", End: at}, {Kind: "x", Name: "e", End: at.Add(-time.Second)}}
	snapshot := s.profileHistory("x", at)
	save := s.saveProfileHistory(now)
	s.ended = append(s.ended, iowatch.Profile{Kind: "x", Name: "f", End: at.Add(-time.Second)})
	apply, err := save()
	if err != nil {
		t.Fatal(err)
	}
	apply()
	if len(s.ended) != 1 || s.ended[0].Name != "f" {
		t.Fatalf("pending: %v", s.ended)
	}
	check := func(src iowatch.HistorySource, want string) {
		t.Helper()
		got := historyAnswer(t, iowatch.Answer{ProfilesSource: src})
		var names string
		for _, p := range got.Profiles {
			names += p.Name
		}
		if names != want {
			t.Fatalf("names %q, want %q", names, want)
		}
	}
	check(snapshot.source, "adc")
	check(s.profileHistory("", time.Time{}).source, "efabdc")
	check(s.profileHistory("", at.Add(time.Nanosecond)).source, "c")
	check(s.profileHistory("y", at).source, "b")
	if saved, err := iowatch.LoadProfiles(s.profilesPath, time.Time{}); err != nil || len(saved) != 5 || saved[0].Name != "e" {
		t.Fatalf("file: %v %v", saved, err)
	}
	s.trimProfiles(now.Add(31 * 24 * time.Hour))
	check(s.profileHistory("", time.Time{}).source, "")
}

func TestIOHistoryCases(t *testing.T) {
	a, _ := testIOApp(t)
	s := testIOService(t, a)
	s.cfg = iowatch.Default()
	now := time.Now().Round(0)
	at := now.Add(-8 * 24 * time.Hour)
	machine := func(at time.Time) iowatch.Case {
		return iowatch.Case{Start: at, End: at.Add(3 * time.Second), DurMS: 3000}
	}
	first := machine(at)
	other := machine(at.Add(time.Minute))
	quiet := machine(at.Add(2 * time.Minute))
	quiet.Quiet = true
	uf := iowatch.Case{Start: other.End.Add(userFreezeOverlapWindow), End: other.End.Add(userFreezeOverlapWindow), UserFreeze: &iowatch.UserFreeze{Routed: true, SnapshotComplete: true}}
	recent := machine(now.Add(-time.Hour))
	old := machine(now.Add(-15 * 24 * time.Hour))
	if err := iowatch.SaveCases(s.path, []iowatch.Case{first, first, old, other, uf, quiet, recent}); err != nil {
		t.Fatal(err)
	}
	if err := s.loadCases(now); err != nil {
		t.Fatal(err)
	}
	if len(s.cases) != 1 || !s.cases[0].Start.Equal(recent.Start) {
		t.Fatalf("tail: %v", s.cases)
	}
	if c, p := s.weeklyCounts(s.cfg, now); c != 1 || p != 1 {
		t.Fatalf("counts %d/%d", c, p)
	}
	cfg := s.cfg
	cfg.AlertMin *= 2
	if c, p := s.weeklyCounts(cfg, now); c != 0 || p != 0 {
		t.Fatalf("counts after reload %d/%d", c, p)
	}
	h := s.caseHistory(now, first.End)
	if got := historyAnswer(t, iowatch.Answer{CasesSource: h.source}).Cases; len(got) != 5 || !got[0].AlertRouted || got[2].UserFreeze == nil || got[2].AlertRouted {
		t.Fatalf("reply: %+v", got)
	}
	if got := historyAnswer(t, iowatch.Answer{CasesSource: s.caseHistory(now, first.End.Add(1)).source}).Cases; len(got) != 4 || !got[0].Start.Equal(other.Start) {
		t.Fatalf("since: %+v", got)
	}
	save := s.saveCaseHistory(now.Add(3 * 24 * time.Hour))
	s.cases = append(s.cases, machine(now.Add(time.Hour)))
	apply, err := save()
	if err != nil {
		t.Fatal(err)
	}
	apply()
	if len(s.cases) != 1 || !s.cases[0].Start.Equal(now.Add(time.Hour)) {
		t.Fatalf("tail after save: %+v", s.cases)
	}
	if got := historyAnswer(t, iowatch.Answer{CasesSource: h.source}).Cases; len(got) != 5 || !got[4].Start.Equal(recent.Start) {
		t.Fatalf("old reply: %+v", got)
	}
	if got := historyAnswer(t, iowatch.Answer{CasesSource: s.caseHistory(now.Add(3*24*time.Hour), time.Time{}).source}).Cases; len(got) != 6 || !got[4].Start.Equal(recent.Start) {
		t.Fatalf("new reply: %+v", got)
	}
	if stored, err := iowatch.LoadCases(s.path); err != nil || len(stored) != 5 || !stored[0].AlertRouted {
		t.Fatalf("stored: %+v %v", stored, err)
	}
	if got := historyAnswer(t, iowatch.Answer{CasesSource: s.caseHistory(now.Add(15*24*time.Hour), time.Time{}).source}); len(got.Cases) != 0 {
		t.Fatalf("expired: %v", got)
	}
}

func TestIOHistoryLateKwin(t *testing.T) {
	a, _ := testIOApp(t)
	s := testIOService(t, a)
	s.cfg = iowatch.Default()
	now := time.Now().Round(0)
	at := now.Add(-8 * 24 * time.Hour)
	kwin := iowatch.UserFreezeSource{Kind: "kwin", At: at}
	m := iowatch.Case{Start: at.Add(22 * time.Second), End: at.Add(25 * time.Second), DurMS: 3000}
	u := iowatch.Case{Start: at, End: at, UserFreeze: &iowatch.UserFreeze{Sources: []iowatch.UserFreezeSource{kwin}, Routed: true, SnapshotComplete: true, Machine: []iowatch.MachineSecond{{At: at, Majflt: 41}}}}
	if err := iowatch.SaveCases(s.path, []iowatch.Case{u, m}); err != nil {
		t.Fatal(err)
	}
	if err := s.loadCases(now); err != nil {
		t.Fatal(err)
	}
	if len(s.cases) != 0 {
		t.Fatal("old user freeze still in memory")
	}
	inputs := newInputObserver()
	line := func(src iowatch.UserFreezeSource) bool {
		done := make(chan bool, 1)
		go func() { done <- s.journalLine(t.Context(), "cursor", &src, inputs) }()
		for {
			select {
			case f := <-s.extra:
				f()
			case b := <-done:
				return b
			case <-time.After(3 * time.Second):
				t.Fatal("journal replay timed out")
			}
		}
	}
	save := s.saveCaseHistory(now)
	if !line(kwin) {
		t.Fatal("duplicate accepted")
	}
	kwin.At = at.Add(5 * time.Second)
	if line(kwin) {
		t.Fatal("cursor advanced before save")
	}
	apply, err := save()
	if err != nil {
		t.Fatal(err)
	}
	apply()
	if c, p := s.weeklyCounts(s.cfg, now); c != 0 || p != 0 {
		t.Fatalf("late overlap: %d %d", c, p)
	}
	s.saveStop(now)
	got, err := iowatch.LoadCases(s.path)
	if err != nil || len(got) != 2 || got[0].UserFreeze == nil {
		t.Fatalf("cases: %v %v", got, err)
	}
	uf := got[0].UserFreeze
	if !uf.Routed || len(uf.Sources) != 2 || !slices.ContainsFunc(uf.Overlaps, m.Start.Equal) || len(uf.Machine) != 1 || uf.Machine[0].Majflt != 41 {
		t.Fatalf("late KWin: %+v", uf)
	}
}

func TestIOHistoryReadFailure(t *testing.T) {
	a, _ := testIOApp(t)
	s := testIOService(t, a)
	s.cfg = iowatch.Default()
	now := time.Now()
	if err := iowatch.SaveProfiles(s.profilesPath, []iowatch.Profile{{Name: "disk", End: now}}); err != nil {
		t.Fatal(err)
	}
	if err := s.loadProfiles(now); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(s.profilesPath, 1); err != nil {
		t.Fatal(err)
	}
	s.ended = []iowatch.Profile{{Name: "pending", End: now}}
	if _, err := s.saveProfileHistory(now)(); err == nil {
		t.Fatal("short read replaced the file")
	}
	if data, err := os.ReadFile(s.profilesPath); err != nil || len(data) != 1 || len(s.ended) != 1 {
		t.Fatalf("lost data: %q %v", data, err)
	}
}

func TestIOHistoryKwinReadFailure(t *testing.T) {
	a, _ := testIOApp(t)
	s := testIOService(t, a)
	s.cfg = iowatch.Default()
	now := time.Now()
	at := now.Add(-8 * 24 * time.Hour)
	c := iowatch.Case{Start: at, End: at, UserFreeze: &iowatch.UserFreeze{Routed: true, SnapshotComplete: true}}
	if err := iowatch.SaveCases(s.path, []iowatch.Case{c}); err != nil {
		t.Fatal(err)
	}
	if err := s.loadCases(now); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(s.path, 1); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan bool, 1)
	go func() {
		done <- s.journalLine(ctx, "cursor", &iowatch.UserFreezeSource{Kind: "kwin", At: at}, newInputObserver())
	}()
	for range 2 { // lookup, then warning
		select {
		case f := <-s.extra:
			f()
		case <-done:
			t.Fatal("continued past unread freeze")
		case <-time.After(3 * time.Second):
			t.Fatal("missing warning")
		}
	}
	cancel()
	select {
	case saved := <-done:
		if saved || s.kwinCursor != "" || len(s.cases) != 0 || len(s.caseArchive.rows) != 1 {
			t.Fatal("lost unread freeze or advanced cursor")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("read retry ignored cancellation")
	}
}

func TestIOHistoryDayRouteReload(t *testing.T) {
	a, _ := testIOApp(t)
	s := testIOService(t, a)
	s.cfg = iowatch.Default()
	now := time.Now().Round(0)
	at := now.Add(-6 * 24 * time.Hour)
	machine := iowatch.Case{Start: at, End: at.Add(3 * time.Second), DurMS: 3000}
	frozen := iowatch.Case{Start: at, End: at, UserFreeze: &iowatch.UserFreeze{Routed: true, SnapshotComplete: true, RoutedWith: []time.Time{at}}}
	sent := iowatch.Case{Start: at.Add(time.Hour), End: at.Add(2 * time.Hour), DurMS: 3000, AlertRouted: true}
	s.cases = []iowatch.Case{machine, frozen, sent}
	apply, err := s.saveCaseHistory(now)()
	if err != nil {
		t.Fatal(err)
	}
	apply()
	if len(s.cases) != 0 {
		t.Fatal("old cases retained")
	}
	next := s.cfg
	next.DayAlertMin = next.AlertMin
	next.DayStartHour, next.DayEndHour = 0, 24
	s.recheckDayRoute(next)
	s.cfg = next
	reviewUpdate(t, s)
	s.routeReadyMachineCases(now)
	if len(s.cases) != 0 || len(s.caseArchive.rows) != 3 || s.dayRead != nil {
		t.Fatal("full history retained after reload")
	}
	got := historyAnswer(t, iowatch.Answer{CasesSource: s.caseHistory(now, time.Time{}).source}).Cases
	if len(got) != 3 || !got[0].AlertRouted || got[1].UserFreeze == nil || !got[2].AlertRouted {
		t.Fatalf("routing flags: %+v", got)
	}
	// Loading the same on-disk state seeds old cases. They must never
	// become new delivery candidates even if the threshold changes.
	restarted := testIOService(t, a)
	restarted.cfg = iowatch.Default()
	if err := restarted.loadCases(now); err != nil {
		t.Fatal(err)
	}
	restarted.recheckDayRoute(next)
	restarted.cfg = next
	reviewUpdate(t, restarted)
	if len(restarted.dayRead.cases) != 3 || !restarted.dayRead.cases[0].AlertRouted || !restarted.dayRead.cases[2].AlertRouted {
		t.Fatal("reopened a machine case already seeded at restart")
	}
	restarted.routeReadyMachineCases(now)
	if len(restarted.cases) != 0 || len(restarted.caseArchive.rows) != 3 || restarted.dayRead != nil {
		t.Fatal("full history retained after restart")
	}
}
