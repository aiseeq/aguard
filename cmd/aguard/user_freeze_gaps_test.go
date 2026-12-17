package main

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/aiseeq/aguard/internal/evictors"
	"github.com/aiseeq/aguard/internal/ioroute"
	"github.com/aiseeq/aguard/internal/iowatch"
)

func freezeReportService(t *testing.T, at time.Time) (*ioService, *bytes.Buffer) {
	a, _ := testIOApp(t)
	var log bytes.Buffer
	a.log = slog.New(slog.NewTextHandler(&log, nil))
	s := testIOService(t, a)
	s.cfg = iowatch.Default()
	s.cfg.Mode, s.cfg.Lead = iowatch.ModeLog, "lead"
	s.setRoute(s.cfg)
	s.rec = iowatch.NewRecorder(s.cfg)
	s.cases = []iowatch.Case{{Start: at, End: at, UserFreeze: &iowatch.UserFreeze{}}}
	return s, &log
}

func TestUserFreezePartialKwin(t *testing.T) {
	for _, restart := range []bool{true, false} {
		t.Run(fmt.Sprintf("restart=%t", restart), func(t *testing.T) {
			at := time.Now().Truncate(time.Second).Add(-30 * time.Second)
			s, log := freezeReportService(t, at)
			detail := func(sec int, name string, pages, faults int64) {
				when := at.Add(time.Duration(sec) * time.Second)
				s.series.Add(iowatch.MachineSecond{At: when, SwapIn: pages, SwapOut: new(int64(7))})
				s.detail(iowatch.Step{At: when, Cgroups: []iowatch.Cgroup{{Path: "/" + name, SwapIn: pages, SwapOut: 7}}, Processes: []iowatch.Process{{PID: map[string]int{"chrome": 42, "tail": 43}[name], Comm: name, Majflt: faults}}})
			}
			detail(0, "chrome", 300, 11)
			detail(10, "chrome", 5, 1) // still in the ring at +305
			s.routeReadyUserFreezes(at.Add(20 * time.Second))
			s.letters.Wait()
			observed := at.Add(305 * time.Second)
			if restart {
				s.saveStop(at.Add(20 * time.Second))
				s = testIOService(t, s.a)
				s.load()
				s.rec = iowatch.NewRecorder(s.cfg)
				observed = at.Add(27 * time.Second)
			}
			s.refreshUserFreezeSnapshots(at.Add(21 * time.Second))
			detail(26, "tail", 22, 2)
			if !restart {
				s.rec.Detail(iowatch.Step{At: observed})
			}
			if !s.acceptUserFreezeAt(iowatch.UserFreezeSource{Kind: "kwin", At: at.Add(8 * time.Second)}, newInputObserver(), observed) {
				t.Fatal("late KWin rejected")
			}
			s.refreshUserFreezeSnapshots(observed.Add(2 * time.Second))
			uf := s.cases[0].UserFreeze
			var report bytes.Buffer
			writeUserFreezeCase(&report, &s.cases[0])
			if !uf.SnapshotComplete || !uf.Routed || s.route.Pending() != 0 || strings.Count(log.String(), "to=lead") != 1 || len(uf.Machine) != 3 || uf.Evidence.SwapInPaths["/chrome"] != 305 || uf.Evidence.SwapInPaths["/tail"] != 22 {
				t.Errorf("partial snapshot: %+v, seconds=%d\n%s", uf.Evidence, len(uf.Machine), report.String())
			}
			for _, want := range []string{"chrome: 305 стр", "chrome: 14 стр", "chrome(42): 12", "tail: 22 стр", "tail(43): 2", "неполное окно"} {
				if !strings.Contains(report.String(), want) {
					t.Fatalf("missing %q: %s", want, report.String())
				}
			}
		})
	}
}

func TestUserFreezeStaleEvictorFile(t *testing.T) {
	at := time.Now().Truncate(time.Second).Add(-21 * time.Second)
	s, log := freezeReportService(t, at)
	add := func(path string, when time.Time) {
		s.evictors.Add(&evictors.Interval{At: when, Changes: []evictors.Change{{Path: path, Anon: 8 << 20, OtherSwap: 8 << 20, Candidate: true}}})
	}
	add("/older", at.Add(-time.Minute))
	if err := s.saveEvictorsStop(at); err != nil {
		t.Fatal(err)
	}
	add("/newer", at)
	s.evictorWriter = func(string, *evictors.Aggregate) error { return errors.New("test write error") }
	s.routeReadyUserFreezes(at.Add(20 * time.Second))
	s.letters.Wait()
	s.saveStop(at.Add(20 * time.Second))
	r := testIOService(t, s.a)
	r.load()
	uf := r.cases[0].UserFreeze
	if len(uf.Evictors) != 2 || !strings.Contains(log.String(), "test write error") || r.evictorLoadError != "" {
		t.Fatalf("before refresh: %+v %s", uf, log.String())
	}
	r.refreshUserFreezeSnapshots(at.Add(21 * time.Second))
	if len(uf.Evictors) != 2 || uf.Evictors[0].Cgroup != "/newer" || uf.Evictors[1].Cgroup != "/older" || uf.Evictors[1].Matched != 8<<20 {
		t.Fatalf("stale file replaced saved ranking: %+v", uf.Evictors)
	}
}

func TestUserFreezeDeliveredAfterTimer(t *testing.T) {
	at := time.Now().Truncate(time.Second)
	s, log := freezeReportService(t, at)
	s.detail(iowatch.Step{At: at, Cgroups: []iowatch.Cgroup{{Path: "/first", SwapIn: 50}}})
	end := at.Add(20 * time.Second)
	s.routeReadyUserFreezes(end)
	s.letters.Wait()
	s.refreshUserFreezeSnapshots(end.Add(time.Millisecond))
	s.detail(iowatch.Step{At: end, Cgroups: []iowatch.Cgroup{{Path: "/last", SwapIn: 22}}})
	s.detail(iowatch.Step{At: end.Add(time.Nanosecond), Cgroups: []iowatch.Cgroup{{Path: "/last", SwapIn: 100}}})
	s.refreshUserFreezeSnapshots(end.Add(2 * time.Second))
	uf := s.cases[0].UserFreeze
	if !uf.SnapshotComplete || uf.Evidence.SwapInPaths["/first"] != 50 || uf.Evidence.SwapInPaths["/last"] != 22 || strings.Count(log.String(), "to=lead") != 1 || !strings.Contains(log.String(), "first: 50") || strings.Contains(log.String(), "last: 22") {
		t.Fatalf("final evidence: %+v, letter: %s", uf.Evidence, log.String())
	}
}

func TestUserFreezeCompactDiagnostics(t *testing.T) {
	at := time.Now()
	uf := &iowatch.UserFreeze{EvictorLoadError: "bad file", EvictorTimesMissing: true, Evictors: []iowatch.UserFreezeEvictor{{Cgroup: "/untimed"}, {Cgroup: "/timed", At: at}}}
	text := compactFreezeText("freeze", &iowatch.Case{UserFreeze: uf}, 380)
	for _, want := range []string{"ошибка загрузки", "без времени", "связь не доказана", "/timed", at.Format("02.01 15:04:05")} {
		if !strings.Contains(strings.ToLower(text), want) || strings.Contains(text, "/untimed") {
			t.Fatalf("missing %q or untimed candidate: %s", want, text)
		}
	}
}

func TestUserFreezeNewestAfterOverflow(t *testing.T) {
	s := ioService{}
	act := ioroute.Action{Kind: ioroute.Letter, To: "lead", Why: ioroute.WhyAfter}
	start := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	for i := range 500 {
		act.Cases = append(act.Cases, ioroute.Case{Start: start.Add(time.Duration(i) * time.Minute), UserFreeze: true})
	}
	text := s.shortLeadLetter(act, nil, nil)
	if strings.Contains(text, "12.12 10:00:00") || !strings.Contains(text, "12.12 18:19:00") || jsonTextSize(text) > ioLetterMax {
		t.Fatalf("wrong cases at overflow: %s", text)
	}
}

func TestUserFreezeMovedEndDropsExpiredCandidate(t *testing.T) {
	at := time.Now()
	s, _ := freezeReportService(t, at)
	s.evictors.Add(&evictors.Interval{At: at.Add(-24 * time.Hour), Changes: []evictors.Change{{Path: "/expired", Anon: 8 << 20, OtherSwap: 8 << 20, Candidate: true}}})
	s.refreshUserFreezeSnapshots(at.Add(21 * time.Second))
	c := &s.cases[0]
	if len(c.UserFreeze.Evictors) != 1 {
		t.Fatal("no boundary candidate")
	}
	s.extendUserFreeze(c, at.Add(time.Second))
	if len(c.UserFreeze.Evictors) != 0 {
		t.Fatal("expired candidate retained when the next ranking is empty")
	}
}

func TestUserFreezeCompactAfterPause(t *testing.T) {
	checkCompactAfterPause(t, 15, "agent-project", false, "chrome")
}

func TestProbeCompact(t *testing.T) {
	checkCompactAfterPause(t, 20, "agent-aguard-freeze-report-gaps-1214", false, "chrome")
}

func TestCompactCandidateNameSuffix(t *testing.T) {
	const suffix = "группа-42.scope"
	path := "/agents.slice/" + strings.Repeat("длинное-имя", 10) + `\x2d` + suffix
	uf := &iowatch.UserFreeze{Evictors: []iowatch.UserFreezeEvictor{{Cgroup: path, At: time.Now()}}}
	for _, budget := range []int{len("…") + len(suffix), 32, 64} {
		limit := jsonTextSize("freeze\n  Кандидат (связь не доказана): ") + budget
		got := compactFreezeText("freeze", &iowatch.Case{UserFreeze: uf}, limit)
		if !strings.HasSuffix(got, suffix) || !utf8.ValidString(got) || jsonTextSize(got) > limit {
			t.Fatalf("text %q does not fit %d bytes with its identifying suffix", got, limit)
		}
	}
}

func TestFreezeCompactWarnings(t *testing.T) {
	const prefix = "agent-aguard-freeze-report-gaps-1214"
	for _, count := range []int{20, 21} {
		for _, victim := range []string{"chrome", "plasmashell", "org.kde.plasmashell", "org.chromium.Chromium", prefix, strings.Repeat("я", 24)} {
			t.Run(fmt.Sprintf("%d/%s", count, victim), func(t *testing.T) {
				checkCompactAfterPause(t, count, prefix, true, victim)
			})
		}
	}
}

func checkCompactAfterPause(t *testing.T, count int, prefix string, partial bool, victim string) {
	t.Helper()
	at := time.Date(2026, 12, 12, 19, 56, 8, 0, time.Local)
	s, _ := freezeReportService(t, at)
	s.cases = nil
	route := func(when time.Time, uf *iowatch.UserFreeze) []ioroute.Action {
		c := iowatch.Case{Start: when, End: when, UserFreeze: uf}
		s.cases = append(s.cases, c)
		return s.route.Route(userFreezeCase(&c, "", nil, -1), nil)
	}
	route(at, &iowatch.UserFreeze{})
	swapOut := int64(7)
	if partial {
		swapOut = 512
	}
	name := func(i int) string {
		if partial {
			return fmt.Sprintf("-%d.scope", (i+1)*10000)
		}
		return fmt.Sprintf("-%02d.scope", i)
	}
	for i := range count {
		when := at.Add(time.Duration(60-count+i) * time.Minute)
		path := "/user.slice/user-1000.slice/user@1000.service/agents.slice/" + prefix + name(i)
		uf := &iowatch.UserFreeze{SnapshotComplete: true, Evictors: []iowatch.UserFreezeEvictor{{Cgroup: path, At: at, Matched: 8 << 20}},
			Evidence: &iowatch.UserFreezeEvidence{From: when.Add(-20 * time.Second), To: when.Add(20 * time.Second), CgroupSwapIn: []iowatch.Ranked{{Name: victim, Value: 300}}, ProcessMajflt: []iowatch.Ranked{{Name: "chrome(42)", Value: 11}}},
			Machine:  []iowatch.MachineSecond{{At: when, SwapIn: 300, SwapOut: new(swapOut)}}}
		if i == 2 {
			uf.EvictorLoadError = "failed to read evictors"
		}
		if i < 2 {
			uf.EvictorTimesMissing = true
			uf.Evidence.Partial = partial
		}
		if len(route(when, uf)) != 0 {
			t.Fatal("letter before pause expired")
		}
	}
	acts := s.route.Tick(at.Add(time.Hour))
	if len(acts) != 1 || acts[0].To != "lead" || acts[0].Why != ioroute.WhyAfter {
		t.Fatalf("actions after pause: %+v", acts)
	}
	msg := s.formatRouteLetter(acts[0], nil)
	for _, part := range []string{"ошибка загрузки", "без времени"} {
		if !strings.Contains(strings.ToLower(msg), part) {
			t.Errorf("missing %q", part)
		}
	}
	if strings.Count(msg, fmt.Sprintf("своп in/out 300/%d стр", swapOut)) != count || jsonTextSize(msg) > ioLetterMax {
		t.Fatalf("incomplete compact letter (%d): %s", jsonTextSize(msg), msg)
	}
	found := 0
	for i := range count {
		want := name(i)
		if !partial {
			want = prefix + want
		}
		if strings.Contains(msg, want) {
			found++
		}
	}
	t.Logf("%d/%d candidates, %d bytes", found, count, jsonTextSize(msg))
	if found != count {
		t.Fatalf("missing candidate in compact letter: %s", truncateJSON(msg, 600))
	}
	if partial {
		for part, want := range map[string]int{
			"неполное окно": 2, "без времени": 2, "связь не доказана": count,
			"swap-in " + victim + " 300 стр": count, "8.0 МиБ, " + at.Format("02.01 15:04:05"): count,
		} {
			if got := strings.Count(msg, part); got != want {
				t.Errorf("%q appears %d times, want %d", part, got, want)
			}
		}
	}
}

// KWin moves the start back by 8 s. The old first sample at -19 s is
// still in the ring at +279 s, but the added spike at -27 s is gone.
func TestProbeEarlier(t *testing.T) {
	for _, tc := range []struct {
		delay   int
		pages   int64
		partial bool
	}{{27, 348, false}, {272, 348, false}, {279, 42, true}, {285, 40, true}} {
		t.Run(fmt.Sprint(tc.delay), func(t *testing.T) {
			at := time.Now().Truncate(time.Second)
			s, _ := freezeReportService(t, at)
			for sec := -28; sec <= 20; sec++ {
				when := at.Add(time.Duration(sec) * time.Second)
				n := int64(1)
				if sec == -28 {
					n = 0 // the detail interval excludes its left boundary
				}
				if sec == -27 {
					n += 300
				}
				s.rec.Detail(iowatch.Step{At: when, Cgroups: []iowatch.Cgroup{{Path: "/chrome", SwapIn: n}}})
				s.series.Add(iowatch.MachineSecond{At: when, SwapIn: n})
			}
			s.refreshUserFreezeSnapshots(at.Add(21 * time.Second))
			observed := at.Add(time.Duration(tc.delay) * time.Second)
			s.rec.Step(iowatch.Step{At: observed})
			if !s.acceptUserFreezeAt(iowatch.UserFreezeSource{Kind: "kwin", At: at.Add(-8 * time.Second)}, newInputObserver(), observed) {
				t.Fatal("KWin rejected")
			}
			s.refreshUserFreezeSnapshots(observed.Add(time.Second))
			c := &s.cases[0]
			var report bytes.Buffer
			writeUserFreezeCase(&report, c)
			var total int64
			for _, row := range c.UserFreeze.Machine {
				total += row.SwapIn
			}
			e := c.UserFreeze.Evidence
			if total != 348 || e.SwapInPaths["/chrome"] != tc.pages || e.Partial != tc.partial ||
				strings.Contains(report.String(), "неполное окно") != tc.partial {
				t.Fatalf("machine=%d, details=%d, partial=%t, want %d/%t", total, e.SwapInPaths["/chrome"], e.Partial, tc.pages, tc.partial)
			}
		})
	}
}

func TestProbeRank(t *testing.T) {
	for _, restart := range []bool{false, true} {
		t.Run(fmt.Sprintf("restart=%t", restart), func(t *testing.T) {
			at := time.Now().Truncate(time.Second)
			s, _ := freezeReportService(t, at)
			groups := []iowatch.Cgroup{{Path: "/chrome", SwapIn: 99}}
			for i := range 15 {
				groups = append(groups, iowatch.Cgroup{Path: fmt.Sprintf("/cg%d", i), SwapIn: 100})
			}
			s.rec.Detail(iowatch.Step{At: at, Cgroups: groups})
			s.refreshUserFreezeSnapshots(at.Add(21 * time.Second))
			e := s.cases[0].UserFreeze.Evidence
			if len(e.CgroupSwapIn) != 15 || e.CgroupSwapIn[14].Value != 100 || e.SwapInPaths["/chrome"] != 99 {
				t.Fatalf("initial ranking: %+v", e)
			}
			if restart {
				if err := iowatch.SaveCases(s.path, s.cases); err != nil {
					t.Fatal(err)
				}
				var err error
				s.cases, err = iowatch.LoadCases(s.path)
				if err != nil {
					t.Fatal(err)
				}
				s.rec = iowatch.NewRecorder(s.cfg)
			}
			s.rec.Detail(iowatch.Step{At: at.Add(26 * time.Second), Cgroups: []iowatch.Cgroup{{Path: "/chrome", SwapIn: 50}}})
			c := &s.cases[0]
			s.extendUserFreeze(c, at.Add(8*time.Second))
			s.refreshUserFreezeSnapshots(at.Add(29 * time.Second))
			var report bytes.Buffer
			writeUserFreezeCase(&report, c)
			e = c.UserFreeze.Evidence
			if e.SwapInPaths["/chrome"] != 149 || len(e.CgroupSwapIn) != 15 ||
				e.CgroupSwapIn[0] != (iowatch.Ranked{Name: "chrome", Value: 149}) || !strings.Contains(report.String(), "chrome: 149 стр") {
				t.Fatalf("paths=%v ranking=%v", e.SwapInPaths, e.CgroupSwapIn)
			}
		})
	}
}

func TestProbeStaleGap(t *testing.T) {
	for _, failWrite := range []bool{false, true} {
		t.Run(fmt.Sprintf("failWrite=%t", failWrite), func(t *testing.T) {
			at := time.Now().Truncate(time.Second).Add(-22 * time.Second)
			s, log := freezeReportService(t, at)
			tr := evictors.NewTracker(0, 0)
			groups := []evictors.Group{{Path: "/worker"}, {Path: "/kept"}, {Path: "/chrome"}}
			s.evictors.Add(tr.Sample(at.Add(-2*time.Minute), groups))
			groups[0].Anon, groups[1].Swap, groups[2].Swap = 8<<20, 8<<20, 8<<20
			s.evictors.Add(tr.Sample(at.Add(-time.Minute), groups))
			if err := s.saveEvictorsStop(at.Add(-time.Minute)); err != nil {
				t.Fatal(err)
			}
			s.evictors.Add(tr.Sample(at.Add(-15*time.Second), groups[:2]))
			s.evictors.Add(tr.Sample(at.Add(-5*time.Second), groups))
			s.rec.Detail(iowatch.Step{At: at, Cgroups: []iowatch.Cgroup{{Path: "/chrome", SwapIn: 512}, {Path: "/kept", SwapIn: 10}}})
			s.routeReadyUserFreezes(at.Add(20 * time.Second))
			s.letters.Wait()
			check := func(stage string, c *iowatch.Case) {
				t.Helper()
				uf := c.UserFreeze
				if uf.Evidence.SwapInPaths["/chrome"] != 512 || len(uf.Evictors) != 1 || uf.Evictors[0].Matched != 8<<20 ||
					len(uf.Evictors[0].Victims) != 1 || uf.Evictors[0].Victims[0].Cgroup != "/kept" {
					t.Fatalf("%s: paths=%v candidates=%+v", stage, uf.Evidence.SwapInPaths, uf.Evictors)
				}
			}
			check("early", &s.cases[0])
			if failWrite {
				s.evictorWriter = func(string, *evictors.Aggregate) error { return errors.New("failed gap write") }
			}
			s.saveStop(at.Add(20 * time.Second))
			if strings.Contains(log.String(), "failed gap write") != failWrite {
				t.Fatal(log.String())
			}
			r := testIOService(t, s.a)
			r.load()
			r.rec = iowatch.NewRecorder(s.cfg)
			r.refreshUserFreezeSnapshots(at.Add(21 * time.Second))
			check("after restart", &r.cases[0])
			r.extendUserFreeze(&r.cases[0], at.Add(8*time.Second))
			check("extended", &r.cases[0])
		})
	}
}
