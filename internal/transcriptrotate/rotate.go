// Package transcriptrotate reports whether closed transcript files match the bytes
// stored by tlfeed. It never changes transcript files.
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
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/aiseeq/aguard/internal/cpuwatch"
	"github.com/aiseeq/aguard/internal/policy"
	"github.com/aiseeq/aguard/internal/procscan"
	"github.com/aiseeq/aguard/internal/statefile"
	"github.com/aiseeq/akit/session"
	"github.com/aiseeq/akit/transcriptdb"
)

const ReadBudget int64 = 1 << 30
const StateSaveInterval = 30 * time.Second

type Config struct {
	Mode  string          `toml:"mode"`
	Age   policy.Duration `toml:"age"`
	Every policy.Duration `toml:"every"`
}

func Default() Config {
	return Config{Mode: "log", Age: policy.Duration(168 * time.Hour), Every: policy.Duration(time.Hour)}
}

func (c Config) Validate() error {
	if c.Mode != "off" && c.Mode != "log" {
		return fmt.Errorf("transcript_rotate.mode = %q: ожидается off или log", c.Mode)
	}
	if c.Age.D() <= 0 || c.Every.D() <= 0 {
		return errors.New("transcript_rotate.age и every должны быть > 0")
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
	StatePath   string // empty disables state reads and writes (used by -dry-run)
	Limit       int    // maximum number of files newly checked
	Budget      int64  // zero uses ReadBudget; injectable for tests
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
	Bytes      int64 `json:"bytes"`
}

type Result struct {
	Summary Summary
	Total   Summary
	Diffs   []string
	Errors  []string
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
}

func Run(ctx context.Context, c Config, h Hooks) (Result, error) {
	var out Result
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
	state, err := loadState(h.StatePath)
	if err != nil {
		return out, fmt.Errorf("transcript_rotate: state: %w", err)
	}
	dirty, err := state.dropStale()
	if err != nil {
		return out, fmt.Errorf("transcript_rotate: state: %w", err)
	}
	out.Total = totals(state) // The earlier results stand even when the database or the registry fails below.
	files, err := h.Database.Files(ctx, "kind IN ('claude','sub','codex') AND mtime < fromUnixTimestamp({before:Int64})",
		map[string]string{"before": strconv.FormatInt(now.Add(-c.Age.D()).Unix()+1, 10)})
	if err != nil {
		return out, fmt.Errorf("transcript_rotate: files: %w", err)
	}
	infos, err := h.Registry.List()
	if err != nil {
		return out, fmt.Errorf("transcript_rotate: session registry: %w", err)
	}
	live := make(map[string]bool, len(infos))
	for _, in := range infos {
		if h.Registry.IsAlive(in.Pid, in.ProcStart) {
			live[in.SessionID] = true
		}
	}
	opened, err := openedFiles(ctx, h.ProcRoot)
	if err != nil {
		return out, fmt.Errorf("transcript_rotate: open descriptors: %w", err)
	}
	budget := h.Budget
	if budget <= 0 {
		budget = ReadBudget
	}
	var bytesRead int64
	newChecks := 0
	lastSave := time.Now()
	flushState := func(force bool) error {
		if h.StatePath == "" || !dirty || (!force && time.Since(lastSave) < StateSaveInterval) {
			return nil
		}
		if err := saveState(h.StatePath, state); err != nil {
			return err
		}
		dirty = false
		lastSave = time.Now()
		return nil
	}
	for _, f := range files {
		if h.Limit > 0 && newChecks >= h.Limit {
			break
		}
		pathID := sessionPathID(f)
		if !pathID.valid {
			continue
		}
		st, id, candidate, e := statCandidate(f, now, c.Age.D())
		if errors.Is(e, fs.ErrNotExist) {
			continue // Old rows with no disk file are not candidates.
		}
		if e != nil {
			out.addError(f.Path, e)
			continue
		}
		if !candidate {
			continue
		}
		out.Summary.Candidates++
		if opened[fileInodeKey(st)] {
			out.Summary.Open++
			continue
		}
		if live[pathID.id] {
			out.Summary.Live++
			continue
		}
		if previous, ok := state.Files[f.Path]; ok && previous.Identity == id {
			out.Summary.Cached++
			continue
		}
		if f.Kind == "codex" && !workerDone(h.WorkerState, f.Project) {
			out.Summary.Worker++
			continue
		}
		// A file above the whole budget still goes, as the first of a pass.
		if bytesRead > 0 && id.Size > budget-bytesRead {
			out.Summary.Budget++
			continue
		}
		bytesRead += id.Size
		match, outcome, e := checkOne(ctx, h.Database, f, id)
		if errors.Is(e, fs.ErrNotExist) {
			out.Summary.Gone++
			continue
		}
		if e != nil {
			out.addError(f.Path, e)
			if outcome == databaseUnavailable {
				out.Total = totals(state)
				if h.StatePath == "" {
					out.Total = out.Summary
				}
				if saveErr := flushState(true); saveErr != nil {
					return out, errors.Join(e, saveErr)
				}
				return out, fmt.Errorf("transcript_rotate: database unavailable: %w", e)
			}
			continue
		}
		if outcome == changedDuringCheck {
			out.Summary.Changed++
			continue
		}
		newChecks++
		out.Summary.Checked++
		workerRollout := f.Kind == "codex" && strings.HasPrefix(f.Project, "worker:")
		state.Files[f.Path] = checkedFile{Identity: id, Match: match, WorkerRollout: workerRollout}
		dirty = true
		if workerRollout {
			out.Summary.Rollouts++
		}
		if match {
			out.Summary.Match++
			out.Summary.Bytes += id.Size
		} else {
			out.Summary.Diff++
			out.Diffs = append(out.Diffs, f.Path)
		}
		if e := flushState(false); e != nil {
			return out, fmt.Errorf("transcript_rotate: save state after %s: %w", f.Path, e)
		}
	}
	if err := flushState(true); err != nil {
		return out, fmt.Errorf("transcript_rotate: save state: %w", err)
	}
	out.Total = totals(state)
	if h.StatePath == "" {
		out.Total = out.Summary
	}
	return out, nil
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
			return state, err
		}
		if err == nil {
			if err := json.Unmarshal(b, &state); err != nil {
				return state, err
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
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return changed, err
		}
		if err == nil && fileIdentity(st) == f.Identity {
			continue
		}
		if err != nil {
			s.Past.add(f)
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
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	returnErr := error(nil)
	_, err := statefile.SaveAtomic(path, func(w io.Writer) error {
		enc := json.NewEncoder(w)
		returnErr = enc.Encode(state)
		return returnErr
	})
	return err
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
	return sessionID{valid: f.Kind == "codex"}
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
		return nil, identity{}, false, err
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
func openedFiles(ctx context.Context, root string) (map[string]bool, error) {
	if root == "" {
		root = "/proc"
	}
	processes, err := os.ReadDir(root)
	if err != nil {
		return nil, err
	}
	opened := map[string]bool{}
	for _, process := range processes {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if _, err := strconv.Atoi(process.Name()); err != nil {
			continue
		}
		fdDir := filepath.Join(root, process.Name(), "fd")
		unknown, err := procscan.ReadFDLinksWithPath(fdDir, func(fdPath, _ string) {
			st, err := os.Stat(fdPath)
			if err != nil {
				return
			}
			if key := fileInodeKey(st); key != "" {
				opened[key] = true
			}
		})
		if err != nil {
			return nil, err
		}
		_ = unknown // procscan skips inaccessible processes; available descriptors still protect by inode.
	}
	return opened, nil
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
