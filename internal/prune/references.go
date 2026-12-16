package prune

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

const transcriptOverlap = 512 // CRC tail used to detect rewrites before resuming at the last JSONL record.

var scratchpadIDRE = regexp.MustCompile(`(?i)claude-tmp/claude-1000/[^/\\\s"'<>]+/([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})(?:/|["'<>!#\\\s,})\x60.:;\]|&*?])`)

type referenceFile struct {
	mtime time.Time
	size  int64
	info  os.FileInfo
}

// References holds the open-ticket view and the transcript index. Refresh stats paths, rereads only tickets
// changed since their last indexed version and reads only what was appended to transcripts.
type References struct {
	home, projects, state string
	since                 time.Time
	ticketFiles           map[string]referenceFile
	ticketByFile          map[string]map[string]bool
	ticketIDs             map[string]bool
	transcriptIDs         map[string]bool
	owners                map[string]map[string]bool
	index                 *transcriptIndex
}

// NewReferencesState reads open tickets and transcripts; the transcript index is kept in the file state
// between passes ("" keeps it in memory only).
// The index is saved even when the pass stops early, so a long first read goes on from where it stopped.
func NewReferencesState(ctx context.Context, home, projects, state string, since time.Time, yield func(context.Context) error) (*References, error) {
	index, err := loadTranscriptIndex(state)
	if err != nil {
		return nil, err
	}
	r := &References{
		home: home, projects: projects, state: state, since: since,
		ticketFiles: map[string]referenceFile{}, ticketByFile: map[string]map[string]bool{},
		ticketIDs: map[string]bool{}, transcriptIDs: map[string]bool{}, owners: map[string]map[string]bool{},
		index: index,
	}
	if err := r.scanTickets(ctx, yield); err != nil {
		return nil, err
	}
	scanErr := r.scanTranscripts(ctx, yield)
	if state != "" {
		if err := index.save(state); err != nil {
			return nil, errors.Join(scanErr, err)
		}
	}
	if scanErr != nil {
		return nil, scanErr
	}
	return r, nil
}

func (r *References) TicketIDs() map[string]bool { return r.ticketIDs }

// OpenTicketAgentDataReferences indexes agent-data entry paths named by open tickets.
func OpenTicketAgentDataReferences(ctx context.Context, home string, yield func(context.Context) error) (map[string]bool, error) {
	refs := map[string]bool{}
	err := walkTicketFiles(ctx, home, yield, func(path string, _ fs.FileInfo) error {
		ids := map[string]bool{}
		if err := collectTicketFile(path, ids); err != nil {
			return err
		}
		for id := range ids {
			const prefix = "outside:agent-data:"
			if after, ok := strings.CutPrefix(id, prefix); ok {
				refs[strings.ToLower(after)] = true
			}
		}
		return nil
	})
	return refs, err
}

func (r *References) TranscriptIDs() map[string]bool { return r.transcriptIDs }

// ScratchpadOwners maps "claude-1000/s/<N>" to the sessions whose main or subagent transcripts name it.
func (r *References) ScratchpadOwners() map[string]map[string]bool { return r.owners }

// IndexDropped says why the saved transcript index was not used and every transcript was read again ("" if it was used).
func (r *References) IndexDropped() string { return r.index.dropped }

// TranscriptBytesRead counts transcript bytes read since the snapshot was made, refreshes included.
func (r *References) TranscriptBytesRead() int64 { return r.index.bytesRead }

func (r *References) Refresh(ctx context.Context, yield func(context.Context) error) error {
	if err := r.scanTickets(ctx, yield); err != nil {
		return err
	}
	return r.scanTranscripts(ctx, yield)
}

func (r *References) scanTickets(ctx context.Context, yield func(context.Context) error) error {
	seen := map[string]bool{}
	err := walkTicketFiles(ctx, r.home, yield, func(path string, info fs.FileInfo) error {
		seen[path] = true
		old, known := r.ticketFiles[path]
		if known && !referenceFileChanged(old, info) {
			return nil
		}
		ids := map[string]bool{}
		if err := collectTicketFile(path, ids); err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		r.ticketFiles[path] = newReferenceFile(info)
		r.ticketByFile[path] = ids
		return nil
	})
	if err != nil {
		return err
	}
	for path := range r.ticketFiles {
		if !seen[path] {
			delete(r.ticketFiles, path)
			delete(r.ticketByFile, path)
		}
	}
	r.ticketIDs = unionReferenceIDs(r.ticketByFile)
	return nil
}

func (r *References) scanTranscripts(ctx context.Context, yield func(context.Context) error) error {
	if err := r.index.update(ctx, r.projects, yield); err != nil {
		return err
	}
	r.transcriptIDs, r.owners = r.index.mentions(r.since), r.index.owners()
	return nil
}

func newReferenceFile(info os.FileInfo) referenceFile {
	return referenceFile{mtime: info.ModTime(), size: info.Size(), info: info}
}

func referenceFileChanged(old referenceFile, current os.FileInfo) bool {
	return !old.mtime.Equal(current.ModTime()) || old.size != current.Size() || !os.SameFile(old.info, current)
}

func transcriptFilenameID(path string) string {
	name := strings.TrimSuffix(filepath.Base(path), ".jsonl")
	if !uuidRE.MatchString(name) {
		return ""
	}
	return strings.ToLower(name)
}

func unionReferenceIDs(files map[string]map[string]bool) map[string]bool {
	ids := map[string]bool{}
	for _, fileIDs := range files {
		for id := range fileIDs {
			ids[id] = true
		}
	}
	return ids
}

func ticketRootPatterns(home string) []string {
	return []string{
		filepath.Join(home, "docs", "tasks"),
		filepath.Join(home, "git", "*", "docs", "tasks"),
		filepath.Join(home, "git", "*", "docs", "tasks-archive"),
		filepath.Join(home, "work", "*", "docs", "tasks"),
		filepath.Join(home, "work", "*", "docs", "tasks-archive"),
		filepath.Join(home, "git", "tasks"),
		filepath.Join(home, "work", "tasks"),
		filepath.Join(home, "docs", "tasks-archive"),
		filepath.Join(home, "git", "docs", "tasks-archive"),
		filepath.Join(home, "work", "docs", "tasks-archive"),
	}
}

func resolvedTicketRoots(home string) ([]string, error) {
	seen := map[string]bool{}
	var roots []string
	for _, pattern := range ticketRootPatterns(home) {
		matches, err := filepath.Glob(pattern)
		if err != nil {
			return nil, fmt.Errorf("expand task root %s: %w", pattern, err)
		}
		for _, match := range matches {
			root, err := filepath.EvalSymlinks(match)
			if errors.Is(err, fs.ErrNotExist) {
				info, lstatErr := os.Lstat(match)
				if lstatErr == nil && info.Mode()&fs.ModeSymlink != 0 {
					return nil, fmt.Errorf("resolve task root %s: dangling symlink", match)
				}
				if lstatErr != nil && !errors.Is(lstatErr, fs.ErrNotExist) {
					return nil, fmt.Errorf("lstat task root %s: %w", match, lstatErr)
				}
				continue
			}
			if err != nil {
				return nil, fmt.Errorf("resolve task root %s: %w", match, err)
			}
			info, err := os.Stat(root)
			if err != nil {
				if errors.Is(err, fs.ErrNotExist) {
					continue
				}
				return nil, fmt.Errorf("stat task root %s: %w", root, err)
			}
			if !info.IsDir() {
				return nil, fmt.Errorf("task root %s is not a directory", root)
			}
			if seen[root] {
				continue
			}
			seen[root] = true
			roots = append(roots, root)
		}
	}
	return roots, nil
}

func walkTicketFiles(ctx context.Context, home string, yield func(context.Context) error, visit func(string, fs.FileInfo) error) error {
	roots, err := resolvedTicketRoots(home)
	if err != nil {
		return err
	}
	seenFiles := map[string]bool{}
	for _, root := range roots {
		if err := walkTicketTree(ctx, root, yield, seenFiles, visit); err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue // this root itself disappeared; other roots still need scanning
			}
			return err
		}
	}
	return nil
}

func walkTicketTree(ctx context.Context, root string, yield func(context.Context) error, seen map[string]bool, visit func(string, fs.FileInfo) error) error {
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			if errors.Is(walkErr, fs.ErrNotExist) && filepath.Clean(path) != filepath.Clean(root) {
				return nil // a ticket or subtree disappeared; continue with the rest of this root
			}
			return fmt.Errorf("walk ticket path %s: %w", path, walkErr)
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if entry.Type()&fs.ModeSymlink != 0 || entry.IsDir() || !strings.EqualFold(filepath.Ext(entry.Name()), ".md") {
			return nil
		}
		clean := filepath.Clean(path)
		if seen[clean] {
			return nil
		}
		seen[clean] = true
		if yield != nil {
			if err := yield(ctx); err != nil {
				return err
			}
		}
		info, err := entry.Info()
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("stat ticket %s: %w", path, err)
		}
		return visit(path, info)
	})
	if err != nil {
		return fmt.Errorf("scan tickets under %s: %w", root, err)
	}
	return nil
}

// scanFreshTranscript adds to ids what one whole transcript names: session UUIDs of claude-1000 paths and
// claude-1000/s/<N> scratchpads.
func scanFreshTranscript(ctx context.Context, path string, yield func(context.Context) error, ids map[string]bool) (retErr error) {
	in, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("open transcript %s: %w", path, err)
	}
	defer func() {
		if err := in.Close(); err != nil {
			retErr = errors.Join(retErr, fmt.Errorf("close transcript %s: %w", path, err))
		}
	}()
	return scanTranscriptStream(ctx, path, in, yield, func(buffer []byte, _ int64) {
		collectTranscriptRefs(buffer, ids, map[string]bool{})
	})
}

// collectTranscriptRefs adds to mentions every claude-1000/s/<N> scratchpad the text names by the rule of
// eachScratchpadMention and the session UUIDs of claude-1000 paths, and to scratchpads every claude-1000/s/<N>
// named as "scratchpadDirectory". The last two need "-1000/" in the text.
func collectTranscriptRefs(buffer []byte, mentions, scratchpads map[string]bool) {
	// The stream scanner repeats an overlap around read boundaries. JSONL records are
	// line-oriented, so decode only candidate records and let duplicate mentions collapse
	// in the maps. Attachments remain a separate source for scratchpad ownership only.
	for line := range bytes.SplitSeq(buffer, []byte{'\n'}) {
		if !bytes.Contains(line, []byte("claude-tmp")) && !bytes.Contains(line, []byte("claude-1000/")) && !bytes.Contains(line, []byte("s/")) && !bytes.Contains(line, []byte(`"scratchpadDirectory"`)) {
			continue
		}
		var record struct {
			Type    string          `json:"type"`
			Message json.RawMessage `json:"message"`
		}
		if json.Unmarshal(line, &record) != nil {
			continue
		}
		if record.Type == "attachment" {
			for _, match := range scratchpadDirectoryRE.FindAllSubmatch(line, -1) {
				if len(match) > 1 && len(match[1]) != 0 {
					scratchpads[scratchpadRefPrefix+string(match[1])] = true
				} else if len(match) > 2 && len(match[2]) != 0 {
					scratchpads[strings.ToLower(string(match[2]))] = true
				}
			}
			continue
		}
		if record.Type != "user" && record.Type != "assistant" {
			continue
		}
		collectTranscriptMessageRefs(record.Message, mentions)
	}
}

func collectTranscriptMessageRefs(raw json.RawMessage, mentions map[string]bool) {
	var message struct {
		Content json.RawMessage `json:"content"`
	}
	if json.Unmarshal(raw, &message) != nil {
		return
	}
	var content string
	if json.Unmarshal(message.Content, &content) == nil {
		collectTranscriptTextRefs([]byte(content), mentions)
		return
	}
	var blocks []struct {
		Type    string          `json:"type"`
		Text    string          `json:"text"`
		Input   json.RawMessage `json:"input"`
		Content json.RawMessage `json:"content"`
	}
	if json.Unmarshal(message.Content, &blocks) != nil {
		return
	}
	for _, block := range blocks {
		switch block.Type {
		case "text":
			collectTranscriptTextRefs([]byte(block.Text), mentions)
		case "tool_use":
			var input any
			if json.Unmarshal(block.Input, &input) == nil {
				collectJSONStrings(input, mentions)
			}
		}
	}
}

func collectJSONStrings(value any, mentions map[string]bool) {
	switch value := value.(type) {
	case string:
		collectTranscriptTextRefs([]byte(value), mentions)
	case []any:
		for _, item := range value {
			collectJSONStrings(item, mentions)
		}
	case map[string]any:
		for _, item := range value {
			collectJSONStrings(item, mentions)
		}
	}
}

// A JSONL final line without its newline may change when appended. Keep raw mentions until
// it is complete, then replace them with the results of typed parsing.
func collectTranscriptRawRefs(raw []byte, mentions map[string]bool) {
	collectTranscriptTextRefs(raw, mentions)
}

func collectTranscriptTextRefs(text []byte, mentions map[string]bool) {
	// A decoded JSON string has no surrounding quote or JSONL newline. Add a
	// delimiter so mentions ending at the end of a message are complete.
	text = append(append([]byte(nil), text...), '\n')
	eachScratchpadMention(text, func(name []byte) bool {
		mentions[scratchpadRefPrefix+string(name)] = true
		return true
	})
	if !bytes.Contains(text, []byte("-1000/")) {
		return
	}
	for _, match := range scratchpadIDRE.FindAllSubmatchIndex(text, -1) {
		mentions[strings.ToLower(string(text[match[2]:match[3]]))] = true
	}
}

func collectTicketFile(path string, ids map[string]bool) error {
	body, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read ticket %s: %w", path, err)
	}
	content := string(body)
	if !hasOpenStatus(content) {
		return nil
	}
	for _, id := range uuidInTextRE.FindAllString(content, -1) {
		ids[strings.ToLower(id)] = true
	}
	for _, name := range outsideRefs(strings.ToLower(content)) {
		ids["outside:"+name] = true
	}
	return nil
}

func hasOpenStatus(content string) bool {
	head := content
	if len(head) > 8192 {
		cut := 8192
		for cut > 0 && cut < len(head) && !utf8RuneStart(head[cut]) {
			cut--
		}
		head = head[:cut]
	}
	head = strings.ToLower(head)
	for _, status := range []string{"Статус: открыт", "Статус: в работе", "Статус: ждёт", "Статус: ждет", "Статус: на проверке"} {
		if strings.Contains(head, strings.ToLower(status)) {
			return true
		}
	}
	return false
}

func utf8RuneStart(b byte) bool { return b&0xC0 != 0x80 }

func openTicketIDs(ctx context.Context, home string, yield func(context.Context) error) (map[string]bool, error) {
	ids := map[string]bool{}
	err := walkTicketFiles(ctx, home, yield, func(path string, _ fs.FileInfo) error {
		if err := collectTicketFile(path, ids); errors.Is(err, fs.ErrNotExist) {
			return nil
		} else {
			return err
		}
	})
	return ids, err
}
