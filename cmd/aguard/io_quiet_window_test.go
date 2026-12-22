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

func TestIONightWeeklyGrowthSurvivesRestart(t *testing.T) {
	at := overloadClock(4, 0)
	s, lead, _ := quietIOProbe(t, &at)
	s.cfg.WeeklyGrowth = .5
	s.growthPath = t.TempDir() + "/growth"
	s.cases = []iowatch.Case{
		{Start: at.Add(-8 * 24 * time.Hour), End: at.Add(-8 * 24 * time.Hour), DurMS: 3000},
		{Start: at.Add(-time.Hour), End: at.Add(-time.Hour), DurMS: 3000},
		{Start: at.Add(-30 * time.Minute), End: at.Add(-30 * time.Minute), DurMS: 3000},
	}
	s.checkWeeklyGrowth(&s.cases[2], s.cfg, at)
	if s.growthAlertActive {
		t.Fatal("недельный рост пометился сообщённым в ночном окне")
	}
	at = overloadClock(5, 0)
	s.seedWeeklyGrowth(s.cfg, at)
	if s.growthAlertActive {
		t.Fatal("засев в окне пометил недельный рост сообщённым")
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
		t.Fatal("письмо о недельном росте потеряно после перезапуска в ночном окне")
	}
}
