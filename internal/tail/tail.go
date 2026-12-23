// Package tail — чтение дописанного в транскриптах ~/.claude/projects между проходами: смещения по файлам и
// имя сессии по записям agent-name. Что искать в строках, решает наблюдатель (Parse).
package tail

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// File — что известно о транскрипте между проходами.
type File struct {
	Offset int64  `json:"offset"` // до куда прочитано (конец последней целой строки)
	Name   string `json:"name,omitempty"`
	// Lines — целых строк до Offset, если Counted: номер строки события (ссылка «<id>:<строка>»). Считается
	// лениво, при первом событии файла: пересчёт гигабайт транскриптов на первом проходе не нужен.
	Lines   int64 `json:"lines,omitempty"`
	Counted bool  `json:"counted,omitempty"`
}

// Source — откуда событие: файл, сессия, имя сессии и номер строки (с 1; 0 — не считали).
type Source struct {
	Rel, Session, Project, Name string
	Line                        int64
}

// Parse — разбор строки: событие (ok) и/или новое имя сессии; строка без нужного — пусто без ошибки.
type Parse[E any] func(line []byte) (ev E, ok bool, name string, err error)

// State — смещения по транскриптам. Started — первый проход был: файлы, которых тогда не было, читаются с начала.
type State struct {
	Started bool             `json:"started"`
	Files   map[string]*File `json:"files"` // путь относительно папки проектов
}

// Tail — проход по транскриптам.
type Tail[E any] struct {
	Parse Parse[E]
	// Stamp — ставит событию его источник.
	Stamp func(ev *E, src Source)
	// Lines — считать номера строк событий.
	Lines    bool
	Projects string // ~/.claude/projects
	Only     string // если задан, читать только этот файл транскрипта
}

// Pass читает дописанное с прошлого прохода. Ошибки отдельных файлов возвращаются вместе с
// событиями; смещение такого файла не двигается.
func (t *Tail[E]) Pass(st *State) ([]E, error) {
	files, err := t.list()
	if err != nil {
		return nil, err
	}
	var out []E
	var errs []error
	seen := map[string]bool{}
	for _, f := range files {
		seen[f.rel] = true
		s := st.Files[f.rel]
		if s == nil {
			s = &File{}
			if !st.Started { // был до первого прохода: читается только новое
				s.Offset = f.size
			}
			st.Files[f.rel] = s
		}
		evs, err := t.read(f, s)
		out = append(out, evs...)
		errs = append(errs, err)
	}
	st.Started = true
	for _, rel := range slices.Sorted(maps.Keys(st.Files)) {
		if !seen[rel] {
			delete(st.Files, rel)
		}
	}
	return out, errors.Join(errs...)
}

type file struct {
	path, rel string
	size      int64
	session   string
}

// list — транскрипты сессий (<проект>/<сессия>.jsonl).
func (t *Tail[E]) list() ([]file, error) {
	paths, err := filepath.Glob(filepath.Join(t.Projects, "*/*.jsonl"))
	if err != nil {
		return nil, fmt.Errorf("транскрипты: %w", err)
	}
	var out []file
	for _, p := range paths {
		if t.Only != "" && filepath.Clean(p) != filepath.Clean(t.Only) {
			continue
		}
		info, err := os.Stat(p)
		if errors.Is(err, fs.ErrNotExist) {
			continue // удалили между списком и stat
		}
		if err != nil {
			return nil, fmt.Errorf("транскрипт: %w", err)
		}
		rel, err := filepath.Rel(t.Projects, p)
		if err != nil {
			return nil, fmt.Errorf("транскрипт: %w", err)
		}
		out = append(out, file{path: p, rel: rel, size: info.Size(), session: strings.TrimSuffix(filepath.Base(p), ".jsonl")})
	}
	return out, nil
}

func (f file) project() string { return strings.SplitN(f.rel, string(filepath.Separator), 2)[0] }

// read — события, дописанные после s.Offset. Смещение двигается до конца последней целой строки, имя сессии обновляется.
func (t *Tail[E]) read(f file, s *File) ([]E, error) {
	if f.size < s.Offset { // файл переписан короче: читать заново с начала
		s.Offset, s.Lines, s.Counted = 0, 0, false
	}
	from := s.Offset
	if f.size <= from {
		return nil, nil
	}
	fh, err := os.Open(f.path)
	if err != nil {
		return nil, fmt.Errorf("транскрипт: %w", err)
	}
	defer fh.Close()
	sc := bufio.NewScanner(io.NewSectionReader(fh, from, f.size-from))
	sc.Buffer(make([]byte, 0, 1<<16), 64<<20) // строки с результатами инструментов бывают в десятки мегабайт
	sc.Split(scanFullLines)
	var out []E
	var bad int
	name := s.Name
	pos := from
	// base — строк до from: известен, если файл уже считали; иначе — по первому событию
	ln := lineNo{fh: fh, from: from, known: from == 0}
	if s.Counted {
		ln.base, ln.known = s.Lines, true
	}
	var n int64
	for sc.Scan() {
		line := sc.Bytes()
		pos += int64(len(line)) + 1
		n++
		ev, ok, nm, err := t.Parse(line)
		switch {
		case err != nil:
			bad++
		case nm != "":
			name = nm
		case ok:
			src := Source{Rel: f.rel, Session: f.session, Project: f.project(), Name: name}
			if t.Lines || ln.known {
				if src.Line, err = ln.at(n); err != nil {
					return nil, err
				}
			}
			t.Stamp(&ev, src)
			out = append(out, ev)
		}
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("транскрипт %s: %w", f.rel, err)
	}
	s.Name, s.Offset = name, pos
	s.Lines, s.Counted = ln.base+n, ln.known
	if bad > 0 {
		return out, fmt.Errorf("транскрипт %s: строк не JSON %d", f.rel, bad)
	}
	return out, nil
}

// lineNo — номера строк куска с from: base строк до него известен сразу или считается при первом событии.
type lineNo struct {
	fh         *os.File
	from, base int64
	known      bool
}

// at — номер n-й строки куска.
func (l *lineNo) at(n int64) (int64, error) {
	if !l.known {
		b, err := countLines(l.fh, l.from)
		if err != nil {
			return 0, err
		}
		l.base, l.known = b, true
	}
	return l.base + n, nil
}

// countLines — целых строк в первых to байтах файла.
func countLines(fh *os.File, to int64) (int64, error) {
	r := bufio.NewReaderSize(io.NewSectionReader(fh, 0, to), 1<<20)
	buf := make([]byte, 1<<20)
	var n int64
	for {
		k, err := r.Read(buf)
		n += int64(bytes.Count(buf[:k], []byte{'\n'}))
		if errors.Is(err, io.EOF) {
			return n, nil
		}
		if err != nil {
			return 0, fmt.Errorf("строки транскрипта %s: %w", fh.Name(), err)
		}
	}
}

// scanFullLines — только строки с переводом строки: недописанный хвост оставляем следующему проходу.
func scanFullLines(data []byte, _ bool) (int, []byte, error) {
	if i := bytes.IndexByte(data, '\n'); i >= 0 {
		return i + 1, data[:i], nil
	}
	return 0, nil, nil
}
