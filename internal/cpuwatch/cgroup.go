package cpuwatch

import (
	"bufio"
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// CgroupCPU keeps only in-memory counters: after daemon start its first read is a baseline.
type CgroupCPU struct {
	MountRoot string // корень cgroup машины; пуст — контейнеры и занятые ядра не читаются
	lastAt    time.Time
	interval  float64
	busy      float64
	last      map[string]int64
	inodes    map[string]uint64
}

type cpuNode struct {
	path     string
	children []*cpuNode
}

type cpuAllocator struct {
	deltas    map[string]int64
	details   map[string]map[Owner]int64
	by        map[Owner]float64
	seconds   float64
	mountRoot string
	owner     func(*Task) Owner
}

// Sample reads usage_usec for a cgroup subtree and attributes each non-overlapping delta.
// Parent remainder (including cgroups that vanished between samples) is explicitly unknown.
func (c *CgroupCPU) Sample(root string, now time.Time, owner func(*Task) Owner, details map[string]int64) ([]Load, bool, error) {
	return c.sampleWith(root, now, owner, details, os.ReadDir, os.ReadFile)
}

func (c *CgroupCPU) sampleWith(root string, now time.Time, owner func(*Task) Owner, details map[string]int64, readDir func(string) ([]os.DirEntry, error), readFile func(string) ([]byte, error)) ([]Load, bool, error) {
	tree, values, inodes, err := readCPUTreeWith(root, readDir, readFile)
	if err != nil {
		return nil, false, err
	}
	all, containers := maps.Clone(values), []string(nil)
	if c.MountRoot != "" {
		if containers, err = readMachineCPU(c.MountRoot, all, inodes, readDir, readFile); err != nil {
			return nil, false, err
		}
	}
	if c.lastAt.IsZero() || now.Sub(c.lastAt) <= 0 {
		c.lastAt, c.last, c.inodes = now, all, inodes
		return nil, false, nil
	}
	dt := now.Sub(c.lastAt).Seconds()
	deltas := cpuDeltas(all, c.last, inodes, c.inodes)
	c.lastAt, c.last, c.inodes = now, all, inodes
	c.interval, c.busy = dt, 0
	if c.MountRoot != "" {
		c.busy = float64(deltas[c.MountRoot]) / 1e6 / dt
	}
	mountRoot := c.MountRoot
	if mountRoot == "" {
		mountRoot = root
	}
	alloc := cpuAllocator{deltas: deltas, details: detailCPUOwners(mountRoot, values, details, owner), by: map[Owner]float64{}, seconds: dt, mountRoot: mountRoot, owner: owner}
	alloc.add(tree)
	for _, path := range containers {
		alloc.by[Owner{Kind: KindDocker, Label: containerID(path)}] += float64(deltas[path]) / 1e6 / dt
	}
	var out []Load
	for o, cpu := range alloc.by {
		if cpu > 0 {
			out = append(out, Load{Owner: o, CPU: cpu})
		}
	}
	slices.SortFunc(out, func(a, b Load) int { return cmp.Or(cmp.Compare(b.CPU, a.CPU), ownerCmp(a.Owner, b.Owner)) })
	return out, true, nil
}

func (c *CgroupCPU) IntervalSeconds() float64 { return c.interval }

// BusyCores — занятые ядра всей машины за последний интервал; 0 — неизвестно.
func (c *CgroupCPU) BusyCores() float64 { return c.busy }

// readMachineCPU добавляет к счётчикам корень cgroup (вся машина) и контейнеры docker, живущие вне дерева
// пользователя; возвращает пути контейнеров.
func readMachineCPU(mountRoot string, values map[string]int64, inodes map[string]uint64, readDir func(string) ([]os.DirEntry, error), readFile func(string) ([]byte, error)) ([]string, error) {
	use, ok, err := readUsageWith(mountRoot, false, readFile)
	if err != nil {
		return nil, err
	}
	if ok {
		values[mountRoot] = use
	}
	slice := filepath.Join(mountRoot, "system.slice")
	ents, err := readDir(slice)
	if err != nil && !vanishedCgroup(err) {
		return nil, err
	}
	var containers []string
	for _, ent := range ents {
		path := filepath.Join(slice, ent.Name())
		if !ent.IsDir() || containerID(path) == "" {
			continue
		}
		info, err := os.Stat(path)
		if vanishedCgroup(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		use, ok, err := readUsageWith(path, false, readFile)
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		if st, ok := info.Sys().(*syscall.Stat_t); ok {
			inodes[path] = st.Ino
		}
		values[path] = use
		containers = append(containers, path)
	}
	return containers, nil
}

// containerID — полный id контейнера из docker-<id>.scope; пусто — не контейнер.
func containerID(path string) string {
	base, ok := strings.CutSuffix(filepath.Base(path), ".scope")
	id, docker := strings.CutPrefix(base, "docker-")
	if !ok || !docker {
		return ""
	}
	return id
}

// NameContainers заменяет id контейнеров именами; контейнер без имени остаётся с коротким id.
func NameContainers(loads []Load, names map[string]string) {
	for i := range loads {
		o := &loads[i].Owner
		if o.Kind != KindDocker {
			continue
		}
		if name := names[o.Label]; name != "" {
			o.Label = name
		} else {
			o.Label = o.Label[:min(12, len(o.Label))]
		}
	}
}

func cpuDeltas(values, last map[string]int64, inodes, oldInodes map[string]uint64) map[string]int64 {
	deltas := make(map[string]int64, len(values))
	for p, n := range values {
		prev, ok := last[p]
		if ok && inodes[p] != oldInodes[p] {
			deltas[p] = n
		} else if ok && n >= prev {
			deltas[p] = n - prev
		} else if !ok {
			deltas[p] = n
		}
	}
	return deltas
}

func detailCPUOwners(mountRoot string, values map[string]int64, details map[string]int64, owner func(*Task) Owner) map[string]map[Owner]int64 {
	out := map[string]map[Owner]int64{}
	for p, usec := range details {
		full := filepath.Join(mountRoot, strings.TrimPrefix(p, "/"))
		if _, live := values[full]; live || usec <= 0 {
			continue
		}
		parent := filepath.Dir(full)
		for {
			if _, ok := values[parent]; ok {
				break
			}
			next := filepath.Dir(parent)
			if next == parent {
				parent = ""
				break
			}
			parent = next
		}
		if _, ok := values[parent]; !ok {
			continue
		}
		cgroup := strings.TrimPrefix(full, mountRoot)
		if cgroup == full {
			cgroup = p
		}
		t := Task{Cgroup: cgroup}
		o := owner(&t)
		if out[parent] == nil {
			out[parent] = map[Owner]int64{}
		}
		out[parent][o] += usec
	}
	return out
}

func (a *cpuAllocator) add(n *cpuNode) {
	parent := a.deltas[n.path]
	var children int64
	for _, ch := range n.children {
		children += a.deltas[ch.path]
	}
	rem := max(parent-children, 0)
	for o, used := range proportionalCPU(rem, a.details[n.path]) {
		rem -= used
		a.by[o] += float64(used) / 1e6 / a.seconds
	}
	if len(n.children) == 0 {
		if rem <= 0 {
			return
		}
		if strings.HasSuffix(filepath.Base(n.path), ".slice") {
			a.by[Owner{Kind: KindOther, Label: "cgroup " + filepath.Base(n.path) + " (хозяин неизвестен)"}] += float64(rem) / 1e6 / a.seconds
		} else {
			cgroup := strings.TrimPrefix(n.path, a.mountRoot)
			t := Task{Cgroup: cgroup}
			a.by[a.owner(&t)] += float64(rem) / 1e6 / a.seconds
		}
		return
	}
	if rem > 0 {
		a.by[Owner{Kind: KindOther, Label: "cgroup " + filepath.Base(n.path) + " (хозяин неизвестен)"}] += float64(rem) / 1e6 / a.seconds
	}
	for _, ch := range n.children {
		a.add(ch)
	}
}

func proportionalCPU(available int64, requested map[Owner]int64) map[Owner]int64 {
	owners := make([]Owner, 0, len(requested))
	var total int64
	for o, n := range requested {
		if n > 0 {
			owners = append(owners, o)
			total += n
		}
	}
	slices.SortFunc(owners, ownerCmp)
	out := make(map[Owner]int64, len(owners))
	if available <= 0 || total <= 0 {
		return out
	}
	pool := min(available, total)
	assigned := int64(0)
	for _, o := range owners {
		share := pool * requested[o] / total
		out[o] = share
		assigned += share
	}
	for _, o := range owners {
		if assigned >= pool {
			break
		}
		if out[o] < requested[o] {
			out[o]++
			assigned++
		}
	}
	return out
}

func readCPUTreeWith(root string, readDir func(string) ([]os.DirEntry, error), readFile func(string) ([]byte, error)) (*cpuNode, map[string]int64, map[string]uint64, error) {
	values := map[string]int64{}
	inodes := map[string]uint64{}
	var walk func(string, bool) (*cpuNode, error)
	walk = func(path string, isRoot bool) (*cpuNode, error) {
		info, err := os.Stat(path)
		if err != nil {
			if !isRoot && vanishedCgroup(err) {
				return nil, nil
			}
			return nil, err
		}
		st, ok := info.Sys().(*syscall.Stat_t)
		if ok {
			inodes[path] = st.Ino
		}
		use, exists, err := readUsageWith(path, isRoot, readFile)
		if err != nil {
			return nil, err
		}
		if !exists {
			return nil, nil
		}
		n := &cpuNode{path: path}
		values[path] = use
		ents, e := readDir(path)
		if e != nil {
			if !isRoot && vanishedCgroup(e) {
				delete(values, path)
				delete(inodes, path)
				return nil, nil
			}
			return nil, e
		}
		for _, ent := range ents {
			if !ent.IsDir() {
				continue
			}
			ch, e := walk(filepath.Join(path, ent.Name()), false)
			if e != nil {
				return nil, e
			}
			if ch != nil {
				n.children = append(n.children, ch)
			}
		}
		return n, nil
	}
	n, err := walk(root, true)
	return n, values, inodes, err
}

func readUsageWith(path string, isRoot bool, readFile func(string) ([]byte, error)) (int64, bool, error) {
	use, ok, _, err := readUsageWithFound(path, isRoot, readFile)
	return use, ok, err
}

func readUsageWithFound(path string, isRoot bool, readFile func(string) ([]byte, error)) (int64, bool, bool, error) {
	data, err := readFile(filepath.Join(path, "cpu.stat"))
	if vanishedCgroup(err) {
		if !isRoot {
			return 0, false, false, nil
		}
		return 0, false, false, fmt.Errorf("%s/cpu.stat: %w", path, err)
	}
	if err != nil && !vanishedCgroup(err) {
		return 0, false, false, err
	}
	s := bufio.NewScanner(strings.NewReader(string(data)))
	for s.Scan() {
		f := strings.Fields(s.Text())
		if len(f) == 2 && f[0] == "usage_usec" {
			use, e := strconv.ParseInt(f[1], 10, 64)
			if e != nil {
				return 0, false, false, fmt.Errorf("%s: %w", path, e)
			}
			return use, true, true, nil
		}
	}
	return 0, true, false, nil
}

// ReadCgroupUsage reads usage_usec from one cgroup's cpu.stat. ok is false when
// the file or its usage_usec counter is absent.
func ReadCgroupUsage(path string) (int64, bool, error) {
	use, ok, found, err := readUsageWithFound(path, false, os.ReadFile)
	return use, ok && found, err
}

func vanishedCgroup(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENODEV)
}
