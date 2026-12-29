package iowatch

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/aiseeq/akit/v2/atomicfile"
)

// Snapshot — ручной снимок буфера, который пишет своя горутина: главный цикл диска не ждёт.
type Snapshot struct {
	Path string
	done chan error
}

// startSnapshot пишет records в dir/manual-<at>.jsonl; под этим именем файл появляется целиком.
func startSnapshot(dir string, at time.Time, records []Record) *Snapshot {
	s := &Snapshot{Path: filepath.Join(dir, ManualName(at)), done: make(chan error, 1)}
	go func() { s.done <- writeSnapshot(s.Path, records) }()
	return s
}

// Wait — дождаться записи и переименования.
func (s *Snapshot) Wait() error {
	if err := <-s.done; err != nil {
		return fmt.Errorf("ручной снимок %s: %w", s.Path, err)
	}
	return nil
}

func writeSnapshot(path string, records []Record) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("создать папку: %w", err)
	}
	return atomicfile.WriteFunc(path, 0o600, func(w io.Writer) error {
		for i := range records {
			if err := WriteRecord(w, records[i]); err != nil {
				return err
			}
		}
		return nil
	})
}

// brokenSnapshot — временный файл снимка, брошенный падением: .manual-<время>.jsonl.tmp-<цифры> или прежнее *.part.
// Имя снимка каждый раз новое, поэтому уборка atomicfile его не найдёт.
func brokenSnapshot(name string) bool {
	original, ok := atomicfile.OriginalName(name)
	return ok && strings.HasSuffix(original, ".jsonl") || strings.HasSuffix(name, ".part")
}

// CleanupSnapshots удаляет снимки старше keep (по времени изменения), в том числе недописанные.
func CleanupSnapshots(dir string, keep time.Duration, now time.Time) error {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("прочитать папку снимков %s: %w", dir, err)
	}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".jsonl") && !brokenSnapshot(name) {
			continue
		}
		info, err := entry.Info()
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return fmt.Errorf("снимок %s: %w", name, err)
		}
		if now.Sub(info.ModTime()) > keep {
			if err := os.Remove(filepath.Join(dir, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("удалить старый снимок %s: %w", name, err)
			}
		}
	}
	return nil
}
