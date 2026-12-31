package transcriptrotate

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/aiseeq/akit/v2/transcriptdb"
)

// maxUnits — sessions moved in one pass: an unchanged session is moved without a reading, so the read budget does not
// hold it, while the list of the database costs about half a second each.
const maxUnits = 500

// unlistedWait — a session with a file that the database does not hold as it is on disk is not read again sooner.
const unlistedWait = 24 * time.Hour

const idLen = 36 // of a session id

// Act is what the mode act needs besides the hooks of log. Every path is required.
type Act struct {
	Home        string // files outside it are not touched
	Dir         string // holds trash/ and the lock of the trash
	LoaderState string // state.json of tlfeed
	BackupStart string // last-ok-start of home-backup
	DryRun      bool   // report only: no file, state or trash entry is changed

	// List is `tl restore SESSION --list` for the path of a transcript; an error means the list is unknown.
	List func(ctx context.Context, path string) ([]Stored, error)
	// Threads gives the sessions in the databases of the Codex account with this CODEX_HOME, DeleteThread is `codex delete`.
	Threads      func(ctx context.Context, home string) ([]Thread, error)
	DeleteThread func(ctx context.Context, home, id string) error

	step     func(string) // tests end the pass here as a kill would
	maxMoves int          // tests: maxUnits smaller than in production; 0 — maxUnits
}

func (a *Act) validate() error {
	if a.Home == "" || a.Dir == "" || a.LoaderState == "" || a.BackupStart == "" || a.List == nil || a.Threads == nil || a.DeleteThread == nil {
		return errors.New("transcript_rotate: mode act without one of its paths, the list of the database or the databases of Codex")
	}
	return nil
}

// moveLimit — sessions moved in one pass.
func (a *Act) moveLimit() int { return cmp.Or(a.maxMoves, maxUnits) }

func (a *Act) at(step string) {
	if a.step != nil {
		a.step(step)
	}
}

// Reasons why a session stays, as the report counts them.
const (
	stayGone      = "gone"      // the transcript is not on disk, only files beside it
	stayStrange   = "strange"   // a link or another thing that is not a plain file among its files
	stayYoung     = "young"     // a file changed less than age ago
	stayUnchecked = "unchecked" // a transcript without a fresh match with the database
	stayLive      = "live"      // the session is in the registry and its process runs
	stayWorker    = "worker"    // the task of the worker is not finished
	stayUnpruned  = "unpruned"  // the task of the worker has no mark pruned: it can be continued
	stayForeign   = "foreign"   // a Codex rollout outside the folder of its worker task
	stayOpen      = "open"      // somebody has a file open
	stayBackup    = "backup"    // no backup of the database made after the check
	stayList      = "list"      // a file that the database does not list, or lists with another sum
	stayChanged   = "changed"   // the files changed during the check
	stayBudget    = "budget"    // the pass has read enough
	stayLimit     = "limit"     // the pass has moved enough sessions, or -n has ended it
	stayCrossDev  = "crossdev"  // the trash is on another file system, or no one mount shows both
	stayError     = "error"     // a failure with this session alone, see the errors
)

// ActSummary counts sessions, in Files and Bytes files.
type ActSummary struct {
	Units        int            // sessions with an old file on disk
	Verified     int            // all files equal the list of the database; now they wait for a backup
	Moved        int            // sessions moved to the trash
	MovedFiles   int            //
	MovedBytes   int64          //
	Deleted      int            // files deleted from the trash
	DeletedBytes int64          //
	Returned     int            // files taken back from the trash to their place
	Forgotten    int            // Codex sessions without a file deleted from the databases of their account
	Kept         int            // files left in the trash beyond their time: the place is taken, the file is open or the check failed
	Trash        int            // sessions in the trash after the pass
	TrashBytes   int64          //
	Damaged      int            // folders of the trash without a sound manifest: not touched, see the errors
	Stays        map[string]int // sessions left in place, by reason
	Backup       time.Time      // the moment the last backup surely covers
	Stop         string         // why the pass removed nothing more
}

func (s ActSummary) String() string {
	stays := make([]string, 0, len(s.Stays))
	for _, reason := range slices.Sorted(maps.Keys(s.Stays)) {
		stays = append(stays, fmt.Sprintf(" stay_%s=%d", reason, s.Stays[reason]))
	}
	backup := "none"
	if !s.Backup.IsZero() {
		backup = s.Backup.Format(time.RFC3339)
	}
	return fmt.Sprintf("units=%d verified=%d moved=%d moved_files=%d moved_bytes=%d deleted=%d deleted_bytes=%d returned=%d forgotten=%d kept=%d trash=%d trash_bytes=%d damaged=%d backup=%s stop=%q%s",
		s.Units, s.Verified, s.Moved, s.MovedFiles, s.MovedBytes, s.Deleted, s.DeletedBytes, s.Returned, s.Forgotten, s.Kept, s.Trash, s.TrashBytes, s.Damaged, backup, s.Stop, strings.Join(stays, ""))
}

func (s *Result) stay(path, reason string) {
	if s.Act.Stays == nil {
		s.Act.Stays = map[string]int{}
	}
	s.Act.Stays[reason]++
	s.Stays = append(s.Stays, fmt.Sprintf("%s path=%q", reason, path))
}

// unitRecord — At: when all files of a session equalled the list of the database, Sum: what they were then.
// Failed: when an attempt last went wrong; such sessions go last, so one that always fails does not hold the others.
type unitRecord struct {
	At       time.Time `json:"at,omitzero"`
	Sum      string    `json:"sum,omitempty"`
	Changed  []int64   `json:"changed_ns,omitempty"` // changeTimes of the files then
	Failed   time.Time `json:"failed,omitzero"`
	Unlisted time.Time `json:"unlisted,omitzero"` // when a file was not in the list of the database, or had another sum there
}

// ready: a backup has been made since the check.
func (r unitRecord) ready(backup time.Time) bool { return !r.At.IsZero() && r.At.Before(backup) }

func (p *pass) setUnit(path string, r unitRecord) {
	if p.state.Units == nil {
		p.state.Units = map[string]unitRecord{}
	}
	p.state.Units[path] = r
	p.dirty = true
}

func (p *pass) failed(path string) {
	r := p.state.Units[path]
	r.Failed = p.h.Now()
	p.setUnit(path, r)
}

// unit is what moves as a whole: a Claude session with its subagents and tool results, or a Codex rollout, of a worker
// task (codex) or of a direct run (codex-ext).
type unit struct {
	path    string // the transcript
	kind    string // claude, codex or codex-ext
	project string // worker:<task> of a rollout
	files   []unitFile
}

type unitFile struct {
	path       string
	id         identity
	key        string // device and inode
	changed    int64  // changeTime
	transcript bool   // loaded by lines: needs a match record
}

func (u *unit) size() (n int64) {
	for i := range u.files {
		n += u.files[i].id.Size
	}
	return n
}

// session is the id of the transcript: the name of a Claude transcript, the end of the name of a rollout.
func (u *unit) session() string {
	name := strings.TrimSuffix(filepath.Base(u.path), ".jsonl")
	if u.kind != "claude" && len(name) > idLen {
		name = name[len(name)-idLen:]
	}
	return name
}

// rotate is the part of a pass that moves and deletes: the trash, then the sessions ready to move, then the check of
// the others, then the databases of Codex. An error of the registry or of the list of the database ends it, a failure of one trash entry does not.
func (p *pass) rotate(ctx context.Context, files []transcriptdb.File, trashAge time.Duration) error {
	if err := transcriptdb.CheckComplete(p.h.Act.LoaderState, p.h.Now()); err != nil {
		p.out.Act.Stop = "загрузчик: " + err.Error()
		return nil
	}
	backup, err := backupMoment(p.h.Act.BackupStart, p.h.Now())
	if err != nil {
		p.out.Errors = append(p.out.Errors, err.Error()) // without a backup nothing moves; the trash is past that check
	}
	p.out.Act.Backup = backup
	if err := p.dropUnits(); err != nil {
		return err
	}
	trash, err := p.h.Act.entries()
	if err != nil {
		return err
	}
	units := p.units(files)
	p.out.Act.Units = len(units)
	for _, dir := range trash {
		if err := p.sweep(ctx, dir, trashAge); err != nil {
			p.out.Act.Stop = err.Error()
			return err
		}
	}
	// What failed before this pass goes after all the rest, the longest ago first.
	var ready, rest []string
	for _, path := range slices.Sorted(maps.Keys(units)) {
		if p.state.Units[path].ready(backup) {
			ready = append(ready, path)
		} else {
			rest = append(rest, path)
		}
	}
	for _, path := range slices.Concat(p.turn(ready, false), p.turn(rest, false), p.turn(ready, true), p.turn(rest, true)) {
		if err = p.visitUnit(ctx, units[path], backup); err != nil {
			err = p.stop(path, err)
			break
		}
	}
	if ctx.Err() != nil {
		return err
	}
	return errors.Join(err, p.forgetThreads(ctx)) // a session that fails in every pass does not hold the databases of Codex
}

func (p *pass) stop(path string, err error) error {
	p.failed(path)
	p.out.Act.Stop = err.Error()
	return fmt.Errorf("%s: %w", path, err)
}

func (p *pass) turn(paths []string, failed bool) []string {
	var out []string
	for _, path := range paths {
		if !p.state.Units[path].Failed.IsZero() == failed {
			out = append(out, path)
		}
	}
	slices.SortStableFunc(out, func(a, b string) int { return p.state.Units[a].Failed.Compare(p.state.Units[b].Failed) })
	return out
}

// dropUnits forgets the records of sessions that are no longer on disk.
func (p *pass) dropUnits() error {
	for path := range p.state.Units {
		_, err := os.Lstat(path)
		if errors.Is(err, fs.ErrNotExist) {
			delete(p.state.Units, path)
			p.dirty = true
		} else if err != nil {
			return fmt.Errorf("checked session: %w", err)
		}
	}
	return nil
}

// units groups the old files of the database list by session.
func (p *pass) units(files []transcriptdb.File) map[string]*unit {
	units := map[string]*unit{}
	for i := range files {
		f := &files[i]
		if !sessionPathID(*f).valid {
			continue
		}
		if _, err := os.Lstat(f.Path); errors.Is(err, fs.ErrNotExist) {
			continue // as most rows of the database
		} else if err != nil {
			p.out.addError(f.Path, err)
			continue
		}
		u := &unit{path: f.Path, kind: f.Kind, project: f.Project}
		if f.Kind == "sub" {
			u.path, u.kind = filepath.Dir(filepath.Dir(f.Path))+".jsonl", "claude"
		}
		if units[u.path] == nil {
			units[u.path] = u
		}
	}
	return units
}

// visitUnit moves one session or counts the reason it stays; an error ends the removal.
func (p *pass) visitUnit(ctx context.Context, u *unit, backup time.Time) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	reason, err := p.unready(u, backup)
	if err == nil && reason == "" {
		reason, err = p.moveUnit(ctx, u, backup)
	}
	if err != nil {
		return err
	}
	if reason != "" {
		p.out.stay(u.path, reason)
	}
	return p.flush(false)
}

// unready is the cheap part of the check: it reads no content.
func (p *pass) unready(u *unit, backup time.Time) (string, error) {
	files, reason, err := p.h.Act.list(u)
	if err != nil {
		p.out.addError(u.path, err)
		return stayError, nil
	}
	if reason != "" {
		return reason, nil
	}
	u.files = files
	if reason, err := p.taskHolds(u); err != nil || reason != "" {
		return reason, err
	}
	if reason := p.fileHolds(files); reason != "" {
		return reason, nil
	}
	if p.live[u.session()] {
		return stayLive, nil
	}
	record := p.state.Units[u.path]
	times := make([]int64, 0, len(files))
	for i := range files {
		times = append(times, files[i].changed)
	}
	switch {
	case p.now.Sub(record.Unlisted) < unlistedWait:
		return stayList, nil
	case !record.At.IsZero() && !record.ready(backup):
		return stayBackup, nil
	case record.ready(backup) && p.out.Act.Moved >= p.h.Act.moveLimit(), p.h.Limit > 0 && p.unitsRead >= p.h.Limit:
		return stayLimit, nil
	case p.spent() && !sameTimes(record.Changed, times):
		return stayBudget, nil
	}
	return "", nil
}

// fileHolds is the reason one of the files keeps its session: it is young, not compared yet or open.
func (p *pass) fileHolds(files []unitFile) string {
	for i := range files {
		f := &files[i]
		if p.now.Sub(time.Unix(0, f.id.MTime)) < p.age {
			return stayYoung
		}
		if checked := p.state.Files[f.path]; f.transcript && (!checked.Match || checked.Identity != f.id) {
			return stayUnchecked
		}
		if p.opened[f.key] {
			return stayOpen
		}
	}
	return ""
}

// taskHolds: a rollout goes only when its task is finished and shrunk by worker prune. Without the mark pruned
// `worker continue` and the count of its price read every rollout there is and do not notice one missing.
func (p *pass) taskHolds(u *unit) (string, error) {
	if u.kind != "codex" {
		return "", nil
	}
	task := strings.TrimPrefix(u.project, "worker:")
	root := p.h.WorkerState
	if root == "" || task == "" || task == u.project || filepath.Base(task) != task || !strings.HasPrefix(u.path, filepath.Join(root, task)+string(filepath.Separator)) {
		return stayForeign, nil
	}
	if !workerDone(root, u.project) {
		return stayWorker, nil
	}
	st, err := os.Lstat(filepath.Join(root, task, "pruned"))
	if errors.Is(err, fs.ErrNotExist) {
		return stayUnpruned, nil
	}
	if err != nil {
		return "", fmt.Errorf("mark of worker prune: %w", err)
	}
	if !st.Mode().IsRegular() {
		return stayUnpruned, nil
	}
	return "", nil
}

// list gives the files of a session that the database should hold, the transcript last. Other files of its folder
// (title, model-calls, session-memory) are not in the database: they are not listed, do not move and do not hinder.
func (a *Act) list(u *unit) (files []unitFile, reason string, err error) {
	add := func(path string, transcript bool) error {
		st, err := os.Lstat(path)
		if err != nil {
			return fmt.Errorf("file of the session: %w", err)
		}
		if !st.Mode().IsRegular() {
			reason = stayStrange
			return nil
		}
		files = append(files, unitFile{path: path, id: fileIdentity(st), key: fileInodeKey(st), changed: changeTime(st), transcript: transcript})
		return nil
	}
	if _, err := os.Lstat(u.path); errors.Is(err, fs.ErrNotExist) {
		return nil, stayGone, nil
	}
	if u.kind == "claude" {
		dir := strings.TrimSuffix(u.path, ".jsonl")
		plain, err := plainDirs(dir, filepath.Join(dir, "subagents"), filepath.Join(dir, "tool-results"))
		if err != nil {
			return nil, "", err
		}
		if !plain {
			return nil, stayStrange, nil
		}
		if err := listBeside(dir, add); err != nil {
			return nil, "", err
		}
	}
	if err := add(u.path, true); err != nil {
		return nil, "", err
	}
	if reason != "" {
		return nil, reason, nil
	}
	return files, "", nil
}

// plainDirs reports whether each path is a folder itself, not a link to one, or is missing.
func plainDirs(paths ...string) (bool, error) {
	for _, path := range paths {
		st, err := os.Lstat(path)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return false, fmt.Errorf("folder of the session: %w", err)
		}
		if !st.IsDir() {
			return false, nil
		}
	}
	return true, nil
}

func listBeside(dir string, add func(string, bool) error) error {
	subs, err := os.ReadDir(filepath.Join(dir, "subagents"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("subagents: %w", err)
	}
	for _, e := range subs {
		transcript := strings.HasSuffix(e.Name(), ".jsonl")
		if !strings.HasPrefix(e.Name(), "agent-") || !transcript && !strings.HasSuffix(e.Name(), ".meta.json") {
			continue
		}
		if err := add(filepath.Join(dir, "subagents", e.Name()), transcript); err != nil {
			return err
		}
	}
	err = filepath.WalkDir(filepath.Join(dir, "tool-results"), func(path string, e fs.DirEntry, err error) error {
		if err != nil || e.IsDir() {
			return err
		}
		return add(path, false)
	})
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("tool results: %w", err)
	}
	return nil
}

// moveUnit compares a session with the list of the database and, when a backup has been made since the first time they
// were equal, moves it to the trash. From the comparison to the last rename it holds leases: nobody else
// has the files open, and whoever opens one meanwhile waits and makes the move go back.
func (p *pass) moveUnit(ctx context.Context, u *unit, backup time.Time) (reason string, err error) {
	p.unitsRead++
	stored, err := p.h.Act.List(ctx, u.path)
	if err != nil {
		return "", err
	}
	if len(stored) == 0 {
		return "", errors.New("the list of the database is empty")
	}
	leases, reason, err := p.holdUnit(u)
	defer func() { err = errors.Join(err, releaseAll(leases)) }()
	if err != nil || reason != "" {
		return reason, err
	}
	changed := changeTimes(leases) // before the reading: a file changed during it has another time
	sums, reason := p.compare(u, leases, changed, stored)
	if reason == stayList {
		p.setUnit(u.path, unitRecord{Unlisted: p.h.Now()})
		return reason, nil
	}
	if reason != "" {
		p.failed(u.path)
		return reason, nil
	}
	if reason, err = p.changedSince(u); err != nil || reason != "" {
		return reason, err
	}
	sum, record := unitSum(sums), p.state.Units[u.path]
	if record.Sum != sum || !record.ready(backup) {
		p.setUnit(u.path, unitRecord{At: p.h.Now(), Sum: sum, Changed: changed})
		p.out.Act.Verified++
		return stayBackup, nil
	}
	reason, err = p.h.Act.move(ctx, u, leases, sums, p.h.Now(), &p.out)
	if err != nil {
		p.failed(u.path)
		p.out.addError(u.path, err)
		return reason, nil
	}
	if reason != "" {
		p.failed(u.path)
		return reason, nil
	}
	p.out.Act.Moved++
	p.out.Act.MovedFiles += len(u.files)
	p.out.Act.MovedBytes += u.size()
	p.out.Moves = append(p.out.Moves, fmt.Sprintf("move files=%d bytes=%d path=%q", len(u.files), u.size(), u.path))
	return "", nil
}

func (p *pass) holdUnit(u *unit) (leases []*lease, reason string, err error) {
	for i := range u.files {
		f := &u.files[i]
		l, err := takeLease(f.path)
		if errors.Is(err, errHeld) {
			p.failed(u.path)
			return leases, stayOpen, nil
		}
		if errors.Is(err, fs.ErrNotExist) {
			return leases, stayChanged, nil
		}
		if err != nil {
			p.failed(u.path)
			p.out.addError(f.path, err)
			return leases, stayError, nil
		}
		leases = append(leases, l)
		if l.id != f.id || l.key != f.key {
			return leases, stayChanged, nil
		}
	}
	return leases, "", nil
}

func releaseAll(leases []*lease) error {
	var errs []error
	for _, l := range leases {
		errs = append(errs, l.release())
	}
	return errors.Join(errs...)
}

// sum reads one of the held files. It gives errHeld as soon as somebody waits for any of them: they are then let go.
func (a *Act) sum(l *lease, all []*lease) (string, error) {
	return l.sum(func() error {
		a.at("read")
		if slices.ContainsFunc(all, func(l *lease) bool { return !l.whole() }) {
			return errHeld
		}
		return nil
	})
}

// known gives the sums of the held files without a reading: nothing has changed them since they were compared, and the
// database still lists the same content.
func (r unitRecord) known(leases []*lease, changed []int64, want map[string]Stored) ([]Stored, bool) {
	if !sameTimes(r.Changed, changed) {
		return nil, false
	}
	sums := make([]Stored, 0, len(leases))
	for _, l := range leases {
		sums = append(sums, want[l.path])
	}
	return sums, unitSum(sums) == r.Sum
}

// compare looks the held files up in the list of the database; it reads them unless their sums are known.
func (p *pass) compare(u *unit, leases []*lease, changed []int64, stored []Stored) (sums []Stored, reason string) {
	want := make(map[string]Stored, len(stored))
	for _, s := range stored {
		want[s.Path] = s
	}
	if known, ok := p.state.Units[u.path].known(leases, changed, want); ok {
		return known, ""
	}
	p.bytesRead += u.size()
	for _, l := range leases {
		sum, err := p.h.Act.sum(l, leases)
		if errors.Is(err, errHeld) {
			return nil, stayOpen
		}
		if err != nil {
			p.out.addError(l.path, err)
			return nil, stayError
		}
		have := Stored{Path: l.path, Size: l.id.Size, SHA256: sum}
		if want[l.path] != have {
			p.out.Errors = append(p.out.Errors, l.path+": в списке tl restore файла нет или сумма другая; сессия остаётся "+u.path)
			return nil, stayList
		}
		sums = append(sums, have)
	}
	return sums, ""
}

// changedSince repeats the checks that the reading may have outlived: the set of files, the registry, the task.
func (p *pass) changedSince(u *unit) (string, error) {
	files, reason, err := p.h.Act.list(u)
	if err != nil {
		p.out.addError(u.path, err)
		return stayError, nil
	}
	if reason != "" || !slices.Equal(files, u.files) {
		return stayChanged, nil
	}
	infos, err := p.h.Registry.List()
	if err != nil {
		return "", fmt.Errorf("session registry: %w", err)
	}
	if liveSessions(p.h.Registry, infos)[u.session()] {
		return stayLive, nil
	}
	return p.taskHolds(u)
}

// unitSum tells one content of a session from another.
func unitSum(files []Stored) string {
	h := sha256.New()
	for _, f := range files {
		fmt.Fprintf(h, "%q %d %s\n", f.Path, f.Size, f.SHA256)
	}
	return hex.EncodeToString(h.Sum(nil))
}
