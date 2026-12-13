package iowatch

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"
)

// FileRow points at one JSON value in an immutable snapshot. Offsets include
// neither the separating newline nor leading whitespace.
type FileRow struct {
	Offset, Size int64
}

// ScanHistory validates the whole file, one record at a time. The returned
// descriptor pins this generation across atomic renames by the hourly writer.
func ScanHistory[T any](path string, visit func(*T, FileRow)) (*os.File, error) {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bufio.NewReaderSize(f, 64<<10))
	var item T
	for line := 1; ; line++ {
		dec.More() // skip whitespace before taking the offset
		start := dec.InputOffset()
		var zero T
		item = zero
		err = dec.Decode(&item)
		if err == io.EOF {
			return f, nil
		}
		if err != nil {
			return nil, errors.Join(fmt.Errorf("%s, запись %d: %w", path, line, err), f.Close())
		}
		visit(&item, FileRow{start, dec.InputOffset() - start})
	}
}

// HistorySource yields complete JSON values. The buffer is borrowed until emit returns.
type HistorySource func(emit func([]byte) error) error

// SaveHistory replaces the snapshot only after all old and new records were written.
func SaveHistory(path string, source HistorySource) error {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	err := writeAtomic(path, func(w *bufio.Writer) error {
		return source(func(b []byte) error {
			if _, err := w.Write(b); err != nil {
				return err
			}
			return w.WriteByte('\n')
		})
	})
	if err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}

// RestoreSeries feeds the ring directly. On error the caller discards the partial ring.
func RestoreSeries(path string, s *Series, since time.Time) error {
	f, err := ScanHistory(path, func(row *MachineSecondFileRow, _ FileRow) {
		if !row.At.Before(since) {
			s.Add(row.MachineSecond())
		}
	})
	if err != nil || f == nil {
		return err
	}
	return f.Close()
}

// SaveRing runs at shutdown when the sampler has stopped.
func SaveRing(path string, s *Series) error {
	return saveLineWriter(path, whatSeries, func(enc *json.Encoder) error {
		var err error
		var row MachineSecondFileRow
		s.VisitSince(time.Time{}, func(sec MachineSecond) {
			if err == nil {
				row = MachineSecondFileRowOf(sec)
				err = enc.Encode(&row)
			}
		})
		return err
	})
}
