// Package jsonstream пишет большой JSON по частям, с теми же байтами, что json.Marshal: срез — по элементу, карта —
// по ключу. json.Marshal собирает весь документ одним буфером, и у состояний в десятки МБ этот буфер — ступень пика
// памяти демона (rss-growth-1118).
package jsonstream

import (
	"encoding/json"
	"fmt"
	"io"
	"slices"
)

// Writer запоминает первую ошибку записи; следующие записи после неё не идут.
type Writer struct {
	w   io.Writer
	err error
}

// New — Writer поверх w.
func New(w io.Writer) *Writer { return &Writer{w: w} }

// Raw пишет готовые байты.
func (s *Writer) Raw(b []byte) {
	if s.err == nil {
		_, s.err = s.w.Write(b)
	}
}

// Err — первая ошибка записи.
func (s *Writer) Err() error { return s.err }

// List пишет срез как json.Marshal — «[…]», nil — «null» — по элементу. Ошибка разбора элемента возвращается сразу,
// ошибка записи — в Err.
func List[T any](s *Writer, list []T) error {
	if list == nil {
		s.Raw([]byte("null"))
		return nil
	}
	s.Raw([]byte("["))
	for i := range list {
		b, err := json.Marshal(&list[i])
		if err != nil {
			return fmt.Errorf("элемент %d: %w", i, err)
		}
		if i > 0 {
			s.Raw([]byte(","))
		}
		s.Raw(b)
		if s.err != nil {
			return nil
		}
	}
	s.Raw([]byte("]"))
	return nil
}

// Map пишет карту как json.Marshal — ключи по возрастанию, nil — «null» — по ключу. Ошибки — как у List.
func Map[V any](s *Writer, m map[string]V) error {
	if m == nil {
		s.Raw([]byte("null"))
		return nil
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	s.Raw([]byte("{"))
	for i, k := range keys {
		kb, err := json.Marshal(k)
		if err != nil {
			return fmt.Errorf("ключ %q: %w", k, err)
		}
		v := m[k]
		vb, err := json.Marshal(&v)
		if err != nil {
			return fmt.Errorf("значение %q: %w", k, err)
		}
		if i > 0 {
			s.Raw([]byte(","))
		}
		s.Raw(kb)
		s.Raw([]byte(":"))
		s.Raw(vb)
		if s.err != nil {
			return nil
		}
	}
	s.Raw([]byte("}"))
	return nil
}
