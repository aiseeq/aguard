package prune

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/aiseeq/akit/v2/taskstate"
)

const transcriptOverlap = 512 // project component is capped by NAME_MAX; keeps full paths across read chunks.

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
	index.tmp = filepath.Join(home, ".cache", "claude-tmp") // as config sets prune.Config.Root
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
	for _, match := range scratchpadDirectoryRE.FindAllSubmatchIndex(buffer, -1) {
		scratchpads[scratchpadRefPrefix+string(buffer[match[2]:match[3]])] = true
	}
}

func collectTicketFile(path string, ids map[string]bool) error {
	body, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read ticket %s: %w", path, err)
	}
	content := string(body)
	if !openTicket(path, content) {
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

// openTicket reports whether what the file names is still in use. A ticket without a status is open, as it is for tk;
// a brief, a review, a journal and a file of an archive are no open tickets unless they say so.
func openTicket(path, content string) bool {
	head, _ := taskstate.Header(content)
	if _, _, ok := taskstate.StatusLine(head); !ok {
		return taskstate.FilenameParts(filepath.Base(path)) != nil && !archived(path)
	}
	status, err := taskstate.Status(head)
	return err != nil || !taskstate.ClosedStatus(status)
}

// archived reports whether the file lies in an archive of tickets: docs/tasks-archive or tasks/<project>/archive.
func archived(path string) bool {
	return slices.ContainsFunc(strings.Split(filepath.Dir(path), string(filepath.Separator)), func(dir string) bool {
		return strings.HasSuffix(dir, "archive")
	})
}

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
