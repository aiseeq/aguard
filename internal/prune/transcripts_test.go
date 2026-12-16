package prune

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const indexSession = "88888888-8888-4888-8888-888888888888"

// indexWorld: one main transcript of indexSession with filler lines and a projects dir; returns projects and the transcript path.
func indexWorld(t *testing.T, body string) (home, projects, path string) {
	t.Helper()
	home = t.TempDir()
	projects = filepath.Join(home, "projects")
	path = filepath.Join(projects, "-p", indexSession+".jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return home, projects, path
}

func fillerLines(n int) string {
	return strings.Repeat(`{"type":"assistant","message":"routine work without paths"}`+"\n", n)
}

func appendFile(t *testing.T, path, text string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(text); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

func indexSince(t *testing.T) time.Time {
	t.Helper()
	return time.Now().Add(-7 * 24 * time.Hour)
}

// TestTranscriptIndexSecondPassReadsOnlyGrowth: a saved index makes the next pass read only the appended part
// (plus the overlap before it), and what that part names is found.
func TestTranscriptIndexSecondPassReadsOnlyGrowth(t *testing.T) {
	body := scratchpadAttachment("123456789012") + fillerLines(4000)
	home, projects, path := indexWorld(t, body)
	state := filepath.Join(t.TempDir(), "state", "transcripts.json")
	first, err := NewReferencesState(t.Context(), home, projects, state, indexSince(t), nil)
	if err != nil {
		t.Fatal(err)
	}
	if first.TranscriptBytesRead() < int64(len(body)) {
		t.Fatalf("first pass read %d bytes of %d", first.TranscriptBytesRead(), len(body))
	}
	if !first.ScratchpadOwners()["claude-1000/s/123456789012"][indexSession] {
		t.Fatalf("owner missing: %v", first.ScratchpadOwners())
	}
	second, err := NewReferencesState(t.Context(), home, projects, state, indexSince(t), nil)
	if err != nil {
		t.Fatal(err)
	}
	if second.TranscriptBytesRead() != 0 {
		t.Fatalf("unchanged transcript: second pass read %d bytes", second.TranscriptBytesRead())
	}
	if !second.ScratchpadOwners()["claude-1000/s/123456789012"][indexSession] || !second.TranscriptIDs()[indexSession] {
		t.Fatalf("saved index lost what the file names: owners=%v ids=%v", second.ScratchpadOwners(), second.TranscriptIDs())
	}
	grown := transcriptMessage("user", "claude-tmp/claude-1000/s/210987654321/out and claude-tmp/claude-1000/-p/"+oldID+"/x")
	appendFile(t, path, grown)
	third, err := NewReferencesState(t.Context(), home, projects, state, indexSince(t), nil)
	if err != nil {
		t.Fatal(err)
	}
	if read := third.TranscriptBytesRead(); read > int64(len(grown))+4096+3*transcriptOverlap {
		t.Fatalf("grown transcript: pass read %d bytes for %d appended", read, len(grown))
	}
	ids := third.TranscriptIDs()
	if !ids["claude-1000/s/210987654321"] || !ids[oldID] || !third.ScratchpadOwners()["claude-1000/s/123456789012"][indexSession] {
		t.Fatalf("appended mentions or earlier owner missing: ids=%v owners=%v", ids, third.ScratchpadOwners())
	}
}

func TestTranscriptIndexDropsOldMentionRuleVersion(t *testing.T) {
	const mentioned = "abcdefab-cdef-4abc-8def-abcdefabcdef"
	home := t.TempDir()
	projects := filepath.Join(home, "projects")
	path := filepath.Join(projects, "-p", indexSession+".jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	state := filepath.Join(home, "index.json")
	oldRule := `{"type":"user","message":{"content":"claude-tmp/claude-1000/-p/` + mentioned + `/brief.md"}}` + "\n"
	if err := os.WriteFile(path, []byte(oldRule), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewReferencesState(t.Context(), home, projects, state, indexSince(t), nil); err != nil {
		t.Fatal(err)
	}
	current := `{"type":"user","message":{"content":[{"type":"tool_result","content":"claude-tmp/claude-1000/-p/` + mentioned + `/brief.md"}]}}` + "\n"
	if err := os.WriteFile(path, []byte(current), 0o600); err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(state)
	if err != nil {
		t.Fatal(err)
	}
	var saved savedTranscriptIndex
	if err := json.Unmarshal(body, &saved); err != nil {
		t.Fatal(err)
	}
	saved.Version = 6
	body, err = json.Marshal(saved)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(state, body, 0o600); err != nil {
		t.Fatal(err)
	}
	refs, err := NewReferencesState(t.Context(), home, projects, state, indexSince(t), nil)
	if err != nil {
		t.Fatal(err)
	}
	if refs.IndexDropped() == "" || refs.TranscriptIDs()[mentioned] {
		t.Fatalf("old rule index reused or tool result retained: dropped=%q mentions=%v", refs.IndexDropped(), refs.TranscriptIDs())
	}
}

func TestTranscriptIndexReplacesIncompleteTailMentionsOnCompletion(t *testing.T) {
	pathText := "claude-tmp/claude-1000/-p/" + oldID + "/brief.md"
	line := `{"type":"user","message":{"content":[{"type":"tool_result","content":"` + pathText + `"}]}}`
	home, projects, transcript := indexWorld(t, strings.TrimSuffix(line, "]}}"))
	state := filepath.Join(home, "index.json")
	refs, err := NewReferencesState(t.Context(), home, projects, state, indexSince(t), nil)
	if err != nil {
		t.Fatal(err)
	}
	if !refs.TranscriptIDs()[oldID] {
		t.Fatalf("incomplete raw tail did not conservatively protect path: %v", refs.TranscriptIDs())
	}
	appendFile(t, transcript, "]}}\n")
	refs, err = NewReferencesState(t.Context(), home, projects, state, indexSince(t), nil)
	if err != nil {
		t.Fatal(err)
	}
	if refs.TranscriptIDs()[oldID] {
		t.Fatalf("completed tool_result kept a raw-tail mention: %v", refs.TranscriptIDs())
	}
}

// TestTranscriptIndexRereadsReplacedTruncatedOrRewrittenFile: another inode, a shorter file, or other bytes
// before the indexed offset make the file read from the start, and what it no longer names is dropped.
func TestTranscriptIndexRereadsReplacedTruncatedOrRewrittenFile(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(t *testing.T, path, body string)
	}{
		{"replaced", func(t *testing.T, path, body string) {
			info, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			tmp := path + ".new"
			if err := os.WriteFile(tmp, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			// Same size and mtime: only the inode tells the files apart.
			if err := os.Chtimes(tmp, info.ModTime(), info.ModTime()); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(tmp, path); err != nil {
				t.Fatal(err)
			}
		}},
		{"truncated", func(t *testing.T, path, body string) {
			if err := os.WriteFile(path, []byte(body[:len(body)/2]), 0o600); err != nil {
				t.Fatal(err)
			}
		}},
		{"rewritten", func(t *testing.T, path, body string) {
			if err := os.WriteFile(path, []byte(body+fillerLines(10)), 0o600); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			named := fillerLines(2000) + scratchpadAttachment("123456789012")
			home, projects, path := indexWorld(t, named)
			state := filepath.Join(t.TempDir(), "transcripts.json")
			if _, err := NewReferencesState(t.Context(), home, projects, state, indexSince(t), nil); err != nil {
				t.Fatal(err)
			}
			plain := fillerLines(2000) + strings.Repeat("x", len(scratchpadAttachment("123456789012"))-1) + "\n"
			tc.change(t, path, plain)
			refs, err := NewReferencesState(t.Context(), home, projects, state, indexSince(t), nil)
			if err != nil {
				t.Fatal(err)
			}
			if owners := refs.ScratchpadOwners(); len(owners) != 0 {
				t.Fatalf("stale owner kept after the file was %s: %v", tc.name, owners)
			}
		})
	}
}

// TestTranscriptIndexReadsSubagentTranscripts: <UUID>/subagents/*.jsonl count for mentions and owners; the owner is the parent.
func TestTranscriptIndexReadsSubagentTranscripts(t *testing.T) {
	home, projects, _ := indexWorld(t, fillerLines(1))
	sub := filepath.Join(projects, "-p", indexSession, "subagents", "agent-a1.jsonl")
	if err := os.MkdirAll(filepath.Dir(sub), 0o700); err != nil {
		t.Fatal(err)
	}
	body := scratchpadAttachment("123456789012") + transcriptMessage("user", "claude-tmp/claude-1000/-p/"+oldID+"/x")
	if err := os.WriteFile(sub, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	refs, err := NewReferencesState(t.Context(), home, projects, "", indexSince(t), nil)
	if err != nil {
		t.Fatal(err)
	}
	owners := refs.ScratchpadOwners()["claude-1000/s/123456789012"]
	if len(owners) != 1 || !owners[indexSession] || !refs.TranscriptIDs()[oldID] {
		t.Fatalf("subagent transcript: owners=%v ids=%v", owners, refs.TranscriptIDs())
	}
}

// TestTranscriptIndexRereadsSameLengthRewrite: same device, inode and size but another mtime is a changed file.
func TestTranscriptIndexRereadsSameLengthRewrite(t *testing.T) {
	home, projects, path := indexWorld(t, fillerLines(100)+scratchpadAttachment("123456789012"))
	state := filepath.Join(t.TempDir(), "transcripts.json")
	if _, err := NewReferencesState(t.Context(), home, projects, state, indexSince(t), nil); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt([]byte(fillerLines(100)+scratchpadAttachment("210987654321")), 0); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	later := info.ModTime().Add(time.Second)
	if err := os.Chtimes(path, later, later); err != nil {
		t.Fatal(err)
	}
	refs, err := NewReferencesState(t.Context(), home, projects, state, indexSince(t), nil)
	if err != nil {
		t.Fatal(err)
	}
	owners := refs.ScratchpadOwners()
	if len(owners) != 1 || !owners["claude-1000/s/210987654321"][indexSession] {
		t.Fatalf("same-length rewrite with a new mtime was not read again: %v", owners)
	}
}

// tamperIndex rewrites the saved index through change; with resum the checksum is recomputed, otherwise the old one stays.
func tamperIndex(t *testing.T, state string, resum bool, change func(files map[string]map[string]any)) {
	t.Helper()
	body, err := os.ReadFile(state)
	if err != nil {
		t.Fatal(err)
	}
	var saved savedTranscriptIndex
	if err := json.Unmarshal(body, &saved); err != nil {
		t.Fatal(err)
	}
	files := map[string]map[string]any{}
	if err := json.Unmarshal(saved.Files, &files); err != nil {
		t.Fatal(err)
	}
	change(files)
	if saved.Files, err = json.Marshal(files); err != nil {
		t.Fatal(err)
	}
	if resum {
		sum := sha256.Sum256(saved.Files)
		saved.Sum = hex.EncodeToString(sum[:])
	}
	if body, err = json.Marshal(saved); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(state, body, 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestTranscriptIndexDropsTamperedIndex: a saved index whose checksum does not match, or whose entry lacks its maps,
// is dropped and every transcript is read again.
func TestTranscriptIndexDropsTamperedIndex(t *testing.T) {
	for _, tc := range []struct {
		name   string
		resum  bool
		change func(entry map[string]any)
	}{
		{"maps emptied, old checksum", false, func(entry map[string]any) {
			entry["scratchpads"], entry["mentions"] = map[string]any{}, map[string]any{}
		}},
		{"maps removed, new checksum", true, func(entry map[string]any) { delete(entry, "scratchpads"); delete(entry, "mentions") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home, projects, _ := indexWorld(t, scratchpadAttachment("123456789012")+fillerLines(100))
			state := filepath.Join(t.TempDir(), "transcripts.json")
			if _, err := NewReferencesState(t.Context(), home, projects, state, indexSince(t), nil); err != nil {
				t.Fatal(err)
			}
			tamperIndex(t, state, tc.resum, func(files map[string]map[string]any) {
				for _, entry := range files {
					tc.change(entry)
				}
			})
			refs, err := NewReferencesState(t.Context(), home, projects, state, indexSince(t), nil)
			if err != nil {
				t.Fatal(err)
			}
			if refs.IndexDropped() == "" || !refs.ScratchpadOwners()["claude-1000/s/123456789012"][indexSession] {
				t.Fatalf("tampered index used: dropped=%q owners=%v", refs.IndexDropped(), refs.ScratchpadOwners())
			}
		})
	}
}
