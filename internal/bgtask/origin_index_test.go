package bgtask

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func indexCall(n int) string {
	return fmt.Sprintf(`{"type":"assistant","timestamp":"2026-10-25T10:00:02Z","message":{"role":"assistant","content":[{"type":"tool_use","id":"u%d","name":"Bash","input":{"command":"cmd%d"}}]}}`+"\n", n, n)
}

func indexResult(n int) string {
	return fmt.Sprintf(`{"type":"user","timestamp":"2026-10-25T10:00:03Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"u%d","content":"done"}]},"toolUseResult":{"backgroundTaskId":"b%d"}}`+"\n", n, n)
}

func indexPad(size int) string {
	return `{"padding":"` + strings.Repeat("x", size) + `"}` + "\n"
}

func indexTask(n int) *Task {
	id := fmt.Sprintf("b%d", n)
	return &Task{ID: id, Output: "/tmp/project/s1/tasks/" + id + ".output"}
}

// Вторая задача беседы не перечитывает файлы, прочитанные ради первой, даже когда первая уже кончилась.
func TestOriginIndexSharedByTasks(t *testing.T) {
	root := t.TempDir()
	size := 3 << 20
	main := filepath.Join(root, "project", "s1.jsonl")
	memoFile(t, main, indexPad(size)+indexCall(1)+indexResult(1)+indexCall(2)+indexResult(2))
	sub := filepath.Join(root, "project", "s1", "subagents", "agent-a.jsonl")
	memoFile(t, sub, indexPad(size)+indexCall(3)+indexResult(3))
	cache := &OriginCache{}
	if o := memoFind(t, root, indexTask(3), cache, true, "cmd3"); o.Agent != "a" {
		t.Fatalf("суб-агент: %+v", o)
	}
	cache.RetainTasks(nil)
	for f, want := range map[string]int{main: 2, sub: 1} {
		if n := len(cache.files[f].calls); n != want {
			t.Fatalf("%s: в указателе %d вызовов вместо %d", f, n, want)
		}
	}
	start, overhead := readChars(t)
	if o, err := FindOrigin(root, &Task{ID: "bnone", Output: indexTask(1).Output}, cache); err != nil || o.Found {
		t.Fatalf("нет вызова: %+v %v", o, err)
	}
	end, _ := readChars(t)
	if n := end - start - overhead; n > 64<<10 {
		t.Errorf("неизменённые файлы прочитаны заново: %d байт", n)
	}
	memoFind(t, root, indexTask(2), cache, true, "cmd2")
}

// Файлы суб-агентов смотрятся от недавно изменённых к старым: до старых очередь не доходит.
func TestOriginNewestSubagentFirst(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "project", "s1", "subagents")
	old, fresh := filepath.Join(dir, "agent-a.jsonl"), filepath.Join(dir, "agent-b.jsonl")
	memoFile(t, old, indexCall(1)+indexResult(1))
	memoFile(t, fresh, indexCall(2)+indexResult(2))
	past := time.Now().Add(-5 * time.Hour)
	if err := os.Chtimes(old, past, past); err != nil {
		t.Fatal(err)
	}
	cache := &OriginCache{}
	if o := memoFind(t, root, indexTask(2), cache, true, "cmd2"); o.Agent != "b" || len(o.Paths) != 3 {
		t.Fatalf("%+v", o)
	}
	if cache.files[old] != nil {
		t.Error("старый файл прочитан, хотя вызов нашёлся в свежем")
	}
	if o := memoFind(t, root, indexTask(1), cache, true, "cmd1"); o.Agent != "a" {
		t.Fatalf("вызов в старом файле: %+v", o)
	}
}

// Вызов находится, где бы он ни стоял: рядом с результатом, дальше окна до и после него, за строкой длиннее буфера.
func TestOriginCallPlace(t *testing.T) {
	far := indexPad(callWindow + 1<<20)
	for name, data := range map[string]string{
		"рядом":                  indexPad(100) + indexCall(1) + indexResult(1),
		"далеко до":              indexCall(1) + far + indexResult(1),
		"далеко после":           indexResult(1) + far + indexPad(100) + indexCall(1),
		"окно с середины строки": far + indexCall(1) + indexResult(1),
		"длинная строка":         indexCall(1)[:len(indexCall(1))-2] + `,"padding":"` + strings.Repeat("x", 3<<20) + `"}` + "\n" + indexResult(1),
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			memoFile(t, filepath.Join(root, "project", "s1.jsonl"), data)
			memoFind(t, root, indexTask(1), &OriginCache{}, true, "cmd1")
		})
	}
}

// Чтение строк не выделяет память на каждую строку.
func TestOriginReadReusesBuffer(t *testing.T) {
	root := t.TempDir()
	memoFile(t, filepath.Join(root, "project", "s1.jsonl"), strings.Repeat(indexPad(1000), 8000)+strings.Repeat(indexPad(2<<20), 4))
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	if o, err := FindOrigin(root, indexTask(1), &OriginCache{}); err != nil || o.Found {
		t.Fatalf("%+v %v", o, err)
	}
	runtime.ReadMemStats(&after)
	if n := after.TotalAlloc - before.TotalAlloc; n > 12<<20 {
		t.Errorf("на 16 МБ транскрипта выделено %d МиБ", n>>20)
	}
}

// Транскрипт укоротили на месте, и до следующего поиска он вырос дальше прежнего: переписанная часть читается заново.
func TestOriginRewrittenInPlaceAndGrown(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "project", "s1.jsonl")
	cache := &OriginCache{}
	memoFile(t, path, indexPad(5000)+indexCall(1)+indexResult(1))
	memoFind(t, root, indexTask(1), cache, true, "cmd1")
	memoFile(t, path, indexPad(100)+indexCall(2)+indexResult(2)+indexPad(9000))
	memoFind(t, root, indexTask(2), cache, true, "cmd2")
	if _, ok := cache.files[path].calls["b1"]; ok {
		t.Error("в указателе остался вызов из переписанной части")
	}
}

// Найденный вызов переписан другим той же длины, конец файла прежний: указатель файла строится заново.
func TestOriginFoundCallRewritten(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "project", "s1.jsonl")
	cache := &OriginCache{}
	memoFile(t, path, indexCall(1)+indexResult(1)+indexPad(2*tailSize))
	memoFind(t, root, indexTask(1), cache, true, "cmd1")
	memoFile(t, path, indexCall(2)+indexResult(2)+indexPad(2*tailSize))
	later := time.Now().Add(time.Minute)
	if err := os.Chtimes(path, later, later); err != nil {
		t.Fatal(err)
	}
	memoFind(t, root, indexTask(1), cache, false, "")
	memoFind(t, root, indexTask(2), cache, true, "cmd2")
}

// Два результата с одним id: верен первый.
func TestOriginFirstResultWins(t *testing.T) {
	root := t.TempDir()
	second := strings.Replace(indexResult(2), `"b2"`, `"b1"`, 1)
	memoFile(t, filepath.Join(root, "project", "s1.jsonl"), indexCall(1)+indexResult(1)+indexCall(2)+second)
	memoFind(t, root, indexTask(1), &OriginCache{}, true, "cmd1")
}

// Команда ищется рядом с результатом, а не с начала файла.
func TestOriginCallReadsWindow(t *testing.T) {
	root := t.TempDir()
	memoFile(t, filepath.Join(root, "project", "s1.jsonl"), strings.Repeat(indexPad(1<<20), 24)+indexCall(1)+indexResult(1))
	cache := &OriginCache{}
	memoFind(t, root, indexTask(3), cache, false, "")
	start, overhead := readChars(t)
	memoFind(t, root, indexTask(1), cache, true, "cmd1")
	end, _ := readChars(t)
	if n := end - start - overhead; n > callWindow+2<<20 {
		t.Errorf("ради одной команды прочитано %d МиБ", n>>20)
	}
}
