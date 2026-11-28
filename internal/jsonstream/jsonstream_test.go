package jsonstream

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
)

type item struct {
	Name string  `json:"name"`
	N    int     `json:"n,omitempty"`
	P    *string `json:"p,omitempty"`
}

func marshal(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// TestListMatchesMarshal: срез по элементу — те же байты, что json.Marshal, и для nil и пустого.
func TestListMatchesMarshal(t *testing.T) {
	p := "<&>"
	for name, list := range map[string][]item{
		"nil":   nil,
		"пусто": {},
		"один":  {{Name: "a"}},
		"много": {{Name: "a", N: 1}, {Name: "б\"в", P: &p}, {Name: "\u2028"}},
	} {
		var buf bytes.Buffer
		w := New(&buf)
		if err := List(w, list); err != nil || w.Err() != nil {
			t.Fatalf("%s: %v %v", name, err, w.Err())
		}
		if got, want := buf.String(), marshal(t, list); got != want {
			t.Errorf("%s:\n got %s\nwant %s", name, got, want)
		}
	}
}

// TestMapMatchesMarshal: карта по ключу — ключи по возрастанию и с тем же экранированием, что json.Marshal.
func TestMapMatchesMarshal(t *testing.T) {
	for name, m := range map[string]map[string][]item{
		"nil":   nil,
		"пусто": {},
		"много": {"b": {{Name: "x"}}, "a": nil, "<script>&": {}, "я": {{N: 2}}, "\"q\"": {{Name: "\t"}}, "A": {{Name: "y"}}},
	} {
		var buf bytes.Buffer
		w := New(&buf)
		if err := Map(w, m); err != nil || w.Err() != nil {
			t.Fatalf("%s: %v %v", name, err, w.Err())
		}
		if got, want := buf.String(), marshal(t, m); got != want {
			t.Errorf("%s:\n got %s\nwant %s", name, got, want)
		}
	}
}

// maxWriter считает самую большую запись.
type maxWriter struct{ total, max int }

func (m *maxWriter) Write(b []byte) (int, error) {
	m.total += len(b)
	m.max = max(m.max, len(b))
	return len(b), nil
}

// TestStreamWritesInPieces: большой срез и карта не собираются одним буфером — самая большая запись мала.
func TestStreamWritesInPieces(t *testing.T) {
	list := make([]item, 20000)
	m := make(map[string]item, 20000)
	for i := range list {
		list[i] = item{Name: fmt.Sprintf("элемент %d", i), N: i}
		m[list[i].Name] = list[i]
	}
	for name, write := range map[string]func(*Writer) error{
		"срез":  func(w *Writer) error { return List(w, list) },
		"карта": func(w *Writer) error { return Map(w, m) },
	} {
		var mw maxWriter
		if err := write(New(&mw)); err != nil {
			t.Fatal(err)
		}
		if mw.max > 200 {
			t.Errorf("%s: самая большая запись %d байт из %d — документ собран буфером", name, mw.max, mw.total)
		}
	}
}

// failWriter отказывает на записи номер failAt и считает записи после отказа.
type failWriter struct {
	n, failAt, after int
	failed           bool
}

var errWrite = errors.New("запись не удалась")

func (f *failWriter) Write(b []byte) (int, error) {
	if f.failed {
		f.after++
		return len(b), nil
	}
	if f.n++; f.n == f.failAt {
		f.failed = true
		return 0, errWrite
	}
	return len(b), nil
}

// TestStreamStopsAfterWriteError: после первой ошибки записи ничего не пишется, ошибка — в Err.
func TestStreamStopsAfterWriteError(t *testing.T) {
	list := []item{{Name: "a"}, {Name: "b"}, {Name: "c"}}
	m := map[string]item{"a": {}, "b": {}, "c": {}}
	for failAt := 1; failAt <= 12; failAt++ {
		for name, write := range map[string]func(*Writer) error{
			"срез":  func(w *Writer) error { return List(w, list) },
			"карта": func(w *Writer) error { return Map(w, m) },
		} {
			f := &failWriter{failAt: failAt}
			w := New(f)
			if err := write(w); err != nil {
				t.Fatalf("%s: ошибка записи вернулась как ошибка разбора: %v", name, err)
			}
			if f.failed && !errors.Is(w.Err(), errWrite) {
				t.Errorf("%s, отказ на %d: Err = %v", name, failAt, w.Err())
			}
			if f.after != 0 {
				t.Errorf("%s, отказ на %d: после ошибки ещё %d записей", name, failAt, f.after)
			}
		}
	}
}

type bad struct{}

func (bad) MarshalJSON() ([]byte, error) { return nil, errors.New("плохое значение") }

// TestStreamMarshalError: ошибка разбора элемента возвращается с местом.
func TestStreamMarshalError(t *testing.T) {
	var buf bytes.Buffer
	if err := List(New(&buf), []bad{{}}); err == nil {
		t.Errorf("срез: ошибка разбора потеряна")
	}
	if err := Map(New(&buf), map[string]bad{"k": {}}); err == nil {
		t.Errorf("карта: ошибка разбора потеряна")
	}
}

var marshalCalls int

type counted struct{}

func (counted) MarshalJSON() ([]byte, error) { marshalCalls++; return []byte("1"), nil }

// TestStreamStopsMarshalAfterWriteError: после ошибки записи остальные элементы не разбираются — запись в закрытый
// файл не тратит CPU на весь документ.
func TestStreamStopsMarshalAfterWriteError(t *testing.T) {
	list := make([]counted, 100)
	m := make(map[string]counted, 100)
	for i := range 100 {
		m[fmt.Sprint(i)] = counted{}
	}
	for name, write := range map[string]func(*Writer) error{
		"срез":  func(w *Writer) error { return List(w, list) },
		"карта": func(w *Writer) error { return Map(w, m) },
	} {
		marshalCalls = 0
		if err := write(New(&failWriter{failAt: 3})); err != nil {
			t.Fatal(err)
		}
		if marshalCalls > 3 {
			t.Errorf("%s: после ошибки записи разобрано %d элементов из 100", name, marshalCalls)
		}
	}
}
