// Package mounts — таблица монтирований из /proc/<pid>/mountinfo: на чём лежит путь и есть ли у двух путей общее
// монтирование.
package mounts

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// Mount — строка mountinfo.
type Mount struct {
	ID     uint64
	Parent uint64 // монтирование, поверх которого стоит это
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
	fields := strings.Split(line, " ")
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
	parent, err := strconv.ParseUint(fields[1], 10, 64)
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
	m := Mount{ID: id, Parent: parent, Dev: unix.Mkdev(uint32(major), uint32(minor)), Root: unescape(fields[3]), Point: unescape(fields[4])}
	for i, f := range fields[6:] {
		if rest := fields[6+i:]; f == "-" && len(rest) > 2 {
			m.Source = unescape(rest[2])
			break
		}
	}
	return m, nil
}

// escapes — так ядро пишет в mountinfo пробел, табуляцию, перевод строки и обратную косую черту.
var escapes = strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`)

func unescape(s string) string {
	if !strings.Contains(s, `\`) { // почти все строки; prune разбирает их десятками тысяч
		return s
	}
	return escapes.Replace(s)
}

// Holding — монтирование, на котором лежит абсолютный путь без ссылок. Идёт, как ядро: от корня к монтированию поверх
// текущего, ближайшему к началу пути, — оно скрывает более глубокие соседние.
func Holding(list []Mount, path string) (Mount, bool) {
	over := map[uint64][]Mount{}
	ids := map[uint64]bool{}
	for _, m := range list {
		ids[m.ID] = true
		if _, ok := Below(m.Point, path); ok {
			over[m.Parent] = append(over[m.Parent], m)
		}
	}
	var at Mount
	found := false
	for _, m := range list {
		if _, ok := Below(m.Point, path); ok && !ids[m.Parent] {
			at, found = m, true
			break
		}
	}
	for next := over[at.ID]; found && len(next) > 0; next = over[at.ID] {
		delete(over, at.ID) // испорченная таблица не зациклит
		at = slices.MinFunc(next, func(a, b Mount) int { return len(a.Point) - len(b.Point) })
	}
	return at, found
}

// Common — те же два файла путями через одно монтирование, которое видит оба: rename и link между разными
// монтированиями ядро не делает (EXDEV), даже когда файловая система одна.
func Common(list []Mount, a, b string) (viaA, viaB string, ok bool) {
	inA, okA := Holding(list, a)
	inB, okB := Holding(list, b)
	if !okA || !okB || inA.Dev != inB.Dev {
		return "", "", false
	}
	relA, _ := Below(inA.Point, a)
	relB, _ := Below(inB.Point, b)
	fsA, fsB := filepath.Join(inA.Root, relA), filepath.Join(inB.Root, relB)
	for _, m := range list {
		if m.Dev != inA.Dev {
			continue
		}
		pathA, okA := m.shows(list, fsA)
		pathB, okB := m.shows(list, fsB)
		if okA && okB {
			return pathA, pathB, true
		}
	}
	return "", "", false
}

// shows — путь к файлу файловой системы через это монтирование, если его не накрывает другое.
func (m *Mount) shows(list []Mount, inFS string) (string, bool) {
	rel, ok := Below(m.Root, inFS)
	if !ok {
		return "", false
	}
	path := filepath.Join(m.Point, rel)
	top, ok := Holding(list, path)
	return path, ok && top.ID == m.ID
}

// Below — путь относительно папки, если он в ней.
func Below(dir, path string) (string, bool) {
	rel, err := filepath.Rel(dir, path)
	return rel, err == nil && filepath.IsLocal(rel)
}
