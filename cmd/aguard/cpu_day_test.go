package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/cpuwatch"
	"github.com/aiseeq/aguard/internal/projectdir"
	"github.com/aiseeq/akit/v2/pressure"
	"github.com/aiseeq/akit/v2/session"
)

func dayLoads(names ...string) []cpuwatch.Load {
	out := make([]cpuwatch.Load, 0, len(names))
	for _, n := range names {
		out = append(out, cpuwatch.Load{Owner: cpuwatch.Owner{Master: n}, CPU: 1})
	}
	return out
}

func dayOps(alive map[string]session.Info, past func(string, string, string, time.Time, time.Time) (pastLoadResult, error), send func(string, string) error, persist func(*cpuHost) error) *cpuDayOperations {
	return &cpuDayOperations{
		alive: func() (map[string]session.Info, error) { return alive, nil },
		past:  past,
		send: func(_ *cpuwatch.Config, _ map[string]session.Info, to, msg string, _ int64) error {
			return send(to, msg)
		},
		persist: persist,
	}
}

func runDay(t *testing.T, a *app, h *cpuHost, at time.Time, la1 float64, loads []cpuwatch.Load) error {
	t.Helper()
	s := &cpuwatch.Sample{Threads: 12, Load: pressure.LoadAvg{Avg1: la1}, OverloadRatio: cpuwatch.DefaultOverloadRatio, CPULoads: loads}
	return a.cpuLoadLimitDay(&cpuwatch.Config{Mode: cpuwatch.ModeAlert, Lead: "lead"}, h, s, at)
}

func TestLoadLimitDaySummary(t *testing.T) {
	start := time.Date(2026, 11, 27, 0, 0, 0, 0, time.FixedZone("CET", 3600))
	a := &app{home: t.TempDir(), stateDir: t.TempDir()}
	h := &cpuHost{}
	alive := map[string]session.Info{"lead": {SocketPath: "sock"}, "A": {SocketPath: "sock"}, "B": {SocketPath: "sock"}, "C": {SocketPath: "sock"}}
	type notice struct {
		to  string
		at  time.Time
		msg string
	}
	var sent []notice
	ops := dayOps(alive, func(string, string, string, time.Time, time.Time) (pastLoadResult, error) {
		return pastLoadResult{}, nil
	}, func(to, msg string) error {
		sent = append(sent, notice{to, start.Add(time.Duration(h.day.LastRound.Sub(start).Minutes()) * time.Minute), msg})
		return nil
	}, func(*cpuHost) error { return nil })
	ops.send = func(_ *cpuwatch.Config, _ map[string]session.Info, to, msg string, _ int64) error {
		sent = append(sent, notice{to, h.day.LastRound, msg})
		return nil
	}
	a.cpuDayOps = ops
	for minute := 0; h.day.Minutes < 60; minute++ {
		la := 20.0
		if minute%5 == 4 {
			la = 18
		}
		if err := runDay(t, a, h, start.Add(time.Duration(minute)*time.Minute), la, dayLoads("A", "B", "C", "D")); err != nil {
			t.Fatal(err)
		}
	}
	if h.day.Minutes != 60 || h.day.Threshold != 18 || h.day.Episodes < 12 || h.day.Longest > 4 || strings.Join(h.day.topOwners(), ",") != "A,B,C" {
		t.Fatalf("wrong daily accumulation: %+v", h.day)
	}
	var recipients []string
	for _, n := range sent {
		recipients = append(recipients, n.to)
	}
	if strings.Join(recipients, ",") != "lead,A,B,C" || len(sent) != 4 {
		t.Fatalf("recipients: %+v", sent)
	}
	for _, n := range sent {
		if !n.at.Equal(start.Add(36 * time.Minute)) {
			t.Errorf("send at %v, want %v", n.at, start.Add(36*time.Minute))
		}
	}
	msg := sent[0].msg
	for _, want := range []string{"30 минут", "18.00", "A", "B", "C"} {
		if !strings.Contains(msg, want) {
			t.Errorf("summary misses %q: %s", want, msg)
		}
	}
}

func TestLoadLimitQuietDay(t *testing.T) {
	at := time.Date(2026, 11, 27, 0, 0, 0, 0, time.UTC)
	a := &app{home: t.TempDir(), stateDir: t.TempDir()}
	var aliveCalls, pastCalls, sends int
	ops := dayOps(nil, func(string, string, string, time.Time, time.Time) (pastLoadResult, error) {
		pastCalls++
		return pastLoadResult{}, nil
	}, func(string, string) error { sends++; return nil }, func(*cpuHost) error { return nil })
	ops.alive = func() (map[string]session.Info, error) { aliveCalls++; return nil, nil }
	a.cpuDayOps = ops
	h := &cpuHost{}
	for i := range 1440 {
		if err := runDay(t, a, h, at.Add(time.Duration(i)*time.Minute), 14, dayLoads("A")); err != nil {
			t.Fatal(err)
		}
	}
	if h.day.Minutes != 0 || aliveCalls != 0 || pastCalls != 0 || sends != 0 {
		t.Fatalf("quiet day did work: day=%+v alive=%d past=%d sends=%d", h.day, aliveCalls, pastCalls, sends)
	}
}

func TestLoadLimitOncePerDay(t *testing.T) {
	a := &app{home: t.TempDir(), stateDir: t.TempDir()}
	h := &cpuHost{}
	at := time.Date(2026, 11, 27, 0, 0, 0, 0, time.UTC)
	var sent []time.Time
	var roundAt time.Time
	ops := dayOps(map[string]session.Info{"lead": {SocketPath: "sock"}}, func(string, string, string, time.Time, time.Time) (pastLoadResult, error) {
		return pastLoadResult{}, nil
	}, func(string, string) error { sent = append(sent, h.day.LastRound); return nil }, func(*cpuHost) error { return nil })
	ops.send = func(_ *cpuwatch.Config, _ map[string]session.Info, _ string, _ string, _ int64) error {
		sent = append(sent, roundAt)
		return nil
	}
	a.cpuDayOps = ops
	for i := range 30 {
		roundAt = at.Add(time.Duration(i) * time.Minute)
		if err := runDay(t, a, h, roundAt, 20, nil); err != nil {
			t.Fatal(err)
		}
	}
	for i := 30; i < 130; i++ {
		roundAt = at.Add(time.Duration(i) * time.Minute)
		if err := runDay(t, a, h, roundAt, 20, nil); err != nil {
			t.Fatal(err)
		}
	}
	if len(sent) != 1 {
		t.Fatalf("same-day repeats: %v", sent)
	}
	next := at.AddDate(0, 0, 1)
	for i := range 30 {
		roundAt = next.Add(time.Duration(i) * time.Minute)
		if err := runDay(t, a, h, roundAt, 20, nil); err != nil {
			t.Fatal(err)
		}
	}
	if len(sent) != 2 || h.day.Date != "2026-11-28" || !sent[0].Equal(at.Add(29*time.Minute)) || !sent[1].Equal(next.Add(29*time.Minute)) {
		t.Fatalf("new day did not reset at 30th minute: sent=%v day=%+v", sent, h.day)
	}
}

func TestLoadLimitStateSurvivesRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cpu", "local.json")
	at := time.Date(2026, 11, 27, 0, 0, 0, 0, time.UTC)
	a := &app{home: t.TempDir(), stateDir: t.TempDir()}
	h := &cpuHost{state: path, win: cpuwatch.Host{Name: cpuwatch.HostLocal}}
	var sends []time.Time
	var roundAt time.Time
	ops := dayOps(map[string]session.Info{"lead": {SocketPath: "sock"}, "A": {SocketPath: "sock"}}, func(string, string, string, time.Time, time.Time) (pastLoadResult, error) {
		return pastLoadResult{}, nil
	}, func(string, string) error { sends = append(sends, h.day.LastRound); return nil }, func(host *cpuHost) error { return saveCPUStateWithDay(path, &host.win, host.day) })
	ops.send = func(_ *cpuwatch.Config, _ map[string]session.Info, _ string, _ string, _ int64) error {
		sends = append(sends, roundAt)
		return nil
	}
	a.cpuDayOps = ops
	for i := range 20 {
		roundAt = at.Add(time.Duration(i) * time.Minute)
		if err := runDay(t, a, h, roundAt, 20, dayLoads("A")); err != nil {
			t.Fatal(err)
		}
	}
	if err := saveCPUStateWithDay(path, &h.win, h.day); err != nil {
		t.Fatal(err)
	}
	var loaded loadLimitDay
	var next cpuwatch.Host
	if err := loadCPUStateWithDay(path, &next, &loaded); err != nil {
		t.Fatal(err)
	}
	h2 := &cpuHost{state: path, win: next, day: loaded}
	for i := 20; i < 30; i++ {
		roundAt = at.Add(time.Duration(i) * time.Minute)
		if err := runDay(t, a, h2, roundAt, 20, dayLoads("A")); err != nil {
			t.Fatal(err)
		}
	}
	wantSend := at.Add(29 * time.Minute)
	if h2.day.Minutes != 30 || len(sends) != 2 || !sends[0].Equal(wantSend) || !sends[1].Equal(wantSend) {
		t.Fatalf("restore/threshold send: day=%+v sent=%v", h2.day, sends)
	}
	var again loadLimitDay
	if err := loadCPUStateWithDay(path, &next, &again); err != nil {
		t.Fatal(err)
	}
	h3 := &cpuHost{state: path, win: next, day: again}
	roundAt = at.Add(30 * time.Minute)
	if err := runDay(t, a, h3, roundAt, 20, dayLoads("A")); err != nil {
		t.Fatal(err)
	}
	if len(sends) != 2 {
		t.Fatalf("sent again after restart: %v", sends)
	}
	legacy := filepath.Join(t.TempDir(), "main.json")
	if err := os.WriteFile(legacy, []byte(`{"version":1,"window":{}}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := loadCPUStateWithDay(legacy, &next, &again); err != nil {
		t.Fatalf("old main state rejected: %v", err)
	}
}

// Порог сменили среди суток: минуты по прежнему порогу не выдаются за минуты по новому, отметки о письмах остаются.
func TestLoadLimitDayRestartsOnThresholdChange(t *testing.T) {
	at := time.Date(2026, 12, 23, 1, 0, 0, 0, time.Local)
	var d loadLimitDay
	d.addNight(at, 15, 20, nil)
	d.add(at.Add(time.Minute), 15, 20, []cpuwatch.Load{{CPU: 2, Owner: cpuwatch.Owner{Master: "A"}}})
	d.Sent["A"] = true
	if got := d.total(); got.Minutes != 2 || got.Threshold != 15 {
		t.Fatalf("до смены: %+v", got)
	}
	d.add(at.Add(2*time.Minute), 33, 40, []cpuwatch.Load{{CPU: 3, Owner: cpuwatch.Owner{Master: "B"}}})
	d.add(at.Add(3*time.Minute), 33, 20, nil)
	got := d.total()
	if got.Minutes != 1 || got.Episodes != 1 || got.Longest != 1 || got.Threshold != 33 || len(got.Owners) != 1 || got.Owners["B"] != 3 || !got.Sent["A"] {
		t.Fatalf("после смены: %+v", got)
	}
	d.addNight(at.Add(4*time.Minute), 33, 40, nil)
	if got := d.total(); got.Minutes != 2 {
		t.Fatalf("ночь по новому порогу потеряна: %+v", got)
	}
}

// Порог сменили посреди ночи: утренний счёт начинается заново, а ночь по новому порогу и срок повтора письма остаются.
func TestLoadLimitNightThresholdChangeKeepsNight(t *testing.T) {
	at := time.Date(2026, 12, 23, 1, 0, 0, 0, time.Local)
	retry := at.Add(20 * time.Hour)
	var d loadLimitDay
	d.add(at, 15, 20, nil)
	d.RetryAfter = map[string]time.Time{"A": retry}
	d.addNight(at.Add(2*time.Hour), 15, 20, nil)
	d.addNight(at.Add(3*time.Hour), 33, 40, nil)
	d.addNight(at.Add(3*time.Hour+time.Minute), 33, 40, nil)
	d.add(at.Add(9*time.Hour), 33, 40, nil)
	if got := d.total(); got.Minutes != 3 || got.Episodes != 2 || got.Longest != 2 || got.Threshold != 33 {
		t.Fatalf("сутки после смены порога ночью: %+v", got)
	}
	if !d.RetryAfter["A"].Equal(retry) {
		t.Fatalf("срок повтора письма потерян: %v", d.RetryAfter)
	}
}

// Сутки, где перегрузка была только ночью, приходят в архив со своими минутами и порогом.
func TestLoadLimitNightOnlyDayTotal(t *testing.T) {
	at := time.Date(2026, 12, 23, 3, 0, 0, 0, time.Local)
	var d loadLimitDay
	d.addNight(at, 33, 40, []cpuwatch.Load{{CPU: 3, Owner: cpuwatch.Owner{Master: "B"}}})
	if got := d.total(); got.Minutes != 1 || got.Episodes != 1 || got.Longest != 1 || got.Threshold != 33 || got.Owners["B"] != 3 {
		t.Fatalf("сутки из одной ночи: %+v", got)
	}
}

// Сутки считают минуты по порогу сигнала перегрузки: 12 потоков × 1,5 = 18, ровно на пороге минуты нет.
func TestLoadLimitCountsMinutesAboveOverloadThreshold(t *testing.T) {
	at := time.Date(2026, 11, 27, 0, 0, 0, 0, time.UTC)
	a := &app{home: t.TempDir(), stateDir: t.TempDir()}
	var letters []string
	a.cpuDayOps = dayOps(map[string]session.Info{"lead": {SocketPath: "sock"}}, func(string, string, string, time.Time, time.Time) (pastLoadResult, error) {
		return pastLoadResult{}, nil
	}, func(_, msg string) error { letters = append(letters, msg); return nil }, func(*cpuHost) error { return nil })
	h := &cpuHost{}
	run := func(minutes int, la1 float64) {
		t.Helper()
		for range minutes {
			if err := runDay(t, a, h, at, la1, nil); err != nil {
				t.Fatal(err)
			}
			at = at.Add(time.Minute)
		}
	}
	run(loadLimitMinutes, 15)
	run(loadLimitMinutes, 18)
	if h.day.Minutes != 0 || len(letters) != 0 {
		t.Fatalf("LA1 не выше порога сигнала: %+v, писем %d", h.day, len(letters))
	}
	run(loadLimitMinutes, 18.1)
	if h.day.Minutes != loadLimitMinutes || len(letters) != 1 {
		t.Fatalf("30 минут выше порога: %+v, писем %d", h.day, len(letters))
	}
	if !strings.Contains(letters[0], "LA1 выше порога перегрузки 18.00 держался 30 минут") {
		t.Fatalf("письмо не называет порог: %q", letters[0])
	}
}

func TestLoadLimitMidnight(t *testing.T) {
	loc := time.FixedZone("CET", 3600)
	start := time.Date(2026, 11, 27, 23, 50, 0, 0, loc)
	var d loadLimitDay
	for i := range 20 {
		d.add(start.Add(time.Duration(i)*time.Minute), 15, 20, nil)
		if i == 9 && (d.Minutes != 10 || d.Episodes != 1 || d.Longest != 10 || d.Date != "2026-11-27") {
			t.Fatalf("day before midnight: %+v", d)
		}
	}
	if d.Minutes != 10 || d.Episodes != 1 || d.Longest != 10 || d.Date != "2026-11-28" {
		t.Fatalf("day after midnight: %+v", d)
	}
}

func TestLoadLimitOwnerSharesIncludeUnowned(t *testing.T) {
	d := loadLimitDay{}
	d.add(time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC), 10, 12, []cpuwatch.Load{
		{Owner: cpuwatch.Owner{Master: "shop-master"}, CPU: 3},
		{CPU: 1},
	})
	msg := d.message(nil, 0)
	if !strings.Contains(msg, "shop-master — 75.0%") || !strings.Contains(msg, "без хозяина — 25.0%") {
		t.Fatalf("shares should use all CPU load: %s", msg)
	}
}

func TestLoadLimitGraftUnownedHasSeparateShareAndLegacyArchiveLoads(t *testing.T) {
	at := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	d := loadLimitDay{}
	d.add(at, 10, 12, []cpuwatch.Load{
		{Owner: cpuwatch.Owner{Master: "shop-master"}, CPU: 2},
		{CPU: 1},
		{Owner: cpuwatch.Owner{Kind: cpuwatch.KindOther, Label: "graft-heavy без хозяина"}, CPU: 1},
	})
	if d.Unowned != 1 || d.GraftUnowned != 1 {
		t.Fatalf("unowned buckets = ordinary %.1f, graft %.1f", d.Unowned, d.GraftUnowned)
	}
	msg := d.message(nil, 0)
	if !strings.Contains(msg, "без хозяина — 25.0%") || !strings.Contains(msg, "graft-heavy без хозяина — 25.0%") {
		t.Fatalf("daily message merged graft share: %s", msg)
	}

	path := filepath.Join(t.TempDir(), "days.jsonl")
	if err := os.WriteFile(path, []byte(`{"machine":"old","date":"2026-11-26","minutes":3,"unowned":1}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := archiveCPUDay(path, "new", loadLimitDay{Date: "2026-11-27", Minutes: 1, GraftUnowned: 2}); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var old, added cpuDayRecord
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	if len(lines) != 2 || json.Unmarshal([]byte(lines[0]), &old) != nil || json.Unmarshal([]byte(lines[1]), &added) != nil {
		t.Fatalf("archive lines = %q", b)
	}
	if old.Unowned != 1 || old.GraftUnowned != 0 || added.GraftUnowned != 2 {
		t.Fatalf("legacy/current archive rows = %+v / %+v", old, added)
	}
}

func TestLoadLimitEmptyStateDirDoesNotWriteRelativePath(t *testing.T) {
	a := &app{home: t.TempDir(), stateDir: ""}
	a.log = slog.New(slog.NewTextHandler(io.Discard, nil))
	h := &cpuHost{win: cpuwatch.Host{Name: "local"}, day: loadLimitDay{Date: "2026-11-27", Minutes: 1}}
	ops := dayOps(nil, func(string, string, string, time.Time, time.Time) (pastLoadResult, error) {
		return pastLoadResult{}, nil
	}, func(string, string) error { return nil }, func(*cpuHost) error { return nil })
	if err := a.cpuLoadLimitDayWithOps(&cpuwatch.Config{Mode: cpuwatch.ModeLog, Lead: "lead"}, h,
		&cpuwatch.Sample{Threads: 12, Load: pressure.LoadAvg{Avg1: 20}, OverloadRatio: cpuwatch.DefaultOverloadRatio}, time.Date(2026, 11, 28, 0, 0, 0, 0, time.UTC), ops); err != nil {
		t.Fatal(err)
	}
	if h.day.Date != "2026-11-28" || len(h.pendingDays) != 1 {
		t.Fatalf("rollover with blank stateDir lost day or new sample: day=%+v pending=%+v", h.day, h.pendingDays)
	}
	if _, err := os.Stat(filepath.Join("cpu", "days.jsonl")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("relative archive unexpectedly exists: %v", err)
	}
}

func TestLoadLimitPendingArchiveSurvivesRestartAndRetries(t *testing.T) {
	root := t.TempDir()
	state := filepath.Join(root, "local.json")
	stateDir := filepath.Join(root, "state")
	if err := os.MkdirAll(filepath.Join(stateDir, "cpu"), 0o700); err != nil {
		t.Fatal(err)
	}
	// A regular file where the CPU directory should be forces an archive error.
	if err := os.Remove(filepath.Join(stateDir, "cpu")); err != nil { // remove the directory created above
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, "cpu"), []byte("block"), 0o600); err != nil {
		t.Fatal(err)
	}
	a := &app{home: filepath.Join(root, "home"), stateDir: stateDir}
	var logs strings.Builder
	a.log = slog.New(slog.NewTextHandler(&logs, nil))
	h := &cpuHost{state: state, win: cpuwatch.Host{Name: "local"}, day: loadLimitDay{Date: "2026-11-27", Minutes: 30, Episodes: 2, Longest: 20, Threshold: 15, Owners: map[string]float64{"A": 3}, Unowned: 1}}
	sends := 0
	ops := dayOps(nil, func(string, string, string, time.Time, time.Time) (pastLoadResult, error) {
		return pastLoadResult{}, nil
	}, func(string, string) error { sends++; return nil }, func(host *cpuHost) error { return saveCPUHostState(state, host) })
	at := time.Date(2026, 11, 28, 0, 0, 0, 0, time.UTC)
	for i := range 30 {
		if err := a.cpuLoadLimitDayWithOps(&cpuwatch.Config{Mode: cpuwatch.ModeLog, Lead: "lead"}, h,
			&cpuwatch.Sample{Threads: 12, Load: pressure.LoadAvg{Avg1: 20}, OverloadRatio: cpuwatch.DefaultOverloadRatio, CPULoads: dayLoads("A")}, at.Add(time.Duration(i)*time.Minute), ops); err != nil {
			t.Fatal(err)
		}
	}
	if h.day.Date != "2026-11-28" || h.day.Minutes != 30 || len(h.pendingDays) != 1 || sends == 0 {
		t.Fatalf("write error blocked new day: day=%+v pending=%+v", h.day, h.pendingDays)
	}
	if err := saveCPUHostState(state, h); err != nil {
		t.Fatal(err)
	}
	restarted := &cpuHost{state: state, win: cpuwatch.Host{Name: "local"}}
	if err := loadCPUHostState(state, restarted); err != nil {
		t.Fatal(err)
	}
	if len(restarted.pendingDays) != 1 || restarted.pendingDays[0].Date != "2026-11-27" {
		t.Fatalf("pending day not restored: %+v", restarted.pendingDays)
	}
	if err := os.Remove(filepath.Join(stateDir, "cpu")); err != nil {
		t.Fatal(err)
	}
	if err := a.archivePendingCPUDays(restarted); err != nil {
		t.Fatal(err)
	}
	if len(restarted.pendingDays) != 0 {
		t.Fatalf("successful retry retained pending day: %+v", restarted.pendingDays)
	}
	archive := filepath.Join(stateDir, "cpu", "days.jsonl")
	if err := a.archivePendingCPUDays(restarted); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(archive)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(data), "\n") != 1 || !strings.Contains(string(data), `"unowned":1`) {
		t.Fatalf("retry duplicated or damaged archived day: %s", data)
	}
}

func TestLoadLimitWinterClockShiftUsesLocalDate(t *testing.T) {
	loc, err := time.LoadLocation("Europe/Belgrade")
	if err != nil {
		t.Fatalf("load test timezone: %v", err)
	}
	start := time.Date(2026, 10, 25, 2, 50, 0, 0, time.FixedZone("CEST", 2*60*60)).In(loc)
	var d loadLimitDay
	for i := range 20 {
		d.add(start.Add(time.Duration(i)*time.Minute), 10, 12, nil)
	}
	if d.Date != "2026-10-25" || d.Minutes != 20 {
		t.Fatalf("winter clock shift changed calendar day accounting: %+v", d)
	}
}

func TestLoadLimitRestartEmptyOwners(t *testing.T) {
	path := filepath.Join(t.TempDir(), "local.json")
	at := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	d := loadLimitDay{Date: at.Format(time.DateOnly)}
	h := cpuwatch.Host{}
	if err := saveCPUStateWithDay(path, &h, d); err != nil {
		t.Fatal(err)
	}
	var loaded loadLimitDay
	if err := loadCPUStateWithDay(path, &h, &loaded); err != nil {
		t.Fatal(err)
	}
	loaded.add(at.Add(time.Minute), 15, 20, dayLoads("A"))
	if loaded.Minutes != 1 || loaded.Owners["A"] != 1 {
		t.Fatalf("restart count failed: %+v", loaded)
	}
}

func TestLoadLimitEpisodeBreaksOnGap(t *testing.T) {
	at := time.Date(2026, 11, 27, 0, 0, 0, 0, time.UTC)
	var d loadLimitDay
	for i := range 5 {
		d.add(at.Add(time.Duration(i)*time.Minute), 15, 20, nil)
	}
	for i := range 5 {
		d.add(at.Add(3*time.Hour+time.Duration(i)*time.Minute), 15, 20, nil)
	}
	if d.Minutes != 10 || d.Episodes != 2 || d.Longest != 5 {
		t.Fatalf("gap did not split episode: %+v", d)
	}
}

func TestLoadLimitQuietRetry(t *testing.T) {
	at := time.Date(2026, 11, 27, 0, 0, 0, 0, time.UTC)
	path := filepath.Join(t.TempDir(), "local.json")
	h := &cpuHost{state: path}
	app := &app{home: t.TempDir(), stateDir: t.TempDir()}
	var sent int
	quiet := true
	ops := dayOps(map[string]session.Info{"lead": {SocketPath: "sock"}}, func(string, string, string, time.Time, time.Time) (pastLoadResult, error) {
		return pastLoadResult{}, nil
	}, func(string, string) error {
		sent++
		var persisted loadLimitDay
		if err := loadCPUStateWithDay(path, &h.win, &persisted); err != nil {
			return err
		}
		if !persisted.Sent["lead"] {
			return errors.New("sent mark was not persisted before send")
		}
		if quiet {
			return errQuiet
		}
		return nil
	}, func(host *cpuHost) error { return saveCPUStateWithDay(path, &host.win, host.day) })
	app.cpuDayOps = ops
	var err error
	for i := range 30 {
		err = runDay(t, app, h, at.Add(time.Duration(i)*time.Minute), 20, nil)
	}
	if !errors.Is(err, errQuiet) {
		t.Fatalf("quiet error not returned: %v", err)
	}
	if h.day.Sent["lead"] {
		t.Fatal("quiet send left sent mark")
	}
	quiet = false
	for i := 30; i < 40; i++ {
		if err := runDay(t, app, h, at.Add(time.Duration(i)*time.Minute), 20, nil); err != nil {
			t.Fatal(err)
		}
	}
	if sent != 2 || !h.day.Sent["lead"] {
		t.Fatalf("retry: sent=%d state=%+v", sent, h.day)
	}
	var restored loadLimitDay
	if err := loadCPUStateWithDay(path, &h.win, &restored); err != nil {
		t.Fatal(err)
	}
	h.day = restored
	if err := runDay(t, app, h, at.Add(40*time.Minute), 20, nil); err != nil {
		t.Fatal(err)
	}
	if sent != 2 {
		t.Fatalf("successful notice repeated after restart: %d", sent)
	}
}

func TestLoadLimitLateOwner(t *testing.T) {
	a := &app{home: t.TempDir(), stateDir: t.TempDir()}
	h := &cpuHost{}
	start := time.Date(2026, 11, 27, 23, 28, 0, 0, time.UTC)
	alive := map[string]session.Info{}
	for _, n := range []string{"lead", "A", "B", "C", "D"} {
		alive[n] = session.Info{SocketPath: "sock"}
	}
	type notice struct {
		to string
		at time.Time
	}
	var sent []notice
	var now time.Time
	ops := dayOps(alive, func(string, string, string, time.Time, time.Time) (pastLoadResult, error) {
		return pastLoadResult{}, nil
	}, func(to, _ string) error { sent = append(sent, notice{to, now}); return nil }, func(*cpuHost) error { return nil })
	a.cpuDayOps = ops
	loads := []cpuwatch.Load{{Owner: cpuwatch.Owner{Master: "A"}, CPU: 10}, {Owner: cpuwatch.Owner{Master: "B"}, CPU: 9}, {Owner: cpuwatch.Owner{Master: "C"}, CPU: 8}}
	for i := range 30 {
		now = start.Add(time.Duration(i) * time.Minute)
		if err := runDay(t, a, h, now, 20, loads); err != nil {
			t.Fatal(err)
		}
	}
	if len(sent) != 4 {
		t.Fatalf("initial notices: %+v", sent)
	}
	for _, n := range sent {
		if !n.at.Equal(start.Add(29 * time.Minute)) {
			t.Fatalf("initial notice at %v", n.at)
		}
	}
	loads = []cpuwatch.Load{{Owner: cpuwatch.Owner{Master: "A"}, CPU: 10}, {Owner: cpuwatch.Owner{Master: "B"}, CPU: 9}, {Owner: cpuwatch.Owner{Master: "C"}, CPU: 8}, {Owner: cpuwatch.Owner{Master: "D"}, CPU: 250}}
	for i := 30; i < 31; i++ {
		now = start.Add(time.Duration(i) * time.Minute)
		if err := runDay(t, a, h, now, 20, loads); err != nil {
			t.Fatal(err)
		}
	}
	if len(sent) != 5 || sent[4].to != "D" || !sent[4].at.Equal(start.Add(30*time.Minute)) {
		t.Fatalf("late owner was not mailed immediately: %+v", sent)
	}
	counts := map[string]int{}
	for _, n := range sent {
		counts[n.to]++
	}
	for _, n := range []string{"lead", "A", "B", "C", "D"} {
		if counts[n] != 1 {
			t.Errorf("%s got %d notices", n, counts[n])
		}
	}
}

func TestLoadLimitPastLoadStream(t *testing.T) {
	// Smoke-check line streaming, path joins and deterministic output on fixture files.
	dir := t.TempDir()
	adm := filepath.Join(dir, "admissions.jsonl")
	stats := filepath.Join(dir, "stats.jsonl")
	if err := os.WriteFile(stats, []byte(`{"run":"r1","repo":"/home/example/git/demo/.git"}`+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(adm, []byte(`{"time":"2026-11-27T12:00:00Z","run":"r1","kind":"x:y","verdict":"admitted","past_load":"reason"}`+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	result, err := pastLoadSummary(adm, stats, t.TempDir(), time.Date(2026, 11, 27, 0, 0, 0, 0, time.UTC), time.Date(2026, 11, 28, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Rows) != 1 || result.Rows[0].Project != "?x" || result.Rows[0].Count != 1 {
		t.Fatalf("unexpected fallback grouping: %+v", result)
	}
}

func TestLoadLimitPastLoadBoundedMemory(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stats.jsonl")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	w := bufio.NewWriter(f)
	needed := map[string]bool{"wanted-a": true, "wanted-b": true, "wanted-c": true}
	for i := range 200_000 {
		run := "old-" + strconv.Itoa(i)
		if i < 3 {
			run = [...]string{"wanted-a", "wanted-b", "wanted-c"}[i]
		}
		if _, err := w.WriteString(`{"run":"` + run + `","repo":"/old/project"}` + "\n"); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Flush(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	open := func(path string) (io.ReadCloser, error) { return os.Open(path) }
	indexed, _, err := statsByRun([]string{path}, needed, open)
	if err != nil {
		t.Fatal(err)
	}
	if len(indexed) != len(needed) {
		t.Fatalf("index retained %d runs; wanted only %d: %v", len(indexed), len(needed), indexed)
	}
}

func TestLoadLimitPastLoadSkipsOldRotations(t *testing.T) {
	dir := t.TempDir()
	adm := filepath.Join(dir, "admissions.jsonl")
	stats := filepath.Join(dir, "stats.jsonl")
	oldStats := stats + ".1"
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, "git", "project"), 0700); err != nil {
		t.Fatal(err)
	}
	repo := filepath.Join(home, "git", "project")
	since := time.Date(2026, 11, 27, 0, 0, 0, 0, time.UTC)
	for path, content := range map[string]string{
		adm:      "{\"time\":\"2026-11-27T12:00:00Z\",\"run\":\"r1\",\"kind\":\"x:y\",\"verdict\":\"admitted\",\"past_load\":\"reason\"}\n",
		stats:    fmt.Sprintf("{\"run\":\"r1\",\"repo\":%q}\n", repo),
		oldStats: "{\"run\":\"r1\",\"repo\":\"/tmp/old\"}\n",
	} {
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	old := since.Add(-25 * time.Hour)
	if err := os.Chtimes(oldStats, old, old); err != nil {
		t.Fatal(err)
	}
	var opened []string
	open := func(path string) (io.ReadCloser, error) {
		opened = append(opened, path)
		return os.Open(path)
	}
	result, err := pastLoadSummaryWithOpen(adm, stats, home, since, since.Add(24*time.Hour), open)
	if err != nil {
		t.Fatal(err)
	}
	openedSet := map[string]bool{}
	for _, path := range opened {
		openedSet[path] = true
		if path == oldStats {
			t.Fatalf("opened old stats rotation: %v", opened)
		}
	}
	if !openedSet[adm] || !openedSet[stats] {
		t.Fatalf("did not open admissions and current stats: %v", opened)
	}
	if len(result.Rows) != 1 || result.Rows[0] != (pastLoadRow{Project: "project", Count: 1, Reason: "reason"}) {
		t.Fatalf("unexpected past-load rows: %+v", result.Rows)
	}
}

func TestLoadLimitPastLoadMtimeClockSkew(t *testing.T) {
	dir := t.TempDir()
	adm, stats := filepath.Join(dir, "admissions.jsonl"), filepath.Join(dir, "stats.jsonl")
	since := time.Date(2026, 11, 27, 0, 0, 0, 0, time.UTC)
	if err := os.WriteFile(adm, []byte("{\"time\":\"2026-11-27T12:00:00Z\",\"run\":\"r1\",\"kind\":\"x:y\",\"verdict\":\"admitted\",\"past_load\":\"reason\"}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, "git", "project"), 0700); err != nil {
		t.Fatal(err)
	}
	repo := filepath.Join(home, "git", "project")
	if err := os.WriteFile(stats, fmt.Appendf(nil, "{\"run\":\"r1\",\"repo\":%q}\n", repo), 0600); err != nil {
		t.Fatal(err)
	}
	old := since.Add(-2 * time.Hour)
	if err := os.Chtimes(stats, old, old); err != nil {
		t.Fatal(err)
	}
	result, err := pastLoadSummary(adm, stats, home, since, since.Add(24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Rows) != 1 || result.Rows[0].Project != "project" {
		t.Fatalf("record lost due to mtime skew: %+v", result.Rows)
	}
}

// Допуск из временной папки сессии относится к её проекту: в папке s/<N> — по сессии номера, в прежней — по имени папки.
func TestPastLoadProjectOfClaudeTmp(t *testing.T) {
	const id = "44444444-4444-4444-8444-444444444444"
	home := t.TempDir()
	project := filepath.Join(home, "git", "demo.app")
	sessions := filepath.Join(home, ".claude", "projects", session.ProjectFolder(project))
	for _, dir := range []string{project, sessions} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(sessions, id+".jsonl"), []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	places, err := projectdir.New(home)
	if err != nil {
		t.Fatal(err)
	}
	tmp := filepath.Join(home, ".cache", "claude-tmp", "claude-1000")
	for path, want := range map[string]string{
		filepath.Join(tmp, "s", session.ScratchpadNumber(id), "scratchpad", "tree"): "demo.app",
		filepath.Join(tmp, "s", "000000000000", "scratchpad"):                       "",
		filepath.Join(tmp, "s"): "",
		filepath.Join(tmp, session.ProjectFolder(project), id, "scratchpad"): "demo.app",
		filepath.Join(tmp, "-home-x-git-other", id):                          "",
	} {
		place, err := places.Of(path)
		if err != nil || place.Name != want {
			t.Errorf("Of(%s) = %+v, %v; want %q", path, place, err, want)
		}
	}
}

// Папки сессий не прочитались: допуск из s/<N> остаётся в сводке без проекта, соседний — со своим, причина названа.
func TestPastLoadSessionsUnread(t *testing.T) {
	home, dir := t.TempDir(), t.TempDir()
	project := filepath.Join(home, "git", "demo")
	if err := os.MkdirAll(project, 0o700); err != nil {
		t.Fatal(err)
	}
	adm, stats := filepath.Join(dir, "admissions.jsonl"), filepath.Join(dir, "stats.jsonl")
	since := time.Date(2026, 11, 27, 0, 0, 0, 0, time.UTC)
	var admissions, runs []byte
	for run, repo := range map[string]string{"r1": filepath.Join(home, ".cache", "claude-tmp", "claude-1000", "s", "000000000001"), "r2": project} {
		admissions = fmt.Appendf(admissions, "{\"time\":\"2026-11-27T12:00:00Z\",\"run\":%q,\"kind\":\"x:y\",\"verdict\":\"admitted\",\"past_load\":\"reason\"}\n", run)
		runs = fmt.Appendf(runs, "{\"run\":%q,\"repo\":%q}\n", run, repo)
	}
	for path, data := range map[string][]byte{adm: admissions, stats: runs} {
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	result, err := pastLoadSummary(adm, stats, home, since, since.Add(24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	projects := map[string]int{}
	for _, row := range result.Rows {
		projects[row.Project] += row.Count
	}
	if !errors.Is(result.ProjectsErr, os.ErrNotExist) || len(result.Rows) != 2 || projects["demo"] != 1 {
		t.Fatalf("%+v, ошибка %v", result.Rows, result.ProjectsErr)
	}
}

// .git первого пути допуска не прочитался: проект берётся по второму, а названа первая причина, не последняя.
func TestPastAdmissionCountsUnreadGit(t *testing.T) {
	home := t.TempDir()
	first, last, demo := filepath.Join(home, "first"), filepath.Join(home, "last"), filepath.Join(home, "git/demo")
	for _, dir := range []string{first, last, demo} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, dir := range []string{first, last} {
		if err := os.Symlink(".git", filepath.Join(dir, ".git")); err != nil { // ссылка на саму себя
			t.Fatal(err)
		}
	}
	places, err := projectdir.New(home)
	if err != nil {
		t.Fatal(err)
	}
	counts, err := pastAdmissionCounts([]windowAdmission{{Run: "r1", Kind: "x:y", PastLoad: "p"}, {Run: "r2", Kind: "x:y", PastLoad: "p"}},
		map[string]pastStat{"r1": {Repo: first, Project: demo}, "r2": {Repo: last}}, places)
	if err == nil || !strings.Contains(err.Error(), first) {
		t.Errorf("ошибка %v, ждали о %s", err, first)
	}
	if len(counts) != 2 || counts["demo\x00p"] != 1 || counts["?x\x00p"] != 1 {
		t.Errorf("допуски %v", counts)
	}
}

// Непрочитанные папки сессий суточное письмо не срывают: оно уходит, причина — в журнале.
func TestLoadLimitDaySentWithoutScratchpadProjects(t *testing.T) {
	var logs strings.Builder
	a := &app{home: t.TempDir(), stateDir: t.TempDir(), log: slog.New(slog.NewTextHandler(&logs, nil))}
	h, sent := &cpuHost{}, 0
	a.cpuDayOps = dayOps(map[string]session.Info{"lead": {SocketPath: "sock"}}, func(string, string, string, time.Time, time.Time) (pastLoadResult, error) {
		return pastLoadResult{ProjectsErr: errors.New("нет чтения")}, nil
	}, func(string, string) error { sent++; return nil }, func(*cpuHost) error { return nil })
	start := time.Date(2026, 11, 27, 0, 0, 0, 0, time.FixedZone("CET", 3600))
	for minute := range 60 {
		if err := runDay(t, a, h, start.Add(time.Duration(minute)*time.Minute), 20, nil); err != nil {
			t.Fatal(err)
		}
	}
	if sent != 1 || !strings.Contains(logs.String(), "нет чтения") {
		t.Fatalf("писем %d, журнал %s", sent, logs.String())
	}
}

func TestLoadLimitPastLoadJSONMarshalFilter(t *testing.T) {
	type admRecord struct {
		Time     string `json:"time"`
		Run      string `json:"run"`
		Kind     string `json:"kind"`
		Verdict  string `json:"verdict"`
		PastLoad string `json:"past_load"`
	}
	type statRecord struct {
		Run  string `json:"run"`
		Repo string `json:"repo"`
	}
	dir := t.TempDir()
	adm := filepath.Join(dir, "admissions.jsonl")
	stats := filepath.Join(dir, "stats.jsonl")
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, "git", "demo"), 0700); err != nil {
		t.Fatal(err)
	}
	a, _ := json.Marshal(admRecord{"2026-11-27T12:00:00Z", "r1", "x:y", "admitted", "reason"})
	s, _ := json.Marshal(statRecord{"r1", filepath.Join(home, "git", "demo", ".git")})
	if err := os.WriteFile(adm, append(a, '\n'), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stats, append(s, '\n'), 0600); err != nil {
		t.Fatal(err)
	}
	result, err := pastLoadSummary(adm, stats, home, time.Date(2026, 11, 27, 0, 0, 0, 0, time.UTC), time.Date(2026, 11, 28, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Rows) != 1 || result.Rows[0].Project != "demo" {
		t.Fatalf("Marshal JSON missed fast field filter: %+v", result.Rows)
	}
}

func TestLoadLimitPastLoadIgnoresUnterminatedEOF(t *testing.T) {
	dir := t.TempDir()
	home := t.TempDir()
	project := filepath.Join(home, "git", "project")
	if err := os.MkdirAll(project, 0700); err != nil {
		t.Fatal(err)
	}
	adm := filepath.Join(dir, "admissions.jsonl")
	stats := filepath.Join(dir, "stats.jsonl")
	if err := os.WriteFile(adm, []byte(`{"time":"2026-11-27T12:00:00Z","run":"r1","kind":"x:y","verdict":"admitted","past_load":"reason"}`+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	stat, err := json.Marshal(struct {
		Run  string `json:"run"`
		Repo string `json:"repo"`
	}{"r1", project})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stats, stat, 0600); err != nil {
		t.Fatal(err)
	}
	result, err := pastLoadSummary(adm, stats, home, time.Date(2026, 11, 27, 0, 0, 0, 0, time.UTC), time.Date(2026, 11, 28, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Rows) != 1 || result.Rows[0].Project != "?x" {
		t.Fatalf("unterminated stats row was counted: %+v", result.Rows)
	}
	for _, tail := range []string{`{"past_load":`, `{"past_load":"reason"}`, `{"time":"2026-11-27T12:00:00Z","run":"r2","kind":"x:y","verdict":"admitted","past_load":"reason"}`} {
		p := filepath.Join(dir, "tail.jsonl")
		if err := os.WriteFile(p, []byte(tail), 0600); err != nil {
			t.Fatal(err)
		}
		admissions, _, skipped, err := windowAdmissions([]string{p}, time.Time{}, time.Now(), func(path string) (io.ReadCloser, error) { return os.Open(path) })
		if err != nil || skipped != 0 || len(admissions) != 0 {
			t.Fatalf("unterminated tail %q: admissions=%v skipped=%d err=%v", tail, admissions, skipped, err)
		}
	}
}

func TestLoadLimitRetryThrottle(t *testing.T) {
	path := filepath.Join(t.TempDir(), "local.json")
	at := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	h := &cpuHost{state: path, day: loadLimitDay{Date: at.Format(time.DateOnly), Minutes: 29}}
	a := &app{home: t.TempDir(), stateDir: t.TempDir()}
	var alive bool
	var builds, sends int
	sendErr := error(nil)
	ops := dayOps(nil, func(adm, stats, home string, since, until time.Time) (pastLoadResult, error) {
		builds++
		return pastLoadSummary(adm, stats, home, since, until)
	}, func(string, string) error { sends++; return sendErr }, func(host *cpuHost) error { return saveCPUStateWithDay(path, &host.win, host.day) })
	ops.alive = func() (map[string]session.Info, error) {
		if alive {
			return map[string]session.Info{"lead": {SocketPath: "sock"}}, nil
		}
		return map[string]session.Info{}, nil
	}
	a.cpuDayOps = ops
	if err := runDay(t, a, h, at, 20, nil); err != nil {
		t.Fatal(err)
	}
	if builds != 0 || sends != 0 {
		t.Fatalf("dead recipient did work: builds=%d sends=%d", builds, sends)
	}
	alive = true
	sendErr = errors.New("offline")
	if err := runDay(t, a, h, at.Add(time.Minute), 20, nil); err == nil {
		t.Fatal("expected failed delivery")
	}
	if builds != 1 || sends != 1 {
		t.Fatalf("first attempt: builds=%d sends=%d", builds, sends)
	}
	var loaded loadLimitDay
	if err := loadCPUStateWithDay(path, &h.win, &loaded); err != nil {
		t.Fatal(err)
	}
	if !loaded.RetryAfter["lead"].Equal(at.Add(11 * time.Minute)) {
		t.Fatalf("retry deadline not persisted: %v", loaded.RetryAfter)
	}
	h.day = loaded
	for i := 2; i <= 10; i++ {
		if err := runDay(t, a, h, at.Add(time.Duration(i)*time.Minute), 20, nil); err != nil {
			t.Fatal(err)
		}
	}
	if builds != 1 {
		t.Fatalf("pastLoadSummary called during throttle: %d", builds)
	}
	sendErr = nil
	if err := runDay(t, a, h, at.Add(11*time.Minute), 20, nil); err != nil {
		t.Fatal(err)
	}
	if builds != 2 {
		t.Fatalf("retry was not built after ten minutes: %d", builds)
	}
}

func TestLoadLimitPastLoadSkipsBrokenLines(t *testing.T) {
	dir := t.TempDir()
	adm := filepath.Join(dir, "admissions.jsonl")
	stats := filepath.Join(dir, "stats.jsonl")
	if err := os.WriteFile(adm, []byte("{\"past_load\":\n{\"run\":broken\n{\"time\":\"2026-11-27T12:00:00Z\",\"run\":\"r1\",\"kind\":\"x:y\",\"verdict\":\"admitted\",\"past_load\":\"reason\"}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stats, []byte("{\"run\":\"r1\",broken\n{\"run\":\"r1\",\"repo\":\"/tmp/project\"}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	result, err := pastLoadSummary(adm, stats, t.TempDir(), time.Date(2026, 11, 27, 0, 0, 0, 0, time.UTC), time.Date(2026, 11, 28, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	if result.Skipped != 2 || len(result.Rows) != 1 {
		t.Fatalf("broken lines not counted while summary built: %+v", result)
	}
	message := (loadLimitDay{}).message(result.Rows, result.Skipped)
	if !strings.Contains(message, "Битых строк среди отобранных") {
		t.Fatalf("summary misses broken-line count: %s", message)
	}
}

func TestLoadLimitPastLoadUpperBound(t *testing.T) {
	dir := t.TempDir()
	adm := filepath.Join(dir, "admissions.jsonl")
	line := `{"time":"2026-11-27T12:00:00Z","run":"r1","kind":"x:y","verdict":"admitted","past_load":"reason"}` + "\n"
	if err := os.WriteFile(adm, []byte(line), 0600); err != nil {
		t.Fatal(err)
	}
	result, err := pastLoadSummary(adm, filepath.Join(dir, "stats.jsonl"), t.TempDir(), time.Date(2026, 11, 27, 0, 0, 0, 0, time.UTC), time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Rows) != 0 {
		t.Fatalf("admission at exclusive until included: %+v", result.Rows)
	}
}

func TestLoadLimitSSHHostExcluded(t *testing.T) {
	if !cpuHostTracksDay(&cpuHost{}) {
		t.Fatal("local CPU host excluded")
	}
	if cpuHostTracksDay(&cpuHost{ssh: "host"}) {
		t.Fatal("ssh host included in local day summary")
	}
}

func TestLoadLimitCpuRoundTracksOnlyLocalHost(t *testing.T) {
	var logs strings.Builder
	a := cpuApp(t, &logs)
	cfg := cpuwatch.Default(a.home)
	cfg.Mode, cfg.Hosts, cfg.Lead = cpuwatch.ModeLog, []string{"ssh-host"}, "lead"
	cfg.Workers = filepath.Join(a.home, "workers")
	at := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	hosts := a.cpuHosts(&cfg)
	for _, h := range hosts {
		h.cgroup = ""
		h.strayAt = time.Now()
		h.day = loadLimitDay{Date: at.Format(time.DateOnly), Minutes: 29, Owners: map[string]float64{}, Sent: map[string]bool{}}
	}
	var sent []string
	ops := dayOps(nil, func(string, string, string, time.Time, time.Time) (pastLoadResult, error) {
		return pastLoadResult{}, nil
	}, func(to, _ string) error { sent = append(sent, to); return nil }, func(h *cpuHost) error { return saveCPUStateWithDay(h.state, &h.win, h.day) })
	a.cpuDayOps = ops
	a.cpuRoundNow = func() time.Time { return at }
	a.cpuRoundSample = func(_ context.Context, h *cpuHost, now time.Time, _ bool, cfg *cpuwatch.Config) (*cpuwatch.Sample, error) {
		owner := "local-owner"
		if h.ssh != "" {
			owner = "ssh-owner"
		}
		return &cpuwatch.Sample{At: now, Threads: 12, Load: pressure.LoadAvg{Avg1: 20}, OverloadRatio: cfg.OverloadRatio, CPULoads: dayLoads(owner)}, nil
	}
	if err := a.cpuRound(context.Background(), &cfg); err != nil {
		t.Fatal(err)
	}
	if hosts[0].day.Minutes != 30 || hosts[1].day.Minutes != 29 {
		t.Fatalf("day state local=%+v ssh=%+v", hosts[0].day, hosts[1].day)
	}
	if strings.Join(sent, ",") != "lead,local-owner" {
		t.Fatalf("cpuRound sent to %v, want only local day recipients", sent)
	}
}

func TestLoadLimitStatsIgnoresUnneededRunValues(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stats.jsonl")
	if err := os.WriteFile(path, []byte(`{"run":"other",broken`+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	count := 0
	open := func(path string) (io.ReadCloser, error) { count++; return os.Open(path) }
	indexed, skipped, err := statsByRun([]string{path}, map[string]bool{"wanted": true}, open)
	if err != nil || skipped != 0 || len(indexed) != 0 || count != 1 {
		t.Fatalf("stats scan: indexed=%v skipped=%d opens=%d err=%v", indexed, skipped, count, err)
	}
}

func TestLoadLimitDoesNotCheckAliveAfterSent(t *testing.T) {
	at := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	a := &app{home: t.TempDir(), stateDir: t.TempDir()}
	h := &cpuHost{day: loadLimitDay{Date: at.Format(time.DateOnly), Minutes: 30, Sent: map[string]bool{"lead": true}}}
	aliveCalls := 0
	ops := dayOps(nil, func(string, string, string, time.Time, time.Time) (pastLoadResult, error) {
		return pastLoadResult{}, nil
	}, func(string, string) error { return nil }, func(*cpuHost) error { return nil })
	ops.alive = func() (map[string]session.Info, error) { aliveCalls++; return nil, nil }
	a.cpuDayOps = ops
	if err := runDay(t, a, h, at, 20, nil); err != nil {
		t.Fatal(err)
	}
	if aliveCalls != 0 {
		t.Fatalf("Alive called with no unsent recipients: %d", aliveCalls)
	}
}

func TestLoadLimitLiveRecipientsAndPastWindow(t *testing.T) {
	at := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	a := &app{home: t.TempDir(), stateDir: t.TempDir()}
	h := &cpuHost{day: loadLimitDay{Date: at.Format(time.DateOnly), Minutes: 29, Owners: map[string]float64{"A": 3}}}
	var pastCalls int
	var recipients []string
	ops := dayOps(map[string]session.Info{"A": {SocketPath: "sock"}}, func(_ string, _ string, _ string, since, until time.Time) (pastLoadResult, error) {
		pastCalls++
		if !since.Equal(time.Date(2026, 11, 27, 0, 0, 0, 0, time.UTC)) || !until.Equal(at.Add(time.Nanosecond)) {
			t.Fatalf("past-load window: %v .. %v", since, until)
		}
		return pastLoadResult{}, nil
	}, func(to, _ string) error { recipients = append(recipients, to); return nil }, func(*cpuHost) error { return nil })
	a.cpuDayOps = ops
	if err := runDay(t, a, h, at, 20, nil); err != nil {
		t.Fatal(err)
	}
	if pastCalls != 1 || strings.Join(recipients, ",") != "A" {
		t.Fatalf("live-recipient dispatch: past=%d recipients=%v", pastCalls, recipients)
	}
}

func TestLoadLimitMinuteInflectionAndQuietJoin(t *testing.T) {
	for n, want := range map[int]string{1: "минута", 2: "минуты", 4: "минуты", 5: "минут", 11: "минут", 21: "минута", 31: "минута"} {
		if got := russianMinutes(n); got != want {
			t.Errorf("%d: got %q want %q", n, got, want)
		}
	}
	if quietOnly(errors.Join(errQuiet, errors.New("send failed"))) {
		t.Fatal("joined send failure was treated as quiet only")
	}
	if !quietOnly(errors.Join(errQuiet, errQuiet)) {
		t.Fatal("quiet-only join was not recognized")
	}
}

func TestLoadLimitLongAndPartialLines(t *testing.T) {
	path := filepath.Join(t.TempDir(), "admissions.jsonl")
	data := append(bytes.Repeat([]byte{'x'}, loadLimitMaxLine+1), '\n')
	data = append(data, []byte(`{"past_load":`)...)
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	_, _, skipped, err := windowAdmissions([]string{path}, time.Time{}, time.Now(), func(path string) (io.ReadCloser, error) { return os.Open(path) })
	if err != nil {
		t.Fatal(err)
	}
	if skipped != 1 {
		t.Fatalf("long line count=%d, want exactly one; incomplete tail must not count", skipped)
	}
}

// Пустой список допусков назван словом: заголовок без строк читался как обрыв письма (17.12.2026).
func TestLoadLimitMessageSaysNoPastLoad(t *testing.T) {
	day := loadLimitDay{Date: "2026-12-17", Threshold: 12, Minutes: 5, Episodes: 1, Longest: 5}
	if got := day.message(nil, 0); !strings.Contains(got, "Допуски graft с --past-load: нет\nБитых строк") {
		t.Fatalf("пустой список допусков не назван:\n%s", got)
	}
	got := day.message([]pastLoadRow{{Project: "aguard", Count: 2, Reason: "срочно"}}, 0)
	if !strings.Contains(got, "Допуски graft с --past-load:\naguard\t2\tсрочно\n") {
		t.Fatalf("строки допусков изменились:\n%s", got)
	}
}

func TestLoadLimitMessageExplainsPastLoadWindowDuringQuietOverload(t *testing.T) {
	day := loadLimitDay{Date: "2026-12-17", Threshold: 12, Minutes: 5, Episodes: 1, Longest: 5, Night: &loadLimitDay{}}
	if got := day.message(nil, 0); !strings.Contains(got, "окно --past-load считается от полуночи") {
		t.Fatalf("письмо не объясняет границу --past-load:\n%s", got)
	}
}
