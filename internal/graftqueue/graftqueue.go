// Package graftqueue reads queued graft tickets that currently hold a lock.
package graftqueue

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
)

var ticketName = regexp.MustCompile(`^load\.lock\.queue\.-?\d{20}\..+\.lticket$`)

func ReadLiveGraftTickets(procRoot, graftCacheDir string) (int, error) {
	locks, err := readFlockInodes(filepath.Join(procRoot, "locks"))
	if err != nil {
		return 0, err
	}
	entries, err := os.ReadDir(graftCacheDir)
	if err != nil {
		return 0, fmt.Errorf("read graft queue: %w", err)
	}
	return countLiveTickets(locks, entries)
}

func countLiveTickets(locks map[uint64]struct{}, entries []os.DirEntry) (int, error) {
	n := 0
	for _, entry := range entries {
		if !ticketName.MatchString(entry.Name()) {
			continue
		}
		info, err := entry.Info()
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return 0, fmt.Errorf("stat graft ticket %s: %w", entry.Name(), err)
		}
		stat, ok := info.Sys().(*syscall.Stat_t)
		if !ok {
			return 0, fmt.Errorf("stat graft ticket %s: no inode", entry.Name())
		}
		if _, held := locks[stat.Ino]; held {
			n++
		}
	}
	return n, nil
}

func CountLiveGraftTicketManifest(data, manifest []byte) (int, error) {
	locks, err := parseFlockInodes(bytes.NewReader(data))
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
		if !ticketName.MatchString(fields[1]) {
			continue
		}
		inode, err := strconv.ParseUint(fields[0], 10, 64)
		if err != nil {
			return 0, fmt.Errorf("malformed graft ticket inode %q", fields[0])
		}
		if _, held := locks[inode]; held {
			n++
		}
	}
	return n, nil
}

func readFlockInodes(path string) (map[uint64]struct{}, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open proc locks: %w", err)
	}
	defer f.Close()
	return parseFlockInodes(f)
}

func parseFlockInodes(r io.Reader) (map[uint64]struct{}, error) {
	inodes := make(map[uint64]struct{})
	scanner := bufio.NewScanner(r)
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) < 6 || fields[1] != "FLOCK" {
			continue
		}
		inode, err := strconv.ParseUint(fields[5][strings.LastIndexByte(fields[5], ':')+1:], 10, 64) // major:minor:inode
		if err != nil {
			return nil, fmt.Errorf("parse proc locks flock %q: invalid inode", scanner.Text())
		}
		inodes[inode] = struct{}{}
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("read proc locks: %w", err)
	}
	return inodes, nil
}
