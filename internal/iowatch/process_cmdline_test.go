package iowatch

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// Процесс, переписавший свой заголовок, отдаёт cmdline с длинным хвостом нулей: в кэше остаётся только сама строка.
func TestProcessCommandDoesNotRetainPadding(t *testing.T) {
	root := t.TempDir()
	const size = 2 << 20
	writeFile(t, filepath.Join(root, "41", "cmdline"), "worker"+strings.Repeat("\x00", size))
	if err := os.Symlink("/", filepath.Join(root, "41", "cwd")); err != nil {
		t.Fatal(err)
	}
	r := newProcessReader(root)
	r.procs[41] = &procEntry{}
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	line, _, err := r.processCommand(41)
	if err != nil || line != "worker" {
		t.Fatalf("command: %q, %v", line, err)
	}
	runtime.GC()
	runtime.ReadMemStats(&after)
	runtime.KeepAlive(r)
	if after.HeapAlloc > before.HeapAlloc+size/4 {
		t.Fatalf("command retained its padding: before=%d after=%d", before.HeapAlloc, after.HeapAlloc)
	}
}
