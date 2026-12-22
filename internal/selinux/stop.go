package selinux

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/aiseeq/akit/v2/proc"
)

const (
	defaultFreeze = 200 * time.Millisecond
	rescanEvery   = 25 * time.Millisecond
)

// Report — итог остановки команды.
type Report struct {
	Stopped int       // сколько процессов команды завершено
	Left    []Process // остались живы
	Err     error
}

// Stop останавливает команду root со всеми потомками. Каждый сеанс дерева сначала замораживается SIGSTOP (отказы
// прекращаются, новых потомков нет), через Freeze получает SIGKILL — всё это proc.StopSession: pidfd и сверка времени
// старта. SIGTERM не годится: лидер умирает от него первым, и akit перестаёт искать остальных.
//
// До первого сигнала проверяется всё дерево: в нём защищённая программа, чужой пользователь или процесс вне
// agents.slice — не трогаем ничего.
func (f *Finder) Stop(root Process) Report {
	freeze := f.Freeze
	if freeze <= 0 {
		freeze = defaultFreeze
	}
	tree, err := f.tree(root)
	if err != nil {
		return Report{Err: err}
	}
	if err := f.stoppable(tree); err != nil {
		return Report{Err: fmt.Errorf("%w: %w", errRefused, err)}
	}
	seen := map[Process]bool{}
	started := map[int]bool{}
	var mu sync.Mutex
	var errs []error
	var wg sync.WaitGroup
	begin := func(leader Process) {
		started[leader.PID] = true
		wg.Go(func() {
			if err := f.stopSession(leader, freeze); err != nil && !errors.Is(err, proc.ErrSessionLeaderGone) {
				mu.Lock()
				errs = append(errs, fmt.Errorf("сеанс %d: %w", leader.PID, err))
				mu.Unlock()
			}
		})
	}
	begin(root)
	for deadline := time.Now().Add(freeze); ; {
		for pid, st := range tree {
			seen[Process{PID: pid, Start: st.Start}] = true
			if leader, ok := tree[st.Sid]; ok && !started[st.Sid] { // потомок ушёл в свой сеанс
				begin(Process{PID: st.Sid, Start: leader.Start})
			}
		}
		if !time.Now().Before(deadline) {
			break
		}
		time.Sleep(rescanEvery)
		next, err := f.tree(root)
		if err != nil { // корень завершился: предков у остальных больше нет
			break
		}
		if err := f.stoppable(next); err != nil {
			mu.Lock()
			errs = append(errs, err)
			mu.Unlock()
			break
		}
		tree = next
	}
	wg.Wait()
	return f.report(seen, errors.Join(errs...))
}

func (f *Finder) stopSession(leader Process, freeze time.Duration) error {
	if f.stop != nil {
		return f.stop(leader, freeze)
	}
	_, err := proc.StopSession(proc.SessionRecord{Pid: leader.PID, Start: leader.Start}, freeze, syscall.SIGSTOP)
	return err
}

// report ждёт завершения: SIGKILL уже послан, процессу в вызове ядра нужно время.
func (f *Finder) report(seen map[Process]bool, err error) Report {
	r := Report{Err: err}
	for deadline := time.Now().Add(time.Second); ; time.Sleep(10 * time.Millisecond) {
		r.Left = nil
		for p := range seen {
			if st, err := proc.ReadStat(f.Root, p.PID); err == nil && st.Start == p.Start && !dead(st) {
				r.Left = append(r.Left, p)
			}
		}
		if len(r.Left) == 0 || time.Now().After(deadline) {
			break
		}
	}
	slices.SortFunc(r.Left, func(a, b Process) int { return a.PID - b.PID })
	r.Stopped = len(seen) - len(r.Left)
	return r
}

// tree — живые процессы команды: потомки root по ppid и весь его сеанс (в нём остаются те, чей родитель завершился).
func (f *Finder) tree(root Process) (map[int]proc.Stat, error) {
	entries, err := os.ReadDir(f.Root)
	if err != nil {
		return nil, fmt.Errorf("список процессов: %w", err)
	}
	all := map[int]proc.Stat{}
	children := map[int][]int{}
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		st, err := proc.ReadStat(f.Root, pid)
		if err != nil || dead(st) {
			continue
		}
		all[pid] = st
		children[st.Ppid] = append(children[st.Ppid], pid)
	}
	if st, ok := all[root.PID]; !ok || st.Start != root.Start {
		return nil, fmt.Errorf("команда pid %d уже завершилась", root.PID)
	}
	out := map[int]proc.Stat{}
	queue := []int{root.PID}
	for pid, st := range all {
		if st.Sid == root.PID {
			queue = append(queue, pid)
		}
	}
	for len(queue) > 0 {
		pid := queue[0]
		queue = queue[1:]
		if _, ok := out[pid]; ok {
			continue
		}
		out[pid] = all[pid]
		queue = append(queue, children[pid]...)
	}
	return out, nil
}

// stoppable проверяет, что в дереве только процессы команды агента.
func (f *Finder) stoppable(tree map[int]proc.Stat) error {
	for pid, st := range tree {
		if protected[st.Comm] {
			return fmt.Errorf("в дереве команды работает %s (pid %d)", st.Comm, pid)
		}
		err := f.own(pid)
		if err == nil {
			var cg string
			if cg, err = f.cgroup(pid); err == nil {
				if _, kind := agentUnit(cg); kind == unitOther {
					err = fmt.Errorf("pid %d (%s) вне cgroup агентов", pid, st.Comm)
				}
			}
		}
		if err != nil && !proc.Gone(err) {
			return err
		}
	}
	return nil
}

// Refused — остановка не начиналась: дерево не прошло проверку.
func (r Report) Refused() bool { return errors.Is(r.Err, errRefused) }
