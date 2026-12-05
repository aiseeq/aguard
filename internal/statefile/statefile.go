// Package statefile stores a JSON snapshot and an append-only journal of object changes.
package statefile

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sync"
	"syscall"
	"unicode/utf8"

	"github.com/aiseeq/aguard/internal/record"
)

const (
	compactAt       = 256 << 10
	compactHeadroom = 64 << 10
	maxCachedStates = 8
)

func compactLimit(snapshotSize int64) int64 {
	limit := snapshotSize/4 - compactHeadroom
	if limit < compactAt {
		return compactAt
	}
	return limit
}

// AgentPatchLimit leaves extra headroom for the compacted journal used by agentwait.
func AgentPatchLimit(snapshotSize int64) int64 { return compactLimit(snapshotSize) }

var ErrCorrupt = errors.New("corrupt statefile")

// ErrStale reports that a patch was based on a snapshot that changed after load.
var ErrStale = errors.New("statefile changed since load")

// FileStamp identifies a file version across atomic replacements, including filesystems
// where consecutive writes can have the same modification time.
type FileStamp struct {
	Exists bool
	Size   int64
	Mtime  int64
	Inode  uint64
}

// Version identifies the snapshot and journal represented by a streamed load.
type Version struct {
	Snapshot stamp
	Journal  stamp
	ValidEnd int64
}

type stamp = FileStamp

type loadedState struct {
	root     *jsonNode
	validEnd int64
	snapshot stamp
	journal  stamp
}

var loadedStates = struct {
	sync.Mutex
	byPath map[string]loadedState
}{byPath: make(map[string]loadedState)}

// Load reads the snapshot and applies complete journal records. An incomplete final record is ignored.
func Load(path string) (state []byte, result error) {
	return load(path)
}

// LoadStream loads a snapshot and applies its complete journal records while holding
// the shared state lock. Snapshot values are decoded directly from the file; records
// are passed one at a time. An incomplete final record is ignored.
func LoadStream(path string, decodeSnapshot func(io.Reader) error, applyRecord func([]byte) error) (version Version, result error) {
	lock, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if errors.Is(err, os.ErrNotExist) {
		return Version{}, decodeSnapshot(bytes.NewReader([]byte(`{}`)))
	}
	if err != nil {
		return Version{}, fmt.Errorf("open state lock: %w", err)
	}
	defer func() { result = errors.Join(result, lock.Close()) }()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_SH); err != nil {
		return Version{}, fmt.Errorf("lock state for reading: %w", err)
	}
	defer syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)
	if err := decodeSnapshotFile(path, decodeSnapshot); err != nil {
		return Version{}, err
	}
	jpath := path + ".journal"
	jf, err := os.Open(jpath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return Version{}, fmt.Errorf("open state journal %s: %w", jpath, err)
	}
	validEnd := int64(0)
	if err == nil {
		defer jf.Close()
		reader := bufio.NewReaderSize(jf, 32<<10)
		record := make([]byte, 0, 32<<10)
		for {
			var complete bool
			record, complete, err = readJournalRecord(reader, record)
			if err != nil {
				return Version{}, err
			}
			if !complete {
				break
			}
			if err := applyRecord(record); err != nil {
				return Version{}, fmt.Errorf("%w: state journal %s: %w", ErrCorrupt, jpath, err)
			}
			validEnd += int64(len(record) + 1)
		}
	}
	snapshot, err := fileStamp(path)
	if err != nil {
		return Version{}, err
	}
	journal, err := fileStamp(jpath)
	if err != nil {
		return Version{}, err
	}
	version = Version{Snapshot: snapshot, Journal: journal, ValidEnd: validEnd}
	return version, nil
}

func readJournalRecord(reader *bufio.Reader, record []byte) ([]byte, bool, error) {
	record = record[:0]
	for {
		part, err := reader.ReadSlice('\n')
		if err == nil {
			return append(record, part[:len(part)-1]...), true, nil
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			record = append(record, part...)
			continue
		}
		if errors.Is(err, io.EOF) {
			return record, false, nil // uncommitted tail
		}
		return nil, false, err
	}
}

func decodeSnapshotFile(path string, decode func(io.Reader) error) error {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return decode(bytes.NewReader([]byte(`{}`)))
	}
	if err != nil {
		return fmt.Errorf("read state snapshot %s: %w", path, err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return fmt.Errorf("stat state snapshot %s: %w", path, err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("state file %s is not regular", path)
	}
	if err := decode(f); err != nil {
		return fmt.Errorf("%w: read state snapshot %s: %w", ErrCorrupt, path, err)
	}
	return nil
}

func load(path string) (state []byte, result error) {
	lock, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if errors.Is(err, os.ErrNotExist) { // папки ещё нет (ручной tick до первого запуска демона): состояние пустое
		return []byte("{}"), nil
	}
	if err != nil {
		return nil, fmt.Errorf("open state lock: %w", err)
	}
	defer func() { result = errors.Join(result, lock.Close()) }()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_SH); err != nil {
		return nil, fmt.Errorf("lock state for reading: %w", err)
	}
	defer syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)
	root, validEnd, err := readTree(path)
	if err != nil {
		return nil, err
	}
	snapshotStamp, err := fileStamp(path)
	if err != nil {
		return nil, err
	}
	journalStamp, err := fileStamp(path + ".journal")
	if err != nil {
		return nil, err
	}
	loaded := loadedState{root: root, validEnd: validEnd, snapshot: snapshotStamp, journal: journalStamp}
	state = root.marshalJSON()
	remember(path, loaded)
	return state, nil
}

// SaveAtomic replaces a snapshot from a streaming writer. The replacement is atomic; an existing journal is
// first compacted so a failure while writing the replacement leaves the last committed state readable.
func SaveAtomic(path string, write func(io.Writer) error) (version Version, result error) {
	lock, err := openStateLock(path)
	if err != nil {
		return Version{}, err
	}
	defer func() { result = errors.Join(result, lock.Close()) }()
	defer syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)

	snapshot, journalPath, journalStamp, err := stateStamps(path)
	if err != nil {
		return Version{}, err
	}
	if !snapshot.Exists {
		if err := os.Remove(journalPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return Version{}, fmt.Errorf("remove orphaned state journal: %w", err)
		}
	} else if journalStamp.Exists && journalStamp.Size > 0 {
		current, validEnd, err := readTree(path)
		if err != nil {
			return Version{}, fmt.Errorf("read state before atomic save: %w", err)
		}
		journal, err := os.OpenFile(journalPath, os.O_RDWR, 0o600)
		if err != nil {
			return Version{}, fmt.Errorf("open state journal for compaction: %w", err)
		}
		compactErr := compactTree(path, journal, current, validEnd)
		compactErr = errors.Join(compactErr, journal.Close())
		if compactErr != nil {
			return Version{}, compactErr
		}
	}
	if err := record.WriteFileAtomicFunc(path, 0o600, write); err != nil {
		return Version{}, err
	}
	updated, err := fileStamp(path)
	if err != nil {
		return Version{}, err
	}
	journal, err := fileStamp(journalPath)
	if err != nil {
		return Version{}, err
	}
	version = Version{Snapshot: updated, Journal: journal}
	return version, nil
}

// SavePatchStream appends a patch and compacts the journal by atomically writing
// the caller's current snapshot when the journal reaches its compaction limit.
// The caller must include the appended patch in writeSnapshot's output.
func SavePatchStream(path string, patchJSON []byte, expected Version, writeSnapshot func(io.Writer) error) (updated Version, result error) {
	return savePatch(path, patchJSON, expected, writeSnapshot)
}

func openStateLock(path string) (*os.File, error) {
	lock, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open state lock: %w", err)
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return nil, errors.Join(fmt.Errorf("lock state: %w", err), lock.Close())
	}
	return lock, nil
}

func stateStamps(path string) (stamp, string, stamp, error) {
	snapshot, err := fileStamp(path)
	if err != nil {
		return stamp{}, "", stamp{}, fmt.Errorf("stat state snapshot: %w", err)
	}
	journalPath := path + ".journal"
	journal, err := fileStamp(journalPath)
	if err != nil {
		return stamp{}, "", stamp{}, fmt.Errorf("stat state journal: %w", err)
	}
	return snapshot, journalPath, journal, nil
}

func savePatch(path string, patchJSON []byte, expected Version, writeSnapshot func(io.Writer) error) (updated Version, result error) {
	if err := validateStatePatch(patchJSON); err != nil {
		return Version{}, err
	}
	lock, err := openStateLock(path)
	if err != nil {
		return Version{}, err
	}
	defer func() { result = errors.Join(result, lock.Close()) }()
	defer syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)

	snapshot, journalPath, journalStamp, err := stateStamps(path)
	if err != nil {
		return Version{}, err
	}
	validEnd := expected.ValidEnd
	if !snapshot.Exists {
		return Version{}, ErrStale
	}
	if snapshot != expected.Snapshot || journalStamp != expected.Journal {
		return Version{}, ErrStale
	}
	journal, err := os.OpenFile(journalPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return Version{}, fmt.Errorf("open state journal: %w", err)
	}
	defer func() { result = errors.Join(result, journal.Close()) }()
	if err := appendStatePatch(path, journal, snapshot.Size, validEnd, patchJSON, writeSnapshot); err != nil {
		return Version{}, err
	}
	updatedSnapshot, err := fileStamp(path)
	if err != nil {
		return Version{}, err
	}
	updatedJournal, err := fileStamp(journalPath)
	if err != nil {
		return Version{}, err
	}
	end := updatedJournal.Size
	if updatedJournal.Size == 0 {
		end = 0
	}
	updated = Version{Snapshot: updatedSnapshot, Journal: updatedJournal, ValidEnd: end}
	return updated, nil
}

func appendStatePatch(path string, journal *os.File, snapshotSize, validEnd int64, patchJSON []byte, writeSnapshot func(io.Writer) error) error {
	info, err := journal.Stat()
	if err != nil {
		return fmt.Errorf("stat state journal: %w", err)
	}
	if validEnd < info.Size() {
		if err := journal.Truncate(validEnd); err != nil {
			return fmt.Errorf("repair state journal: %w", err)
		}
	}
	info, err = journal.Stat()
	if err != nil {
		return fmt.Errorf("stat state journal: %w", err)
	}
	nextSize := info.Size() + int64(len(patchJSON)) + 1
	limit := AgentPatchLimit(snapshotSize)
	if nextSize > compactAt && nextSize > limit {
		if _, err := journal.Seek(0, io.SeekEnd); err != nil {
			return fmt.Errorf("seek state journal: %w", err)
		}
		if _, err := journal.Write(append(patchJSON, '\n')); err != nil {
			return fmt.Errorf("append state patch before compaction: %w", err)
		}
		if err := journal.Sync(); err != nil {
			return fmt.Errorf("sync state journal before compaction: %w", err)
		}
		// The caller snapshot contains this patch. Keep it durable in the journal
		// until the replacement snapshot is durable, so replay after a crash is safe.
		if err := compactStream(path, journal, writeSnapshot); err != nil {
			return err
		}
	} else {
		if _, err := journal.Seek(0, io.SeekEnd); err != nil {
			return fmt.Errorf("seek state journal: %w", err)
		}
		if _, err := journal.Write(append(patchJSON, '\n')); err != nil {
			return fmt.Errorf("append state patch: %w", err)
		}
	}
	return nil
}

func validateStatePatch(patchJSON []byte) error {
	if !json.Valid(patchJSON) {
		return fmt.Errorf("decode state patch: invalid JSON")
	}
	var change patch
	if err := json.Unmarshal(patchJSON, &change); err != nil {
		return fmt.Errorf("decode state patch: %w", err)
	}
	if err := applyPatch(&jsonNode{raw: json.RawMessage(`{}`)}, change); err != nil {
		return fmt.Errorf("invalid state patch: %w", err)
	}
	return nil
}

func compactStream(path string, journal *os.File, writeSnapshot func(io.Writer) error) error {
	if err := journal.Sync(); err != nil {
		return fmt.Errorf("sync state journal: %w", err)
	}
	if err := record.WriteFileAtomicFunc(path, 0o600, writeSnapshot); err != nil {
		return fmt.Errorf("compact state snapshot: %w", err)
	}
	for _, p := range []string{path, filepath.Dir(path)} {
		if err := syncPath(p); err != nil {
			return fmt.Errorf("sync compacted state: %w", err)
		}
	}
	if err := journal.Truncate(0); err != nil {
		return fmt.Errorf("truncate state journal: %w", err)
	}
	return nil
}

// Save appends the difference from the on-disk state, compacting the journal when it grows large.
func Save(path string, state []byte) (result error) {
	lock, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return fmt.Errorf("open state lock: %w", err)
	}
	defer func() { result = errors.Join(result, lock.Close()) }()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return fmt.Errorf("lock state: %w", err)
	}
	defer syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)
	return saveLocked(path, state)
}

// SnapshotUnchanged reports whether the snapshot and journal loaded by this process
// are still current, while holding the state lock.
func SnapshotUnchanged(path string, expected Version) (unchanged bool, result error) {
	lock, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return false, fmt.Errorf("open state lock: %w", err)
	}
	defer func() { result = errors.Join(result, lock.Close()) }()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return false, fmt.Errorf("lock state: %w", err)
	}
	defer syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)

	if !expected.Snapshot.Exists {
		return false, nil
	}
	snapshot, err := fileStamp(path)
	if err != nil {
		return false, err
	}
	journal, err := fileStamp(path + ".journal")
	if err != nil {
		return false, err
	}
	if snapshot != expected.Snapshot || journal != expected.Journal {
		return false, nil
	}
	return true, nil
}

// Reset removes a corrupt snapshot and journal while holding the same interprocess lock as Load and Save.
func Reset(path string) (result error) {
	lock, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return fmt.Errorf("open state lock for reset: %w", err)
	}
	defer func() { result = errors.Join(result, lock.Close()) }()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return fmt.Errorf("lock state for reset: %w", err)
	}
	defer syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)
	for _, file := range []string{path, path + ".journal"} {
		if err := os.Remove(file); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove corrupt state %s: %w", file, err)
		}
	}
	loadedStates.Lock()
	delete(loadedStates.byPath, path)
	loadedStates.Unlock()
	return nil
}

// IsCorrupt reports whether loading failed because the snapshot or a complete journal record is malformed.
func IsCorrupt(err error) bool { return errors.Is(err, ErrCorrupt) }

func saveLocked(path string, state []byte) (result error) {
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		if err := os.Remove(path + ".journal"); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove orphaned state journal: %w", err)
		}
		return record.WriteFileAtomic(path, state, 0o600)
	} else if err != nil {
		return fmt.Errorf("stat state snapshot: %w", err)
	}

	current, validEnd, err := loadedForSave(path)
	if err != nil {
		return fmt.Errorf("read state before save: %w", err)
	}
	journalPath := path + ".journal"
	// LoadState followed by an unchanged Save is common for state files that
	// have no journal. Keep that path allocation-free and avoid creating an
	// empty journal. A non-empty journal still goes through appendState so an
	// appendState truncates an unfinished suffix and preserves complete record order.
	if !current.opened && bytes.Equal(current.raw, state) {
		journalStamp, err := fileStamp(journalPath)
		if err != nil {
			return fmt.Errorf("stat state journal: %w", err)
		}
		if !journalStamp.Exists || journalStamp.Size == 0 {
			return nil
		}
	}
	journal, err := os.OpenFile(journalPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return fmt.Errorf("open state journal: %w", err)
	}
	defer func() { result = errors.Join(result, journal.Close()) }()
	return appendState(path, journal, current, state, validEnd)
}

func loadedForSave(path string) (*jsonNode, int64, error) {
	loaded, ok := takeRemembered(path)
	if ok && loaded.root != nil {
		snapshot, err := fileStamp(path)
		if err != nil {
			return nil, 0, err
		}
		journal, err := fileStamp(path + ".journal")
		if err != nil {
			return nil, 0, err
		}
		if snapshot == loaded.snapshot && journal == loaded.journal {
			return loaded.root, loaded.validEnd, nil
		}
	}
	return readTree(path)
}

func remember(path string, loaded loadedState) {
	loadedStates.Lock()
	defer loadedStates.Unlock()
	if len(loadedStates.byPath) >= maxCachedStates {
		delete(loadedStates.byPath, slices.Sorted(maps.Keys(loadedStates.byPath))[0])
	}
	loadedStates.byPath[path] = loaded
}

func takeRemembered(path string) (loadedState, bool) {
	loadedStates.Lock()
	defer loadedStates.Unlock()
	loaded, ok := loadedStates.byPath[path]
	delete(loadedStates.byPath, path)
	return loaded, ok
}

func fileStamp(path string) (stamp, error) {
	s, err := FileStampOf(path)
	if err != nil {
		return stamp{}, err
	}
	return s, nil
}

// FileStampOf returns a file's identity and modification stamp; a missing file has a zero stamp.
func FileStampOf(path string) (FileStamp, error) {
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return FileStamp{}, nil
	}
	if err != nil {
		return FileStamp{}, fmt.Errorf("stat file %s: %w", path, err)
	}
	s := FileStamp{Exists: true, Size: info.Size(), Mtime: info.ModTime().UnixNano()}
	if stat, ok := info.Sys().(*syscall.Stat_t); ok {
		s.Inode = stat.Ino
	}
	return s, nil
}

func appendState(path string, journal *os.File, current *jsonNode, state []byte, validEnd int64) error {
	info, err := journal.Stat()
	if err != nil {
		return fmt.Errorf("stat state journal: %w", err)
	}
	if validEnd < info.Size() {
		if err := journal.Truncate(validEnd); err != nil {
			return fmt.Errorf("repair state journal: %w", err)
		}
	}
	if _, err := journal.Seek(0, io.SeekEnd); err != nil {
		return fmt.Errorf("seek state journal: %w", err)
	}
	patch, changed, err := makePatch(current, state)
	if err != nil {
		return fmt.Errorf("diff state: %w", err)
	}
	if !changed {
		return nil
	}
	frame, err := json.Marshal(patch)
	if err != nil {
		return fmt.Errorf("encode state change: %w", err)
	}
	frame = append(frame, '\n')
	if _, err := journal.Write(frame); err != nil {
		return fmt.Errorf("append state journal: %w", err)
	}
	info, err = journal.Stat()
	if err != nil {
		return fmt.Errorf("stat state journal: %w", err)
	}
	snapshot, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("stat state snapshot: %w", err)
	}
	if info.Size() > compactAt && info.Size() > snapshot.Size()/4 {
		return compact(path, journal, state)
	}
	return nil
}

// compact — состояние в снимок, журнал пуст. Проход без fsync: сбой питания теряет хвост журнала, строки перечитаются.
// Уплотнение редкое и единственное, где порядок на диске важен: журнал целиком на диске до замены снимка (повтор всего
// журнала над новым снимком даёт тот же снимок, а его начало — откат), снимок на диске до усечения журнала.
func compact(path string, journal *os.File, state []byte) error {
	if err := journal.Sync(); err != nil {
		return fmt.Errorf("sync state journal: %w", err)
	}
	if err := record.WriteFileAtomic(path, state, 0o600); err != nil {
		return fmt.Errorf("compact state snapshot: %w", err)
	}
	for _, p := range []string{path, filepath.Dir(path)} {
		if err := syncPath(p); err != nil {
			return fmt.Errorf("sync compacted state: %w", err)
		}
	}
	if err := journal.Truncate(0); err != nil {
		return fmt.Errorf("truncate state journal: %w", err)
	}
	return nil
}

func compactTree(path string, journal *os.File, state *jsonNode, validEnd int64) error {
	if err := journal.Sync(); err != nil {
		return fmt.Errorf("sync state journal: %w", err)
	}
	if validEnd < 0 {
		return fmt.Errorf("invalid state journal end: %d", validEnd)
	}
	if err := record.WriteFileAtomicFunc(path, 0o600, state.writeJSON); err != nil {
		return fmt.Errorf("compact state snapshot: %w", err)
	}
	for _, p := range []string{path, filepath.Dir(path)} {
		if err := syncPath(p); err != nil {
			return fmt.Errorf("sync compacted state: %w", err)
		}
	}
	if err := journal.Truncate(0); err != nil {
		return fmt.Errorf("truncate state journal: %w", err)
	}
	return nil
}

func syncPath(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("open for sync: %w", err)
	}
	return errors.Join(f.Sync(), f.Close())
}

// read returns the reconstructed JSON and the byte offset through the last complete valid record.
func readTree(path string) (*jsonNode, int64, error) {
	stateJSON, err := readFileSized(path)
	if errors.Is(err, os.ErrNotExist) {
		return &jsonNode{raw: json.RawMessage(`{}`)}, 0, nil
	}
	if err != nil {
		return nil, 0, fmt.Errorf("read state snapshot %s: %w", path, err)
	}
	state := &jsonNode{raw: stateJSON}
	if !json.Valid(stateJSON) {
		return nil, 0, fmt.Errorf("%w: state snapshot %s: invalid JSON", ErrCorrupt, path)
	}
	jpath := path + ".journal"
	b, err := readFileSized(jpath)
	if errors.Is(err, os.ErrNotExist) {
		return state, 0, nil
	}
	if err != nil {
		return nil, 0, fmt.Errorf("read state journal %s: %w", jpath, err)
	}
	end := int64(0)
	for len(b) > 0 {
		i := bytes.IndexByte(b, '\n')
		if i < 0 {
			break
		}
		var p patch
		if err := json.Unmarshal(b[:i], &p); err != nil {
			return nil, end, fmt.Errorf("%w: state journal %s: %w", ErrCorrupt, jpath, err)
		}
		if err := applyPatch(state, p); err != nil {
			return nil, end, fmt.Errorf("%w: state journal %s: %w", ErrCorrupt, jpath, err)
		}
		end += int64(i + 1)
		b = b[i+1:]
	}
	return state, end, nil
}

func readFileSized(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open state file %s: %w", path, err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat state file %s: %w", path, err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("state file %s is not regular", path)
	}
	data := make([]byte, info.Size())
	if _, err := io.ReadFull(f, data); err != nil {
		return nil, fmt.Errorf("read state file %s: %w", path, err)
	}
	var extra [1]byte
	if n, err := f.Read(extra[:]); n != 0 {
		return nil, fmt.Errorf("state file %s changed while reading", path)
	} else if err != io.EOF {
		return nil, err
	}
	return data, nil
}

type Patch struct {
	Set    map[string]json.RawMessage `json:"set,omitempty"`
	Delete []string                   `json:"delete,omitempty"`
	Merge  map[string]Patch           `json:"merge,omitempty"`
}

type patch = Patch

// ApplyObjectPatch applies a statefile patch to one JSON object value.
func ApplyObjectPatch(current, patchJSON []byte) ([]byte, error) {
	var p Patch
	if err := json.Unmarshal(patchJSON, &p); err != nil {
		return nil, fmt.Errorf("decode object patch: %w", err)
	}
	n := &jsonNode{raw: current}
	if len(current) == 0 || bytes.Equal(current, []byte("null")) {
		n.raw = json.RawMessage(`{}`)
	}
	if err := applyPatch(n, p); err != nil {
		return nil, fmt.Errorf("apply object patch: %w", err)
	}
	return n.marshalJSON(), nil
}

func makePatch(old *jsonNode, newJSON []byte) (patch, bool, error) {
	previous, err := old.object()
	if err != nil {
		return patch{}, false, fmt.Errorf("decode existing state object: %w", err)
	}
	var next map[string]json.RawMessage
	if err := json.Unmarshal(newJSON, &next); err != nil {
		return patch{}, false, fmt.Errorf("decode new state: %w", err)
	}
	p, changed, err := diffObjects(old, previous, next)
	return p, changed, err
}

func diffObjects(oldNode *jsonNode, old, next map[string]json.RawMessage) (patch, bool, error) {
	p := patch{}
	for k := range old {
		if _, ok := next[k]; !ok {
			p.Delete = append(p.Delete, k)
		}
	}
	for k, value := range next {
		before, ok := old[k]
		if !ok {
			if p.Set == nil {
				p.Set = map[string]json.RawMessage{}
			}
			p.Set[k] = value
			continue
		}
		prior := (*jsonNode)(nil)
		if oldNode != nil {
			prior = oldNode.children[k]
		}
		child, isObject, changed, err := diffMember(prior, before, value)
		if err != nil {
			return patch{}, false, err
		}
		storeChange(&p, k, child, isObject, changed, value)
	}
	return p, len(p.Set)+len(p.Delete)+len(p.Merge) > 0, nil
}

func diffMember(prior *jsonNode, before, value []byte) (patch, bool, bool, error) {
	if prior != nil && prior.opened {
		if next, err := decodeObject(value); err == nil {
			p, changed, err := diffObjects(prior, prior.members, next)
			return p, true, changed, err
		}
		before = prior.marshalJSON()
	}
	return diffRaw(before, value)
}

func storeChange(dst *patch, key string, value patch, isObject, changed bool, raw json.RawMessage) {
	if !changed {
		return
	}
	if isObject {
		if dst.Merge == nil {
			dst.Merge = map[string]patch{}
		}
		dst.Merge[key] = value
		return
	}
	if dst.Set == nil {
		dst.Set = map[string]json.RawMessage{}
	}
	dst.Set[key] = raw
}

func diffRaw(before, value []byte) (patch, bool, bool, error) {
	if bytes.Equal(before, value) {
		return patch{}, false, false, nil
	}
	old, oldErr := decodeObject(before)
	next, nextErr := decodeObject(value)
	if oldErr == nil && nextErr == nil {
		p, changed, err := diffObjects(nil, old, next)
		return p, true, changed, err
	}
	equal, err := jsonEqualChecked(before, value)
	return patch{}, false, !equal, err
}

func decodeObject(data []byte) (map[string]json.RawMessage, error) {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(data, &obj); err != nil {
		return nil, fmt.Errorf("decode JSON object: %w", err)
	}
	if obj == nil {
		return nil, fmt.Errorf("value is not an object")
	}
	return obj, nil
}

func jsonEqual(a, b []byte) bool {
	equal, err := jsonEqualChecked(a, b)
	if err != nil {
		panic(err)
	}
	return equal
}

func jsonEqualChecked(a, b []byte) (bool, error) {
	left, err := jsonNumberValue(a)
	if err != nil {
		return false, err
	}
	right, err := jsonNumberValue(b)
	if err != nil {
		return false, err
	}
	return reflect.DeepEqual(left, right), nil
}

func jsonNumberValue(data []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var value any
	if err := dec.Decode(&value); err != nil {
		return nil, fmt.Errorf("decode JSON value: %w", err)
	}
	return value, nil
}

// jsonNode keeps untouched values in their original encoding and expands objects only when a patch enters them.
type jsonNode struct {
	raw      json.RawMessage
	members  map[string]json.RawMessage
	children map[string]*jsonNode
	opened   bool
}

func (n *jsonNode) object() (map[string]json.RawMessage, error) {
	if n.opened {
		if n.members == nil {
			return nil, fmt.Errorf("patch target is not an object")
		}
		return n.members, nil
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(n.raw, &raw); err != nil {
		return nil, fmt.Errorf("decode JSON object: %w", err)
	}
	if raw == nil {
		return nil, fmt.Errorf("patch target is not an object")
	}
	n.members = raw
	n.children = make(map[string]*jsonNode)
	n.opened = true
	return n.members, nil
}

func (n *jsonNode) marshalJSON() []byte {
	out := make([]byte, 0, len(n.raw))
	return n.appendJSON(out)
}

func (n *jsonNode) appendJSON(out []byte) []byte {
	if !n.opened {
		return append(out, n.raw...)
	}
	out = append(out, '{')
	first := true
	for _, key := range slices.Sorted(maps.Keys(n.members)) {
		value := n.members[key]
		if !first {
			out = append(out, ',')
		}
		first = false
		out = appendJSONString(out, key)
		out = append(out, ':')
		if child := n.children[key]; child != nil {
			out = child.appendJSON(out)
		} else {
			out = append(out, value...)
		}
	}
	return append(out, '}')
}

func (n *jsonNode) writeJSON(w io.Writer) error {
	if !n.opened {
		_, err := w.Write(n.raw)
		if err != nil {
			return fmt.Errorf("write raw JSON value: %w", err)
		}
		return nil
	}
	if _, err := io.WriteString(w, "{"); err != nil {
		return fmt.Errorf("write JSON object start: %w", err)
	}
	first := true
	var encodedKey []byte
	for _, key := range slices.Sorted(maps.Keys(n.members)) {
		if !first {
			if _, err := io.WriteString(w, ","); err != nil {
				return fmt.Errorf("write JSON member separator: %w", err)
			}
		}
		first = false
		encodedKey = appendJSONString(encodedKey[:0], key)
		if _, err := w.Write(encodedKey); err != nil {
			return fmt.Errorf("write JSON object key: %w", err)
		}
		if _, err := io.WriteString(w, ":"); err != nil {
			return fmt.Errorf("write JSON member separator: %w", err)
		}
		if child := n.children[key]; child != nil {
			if err := child.writeJSON(w); err != nil {
				return err
			}
		} else if _, err := w.Write(n.members[key]); err != nil {
			return fmt.Errorf("write JSON member %q: %w", key, err)
		}
	}
	if _, err := io.WriteString(w, "}"); err != nil {
		return fmt.Errorf("write JSON object end: %w", err)
	}
	return nil
}

func appendJSONString(dst []byte, s string) []byte {
	dst = append(dst, '"')
	for len(s) > 0 {
		r, size := utf8.DecodeRuneInString(s)
		switch r {
		case '"', '\\':
			dst = append(dst, '\\', byte(r))
		case '\b':
			dst = append(dst, `\b`...)
		case '\f':
			dst = append(dst, `\f`...)
		case '\n':
			dst = append(dst, `\n`...)
		case '\r':
			dst = append(dst, `\r`...)
		case '\t':
			dst = append(dst, `\t`...)
		default:
			if r < 0x20 {
				const hex = "0123456789abcdef"
				dst = append(dst, '\\', 'u', '0', '0', hex[byte(r)>>4], hex[byte(r)&0x0f])
			} else if r == utf8.RuneError && size == 1 {
				dst = append(dst, '\xef', '\xbf', '\xbd')
			} else {
				dst = append(dst, s[:size]...)
			}
		}
		s = s[size:]
	}
	return append(dst, '"')
}

func applyPatch(state *jsonNode, p patch) error {
	obj, err := state.object()
	if err != nil {
		return fmt.Errorf("patch target: %w", err)
	}
	for _, key := range p.Delete {
		delete(obj, key)
		delete(state.children, key)
	}
	for key, value := range p.Set {
		obj[key] = value
		delete(state.children, key)
	}
	for key, child := range p.Merge {
		value := state.children[key]
		if value == nil {
			raw, ok := obj[key]
			if !ok {
				raw = json.RawMessage(`{}`)
			}
			value = &jsonNode{raw: raw}
			state.children[key] = value
		}
		if err := applyPatch(value, child); err != nil {
			return err
		}
	}
	return nil
}
