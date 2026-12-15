package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestCleanOldPreservesNewAndForeignFiles(t *testing.T) {
	root := t.TempDir()
	nested := filepath.Join(root, "nested")
	empty := filepath.Join(root, "empty")
	if err := os.Mkdir(nested, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(empty, 0o700); err != nil {
		t.Fatal(err)
	}
	old := filepath.Join(nested, "old")
	newer := filepath.Join(root, "new")
	foreign := filepath.Join(nested, "foreign")
	for _, p := range []string{old, newer, foreign} {
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now()
	oldTime := now.Add(-48 * time.Hour)
	if err := os.Chtimes(old, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(foreign, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}
	foreignOwned := os.Chown(foreign, 65534, -1) == nil
	c := cleanOld(root, now.Add(-24*time.Hour), os.Getuid())
	wantFiles := 2
	if foreignOwned {
		wantFiles = 1
	}
	if c.failed != 0 || c.files != wantFiles {
		t.Fatalf("cleaned = %+v", c)
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatalf("old file remains: %v", err)
	}
	if _, err := os.Stat(newer); err != nil {
		t.Fatalf("new file removed: %v", err)
	}
	if foreignOwned {
		if _, err := os.Stat(foreign); err != nil {
			t.Fatalf("foreign file removed: %v", err)
		}
	}
	if _, err := os.Stat(empty); !os.IsNotExist(err) {
		t.Fatalf("empty folder remains: %v", err)
	}
}
