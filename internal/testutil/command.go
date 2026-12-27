package testutil

import (
	"os"
	"path/filepath"
	"testing"
)

// FakeCommand кладёт во временную папку команду name с телом на sh и возвращает PATH, где она первая.
func FakeCommand(t *testing.T, name, body string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+body+"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	return dir + string(os.PathListSeparator) + os.Getenv("PATH")
}
