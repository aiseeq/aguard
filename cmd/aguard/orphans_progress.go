package main

import (
	"errors"
	"io/fs"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/aiseeq/aguard/internal/cpuwatch"
	"github.com/aiseeq/aguard/internal/orphans"
	"github.com/aiseeq/akit/v2/proc"
)

func orphanMeasurements(trees []orphans.Tree, snap *proc.Snapshot, procRoot, cgroupRoot string, now time.Time,
	readIO func(string, *cpuwatch.Process) error, onError func(error)) map[string]orphans.Measurement {
	stats, statErr := cpuwatch.ReadProcessStats(procRoot, now)
	// A failed proc traversal makes every process-tree measurement unknown. Failing
	// closed may send a review notice, but it cannot turn missing data into a reap.
	if statErr != nil && onError != nil {
		onError(statErr)
	}
	byPID := make(map[int]*cpuwatch.Process, len(stats))
	for i := range stats {
		p := &stats[i]
		byPID[p.Pid] = p
	}
	if readIO == nil {
		readIO = cpuwatch.ReadProcessIO
	}
	out := make(map[string]orphans.Measurement, len(trees))
	for i := range trees {
		t := &trees[i]
		m := orphans.Measurement{Known: true, Counters: map[string]orphans.Counters{}}
		if t.Container != "" {
			cg := containerCgroup(t, snap)
			if cg == "" {
				m.Known = false
			} else {
				use, ok, err := cpuwatch.ReadCgroupUsage(filepath.Join(cgroupRoot, cg))
				if err != nil && onError != nil {
					onError(err)
				}
				if !ok {
					m.Known = false
				} else {
					m.Counters["cgroup:"+t.Container] = orphans.Counters{CPU: float64(use) / 1e6}
				}
			}
			out[t.RootKey()] = m
			continue
		}
		m.Known = statErr == nil
		for _, member := range t.Members {
			p, ok := byPID[member.Pid]
			if !ok || uint64(p.Start) != member.Start {
				// Either read can race with exit: the child's counters may be absent
				// from this read and its parent's child totals if the parent was read first.
				// Mark the whole measurement unknown so a closing window cannot reap it.
				m.Known = false
				continue
			}
			err := readIO(procRoot, p)
			if err != nil {
				switch {
				case errors.Is(err, fs.ErrPermission):
					m.Known = false
				case cpuwatch.IsTransientProcessError(err):
					continue
				default:
					m.Known = false
				}
				if !cpuwatch.IsTransientProcessError(err) && onError != nil {
					onError(err)
				}
				continue
			}
			// cutime/cstime дополняют CPU родителя; потомок, виденный живым,
			// после выхода будет повторно засчитан через cutime, переоценка уводит в Busy.
			m.Counters[processCounterKey(member.Pid, member.Start)] = orphans.Counters{CPU: p.CPU + p.ChildCPU, IO: uint64(p.Rchar) + uint64(p.Wchar)}
		}
		out[t.RootKey()] = m
	}
	return out
}

func containerCgroup(t *orphans.Tree, snap *proc.Snapshot) string {
	segment := "libpod-" + t.Container + ".scope"
	for _, p := range snap.Procs {
		if p.Ppid != t.Root.Pid {
			continue
		}
		parts := strings.Split(strings.Trim(p.Cgroup, "/"), "/")
		for n, part := range parts {
			if part == segment {
				return strings.Join(parts[:n+1], "/")
			}
		}
	}
	return ""
}

func processCounterKey(pid int, start uint64) string {
	return strconv.Itoa(pid) + "@" + strconv.FormatUint(start, 10)
}
