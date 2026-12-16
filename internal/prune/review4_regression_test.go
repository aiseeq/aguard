package prune

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestR4ParsedRecordKeepsUnmodeledFields(t *testing.T) {
	path := "claude-tmp/claude-1000/-project/" + oldID + "/brief.md"
	for _, tc := range []struct {
		name, body string
		keep       bool
	}{
		{"attachment-other", fmt.Sprintf(`{"type":"attachment","attachment":{"type":"file","filename":%q}}`+"\n", path), true},
		{"user-extra", fmt.Sprintf(`{"type":"user","message":{"content":"abc","path":%q}}`+"\n", path), true},
		{"text-shape", fmt.Sprintf(`{"type":"assistant","message":{"content":[{"type":"text","content":%q}]}}`+"\n", path), true},
		{"tool-key", fmt.Sprintf(`{"type":"assistant","message":{"content":[{"type":"tool_use","input":{%q:1}}]}}`+"\n", path), true},
		{"result-alone", fmt.Sprintf(`{"type":"user","message":{"content":[{"type":"tool_result","content":%q}]}}`+"\n", path), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, now := world(t)
			future := now.Add(10 * 24 * time.Hour)
			c.Mode, c.OutsideMode, c.Window = ModeAct, ModeLog, windowAround(future)
			writeTranscript(t, c, indexSession, tc.body, future)
			h := dryRunHooks(c, emptyProcRoot(t), future)
			h.Live = func(context.Context) (map[string]bool, error) {
				return map[string]bool{indexSession: true, otherID: true}, nil
			}
			r := Run(t.Context(), c, h)
			if r.Err != nil {
				t.Fatal(r.Err)
			}
			target := filepath.Join(c.Root, "-project", oldID)
			if got := exists(t, filepath.Join(target, "scratch.txt")); got != tc.keep {
				t.Fatalf("file exists=%t, want %t; items=%+v", got, tc.keep, r.Items)
			}
		})
	}
}

func TestR4ShortScratchpadReferencesStay(t *testing.T) {
	const n = "123456789012"
	for _, tc := range []struct{ name, body string }{
		{"short", `{"type":"attachment","attachment":{"scratchpadDirectory":"s/` + n + `/scratchpad"}}` + "\n"},
		{"short-claude", `{"type":"attachment","attachment":{"scratchpadDirectory":"claude-tmp/claude-1000/s/` + n + `/scratchpad"}}` + "\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, now := world(t)
			future := now.Add(10 * 24 * time.Hour)
			c.Mode, c.OutsideMode, c.Window = ModeAct, ModeLog, windowAround(future)
			target := filepath.Join(c.Root, "s", n)
			makeProbe(t, target, now)
			ownScratchpads(t, c, deadSession, now, n)
			writeTranscript(t, c, indexSession, tc.body, future)
			h := dryRunHooks(c, emptyProcRoot(t), future)
			h.Live = func(context.Context) (map[string]bool, error) {
				return map[string]bool{indexSession: true, oldID: true, otherID: true}, nil
			}
			r := Run(t.Context(), c, h)
			if r.Err != nil || !exists(t, filepath.Join(target, "data")) {
				t.Fatalf("short scratchpad reference was lost: err=%v items=%+v", r.Err, r.Items)
			}
		})
	}
}

func TestR4ScratchSameSignatureReread(t *testing.T) {
	c, now := world(t)
	future := now.Add(10 * 24 * time.Hour)
	c.Mode, c.OutsideMode, c.Window = ModeAct, ModeLog, windowAround(future)
	const n = "123456789012"
	target := filepath.Join(c.Root, "s", n)
	makeProbe(t, target, now)
	ownScratchpads(t, c, deadSession, now, n)
	newBody := `{"type":"assistant","message":{"content":[{"type":"tool_use","input":{"command":"cat s/` + n + `/data"}}]}}` + "\n"
	oldBody := strings.Repeat("x", len(newBody)-1) + "\n"
	writeTranscript(t, c, indexSession, oldBody, future)
	path := filepath.Join(c.Projects, "-project", indexSession+".jsonl")
	h := dryRunHooks(c, emptyProcRoot(t), future)
	calls := 0
	h.Live = func(context.Context) (map[string]bool, error) {
		calls++
		if calls == 2 {
			before, err := os.Stat(path)
			if err != nil {
				return nil, err
			}
			if err := os.WriteFile(path, []byte(newBody), 0600); err != nil {
				return nil, err
			}
			if err := os.Chtimes(path, before.ModTime(), before.ModTime()); err != nil {
				return nil, err
			}
			after, err := os.Stat(path)
			if err != nil {
				return nil, err
			}
			if !os.SameFile(before, after) || before.Size() != after.Size() || !before.ModTime().Equal(after.ModTime()) {
				return nil, fmt.Errorf("test rewrite changed transcript signature")
			}
		}
		return map[string]bool{indexSession: true, oldID: true, otherID: true}, nil
	}
	r := Run(t.Context(), c, h)
	if r.Err != nil || !exists(t, filepath.Join(target, "data")) {
		t.Fatalf("same-signature transcript rewrite was missed: err=%v calls=%d items=%+v", r.Err, calls, r.Items)
	}
}

func TestR4ScratchReadYieldStopsPass(t *testing.T) {
	for _, stage := range []int{1, 2} {
		t.Run(fmt.Sprintf("yield%d", stage), func(t *testing.T) {
			c, now := world(t)
			future := now.Add(10 * 24 * time.Hour)
			c.Mode, c.OutsideMode, c.Window = ModeAct, ModeLog, windowAround(future)
			ids := []string{"123456789010", "123456789011"}
			for _, id := range ids {
				makeProbe(t, filepath.Join(c.Root, "s", id), now)
			}
			ownScratchpads(t, c, deadSession, now, ids...)
			writeTranscript(t, c, indexSession, fillerLines(3), future)
			h := dryRunHooks(c, emptyProcRoot(t), future)
			h.Live = func(context.Context) (map[string]bool, error) {
				return map[string]bool{indexSession: true, oldID: true, otherID: true}, nil
			}
			opens, failed := 0, false
			previous := openLiveTranscript
			t.Cleanup(func() { openLiveTranscript = previous })
			openLiveTranscript = func(path string) (*os.File, error) {
				opens++
				return previous(path)
			}
			h.Yield = func(context.Context) error {
				if opens == stage && !failed {
					failed = true
					return fmt.Errorf("pressure meter failed")
				}
				return nil
			}
			r := Run(t.Context(), c, h)
			if !errors.Is(r.Err, ErrYield) || !failed {
				t.Fatalf("yield failure did not abort pass: err=%v opens=%d", r.Err, opens)
			}
			for _, id := range ids {
				if !exists(t, filepath.Join(c.Root, "s", id, "data")) {
					t.Fatalf("candidate %s removed after transcript read error", id)
				}
			}
		})
	}
}
