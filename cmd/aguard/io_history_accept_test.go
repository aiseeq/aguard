package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/aiseeq/aguard/internal/ioroute"
	"github.com/aiseeq/aguard/internal/iowatch"
	"github.com/aiseeq/aguard/internal/linesock"
	"github.com/aiseeq/aguard/internal/policy"
)

// Без coverage.json последняя секунда ряда задаёт конец простоя для засева.
// Как в LoadSeries, скобка между записями завершает ввод, а оборванное
// значение делает файл битым. Проверяем только решение Tick, без доставки.
func TestTailRoute(t *testing.T) {
	for _, suffix := range []string{"", "]", "}", "{"} {
		t.Run("suffix="+suffix, func(t *testing.T) {
			a, _ := testIOApp(t)
			s := testIOService(t, a)
			now := time.Now().Truncate(time.Second)
			stopped := now.Add(-5 * time.Minute)
			writeIOFile(t, s.seriesPath, fmt.Sprintf("{\"at\":%q}\n%s", stopped.Add(-time.Second).Format(time.RFC3339), suffix))
			var cases []iowatch.Case
			for _, ago := range []time.Duration{61 * time.Minute, 6 * time.Minute} {
				end := now.Add(-ago)
				cases = append(cases, iowatch.Case{Start: end.Add(-3 * time.Second), End: end, DurMS: 3000, UserFreeze: &iowatch.UserFreeze{Routed: true}})
			}
			if err := iowatch.SaveCases(s.path, cases); err != nil {
				t.Fatal(err)
			}
			s.load()
			pending := s.route.Pending()
			actions := s.route.Tick(now)
			if suffix == "{" {
				if s.series.Len() != 0 || pending != 0 || len(actions) != 0 {
					t.Fatal("retained broken series")
				}
				return
			}
			if s.series.Len() != 1 || !s.stoppedAt(now).Equal(stopped) || pending != 1 || len(actions) != 1 || actions[0].Kind != ioroute.Letter {
				t.Fatalf("rows=%d stopped=%s pending=%d actions=%v", s.series.Len(), s.stoppedAt(now), pending, actions)
			}
		})
	}
}

func profileTestService(t *testing.T, ps []iowatch.Profile) *ioService {
	t.Helper()
	a, _ := testIOApp(t)
	writeIOFile(t, a.cfgPath, fmt.Sprintf("[io]\nmode='log'\nsocket=%q\n", filepath.Join(a.home, "s")))
	s := testIOService(t, a)
	if err := iowatch.SaveProfiles(s.profilesPath, ps); err != nil {
		t.Fatal(err)
	}
	s.load()
	s.rec = iowatch.NewRecorder(s.cfg)
	s.rec.Attach(s.series, s.profiles, s.live)
	return s
}

func profileTestHour(t *testing.T, s *ioService, now time.Time) {
	t.Helper()
	_ = s.ctx.Done()
	synctest.Test(t, func(t *testing.T) {
		time.Sleep(now.Sub(time.Now()))
		s.save()
		synctest.Wait()
		for len(s.extra) > 0 {
			(<-s.extra)()
		}
	})
}

func profileTestRequest(t *testing.T, s *ioService) iowatch.Answer {
	t.Helper()
	result := make(chan any, 1)
	go func() { result <- s.answer([]byte(`{"v":1,"q":"profiles"}`)) }()
	select {
	case f := <-s.extra:
		f()
	case <-time.After(3 * time.Second):
		t.Fatal("profile request timeout")
	}
	return (<-result).(iowatch.Answer)
}

func checkProfileNames(t *testing.T, ps []iowatch.Profile, want ...string) {
	t.Helper()
	var got []string
	for i := range ps {
		got = append(got, ps[i].Name)
	}
	if !slices.Equal(got, want) {
		t.Errorf("profiles %q, want %q", got, want)
	}
}

func checkProfileFile(t *testing.T, path string, want ...string) {
	t.Helper()
	ps, err := iowatch.LoadProfiles(path, time.Time{})
	if err != nil {
		t.Error(err)
		return
	}
	checkProfileNames(t, ps, want...)
}

func TestEdges(t *testing.T) {
	t.Run("out-of-order", func(t *testing.T) {
		now := time.Now().Truncate(time.Second)
		ps := []iowatch.Profile{{Name: "late", End: now.Add(-time.Minute)}, {Name: "early", End: now.Add(-2 * time.Hour)}}
		s := profileTestService(t, ps)
		checkProfileNames(t, historyAnswer(t, profileTestRequest(t, s)).Profiles, "late", "early")
		profileTestHour(t, s, now)
		var want bytes.Buffer
		for i := range ps {
			if err := json.NewEncoder(&want).Encode(&ps[i]); err != nil {
				t.Fatal(err)
			}
		}
		got, err := os.ReadFile(s.profilesPath)
		if err != nil || !bytes.Equal(got, want.Bytes()) {
			t.Errorf("hourly copy changed order: %s %v", got, err)
		}
		cfg := s.cfg
		cfg.ProfilesKeep = policy.Duration(time.Hour)
		s.reconfigure(s.gen, cfg, nil)
		s.saveStop(now)
		checkProfileFile(t, s.profilesPath, "late", "early")
		// Только первое завершение сортирует и открывает просроченную строку для обрезки.
		finishTestProfile(s, now)
		checkProfileNames(t, historyAnswer(t, profileTestRequest(t, s)).Profiles, "late", "new.service")
	})
}

func finishTestProfile(s *ioService, now time.Time) {
	const path = "/system.slice/new.service"
	s.rec.Detail(iowatch.Step{At: now.Add(-time.Minute), Cgroups: []iowatch.Cgroup{{Path: path, WriteBytes: 25 << 20}}})
	s.endProfiles(map[string]string{path: "agent"}, now)
}

func damageProfiles(t *testing.T, s *ioService, mode string) {
	t.Helper()
	path := s.profilesPath
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	switch mode {
	case "invalid":
		raw[len(raw)-2] = '!'
	case "short":
		raw = raw[:len(raw)-3]
	case "append":
		raw = append(raw, '{')
	case "valid":
		raw = bytes.Replace(raw, []byte(`"name":"B"`), []byte(`"name":"X"`), 1)
	case "atomic":
		writeIOFile(t, path+".tmp", string(raw[:len(raw)-3]))
		if err := os.Rename(path+".tmp", path); err != nil {
			t.Fatal(err)
		}
		return
	default:
		t.Fatal(mode)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestDamage(t *testing.T) {
	for _, mode := range []string{"invalid", "short", "append", "valid"} {
		t.Run(mode, func(t *testing.T) {
			now := time.Now().Truncate(time.Second)
			s := profileTestService(t, []iowatch.Profile{{Name: "A", End: now.Add(-time.Hour)}, {Name: "B", End: now.Add(-30 * time.Minute)}})
			profileTestHour(t, s, now)
			before := profileTestRequest(t, s)
			damageProfiles(t, s, mode)
			finishTestProfile(s, now)
			profileTestHour(t, s, now)
			checkProfileFile(t, s.profilesPath, "A", "B", "new.service")
			s.saveStop(now)
			checkProfileFile(t, s.profilesPath, "A", "B", "new.service")
			checkProfileNames(t, historyAnswer(t, before).Profiles, "A", "B")
		})
	}
}

func TestLiveTail(t *testing.T) {
	for _, mode := range []string{"invalid", "short", "atomic"} {
		t.Run(mode, func(t *testing.T) {
			now := time.Now().Truncate(time.Second)
			s := profileTestService(t, []iowatch.Profile{{Name: "A", End: now.Add(-time.Hour)}, {Name: "B", End: now.Add(-30 * time.Minute)}})
			profileTestHour(t, s, now)
			damageProfiles(t, s, mode)
			finishTestProfile(s, now)
			ln, err := linesock.Listen(s.cfg.Socket)
			if err != nil {
				t.Fatal(err)
			}
			ctx, stop := context.WithCancel(t.Context())
			defer stop()
			done := make(chan error, 1)
			go func() { done <- linesock.Serve(ctx, ln, s.answer, s.a.log, "profiles") }()
			go func() {
				select {
				case f := <-s.extra:
					f()
				case <-ctx.Done():
				}
			}()
			ans, err := askIO(s.cfg.Socket, iowatch.Request{Q: iowatch.QueryProfiles})
			stop()
			if serveErr := <-done; serveErr != nil {
				t.Fatal(serveErr)
			}
			if err != nil {
				t.Error(err)
			}
			checkProfileNames(t, ans.Profiles, "A", "B", "new.service")
			profileTestHour(t, s, now)
			s.saveStop(now)
			restart := testIOService(t, s.a)
			restart.load()
			checkProfileNames(t, historyAnswer(t, profileTestRequest(t, restart)).Profiles, "A", "B", "new.service")
		})
	}
}
