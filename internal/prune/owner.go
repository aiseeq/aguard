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
)

// scratchpadDirectoryRE: a session folder is <root>/s/<number> or, in the older layout, <root>/-<project>/<UUID>.
var scratchpadDirectoryRE = regexp.MustCompile(`"scratchpadDirectory"\s*:\s*"[^"\n]*/` + regexp.QuoteMeta(strings.TrimSuffix(scratchpadRefPrefix, "s/")) +
	`(?:s/([0-9]{12})|-[^/"\n]*/([0-9A-Fa-f]{8}(?:-[0-9A-Fa-f]{4}){3}-[0-9A-Fa-f]{12}))(?:/[^"\n]*)?"`)

// ScratchpadOwners derives owners from UUID directory names and transcript filenames on disk: a claude-1000/s/<N> folder
// gives its sessions, a session gives its project folder. That is the folder of its transcript; a session without one
// may have folders in several projects, then the first by name.
func ScratchpadOwners(projects string) (map[string]map[string]string, error) {
	owners := map[string]map[string]string{}
	entries, err := os.ReadDir(projects)
	if err != nil {
		return nil, fmt.Errorf("read projects for scratchpad owners: %w", err)
	}
	add := func(id, project string, transcript bool) {
		id = strings.ToLower(id)
		if !uuidRE.MatchString(id) {
			return
		}
		key := scratchpadRefPrefix + ScratchpadNumber(id)
		if owners[key] == nil {
			owners[key] = map[string]string{}
		}
		if owners[key][id] == "" || transcript {
			owners[key][id] = project
		}
	}
	for _, project := range entries {
		if !project.IsDir() || !strings.HasPrefix(project.Name(), "-") {
			continue
		}
		dir := filepath.Join(projects, project.Name())
		files, err := os.ReadDir(dir)
		if err != nil {
			return nil, fmt.Errorf("read project for scratchpad owners: %w", err)
		}
		for _, file := range files {
			name := strings.ToLower(file.Name())
			if file.IsDir() && uuidRE.MatchString(name) {
				add(name, project.Name(), false)
			}
			if file.Type().IsRegular() && strings.HasSuffix(name, ".jsonl") {
				add(strings.TrimSuffix(name, ".jsonl"), project.Name(), true)
			}
		}
	}
	return owners, nil
}

// ownerRecordOverlap covers a scratchpadDirectory record split between two reads: a path is at most PATH_MAX.
const ownerRecordOverlap = 4096 + 64

// ownerTranscripts remembers, for the pass, what each live transcript has already named, so a recheck reads only the growth.
type ownerTranscripts map[string]*ownerTranscript

type ownerTranscript struct {
	read int64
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
		keys[scratchpadRefPrefix+ScratchpadNumber(id)] = true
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
		return err
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	known := t[path]
	if known == nil || info.Size() < known.read {
		known = &ownerTranscript{keys: map[string]bool{}}
		t[path] = known
	}
	if info.Size() > known.read {
		start := max(0, known.read-ownerRecordOverlap)
		if _, err := f.Seek(start, io.SeekStart); err != nil {
			return err
		}
		buf, kept := make([]byte, 1<<20), 0
		for known.read = start; ; {
			n, readErr := f.Read(buf[kept:])
			known.read += int64(n)
			data := buf[:kept+n]
			for _, match := range scratchpadDirectoryRE.FindAllSubmatch(data, -1) {
				if len(match[1]) > 0 {
					known.keys[scratchpadRefPrefix+string(match[1])] = true
				} else {
					known.keys[strings.ToLower(string(match[2]))] = true
				}
			}
			if readErr == io.EOF {
				break
			}
			if readErr != nil {
				known.read = 0 // the next check rereads the whole file
				return readErr
			}
			kept = copy(buf, data[max(0, len(data)-ownerRecordOverlap):])
		}
	}
	maps.Copy(keys, known.keys)
	return nil
}
