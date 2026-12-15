package bgtask

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/aiseeq/aguard/internal/transcriptcrc"
)

// originIndex keeps file positions, rather than every transcript command.
type originIndex struct {
	info           os.FileInfo
	offset         int64
	tail           []byte
	tailSize       int64
	tailCandidate  bool
	tailSuffix     []byte
	partialUses    map[string]usePosition
	partialResults map[string]indexedResult
	uses           map[string]usePosition
	results        map[string]indexedResult
	resolved       map[string]Origin
	resolvedBytes  int
	transient      map[string]bool
	missingUses    map[string]bool
	missingResults map[string]bool
	overflow       bool
	readBytes      int64
	tailCRC        uint64
	sealed         bool
}
type usePosition struct {
	offset int64
	length int
}
type indexedResult struct {
	useID   string
	at      int64
	auto    bool
	longUse bool
}

func newOriginIndex(info os.FileInfo) *originIndex {
	return &originIndex{info: info, uses: make(map[string]usePosition), results: make(map[string]indexedResult), resolved: make(map[string]Origin), transient: make(map[string]bool), missingUses: make(map[string]bool), missingResults: make(map[string]bool)}
}

// Resolved command text is limited separately from the number of indexed IDs.
const maxOriginResolvedBytes = 1 << 20

func (idx *originIndex) forgetOrigin(id string) {
	if old, ok := idx.resolved[id]; ok {
		idx.resolvedBytes -= len(id) + len(old.Command) + len(old.Description)
		delete(idx.resolved, id)
	}
	delete(idx.transient, id)
}

func (idx *originIndex) rememberOrigin(id string, origin Origin, transient bool) {
	cost := len(id) + len(origin.Command) + len(origin.Description)
	if cost > maxOriginResolvedBytes {
		return
	}
	idx.forgetOrigin(id)
	for len(idx.resolved) >= maxOriginEntries || idx.resolvedBytes+cost > maxOriginResolvedBytes {
		for old := range idx.resolved {
			idx.forgetOrigin(old)
			break
		}
	}
	idx.resolved[id] = origin
	idx.resolvedBytes += cost
	if transient {
		idx.transient[id] = true
	}
}

// originText validates a JSON string without retaining its contents during indexing.
type originText struct{}

func (*originText) UnmarshalJSON(raw []byte) error {
	if len(raw) == 0 || (raw[0] != '"' && !bytes.Equal(raw, []byte("null"))) {
		return errors.New("expected string")
	}
	return nil
}

type parsedOriginBlock struct {
	Type      string `json:"type"`
	Name      string `json:"name"`
	ID        string `json:"id"`
	ToolUseID string `json:"tool_use_id"`
	Input     struct {
		Command     originText      `json:"command"`
		Description originText      `json:"description"`
		Background  json.RawMessage `json:"run_in_background"`
	} `json:"input"`
}

type parsedOriginLine struct {
	Message struct {
		Content []parsedOriginBlock `json:"content"`
	} `json:"message"`
	ToolUseResult json.RawMessage `json:"toolUseResult"`
}

// parseOriginLine validates the same blocks for indexing and lookup.
func parseOriginLine(line []byte) (parsedOriginLine, bool) {
	var ev parsedOriginLine
	if json.Unmarshal(line, &ev) != nil {
		return ev, false
	}
	return ev, true
}

// maxOriginEntries limits each index map; old entries can be rediscovered on demand.
const maxOriginEntries = 32768

// Linux task output names cap task IDs below this length; longer tool IDs use disk lookup.
const maxOriginIDBytes = 256

func makeOriginRoom[K comparable, V any](m map[K]V) {
	if len(m) < maxOriginEntries {
		return
	}
	for k := range m {
		delete(m, k)
		return
	}
}

func indexOriginLine(line []byte, start int64, uses map[string]usePosition, results map[string]indexedResult) {
	if !bytes.Contains(line, []byte(`"run_in_background"`)) && !bytes.Contains(line, []byte(`"backgroundTaskId"`)) {
		return
	}
	ev, ok := parseOriginLine(line)
	blocks := ev.Message.Content
	if !ok {
		return
	}
	for _, b := range blocks {
		if b.Type == "tool_use" && b.Name == "Bash" && bytes.Equal(b.Input.Background, []byte("true")) && b.ID != "" && len(b.ID) <= maxOriginIDBytes {
			if _, ok := uses[b.ID]; !ok {
				makeOriginRoom(uses)
				uses[b.ID] = usePosition{offset: start, length: len(line)}
			}
		}
	}
	var result struct {
		ID       string `json:"backgroundTaskId"`
		TimedOut int64  `json:"timedOutAfterMs"`
	}
	if json.Unmarshal(ev.ToolUseResult, &result) != nil || result.ID == "" || len(result.ID) > maxOriginIDBytes {
		return
	}
	if _, ok := results[result.ID]; ok {
		return
	}
	for _, b := range blocks {
		if b.Type == "tool_result" {
			makeOriginRoom(results)
			useID := b.ToolUseID
			longUse := len(useID) > maxOriginIDBytes
			if longUse {
				useID = ""
			}
			results[result.ID] = indexedResult{useID: useID, auto: result.TimedOut > 0, at: start, longUse: longUse}
			return
		}
	}
}

const originTailLimit = 64 << 10

func originCandidate(line []byte) bool {
	return bytes.Contains(line, []byte(`"run_in_background"`)) || bytes.Contains(line, []byte(`"backgroundTaskId"`))
}

func (idx *originIndex) partial() (map[string]usePosition, map[string]indexedResult) {
	if idx.tailSize == 0 {
		return nil, nil
	}
	if idx.tail == nil {
		return idx.partialUses, idx.partialResults
	}
	uses := make(map[string]usePosition)
	results := make(map[string]indexedResult)
	indexOriginLine(idx.tail, idx.offset-idx.tailSize, uses, results)
	return uses, results
}

type originCountingReader struct {
	io.Reader
	count *int64
}

func (r originCountingReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	*r.count += int64(n)
	return n, err
}

// read is the complete index operation used by the opt-in heap measurement.
func (idx *originIndex) read(file string) (map[string]usePosition, map[string]indexedResult, error) {
	return idx.readUntil(file, "")
}

func (idx *originIndex) readUntil(file, id string) (uses map[string]usePosition, results map[string]indexedResult, retErr error) {
	if id != "" {
		if _, ok := idx.results[id]; ok {
			return nil, nil, nil
		}
	}
	if idx.info.Size() == idx.offset {
		uses, results = idx.partial()
		return uses, results, nil
	}
	f, err := os.Open(file)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("транскрипт %s: %w", file, err)
	}
	defer f.Close()
	defer func() {
		if retErr != nil {
			idx.sealed = false
			return
		}
		sum, n, err := transcriptcrc.At(f, max(0, idx.offset-512), idx.offset)
		idx.readBytes += n
		if err != nil {
			idx.sealed = false
			retErr = err
			return
		}
		idx.tailCRC, idx.sealed = sum, true
	}()
	if _, err = f.Seek(idx.offset, io.SeekStart); err != nil {
		return nil, nil, fmt.Errorf("транскрипт %s: %w", file, err)
	}
	r := bufio.NewReaderSize(originCountingReader{f, &idx.readBytes}, 64<<10)
	for {
		line, readErr := r.ReadSlice('\n')
		if err := idx.consumeLine(f, file, line, readErr); err != nil {
			return nil, nil, err
		}
		if errors.Is(readErr, bufio.ErrBufferFull) {
			continue
		}
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			return nil, nil, fmt.Errorf("транскрипт %s: %w", file, readErr)
		}
		if errors.Is(readErr, io.EOF) {
			uses, results = idx.partial()
			return uses, results, nil
		}
		if id != "" {
			if _, ok := idx.results[id]; ok {
				return nil, nil, nil
			}
		}
	}

}

// consumeLine updates the bounded partial-line state and the two indexes.
func (idx *originIndex) consumeLine(f *os.File, file string, line []byte, readErr error) error {
	start := idx.offset - idx.tailSize
	suffix := append([]byte(nil), line[max(0, len(line)-32):]...)
	idx.offset += int64(len(line))
	candidate := idx.tailCandidate || originCandidate(line)
	if len(idx.tailSuffix) > 0 {
		candidate = candidate || originCandidate(append(append([]byte(nil), idx.tailSuffix...), line[:min(len(line), 32)]...))
	}
	if idx.tailSize > 0 {
		if idx.tail != nil {
			line = append(idx.tail, line...)
		} else if candidate && !errors.Is(readErr, bufio.ErrBufferFull) {
			line = make([]byte, int(idx.offset-start))
			n, err := f.ReadAt(line, start)
			idx.readBytes += int64(n)
			if err != nil {
				return fmt.Errorf("транскрипт %s: %w", file, err)
			}
		} else {
			line = nil
		}
	}
	complete := idx.offset > start && (len(line) > 0 && line[len(line)-1] == '\n' || len(line) == 0 && readErr == nil)
	if complete {
		if line != nil {
			if len(idx.results) >= maxOriginEntries {
				idx.overflow = true
			}
			indexOriginLine(line, start, idx.uses, idx.results)
		}
		idx.tail = nil
		idx.tailSize = 0
		idx.tailCandidate = false
		idx.tailSuffix = nil
		idx.partialUses = nil
		idx.partialResults = nil
	} else if idx.offset > start {
		idx.keepPartial(line, suffix, start, candidate)
	}

	return nil
}

func (idx *originIndex) keepPartial(line, suffix []byte, start int64, candidate bool) {

	idx.tailSize = idx.offset - start
	idx.tailCandidate = candidate
	if len(line) > 0 {
		idx.tailSuffix = append(idx.tailSuffix[:0], line[max(0, len(line)-32):]...)
	} else if len(suffix) > 0 {
		idx.tailSuffix = suffix
	}
	if idx.tailSize > originTailLimit {
		idx.tail = nil
		if line != nil {
			idx.partialUses = make(map[string]usePosition)
			idx.partialResults = make(map[string]indexedResult)
			indexOriginLine(line, start, idx.partialUses, idx.partialResults)
		}
	} else {
		idx.tail = make([]byte, len(line))
		copy(idx.tail, line)
	}
}

// findUnindexedUse finds timeout-launched calls without retaining unrelated tool IDs.
// Search backwards from the result, then forwards for transcripts where the call follows it.
func (idx *originIndex) findUnindexedUse(file, id string, at int64) (block, bool, error) {
	if idx.missingUses[id] {
		return block{}, false, nil
	}
	f, err := os.Open(file)
	if err != nil {
		return block{}, false, fmt.Errorf("транскрипт %s: %w", file, err)
	}
	defer f.Close()
	found, ok, err := idx.findUseBackward(f, id, at)
	if err != nil || ok {
		return found, ok, err
	}
	found, ok, err = idx.findUseForward(f, id, at)
	if err != nil || ok {
		return found, ok, err
	}
	if len(id) <= maxOriginIDBytes {
		makeOriginRoom(idx.missingUses)
		idx.missingUses[id] = true
	}
	return block{}, false, nil
}

func (idx *originIndex) useFromRange(f *os.File, id string, from, to int64) (block, bool, error) {
	line := make([]byte, int(to-from))
	n, err := f.ReadAt(line, from)
	idx.readBytes += int64(n)
	if err != nil {
		return block{}, false, fmt.Errorf("read transcript line: %w", err)
	}
	_, ok := parseOriginLine(line)
	if !ok {
		return block{}, false, nil
	}
	var ev event
	if json.Unmarshal(line, &ev) != nil {
		return block{}, false, nil
	}
	var blocks []block
	if json.Unmarshal(ev.Message.Content, &blocks) != nil {
		return block{}, false, nil
	}
	for _, b := range blocks {
		if b.Type == "tool_use" && b.ID == id {
			return b, true, nil
		}
	}
	return block{}, false, nil
}

// containsID handles an ID split over adjacent chunks without retaining the line.
func containsID(left, right []byte, id string) bool {
	if strings.Contains(string(left), id) || strings.Contains(string(right), id) {
		return true
	}
	n := max(0, len(id)-1)
	crossing := make([]byte, 0, min(len(left), n)+min(len(right), n))
	crossing = append(crossing, left[max(0, len(left)-n):]...)
	crossing = append(crossing, right[:min(len(right), n)]...)
	return bytes.Contains(crossing, []byte(id))
}

func (idx *originIndex) findUseBackward(f *os.File, id string, at int64) (block, bool, error) {
	lineEnd := at
	var edge []byte
	candidate := false
	for end := at; end > 0; {
		start := max(0, end-(64<<10))
		buf := make([]byte, int(end-start))
		n, err := f.ReadAt(buf, start)
		idx.readBytes += int64(n)
		if err != nil {
			return block{}, false, fmt.Errorf("read transcript backwards: %w", err)
		}
		right := len(buf)
		for {
			i := bytes.LastIndexByte(buf[:right], '\n')
			fragment := buf[i+1 : right]
			candidate = candidate || containsID(fragment, edge, id)
			if i < 0 {
				edge = append(edge[:0], fragment[:min(len(fragment), max(0, len(id)-1))]...)
				break
			}
			lineStart := start + int64(i) + 1
			if candidate {
				found, ok, err := idx.useFromRange(f, id, lineStart, lineEnd)
				if err != nil || ok {
					return found, ok, err
				}
			}
			lineEnd = start + int64(i)
			candidate = false
			edge = nil
			right = i
		}
		end = start
	}
	if candidate {
		return idx.useFromRange(f, id, 0, lineEnd)
	}
	var missing block
	return missing, false, nil
}

func (idx *originIndex) findUseForward(f *os.File, id string, at int64) (block, bool, error) {
	if _, err := f.Seek(at, io.SeekStart); err != nil {
		return block{}, false, fmt.Errorf("seek transcript: %w", err)
	}
	r := bufio.NewReaderSize(originCountingReader{f, &idx.readBytes}, 64<<10)
	start, end := at, at
	var edge []byte
	candidate := false
	for {
		fragment, err := r.ReadSlice('\n')
		end += int64(len(fragment))
		candidate = candidate || containsID(edge, fragment, id)
		if errors.Is(err, bufio.ErrBufferFull) {
			edge = append(edge[:0], fragment[max(0, len(fragment)-max(0, len(id)-1)):]...)
			continue
		}
		if err != nil && !errors.Is(err, io.EOF) {
			return block{}, false, err
		}
		if candidate {
			found, ok, readErr := idx.useFromRange(f, id, start, end)
			if readErr != nil || ok {
				return found, ok, readErr
			}
		}
		if errors.Is(err, io.EOF) {
			break
		}
		start = end
		edge = nil
		candidate = false
	}
	var missing block
	return missing, false, nil
}

// resultUseID reads unusually long tool IDs on demand instead of retaining them in the index.
func (idx *originIndex) resultUseID(file string, result indexedResult) (string, error) {
	f, err := os.Open(file)
	if err != nil {
		return "", fmt.Errorf("транскрипт %s: %w", file, err)
	}
	defer f.Close()
	if _, err := f.Seek(result.at, io.SeekStart); err != nil {
		return "", fmt.Errorf("транскрипт %s: %w", file, err)
	}
	r := bufio.NewReaderSize(originCountingReader{f, &idx.readBytes}, 64<<10)
	line, err := r.ReadBytes('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return "", fmt.Errorf("транскрипт %s: %w", file, err)
	}
	ev, ok := parseOriginLine(line)
	if !ok {
		return "", fmt.Errorf("транскрипт %s: результат изменился", file)
	}
	for _, b := range ev.Message.Content {
		if b.Type == "tool_result" {
			return b.ToolUseID, nil
		}
	}
	return "", fmt.Errorf("транскрипт %s: результат изменился", file)
}

// readUse rereads only the indexed line once, then the caller caches the resolved origin.
func (idx *originIndex) readUse(file, id string, pos usePosition) (block, error) {
	var line []byte
	tailStart := idx.offset - idx.tailSize
	if len(idx.tail) > 0 && pos.offset == tailStart {
		line = idx.tail
	} else {
		f, err := os.Open(file)
		if err != nil {
			return block{}, fmt.Errorf("транскрипт %s: %w", file, err)
		}
		defer f.Close()
		line = make([]byte, pos.length)
		n, err := f.ReadAt(line, pos.offset)
		idx.readBytes += int64(n)
		if err != nil {
			return block{}, fmt.Errorf("транскрипт %s: %w", file, err)
		}
	}
	_, ok := parseOriginLine(line)
	if !ok {
		var skipped block
		return skipped, nil
	}
	// Decode command text only for the requested line, after shared validation.
	var full event
	if err := json.Unmarshal(line, &full); err != nil {
		return block{}, fmt.Errorf("транскрипт %s: %w", file, err)
	}
	var blocks []block
	if err := json.Unmarshal(full.Message.Content, &blocks); err != nil {
		return block{}, fmt.Errorf("транскрипт %s: %w", file, err)
	}
	for _, b := range blocks {
		if b.Type == "tool_use" && b.ID == id {
			return b, nil
		}
	}
	return block{}, fmt.Errorf("транскрипт %s: вызов %s изменился", file, id)
}

func (c *OriginCache) index(file string) (*originIndex, error) {
	info, err := os.Stat(file)
	if errors.Is(err, os.ErrNotExist) {
		delete(c.indexes, file)
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("транскрипт %s: %w", file, err)
	}
	if c.indexes == nil {
		c.indexes = make(map[string]*originIndex)
	}
	idx := c.indexes[file]
	reset := idx == nil
	if !reset {
		reset, err = idx.changed(file, info)
		if errors.Is(err, os.ErrNotExist) {
			delete(c.indexes, file)
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
	}
	if reset {
		idx = newOriginIndex(info)
		c.indexes[file] = idx
	}
	idx.info = info
	return idx, nil
}

func (idx *originIndex) changed(file string, info os.FileInfo) (bool, error) {
	if !os.SameFile(idx.info, info) || info.Size() < idx.offset || info.Size() < idx.info.Size() || !idx.sealed && idx.offset > 0 {
		return true, nil
	}
	if idx.info.ModTime().Equal(info.ModTime()) && idx.info.Size() == info.Size() {
		return false, nil
	}
	clear(idx.missingUses)
	clear(idx.missingResults)
	for id := range idx.transient {
		idx.forgetOrigin(id)
	}
	if info.Size() == idx.info.Size() {
		return true, nil
	}
	if idx.offset == 0 {
		return false, nil
	}
	f, err := os.Open(file)
	if err != nil {
		return false, fmt.Errorf("открыть транскрипт %s: %w", file, err)
	}
	defer f.Close()
	sum, n, checkErr := transcriptcrc.At(f, max(0, idx.offset-512), idx.offset)
	idx.readBytes += n
	if checkErr != nil && !errors.Is(checkErr, transcriptcrc.Short) {
		return false, checkErr
	}
	return checkErr != nil || sum != idx.tailCRC, nil
}
