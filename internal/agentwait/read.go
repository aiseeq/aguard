package agentwait

import (
	"bufio"
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"time"
	"unsafe"

	"github.com/aiseeq/aguard/internal/jsonstream"
	"github.com/aiseeq/akit/transcript"
	"github.com/aiseeq/akit/transcript/waits"

	"github.com/aiseeq/aguard/internal/statefile"
)

// Source — транскрипт: Claude (сессия или её суб-агент) или боец codex.
type Source struct {
	Path, Key, Runner, Session, Agent, Project string
	size                                       int64
	mtime                                      time.Time
}

type workerCache struct {
	RootMod int64                  `json:"root_mod"`
	Tasks   map[string]*workerTask `json:"tasks,omitempty"`
}

type workerTask struct {
	StatusMod    int64              `json:"status_mod,omitempty"`
	StatusSize   int64              `json:"status_size,omitempty"`
	Done         bool               `json:"done,omitempty"`
	Final        bool               `json:"final,omitempty"`
	StatusRead   bool               `json:"status_read,omitempty"`
	Ended        time.Time          `json:"ended,omitzero"`
	PruneCheckAt time.Time          `json:"prune_check_at,omitzero"`
	Sources      []workerTranscript `json:"sources,omitempty"`
}

type workerTranscript struct {
	Key   string `json:"key"`
	Size  int64  `json:"size"`
	Mtime int64  `json:"mtime"`
}

var (
	falseHashByte = [...]byte{0}
	trueHashByte  = [...]byte{1}
)

const (
	fileCapacityEstimateBytes = 160
	fingerprintPrime          = uint64(1099511628211)
	avalancheFirstShift       = 33
	avalancheSecondShift      = 29
)

// List — транскрипты Claude в projects (<проект>/<сессия>.jsonl, <проект>/<сессия>/subagents/agent-<id>.jsonl) и
// бойцов codex в workers (<задача>/codex/sessions/ГГГГ/ММ/ДД/rollout-*.jsonl). Key — ключ в состоянии.
func List(projects, workers string) ([]Source, error) {
	var out []Source
	add := func(root, pattern, runner string, fill func(*Source, []string)) error {
		paths, err := filepath.Glob(filepath.Join(root, pattern))
		if err != nil {
			return fmt.Errorf("транскрипты: %w", err)
		}
		for _, p := range paths {
			info, err := os.Stat(p)
			if errors.Is(err, fs.ErrNotExist) {
				continue // удалили между списком и stat
			}
			if err != nil {
				return fmt.Errorf("транскрипт: %w", err)
			}
			rel, err := filepath.Rel(root, p)
			if err != nil {
				return fmt.Errorf("транскрипт: %w", err)
			}
			s := Source{Path: p, Key: runner + "/" + rel, Runner: runner, size: info.Size(), mtime: info.ModTime()}
			fill(&s, strings.Split(rel, string(filepath.Separator)))
			out = append(out, s)
		}
		return nil
	}
	claude := func(s *Source, parts []string) {
		s.Project, s.Session = parts[0], strings.TrimSuffix(parts[1], ".jsonl")
		if len(parts) == 4 {
			s.Agent = strings.TrimSuffix(strings.TrimPrefix(parts[3], "agent-"), ".jsonl")
		}
	}
	codex := func(s *Source, parts []string) {
		s.Project, s.Session = parts[0], strings.TrimSuffix(strings.TrimPrefix(parts[len(parts)-1], "rollout-"), ".jsonl")
	}
	errs := []error{
		add(projects, "*/*.jsonl", RunnerClaude, claude),
		add(projects, "*/*/subagents/agent-*.jsonl", RunnerClaude, claude),
	}
	if workers != "" {
		errs = append(errs, add(workers, "*/codex/sessions/*/*/*/rollout-*.jsonl", RunnerCodex, codex))
	}
	return out, errors.Join(errs...)
}

// File — что известно о транскрипте между проходами.
type File struct {
	// Offset — конец прочитанного.
	Offset int64 `json:"offset"`
	// Seen — ожидания для подавления дублей при чтении старого состояния с начала открытого фрагмента.
	Seen map[string]int64 `json:"seen,omitempty"`
	// Pending — снимок распознавателя для продолжения открытых ожиданий.
	Pending *waits.Recognizer `json:"pending,omitempty"`
	// Line — номер последней строки, назначенный событиям Pending.
	Line int `json:"line,omitempty"`
	// PendingAt — начало фрагмента для восстановления при битом снимке.
	PendingAt    int64         `json:"pending_at,omitempty"`
	OpenAt       map[int]int64 `json:"open_at,omitempty"`
	Cwd          string        `json:"cwd,omitempty"`
	PendingBad   bool          `json:"pending_bad,omitempty"`
	PendingError string        `json:"pending_error,omitempty"`
}

type fileJSON struct {
	Offset       int64            `json:"offset"`
	Seen         map[string]int64 `json:"seen,omitempty"`
	Pending      pendingJSON      `json:"pending"`
	Line         int              `json:"line,omitempty"`
	PendingAt    int64            `json:"pending_at,omitempty"`
	OpenAt       map[int]int64    `json:"open_at,omitempty"`
	Cwd          string           `json:"cwd,omitempty"`
	PendingBad   bool             `json:"pending_bad,omitempty"`
	PendingError string           `json:"pending_error,omitempty"`
}

// pendingJSON decodes a recognizer snapshot while the Decoder still owns the
// input bytes. Keeping RawMessage here would copy every pending value first.
type pendingJSON struct {
	recognizer *waits.Recognizer
	badError   string
	present    bool
}

func (p *pendingJSON) UnmarshalJSON(data []byte) error {
	*p = pendingJSON{present: true}
	if bytes.Equal(data, []byte("null")) {
		return nil
	}
	r := waits.New()
	if err := json.Unmarshal(data, r); err != nil {
		p.badError = err.Error()
		return nil
	}
	if len(r.OpenStates()) == 0 {
		p.badError = "снимок не содержит открытых ожиданий"
		return nil
	}
	p.recognizer = r
	return nil
}

// UnmarshalJSON keeps malformed historical pending snapshots recoverable while
// the enclosing state is decoded with encoding/json.
func (f *File) UnmarshalJSON(data []byte) error {
	decoded, err := decodeFileBytes(data)
	if err != nil {
		return err
	}
	if decoded == nil {
		*f = File{}
	} else {
		*f = *decoded
	}
	return nil
}

func decodeFile(dec *json.Decoder, raw **fileJSON) (*File, error) {
	if *raw == nil {
		*raw = &fileJSON{}
	}
	**raw = fileJSON{}
	if err := dec.Decode(raw); err != nil {
		return nil, fmt.Errorf("decode file: %w", err)
	}
	if *raw == nil {
		return nil, nil
	}
	r := *raw
	f := &File{Offset: r.Offset, Seen: r.Seen, Line: r.Line, PendingAt: r.PendingAt, OpenAt: r.OpenAt, Cwd: r.Cwd, PendingBad: r.PendingBad, PendingError: r.PendingError}
	if r.Pending.present && r.Pending.badError != "" {
		f.PendingBad = true
		f.PendingError = r.Pending.badError
	} else {
		f.Pending = r.Pending.recognizer
	}
	return f, nil
}

func streamObject(dec *json.Decoder, each func(string) error) error {
	t, err := dec.Token()
	if err != nil {
		return fmt.Errorf("read object start: %w", err)
	}
	if d, ok := t.(json.Delim); !ok || d != '{' {
		return fmt.Errorf("expected JSON object")
	}
	return streamObjectMembers(dec, each)
}

func streamObjectMembers(dec *json.Decoder, each func(string) error) error {
	for dec.More() {
		t, err := dec.Token()
		if err != nil {
			return fmt.Errorf("read object key: %w", err)
		}
		key, ok := t.(string)
		if !ok {
			return fmt.Errorf("expected object key")
		}
		if err := each(key); err != nil {
			return err
		}
	}
	t, err := dec.Token()
	if err != nil {
		return fmt.Errorf("read object end: %w", err)
	}
	if d, ok := t.(json.Delim); !ok || d != '}' {
		return fmt.Errorf("expected end of JSON object")
	}
	return nil
}

func decodeStateSnapshot(reader io.Reader, st *State) error {
	dec := json.NewDecoder(bufio.NewReaderSize(reader, 64<<10))
	var rawFile *fileJSON
	err := streamObject(dec, func(key string) error {
		switch {
		case strings.EqualFold(key, "started"):
			return dec.Decode(&st.Started)
		case strings.EqualFold(key, "files"):
			if st.Files == nil {
				st.Files = make(map[string]*File)
			}
			if t, err := dec.Token(); err != nil {
				return err
			} else if t == nil {
				st.Files = nil
				return nil
			} else if d, ok := t.(json.Delim); !ok || d != '{' {
				return fmt.Errorf("expected files object")
			}
			return streamObjectMembers(dec, func(k string) error {
				f, err := decodeFile(dec, &rawFile)
				if err != nil {
					return err
				}
				st.Files[k] = f
				return nil
			})
		case strings.EqualFold(key, "workers"):
			return decodeWorkers(dec, &st.Workers)
		default:
			var discard json.RawMessage
			return dec.Decode(&discard)
		}
	})
	if err != nil {
		return err
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		if err == nil {
			return fmt.Errorf("multiple JSON values")
		}
		return err
	}
	if st.Files == nil {
		st.Files = make(map[string]*File)
	}
	return nil
}

func decodeWorkers(dec *json.Decoder, workers *workerCache) error {
	return streamObject(dec, func(key string) error {
		switch {
		case strings.EqualFold(key, "root_mod"):
			return dec.Decode(&workers.RootMod)
		case strings.EqualFold(key, "tasks"):
			if workers.Tasks == nil {
				workers.Tasks = make(map[string]*workerTask)
			}
			if t, err := dec.Token(); err != nil {
				return err
			} else if t == nil {
				workers.Tasks = nil
				return nil
			} else if d, ok := t.(json.Delim); !ok || d != '{' {
				return fmt.Errorf("expected worker tasks object")
			}
			return streamObjectMembers(dec, func(k string) error {
				var task *workerTask
				if err := dec.Decode(&task); err != nil {
					return err
				}
				workers.Tasks[k] = task
				return nil
			})
		default:
			var discard json.RawMessage
			return dec.Decode(&discard)
		}
	})
}

func decodeWorkerSnapshot(r io.Reader, workers *workerCache) error {
	dec := json.NewDecoder(bufio.NewReaderSize(r, 64<<10))
	if err := decodeWorkers(dec, workers); err != nil {
		return err
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		if err == nil {
			return fmt.Errorf("multiple JSON values")
		}
		return err
	}
	return nil
}

func decodeFileBytes(data []byte) (*File, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	var raw *fileJSON
	f, err := decodeFile(dec, &raw)
	if err != nil {
		return nil, err
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		if err == nil {
			return nil, fmt.Errorf("multiple JSON values")
		}
		return nil, err
	}
	return f, nil
}

func applyAgentJournal(record []byte, st *State, workers *workerCache) error {
	var p statefile.Patch
	if err := json.Unmarshal(record, &p); err != nil {
		return fmt.Errorf("decode agent journal patch: %w", err)
	}
	applyAgentDeletes(p.Delete, st, workers)
	if err := applyAgentSets(p.Set, st, workers); err != nil {
		return err
	}
	return applyAgentMerges(p.Merge, st, workers)
}

func applyAgentDeletes(keys []string, st *State, workers *workerCache) {
	for _, key := range keys {
		switch key {
		case "started":
			st.Started = false
		case "files":
			st.Files = nil
		case "workers":
			if workers != nil {
				*workers = workerCache{}
			}
		case "root_mod":
			if workers != nil {
				workers.RootMod = 0
			}
		case "tasks":
			if workers != nil {
				workers.Tasks = nil
			}
		}
	}
}

func applyAgentSets(values map[string]json.RawMessage, st *State, workers *workerCache) error {
	for key, value := range values {
		switch key {
		case "started":
			if err := json.Unmarshal(value, &st.Started); err != nil {
				return fmt.Errorf("set started: %w", err)
			}
		case "files":
			if err := json.Unmarshal(value, &st.Files); err != nil {
				return fmt.Errorf("set files: %w", err)
			}
		case "workers":
			if workers != nil {
				if err := json.Unmarshal(value, workers); err != nil {
					return fmt.Errorf("set workers: %w", err)
				}
			}
		case "root_mod":
			if workers != nil {
				if err := json.Unmarshal(value, &workers.RootMod); err != nil {
					return fmt.Errorf("set worker root_mod: %w", err)
				}
			}
		case "tasks":
			if workers != nil {
				if err := json.Unmarshal(value, &workers.Tasks); err != nil {
					return fmt.Errorf("set worker tasks: %w", err)
				}
			}
		}
	}
	return nil
}

func applyAgentMerges(merges map[string]statefile.Patch, st *State, workers *workerCache) error {
	for key, child := range merges {
		switch key {
		case "files":
			if err := applyTypedMap(&st.Files, child, func(raw json.RawMessage) (*File, error) {
				var f *File
				err := json.Unmarshal(raw, &f)
				return f, err
			}, func(old *File, patch statefile.Patch) (*File, error) {
				b, err := json.Marshal(old)
				if err != nil {
					return nil, fmt.Errorf("encode file before merge: %w", err)
				}
				patchJSON, err := marshalPatch(patch)
				if err != nil {
					return nil, err
				}
				b, err = statefile.ApplyObjectPatch(b, patchJSON)
				if err != nil {
					return nil, fmt.Errorf("apply file patch: %w", err)
				}
				var f *File
				err = json.Unmarshal(b, &f)
				return f, err
			}); err != nil {
				return fmt.Errorf("merge files: %w", err)
			}
		case "workers":
			if workers != nil {
				if err := applyWorkerPatch(workers, child); err != nil {
					return fmt.Errorf("merge workers: %w", err)
				}
			}
		case "tasks":
			if workers != nil {
				if err := applyWorkerTasks(workers, child); err != nil {
					return fmt.Errorf("merge worker tasks: %w", err)
				}
			}
		}
	}
	return nil
}

func marshalPatch(p statefile.Patch) ([]byte, error) {
	b, err := json.Marshal(p)
	if err != nil {
		return nil, fmt.Errorf("encode nested state patch: %w", err)
	}
	return b, nil
}

func applyTypedMap[T any](target *map[string]*T, p statefile.Patch, decode func(json.RawMessage) (*T, error), merge func(*T, statefile.Patch) (*T, error)) error {
	for _, key := range p.Delete {
		delete(*target, key)
	}
	for key, raw := range p.Set {
		if *target == nil {
			*target = make(map[string]*T)
		}
		var value *T
		if !bytes.Equal(raw, []byte("null")) {
			v, err := decode(raw)
			if err != nil {
				return err
			}
			value = v
		}
		(*target)[key] = value
	}
	for key, child := range p.Merge {
		if *target == nil {
			*target = make(map[string]*T)
		}
		value, err := merge((*target)[key], child)
		if err != nil {
			return err
		}
		(*target)[key] = value
	}
	return nil
}

func applyWorkerTasks(workers *workerCache, p statefile.Patch) error {
	return applyTypedMap(&workers.Tasks, p, func(raw json.RawMessage) (*workerTask, error) {
		var task *workerTask
		err := json.Unmarshal(raw, &task)
		return task, err
	}, func(old *workerTask, child statefile.Patch) (*workerTask, error) {
		b, err := json.Marshal(old)
		if err != nil {
			return nil, err
		}
		patchJSON, err := marshalPatch(child)
		if err != nil {
			return nil, err
		}
		b, err = statefile.ApplyObjectPatch(b, patchJSON)
		if err != nil {
			return nil, err
		}
		var task *workerTask
		err = json.Unmarshal(b, &task)
		return task, err
	})
}

func applyWorkerPatch(workers *workerCache, p statefile.Patch) error {
	for _, key := range p.Delete {
		if key == "root_mod" {
			workers.RootMod = 0
		}
		if key == "tasks" {
			workers.Tasks = nil
		}
	}
	for key, value := range p.Set {
		switch key {
		case "root_mod":
			if err := json.Unmarshal(value, &workers.RootMod); err != nil {
				return fmt.Errorf("set worker root_mod: %w", err)
			}
		case "tasks":
			if err := json.Unmarshal(value, &workers.Tasks); err != nil {
				return fmt.Errorf("set worker tasks: %w", err)
			}
		}
	}
	if child, ok := p.Merge["tasks"]; ok {
		return applyWorkerTasks(workers, child)
	}
	return nil
}

// State — смещения по транскриптам. Started — первый проход был: новые файлы читаются с начала.
type State struct {
	Started            bool                `json:"started"`
	Files              map[string]*File    `json:"files"`
	Workers            workerCache         `json:"workers,omitzero"`
	workersDirty       bool                `json:"-"`
	hasSavedFiles      bool                `json:"-"`
	savedFileKeys      []savedFileKey      `json:"-"`
	savedNilFiles      map[string]struct{} `json:"-"`
	savedStarted       bool                `json:"-"`
	savedVersion       statefile.Version   `json:"-"`
	savedWorkers       map[string][32]byte `json:"-"`
	savedWorkerKeys    []string            `json:"-"`
	savedWorkerVersion statefile.Version   `json:"-"`
	savedRootMod       int64               `json:"-"`
}

type savedFileKey struct {
	key  string
	hash [sha256.Size]byte
}

// LoadState — состояние из файла; нет файла — пустое (первый проход).
func LoadState(path string) (*State, error) {
	// The on-disk snapshot is about 160 bytes per File on the production
	// state. Use its size as a capacity hint to avoid repeated map growth while
	// decoding; a stale or unusual file size only affects allocation strategy.
	fileCapacity := 0
	info, statErr := os.Stat(path)
	if statErr != nil && !errors.Is(statErr, fs.ErrNotExist) {
		return nil, fmt.Errorf("размер смещений ожиданий %s: %w", path, statErr)
	}
	if statErr == nil && info.Size() > 0 {
		if estimated := info.Size() / fileCapacityEstimateBytes; estimated <= 100_000 {
			fileCapacity = int(estimated)
		}
	}
	st := &State{Files: make(map[string]*File, fileCapacity)}
	version, err := statefile.LoadStream(path, func(r io.Reader) error { return decodeStateSnapshot(r, st) }, func(record []byte) error { return applyAgentJournal(record, st, &st.Workers) })
	if err != nil {
		return nil, fmt.Errorf("смещения ожиданий %s: %w", path, err)
	}
	if st.Files == nil {
		st.Files = map[string]*File{}
	}
	workerVersion, err := statefile.LoadStream(workerCachePath(path), func(r io.Reader) error { return decodeWorkerSnapshot(r, &st.Workers) }, func(record []byte) error { return applyAgentJournal(record, &State{}, &st.Workers) })
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("кеш транскриптов worker: %w", err)
	}
	if keys, nilFiles, err := rememberFileHashes(st.Files); err == nil {
		st.savedFileKeys = keys
		st.savedNilFiles = nilFiles
		st.savedStarted = st.Started
		st.hasSavedFiles = true
		st.savedVersion = version
	}
	st.savedWorkers, st.savedWorkerKeys, st.savedRootMod, err = rememberWorkerHashes(&st.Workers)
	if err != nil {
		return nil, fmt.Errorf("отпечаток кеша worker: %w", err)
	}
	st.savedWorkerVersion = workerVersion
	return st, nil
}

// Save пишет состояние атомарно.
func (st *State) Save(path string) error {
	if st.workersDirty {
		if err := st.saveWorkerPatch(workerCachePath(path)); err != nil {
			return fmt.Errorf("кеш транскриптов worker: %w", err)
		}
		st.workersDirty = false
	}
	return st.saveFiles(path)
}

func (st *State) saveFiles(path string) error {
	if st.hasSavedFiles {
		sets, deletes, err := st.changedFiles()
		if err != nil {
			return err
		}
		if len(sets) == 0 && len(deletes) == 0 && st.Started == st.savedStarted {
			unchanged, err := statefile.SnapshotUnchanged(path, st.savedVersion)
			if err != nil {
				return fmt.Errorf("смещения ожиданий: %w", err)
			}
			if unchanged {
				return nil
			}
			st.hasSavedFiles = false
		} else {
			saved, err := st.saveFilePatch(path, sets, deletes)
			if err != nil {
				return fmt.Errorf("смещения ожиданий: %w", err)
			}
			if saved {
				return nil
			}
			st.hasSavedFiles = false
		}
	}
	return st.saveFileSnapshot(path)
}

func (st *State) changedFiles() (map[string]json.RawMessage, []string, error) {
	sets := make(map[string]json.RawMessage)
	hasher := sha256.New()
	var sumBuf [sha256.Size]byte
	for key, file := range st.Files {
		if file == nil {
			if _, wasNil := st.savedNilFiles[key]; !wasNil {
				sets[key] = json.RawMessage("null")
			}
			continue
		}
		hash, err := hashFile(hasher, file, sumBuf[:0])
		if err != nil {
			return nil, nil, fmt.Errorf("отпечаток смещения %q: %w", key, err)
		}
		if saved, ok := savedFileHash(st.savedFileKeys, key); ok && saved == hash {
			continue
		}
		encoded, err := json.Marshal(file)
		if err != nil {
			return nil, nil, fmt.Errorf("кодирование смещения %q: %w", key, err)
		}
		sets[key] = encoded
	}
	deletes := make([]string, 0)
	for _, old := range st.savedFileKeys {
		if _, exists := st.Files[old.key]; !exists {
			deletes = append(deletes, old.key)
		}
	}
	return sets, deletes, nil
}

func (st *State) saveFilePatch(path string, sets map[string]json.RawMessage, deletes []string) (bool, error) {
	patch := map[string]any{}
	if len(sets) != 0 || len(deletes) != 0 {
		patch["merge"] = map[string]any{"files": map[string]any{"set": sets, "delete": deletes}}
	}
	if st.Started != st.savedStarted {
		started, err := json.Marshal(st.Started)
		if err != nil {
			return false, fmt.Errorf("encode started state: %w", err)
		}
		patch["set"] = map[string]json.RawMessage{"started": started}
	}
	encodedPatch, err := json.Marshal(patch)
	if err != nil {
		return false, fmt.Errorf("кодирование изменений смещений: %w", err)
	}
	updatedVersion, err := statefile.SavePatchStream(path, encodedPatch, st.savedVersion, func(dst io.Writer) error {
		return writeStateSnapshot(dst, st)
	})
	if err != nil {
		if errors.Is(err, statefile.ErrStale) {
			return false, nil
		}
		return false, err
	}
	if err := updateSavedFileHashes(st, sets, deletes, sha256.New()); err != nil {
		st.hasSavedFiles = false
		return false, fmt.Errorf("отпечаток смещений ожиданий: %w", err)
	}
	st.savedStarted = st.Started
	st.savedVersion = updatedVersion
	return true, nil
}

func (st *State) saveFileSnapshot(path string) error {
	version, err := statefile.SaveAtomic(path, func(dst io.Writer) error { return writeStateSnapshot(dst, st) })
	if err != nil {
		return fmt.Errorf("смещения ожиданий: %w", err)
	}
	st.savedVersion = version
	keys, nilFiles, err := rememberFileHashes(st.Files)
	if err != nil {
		st.hasSavedFiles = false
		return fmt.Errorf("отпечаток смещений ожиданий: %w", err)
	}
	st.savedFileKeys = keys
	st.savedNilFiles = nilFiles
	st.savedStarted = st.Started
	st.hasSavedFiles = true
	return nil
}

func writeStateSnapshot(dst io.Writer, st *State) error {
	if _, err := io.WriteString(dst, `{"started":`); err != nil {
		return fmt.Errorf("write state snapshot start: %w", err)
	}
	started, err := json.Marshal(st.Started)
	if err != nil {
		return fmt.Errorf("encode started state: %w", err)
	}
	if _, err := dst.Write(started); err != nil {
		return fmt.Errorf("write started state: %w", err)
	}
	if _, err := io.WriteString(dst, `,"files":`); err != nil {
		return fmt.Errorf("write files field: %w", err)
	}
	stream := jsonstream.New(dst)
	if err := jsonstream.Map(stream, st.Files); err != nil {
		return fmt.Errorf("write files map: %w", err)
	}
	if err := stream.Err(); err != nil {
		return fmt.Errorf("write files map: %w", err)
	}
	_, err = io.WriteString(dst, `}`)
	if err != nil {
		return fmt.Errorf("write state snapshot end: %w", err)
	}
	return nil
}

func rememberWorkerHashes(workers *workerCache) (map[string][32]byte, []string, int64, error) {
	hashes := make(map[string][32]byte, len(workers.Tasks))
	keys := make([]string, 0, len(workers.Tasks))
	hasher := sha256.New()
	var sumBuf [sha256.Size]byte
	for key, task := range workers.Tasks {
		hash, err := hashWorkerTask(hasher, task, &sumBuf)
		if err != nil {
			return nil, nil, 0, fmt.Errorf("worker task %q: %w", key, err)
		}
		hashes[key] = hash
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return hashes, keys, workers.RootMod, nil
}

func (st *State) saveWorkerPatch(path string) error {
	sets := make(map[string]json.RawMessage)
	changedHashes := make(map[string][32]byte)
	hasher := sha256.New()
	var sumBuf [sha256.Size]byte
	for key, task := range st.Workers.Tasks {
		hash, err := hashWorkerTask(hasher, task, &sumBuf)
		if err != nil {
			return fmt.Errorf("hash worker task %q: %w", key, err)
		}
		if old, ok := st.savedWorkers[key]; ok && old == hash {
			continue
		}
		encoded, err := json.Marshal(task)
		if err != nil {
			return fmt.Errorf("encode worker task %q: %w", key, err)
		}
		sets[key] = encoded
		changedHashes[key] = hash
	}
	deletes := make([]string, 0)
	for _, key := range st.savedWorkerKeys {
		if _, ok := st.Workers.Tasks[key]; !ok {
			deletes = append(deletes, key)
		}
	}
	if done, err := st.saveWorkerIfUnchanged(path, sets, deletes, changedHashes); err != nil {
		return err
	} else if done {
		return nil
	}
	if !st.savedWorkerVersion.Snapshot.Exists {
		version, err := statefile.SaveAtomic(path, func(w io.Writer) error { return writeWorkerCache(w, &st.Workers) })
		if err != nil {
			return err
		}
		st.rememberChangedWorkerHashes(changedHashes, deletes)
		st.savedWorkerVersion = version
		return nil
	}
	patch := map[string]any{"merge": map[string]any{"tasks": map[string]any{"set": sets, "delete": deletes}}}
	if st.savedRootMod != st.Workers.RootMod {
		b, err := json.Marshal(st.Workers.RootMod)
		if err != nil {
			return fmt.Errorf("encode worker root_mod: %w", err)
		}
		patch["set"] = map[string]json.RawMessage{"root_mod": b}
	}
	encoded, err := json.Marshal(patch)
	if err != nil {
		return fmt.Errorf("encode worker patch: %w", err)
	}
	version, err := statefile.SavePatchStream(path, encoded, st.savedWorkerVersion, func(w io.Writer) error {
		return writeWorkerCache(w, &st.Workers)
	})
	if errors.Is(err, statefile.ErrStale) {
		version, err = statefile.SaveAtomic(path, func(w io.Writer) error { return writeWorkerCache(w, &st.Workers) })
		if err != nil {
			return err
		}
	}
	if err != nil {
		return err
	}
	st.rememberChangedWorkerHashes(changedHashes, deletes)
	st.savedWorkerVersion = version
	return nil
}

func (st *State) saveWorkerIfUnchanged(path string, sets map[string]json.RawMessage, deletes []string, changedHashes map[string][32]byte) (bool, error) {
	if len(sets) != 0 || len(deletes) != 0 || st.savedRootMod != st.Workers.RootMod {
		return false, nil
	}
	unchanged, err := statefile.SnapshotUnchanged(path, st.savedWorkerVersion)
	if err != nil {
		return false, err
	}
	if unchanged {
		return true, nil
	}
	version, err := statefile.SaveAtomic(path, func(w io.Writer) error { return writeWorkerCache(w, &st.Workers) })
	if err != nil {
		return false, err
	}
	st.rememberChangedWorkerHashes(changedHashes, nil)
	st.savedWorkerVersion = version
	return true, nil
}

func (st *State) rememberChangedWorkerHashes(changed map[string][32]byte, deleted []string) {
	if st.savedWorkers == nil {
		st.savedWorkers = make(map[string][32]byte, len(changed))
	}
	for _, key := range deleted {
		delete(st.savedWorkers, key)
	}
	if len(deleted) != 0 {
		kept := st.savedWorkerKeys[:0]
		for _, key := range st.savedWorkerKeys {
			if _, removed := st.Workers.Tasks[key]; !removed {
				kept = append(kept, key)
			}
		}
		st.savedWorkerKeys = kept
	}
	for key, hash := range changed {
		if _, existed := st.savedWorkers[key]; !existed {
			st.savedWorkerKeys = append(st.savedWorkerKeys, key)
		}
		st.savedWorkers[key] = hash
	}
	if len(changed) != 0 {
		slices.Sort(st.savedWorkerKeys)
	}
	st.savedRootMod = st.Workers.RootMod
}

func hashWorkerTask(h hash.Hash, task *workerTask, sumBuf *[sha256.Size]byte) ([32]byte, error) {
	if task == nil {
		return sha256.Sum256([]byte{0}), nil
	}
	h.Reset()
	_, _ = h.Write(trueHashByte[:])
	var intBuf [8]byte
	w := fileHashWriter{h: h, intBuf: intBuf[:]}
	w.writeInt(task.StatusMod)
	w.writeInt(task.StatusSize)
	if task.Done {
		_, _ = h.Write(trueHashByte[:])
	} else {
		_, _ = h.Write(falseHashByte[:])
	}
	if task.Final {
		_, _ = h.Write(trueHashByte[:])
	} else {
		_, _ = h.Write(falseHashByte[:])
	}
	if task.StatusRead {
		_, _ = h.Write(trueHashByte[:])
	} else {
		_, _ = h.Write(falseHashByte[:])
	}
	for i := range 2 {
		value := task.Ended
		if i == 1 {
			value = task.PruneCheckAt
		}
		if year := value.Year(); year < 0 || year > 9999 {
			return [32]byte{}, fmt.Errorf("worker timestamp year %d outside JSON range", year)
		}
		// The JSON representation is RFC3339Nano; hashing its instant and
		// nanosecond and offset avoids allocating a formatted string for every
		// task while preserving changes that alter its JSON offset.
		w.writeInt(value.Unix())
		w.writeInt(int64(value.Nanosecond()))
		zone, offset := value.Zone()
		w.writeInt(int64(offset))
		if zone == "UTC" {
			_, _ = h.Write(trueHashByte[:])
		} else {
			_, _ = h.Write(falseHashByte[:])
		}
	}
	w.writeInt(int64(len(task.Sources)))
	for _, source := range task.Sources {
		w.writeString(source.Key)
		w.writeInt(source.Size)
		w.writeInt(source.Mtime)
	}
	h.Sum(sumBuf[:0])
	return *sumBuf, nil
}

func writeWorkerCache(w io.Writer, workers *workerCache) error {
	if _, err := io.WriteString(w, `{"root_mod":`); err != nil {
		return fmt.Errorf("write worker cache start: %w", err)
	}
	b, err := json.Marshal(workers.RootMod)
	if err != nil {
		return fmt.Errorf("encode worker root_mod: %w", err)
	}
	if _, err = w.Write(b); err != nil {
		return fmt.Errorf("write worker root_mod: %w", err)
	}
	if len(workers.Tasks) != 0 {
		if _, err = io.WriteString(w, `,"tasks":`); err != nil {
			return fmt.Errorf("write worker tasks field: %w", err)
		}
		s := jsonstream.New(w)
		if err := jsonstream.Map(s, workers.Tasks); err != nil {
			return fmt.Errorf("write worker tasks map: %w", err)
		}
		if err := s.Err(); err != nil {
			return fmt.Errorf("write worker tasks map: %w", err)
		}
	}
	_, err = io.WriteString(w, "}")
	if err != nil {
		return fmt.Errorf("write worker cache end: %w", err)
	}
	return nil
}

func updateSavedFileHashes(st *State, sets map[string]json.RawMessage, deletes []string, hasher hash.Hash) error {
	if len(deletes) != 0 {
		deleted := make(map[string]struct{}, len(deletes))
		for _, key := range deletes {
			deleted[key] = struct{}{}
			delete(st.savedNilFiles, key)
		}
		kept := st.savedFileKeys[:0]
		for _, saved := range st.savedFileKeys {
			if _, drop := deleted[saved.key]; !drop {
				kept = append(kept, saved)
			}
		}
		st.savedFileKeys = kept
	}
	var sumBuf [sha256.Size]byte
	for key := range sets {
		file := st.Files[key]
		if file == nil {
			if st.savedNilFiles == nil {
				st.savedNilFiles = make(map[string]struct{})
			}
			st.savedNilFiles[key] = struct{}{}
			st.savedFileKeys = setSavedFileKey(st.savedFileKeys, key, [sha256.Size]byte{})
			continue
		}
		hash, err := hashFile(hasher, file, sumBuf[:0])
		if err != nil {
			return fmt.Errorf("marshal pending for file %q: %w", key, err)
		}
		delete(st.savedNilFiles, key)
		st.savedFileKeys = setSavedFileKey(st.savedFileKeys, key, hash)
	}
	return nil
}

func setSavedFileKey(keys []savedFileKey, key string, hash [sha256.Size]byte) []savedFileKey {
	i := sort.Search(len(keys), func(i int) bool { return keys[i].key >= key })
	if i < len(keys) && keys[i].key == key {
		keys[i].hash = hash
		return keys
	}
	keys = append(keys, savedFileKey{})
	copy(keys[i+1:], keys[i:])
	keys[i] = savedFileKey{key: key, hash: hash}
	return keys
}

func savedFileHash(keys []savedFileKey, key string) ([sha256.Size]byte, bool) {
	i := sort.Search(len(keys), func(i int) bool { return keys[i].key >= key })
	if i == len(keys) || keys[i].key != key {
		return [sha256.Size]byte{}, false
	}
	return keys[i].hash, true
}

func rememberFileHashes(files map[string]*File) ([]savedFileKey, map[string]struct{}, error) {
	keys := make([]savedFileKey, 0, len(files))
	var nilFiles map[string]struct{}
	hasher := sha256.New()
	var sumBuf [sha256.Size]byte
	for key, file := range files {
		if file == nil {
			keys = append(keys, savedFileKey{key: key})
			if nilFiles == nil {
				nilFiles = make(map[string]struct{})
			}
			nilFiles[key] = struct{}{}
			continue
		}
		hash, err := hashFile(hasher, file, sumBuf[:0])
		if err != nil {
			return nil, nil, fmt.Errorf("marshal pending for file %q: %w", key, err)
		}
		keys = append(keys, savedFileKey{key: key, hash: hash})
	}
	slices.SortFunc(keys, func(a, b savedFileKey) int { return strings.Compare(a.key, b.key) })
	return keys, nilFiles, nil
}

type fileHashWriter struct {
	h      hash.Hash
	intBuf []byte
}

func (w fileHashWriter) writeInt(n int64) {
	binary.LittleEndian.PutUint64(w.intBuf, uint64(n))
	_, _ = w.h.Write(w.intBuf)
}

func (w fileHashWriter) writeBytes(b []byte) {
	w.writeInt(int64(len(b)))
	_, _ = w.h.Write(b)
}

func (w fileHashWriter) writeString(s string) {
	w.writeInt(int64(len(s)))
	if len(s) != 0 {
		_, _ = w.h.Write(unsafe.Slice(unsafe.StringData(s), len(s)))
	}
}

func hashFile(h hash.Hash, file *File, sumBuf []byte) ([32]byte, error) {
	h.Reset()
	w := fileHashWriter{h: h, intBuf: sumBuf[:8]}
	w.writeInt(file.Offset)
	writeSeenHash(&w, file.Seen)
	if file.Pending == nil {
		_, _ = h.Write(falseHashByte[:])
	} else {
		_, _ = h.Write(trueHashByte[:])
		pending, err := file.Pending.MarshalJSON()
		if err != nil {
			return [32]byte{}, fmt.Errorf("marshal pending recognizer: %w", err)
		}
		w.writeBytes(pending)
	}
	w.writeInt(int64(file.Line))
	w.writeInt(file.PendingAt)
	writeOpenAtHash(&w, file.OpenAt)
	w.writeString(file.Cwd)
	if file.PendingBad {
		_, _ = h.Write(trueHashByte[:])
	} else {
		_, _ = h.Write(falseHashByte[:])
	}
	w.writeString(file.PendingError)
	var sum [32]byte
	copy(sum[:], h.Sum(sumBuf))
	return sum, nil
}

// Map contents are hashed independent of iteration order. XOR and sum combine keyed per-entry hashes, avoiding a
// sorted key slice for every File during both load and save fingerprints.
func writeSeenHash(w *fileHashWriter, values map[string]int64) {
	w.writeInt(int64(len(values)))
	var xor1, sum1, xor2, sum2 uint64
	for key, value := range values {
		a, b := hashSeenEntry(key, value)
		xor1 ^= a
		sum1 += a
		xor2 ^= b
		sum2 += b
	}
	writeMapHash(w, xor1, sum1, xor2, sum2)
}

func writeOpenAtHash(w *fileHashWriter, values map[int]int64) {
	w.writeInt(int64(len(values)))
	var xor1, sum1, xor2, sum2 uint64
	for line, value := range values {
		a, b := hashOpenAtEntry(line, value)
		xor1 ^= a
		sum1 += a
		xor2 ^= b
		sum2 += b
	}
	writeMapHash(w, xor1, sum1, xor2, sum2)
}

func hashSeenEntry(key string, value int64) (uint64, uint64) {
	a, b := uint64(14695981039346656037), fingerprintPrime^uint64(0x9e3779b97f4a7c15)
	a, b = hashFingerprintByte(a, b, 1)
	a, b = hashFingerprintInt(a, b, uint64(len(key)))
	for i := 0; i < len(key); i++ {
		a, b = hashFingerprintByte(a, b, key[i])
	}
	a, b = hashFingerprintInt(a, b, uint64(value))
	return avalancheFingerprint(a, 0xff51afd7ed558ccd), avalancheFingerprint(b, 0xc4ceb9fe1a85ec53)
}

func hashOpenAtEntry(line int, value int64) (uint64, uint64) {
	a, b := uint64(14695981039346656037), fingerprintPrime^uint64(0x517cc1b727220a95)
	a, b = hashFingerprintByte(a, b, 2)
	a, b = hashFingerprintInt(a, b, uint64(int64(line)))
	a, b = hashFingerprintInt(a, b, uint64(value))
	return avalancheFingerprint(a, 0xff51afd7ed558ccd), avalancheFingerprint(b, 0xc4ceb9fe1a85ec53)
}

func avalancheFingerprint(value, multiplier uint64) uint64 {
	value ^= value >> avalancheFirstShift
	value *= multiplier
	value ^= value >> avalancheSecondShift
	value *= 0x165667919e3779f9
	return value ^ value>>32
}

func hashFingerprintByte(a, b uint64, value byte) (uint64, uint64) {
	return (a ^ uint64(value)) * fingerprintPrime, (b ^ uint64(value)) * 14029467366897019727
}

func hashFingerprintInt(a, b, value uint64) (uint64, uint64) {
	for shift := 0; shift < 64; shift += 8 {
		a, b = hashFingerprintByte(a, b, byte(value>>shift))
	}
	return a, b
}

func writeMapHash(w *fileHashWriter, xor1, sum1, xor2, sum2 uint64) {
	w.writeInt(int64(xor1))
	w.writeInt(int64(sum1))
	w.writeInt(int64(xor2))
	w.writeInt(int64(sum2))
}

func workerCachePath(path string) string { return strings.TrimSuffix(path, ".json") + ".workers.json" }

// Pass — проход по транскриптам.
type Pass struct {
	Projects, Workers string
	Backfill          time.Duration
	// Budget — байт за проход. Файл, не влезший в остаток, читается куском до остатка: больше бюджета не читался
	// бы никогда — первым в проходе его не ставят хвосты помельче (llmark 210 МБ 22.10, 27.10 14:47 CET).
	Budget  int64
	MaxOpen time.Duration
	// Name — имя сессии Claude по её папке (names.For); пусто — без имени.
	Name       func(cwd string) string
	openFile   func(string) (io.ReaderAt, io.Closer, error)
	listWorker func(root, task string) ([]Source, error)
	statStatus func(string) (os.FileInfo, error)
	statPruned func(string) (os.FileInfo, error)
}

const (
	workerPruneAfter     = 72 * time.Hour
	workerPruneRecheck   = 6 * time.Hour
	workerPrunedFilename = "pruned"
)

// Run читает дописанное и отдаёт законченные ожидания. Сначала файлы с меньшим непрочитанным: хвосты живых
// сессий не ждут, пока дочитается неделя старых. Ошибки отдельных файлов возвращаются вместе с ожиданиями;
// смещение такого файла не двигается.
func (p *Pass) Run(st *State, now time.Time) ([]Wait, error) {
	files, err := List(p.Projects, "")
	if err != nil {
		return nil, err
	}
	workerFiles, skipWorkers, workerErrs, err := p.workerSources(st, now)
	if err != nil {
		return nil, err
	}
	files = append(files, workerFiles...)
	files = prepareFiles(st, files, now, p.Backfill)
	var out []Wait
	errs := workerErrs
	var used int64
	for _, f := range files {
		if skipWorkers[f.Key] {
			s := st.Files[f.Key]
			if s.Offset >= f.size && !s.PendingBad {
				out = append(out, p.expireWorker(f, s, now)...)
				continue
			}
		}
		s := st.Files[f.Key]
		badSnapshot := s.PendingBad
		if badSnapshot {
			errs = append(errs, recoverSnapshot(f, s))
		}
		if f.size < s.Offset && !badSnapshot {
			s.Offset = f.size
			continue
		}
		if f.size == s.Offset && !badSnapshot {
			if expired, ok := p.expired(s.Pending, now); ok {
				name := ""
				if p.Name != nil && s.Cwd != "" {
					name = p.Name(s.Cwd)
				}
				for i := range expired {
					out = append(out, f.wait(&expired[i], name))
				}
				s.Pending, s.Seen, s.Line, s.PendingAt, s.OpenAt = nil, nil, 0, 0, nil
			}
			continue
		}
		if used >= p.Budget {
			break
		}
		ws, n, err := p.read(f, s, now, p.Budget-used)
		used += n
		out = append(out, ws...)
		errs = append(errs, err)
	}
	return out, errors.Join(errs...)
}

func prepareFiles(st *State, files []Source, now time.Time, backfill time.Duration) []Source {
	seen := map[string]bool{}
	for _, f := range files {
		seen[f.Key] = true
		if st.Files[f.Key] == nil {
			s := &File{}
			if !st.Started && now.Sub(f.mtime) > backfill {
				s.Offset = f.size
			}
			st.Files[f.Key] = s
		}
	}
	st.Started = true
	for k := range st.Files {
		if !seen[k] {
			delete(st.Files, k)
		}
	}
	unread := func(f Source) int64 { return max(f.size-st.Files[f.Key].Offset, 0) }
	slices.SortStableFunc(files, func(a, b Source) int { return cmp.Compare(unread(a), unread(b)) })
	return files
}

func (p *Pass) expireWorker(f Source, s *File, now time.Time) []Wait {
	expired, ok := p.expired(s.Pending, now)
	if !ok {
		return nil
	}
	out := make([]Wait, 0, len(expired))
	for i := range expired {
		out = append(out, f.wait(&expired[i], f.Project))
	}
	s.Pending, s.Seen, s.Line, s.PendingAt, s.OpenAt = nil, nil, 0, 0, nil
	return out
}

// workerSources caches each task's transcript list. A completed task is re-listed only after
// status.json changes; failed task refreshes leave that task's prior cache intact.
func (p *Pass) workerSources(st *State, now time.Time) ([]Source, map[string]bool, []error, error) {
	cache := &st.Workers
	root, err := os.Stat(p.Workers)
	if errors.Is(err, fs.ErrNotExist) {
		if len(cache.Tasks) > 0 || cache.RootMod != 0 {
			cache.Tasks, cache.RootMod = map[string]*workerTask{}, 0
			st.workersDirty = true
		}
		return nil, nil, nil, nil
	}
	if err != nil {
		return nil, nil, nil, fmt.Errorf("каталог worker: %w", err)
	}
	rootMod := root.ModTime().UnixNano()
	rootChanged := rootMod != cache.RootMod
	tasks := cache.Tasks
	if tasks == nil {
		tasks = map[string]*workerTask{}
	}
	if rootChanged {
		entries, err := os.ReadDir(p.Workers)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("каталог worker: %w", err)
		}
		next := make(map[string]*workerTask, len(entries))
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			next[e.Name()] = cache.Tasks[e.Name()]
		}
		tasks = next
	}
	var out []Source
	skip := map[string]bool{}
	var errs []error
	committed := make(map[string]*workerTask, len(tasks))
	untrackedError := false
	for _, name := range slices.Sorted(maps.Keys(tasks)) {
		old := tasks[name]
		known := old != nil
		if !known {
			old = &workerTask{}
		}
		candidate := *old
		candidate.Sources = slices.Clone(old.Sources)
		sources, skipTask, err := p.workerTaskSources(name, &candidate, now)
		if err != nil {
			errs = append(errs, err)
			if known {
				committed[name] = old
				out = append(out, sourcesFromCache(p.Workers, name, old.Sources)...)
			} else {
				untrackedError = true
			}
			continue
		}
		committed[name] = &candidate
		if !reflect.DeepEqual(old, &candidate) {
			st.workersDirty = true
		}
		out = append(out, sources...)
		if skipTask {
			for _, source := range sources {
				skip[source.Key] = true
			}
		}
	}
	if !sameTaskKeys(cache.Tasks, committed) {
		st.workersDirty = true
	}
	cache.Tasks = committed
	if rootChanged && !untrackedError {
		cache.RootMod = rootMod
		st.workersDirty = true
	}
	return out, skip, errs, nil
}

func sameTaskKeys(a, b map[string]*workerTask) bool {
	if len(a) != len(b) {
		return false
	}
	for key := range a {
		if b[key] == nil {
			return false
		}
	}
	return true
}

func (p *Pass) workerTaskSources(name string, task *workerTask, now time.Time) ([]Source, bool, error) {
	if task.Final {
		return sourcesFromCache(p.Workers, name, task.Sources), true, nil
	}
	statusPath := filepath.Join(p.Workers, name, "status.json")
	stat := p.statStatus
	if stat == nil {
		stat = os.Stat
	}
	info, err := stat(statusPath)
	if errors.Is(err, fs.ErrNotExist) {
		task.Done, task.Final = false, false
		task.StatusRead = false
		task.StatusMod, task.StatusSize = 0, 0
		return p.refreshWorkerSources(name, task)
	}
	if err != nil {
		return nil, false, fmt.Errorf("статус worker %s: %w", name, err)
	}
	changed := task.StatusMod != info.ModTime().UnixNano() || task.StatusSize != info.Size()
	// Старый формат кеша не сохранял ended. Перечитываем его один раз, даже если
	// mtime и размер совпали, иначе Done-задачи никогда не получат Final.
	legacyDone := task.Done && !task.StatusRead
	if changed || legacyDone {
		cachedSources := task.Sources
		if err := p.readWorkerStatus(name, statusPath, info, task); err != nil {
			return nil, false, err
		}
		if !changed {
			task.Sources = cachedSources
		}
	}
	if changed || !task.Done {
		sources, skip, err := p.refreshWorkerSources(name, task)
		if err != nil {
			return nil, false, err
		}
		// Сначала обновляем список источников для изменившегося status.json; только затем можно кешировать
		// окончательность по released_at, отсутствию thread или метке prune.
		if _, err := p.finalAfterPrune(name, task, now); err != nil {
			return nil, false, err
		}
		return sources, skip, nil
	}
	if final, err := p.finalAfterPrune(name, task, now); err != nil {
		return nil, false, err
	} else if final {
		return sourcesFromCache(p.Workers, name, task.Sources), true, nil
	}
	return sourcesFromCache(p.Workers, name, task.Sources), true, nil
}

// finalAfterPrune по ended ограничивает проверку метки задачами, которым уже пора в worker prune.
// Одного возраста мало: continue не вызывает autoPrune и может начаться до появления метки.
func (p *Pass) finalAfterPrune(name string, task *workerTask, now time.Time) (bool, error) {
	if !task.Done || task.Ended.IsZero() || now.Sub(task.Ended) <= workerPruneAfter ||
		(!task.PruneCheckAt.IsZero() && now.Sub(task.PruneCheckAt) < workerPruneRecheck) {
		return false, nil
	}
	stat := p.statPruned
	if stat == nil {
		stat = os.Stat
	}
	_, err := stat(filepath.Join(p.Workers, name, workerPrunedFilename))
	task.PruneCheckAt = now
	if err == nil {
		task.Final = true
		return true, nil
	}
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return false, fmt.Errorf("метка worker prune %s: %w", name, err)
}

func (p *Pass) readWorkerStatus(name, path string, info os.FileInfo, task *workerTask) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("статус worker %s: %w", name, err)
	}
	var status struct {
		Phase      string    `json:"phase"`
		Thread     string    `json:"thread"`
		Ended      time.Time `json:"ended"`
		ReleasedAt time.Time `json:"released_at"`
	}
	if json.Unmarshal(b, &status) != nil {
		status.Phase = ""
	}
	task.Done = status.Phase == "готово"
	task.StatusRead = true
	task.Ended = status.Ended
	// Без thread продолжать нечего; ReleasedAt и метка prune worker тоже запрещают continue.
	task.Final = task.Done && (status.Thread == "" || !status.ReleasedAt.IsZero())
	task.StatusMod, task.StatusSize = info.ModTime().UnixNano(), info.Size()
	task.Sources = nil
	return nil
}

func (p *Pass) refreshWorkerSources(name string, task *workerTask) ([]Source, bool, error) {
	list := p.listWorker
	if list == nil {
		list = listWorkerTask
	}
	sources, err := list(p.Workers, name)
	if err != nil {
		return nil, false, fmt.Errorf("список транскриптов worker %s: %w", name, err)
	}
	cache := make([]workerTranscript, 0, len(sources))
	for _, source := range sources {
		cache = append(cache, workerTranscript{Key: source.Key, Size: source.size, Mtime: source.mtime.UnixNano()})
	}
	task.Sources = cache
	return sourcesFromCache(p.Workers, name, cache), false, nil
}

func sourcesFromCache(root, task string, sources []workerTranscript) []Source {
	out := make([]Source, 0, len(sources))
	for _, cached := range sources {
		rel := strings.TrimPrefix(cached.Key, RunnerCodex+"/")
		if rel == cached.Key {
			continue
		}
		base := filepath.Base(rel)
		out = append(out, Source{
			Path: filepath.Join(root, filepath.FromSlash(rel)), Key: cached.Key, Runner: RunnerCodex,
			Project: task, Session: strings.TrimSuffix(strings.TrimPrefix(base, "rollout-"), ".jsonl"),
			size: cached.Size, mtime: time.Unix(0, cached.Mtime),
		})
	}
	return out
}

func listWorkerTask(root, task string) ([]Source, error) {
	base := filepath.Join(root, task)
	paths, err := filepath.Glob(filepath.Join(base, "codex", "sessions", "*", "*", "*", "rollout-*.jsonl"))
	if err != nil {
		return nil, fmt.Errorf("список транскриптов worker %s: %w", task, err)
	}
	out := make([]Source, 0, len(paths))
	for _, path := range paths {
		info, err := os.Stat(path)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("транскрипт %s: %w", path, err)
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return nil, fmt.Errorf("путь транскрипта %s: %w", path, err)
		}
		out = append(out, Source{Path: path, Key: RunnerCodex + "/" + rel, Runner: RunnerCodex, Project: task,
			Session: strings.TrimSuffix(strings.TrimPrefix(filepath.Base(path), "rollout-"), ".jsonl"), size: info.Size(), mtime: info.ModTime()})
	}
	return out, nil
}

func recoverSnapshot(f Source, s *File) error {
	// PendingAt is the recovery point used by the former rewind behavior.
	s.Offset = s.PendingAt
	if s.Offset < 0 {
		s.Offset = 0
	} else if s.Offset >= f.size {
		s.Offset = f.size
	}
	reason := s.PendingError
	if reason == "" {
		reason = "снимок распознавателя повреждён"
	}
	s.Pending, s.PendingBad, s.PendingError, s.Line, s.PendingAt, s.OpenAt = nil, false, "", 0, 0, nil
	return fmt.Errorf("снимок распознавателя %s повреждён (%s): перечитаю от начала открытого ожидания", f.Key, reason)
}

func (p *Pass) expired(r *waits.Recognizer, now time.Time) ([]waits.Wait, bool) {
	if r == nil {
		return nil, false
	}
	open := r.OpenStates()
	if len(open) == 0 || open[0].Start.IsZero() || now.Sub(open[0].Start) < p.MaxOpen {
		return nil, false
	}
	return r.Close(), true
}

// chunk — кусок одного файла за проход: распознаватель, начало и время каждой строки, законченные ожидания.
type chunk struct {
	src          Source
	rec          *waits.Recognizer
	seen         map[string]int64 // ожидания этого прохода и прошлых, начатые после смещения: id первого вызова → начало
	parser       *transcript.Parser
	nameOf       func(cwd string) string
	lineCount    int
	lineBase     int
	linePos      map[int]int64
	openAt       map[int]int64
	cwd          string
	out          []Wait
	name         string
	pendingAt    int64
	hasPendingAt bool
	bad          int
	badErr       error // первая битая строка
}

// open — есть незаконченное ожидание: кусок на нём не обрывается.
func (c *chunk) open() bool {
	_, ok := c.rec.Open()
	return ok
}

// keep — законченные ожидания, кроме записанных в прошлый проход (перечитанный кусок отдаёт их снова).
func (c *chunk) keep(found []waits.Wait) {
	for i := range found {
		w := &found[i]
		key := waitKey(w)
		if _, dup := c.seen[key]; dup {
			continue
		}
		c.seen[key] = 0
		c.out = append(c.out, c.src.wait(w, c.name))
	}
}

// waitKey — ожидание в файле: id первого вызова, без вызова — начало и способ.
func waitKey(w *waits.Wait) string {
	if len(w.CallIDs) > 0 {
		return w.CallIDs[0]
	}
	return w.How + " " + w.Start.Format(time.RFC3339Nano)
}

// add — строка raw (без перевода строки) с началом в pos.
func (c *chunk) add(raw []byte, pos int64) {
	c.lineCount++
	line := c.lineBase + c.lineCount
	evs, err := c.parser.Parse(raw)
	if err != nil { // строка дописывается прямо сейчас или испорчена: считаем, первую — в ошибку прохода
		c.bad++
		if c.badErr == nil {
			c.badErr = fmt.Errorf("строка %d куска: %w", c.lineCount, err)
		}
	}
	for i := range evs {
		if c.cwd == "" && evs[i].Cwd != "" {
			c.cwd = evs[i].Cwd
		}
		if c.name == "" && c.cwd != "" && c.nameOf != nil {
			c.name = c.nameOf(c.cwd)
		}
	}
	for i := range evs {
		evs[i].Line = line
		c.keep(c.rec.Add(evs[i]))
	}
	c.linePos[line] = pos
	c.updateOpen()
}

func (c *chunk) updateOpen() {
	states := c.rec.OpenStates()
	active := make(map[int]int64, len(states))
	for _, state := range states {
		if pos, ok := c.openAt[state.Line]; ok {
			active[state.Line] = pos
		} else if pos, ok := c.linePos[state.Line]; ok {
			active[state.Line] = pos
		} else if c.hasPendingAt && len(active) == 0 {
			active[state.Line] = c.pendingAt // Older snapshots have only the first open start.
		} else {
			active[state.Line] = 0
		}
	}
	c.openAt = active
	if len(states) == 0 {
		c.pendingAt, c.hasPendingAt = 0, false
	} else {
		c.pendingAt, c.hasPendingAt = active[states[0].Line], true
	}
}

// read — законченные ожидания из [s.Offset, конец последней целой строки) файла f и сколько байт прочитано. Дальше
// limit байт — только пока ожидание открыто: кусок кончается на строке без открытых, и следующий кусок
// продолжает с неё же.
func (p *Pass) read(f Source, s *File, now time.Time, limit int64) ([]Wait, int64, error) {
	openFn := p.openFile
	if openFn == nil {
		openFn = func(path string) (io.ReaderAt, io.Closer, error) {
			fh, err := os.Open(path)
			return fh, fh, err
		}
	}
	rd, closer, err := openFn(f.Path)
	if err != nil {
		return nil, 0, fmt.Errorf("транскрипт: %w", err)
	}
	defer closer.Close()
	from, lineBase, pendingAt := s.Offset, s.Line, s.PendingAt
	oldPending, oldSeen, cwd := s.Pending, s.Seen, s.Cwd
	openAt := maps.Clone(s.OpenAt)
	if f.size < from { // файл переписан короче: сдвиг к концу без повторной выдачи
		s.Offset = f.size
		return nil, 0, nil
	}
	rec := waits.New()
	if oldPending != nil {
		b, err := json.Marshal(oldPending)
		if err != nil {
			return nil, 0, fmt.Errorf("снимок распознавателя %s: %w", f.Key, err)
		}
		if err := json.Unmarshal(b, rec); err != nil || len(rec.OpenStates()) == 0 {
			return nil, 0, fmt.Errorf("снимок распознавателя %s повреждён", f.Key)
		}
	}
	if openAt == nil {
		openAt = map[int]int64{}
		if oldPending != nil {
			states := rec.OpenStates()
			if len(states) > 0 {
				openAt[states[0].Line] = pendingAt
			}
		}
	}
	c := &chunk{src: f, rec: rec, parser: transcript.NewParser(), nameOf: p.Name,
		seen: map[string]int64{}, lineBase: lineBase, linePos: map[int]int64{}, openAt: openAt, cwd: cwd,
		pendingAt: pendingAt, hasPendingAt: oldPending != nil}
	if c.cwd != "" && c.nameOf != nil {
		c.name = c.nameOf(c.cwd)
	}
	maps.Copy(c.seen, oldSeen)
	pos, err := scan(c, rd, from, f.size, limit)
	if err != nil {
		return nil, pos - from, fmt.Errorf("транскрипт %s: %w", f.Key, err)
	}
	next := pos
	open := c.rec.OpenStates()
	if len(open) > 0 && !open[0].Start.IsZero() && now.Sub(open[0].Start) >= p.MaxOpen {
		c.keep(c.rec.Close())
		open = nil
	}
	s.Offset, s.Cwd = next, c.cwd
	if len(open) == 0 {
		s.Pending, s.Seen, s.Line, s.PendingAt, s.OpenAt = nil, nil, 0, 0, nil
	} else {
		s.Pending, s.Seen, s.Line, s.PendingAt, s.OpenAt = c.rec, c.seen, c.lineBase+c.lineCount, c.pendingAt, c.openAt
	}
	if c.bad > 0 {
		return c.out, pos - from, fmt.Errorf("транскрипт %s: строк не JSON %d (%w)", f.Key, c.bad, c.badErr)
	}
	return c.out, pos - from, nil
}

func scan(c *chunk, rd io.ReaderAt, from, size, limit int64) (int64, error) {
	r := bufio.NewReaderSize(io.NewSectionReader(rd, from, max(size-from, 0)), 1<<20)
	pos := from
	for pos-from < limit || c.open() {
		raw, err := r.ReadSlice('\n')
		if errors.Is(err, bufio.ErrBufferFull) {
			raw, err = readLong(r, raw)
		}
		if errors.Is(err, io.EOF) {
			return pos, nil // недописанный хвост — следующему проходу
		}
		if err != nil {
			return pos, fmt.Errorf("чтение строки транскрипта: %w", err)
		}
		c.add(raw[:len(raw)-1], pos)
		pos += int64(len(raw))
	}
	return pos, nil
}

// readLong дочитывает строку длиннее буфера: записи с выводом инструментов бывают в десятки мегабайт.
func readLong(r *bufio.Reader, head []byte) ([]byte, error) {
	line := slices.Clone(head)
	for {
		more, err := r.ReadSlice('\n')
		line = append(line, more...)
		if !errors.Is(err, bufio.ErrBufferFull) {
			return line, err
		}
	}
}

// wait — найденное с источником.
func (f Source) wait(w *waits.Wait, name string) Wait {
	if f.Runner == RunnerCodex {
		name = f.Project
	}
	out := Wait{
		At: w.Start, End: w.End, Runner: f.Runner, Session: f.Session, Agent: f.Agent, Project: f.Project, Name: name,
		How: w.How, Class: w.Class, Command: w.Command, Calls: w.Calls, Repeats: w.Repeats, Tokens: w.Tokens,
		Outcome: w.Outcome,
	}
	if !w.End.IsZero() {
		out.Ms = w.End.Sub(w.Start).Milliseconds()
	}
	return out
}
