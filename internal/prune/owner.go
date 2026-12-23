package prune

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

const ownerTranscriptLimit = 1 << 20

// ScratchpadNumber is the decimal scratchpad directory name for a Claude session ID.
func ScratchpadNumber(id string) string {
	sum := sha256.Sum256([]byte(id))
	return fmt.Sprintf("%012d", binary.BigEndian.Uint64(sum[:8])%1_000_000_000_000)
}

// liveScratchpadKeys includes the session IDs, their derived scratchpad names, and names
// explicitly recorded by live main or subagent transcript headers.
func liveScratchpadKeys(projects string, live map[string]bool, yield func() error) (map[string]bool, error) {
	keys := make(map[string]bool, len(live)*2)
	for id := range live {
		id = strings.ToLower(id)
		keys[id] = true
		keys["claude-1000/s/"+ScratchpadNumber(id)] = true
	}
	entries, err := os.ReadDir(projects)
	if err != nil {
		return nil, fmt.Errorf("read projects for live scratchpads: %w", err)
	}
	for _, project := range entries {
		if !project.IsDir() || !strings.HasPrefix(project.Name(), "-") {
			continue
		}
		for id := range live {
			id = strings.ToLower(id)
			main := filepath.Join(projects, project.Name(), id+".jsonl")
			if info, err := os.Stat(main); err == nil && info.Mode().IsRegular() {
				found, err := scanOwnerTranscript(main, keys)
				if err != nil {
					return nil, err
				}
				if info.Size() > ownerTranscriptLimit && !found {
					keys["owner:uncertain"] = true
				}
			} else if err != nil && !os.IsNotExist(err) {
				return nil, fmt.Errorf("stat live transcript: %w", err)
			}
			subdir := filepath.Join(projects, project.Name(), id, "subagents")
			subs, err := os.ReadDir(subdir)
			if os.IsNotExist(err) {
				continue
			}
			if err != nil {
				return nil, fmt.Errorf("read live subagent transcripts: %w", err)
			}
			for _, sub := range subs {
				if sub.Type().IsRegular() && strings.HasSuffix(sub.Name(), ".jsonl") {
					path := filepath.Join(subdir, sub.Name())
					found, err := scanOwnerTranscript(path, keys)
					if err != nil {
						return nil, err
					}
					if info, err := sub.Info(); err == nil && info.Size() > ownerTranscriptLimit && !found {
						keys["owner:uncertain"] = true
					}
				}
			}
		}
	}
	return keys, nil
}

func scanOwnerTranscript(path string, keys map[string]bool) (bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return false, fmt.Errorf("open live transcript: %w", err)
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, ownerTranscriptLimit))
	if err != nil {
		return false, fmt.Errorf("read live transcript: %w", err)
	}
	matches := scratchpadDirectoryRE.FindAllSubmatch(data, -1)
	for _, match := range matches {
		keys["claude-1000/s/"+string(match[1])] = true
	}
	return len(matches) > 0, nil
}
