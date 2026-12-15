package bgtask

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type countReader struct {
	io.Reader
	n *int64
}

func (r countReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	*r.n += int64(n)
	return n, err
}

// oldOriginRead reproduces the previous per-task search and its second scan.
func oldOriginRead(path, id string, positions map[string]int64, count *int64) (Origin, error) {
	scan := func(from int64, want []byte, visit func([]byte) bool) (int64, error) {
		f, err := os.Open(path)
		if err != nil {
			return from, err
		}
		defer f.Close()
		if _, err = f.Seek(from, io.SeekStart); err != nil {
			return from, err
		}
		r := bufio.NewReaderSize(countReader{f, count}, 1<<20)
		for {
			line, e := r.ReadBytes('\n')
			if bytes.Contains(line, want) && !visit(line) {
				return from, nil
			}
			if len(line) > 0 && line[len(line)-1] == '\n' {
				from += int64(len(line))
			}
			if e == io.EOF {
				return from, nil
			}
			if e != nil {
				return from, e
			}
		}
	}
	var o Origin
	var useID string
	next, err := scan(positions[id], []byte(`"backgroundTaskId":"`+id+`"`), func(line []byte) bool {
		var ev event
		if json.Unmarshal(line, &ev) != nil {
			return true
		}
		var res struct {
			ID       string `json:"backgroundTaskId"`
			TimedOut int64  `json:"timedOutAfterMs"`
		}
		if json.Unmarshal(ev.ToolUseResult, &res) != nil || res.ID != id {
			return true
		}
		var blocks []block
		if json.Unmarshal(ev.Message.Content, &blocks) != nil {
			return true
		}
		for _, b := range blocks {
			if b.Type == "tool_result" {
				o.Found = true
				o.Auto = res.TimedOut > 0
				useID = b.ToolUseID
				return false
			}
		}
		return true
	})
	positions[id] = next
	if err != nil || !o.Found {
		return o, err
	}
	_, err = scan(0, []byte(`"id":"`+useID+`"`), func(line []byte) bool {
		var ev event
		if json.Unmarshal(line, &ev) != nil {
			return true
		}
		var blocks []block
		if json.Unmarshal(ev.Message.Content, &blocks) != nil {
			return true
		}
		for _, b := range blocks {
			if b.Type == "tool_use" && b.ID == useID {
				o.Command = b.Input.Command
				o.Description = b.Input.Description
				return false
			}
		}
		return true
	})
	return o, err
}

func TestOriginReadVolume(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "project", "session.jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	line := `{"padding":"` + strings.Repeat("x", 1024) + `"}` + "\n"
	for i := 0; i < 128; i++ {
		b.WriteString(line)
	}
	var indexedLines int
	for i := 0; i < 3; i++ {
		n, _ := fmt.Fprintf(&b, "{\"message\":{\"content\":[{\"type\":\"tool_use\",\"id\":\"u%d\",\"input\":{\"command\":\"cmd%d\"}}]}}\n", i, i)
		indexedLines += n
		fmt.Fprintf(&b, "{\"message\":{\"content\":[{\"type\":\"tool_result\",\"tool_use_id\":\"u%d\"}]},\"toolUseResult\":{\"backgroundTaskId\":\"b%d\"}}\n", i, i)
	}
	if err := os.WriteFile(path, []byte(b.String()), 0600); err != nil {
		t.Fatal(err)
	}
	c := &OriginCache{}
	positions := map[string]int64{}
	var before int64
	for pass := 0; pass < 5; pass++ {
		for i := 0; i < 3; i++ {
			id := fmt.Sprintf("b%d", i)
			old, err := oldOriginRead(path, id, positions, &before)
			if err != nil {
				t.Fatal(err)
			}
			task := &Task{ID: id, Output: fmt.Sprintf("/tmp/project/session/tasks/%s.output", id)}
			got, err := FindOrigin(root, task, c)
			if err != nil || !got.Found || got.Command != fmt.Sprintf("cmd%d", i) || got.Command != old.Command {
				t.Fatalf("pass %d task %d: %+v old=%+v %v", pass, i, got, old, err)
			}
		}
	}
	after := c.indexes[path].readBytes
	t.Logf("fixture=%d bytes, five passes x three tasks: before=%d after=%d bytes", b.Len(), before, after)
	if after != int64(b.Len()+indexedLines) || before <= after {
		t.Fatalf("unexpected read volume: before=%d after=%d", before, after)
	}
}
