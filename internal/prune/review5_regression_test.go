package prune

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
	"unicode"
	"unicode/utf8"
)

var mainA6ff9a74IDRE = regexp.MustCompile(`(?i)claude-tmp/claude-1000/[^/\\\s"'<>]+/([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})(?:/|["'<>!#\\\s,})\x60.:;\]|&*?])`)

// collectTranscriptRefsMainA6ff9a74 is copied from main a6ff9a74. Keep this as the differential oracle.
func collectTranscriptRefsMainA6ff9a74(buffer []byte) map[string]bool {
	mentions := map[string]bool{}
	eachMainScratchpadMention(buffer, func(name []byte) bool {
		mentions[scratchpadRefPrefix+string(name)] = true
		return true
	})
	if !bytes.Contains(buffer, []byte("-1000/")) {
		return mentions
	}
	for _, match := range mainA6ff9a74IDRE.FindAllSubmatchIndex(buffer, -1) {
		mentions[strings.ToLower(string(buffer[match[2]:match[3]]))] = true
	}
	return mentions
}

func collectMainJSONLRefs(buffer []byte) map[string]bool {
	refs := map[string]bool{}
	for _, record := range bytes.Split(buffer, []byte{'\n'}) {
		for name := range collectTranscriptRefsMainA6ff9a74(record) {
			refs[name] = true
		}
	}
	return refs
}

// These helpers are copied with the oracle so a branch change to its scanner cannot change the oracle too.
func eachMainScratchpadMention(buffer []byte, fn func(name []byte) bool) {
	for at := 0; ; {
		i := bytes.Index(buffer[at:], []byte("s/"))
		if i < 0 {
			return
		}
		i += at
		at = i + 1
		start, end := i+2, i+2+12
		if end >= len(buffer) || mainScratchpadAlnum(buffer[end]) || !mainScratchpadDigits(buffer[start:end]) || !mainScratchpadLeftBoundary(buffer, i) {
			continue
		}
		if !fn(buffer[start:end]) {
			return
		}
	}
}

func mainScratchpadAlnum(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

func mainScratchpadDigits(b []byte) bool {
	for _, c := range b {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

func mainScratchpadLeftBoundary(buffer []byte, at int) bool {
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
	return size == 1 && mainJSONEscapeEndsAt(buffer, at)
}

func mainJSONEscapeEndsAt(buffer []byte, end int) bool {
	if strings.IndexByte("bfnrt", buffer[end-1]) >= 0 && mainEscapeStartsAt(buffer, end-2) {
		return true
	}
	return end >= 6 && buffer[end-5] == 'u' && mainIsHex(buffer[end-4:end]) && mainEscapeStartsAt(buffer, end-6)
}

func mainEscapeStartsAt(buffer []byte, slash int) bool {
	run := 0
	for k := slash; k >= 0 && buffer[k] == '\\'; k-- {
		run++
	}
	return run%2 == 1
}

func mainIsHex(b []byte) bool {
	for _, c := range b {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F') {
			return false
		}
	}
	return true
}

func TestR5RawByteRegressions(t *testing.T) {
	const id = "12345678-1234-4234-8234-123456789abc"
	const projectPath = "claude-tmp/claude-1000/-r&d/" + id + "/scratch.txt"
	cases := []struct {
		name, line string
		want       bool
	}{
		{"array-amp", `{"type":"user","message":{"content":[],"path":"` + projectPath + `"}}`, true},
		{"amp-result-sibling", `{"type":"user","message":{"content":[{"type":"tool_result","content":"ok"}],"path":"` + projectPath + `"}}`, true},
		{"tool-key-amp", `{"type":"assistant","message":{"content":[{"type":"tool_use","input":{"` + projectPath + `":1}}]}}`, true},
		{"duplicate-content", `{"type":"user","message":{"content":"` + projectPath + `","content":[]}}`, true},
		{"duplicate-path", `{"type":"user","message":{"content":[],"path":"` + projectPath + `","path":"none"}}`, true},
		{"upper-prefix", `{"type":"user","message":{"content":"CLAUDE-TMP/CLAUDE-1000/-project/` + id + `/scratch.txt"}}`, true},
		{"result-alone", `{"type":"user","message":{"content":[{"type":"tool_result","content":"` + projectPath + `"}]}}`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := map[string]bool{}
			collectTranscriptRefs([]byte(tc.line), got, map[string]bool{})
			if got[id] != tc.want {
				t.Fatalf("mention=%t want %t, refs=%v", got[id], tc.want, got)
			}
		})
	}
}

func TestR5YieldDuringChangedTranscriptRefreshStopsPass(t *testing.T) {
	c, now := world(t)
	future := now.Add(10 * 24 * time.Hour)
	c.Mode, c.OutsideMode, c.Window = ModeAct, ModeLog, windowAround(future)
	ids := []string{"123456789010", "123456789011"}
	for _, id := range ids {
		makeProbe(t, filepath.Join(c.Root, "s", id), now)
	}
	ownScratchpads(t, c, deadSession, now, ids...)
	writeTranscript(t, c, indexSession, fillerLines(3), future)
	path := filepath.Join(c.Projects, "-project", indexSession+".jsonl")
	h := dryRunHooks(c, emptyProcRoot(t), future)
	liveCalls, opens, failed := 0, 0, false
	h.Live = func(context.Context) (map[string]bool, error) {
		liveCalls++
		// The second process snapshot follows the second direct read. Appending here
		// changes the transcript signature so validation must open it a third time.
		if liveCalls == 2 {
			appendFile(t, path, fillerLines(1))
		}
		return map[string]bool{indexSession: true, oldID: true, otherID: true}, nil
	}
	previous := openLiveTranscript
	t.Cleanup(func() { openLiveTranscript = previous })
	openLiveTranscript = func(path string) (*os.File, error) {
		opens++
		return previous(path)
	}
	h.Yield = func(context.Context) error {
		if opens == 3 && !failed {
			failed = true
			return fmt.Errorf("pressure meter failed: %w", ErrYield)
		}
		return nil
	}
	r := Run(t.Context(), c, h)
	if !errors.Is(r.Err, ErrYield) || !failed || opens != 3 {
		t.Fatalf("refresh yield did not abort pass: err=%v failed=%t opens=%d live=%d items=%+v", r.Err, failed, opens, liveCalls, r.Items)
	}
	for _, id := range ids {
		if !exists(t, filepath.Join(c.Root, "s", id, "data")) {
			t.Fatalf("candidate %s removed after transcript refresh error", id)
		}
	}
}

// mentionsOutsideResults independently locates source spans with encoding/json and masks only typed
// tool_result content values. It deliberately does not call the production masker. Transcript
// records are JSONL, so both the oracle and this independent exclusion check operate per line.
func mentionsOutsideResults(line []byte) map[string]bool {
	refs := map[string]bool{}
	for _, record := range bytes.Split(line, []byte{'\n'}) {
		for name := range mentionsOutsideRecord(record) {
			refs[name] = true
		}
	}
	return refs
}

func mentionsOutsideRecord(line []byte) map[string]bool {
	full := collectTranscriptRefsMainA6ff9a74(line)
	root, err := parseTestJSONRanges(line)
	if err != nil || root.kind != '{' || root.duplicate || testJSONHasDuplicateKeys(line) {
		return full
	}
	typ, ok := root.fields["type"]
	if !ok || typ.kind != 's' || (typ.text != "user" && typ.text != "assistant") {
		return full
	}
	message, ok := root.fields["message"]
	if !ok || message.kind != '{' || message.duplicate {
		return full
	}
	content, ok := message.fields["content"]
	if !ok || content.kind == 's' {
		return full
	}
	if content.kind != '[' {
		return full
	}
	var spans [][2]int
	for _, block := range content.items {
		if block.kind != '{' || block.duplicate {
			return full
		}
		blockType, ok := block.fields["type"]
		if !ok || blockType.kind != 's' {
			return full
		}
		switch blockType.text {
		case "text", "tool_use":
		case "tool_result":
			if value, exists := block.fields["content"]; exists {
				spans = append(spans, [2]int{value.start, value.end})
			}
		default:
			return full
		}
	}
	outside := append([]byte(nil), line...)
	for _, span := range spans {
		for i := span[0]; i < span[1]; i++ {
			outside[i] = ' '
		}
	}
	return collectTranscriptRefsMainA6ff9a74(outside)
}

type testJSONRange struct {
	kind      byte
	text      string
	start     int
	end       int
	fields    map[string]*testJSONRange
	items     []*testJSONRange
	duplicate bool
}

func parseTestJSONRanges(line []byte) (*testJSONRange, error) {
	if !json.Valid(line) {
		return nil, fmt.Errorf("invalid json")
	}
	d := json.NewDecoder(bytes.NewReader(line))
	d.UseNumber()
	var parse func() (*testJSONRange, error)
	parse = func() (*testJSONRange, error) {
		start := int(d.InputOffset())
		for start < len(line) && (line[start] == ' ' || line[start] == '\t' || line[start] == '\r' || line[start] == '\n' || line[start] == ':' || line[start] == ',') {
			start++
		}
		tok, err := d.Token()
		if err != nil {
			return nil, err
		}
		n := &testJSONRange{start: start}
		switch value := tok.(type) {
		case json.Delim:
			n.kind = byte(value)
			if value == '{' {
				n.fields = map[string]*testJSONRange{}
				for d.More() {
					keyToken, err := d.Token()
					if err != nil {
						return nil, err
					}
					key, ok := keyToken.(string)
					if !ok {
						return nil, fmt.Errorf("invalid object key")
					}
					child, err := parse()
					if err != nil {
						return nil, err
					}
					if _, exists := n.fields[key]; exists {
						n.duplicate = true
					}
					n.fields[key] = child
				}
				if _, err := d.Token(); err != nil {
					return nil, err
				}
			} else if value == '[' {
				for d.More() {
					child, err := parse()
					if err != nil {
						return nil, err
					}
					n.items = append(n.items, child)
				}
				if _, err := d.Token(); err != nil {
					return nil, err
				}
			} else {
				return nil, fmt.Errorf("unexpected delimiter")
			}
		case string:
			n.kind, n.text = 's', value
		case json.Number:
			n.kind = 'n'
		case bool:
			n.kind = 'b'
		case nil:
			n.kind = '0'
		default:
			return nil, fmt.Errorf("unknown token")
		}
		n.end = int(d.InputOffset())
		return n, nil
	}
	root, err := parse()
	if err != nil {
		return nil, err
	}
	if _, err := d.Token(); err == nil {
		return nil, fmt.Errorf("trailing token")
	}
	return root, nil
}

func testJSONHasDuplicateKeys(line []byte) bool {
	d := json.NewDecoder(bytes.NewReader(line))
	var value func() (bool, error)
	value = func() (bool, error) {
		tok, err := d.Token()
		if err != nil {
			return false, err
		}
		delim, ok := tok.(json.Delim)
		if !ok {
			return false, nil
		}
		switch delim {
		case '{':
			seen := map[string]bool{}
			duplicate := false
			for d.More() {
				k, err := d.Token()
				if err != nil {
					return false, err
				}
				key, ok := k.(string)
				if !ok {
					return false, fmt.Errorf("bad key")
				}
				if seen[key] {
					duplicate = true
				}
				seen[key] = true
				childDup, err := value()
				if err != nil {
					return false, err
				}
				duplicate = duplicate || childDup
			}
			if _, err := d.Token(); err != nil {
				return false, err
			}
			return duplicate, nil
		case '[':
			duplicate := false
			for d.More() {
				childDup, err := value()
				if err != nil {
					return false, err
				}
				duplicate = duplicate || childDup
			}
			if _, err := d.Token(); err != nil {
				return false, err
			}
			return duplicate, nil
		default:
			return false, fmt.Errorf("unexpected delimiter")
		}
	}
	duplicate, err := value()
	return err != nil || duplicate
}

func FuzzMentionsVsMain(f *testing.F) {
	const id = "12345678-1234-4234-8234-123456789abc"
	p := "claude-tmp/claude-1000/-project/" + id + "/scratch.txt"
	seeds := []string{
		`{"type":"user","message":{"content":"` + p + `"}}`,
		`{"type":"user","message":{"content":[{"type":"tool_result","content":"` + p + `"}]}}`,
		`{"type":"assistant","message":{"content":[{"type":"tool_result","content":"` + p + `"},{"type":"tool_result","content":"` + p + `"}]}}`,
		`{"type":"user","message":{"content":[],"path":"claude-tmp/claude-1000/-r&d/` + id + `/x"}}`,
		`{"type":"user","message":{"content":"x","content":"` + p + `"}}`,
		`{"type":"assistant","message":{"content":[{"type":"tool_use","input":{"command":"cat ` + p + `"}}]}}`,
		`{"type":"user","message":{"content":"CLAUDE-TMP/CLAUDE-1000/-project/` + id + `/x"}}`,
		`{"type":"assistant","message":{"content":[{"type":"tool_result","content":"ignored"},{"type":"text","text":"` + p + `"}]}}`,
		`{"type":"attachment","attachment":{"scratchpadDirectory":"claude-tmp/claude-1000/s/123456789012/scratchpad"}}`,
		`{"type":"user","message":{"content":"s\/123456789012"}}`,
		`{"type":"user","message":{"content":"claude-tmp\u002fclaude-1000\u002f-project\u002f` + id + `\u002fscratch.txt"}}`,
		`{"type":"user","message":{"content":"claude-tmp/claude-1000/-r\u0026d/` + id + `/scratch.txt"}}`,
		`{"type":"user","message":{"content":"claude-tmp/claude-1000/-r&d/` + id + `/x","note":"x\u0026"}}`,
		`{"type":"user","message":{"content":[{"type":"tool_result","content":"` + p + `"}],"path":"` + p + `"}}`,
		`{"type":"user","message":{"content":"` + p + `","path":"first","path":"second"}}`,
		`{"type":"assistant","message":{"content":[{"type":"tool_use","input":{"cmd":"` + p + `"}}]}}`,
		`{"type":"user","message":{"content":"` + p + `"}}` + "\n" + `{"type":"assistant","message":{"content":[{"type":"tool_result","content":"` + p + `"}]}}`,
		`{"type":"attachment","attachment":{"type":"file","filename":"` + p + `"}}`,
		`{"type":"assistant","message":{"content":[{"type":"text","content":"` + p + `"}]}}`,
		`{"type":"assistant","message":{"content":[{"type":"tool_use","input":{"` + p + `":1}}]}}`,
		`{"type":"user","message":{"content":[{"type":"tool_result","content":"x"}],"path":"` + p + `"}}`,
		`{"type":"user","message":{"content":"s/123456789012/scratchpad"}}`,
		`{"type":"user","message":{"content":"claude-tmp/claude-1000/s/123456789012/scratchpad"}}`,
		`{"type":"assistant","message":{"content":[{"type":"tool_use","input":{"cmd":"cat s/123456789012/data"}}]}}`,
	}
	seeds = append(seeds, "0\n{\"type\":\"assistant\",\"message\":{\"content\":[{\"type\":\"tool_result\",\"content\":\"ClAude-tmp/ClAude-1000/0/00000000-0000-0000-0000-000000000000 \"}]}}")
	for _, seed := range seeds {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, line string) {
		oracle := collectMainJSONLRefs([]byte(line))
		if len(oracle) == 0 {
			return
		}
		allowed := mentionsOutsideResults([]byte(line))
		got, _ := func() (map[string]bool, map[string]bool) {
			m, s := map[string]bool{}, map[string]bool{}
			collectTranscriptRefs([]byte(line), m, s)
			return m, s
		}()
		for name := range allowed {
			if !got[name] {
				t.Fatalf("branch missed main reference %q in %q (main=%v outside=%v)", name, line, oracle, allowed)
			}
		}
	})
}
