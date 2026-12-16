package prune

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestReview2DecodedReferenceForms(t *testing.T) {
	const uuid = "12345678-1234-4234-8234-123456789abc"
	const scratch = "123456789012"
	cases := []struct {
		name, line, want string
	}{
		{"escaped-attachment", strings.ReplaceAll(uuidScratchpadAttachment("-project", uuid), "/", `\/`), strings.ToUpper(uuid)},
		{"escaped-s-attachment", strings.ReplaceAll(scratchpadAttachment(scratch), "/", `\/`), scratchpadRefPrefix + scratch},
		{"escaped-short-s", `{"type":"assistant","message":{"content":[{"type":"tool_use","input":{"command":"cat s\/` + scratch + `\/brief.md"}}]}}`, scratchpadRefPrefix + scratch},
		{"unicode-escaped-short-s", `{"type":"assistant","message":{"content":[{"type":"tool_use","input":{"command":"cat s\u002f` + scratch + `\u002fbrief.md"}}]}}`, scratchpadRefPrefix + scratch},
		{"escaped-no-lf", strings.TrimSuffix(strings.ReplaceAll(`{"type":"assistant","message":{"content":[{"type":"tool_use","input":{"command":"cat claude-tmp/claude-1000/-project/`+uuid+`/brief.md"}}]}}`+"\n", "/", `\/`), "\n"), strings.ToUpper(uuid)},
		{"malformed-escaped-tail", strings.TrimSuffix(strings.TrimSuffix(strings.ReplaceAll(`{"type":"assistant","message":{"content":[{"type":"tool_use","input":{"command":"cat claude-tmp/claude-1000/-project/`+uuid+`/brief.md"}}]}}`+"\n", "/", `\/`), "\n"), "]}}"), strings.ToUpper(uuid)},
		{"large-number", `{"type":"assistant","message":{"content":[{"type":"tool_use","input":{"huge":1e400,"command":"cat claude-tmp/claude-1000/-project/` + uuid + `/brief.md"}}]}}`, strings.ToUpper(uuid)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mentions, owners := map[string]bool{}, map[string]bool{}
			collectTranscriptRefs([]byte(tc.line), mentions, owners)
			key := strings.ToLower(tc.want)
			if strings.HasPrefix(tc.want, scratchpadRefPrefix) {
				if !mentions[key] && !owners[key] {
					t.Fatalf("decoded reference missing: mentions=%v owners=%v", mentions, owners)
				}
			} else if !mentions[key] && !owners[key] {
				t.Fatalf("decoded UUID reference missing: mentions=%v owners=%v", mentions, owners)
			}
		})
	}
}

func TestReview2CompleteToolResultWithoutLFDoesNotMention(t *testing.T) {
	const uuid = "12345678-1234-4234-8234-123456789abc"
	line := `{"type":"assistant","message":{"content":[{"type":"tool_result","content":"claude-tmp/claude-1000/-project/` + uuid + `/brief.md"}]}}`
	mentions, owners := map[string]bool{}, map[string]bool{}
	collectTranscriptRefs([]byte(line), mentions, owners)
	if mentions[strings.ToLower(uuid)] || owners[strings.ToLower(uuid)] {
		t.Fatalf("complete tool_result without LF was treated as a reference: mentions=%v owners=%v", mentions, owners)
	}
}

func TestReview2CompleteToolResultEOFIsParsedByType(t *testing.T) {
	line := `{"type":"assistant","message":{"content":[{"type":"tool_result","content":"claude-tmp/claude-1000/-p/` + oldID + `/brief.md"}]}}`
	home, projects, transcript := indexWorld(t, line)
	state := filepath.Join(home, "index.json")
	refs, err := NewReferencesState(t.Context(), home, projects, state, indexSince(t), nil)
	if err != nil {
		t.Fatal(err)
	}
	if refs.TranscriptIDs()[oldID] {
		t.Fatalf("complete tool_result without LF remained protected: %v", refs.TranscriptIDs())
	}
	appendFile(t, transcript, "\n")
	refs, err = NewReferencesState(t.Context(), home, projects, state, indexSince(t), nil)
	if err != nil {
		t.Fatal(err)
	}
	if refs.TranscriptIDs()[oldID] {
		t.Fatalf("tool_result became a reference after LF: %v", refs.TranscriptIDs())
	}
}

func TestReview2EscapedNoLFIndexPending(t *testing.T) {
	line := strings.ReplaceAll(`{"type":"assistant","message":{"content":[{"type":"tool_use","input":{"command":"cat claude-tmp/claude-1000/-p/`+oldID+`/brief.md"}}]}}`, "/", `\/`)
	home, projects, transcript := indexWorld(t, line)
	state := filepath.Join(home, "index.json")
	refs, err := NewReferencesState(t.Context(), home, projects, state, indexSince(t), nil)
	if err != nil {
		t.Fatal(err)
	}
	if !refs.TranscriptIDs()[oldID] {
		t.Fatalf("complete escaped tool_use at EOF did not protect target: %v", refs.TranscriptIDs())
	}
	appendFile(t, transcript, "\n")
	refs, err = NewReferencesState(t.Context(), home, projects, state, indexSince(t), nil)
	if err != nil {
		t.Fatal(err)
	}
	if !refs.TranscriptIDs()[oldID] {
		t.Fatalf("terminated escaped tool_use lost target: %v", refs.TranscriptIDs())
	}
}

func TestReview2LateUppercaseOwner(t *testing.T) {
	c, now := world(t)
	future := now.Add(10 * 24 * time.Hour)
	writeTranscript(t, c, indexSession, fillerLines(1), future)
	path := filepath.Join(c.Projects, "-project", indexSession+".jsonl")
	attachment := strings.Replace(uuidScratchpadAttachment("-project", oldID), oldID, strings.ToUpper(oldID), 1)
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(attachment); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	found, err := transcriptNamesScratchpad(context.Background(), path, oldID, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !found {
		t.Fatal("uppercase UUID attachment was not matched by direct transcript read")
	}
}

func TestReview2LiveDuringRead(t *testing.T) {
	c, now := world(t)
	future := now.Add(10 * 24 * time.Hour)
	c.Mode, c.OutsideMode, c.Window = ModeAct, ModeLog, windowAround(future)
	target := filepath.Join(c.Root, "-project", oldID)
	makeProbe(t, target, now.Add(-10*24*time.Hour))
	writeTranscript(t, c, indexSession, fillerLines(30), future)
	transcript := filepath.Join(c.Projects, "-project", indexSession+".jsonl")
	h := dryRunHooks(c, emptyProcRoot(t), future)
	resumed, injected := false, false
	opens := 0
	liveCalls := 0
	previous := openLiveTranscript
	t.Cleanup(func() { openLiveTranscript = previous })
	openLiveTranscript = func(path string) (*os.File, error) {
		opens++
		return previous(path)
	}
	h.Live = func(context.Context) (map[string]bool, error) {
		liveCalls++
		if liveCalls == 2 {
			appendFile(t, transcript, fillerLines(1))
		}
		return map[string]bool{indexSession: true, otherID: true, oldID: resumed}, nil
	}
	h.Yield = func(context.Context) error {
		if opens > 1 && !injected {
			injected = true
			resumed = true
		}
		return nil
	}
	r := Run(context.Background(), c, h)
	if r.Err != nil {
		t.Fatal(r.Err)
	}
	if !exists(t, target) {
		t.Fatalf("session resumed during shared transcript read and was removed: %+v", r.Items)
	}
	if !injected {
		t.Fatal("test did not resume the session during transcript read")
	}
	for _, item := range r.Items {
		if item.Path == target && item.Reason != "живая сессия" && !strings.Contains(item.Reason, "сомнение") {
			t.Fatalf("unexpected protection reason: %+v", item)
		}
	}
}

func TestReview2LiveBeforeUnlink(t *testing.T) {
	c, now := world(t)
	future := now.Add(10 * 24 * time.Hour)
	c.Mode, c.OutsideMode, c.Window = ModeAct, ModeLog, windowAround(future)
	target := filepath.Join(c.Root, "-project", oldID)
	makeProbe(t, target, now.Add(-10*24*time.Hour))
	writeTranscript(t, c, indexSession, fillerLines(1), future)
	h := dryRunHooks(c, emptyProcRoot(t), future)
	resumed := false
	liveCalls := 0
	h.Live = func(context.Context) (map[string]bool, error) {
		liveCalls++
		// The first three snapshots cover the scan and direct transcript check.
		// Resume only for the final pre-unlink snapshot.
		if liveCalls == 4 {
			resumed = true
		}
		return map[string]bool{indexSession: true, otherID: true, oldID: resumed}, nil
	}
	r := Run(context.Background(), c, h)
	if r.Err != nil {
		t.Fatal(r.Err)
	}
	if exists(t, target) {
		for _, item := range r.Items {
			if item.Path == target && item.Reason == "живая сессия" {
				return
			}
		}
	}
	t.Fatalf("candidate was not protected by the fresh pre-unlink Live snapshot: calls=%d exists=%t items=%+v", liveCalls, exists(t, target), r.Items)
}

func TestReview2LiveDuringRefreshRead(t *testing.T) {
	c, now := world(t)
	future := now.Add(10 * 24 * time.Hour)
	target := filepath.Join(c.Root, "-project", oldID)
	makeProbe(t, target, now.Add(-10*24*time.Hour))
	transcript := filepath.Join(c.Projects, "-project", indexSession+".jsonl")
	writeTranscript(t, c, indexSession, fillerLines(1), future)
	h := dryRunHooks(c, emptyProcRoot(t), future)
	resumed := false
	h.Live = func(context.Context) (map[string]bool, error) {
		return map[string]bool{indexSession: true, oldID: resumed}, nil
	}
	p := newScanPass(context.Background(), c, h, future)
	p.live = map[string]bool{indexSession: true}
	p.yield = func(context.Context) error { return nil }
	if err := p.ensureLiveTranscriptSnapshot(); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(transcript, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(fillerLines(1)); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	opens := 0
	previous := openLiveTranscript
	t.Cleanup(func() { openLiveTranscript = previous })
	openLiveTranscript = func(path string) (*os.File, error) {
		opens++
		return previous(path)
	}
	p.yield = func(context.Context) error {
		if opens > 0 && !resumed {
			resumed = true
			return os.WriteFile(filepath.Join(target, "new-live-output"), []byte("new"), 0o600)
		}
		return nil
	}
	reason, err := p.validateLiveTranscriptSnapshot(oldID)
	if err != nil {
		t.Fatal(err)
	}
	if reason != "живая сессия" || !exists(t, target) {
		t.Fatalf("live session resumed inside changed transcript read: reason=%q targetExists=%t", reason, exists(t, target))
	}
}

func TestReview2Cost(t *testing.T) {
	c, now := world(t)
	future := now.Add(10 * 24 * time.Hour)
	writeTranscript(t, c, indexSession, fillerLines(64), future)
	h := dryRunHooks(c, emptyProcRoot(t), future)
	h.Live = func(context.Context) (map[string]bool, error) { return map[string]bool{indexSession: true}, nil }
	p := newScanPass(context.Background(), c, h, future)
	p.live = map[string]bool{indexSession: true}
	p.yield = func(context.Context) error { return nil }
	opens := 0
	previous := openLiveTranscript
	t.Cleanup(func() { openLiveTranscript = previous })
	openLiveTranscript = func(path string) (*os.File, error) {
		opens++
		return previous(path)
	}
	start := time.Now()
	for i := 0; i < 6; i++ {
		if _, err := p.liveTranscriptReason(oldID); err != nil {
			t.Fatal(err)
		}
	}
	elapsed := time.Since(start)
	info, err := os.Stat(filepath.Join(c.Projects, "-project", indexSession+".jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if opens != 1 {
		t.Fatalf("shared pass opened %d live transcripts, want 1", opens)
	}
	t.Logf("candidates=6 opens=%d bytes=%d elapsed=%s", opens, info.Size(), elapsed)
}
