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

// collectTranscriptRefs adds references from one complete or incomplete JSONL record. Fully parsed user/assistant
// records contribute message text and tool inputs; tool results do not. Attachments contribute scratchpad owners.
// Invalid or unknown records use a conservative raw-byte fallback.
func collectTranscriptRefs(buffer []byte, mentions, scratchpads map[string]bool) {
	for line := range bytes.SplitSeq(buffer, []byte{'\n'}) {
		if !transcriptLineMayMention(line) {
			continue
		}
		masked := maskToolResultContent(line)
		collectMainRawTranscriptRefs(masked, mentions)
		// Keep the decoded-slash safety net added for JSON-escaped path separators.
		collectTranscriptRawRefs(masked, mentions)
		if typ, path, ok, err := transcriptAttachment(line); err == nil && ok && typ == "attachment" {
			collectScratchpadDirectory(path, scratchpads)
		}
	}
}

func transcriptLineMayMention(line []byte) bool {
	lower := bytes.ToLower(line)
	return bytes.Contains(lower, []byte("claude-tmp")) || bytes.Contains(line, []byte("s/")) ||
		bytes.Contains(lower, []byte(`s\/`)) || bytes.Contains(lower, []byte(`s\u002f`))
}

func collectMainRawTranscriptRefs(buffer []byte, mentions map[string]bool) {
	eachScratchpadMention(buffer, func(name []byte) bool {
		mentions[scratchpadRefPrefix+string(name)] = true
		return true
	})
	if !bytes.Contains(buffer, []byte("-1000/")) {
		return
	}
	for _, match := range scratchpadIDRE.FindAllSubmatchIndex(buffer, -1) {
		mentions[strings.ToLower(string(buffer[match[2]:match[3]]))] = true
	}
}

func transcriptAttachment(line []byte) (string, string, bool, error) {
	root, err := parseTranscriptJSON(line)
	if err != nil {
		return "", "", false, err
	}
	if root.kind != '{' || root.dup {
		return "", "", false, nil
	}
	typ, ok := root.fields["type"]
	if !ok || typ.kind != 's' {
		return "", "", false, nil
	}
	attachment, ok := root.fields["attachment"]
	if !ok || attachment.kind != '{' || attachment.dup {
		return "", "", false, nil
	}
	path, ok := attachment.fields["scratchpadDirectory"]
	if !ok || path.kind != 's' {
		return "", "", false, nil
	}
	return typ.text, path.text, true, nil
}

type transcriptJSONNode struct {
	kind       byte
	text       string
	start, end int
	fields     map[string]*transcriptJSONNode
	items      []*transcriptJSONNode
	dup        bool
}

// maskToolResultContent masks source-byte ranges only when the whole record has an unambiguous known shape.
func maskToolResultContent(line []byte) []byte {
	root, err := parseTranscriptJSON(line)
	if err != nil { //nolint:silent-error-handling // Uncertain JSON must use main's conservative raw-byte search.
		return line
	}
	ranges, ok := toolResultContentRanges(root)
	if !ok {
		return line
	}
	if len(ranges) == 0 {
		return line
	}
	return maskSourceRanges(line, ranges)
}

func toolResultContentRanges(root *transcriptJSONNode) ([][2]int, bool) {
	if root.kind != '{' || root.dup {
		return nil, false
	}
	typ, ok := root.fields["type"]
	if !ok || typ.kind != 's' || (typ.text != "user" && typ.text != "assistant") {
		return nil, false
	}
	message, ok := root.fields["message"]
	if !ok || message.kind != '{' || message.dup {
		return nil, false
	}
	content, ok := message.fields["content"]
	if !ok || content.kind != '[' {
		return nil, false
	}
	var ranges [][2]int
	for _, block := range content.items {
		blockType, ok := recognizedTranscriptBlock(block)
		if !ok {
			return nil, false
		}
		if blockType == "tool_result" {
			if body, exists := block.fields["content"]; exists {
				ranges = append(ranges, [2]int{body.start, body.end})
			}
		}
	}
	return ranges, true
}

func recognizedTranscriptBlock(block *transcriptJSONNode) (string, bool) {
	if block.kind != '{' || block.dup {
		return "", false
	}
	blockType, ok := block.fields["type"]
	if !ok || blockType.kind != 's' {
		return "", false
	}
	switch blockType.text {
	case "text", "tool_use", "tool_result":
		return blockType.text, true
	default:
		return "", false
	}
}

func maskSourceRanges(line []byte, ranges [][2]int) []byte {
	masked := append([]byte(nil), line...)
	for _, r := range ranges {
		for i := r[0]; i < r[1]; i++ {
			masked[i] = ' '
		}
	}
	return masked
}

type transcriptJSONParser struct {
	decoder *json.Decoder
	line    []byte
	pos     int
}

func parseTranscriptJSON(line []byte) (*transcriptJSONNode, error) {
	d := json.NewDecoder(bytes.NewReader(line))
	d.UseNumber()
	p := transcriptJSONParser{decoder: d, line: line}
	root, err := p.parseValue()
	if err != nil {
		return nil, err
	}
	for p.pos < len(line) && (line[p.pos] == ' ' || line[p.pos] == '\t' || line[p.pos] == '\r' || line[p.pos] == '\n') {
		p.pos++
	}
	if p.pos != len(line) {
		return nil, fmt.Errorf("trailing JSON bytes")
	}
	return root, nil
}

func (p *transcriptJSONParser) parseValue() (*transcriptJSONNode, error) {
	start := p.valueStart()
	tok, err := p.decoder.Token()
	if err != nil {
		return nil, fmt.Errorf("read transcript JSON value: %w", err)
	}
	p.pos = int(p.decoder.InputOffset())
	n := &transcriptJSONNode{start: start}
	switch v := tok.(type) {
	case json.Delim:
		n.kind = byte(v)
		switch v {
		case '{':
			return p.parseObject(n)
		case '[':
			return p.parseArray(n)
		default:
			return nil, fmt.Errorf("unexpected closing delimiter")
		}
	case string:
		n.kind, n.text = 's', v
	case json.Number:
		n.kind = 'n'
	case bool:
		n.kind = 'b'
	case nil:
		n.kind = '0'
	default:
		return nil, fmt.Errorf("unknown JSON token")
	}
	n.end = int(p.decoder.InputOffset())
	p.pos = n.end
	return n, nil
}

func (p *transcriptJSONParser) parseObject(n *transcriptJSONNode) (*transcriptJSONNode, error) {
	n.fields = map[string]*transcriptJSONNode{}
	for p.decoder.More() {
		keyTok, err := p.decoder.Token()
		if err != nil {
			return nil, fmt.Errorf("read transcript JSON object key: %w", err)
		}
		key, ok := keyTok.(string)
		if !ok {
			return nil, fmt.Errorf("non-string object key")
		}
		p.pos = int(p.decoder.InputOffset())
		child, err := p.parseValue()
		if err != nil {
			return nil, err
		}
		if _, exists := n.fields[key]; exists {
			n.dup = true
		}
		n.fields[key] = child
	}
	if _, err := p.decoder.Token(); err != nil {
		return nil, fmt.Errorf("close transcript JSON object: %w", err)
	}
	n.end = int(p.decoder.InputOffset())
	p.pos = n.end
	return n, nil
}

func (p *transcriptJSONParser) parseArray(n *transcriptJSONNode) (*transcriptJSONNode, error) {
	n.items = []*transcriptJSONNode{}
	for p.decoder.More() {
		child, err := p.parseValue()
		if err != nil {
			return nil, err
		}
		n.items = append(n.items, child)
	}
	if _, err := p.decoder.Token(); err != nil {
		return nil, fmt.Errorf("close transcript JSON array: %w", err)
	}
	n.end = int(p.decoder.InputOffset())
	p.pos = n.end
	return n, nil
}

func (p *transcriptJSONParser) valueStart() int {
	start := p.pos
	for start < len(p.line) && (p.line[start] == ' ' || p.line[start] == '\t' || p.line[start] == '\r' || p.line[start] == '\n' || p.line[start] == ':' || p.line[start] == ',') {
		start++
	}
	return start
}

// Raw fallback is conservative for malformed or unknown records. A complete valid final record is parsed by type,
// even before its newline arrives; the index keeps its references pending until the record is terminated.
func collectTranscriptRawRefs(raw []byte, mentions map[string]bool) {
	collectTranscriptTextRefs(raw, mentions)
	// Malformed JSON cannot be decoded safely, but common JSON slash escapes can still hide a
	// path boundary. Normalizing them in the conservative fallback can only keep extra folders.
	decodedSlashes := bytes.ReplaceAll(raw, []byte(`\/`), []byte(`/`))
	decodedSlashes = bytes.ReplaceAll(decodedSlashes, []byte(`\u002f`), []byte(`/`))
	decodedSlashes = bytes.ReplaceAll(decodedSlashes, []byte(`\u002F`), []byte(`/`))
	if !bytes.Equal(decodedSlashes, raw) {
		collectTranscriptTextRefs(decodedSlashes, mentions)
	}
}

func collectScratchpadDirectory(path string, scratchpads map[string]bool) {
	for _, match := range scratchpadDirectoryRE.FindAllStringSubmatch(path, -1) {
		if len(match) > 1 && match[1] != "" {
			scratchpads[scratchpadRefPrefix+match[1]] = true
		} else if len(match) > 2 && match[2] != "" {
			scratchpads[strings.ToLower(match[2])] = true
		}
	}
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
