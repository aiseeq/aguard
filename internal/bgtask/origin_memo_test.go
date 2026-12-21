package bgtask

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func memoPair(command string) string {
	return fmt.Sprintf("{\"type\":\"assistant\",\"timestamp\":\"2026-10-25T10:00:02Z\",\"message\":{\"role\":\"assistant\",\"content\":[{\"type\":\"tool_use\",\"id\":\"u1\",\"name\":\"Bash\",\"input\":{\"command\":%q}}]}}\n", command) + memoResult
}

const memoResult = `{"type":"user","timestamp":"2026-10-25T10:00:01Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"u1","content":"done"}]},"toolUseResult":{"backgroundTaskId":"b1"}}` + "\n"

func memoFile(t *testing.T, path, data string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
}

func memoFind(t *testing.T, root string, task *Task, cache *OriginCache, found bool, command string) Origin {
	t.Helper()
	o, err := FindOrigin(root, task, cache)
	if err != nil || o.Found != found || o.Command != command {
		t.Fatalf("origin = %+v, err = %v; want found=%v command=%q", o, err, found, command)
	}
	return o
}

func TestOriginMemoLateUse(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "project", "s1.jsonl")
	task := &Task{ID: "b1", Output: "/tmp/project/s1/tasks/b1.output"}
	cache := &OriginCache{}
	memoFile(t, path, memoResult)
	memoFind(t, root, task, cache, true, "")
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fmt.Fprint(f, memoPair("sleep 60")[:len(memoPair("sleep 60"))-len(memoResult)]); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	memoFind(t, root, task, cache, true, "sleep 60")
}

func TestOriginMemoSameID(t *testing.T) {
	root := t.TempDir()
	memoFile(t, filepath.Join(root, "project", "s1.jsonl"), memoPair("first"))
	memoFile(t, filepath.Join(root, "project", "s2.jsonl"), memoPair("second"))
	a := Task{ID: "b1", Output: "/tmp/project/s1/tasks/b1.output"}
	b := Task{ID: "b1", Output: "/tmp/project/s2/tasks/b1.output"}
	cache := &OriginCache{}
	memoFind(t, root, &a, cache, true, "first")
	memoFind(t, root, &b, cache, true, "second")
	cache.RetainTasks([]Task{a, b})
	memoFind(t, root, &a, cache, true, "first")
	cache.RetainTasks([]Task{b})
	memoFind(t, root, &a, cache, true, "first")
}

func TestOriginMemoSourceChanged(t *testing.T) {
	for _, mode := range []string{"replace", "delete", "truncate"} {
		t.Run(mode, func(t *testing.T) {
			root := t.TempDir()
			path := filepath.Join(root, "project", "s1.jsonl")
			task := &Task{ID: "b1", Output: "/tmp/project/s1/tasks/b1.output"}
			cache := &OriginCache{}
			memoFile(t, path, memoPair("first long command"))
			memoFind(t, root, task, cache, true, "first long command")
			switch mode {
			case "replace":
				other := filepath.Join(root, "project", "new.jsonl")
				memoFile(t, other, memoPair("second extended replacement command"))
				if err := os.Rename(other, path); err != nil {
					t.Fatal(err)
				}
			case "delete":
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
			case "truncate":
				memoFile(t, path, memoPair("x"))
			}
			if mode == "delete" {
				memoFind(t, root, task, cache, false, "")
			} else if mode == "replace" {
				memoFind(t, root, task, cache, true, "second extended replacement command")
			} else {
				memoFind(t, root, task, cache, true, "x")
			}
		})
	}
}

func TestOriginMemoPathsIndependent(t *testing.T) {
	root := t.TempDir()
	memoFile(t, filepath.Join(root, "project", "s1.jsonl"), memoPair("first"))
	task := &Task{ID: "b1", Output: "/tmp/project/s1/tasks/b1.output"}
	cache := &OriginCache{}
	first := memoFind(t, root, task, cache, true, "first")
	original := first.Paths[0]
	first.Paths[0] = "damaged first"
	second := memoFind(t, root, task, cache, true, "first")
	if second.Paths[0] != original {
		t.Fatalf("first result changed cache: %v", second.Paths)
	}
	second.Paths[0] = "damaged second"
	third := memoFind(t, root, task, cache, true, "first")
	if third.Paths[0] != original {
		t.Fatalf("cached result changed cache: %v", third.Paths)
	}
}
