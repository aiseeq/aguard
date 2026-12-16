package iowatch

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/aiseeq/aguard/internal/cgroupstats"
	"github.com/aiseeq/aguard/internal/evictors"
	"github.com/aiseeq/akit/proc"
)

// cgroupLeavesEvery — как часто дерево cgroup обходится заново без повода: лист мог получить
// процессы, а время папки от этого не меняется.
const cgroupLeavesEvery = 10 * time.Second

// filePagesMin — порог сохранения неактивного листа с грязными страницами и writeback.
const filePagesMin = 1 << 20

// cgroupReader — дельты листьев cgroup v2 с процессами: io.stat по диску и dm над ним, memory.stat
// (своп, majflt и моментальный anon), PSI full io и memory, CPU из cpu.stat.
//
// Новая cgroup видна со следующего прохода: каждый проход сверяет время изменения внутренних папок
// дерева (их около двадцати; mkdir и rmdir потомка его меняют) и при расхождении обходит дерево.
// Лист, созданный после прошлого обхода, получает счётчики целиком: они начинаются с нуля, а
// короткий scope иначе не попал бы в итог совсем.
type cgroupReader struct {
	root          string
	userSlice     string
	devices       []string // major:minor: диск и dm поверх него, см. blockDevices
	leaves        []string
	graftLeaves   []string // graft-heavy scopes; refreshed with leaves, not scanned on each detail pass
	leavesAt      time.Time
	inner         map[string]time.Time // внутренние папки (и корень) → время изменения при обходе
	emptyLeaves   []string
	emptyStats    map[string]*cgroupEntry
	newEmpty      map[string]bool // новые пустые листья прошлого обхода: процессы в них вот-вот перенесут
	refreshNeeded bool
	leafInodes    map[string]cgroupInode
	freshInode    map[string]bool
	groups        map[string]*cgroupEntry
	buf           []byte
	ioScr         [][ioFields]int64
	capFiles      map[string]*cachedFile           // io.max листьев и предков по пути от root
	capPass       map[string]Cap                   // потолок папки в текущем проходе
	readStatus    func(string) ([]byte, error)     // replaceable in tests
	walkTree      func(string) (cgroupTree, error) // replaceable in tests
}

type cgroupInode struct{ dev, ino uint64 }

type cgroupEntry struct {
	ioStat, memStat, ioPSI, memPSI, cpuStat cachedFile
	io                                      [][ioFields]int64 // накопительные по устройствам
	swapIn, swapOut, majflt                 int64
	swapCurrent                             cachedFile
	inode                                   cgroupInode
	ioFull, memFull, cpuUS                  int64
	anonKnown                               bool
	primed                                  bool // false — первое чтение только запоминает; новый лист — с нулей
}

func newCgroupReader(root string, devices []string) *cgroupReader {
	r := &cgroupReader{root: root, devices: devices, groups: map[string]*cgroupEntry{}, emptyStats: map[string]*cgroupEntry{}, userSlice: fmt.Sprintf("user.slice/user-%d.slice/", os.Getuid()), inner: map[string]time.Time{},
		buf: make([]byte, 8192), ioScr: make([][ioFields]int64, len(devices)), capFiles: map[string]*cachedFile{}, capPass: map[string]Cap{}, leafInodes: map[string]cgroupInode{}, freshInode: map[string]bool{}}
	r.walkTree = walkCgroups
	return r
}

func (r *cgroupReader) close() {
	for rel, g := range r.groups {
		g.close()
		delete(r.groups, rel)
	}
	for _, f := range r.emptyStats {
		f.close()
	}
	r.dropCapFiles(nil)
}

func (g *cgroupEntry) close() {
	for _, f := range []*cachedFile{&g.ioStat, &g.memStat, &g.ioPSI, &g.memPSI, &g.cpuStat, &g.swapCurrent} {
		f.close()
	}
}

// refreshIfNeeded обновляет листья при изменении дерева или истечении интервала.
func (r *cgroupReader) refreshIfNeeded(at time.Time) error {
	if r.leavesAt.IsZero() || len(r.newEmpty) > 0 || r.refreshNeeded || at.Sub(r.leavesAt) >= cgroupLeavesEvery || r.treeChanged() {
		return r.refresh(at)
	}
	return nil
}

// read добавляет в s ненулевые дельты листьев; первое чтение листа только запоминает счётчики.
// Ошибка одного листа пропускает только его (skipped), err — сбой обхода дерева.
func (r *cgroupReader) read(s *Step) (skipped, err error) {
	if err := r.refreshIfNeeded(s.At); err != nil {
		return nil, err
	}
	failed := 0
	var first error
	clear(r.capPass)
	totals := &CgroupPageTotals{}
	complete := true
	for _, rel := range r.leaves {
		g := r.groups[rel]
		if g == nil {
			complete = false
			continue // пропал в прошлом проходе: до обновления списка не читается
		}
		item, err := r.readGroup(rel, g)
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENODEV) {
			complete = false
			if statErr := r.handleGroupReadError(rel, g); statErr != nil {
				if failed++; first == nil {
					first = statErr
				}
			}
			continue
		}
		if err != nil {
			complete = false
			if failed++; first == nil {
				first = err // счётчики листа не сдвинулись: дельта уйдёт в следующий проход
			}
			continue
		}
		if item.pagesMissing {
			totals.Skipped++
		} else if !item.pagesKnown {
			complete = false
		}
		item.pagesKnown, item.pagesMissing = false, false
		totals.Dirty += item.FileDirty
		totals.Writeback += item.FileWriteback
		// AnonB — моментальное, лист в проход не выводит: иначе каждый спящий лист с памятью.
		if cgroupActive(item) || item.FileDirty+item.FileWriteback >= filePagesMin {
			r.appendActiveCgroup(s, rel, item, &failed, &first)
		}
		err = r.addMemoryGroup(s, rel, g, item.AnonB)
		if err != nil {
			if failed++; first == nil {
				first = err
			}
		}
	}
	emptyComplete, emptyFailed, emptyFirst := r.readEmptyPages(s, totals)
	complete = complete && emptyComplete
	failed += emptyFailed
	if first == nil {
		first = emptyFirst
	}
	totals.Complete = complete
	s.CgroupPageTotals = totals
	if failed > 0 {
		return fmt.Errorf("пропущено cgroup: %d, первая ошибка: %w", failed, first), nil
	}
	return nil, nil
}

func (r *cgroupReader) appendActiveCgroup(s *Step, rel string, item Cgroup, failed *int, first *error) {
	// Потолок не прочитан — лист идёт без него (вне потолка): его простой остаётся простоем машины.
	cap, err := r.capOf(rel)
	if err != nil {
		if (*failed)++; *first == nil {
			*first = fmt.Errorf("потолок %s (лист учтён без него): %w", rel, err)
		}
	} else {
		item.Cap = cap
	}
	s.Cgroups = append(s.Cgroups, item)
}

func (r *cgroupReader) handleGroupReadError(rel string, g *cgroupEntry) error {
	inode, err := r.statCgroup(filepath.Join(r.root, rel))
	if errors.Is(err, os.ErrNotExist) {
		g.close()
		delete(r.groups, rel)
		return nil
	}
	if err != nil {
		return fmt.Errorf("stat cgroup %s: %w", rel, err)
	}
	if inode != g.inode {
		r.refreshNeeded = true // inode verification in refresh replaces the entry
		return nil
	}
	g.close() // keep counters, reopen files on the next pass
	return nil
}

// readEmptyPages учитывает страницы листьев, покинутых процессами.
func (r *cgroupReader) readEmptyPages(s *Step, totals *CgroupPageTotals) (complete bool, failed int, first error) {
	complete = true
	// Пустые листья могут ещё держать грязные страницы после выхода последнего процесса.
	for _, rel := range r.emptyLeaves {
		f := r.emptyStats[rel]
		if f == nil {
			inode, err := r.statCgroup(filepath.Join(r.root, rel))
			if err != nil {
				complete = false
				if failed++; first == nil {
					first = fmt.Errorf("stat cgroup %s: %w", rel, err)
				}
				continue
			}
			f = &cgroupEntry{inode: inode, memStat: cachedFile{path: filepath.Join(r.root, rel, "memory.stat")},
				swapCurrent: cachedFile{path: filepath.Join(r.root, rel, "memory.swap.current")}}
			r.emptyStats[rel] = f
		}
		var data []byte
		var e error
		r.buf, data, e = f.memStat.read(r.buf)
		var m memStat
		if e == nil {
			m, e = parseMemStat(data)
		}
		if e != nil {
			if missingCgroupFile(e) || errors.Is(e, os.ErrPermission) || errors.Is(e, syscall.EPERM) {
				if missingCgroupFile(e) {
					f.close() // лист пересоздан с тем же путём: следующий проход откроет новый файл
				}
				totals.Skipped++
				continue
			}
			complete = false
			if failed++; first == nil {
				first = fmt.Errorf("memory.stat %s: %w", rel, e)
			}
			continue
		}
		if strings.HasPrefix(rel, r.userSlice) {
			f.anonKnown = m.anonKnown
			if addErr := r.addMemoryGroup(s, rel, f, m.anon); addErr != nil {
				if failed++; first == nil {
					first = addErr
				}
			}
		}
		if !m.fileDirtyKnown || !m.fileWritebackKnown {
			complete = false
		}
		totals.Dirty += m.fileDirty
		totals.Writeback += m.fileWriteback
		if m.fileDirty+m.fileWriteback >= filePagesMin {
			item := Cgroup{Path: "/" + rel, FileDirty: m.fileDirty, FileWriteback: m.fileWriteback}
			if item.Cap, e = r.capOf(rel); e != nil {
				if failed++; first == nil {
					first = e
				}
			}
			s.Cgroups = append(s.Cgroups, item)
		}
	}
	return complete, failed, first
}

// cgroupActive — прежнее правило попадания листа в детали и профили по дельтам.
func cgroupActive(g Cgroup) bool {
	return g.ReadBytes|g.WriteBytes|g.ReadOps|g.WriteOps|g.SwapIn|g.SwapOut|g.Majflt|g.IOFullUS|g.MemFullUS|g.CPUUS != 0
}

// Anon remains a candidate machine-wide. A missing swap reading breaks the
// pair of samples, so returning counters cannot look like growth from zero.
func (r *cgroupReader) addMemoryGroup(s *Step, rel string, entry *cgroupEntry, anon int64) error {
	group := evictors.Group{Path: "/" + rel, Anon: anon, AnonMissing: !entry.anonKnown}
	var err error
	if strings.HasPrefix(rel, r.userSlice) {
		group.Session = isAgentScope(rel)
		var data []byte
		if r.buf, data, err = entry.swapCurrent.read(r.buf); err == nil {
			group.Swap, err = parseIntBytes(bytes.TrimSpace(data))
		}
		group.SwapMissing = err != nil
	}
	s.memoryGroups = append(s.memoryGroups, group)
	if missingCgroupFile(err) {
		entry.swapCurrent.close()
		return nil
	}
	if err != nil {
		return fmt.Errorf("memory.swap.current %s: %w", rel, err)
	}
	return nil
}

func missingCgroupFile(err error) bool {
	return errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENODEV)
}

// isAgentScope recognizes cl sessions and worker jobs with a routable unit.
func isAgentScope(rel string) bool {
	unit := proc.ServiceUnit(rel)
	if strings.HasPrefix(unit, "worker-job-") && len(unit) > len("worker-job-.service") {
		return true
	}
	if filepath.Base(filepath.Dir(rel)) != "agents.slice" {
		return false
	}
	_, _, ok := proc.ScopeName(filepath.Base(rel))
	return ok
}

// processSource chooses the member with greatest RssAnon for an eligible changed cgroup.
func (r *cgroupReader) processSource(path, procRoot string) (string, error) {
	rel := strings.TrimPrefix(path, string(filepath.Separator))
	b, err := os.ReadFile(filepath.Join(r.root, rel, "cgroup.procs"))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENODEV) {
			return "", nil
		}
		return "", fmt.Errorf("cgroup.procs %s: %w", path, err)
	}
	name, maxAnon := "", int64(-1)
	for field := range strings.FieldsSeq(string(b)) {
		pid, err := strconv.Atoi(field)
		if err != nil {
			return "", fmt.Errorf("cgroup.procs %s: pid %q: %w", path, field, err)
		}
		statusPath := filepath.Join(procRoot, strconv.Itoa(pid), "status")
		readStatus := r.readStatus
		if readStatus == nil {
			readStatus = os.ReadFile
		}
		data, err := readStatus(statusPath)
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ESRCH) {
			continue
		}
		if errors.Is(err, os.ErrPermission) || errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EACCES) {
			continue
		}
		if err != nil {
			return "", fmt.Errorf("/proc/%d/status: %w", pid, err)
		}
		process, anon, err := parseStatusAnon(data)
		// A process with incomplete status is not a usable source; try its peers.
		//nolint:silent-error-handling // Other members may have readable complete status files
		if err != nil {
			continue
		}
		if anon > maxAnon {
			name, maxAnon = process, anon
		}
	}
	return name, nil
}

func parseStatusAnon(data []byte) (string, int64, error) {
	name := ""
	var anon int64 = -1
	for line := range strings.SplitSeq(string(data), "\n") {
		key, value, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		switch key {
		case "Name":
			name = strings.TrimSpace(value)
		case "RssAnon":
			fields := strings.Fields(value)
			if len(fields) < 1 {
				return "", 0, fmt.Errorf("RssAnon без значения")
			}
			n, err := strconv.ParseInt(fields[0], 10, 64)
			if err != nil {
				return "", 0, fmt.Errorf("RssAnon: %w", err)
			}
			anon = n
		}
	}
	if name == "" || anon < 0 {
		return "", 0, fmt.Errorf("нет Name или RssAnon")
	}
	return name, anon, nil
}

// treeChanged — у какой-то внутренней папки сменилось время изменения (создан или удалён потомок).
func (r *cgroupReader) treeChanged() bool {
	for dir, mtime := range r.inner {
		info, err := os.Stat(dir)
		if err != nil || !info.ModTime().Equal(mtime) {
			return true // пропала или изменилась: обход разберётся
		}
	}
	return false
}

// refresh перечитывает список листьев; у исчезнувших закрывает файлы и забывает счётчики. Лист,
// созданный после прошлого обхода, начинает с нулевых счётчиков.
func (r *cgroupReader) refresh(now time.Time) error {
	prev := r.leavesAt
	tree, err := r.walkTree(r.root)
	if err != nil {
		return fmt.Errorf("обойти cgroup %s: %w", r.root, err)
	}
	currentInodes, newEmpty, err := r.snapshotLeafInodes(tree, !prev.IsZero())
	if err != nil {
		return err
	}
	live, graftLeaves, err := r.refreshActiveGroups(tree.leaves, currentInodes)
	if err != nil {
		return err
	}
	for rel, g := range r.groups {
		if !live[rel] {
			g.close()
			delete(r.groups, rel)
		}
	}
	for _, rel := range tree.empty {
		inode := currentInodes[rel]
		if f := r.emptyStats[rel]; f != nil && f.inode != inode {
			f.close()
			delete(r.emptyStats, rel)
			r.dropCapPath(rel)
			r.freshInode[rel] = true
			newEmpty[rel] = true
		}
	}
	r.newEmpty = newEmpty
	empty := make(map[string]bool, len(tree.empty))
	for _, rel := range tree.empty {
		empty[rel] = true
	}
	for rel, f := range r.emptyStats {
		if !empty[rel] {
			f.close()
			delete(r.emptyStats, rel)
		}
	}
	for rel := range r.freshInode {
		if _, live := currentInodes[rel]; !live {
			delete(r.freshInode, rel)
		}
	}
	r.leafInodes = currentInodes
	r.emptyLeaves = tree.empty
	r.leaves, r.graftLeaves, r.leavesAt, r.inner = tree.leaves, graftLeaves, now, tree.inner
	keep := make(map[string]bool, len(tree.leaves)+len(tree.empty)+len(tree.inner))
	for _, rel := range tree.leaves {
		keep[rel] = true
	}
	for _, rel := range tree.empty {
		keep[rel] = true
	}
	for dir := range tree.inner {
		rel, err := filepath.Rel(r.root, dir)
		if err != nil {
			return fmt.Errorf("папка %s вне %s: %w", dir, r.root, err)
		}
		keep[rel] = true
	}
	r.dropCapFiles(keep)
	r.refreshNeeded = false
	return nil
}

func (r *cgroupReader) refreshActiveGroups(leaves []string, inodes map[string]cgroupInode) (map[string]bool, []string, error) {
	live := make(map[string]bool, len(leaves))
	graftLeaves := make([]string, 0)
	graftSeen := make(map[string]bool)
	for _, rel := range leaves {
		live[rel] = true
		if path := graftScopePath("/" + strings.TrimPrefix(rel, "/")); path != "" && !graftSeen[path] {
			graftSeen[path] = true
			graftLeaves = append(graftLeaves, path)
		}
		inode := inodes[rel]
		if g := r.groups[rel]; g != nil && g.inode != inode {
			g.close()
			delete(r.groups, rel)
			r.dropCapPath(rel)
			r.freshInode[rel] = true
		}
		if r.groups[rel] == nil {
			g, err := r.newCgroupEntry(rel, inode, r.freshInode[rel])
			if err != nil {
				return nil, nil, err
			}
			r.groups[rel] = g
			delete(r.freshInode, rel)
		}
	}
	return live, graftLeaves, nil
}

func (r *cgroupReader) snapshotLeafInodes(tree cgroupTree, hadSnapshot bool) (map[string]cgroupInode, map[string]bool, error) {
	current := make(map[string]cgroupInode, len(tree.leaves)+len(tree.empty))
	newEmpty := map[string]bool{}
	empty := make(map[string]bool, len(tree.empty))
	for _, rel := range tree.empty {
		empty[rel] = true
	}
	paths := append(append([]string(nil), tree.leaves...), tree.empty...)
	for _, rel := range paths {
		inode, err := r.statCgroup(filepath.Join(r.root, rel))
		if err != nil {
			return nil, nil, fmt.Errorf("stat cgroup %s: %w", rel, err)
		}
		current[rel] = inode
		previous, existed := r.leafInodes[rel]
		changed := existed && previous != inode || !existed && hadSnapshot
		if !changed {
			continue
		}
		r.freshInode[rel] = true
		r.dropCapPath(rel)
		if empty[rel] {
			newEmpty[rel] = true
		}
	}
	return current, newEmpty, nil
}

func (r *cgroupReader) newCgroupEntry(rel string, inode cgroupInode, primed bool) (*cgroupEntry, error) {
	base := filepath.Join(r.root, rel)
	file := func(name string) cachedFile { return cachedFile{path: filepath.Join(base, name)} }
	return &cgroupEntry{inode: inode, ioStat: file("io.stat"), memStat: file("memory.stat"), ioPSI: file("io.pressure"),
		memPSI: file("memory.pressure"), cpuStat: file("cpu.stat"), swapCurrent: file("memory.swap.current"), io: make([][ioFields]int64, len(r.devices)),
		primed: primed}, nil
}

func (r *cgroupReader) dropCapPath(rel string) {
	if f := r.capFiles[rel]; f != nil {
		f.close()
		delete(r.capFiles, rel)
	}
}

func (r *cgroupReader) statCgroup(dir string) (cgroupInode, error) {
	var st syscall.Stat_t
	if err := syscall.Stat(dir, &st); err != nil {
		return cgroupInode{}, fmt.Errorf("stat cgroup directory %s: %w", dir, err)
	}
	return cgroupInode{dev: uint64(st.Dev), ino: st.Ino}, nil
}

// readGroup читает пять файлов листа и считает дельты. Нет io.stat, memory.stat или cpu.stat
// (контроллер не включён; cpu.stat в cgroup v2 есть всегда, но лист мог пропасть) — по ним нули.
func (r *cgroupReader) readGroup(rel string, g *cgroupEntry) (Cgroup, error) {
	item := Cgroup{Path: "/" + rel}
	var data []byte
	var err error
	if r.buf, data, err = g.ioPSI.read(r.buf); err != nil {
		return item, err
	}
	_, ioFull, err := parsePressureTotals(data)
	if err != nil {
		return item, fmt.Errorf("разобрать %s: %w", g.ioPSI.path, err)
	}
	if r.buf, data, err = g.memPSI.read(r.buf); err != nil {
		return item, err
	}
	_, memFull, err := parsePressureTotals(data)
	if err != nil {
		return item, fmt.Errorf("разобрать %s: %w", g.memPSI.path, err)
	}
	clear(r.ioScr)
	if r.buf, data, err = g.ioStat.read(r.buf); err == nil {
		err = parseIOStat(data, r.devices, r.ioScr)
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return item, fmt.Errorf("io.stat %s: %w", rel, err)
	}
	item.NoIO = err != nil
	var mem memStat
	if r.buf, data, err = g.memStat.read(r.buf); err == nil {
		mem, err = parseMemStat(data)
		item.pagesKnown = err == nil && mem.fileDirtyKnown && mem.fileWritebackKnown
	} else if errors.Is(err, os.ErrNotExist) {
		item.pagesMissing = true
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return item, fmt.Errorf("memory.stat %s: %w", rel, err)
	}
	var cpuUS int64
	if r.buf, data, err = g.cpuStat.read(r.buf); err == nil {
		cpuUS, err = parseCPUStatUsage(data)
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return item, fmt.Errorf("cpu.stat %s: %w", rel, err)
	}
	g.anonKnown = mem.anonKnown
	item.AnonB = mem.anon
	item.FileDirty, item.FileWriteback = mem.fileDirty, mem.fileWriteback
	if g.primed {
		item.ReadBytes, item.WriteBytes = maxDelta(r.ioScr, g.io, ioReadBytes), maxDelta(r.ioScr, g.io, ioWriteBytes)
		item.ReadOps, item.WriteOps = maxDelta(r.ioScr, g.io, ioReadOps), maxDelta(r.ioScr, g.io, ioWriteOps)
		item.SwapIn, item.SwapOut, item.Majflt = delta(mem.swapIn, g.swapIn), delta(mem.swapOut, g.swapOut), delta(mem.majflt, g.majflt)
		item.IOFullUS, item.MemFullUS, item.CPUUS = delta(ioFull, g.ioFull), delta(memFull, g.memFull), delta(cpuUS, g.cpuUS)
	}
	copy(g.io, r.ioScr)
	g.swapIn, g.swapOut, g.majflt, g.ioFull, g.memFull, g.cpuUS, g.primed = mem.swapIn, mem.swapOut, mem.majflt, ioFull, memFull, cpuUS, true
	return item, nil
}

// cgroupTree — итог обхода: листья с процессами и без (пути от root), внутренние папки со временем.
type cgroupTree struct {
	leaves, empty []string
	inner         map[string]time.Time
}

// walkCgroups обходит дерево cgroup: листья (без подпапок) с непустым cgroup.procs — по правилу
// cgroup v2 процессы с контроллерами живут только в листьях.
func walkCgroups(root string) (cgroupTree, error) {
	tree := cgroupTree{inner: map[string]time.Time{}}
	buf := make([]byte, 16)
	var walk func(dir, rel string) error
	walk = func(dir, rel string) error {
		info, err := os.Stat(dir) // до чтения: потомок, созданный во время обхода, сменит время
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, os.ErrPermission) {
			return nil // папки уже нет или она чужая
		}
		if err != nil {
			return err
		}
		entries, err := os.ReadDir(dir)
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, os.ErrPermission) {
			return nil
		}
		if err != nil {
			return err
		}
		leaf := true
		for _, entry := range entries {
			if !entry.IsDir() {
				continue
			}
			leaf = false
			if err := walk(filepath.Join(dir, entry.Name()), filepath.Join(rel, entry.Name())); err != nil {
				return err
			}
		}
		if !leaf || rel == "" {
			tree.inner[dir] = info.ModTime()
			return nil
		}
		populated, err := hasProcesses(filepath.Join(dir, "cgroup.procs"), buf)
		if err != nil {
			return err
		}
		if populated {
			tree.leaves = append(tree.leaves, rel)
		} else {
			tree.empty = append(tree.empty, rel)
		}
		return nil
	}
	if err := walk(root, ""); err != nil {
		return cgroupTree{}, err
	}
	return tree, nil
}

func hasProcesses(path string, buf []byte) (bool, error) {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, os.ErrPermission) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("открыть %s: %w", path, err)
	}
	defer f.Close()
	n, err := f.Read(buf)
	if errors.Is(err, io.EOF) || errors.Is(err, syscall.ENODEV) {
		return false, nil // процессов нет или лист пропал
	}
	if err != nil {
		return false, fmt.Errorf("прочитать %s: %w", path, err)
	}
	return len(bytes.TrimSpace(buf[:n])) > 0, nil
}

// maxDelta — наибольшая по устройствам дельта поля io.stat: одна и та же запись видна и на диске,
// и на dm поверх него, сумма посчитала бы её дважды.
func maxDelta(cur, prev [][ioFields]int64, field int) int64 {
	var best int64
	for dev := range cur {
		best = max(best, delta(cur[dev][field], prev[dev][field]))
	}
	return best
}

// memStat — нужное из memory.stat листа: счётчики свопа и majflt, моментальный anon (байт).
type memStat struct {
	swapIn, swapOut, majflt, anon, fileDirty, fileWriteback int64
	anonKnown, fileDirtyKnown, fileWritebackKnown           bool
}

// parseMemStat — pswpin, pswpout, pgmajfault и anon из memory.stat.
func parseMemStat(data []byte) (memStat, error) {
	var m memStat
	err := cgroupstats.EachKeyed(data, func(key []byte, value int64) {
		switch {
		case bytes.Equal(key, []byte("pswpin")):
			m.swapIn = value
		case bytes.Equal(key, []byte("pswpout")):
			m.swapOut = value
		case bytes.Equal(key, []byte("pgmajfault")):
			m.majflt = value
		case bytes.Equal(key, []byte("file_dirty")):
			m.fileDirty, m.fileDirtyKnown = value, true
		case bytes.Equal(key, []byte("file_writeback")):
			m.fileWriteback, m.fileWritebackKnown = value, true
		case bytes.Equal(key, []byte("anon")):
			m.anon, m.anonKnown = value, true
		}
	})
	return m, err
}

// parseCPUStatUsage — usage_usec из cpu.stat листа, мкс; поля нет — ошибка.
func parseCPUStatUsage(data []byte) (int64, error) {
	usage, seen := int64(0), false
	err := cgroupstats.EachKeyed(data, func(key []byte, value int64) {
		if bytes.Equal(key, []byte("usage_usec")) {
			usage, seen = value, true
		}
	})
	if err == nil && !seen {
		err = errors.New("нет usage_usec")
	}
	return usage, err
}
