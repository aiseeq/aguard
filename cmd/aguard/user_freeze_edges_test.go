package main

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/evictors"
	"github.com/aiseeq/aguard/internal/iowatch"
)

func TestFreezeRestartBeforeFirstSnapshot(t *testing.T) {
	for _, restart := range []bool{false, true} {
		t.Run(fmt.Sprint(restart), func(t *testing.T) {
			at := time.Now().Truncate(time.Second).Add(-30 * time.Second)
			s, log := freezeReportService(t, at)
			s.cases = nil
			s.rec.Step(iowatch.Step{At: at.Add(-20 * time.Second)})
			add := func(sec int, path string, pages int64) {
				when := at.Add(time.Duration(sec) * time.Second)
				s.series.Add(iowatch.MachineSecond{At: when, SwapIn: pages})
				s.rec.Detail(iowatch.Step{At: when, Cgroups: []iowatch.Cgroup{{Path: path, SwapIn: pages}}})
			}
			add(0, "/browser", 300)
			if !s.acceptUserFreezeAt(iowatch.UserFreezeSource{Kind: "psi", At: at}, newInputObserver(), at) {
				t.Fatal("PSI rejected")
			}
			add(9, "/browser", 5)
			if restart {
				s.saveStop(at.Add(10 * time.Second))
				s = testIOService(t, s.a)
				s.load()
				s.rec = iowatch.NewRecorder(s.cfg)
				s.cfg.Mode, s.cfg.Lead = iowatch.ModeLog, "lead"
				s.setRoute(s.cfg)
				if s.cases[0].UserFreeze.Evidence != nil {
					t.Fatal("expected a restart before the first snapshot")
				}
			}
			add(15, "/other", 6)
			s.routeReadyUserFreezes(at.Add(20 * time.Second))
			s.letters.Wait()
			s.refreshUserFreezeSnapshots(at.Add(21 * time.Second))
			add(26, "/other", 22)
			if !s.acceptUserFreezeAt(iowatch.UserFreezeSource{Kind: "kwin", At: at.Add(8 * time.Second)}, newInputObserver(), at.Add(27*time.Second)) {
				t.Fatal("KWin rejected")
			}
			s.refreshUserFreezeSnapshots(at.Add(29 * time.Second))
			c := &s.cases[0]
			var report bytes.Buffer
			writeUserFreezeCase(&report, c)
			var pages int64
			for _, row := range c.UserFreeze.Machine {
				pages += row.SwapIn
			}
			e := c.UserFreeze.Evidence
			wantBrowser := int64(305)
			if restart {
				wantBrowser = 0
			}
			if pages != 333 || e.SwapInPaths["/other"] != 28 || e.SwapInPaths["/browser"] != wantBrowser ||
				e.Partial != restart || strings.Contains(report.String(), "неполное окно") != restart ||
				!strings.Contains(log.String(), "to=lead") || strings.Contains(log.String(), "неполное окно") != restart {
				t.Fatalf("machine=%d details=%v partial=%t letter=%s", pages, e.SwapInPaths, e.Partial, log.String())
			}
		})
	}
}

func freezeVictims(s *ioService, at time.Time) func(int, bool) {
	tr := evictors.NewTracker(0, 0)
	groups := []evictors.Group{{Path: "/worker"}, {Path: "/other"}, {Path: "/browser"}}
	s.evictors.Add(tr.Sample(at.Add(-2*time.Minute), groups))
	groups[0].Anon, groups[1].Swap, groups[2].Swap = 8<<20, 8<<20, 8<<20
	s.evictors.Add(tr.Sample(at.Add(-time.Minute), groups))
	return func(sec int, visible bool) {
		g := groups
		if !visible {
			g = g[:2]
		}
		s.evictors.Add(tr.Sample(at.Add(time.Duration(sec)*time.Second), g))
	}
}

func TestFreezeStaleVictim(t *testing.T) {
	for _, tc := range []struct {
		name                string
		gone, back, pagesAt int
	}{
		{"extension", -15, -10, 25},
		{"before-window", -25, -22, 0},
	} {
		for _, fail := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/fail=%t", tc.name, fail), func(t *testing.T) {
				at := time.Now().Truncate(time.Second).Add(-30 * time.Second)
				s, log := freezeReportService(t, at)
				sample := freezeVictims(s, at)
				if err := s.saveEvictorsStop(at.Add(-time.Minute)); err != nil {
					t.Fatal(err)
				}
				sample(tc.gone, false)
				sample(tc.back, true)
				browser := iowatch.Step{At: at.Add(time.Duration(tc.pagesAt) * time.Second), Cgroups: []iowatch.Cgroup{{Path: "/browser", SwapIn: 512}}}
				if tc.pagesAt == 0 {
					s.rec.Detail(browser)
				}
				s.rec.Detail(iowatch.Step{At: at.Add(time.Second), Cgroups: []iowatch.Cgroup{{Path: "/other", SwapIn: 10}}})
				s.routeReadyUserFreezes(at.Add(20 * time.Second))
				s.letters.Wait()
				check := func(stage string) {
					t.Helper()
					rows := s.cases[0].UserFreeze.Evictors
					if len(rows) != 1 || rows[0].Matched != 8<<20 || len(rows[0].Victims) != 1 || rows[0].Victims[0].Cgroup != "/other" {
						t.Fatalf("%s: %+v", stage, rows)
					}
				}
				check("early")
				if fail {
					s.evictorWriter = func(string, *evictors.Aggregate) error { return errors.New("failed gap write") }
				}
				s.saveStop(at.Add(20 * time.Second))
				if strings.Contains(log.String(), "failed gap write") != fail {
					t.Fatal(log.String())
				}
				s = testIOService(t, s.a)
				s.load()
				s.rec = iowatch.NewRecorder(s.cfg)
				s.refreshUserFreezeSnapshots(at.Add(21 * time.Second))
				check("restart")
				if tc.pagesAt > 0 {
					s.rec.Detail(browser)
				}
				s.extendUserFreeze(&s.cases[0], at.Add(8*time.Second))
				s.refreshUserFreezeSnapshots(at.Add(29 * time.Second))
				check("extended")
				if got := s.cases[0].UserFreeze.Evidence.SwapInPaths["/browser"]; got != 512 {
					t.Fatalf("new instance has %d pages", got)
				}
			})
		}
	}
}

func TestFreezeKWinAfterVictimGone(t *testing.T) {
	at := time.Now().Truncate(time.Second)
	s, _ := freezeReportService(t, at)
	sample := freezeVictims(s, at)
	s.rec.Detail(iowatch.Step{At: at, Cgroups: []iowatch.Cgroup{{Path: "/browser", SwapIn: 512}}})
	s.refreshUserFreezeSnapshots(at.Add(21 * time.Second))
	sample(23, false)
	if !s.acceptUserFreezeAt(iowatch.UserFreezeSource{Kind: "kwin", At: at.Add(-4 * time.Second)}, newInputObserver(), at.Add(24*time.Second)) {
		t.Fatal("KWin rejected")
	}
	s.refreshUserFreezeSnapshots(at.Add(25 * time.Second))
	c := &s.cases[0]
	var report bytes.Buffer
	writeUserFreezeCase(&report, c)
	rows := c.UserFreeze.Evictors
	if len(rows) != 1 || len(rows[0].Victims) != 1 || rows[0].Victims[0].Matched != 8<<20 ||
		!rows[0].Victims[0].At.Equal(at.Add(-time.Minute)) || !strings.Contains(report.String(), "swap-in /browser, совпало 8.0 МиБ") {
		t.Fatalf("lost historical pair: %+v", rows)
	}
}
