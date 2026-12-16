package prune

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc64"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/aiseeq/aguard/internal/record"
)

var openLiveTranscript = os.Open

// transcriptIndexVersion changes with the reading of transcript text or the index format: another version is dropped.
const transcriptIndexVersion = 7

// scratchpadDirectoryRE matches a decoded scratchpad path, including either supported owner layout.
var scratchpadDirectoryRE = regexp.MustCompile(`(?:^|/)claude-tmp/claude-1000/(?:s/([0-9]{12})|[^/]+/([0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}))(?:/|$)`)

var crcTable = crc64.MakeTable(crc64.ECMA)

var errTranscriptShort = errors.New("transcript shorter than its indexed offset")

func transcriptMayMention(line []byte, needle string) bool {
	return bytes.Contains(bytes.ToLower(line), []byte(strings.ToLower(needle)))
}

// transcriptFile is what one transcript has given so far: its identity, how far it was read, and what it names.
// A file with the same device, inode, size and mtime (nanoseconds) is not read again. A grown one checks the
// transcriptOverlap-byte CRC window immediately before Offset; when it matches, reading resumes at Offset.
type transcriptFile struct {
	Dev                uint64          `json:"dev"`
	Ino                uint64          `json:"ino"`
	Size               int64           `json:"size"`
	Offset             int64           `json:"offset"`
	Tail               uint64          `json:"tail"`
	MTime              time.Time       `json:"mtime"`
	Session            string          `json:"session"`
	Mentions           map[string]bool `json:"mentions"`
	Scratchpads        map[string]bool `json:"scratchpads"`
	Pending            map[string]bool `json:"pending,omitempty"`
	PendingScratchpads map[string]bool `json:"pendingScratchpads,omitempty"`
}

// transcriptIndex covers every main transcript <project>/<UUID>.jsonl and every subagent transcript
// <project>/<UUID>/subagents/*.jsonl. A pass reads only what was appended since the previous one.
// The index only saves reading: removal of a scratchpad also needs a direct read of live transcripts.
type transcriptIndex struct {
	Files     map[string]*transcriptFile
	bytesRead int64
	dropped   string // why a saved index was not used ("" when it was, or there was none)
}

// savedTranscriptIndex is the file form: Sum is the SHA-256 of the Files bytes as written.
type savedTranscriptIndex struct {
	Version int             `json:"version"`
	Sum     string          `json:"sum"`
	Files   json.RawMessage `json:"files"`
}

func newTranscriptIndex() *transcriptIndex {
	return &transcriptIndex{Files: map[string]*transcriptFile{}}
}

// loadTranscriptIndex reads a saved index. One that is damaged, of another version, fails its checksum or has an
// entry without its required fields is dropped: the pass starts empty and reads every transcript again.
func loadTranscriptIndex(path string) (*transcriptIndex, error) {
	if path == "" {
		return newTranscriptIndex(), nil
	}
	body, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return newTranscriptIndex(), nil
	}
	if err != nil {
		return nil, fmt.Errorf("read transcript index %s: %w", path, err)
	}
	index := newTranscriptIndex()
	if reason := index.decode(body); reason != "" {
		index = newTranscriptIndex()
		index.dropped = reason
	}
	return index, nil
}

// decode fills the index from a saved file and returns why it cannot be used ("" when it can).
func (x *transcriptIndex) decode(body []byte) string {
	var saved savedTranscriptIndex
	if err := json.Unmarshal(body, &saved); err != nil {
		return "не разобран: " + err.Error()
	}
	if saved.Version != transcriptIndexVersion {
		return fmt.Sprintf("версия %d, нужна %d", saved.Version, transcriptIndexVersion)
	}
	if sum := sha256.Sum256(saved.Files); hex.EncodeToString(sum[:]) != saved.Sum {
		return "контрольная сумма не сошлась"
	}
	if err := json.Unmarshal(saved.Files, &x.Files); err != nil {
		return "записи файлов не разобраны: " + err.Error()
	}
	if len(x.Files) == 0 {
		x.Files = map[string]*transcriptFile{} // "files": null decodes to a nil map
	}
	for path, file := range x.Files {
		if file == nil || file.Mentions == nil || file.Scratchpads == nil || file.Ino == 0 || file.MTime.IsZero() || file.Offset < 0 || file.Offset > file.Size {
			return "неполная запись " + path
		}
		if file.Pending == nil {
			file.Pending = map[string]bool{}
		}
		if file.PendingScratchpads == nil {
			file.PendingScratchpads = map[string]bool{}
		}
	}
	return ""
}

func (x *transcriptIndex) save(path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("create transcript index directory: %w", err)
	}
	files, err := json.Marshal(x.Files)
	if err != nil {
		return fmt.Errorf("encode transcript index: %w", err)
	}
	sum := sha256.Sum256(files)
	body, err := json.Marshal(savedTranscriptIndex{Version: transcriptIndexVersion, Sum: hex.EncodeToString(sum[:]), Files: files})
	if err != nil {
		return fmt.Errorf("encode transcript index: %w", err)
	}
	if err := record.WriteFileAtomic(path, body, 0o600); err != nil {
		return fmt.Errorf("save transcript index %s: %w", path, err)
	}
	return nil
}

// update brings the index up to the transcripts on disk; files gone from disk leave it only after a full walk.
func (x *transcriptIndex) update(ctx context.Context, projects string, yield func(context.Context) error) error {
	seen := map[string]bool{}
	err := walkAllTranscripts(ctx, projects, yield, func(path, session string, info fs.FileInfo) error {
		seen[path] = true
		return x.visit(ctx, path, session, info, yield)
	})
	if err != nil {
		return err
	}
	for path := range x.Files {
		if !seen[path] {
			delete(x.Files, path)
		}
	}
	return nil
}

// mentions: IDs named by transcripts changed since the given time, with their own sessions.
func (x *transcriptIndex) mentions(since time.Time) map[string]bool {
	ids := map[string]bool{}
	for _, file := range x.Files {
		if file.MTime.Before(since) {
			continue
		}
		for id := range file.Mentions {
			ids[id] = true
		}
		for id := range file.Pending {
			ids[id] = true
		}
		if file.Session != "" {
			ids[file.Session] = true
		}
	}
	return ids
}

// owners maps scratchpad paths (claude-1000/s/<N> or project UUID) to the sessions whose transcripts name them as scratchpadDirectory
// ("" for a transcript whose session is unknown).
func (x *transcriptIndex) owners() map[string]map[string]bool {
	owners := map[string]map[string]bool{}
	for _, file := range x.Files {
		for id := range file.Scratchpads {
			if owners[id] == nil {
				owners[id] = map[string]bool{}
			}
			owners[id][file.Session] = true
		}
		for id := range file.PendingScratchpads {
			if owners[id] == nil {
				owners[id] = map[string]bool{}
			}
			owners[id][file.Session] = true
		}
	}
	return owners
}

func fileIdentity(info fs.FileInfo) (dev, ino uint64) {
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		return st.Dev, st.Ino
	}
	return 0, 0
}

func (x *transcriptIndex) visit(ctx context.Context, path, session string, info fs.FileInfo, yield func(context.Context) error) (retErr error) {
	old := x.Files[path]
	dev, ino := fileIdentity(info)
	if old != nil && old.Dev == dev && old.Ino == ino && old.Offset == info.Size() && old.Size == info.Size() && old.MTime.Equal(info.ModTime()) {
		old.Session = session
		return nil
	}
	in, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		delete(x.Files, path)
		return nil
	}
	if err != nil {
		return fmt.Errorf("open transcript %s: %w", path, err)
	}
	defer func() {
		if err := in.Close(); err != nil {
			retErr = errors.Join(retErr, fmt.Errorf("close transcript %s: %w", path, err))
		}
	}()
	st, err := in.Stat()
	if err != nil {
		return fmt.Errorf("stat transcript %s: %w", path, err)
	}
	file, start, err := x.resume(in, old, st)
	if err != nil {
		return fmt.Errorf("transcript %s: %w", path, err)
	}
	file.Size, file.MTime, file.Session = st.Size(), st.ModTime(), session
	x.Files[path] = file
	if _, err := in.Seek(start, io.SeekStart); err != nil {
		return fmt.Errorf("seek transcript %s: %w", path, err)
	}
	scanErr := scanTranscriptStream(ctx, path, in, yield, func(buffer []byte, consumed int64) {
		if len(buffer) > 0 && buffer[len(buffer)-1] != '\n' {
			file.Pending, file.PendingScratchpads = map[string]bool{}, map[string]bool{}
			collectTranscriptRefs(buffer, file.Pending, file.PendingScratchpads)
		} else {
			collectTranscriptRefs(buffer, file.Mentions, file.Scratchpads)
			file.Pending, file.PendingScratchpads = map[string]bool{}, map[string]bool{}
		}
		file.Offset = start + consumed
	})
	x.bytesRead += file.Offset - start
	// The key is the state after the read: a file that grew meanwhile is read on from Offset next time.
	after, err := in.Stat()
	if err == nil && after.Size() < file.Offset {
		err = errTranscriptShort
	}
	if err == nil {
		err = x.seal(in, file)
	}
	if err != nil {
		delete(x.Files, path) // read again from the start next time; this pass fails
		return errors.Join(scanErr, fmt.Errorf("transcript %s: %w", path, err))
	}
	file.Size, file.MTime = after.Size(), after.ModTime()
	return scanErr
}

// resume picks up a known file that grew at transcriptOverlap bytes before its offset; a replaced (other device or
// inode), truncated, rewritten with the same size and another mtime, or otherwise rewritten (tail CRC differs)
// file is read again from the start.
func (x *transcriptIndex) resume(in *os.File, old *transcriptFile, st fs.FileInfo) (*transcriptFile, int64, error) {
	dev, ino := fileIdentity(st)
	if old != nil && old.Dev == dev && old.Ino == ino && st.Size() > old.Offset {
		start := max(0, old.Offset-transcriptOverlap)
		tail, err := x.crcAt(in, start, old.Offset)
		if err != nil && !errors.Is(err, errTranscriptShort) {
			return nil, 0, err
		}
		if err == nil && tail == old.Tail {
			lineStart, err := x.transcriptRecordStart(in, old.Offset)
			if err != nil {
				return nil, 0, err
			}
			return old, lineStart, nil
		}
	}
	return &transcriptFile{Dev: dev, Ino: ino, Mentions: map[string]bool{}, Scratchpads: map[string]bool{}, Pending: map[string]bool{}}, 0, nil
}

// transcriptRecordStart returns the start of the final JSONL record at offset. Re-reading that
// record lets an append complete a previously partial line without trying to decode its suffix.
func (x *transcriptIndex) transcriptRecordStart(in *os.File, offset int64) (int64, error) {
	if offset == 0 {
		return 0, nil
	}
	const blockSize = 4096
	buf := make([]byte, blockSize)
	end := offset
	for end > 0 {
		start := max(0, end-blockSize)
		n, err := in.ReadAt(buf[:end-start], start)
		x.bytesRead += int64(n)
		if err != nil && !errors.Is(err, io.EOF) {
			return 0, err
		}
		for i := n - 1; i >= 0; i-- {
			if buf[i] == '\n' {
				return start + int64(i) + 1, nil
			}
		}
		end = start
	}
	return 0, nil
}

// seal records the CRC of the bytes before the offset reached.
func (x *transcriptIndex) seal(in *os.File, file *transcriptFile) error {
	tail, err := x.crcAt(in, max(0, file.Offset-transcriptOverlap), file.Offset)
	if err != nil {
		return err
	}
	file.Tail = tail
	return nil
}

func (x *transcriptIndex) crcAt(in *os.File, from, to int64) (uint64, error) {
	buf := make([]byte, to-from)
	n, err := in.ReadAt(buf, from)
	x.bytesRead += int64(n)
	if n == len(buf) {
		return crc64.Checksum(buf, crcTable), nil
	}
	if err == nil || errors.Is(err, io.EOF) {
		err = errTranscriptShort
	}
	return 0, fmt.Errorf("read tail: %w", err)
}

// walkAllTranscripts visits main transcripts <project>/*.jsonl (session: the UUID of the file name) and
// subagent transcripts <project>/<dir>/subagents/*.jsonl (session: the parent <dir> when it is a UUID).
func walkAllTranscripts(ctx context.Context, projects string, yield func(context.Context) error, visit func(path, session string, info fs.FileInfo) error) error {
	dirs, err := os.ReadDir(projects)
	if err != nil {
		return fmt.Errorf("read transcript projects %s: %w", projects, err)
	}
	for _, project := range dirs {
		if !project.IsDir() || project.Type()&fs.ModeSymlink != 0 {
			continue
		}
		dir := filepath.Join(projects, project.Name())
		entries, err := os.ReadDir(dir)
		if err != nil {
			return fmt.Errorf("read transcript directory %s: %w", dir, err)
		}
		for _, entry := range entries {
			if entry.Type()&fs.ModeSymlink != 0 {
				continue
			}
			if entry.IsDir() {
				if err := walkSubagents(ctx, filepath.Join(dir, entry.Name()), yield, visit); err != nil {
					return err
				}
				continue
			}
			path := filepath.Join(dir, entry.Name())
			if err := visitTranscript(ctx, path, transcriptFilenameID(path), entry, yield, visit); err != nil {
				return err
			}
		}
	}
	return nil
}

func walkSubagents(ctx context.Context, sessionDir string, yield func(context.Context) error, visit func(path, session string, info fs.FileInfo) error) error {
	dir := filepath.Join(sessionDir, "subagents")
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read subagent transcripts %s: %w", dir, err)
	}
	session := ""
	if name := filepath.Base(sessionDir); uuidRE.MatchString(name) {
		session = strings.ToLower(name)
	}
	for _, entry := range entries {
		if entry.IsDir() || entry.Type()&fs.ModeSymlink != 0 {
			continue
		}
		if err := visitTranscript(ctx, filepath.Join(dir, entry.Name()), session, entry, yield, visit); err != nil {
			return err
		}
	}
	return nil
}

func visitTranscript(ctx context.Context, path, session string, entry fs.DirEntry, yield func(context.Context) error, visit func(path, session string, info fs.FileInfo) error) error {
	if !entry.Type().IsRegular() || !strings.HasSuffix(entry.Name(), ".jsonl") {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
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
		return fmt.Errorf("stat transcript %s: %w", path, err)
	}
	return visit(path, session, info)
}

// scanTranscriptStream reads complete JSONL records; visit gets each line and the count of bytes consumed so far.
func scanTranscriptStream(ctx context.Context, path string, in io.Reader, yield func(context.Context) error, visit func([]byte, int64)) error {
	reader := bufio.NewReaderSize(in, 64*1024)
	var line []byte
	var consumed int64
	for {
		chunk, readErr := reader.ReadSlice('\n')
		if len(chunk) != 0 || errors.Is(readErr, io.EOF) {
			consumed += int64(len(chunk))
			line = append(line, chunk...)
			if len(chunk) != 0 && chunk[len(chunk)-1] == '\n' {
				visit(line, consumed)
				line = nil
			} else if errors.Is(readErr, io.EOF) && len(line) != 0 {
				visit(line, consumed)
				line = nil
			}
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if yield != nil {
			if err := yield(ctx); err != nil {
				return err
			}
		}
		if errors.Is(readErr, bufio.ErrBufferFull) {
			continue
		}
		if errors.Is(readErr, io.EOF) {
			return nil
		}
		if readErr != nil {
			return fmt.Errorf("read transcript %s: %w", path, readErr)
		}
	}
}

// transcriptNamesScratchpad reads a whole transcript and reports whether it mentions the target or names it as a
// scratchpadDirectory; the reading stops at the first match.
func transcriptNamesScratchpad(ctx context.Context, path, target string, yield func(context.Context) error) (found bool, retErr error) {
	in, err := openLiveTranscript(path)
	if err != nil {
		return false, fmt.Errorf("open transcript %s: %w", path, err)
	}
	defer func() {
		if err := in.Close(); err != nil {
			retErr = errors.Join(retErr, fmt.Errorf("close transcript %s: %w", path, err))
		}
	}()
	readCtx, stop := context.WithCancel(ctx)
	defer stop()
	needle := strings.TrimPrefix(target, scratchpadRefPrefix)
	err = scanTranscriptStream(readCtx, path, in, yield, func(buffer []byte, _ int64) {
		if found || !transcriptMayMention(buffer, needle) {
			return
		}
		mentions, scratchpads := map[string]bool{}, map[string]bool{}
		if len(buffer) > 0 && buffer[len(buffer)-1] != '\n' {
			collectTranscriptRefs(buffer, mentions, scratchpads)
		} else {
			collectTranscriptRefs(buffer, mentions, scratchpads)
		}
		found = mentions[target] || scratchpads[target]
		if found {
			stop()
		}
	})
	if found {
		return true, nil
	}
	return false, err
}

// scratchpadMentionNeedle starts every scratchpad mention: the prefixes /tmp/claude-tmp/claude-1000/,
// claude-tmp/claude-1000/, claude-1000/ and none at all are the same mention (decision of the master, return 7).
var scratchpadMentionNeedle = []byte("s/")

// eachScratchpadMention calls fn with <N> of every "s/<N>" in decoded text, where <N> has the form of a claude-1000/s
// directory name (12 ASCII digits), left of "s" stands the start of the buffer or any character but a letter, a
// digit, "_", "-" or "." (a JSON escape such as \n or \u0022 counts as the character it stands for, not as a
// letter), and right of <N> stands anything but an ASCII letter or digit. It is the one rule for the transcript
// index and for the direct check before removal; a needless match only keeps an entry. Message strings add a
// delimiter before matching. Invalid or unknown JSONL records use a conservative raw-byte fallback. fn returns false to stop.
func eachScratchpadMention(buffer []byte, fn func(name []byte) bool) {
	for at := 0; ; {
		i := bytes.Index(buffer[at:], scratchpadMentionNeedle)
		if i < 0 {
			return
		}
		i += at
		at = i + 1
		start := i + len(scratchpadMentionNeedle)
		end := start + scratchpadNameLen
		if end >= len(buffer) || isASCIIAlnum(buffer[end]) || !allASCIIDigits(buffer[start:end]) || !scratchpadLeftBoundary(buffer, i) {
			continue
		}
		if !fn(buffer[start:end]) {
			return
		}
	}
}

// scratchpadNameLen is the length of a claude-1000/s directory name, see scratchpadDirRE.
const scratchpadNameLen = 12

func allASCIIDigits(b []byte) bool {
	for _, c := range b {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

// scratchpadLeftBoundary: a path component may start at buffer[at]. Letters, digits, "_", "-" and "." continue a
// name; a letter closing a JSON escape (\n, \t, \u00e9) is the escaped character and ends a name here.
func scratchpadLeftBoundary(buffer []byte, at int) bool {
	if at == 0 {
		return true
	}
	r, size := utf8.DecodeLastRune(buffer[:at])
	if r == '_' || r == '-' || r == '.' {
		return false
	}
	if !unicode.IsLetter(r) && !unicode.IsDigit(r) {
		return true
	}
	return size == 1 && jsonEscapeEndsAt(buffer, at)
}

// jsonEscapeEndsAt: buffer[:end] ends with a JSON escape \b \f \n \r \t or \uXXXX after an even run of
// backslashes.
func jsonEscapeEndsAt(buffer []byte, end int) bool {
	if strings.IndexByte("bfnrt", buffer[end-1]) >= 0 && escapeStartsAt(buffer, end-2) {
		return true
	}
	return end >= 6 && buffer[end-5] == 'u' && isHex(buffer[end-4:end]) && escapeStartsAt(buffer, end-6)
}

// escapeStartsAt: buffer[slash] is a backslash that starts an escape, the last of an odd run of backslashes.
func escapeStartsAt(buffer []byte, slash int) bool {
	run := 0
	for k := slash; k >= 0 && buffer[k] == '\\'; k-- {
		run++
	}
	return run%2 == 1
}

func isHex(b []byte) bool {
	for _, c := range b {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F') {
			return false
		}
	}
	return true
}

func isASCIIAlnum(b byte) bool {
	return b >= '0' && b <= '9' || b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z'
}
