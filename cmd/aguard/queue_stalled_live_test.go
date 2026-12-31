package main

import (
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/config"
	"github.com/aiseeq/aguard/internal/queue"
	"github.com/aiseeq/akit/v2/session"
)

// TestQueueStalledBacktestLive прогоняет письма о стоящих делах за 14 прошлых дней по настоящим журналам, только чтение.
// Все мастера считаются живыми, планка — нынешняя, боец работает от строки запуска до строки исхода.
func TestQueueStalledBacktestLive(t *testing.T) {
	if os.Getenv("AGUARD_LIVE_STALLED") != "1" {
		t.Skip("AGUARD_LIVE_STALLED=1 — прогон по настоящим журналам")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(config.Path(home), home, os.Getuid())
	if err != nil {
		t.Fatal(err)
	}
	a := &app{home: home, stateDir: t.TempDir(), uid: os.Getuid(), reg: session.ForHome(home), log: slog.New(slog.DiscardHandler), out: t.Output()}
	now := time.Now()
	tickets, err := a.cachedQueueTickets(t.Context(), &cfg, now)
	if err != nil {
		t.Fatal(err)
	}
	projects := map[string][]queue.WorkFile{}
	for i := range tickets {
		projects[tickets[i].Dir] = nil
	}
	differ := 0
	for dir := range projects {
		if projects[dir], err = readWorkFiles(t.Context(), dir, tickets, now); err != nil {
			t.Fatal(err)
		}
		for i := range projects[dir] {
			if f := projects[dir][i].Until(now); f.Ticket.Status != projects[dir][i].Ticket.Status {
				differ++
			}
		}
	}
	t.Logf("тикетов %d, статус журнала расходится с шапкой у %d", len(tickets), differ)
	var state queue.State
	passes := a.queuePasses(cfg.Queue.Gate, now)
	letters, admin := map[string]int{}, map[string]int{}
	for back := 14; back >= 0; back-- {
		at := time.Date(now.Year(), now.Month(), now.Day()-back, 10, 0, 0, 0, now.Location())
		if back == 0 {
			at = now
		}
		past := map[string][]queue.WorkFile{}
		var ts []queue.Ticket
		for _, dir := range slices.Sorted(maps.Keys(projects)) {
			for i := range projects[dir] {
				f := projects[dir][i].Until(at)
				past[dir] = append(past[dir], f)
				ts = append(ts, f.Ticket)
			}
		}
		view := queue.View{Now: at, Lead: cfg.Lead, Passes: passes,
			Alive: func(string) bool { return true }, Serious: func(string) bool { return true },
			Works: func(_ string, begun []queue.Ticket) ([]queue.Work, bool) {
				var out []queue.Work
				dirs, wanted := map[string]bool{}, map[string]bool{}
				for i := range begun {
					dirs[begun[i].Dir], wanted[begun[i].Key] = true, true
				}
				for dir := range dirs {
					for _, w := range queue.Works(past[dir], (*queue.WorkFile).Running) {
						if wanted[w.Ticket.Key] {
							out = append(out, w)
						}
					}
				}
				return out, true
			}}
		for _, n := range state.Step(ts, view) {
			state.Confirm(n, view)
			switch n.Kind {
			case queue.KindStalled:
				letters[n.To]++
				t.Logf("%s → %s\n%s", at.Format("02.01 15:04"), n.To, n.Line)
			case queue.KindStalledAdmin:
				admin[n.To]++
				t.Logf("%s → %s\n%s", at.Format("02.01 15:04"), n.To, n.Line)
			}
		}
	}
	t.Logf("писем за 15 дней: %v; строк админам: %v; состояние %s", letters, admin, filepath.Base(cfg.Queue.Gate))
}
