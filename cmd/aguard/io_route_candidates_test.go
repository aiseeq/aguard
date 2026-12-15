package main

import (
	"bytes"
	"fmt"
	"log/slog"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/iowatch"
)

// These are the pre-index route loops. Keeping them here makes each indexed step
// comparable with the former all-cases scan, including its ordering and flags.
func routeReadyUserFreezesLegacy(s *ioService, now time.Time) {
	for i := range s.cases {
		c := &s.cases[i]
		if c.UserFreeze == nil || c.UserFreeze.Routed || now.Before(c.End.Add(userFreezeOverlapWindow)) {
			continue
		}
		staleAt := c.End.Add(userFreezeRouteWait + userFreezeStale)
		if now.After(staleAt) || now.Equal(staleAt) {
			s.markUserFreezeStale(c, now)
			continue
		}
		pendingText := ""
		if s.rec != nil {
			open, queued := s.rec.PendingCaseOverlap(c.Start.Add(-userFreezeOverlapWindow), c.End.Add(userFreezeOverlapWindow))
			if (open || queued) && now.Before(c.End.Add(userFreezeRouteWait)) {
				continue
			}
			if open {
				pendingText = "; машинный случай ещё идёт"
			} else if queued {
				pendingText = "; машинный случай ещё ждёт деталей"
			}
		}
		s.routeUserFreezePending(c, pendingText)
		c.UserFreeze.Routed = true
	}
}

func routeReadyMachineCasesLegacy(s *ioService, now time.Time) {
	for i := range s.cases {
		c := &s.cases[i]
		if c.UserFreeze != nil || c.AlertRouted || !s.dayAlertable(c, s.cfg) || now.Before(c.End.Add(userFreezeOverlapWindow)) {
			continue
		}
		wait, covered := s.machineCaseFreezeRoute(c)
		if wait && !covered {
			continue
		}
		c.AlertRouted = true
		if covered {
			continue
		}
		s.routeOne(c)
	}
}

func TestRouteCandidatesMatchLegacyAcrossChangesAndReload(t *testing.T) {
	makePair := func(t *testing.T) (*ioService, *ioService, *bytes.Buffer, *bytes.Buffer) {
		t.Helper()
		var indexedLog, legacyLog bytes.Buffer
		makeService := func(log *bytes.Buffer) *ioService {
			a, _ := testIOApp(t)
			a.log = slog.New(slog.NewTextHandler(log, &slog.HandlerOptions{ReplaceAttr: func(_ []string, attr slog.Attr) slog.Attr {
				if attr.Key == slog.TimeKey {
					return slog.Attr{}
				}
				return attr
			}}))
			s := testIOService(t, a)
			cfg := iowatch.Default()
			cfg.Mode, cfg.Lead = iowatch.ModeLog, "lead"
			s.cfg = cfg
			s.setRoute(cfg)
			return s
		}
		return makeService(&indexedLog), makeService(&legacyLog), &indexedLog, &legacyLog
	}

	indexed, legacy, indexedLog, legacyLog := makePair(t)
	at := time.Date(2026, 12, 9, 12, 0, 0, 0, time.Local)
	fresh := alertCase(at, 12_000)
	fresh.End = at.Add(15 * time.Second)
	night := alertCase(at.Add(-12*time.Hour), 12_000)
	oldFreeze := iowatch.Case{Start: at.Add(-24 * time.Hour), End: at.Add(-24 * time.Hour), UserFreeze: &iowatch.UserFreeze{Routed: true}}
	freeze := iowatch.Case{Start: at.Add(time.Second), End: at.Add(time.Second), UserFreeze: &iowatch.UserFreeze{}}
	indexed.cases = []iowatch.Case{fresh, night, oldFreeze, freeze}
	legacy.cases = []iowatch.Case{fresh, night, oldFreeze, freeze}

	assertSame := func(step string) {
		t.Helper()
		indexed.letters.Wait()
		legacy.letters.Wait()
		if !reflect.DeepEqual(indexed.cases, legacy.cases) {
			t.Fatalf("step %s cases differ\nindexed: %+v\nlegacy:  %+v", step, indexed.cases, legacy.cases)
		}
		if indexedLog.String() != legacyLog.String() {
			t.Fatalf("step %s route log differs\nindexed: %s\nlegacy:  %s", step, indexedLog.String(), legacyLog.String())
		}
	}
	step := func(name string, now time.Time) {
		t.Helper()
		indexed.routeReadyUserFreezes(now)
		indexed.routeReadyMachineCases(now)
		routeReadyUserFreezesLegacy(legacy, now)
		routeReadyMachineCasesLegacy(legacy, now)
		assertSame(name)
	}
	step("before window", at.Add(10*time.Second))

	// A delayed source extends the freeze in place; newly observed cases arrive out of time order.
	for _, s := range []*ioService{indexed, legacy} {
		s.cases[3].End = at.Add(2 * time.Minute)
		s.cases[3].UserFreeze.Sources = append(s.cases[3].UserFreeze.Sources, iowatch.UserFreezeSource{Kind: "kwin", At: at.Add(2 * time.Minute)})
		s.cases = append(s.cases, alertCase(at.Add(-time.Hour), 8_000))
	}
	step("extended and appended", at.Add(40*time.Second))

	// Simulate the real merge path: it sorts and replaces the cases slice.
	for _, s := range []*ioService{indexed, legacy} {
		s.cases = iowatch.MergeCases(s.cases, []iowatch.Case{alertCase(at.Add(3*time.Hour), 9_000)}, at.Add(-48*time.Hour))
	}
	step("after merge", at.Add(4*time.Hour))

	// Persist and reload the route flags, as on process restart.
	for _, s := range []*ioService{indexed, legacy} {
		path := filepath.Join(t.TempDir(), "cases.jsonl")
		if err := iowatch.SaveCases(path, s.cases); err != nil {
			t.Fatal(err)
		}
		loaded, err := iowatch.LoadCases(path)
		if err != nil {
			t.Fatal(err)
		}
		s.cases = loaded
	}
	step("after reload", at.Add(5*time.Hour))
}

func BenchmarkRouteCandidates24000(b *testing.B) {
	benchmarkCases := make([]iowatch.Case, 24_000)
	base := time.Date(2026, 12, 9, 12, 0, 0, 0, time.Local)
	for i := range benchmarkCases {
		at := base.Add(-time.Duration(i) * time.Minute)
		c := alertCase(at, 12_000)
		c.AlertRouted = true
		c.Quiet = true // only the first few records are pending and alertable
		benchmarkCases[i] = c
	}
	now := time.Time{} // keep every eligible case before its overlap deadline
	for _, pendingCount := range []int{0, 5} {
		b.Run(fmt.Sprintf("legacy/pending_%d", pendingCount), func(b *testing.B) {
			cases := append([]iowatch.Case(nil), benchmarkCases...)
			for i := range pendingCount {
				cases[i].AlertRouted = false
				cases[i].Quiet = false
			}
			s := &ioService{cfg: iowatch.Default(), cases: cases}
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				routeReadyMachineCasesLegacy(s, now)
			}
		})
		b.Run(fmt.Sprintf("indexed/pending_%d", pendingCount), func(b *testing.B) {
			cases := append([]iowatch.Case(nil), benchmarkCases...)
			for i := range pendingCount {
				cases[i].AlertRouted = false
				cases[i].Quiet = false
			}
			s := &ioService{cfg: iowatch.Default(), cases: cases}
			s.routeCandidates.sync(s)
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				s.routeReadyMachineCases(now)
			}
		})
	}
}
