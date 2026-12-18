package orphans

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	ReasonLockWait     = "ждёт замка"
	ReasonLockUnknown  = "ожидание замка неизвестно"
	ReasonGraftUnknown = "ожидание graft неизвестно"
)

var graftTicketName = regexp.MustCompile(`^(.+)\.queue\.-?\d{20}\..+\.lticket$`)

func loadTicket(name string) bool {
	m := graftTicketName.FindStringSubmatch(name)
	return m != nil && m[1] == "load.lock"
}

// GraftExecutable contains the current PATH identity and identities observed
// since daemon startup, bounded by the caller to the most recent 16.
type GraftExecutable struct {
	Device uint64
	Inode  uint64
	Valid  bool
	Seen   []GraftIdentity
}

type GraftIdentity struct {
	Device uint64
	Inode  uint64
}

// IdentifyGraftExecutable records the identity of a PATH-resolved graft binary.
func IdentifyGraftExecutable(path string) (GraftExecutable, error) {
	info, err := os.Stat(path)
	if err != nil {
		return GraftExecutable{}, fmt.Errorf("stat graft executable: %w", err)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return GraftExecutable{}, errors.New("graft executable has no Unix stat identity")
	}
	return GraftExecutable{Device: uint64(stat.Dev), Inode: stat.Ino, Valid: true}, nil
}

// LockSnapshot contains one procfs lock sample. Unknown means that reading or
// parsing /proc/locks failed, so the current progress window cannot be trusted.
type LockSnapshot struct {
	waiters             map[int]struct{}
	graftUnknownWaiters map[int]struct{}
	flockInodes         map[uint64]struct{}
	known               bool
}

// ReadLocks reads one procfs lock sample and returns waiting process IDs.
func ReadLocks(procRoot string) (LockSnapshot, error) {
	f, err := os.Open(filepath.Join(procRoot, "locks"))
	if err != nil {
		return LockSnapshot{}, fmt.Errorf("open proc locks: %w", err)
	}
	defer f.Close()
	return parseLocks(f)
}

func parseLocks(f io.Reader) (LockSnapshot, error) {
	waiters := make(map[int]struct{})
	flockInodes := make(map[uint64]struct{})
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := scanner.Text()
		fields := strings.Fields(line)
		if len(fields) >= 6 && fields[1] == "FLOCK" {
			// /proc/locks writes the device and inode as major:minor:inode.
			// Take the final component; never confuse the range start in fields[6] with the inode.
			deviceInode := fields[5]
			colon := strings.LastIndexByte(deviceInode, ':')
			inodeText := ""
			if colon >= 0 {
				inodeText = deviceInode[colon+1:]
			}
			inode, parseErr := strconv.ParseUint(inodeText, 10, 64)
			if parseErr != nil {
				return LockSnapshot{}, fmt.Errorf("parse proc locks flock %q: invalid inode", line)
			}
			flockInodes[inode] = struct{}{}
		}
		if !strings.Contains(line, "->") {
			continue
		}
		if len(fields) < 6 || fields[1] != "->" {
			return LockSnapshot{}, fmt.Errorf("parse proc locks waiter %q: malformed line", line)
		}
		pid, err := strconv.Atoi(fields[5])
		if err != nil {
			return LockSnapshot{}, fmt.Errorf("parse proc locks waiter %q: invalid pid", line)
		}
		if pid > 0 {
			waiters[pid] = struct{}{}
		}
	}
	if err := scanner.Err(); err != nil {
		return LockSnapshot{}, fmt.Errorf("read proc locks: %w", err)
	}
	return LockSnapshot{waiters: waiters, flockInodes: flockInodes, known: true}, nil
}

// ReadLiveGraftTickets counts queued graft tickets whose inode currently has a FLOCK in procRoot/locks.
// It only reads the queue directory and lock snapshot; it never opens or locks a ticket.
func ReadLiveGraftTickets(procRoot, graftCacheDir string) (int, error) {
	locks, err := ReadLocks(procRoot)
	if err != nil {
		return 0, err
	}
	entries, err := os.ReadDir(graftCacheDir)
	if err != nil {
		return 0, fmt.Errorf("read graft queue: %w", err)
	}
	return locks.countLiveGraftTickets(entries)
}

func (locks LockSnapshot) countLiveGraftTickets(entries []os.DirEntry) (int, error) {
	n := 0
	for _, entry := range entries {
		if !loadTicket(entry.Name()) {
			continue
		}
		info, err := entry.Info()
		if errors.Is(err, os.ErrNotExist) {
			continue // талон покинул очередь после ReadDir
		}
		if err != nil {
			return 0, fmt.Errorf("stat graft ticket %s: %w", entry.Name(), err)
		}
		stat, ok := info.Sys().(*syscall.Stat_t)
		if !ok {
			return 0, fmt.Errorf("stat graft ticket %s: no inode", entry.Name())
		}
		if _, held := locks.flockInodes[stat.Ino]; held {
			n++
		}
	}
	return n, nil
}

// CountLiveGraftTicketManifest counts valid ticket-name/inode rows against one procRoot/locks snapshot.
// The manifest is used by cpuwatch's one-shot remote sample, where remote inodes cannot be statted locally.
func CountLiveGraftTicketManifest(data, manifest []byte) (int, error) {
	locks, err := parseLocks(bytes.NewReader(data))
	if err != nil {
		return 0, err
	}
	n := 0
	for line := range strings.SplitSeq(strings.TrimSpace(string(manifest)), "\n") {
		if line == "" {
			continue
		}
		fields := strings.SplitN(line, "\t", 2)
		if len(fields) != 2 {
			return 0, fmt.Errorf("malformed graft ticket manifest row %q", line)
		}
		if !loadTicket(fields[1]) {
			continue
		}
		inode, err := strconv.ParseUint(fields[0], 10, 64)
		if err != nil {
			return 0, fmt.Errorf("malformed graft ticket inode %q", fields[0])
		}
		if _, held := locks.flockInodes[inode]; held {
			n++
		}
	}
	return n, nil
}

// ReadGraftWaitState returns known ticket holders and graft processes that
// lack a visible ticket, whose lock wait cannot be distinguished from a hang.
func ReadGraftWaitState(procRoot, home string, executable GraftExecutable) (map[int]struct{}, map[int]struct{}, error) {
	return readGraftWaitState(procRoot, home, executable, os.ReadDir, os.Readlink, os.ReadFile, os.Stat)
}

func readGraftWaitState(procRoot, home string, executable GraftExecutable, readDir func(string) ([]os.DirEntry, error), readlink func(string) (string, error), readFile func(string) ([]byte, error), statPath func(string) (os.FileInfo, error)) (map[int]struct{}, map[int]struct{}, error) {
	processes, err := readProcProcesses(procRoot, executable, readDir, readlink, readFile, statPath)
	if err != nil {
		return nil, nil, err
	}
	return findGraftWaiters(procRoot, home, processes, readDir, readlink)
}

func readProcProcesses(procRoot string, executable GraftExecutable, readDir func(string) ([]os.DirEntry, error), readlink func(string) (string, error), readFile func(string) ([]byte, error), statPath func(string) (os.FileInfo, error)) (map[int]procInfo, error) {
	processes := make(map[int]procInfo)
	entries, err := readDir(procRoot)
	if err != nil {
		return nil, fmt.Errorf("read proc entries: %w", err)
	}
	for _, entry := range entries {
		pid, ok := procPID(entry)
		if !ok {
			continue
		}
		info, err := inspectProcProcess(filepath.Join(procRoot, entry.Name()), executable, readlink, readFile, statPath)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) || errors.Is(err, os.ErrPermission) {
				continue
			}
			return nil, fmt.Errorf("inspect proc pid %d: %w", pid, err)
		}
		processes[pid] = info
	}
	for pid, info := range processes {
		processes[pid] = setProcParent(info, pid, processes)
	}
	return processes, nil
}

func findGraftWaiters(procRoot, home string, processes map[int]procInfo, readDir func(string) ([]os.DirEntry, error), readlink func(string) (string, error)) (map[int]struct{}, map[int]struct{}, error) {
	waiters := make(map[int]struct{})
	uncertain := make(map[int]struct{})
	for pid, info := range processes {
		pidDir := filepath.Join(procRoot, strconv.Itoa(pid))
		fds, fdErr := readDir(filepath.Join(pidDir, "fd"))
		if fdErr != nil {
			if errors.Is(fdErr, os.ErrNotExist) {
				continue
			}
			if errors.Is(fdErr, os.ErrPermission) {
				if info.graft {
					uncertain[pid] = struct{}{}
				}
				continue
			}
			return waiters, uncertain, fmt.Errorf("inspect proc pid %d fd: %w", pid, fdErr)
		}
		hasQueue, err := graftFDState(pidDir, fds, readlink, home)
		if err != nil {
			return waiters, uncertain, fmt.Errorf("inspect proc pid %d: %w", pid, err)
		}
		if isGraftDescendant(pid, processes) && hasQueue {
			waiters[pid] = struct{}{}
		}
		if info.graft && !hasQueue {
			uncertain[pid] = struct{}{}
		}
	}
	return waiters, uncertain, nil
}

func isGraftDescendant(pid int, processes map[int]procInfo) bool {
	seen := make(map[int]struct{})
	for pid > 0 {
		if _, ok := seen[pid]; ok {
			return false
		}
		seen[pid] = struct{}{}
		info, ok := processes[pid]
		if !ok {
			return false
		}
		if info.graft {
			return true
		}
		pid = info.parent
	}
	return false
}

type procInfo struct {
	graft  bool
	ppid   int
	parent int
}

func setProcParent(info procInfo, pid int, processes map[int]procInfo) procInfo {
	if info.ppid > 0 && info.ppid != pid {
		if _, ok := processes[info.ppid]; ok {
			info.parent = info.ppid
		}
	}
	return info
}

func inspectProcProcess(pidDir string, executable GraftExecutable, readlink func(string) (string, error), readFile func(string) ([]byte, error), statPath func(string) (os.FileInfo, error)) (procInfo, error) {
	graft, err := processExeIsGraft(pidDir, executable, readlink, statPath)
	if err != nil {
		return procInfo{}, err
	}
	argv0, err := readProcArgv0(pidDir, readFile)
	if err != nil {
		return procInfo{}, err
	}
	ppid, err := readProcPPID(pidDir, readFile)
	if err != nil {
		return procInfo{}, err
	}
	return procInfo{graft: graft || filepath.Base(argv0) == "graft", ppid: ppid}, nil
}

func processExeIsGraft(pidDir string, executable GraftExecutable, readlink func(string) (string, error), statPath func(string) (os.FileInfo, error)) (bool, error) {
	exePath := filepath.Join(pidDir, "exe")
	exe, err := readlink(exePath)
	if err != nil && !errors.Is(err, os.ErrNotExist) && !errors.Is(err, os.ErrPermission) {
		return false, err
	}
	isGraft := err == nil && filepath.Base(strings.TrimSuffix(exe, " (deleted)")) == "graft"
	stat, err := statPath(exePath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, os.ErrPermission) {
			return isGraft, nil
		}
		return false, err
	}
	got, ok := stat.Sys().(*syscall.Stat_t)
	if !ok {
		return isGraft, nil
	}
	device, inode := uint64(got.Dev), got.Ino
	if executable.Valid && device == executable.Device && inode == executable.Inode {
		return true, nil
	}
	for _, identity := range executable.Seen {
		if device == identity.Device && inode == identity.Inode {
			return true, nil
		}
	}
	return isGraft, nil
}

func readProcArgv0(pidDir string, readFile func(string) ([]byte, error)) (string, error) {
	cmdline, err := readFile(filepath.Join(pidDir, "cmdline"))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, os.ErrPermission) {
			return "", nil
		}
		return "", err
	}
	return strings.SplitN(string(cmdline), "\x00", 2)[0], nil
}

func readProcPPID(pidDir string, readFile func(string) ([]byte, error)) (int, error) {
	data, err := readFile(filepath.Join(pidDir, "stat"))
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, os.ErrPermission) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	end := strings.LastIndexByte(string(data), ')')
	if end < 0 {
		return 0, errors.New("malformed proc stat command name")
	}
	fields := strings.Fields(string(data)[end+1:])
	if len(fields) < 2 {
		return 0, errors.New("malformed proc stat fields")
	}
	ppid, err := strconv.Atoi(fields[1])
	if err != nil {
		return 0, fmt.Errorf("parse proc ppid: %w", err)
	}
	return ppid, nil
}

func procPID(entry os.DirEntry) (int, bool) {
	pid, err := strconv.Atoi(entry.Name())
	return pid, err == nil && pid > 0 && entry.IsDir()
}

func graftFDState(pidDir string, fds []os.DirEntry, readlink func(string) (string, error), home string) (bool, error) {
	var hasTicket bool
	for _, fd := range fds {
		path, err := readlink(filepath.Join(pidDir, "fd", fd.Name()))
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, os.ErrPermission) {
			continue // descriptor may close or be hidden while the snapshot is read
		}
		if err != nil {
			return hasTicket, fmt.Errorf("read proc fd %s: %w", fd.Name(), err)
		}
		isTicket, err := graftTicketFile(path, home)
		if err != nil {
			return hasTicket, fmt.Errorf("classify graft fd %s: %w", fd.Name(), err)
		}
		hasTicket = hasTicket || isTicket
	}
	return hasTicket, nil
}

func graftTicketFile(path, home string) (bool, error) {
	path = filepath.Clean(strings.TrimSuffix(path, " (deleted)"))
	base := filepath.Base(path)
	if strings.Contains(base, ".lock.") && strings.HasSuffix(base, ".lwaiter") {
		return true, nil
	}
	cacheRoots := []string{filepath.Join(home, ".cache")}
	userCache, err := os.UserCacheDir()
	if err != nil {
		return false, fmt.Errorf("resolve user cache directory: %w", err)
	}
	if userCache != "" {
		cacheRoots = append(cacheRoots, userCache)
	}
	for _, cacheRoot := range cacheRoots {
		graftRoot := filepath.Join(cacheRoot, "graft")
		if rel, ok := strings.CutPrefix(path, graftRoot+string(os.PathSeparator)); ok {
			if filepath.Dir(rel) == "." && graftQueueName(filepath.Base(rel), map[string]bool{"load.lock": true, "load.settle.lock": true}) {
				return true, nil
			}
		}
	}
	for dir := filepath.Dir(path); dir != filepath.Dir(dir); dir = filepath.Dir(dir) {
		if isWorktreeGitDir(dir) && filepath.Dir(path) == dir && graftQueueName(filepath.Base(path), map[string]bool{"graft.lock": true, "graft-worktree-clean.lock": true}) {
			return true, nil
		}
		if !realGitDir(dir) {
			continue
		}
		rel := strings.TrimPrefix(path, dir+string(os.PathSeparator))
		base := filepath.Base(rel)
		known := map[string]bool{"graft.lock": true, "graft-worktree-clean.lock": true}
		if filepath.Dir(rel) == "." && graftQueueName(base, known) {
			return true, nil
		}
		if filepath.Dir(filepath.Dir(rel)) == "." && filepath.Dir(rel) == "graft-locks" && graftQueueName(base, nil) && strings.HasSuffix(queueBaseName(base), ".lock") {
			return true, nil
		}
	}
	return false, nil
}

func graftQueueName(name string, known map[string]bool) bool {
	base := queueBaseName(name)
	if known != nil {
		if !known[base] {
			return false
		}
	} else if !strings.HasSuffix(base, ".lock") {
		return false
	}
	return name == base || name == base+".queue.lock" ||
		strings.HasPrefix(name, base+".queue.") && graftTicketName.MatchString(name) ||
		strings.HasPrefix(name, base+".") && strings.HasSuffix(name, ".lholder")
}

func queueBaseName(name string) string {
	if before, _, ok := strings.Cut(name, ".queue."); ok {
		return before
	}
	if before, _, ok := strings.Cut(name, ".lock."); ok {
		return before + ".lock"
	}
	return name
}

func realGitDir(dir string) bool {
	info, err := os.Stat(filepath.Join(dir, "HEAD"))
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	info, err = os.Stat(filepath.Join(dir, "objects"))
	return err == nil && info.IsDir()
}

func isWorktreeGitDir(dir string) bool {
	for _, name := range []string{"HEAD", "gitdir", "commondir"} {
		info, err := os.Stat(filepath.Join(dir, name))
		if err != nil || !info.Mode().IsRegular() {
			return false
		}
	}
	common, err := os.ReadFile(filepath.Join(dir, "commondir"))
	if err != nil {
		return false
	}
	return realGitDir(filepath.Clean(filepath.Join(dir, strings.TrimSpace(string(common)))))
}

// AddWaiters merges process IDs recognized from another wait source.
func (s *LockSnapshot) AddWaiters(waiters map[int]struct{}) {
	if s.waiters == nil {
		s.waiters = make(map[int]struct{})
	}
	for pid := range waiters {
		s.waiters[pid] = struct{}{}
	}
}

// AddUnknownGraftWaiters protects graft processes whose wait state is not visible.
func (s *LockSnapshot) AddUnknownGraftWaiters(waiters map[int]struct{}) {
	if s.graftUnknownWaiters == nil {
		s.graftUnknownWaiters = make(map[int]struct{})
	}
	for pid := range waiters {
		s.graftUnknownWaiters[pid] = struct{}{}
	}
}

// AddGraftWaitState merges queue observations and fails the whole sample closed
// when procfs itself cannot be traversed.
func (s *LockSnapshot) AddGraftWaitState(procRoot, home string, executable GraftExecutable) error {
	waiters, unknown, err := ReadGraftWaitState(procRoot, home, executable)
	s.AddWaiters(waiters)
	s.AddUnknownGraftWaiters(unknown)
	if err != nil {
		s.MarkUnknown()
		return err
	}
	return nil
}

// MarkUnknown makes this whole lock sample unsafe for reaping.
func (s *LockSnapshot) MarkUnknown() { s.known = false }

// Apply tracks continuous lock waits separately from progress windows. A tree
// becomes Busy for a lock only after the full configured interval has elapsed.
func (s LockSnapshot) Apply(trees []Tree, st *State, measures map[string]Measurement, now time.Time, awake, minDead time.Duration, bootID string) {
	if st.Windows == nil {
		st.Windows = make(map[string]WindowBase)
	}
	if st.LastWindow == nil {
		st.LastWindow = make(map[string]WindowResult)
	}
	if st.BusyReason == nil {
		st.BusyReason = make(map[string]string)
	}
	if st.LockSince == nil {
		st.LockSince = make(map[string]time.Time)
	}
	for i := range trees {
		s.applyTree(&trees[i], st, measures, now, awake, minDead, bootID)
	}
}

func (s LockSnapshot) applyTree(t *Tree, st *State, measures map[string]Measurement, now time.Time, awake, minDead time.Duration, bootID string) {
	key := t.RootKey()
	if t.Verdict == Skip {
		delete(st.LockSince, key)
		return
	}
	waiting := s.treeWaiting(*t)
	graftUnknown := s.treeGraftWaitUnknown(*t)
	unknown := !s.known || graftUnknown
	if s.known && !waiting && !unknown {
		resetAfterLockWait(t, st, key, measures[key], now, awake, bootID)
		return
	}
	since, exists := st.LockSince[key]
	if !exists {
		since = now
		st.LockSince[key] = since
	}
	if t.Verdict == Reap {
		t.Verdict, t.Reason = Wait, "ожидание замка ещё не достигло min_dead"
	}
	if now.Sub(since) >= minDead {
		setLockBusyReason(t, waiting, graftUnknown)
	}
	if !s.known || waiting || unknown {
		if st.Windows == nil {
			st.Windows = make(map[string]WindowBase)
		}
		st.Windows[key] = windowBase(now, awake, measures[key], bootID)
	}
}

func resetAfterLockWait(t *Tree, st *State, key string, measurement Measurement, now time.Time, awake time.Duration, bootID string) {
	_, hadLockWait := st.LockSince[key]
	delete(st.LockSince, key)
	if !hadLockWait {
		return
	}
	t.Verdict, t.Reason = Wait, "окно прогресса начато после ожидания замка"
	st.Windows[key] = windowBase(now, awake, measurement, bootID)
	delete(st.LastWindow, key)
	// Keep the last notice timestamp: the next closed progress window must
	// not resend an earlier progress email inside its 24-hour interval.
	st.BusyReason[key] = ""
}

func setLockBusyReason(t *Tree, waiting, graftUnknown bool) {
	reason := ReasonLockUnknown
	if waiting {
		reason = ReasonLockWait
	} else if graftUnknown {
		reason = ReasonGraftUnknown
	}
	if t.Verdict != Busy || t.Reason != reason {
		t.Verdict, t.Reason = Busy, reason
	}
}

func (s LockSnapshot) treeGraftWaitUnknown(t Tree) bool {
	if !s.known {
		return false
	}
	members := t.LockMembers
	if len(members) == 0 {
		members = t.Members
	}
	for _, member := range members {
		if _, ok := s.graftUnknownWaiters[member.Pid]; ok {
			return true
		}
	}
	return false
}

func (s LockSnapshot) treeWaiting(t Tree) bool {
	if !s.known {
		return false
	}
	members := t.LockMembers
	if len(members) == 0 {
		members = t.Members
	}
	for _, member := range members {
		if _, ok := s.waiters[member.Pid]; ok {
			return true
		}
	}
	return false
}
