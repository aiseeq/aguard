// Package mounts — таблица монтирований из /proc/<pid>/mountinfo: на чём лежит путь и есть ли у двух путей общее
// монтирование.
package mounts

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// Mount — строка mountinfo.
type Mount struct {
	ID     uint64
	Dev    uint64 // st_dev файловой системы; у btrfs — не у подтома
	Root   string // папка файловой системы, видная в Point
	Point  string
	Source string // /dev/mapper/имя, /dev/раздел; у виртуальных — что угодно
}

// Read — все монтирования файла mountinfo по порядку: позднее накрывает раннее.
func Read(path string) ([]Mount, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("mountinfo: %w", err)
	}
	defer f.Close()
	var list []Mount
	s := bufio.NewScanner(f)
	s.Buffer(nil, 1<<20) // у overlay длинные lowerdir
	for s.Scan() {
		m, err := Parse(s.Text())
		if err != nil {
			return nil, err
		}
		list = append(list, m)
	}
	if err := s.Err(); err != nil {
		return nil, fmt.Errorf("mountinfo %s: %w", path, err)
	}
	return list, nil
}

// Parse — одна строка: ID, родитель, major:minor, корень, точка, опции, метки…, «-», тип, источник, опции.
func Parse(line string) (Mount, error) {
	fields := strings.Fields(line)
	bad := func(err error) (Mount, error) {
		return Mount{}, fmt.Errorf("malformed mountinfo line %q: %w", line, err)
	}
	if len(fields) < 6 {
		return bad(fmt.Errorf("%d fields", len(fields)))
	}
	id, err := strconv.ParseUint(fields[0], 10, 64)
	if err != nil {
		return bad(err)
	}
	majorText, minorText, _ := strings.Cut(fields[2], ":")
	major, err := strconv.ParseUint(majorText, 10, 32)
	if err != nil {
		return bad(err)
	}
	minor, err := strconv.ParseUint(minorText, 10, 32)
	if err != nil {
		return bad(err)
	}
	m := Mount{ID: id, Dev: unix.Mkdev(uint32(major), uint32(minor)), Root: unescape.Replace(fields[3]), Point: unescape.Replace(fields[4])}
	for i, f := range fields[6:] {
		if rest := fields[6+i:]; f == "-" && len(rest) > 2 {
			m.Source = unescape.Replace(rest[2])
			break
		}
	}
	return m, nil
}

// unescape — так ядро пишет в mountinfo пробел, табуляцию, перевод строки и обратную косую черту.
var unescape = strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`)

// Holding — монтирование, на котором лежит абсолютный путь без ссылок.
func Holding(list []Mount, path string) (Mount, bool) {
	var best Mount
	found := false
	for _, m := range list {
		if _, ok := below(m.Point, path); ok && len(m.Point) >= len(best.Point) {
			best, found = m, true
		}
	}
	return best, found
}

// Common — те же два файла путями через одно монтирование, которое видит оба: rename и link между разными
// монтированиями ядро не делает (EXDEV), даже когда файловая система одна.
func Common(list []Mount, a, b string) (viaA, viaB string, ok bool) {
	inA, okA := Holding(list, a)
	inB, okB := Holding(list, b)
	if !okA || !okB || inA.Dev != inB.Dev {
		return "", "", false
	}
	relA, _ := below(inA.Point, a)
	relB, _ := below(inB.Point, b)
	fsA, fsB := filepath.Join(inA.Root, relA), filepath.Join(inB.Root, relB)
	for _, m := range list {
		pathA, okA := m.shows(list, fsA)
		pathB, okB := m.shows(list, fsB)
		if m.Dev == inA.Dev && okA && okB {
			return pathA, pathB, true
		}
	}
	return "", "", false
}

// shows — путь к файлу файловой системы через это монтирование, если его не накрывает другое.
func (m *Mount) shows(list []Mount, inFS string) (string, bool) {
	rel, ok := below(m.Root, inFS)
	if !ok {
		return "", false
	}
	path := filepath.Join(m.Point, rel)
	top, ok := Holding(list, path)
	return path, ok && top.ID == m.ID
}

// below — путь относительно папки, если он в ней.
func below(dir, path string) (string, bool) {
	rel, err := filepath.Rel(dir, path)
	return rel, err == nil && filepath.IsLocal(rel)
}
