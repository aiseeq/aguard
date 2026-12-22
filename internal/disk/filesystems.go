package disk

import (
	"cmp"
	"slices"

	"github.com/aiseeq/aguard/internal/mounts"
)

// Filesystem — отслеживаемые записи, лежащие на одном монтировании.
type Filesystem struct {
	Mount   mounts.Mount
	Entries []string
}

// FreeState хранит ряд свободного места и его значение на последнем общем обходе.
// Для системной ФС эти поля остаются в State.Free и State.LastWalkFree.
type FreeState struct {
	Series       []Point `json:"series"`
	LastWalkFree int64   `json:"last_walk_free"`
	Current      int64   `json:"-"`
}

// Filesystems группирует записи по фактическому монтированию, не по имени устройства.
func Filesystems(list []mounts.Mount, entries []string) []Filesystem {
	byDev := map[uint64]*Filesystem{}
	canonical := map[uint64]mounts.Mount{}
	for _, m := range list {
		old, ok := canonical[m.Dev]
		if !ok || (m.Root == "/" && old.Root != "/") || (m.Root == old.Root && (len(m.Point) < len(old.Point) || (len(m.Point) == len(old.Point) && cmp.Compare(m.Point, old.Point) < 0))) {
			canonical[m.Dev] = m
		}
	}
	for _, path := range entries {
		m, ok := mounts.Holding(list, path)
		if !ok {
			continue
		}
		f := byDev[m.Dev]
		if f == nil {
			f = &Filesystem{Mount: m}
			byDev[m.Dev] = f
		}
		f.Entries = append(f.Entries, path)
	}
	out := make([]Filesystem, 0, len(byDev))
	for _, f := range byDev {
		f.Mount = canonical[f.Mount.Dev]
		slices.Sort(f.Entries)
		out = append(out, *f)
	}
	slices.SortFunc(out, func(a, b Filesystem) int {
		if n := len(a.Mount.Point) - len(b.Mount.Point); n != 0 {
			return n
		}
		return cmp.Compare(a.Mount.Point, b.Mount.Point)
	})
	return out
}
