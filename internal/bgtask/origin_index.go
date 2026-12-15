package bgtask

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/aiseeq/aguard/internal/transcriptcrc"
)

// originIndex keeps file positions, rather than every transcript command.
type originIndex struct {
	info      os.FileInfo
	offset    int64
	tail      []byte
	uses      map[string]usePosition
	results   map[string]indexedResult
	resolved  map[string]Origin
	readBytes int64
	tailCRC   uint64
	sealed    bool
}
type usePosition struct {
	offset int64
	length int
}
type indexedResult struct {
	useID string
	auto  bool
}

func newOriginIndex(info os.FileInfo) *originIndex {
	return &originIndex{info: info, uses: make(map[string]usePosition), results: make(map[string]indexedResult), resolved: make(map[string]Origin)}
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
	ID        string `json:"id"`
	ToolUseID string `json:"tool_use_id"`
	Input     struct {
		Command     originText `json:"command"`
		Description originText `json:"description"`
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

func indexOriginLine(line []byte, start int64, uses map[string]usePosition, results map[string]indexedResult) {
	if !bytes.Contains(line, []byte(`"tool_use"`)) && !bytes.Contains(line, []byte(`"backgroundTaskId"`)) {
		return
	}
	ev, ok := parseOriginLine(line)
	blocks := ev.Message.Content
	if !ok {
		return
	}
	for _, b := range blocks {
		if b.Type == "tool_use" && b.ID != "" {
			if _, ok := uses[b.ID]; !ok {
				uses[b.ID] = usePosition{offset: start, length: len(line)}
			}
		}
	}
	var result struct {
		ID       string `json:"backgroundTaskId"`
		TimedOut int64  `json:"timedOutAfterMs"`
	}
	if json.Unmarshal(ev.ToolUseResult, &result) != nil || result.ID == "" {
		return
	}
	if _, ok := results[result.ID]; ok {
		return
	}
	for _, b := range blocks {
		if b.Type == "tool_result" {
			results[result.ID] = indexedResult{useID: b.ToolUseID, auto: result.TimedOut > 0}
			return
		}
	}
}

func (idx *originIndex) partial() (map[string]usePosition, map[string]indexedResult) {
	if len(idx.tail) == 0 {
		return nil, nil
	}
	uses := make(map[string]usePosition)
	results := make(map[string]indexedResult)
	indexOriginLine(idx.tail, idx.offset-int64(len(idx.tail)), uses, results)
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
		if result, ok := idx.results[id]; ok {
			if _, ok := idx.uses[result.useID]; ok {
				return nil, nil, nil
			}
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
		start := idx.offset - int64(len(idx.tail))
		line, readErr := r.ReadBytes('\n')
		idx.offset += int64(len(line))
		if len(idx.tail) > 0 {
			line = append(idx.tail, line...)
			idx.tail = nil
		}
		if len(line) > 0 {
			if line[len(line)-1] == '\n' {
				indexOriginLine(line, start, idx.uses, idx.results)
			} else {
				idx.tail = line
			}
		}
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			return nil, nil, fmt.Errorf("транскрипт %s: %w", file, readErr)
		}
		if errors.Is(readErr, io.EOF) {
			uses, results = idx.partial()
			return uses, results, nil
		}
		if id != "" {
			if result, ok := idx.results[id]; ok {
				if _, ok := idx.uses[result.useID]; ok {
					return nil, nil, nil
				}
			}
		}
	}
}

// readUse rereads only the indexed line once, then the caller caches the resolved origin.
func (idx *originIndex) readUse(file, id string, pos usePosition) (block, error) {
	var line []byte
	tailStart := idx.offset - int64(len(idx.tail))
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
		reset = !os.SameFile(idx.info, info) || info.Size() < idx.offset || !idx.sealed && idx.offset > 0
		if !reset && (!idx.info.ModTime().Equal(info.ModTime()) || idx.info.Size() != info.Size()) {
			if info.Size() == idx.info.Size() {
				reset = true
			} else if idx.offset > 0 {
				f, err := os.Open(file)
				if errors.Is(err, os.ErrNotExist) {
					delete(c.indexes, file)
					return nil, nil
				}
				if err != nil {
					return nil, fmt.Errorf("открыть транскрипт %s: %w", file, err)
				}
				sum, n, checkErr := transcriptcrc.At(f, max(0, idx.offset-512), idx.offset)
				_ = f.Close()
				idx.readBytes += n
				if checkErr != nil && !errors.Is(checkErr, transcriptcrc.Short) {
					return nil, checkErr
				}
				reset = checkErr != nil || sum != idx.tailCRC
			}
		}
	}
	if reset {
		idx = newOriginIndex(info)
		c.indexes[file] = idx
	}
	idx.info = info
	return idx, nil
}
