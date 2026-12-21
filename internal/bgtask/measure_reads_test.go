package bgtask

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// readChars counts bytes returned by read(2), including reads served from the page cache.
func readChars(t *testing.T) (int64, int64) {
	t.Helper()
	data, err := os.ReadFile("/proc/self/io")
	if err != nil {
		t.Fatal(err)
	}
	for line := range strings.SplitSeq(string(data), "\n") {
		if value, ok := strings.CutPrefix(line, "rchar: "); ok {
			n, err := strconv.ParseInt(value, 10, 64)
			if err != nil {
				t.Fatal(err)
			}
			return n, int64(len(data))
		}
	}
	t.Fatal("rchar missing from /proc/self/io")
	return 0, 0
}

func TestOriginReadVolume(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "project", "session.jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	for range 128 {
		b.WriteString(`{"padding":"` + strings.Repeat("x", 1024) + `"}` + "\n")
	}
	for i := range 3 {
		fmt.Fprintf(&b, "{\"type\":\"assistant\",\"timestamp\":\"2026-10-25T10:00:02Z\",\"message\":{\"role\":\"assistant\",\"content\":[{\"type\":\"tool_use\",\"id\":\"u%d\",\"name\":\"Bash\",\"input\":{\"command\":\"cmd%d\",\"description\":\"desc%d\"}}]}}\n", i, i, i)
		fmt.Fprintf(&b, "{\"type\":\"user\",\"timestamp\":\"2026-10-25T10:00:03Z\",\"message\":{\"role\":\"user\",\"content\":[{\"type\":\"tool_result\",\"tool_use_id\":\"u%d\",\"content\":\"done\"}]},\"toolUseResult\":{\"backgroundTaskId\":\"b%d\",\"timedOutAfterMs\":%d}}\n", i, i, i)
	}
	if err := os.WriteFile(path, []byte(b.String()), 0600); err != nil {
		t.Fatal(err)
	}
	measure := func(memo bool) (int64, int64) {
		cache := &OriginCache{}
		start, overhead := readChars(t)
		var first int64
		for pass := range 5 {
			for i := range 3 {
				id := fmt.Sprintf("b%d", i)
				task := &Task{ID: id, Output: fmt.Sprintf("/tmp/project/session/tasks/%s.output", id)}
				got, err := FindOrigin(root, task, cache)
				if err != nil || !got.Found || got.Auto != (i > 0) || got.Command != fmt.Sprintf("cmd%d", i) || got.Description != fmt.Sprintf("desc%d", i) || got.Agent != "" {
					t.Fatalf("pass %d task %d: %+v %v", pass, i, got, err)
				}
				if !memo {
					delete(cache.origins, originKey{task.ID, task.Output})
				}
			}
			if pass == 0 {
				n, size := readChars(t)
				first = n - start - overhead
				overhead += size
			}
		}
		end, _ := readChars(t)
		return first, end - start - overhead
	}
	_, before := measure(false)
	first, after := measure(true)
	t.Logf("fixture=%d bytes, five passes x three tasks: before=%d after=%d, first pass=%d bytes", b.Len(), before, after, first)
	if after-first > 16*1024 || before <= after {
		t.Fatalf("repeated passes read %d bytes; before=%d after=%d", after-first, before, after)
	}
}

func TestOriginMemoRetainAndRetry(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "project", "session", "subagents")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "agent-child.jsonl")
	task := &Task{ID: "b1", Output: "/tmp/project/session/tasks/b1.output"}
	cache := &OriginCache{}
	if o, err := FindOrigin(root, task, cache); err != nil || o.Found {
		t.Fatalf("missing origin: %+v %v", o, err)
	}
	data := `{"type":"assistant","timestamp":"2026-10-25T10:00:02Z","message":{"role":"assistant","content":[{"type":"tool_use","id":"u1","name":"Bash","input":{"command":"sleep 1","description":"wait"}}]}}` + "\n" +
		`{"type":"user","timestamp":"2026-10-25T10:00:03Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"u1","content":"done"}]},"toolUseResult":{"backgroundTaskId":"b1","timedOutAfterMs":10}}` + "\n"
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	want, err := FindOrigin(root, task, cache)
	if err != nil || !want.Found || !want.Auto || want.Command != "sleep 1" || want.Agent != "child" {
		t.Fatalf("found origin: %+v %v", want, err)
	}
	cache.RetainTasks([]Task{*task})
	got, err := FindOrigin(root, task, cache)
	if err != nil || !got.Found || got.Auto != want.Auto || got.Command != want.Command || got.Agent != want.Agent {
		t.Fatalf("cached origin: %+v %v", got, err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	cache.RetainTasks(nil)
	if got, err = FindOrigin(root, task, cache); err != nil || got.Found {
		t.Fatalf("origin after task removal: %+v %v", got, err)
	}
}
