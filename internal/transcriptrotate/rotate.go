// Package transcriptrotate checks closed transcript files against the bytes stored by tlfeed. In the mode log it
// never changes them. In the mode act it moves the sessions whose files all match into a trash folder and deletes them
// from there later (act.go, trash.go); at any doubt a file stays where it is.
package transcriptrotate

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/aiseeq/aguard/internal/cpuwatch"
	"github.com/aiseeq/aguard/internal/policy"
	"github.com/aiseeq/aguard/internal/procscan"
	"github.com/aiseeq/aguard/internal/statefile"
	"github.com/aiseeq/akit/v2/proc"
	"github.com/aiseeq/akit/v2/session"
	"github.com/aiseeq/akit/v2/transcriptdb"
)

// ReadBudget is what a pass reads from the disk; half of it goes to the comparison. At one pass an hour the comparison
// gets 48 GiB a day against about 11 GB of new transcripts, 21 GB at the peak. With 1 GiB the files of long sessions,
// freed all at once by a reboot (1254 of them), were still in the queue 34 hours later.
const ReadBudget int64 = 4 << 30
const StateSaveInterval = 30 * time.Second
const modeAct = "act"

type Config struct {
	Mode     string          `toml:"mode"`
	Age      policy.Duration `toml:"age"`
	Every    policy.Duration `toml:"every"`
	TrashAge policy.Duration `toml:"trash_age"`
}

func Default() Config {
	return Config{Mode: "log", Age: policy.Duration(168 * time.Hour), Every: policy.Duration(time.Hour),
		TrashAge: policy.Duration(7 * time.Hour)}
}

func (c Config) Validate() error {
	if c.Mode != "off" && c.Mode != "log" && c.Mode != modeAct {
		return fmt.Errorf("transcript_rotate.mode = %q: ожидается off, log или act", c.Mode)
	}
	if c.Age.D() <= 0 || c.Every.D() <= 0 || c.TrashAge.D() <= 0 {
		return errors.New("transcript_rotate.age, every и trash_age должны быть > 0")
	}
	return nil
}

type Database interface {
	Files(context.Context, string, map[string]string) ([]transcriptdb.File, error)
	OpenRaw(context.Context, transcriptdb.File) (io.ReadCloser, error)
}

type Registry interface {
	List() ([]session.Info, error)
	IsAlive(int, string) bool
}

type Hooks struct {
	Database    Database
	Registry    Registry
	Now         func() time.Time
	ProcRoot    string
	WorkerState string
	CodexDirs   []string // sessions folders of direct Codex runs; a codex-ext file elsewhere is not ours
	StatePath   string   // empty disables state reads and writes (used by -dry-run)
	Limit       int      // maximum number of files newly checked
	Budget      int64    // zero uses ReadBudget; injectable for tests
	Act         Act      // what the mode act needs; log takes the trash from it, to finish what was cut
}

type Summary struct {
	Candidates int   `json:"candidates"`
	Checked    int   `json:"checked"`
	Match      int   `json:"match"`
	Diff       int   `json:"diff"`
	Gone       int   `json:"gone"`
	Live       int   `json:"live"`
	Open       int   `json:"open"`
	Worker     int   `json:"worker"`
	Rollouts   int   `json:"rollouts"`
	Budget     int   `json:"budget"`
	Changed    int   `json:"changed"`
	Cached     int   `json:"cached"`
	Errors     int   `json:"errors"`
	Hidden     int   `json:"hidden"` // processes whose descriptors are not readable: files they hold are not seen as open
	Bytes      int64 `json:"bytes"`
}

func (s Summary) String() string {
	return fmt.Sprintf("candidates=%d checked=%d match=%d diff=%d gone=%d live=%d open=%d worker=%d rollouts=%d budget=%d changed=%d cached=%d errors=%d hidden=%d bytes=%d",
		s.Candidates, s.Checked, s.Match, s.Diff, s.Gone, s.Live, s.Open, s.Worker, s.Rollouts, s.Budget, s.Changed, s.Cached, s.Errors, s.Hidden, s.Bytes)
}

type Result struct {
	Summary Summary
	Total   Summary
	Diffs   []string
	Errors  []string
	Act     ActSummary // of the mode act; log fills Trash, TrashBytes and Damaged
	Moves   []string   // what was done to each file or session; of -dry-run — what would be
	Stays   []string   // act: the sessions left in place, with the reason
}

type identity struct {
	Size  int64  `json:"size"`
	MTime int64  `json:"mtime_ns"`
	Inode uint64 `json:"inode"`
}

type checkedFile struct {
	Identity      identity `json:"identity"`
	Match         bool     `json:"match"`
	WorkerRollout bool     `json:"worker_rollout,omitempty"`
}

// savedState holds one record per path still on disk; checked files that left the disk stay only in Past,
// so the state does not grow with the years.
type savedState struct {
	Files map[string]checkedFile `json:"files"`
	Past  Summary                `json:"past"`
	Units map[string]unitRecord  `json:"units,omitempty"` // of the mode act, by the path of the transcript
}

func Run(ctx context.Context, c Config, h Hooks) (out Result, err error) {
	if err := c.Validate(); err != nil {
		return out, err
	}
	if c.Mode == "off" {
		return out, nil
	}
	if h.Database == nil || h.Registry == nil {
		return out, errors.New("transcript_rotate: database and session registry required")
	}
	if h.Now == nil {
		h.Now = time.Now
	}
	now := h.Now()
	if err := h.settleTrash(ctx, c.Mode, &out); err != nil {
		return out, err
	}
	defer func() { h.Act.count(&out) }() // also when the database is down
	state, err := loadState(h.StatePath)
	if err != nil {
		return out, fmt.Errorf("transcript_rotate: state: %w", err)
	}
	dirty, err := state.dropStale()
	if err != nil {
		return out, fmt.Errorf("transcript_rotate: state: %w", err)
	}
	out.Total = totals(state) // The earlier results stand even when the database or the registry fails below.
	files, err := h.Database.Files(ctx, "kind IN ('claude','sub','codex','codex-ext') AND mtime < fromUnixTimestamp({before:Int64})",
		map[string]string{"before": strconv.FormatInt(now.Add(-c.Age.D()).Unix()+1, 10)})
	if err != nil {
		return out, fmt.Errorf("transcript_rotate: files: %w", err)
	}
	files = h.ours(files)
	infos, err := h.Registry.List()
	if err != nil {
		return out, fmt.Errorf("transcript_rotate: session registry: %w", err)
	}
	live := liveSessions(h.Registry, infos)
	opened, hidden, err := openedFiles(ctx, h.ProcRoot)
	if err != nil {
		return out, fmt.Errorf("transcript_rotate: open descriptors: %w", err)
	}
	if h.Budget <= 0 {
		h.Budget = ReadBudget
	}
	out.Summary.Hidden = hidden
	p := &pass{h: h, age: c.Age.D(), now: now, live: live, opened: opened, state: state, dirty: dirty, lastSave: time.Now(), out: out}
	if c.Mode == modeAct {
		err = p.act(ctx, files, c.TrashAge.D())
	} else {
		err = p.walk(ctx, files)
	}
	h.Act.at("state")
	err = errors.Join(err, p.flush(true))
	p.out.Total = totals(p.state)
	if h.StatePath == "" {
		p.out.Total = p.out.Summary
	}
	if err != nil {
		return p.out, fmt.Errorf("transcript_rotate: %w", err)
	}
	return p.out, nil
}

// direct reports that the file is a session of a direct Codex run: the kind codex-ext also has the logs of benchmarks.
func (h *Hooks) direct(path string) bool {
	return slices.ContainsFunc(h.CodexDirs, func(dir string) bool {
		return dir != "" && strings.HasPrefix(path, filepath.Clean(dir)+string(filepath.Separator))
	})
}

// ours leaves out the codex-ext files that are not sessions of direct runs.
func (h *Hooks) ours(files []transcriptdb.File) []transcriptdb.File {
	kept := files[:0]
	for i := range files {
		if files[i].Kind != transcriptdb.KindCodexExt || h.direct(files[i].Path) {
			kept = append(kept, files[i])
		}
	}
	return kept
}

// settleTrash goes before anything that may fail: what was cut is finished also while the database is down, and in the
// mode log too.
func (h *Hooks) settleTrash(ctx context.Context, mode string, out *Result) error {
	if mode == modeAct {
		if err := h.Act.validate(); err != nil {
			return err
		}
	}
	if h.Act.Dir == "" {
		return nil
	}
	if err := h.Act.recover(ctx, out); err != nil {
		return fmt.Errorf("transcript_rotate: trash: %w", err)
	}
	return nil
}

func liveSessions(reg Registry, infos []session.Info) map[string]bool {
	live := make(map[string]bool, len(infos))
	for i := range infos {
		if reg.IsAlive(infos[i].Pid, infos[i].ProcStart) {
			live[infos[i].SessionID] = true
		}
	}
	return live
}

// pass is one walk over the files of the database list.
type pass struct {
	h            Hooks
	age          time.Duration
	now          time.Time
	live, opened map[string]bool
	state        savedState
	dirty        bool
	lastSave     time.Time
	bytesRead    int64
	unitsRead    int
	out          Result
}

// act gives the comparison at most half of the budget: a long tail of unchecked files must not stop the removal.
func (p *pass) act(ctx context.Context, files []transcriptdb.File, trashAge time.Duration) error {
	budget := p.h.Budget
	p.h.Budget = budget / 2
	if err := p.walk(ctx, files); err != nil {
		return err
	}
	p.h.Budget = max(budget/2, budget-p.bytesRead)
	p.bytesRead = 0
	return p.rotate(ctx, files, trashAge)
}

// spent reports that the pass has read enough. What begins below the budget goes at any size: otherwise a session larger
// than what the others leave would wait forever.
func (p *pass) spent() bool { return p.bytesRead >= p.h.Budget }

func (p *pass) walk(ctx context.Context, files []transcriptdb.File) error {
	for i := range files {
		if p.h.Limit > 0 && p.out.Summary.Checked >= p.h.Limit {
			return nil
		}
		if err := p.visit(ctx, &files[i]); err != nil {
			return err
		}
	}
	return nil
}

// visit checks one file; an error ends the pass, a failure of this file alone goes to the report.
func (p *pass) visit(ctx context.Context, f *transcriptdb.File) error {
	session := sessionPathID(*f)
	if !session.valid {
		return nil
	}
	st, id, candidate, err := statCandidate(*f, p.now, p.age)
	if errors.Is(err, fs.ErrNotExist) {
		return nil // Old rows with no disk file are not candidates.
	}
	if err != nil {
		p.out.addError(f.Path, err)
		return nil
	}
	if !candidate {
		return nil
	}
	p.out.Summary.Candidates++
	if reason := p.deferred(f, session.id, fileInodeKey(st), id); reason != nil {
		*reason++
		return nil
	}
	p.bytesRead += id.Size
	match, outcome, err := checkOne(ctx, p.h.Database, *f, id)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		p.out.Summary.Gone++
		return nil
	case err != nil:
		p.out.addError(f.Path, err)
		if outcome == databaseUnavailable {
			return fmt.Errorf("database unavailable: %w", err)
		}
		return nil
	case outcome == changedDuringCheck:
		p.out.Summary.Changed++
		return nil
	}
	p.record(f, checkedFile{Identity: id, Match: match, WorkerRollout: f.Kind == "codex" && strings.HasPrefix(f.Project, "worker:")})
	return p.flush(false)
}

// deferred is the counter of the reason not to read the file in this pass; nil — read it.
func (p *pass) deferred(f *transcriptdb.File, session, inode string, id identity) *int {
	sum := &p.out.Summary
	previous, checked := p.state.Files[f.Path]
	switch {
	case p.opened[inode]:
		return &sum.Open
	case p.live[session]:
		return &sum.Live
	case checked && previous.Identity == id:
		return &sum.Cached
	case f.Kind == "codex" && !workerDone(p.h.WorkerState, f.Project):
		return &sum.Worker
	case p.spent():
		return &sum.Budget
	}
	return nil
}

func (p *pass) record(f *transcriptdb.File, result checkedFile) {
	p.state.Files[f.Path] = result
	p.dirty = true
	p.out.Summary.add(result)
	if !result.Match {
		p.out.Diffs = append(p.out.Diffs, f.Path)
	}
}

func (p *pass) flush(force bool) error {
	if p.h.StatePath == "" || p.h.Act.DryRun || !p.dirty || (!force && time.Since(p.lastSave) < StateSaveInterval) {
		return nil
	}
	if err := saveState(p.h.StatePath, p.state); err != nil {
		return err
	}
	p.dirty = false
	p.lastSave = time.Now()
	return nil
}

func (s *Result) addError(path string, err error) {
	s.Summary.Errors++
	s.Errors = append(s.Errors, fmt.Sprintf("%s: %v", path, err))
}

func loadState(path string) (savedState, error) {
	state := savedState{}
	if path != "" {
		b, err := os.ReadFile(path)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return state, fmt.Errorf("read: %w", err)
		}
		if err == nil {
			if err := json.Unmarshal(b, &state); err != nil {
				return state, fmt.Errorf("%s: %w", path, err)
			}
		}
	}
	if state.Files == nil {
		state.Files = map[string]checkedFile{}
	}
	return state, nil
}

// dropStale moves the results of files that left the disk to Past and forgets those of files changed since.
// It goes by the saved paths: a changed file is young again and the database list does not return it.
func (s *savedState) dropStale() (changed bool, err error) {
	for path, f := range s.Files {
		st, err := os.Lstat(path)
		gone := errors.Is(err, fs.ErrNotExist)
		if err != nil && !gone {
			return changed, fmt.Errorf("checked file: %w", err)
		}
		if gone {
			s.Past.add(f)
		} else if fileIdentity(st) == f.Identity {
			continue
		}
		delete(s.Files, path)
		changed = true
	}
	return changed, nil
}

func totals(state savedState) Summary {
	total := state.Past
	for _, f := range state.Files {
		total.add(f)
	}
	return total
}

func (s *Summary) add(f checkedFile) {
	s.Checked++
	if f.WorkerRollout {
		s.Rollouts++
	}
	if f.Match {
		s.Match++
		s.Bytes += f.Identity.Size
	} else {
		s.Diff++
	}
}

func saveState(path string, state savedState) error {
	_, err := statefile.SaveAtomic(path, func(w io.Writer) error { return json.NewEncoder(w).Encode(state) })
	if err != nil {
		return fmt.Errorf("save state: %w", err)
	}
	return nil
}

type sessionID struct {
	id    string
	valid bool
}

func sessionPathID(f transcriptdb.File) sessionID {
	if f.Kind == "claude" {
		if filepath.Ext(f.Path) != ".jsonl" {
			return sessionID{}
		}
		id := strings.TrimSuffix(filepath.Base(f.Path), ".jsonl")
		return sessionID{id: id, valid: isUUID(id)}
	}
	if f.Kind == "sub" {
		dir := filepath.Dir(f.Path)
		base := filepath.Base(f.Path)
		if filepath.Base(dir) != "subagents" || filepath.Ext(base) != ".jsonl" || !strings.HasPrefix(base, "agent-") || strings.TrimSuffix(strings.TrimPrefix(base, "agent-"), ".jsonl") == "" {
			return sessionID{}
		}
		id := filepath.Base(filepath.Dir(dir))
		return sessionID{id: id, valid: isUUID(id)}
	}
	return sessionID{valid: transcriptdb.IsCodexKind(f.Kind)}
}

func isUUID(id string) bool {
	if len(id) != 36 || id[8] != '-' || id[13] != '-' || id[18] != '-' || id[23] != '-' {
		return false
	}
	for i, r := range id {
		if i == 8 || i == 13 || i == 18 || i == 23 {
			continue
		}
		if !((r >= '0' && r <= '9') || (r >= 'a' && r <= 'f') || (r >= 'A' && r <= 'F')) {
			return false
		}
	}
	return true
}

func statCandidate(f transcriptdb.File, now time.Time, age time.Duration) (os.FileInfo, identity, bool, error) {
	st, err := os.Lstat(f.Path)
	if err != nil {
		return nil, identity{}, false, fmt.Errorf("candidate: %w", err)
	}
	if !st.Mode().IsRegular() || st.Mode()&os.ModeSymlink != 0 {
		return st, identity{}, false, nil
	}
	id := fileIdentity(st)
	if now.Sub(st.ModTime()) < age || st.Size() != int64(f.Size) || st.Size() != int64(f.Ingested) {
		return st, id, false, nil
	}
	return st, id, true, nil
}

func checkOne(ctx context.Context, db Database, f transcriptdb.File, id identity) (bool, checkOutcome, error) {
	disk, err := os.Open(f.Path)
	if err != nil {
		return false, checkError(err), fmt.Errorf("open: %w", err)
	}
	openedInfo, err := disk.Stat()
	if err != nil {
		return false, diskError, errors.Join(fmt.Errorf("stat opened file: %w", err), disk.Close())
	}
	if fileIdentity(openedInfo) != id {
		if err := disk.Close(); err != nil {
			return false, diskError, fmt.Errorf("close changed file: %w", err)
		}
		return false, changedDuringCheck, nil
	}
	diskHash := sha256.New()
	read, err := io.Copy(diskHash, io.LimitReader(disk, id.Size))
	closeErr := disk.Close()
	if err != nil || closeErr != nil {
		return false, diskError, fmt.Errorf("read: %w", errors.Join(err, closeErr))
	}
	if read != id.Size {
		return false, changedDuringCheck, nil
	}
	after, err := os.Lstat(f.Path)
	if err != nil {
		return false, checkError(err), fmt.Errorf("restat after disk read: %w", err)
	}
	if fileIdentity(after) != id {
		return false, changedDuringCheck, nil
	}
	raw, err := db.OpenRaw(ctx, f)
	if err != nil {
		return false, databaseError(err), err
	}
	dbHash := sha256.New()
	_, readErr := io.Copy(dbHash, raw)
	closeErr = raw.Close()
	if readErr != nil || closeErr != nil {
		err = errors.Join(readErr, closeErr)
		return false, databaseError(err), fmt.Errorf("database raw stream: %w", err)
	}
	after, err = os.Lstat(f.Path)
	if err != nil {
		return false, checkError(err), fmt.Errorf("restat after database read: %w", err)
	}
	if fileIdentity(after) != id {
		return false, changedDuringCheck, nil
	}
	return bytes.Equal(diskHash.Sum(nil), dbHash.Sum(nil)), checkedOK, nil
}

type checkOutcome int

const (
	checkedOK checkOutcome = iota
	changedDuringCheck
	databaseUnavailable
	fileError
	diskError
)

// databaseError tells a database that does not answer from a bad record of one file: IsSourceError is true for both.
func databaseError(err error) checkOutcome {
	if errors.Is(err, transcriptdb.ErrUnavailable) || !transcriptdb.IsSourceError(err) {
		return databaseUnavailable
	}
	return fileError
}

func checkError(err error) checkOutcome {
	if errors.Is(err, fs.ErrNotExist) {
		return fileError
	}
	return diskError
}

func fileIdentity(st os.FileInfo) identity {
	id := identity{Size: st.Size(), MTime: st.ModTime().UnixNano()}
	if s, ok := st.Sys().(*syscall.Stat_t); ok {
		id.Inode = s.Ino
	}
	return id
}

func fileInodeKey(st os.FileInfo) string {
	if s, ok := st.Sys().(*syscall.Stat_t); ok {
		return fmt.Sprintf("%d:%d", uint64(s.Dev), s.Ino)
	}
	return ""
}

// openedFiles scans each process fd directory once and records regular file
// descriptors by device/inode, using the shared procscan reader.
func openedFiles(ctx context.Context, root string) (opened map[string]bool, hidden int, err error) {
	if root == "" {
		root = "/proc"
	}
	processes, err := os.ReadDir(root)
	if err != nil {
		return nil, 0, fmt.Errorf("list processes: %w", err)
	}
	opened = map[string]bool{}
	for _, process := range processes {
		if err := ctx.Err(); err != nil {
			return nil, 0, err
		}
		if _, err := strconv.Atoi(process.Name()); err != nil {
			continue
		}
		unseen := false
		unknown, err := procscan.ReadFDLinksWithPath(filepath.Join(root, process.Name(), "fd"), func(fdPath, _ string) {
			st, err := os.Stat(fdPath)
			if err != nil {
				unseen = unseen || !proc.Gone(err)
				return
			}
			if key := fileInodeKey(st); key != "" {
				opened[key] = true
			}
		})
		if err != nil {
			return nil, 0, err
		}
		if unknown || unseen {
			hidden++
		}
	}
	return opened, hidden, nil
}

func workerDone(root, project string) bool {
	if root == "" || !strings.HasPrefix(project, "worker:") {
		return false
	}
	id := strings.TrimPrefix(project, "worker:")
	if id == "" || filepath.Base(id) != id {
		return false
	}
	job, err := (&cpuwatch.Jobs{Dir: root}).ByIDWithStatus(id)
	return err == nil && job != nil && !job.Ended.IsZero()
}
