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
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"
	"unsafe"

	"github.com/aiseeq/aguard/internal/jsonstream"
	"github.com/aiseeq/akit/v2/transcript"
	"github.com/aiseeq/akit/v2/transcript/waits"

	"github.com/aiseeq/aguard/internal/statefile"
)

// Source — транскрипт: Claude (сессия или её суб-агент) или боец codex.
type Source struct {
	Path, Key, Runner, Session, Agent, Project string
	skipWorker                                 bool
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
	fileCapacityEstimateBytes   = 160
	workerCapacityEstimateBytes = 400
	fingerprintPrime            = uint64(1099511628211)
	avalancheFirstShift         = 33
	avalancheSecondShift        = 29
)

func listProjectSources(projects string, skip func(string, int64) bool) ([]Source, error) {
	rootEntries := readDirBestEffort(projects) // filepath.Glob ignored directory read errors.
	var direct, agents []Source
	for _, project := range rootEntries {
		projectDirect, projectAgents, err := listProjectDir(projects, project, skip)
		if err != nil {
			return nil, err
		}
		direct = append(direct, projectDirect...)
		agents = append(agents, projectAgents...)
	}
	return append(direct, agents...), nil
}

func listProjectDir(projects string, project os.DirEntry, skip func(string, int64) bool) ([]Source, []Source, error) {
	projectPath := filepath.Join(projects, project.Name())
	if !isDirectory(projectPath, project) {
		return nil, nil, nil
	}
	children := readDirBestEffort(projectPath)
	direct, err := listDirectTranscripts(project.Name(), projectPath, children, skip)
	if err != nil {
		return nil, nil, err
	}
	agents, err := listAgentTranscripts(project.Name(), projectPath, children, skip)
	return direct, agents, err
}

func listDirectTranscripts(project, dir string, children []os.DirEntry, skip func(string, int64) bool) ([]Source, error) {
	var out []Source
	dirFD, openErr := openTranscriptDir(dir)
	logTranscriptDirOpen(dir, openErr)
	if dirFD >= 0 {
		defer closeTranscriptDir(dirFD)
	}
	for _, child := range children {
		if !strings.HasSuffix(child.Name(), ".jsonl") {
			continue
		}
		key := RunnerClaude + string(filepath.Separator) + project + string(filepath.Separator) + child.Name()
		session := strings.TrimSuffix(child.Name(), ".jsonl")
		source, ok, err := transcriptSource(dirFD, dir, child.Name(), key, project, session, "", skip)
		if err != nil {
			return nil, err
		}
		if ok {
			out = append(out, source)
		}
	}
	return out, nil
}

func listAgentTranscripts(project, dir string, children []os.DirEntry, skip func(string, int64) bool) ([]Source, error) {
	var out []Source
	for _, session := range children {
		if !session.IsDir() && session.Type()&fs.ModeSymlink == 0 {
			continue
		}
		sessionPath := filepath.Join(dir, session.Name())
		if !isDirectory(sessionPath, session) {
			continue
		}
		subagentsPath := filepath.Join(sessionPath, "subagents")
		agentEntries := readDirBestEffort(subagentsPath)
		if len(agentEntries) == 0 {
			continue
		}
		dirFD, openErr := openTranscriptDir(subagentsPath)
		logTranscriptDirOpen(subagentsPath, openErr)
		for _, agent := range agentEntries {
			if !strings.HasPrefix(agent.Name(), "agent-") || !strings.HasSuffix(agent.Name(), ".jsonl") {
				continue
			}
			key := RunnerClaude + string(filepath.Separator) + project + string(filepath.Separator) + session.Name() +
				string(filepath.Separator) + "subagents" + string(filepath.Separator) + agent.Name()
			agentID := strings.TrimSuffix(strings.TrimPrefix(agent.Name(), "agent-"), ".jsonl")
			source, ok, err := transcriptSource(dirFD, subagentsPath, agent.Name(), key, project,
				strings.TrimSuffix(session.Name(), ".jsonl"), agentID, skip)
			if err != nil {
				if dirFD >= 0 {
					closeTranscriptDir(dirFD)
				}
				return nil, err
			}
			if ok {
				out = append(out, source)
			}
		}
		if dirFD >= 0 {
			closeTranscriptDir(dirFD)
		}
	}
	return out, nil
}

var transcriptListLogger = slog.New(slog.NewTextHandler(os.Stderr, nil))
var transcriptListErrors sync.Map

func readDirBestEffort(path string) []os.DirEntry {
	entries, err := os.ReadDir(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) {
		logTranscriptListError("read-dir", path, err)
	} else {
		transcriptListErrors.Delete("read-dir\x00" + path)
	}
	return entries
}

func logTranscriptDirOpen(path string, err error) {
	if err != nil && !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) {
		logTranscriptListError("open-dir", path, err)
	} else {
		transcriptListErrors.Delete("open-dir\x00" + path)
	}
}

func logTranscriptListError(kind, path string, err error) {
	key := kind + "\x00" + path
	value := err.Error()
	if previous, loaded := transcriptListErrors.LoadOrStore(key, value); loaded {
		if previous == value {
			return
		}
		transcriptListErrors.Store(key, value)
	}
	transcriptListLogger.Warn("agentwait: transcript directory operation", "operation", kind, "path", path, "err", err)
}

func transcriptSource(dirFD int, dir, name, key, project, session, agent string, skip func(string, int64) bool) (Source, bool, error) {
	size, mtime, err := statTranscriptAt(dirFD, dir, name)
	if errors.Is(err, fs.ErrNotExist) {
		return Source{}, false, nil
	}
	if err != nil {
		return Source{}, false, fmt.Errorf("транскрипт %s: %w", filepath.Join(dir, name), err)
	}
	if skip != nil && skip(key, size) {
		return Source{}, false, nil
	}
	path := filepath.Join(dir, name)
	return Source{Path: path, Key: key, Runner: RunnerClaude, Project: project, Session: session, Agent: agent,
		size: size, mtime: mtime}, true, nil
}

func isDirectory(path string, entry os.DirEntry) bool {
	if entry.IsDir() {
		return true
	}
	if entry.Type()&fs.ModeSymlink == 0 {
		return false
	}
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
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
	listed       bool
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

// deferredFileJSON validates persisted field types without decoding Pending,
// which may contain a large recognizer that a later journal record replaces.
type deferredFileJSON struct {
	Offset       int64            `json:"offset"`
	Seen         validatedSeen    `json:"seen"`
	Pending      validatedPending `json:"pending"`
	Line         int              `json:"line,omitempty"`
	PendingAt    int64            `json:"pending_at,omitempty"`
	OpenAt       validatedOpenAt  `json:"open_at"`
	Cwd          string           `json:"cwd,omitempty"`
	PendingBad   bool             `json:"pending_bad,omitempty"`
	PendingError string           `json:"pending_error,omitempty"`
}

type validatedSeen struct{}

func (*validatedSeen) UnmarshalJSON(data []byte) error {
	return validateInt64Object(data, false)
}

type validatedOpenAt struct{}

func (*validatedOpenAt) UnmarshalJSON(data []byte) error {
	return validateInt64Object(data, true)
}

type validatedPending struct{}

func (*validatedPending) UnmarshalJSON([]byte) error { return nil }

// validateInt64Object checks persisted map values without allocating a Go map.
// The enclosing journal record has already passed json.Valid.
func validateInt64Object(data []byte, integerKeys bool) error {
	start := skipJSONSpace(data, 0)
	if bytes.HasPrefix(data[start:], []byte("null")) && skipJSONSpace(data, start+4) == len(data) {
		return nil
	}
	if start >= len(data) || data[start] != '{' {
		return fmt.Errorf("expected object")
	}
	for pos := skipJSONSpace(data, start+1); pos < len(data) && data[pos] != '}'; {
		keyEnd := jsonStringEnd(data, pos)
		if keyEnd < 0 {
			return fmt.Errorf("invalid object key")
		}
		if integerKeys {
			key := data[pos+1 : keyEnd-1]
			if !validIntKey(key) {
				return fmt.Errorf("invalid integer key %q", key)
			}
		}
		pos = skipJSONSpace(data, keyEnd)
		pos = skipJSONSpace(data, pos+1) // colon
		valueEnd := jsonValueEnd(data, pos)
		if valueEnd < 0 {
			return fmt.Errorf("invalid integer value")
		}
		if !validInt64JSON(data[pos:valueEnd]) {
			return fmt.Errorf("invalid integer value")
		}
		pos = skipJSONSpace(data, valueEnd)
		if data[pos] == ',' {
			pos = skipJSONSpace(data, pos+1)
		} else {
			break
		}
	}
	return nil
}

func validInt64JSON(raw []byte) bool {
	start := skipJSONSpace(raw, 0)
	end := len(raw)
	for end > start && (raw[end-1] == ' ' || raw[end-1] == '\n' || raw[end-1] == '\r' || raw[end-1] == '\t') {
		end--
	}
	if bytes.Equal(raw[start:end], []byte("null")) {
		return true
	}
	if start == end {
		return false
	}
	negative := raw[start] == '-'
	if negative {
		start++
		if start == end {
			return false
		}
	}
	limit := uint64(^uint64(0) >> 1)
	if negative {
		limit++
	}
	var value uint64
	for ; start < end; start++ {
		b := raw[start]
		if b < '0' || b > '9' {
			return false
		}
		digit := uint64(b - '0')
		if value > (limit-digit)/10 {
			return false
		}
		value = value*10 + digit
	}
	return true
}

func validIntKey(key []byte) bool {
	if len(key) == 0 {
		return false
	}
	index := 0
	negative := false
	if key[0] == '-' || key[0] == '+' {
		negative = key[0] == '-'
		index++
	}
	if index == len(key) {
		return false
	}
	limit := uint64(^uint(0) >> 1)
	if negative {
		limit++
	}
	var value uint64
	for ; index < len(key); index++ {
		b := key[index]
		if b < '0' || b > '9' {
			if b == '\\' {
				var decoded string
				if err := json.Unmarshal(append(append([]byte{'"'}, key...), '"'), &decoded); err != nil {
					return false
				}
				_, err := strconv.Atoi(decoded)
				return err == nil
			}
			return false
		}
		digit := uint64(b - '0')
		if value > (limit-digit)/10 {
			return false
		}
		value = value*10 + digit
	}
	return true
}

func skipJSONSpace(data []byte, pos int) int {
	for pos < len(data) && (data[pos] == ' ' || data[pos] == '\n' || data[pos] == '\r' || data[pos] == '\t') {
		pos++
	}
	return pos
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
	p.recognizer, p.badError = decodePending(data)
	return nil
}

func decodePending(data []byte) (*waits.Recognizer, string) {
	if bytes.Equal(data, []byte("null")) {
		return nil, ""
	}
	r := waits.New()
	if err := json.Unmarshal(data, r); err != nil {
		return nil, err.Error()
	}
	if _, ok := r.Open(); !ok {
		return nil, "снимок не содержит открытых ожиданий"
	}
	return r, ""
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
	return fileFromJSON(*raw), nil
}

func fileFromJSON(r *fileJSON) *File {
	f := &File{Offset: r.Offset, Seen: r.Seen, Line: r.Line, PendingAt: r.PendingAt, OpenAt: r.OpenAt, Cwd: r.Cwd, PendingBad: r.PendingBad, PendingError: r.PendingError}
	if r.Pending.present && r.Pending.badError != "" {
		f.PendingBad = true
		f.PendingError = r.Pending.badError
	} else {
		f.Pending = r.Pending.recognizer
	}
	return f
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
			return decodeWorkers(dec, &st.Workers, 0)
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

func decodeWorkers(dec *json.Decoder, workers *workerCache, taskCapacity int) error {
	return streamObject(dec, func(key string) error {
		switch {
		case strings.EqualFold(key, "root_mod"):
			return dec.Decode(&workers.RootMod)
		case strings.EqualFold(key, "tasks"):
			if t, err := dec.Token(); err != nil {
				return err
			} else if t == nil {
				workers.Tasks = nil
				return nil
			} else if d, ok := t.(json.Delim); !ok || d != '{' {
				return fmt.Errorf("expected worker tasks object")
			} else if workers.Tasks == nil {
				workers.Tasks = make(map[string]*workerTask, taskCapacity)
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
	if err := decodeWorkers(dec, workers, 0); err != nil {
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

func decodeWorkerSnapshotWithCapacity(r io.Reader, workers *workerCache, taskCapacity int) error {
	dec := json.NewDecoder(bufio.NewReaderSize(r, 64<<10))
	if err := decodeWorkers(dec, workers, taskCapacity); err != nil {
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

// deferredFileRecord holds the latest journal value for one file.
type deferredFileRecord struct {
	raw    json.RawMessage
	active bool
}

// deferRepeatedFileSets keeps only the last full replacement for each file in
// consecutive file-only journal records. Superseded pending recognizers are
// validated as JSON but do not need to be decoded into their large object trees.
func deferRepeatedFileSets(st *State) (func([]byte) error, func() error) {
	var pending map[string]deferredFileRecord
	var activeKeys []string
	flush := func() error {
		if len(activeKeys) == 0 {
			return nil
		}
		if st.Files == nil {
			st.Files = make(map[string]*File, len(activeKeys))
		}
		for _, key := range activeKeys {
			file, err := decodeFileBytes(pending[key].raw)
			if err != nil {
				return fmt.Errorf("merge files: %w", err)
			}
			st.Files[key] = file
		}
		for _, key := range activeKeys {
			entry := pending[key]
			entry.active = false
			pending[key] = entry
		}
		activeKeys = activeKeys[:0]
		return nil
	}
	apply := func(record []byte) error {
		deferred, err := deferFileSetRecord(record, &pending, &activeKeys)
		if err != nil {
			return fmt.Errorf("parse file-only journal patch: %w", err)
		}
		if deferred {
			return nil
		}
		var patch statefile.Patch
		if err := json.Unmarshal(record, &patch); err != nil {
			return fmt.Errorf("decode agent journal patch: %w", err)
		}
		files, ok := patch.Merge["files"]
		if ok && len(patch.Set) == 0 && len(patch.Delete) == 0 && len(patch.Merge) == 1 && len(files.Delete) == 0 && len(files.Merge) == 0 {
			for key, raw := range files.Set {
				if pending == nil {
					pending = make(map[string]deferredFileRecord, len(files.Set))
				}
				entry := pending[key]
				if !entry.active {
					activeKeys = append(activeKeys, key)
					entry.active = true
				}
				entry.raw = append(entry.raw[:0], raw...)
				pending[key] = entry
			}
			return nil
		}
		if err := flush(); err != nil {
			return err
		}
		return applyAgentJournal(record, st, &st.Workers)
	}
	return apply, flush
}

// deferFileSetRecord recognizes the canonical file-only journal patch and
// retains bytes only for the newest value of each file. json.Valid preserves
// the journal's syntax validation; values are decoded when the set is flushed.
func deferFileSetRecord(record []byte, pending *map[string]deferredFileRecord, activeKeys *[]string) (bool, error) {
	const prefix = `{"merge":{"files":{"delete":[],"set":{`
	const suffix = `}}}}`
	if !bytes.HasPrefix(record, []byte(prefix)) || !bytes.HasSuffix(record, []byte(suffix)) || !json.Valid(record) {
		return false, nil
	}
	start := len(prefix)
	end := len(record) - len(suffix)
	if start == end {
		return true, nil
	}
	for start < end {
		if record[start] != '"' {
			return false, nil
		}
		keyEnd := jsonStringEnd(record, start)
		if keyEnd < 0 || keyEnd >= end || record[keyEnd] != ':' {
			return false, nil
		}
		key, err := decodeJournalKey(record[start:keyEnd])
		if err != nil {
			return false, fmt.Errorf("decode file key: %w", err)
		}
		valueStart := keyEnd + 1
		valueEnd := jsonValueEnd(record, valueStart)
		if valueEnd < 0 || valueEnd > end {
			return false, nil
		}
		if err := validateDeferredFile(record[valueStart:valueEnd]); err != nil {
			return false, fmt.Errorf("decode file %q: %w", key, err)
		}
		if *pending == nil {
			*pending = make(map[string]deferredFileRecord)
		}
		entry := (*pending)[key]
		if !entry.active {
			*activeKeys = append(*activeKeys, key)
		}
		entry.raw = append(entry.raw[:0], record[valueStart:valueEnd]...)
		entry.active = true
		(*pending)[key] = entry
		start = valueEnd
		if start < end {
			if record[start] != ',' {
				return false, nil
			}
			start++
		}
	}
	return true, nil
}

func validateDeferredFile(data []byte) error {
	var file *deferredFileJSON
	return json.Unmarshal(data, &file)
}

func decodeJournalKey(raw []byte) (string, error) {
	quoted := raw[1 : len(raw)-1]
	if !bytes.Contains(quoted, []byte{'\\'}) && utf8.Valid(quoted) {
		return string(quoted), nil
	}
	var key string
	if err := json.Unmarshal(raw, &key); err != nil {
		return "", fmt.Errorf("decode escaped file key: %w", err)
	}
	return key, nil
}

func jsonStringEnd(data []byte, start int) int {
	for i := start + 1; i < len(data); i++ {
		switch data[i] {
		case '"':
			return i + 1
		case '\\':
			i++
		}
	}
	return -1
}

func jsonValueEnd(data []byte, start int) int {
	if start >= len(data) {
		return -1
	}
	if data[start] == '"' {
		return jsonStringEnd(data, start)
	}
	if data[start] == '{' || data[start] == '[' {
		depth := 1
		for i := start + 1; i < len(data); i++ {
			switch data[i] {
			case '"':
				i = jsonStringEnd(data, i) - 1
				if i < 0 {
					return -1
				}
			case '{', '[':
				depth++
			case '}', ']':
				depth--
				if depth == 0 {
					return i + 1
				}
			}
		}
		return -1
	}
	for i := start; i < len(data); i++ {
		if data[i] == ',' || data[i] == '}' {
			return i
		}
	}
	return len(data)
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
	savedWorkerKeys    []savedFileKey      `json:"-"`
	savedWorkerVersion statefile.Version   `json:"-"`
	savedRootMod       int64               `json:"-"`
}

type savedFileKey struct {
	key  string
	hash uint64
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
	applyJournal, flushJournalFiles := deferRepeatedFileSets(st)
	version, err := statefile.LoadStream(path, func(r io.Reader) error { return decodeStateSnapshot(r, st) }, applyJournal)
	if err != nil {
		return nil, fmt.Errorf("смещения ожиданий %s: %w", path, err)
	}
	if err := flushJournalFiles(); err != nil {
		return nil, fmt.Errorf("смещения ожиданий %s: %w", path, err)
	}
	if st.Files == nil {
		st.Files = map[string]*File{}
	}
	workerPath := workerCachePath(path)
	workerCapacity := 0
	info, statErr = os.Stat(workerPath)
	if statErr != nil && !errors.Is(statErr, fs.ErrNotExist) {
		return nil, fmt.Errorf("кеш транскриптов worker: %w", statErr)
	}
	if statErr == nil && info.Size() > 0 {
		if estimated := info.Size() / workerCapacityEstimateBytes; estimated <= 100_000 {
			workerCapacity = int(estimated)
		}
	}
	workerVersion, err := statefile.LoadStream(workerPath, func(r io.Reader) error { return decodeWorkerSnapshotWithCapacity(r, &st.Workers, workerCapacity) }, func(record []byte) error { return applyAgentJournal(record, &State{}, &st.Workers) })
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
	st.savedWorkerKeys, st.savedRootMod, err = rememberWorkerHashes(&st.Workers)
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
		if saved, ok := savedFileHash(st.savedFileKeys, key); ok && saved == hashPrefix(hash) {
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

func rememberWorkerHashes(workers *workerCache) ([]savedFileKey, int64, error) {
	keys := make([]savedFileKey, 0, len(workers.Tasks))
	hasher := sha256.New()
	var sumBuf [sha256.Size]byte
	for key, task := range workers.Tasks {
		hash, err := hashWorkerTask(hasher, task, &sumBuf)
		if err != nil {
			return nil, 0, fmt.Errorf("worker task %q: %w", key, err)
		}
		keys = append(keys, savedFileKey{key: key, hash: hashPrefix(hash)})
	}
	slices.SortFunc(keys, func(a, b savedFileKey) int { return strings.Compare(a.key, b.key) })
	return keys, workers.RootMod, nil
}

func (st *State) saveWorkerPatch(path string) error {
	sets := make(map[string]json.RawMessage)
	changedHashes := make(map[string]uint64)
	hasher := sha256.New()
	var sumBuf [sha256.Size]byte
	for key, task := range st.Workers.Tasks {
		hash, err := hashWorkerTask(hasher, task, &sumBuf)
		if err != nil {
			return fmt.Errorf("hash worker task %q: %w", key, err)
		}
		i := sort.Search(len(st.savedWorkerKeys), func(i int) bool { return st.savedWorkerKeys[i].key >= key })
		prefix := hashPrefix(hash)
		if i < len(st.savedWorkerKeys) && st.savedWorkerKeys[i].key == key && st.savedWorkerKeys[i].hash == prefix {
			continue
		}
		encoded, err := json.Marshal(task)
		if err != nil {
			return fmt.Errorf("encode worker task %q: %w", key, err)
		}
		sets[key] = encoded
		changedHashes[key] = prefix
	}
	deletes := make([]string, 0)
	for _, saved := range st.savedWorkerKeys {
		if _, ok := st.Workers.Tasks[saved.key]; !ok {
			deletes = append(deletes, saved.key)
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

func (st *State) saveWorkerIfUnchanged(path string, sets map[string]json.RawMessage, deletes []string, changedHashes map[string]uint64) (bool, error) {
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

func (st *State) rememberChangedWorkerHashes(changed map[string]uint64, deleted []string) {
	if len(deleted) != 0 {
		kept := st.savedWorkerKeys[:0]
		for _, saved := range st.savedWorkerKeys {
			if _, removed := st.Workers.Tasks[saved.key]; !removed {
				kept = append(kept, saved)
			}
		}
		st.savedWorkerKeys = kept
	}
	for key, hash := range changed {
		i := sort.Search(len(st.savedWorkerKeys), func(i int) bool { return st.savedWorkerKeys[i].key >= key })
		if i < len(st.savedWorkerKeys) && st.savedWorkerKeys[i].key == key {
			st.savedWorkerKeys[i].hash = hash
		} else {
			st.savedWorkerKeys = slices.Insert(st.savedWorkerKeys, i, savedFileKey{key: key, hash: hash})
		}
	}
	st.savedRootMod = st.Workers.RootMod
}

func hashWorkerTask(h hash.Hash, task *workerTask, sumBuf *[sha256.Size]byte) ([sha256.Size]byte, error) {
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
			return [sha256.Size]byte{}, fmt.Errorf("worker timestamp year %d outside JSON range", year)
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
	full := h.Sum(sumBuf[:0])
	var sum [sha256.Size]byte
	copy(sum[:], full)
	return sum, nil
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
			st.savedFileKeys = setSavedFileKey(st.savedFileKeys, key, 0)
			continue
		}
		hash, err := hashFile(hasher, file, sumBuf[:0])
		if err != nil {
			return fmt.Errorf("marshal pending for file %q: %w", key, err)
		}
		delete(st.savedNilFiles, key)
		st.savedFileKeys = setSavedFileKey(st.savedFileKeys, key, hashPrefix(hash))
	}
	return nil
}

func setSavedFileKey(keys []savedFileKey, key string, hash uint64) []savedFileKey {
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

func savedFileHash(keys []savedFileKey, key string) (uint64, bool) {
	i := sort.Search(len(keys), func(i int) bool { return keys[i].key >= key })
	if i == len(keys) || keys[i].key != key {
		return 0, false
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
		keys = append(keys, savedFileKey{key: key, hash: hashPrefix(hash)})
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

func hashFile(h hash.Hash, file *File, sumBuf []byte) ([sha256.Size]byte, error) {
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
			return [sha256.Size]byte{}, fmt.Errorf("marshal pending recognizer: %w", err)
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
	var sum [sha256.Size]byte
	copy(sum[:], h.Sum(sumBuf))
	return sum, nil
}

func hashPrefix(hash [sha256.Size]byte) uint64 {
	return binary.LittleEndian.Uint64(hash[:8])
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
	for _, state := range st.Files {
		if state != nil {
			state.listed = false
		}
	}
	files, err := listProjectSources(p.Projects, func(key string, size int64) bool {
		s := st.Files[key]
		if p.caughtUp(s, size, now, false) {
			s.listed = true
			return true
		}
		return false
	})
	if err != nil {
		return nil, err
	}
	workerFiles, workerErrs, err := p.workerSources(st, now)
	if err != nil {
		return nil, err
	}
	files = append(files, workerFiles...)
	files = prepareListedFiles(st, files, now, p.Backfill)
	var out []Wait
	errs := workerErrs
	var used int64
	runScannerReader := bufio.NewReaderSize(bytes.NewReader(nil), 1<<20)
	for i := range files {
		f := &files[i]
		if f.skipWorker {
			s := st.Files[f.Key]
			if s.Offset >= f.size && !s.PendingBad {
				out = append(out, p.expireWorker(*f, s, now)...)
				continue
			}
		}
		s := st.Files[f.Key]
		badSnapshot := s.PendingBad
		if badSnapshot {
			errs = append(errs, recoverSnapshot(*f, s))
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
		ws, n, err := p.readWithReader(*f, s, now, p.Budget-used, runScannerReader)
		used += n
		out = append(out, ws...)
		errs = append(errs, err)
	}
	return out, errors.Join(errs...)
}

func prepareListedFiles(st *State, files []Source, now time.Time, backfill time.Duration) []Source {
	for i := range files {
		f := &files[i]
		state := st.Files[f.Key]
		if state == nil {
			s := &File{}
			if !st.Started && now.Sub(f.mtime) > backfill {
				s.Offset = f.size
			}
			st.Files[f.Key] = s
			state = s
		}
		state.listed = true
	}
	st.Started = true
	for k, state := range st.Files {
		if state == nil || !state.listed {
			delete(st.Files, k)
		}
	}
	sort.SliceStable(files, func(i, j int) bool {
		a, b := &files[i], &files[j]
		return max(a.size-st.Files[a.Key].Offset, 0) < max(b.size-st.Files[b.Key].Offset, 0)
	})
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
func (p *Pass) workerSources(st *State, now time.Time) ([]Source, []error, error) {
	cache := &st.Workers
	root, err := os.Stat(p.Workers)
	if errors.Is(err, fs.ErrNotExist) {
		if len(cache.Tasks) > 0 || cache.RootMod != 0 {
			cache.Tasks, cache.RootMod = map[string]*workerTask{}, 0
			st.workersDirty = true
		}
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("каталог worker: %w", err)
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
			return nil, nil, fmt.Errorf("каталог worker: %w", err)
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
	return p.processWorkerTasks(cache, tasks, rootChanged, rootMod, st, now)
}

func (p *Pass) processWorkerTasks(cache *workerCache, tasks map[string]*workerTask, rootChanged bool, rootMod int64, st *State, now time.Time) ([]Source, []error, error) {
	var out []Source
	var failures []workerTaskFailure
	var committed map[string]*workerTask
	if rootChanged {
		committed = make(map[string]*workerTask, len(tasks))
	}
	untrackedError := false
	for name, old := range tasks {
		p.processWorkerTask(name, old, tasks, committed, rootChanged, now, st, &out, &failures, &untrackedError)
	}
	return p.finishWorkerTasks(cache, tasks, committed, rootChanged, rootMod, st, out, failures, untrackedError)
}

func (p *Pass) processWorkerTask(name string, old *workerTask, tasks, committed map[string]*workerTask, rootChanged bool, now time.Time, st *State, out *[]Source, failures *[]workerTaskFailure, untrackedError *bool) {
	known := old != nil
	if !known {
		old = &workerTask{}
	}
	if known && old.Final {
		finalSources := p.cachedWorkerSources(name, old.Sources, st, now, true)
		if rootChanged {
			committed[name] = old
		}
		*out = append(*out, finalSources...)
		return
	}
	candidate := *old
	sources, err := p.workerTaskSources(name, &candidate, now, st)
	if err != nil {
		*failures = append(*failures, workerTaskFailure{name: name, err: err})
		if known {
			if rootChanged {
				committed[name] = old
			}
			cachedSources := p.cachedWorkerSources(name, old.Sources, st, now, false)
			*out = append(*out, cachedSources...)
		} else {
			if !rootChanged {
				delete(tasks, name)
				st.workersDirty = true
			}
			*untrackedError = true
		}
		return
	}
	if rootChanged {
		committed[name] = &candidate
	} else {
		tasks[name] = &candidate
	}
	if !reflect.DeepEqual(old, &candidate) {
		st.workersDirty = true
	}
	*out = append(*out, sources...)
}

func (p *Pass) finishWorkerTasks(cache *workerCache, tasks, committed map[string]*workerTask, rootChanged bool, rootMod int64, st *State, out []Source, failures []workerTaskFailure, untrackedError bool) ([]Source, []error, error) {
	sort.Slice(out, func(i, j int) bool {
		a, b := &out[i], &out[j]
		if order := cmp.Compare(a.Project, b.Project); order != 0 {
			return order < 0
		}
		return a.Path < b.Path
	})
	var errs []error
	if len(failures) > 0 {
		slices.SortFunc(failures, func(a, b workerTaskFailure) int { return cmp.Compare(a.name, b.name) })
		errs = make([]error, len(failures))
		for i := range failures {
			errs[i] = failures[i].err
		}
	}
	if rootChanged {
		if !sameTaskKeys(cache.Tasks, committed) {
			st.workersDirty = true
		}
		cache.Tasks = committed
	} else if cache.Tasks == nil {
		cache.Tasks = tasks
	}
	if rootChanged && !untrackedError {
		cache.RootMod = rootMod
		st.workersDirty = true
	}
	return out, errs, nil
}

type workerTaskFailure struct {
	name string
	err  error
}

func (p *Pass) cachedWorkerSources(task string, cached []workerTranscript, st *State, now time.Time, skip bool) []Source {
	var out []Source
	for _, entry := range cached {
		rel := strings.TrimPrefix(entry.Key, RunnerCodex+"/")
		if rel == entry.Key {
			continue
		}
		s := st.Files[entry.Key]
		if p.caughtUp(s, entry.Size, now, skip) {
			s.listed = true
			continue
		}
		base := filepath.Base(rel)
		out = append(out, Source{
			Path: filepath.Join(p.Workers, filepath.FromSlash(rel)), Key: entry.Key, Runner: RunnerCodex,
			skipWorker: skip,
			Project:    task, Session: strings.TrimSuffix(strings.TrimPrefix(base, "rollout-"), ".jsonl"),
			size: entry.Size, mtime: time.Unix(0, entry.Mtime),
		})
	}
	return out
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

func (p *Pass) workerTaskSources(name string, task *workerTask, now time.Time, st *State) ([]Source, error) {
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
		return nil, fmt.Errorf("статус worker %s: %w", name, err)
	}
	changed := task.StatusMod != info.ModTime().UnixNano() || task.StatusSize != info.Size()
	// Старый формат кеша не сохранял ended. Перечитываем его один раз, даже если
	// mtime и размер совпали, иначе Done-задачи никогда не получат Final.
	legacyDone := task.Done && !task.StatusRead
	if changed || legacyDone {
		cachedSources := task.Sources
		if err := p.readWorkerStatus(name, statusPath, info, task); err != nil {
			return nil, err
		}
		if !changed {
			task.Sources = cachedSources
		}
	}
	if changed || !task.Done {
		sources, err := p.refreshWorkerSources(name, task)
		if err != nil {
			return nil, err
		}
		// Сначала обновляем список источников для изменившегося status.json; только затем можно кешировать
		// окончательность по released_at, отсутствию thread или метке prune.
		if _, err := p.finalAfterPrune(name, task, now); err != nil {
			return nil, err
		}
		return sources, nil
	}
	if final, err := p.finalAfterPrune(name, task, now); err != nil {
		return nil, err
	} else if final {
		return p.cachedWorkerSources(name, task.Sources, st, now, true), nil
	}
	return p.cachedWorkerSources(name, task.Sources, st, now, true), nil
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

func (p *Pass) refreshWorkerSources(name string, task *workerTask) ([]Source, error) {
	list := p.listWorker
	if list == nil {
		list = listWorkerTask
	}
	sources, err := list(p.Workers, name)
	if err != nil {
		return nil, fmt.Errorf("список транскриптов worker %s: %w", name, err)
	}
	cache := make([]workerTranscript, 0, len(sources))
	for i := range sources {
		source := &sources[i]
		cache = append(cache, workerTranscript{Key: source.Key, Size: source.size, Mtime: source.mtime.UnixNano()})
	}
	task.Sources = cache
	return sourcesFromCache(p.Workers, name, cache), nil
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
		base := filepath.Base(path)
		out = append(out, Source{Path: path, Key: RunnerCodex + "/" + rel, Runner: RunnerCodex, Project: task,
			Session: strings.TrimSuffix(strings.TrimPrefix(base, "rollout-"), ".jsonl"), size: info.Size(), mtime: info.ModTime()})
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
	if !p.isExpired(r, now) {
		return nil, false
	}
	return r.Close(), true
}

func (p *Pass) isExpired(r *waits.Recognizer, now time.Time) bool {
	if r == nil {
		return false
	}
	open := r.OpenStates()
	return len(open) > 0 && !open[0].Start.IsZero() && now.Sub(open[0].Start) >= p.MaxOpen
}

func (p *Pass) caughtUp(s *File, size int64, now time.Time, allowLarger bool) bool {
	return s != nil && !s.PendingBad && s.Offset >= size &&
		(allowLarger || s.Offset == size) && !p.isExpired(s.Pending, now)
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
	nextOpenAt   map[int]int64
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
	if _, open := c.rec.Open(); open {
		if c.linePos == nil {
			c.linePos = make(map[int]int64)
		}
		c.linePos[line] = pos
		c.updateOpen()
	} else {
		clear(c.linePos)
		clear(c.openAt)
		clear(c.nextOpenAt)
		c.pendingAt, c.hasPendingAt = 0, false
	}
}

func (c *chunk) updateOpen() {
	states := c.rec.OpenStates()
	active := c.nextOpenAt
	if active == nil {
		active = make(map[int]int64, len(states))
	} else {
		clear(active)
	}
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
	c.nextOpenAt, c.openAt = c.openAt, active
	if len(states) == 0 {
		c.pendingAt, c.hasPendingAt = 0, false
	} else {
		c.pendingAt, c.hasPendingAt = active[states[0].Line], true
	}
}

// read — законченные ожидания из [s.Offset, конец последней целой строки) файла f и сколько байт прочитано. Дальше
// limit байт — только пока ожидание открыто: кусок кончается на строке без открытых, и следующий кусок
// продолжает с неё же.
func (p *Pass) readWithReader(f Source, s *File, now time.Time, limit int64, reader *bufio.Reader) ([]Wait, int64, error) {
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
	pos, err := scan(c, rd, from, f.size, limit, reader)
	if err != nil {
		return nil, pos - from, fmt.Errorf("транскрипт %s: %w", f.Key, err)
	}
	next := pos
	open := c.rec.OpenStates()
	if expired, ok := p.expired(c.rec, now); ok {
		c.keep(expired)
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

func scan(c *chunk, rd io.ReaderAt, from, size, limit int64, reader *bufio.Reader) (int64, error) {
	reader.Reset(io.NewSectionReader(rd, from, max(size-from, 0)))
	pos := from
	for pos-from < limit || c.open() {
		raw, err := reader.ReadSlice('\n')
		if errors.Is(err, bufio.ErrBufferFull) {
			raw, err = readLong(reader, raw)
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
		At: w.Start, End: w.End, Runner: f.Runner, Session: f.Session, Project: f.Project, Name: name,
		How: w.How, Class: w.Class, Command: w.Command, Calls: w.Calls, Repeats: w.Repeats, Tokens: w.Tokens,
		Outcome: w.Outcome,
	}
	if f.Runner != RunnerCodex {
		out.Agent = f.Agent
	}
	if !w.End.IsZero() {
		out.Ms = w.End.Sub(w.Start).Milliseconds()
	}
	return out
}
