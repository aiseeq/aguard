package iowatch

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// FileRow points at one JSON value in an immutable snapshot. Offsets include
// neither the separating newline nor leading whitespace.
type FileRow struct {
	Offset, Size int64
}

// privateSnapshot отделяет сохранённые данные от открытого по имени файла.
// Дескриптор исходного inode защищает от rename, но не от записи на месте.
// На btrfs блоки остаются общими до записи. Без reflink копируем потоком.
func privateSnapshot(src *os.File) (*os.File, error) {
	f, err := os.CreateTemp(filepath.Dir(src.Name()), ".profiles-*")
	if err != nil {
		return nil, fmt.Errorf("временный снимок профилей: %w", err)
	}
	if err := os.Remove(f.Name()); err != nil {
		return nil, errors.Join(err, f.Close())
	}
	if err := unix.IoctlFileClone(int(f.Fd()), int(src.Fd())); err != nil {
		if _, err := io.Copy(f, io.NewSectionReader(src, 0, math.MaxInt64)); err != nil {
			return nil, errors.Join(err, f.Close())
		}
	}
	return f, nil
}

// ScanProfiles строит индекс по тому же снимку, который потом читают ответы.
// Если каталог доступен только для чтения или диск заполнен, сохраняем байты
// в памяти до успешной записи, чтобы не отложить исправный файл как битый.
func ScanProfiles(path string, visit func(*Profile, FileRow)) (io.ReaderAt, error) {
	src, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("открытие профилей: %w", err)
	}
	defer src.Close()
	file, err := privateSnapshot(src)
	var snapshot io.ReaderAt = file
	if err != nil {
		b, readErr := io.ReadAll(src)
		if readErr != nil {
			return nil, errors.Join(err, readErr)
		}
		snapshot = bytes.NewReader(b)
	}
	var item Profile
	err = decodeLines(io.NewSectionReader(snapshot, 0, math.MaxInt64), path, whatProfiles, func(dec *json.Decoder) error {
		start := dec.InputOffset()
		item = Profile{}
		if err := dec.Decode(&item); err != nil {
			return err
		}
		visit(&item, FileRow{start, dec.InputOffset() - start})
		return nil
	})
	if err != nil {
		if file != nil {
			err = errors.Join(err, file.Close())
		}
		return nil, err
	}
	return snapshot, nil
}

// HistorySource yields complete JSON values. The buffer is borrowed until emit returns.
type HistorySource func(emit func([]byte) error) error

// SaveHistory используется при остановке, когда новый индекс уже не нужен.
func SaveHistory(path string, source HistorySource) error {
	_, err := saveHistory(path, source, false)
	return err
}

// SaveProfileSnapshot снимает копию до публикации, пока целевой файл
// недоступен внешним писателям. Ошибка снимка не отменяет публикацию.
// Без нового снимка служба продолжит читать прежний и держать хвост в памяти.
func SaveProfileSnapshot(path string, source HistorySource) (*os.File, error) {
	return saveHistory(path, source, true)
}

func saveHistory(path string, source HistorySource, keep bool) (*os.File, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("папка истории: %w", err)
	}
	var snapshot *os.File
	var snapshotErr error
	err := writeAtomicFile(path, func(f *os.File) error {
		err := writeBuffered(f, func(w *bufio.Writer) error {
			return source(func(b []byte) error {
				if _, err := w.Write(b); err != nil {
					return err
				}
				return w.WriteByte('\n')
			})
		})
		if err == nil && keep {
			snapshot, snapshotErr = privateSnapshot(f)
		}
		return err
	})
	if err != nil {
		if snapshot != nil {
			err = errors.Join(err, snapshot.Close())
		}
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if snapshotErr != nil {
		return nil, fmt.Errorf("%s записан, снимок профилей не создан: %w", path, snapshotErr)
	}
	return snapshot, nil
}
