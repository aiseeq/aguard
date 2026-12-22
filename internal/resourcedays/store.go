package resourcedays

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/aiseeq/aguard/internal/record"
)

// Store has a single writer. Failed checkpoints keep the live counters for retry.
type Store struct {
	Dir   string
	day   *Day
	saved time.Time
}

func (s *Store) load(today string) error {
	if err := os.MkdirAll(filepath.Join(s.Dir, "days"), 0o700); err != nil {
		return fmt.Errorf("каталог суток: %w", err)
	}
	b, err := os.ReadFile(filepath.Join(s.Dir, "state.json"))
	if errors.Is(err, os.ErrNotExist) {
		s.day = NewDay(today)
		return nil
	}
	if err != nil {
		return fmt.Errorf("состояние ресурсов: %w", err)
	}
	// A corrupt checkpoint is reported once. The next tick starts from a
	// clean baseline, without interpreting lifetime counters as today's work.
	s.day = NewDay(today)
	var d Day
	if err := json.Unmarshal(b, &d); err != nil {
		return fmt.Errorf("разбор состояния ресурсов: %w", err)
	}
	if _, err := time.Parse(time.DateOnly, d.Date); err != nil {
		return fmt.Errorf("дата состояния: %w", err)
	}
	if d.Base == nil || d.Hosts["laptop"] == nil || d.Hosts["pc"] == nil {
		return errors.New("неполное состояние ресурсов")
	}
	for _, base := range d.Base {
		if base.At.IsZero() || base.Snapshot.Boot == "" || base.Snapshot.Groups["/"].Inode == 0 {
			return errors.New("неполная база счётчиков")
		}
	}
	for _, m := range d.Hosts {
		if m == nil {
			return errors.New("нет итогов машины")
		}
		for _, parts := range m.Projects {
			for _, t := range parts {
				if t == nil {
					return errors.New("нет итогов проекта")
				}
			}
		}
	}
	s.day = &d
	return nil
}

func writeRows(path string, rows []Row) error {
	return record.WriteFileAtomicFunc(path, 0o600, func(w io.Writer) error {
		enc := json.NewEncoder(w)
		for i := range rows {
			if err := enc.Encode(&rows[i]); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *Store) advance(now time.Time) error {
	today := now.Format(time.DateOnly)
	if s.day == nil {
		if err := s.load(today); err != nil {
			return err
		}
	}
	if s.day.Date > today {
		return fmt.Errorf("сутки %s уже закрыты", today)
	}
	for s.day.Date < today {
		path := filepath.Join(s.Dir, "days", s.day.Date+".jsonl")
		info, err := os.Stat(path)
		switch {
		case errors.Is(err, os.ErrNotExist):
			if err := writeRows(path, s.day.Rows()); err != nil {
				return err
			}
		case err != nil:
			return err
		case !info.Mode().IsRegular():
			return fmt.Errorf("%s не файл суток", path)
		default:
			// A crash after rename may have left an older checkpoint. Its
			// counters can overlap the published day, even for a short gap.
			clear(s.day.Base)
		}
		date, err := time.Parse(time.DateOnly, s.day.Date)
		if err != nil {
			return fmt.Errorf("закрытие суток: %w", err)
		}
		next := NewDay(date.AddDate(0, 0, 1).Format(time.DateOnly))
		next.Base = s.day.Base
		s.day = next
		s.saved = time.Time{}
	}
	return nil
}

// Tick closes elapsed days even when no machine could be sampled.
func (s *Store) Tick(now time.Time, snapshots map[string]Snapshot, resolve Resolve) error {
	if err := s.advance(now); err != nil {
		return err
	}
	for host, cur := range snapshots {
		s.day.Sample(now, host, cur, resolve)
	}
	if s.saved.IsZero() || now.Sub(s.saved) >= 5*time.Minute {
		return s.Save(now)
	}
	return nil
}

// Space replaces the laptop's previous walk on this date.
func (s *Store) Space(now time.Time, space map[string]int64) error {
	if err := s.advance(now); err != nil {
		return err
	}
	s.day.disk(space)
	return s.Save(now)
}

func (s *Store) Save(now time.Time) error {
	if s.day == nil {
		return nil
	}
	if err := writeRows(filepath.Join(s.Dir, "today.jsonl"), s.day.Rows()); err != nil {
		return err
	}
	err := record.WriteFileAtomicFunc(filepath.Join(s.Dir, "state.json"), 0o600, func(w io.Writer) error {
		return json.NewEncoder(w).Encode(s.day)
	})
	if err == nil {
		s.saved = now
	}
	return err
}
