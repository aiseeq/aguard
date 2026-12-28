package selinux

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strconv"
	"time"

	"golang.org/x/sys/unix"

	"github.com/aiseeq/aguard/internal/pidfd"
	"github.com/aiseeq/akit/v2/proc"
)

const (
	defaultFreeze = 500 * time.Millisecond
	freezePoll    = 2 * time.Millisecond
	tellWait      = 300 * time.Millisecond
	exitWait      = time.Second // сколько ждать выхода после SIGKILL: процессу в вызове ядра нужно время
)

// ErrEnded — останавливать уже нечего.
var ErrEnded = errors.New("команда уже завершилась")

// Report — итог остановки команды.
type Report struct {
	Stopped int       // сколько процессов команды завершено
	Tree    []Process // все её процессы
	Left    []Process // остались живы
	Told    bool      // причина дописана в вывод команды
	TellErr error
	Err     error

	Containers []ContainerStop // контейнеры команды
}

// ContainerStop — итог остановки контейнера; Err пуст — он больше не работает.
type ContainerStop struct {
	Name string
	Err  error
}

// Done — от команды и её контейнеров ничего не осталось.
func (r Report) Done() bool {
	return !r.Refused() && len(r.Left) == 0 && !slices.ContainsFunc(r.Containers, func(c ContainerStop) bool { return c.Err != nil })
}

// Refused — остановка не начиналась: дерево не прошло проверку.
func (r Report) Refused() bool { return errors.Is(r.Err, errRefused) }

// Stop останавливает команду с корнем root. note дописывается в вывод команды перед SIGKILL; known — процессы
// команды, найденные прежней попыткой: корня может уже не быть.
//
// Каждый процесс держится своим pidfd со сверкой старта. Сначала всё дерево замораживается SIGSTOP, обходы идут, пока
// появляются новые процессы: у замороженных их быть не может. Затем SIGKILL всем. SIGTERM не подходит: Bash умирает от
// него первым, и потомков уже не найти. StopSession из akit не подходит: процесс из сеанса с вышедшим лидером она не
// берёт, а у цели, которая не потомок вызывающего, другого способа там нет.
//
// Дерево проверяется в каждом обходе: в нём защищённая программа, чужой пользователь или процесс вне agents.slice —
// заморозка снимается, остаётся письмо.
func (f *Finder) Stop(note string, root Process, known ...Process) Report {
	h := &hold{f: f, pins: map[Process]int{}, seen: map[Process]bool{}}
	defer h.release()
	if err := h.freeze(append([]Process{root}, known...)); err != nil {
		return Report{Err: err}
	}
	var r Report
	if _, ok := h.pins[root]; ok && note != "" {
		r.TellErr = within(tellWait, func() error { return f.tell(root.PID, note) })
		r.Told = r.TellErr == nil
	}
	h.fail(h.sendAll(unix.SIGKILL))
	h.settle(&r)
	r.Err = errors.Join(h.errs...)
	return r
}

// hold — удержанные процессы одной остановки.
type hold struct {
	f    *Finder
	pins map[Process]int  // pidfd замороженных
	seen map[Process]bool // все процессы команды, и те, что удержать не вышло
	errs []error
}

func (h *hold) fail(err error) {
	if err != nil {
		h.errs = append(h.errs, err)
	}
}

func (h *hold) release() {
	for _, fd := range h.pins {
		_ = unix.Close(fd)
	}
}

// byPID — процессы по возрастанию pid.
func byPID[V any](m map[Process]V) []Process {
	return slices.SortedFunc(maps.Keys(m), func(a, b Process) int { return a.PID - b.PID })
}

// sendAll шлёт сигнал всем удержанным.
func (h *hold) sendAll(sig unix.Signal) error {
	var errs []error
	for _, p := range byPID(h.pins) {
		errs = append(errs, h.f.send(p, h.pins[p], sig))
	}
	return errors.Join(errs...)
}

// freeze замораживает дерево от roots. Ошибка — дерево не прошло проверку или его уже нет; замороженных не осталось.
func (h *hold) freeze(roots []Process) error {
	limit := h.f.Freeze
	if limit <= 0 {
		limit = defaultFreeze
	}
	late := false // срок вышел: дерево сверяется последний раз, уже после SIGSTOP
	for deadline := time.Now().Add(limit); ; {
		tree, err := h.f.tree(roots...)
		if err != nil {
			if len(h.pins) == 0 {
				return err
			}
			if !errors.Is(err, ErrEnded) {
				h.fail(err)
			}
			return nil
		}
		if err := h.f.stoppable(tree); err != nil {
			return fmt.Errorf("%w: %w", errRefused, errors.Join(err, h.sendAll(unix.SIGCONT)))
		}
		if late {
			for pid := range tree { // появились после последнего обхода: не удержаны и попадут в остаток
				h.seen[Process{PID: pid, Start: tree[pid].Start}] = true
			}
			return nil
		}
		fresh, moving := h.round(tree)
		if !fresh && !moving {
			return nil
		}
		late = time.Now().After(deadline)
		if !fresh {
			time.Sleep(freezePoll)
		}
	}
}

// round замораживает новые процессы дерева. moving — кто-то из прежних ещё не остановился.
func (h *hold) round(tree map[int]proc.Stat) (fresh, moving bool) {
	for _, pid := range slices.Sorted(maps.Keys(tree)) {
		p := Process{PID: pid, Start: tree[pid].Start}
		if _, ok := h.pins[p]; ok {
			// Процесс без главного потока и остановленный показывает Z: его ждём до срока.
			moving = moving || tree[pid].State != "T" && tree[pid].State != "t"
			continue
		}
		fd, err := h.f.pin(p)
		if errors.Is(err, pidfd.ErrGone) {
			continue
		}
		first := !h.seen[p]
		h.seen[p] = true
		if err != nil {
			if first {
				h.fail(err)
			}
			continue
		}
		h.pins[p] = fd
		fresh = true
		h.fail(h.f.send(p, fd, unix.SIGSTOP))
	}
	return fresh, moving
}

// pin держит процесс p.
func (f *Finder) pin(p Process) (int, error) {
	if f.signal != nil {
		return -1, nil
	}
	return pidfd.Open(f.Root, p.PID, p.Start)
}

func (f *Finder) send(p Process, fd int, sig unix.Signal) error {
	var err error
	if f.signal != nil {
		err = f.signal(p, sig)
	} else {
		err = unix.PidfdSendSignal(fd, sig, nil, 0)
	}
	if err != nil && !errors.Is(err, unix.ESRCH) {
		return fmt.Errorf("%s pid %d: %w", unix.SignalName(sig), p.PID, err)
	}
	return nil
}

// settle ждёт выхода процессов и считает итог. Процесс, о котором /proc не ответил, считается живым.
func (h *hold) settle(r *Report) {
	r.Tree = byPID(h.seen)
	for deadline := time.Now().Add(exitWait); ; time.Sleep(10 * time.Millisecond) {
		r.Left = nil
		var unread []error
		for _, p := range r.Tree {
			alive, err := h.f.alive(p)
			if err != nil {
				unread = append(unread, err)
			}
			if alive || err != nil {
				r.Left = append(r.Left, p)
			}
		}
		if len(r.Left) == 0 || time.Now().After(deadline) {
			h.fail(errors.Join(unread...))
			break
		}
	}
	r.Stopped = len(r.Tree) - len(r.Left)
}

func (f *Finder) alive(p Process) (bool, error) {
	st, err := proc.ReadStat(f.Root, p.PID)
	if proc.Gone(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("stat pid %d: %w", p.PID, err)
	}
	return st.Start == p.Start && !st.Ended(), nil
}

// After складывает итог попытки с итогом прежних.
func (r Report) After(prev Report) Report {
	r.Told = prev.Told
	if errors.Is(r.Err, ErrEnded) { // уцелевшие вышли сами
		r.Err = nil
	}
	r.Stopped += prev.Stopped
	for _, p := range prev.Tree {
		if !slices.Contains(r.Tree, p) {
			r.Tree = append(r.Tree, p)
		}
	}
	return r
}

// tree — живые процессы команды: roots, их потомки по ppid и сеансы тех и других. Сеанс команды начат ею самой, поэтому
// в нём только её процессы, в том числе те, чей родитель или лидер сеанса завершился.
func (f *Finder) tree(roots ...Process) (map[int]proc.Stat, error) {
	entries, err := os.ReadDir(f.Root)
	if err != nil {
		return nil, fmt.Errorf("список процессов: %w", err)
	}
	all := map[int]proc.Stat{}
	children, sessions := map[int][]int{}, map[int][]int{}
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		st, err := proc.ReadStat(f.Root, pid)
		if err != nil {
			if !proc.Gone(err) {
				f.warn("процесс в дерево команды не попал", fmt.Errorf("stat pid %d: %w", pid, err))
			}
			continue
		}
		if st.Ended() {
			continue
		}
		all[pid] = st
		children[st.Ppid] = append(children[st.Ppid], pid)
		sessions[st.Sid] = append(sessions[st.Sid], pid)
	}
	var queue []int
	for _, p := range roots {
		if st, ok := all[p.PID]; ok && st.Start == p.Start {
			queue = append(queue, p.PID)
		}
	}
	if len(queue) == 0 {
		return nil, fmt.Errorf("pid %d: %w", roots[0].PID, ErrEnded)
	}
	out := map[int]proc.Stat{}
	for len(queue) > 0 {
		pid := queue[0]
		queue = queue[1:]
		if _, ok := out[pid]; ok {
			continue
		}
		out[pid] = all[pid]
		queue = append(append(queue, children[pid]...), sessions[all[pid].Sid]...)
	}
	return out, nil
}

// stoppable проверяет, что в дереве только процессы команды агента.
func (f *Finder) stoppable(tree map[int]proc.Stat) error {
	for _, pid := range slices.Sorted(maps.Keys(tree)) { // по порядку: в письмо идёт первая причина
		st := tree[pid]
		if protected[st.Comm] { // и подставной claude: от настоящего вложенного его не отличить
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
