package prune

import (
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/aiseeq/akit/v2/grown"
	"github.com/aiseeq/akit/v2/session"
)

// scratchpadDirectoryRE finds the record in which a session names its scratchpad.
var scratchpadDirectoryRE = regexp.MustCompile(`"scratchpadDirectory"\s*:\s*"([^"\n]*)"`)

// ownerRecordOverlap covers a scratchpadDirectory record split between two reads: a path is at most PATH_MAX.
const ownerRecordOverlap = 4096 + 64

// ownerTranscripts remembers, for the pass, what each live transcript has already named, so a recheck reads only the growth.
type ownerTranscripts map[string]*ownerTranscript

type ownerTranscript struct {
	read int64
	mark grown.Mark
	keys map[string]bool
}

// liveKeys holds the live session IDs, their derived scratchpad names and the scratchpads named by their main and
// subagent transcripts: a fork keeps working in the folder of its parent.
func (t *ownerTranscripts) liveKeys(projects string, live map[string]bool, yield func() error) (map[string]bool, error) {
	if *t == nil {
		*t = ownerTranscripts{}
	}
	keys := make(map[string]bool, len(live)*2)
	entries, err := os.ReadDir(projects)
	if err != nil {
		return nil, fmt.Errorf("read projects for live scratchpads: %w", err)
	}
	for id, alive := range live {
		if !alive {
			continue
		}
		id = strings.ToLower(id)
		keys[id] = true
		keys[scratchpadRefPrefix+session.ScratchpadNumber(id)] = true
		for _, project := range entries {
			if !project.IsDir() || !strings.HasPrefix(project.Name(), "-") {
				continue
			}
			dir := filepath.Join(projects, project.Name())
			paths := []string{filepath.Join(dir, id+".jsonl")}
			subs, err := os.ReadDir(filepath.Join(dir, id, "subagents"))
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				return nil, fmt.Errorf("read live subagent transcripts: %w", err)
			}
			for _, sub := range subs {
				if sub.Type().IsRegular() && strings.HasSuffix(sub.Name(), ".jsonl") {
					paths = append(paths, filepath.Join(dir, id, "subagents", sub.Name()))
				}
			}
			for _, path := range paths {
				if err := yield(); err != nil {
					return nil, err
				}
				if err := t.scan(path, keys); err != nil && !errors.Is(err, os.ErrNotExist) {
					return nil, fmt.Errorf("read live transcript: %w", err)
				}
			}
		}
	}
	return keys, nil
}

func (t ownerTranscripts) scan(path string, keys map[string]bool) (err error) {
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("open transcript: %w", err)
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	info, err := f.Stat()
	if err != nil {
		return fmt.Errorf("stat transcript: %w", err)
	}
	known := t[path]
	if known != nil {
		state, err := known.mark.Check(f)
		if err != nil {
			return fmt.Errorf("compare transcript: %w", err)
		}
		if state == grown.Rewritten || state == grown.Another {
			known = nil
		}
	}
	if known == nil {
		known = &ownerTranscript{keys: map[string]bool{}}
		t[path] = known
	}
	if info.Size() > known.read {
		start := max(0, known.read-ownerRecordOverlap)
		if _, err := f.Seek(start, io.SeekStart); err != nil {
			return fmt.Errorf("seek transcript: %w", err)
		}
		buf, kept := make([]byte, 1<<20), 0
		for known.read = start; ; {
			n, readErr := f.Read(buf[kept:])
			known.read += int64(n)
			data := buf[:kept+n]
			for _, match := range scratchpadDirectoryRE.FindAllSubmatch(data, -1) {
				switch pad, _ := session.ParseScratchpad(string(match[1])); {
				case pad.Number != "":
					known.keys[scratchpadRefPrefix+pad.Number] = true
				case pad.ID != "":
					known.keys[pad.ID] = true
				}
			}
			if readErr == io.EOF {
				break
			}
			if readErr != nil {
				known.read = 0 // the next check rereads the whole file
				return fmt.Errorf("read transcript: %w", readErr)
			}
			kept = copy(buf, data[max(0, len(data)-ownerRecordOverlap):])
		}
	}
	if known.mark, err = grown.Of(f, known.read); err != nil { // cut while it was read: the next check rereads it
		delete(t, path)
		return fmt.Errorf("mark transcript: %w", err)
	}
	maps.Copy(keys, known.keys)
	return nil
}
