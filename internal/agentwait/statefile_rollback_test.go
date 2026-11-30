package agentwait

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
)

// Откат на main: файлы, записанные деревом (снимок, журнал, уплотнение, кеш worker патчем), main читает так же.
func TestR3RollbackMainReadsTreeFiles(t *testing.T) {
	path := filepath.Join(t.TempDir(), "offsets.json")
	st := &State{Started: true, Files: map[string]*File{"a": {Offset: 1, Seen: map[string]int64{"x": 1}}, "b": {Offset: 2}}}
	st.Workers = workerCache{RootMod: 1, Tasks: map[string]*workerTask{"t1": {StatusSize: 1}}}
	st.workersDirty = true
	if err := st.Save(path); err != nil {
		t.Fatal(err)
	}
	check := func(step string) {
		t.Helper()
		tree, err := LoadState(path)
		if err != nil {
			t.Fatal(err)
		}
		main := r3MainRead(t, path)
		if tree.Started != main.Started || !persistedFilesEqual(tree.Files, main.Files) {
			t.Errorf("%s: main reads files differently", step)
		}
		gw, _ := json.Marshal(tree.Workers)
		mw, _ := json.Marshal(main.Workers)
		if string(gw) != string(mw) {
			t.Errorf("%s: main reads workers differently\n tree %s\n main %s", step, gw, mw)
		}
	}
	check("snapshot")
	for i, change := range []func(*State){
		func(s *State) { s.Files["a"].Offset = 5; s.Files["c"] = &File{Offset: 3, Pending: pendingForTest("c")} },
		func(s *State) {
			delete(s.Files, "b")
			s.Workers.Tasks["t2"] = &workerTask{Done: true}
			s.workersDirty = true
		},
		func(s *State) {
			s.Files["a"].Seen = nil
			delete(s.Workers.Tasks, "t1")
			s.Workers.RootMod = 2
			s.workersDirty = true
		},
		func(s *State) { s.Files["c"].Cwd = strings.Repeat("y", 300<<10) }, // уплотнение SavePatchStream
		func(s *State) { s.Files["a"].Offset = 9 },
	} {
		s, err := LoadState(path)
		if err != nil {
			t.Fatal(err)
		}
		change(s)
		if err := s.Save(path); err != nil {
			t.Fatal(err)
		}
		check("round " + string(rune('1'+i)))
	}
}
