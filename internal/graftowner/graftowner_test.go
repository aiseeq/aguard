package graftowner

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestResolveRepoAndTask(t *testing.T) {
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, "git", "shop"), 0o700); err != nil {
		t.Fatal(err)
	}
	var got string
	master, task, err := Resolve("shop:e2e-admin", home, func(dir string) (string, error) { got = dir; return "shop-master", nil })
	if err != nil || master != "shop-master" || task != "e2e-admin" || got != filepath.Join(home, "git", "shop") {
		t.Fatalf("Resolve = %q %q %v, dir %q", master, task, err, got)
	}
	master, task, err = Resolve("missing:e2e", home, func(string) (string, error) { return "", nil })
	if err != nil || master != "" || task != "e2e" {
		t.Fatalf("unknown repo = %q %q %v", master, task, err)
	}
	master, task, err = Resolve("shop:", home, func(string) (string, error) { return "shop-master", nil })
	if err != nil || master != "shop-master" || task != "" {
		t.Fatalf("empty task repo owner = %q %q %v", master, task, err)
	}
}

func TestResolveAndResolveRepoShareExistingCandidates(t *testing.T) {
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, "work", "reports"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(home, "git"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "git", "reports"), nil, 0o600); err != nil { // файл с именем проекта не перекрывает checkout в ~/work
		t.Fatal(err)
	}
	for _, resolve := range []func(string, string, func(string) (string, error)) (string, string, error){
		func(kind, home string, nameFor func(string) (string, error)) (string, string, error) {
			return Resolve("reports:test", home, nameFor)
		},
		func(kind, home string, nameFor func(string) (string, error)) (string, string, error) {
			return ResolveRepo(kind, "test", home, nameFor)
		},
	} {
		var dirs []string
		master, task, err := resolve("reports", home, func(dir string) (string, error) {
			dirs = append(dirs, dir)
			return "office-master", nil
		})
		if err != nil || master != "office-master" || task != "test" || !slices.Equal(dirs, []string{filepath.Join(home, "work", "reports")}) {
			t.Fatalf("resolve existing work checkout = %q %q %v, dirs=%v", master, task, err, dirs)
		}
	}
	called := false
	master, task, err := ResolveRepo("missing", "test", home, func(string) (string, error) { called = true; return "wrong", nil })
	if err != nil || master != "" || task != "test" || called {
		t.Fatalf("missing checkout = %q %q %v, nameFor called=%v", master, task, err, called)
	}
}

// Каталог с одним именем и в ~/git, и в ~/work: чей он, не угадать, и хозяина нет.
func TestResolveRepoAmbiguousHasNoOwner(t *testing.T) {
	home := t.TempDir()
	for _, root := range []string{"git", "work"} {
		if err := os.MkdirAll(filepath.Join(home, root, "x"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	nameFor := func(string) (string, error) { return "x-master", nil }
	if master, task, err := ResolveRepo("x", "test", home, nameFor); err != nil || master != "" || task != "test" {
		t.Errorf("ResolveRepo = %q %q %v", master, task, err)
	}
	if master, task, err := Resolve("x:test", home, nameFor); err != nil || master != "" || task != "test" {
		t.Errorf("Resolve = %q %q %v", master, task, err)
	}
}

// Службы самого worker — не бойцы: поиск владельца идёт мимо них к сессии выше.
func TestResolveParentOwnerWorkerServices(t *testing.T) {
	for unit, want := range map[string]ParentOwner{
		"worker-job-1207-owner.service": {Master: "shop-master", Label: "1207-owner", Worker: true},
		"worker-settle.service":         {Master: "lead"},
		"worker-prune.service":          {Master: "lead"},
	} {
		chain := []Process{{Cgroup: "/user.slice/agents.slice/" + unit}, {Cgroup: "/user.slice/agents.slice/agent-lead-41.scope"}}
		got, ok, err := ResolveParentOwner(chain, func(string) (string, string, error) { return "shop-master", "1207-owner", nil })
		if err != nil || !ok || got != want {
			t.Errorf("%s: %+v %v %v, ждали %+v", unit, got, ok, err, want)
		}
	}
}
