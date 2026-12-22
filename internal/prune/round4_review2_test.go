package prune

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

// During a pause after the first unlink, the directory being removed is renamed
// away and an empty directory of the same name appears. The new one must stay.
func TestReviewOwnedTreeRmdirChecksOpenedInode(t *testing.T) {
	root := t.TempDir()
	victim := filepath.Join(root, "rm")
	if err := os.Mkdir(victim, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"a", "b"} {
		if err := os.WriteFile(filepath.Join(victim, n), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	swapped := false
	err := RemoveOwnedTree(context.Background(), victim, os.Getuid(), func(int64) error {
		if !swapped {
			swapped = true
			if err := os.Rename(victim, victim+".moved"); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(victim, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		return nil
	})
	if _, statErr := os.Lstat(victim); statErr != nil {
		t.Fatalf("new same-name directory removed: err=%v", err)
	}
	if err == nil {
		t.Fatal("no error reported")
	}
	t.Logf("err=%v", err)
}

func TestReviewSessionRmdirChecksOpenedInode(t *testing.T) {
	root := t.TempDir()
	const id = "12345678-1234-4234-8234-123456789abc"
	dir := filepath.Join(root, "-project", id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"a", "b"} {
		if err := os.WriteFile(filepath.Join(dir, n), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	swapped := false
	err := removeSessionPaced(root, "-project", id, func(context.Context) error { return nil }, context.Background(), &openedDirs{}, nil, func(int64) error {
		if !swapped {
			swapped = true
			if err := os.Rename(dir, dir+".moved"); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(dir, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		return nil
	})
	if _, statErr := os.Lstat(dir); statErr != nil {
		t.Fatalf("new same-name directory removed: err=%v", err)
	}
	t.Logf("err=%v", err)
}
