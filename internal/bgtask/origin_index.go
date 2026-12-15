package bgtask

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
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

func indexOriginLine(line []byte, start int64, uses map[string]usePosition, results map[string]indexedResult) {
	if !bytes.Contains(line, []byte(`"tool_use"`)) && !bytes.Contains(line, []byte(`"backgroundTaskId"`)) {
		return
	}
	var ev struct {
		Message struct {
			Content []struct {
				Type      string `json:"type"`
				ID        string `json:"id"`
				ToolUseID string `json:"tool_use_id"`
			} `json:"content"`
		} `json:"message"`
		ToolUseResult json.RawMessage `json:"toolUseResult"`
	}
	if json.Unmarshal(line, &ev) != nil {
		return
	}
	blocks := ev.Message.Content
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

func (idx *originIndex) read(file string) (map[string]usePosition, map[string]indexedResult, error) {
	if idx.info.Size() == idx.offset {
		uses, results := idx.partial()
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
	if _, err = f.Seek(idx.offset, io.SeekStart); err != nil {
		return nil, nil, fmt.Errorf("транскрипт %s: %w", file, err)
	}
	r := bufio.NewReaderSize(f, 1<<20)
	for {
		start := idx.offset - int64(len(idx.tail))
		line, readErr := r.ReadBytes('\n')
		idx.readBytes += int64(len(line))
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
		if errors.Is(readErr, io.EOF) {
			uses, results := idx.partial()
			return uses, results, nil
		}
		if readErr != nil {
			return nil, nil, fmt.Errorf("транскрипт %s: %w", file, readErr)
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
	var ev event
	if err := json.Unmarshal(line, &ev); err != nil {
		return block{}, fmt.Errorf("транскрипт %s: %w", file, err)
	}
	var blocks []block
	if err := json.Unmarshal(ev.Message.Content, &blocks); err != nil {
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
	if idx == nil || !os.SameFile(idx.info, info) || info.Size() < idx.offset {
		idx = newOriginIndex(info)
		c.indexes[file] = idx
	}
	idx.info = info
	return idx, nil
}
