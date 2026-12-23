package resourcedays

import (
	"maps"
	"math/bits"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

type Owner struct {
	Project string
	Part    string
}

// partKernel — остаток корня cgroup за вычетом детей: потоки ядра и прерывания, проекта у них нет.
const partKernel = "ядро"

type Resolve func(host, path string) Owner

type counters struct {
	CPU, RAM, Read, Write int64
}

func (v *counters) add(d counters) {
	v.CPU += d.CPU
	v.RAM += d.RAM
	v.Read += d.Read
	v.Write += d.Write
}

type node struct {
	value, children counters
	owner           Owner
	ram, io         bool
}

// take divides the remaining budget among the remaining children. This gives
// the last child the rounding remainder without overflowing on byte counts.
func take(want int64, budget, total *int64) int64 {
	n := want
	if *total > *budget && want > 0 {
		hi, lo := bits.Mul64(uint64(want), uint64(*budget))
		q, _ := bits.Div64(hi, lo, uint64(*total))
		n = int64(q)
	}
	*budget -= n
	*total -= want
	return n
}

func (p *node) give(c *node) {
	v, t := &p.value, &p.children
	c.value.CPU = take(c.value.CPU, &v.CPU, &t.CPU)
	c.value.RAM = take(c.value.RAM, &v.RAM, &t.RAM)
	c.value.Read = take(c.value.Read, &v.Read, &t.Read)
	c.value.Write = take(c.value.Write, &v.Write, &t.Write)
}

func (s Snapshot) owners(host string, prev Snapshot, resolve Resolve) {
	for path, g := range s.Groups {
		if path == "/" {
			g.Owner = Owner{Part: partKernel}
			s.Groups[path] = g
			continue
		}
		if !strings.HasSuffix(path, ".service") && !strings.HasSuffix(path, ".scope") {
			continue
		}
		if old := prev.Groups[path]; s.Boot == prev.Boot && old.Inode == g.Inode {
			g.Owner = old.Owner
		}
		if g.Owner.Project == "" && resolve != nil {
			g.Owner = resolve(host, path)
		}
		s.Groups[path] = g
	}
}

func measure(g, old Group, sameDisks bool) *node {
	// Every accepted snapshot contains the root. All levels of a new
	// subtree therefore have a measured ancestor on the previous tick.
	fresh := g.Inode != old.Inode
	if fresh {
		old = Group{}
	}
	n := &node{owner: g.Owner, ram: g.RAM != nil, io: sameDisks && g.IO != nil && (fresh || old.IO != nil)}
	n.value.CPU = max(0, g.CPU-old.CPU)
	if n.ram {
		n.value.RAM = *g.RAM
	}
	if n.io {
		n.value.Read, n.value.Write = g.IO.Delta(old.IO)
	}
	return n
}

type reading struct {
	counters
	ram, io bool
}

type interval struct {
	by      map[Owner]reading
	ram, io bool
}

// withEnded добавляет к снимку области, закрытые после прошлого: их расход иначе достался бы родителю. У виденной
// прежним снимком хозяин и счётчик известны, итог — из журнала systemd. Область worker могла прожить меньше шага: её
// хозяина называет подпись, место — agents.slice. Базой следующего шага такой снимок не служит.
func (s Snapshot) withEnded(prev Snapshot, host string, resolve Resolve) Snapshot {
	groups := maps.Clone(s.Groups)
	seen, agents := map[string]bool{}, ""
	for path := range s.Groups {
		seen[filepath.Base(path)] = true
		if filepath.Base(path) == "agents.slice" {
			agents = path
		}
	}
	for path, old := range prev.Groups {
		unit := filepath.Base(path)
		seen[unit] = true
		end, ended := s.Ended[unit]
		_, alive := s.Groups[path]
		_, parent := s.Groups[filepath.Dir(path)]
		if ended && !alive && parent {
			groups[path] = Group{Inode: old.Inode, CPU: end.CPU, Owner: old.Owner}
		}
	}
	for unit, end := range s.Ended {
		_, counted := prev.Ended[unit]
		if counted || seen[unit] || prev.Ended == nil || agents == "" || resolve == nil || !strings.HasPrefix(end.Description, "worker ") {
			continue
		}
		path := filepath.Join(agents, unit)
		groups[path] = Group{CPU: end.CPU, Inode: unseenInode, Owner: resolve(host, path)}
	}
	s.Groups = groups
	return s
}

// unseenInode — у области, которой не было ни в одном снимке, inode неизвестен; отличие от нуля означает «новая».
const unseenInode = 1

func difference(prev, cur Snapshot) interval {
	sameDisks := slices.EqualFunc(prev.Disks, cur.Disks, slices.Equal[[]string])
	paths := slices.Sorted(maps.Keys(cur.Groups))
	tree := make(map[string]*node, len(paths))
	for _, path := range paths {
		tree[path] = measure(cur.Groups[path], prev.Groups[path], sameDisks)
	}
	// A missing controller contributes its measured descendants. In particular
	// the cgroup root has no memory.current.
	for _, path := range slices.Backward(paths) {
		n := tree[path]
		if !n.ram {
			n.value.RAM = n.children.RAM
		}
		if !n.io {
			n.value.Read, n.value.Write = n.children.Read, n.children.Write
		}
		if path != "/" {
			tree[filepath.Dir(path)].children.add(n.value)
		}
	}
	step := interval{by: map[Owner]reading{}, io: tree["/"].io}
	// Lexical order visits parents before descendants. Each child gets a
	// budget already clipped at every level above it.
	for _, path := range paths {
		n := tree[path]
		step.ram = step.ram || n.ram
		if path != "/" {
			tree[filepath.Dir(path)].give(n)
		}
	}
	add := func(o Owner, n *node) {
		v := step.by[o]
		v.add(n.value)
		v.ram = v.ram || n.ram
		v.io = v.io || n.io
		step.by[o] = v
	}
	for _, path := range paths {
		n := tree[path]
		if n.owner.Part != "" {
			add(n.owner, n)
		}
		add(Owner{Project: n.owner.Project}, n)
		add(Owner{Project: "*"}, n)
	}
	return step
}

type total struct {
	CPU, Read, Write, Peak int64
	ByteSeconds            float64
	RAM, IO                bool
}

type machine struct {
	Seconds, RAMSeconds float64
	Proc                int64
	Projects            map[string]map[string]*total
	Disk                map[string]int64
}

func (m *machine) total(o Owner) *total {
	if m.Projects == nil {
		m.Projects = map[string]map[string]*total{}
	}
	parts := m.Projects[o.Project]
	if parts == nil {
		parts = map[string]*total{}
		m.Projects[o.Project] = parts
	}
	if parts[o.Part] == nil {
		parts[o.Part] = &total{}
	}
	return parts[o.Part]
}

func (m *machine) add(prev, cur Snapshot, dt time.Duration) {
	step := difference(prev, cur)
	seconds := dt.Seconds()
	m.Seconds += seconds
	m.Proc += max(0, cur.Busy-prev.Busy)
	ram := step.ram && dt <= 5*time.Minute
	if ram {
		m.RAMSeconds += seconds
	}
	for o, v := range step.by {
		m.total(o).add(v, seconds, ram, step.io)
	}
}

func (t *total) add(v reading, seconds float64, ram, io bool) {
	t.CPU += v.CPU
	if io && v.io {
		t.IO = true
		t.Read += v.Read
		t.Write += v.Write
	}
	if ram && v.ram {
		t.RAM = true
		t.Peak = max(t.Peak, v.RAM)
		t.ByteSeconds += float64(v.RAM) * seconds
	}
}
