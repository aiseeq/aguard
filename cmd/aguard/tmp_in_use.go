package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/aiseeq/aguard/internal/policy"
	"github.com/aiseeq/aguard/internal/procscan"
	"github.com/aiseeq/akit/v2/proc"
)

type tmpHolder struct {
	command string
	pid     int
}

type tmpFileID struct {
	device uint64
	inode  uint64
}

// findTmpHolders проверяет только переданные записи и делает один проход по
// списку процессов. Сокетные inode сопоставляются с /proc/net/unix.
func findTmpHolders(procRoot string, entries []policy.Item, varRoot string) (map[string]tmpHolder, bool, error) {
	holders, unknown, _, _, err := findTmpHoldersDetailed(procRoot, entries, varRoot)
	return holders, unknown > 0, err
}

func findTmpHoldersDetailed(procRoot string, entries []policy.Item, varRoot string) (map[string]tmpHolder, int, map[tmpFileID]tmpHolder, []error, error) {
	holders := make(map[string]tmpHolder)
	if len(entries) == 0 {
		return holders, 0, nil, nil, nil
	}
	mergeOwners, ownerWarnings := readGraftMergeOwners(entries)
	paths := tmpEntryPaths(entries)
	var tmpPaths, varTmpPaths []string
	for _, path := range paths {
		if varRoot != "" && inTmpEntry(path, []string{varRoot}) {
			varTmpPaths = append(varTmpPaths, path)
		} else {
			tmpPaths = append(tmpPaths, path)
		}
	}
	socketPaths, err := readTmpUnixSockets(procRoot, paths)
	if err != nil {
		return nil, 0, nil, ownerWarnings, err
	}
	procs, err := os.ReadDir(procRoot)
	if err != nil {
		return nil, 0, nil, ownerWarnings, fmt.Errorf("список процессов: %w", err)
	}
	unknownHolders := 0
	hardlinkHolders := make(map[tmpFileID]tmpHolder)
	bootTime, bootErr := tmpBootTime(procRoot)
	for _, ent := range procs {
		pid, err := strconv.Atoi(ent.Name())
		if err != nil || !ent.IsDir() {
			continue
		}
		procDir := filepath.Join(procRoot, ent.Name())
		if owner, ok := mergeOwners[pid]; ok && bootErr == nil {
			if holder, valid := liveGraftMergeOwner(procRoot, procDir, pid, owner, bootTime); valid {
				if _, exists := holders[owner.path]; !exists {
					holders[owner.path] = holder
				}
			}
		}
		processHolders, unknown, processLinks, err := findTmpProcessHolders(procDir, pid, paths, tmpPaths, varTmpPaths, socketPaths)
		if err != nil {
			return nil, 0, nil, ownerWarnings, err
		}
		if unknown {
			unknownHolders++
		}
		for entry, holder := range processHolders {
			if _, exists := holders[entry]; !exists {
				holders[entry] = holder
			}
		}
		for id, holder := range processLinks {
			if _, exists := hardlinkHolders[id]; !exists {
				hardlinkHolders[id] = holder
			}
		}
	}
	return holders, unknownHolders, hardlinkHolders, ownerWarnings, nil
}

const graftMergeOwnerMax = 4096

type graftMergeOwner struct {
	path  string
	pid   int
	mtime time.Time
}

func readGraftMergeOwners(entries []policy.Item) (map[int]graftMergeOwner, []error) {
	owners := make(map[int]graftMergeOwner)
	var warnings []error
	for i := range entries {
		item := &entries[i]
		if item.Entry.Owner != nil || !graftMergeName(filepath.Base(item.Entry.Path)) {
			continue
		}
		info, err := os.Lstat(item.Entry.Path)
		if err != nil || !info.IsDir() {
			continue
		}
		stat, ok := info.Sys().(*syscall.Stat_t)
		if !ok || int(stat.Uid) != os.Getuid() {
			continue
		}
		ownerPath := filepath.Join(item.Entry.Path, ".graft-merge-owner")
		fd, err := syscall.Open(ownerPath, syscall.O_RDONLY|syscall.O_CLOEXEC|syscall.O_NOFOLLOW, 0)
		if err != nil {
			if !errors.Is(err, syscall.ENOENT) {
				warnings = append(warnings, fmt.Errorf("%s: %w", ownerPath, err))
			}
			continue
		}
		f := os.NewFile(uintptr(fd), ownerPath)
		data, readErr := io.ReadAll(io.LimitReader(f, graftMergeOwnerMax+1))
		fileInfo, statErr := f.Stat()
		closeErr := f.Close()
		if readErr == nil && statErr == nil && closeErr == nil && (!fileInfo.Mode().IsRegular() || fileInfo.Size() > graftMergeOwnerMax || len(data) > graftMergeOwnerMax) {
			readErr = fmt.Errorf("необычный тип или размер файла владельца")
		}
		if readErr != nil || statErr != nil || closeErr != nil {
			cause := errors.Join(readErr, statErr, closeErr)
			warnings = append(warnings, fmt.Errorf("%s: %w", ownerPath, cause))
			continue
		}
		lines := strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
		pid, parseErr := strconv.Atoi(lines[0])
		if len(lines) != 2 || parseErr != nil || pid <= 1 || strings.TrimSpace(lines[1]) == "" {
			warnings = append(warnings, fmt.Errorf("%s: неверный формат", ownerPath))
			continue
		}
		ownerInfo, err := os.Stat(ownerPath)
		if err != nil {
			warnings = append(warnings, fmt.Errorf("%s: %w", ownerPath, err))
			continue
		}
		owners[pid] = graftMergeOwner{path: filepath.Clean(item.Entry.Path), pid: pid, mtime: ownerInfo.ModTime()}
	}
	return owners, warnings
}

func graftMergeName(name string) bool {
	text, ok := strings.CutPrefix(name, "graft-merge-")
	if !ok || text == "" {
		return false
	}
	for _, r := range text {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

func tmpBootTime(procRoot string) (time.Time, error) {
	data, err := os.ReadFile(filepath.Join(procRoot, "stat"))
	if err != nil {
		return time.Time{}, err
	}
	for line := range strings.SplitSeq(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 && fields[0] == "btime" {
			seconds, err := strconv.ParseInt(fields[1], 10, 64)
			if err != nil {
				return time.Time{}, err
			}
			return time.Unix(seconds, 0), nil
		}
	}
	return time.Time{}, fmt.Errorf("/proc/stat без btime")
}

func liveGraftMergeOwner(procRoot, procDir string, pid int, owner graftMergeOwner, boot time.Time) (tmpHolder, bool) {
	uid, err := tmpProcessUID(procDir)
	if err != nil || uid != os.Getuid() {
		return tmpHolder{}, false
	}
	stat, err := proc.ReadStat(procRoot, pid)
	if err != nil || stat.State == "Z" || stat.State == "X" {
		return tmpHolder{}, false
	}
	startTicks, err := strconv.ParseInt(stat.Start, 10, 64)
	if err != nil || boot.Add(time.Duration(startTicks)*time.Second/100).After(owner.mtime) {
		return tmpHolder{}, false
	}
	command, err := tmpProcessCommand(procDir)
	if err != nil || command != "graft" {
		return tmpHolder{}, false
	}
	return tmpHolder{command: command, pid: pid}, true
}

func findTmpProcessHolders(procDir string, pid int, paths, tmpPaths, varTmpPaths []string,
	socketPaths map[string]string) (map[string]tmpHolder, bool, map[tmpFileID]tmpHolder, error) {
	uid, uidErr := tmpProcessUID(procDir)
	sameUID := uidErr == nil && uid == os.Getuid()
	relevantPaths := paths
	if !sameUID {
		// Для /var/tmp неизвестным держателем считается только процесс
		// демона; обычный /tmp учитывает доступные процессы любого uid.
		relevantPaths = tmpPaths
	}
	if len(relevantPaths) == 0 {
		return nil, false, nil, nil
	}
	used, unknown, processLinks, err := tmpProcessEntries(procDir, relevantPaths, socketPaths, sameUID)
	if err != nil {
		return nil, false, nil, fmt.Errorf("pid %d: %w", pid, err)
	}
	if len(used) == 0 && len(processLinks) == 0 {
		return nil, sameUID && len(varTmpPaths) > 0 && unknown, nil, nil
	}
	command, err := tmpProcessCommand(procDir)
	if err != nil {
		if proc.Gone(err) {
			return nil, sameUID && len(varTmpPaths) > 0 && unknown, nil, nil
		}
		command = "?"
	}
	holders := make(map[string]tmpHolder, len(used))
	for entry := range used {
		holders[entry] = tmpHolder{command: command, pid: pid}
	}
	linkHolders := make(map[tmpFileID]tmpHolder, len(processLinks))
	for id := range processLinks {
		linkHolders[id] = tmpHolder{command: command, pid: pid}
	}
	return holders, sameUID && len(varTmpPaths) > 0 && unknown, linkHolders, nil
}

func tmpProcessUID(procDir string) (int, error) {
	status, err := os.ReadFile(filepath.Join(procDir, "status"))
	if err != nil {
		return 0, fmt.Errorf("читать status процесса: %w", err)
	}
	for line := range strings.SplitSeq(string(status), "\n") {
		if after, ok := strings.CutPrefix(line, "Uid:"); ok {
			fields := strings.Fields(after)
			if len(fields) == 0 {
				break
			}
			uid, err := strconv.Atoi(fields[0])
			return uid, err
		}
	}
	return 0, errors.New("status процесса без Uid")
}

func tmpEntryPaths(entries []policy.Item) []string {
	paths := make([]string, 0, len(entries))
	for i := range entries {
		paths = append(paths, filepath.Clean(entries[i].Entry.Path))
	}
	sort.Strings(paths)
	return paths
}

func readTmpUnixSockets(procRoot string, paths []string) (map[string]string, error) {
	sockets := map[string]string{}
	f, err := os.Open(filepath.Join(procRoot, "net/unix"))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return sockets, nil
		}
		return nil, fmt.Errorf("открыть /proc/net/unix: %w", err)
	}
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		inode, path, ok := parseTmpUnixSocket(scanner.Text(), paths)
		if ok {
			sockets[inode] = path
		}
	}
	scanErr := scanner.Err()
	closeErr := f.Close()
	if scanErr != nil {
		return nil, fmt.Errorf("читать /proc/net/unix: %w", scanErr)
	}
	if closeErr != nil {
		return nil, fmt.Errorf("закрыть /proc/net/unix: %w", closeErr)
	}
	return sockets, nil
}

func parseTmpUnixSocket(line string, paths []string) (inode, path string, ok bool) {
	fields := strings.Fields(line)
	if len(fields) < 8 {
		return "", "", false
	}
	inode = fields[6]
	path = filepath.Clean(strings.Join(fields[7:], " "))
	return inode, path, inTmpEntry(path, paths)
}

func tmpProcessEntries(procDir string, paths []string, sockets map[string]string, sameUID bool) (map[string]bool, bool, map[tmpFileID]struct{}, error) {
	used := map[string]bool{}
	hardlinks := map[tmpFileID]struct{}{}
	unknown := false
	mark := func(path string) {
		for _, entry := range paths {
			if inTmpEntry(path, []string{entry}) {
				used[entry] = true
			}
		}
	}
	if cwd, err := os.Readlink(filepath.Join(procDir, "cwd")); err == nil {
		mark(strings.TrimSuffix(cwd, " (deleted)"))
	} else if os.IsPermission(err) {
		unknown = true
	} else if !proc.Gone(err) {
		return nil, false, nil, fmt.Errorf("cwd: %w", err)
	}
	fdDir := filepath.Join(procDir, "fd")
	fdUnknown, err := procscan.ReadFDLinksWithPath(fdDir, func(fdPath, link string) {
		if inode, ok := tmpSocketInode(link); ok {
			if path := sockets[inode]; path != "" {
				mark(path)
			}
			return
		}
		link = strings.TrimSuffix(link, " (deleted)")
		mark(link)
		if sameUID && !inTmpEntry(link, paths) {
			info, statErr := os.Stat(fdPath)
			if statErr != nil {
				if !proc.Gone(statErr) {
					unknown = true
				}
				return
			}
			stat, ok := info.Sys().(*syscall.Stat_t)
			if !ok || stat.Nlink <= 1 || !info.Mode().IsRegular() {
				return
			}
			hardlinks[tmpFileID{device: uint64(stat.Dev), inode: stat.Ino}] = struct{}{}
		}
	})
	if err != nil {
		return nil, false, nil, fmt.Errorf("fd: %w", err)
	}
	return used, unknown || fdUnknown, hardlinks, nil
}

func tmpSocketInode(link string) (string, bool) {
	if !strings.HasPrefix(link, "socket:[") || !strings.HasSuffix(link, "]") {
		return "", false
	}
	return strings.TrimSuffix(strings.TrimPrefix(link, "socket:["), "]"), true
}

func tmpProcessCommand(procDir string) (string, error) {
	comm, err := os.ReadFile(filepath.Join(procDir, "comm"))
	if err != nil {
		return "", fmt.Errorf("comm: %w", err)
	}
	command := strings.TrimSpace(string(comm))
	cmdline, err := os.ReadFile(filepath.Join(procDir, "cmdline"))
	if err != nil {
		if !os.IsPermission(err) {
			return "", fmt.Errorf("cmdline: %w", err)
		}
		return fallbackTmpCommand(command), nil
	}
	if first, _, ok := strings.Cut(string(cmdline), "\x00"); ok && first != "" {
		command = filepath.Base(first)
	}
	if command == "" {
		command = "?"
	}
	return command, nil
}

func fallbackTmpCommand(comm string) string {
	if comm == "" {
		return "?"
	}
	return comm
}

func inTmpEntry(path string, entries []string) bool {
	for _, entry := range entries {
		if tmpPathIsClean(path) && tmpPathIsClean(entry) {
			if path == entry || (strings.HasPrefix(path, entry) && len(path) > len(entry) && path[len(entry)] == filepath.Separator) {
				return true
			}
			continue
		}
		rel, err := filepath.Rel(entry, path)
		if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

func tmpPathIsClean(path string) bool {
	if path == "" || path == "." || path == ".." {
		return false
	}
	start := 0
	if filepath.IsAbs(path) {
		start = 1
	}
	for i := start; i <= len(path); i++ {
		if i != len(path) && path[i] != filepath.Separator {
			continue
		}
		part := path[start:i]
		if part == "" || part == "." || part == ".." {
			return false
		}
		start = i + 1
	}
	return true
}

func markTmpHolders(groups []policy.Group, holders map[string]tmpHolder) {
	for gi := range groups {
		for ii := range groups[gi].Items {
			it := &groups[gi].Items[ii]
			it.Busy, it.BusyCommand, it.BusyPid = false, "", 0
			if h, ok := holders[filepath.Clean(it.Entry.Path)]; ok {
				it.Busy, it.BusyCommand, it.BusyPid = true, h.command, h.pid
			}
		}
	}
}

func (a *app) markTmpHolders(procRoot string, cfg *policy.Config, groups []policy.Group, live policy.Live) {
	a.markTmpHoldersExceptRoot(procRoot, groups, varTmpRoot)
	cfg.MarkLiveCreators(groups, live)
}

func (a *app) markTmpHoldersExceptRoot(procRoot string, groups []policy.Group, excludedRoot string) {
	var entries []policy.Item
	for gi := range groups {
		for ii := range groups[gi].Items {
			item := &groups[gi].Items[ii]
			if inTmpEntry(item.Entry.Path, []string{excludedRoot}) {
				continue
			}
			entries = append(entries, *item)
		}
	}
	if len(entries) == 0 {
		return
	}
	holders, _, _, warnings, err := findTmpHoldersDetailed(procRoot, entries, "")
	for _, warning := range warnings {
		a.warn("tmp", "файл владельца graft merge не прочитан", "err", warning)
	}
	if err != nil {
		a.warn("tmp", "занятость записей не проверена", "err", err)
		return
	}
	markTmpHolders(groups, holders)
}
