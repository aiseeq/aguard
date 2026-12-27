package testutil

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// GrowingReader — читатель дописываемого файла под проверкой CheckGrowingReader.
type GrowingReader struct {
	// Rel — путь файла в папке проверки.
	Rel string
	// Line — запись с номером 1–9, с переводом строки; длина у всех одна.
	Line func(n int) string
	// Open заводит читателя: каждый вызов read — один проход, ответ — номера найденных записей.
	Open func(t *testing.T, dir string) (read func() []int)
	// Whole — ответ содержит всё, что есть в файле; иначе только прочитанное за этот проход.
	Whole bool
	// SameStart — файл, заменённый через rename с прежним началом, читается дальше, а не заново.
	SameStart bool
}

// CheckGrowingReader проверяет, что дописанный файл читается дальше с прежнего места, а переписанный — заново целиком.
func CheckGrowingReader(t *testing.T, r GrowingReader) {
	t.Helper()
	t.Run("последняя строка не дописана", r.checkPartLine)
	for name, c := range map[string]struct {
		text   []int
		way    string // "" — правка на месте, remove — файл создан заново, rename — подставлен готовый
		goesOn bool
	}{
		"не менялся":                   {text: []int{1, 2}, goesOn: true},
		"дописан":                      {text: []int{1, 2, 3}, goesOn: true},
		"переписан короче":             {text: []int{4}},
		"переписан той же длины":       {text: []int{4, 5}},
		"переписан длиннее":            {text: []int{4, 5, 6}},
		"удалён и создан":              {text: []int{4, 5, 6}, way: "remove"},
		"удалён и создан той же длины": {text: []int{4, 5}, way: "remove"},
		"заменён с прежним началом":    {text: []int{1, 2, 3}, way: "rename", goesOn: r.SameStart},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, r.Rel)
			at := time.Now().Add(-time.Hour)
			r.write(t, path, at, "")
			read := r.Open(t, dir)
			read()
			r.write(t, path, at.Add(time.Second), "", 1, 2)
			if got := read(); !slices.Equal(got, []int{1, 2}) {
				t.Fatalf("первые записи: %v", got)
			}
			target := path
			switch c.way {
			case "remove":
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
			case "rename":
				target += ".new"
			}
			r.write(t, target, at.Add(2*time.Second), "", c.text...)
			if target != path {
				if err := os.Rename(target, path); err != nil {
					t.Fatal(err)
				}
			}
			want := c.text
			if c.goesOn && !r.Whole {
				want = c.text[2:]
			}
			if got := read(); !slices.Equal(got, want) {
				t.Errorf("прочитано %v, ждали %v", got, want)
			}
			if got := read(); r.Whole && !slices.Equal(got, want) || !r.Whole && len(got) != 0 {
				t.Errorf("повторный проход: %v", got)
			}
		})
	}
}

func (r GrowingReader) checkPartLine(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, r.Rel)
	at := time.Now().Add(-time.Hour)
	r.write(t, path, at, "", 1)
	read := r.Open(t, dir)
	read()
	last := r.Line(3)
	r.write(t, path, at.Add(time.Second), last[:len(last)/2], 1, 2)
	first, second := []int{2}, []int{3}
	if r.Whole {
		first, second = []int{1, 2}, []int{1, 2, 3}
	}
	if got := read(); !slices.Equal(got, first) {
		t.Errorf("до конца строки: %v, ждали %v", got, first)
	}
	r.write(t, path, at.Add(2*time.Second), "", 1, 2, 3)
	if got := read(); !slices.Equal(got, second) {
		t.Errorf("после конца строки: %v, ждали %v", got, second)
	}
}

// write кладёт в path записи с номерами records и следом part — начало ещё не дописанной строки.
func (r GrowingReader) write(t *testing.T, path string, at time.Time, part string, records ...int) {
	t.Helper()
	var text strings.Builder
	for _, n := range records {
		text.WriteString(r.Line(n))
	}
	text.WriteString(part)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, at, at); err != nil {
		t.Fatal(err)
	}
}
