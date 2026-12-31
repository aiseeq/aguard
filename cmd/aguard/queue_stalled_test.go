package main

import (
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/queue"
	"github.com/aiseeq/akit/v2/session"
)

func writeStalledFile(t *testing.T, dir, name, body string) {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func stalledTicket(dir, slug, prio string) queue.Ticket {
	return queue.Ticket{Key: "p/" + slug, Project: "p", Dir: dir, Slug: slug, Path: "docs/tasks/" + slug + ".md", Prio: prio, Diff: "HUNT",
		Status: queue.StatusWorking, Executor: "p-master", Master: "p-master", Created: time.Date(2026, 12, 1, 9, 0, 0, 0, time.Local)}
}

// Дело стоит по записям тикетов проекта и отдельного журнала; закрытые тикеты показывают, что мастер работал.
func TestQueueWorksReadsTicketsAndJournal(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.Local)
	other := "# B\n\n## Журнал\n- 2026-12-28 10:00 note — p-master: шаг\n- 2026-12-29 09:00 готово — p-master\n"
	writeStalledFile(t, dir, "docs/tasks/b.md", other)
	writeStalledFile(t, dir, "docs/tasks/a.md", "# A\n\nЖурнал: `docs/tasks-archive/journals/a.md`, соседний `docs/tasks-archive/journals/b.md`\n\n## Журнал\n- 2026-12-22 18:20 в работе — p-master\n")
	writeStalledFile(t, dir, "docs/tasks-archive/journals/a.md", "### Исходы (27.12 13:51)\n")
	writeStalledFile(t, dir, "docs/tasks-archive/journals/b.md", "### Чужой журнал (29.12 11:00)\n")
	a, b := stalledTicket(dir, "a", "HIGH"), stalledTicket(dir, "b", "HIGH")
	b.Status = "готово"
	gone, foreign := stalledTicket(dir, "gone", "HIGH"), stalledTicket(filepath.Join(dir, "x"), "x", "HIGH")
	works, err := queueWorks(t.Context(), []queue.Ticket{a}, []queue.Ticket{a, b, gone, foreign}, func(*queue.WorkFile) bool { return false }, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(works) != 1 || works[0].Ticket.Slug != "a" || works[0].Step.Format("02.01 15:04") != "27.12 13:51" || works[0].Since.Format("02.01") != "29.12" {
		t.Fatalf("дела %+v", works)
	}
}

func TestQueuePassesByGate(t *testing.T) {
	home := t.TempDir()
	dir, gate := filepath.Join(home, "git", "p"), filepath.Join(home, "gate.json")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	a := &app{home: home, reg: session.ForHome(home), log: slog.New(slog.DiscardHandler)}
	now := time.Now()
	for level, want := range map[queue.Level]string{queue.LevelHigh: "HIGH", queue.LevelLow: "HIGH MED"} {
		g := queue.UserGate(level, map[string]queue.Level{filepath.Join(home, "git"): level}, queue.Rest{}, now)
		g.At, g.Live = now, []string{"p"}
		if err := g.Write(gate); err != nil {
			t.Fatal(err)
		}
		var got []string
		passes := a.queuePasses(gate, now)
		for _, prio := range []string{"HIGH", "MED"} {
			if passes(stalledTicket(dir, "a", prio)) {
				got = append(got, prio)
			}
		}
		if strings.Join(got, " ") != want {
			t.Errorf("планка %v: проходят %s, нужно %s", level, got, want)
		}
	}
}
