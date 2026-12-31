package transcriptrotate

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"time"
)

// Thread is a session in the databases of a Codex account: a copy of the rollout, which Codex never deletes itself.
type Thread struct {
	ID       string
	Rollout  string // the file of the session, as the databases name it
	Updated  time.Time
	Children []string // sessions of its subagents: codex delete takes them along, and their files too
}

// Reasons why a session without its file stays in the databases of its account.
const (
	threadOnDisk = "thread_on_disk" // an ordinary session, not counted: the rotation moves its file first
	threadYoung  = "thread_young"   // changed less than age ago: the file may not be written yet
	threadOpen   = "thread_open"    // a process holds the session
	threadList   = "thread_list"    // the database of transcripts does not hold its rollout
	threadChild  = "thread_child"   // a session of its subagent stays, or the file of one is on disk
	threadError  = "thread_error"   // see the errors; the next pass tries again
)

// accountHome is the CODEX_HOME of a folder of sessions.
func accountHome(sessions string) string { return filepath.Dir(sessions) }

// forgetThreads deletes the sessions whose rollouts have left the disk from the databases of the Codex accounts. Each
// pass finds them anew, so what one pass failed to delete the next one tries again. A failure with one account or
// session goes to the report; an error is a stop of the pass.
func (p *pass) forgetThreads(ctx context.Context) error {
	for key, at := range p.state.Unlisted {
		if p.now.Sub(at) >= unlistedWait {
			delete(p.state.Unlisted, key)
			p.dirty = true
		}
	}
	for _, dir := range p.h.CodexDirs {
		home := accountHome(dir)
		threads, err := p.h.Act.Threads(ctx, home)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			p.out.addError(home, err)
			continue
		}
		a := &account{pass: p, home: home, threads: make(map[string]*Thread, len(threads)), gone: map[string]bool{}}
		for i := range threads {
			a.threads[threads[i].ID] = &threads[i]
		}
		for i := range threads {
			if _, err := a.forget(ctx, threads[i].ID); err != nil {
				return err
			}
		}
	}
	return nil
}

// account is one pass over the databases of one CODEX_HOME.
type account struct {
	*pass
	home    string
	threads map[string]*Thread
	gone    map[string]bool // visited sessions: whether they have left the databases
}

// forget deletes a session after those of its subagents and reports whether the databases hold it no more.
func (a *account) forget(ctx context.Context, id string) (bool, error) {
	if gone, seen := a.gone[id]; seen {
		return gone, nil
	}
	t := a.threads[id]
	if t == nil {
		return true, nil
	}
	a.gone[id] = false // also ends a ring of children
	reason, err := a.forgetFamily(ctx, t)
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	if err != nil {
		a.out.addError(a.home+" "+t.ID, err)
	}
	switch reason {
	case "":
		a.gone[id] = true
		return true, a.flush(false)
	case threadOnDisk:
	default:
		a.out.stay(t.Rollout, reason)
	}
	return false, nil
}

// forgetFamily gives the reason why the session stays, "" when it has been deleted.
func (a *account) forgetFamily(ctx context.Context, t *Thread) (reason string, err error) {
	if err := ctx.Err(); err != nil {
		return threadError, err
	}
	on, err := a.onDisk(t)
	if err != nil {
		return threadError, err
	}
	if on {
		return threadOnDisk, nil
	}
	childStays := false
	for _, child := range t.Children {
		gone, err := a.forget(ctx, child)
		if err != nil {
			return threadError, err
		}
		childStays = childStays || !gone
	}
	if childStays {
		return threadChild, nil
	}
	return a.forgetOne(ctx, t)
}

// forgetOne deletes one session. The last look at the disk is under the lock of the trash: codex delete removes the
// rollout as well, and `-restore` may have put it back.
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
	key := a.home + " " + t.ID
	if _, waits := a.state.Unlisted[key]; waits {
		return threadList, nil
	}
	stored, err := a.h.Act.List(ctx, t.Rollout)
	if err == nil && !slices.ContainsFunc(stored, func(s Stored) bool { return s.Path == t.Rollout }) {
		err = errors.New("в списке tl restore файла сессии нет")
	}
	if err != nil {
		if ctx.Err() == nil {
			if a.state.Unlisted == nil {
				a.state.Unlisted = map[string]time.Time{}
			}
			a.state.Unlisted[key], a.dirty = a.now, true
		}
		return threadList, fmt.Errorf("сессия остаётся в базах Codex: %w", err)
	}
	if !a.h.Act.DryRun {
		unlock, err := a.h.Act.lockTrash(ctx)
		if err != nil {
			return threadError, err
		}
		defer unlock()
		if on, err := a.familyOnDisk(t); err != nil {
			return threadError, err
		} else if on {
			return threadChild, nil
		}
		if err := a.h.Act.DeleteThread(ctx, a.home, t.ID); err != nil {
			return threadError, err
		}
	}
	a.out.Act.Forgotten++
	a.out.Moves = append(a.out.Moves, fmt.Sprintf("forget home=%q path=%q", a.home, t.Rollout))
	return "", nil
}

// familyOnDisk reports whether a file of the session or of one below it is on disk.
func (a *account) familyOnDisk(t *Thread) (bool, error) {
	seen := map[string]bool{}
	for next := []*Thread{t}; len(next) > 0; next = next[1:] {
		t := next[0]
		if seen[t.ID] {
			continue
		}
		seen[t.ID] = true
		if on, err := a.onDisk(t); err != nil || on {
			return on, err
		}
		for _, id := range t.Children {
			if child := a.threads[id]; child != nil {
				next = append(next, child)
			} else {
				next = append(next, &Thread{ID: id})
			}
		}
	}
	return false, nil
}

// onDisk reports whether the rollout is at the place the databases name or among the sessions of any account.
func (a *account) onDisk(t *Thread) (bool, error) {
	if t.Rollout != "" {
		if _, err := os.Lstat(t.Rollout); err == nil {
			return true, nil
		} else if !errors.Is(err, fs.ErrNotExist) {
			return false, fmt.Errorf("file of the session: %w", err)
		}
	}
	for _, dir := range a.h.CodexDirs {
		for _, pattern := range []string{filepath.Join(dir, "*", "*", "*"), filepath.Join(accountHome(dir), "archived_sessions")} {
			found, err := filepath.Glob(filepath.Join(pattern, "*"+t.ID+"*"))
			if err != nil {
				return false, fmt.Errorf("files of the session: %w", err)
			}
			if len(found) > 0 {
				return true, nil
			}
		}
	}
	return false, nil
}
