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

func TestRevDoubleGap(t *testing.T) {
	for _, persist := range []bool{true, false} {
		t.Run(fmt.Sprint(persist), func(t *testing.T) {
			at := time.Now().Truncate(time.Second).Add(-30 * time.Second)
			s, _ := freezeReportService(t, at)
			sec := func(i int) time.Time { return at.Add(time.Duration(i) * time.Second) }
			tr := evictors.NewTracker(0, 0)
			g := []evictors.Group{{Path: "/worker"}, {Path: "/browser"}}
			s.rec.Step(iowatch.Step{At: sec(-50)})
			sample := func(i, n int, pages int64) {
				s.evictors.Add(tr.Sample(sec(i), g[:n]))
				st := iowatch.Step{At: sec(i)}
				if pages != 0 {
					st.Cgroups = []iowatch.Cgroup{{Path: "/browser", SwapIn: pages}}
				}
				s.rec.Detail(st)
			}
			sample(-29, 2, 512)
			sample(-25, 1, 0)
			sample(-22, 2, 0)
			g[0].Anon, g[1].Swap = 8<<20, 8<<20
			sample(-10, 2, 0)
			sample(0, 2, 10)
			if persist {
				if err := s.saveEvictorsStop(sec(10)); err != nil {
					t.Fatal(err)
				}
			}
			s.refreshUserFreezeSnapshots(sec(21))
			c := &s.cases[0]
			if len(c.UserFreeze.Evictors) != 1 || len(c.UserFreeze.Evictors[0].Victims) != 1 {
				t.Fatal("expected new instance")
			}
			sample(23, 1, 0)
			if !s.acceptUserFreezeAt(iowatch.UserFreezeSource{Kind: "kwin", At: sec(-10)}, newInputObserver(), sec(24)) {
				t.Fatal("kwin rejected")
			}
			s.refreshUserFreezeSnapshots(sec(25))
			var b bytes.Buffer
			writeUserFreezeCase(&b, c)
			if c.UserFreeze.Evidence.SwapInPaths["/browser"] != 522 || len(c.UserFreeze.Evictors[0].Victims) != 0 {
				t.Errorf("gap at -25 in (-30,20], 522 mixed pages must have no pair: %s", b.String())
			}
		})
	}
}

func TestRevStopGap(t *testing.T) {
	for _, stop := range []int{10, 25} {
		for _, fail := range []bool{false, true} {
			t.Run(fmt.Sprintf("stop=%d/fail=%t", stop, fail), func(t *testing.T) {
				at := time.Now().Truncate(time.Second).Add(-30 * time.Second)
				sec := func(i int) time.Time { return at.Add(time.Duration(i) * time.Second) }
				s, log := freezeReportService(t, at)
				sample := freezeVictims(s, at)
				if err := s.saveEvictorsStop(sec(-60)); err != nil {
					t.Fatal(err)
				}
				if stop == 10 {
					sample(-15, false)
					sample(-10, true)
				} else {
					s.rec.Detail(iowatch.Step{At: sec(0), Cgroups: []iowatch.Cgroup{{Path: "/other", SwapIn: 10}}})
					s.routeReadyUserFreezes(sec(20))
					s.letters.Wait()
					s.refreshUserFreezeSnapshots(sec(21))
					sample(22, false)
					sample(24, true)
				}
				if fail {
					s.evictorWriter = func(string, *evictors.Aggregate) error { return errors.New("failed gap write") }
				}
				s.saveStop(sec(stop))
				if strings.Contains(log.String(), "failed gap write") != fail {
					t.Fatal(log.String())
				}
				s = testIOService(t, s.a)
				s.load()
				s.rec = iowatch.NewRecorder(s.cfg)
				tr := evictors.NewTracker(0, 0)
				for i := 1; i <= 2; i++ {
					s.evictors.Add(tr.Sample(sec(stop+i), []evictors.Group{{Path: "/worker"}, {Path: "/other"}, {Path: "/browser"}}))
				}
				s.rec.Detail(iowatch.Step{At: sec(stop + 2), Cgroups: []iowatch.Cgroup{{Path: "/browser", SwapIn: 512}}})
				if stop > 20 && !s.acceptUserFreezeAt(iowatch.UserFreezeSource{Kind: "kwin", At: sec(8)}, newInputObserver(), sec(28)) {
					t.Fatal("kwin rejected")
				}
				s.refreshUserFreezeSnapshots(sec(29))
				c := &s.cases[0]
				var b bytes.Buffer
				writeUserFreezeCase(&b, c)
				if stop == 25 && !strings.Contains(b.String(), "swap-in /other, совпало 8.0 МиБ") {
					t.Errorf("lost unaffected victim: %s", b.String())
				}
				if c.UserFreeze.Evidence.SwapInPaths["/browser"] != 512 || strings.Contains(b.String(), "swap-in /browser, совпало 8.0 МиБ") {
					t.Errorf("new pages linked to old instance: %s", b.String())
				}
			})
		}
	}
}

// A periodic cases file can be newer than the last evictors file. A gap
// beyond the closed window must only break the pair when KWin reaches it.
func TestFreezePeriodicGap(t *testing.T) {
	at := time.Now().Truncate(time.Second).Add(-30 * time.Second)
	s, _ := freezeReportService(t, at)
	sample := freezeVictims(s, at)
	if err := s.saveEvictorsStop(at); err != nil {
		t.Fatal(err)
	}
	s.rec.Detail(iowatch.Step{At: at, Cgroups: []iowatch.Cgroup{{Path: "/browser", SwapIn: 512}}})
	s.refreshUserFreezeSnapshots(at.Add(21 * time.Second))
	sample(22, false)
	sample(24, true)
	s.kwinCursor = "after-freeze"
	s.save()
	select {
	case saved := <-s.extra:
		saved()
	case <-time.After(10 * time.Second):
		t.Fatal("cases not saved")
	}
	s.saveMu.Lock()
	s.saveMu.Unlock()
	s = testIOService(t, s.a)
	s.load()
	c := &s.cases[0]
	for _, step := range []struct {
		offset time.Duration
		pairs  int
	}{{2*time.Second - time.Nanosecond, 1}, {2 * time.Second, 0}} {
		s.extendUserFreeze(c, at.Add(step.offset))
		uf := c.UserFreeze
		if len(uf.Evictors) != 1 || len(uf.Evictors[0].Victims) != step.pairs || uf.Evidence.SwapInPaths["/browser"] != 512 {
			t.Fatalf("end offset %v: %+v", step.offset, uf.Evictors)
		}
	}
}
