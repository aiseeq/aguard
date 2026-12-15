package bgtask

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestOriginIndexMemoryReview(t *testing.T) {
	if os.Getenv("AGUARD_BGTASK_MEMORY") != "1" {
		t.Skip("set AGUARD_BGTASK_MEMORY=1 for the 30000-pair measurement")
	}
	path := filepath.Join(t.TempDir(), "input.jsonl")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	w := bufio.NewWriter(f)
	for i := 0; i < 30000; i++ {
		fmt.Fprintf(w, "{\"message\":{\"content\":[{\"type\":\"tool_use\",\"id\":\"u%d\",\"name\":\"Bash\",\"input\":{\"run_in_background\":true,\"command\":\"true\"}}]}}\n", i)
		fmt.Fprintf(w, "{\"message\":{\"content\":[{\"type\":\"tool_result\",\"tool_use_id\":\"u%d\"}]},\"toolUseResult\":{\"backgroundTaskId\":\"b%d\"}}\n", i, i)
		fmt.Fprintf(w, "{\"message\":{\"content\":[{\"type\":\"tool_use\",\"id\":\"other%d\",\"name\":\"Read\",\"input\":{}}]}}\n", i)
	}
	if err := w.Flush(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	idx := newOriginIndex(info)
	if _, _, err = idx.read(path); err != nil {
		t.Fatal(err)
	}
	runtime.GC()
	runtime.ReadMemStats(&after)
	t.Logf("pairs=30000 irrelevant=30000 size=%d uses=%d results=%d HeapAlloc before=%d after=%d delta=%d limit_entries=%d tail=%d resolved_bytes=%d", info.Size(), len(idx.uses), len(idx.results), before.HeapAlloc, after.HeapAlloc, int64(after.HeapAlloc)-int64(before.HeapAlloc), maxOriginEntries, originTailLimit, maxOriginResolvedBytes)
	if len(idx.uses) != 30000 || len(idx.results) != 30000 {
		t.Fatalf("index sizes uses=%d results=%d", len(idx.uses), len(idx.results))
	}
	runtime.KeepAlive(idx)
}

func TestOriginMapAndTailLimits(t *testing.T) {
	m := make(map[int]bool)
	for i := 0; i < maxOriginEntries+10; i++ {
		makeOriginRoom(m)
		m[i] = true
	}
	if len(m) != maxOriginEntries {
		t.Fatalf("index entries=%d", len(m))
	}
	root, file, task, cache := reviewFixture(t)
	if err := os.WriteFile(file, []byte(`{"other":"`+strings.Repeat("x", 4<<20)), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := FindOrigin(root, task, cache); err != nil {
		t.Fatal(err)
	}
	idx := cache.indexes[file]
	if cap(idx.tail) > originTailLimit || idx.tailSize <= originTailLimit {
		t.Fatalf("tail capacity=%d total=%d", cap(idx.tail), idx.tailSize)
	}
}

func TestOriginIndexOverflowRestartsForFirstResult(t *testing.T) {
	root, file, task, cache := reviewFixture(t)
	f, err := os.Create(file)
	if err != nil {
		t.Fatal(err)
	}
	w := bufio.NewWriter(f)
	if _, err := w.WriteString(reviewUse + reviewResult); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < maxOriginEntries+2; i++ {
		fmt.Fprintf(w, "{\"message\":{\"content\":[{\"type\":\"tool_result\",\"tool_use_id\":\"other%d\"}]},\"toolUseResult\":{\"backgroundTaskId\":\"other%d\"}}\n", i, i)
	}
	duplicate := strings.Replace(reviewResult, `"timedOutAfterMs":5`, `"timedOutAfterMs":0`, 1)
	if _, err := w.WriteString(duplicate); err != nil {
		t.Fatal(err)
	}
	if err := w.Flush(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	missing := *task
	missing.ID = "absent"
	if _, err := FindOrigin(root, &missing, cache); err != nil {
		t.Fatal(err)
	}
	idx := cache.indexes[file]
	if !idx.overflow || len(idx.results) > maxOriginEntries {
		t.Fatalf("overflow=%v results=%d", idx.overflow, len(idx.results))
	}
	got, err := FindOrigin(root, task, cache)
	if err != nil || !got.Auto || got.Command != "sleep 10" {
		t.Fatalf("first after overflow=%+v %v", got, err)
	}
}
