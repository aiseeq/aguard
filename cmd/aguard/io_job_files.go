package main

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/aiseeq/aguard/internal/record"
)

// ioJobFiles хранит каждое задание отдельно, пока исполнитель его не завершит.
type ioJobFiles[T any] struct {
	a   *app
	dir string
}

type ioSavedJob[T any] struct {
	job  T
	path string
}

func (f ioJobFiles[T]) save(job T) (string, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false) // < > & — как есть, а не по шесть байт
	if err := enc.Encode(job); err != nil {
		return "", fmt.Errorf("кодировать задание: %w", err)
	}
	if err := os.MkdirAll(f.dir, 0o700); err != nil {
		return "", fmt.Errorf("создать папку заданий %s: %w", f.dir, err)
	}
	path := filepath.Join(f.dir, fmt.Sprintf("%020d-%s.json", time.Now().UnixNano(), rand.Text()))
	if err := record.WriteFileAtomic(path, b.Bytes(), 0o600); err != nil {
		return "", err
	}
	return path, nil
}

func (f ioJobFiles[T]) forget(path string) error {
	if path == "" {
		return nil
	}
	err := os.Remove(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// saved читает задания старых запусков по порядку имён файлов. Битый откладывается в broken.bad, прежний битый затирая.
func (f ioJobFiles[T]) saved(validate func(T) error) []ioSavedJob[T] {
	if f.dir == "" {
		return nil
	}
	entries, err := os.ReadDir(f.dir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		f.a.warn("io", "не прочитана папка ожидающих заданий", "dir", f.dir, "err", err)
	}
	var out []ioSavedJob[T]
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		path := filepath.Join(f.dir, entry.Name())
		var job T
		b, err := os.ReadFile(path)
		if err == nil {
			err = json.Unmarshal(b, &job)
		}
		if err == nil {
			err = validate(job)
		}
		if err != nil {
			f.a.warn("io", "ожидающее задание не прочитано, файл отложен", "path", path, "err", errors.Join(err, os.Rename(path, filepath.Join(f.dir, "broken.bad"))))
			continue
		}
		out = append(out, ioSavedJob[T]{job: job, path: path})
	}
	return out
}
