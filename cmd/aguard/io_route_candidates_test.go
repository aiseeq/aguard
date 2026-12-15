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
	threshold := alertCase(at.Add(20*time.Minute), 3_000)
	oldFreeze := iowatch.Case{Start: at.Add(-24 * time.Hour), End: at.Add(-24 * time.Hour), UserFreeze: &iowatch.UserFreeze{Routed: true}}
	freeze := iowatch.Case{Start: at.Add(time.Second), End: at.Add(time.Second), UserFreeze: &iowatch.UserFreeze{}}
	mergePendingFreeze := iowatch.Case{Start: at.Add(5 * time.Hour), End: at.Add(5 * time.Hour), UserFreeze: &iowatch.UserFreeze{}}
	mergeTail := alertCase(at.Add(10*time.Hour), 12_000)
	mergeTail.AlertRouted = true
	initial := []iowatch.Case{fresh, night, threshold, oldFreeze, freeze, mergePendingFreeze, mergeTail}
	// Keep spare capacity so appends in later steps retain the backing array. This
	// exercises incremental indexing instead of the replacement/rebuild path.
	indexed.cases = make([]iowatch.Case, len(initial), 16)
	copy(indexed.cases, iowatch.CloneCases(initial))
	legacy.cases = make([]iowatch.Case, len(initial), 16)
	copy(legacy.cases, iowatch.CloneCases(initial))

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
		if indexed.route.Pending() != legacy.route.Pending() {
			t.Fatalf("step %s deferred letters differ: indexed=%d legacy=%d", step, indexed.route.Pending(), legacy.route.Pending())
		}
		indexedJobs, legacyJobs := drainRouteTicketJobs(indexed), drainRouteTicketJobs(legacy)
		if !reflect.DeepEqual(indexedJobs, legacyJobs) {
			t.Fatalf("step %s ticket jobs differ\nindexed: %+v\nlegacy:  %+v", step, indexedJobs, legacyJobs)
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
	step("still waiting without rebuild", at.Add(15*time.Second))

	// A delayed source extends the freeze in place; newly observed cases arrive out of time order.
	for _, s := range []*ioService{indexed, legacy} {
		s.cases[4].End = at.Add(2 * time.Minute)
		s.cases[4].UserFreeze.Sources = append(s.cases[4].UserFreeze.Sources, iowatch.UserFreezeSource{Kind: "kwin", At: at.Add(2 * time.Minute)})
		s.cases = append(s.cases, alertCase(at.Add(-time.Hour), 8_000))
	}
	step("extended and appended", at.Add(40*time.Second))
	step("appended candidate still waiting", at.Add(-30*time.Minute))
	step("waiting windows elapsed before rebuild", at.Add(3*time.Minute))

	// Configuration changes must rebuild eligibility while preserving the same array.
	indexedBase, legacyBase := &indexed.cases[0], &legacy.cases[0]
	for _, s := range []*ioService{indexed, legacy} {
		s.cfg.DayStartHour, s.cfg.DayEndHour = 0, 24
		s.cfg.DayAlertMin = s.cfg.CaseMin
	}
	step("day configuration changed", at.Add(4*time.Hour))
	if &indexed.cases[0] != indexedBase || &legacy.cases[0] != legacyBase {
		t.Fatal("configuration step unexpectedly replaced cases backing array")
	}

	// Simulate the real merge path: it sorts and replaces the cases slice.
	for _, s := range []*ioService{indexed, legacy} {
		s.cases = iowatch.MergeCases(s.cases, []iowatch.Case{alertCase(at.Add(3*time.Hour), 9_000)}, at.Add(-48*time.Hour))
	}
	step("after merge", at.Add(4*time.Hour))
	// The merge inserts a case before mergePendingFreeze and shifts its index.
	// Route it before reload can independently force a rebuild.
	step("after merge shifted pending freeze", at.Add(6*time.Hour))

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
	step("after reload", at.Add(7*time.Hour))
}

// drainRouteTicketJobs snapshots and clears queued jobs so each step can compare
// the externally visible route effects as well as flags and logs.
func drainRouteTicketJobs(s *ioService) []ioTicketJob {
	var jobs []ioTicketJob
	for len(s.tickets.queue) > 0 {
		jobs = append(jobs, <-s.tickets.queue)
	}
	return jobs
}

func TestRouteCandidatesUpdatedAtAppendSites(t *testing.T) {
	at := time.Date(2026, 12, 9, 12, 0, 0, 0, time.Local)
	t.Run("closed machine case", func(t *testing.T) {
		a, _ := testIOApp(t)
		s := testIOService(t, a)
		cfg := iowatch.Default()
		cfg.Mode, cfg.Lead = iowatch.ModeLog, "lead"
		cfg.CaseMin = cfg.AlertMin * 1000
		s.cfg = cfg
		s.setRoute(cfg)
		s.routeCandidates.sync(s)

		s.closed(alertCase(at, 12_000))
		if s.routeCandidates.indexed != len(s.cases) || !reflect.DeepEqual(s.routeCandidates.machines, []int{0}) {
			t.Fatalf("closed did not immediately index appended machine case: indexed=%d candidates=%v", s.routeCandidates.indexed, s.routeCandidates.machines)
		}
	})
	t.Run("new user freeze", func(t *testing.T) {
		a, _ := testIOApp(t)
		s := testIOService(t, a)
		cfg := iowatch.Default()
		cfg.Mode, cfg.Lead = iowatch.ModeLog, "lead"
		s.cfg = cfg
		s.setRoute(cfg)
		s.routeCandidates.sync(s)

		if !s.acceptUserFreezeAt(iowatch.UserFreezeSource{Kind: "kwin", At: at}, newInputObserver(), at.Add(time.Second)) {
			t.Fatal("acceptUserFreezeAt rejected test freeze")
		}
		if s.routeCandidates.indexed != len(s.cases) || !reflect.DeepEqual(s.routeCandidates.users, []int{0}) {
			t.Fatalf("acceptUserFreezeAt did not immediately index appended user freeze: indexed=%d candidates=%v", s.routeCandidates.indexed, s.routeCandidates.users)
		}
	})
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
