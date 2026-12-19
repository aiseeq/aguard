package prune

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// goneTranscriptWorld: сессия deadSession назвала scratchpad n и упомянула чужой, индекс это запомнил,
// затем транскрипт исчез с диска.
func goneTranscriptWorld(t *testing.T, n, foreign string) (c Config, h Hooks, state string) {
	t.Helper()
	c, now := world(t)
	old, future := now.Add(-10*24*time.Hour), now.Add(10*24*time.Hour)
	for _, name := range []string{n, foreign} {
		if name != "" {
			makeProbe(t, filepath.Join(c.Root, "s", name), old)
		}
	}
	body := scratchpadAttachment(n)
	if foreign != "" {
		body += `{"message":"ls claude-tmp/claude-1000/s/` + foreign + `/scratchpad"}` + "\n"
		const owner = "99999999-9999-4999-8999-999999999999"
		ownScratchpads(t, c, owner, old, foreign)
	}
	writeTranscript(t, c, deadSession, body, old)
	state = filepath.Join(t.TempDir(), "transcripts.json")
	c.Mode, c.OutsideMode, c.Window = ModeAct, ModeLog, windowAround(future)
	h = dryRunHooks(c, emptyProcRoot(t), future)
	h.References = func(ctx context.Context, since time.Time, pause func(context.Context) error) (*References, error) {
		return NewReferencesState(ctx, c.Home, c.Projects, state, since, pause)
	}
	h.Live = func(context.Context) (map[string]bool, error) {
		return map[string]bool{oldID: true, otherID: true}, nil
	}
	if _, err := h.References(t.Context(), future.Add(-c.Age.D()), nil); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(deadTranscript(c)); err != nil {
		t.Fatal(err)
	}
	return c, h, state
}

func deadTranscript(c Config) string {
	return filepath.Join(c.Projects, "-project", deadSession+".jsonl")
}

func indexedPaths(t *testing.T, state string) map[string]*transcriptFile {
	t.Helper()
	index, err := loadTranscriptIndex(state)
	if err != nil || index.dropped != "" {
		t.Fatalf("индекс: %v %s", err, index.dropped)
	}
	return index.Files
}

// Транскрипт убран с диска, его папка осталась: хозяин известен, папка уходит по прежним правилам, а за ней и запись.
func TestScratchpadOfGoneTranscriptIsRemoved(t *testing.T) {
	const n, foreign = "123456789012", "210987654321"
	c, h, state := goneTranscriptWorld(t, n, foreign)
	r := Run(context.Background(), c, h)
	if r.Err != nil {
		t.Fatal(r.Err)
	}
	if count, _ := r.OwnerlessScratchpads(); count != 0 {
		t.Errorf("папок без хозяина %d: %+v", count, r.Items)
	}
	if exists(t, filepath.Join(c.Root, "s", n)) {
		t.Errorf("папка ушедшей сессии осталась: %+v", r.Items)
	}
	// Старая запись упоминает чужую папку, но по MTime она вне окна mentions и папку не держит.
	if exists(t, filepath.Join(c.Root, "s", foreign)) {
		t.Errorf("упоминание в записи исчезнувшего транскрипта держит чужую папку: %+v", r.Items)
	}
	if _, ok := indexedPaths(t, state)[deadTranscript(c)]; !ok {
		t.Error("запись ушла раньше папки")
	}
	if r := Run(context.Background(), c, h); r.Err != nil {
		t.Fatal(r.Err)
	}
	if _, ok := indexedPaths(t, state)[deadTranscript(c)]; ok {
		t.Error("папки нет, а запись осталась в индексе")
	}
}

// Упоминания записи действуют по MTime транскрипта, а не по времени, когда он исчез.
func TestMentionsOfGoneTranscriptExpireByMTime(t *testing.T) {
	const n, foreign = "123456789012", "210987654321"
	c, _, state := goneTranscriptWorld(t, n, foreign)
	read := func(since time.Time) map[string]bool {
		refs, err := NewReferencesState(t.Context(), c.Home, c.Projects, state, since, nil)
		if err != nil {
			t.Fatal(err)
		}
		if !refs.ScratchpadOwners()[scratchpadRefPrefix+n][deadSession] {
			t.Fatalf("хозяин %s потерян: %v", n, refs.ScratchpadOwners())
		}
		return refs.TranscriptIDs()
	}
	at := time.Now().Add(-10 * 24 * time.Hour)
	if ids := read(at.Add(-time.Hour)); !ids[scratchpadRefPrefix+foreign] {
		t.Errorf("упоминание внутри окна пропало: %v", ids)
	}
	if ids := read(at.Add(time.Hour)); ids[scratchpadRefPrefix+foreign] || ids[deadSession] {
		t.Errorf("упоминание старше окна осталось: %v", ids)
	}
}

// Папки нет: запись исчезнувшего транскрипта уходит сразу.
func TestGoneTranscriptWithoutScratchpadLeavesIndex(t *testing.T) {
	const n = "123456789012"
	c, h, state := goneTranscriptWorld(t, n, "")
	if err := os.RemoveAll(filepath.Join(c.Root, "s", n)); err != nil {
		t.Fatal(err)
	}
	if _, err := h.References(t.Context(), time.Now(), nil); err != nil {
		t.Fatal(err)
	}
	if files := indexedPaths(t, state); len(files) != 0 {
		t.Fatalf("запись осталась: %v", files)
	}
}

// Сессия ожила, а транскрипта на диске ещё нет: папка цела.
func TestScratchpadOfRevivedSessionWithoutTranscriptStays(t *testing.T) {
	const n = "123456789012"
	c, h, _ := goneTranscriptWorld(t, n, "")
	h.Live = func(context.Context) (map[string]bool, error) {
		return map[string]bool{deadSession: true, oldID: true, otherID: true}, nil
	}
	r := Run(context.Background(), c, h)
	if r.Err != nil {
		t.Fatal(r.Err)
	}
	if !exists(t, filepath.Join(c.Root, "s", n)) {
		t.Fatalf("папка живой сессии удалена: %+v", r.Items)
	}
}
