package main

import (
	"bufio"
	"errors"
	"fmt"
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
	holders, unknown, _, err := findTmpHoldersDetailed(procRoot, entries, varRoot)
	return holders, unknown > 0, err
}

func findTmpHoldersDetailed(procRoot string, entries []policy.Item, varRoot string) (map[string]tmpHolder, int, map[tmpFileID]tmpHolder, error) {
	holders := make(map[string]tmpHolder)
	if len(entries) == 0 {
		return holders, 0, nil, nil
	}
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
		return nil, 0, nil, err
	}
	procs, err := os.ReadDir(procRoot)
	if err != nil {
		return nil, 0, nil, fmt.Errorf("список процессов: %w", err)
	}
	unknownHolders := 0
	hardlinkHolders := make(map[tmpFileID]tmpHolder)
	for _, ent := range procs {
		pid, err := strconv.Atoi(ent.Name())
		if err != nil || !ent.IsDir() {
			continue
		}
		processHolders, unknown, processLinks, err := findTmpProcessHolders(filepath.Join(procRoot, ent.Name()), pid, paths, tmpPaths, varTmpPaths, socketPaths)
		if err != nil {
			return nil, 0, nil, err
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
	return holders, unknownHolders, hardlinkHolders, nil
}

// addGraftMergeHolders добавляет в holders папки graft-merge-<цифры> без известного создателя, чей graft жив: в очереди он
// ничего внутри не держит. В ответе — путь папки → почему владелец не проверен.
func addGraftMergeHolders(procRoot string, entries []policy.Item, holders map[string]tmpHolder) map[string]error {
	failed := map[string]error{}
	for i := range entries {
		entry := &entries[i].Entry
		path := filepath.Clean(entry.Path)
		if _, held := holders[path]; held || entry.Owner != nil || !graftMergeName(filepath.Base(path)) {
			continue
		}
		holder, alive, err := graftMergeHolder(procRoot, path)
		if err != nil {
			failed[path] = err
		} else if alive {
			holders[path] = holder
		}
	}
	return failed
}

func graftMergeName(name string) bool {
	digits, ok := strings.CutPrefix(name, "graft-merge-")
	return ok && digits != "" && strings.Trim(digits, "0123456789") == ""
}

// graftMergeClockSlack — время старта считается от btime, а тот сдвигается, когда часы переводят после старта процесса.
const graftMergeClockSlack = time.Minute

// graftMergeHolder — живой graft из .graft-merge-owner (pid и папка git), запущенный не позже записи этого файла: так
// чужой процесс с тем же pid не примут за владельца. false — файла нет или владелец завершился.
func graftMergeHolder(procRoot, dir string) (tmpHolder, bool, error) {
	file := filepath.Join(dir, ".graft-merge-owner")
	info, err := os.Lstat(file)
	if errors.Is(err, fs.ErrNotExist) {
		return tmpHolder{}, false, nil
	}
	if err != nil {
		return tmpHolder{}, false, fmt.Errorf("владелец graft merge: %w", err)
	}
	if !info.Mode().IsRegular() {
		return tmpHolder{}, false, fmt.Errorf("%s: не обычный файл", file)
	}
	data, err := os.ReadFile(file)
	if err != nil {
		return tmpHolder{}, false, fmt.Errorf("владелец graft merge: %w", err)
	}
	first, _, _ := strings.Cut(string(data), "\n")
	pid, err := strconv.Atoi(first)
	if err != nil {
		return tmpHolder{}, false, fmt.Errorf("%s: pid: %w", file, err)
	}
	boot, err := proc.BootTime(procRoot)
	if err != nil {
		return tmpHolder{}, false, fmt.Errorf("владелец graft merge: %w", err)
	}
	p, err := proc.Read(procRoot, pid, -1, boot) // -1: окружение и cgroup не нужны
	if proc.Gone(err) {
		return tmpHolder{}, false, nil
	}
	if err != nil {
		return tmpHolder{}, false, fmt.Errorf("владелец graft merge: %w", err)
	}
	if p.Comm != "graft" || p.StartAt.After(info.ModTime().Add(graftMergeClockSlack)) {
		return tmpHolder{}, false, nil
	}
	return tmpHolder{command: p.Comm, pid: pid}, true, nil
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
	holders, _, err := findTmpHolders(procRoot, entries, "")
	if err != nil {
		a.warn("tmp", "занятость записей не проверена", "err", err)
		return
	}
	a.warnMergeOwners(addGraftMergeHolders(procRoot, entries, holders))
	markTmpHolders(groups, holders)
}

// warnMergeOwners — строка о непроверенном владельце при смене причины: проход частый.
func (a *app) warnMergeOwners(failed map[string]error) {
	now := make(map[string]string, len(failed))
	for path, err := range failed {
		now[path] = err.Error()
		if a.mergeOwnerFailed[path] != now[path] {
			a.warn("tmp", "владелец graft merge не проверен", "err", err)
		}
	}
	a.mergeOwnerFailed = now
}
