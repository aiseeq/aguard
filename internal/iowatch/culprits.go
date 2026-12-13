package iowatch

import (
	"cmp"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/aiseeq/aguard/internal/ioroute"
	"github.com/aiseeq/akit/proc"
)

// Culprits — кто дал I/O в детальных записях: сумма по имени процесса и cgroup.
//
// Запись cgroup по io.stat — не то, что её процессы записали: на btrfs коммит транзакции по fsync уходит на cgroup
// того, кто вызвал fsync (сам он мог написать килобайты), а метаданные чужих unlink и reflink пишут потоки ядра в
// корневую cgroup (лид 30.10, bpftrace: 9,5 из 10,9 ГБ записи в бурю метаданных теста). Свою запись процесс видит в
// /proc/<pid>/io write_bytes в момент, когда пачкает страницы, и метаданные тоже: reflink-копия и удаление 5000
// файлов — 8,7–12,6 МиБ write_bytes при нулевых данных (проба aguard-master 30.10). Поэтому главный виновник — по
// записи процессов cgroup (CgroupDirty), а не по io.stat.
type Culprits struct {
	ProcWrite, ProcRead, ProcMajflt                                  map[string]int64 // байты, majflt
	CgroupSwapInPath                                                 map[string]int64 // страницы по полному пути
	CgroupWrite, CgroupRead, CgroupSwapIn, CgroupSwapOut, CgroupIdle map[string]int64 // байты, страницы, мс PSI full io
	CgroupWriteOps                                                   map[string]int64
	CgroupDirty                                                      map[string]int64 // write_bytes процессов топа cgroup: данные и метаданные
	ProcessDetails                                                   map[string]ProcessDetails
	// Readable — cgroup своего user-<uid>.slice (user@<uid>.service и вход session-N.scope): /proc/<pid>/io её процессов
	// aguard читает, своя запись известна.
	// У системных служб (postgres, journald) процессы чужого uid, их write_bytes не видны — ноль там не значит «не писал».
	Readable      map[string]bool
	cgroupWrite   map[string]int64  // запись процессов по пути cgroup
	cgroupIOWrite map[string]int64  // запись по io.stat по пути cgroup; nil — сумма из сводки, замеров по путям нет
	cgroupRead    map[string]int64  // чтение cgroup по пути
	cgroupTotal   map[string]int64  // запись процессов + чтение: мера главной cgroup
	cgroupPaths   map[string]string // единственный путь по отображаемому имени, пустой при совпадении имён
	cgroupIdle    map[string]int64  // PSI full io по полному пути cgroup
	procCgroup    map[string]string // имя процесса → путь его cgroup (последней записи)
	procIO        map[string]int64  // имя процесса → запись и чтение
	foreignIO     map[string]int64  // по имени cgroup чужого uid: запись и чтение по io.stat — мера, сравнимая с главной
}

type procID struct {
	pid   int
	start uint64
}

// SumCulprits складывает детальные записи. Имя процесса — comm(pid) последней его записи: обёртки
// с exec (systemd-run, timeout, nice) меняют comm на команду, а процесс тот же. У процесса, которому
// за окно пришёл I/O ушедших детей, — «+дети».
func SumCulprits(details []Step) Culprits {
	c := Culprits{ProcWrite: map[string]int64{}, ProcRead: map[string]int64{}, ProcMajflt: map[string]int64{},
		CgroupWrite: map[string]int64{}, CgroupRead: map[string]int64{}, CgroupSwapIn: map[string]int64{}, CgroupSwapOut: map[string]int64{},
		CgroupIdle: map[string]int64{}, CgroupWriteOps: map[string]int64{}, CgroupDirty: map[string]int64{}, Readable: map[string]bool{},
		CgroupSwapInPath: map[string]int64{}, cgroupWrite: map[string]int64{}, cgroupIOWrite: map[string]int64{}, cgroupRead: map[string]int64{}, cgroupTotal: map[string]int64{}, cgroupPaths: map[string]string{}, cgroupIdle: map[string]int64{}, foreignIO: map[string]int64{}, procCgroup: map[string]string{}, procIO: map[string]int64{}}
	userTree := "/user-" + strconv.Itoa(os.Getuid()) + ".slice/"
	foreign := map[string]bool{} // имя есть и вне user-<uid>.slice (dbus-broker.service и в system.slice): своя запись неизвестна
	names := processNames(details)
	c.ProcessDetails = map[string]ProcessDetails{}
	for i := range details {
		d := &details[i]
		for j := range d.Processes {
			p := &d.Processes[j]
			name := names[procID{p.PID, p.Start}]
			if p.Cmdline != "" {
				c.ProcessDetails[name] = ProcessDetails{Cmdline: p.Cmdline, CWD: p.CWD}
			}
			c.ProcWrite[name] += p.WriteBytes
			c.ProcRead[name] += p.ReadBytes
			c.ProcMajflt[name] += p.Majflt
			c.procIO[name] += p.WriteBytes + p.ReadBytes
			if p.Cgroup != "" {
				c.procCgroup[name] = p.Cgroup
				group := rememberCgroupPath(c.cgroupPaths, p.Cgroup)
				if p.WriteBytes > 0 {
					c.CgroupDirty[group] += p.WriteBytes
					c.cgroupWrite[p.Cgroup] += p.WriteBytes
					c.cgroupTotal[p.Cgroup] += p.WriteBytes
				}
			}
		}
		for j := range d.Cgroups {
			g := &d.Cgroups[j]
			name := rememberCgroupPath(c.cgroupPaths, g.Path)
			if !cgroupActive(*g) {
				continue
			}
			c.CgroupWrite[name] += g.WriteBytes
			c.cgroupIOWrite[g.Path] += g.WriteBytes
			c.CgroupRead[name] += g.ReadBytes
			c.CgroupSwapIn[name] += g.SwapIn
			c.CgroupSwapInPath[g.Path] += g.SwapIn
			c.CgroupSwapOut[name] += g.SwapOut
			c.CgroupIdle[name] += g.IOFullUS / 1000
			c.cgroupIdle[g.Path] += g.IOFullUS / 1000
			c.CgroupWriteOps[name] += g.WriteOps
			c.cgroupRead[g.Path] += g.ReadBytes
			c.cgroupTotal[g.Path] += g.ReadBytes
			if strings.Contains(g.Path, userTree) {
				c.Readable[name] = true
			} else {
				foreign[name] = true
				c.foreignIO[name] += g.WriteBytes + g.ReadBytes
			}
		}
	}
	for name := range foreign {
		delete(c.Readable, name)
	}
	return c
}

// writerPath — путь cgroup с отображаемым именем name, записавшей по мере writes вдвое больше любой тёзки (запись тёзки —
// по большей из мер); "" — замеры тёзок не различают.
func (c *Culprits) writerPath(name string, writes map[string]int64) string {
	rivals := make(map[string]int64)
	for _, measure := range []map[string]int64{c.cgroupWrite, c.cgroupIOWrite} {
		for path, v := range measure {
			if CgroupName(path) == name {
				rivals[path] = max(rivals[path], v)
			}
		}
	}
	for _, path := range slices.Sorted(maps.Keys(rivals)) { // победитель один: вдвое больше любой тёзки
		best := writes[path] > 0
		for rival, v := range rivals {
			best = best && (rival == path || writes[path] >= 2*v)
		}
		if best {
			return path
		}
	}
	return ""
}

func rememberCgroupPath(paths map[string]string, path string) string {
	name := CgroupName(path)
	if !filepath.IsAbs(path) {
		return name
	}
	if previous, seen := paths[name]; seen && previous != path {
		paths[name] = ""
	} else {
		paths[name] = path
	}
	return name
}

// ChildrenMark — пометка в имени процесса: в его I/O за окно вошёл I/O ушедших детей.
const ChildrenMark = "+дети"

// processNames — имя каждого процесса окна: последний comm, «+дети», если хоть раз был Children.
func processNames(details []Step) map[procID]string {
	comm := map[procID]string{}
	kids := map[procID]bool{}
	for i := range details {
		for j := range details[i].Processes {
			p := &details[i].Processes[j]
			id := procID{p.PID, p.Start}
			comm[id] = p.Comm
			kids[id] = kids[id] || p.Children
		}
	}
	names := make(map[procID]string, len(comm))
	for id, name := range comm {
		suffix := ""
		if kids[id] {
			suffix = ChildrenMark
		}
		names[id] = fmt.Sprintf("%s(%d)%s", name, id.pid, suffix)
	}
	return names
}

// ProcBase — имя процесса из processNames без pid и пометки детей; comm-версию Claude Code сводит к claude.
func ProcBase(name string) string {
	if i := strings.LastIndex(name, "("); i > 0 {
		name = name[:i]
	}
	if claudeVersion(name) {
		return "claude"
	}
	return name
}

func claudeVersion(name string) bool {
	parts := strings.Split(name, ".")
	if len(parts) != 3 {
		return false
	}
	for _, part := range parts {
		if part == "" {
			return false
		}
		for _, r := range part {
			if r < '0' || r > '9' {
				return false
			}
		}
	}
	return true
}

// MainCgroup — путь cgroup с наибольшей суммой записи её процессов и чтения; "" — нет.
func (c *Culprits) MainCgroup() string {
	var best string
	for path, v := range c.cgroupTotal {
		if v > 0 && (best == "" || v > c.cgroupTotal[best] || v == c.cgroupTotal[best] && path < best) {
			best = path
		}
	}
	return best
}

// MainProc — имя (comm(pid), как в списках процессов) процесса главной cgroup main с наибольшими записью и чтением;
// "" — такого нет.
func (c *Culprits) MainProc(main string) string {
	if !filepath.IsAbs(main) {
		return ""
	}
	var best string
	for name, v := range c.procIO {
		if c.procCgroup[name] != main || v <= 0 {
			continue
		}
		if best == "" || v > c.procIO[best] || v == c.procIO[best] && name < best {
			best = name
		}
	}
	return best
}

// LeafProc — крупнейший экземпляр имени процесса с наибольшей суммой I/O в main, если главный процесс — обёртка
// и сумма листа набрала не меньше четверти её I/O. Пусто означает оставить MainProc. Claude Code иногда сообщает
// версию вместо имени comm.
func (c *Culprits) LeafProc(main string, wrappers []string) string {
	root := c.MainProc(main)
	if root == "" || !ioroute.IsWrapper(ProcBase(root), wrappers) {
		return ""
	}
	type candidate struct {
		total     int64
		largest   string
		largestIO int64
	}
	byBase := map[string]candidate{}
	for _, name := range slices.Sorted(maps.Keys(c.procIO)) {
		value := c.procIO[name]
		if c.procCgroup[name] != main || value <= 0 || ioroute.IsWrapper(ProcBase(name), wrappers) {
			continue
		}
		base := ProcBase(name)
		v := byBase[base]
		v.total += value
		if v.largest == "" || value > v.largestIO || value == v.largestIO && name < v.largest {
			v.largest, v.largestIO = name, value
		}
		byBase[base] = v
	}
	var best string
	var selected candidate
	bases := slices.Sorted(maps.Keys(byBase))
	for i := len(bases) - 1; i >= 0; i-- {
		base := bases[i]
		v := byBase[base]
		if best == "" || v.total > selected.total || v.total == selected.total && base < best {
			best, selected = base, v
		}
	}
	if best == "" || selected.total*4 < c.procIO[root] {
		return ""
	}
	return selected.largest
}

// ForeignOver — cgroup чужого uid (не Readable, не главная) с наибольшим I/O по io.stat (запись и чтение), если
// он больше всей меры главной: своя запись её процессов не видна, и главная выбрана без неё. Без главной возвращает
// наибольшую чужую cgroup с ненулевым I/O. Это может быть и коммит btrfs по её fsync (postgres 30.10 12:15), и
// настоящая запись (контейнеры docker) — отличить нечем, поэтому случай помечается неточным (проверка 30.10).
func (c *Culprits) ForeignOver(main string) (Ranked, bool) {
	var best Ranked
	for _, name := range slices.Sorted(maps.Keys(c.foreignIO)) {
		v := c.foreignIO[name]
		if name != CgroupName(main) && v > 0 && (main == "" || v > c.cgroupTotal[main]) && v > best.Value {
			best = Ranked{name, v}
		}
	}
	return best, best.Value > 0
}

// CgroupName — имя cgroup для человека: scope сессии агента — имя сессии; приложение рабочего стола
// (app-<id>@<хэш>.service, app-<id>-<pid>.scope) — его id: экземпляры одного приложения в итоге
// складываются; контейнер docker — короткий id; иначе последний компонент.
func CgroupName(path string) string {
	if name, _, ok := proc.SessionScope(path); ok {
		return name
	}
	base := filepath.Base(filepath.Clean(path))
	if id, ok := strings.CutPrefix(base, "app-"); ok {
		id = strings.TrimSuffix(strings.TrimSuffix(id, ".service"), ".scope")
		if at := strings.IndexByte(id, '@'); at > 0 {
			return id[:at]
		}
		if dash := strings.LastIndexByte(id, '-'); dash > 0 && strings.Trim(id[dash+1:], "0123456789") == "" {
			return id[:dash]
		}
		return id
	}
	if id, ok := strings.CutPrefix(base, "docker-"); ok && len(id) > 12+len(".scope") {
		return "docker-" + id[:12]
	}
	return base
}

// Ranked — до limit имён меры по убыванию значения (при равенстве — по имени), нули пропускаются.
type Ranked struct {
	Name  string `json:"name"`
	Value int64  `json:"value"`
}

func Rank(m map[string]int64, limit int) []Ranked {
	out := make([]Ranked, 0, len(m))
	for name, v := range m {
		if v > 0 {
			out = append(out, Ranked{name, v})
		}
	}
	slices.SortFunc(out, func(a, b Ranked) int {
		if c := cmp.Compare(b.Value, a.Value); c != 0 {
			return c
		}
		return cmp.Compare(a.Name, b.Name)
	})
	return out[:min(limit, len(out))]
}
