package orphans

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	ReasonLockWait    = "ждёт замка"
	ReasonLockUnknown = "ожидание замка неизвестно"
)

// LockSnapshot contains one procfs lock sample. Unknown means that reading or
// parsing /proc/locks failed, so the current progress window cannot be trusted.
type LockSnapshot struct {
	waiters map[int]struct{}
	known   bool
}

// ReadLocks reads one procfs lock sample and returns waiting process IDs.
func ReadLocks(procRoot string) (LockSnapshot, error) {
	f, err := os.Open(filepath.Join(procRoot, "locks"))
	if err != nil {
		return LockSnapshot{}, fmt.Errorf("open proc locks: %w", err)
	}
	defer f.Close()

	waiters := make(map[int]struct{})
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := scanner.Text()
		fields := strings.Fields(line)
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
	return LockSnapshot{waiters: waiters, known: true}, nil
}

// Apply tracks continuous lock waits separately from progress windows. A tree
// becomes Busy for a lock only after the full configured interval has elapsed.
func (s LockSnapshot) Apply(trees []Tree, st *State, measures map[string]Measurement, now time.Time, awake, minDead time.Duration) {
	if st.LockSince == nil {
		st.LockSince = make(map[string]time.Time)
	}
	for i := range trees {
		s.applyTree(&trees[i], st, measures, now, awake, minDead)
	}
}

func (s LockSnapshot) applyTree(t *Tree, st *State, measures map[string]Measurement, now time.Time, awake, minDead time.Duration) {
	key := t.RootKey()
	if t.Verdict == Skip {
		delete(st.LockSince, key)
		return
	}
	waiting := s.treeWaiting(*t)
	if s.known && !waiting {
		_, hadLockWait := st.LockSince[key]
		delete(st.LockSince, key)
		if hadLockWait {
			t.Verdict, t.Reason = Wait, "окно прогресса начато после ожидания замка"
			st.Windows[key] = windowBase(now, awake, measures[key])
			delete(st.Busy, key)
			delete(st.BusyReason, key)
		}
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
		if t.Verdict != Busy || (t.Reason != ReasonLockWait && t.Reason != ReasonLockUnknown) {
			t.Verdict, t.Reason = Busy, ReasonLockUnknown
			if waiting {
				t.Reason = ReasonLockWait
			}
		}
	}
	if !s.known || waiting {
		if st.Windows == nil {
			st.Windows = make(map[string]WindowBase)
		}
		st.Windows[key] = windowBase(now, awake, measures[key])
	}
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
