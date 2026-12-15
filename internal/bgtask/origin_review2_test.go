package bgtask

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestOriginShrinkBeyondCursor(t *testing.T) {
	root, file, task, cache := reviewFixture(t)
	result := strings.Replace(reviewResult, `"timedOutAfterMs":5`, `"timedOutAfterMs":5,"padding":"`+strings.Repeat("x", 800)+`"`, 1)
	data := reviewUse + result + strings.Repeat("{}\n", 300)
	if err := os.WriteFile(file, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	if got, err := FindOrigin(root, task, cache); err != nil || !got.Auto || got.Command != "sleep 10" {
		t.Fatalf("first=%+v %v", got, err)
	}
	changed := strings.Replace(strings.Replace(reviewUse+result, "sleep 10", "sleep 20", 1), `"timedOutAfterMs":5`, `"timedOutAfterMs":0`, 1)
	if int64(len(changed)) < cache.indexes[file].offset {
		t.Fatal("fixture must shrink without passing cursor")
	}
	if err := os.WriteFile(file, []byte(changed), 0600); err != nil {
		t.Fatal(err)
	}
	got, err := FindOrigin(root, task, cache)
	if err != nil || got.Auto || got.Command != "sleep 20" {
		t.Fatalf("after shrink=%+v %v", got, err)
	}
}

func TestOriginListErrorStillSearchesMain(t *testing.T) {
	root, file, task, cache := reviewFixture(t)
	if err := os.WriteFile(file, []byte(reviewUse+reviewResult), 0600); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, "project", "session")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "subagents"), []byte("not a directory"), 0600); err != nil {
		t.Fatal(err)
	}
	task.SessionIDs = map[string]struct{}{"other": {}}
	for i := 0; i < 2; i++ {
		got, err := FindOrigin(root, task, cache)
		if err != nil || got.Command != "sleep 10" {
			t.Fatalf("pass=%d origin=%+v err=%v", i, got, err)
		}
	}
	task.ID = "missing"
	if _, err := FindOrigin(root, task, cache); err == nil {
		t.Fatal("missing origin must retain list error")
	}
}

func TestOriginEscapedToolUse(t *testing.T) {
	root, file, task, cache := reviewFixture(t)
	use := strings.Replace(reviewUse, `"tool_use"`, `"tool\u005fuse"`, 1)
	if err := os.WriteFile(file, []byte(use+reviewResult), 0600); err != nil {
		t.Fatal(err)
	}
	got, err := FindOrigin(root, task, cache)
	if err != nil || got.Command != "sleep 10" {
		t.Fatalf("escaped=%+v err=%v", got, err)
	}
}

func TestOriginPartialResultCaches(t *testing.T) {
	root, file, task, cache := reviewFixture(t)
	use := strings.Replace(reviewUse, `"sleep 10"`, `"`+strings.Repeat("a", 128<<10)+`"`, 1)
	data := use + strings.TrimSuffix(reviewResult, "\n")
	if err := os.WriteFile(file, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	if got, err := FindOrigin(root, task, cache); err != nil || !got.Found {
		t.Fatalf("first=%+v %v", got, err)
	}
	idx := cache.indexes[file]
	n := idx.readBytes
	if got, err := FindOrigin(root, task, cache); err != nil || !got.Found || idx.readBytes != n {
		t.Fatalf("second=%+v bytes=%d->%d err=%v", got, n, idx.readBytes, err)
	}
}

func TestOriginSameSizeChangedMtimeAndInode(t *testing.T) {
	for _, mode := range []string{"mtime", "inode"} {
		t.Run(mode, func(t *testing.T) {
			root, file, task, cache := reviewFixture(t)
			result := strings.Replace(reviewResult, `"timedOutAfterMs":5`, `"timedOutAfterMs":5,"pad":"`+strings.Repeat("x", 800)+`"`, 1)
			data := reviewUse + result
			if err := os.WriteFile(file, []byte(data), 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := FindOrigin(root, task, cache); err != nil {
				t.Fatal(err)
			}
			info, err := os.Stat(file)
			if err != nil {
				t.Fatal(err)
			}
			changed := strings.Replace(data, "sleep 10", "sleep 20", 1)
			if mode == "inode" {
				replacement := file + ".new"
				if err := os.WriteFile(replacement, []byte(changed), 0600); err != nil {
					t.Fatal(err)
				}
				if err := os.Chtimes(replacement, info.ModTime(), info.ModTime()); err != nil {
					t.Fatal(err)
				}
				if err := os.Rename(replacement, file); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := os.WriteFile(file, []byte(changed), 0600); err != nil {
					t.Fatal(err)
				}
				later := info.ModTime().Add(2 * time.Second)
				if err := os.Chtimes(file, later, later); err != nil {
					t.Fatal(err)
				}
			}
			got, err := FindOrigin(root, task, cache)
			if err != nil || got.Command != "sleep 20" {
				t.Fatalf("%s=%+v %v", mode, got, err)
			}
		})
	}
}

func TestOriginFirstResultWins(t *testing.T) {
	root, file, task, cache := reviewFixture(t)
	secondUse := strings.ReplaceAll(strings.Replace(reviewUse, "sleep 10", "sleep 20", 1), "u1", "u2")
	secondResult := strings.Replace(strings.Replace(reviewResult, "u1", "u2", 1), `"timedOutAfterMs":5`, `"timedOutAfterMs":0`, 1)
	if err := os.WriteFile(file, []byte(reviewUse+reviewResult+secondUse+secondResult), 0600); err != nil {
		t.Fatal(err)
	}
	missing := *task
	missing.ID = "missing"
	if _, err := FindOrigin(root, &missing, cache); err != nil {
		t.Fatal(err)
	}
	got, err := FindOrigin(root, task, cache)
	if err != nil || !got.Auto || got.Command != "sleep 10" {
		t.Fatalf("first result=%+v %v", got, err)
	}
}

func TestOriginIndexesOnlyBackgroundBash(t *testing.T) {
	root, file, task, cache := reviewFixture(t)
	bg := strings.Replace(reviewUse, `"type":"tool_use"`, `"type":"tool_use","name":"Bash"`, 1)
	bg = strings.Replace(bg, `"input":{`, `"input":{"run_in_background":true,`, 1)
	escaped := strings.Replace(strings.ReplaceAll(bg, "u1", "u2"), `"tool_use"`, `"tool\u005fuse"`, 1)
	escapedFirst := strings.Replace(strings.ReplaceAll(bg, "u1", "u3"), `"tool_use"`, `"\u0074ool_use"`, 1)
	foreground := strings.ReplaceAll(strings.Replace(bg, `"run_in_background":true`, `"run_in_background":false`, 1), "u1", "foreground")
	other := strings.ReplaceAll(strings.Replace(bg, `"name":"Bash"`, `"name":"Read"`, 1), "u1", "other")
	if err := os.WriteFile(file, []byte(bg+escaped+escapedFirst+foreground+other), 0600); err != nil {
		t.Fatal(err)
	}
	task.ID = "missing"
	if _, err := FindOrigin(root, task, cache); err != nil {
		t.Fatal(err)
	}
	idx := cache.indexes[file]
	if len(idx.uses) != 3 {
		t.Fatalf("indexed uses=%v", idx.uses)
	}
	if _, ok := idx.uses["u2"]; !ok {
		t.Fatal("escaped background use missing")
	}
	if _, ok := idx.uses["u3"]; !ok {
		t.Fatal("background use with escaped initial character missing")
	}
}

func TestOriginLongTailThenAppend(t *testing.T) {
	root, file, task, cache := reviewFixture(t)
	prefix := `{"padding":"` + strings.Repeat("x", originTailLimit+100)
	if err := os.WriteFile(file, []byte(prefix), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := FindOrigin(root, task, cache); err != nil {
		t.Fatal(err)
	}
	if len(cache.indexes[file].tail) > originTailLimit {
		t.Fatal("large tail retained")
	}
	f, err := os.OpenFile(file, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.WriteString(`"}` + "\n" + reviewUse + reviewResult); err != nil {
		t.Fatal(err)
	}
	if err = f.Close(); err != nil {
		t.Fatal(err)
	}
	got, err := FindOrigin(root, task, cache)
	if err != nil || got.Command != "sleep 10" {
		t.Fatalf("after append=%+v %v", got, err)
	}
}

func TestOriginLongPartialResultCached(t *testing.T) {
	root, file, task, cache := reviewFixture(t)
	result := strings.Replace(strings.TrimSuffix(reviewResult, "\n"), `"timedOutAfterMs":5`, `"timedOutAfterMs":5,"pad":"`+strings.Repeat("x", originTailLimit+100)+`"`, 1)
	if err := os.WriteFile(file, []byte(reviewUse+result), 0600); err != nil {
		t.Fatal(err)
	}
	got, err := FindOrigin(root, task, cache)
	if err != nil || got.Command != "sleep 10" {
		t.Fatalf("initial=%+v %v", got, err)
	}
	idx := cache.indexes[file]
	if len(idx.tail) > originTailLimit {
		t.Fatal("large tail retained")
	}
	before := idx.readBytes
	got, err = FindOrigin(root, task, cache)
	if err != nil || got.Command != "sleep 10" || idx.readBytes != before {
		t.Fatalf("cached=%+v read=%d->%d err=%v", got, before, idx.readBytes, err)
	}
}

func TestOriginTimeoutUseAcrossLargeUnrelatedLine(t *testing.T) {
	root, file, task, cache := reviewFixture(t)
	padding := `{"padding":"` + strings.Repeat("x", 2<<20) + `"}` + "\n"
	if err := os.WriteFile(file, []byte(reviewUse+padding+reviewResult), 0600); err != nil {
		t.Fatal(err)
	}
	got, err := FindOrigin(root, task, cache)
	if err != nil || !got.Auto || got.Command != "sleep 10" {
		t.Fatalf("timeout use=%+v err=%v", got, err)
	}
}

func TestOriginLongToolIDRemainsSearchable(t *testing.T) {
	root, file, task, cache := reviewFixture(t)
	longID := strings.Repeat("u", maxOriginIDBytes+100)
	use := strings.ReplaceAll(reviewUse, "u1", longID)
	result := strings.ReplaceAll(reviewResult, "u1", longID)
	if err := os.WriteFile(file, []byte(use+result), 0600); err != nil {
		t.Fatal(err)
	}
	got, err := FindOrigin(root, task, cache)
	if err != nil || got.Command != "sleep 10" {
		t.Fatalf("long ID origin=%+v err=%v", got, err)
	}
	idx := cache.indexes[file]
	if !idx.results[task.ID].longUse || idx.results[task.ID].useID != "" || len(idx.uses) != 0 {
		t.Fatalf("long ID retained in index: %+v", idx.results[task.ID])
	}
}

func TestOriginPartialResultCachesLargeUseLine(t *testing.T) {
	root, file, task, cache := reviewFixture(t)
	use := strings.Replace(reviewUse, `"command":"sleep 10"`, `"command":"sleep 10","padding":"`+strings.Repeat("x", 4<<20)+`"`, 1)
	if err := os.WriteFile(file, []byte(use+strings.TrimSuffix(reviewResult, "\n")), 0600); err != nil {
		t.Fatal(err)
	}
	got, err := FindOrigin(root, task, cache)
	if err != nil || got.Command != "sleep 10" {
		t.Fatalf("initial=%+v %v", got, err)
	}
	idx := cache.indexes[file]
	before := idx.readBytes
	got, err = FindOrigin(root, task, cache)
	if err != nil || got.Command != "sleep 10" || idx.readBytes != before {
		t.Fatalf("repeat=%+v bytes=%d->%d err=%v", got, before, idx.readBytes, err)
	}
}
