package graftowner

import (
	"os"
	"path/filepath"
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
