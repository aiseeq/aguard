package iowatch

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"syscall"
	"time"

	"github.com/aiseeq/akit/v2/proc"
)

const (
	topProcesses     = 5                // в запись — до стольких процессов по каждой мере
	deniedRetry      = 10               // чужой процесс (EACCES) перепроверяется раз в столько проходов: pid мог смениться
	exitedPasses     = 3                // столько проходов ждём скачка у родителя после ухода ребёнка
	cgroupRecheck    = 10 * time.Second // cgroup процесса из топа перечитывается не чаще
	direntNameSkip   = 19               // смещение d_name в linux_dirent64
	cleanerRecheck   = 100              // полный поиск потоков cleaner раз в столько проходов
	kernelThreadFlag = 0x00200000       // PF_KTHREAD
	procClockTicks   = 100              // USER_HZ в Linux ABI
)

// processReader — дельты I/O (/proc/<pid>/io) и majflt (/proc/<pid>/stat) всех своих процессов за
// детальный интервал. Чужие (EACCES) пропускаются молча, исчезнувшие — тоже; процесс, чьи файлы не
// прочитались или не разобрались, пропускается в этом проходе, остальные считаются.
//
// Новый процесс, появившийся после прошлого прохода, получает свои счётчики целиком: они начинаются
// с нуля при fork, а за неполную секунду до первого прохода dd успевает записать сотни мегабайт.
//
// Ушедший ребёнок: при wait() ядро добавляет его итог родителю, и у родителя — скачок на весь I/O
// ребёнка. Уже приписанное детям (их последние счётчики) из скачка вычитается, остаток остаётся
// родителю с пометкой Children: это хвост детей после последнего прохода, I/O детей, которых проход
// не застал, и I/O самого родителя — разделить их нечем.
type processReader struct {
	root     string
	dir      *os.File
	dirBuf   []byte
	pids     []int
	procs    map[int]*procEntry
	denied   map[int]uint64
	exited   map[int]*exitedChildren // по pid родителя
	pass     uint64
	buf      []byte
	all      []Process
	seen     []procID
	presence []procID
	readlink func(string) (string, error)
	cleaners map[int]*cleanerEntry
}

type cleanerEntry struct {
	stat  cachedFile
	start uint64
	ticks int64
}

type procEntry struct {
	stat, io                       cachedFile
	comm                           string
	ppid                           int
	start                          uint64
	rchar, wchar, read, write, maj int64 // накопительные
	pass                           uint64
	cgroup                         string
	cgroupAt                       time.Time
	cmdline, cwd                   string
	cmdlineRead                    bool
	cwdRead                        bool
}

// exitedChildren — ушедшие дети родителя, чей итог ядро добавит ему при wait().
type exitedChildren struct {
	read, write int64 // уже приписанное детям: из скачка родителя вычитается
	until       uint64
}

func newProcessReader(root string) *processReader {
	return &processReader{root: root, dirBuf: make([]byte, 32*1024), procs: map[int]*procEntry{}, denied: map[int]uint64{},
		exited: map[int]*exitedChildren{}, buf: make([]byte, 4096), readlink: os.Readlink}
}

func (r *processReader) close() {
	for pid, e := range r.procs {
		e.close()
		delete(r.procs, pid)
	}
	for pid, e := range r.cleaners {
		e.stat.close()
		delete(r.cleaners, pid)
	}
	if r.dir != nil {
		_ = r.dir.Close()
		r.dir = nil
	}
}

func (e *procEntry) close() {
	e.stat.close()
	e.io.close()
}

// read добавляет в s процессы-лидеры по записи, чтению и majflt за интервал. skipped — процессы,
// пропущенные из-за ошибки (первая ошибка и их число); err — проход не удался целиком.
func (r *processReader) read(s *Step) (skipped, err error) {
	r.pass++
	pids, err := r.listPids()
	if err != nil {
		return nil, err
	}
	r.all = r.all[:0]
	r.seen = r.seen[:0]
	var failed int
	var first error
	fail := func(err error) {
		if failed == 0 {
			first = err
		}
		failed++
	}
	readd := r.readPids(pids, s, fail)
	r.forgetUnseen()
	r.addPids(readd, s, fail)
	r.readCleaner(pids, s, fail)
	r.applyExited()
	r.updatePresence(s)
	r.selectTop(s, fail)
	if failed > 0 {
		return fmt.Errorf("пропущено процессов: %d, первая ошибка: %w", failed, first), nil
	}
	return nil, nil
}

// readPids читает известные процессы и заводит новые. Ушедший между списком pid и чтением (или чей pid уже занят)
// остаётся с прежним pass: его забудет forgetUnseen вместе с прочими ушедшими, снизу вверх, а новый процесс на этом
// pid заведёт addPids после переноса — иначе вычет внука, ушедшего раньше, остался бы у забытого родителя.
func (r *processReader) readPids(pids []int, s *Step, fail func(error)) (readd []int) {
	for _, pid := range pids {
		if at, ok := r.denied[pid]; ok && r.pass-at < deniedRetry {
			continue
		}
		if e := r.procs[pid]; e != nil {
			p, gone, err := r.update(pid, e)
			if err != nil {
				e.pass = r.pass // счётчики прежние: следующий проход посчитает дельту от них
				fail(err)
				continue
			}
			if !gone {
				r.keepProcess(pid, p, e, s)
				continue
			}
			readd = append(readd, pid) // pid переиспользован или процесс ушёл: забудет forgetUnseen, заново — addPids
			continue
		}
		r.addPid(pid, s, fail)
	}
	return readd
}

func (r *processReader) addPids(pids []int, s *Step, fail func(error)) {
	for _, pid := range pids {
		r.addPid(pid, s, fail)
	}
}

func (r *processReader) addPid(pid int, s *Step, fail func(error)) {
	if r.procs[pid] != nil { // pid уже заведён в этом проходе: не открывать файлы второй раз
		return
	}
	p, err := r.add(pid)
	if err != nil {
		fail(err)
		return
	}
	r.keepProcess(pid, p, r.procs[pid], s)
}

func (r *processReader) keepProcess(pid int, p Process, entry *procEntry, s *Step) {
	if entry != nil {
		r.seen = append(r.seen, procID{pid: pid, start: entry.start})
	}
	if p.WChar != 0 || p.RChar != 0 || p.WriteBytes != 0 {
		s.processIO = append(s.processIO, p)
	}
	r.collect(p)
}

// procDepth — число известных предков процесса в r.procs; переиспользованный pid может замкнуть цепочку, поэтому
// шагов не больше, чем процессов.
func (r *processReader) procDepth(pid int) int {
	d := 0
	for e := r.procs[pid]; e != nil && e.ppid > 0 && d < len(r.procs); d++ {
		if e = r.procs[e.ppid]; e == nil {
			break
		}
	}
	return d
}

func (r *processReader) forgetUnseen() {
	var gone []int
	for pid, e := range r.procs {
		if e.pass != r.pass {
			gone = append(gone, pid)
		}
	}
	if len(gone) > 1 {
		// Внуки раньше родителей: итог ушедших детей переносится вверх по цепочке, порядок map не влияет.
		depths := make(map[int]int, len(gone))
		for _, pid := range gone {
			depths[pid] = r.procDepth(pid)
		}
		slices.SortFunc(gone, func(a, b int) int {
			if da, db := depths[a], depths[b]; da != db {
				return db - da
			}
			return a - b
		})
	}
	for _, pid := range gone {
		if e := r.procs[pid]; e != nil && e.pass != r.pass {
			r.forget(pid, e)
		}
	}
	for pid, at := range r.denied {
		if r.pass-at >= deniedRetry {
			delete(r.denied, pid)
		}
	}
}

func (r *processReader) updatePresence(s *Step) {
	slices.SortFunc(r.seen, func(a, b procID) int {
		if a.pid != b.pid {
			return a.pid - b.pid
		}
		if a.start < b.start {
			return -1
		}
		if a.start > b.start {
			return 1
		}
		return 0
	})
	if !slices.Equal(r.seen, r.presence) {
		r.presence = append([]procID(nil), r.seen...)
	}
	s.processSeen = r.presence
}

// readCleaner считает CPU потоков btrfs-cleaner, не читая их недоступный /proc/<pid>/io.
// Известные pid проверяются каждый проход; полный поиск по comm — раз в cleanerRecheck проходов.
func (r *processReader) readCleaner(pids []int, s *Step, fail func(error)) {
	if r.cleaners == nil {
		r.cleaners = map[int]*cleanerEntry{}
	}
	search := r.pass == 1 || r.pass%cleanerRecheck == 0
	refresh := false
	present := make(map[int]bool, len(pids))
	for _, pid := range pids {
		present[pid] = true
	}
	for pid, e := range r.cleaners {
		if !present[pid] {
			e.stat.close()
			delete(r.cleaners, pid)
			refresh = true
			continue
		}
		st, err := r.readCleanerStat(e)
		if processGone(err) {
			e.stat.close()
			delete(r.cleaners, pid)
			refresh = true
			continue
		}
		if err != nil {
			fail(err)
			continue
		}
		if st.start != e.start || string(st.comm) != "btrfs-cleaner" || !kernelThread(st) {
			e.stat.close()
			delete(r.cleaners, pid)
			refresh = true
			continue
		}
		s.CleanerMS += advance(&e.ticks, st.userTicks+st.systemTicks) * 1000 / procClockTicks
	}
	if !search && !refresh {
		return
	}
	for _, pid := range pids {
		if r.cleaners[pid] != nil {
			continue
		}
		e := &cleanerEntry{stat: cachedFile{path: filepath.Join(r.root, strconv.Itoa(pid), "stat")}}
		st, err := r.readCleanerStat(e)
		if processGone(err) {
			e.stat.close()
			continue
		}
		if err != nil {
			fail(err)
			e.stat.close()
			continue
		}
		if string(st.comm) != "btrfs-cleaner" || !kernelThread(st) {
			e.stat.close()
			continue
		}
		e.start, e.ticks = st.start, st.userTicks+st.systemTicks
		r.cleaners[pid] = e
	}
}

func kernelThread(st procStat) bool { return st.ppid == 2 || st.flags&kernelThreadFlag != 0 }

func (r *processReader) readCleanerStat(e *cleanerEntry) (procStat, error) {
	var data []byte
	var err error
	if r.buf, data, err = e.stat.read(r.buf); err != nil {
		return procStat{}, err
	}
	st, err := parseProcStat(data)
	if err != nil {
		return procStat{}, fmt.Errorf("разобрать %s: %w", e.stat.path, err)
	}
	return st, nil
}

func (r *processReader) collect(p Process) {
	if p.ReadBytes|p.WriteBytes|p.Majflt != 0 {
		r.all = append(r.all, p)
	}
}

// listPids — числовые записи /proc одним getdents по открытому каталогу, без строк на каждую.
func (r *processReader) listPids() ([]int, error) {
	if r.dir == nil {
		dir, err := os.Open(r.root)
		if err != nil {
			return nil, fmt.Errorf("открыть %s: %w", r.root, err)
		}
		r.dir = dir
	}
	fd := int(r.dir.Fd())
	if _, err := syscall.Seek(fd, 0, 0); err != nil {
		return nil, fmt.Errorf("перемотать %s: %w", r.root, err)
	}
	r.pids = r.pids[:0]
	for {
		n, err := syscall.ReadDirent(fd, r.dirBuf)
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("прочитать %s: %w", r.root, err)
		}
		if n <= 0 {
			return r.pids, nil
		}
		for off := 0; off+direntNameSkip < n; {
			reclen := int(binary.NativeEndian.Uint16(r.dirBuf[off+16:]))
			if reclen == 0 || off+reclen > n {
				break
			}
			if pid, ok := direntPID(r.dirBuf[off+direntNameSkip : off+reclen]); ok {
				r.pids = append(r.pids, pid)
			}
			off += reclen
		}
	}
}

// direntPID — pid из d_name (строка до NUL). Имена не с цифры (self, sys, …) отсекаются до разбора:
// ошибка разбора создаёт объект, а их в /proc около шестидесяти на проход.
func direntPID(name []byte) (int, bool) {
	if end := bytes.IndexByte(name, 0); end >= 0 {
		name = name[:end]
	}
	if len(name) == 0 || name[0] < '1' || name[0] > '9' {
		return 0, false
	}
	pid, err := parseIntBytes(name)
	return int(pid), err == nil
}

// update — дельты известного процесса; gone — процесс ушёл или pid уже у другого.
func (r *processReader) update(pid int, e *procEntry) (p Process, gone bool, err error) {
	st, err := r.readStat(e)
	if processGone(err) {
		return p, true, nil
	}
	if err != nil {
		return p, false, err
	}
	if st.start != e.start {
		return p, true, nil
	}
	if string(st.comm) != e.comm { // comm — срез r.buf: до следующего чтения
		e.comm = string(st.comm)
	}
	rchar, wchar, read, write, err := r.readIO(e)
	if processGone(err) || errors.Is(err, os.ErrPermission) {
		return p, true, nil // ушёл или сменил владельца (exec setuid): заново решит add
	}
	if err != nil {
		return p, false, err
	}
	e.ppid, e.pass = st.ppid, r.pass
	p = Process{PID: pid, PPID: st.ppid, Comm: e.comm, Start: e.start,
		RChar: advance(&e.rchar, rchar), WChar: advance(&e.wchar, wchar),
		ReadBytes: advance(&e.read, read), WriteBytes: advance(&e.write, write), Majflt: advance(&e.maj, st.maj)}
	return p, false, nil
}

// advance — прирост счётчика; меньшее значение (зомби отдаёт нули) не принимается.
func advance(prev *int64, cur int64) int64 {
	d := delta(cur, *prev)
	if cur > *prev {
		*prev = cur
	}
	return d
}

// add заводит процесс. Первый проход только запоминает счётчики, дальше новый процесс родился после
// прошлого прохода и его счётчики целиком — его I/O за этот интервал.
func (r *processReader) add(pid int) (Process, error) {
	base := filepath.Join(r.root, strconv.Itoa(pid))
	e := &procEntry{stat: cachedFile{path: filepath.Join(base, "stat")}, io: cachedFile{path: filepath.Join(base, "io")}, pass: r.pass}
	rchar, wchar, read, write, err := r.readIO(e)
	if errors.Is(err, os.ErrPermission) {
		e.close()
		r.denied[pid] = r.pass
		return Process{}, nil
	}
	if err == nil {
		var st procStat
		if st, err = r.readStat(e); err == nil {
			e.comm, e.ppid, e.start, e.maj = string(st.comm), st.ppid, st.start, st.maj
		}
	}
	if processGone(err) {
		e.close()
		return Process{}, nil
	}
	if err != nil {
		e.close()
		return Process{}, err
	}
	e.rchar, e.wchar, e.read, e.write = rchar, wchar, read, write
	r.procs[pid] = e
	if r.pass == 1 {
		return Process{}, nil
	}
	return Process{PID: pid, PPID: e.ppid, Comm: e.comm, Start: e.start, RChar: rchar, WChar: wchar,
		ReadBytes: read, WriteBytes: write, Majflt: e.maj}, nil
}

// forget убирает процесс и запоминает его у родителя: при wait() его итог придёт родителю.
func (r *processReader) forget(pid int, e *procEntry) {
	if e.ppid > 0 {
		c := r.exited[e.ppid]
		if c == nil {
			c = &exitedChildren{}
			r.exited[e.ppid] = c
		}
		c.read += e.read
		c.write += e.write
		if children := r.exited[pid]; children != nil {
			c.read += children.read
			c.write += children.write
			delete(r.exited, pid)
		}
		c.until = r.pass + exitedPasses
	}
	e.close()
	delete(r.procs, pid)
}

// applyExited — скачок I/O родителя, у которого ушли дети: уже приписанное детям вычитается,
// остаток — родителю с пометкой Children. majflt родителя не трогается.
func (r *processReader) applyExited() {
	for i := range r.all {
		p := &r.all[i]
		c := r.exited[p.PID]
		if c == nil || p.ReadBytes|p.WriteBytes == 0 {
			continue
		}
		p.ReadBytes, p.WriteBytes = delta(p.ReadBytes, c.read), delta(p.WriteBytes, c.write)
		p.Children = true
		delete(r.exited, p.PID)
	}
	for pid, c := range r.exited {
		if r.pass > c.until {
			delete(r.exited, pid)
		}
	}
}

func (r *processReader) readStat(e *procEntry) (procStat, error) {
	var data []byte
	var err error
	if r.buf, data, err = e.stat.read(r.buf); err != nil {
		return procStat{}, err
	}
	st, err := parseProcStat(data)
	if err != nil {
		return procStat{}, fmt.Errorf("разобрать %s: %w", e.stat.path, err)
	}
	return st, nil
}

func (r *processReader) readIO(e *procEntry) (rchar, wchar, read, write int64, err error) {
	var data []byte
	if r.buf, data, err = e.io.read(r.buf); err != nil {
		return 0, 0, 0, 0, err
	}
	if rchar, wchar, read, write, err = parseProcIO(data); err != nil {
		return 0, 0, 0, 0, fmt.Errorf("разобрать %s: %w", e.io.path, err)
	}
	return rchar, wchar, read, write, nil
}

// processGone — процесс завершился: файла нет или задача уже убрана (ESRCH на открытом файле).
func processGone(err error) bool {
	return errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ESRCH)
}

// selectTop оставляет в s до topProcesses процессов по записи, чтению и majflt (объединение).
// Основным процессам подписывает cgroup; cgroup, который не прочитался, — пустой, ошибка — в fail.
func (r *processReader) selectTop(s *Step, fail func(error)) {
	var top [3][topProcesses]int // индексы в r.all
	var counts [3]int
	for i := range r.all {
		for measure := range 3 {
			value := processMeasure(&r.all[i], measure)
			n := counts[measure]
			if value == 0 || n == topProcesses && value <= processMeasure(&r.all[top[measure][n-1]], measure) {
				continue
			}
			pos := min(n, topProcesses-1)
			if n < topProcesses {
				counts[measure]++
			}
			for pos > 0 && processMeasure(&r.all[top[measure][pos-1]], measure) < value {
				top[measure][pos] = top[measure][pos-1]
				pos--
			}
			top[measure][pos] = i
		}
	}
	first := len(s.Processes)
	for measure := range 3 {
	next:
		for _, index := range top[measure][:counts[measure]] {
			p := &r.all[index]
			for j := first; j < len(s.Processes); j++ {
				if s.Processes[j].PID == p.PID {
					continue next
				}
			}
			cgroup, err := r.processCgroup(p.PID, s.At)
			if err != nil {
				fail(err)
			}
			process := *p
			process.Cgroup = cgroup
			cmdline, cwd, err := r.processCommand(p.PID)
			if err != nil {
				fail(err)
			}
			process.Cmdline, process.CWD = cmdline, cwd
			s.Processes = append(s.Processes, process)
		}
	}
}

// processCommand — командная строка и cwd процесса топа. Успешные поля кэшируются до forget.
func (r *processReader) processCommand(pid int) (string, string, error) {
	e := r.procs[pid]
	if e == nil {
		return "", "", nil
	}
	base := filepath.Join(r.root, strconv.Itoa(pid))
	if !e.cmdlineRead {
		path := filepath.Join(base, "cmdline")
		data, err := os.ReadFile(path)
		if processGone(err) {
			e.cmdlineRead, e.cwdRead = true, true
			return e.cmdline, e.cwd, nil
		}
		if err != nil {
			e.cmdlineRead = true
			return e.cmdline, e.cwd, fmt.Errorf("прочитать %s: %w", path, err)
		}
		// Trim before the conversion: a substring would keep the padding of a long cmdline alive in the cache.
		line := string(bytes.TrimRight(bytes.ReplaceAll(data, []byte{0}, []byte{' '}), " "))
		runes := []rune(line)
		if len(runes) > 120 {
			line = string(runes[:120])
		}
		e.cmdline, e.cmdlineRead = line, true
	}
	if !e.cwdRead {
		path := filepath.Join(base, "cwd")
		cwd, err := r.readlink(path)
		if processGone(err) {
			e.cwdRead = true
			return e.cmdline, e.cwd, nil
		}
		if errors.Is(err, os.ErrPermission) || errors.Is(err, syscall.EPERM) {
			e.cwdRead = true
		} else if err != nil {
			e.cwdRead = true
			return e.cmdline, e.cwd, fmt.Errorf("прочитать %s: %w", path, err)
		} else {
			e.cwd, e.cwdRead = cwd, true
		}
	}
	return e.cmdline, e.cwd, nil
}

func processMeasure(p *Process, measure int) int64 {
	switch measure {
	case 0:
		return p.WriteBytes
	case 1:
		return p.ReadBytes
	default:
		return p.Majflt
	}
}

// processCgroup — путь cgroup процесса из топа; перечитывается не чаще cgroupRecheck.
// Процесс ушёл между чтениями — прежний путь (у нового — пусто).
func (r *processReader) processCgroup(pid int, now time.Time) (string, error) {
	e := r.procs[pid]
	if e == nil {
		return "", nil
	}
	if e.cgroupAt.IsZero() || now.Sub(e.cgroupAt) >= cgroupRecheck {
		path := filepath.Join(r.root, strconv.Itoa(pid), "cgroup")
		b, err := os.ReadFile(path)
		if processGone(err) {
			return e.cgroup, nil
		}
		if err != nil {
			return "", fmt.Errorf("прочитать %s: %w", path, err)
		}
		e.cgroup, e.cgroupAt = proc.ParseCgroup(string(b)), now
	}
	return e.cgroup, nil
}
