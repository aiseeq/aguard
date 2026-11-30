package agentwait

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aiseeq/aguard/internal/statefile"
)

type r3Main struct {
	Started bool             `json:"started"`
	Files   map[string]*File `json:"files"`
	Workers workerCache      `json:"workers,omitzero"`
}

// r3MainSave пишет как main: statefile.Load (даёт remembered root), затем statefile.Save полного json.Marshal.
func r3MainSave(t *testing.T, path string, started bool, files map[string]*File, workers *workerCache) {
	t.Helper()
	if _, err := statefile.Load(path); err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(struct {
		Started bool             `json:"started"`
		Files   map[string]*File `json:"files"`
	}{started, files})
	if err != nil {
		t.Fatal(err)
	}
	if err := statefile.Save(path, b); err != nil {
		t.Fatal(err)
	}
	if workers != nil {
		wp := workerCachePath(path)
		if _, err := statefile.Load(wp); err != nil {
			t.Fatal(err)
		}
		wb, err := json.Marshal(*workers)
		if err != nil {
			t.Fatal(err)
		}
		if err := statefile.Save(wp, wb); err != nil {
			t.Fatal(err)
		}
	}
}

// r3MainRead читает как main LoadState.
func r3MainRead(t *testing.T, path string) r3Main {
	t.Helper()
	var s r3Main
	b, err := statefile.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &s); err != nil {
		t.Fatal(err)
	}
	wb, err := statefile.Load(workerCachePath(path))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(wb, &s.Workers); err != nil {
		t.Fatal(err)
	}
	if s.Files == nil {
		s.Files = map[string]*File{}
	}
	return s
}

func r3Compare(t *testing.T, step string, path string) {
	t.Helper()
	want := r3MainRead(t, path)
	got, err := LoadState(path)
	if err != nil {
		t.Fatalf("%s: tree LoadState: %v", step, err)
	}
	if got.Started != want.Started || !persistedFilesEqual(got.Files, want.Files) {
		gb, _ := json.Marshal(got.Files)
		wb, _ := json.Marshal(want.Files)
		t.Errorf("%s: files differ\n tree: %s\n main: %s", step, gb, wb)
	}
	gw, _ := json.Marshal(got.Workers)
	ww, _ := json.Marshal(want.Workers)
	if string(gw) != string(ww) {
		t.Errorf("%s: workers differ\n tree: %s\n main: %s", step, gw, ww)
	}
	j, _ := os.ReadFile(workerCachePath(path) + ".journal")
	t.Logf("%s: workers journal: %s", step, strings.TrimSpace(string(j)))
}

// Журнал, записанный main (statefile.Save с diff), читается деревом так же, как main.
func TestR3MainJournalFiles(t *testing.T) {
	path := filepath.Join(t.TempDir(), "offsets.json")
	files := map[string]*File{
		"a": {Offset: 1, Seen: map[string]int64{"x": 1}},
		"b": {Offset: 2, Pending: pendingForTest("b0"), Line: 3},
		"c": {Offset: 3},
	}
	r3MainSave(t, path, false, files, nil)
	r3Compare(t, "s0", path)
	files["a"].Offset = 5
	files["a"].Seen["y"] = 2
	delete(files, "b")
	files["d"] = &File{Offset: 7, OpenAt: map[int]int64{1: 2}}
	files["c"].Cwd = "/c"
	r3MainSave(t, path, true, files, nil)
	r3Compare(t, "s1", path)
	files["a"].Seen = nil
	files["c"].Pending = pendingForTest("c1")
	files["d"].OpenAt[5] = 6
	r3MainSave(t, path, true, files, nil)
	r3Compare(t, "s2", path)
	files["c"].Pending = pendingForTest("c2")
	files["a"].Offset = 9
	r3MainSave(t, path, true, files, nil)
	r3Compare(t, "s3", path)
}

func TestR3MainJournalWorkers(t *testing.T) {
	path := filepath.Join(t.TempDir(), "offsets.json")
	files := map[string]*File{"a": {Offset: 1}}
	w := &workerCache{RootMod: 1}
	r3MainSave(t, path, true, files, w)
	r3Compare(t, "w0 no tasks", path)
	w.Tasks = map[string]*workerTask{"t1": {StatusMod: 1, StatusSize: 2, Ended: stamp}}
	r3MainSave(t, path, true, files, w)
	r3Compare(t, "w1 tasks appear", path)
	w.Tasks["t1"].StatusSize = 3
	w.Tasks["t2"] = &workerTask{Done: true, Sources: []workerTranscript{{Key: "k", Size: 1, Mtime: 2}}}
	w.RootMod = 2
	r3MainSave(t, path, true, files, w)
	r3Compare(t, "w2 change+add", path)
	w.Tasks = nil
	r3MainSave(t, path, true, files, w)
	r3Compare(t, "w3 all tasks gone", path)
}

// Сбой уплотнения SavePatchStream между заменой снимка и усечением журнала.
func TestR3CompactStreamCrashWindow(t *testing.T) {
	path := filepath.Join(t.TempDir(), "offsets.json")
	st := &State{Started: true, Files: map[string]*File{"a": {Offset: 1}, "b": {Offset: 1}}}
	if err := st.Save(path); err != nil {
		t.Fatal(err)
	}
	st, err := LoadState(path)
	if err != nil {
		t.Fatal(err)
	}
	st.Files["a"].Offset = 2
	if err := st.Save(path); err != nil {
		t.Fatal(err)
	}
	journal, err := os.ReadFile(path + ".journal")
	if err != nil || len(journal) == 0 {
		t.Fatalf("journal after first patch: %q %v", journal, err)
	}
	st, err = LoadState(path)
	if err != nil {
		t.Fatal(err)
	}
	st.Files["a"].Offset = 3
	st.Files["b"].Cwd = strings.Repeat("x", 300<<10)
	// Build the same new patch against a larger snapshot so it remains in the
	// journal, matching the durable state immediately before compactStream's truncate.
	patchPath := filepath.Join(t.TempDir(), "offsets.json")
	seed, err := json.Marshal(map[string]any{
		"started": true,
		"files":   map[string]*File{"a": {Offset: 2}, "b": {Offset: 1}},
		"padding": strings.Repeat("p", 2<<20),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := statefile.SaveAtomic(patchPath, func(w io.Writer) error { _, e := w.Write(seed); return e }); err != nil {
		t.Fatal(err)
	}
	patchState, err := LoadState(patchPath)
	if err != nil {
		t.Fatal(err)
	}
	patchState.Files["a"].Offset = 3
	patchState.Files["b"].Cwd = strings.Repeat("x", 300<<10)
	if err := patchState.Save(patchPath); err != nil {
		t.Fatal(err)
	}
	newPatch, err := os.ReadFile(patchPath + ".journal")
	if err != nil || len(newPatch) == 0 {
		t.Fatalf("new patch journal: %d bytes, %v", len(newPatch), err)
	}
	if err := st.Save(path); err != nil {
		t.Fatal(err)
	}
	after, _ := os.ReadFile(path + ".journal")
	t.Logf("journal after compacting patch: %d bytes", len(after))
	ok, err := LoadState(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("completed save: a.Offset=%d", ok.Files["a"].Offset)
	// Состояние диска после rename снимка и до journal.Truncate(0): старые записи
	// и новый патч уже синхронизированы в журнале.
	crashJournal := append(append([]byte(nil), journal...), newPatch...)
	if err := os.WriteFile(path+".journal", crashJournal, 0o600); err != nil {
		t.Fatal(err)
	}
	crashed, err := LoadState(path)
	if err != nil {
		t.Fatal(err)
	}
	if crashed.Files["a"].Offset != 3 {
		t.Errorf("crash between snapshot rename and journal truncate rolls a.Offset back: got %d, want 3", crashed.Files["a"].Offset)
	}
}
