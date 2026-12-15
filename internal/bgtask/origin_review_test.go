package bgtask

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func reviewFixture(t *testing.T) (string, string, *Task, *OriginCache) {
	t.Helper()
	root := t.TempDir()
	file := filepath.Join(root, "project", "session.jsonl")
	if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
		t.Fatal(err)
	}
	return root, file, &Task{ID: "b1", Output: "/tmp/project/session/tasks/b1.output"}, &OriginCache{}
}

const reviewUse = `{"message":{"content":[{"type":"tool_use","id":"u1","input":{"command":"sleep 10"}}]}}` + "\n"
const reviewResult = `{"message":{"content":[{"type":"tool_result","tool_use_id":"u1"}]},"toolUseResult":{"backgroundTaskId": "b1","timedOutAfterMs":5}}` + "\n"

func TestOriginLazyStopsAndUsesResolved(t *testing.T) {
	root, file, task, cache := reviewFixture(t)
	data := reviewUse + reviewResult + strings.Repeat(`{"padding":"`+strings.Repeat("x", 1024)+`"}`+"\n", 4096)
	if err := os.WriteFile(file, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	first, err := FindOrigin(root, task, cache)
	if err != nil || first.Command != "sleep 10" || !first.Auto {
		t.Fatalf("first=%+v err=%v", first, err)
	}
	idx := cache.indexes[file]
	if idx.offset >= int64(len(data)) || idx.readBytes > 128<<10 {
		t.Fatalf("early lookup: offset=%d bytes=%d size=%d", idx.offset, idx.readBytes, len(data))
	}
	before := idx.readBytes
	if _, err = FindOrigin(root, task, cache); err != nil || idx.readBytes != before {
		t.Fatalf("resolved reread: before=%d after=%d err=%v", before, idx.readBytes, err)
	}
}

func TestOriginUsesAlreadyIndexedPairWithoutScanning(t *testing.T) {
	root, file, task, cache := reviewFixture(t)
	use1 := strings.Replace(reviewUse, `"type":"tool_use"`, `"type":"tool_use","name":"Bash"`, 1)
	use1 = strings.Replace(use1, `"input":{`, `"input":{"run_in_background":true,`, 1)
	use2 := strings.ReplaceAll(use1, "u1", "u2")
	result2 := strings.ReplaceAll(strings.ReplaceAll(reviewResult, "u1", "u2"), "b1", "b2")
	data := use2 + result2 + use1 + reviewResult + strings.Repeat("{}\n", 100000)
	if err := os.WriteFile(file, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := FindOrigin(root, task, cache); err != nil {
		t.Fatal(err)
	}
	idx := cache.indexes[file]
	before := idx.readBytes
	task.ID = "b2"
	got, err := FindOrigin(root, task, cache)
	if err != nil || got.Command != "sleep 10" || idx.readBytes-before != int64(len(use2)) {
		t.Fatalf("indexed pair=%+v extra bytes=%d err=%v", got, idx.readBytes-before, err)
	}
}

func TestOriginPartialUseOffsetAndMissingFile(t *testing.T) {
	root, file, task, cache := reviewFixture(t)
	use := strings.Replace(reviewUse, `"type":"tool_use"`, `"type":"tool_use","name":"Bash"`, 1)
	use = strings.Replace(use, `"input":{`, `"input":{"run_in_background":true,`, 1)
	split := len(use) / 2
	if err := os.WriteFile(file, []byte("{}\n"+use[:split]), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := FindOrigin(root, task, cache); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(file, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.WriteString(use[split:] + reviewResult); err != nil {
		t.Fatal(err)
	}
	if err = f.Close(); err != nil {
		t.Fatal(err)
	}
	got, err := FindOrigin(root, task, cache)
	if err != nil || got.Command != "sleep 10" {
		t.Fatalf("partial use=%+v err=%v", got, err)
	}
	if err = os.Remove(file); err != nil {
		t.Fatal(err)
	}
	if _, err = FindOrigin(root, task, cache); err != nil {
		t.Fatal(err)
	}
	if _, ok := cache.indexes[file]; ok {
		t.Fatal("removed transcript index retained")
	}
}

func TestOriginRewriteSameInode(t *testing.T) {
	for _, grow := range []bool{false, true} {
		t.Run(fmt.Sprint(grow), func(t *testing.T) {
			root, file, task, cache := reviewFixture(t)
			original := reviewUse + reviewResult
			if err := os.WriteFile(file, []byte(original), 0600); err != nil {
				t.Fatal(err)
			}
			if got, err := FindOrigin(root, task, cache); err != nil || got.Command != "sleep 10" {
				t.Fatalf("initial %+v %v", got, err)
			}
			changed := strings.Replace(original, "sleep 10", "sleep 20", 1)
			if grow {
				changed += strings.Repeat(" ", 1024)
			}
			if err := os.WriteFile(file, []byte(changed), 0600); err != nil {
				t.Fatal(err)
			}
			got, err := FindOrigin(root, task, cache)
			if err != nil || got.Command != "sleep 20" {
				t.Fatalf("rewrite %+v %v", got, err)
			}
		})
	}
}

func TestOriginRewrittenPartialResult(t *testing.T) {
	root, file, task, cache := reviewFixture(t)
	data := reviewUse + strings.TrimSuffix(reviewResult, "\n")
	if err := os.WriteFile(file, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	if got, err := FindOrigin(root, task, cache); err != nil || !got.Found {
		t.Fatalf("initial partial result=%+v err=%v", got, err)
	}
	changed := strings.Replace(data, `"b1"`, `"b2"`, 1)
	if err := os.WriteFile(file, []byte(changed), 0600); err != nil {
		t.Fatal(err)
	}
	got, err := FindOrigin(root, task, cache)
	if err != nil || got.Found {
		t.Fatalf("rewritten partial result=%+v err=%v", got, err)
	}
}

func TestOriginInvalidBlockAndSpacedResult(t *testing.T) {
	root, file, task, cache := reviewFixture(t)
	bad := `{"message":{"content":[{"type":"tool_use","id":"u1","input":{"command":"sleep 10"}},{"type":"tool_use","input":{"command":["pwd"]}}]}}` + "\n"
	if err := os.WriteFile(file, []byte(bad+reviewResult), 0600); err != nil {
		t.Fatal(err)
	}
	got, err := FindOrigin(root, task, cache)
	if err != nil || !got.Found || !got.Auto || got.Command != "" {
		t.Fatalf("invalid block %+v %v", got, err)
	}
}

func TestOriginSubagentCleanupAndListError(t *testing.T) {
	root, file, task, cache := reviewFixture(t)
	if err := os.WriteFile(file, []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, "project", "session", "subagents")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	sub := filepath.Join(dir, "agent-test.jsonl")
	if err := os.WriteFile(sub, []byte(reviewUse+reviewResult), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := FindOrigin(root, task, cache); err != nil {
		t.Fatal(err)
	}
	old := readOriginDir
	readOriginDir = func(string) ([]os.DirEntry, error) { return nil, errors.New("failed") }
	defer func() { readOriginDir = old }()
	if err := os.Remove(sub); err != nil {
		t.Fatal(err)
	}
	if _, err := FindOrigin(root, task, cache); err == nil {
		t.Fatal("missing listing error")
	}
	if _, ok := cache.indexes[sub]; !ok {
		t.Fatal("index removed on listing error")
	}
	readOriginDir = old
	if _, err := FindOrigin(root, task, cache); err != nil {
		t.Fatal(err)
	}
	if _, ok := cache.indexes[sub]; ok {
		t.Fatal("removed subagent index retained")
	}
}
