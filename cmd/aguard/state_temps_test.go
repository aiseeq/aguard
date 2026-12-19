package main

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/record"
)

// Брошенные временные файлы всех наших писателей уходят, свежие и обычные файлы состояния остаются.
func TestSweepStateTemps(t *testing.T) {
	root, now := t.TempDir(), time.Now()
	for name, stays := range map[string]bool{
		"track/.state.json.123": false, "sigguard/.cursor-9": false, "io/.journal-lag-77": false, "io/kwin.cursor.5.tmp": false,
		"gui/slices/x.json-42.tmp": false, "gui/journal-0291bad6-tmp.json": false, "gui/journal-0291bad6.json": true, "forkguard/decision-state-1.tmp": false, "io/cases.jsonl.8.part": false,
		"forkguard/.decisions.lock": true, "ceiling/.ceiling.lock": true, "io/cases.jsonl": true, "memory/2026-12-01.jsonl.gz": true,
		"agent-data/2026-12-01.txt": true, "debug/hwm-20261211-12": true, "orphans/journal.log.1": true, "io/series.jsonl.tmp": true,
		"io/fresh/.state.json.4": true,
		// Корзина транскриптов — чужие имена: уходят только сверенные с базой файлы и только целой сессией.
		"transcript-rotate/trash/20261201T120000.000000000Z/.claude/projects/-p/s/tool-results/out-tmp.json": true,
		"transcript-rotate/trash/20261201T120000.000000000Z/.claude/projects/-p/s/tool-results/.out-12":      true,
		"transcript-rotate/.state.json.7": false,
	} {
		path := filepath.Join(root, name)
		writeIOFile(t, path, "x")
		age := 2 * stateTempAge
		if filepath.Dir(name) == "io/fresh" {
			age = stateTempAge / 2
		}
		if err := os.Chtimes(path, now.Add(-age), now.Add(-age)); err != nil {
			t.Fatal(err)
		}
		if err := sweepStateTemps(root, now); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(path); (err == nil) != stays {
			t.Errorf("%s: %v", name, err)
		}
	}
	// Уборка идёт из цикла демона.
	old := filepath.Join(root, "track", ".state.json.5")
	writeIOFile(t, old, "x")
	if err := os.Chtimes(old, now.Add(-2*stateTempAge), now.Add(-2*stateTempAge)); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	(&app{stateDir: root, log: slog.New(slog.DiscardHandler)}).hwmLoop(ctx, "")
	if _, err := os.Stat(old); err == nil {
		t.Error("цикл демона не убрал временный файл")
	}
	// Имя, которое даёт наша атомарная запись, попадает под шаблон.
	var seen string
	err := record.WriteFileAtomicFunc(filepath.Join(root, "state.json"), 0o600, func(io.Writer) error {
		names, err := filepath.Glob(filepath.Join(root, ".state.json.*"))
		if len(names) == 1 {
			seen = filepath.Base(names[0])
		}
		return err
	})
	if err != nil || !stateTempRE.MatchString(seen) {
		t.Errorf("временный файл %q: %v", seen, err)
	}
}
