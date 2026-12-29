package record

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"
)

// decodeState читает записи по одной, чтобы не буферизовать снимок целиком.
func decodeState(r io.Reader) (State, error) {
	var s State
	d := json.NewDecoder(r)
	tok, err := d.Token()
	if err != nil {
		return s, fmt.Errorf("начало снимка: %w", err)
	}
	if tok == nil {
		return s, stateEnd(d)
	}
	if tok != json.Delim('{') {
		return s, fmt.Errorf("снимок должен быть объектом")
	}
	for d.More() {
		key, err := d.Token()
		if err != nil {
			return s, fmt.Errorf("ключ снимка: %w", err)
		}
		name, ok := key.(string)
		if !ok {
			return s, fmt.Errorf("ключ снимка должен быть строкой")
		}
		if err := decodeStateField(d, &s, name); err != nil {
			return s, err
		}
	}
	if _, err := d.Token(); err != nil {
		return s, fmt.Errorf("конец снимка: %w", err)
	}
	return s, stateEnd(d)
}

func stateEnd(d *json.Decoder) error {
	var extra json.RawMessage
	if err := d.Decode(&extra); err != io.EOF {
		if err != nil {
			return fmt.Errorf("после снимка: %w", err)
		}
		return fmt.Errorf("лишние данные после снимка")
	}
	return nil
}

func decodeStateField(d *json.Decoder, s *State, key string) error {
	switch {
	case strings.EqualFold(key, "updated"):
		return d.Decode(&s.Updated)
	case strings.EqualFold(key, "started"):
		return d.Decode(&s.Started)
	case strings.EqualFold(key, "last_full"):
		return d.Decode(&s.LastFull)
	case strings.EqualFold(key, "roots"):
		return d.Decode(&s.Roots)
	case strings.EqualFold(key, "unmarked_roots"):
		return d.Decode(&s.UnmarkedRoots)
	case strings.EqualFold(key, "containers"):
		return d.Decode(&s.Containers)
	case strings.EqualFold(key, "entries"):
		return decodeEntries(d, s)
	default:
		var ignored json.RawMessage
		return d.Decode(&ignored)
	}
}

func decodeEntries(d *json.Decoder, s *State) error {
	tok, err := d.Token()
	if err != nil {
		return fmt.Errorf("начало entries: %w", err)
	}
	if tok == nil {
		s.Entries = nil
		return nil
	}
	if tok != json.Delim('[') {
		return fmt.Errorf("entries должен быть массивом")
	}
	if !d.More() {
		s.Entries = []Entry{}
		_, err = d.Token()
		return err
	}
	if s.Entries == nil {
		s.Entries = []Entry{}
	} else {
		s.Entries = s.Entries[:0]
	}
	for d.More() {
		if len(s.Entries) < cap(s.Entries) {
			s.Entries = s.Entries[:len(s.Entries)+1]
		} else {
			s.Entries = append(s.Entries, Entry{})
		}
		if err := d.Decode(&s.Entries[len(s.Entries)-1]); err != nil {
			return fmt.Errorf("запись entries: %w", err)
		}
	}
	_, err = d.Token()
	return err
}

// ReadStateUpdated читает только время снимка: писатель ставит updated первым ключом, и выбор самого свежего снимка
// не разбирает остальные целиком (снимок слежения — десятки МБ JSON). Отсутствующий файл — нулевое время без ошибки,
// как пустой снимок ReadState.
func ReadStateUpdated(path string) (time.Time, error) {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, fmt.Errorf("снимок: %w", err)
	}
	defer f.Close()
	d := json.NewDecoder(f)
	tok, err := d.Token()
	if err != nil {
		return time.Time{}, fmt.Errorf("%s: начало снимка: %w", path, err)
	}
	if tok == nil {
		return time.Time{}, nil
	}
	if tok != json.Delim('{') {
		return time.Time{}, fmt.Errorf("%s: снимок должен быть объектом", path)
	}
	for d.More() {
		key, err := d.Token()
		if err != nil {
			return time.Time{}, fmt.Errorf("%s: ключ снимка: %w", path, err)
		}
		if name, ok := key.(string); ok && strings.EqualFold(name, "updated") {
			var updated time.Time
			if err := d.Decode(&updated); err != nil {
				return time.Time{}, fmt.Errorf("%s: updated: %w", path, err)
			}
			return updated, nil
		}
		var skip json.RawMessage
		if err := d.Decode(&skip); err != nil {
			return time.Time{}, fmt.Errorf("%s: значение снимка: %w", path, err)
		}
	}
	return time.Time{}, nil
}
