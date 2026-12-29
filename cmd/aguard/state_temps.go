package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"time"
)

// stateTempAge — младше него временный файл может дописывать другой процесс (команда aguard рядом с демоном).
const stateTempAge = time.Hour

// stateTempRE — временные файлы (шире atomicfile.OriginalName: есть и свои виды, и виды прежних версий): .state.json.tmp-123 у akit/atomicfile, x.jsonl.gz.123.tmp у сжатия дня, journal-<id>-tmp.json;
// остальные виды (.state.json.123, .cursor-123, x-123.tmp, x.123.part) писали прежние версии.
var stateTempRE = regexp.MustCompile(`^\..+[.-]\d+$|[.-]\d+\.(tmp|part)$|-tmp\.json$`)

// sweepStateTemps удаляет временные файлы атомарной записи, оставшиеся после аварии.
func sweepStateTemps(root string, now time.Time) error {
	trash := filepath.Join(root, "transcript-rotate", "trash") // файлы сессий с любыми именами: их удаляет только ротатор, после сверки с базой
	var failures []error
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			failures = append(failures, err)
			return nil
		}
		if path == trash {
			return fs.SkipDir
		}
		if !d.Type().IsRegular() || !stateTempRE.MatchString(d.Name()) {
			return nil
		}
		info, err := d.Info()
		if err == nil && now.Sub(info.ModTime()) >= stateTempAge {
			err = os.Remove(path)
		}
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			failures = append(failures, fmt.Errorf("временный файл состояния %s: %w", path, err))
		}
		return nil
	})
	return errors.Join(append(failures, err)...)
}
