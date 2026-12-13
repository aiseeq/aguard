package main

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/iowatch"
	"github.com/aiseeq/aguard/internal/policy"
)

func reviewExample(t *testing.T) (*ioService, *bytes.Buffer, time.Time) {
	t.Helper()
	a, buf := testIOApp(t)
	a.log = slog.New(slog.NewTextHandler(buf, nil))
	s := testIOService(t, a)
	s.cfg = iowatch.Default()
	s.cfg.Mode = iowatch.ModeLog
	s.cfg.DayStartHour, s.cfg.DayEndHour = 0, 24
	s.cfg.DayAlertMin = policy.Duration(20 * time.Second)
	s.rec = iowatch.NewRecorder(s.cfg)
	s.setRoute(s.cfg)
	return s, buf, time.Now().Truncate(time.Second)
}

func reviewFreeze(at time.Time) iowatch.Case {
	return iowatch.Case{Start: at, End: at, UserFreeze: &iowatch.UserFreeze{Routed: true, SnapshotComplete: true, Sources: []iowatch.UserFreezeSource{{At: at, Kind: "kwin"}}}}
}

func reviewMachine(at time.Time) iowatch.Case {
	return iowatch.Case{Start: at, End: at.Add(11 * time.Second), DurMS: 11000}
}

func reviewArchive(t *testing.T, s *ioService, now time.Time) {
	t.Helper()
	apply, err := s.saveCaseHistory(now)()
	if err != nil {
		t.Fatal(err)
	}
	apply()
}

func reviewUpdate(t *testing.T, s *ioService) {
	t.Helper()
	select {
	case f := <-s.extra:
		f()
	case <-time.After(3 * time.Second):
		t.Fatal("no history update")
	}
}

func TestReviewOwner(t *testing.T) {
	for _, name := range []string{"edge", "archive", "order", "order-early-step"} {
		t.Run(name, func(t *testing.T) {
			s, buf, now := reviewExample(t)
			cut := ioCaseCutoff(s.cfg, now)
			liveNamed(t, s.a, "owner")
			s.cfg.Lead = "lead"
			s.cfg.Owners = map[string]string{"job.service": "owner"}
			s.setRoute(s.cfg)
			ownerMachine := func(at time.Time) iowatch.Case {
				m := reviewMachine(at)
				m.Culprits = &iowatch.Culprit{Main: "/system.slice/job.service", MainWrite: 10 << 20}
				return m
			}
			wantLetters, wantTickets := 2, 0
			if strings.HasPrefix(name, "order") {
				s.cases = []iowatch.Case{ownerMachine(cut.Add(-time.Hour)), ownerMachine(now.Add(-time.Minute))}
			} else {
				wantLetters, wantTickets = 0, 1
				at := cut.Add(-time.Second)
				if name == "archive" {
					at = cut.Add(-time.Hour)
				}
				m := ownerMachine(at.Add(2 * time.Second))
				u := reviewFreeze(at)
				u.UserFreeze.Routed = false
				u.UserFreeze.Overlaps = []time.Time{m.Start}
				s.cases = []iowatch.Case{u, m}
				s.routeReadyUserFreezes(at.Add(21 * time.Second))
				s.routeReadyMachineCases(at.Add(time.Minute))
				s.letters.Wait()
				if len(s.cases[0].UserFreeze.RoutedWith) != 1 || len(s.tickets.queue) != 1 {
					t.Fatal("user event not attributed")
				}
			}
			reviewArchive(t, s, now)
			cfg := s.cfg
			cfg.DayAlertMin = cfg.AlertMin
			s.reconfigure(s.gen, cfg, nil)
			if name == "order-early-step" || name == "edge" {
				s.step(iowatch.Step{At: now})
				s.letters.Wait()
				if strings.Contains(buf.String(), "to=owner") {
					t.Fatal("routed tail before archive arrived")
				}
			}
			reviewUpdate(t, s)
			s.step(iowatch.Step{At: now.Add(time.Second)})
			s.letters.Wait()
			if n := strings.Count(buf.String(), "to=owner"); n != wantLetters || s.route.Pending() != 0 || len(s.tickets.queue) != wantTickets {
				t.Fatalf("letters=%d pending=%d tickets=%d: %s", n, s.route.Pending(), len(s.tickets.queue), buf.String())
			}
			if acts := s.route.Tick(now.Add(time.Hour)); len(acts) != 0 {
				t.Fatalf("delayed actions: %v", acts)
			}
			got := historyAnswer(t, iowatch.Answer{CasesSource: s.caseHistory(now, time.Time{}).source}).Cases
			if len(got) != 2 || !got[1].AlertRouted || got[0].UserFreeze == nil && !got[0].AlertRouted {
				t.Fatalf("routing state: %+v", got)
			}
		})
	}
}

func TestReviewKwin(t *testing.T) {
	s, _, now := reviewExample(t)
	cut := ioCaseCutoff(s.cfg, now)
	u, v := reviewFreeze(cut.Add(-8*time.Second)), reviewFreeze(cut.Add(8*time.Second))
	s.cases = []iowatch.Case{reviewMachine(cut.Add(-30 * time.Second)), u, v}
	reviewArchive(t, s, now)
	done := make(chan bool, 1)
	go func() {
		done <- s.journalLine(t.Context(), "cursor", &iowatch.UserFreezeSource{At: cut, Kind: "kwin"}, newInputObserver())
	}()
	for range 2 {
		reviewUpdate(t, s)
	}
	if <-done {
		t.Fatal("cursor advanced before save")
	}
	s.saveStop(now)
	cs, err := iowatch.LoadCases(s.path)
	if err != nil {
		t.Fatal(err)
	}
	if len(cs) != 3 || !cs[1].Start.Equal(u.Start) || !cs[1].End.Equal(cut) || !cs[2].Start.Equal(v.Start) || !cs[2].End.Equal(v.End) || len(cs[1].UserFreeze.Sources) != 2 || len(cs[2].UserFreeze.Sources) != 1 {
		t.Fatalf("wrong episode: %+v", cs)
	}
}

func TestReviewSameStart(t *testing.T) {
	for _, order := range []string{"old-first", "recent-first"} {
		t.Run(order, func(t *testing.T) {
			s, _, now := reviewExample(t)
			cut := ioCaseCutoff(s.cfg, now)
			a := reviewMachine(cut.Add(-15 * time.Second))
			b := a
			b.End, b.DurMS = cut, 15000
			if order == "recent-first" {
				a, b = b, a
			}
			if err := iowatch.SaveCases(s.path, []iowatch.Case{a, b}); err != nil {
				t.Fatal(err)
			}
			if err := s.loadCases(now); err != nil {
				t.Fatal(err)
			}
			s.saveStop(now)
			cs, err := iowatch.LoadCases(s.path)
			if err != nil || len(cs) != 1 || !cs[0].End.Equal(a.End) {
				t.Fatalf("first version lost: %+v %v", cs, err)
			}
		})
	}
}

// The sampler may install an hourly snapshot while the old inode is being
// decoded. Both generations here have the same length.
func TestIOHistoryDayRouteSnapshot(t *testing.T) {
	s, _, now := reviewExample(t)
	at := ioCaseCutoff(s.cfg, now).Add(-time.Hour)
	s.cases = []iowatch.Case{alertCase(at, 11000)}
	reviewArchive(t, s, now)
	cfg := s.cfg
	cfg.DayAlertMin = cfg.AlertMin
	s.reconfigure(s.gen, cfg, nil)
	reviewArchive(t, s, now)
	reviewUpdate(t, s)
	s.step(iowatch.Step{At: now})
	if s.dayRead == nil {
		t.Fatal("used outdated snapshot")
	}
	reviewUpdate(t, s)
	s.step(iowatch.Step{At: now.Add(time.Second)})
	s.letters.Wait()
	if s.dayRead != nil || len(s.cases) != 0 || len(s.caseArchive.rows) != 1 {
		t.Fatal("did not release replay")
	}
	reviewArchive(t, s, now)
	saved, err := iowatch.LoadCases(s.path)
	if err != nil || len(saved) != 1 || !saved[0].AlertRouted || !saved[0].OwnerOffline {
		t.Fatalf("lost routing decision: %v %+v", err, saved)
	}
}
