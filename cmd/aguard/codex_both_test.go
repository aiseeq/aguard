package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/codexwatch"
)

func TestCodexBothTestCommand(t *testing.T) {
	a, _, _ := armedApp(t)
	var got []string
	a.bothSend = func(to string, _ bool, msg string) error {
		if !strings.Contains(msg, "проба") || !strings.Contains(msg, "ChatGPT") {
			t.Fatal(msg)
		}
		got = append(got, to)
		return nil
	}
	for _, args := range [][]string{{"both-test"}, {"both-test", "-to", "recipient"}} {
		if err := a.dispatch(t.Context(), "codex", args); err != nil {
			t.Fatal(err)
		}
	}
	if !slices.Equal(got, []string{"lead", "recipient"}) {
		t.Fatal(got)
	}
}

func bothApp(t *testing.T, now time.Time, age time.Duration) (*app, codexwatch.Config) {
	t.Helper()
	reset := now.Add(24 * time.Hour)
	a, _, cfg := twoAccounts(t, map[string]func(time.Time) (codexwatch.Reading, error){"work": limit(12, reset, 0), "personal": limit(32, reset, 0)})
	cfg.Mode = codexwatch.ModeAlert
	t.Cleanup(a.bothSources.Close)
	a.now = func() time.Time { return now }
	for i, acc := range cfg.Accounts {
		st := codexwatch.State{ResetsAt: reset, Samples: []codexwatch.Sample{{At: now.Add(-age), Used: float64(10 + 20*i)}}}
		if err := st.Save(filepath.Join(a.dir("codex"), acc.Name+".json")); err != nil {
			t.Fatal(err)
		}
	}
	for _, p := range []string{a.dir("said"), filepath.Join(a.home, ".local/state/worker"), filepath.Join(a.home, ".local/state/chooks")} {
		if err := os.MkdirAll(p, 0700); err != nil {
			t.Fatal(err)
		}
	}
	for _, p := range []string{filepath.Join(a.dir("said"), now.Format(time.DateOnly)+".jsonl"), filepath.Join(a.home, ".local/state/chooks/claim-check.jsonl")} {
		if err := os.WriteFile(p, nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	return a, cfg
}

func TestCodexBothFirstWindowDeliveryAndRestart(t *testing.T) {
	now := time.Date(2026, 12, 29, 15, 0, 0, 0, time.Local)
	a, cfg := bothApp(t, now, 2*time.Hour)
	var got []string
	a.bothSend = func(to string, _ bool, msg string) error {
		if !strings.Contains(msg, "мимо worker") {
			t.Fatal(msg)
		}
		got = append(got, to)
		if len(got) == 2 {
			return errQuiet
		}
		return nil
	}
	if err := a.codexRound(t.Context(), &cfg, false); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(a.dir("codex"), "both.json")
	st, err := codexwatch.LoadBoth(path)
	if err != nil || !st.Open || len(st.Pending) != 1 || st.Pending[0].To != "llmark-master" {
		t.Fatal(st, err)
	}
	a.bothSources.Close()
	restarted, _, _ := armedApp(t)
	restarted.home, restarted.stateDir = a.home, a.stateDir
	restarted.bothSend, restarted.codexRead, restarted.codexApproved = a.bothSend, a.codexRead, a.codexApproved
	defer restarted.bothSources.Close()
	restarted.now = func() time.Time { return now }
	for range 2 {
		now = now.Add(codexwatch.BothStep)
		if err := restarted.codexRound(t.Context(), &cfg, false); err != nil {
			t.Fatal(err)
		}
	}
	st, err = codexwatch.LoadBoth(path)
	if err != nil || len(st.Pending) != 0 || !slices.Equal(got, []string{"lead", "llmark-master", "llmark-master"}) {
		t.Fatal(st, got, err)
	}
}

func TestCodexBothKeyWithoutMeasurements(t *testing.T) {
	t.Run("нет ответа app-server", func(t *testing.T) {
		keyWithoutMeasurements(t, func(context.Context, string, string, time.Time) (codexwatch.Reading, error) {
			return codexwatch.Reading{}, errors.New("app-server недоступен")
		})
	})
	t.Run("замер без срока сброса", func(t *testing.T) {
		keyWithoutMeasurements(t, func(_ context.Context, _, _ string, at time.Time) (codexwatch.Reading, error) {
			return codexwatch.Reading{At: at, Used: 5}, nil
		})
	})
}

func keyWithoutMeasurements(t *testing.T, read func(context.Context, string, string, time.Time) (codexwatch.Reading, error)) {
	t.Helper()
	now := time.Date(2026, 12, 29, 15, 0, 0, 0, time.Local)
	a, cfg := bothApp(t, now, time.Hour)
	dir := filepath.Join(a.home, ".local/state/worker/1229-1459-test")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	row := `{"created":"` + now.Format(time.RFC3339) + `","account":"personal","account_pick":{"rule":"правило 1; work выпала: ключ кончается до задачи, 29.12 15:05 CET; обновить не вышло: нет ответа"}}`
	for file, data := range map[string]string{"job.json": row, "status.json": "{}"} {
		if err := os.WriteFile(filepath.Join(dir, file), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	var got []string
	a.bothSend = func(to string, _ bool, msg string) error {
		if !strings.Contains(msg, "work выпала") || !strings.Contains(msg, "нет ответа") || !strings.Contains(msg, "Задач за час — 1") {
			t.Fatal(msg)
		}
		got = append(got, to)
		return nil
	}
	a.codexRead = read
	for range 2 {
		if err := a.codexRound(t.Context(), &cfg, false); err == nil {
			t.Fatal("нет ошибки замера")
		}
	}
	if !slices.Equal(got, []string{"lead", "llmark-master"}) {
		t.Fatal(got)
	}
}

func TestCodexBothModes(t *testing.T) {
	for _, modes := range [][2]string{{"log", "alert"}, {"alert", "log"}, {"off", "alert"}, {"alert", "off"}} {
		now := time.Date(2026, 12, 29, 15, 0, 0, 0, time.Local)
		a, cfg := bothApp(t, now, time.Hour)
		cfg.Mode, cfg.BothMode = modes[0], modes[1]
		a.bothSend = func(string, bool, string) error { t.Fatal("отправка", modes); return nil }
		if err := a.codexRound(t.Context(), &cfg, false); err != nil {
			t.Fatal(err)
		}
		st, err := codexwatch.LoadBoth(filepath.Join(a.dir("codex"), "both.json"))
		if err != nil || len(st.Pending) > 0 || st.Open != slices.Contains(modes[:], "log") {
			t.Fatal(modes, st, err)
		}
	}
}

func TestCodexBothNoBackfillOrFailedReading(t *testing.T) {
	now := time.Date(2026, 12, 29, 15, 0, 0, 0, time.Local)
	a, cfg := bothApp(t, now, 4*time.Hour)
	a.bothSend = func(string, bool, string) error { t.Fatal("письмо о прошлом"); return nil }
	if err := a.codexRound(t.Context(), &cfg, false); err != nil {
		t.Fatal(err)
	}
	b, cfg := bothApp(t, now, time.Hour)
	b.bothSend = a.bothSend
	read := b.codexRead
	b.codexRead = func(ctx context.Context, bin, home string, at time.Time) (codexwatch.Reading, error) {
		if home == cfg.Accounts[0].Home {
			return codexwatch.Reading{}, errors.New("app-server недоступен")
		}
		return read(ctx, bin, home, at)
	}
	if err := b.codexRound(t.Context(), &cfg, false); err == nil {
		t.Fatal("нет ошибки замера")
	}
	st, err := codexwatch.LoadState(filepath.Join(b.dir("codex"), "personal.json"))
	if err != nil || len(st.Samples) != 2 {
		t.Fatal(st, err)
	}
}

// Файл said появляется с первым вызовом за день. Нет его ночью — вызовов не было, если said работает и сам их не помнит;
// иначе журнал потерян, и об отсутствии запусков судить нельзя.
func TestCodexBothSaidDayWithoutFile(t *testing.T) {
	noon := time.Date(2026, 12, 30, 9, 0, 0, 0, time.Local)
	night := time.Date(2026, 12, 30, 0, 30, 0, 0, time.Local)
	for name, tc := range map[string]struct {
		now, gone time.Time // gone — за какой день файла нет
		pass      time.Duration
		days      string
		broken    bool
		want      bool
	}{
		"сегодня вызовов не было":    {now: noon, gone: noon, pass: time.Minute, days: `["2026-12-29"]`, want: true},
		"вчера вызовов не было":      {now: night, gone: night.Add(-time.Hour), pass: time.Minute, days: `["2026-12-28"]`, want: true},
		"журнал дня пропал":          {now: noon, gone: noon, pass: time.Minute, days: `["2026-12-30"]`},
		"said стоит или выключен":    {now: noon, gone: noon, pass: time.Hour, days: `["2026-12-29"]`},
		"состояние said не читается": {now: noon, gone: noon, broken: true},
	} {
		t.Run(name, func(t *testing.T) {
			a, cfg := bothApp(t, tc.now, 2*time.Hour)
			var logs bytes.Buffer
			a.log = slog.New(slog.NewTextHandler(&logs, nil))
			for _, day := range []time.Time{tc.now, tc.now.Add(-140 * time.Minute)} {
				if err := os.WriteFile(filepath.Join(a.dir("said"), day.Format(time.DateOnly)+".jsonl"), nil, 0600); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Remove(filepath.Join(a.dir("said"), tc.gone.Format(time.DateOnly)+".jsonl")); err != nil {
				t.Fatal(err)
			}
			state := fmt.Sprintf(`{"pass":%q,"mode":"write","call_days":%s}`, tc.now.Add(-tc.pass).Format(time.RFC3339), tc.days)
			if tc.broken {
				state = "{"
			}
			if err := os.WriteFile(filepath.Join(a.dir("said"), "state.json"), []byte(state), 0600); err != nil {
				t.Fatal(err)
			}
			var got []string
			a.bothSend = func(_ string, _ bool, msg string) error {
				got = append(got, msg)
				return nil
			}
			if err := a.codexRound(t.Context(), &cfg, false); err != nil {
				t.Fatal(err)
			}
			postponed := strings.Contains(logs.String(), "не все запуски известны")
			if sent := len(got) > 0 && strings.Contains(got[0], "мимо worker"); sent != tc.want || postponed == tc.want {
				t.Fatalf("письма %q, журнал:\n%s", got, logs.String())
			}
		})
	}
}
