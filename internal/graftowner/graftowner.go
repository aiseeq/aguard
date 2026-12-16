// Package graftowner resolves the repository and task encoded in graft heavy scope metadata.
package graftowner

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/aiseeq/akit/proc"
)

// Process is a process in the parent chain of a graft heavy scope.
type Process struct {
	PID, PPID int
	Comm      string
	Cgroup    string
}

// ParentOwner is the first recognized owner in a graft scope's parent chain.
type ParentOwner struct {
	Master string
	Label  string
	Worker bool
}

// ResolveParentOwner selects the nearest session or worker parent. A recognized
// worker unit ends the search even when its job has no master.
func ResolveParentOwner(chain []Process, worker func(string) (string, string, error)) (ParentOwner, bool, error) {
	for _, parent := range chain {
		if name, _, ok := proc.SessionScope(parent.Cgroup); ok {
			return ParentOwner{Master: name}, true, nil
		}
		unit := proc.ServiceUnit(parent.Cgroup)
		if strings.HasPrefix(unit, "worker-") {
			if worker == nil {
				return ParentOwner{}, true, nil
			}
			master, label, err := worker(unit)
			return ParentOwner{Master: master, Label: label, Worker: true}, true, err
		}
	}
	return ParentOwner{}, false, nil
}

// Resolve returns the repo owner and task label for a kind such as shop:e2e-admin.
func Resolve(kind, home string, nameFor func(string) (string, error)) (string, string, error) {
	repo, task, ok := strings.Cut(kind, ":")
	if !ok || repo == "" || repo == "/" {
		return "", "", nil
	}
	if nameFor == nil {
		return "", task, nil
	}
	for _, dir := range []string{filepath.Join(home, "git", repo), filepath.Join(home, "work", repo)} {
		if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil {
			return "", task, fmt.Errorf("папка репозитория %s: %w", dir, err)
		}
		owner, err := resolveDir(dir, nameFor)
		if err != nil {
			return "", task, err
		}
		if owner != "" {
			return owner, task, nil
		}
	}
	return "", task, nil
}

// ResolveRepo maps a repository discovered on a remote host to the matching local
// checkout, then applies the same names table used for graft task kinds.
func ResolveRepo(repo, task, home string, nameFor func(string) (string, error)) (string, string, error) {
	if repo == "" || repo == "/" {
		return "", task, nil
	}
	if nameFor == nil {
		return "", task, nil
	}
	for _, dir := range []string{filepath.Join(home, "git", repo), filepath.Join(home, "work", repo)} {
		owner, err := resolveDir(dir, nameFor)
		if err != nil {
			return "", task, err
		}
		if owner != "" {
			return owner, task, nil
		}
	}
	return "", task, nil
}

func resolveDir(dir string, nameFor func(string) (string, error)) (string, error) {
	owner, err := nameFor(dir)
	if err != nil {
		return "", err
	}
	return owner, nil
}

// ScopePID returns the PID encoded in a graft heavy scope name.
func ScopePID(scopePath string) (int, bool) {
	base := filepath.Base(scopePath)
	text, ok := strings.CutPrefix(base, "graft-heavy-")
	if !ok {
		return 0, false
	}
	text, ok = strings.CutSuffix(text, ".scope")
	if !ok || text == "" {
		return 0, false
	}
	for i := range len(text) {
		if text[i] < '0' || text[i] > '9' {
			return 0, false
		}
	}
	pid, err := strconv.Atoi(text)
	return pid, err == nil && pid > 0
}

// ParentChain reads the live parents of a graft scope PID, stopping when the
// process leaves the scope's cgroup. The first process is the scope leader.
func ParentChain(procRoot, scopePath string) ([]Process, error) {
	pid, ok := ScopePID(scopePath)
	if !ok {
		return nil, nil
	}
	stat, err := proc.ReadStat(procRoot, pid)
	if err != nil {
		if proc.Gone(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("graft scope %s stat: %w", scopePath, err)
	}
	cgroup, err := readCgroup(procRoot, pid)
	if errors.Is(err, os.ErrNotExist) || err == nil && cgroup != scopePath {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("graft scope %s cgroup: %w", scopePath, err)
	}
	chain := []Process{{PID: pid, PPID: stat.Ppid, Comm: stat.Comm, Cgroup: cgroup}}
	seen := map[int]bool{pid: true}
	for parent, depth := stat.Ppid, 0; parent > 1 && !seen[parent] && depth < 64; depth++ {
		seen[parent] = true
		parentStat, err := proc.ReadStat(procRoot, parent)
		if err != nil {
			if proc.Gone(err) {
				break
			}
			return chain, fmt.Errorf("родитель graft scope %s stat: %w", scopePath, err)
		}
		cgroup, err := readCgroup(procRoot, parent)
		if errors.Is(err, os.ErrNotExist) {
			break
		}
		if err != nil {
			return chain, fmt.Errorf("родитель graft scope %s cgroup: %w", scopePath, err)
		}
		chain = append(chain, Process{PID: parent, PPID: parentStat.Ppid, Comm: parentStat.Comm, Cgroup: cgroup})
		parent = parentStat.Ppid
	}
	return chain, nil
}

func readCgroup(procRoot string, pid int) (string, error) {
	b, err := os.ReadFile(filepath.Join(procRoot, strconv.Itoa(pid), "cgroup"))
	if err != nil {
		return "", fmt.Errorf("прочитать cgroup pid %d: %w", pid, err)
	}
	return proc.ParseCgroup(string(b)), nil
}
