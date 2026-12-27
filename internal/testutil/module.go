package testutil

import (
	"os"
	"path/filepath"
	"testing"
)

// ModuleRoot — папка go.mod над рабочей папкой теста.
func ModuleRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("не найден корень Go-модуля")
		}
		dir = parent
	}
}
