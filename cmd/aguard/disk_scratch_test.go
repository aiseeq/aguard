package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/aiseeq/aguard/internal/config"
	"github.com/aiseeq/aguard/internal/disk"
	"github.com/aiseeq/aguard/internal/prune"
	"github.com/aiseeq/aguard/internal/said"
)

// Хозяев s/<N> проход диска выводит из имён папок и транскриптов сессий.
func TestDiskFactsDerivesScratchpadOwnersFromDiskNames(t *testing.T) {
	const live, dead = "11111111-1111-4111-8111-111111111111", "22222222-2222-4222-8222-222222222222"
	home := t.TempDir()
	projects := filepath.Join(home, ".claude", "projects", "-x")
	for _, path := range []string{projects, filepath.Join(projects, live), filepath.Join(projects, dead)} {
		if err := os.MkdirAll(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{live, dead} {
		if err := os.WriteFile(filepath.Join(projects, id+".jsonl"), []byte("{}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cfg, err := config.Load(filepath.Join(home, "none.toml"), home, os.Getuid())
	if err != nil {
		t.Fatal(err)
	}
	cfg.ClaudeTmp.Projects = filepath.Join(home, ".claude", "projects")
	a, _ := quietObservedApp(t)
	a.home = home
	owners, err := a.diskOwners(&cfg)
	if err != nil {
		t.Fatal(err)
	}
	owners.Live = []disk.Session{{ID: live, Name: "alpha"}}
	owners.Projects = map[string]string{"-x": "x-master"}
	f := a.diskFacts(context.Background(), &cfg, owners, nil)
	liveScratch, deadScratch := prune.ScratchpadNumber(live), prune.ScratchpadNumber(dead)
	if !f.Owned[liveScratch] || !f.Owned[deadScratch] || !f.Live[liveScratch] || f.Live[deadScratch] {
		t.Fatalf("owners %v, live %v", f.Owned, f.Live)
	}
	pads := filepath.Join(home, ".cache", "claude-tmp", "claude-1000", "s")
	for number, want := range map[string]string{liveScratch: "alpha", deadScratch: "x-master", "000000000000": cfg.Lead} {
		if owner, why := owners.Of(filepath.Join(pads, number)); owner != want {
			t.Errorf("хозяин s/%s — %s (%s), want %s", number, owner, why, want)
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
	if _, err := said.NewTail(a.projects).Pass(st.Tail); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(a.dir("said"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := st.Save(filepath.Join(a.dir("said"), "state.json")); err != nil {
		t.Fatal(err)
	}
	owners, err := a.diskOwners(&cfg)
	if err != nil {
		t.Fatal(err)
	}
	if f := a.diskFacts(context.Background(), &cfg, owners, nil); f.Names[id] != "beta" {
		t.Fatalf("имена %v, журнал %s", f.Names, log)
	}
}
