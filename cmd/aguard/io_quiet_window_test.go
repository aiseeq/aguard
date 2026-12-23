package main

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/config"
	"github.com/aiseeq/aguard/internal/iowatch"
)

func quietIOProbe(t *testing.T, at *time.Time) (*ioService, <-chan string, *bytes.Buffer) {
	t.Helper()
	a, _ := testIOApp(t)
	var log bytes.Buffer
	a.log = slog.New(slog.NewTextHandler(&log, nil))
	if a.quietRuntime == nil {
		a.quietRuntime = &quietRuntime{}
	}
	a.quietRuntime.overload = config.QuietOverload
	a.now = func() time.Time { return *at }
	lead := liveNamed(t, a, "lead")["lead"]
	cfg := iowatch.Default()
	cfg.Mode, cfg.Lead, cfg.SendAuth = iowatch.ModeAlert, "lead", false
	s := testIOService(t, a)
	s.cfg = cfg
	s.setRoute(cfg)
	return s, lead, &log
}

func quietIOFreeze(at time.Time) iowatch.Case {
	return iowatch.Case{Start: at.Add(-3 * time.Second), End: at, DurMS: 3000, UserFreeze: &iowatch.UserFreeze{}}
}

func TestIONightFreezeDoesNotLeakIntoMorning(t *testing.T) {
	at := overloadClock(8, 5)
	s, lead, _ := quietIOProbe(t, &at)
	for _, minute := range []int{5, 55} {
		at = overloadClock(8, minute)
		c := quietIOFreeze(at)
		s.routeUserFreeze(&c)
	}
	s.letters.Wait()
	at = overloadClock(9, 5)
	s.act(s.route.Tick(at))
	s.letters.Wait()
	select {
	case msg := <-lead:
		t.Fatalf("утреннее письмо о ночном фризе: %s", msg)
	default:
	}
	if got := s.route.Pending(); got != 0 {
		t.Fatalf("ночные фризы остались в паузе маршрута: %d", got)
	}
}

func TestIONightFreezeDoesNotPauseDayFreeze(t *testing.T) {
	at := overloadClock(8, 30)
	s, lead, _ := quietIOProbe(t, &at)
	night := quietIOFreeze(at)
	s.routeUserFreeze(&night)
	at = overloadClock(9, 5)
	day := quietIOFreeze(at)
	s.routeUserFreeze(&day)
	s.letters.Wait()
	select {
	case msg := <-lead:
		if !strings.Contains(msg, "фриз пользователя") {
			t.Fatalf("неожиданное дневное письмо: %s", msg)
		}
	default:
		t.Fatal("дневное письмо о фризе 09:05 потеряно за ночным")
	}
	if got := s.route.Pending(); got != 0 {
		t.Fatalf("дневной фриз встал в паузу: %d", got)
	}
}

func TestIONightFreezeEndingBeforeWindowCloseStaysMuted(t *testing.T) {
	end := overloadClock(8, 59).Add(50 * time.Second)
	at := end.Add(userFreezeOverlapWindow)
	s, lead, _ := quietIOProbe(t, &at)
	c := quietIOFreeze(end)
	s.cases = []iowatch.Case{c}
	s.routeCandidates.sync(s)
	s.routeReadyUserFreezes(at)
	s.letters.Wait()
	select {
	case msg := <-lead:
		t.Fatalf("фриз, закончившийся в окне, дал письмо после 09:00: %s", msg)
	default:
	}
}

func TestIONightFreezeDoesNotSeedRouteAfterRestart(t *testing.T) {
	at := overloadClock(9, 1)
	s, lead, _ := quietIOProbe(t, &at)
	night := quietIOFreeze(overloadClock(8, 30))
	night.UserFreeze.Routed = true
	s.cases = []iowatch.Case{night}
	s.seedRoute(s.cfg, at)
	at = overloadClock(9, 5)
	day := quietIOFreeze(at)
	s.routeUserFreeze(&day)
	s.letters.Wait()
	select {
	case msg := <-lead:
		if !strings.Contains(msg, "фриз пользователя") {
			t.Fatalf("неожиданное дневное письмо: %s", msg)
		}
	default:
		t.Fatal("ночной случай при запуске в 09:01 приглушил дневной фриз")
	}
}

func quietIOLetters(s *ioService, lead <-chan string) (got []string) {
	s.letters.Wait()
	for {
		select {
		case msg := <-lead:
			got = append(got, msg)
		default:
			return got
		}
	}
}

// Машинный случай из окна не идёт в маршрут и не заводит паузу дневному: сутки маршрута начинаются в 08:00, раньше
// конца окна.
func TestIONightMachineCaseDoesNotPauseDayCase(t *testing.T) {
	at := overloadClock(8, 31)
	s, lead, _ := quietIOProbe(t, &at)
	s.cfg.DayStartHour = 8
	machine := func(end time.Time) iowatch.Case {
		return iowatch.Case{Start: end.Add(-12 * time.Second), End: end, DurMS: 12000}
	}
	s.cases = []iowatch.Case{machine(overloadClock(8, 30))}
	s.routeReadyMachineCases(at)
	if got := quietIOLetters(s, lead); len(got) != 0 || !s.cases[0].AlertRouted || s.route.Pending() != 0 {
		t.Fatalf("ночной случай: письма %q, разобран %v, в паузе %d", got, s.cases[0].AlertRouted, s.route.Pending())
	}
	at = overloadClock(9, 6)
	s.cases = append(s.cases, machine(overloadClock(9, 5)))
	s.routeReadyMachineCases(at)
	if got := quietIOLetters(s, lead); len(got) != 1 {
		t.Fatalf("дневной случай: писем %d, нужно 1: %q", len(got), got)
	}
}

// Фриз до окна, разобранный уже в окне: письмо лиду остаётся в журнале и утром не всплывает.
func TestIODayFreezeRoutedAtNightStaysInJournal(t *testing.T) {
	at := overloadClock(2, 0).Add(10 * time.Second)
	s, lead, log := quietIOProbe(t, &at)
	s.leadLetters.retryAfter = 20 * time.Millisecond
	c := quietIOFreeze(overloadClock(1, 59).Add(50 * time.Second))
	s.routeUserFreeze(&c)
	s.letters.Wait()
	if !strings.Contains(log.String(), "написал бы") {
		t.Fatalf("случая нет в журнале: %s", log)
	}
	at = overloadClock(9, 0).Add(5 * time.Second)
	time.Sleep(3 * s.leadLetters.retryAfter)
	if got := quietIOLetters(s, lead); len(got) != 0 {
		t.Fatalf("утреннее письмо о фризе 01:59: %q", got)
	}
}

// Письмо о росте ушло днём: ночной перезапуск его утром не повторяет.
func TestIOWeeklyGrowthNotRepeatedAfterNightRestart(t *testing.T) {
	at := overloadClock(1, 0)
	s, lead, _ := quietIOProbe(t, &at)
	s.cfg.WeeklyGrowth = .5
	s.growthPath = t.TempDir() + "/growth"
	s.seedWeeklyGrowth(s.cfg, at)
	s.cases = quietGrowthCases(at)
	s.checkWeeklyGrowth(&s.cases[2], s.cfg, at)
	if got := quietIOLetters(s, lead); len(got) != 1 {
		t.Fatalf("письмо о росте до окна: %q", got)
	}
	at = overloadClock(3, 0)
	s.growthAlertActive = false // новый процесс знает только файл
	s.seedWeeklyGrowth(s.cfg, at)
	at = overloadClock(9, 30)
	s.checkWeeklyGrowth(&s.cases[2], s.cfg, at)
	if got := quietIOLetters(s, lead); len(got) != 0 {
		t.Fatalf("повтор письма о росте: %q", got)
	}
}

func quietGrowthCases(at time.Time) []iowatch.Case {
	var cases []iowatch.Case
	for _, ago := range []time.Duration{8 * 24 * time.Hour, time.Hour, 30 * time.Minute} {
		cases = append(cases, iowatch.Case{Start: at.Add(-ago), End: at.Add(-ago), DurMS: 3000})
	}
	return cases
}

// Рост замечен в окне: письмо ждёт утра, и перезапуск его не теряет — ни ночной, ни сразу после окна.
func TestIONightWeeklyGrowthSurvivesRestart(t *testing.T) {
	for _, restart := range []time.Time{overloadClock(5, 0), overloadClock(9, 1)} {
		t.Run(restart.Format("15:04"), func(t *testing.T) { nightGrowthRestart(t, restart) })
	}
}

func nightGrowthRestart(t *testing.T, restart time.Time) {
	at := overloadClock(4, 0)
	s, lead, _ := quietIOProbe(t, &at)
	s.cfg.WeeklyGrowth = .5
	s.growthPath = t.TempDir() + "/growth"
	s.seedWeeklyGrowth(s.cfg, at) // запуск до роста
	s.cases = quietGrowthCases(at)
	s.checkWeeklyGrowth(&s.cases[2], s.cfg, at)
	if s.growthAlertActive {
		t.Fatal("недельный рост пометился сообщённым в ночном окне")
	}
	at = restart
	s.growthAlertActive = true // новый процесс знает только файл
	s.seedWeeklyGrowth(s.cfg, at)
	if s.growthAlertActive {
		t.Fatal("засев пометил недельный рост сообщённым")
	}
	at = overloadClock(9, 30)
	s.checkWeeklyGrowth(&s.cases[2], s.cfg, at)
	s.letters.Wait()
	select {
	case msg := <-lead:
		if !strings.Contains(msg, "резкий рост машинных фризов") {
			t.Fatalf("неожиданное письмо после окна: %s", msg)
		}
	default:
		t.Fatal("письмо о недельном росте потеряно после перезапуска")
	}
}
