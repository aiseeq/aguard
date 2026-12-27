package tail

import (
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/aiseeq/aguard/internal/testutil"
)

func numbersTail(dir string) *Tail[int] {
	return &Tail[int]{Projects: dir, Lines: true, Stamp: func(*int, Source) {}, Parse: func(line []byte) (int, bool, string, error) {
		n, err := strconv.Atoi(strings.TrimSpace(string(line)))
		return n, err == nil, "", err
	}}
}

func TestReadsGrowingTranscript(t *testing.T) {
	testutil.CheckGrowingReader(t, testutil.GrowingReader{
		Rel: "-fixture/s.jsonl", SameStart: true,
		Line: func(n int) string { return strconv.Itoa(n) + strings.Repeat(" ", 100) + "\n" },
		Open: func(t *testing.T, dir string) func() []int {
			st := &State{Files: map[string]*File{}}
			return func() []int {
				got, err := numbersTail(dir).Pass(st)
				if err != nil {
					t.Fatal(err)
				}
				return got
			}
		},
	})
}

// padded — запись длиннее отпечатка наполовину: две записи различимы и по его байтам.
func padded(s string) string { return s + strings.Repeat(" ", 200) }

// lineTail отдаёт «запись#строка»; hook зовётся на каждой строке, пока файл открыт.
func lineTail(dir string, hook func()) *Tail[string] {
	return &Tail[string]{Projects: dir, Lines: true,
		Stamp: func(e *string, src Source) { *e += "#" + strconv.FormatInt(src.Line, 10) },
		Parse: func(line []byte) (string, bool, string, error) {
			hook()
			return strings.TrimSpace(string(line)), true, "", nil
		}}
}

// Транскрипт обрезан, пока читался: проход — ошибка, смещение прежнее, следующий читает файл с начала и считает строки заново.
func TestCutWhileRead(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "-fixture", "s.jsonl")
	appendLines(t, path, padded("a"), padded("b"))
	st := &State{Files: map[string]*File{}, Started: true}
	if got, err := lineTail(dir, func() {}).Pass(st); err != nil || !slices.Equal(got, []string{"a#1", "b#2"}) {
		t.Fatalf("первый проход: %v, %v", got, err)
	}
	appendLines(t, path, padded("c"))
	cut := func() {
		if err := os.Truncate(path, 201+1); err != nil {
			t.Error(err)
		}
	}
	if got, err := lineTail(dir, cut).Pass(st); err == nil || len(got) != 0 {
		t.Fatalf("обрезан при чтении: %v, %v", got, err)
	}
	appendLines(t, path, padded("d"), padded("e"), padded("f"))
	if got, err := lineTail(dir, func() {}).Pass(st); err != nil || !slices.Equal(got, []string{"a#1", "d#2", "e#3", "f#4"}) {
		t.Fatalf("после обрезки: %v, %v", got, err)
	}
}

// Запись прежней версии без отпечатка: неизменённый файл её получает, короткий читается с начала.
func TestOldRecordWithoutMark(t *testing.T) {
	for name, c := range map[string]struct {
		offset int64
		want   []string
	}{
		"файл прежний": {offset: 2 * 202},
		"файл короче":  {offset: 3 * 202, want: []string{"a#1", "b#2"}},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "-fixture", "s.jsonl")
			appendLines(t, path, padded("a"), padded("b"))
			file := &File{Offset: c.offset, Lines: c.offset / 202, Counted: true}
			st := &State{Files: map[string]*File{"-fixture/s.jsonl": file}, Started: true}
			got, err := lineTail(dir, func() {}).Pass(st)
			if err != nil || !slices.Equal(got, c.want) || file.Mark == nil || file.Offset != 2*202 || file.Lines != 2 {
				t.Errorf("%v, %v, запись %+v", got, err, file)
			}
		})
	}
}

// Транскрипт удалили между списком и чтением: это не ошибка, запись остаётся до следующего списка.
func TestRemovedAfterList(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "-fixture", "s.jsonl")
	appendLines(t, path, padded("a"))
	tl := lineTail(dir, func() {})
	files, err := tl.list()
	if err != nil || len(files) != 1 {
		t.Fatalf("список: %v, %v", files, err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if got, err := tl.read(files[0], &File{}); err != nil || got != nil {
		t.Errorf("%v, %v", got, err)
	}
}
