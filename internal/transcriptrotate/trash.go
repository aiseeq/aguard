package transcriptrotate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/aiseeq/aguard/internal/mounts"
	"golang.org/x/sys/unix"
)

// The trash: <Dir>/trash/<time of the move>/ holds one session, each file under its path from the home folder, and
// manifest.json. The manifest is on disk before the first rename, with its Way and Done false; Done is set after the
// last one.
// Only what a sound manifest names is ever renamed or deleted there.
const (
	entryLayout     = "20060102T150405.000000000Z"
	manifestName    = "manifest.json"
	manifestTmp     = ".manifest.tmp" // a manifest whose writing was cut
	manifestVersion = 1
	lockPoll        = 100 * time.Millisecond
)

type manifest struct {
	Version int       `json:"version"`
	Unit    string    `json:"unit"` // the path of the transcript
	Session string    `json:"session"`
	Moved   time.Time `json:"moved"`
	Way     string    `json:"way"`
	Done    bool      `json:"done"`
	Files   []Stored  `json:"files"`
	Changed []int64   `json:"changed_ns,omitempty"` // changeTimes of the files after the last rename
}

// The way the files of an entry go. A cut move is finished when all files are in the trash, else it turns into a way
// back; a cut way back is always finished as one.
const (
	wayTrash   = "trash"
	wayBack    = "back"    // the move failed or the database differs: the files keep their time
	wayRestore = "restore" // -restore: the files get the current time, or they would be candidates again at once
)

// errDamaged: the manifest cannot be trusted, nothing in its folder is touched.
var errDamaged = errors.New("манифест корзины повреждён или его нет")

// errTaken: there is a file at the path, and it is never written over.
var errTaken = errors.New("путь занят")

func (a *Act) trashDir() string { return filepath.Join(a.Dir, "trash") }

// entries gives the folders of the trash, the oldest first; anything of another name is not ours.
func (a *Act) entries() ([]string, error) {
	list, err := os.ReadDir(a.trashDir())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("корзина: %w", err)
	}
	var dirs []string
	for _, e := range list {
		if _, err := time.Parse(entryLayout, e.Name()); err == nil && e.IsDir() {
			dirs = append(dirs, filepath.Join(a.trashDir(), e.Name()))
		}
	}
	return dirs, nil
}

// inTrash is the place of a file in its folder of the trash.
func (a *Act) inTrash(dir, path string) (string, error) {
	rel, err := filepath.Rel(a.Home, path)
	if err != nil || !filepath.IsLocal(rel) || rel == "." || rel == manifestName || rel == manifestTmp {
		return "", fmt.Errorf("%s вне %s", path, a.Home)
	}
	return filepath.Join(dir, rel), nil
}

func (a *Act) readManifest(dir string) (*manifest, error) {
	b, err := os.ReadFile(filepath.Join(dir, manifestName))
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errDamaged, err)
	}
	var m manifest
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, fmt.Errorf("%w: %s: %w", errDamaged, dir, err)
	}
	if m.Version != manifestVersion || (m.Way != wayTrash && m.Way != wayBack && m.Way != wayRestore) || m.Moved.IsZero() || len(m.Files) == 0 || m.Files[len(m.Files)-1].Path != m.Unit {
		return nil, fmt.Errorf("%w: %s", errDamaged, dir)
	}
	for _, f := range m.Files {
		if _, err := a.inTrash(dir, f.Path); err != nil || f.Size < 0 || !isSHA256(f.SHA256) || filepath.Clean(f.Path) != f.Path {
			return nil, fmt.Errorf("%w: %s: запись %q", errDamaged, dir, f.Path)
		}
	}
	return &m, nil
}

// writeManifest is durable when it returns: the renames that follow must not outlive it in a power cut.
// Not akit/atomicfile: the cleanup of the trash knows an unfinished manifest by its constant name manifestTmp.
func writeManifest(dir string, m *manifest) error {
	b, err := json.MarshalIndent(m, "", " ")
	if err != nil {
		return fmt.Errorf("манифест: %w", err)
	}
	tmp := filepath.Join(dir, manifestTmp)
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("манифест: %w", err)
	}
	_, err = f.Write(append(b, '\n'))
	if err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return fmt.Errorf("манифест: %w", err)
	}
	if err := os.Rename(tmp, filepath.Join(dir, manifestName)); err != nil {
		return fmt.Errorf("манифест: %w", err)
	}
	return errors.Join(syncDir(dir), syncDir(filepath.Dir(dir)))
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return fmt.Errorf("манифест: %w", err)
	}
	if err := errors.Join(d.Sync(), d.Close()); err != nil {
		return fmt.Errorf("манифест: %w", err)
	}
	return nil
}

// rename never writes over a file: errTaken when the new name is there.
func rename(from, to string) error {
	if err := os.MkdirAll(filepath.Dir(to), 0o700); err != nil {
		return fmt.Errorf("перенос: %w", err)
	}
	err := renameNew(from, to)
	if errors.Is(err, unix.EXDEV) {
		// The folders of the agents are bind mounts of one disk: the kernel renames only within a mount.
		list, readErr := mounts.Read("/proc/self/mountinfo")
		if readErr != nil {
			return fmt.Errorf("перенос %s: %v: %w", from, err, readErr) // не EXDEV: иначе причину не увидит никто
		}
		if viaFrom, viaTo, ok := mounts.Common(list, from, to); ok {
			err = renameNew(viaFrom, viaTo)
		}
	}
	if errors.Is(err, unix.EEXIST) {
		return fmt.Errorf("%w: %s", errTaken, to)
	}
	if err != nil {
		return fmt.Errorf("перенос %s: %w", from, err)
	}
	return nil
}

func renameNew(from, to string) error {
	return unix.Renameat2(unix.AT_FDCWD, from, unix.AT_FDCWD, to, unix.RENAME_NOREPLACE)
}

// lockTrash keeps the daemon and `transcript-rotate -restore` out of each other's renames.
func (a *Act) lockTrash(ctx context.Context) (unlock func(), err error) {
	if err := os.MkdirAll(a.Dir, 0o700); err != nil {
		return nil, fmt.Errorf("корзина: %w", err)
	}
	f, err := os.OpenFile(filepath.Join(a.Dir, "trash.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("корзина: %w", err)
	}
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return func() { _ = f.Close() }, nil // closing the descriptor drops the lock in any case
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EINTR) {
			return nil, errors.Join(fmt.Errorf("замок корзины: %w", err), f.Close())
		}
		select {
		case <-ctx.Done():
			return nil, errors.Join(fmt.Errorf("замок корзины: %w", ctx.Err()), f.Close())
		case <-time.After(lockPoll):
		}
	}
}

// move renames the held files of a session into a new folder of the trash. On a failure, or when somebody opened one
// of them meanwhile, the files go back; reason says why the session stays.
func (a *Act) move(ctx context.Context, u *unit, leases []*lease, sums []Stored, now time.Time, out *Result) (reason string, err error) {
	for _, l := range leases {
		if _, err := a.inTrash(a.trashDir(), l.path); err != nil {
			return stayError, err
		}
		if !l.held() {
			return stayOpen, nil
		}
	}
	if a.DryRun {
		return "", nil
	}
	unlock, err := a.lockTrash(ctx)
	if err != nil {
		return stayError, err
	}
	defer unlock()
	dir, err := a.newEntry(now)
	if err != nil {
		return stayError, err
	}
	m := &manifest{Version: manifestVersion, Unit: u.path, Session: u.session(), Moved: now, Way: wayTrash, Files: sums}
	a.at("mkdir")
	if err := writeManifest(dir, m); err != nil {
		return stayError, errors.Join(err, a.clean(dir))
	}
	a.at("manifest")
	changed, reason, err := a.renameAll(dir, leases)
	if reason == "" {
		m.Done, m.Changed = true, changed
		if err = writeManifest(dir, m); err == nil {
			a.at("done")
			return "", nil
		}
		reason = stayError
	}
	_, backErr := a.back(dir, m, wayBack, out)
	return reason, errors.Join(err, backErr)
}

// renameAll gives the times of the files after the last rename. They are asked before the leases are looked at: a file
// changed later has another time.
func (a *Act) renameAll(dir string, leases []*lease) (changed []int64, reason string, err error) {
	for _, l := range leases {
		to, err := a.inTrash(dir, l.path)
		if err != nil {
			return nil, stayError, err
		}
		if err := rename(l.path, to); errors.Is(err, unix.EXDEV) {
			return nil, stayCrossDev, nil
		} else if err != nil {
			return nil, stayError, err
		}
		a.at("rename")
		if !l.at(to) { // another file was put at the path after the check
			return nil, stayChanged, nil
		}
	}
	changed = changeTimes(leases)
	for _, l := range leases {
		if !l.whole() {
			return nil, stayOpen, nil
		}
	}
	return changed, "", nil
}

func (a *Act) newEntry(now time.Time) (string, error) {
	if err := os.MkdirAll(a.trashDir(), 0o700); err != nil {
		return "", fmt.Errorf("корзина: %w", err)
	}
	for at := now.UTC(); ; at = at.Add(time.Nanosecond) {
		dir := filepath.Join(a.trashDir(), at.Format(entryLayout))
		err := os.Mkdir(dir, 0o700)
		if err == nil {
			return dir, nil
		}
		if !errors.Is(err, fs.ErrExist) {
			return "", fmt.Errorf("корзина: %w", err)
		}
	}
}

// trashTimes is changeTimes of files that nobody holds yet: enough to tell whether they would be read.
func (a *Act) trashTimes(dir string, files []Stored) []int64 {
	times := make([]int64, 0, len(files))
	for _, f := range files {
		place, err := a.inTrash(dir, f.Path)
		if err != nil { //nolint:silent-error-handling // время неизвестно: файлы перечитываются целиком
			return nil
		}
		st, err := os.Lstat(place)
		if err != nil { //nolint:silent-error-handling // время неизвестно: файлы перечитываются целиком
			return nil
		}
		times = append(times, changeTime(st))
	}
	return times
}

// left gives the files of the manifest that are still in the trash.
func (a *Act) left(dir string, m *manifest) ([]Stored, error) {
	var left []Stored
	for _, f := range m.Files {
		place, err := a.inTrash(dir, f.Path)
		if err != nil {
			return nil, err
		}
		_, err = os.Lstat(place)
		if err == nil {
			left = append(left, f)
		} else if !errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("корзина: %w", err)
		}
	}
	return left, nil
}

// back takes what the entry still holds to its places and gives their paths. The manifest names the way first, so a cut
// return is finished by the next pass. Where a path is taken the file stays in the trash and is treated from then on as
// any other there.
func (a *Act) back(dir string, m *manifest, way string, out *Result) ([]string, error) {
	var errs []error
	if m.Way != way || m.Done {
		m.Way, m.Done = way, false
		errs = append(errs, writeManifest(dir, m)) // a move that failed goes back even so
	}
	a.at("way")
	left, err := a.left(dir, m)
	if err != nil {
		return nil, errors.Join(append(errs, err)...)
	}
	var paths []string
	for _, f := range left {
		if err := a.put(dir, f.Path, way); errors.Is(err, errTaken) {
			out.Errors = append(out.Errors, fmt.Sprintf("файл остался в корзине %s: %v", dir, err))
		} else if err != nil {
			errs = append(errs, err)
		} else {
			paths = append(paths, f.Path)
		}
		a.at("back")
	}
	if err := errors.Join(errs...); err != nil {
		return paths, err // the manifest is not Done: the next pass tries again
	}
	m.Done = true
	if err := writeManifest(dir, m); err != nil {
		return paths, err
	}
	return paths, a.clean(dir)
}

func (a *Act) put(dir, path, way string) error {
	from, err := a.inTrash(dir, path)
	if err != nil {
		return err
	}
	if way == wayRestore {
		now := time.Now()
		if err := os.Chtimes(from, now, now); err != nil {
			return fmt.Errorf("возврат: %w", err)
		}
	}
	return rename(from, path)
}

// clean removes the folder of the trash when no file of a session is left in it. It removes empty folders, the
// manifest and nothing else: a file that is not ours keeps the folder.
func (a *Act) clean(dir string) error {
	if err := removeEmpty(dir); err != nil {
		return err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("корзина: %w", err)
	}
	for _, e := range entries {
		if e.Name() != manifestName && e.Name() != manifestTmp {
			return nil
		}
	}
	for _, name := range []string{manifestTmp, manifestName, ""} {
		if err := os.Remove(filepath.Join(dir, name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("корзина: %w", err)
		}
	}
	return nil
}

// removeEmpty removes the folders below dir that hold nothing.
func removeEmpty(dir string) error {
	var dirs []string
	err := filepath.WalkDir(dir, func(path string, e fs.DirEntry, err error) error {
		if err == nil && e.IsDir() && path != dir {
			dirs = append(dirs, path)
		}
		return err
	})
	if err != nil {
		return fmt.Errorf("корзина: %w", err)
	}
	for _, d := range slices.Backward(dirs) {
		if err := os.Remove(d); err != nil && !errors.Is(err, unix.ENOTEMPTY) && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("корзина: %w", err)
		}
	}
	return nil
}

// recover settles what a stop of the process cut. A failure with one entry goes to the report; an error is that of the
// trash itself or of its lock.
func (a *Act) recover(ctx context.Context, out *Result) error {
	dirs, err := a.entries()
	if err != nil || len(dirs) == 0 {
		return err
	}
	if !a.DryRun {
		unlock, err := a.lockTrash(ctx)
		if err != nil {
			return err
		}
		defer unlock()
	}
	for _, dir := range dirs {
		if err := a.settle(dir, out); err != nil {
			out.addError(dir, err)
		}
	}
	return nil
}

func (a *Act) settle(dir string, out *Result) error {
	m, err := a.readManifest(dir)
	if err != nil {
		if !a.DryRun && a.bare(dir) {
			return a.clean(dir) // the process stopped before the manifest was written: nothing has been moved
		}
		out.Act.Damaged++
		out.Errors = append(out.Errors, "корзина не тронута: "+err.Error())
		return nil
	}
	if m.Done {
		return nil
	}
	left, err := a.left(dir, m)
	if err != nil {
		return err
	}
	if a.DryRun {
		out.Moves = append(out.Moves, fmt.Sprintf("settle way=%s files=%d of %d in trash path=%q", m.Way, len(left), len(m.Files), m.Unit))
		return nil
	}
	if m.Way == wayTrash && len(left) == len(m.Files) {
		m.Done = true
		return writeManifest(dir, m)
	}
	way := m.Way
	if way == wayTrash {
		way = wayBack
	}
	out.Moves = append(out.Moves, fmt.Sprintf("%s files=%d path=%q", way, len(left), m.Unit))
	missing := a.missing(dir, m)
	_, err = a.back(dir, m, way, out)
	return errors.Join(err, missing)
}

// bare reports whether the folder holds nothing but a manifest whose writing was cut.
func (a *Act) bare(dir string) bool {
	entries, err := os.ReadDir(dir)
	return err == nil && !slices.ContainsFunc(entries, func(e fs.DirEntry) bool { return e.Name() != manifestTmp })
}

// sweep deletes one entry of the trash whose time has come: all its files or none. Every file that is left must be held
// by nobody and equal both the manifest and the list that tl assembles from the database. When one differs, the whole
// entry goes back to its place; when one is open, the entry waits. A deletion that was cut goes on with what is left.
// Only an error of the lock or a stop ends the pass.
func (p *pass) sweep(ctx context.Context, dir string, age time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	a := &p.h.Act
	m, err := a.readManifest(dir)
	if errors.Is(err, errDamaged) {
		return nil // recover has reported and counted it
	}
	if err != nil || !m.Done || p.h.Now().Sub(m.Moved) < age {
		return err
	}
	left, err := a.left(dir, m)
	if err != nil {
		p.keep(dir, len(m.Files), err)
		return nil
	}
	if p.spent() && !sameTimes(m.Changed, a.trashTimes(dir, left)) {
		return nil // it would be read: the next pass does it
	}
	stored, err := a.List(ctx, m.Unit)
	if err == nil && len(stored) == 0 {
		err = errors.New("the list of the database is empty")
	}
	if err != nil {
		p.keep(dir, len(left), err)
		return ctx.Err()
	}
	if !a.DryRun {
		unlock, err := a.lockTrash(ctx)
		if err != nil {
			return err
		}
		defer unlock()
	}
	p.sweepLocked(dir, stored)
	return nil
}

// keep reports an entry that stays in the trash beyond its time.
func (p *pass) keep(dir string, files int, why error) {
	p.out.Act.Kept += files
	p.out.addError(dir, fmt.Errorf("запись остаётся в корзине: %w", why))
}

func (p *pass) sweepLocked(dir string, stored []Stored) {
	a := &p.h.Act
	m, err := a.readManifest(dir) // again: `-restore` may have taken the entry meanwhile
	if errors.Is(err, fs.ErrNotExist) {
		return
	}
	if err != nil {
		p.out.addError(dir, err)
		return
	}
	if !m.Done { // `-restore` was cut while the list was read: the next pass finishes it
		return
	}
	left, err := a.left(dir, m)
	if err != nil {
		p.keep(dir, len(m.Files), err)
		return
	}
	leases, err := a.holdEntry(dir, left)
	defer func() {
		if err := releaseAll(leases); err != nil {
			p.out.addError(dir, err)
		}
	}()
	if err != nil {
		p.keep(dir, len(left), err)
		return
	}
	same, err := p.same(left, leases, stored, m)
	switch {
	case err != nil:
		p.keep(dir, len(left), err)
	case same:
		p.deleteEntry(dir, left, leases)
	default:
		p.returnEntry(dir, m, left)
	}
}

func (a *Act) holdEntry(dir string, left []Stored) (leases []*lease, err error) {
	for _, f := range left {
		place, err := a.inTrash(dir, f.Path)
		if err != nil {
			return leases, err
		}
		l, err := takeLease(place)
		if err != nil {
			return leases, fmt.Errorf("%s: %w", f.Path, err)
		}
		leases = append(leases, l)
	}
	return leases, nil
}

// same reports whether the held files are those of the manifest and of the list of the database. An entry that is whole
// and unchanged since the move is not read: its sums were compared then.
func (p *pass) same(left []Stored, leases []*lease, stored []Stored, m *manifest) (bool, error) {
	for i, f := range left {
		if leases[i].id.Size != f.Size || !slices.Contains(stored, f) {
			return false, nil
		}
	}
	if sameTimes(m.Changed, changeTimes(leases)) {
		return true, nil
	}
	for i, f := range left {
		p.bytesRead += f.Size
		sum, err := p.h.Act.sum(leases[i], leases)
		if err != nil {
			return false, fmt.Errorf("%s: %w", f.Path, err)
		}
		if sum != f.SHA256 {
			return false, nil
		}
	}
	return true, nil
}

// deleteEntry deletes checked files. All are looked at before the first goes, and each once more before it goes.
func (p *pass) deleteEntry(dir string, left []Stored, leases []*lease) {
	a := &p.h.Act
	a.at("checked")
	for i, l := range leases {
		if !l.held() {
			p.keep(dir, len(left), fmt.Errorf("%s: %w", left[i].Path, errHeld))
			return
		}
	}
	for i, l := range leases {
		if !a.DryRun {
			err := errHeld
			if l.held() {
				err = os.Remove(l.path)
			}
			if err != nil {
				p.keep(dir, len(left)-i, fmt.Errorf("удаление %s: %w", left[i].Path, err))
				return
			}
		}
		p.out.Act.Deleted++
		p.out.Act.DeletedBytes += left[i].Size
		p.out.Moves = append(p.out.Moves, fmt.Sprintf("delete bytes=%d path=%q", left[i].Size, left[i].Path))
		a.at("sweep")
	}
	if a.DryRun {
		return
	}
	if err := a.clean(dir); err != nil {
		p.out.addError(dir, err)
	}
}

// returnEntry takes an entry that differs from the database back to its place.
func (p *pass) returnEntry(dir string, m *manifest, left []Stored) {
	a := &p.h.Act
	p.out.Moves = append(p.out.Moves, fmt.Sprintf("return files=%d path=%q", len(left), m.Unit))
	missing := a.missing(dir, m)
	if a.DryRun {
		p.out.Act.Returned += len(left)
		return
	}
	paths, err := a.back(dir, m, wayBack, &p.out)
	p.out.Act.Returned += len(paths)
	if n := len(left) - len(paths); n > 0 || err != nil {
		p.keep(dir, n, errors.Join(errors.New("файлы не совпали с базой, вернулись не все"), err))
	}
	if missing != nil {
		p.out.addError(dir, missing)
	}
}

// missing names the files of an entry that have been deleted from it, nil when there are none. A cut return has files
// at their places already: those are not missing.
func (a *Act) missing(dir string, m *manifest) error {
	var paths []string
	for _, f := range m.Files {
		place, err := a.inTrash(dir, f.Path)
		if err != nil {
			return err
		}
		if _, err := os.Lstat(place); !errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if _, err := os.Lstat(f.Path); (m.Way == wayTrash && m.Done) || errors.Is(err, fs.ErrNotExist) {
			paths = append(paths, f.Path)
		}
	}
	if len(paths) == 0 {
		return nil
	}
	return fmt.Errorf("из корзины уже удалены, в базе они есть: %s; достать: tl restore %s --to <папка>", strings.Join(paths, ", "), m.Unit)
}

// count fills the state of the trash after the pass.
func (a *Act) count(out *Result) {
	if a.Dir == "" {
		return
	}
	dirs, err := a.entries()
	if err != nil {
		out.Errors = append(out.Errors, err.Error())
		return
	}
	for _, dir := range dirs {
		m, err := a.readManifest(dir)
		if errors.Is(err, errDamaged) {
			continue // recover has reported and counted it
		}
		if err != nil {
			out.Errors = append(out.Errors, err.Error())
			continue
		}
		left, err := a.left(dir, m)
		if err != nil {
			out.Errors = append(out.Errors, err.Error())
			continue
		}
		if len(left) == 0 {
			continue
		}
		out.Act.Trash++
		for _, f := range left {
			out.Act.TrashBytes += f.Size
		}
	}
}

// Restore takes a session out of the trash: which is its id, the path of one of its files or its folder in the trash.
// When a path is taken nothing changes. It gives the paths put back; when a deletion that was cut has left only some
// files, they go back too, and the error names the others.
func (a *Act) Restore(ctx context.Context, which string) ([]string, error) {
	unlock, err := a.lockTrash(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	dir, m, left, err := a.find(which)
	if err != nil {
		return nil, err
	}
	for _, f := range left {
		if _, err := os.Lstat(f.Path); err == nil {
			return nil, fmt.Errorf("%w: %s; ничего не изменено, файлы в %s", errTaken, f.Path, dir)
		} else if !errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("возврат: %w", err)
		}
	}
	missing := a.missing(dir, m)
	var out Result
	paths, err := a.back(dir, m, wayRestore, &out)
	errs := []error{err, missing}
	for _, e := range out.Errors {
		errs = append(errs, errors.New(e))
	}
	return paths, errors.Join(errs...)
}

func (a *Act) find(which string) (dir string, m *manifest, left []Stored, err error) {
	dirs, err := a.entries()
	if err != nil {
		return "", nil, nil, err
	}
	var found, damaged []string
	for _, d := range dirs {
		man, err := a.readManifest(d)
		if err != nil {
			damaged = append(damaged, err.Error())
			continue
		}
		named := which == d || strings.EqualFold(which, man.Session) || slices.ContainsFunc(man.Files, func(f Stored) bool { return f.Path == which })
		if !named {
			continue
		}
		files, err := a.left(d, man)
		if err != nil {
			return "", nil, nil, err
		}
		if len(files) > 0 {
			found = append(found, d)
			dir, m, left = d, man, files
		}
	}
	switch {
	case len(found) > 1:
		return "", nil, nil, fmt.Errorf("в корзине несколько записей %s, назови папку: %s", which, strings.Join(found, " "))
	case len(found) == 1:
		return dir, m, left, nil
	case len(damaged) > 0:
		return "", nil, nil, fmt.Errorf("в корзине нет %s; непрочитанные записи: %s", which, strings.Join(damaged, "; "))
	}
	return "", nil, nil, fmt.Errorf("в корзине нет %s", which)
}
