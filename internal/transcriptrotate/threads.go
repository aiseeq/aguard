package transcriptrotate

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// Thread is a session in the databases of a Codex account: a copy of the rollout, which Codex never deletes itself.
type Thread struct {
	ID      string
	Rollout string // the file of the session, as the databases name it
	Updated time.Time
}

// Threads is what the databases of one account hold.
type Threads struct {
	List []Thread
	// Children are the sessions of subagents by the id of their parent, also of a parent that List does not hold:
	// codex delete takes them along, all the way down, and their files too.
	Children map[string][]string
}

// ErrUnlisted: the database of transcripts answered, and it does not hold the session.
var ErrUnlisted = errors.New("в базе транскриптов сессии нет")

// Reasons why a session without its file stays in the databases of its account.
const (
	threadYoung = "thread_young" // changed less than age ago: the file may not be written yet
	threadOpen  = "thread_open"  // a process holds the session
	threadList  = "thread_list"  // the database of transcripts does not hold its rollout
	threadChild = "thread_child" // a session of its subagent stays, or the file of one is on disk
	threadError = "thread_error" // see the errors; the next pass tries again

	threadOnDisk = "thread_on_disk" // an ordinary session, not counted: the rotation moves its file first
)

// maxThreadFailures in a row end the cleanup: tl or codex does not work, and each further session would only repeat it.
const maxThreadFailures = 3

// threadRecord — a session that a pass could not delete. Unlisted ones are asked about again after unlistedWait, Failed
// ones go last, so those that always fail do not hold the others.
type threadRecord struct {
	Unlisted time.Time `json:"unlisted,omitzero"`
	Failed   time.Time `json:"failed,omitzero"`
}

// accountHome is the CODEX_HOME of a folder of sessions.
func accountHome(sessions string) string { return filepath.Dir(sessions) }

// forgetThreads deletes the sessions whose rollouts have left the disk from the databases of the Codex accounts. Each
// pass finds them anew, so what one pass failed to delete the next one tries again. A failure with one account or
// session goes to the report; an error is a stop of the pass.
func (p *pass) forgetThreads(ctx context.Context) error {
	for key, r := range p.state.Threads {
		if p.now.Sub(r.Unlisted) >= unlistedWait && p.now.Sub(r.Failed) >= unlistedWait {
			delete(p.state.Threads, key)
			p.dirty = true
		}
	}
	rollouts, err := p.h.rollouts()
	if err != nil {
		p.out.addError("базы Codex не тронуты", err)
		return nil
	}
	for _, dir := range p.h.CodexDirs {
		if err := p.forgetAccount(ctx, accountHome(dir), rollouts); err != nil {
			return err
		}
	}
	return nil
}

func (p *pass) forgetAccount(ctx context.Context, home string, rollouts []string) error {
	if _, err := os.Stat(home); errors.Is(err, fs.ErrNotExist) {
		return nil // the account is in the config and has never been used
	}
	bases, err := p.h.Act.Threads(ctx, home)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		p.out.addError(home, err)
		return nil
	}
	a := &account{pass: p, home: home, rollouts: rollouts, children: bases.Children, threads: make(map[string]*Thread, len(bases.List)), gone: map[string]bool{}}
	for i := range bases.List {
		a.threads[bases.List[i].ID] = &bases.List[i]
	}
	order := slices.Clone(bases.List)
	slices.SortStableFunc(order, func(x, y Thread) int {
		return a.state.Threads[a.key(x.ID)].Failed.Compare(a.state.Threads[a.key(y.ID)].Failed)
	})
	for _, t := range order {
		if max(p.tlFailures, a.failures) >= maxThreadFailures {
			p.out.Errors = append(p.out.Errors, home+": сбои подряд, остальные сессии ждут следующего прохода")
			return nil
		}
		if _, err := a.forget(ctx, t.ID); err != nil {
			return err
		}
	}
	return nil
}

// account is one pass over the databases of one CODEX_HOME.
type account struct {
	*pass
	home     string
	rollouts []string // names of all files of sessions when the pass began
	threads  map[string]*Thread
	children map[string][]string
	gone     map[string]bool // visited sessions: whether they and all below them have left the databases and the disk
	failures int             // of codex delete, in a row
}

func (a *account) key(id string) string { return a.home + " " + id }

func (a *account) remember(id string, r threadRecord) {
	if a.state.Threads == nil {
		a.state.Threads = map[string]threadRecord{}
	}
	a.state.Threads[a.key(id)], a.dirty = r, true
}

// forget deletes a session after those of its subagents and reports whether nothing is left of it.
func (a *account) forget(ctx context.Context, id string) (bool, error) {
	if gone, seen := a.gone[id]; seen {
		return gone, nil
	}
	a.gone[id] = false // also ends a ring of children
	reason, err := a.forgetFamily(ctx, id)
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	if err != nil {
		a.out.addError(a.key(id), err)
	}
	if reason == "" {
		a.gone[id] = true
		return true, a.flush(false)
	}
	if t := a.threads[id]; t != nil && reason != threadOnDisk {
		a.out.stay(t.Rollout, reason)
	}
	return false, nil
}

// forgetFamily gives the reason why the session stays, "" when it is gone.
func (a *account) forgetFamily(ctx context.Context, id string) (reason string, err error) {
	t := a.threads[id]
	on, err := a.onDisk(a.rollouts, id)
	if err != nil {
		return threadError, err
	}
	if on {
		return threadOnDisk, nil
	}
	childStays := false
	for _, child := range a.children[id] {
		gone, err := a.forget(ctx, child)
		if err != nil {
			return threadError, err
		}
		childStays = childStays || !gone
	}
	if childStays {
		return threadChild, nil
	}
	if t == nil {
		return "", nil
	}
	return a.forgetOne(ctx, t)
}

func (a *account) forgetOne(ctx context.Context, t *Thread) (reason string, err error) {
	if a.now.Sub(t.Updated) < a.age {
		return threadYoung, nil
	}
	st, err := os.Stat(filepath.Join(a.home, "thread-writer-locks", t.ID+".lock"))
	if err == nil && a.opened[fileInodeKey(st)] {
		return threadOpen, nil
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return threadError, fmt.Errorf("lock of the writer: %w", err)
	}
	if reason, err := a.unlisted(ctx, t); reason != "" {
		return reason, err
	}
	if !a.h.Act.DryRun {
		if reason, err := a.deleteLocked(ctx, t); reason != "" {
			return reason, err
		}
	}
	a.out.Act.Forgotten++
	a.out.Moves = append(a.out.Moves, fmt.Sprintf("forget home=%q path=%q", a.home, t.Rollout))
	return "", nil
}

// unlisted gives the reason not to delete a session that the database of transcripts does not surely hold, "" for the rest.
func (a *account) unlisted(ctx context.Context, t *Thread) (reason string, err error) {
	if !a.state.Threads[a.key(t.ID)].Unlisted.IsZero() {
		return threadList, nil
	}
	stored, err := a.h.Act.List(ctx, t.Rollout)
	if err == nil && !slices.ContainsFunc(stored, func(s Stored) bool { return s.Path == t.Rollout }) {
		err = fmt.Errorf("%w: в списке tl restore нет её файла", ErrUnlisted)
	}
	if errors.Is(err, ErrUnlisted) {
		a.tlFailures = 0
		a.remember(t.ID, threadRecord{Unlisted: a.now})
		return threadList, fmt.Errorf("остаётся в базах Codex, снова спросим через %s: %w", unlistedWait, err)
	}
	if err != nil {
		a.tlFailures++
		a.remember(t.ID, threadRecord{Failed: a.h.Now()})
		return threadError, err
	}
	a.tlFailures = 0
	return "", nil
}

// deleteLocked looks at the disk for the last time under the lock of the trash: codex delete removes the files as well,
// and `-restore` may have put one back.
func (a *account) deleteLocked(ctx context.Context, t *Thread) (reason string, err error) {
	unlock, err := a.h.Act.lockTrash(ctx)
	if err != nil {
		return threadError, err
	}
	defer unlock()
	rollouts, err := a.h.rollouts()
	if err != nil {
		return threadError, err
	}
	for i, id := range a.family(t.ID) {
		on, err := a.onDisk(rollouts, id)
		if err != nil {
			return threadError, err
		}
		if on && i == 0 {
			return threadOnDisk, nil
		}
		if on {
			return threadChild, nil
		}
	}
	if err := a.h.Act.DeleteThread(ctx, a.home, t.ID); err != nil {
		a.failures++
		a.remember(t.ID, threadRecord{Failed: a.h.Now()})
		return threadError, err
	}
	a.failures = 0
	return "", nil
}

// family gives the session itself and then all below it.
func (a *account) family(id string) []string {
	ids := []string{id}
	for i := 0; i < len(ids); i++ {
		for _, child := range a.children[ids[i]] {
			if !slices.Contains(ids, child) {
				ids = append(ids, child)
			}
		}
	}
	return ids
}

// onDisk reports whether a file of the session is at the place the databases name or among the given ones.
func (a *account) onDisk(rollouts []string, id string) (bool, error) {
	if t := a.threads[id]; t != nil {
		if _, err := os.Lstat(t.Rollout); err == nil {
			return true, nil
		} else if !errors.Is(err, fs.ErrNotExist) {
			return false, fmt.Errorf("file of the session: %w", err)
		}
	}
	return slices.ContainsFunc(rollouts, func(name string) bool { return strings.Contains(name, id) }), nil
}

// rollouts gives the names of the files of sessions of all accounts, at any depth and of any ending. A folder that is
// missing, empty or unreadable is an error: its disk is not mounted, and the files only seem to be deleted. So is one on
// another disk than the trash, where no session could be moved: a new session was written into the bare mount point.
func (h *Hooks) rollouts() ([]string, error) {
	var names []string
	for _, dir := range h.CodexDirs {
		home := accountHome(dir)
		if _, err := os.Stat(home); errors.Is(err, fs.ErrNotExist) {
			continue
		}
		top, err := os.ReadDir(dir)
		if err != nil {
			return nil, fmt.Errorf("папка сессий: %w", err)
		}
		if len(top) == 0 {
			return nil, fmt.Errorf("папка сессий %s пуста: её диск не смонтирован или сессий давно не было", dir)
		}
		if same, err := sameDevice(dir, h.Act.Dir); err != nil {
			return nil, err
		} else if !same {
			return nil, fmt.Errorf("папка сессий %s не на одном диске с корзиной: её диск не смонтирован", dir)
		}
		for _, root := range []string{dir, filepath.Join(home, "archived_sessions")} {
			if names, err = appendNames(names, root); err != nil {
				return nil, fmt.Errorf("папка сессий: %w", err)
			}
		}
	}
	return names, nil
}

// appendNames adds the names of all files below a folder, which may be a link; what is missing by now is passed over.
func appendNames(names []string, dir string) ([]string, error) {
	list, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return names, nil
	}
	if err != nil {
		return nil, fmt.Errorf("list files: %w", err)
	}
	for _, e := range list {
		if e.Type()&fs.ModeSymlink != 0 {
			if st, err := os.Stat(filepath.Join(dir, e.Name())); err == nil && st.IsDir() {
				return nil, fmt.Errorf("вместо папки ссылка: %s", filepath.Join(dir, e.Name()))
			}
		}
		if !e.IsDir() {
			names = append(names, e.Name())
			continue
		}
		if names, err = appendNames(names, filepath.Join(dir, e.Name())); err != nil {
			return nil, err
		}
	}
	return names, nil
}

func sameDevice(a, b string) (bool, error) {
	var x, y unix.Stat_t
	if err := errors.Join(unix.Stat(a, &x), unix.Stat(b, &y)); err != nil {
		return false, fmt.Errorf("диск папки сессий: %w", err)
	}
	return x.Dev == y.Dev, nil
}
