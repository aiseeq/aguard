package main

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/config"
	"github.com/aiseeq/aguard/internal/disk"
	"github.com/aiseeq/aguard/internal/prune"
	"github.com/aiseeq/aguard/internal/said"
)

// Хозяев s/<N> проход диска берёт из индекса ночной уборки; без годного индекса он предупреждает, а не хоронит сессии.
func TestDiskFactsTakesScratchpadOwnersFromIndex(t *testing.T) {
	const live, dead = "11111111-1111-4111-8111-111111111111", "22222222-2222-4222-8222-222222222222"
	home := t.TempDir()
	projects := filepath.Join(home, ".claude/projects/-x")
	if err := os.MkdirAll(projects, 0o700); err != nil {
		t.Fatal(err)
	}
	for id, n := range map[string]string{live: "111111111111", dead: "222222222222"} {
		line := `{"sessionId":"` + id + `","scratchpadDirectory":"` + filepath.Join(home, ".cache/claude-tmp/claude-1000/s", n) + `"}` + "\n"
		if err := os.WriteFile(filepath.Join(projects, id+".jsonl"), []byte(line), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cfg, err := config.Load(filepath.Join(home, "none.toml"), home, os.Getuid())
	if err != nil {
		t.Fatal(err)
	}
	var log bytes.Buffer
	a := &app{home: home, stateDir: filepath.Join(home, "state"), out: &log, log: slog.New(slog.NewTextHandler(&log, nil))}
	owners := &disk.Owners{Live: []disk.Session{{ID: live, Name: "alpha"}}, Lead: "lead"}
	index := filepath.Join(a.dir("claude-tmp"), "transcripts.json")
	if _, err := prune.NewReferencesState(context.Background(), home, filepath.Dir(projects), index, time.Now().Add(-48*time.Hour), func(context.Context) error { return nil }); err != nil {
		t.Fatal(err)
	}

	f := a.diskFacts(context.Background(), &cfg, owners, nil)
	if !f.Owned["111111111111"] || !f.Owned["222222222222"] || !f.Live["111111111111"] || f.Live["222222222222"] {
		t.Fatalf("хозяева %v, живые %v", f.Owned, f.Live)
	}
	if strings.Contains(log.String(), "хозяева s/<N>") {
		t.Fatalf("предупреждение при целом индексе: %s", log.String())
	}

	missed := time.Now().Add(-47 * time.Hour) // одна ночь пропущена
	if err := os.Chtimes(index, missed, missed); err != nil {
		t.Fatal(err)
	}
	if f := a.diskFacts(context.Background(), &cfg, owners, nil); !f.Owned["111111111111"] || !f.Indexed.Equal(missed.Truncate(0)) || log.Len() != 0 {
		t.Errorf("индекс позапрошлой ночи: хозяева %v, записан %v, журнал %s", f.Owned, f.Indexed, log.String())
	}
	stale := time.Now().Add(-49 * time.Hour) // уборка не проходит третьи сутки
	if err := os.Chtimes(index, stale, stale); err != nil {
		t.Fatal(err)
	}
	if f := a.diskFacts(context.Background(), &cfg, owners, nil); f.Owned != nil || !strings.Contains(log.String(), "старше двух суток") {
		t.Errorf("устаревший индекс: хозяева %v, журнал %s", f.Owned, log.String())
	}

	body, err := os.ReadFile(index)
	if err != nil {
		t.Fatal(err)
	}
	for name, spoil := range map[string]func() error{
		"битый":  func() error { return os.WriteFile(index, body[:len(body)/2], 0o600) },
		"пропал": func() error { return os.Remove(index) },
	} {
		log.Reset()
		if err := spoil(); err != nil {
			t.Fatal(err)
		}
		if f := a.diskFacts(context.Background(), &cfg, owners, nil); f.Owned != nil || !strings.Contains(log.String(), "хозяева s/<N>") {
			t.Errorf("индекс %s: хозяева %v, журнал %s", name, f.Owned, log.String())
		}
	}
}

// Имена сессий disk берёт из состояния said: его проход дописывает их, пока сессия жива.
func TestDiskFactsNamesFromSaid(t *testing.T) {
	const id = "33333333-3333-4333-8333-333333333333"
	a, log := quietObservedApp(t)
	a.projects = filepath.Join(a.home, ".claude", "projects")
	cfg, err := config.Load(filepath.Join(a.home, "none.toml"), a.home, os.Getuid())
	if err != nil {
		t.Fatal(err)
	}
	line := `{"type":"agent-name","agentName":"beta","sessionId":"` + id + `"}` + "\n"
	path := filepath.Join(a.projects, "-x", id+".jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	st, err := said.LoadState(filepath.Join(a.dir("said"), "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	st.Tail.Started = true // не первый проход: новый файл читается с начала
	if _, err := said.NewTail(a.projects).Pass(st.Tail, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(a.dir("said"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := st.Save(filepath.Join(a.dir("said"), "state.json")); err != nil {
		t.Fatal(err)
	}
	if f := a.diskFacts(context.Background(), &cfg, &disk.Owners{Lead: "lead"}, nil); f.Names[id] != "beta" {
		t.Fatalf("имена %v, журнал %s", f.Names, log)
	}
}
