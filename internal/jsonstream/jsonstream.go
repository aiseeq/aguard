// Package jsonstream пишет большой JSON по частям, с теми же байтами, что json.Marshal: срез — по элементу, карта —
// по ключу. json.Marshal собирает весь документ одним буфером, и у состояний в десятки МБ этот буфер — ступень пика
// памяти демона (rss-growth-1118).
package jsonstream

import (
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"slices"
)

// marshalWhole пишет малое значение одним json.Marshal.
func marshalWhole(s *Writer, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("значение: %w", err)
	}
	s.Raw(b)
	return nil
}

// Writer запоминает первую ошибку записи; следующие записи после неё не идут.
type Writer struct {
	w       io.Writer
	err     error
	encoder *json.Encoder
}

// New — Writer поверх w.
func New(w io.Writer) *Writer { return &Writer{w: w} }

// Raw пишет готовые байты.
func (s *Writer) Raw(b []byte) {
	if s.err == nil {
		_, s.err = s.w.Write(b)
	}
}

// Value streams one JSON value through the encoder's pooled scratch buffer.
// Encoder.Encode appends a newline, which valueWriter removes to preserve the
// exact bytes produced by json.Marshal.
func (s *Writer) Value(v any) error {
	if s.err != nil {
		return nil // write errors are reported by Err, as with Raw
	}
	if s.encoder == nil {
		s.encoder = json.NewEncoder(valueWriter{s: s})
	}
	err := s.encoder.Encode(v)
	if s.err != nil {
		return nil // write errors are reported by Err, as with Raw
	}
	return err
}

type valueWriter struct{ s *Writer }

func (w valueWriter) Write(p []byte) (int, error) {
	if len(p) == 0 || p[len(p)-1] != '\n' {
		w.s.err = fmt.Errorf("JSON encoder omitted trailing newline")
		return 0, w.s.err
	}
	w.s.Raw(p[:len(p)-1])
	if w.s.err != nil {
		return 0, w.s.err
	}
	return len(p), nil
}

// Err — первая ошибка записи.
func (s *Writer) Err() error { return s.err }

// List пишет срез как json.Marshal — «[…]», nil — «null» — по элементу. Ошибка разбора элемента возвращается сразу,
// ошибка записи — в Err.
func List[T any](s *Writer, list []T) error {
	if len(list) == 0 { // пустой и nil — как у json.Marshal: «[]» и «null»
		return marshalWhole(s, list)
	}
	s.Raw([]byte("["))
	for i := range list {
		if i > 0 {
			s.Raw([]byte(","))
		}
		if err := s.Value(&list[i]); err != nil {
			return fmt.Errorf("элемент %d: %w", i, err)
		}
		if s.err != nil {
			return nil
		}
	}
	s.Raw([]byte("]"))
	return nil
}

// Map пишет карту как json.Marshal — ключи по возрастанию, nil — «null» — по ключу. Ошибки — как у List.
func Map[V any](s *Writer, m map[string]V) error {
	if len(m) == 0 { // пустая и nil — как у json.Marshal: «{}» и «null»
		return marshalWhole(s, m)
	}
	keys := slices.Sorted(maps.Keys(m))
	s.Raw([]byte("{"))
	for i, k := range keys {
		if i > 0 {
			s.Raw([]byte(","))
		}
		if err := s.Value(k); err != nil {
			return fmt.Errorf("ключ %q: %w", k, err)
		}
		if s.err != nil {
			return nil
		}
		s.Raw([]byte(":"))
		if s.err != nil {
			return nil
		}
		if err := s.Value(m[k]); err != nil {
			return fmt.Errorf("значение %q: %w", k, err)
		}
		if s.err != nil {
			return nil
		}
	}
	s.Raw([]byte("}"))
	return nil
}
