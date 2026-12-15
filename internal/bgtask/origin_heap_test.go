package bgtask

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"
	"time"
)

// TestOriginIndexRealHeap reads real transcripts only when explicitly requested.
func TestOriginIndexRealHeap(t *testing.T) {
	if os.Getenv("AGUARD_BGTASK_HEAP") != "1" {
		t.Skip("set AGUARD_BGTASK_HEAP=1 for the local, read-only transcript measurement")
	}
	root := filepath.Join(os.Getenv("HOME"), ".claude", "projects")
	type file struct {
		path string
		size int64
	}
	var files []file
	if manifest := os.Getenv("AGUARD_BGTASK_HEAP_FILES"); manifest != "" {
		data, err := os.ReadFile(manifest)
		if err != nil {
			t.Fatal(err)
		}
		for _, path := range strings.Split(strings.TrimSpace(string(data)), "\n") {
			info, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			files = append(files, file{path, info.Size()})
		}
	} else {
		cutoff := time.Now().Add(-48 * time.Hour)
		err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".jsonl") {
				return nil
			}
			info, err := entry.Info()
			if err != nil {
				return err
			}
			if info.Mode().IsRegular() && !info.ModTime().Before(cutoff) {
				files = append(files, file{path, info.Size()})
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		sort.Slice(files, func(i, j int) bool {
			if files[i].size == files[j].size {
				return files[i].path < files[j].path
			}
			return files[i].size > files[j].size
		})
	}
	if len(files) < 5 {
		t.Fatalf("only %d recent transcripts", len(files))
	}
	files = files[:5]
	heap := func() uint64 { runtime.GC(); var m runtime.MemStats; runtime.ReadMemStats(&m); return m.HeapInuse }
	before := heap()
	heapStart := before
	indexes := make([]*originIndex, 0, 5)
	for i, f := range files {
		info, err := os.Stat(f.path)
		if err != nil {
			t.Fatal(err)
		}
		idx := newOriginIndex(info)
		if _, _, err := idx.read(f.path); err != nil {
			t.Fatal(err)
		}
		indexes = append(indexes, idx)
		after := heap()
		fmt.Printf("INDEX_HEAP file=%d path=%q selected_bytes=%d current_bytes=%d heap_before=%d heap_after=%d delta=%d cumulative=%d uses=%d results=%d read_bytes=%d\n", i+1, f.path, f.size, info.Size(), before, after, int64(after)-int64(before), int64(after)-int64(heapStart), len(idx.uses), len(idx.results), idx.readBytes)
		before = after
	}
	runtime.KeepAlive(indexes)
}
