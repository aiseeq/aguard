package statefile

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
)

func TestSaveAtomicFailureKeepsPreviousSnapshotReadable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	original := []byte(`{"value":"before"}`)
	if err := Save(path, original); err != nil {
		t.Fatal(err)
	}
	wantErr := errors.New("writer failed")
	_, err := SaveAtomic(path, func(w io.Writer) error {
		_, writeErr := io.WriteString(w, `{"value":"partial`)
		if writeErr != nil {
			return writeErr
		}
		return wantErr
	})
	if !errors.Is(err, wantErr) {
		t.Fatalf("SaveAtomic error = %v, want %v", err, wantErr)
	}
	got, err := Load(path)
	if err != nil || !bytes.Equal(got, original) {
		t.Fatalf("snapshot after failed SaveAtomic = %s, %v", got, err)
	}
}

func testStreamLoad(path string) ([]byte, Version, error) {
	var state []byte
	version, err := LoadStream(path, func(r io.Reader) error {
		var e error
		state, e = io.ReadAll(r)
		if errors.Is(e, os.ErrNotExist) {
			state = []byte(`{}`)
			return nil
		}
		return e
	}, func(record []byte) error {
		var e error
		state, e = ApplyObjectPatch(state, record)
		return e
	})
	return state, version, err
}

func writeAtomic(t *testing.T, path, text string) Version {
	t.Helper()
	v, err := SaveAtomic(path, func(w io.Writer) error { _, e := io.WriteString(w, text); return e })
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func TestSavePatchStreamCompactsCallerSnapshot(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	padding := strings.Repeat("p", compactAt*4)
	initial := `{"padding":"` + padding + `","value":"initial"}`
	writeAtomic(t, path, initial)
	_, version, err := testStreamLoad(path)
	if err != nil {
		t.Fatal(err)
	}
	large := strings.Repeat("x", compactAt*3/4)
	firstPatch := []byte(`{"set":{"a":"` + large + `"}}`)
	firstSnapshot := `{"padding":"` + padding + `","value":"initial","a":"` + large + `"}`
	updated, err := SavePatchStream(path, firstPatch, version, func(w io.Writer) error { _, e := io.WriteString(w, firstSnapshot); return e })
	if err != nil {
		t.Fatal(err)
	}
	_, version, err = testStreamLoad(path)
	if err != nil {
		t.Fatal(err)
	}
	secondPatch := []byte(`{"set":{"b":"` + large + `"}}`)
	secondSnapshot := `{"padding":"` + padding + `","value":"initial","a":"` + large + `","b":"` + large + `"}`
	updated, err = SavePatchStream(path, secondPatch, version, func(w io.Writer) error { _, e := io.WriteString(w, secondSnapshot); return e })
	if err != nil {
		t.Fatal(err)
	}
	if updated.Journal.Size != 0 {
		t.Fatalf("journal after compaction = %d bytes, want 0", updated.Journal.Size)
	}
	got, err := Load(path)
	if err != nil || !bytes.Contains(got, []byte(`"b":"`+large+`"`)) {
		t.Fatalf("Load after compaction = %s, %v", got, err)
	}
}

func TestSavePatchStreamRejectsStaleSnapshotVersion(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	writeAtomic(t, path, `{"value":1}`)
	_, version, err := testStreamLoad(path)
	if err != nil {
		t.Fatal(err)
	}
	writeAtomic(t, path, `{"value":2}`)
	if _, err := SavePatchStream(path, []byte(`{"set":{"value":3}}`), version, func(w io.Writer) error { _, e := io.WriteString(w, `{"value":3}`); return e }); !errors.Is(err, ErrStale) {
		t.Fatalf("SavePatchStream error = %v, want ErrStale", err)
	}
	got, err := Load(path)
	if err != nil || string(got) != `{"value":2}` {
		t.Fatalf("snapshot after stale patch = %s, %v", got, err)
	}
}

func TestSavePatchThenSaveAtomicKeepsAtomicValue(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	writeAtomic(t, path, `{"value":"initial"}`)
	_, version, err := testStreamLoad(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := SavePatchStream(path, []byte(`{"set":{"value":"patched"}}`), version, func(w io.Writer) error { _, e := io.WriteString(w, `{"value":"patched"}`); return e }); err != nil {
		t.Fatal(err)
	}
	writeAtomic(t, path, `{"value":"atomic"}`)
	got, err := Load(path)
	if err != nil || string(got) != `{"value":"atomic"}` {
		t.Fatalf("Load after compaction + replacement = %s, %v", got, err)
	}
}

func TestSavePatchRepairsTornTailAndKeepsNewValue(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	writeAtomic(t, path, `{"value":"initial"}`)
	if err := os.WriteFile(path+".journal", []byte(`{"set":{"unfinished":`), 0o600); err != nil {
		t.Fatal(err)
	}
	_, version, err := testStreamLoad(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := SavePatchStream(path, []byte(`{"set":{"value":"patched"}}`), version, func(w io.Writer) error { _, e := io.WriteString(w, `{"value":"patched"}`); return e }); err != nil {
		t.Fatal(err)
	}
	got, err := Load(path)
	if err != nil || string(got) != `{"value":"patched"}` {
		t.Fatalf("Load after repairing tail = %s, %v", got, err)
	}
}

func TestSavePatchStreamCrashWindowReplaysPatch(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	padding := strings.Repeat("p", 2<<20)
	writeAtomic(t, path, `{"padding":"`+padding+`","value":0}`)
	_, version, err := testStreamLoad(path)
	if err != nil {
		t.Fatal(err)
	}
	first := strings.Repeat("a", 240<<10)
	p1 := []byte(`{"set":{"first":"` + first + `"}}`)
	snap1 := `{"padding":"` + padding + `","value":0,"first":"` + first + `"}`
	if _, err := SavePatchStream(path, p1, version, func(w io.Writer) error { _, e := io.WriteString(w, snap1); return e }); err != nil {
		t.Fatal(err)
	}
	oldJournal, err := os.ReadFile(path + ".journal")
	if err != nil {
		t.Fatal(err)
	}
	_, version, err = testStreamLoad(path)
	if err != nil {
		t.Fatal(err)
	}
	second := strings.Repeat("b", 240<<10)
	p2 := []byte(`{"set":{"value":2,"second":"` + second + `"}}`)
	snap2 := `{"padding":"` + padding + `","value":2,"first":"` + first + `","second":"` + second + `"}`
	var journalAtSnapshotWrite []byte
	if _, err := SavePatchStream(path, p2, version, func(w io.Writer) error {
		var readErr error
		journalAtSnapshotWrite, readErr = os.ReadFile(path + ".journal")
		if readErr != nil {
			return readErr
		}
		returnWrite, writeErr := io.WriteString(w, snap2)
		if writeErr != nil {
			return writeErr
		}
		if returnWrite != len(snap2) {
			return io.ErrShortWrite
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	wantJournal := append(append([]byte(nil), oldJournal...), append(append([]byte(nil), p2...), '\n')...)
	if !bytes.Equal(journalAtSnapshotWrite, wantJournal) {
		t.Fatalf("journal at atomic snapshot write = %d bytes, want durable old journal plus new patch (%d bytes)", len(journalAtSnapshotWrite), len(wantJournal))
	}
	crashJournal := journalAtSnapshotWrite
	if err := os.WriteFile(path+".journal", crashJournal, 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(got, []byte(`"value":2`)) {
		t.Fatalf("crash replay lost latest patch: %s", got[:min(len(got), 256)])
	}
}

func TestSnapshotUnchangedRequiresCurrentUnjournaledLoad(t *testing.T) {
	t.Run("current snapshot", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "state.json")
		if err := Save(path, []byte(`{"value":1}`)); err != nil {
			t.Fatal(err)
		}
		_, version, err := testStreamLoad(path)
		if err != nil {
			t.Fatal(err)
		}
		unchanged, err := SnapshotUnchanged(path, version)
		if err != nil || !unchanged {
			t.Fatalf("SnapshotUnchanged = %v, %v", unchanged, err)
		}
	})
	t.Run("external replacement", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "state.json")
		if err := Save(path, []byte(`{"value":1}`)); err != nil {
			t.Fatal(err)
		}
		_, version, err := testStreamLoad(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(`{"value":2}`), 0o600); err != nil {
			t.Fatal(err)
		}
		unchanged, err := SnapshotUnchanged(path, version)
		if err != nil || unchanged {
			t.Fatalf("SnapshotUnchanged after replacement = %v, %v", unchanged, err)
		}
	})
	t.Run("journal present", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "state.json")
		if err := Save(path, []byte(`{"value":1}`)); err != nil {
			t.Fatal(err)
		}
		_, version, err := testStreamLoad(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := Save(path, []byte(`{"value":2}`)); err != nil {
			t.Fatal(err)
		}
		unchanged, err := SnapshotUnchanged(path, version)
		if err != nil || unchanged {
			t.Fatalf("SnapshotUnchanged with journal = %v, %v", unchanged, err)
		}
	})
	t.Run("unchanged incomplete journal tail", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "state.json")
		if err := Save(path, []byte(`{"value":1}`)); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path+".journal", []byte(`{"set":{"unfinished":`), 0o600); err != nil {
			t.Fatal(err)
		}
		_, version, err := testStreamLoad(path)
		if err != nil {
			t.Fatal(err)
		}
		unchanged, err := SnapshotUnchanged(path, version)
		if err != nil || !unchanged {
			t.Fatalf("SnapshotUnchanged with unchanged incomplete journal = %v, %v", unchanged, err)
		}
	})
	t.Run("missing snapshot", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "missing.json")
		_, version, err := testStreamLoad(path)
		if err != nil {
			t.Fatal(err)
		}
		unchanged, err := SnapshotUnchanged(path, version)
		if err != nil || unchanged {
			t.Fatalf("SnapshotUnchanged without snapshot = %v, %v", unchanged, err)
		}
	})
}

func TestTornJournalTailIsDiscardedAndRepaired(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	if err := os.WriteFile(path, []byte(`{"values":{"a":1}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Save(path, []byte(`{"values":{"a":2}}`)); err != nil {
		t.Fatal(err)
	}
	jpath := path + ".journal"
	f, err := os.OpenFile(jpath, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(`{"set":{"broken":`); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	got, err := Load(path)
	if err != nil || !strings.Contains(string(got), `"a":2`) {
		t.Fatalf("Load = %s, %v", got, err)
	}
	if err := Save(path, []byte(`{"values":{"a":3}}`)); err != nil {
		t.Fatal(err)
	}
	got, err = Load(path)
	if err != nil || !strings.Contains(string(got), `"a":3`) {
		t.Fatalf("after repair Load = %s, %v", got, err)
	}
}

func TestSaveRepairsIncompleteJournalForUnchangedState(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	state := []byte(`{"value":1}`)
	if err := Save(path, state); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path+".journal", []byte(`{"set":{"unfinished":`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Save(path, state); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(path + ".journal"); err != nil || info.Size() != 0 {
		t.Fatalf("journal after unchanged Save = %v, %v; want empty journal", info, err)
	}
	got, err := Load(path)
	if err != nil || !bytes.Equal(got, state) {
		t.Fatalf("Load after unchanged Save = %s, %v", got, err)
	}
}

func TestCorruptCompleteJournalRecordIsError(t *testing.T) {
	for name, record := range map[string]string{
		"not-json":       "not-json\n",
		"patch-mismatch": `{"merge":{"value":{"set":{"x":1}}}}` + "\n",
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "state.json")
			if err := os.WriteFile(path, []byte(`{"value":1}`), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path+".journal", []byte(record), 0o600); err != nil {
				t.Fatal(err)
			}
			_, err := Load(path)
			if err == nil {
				t.Fatal("Load accepted a corrupt complete journal record")
			}
			if !IsCorrupt(err) {
				t.Fatalf("corrupt journal is not ErrCorrupt, so callers cannot reset it: %v", err)
			}
		})
	}
}

func TestSnapshotBeforeJournalTruncateIsIdempotent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	if err := os.WriteFile(path, []byte(`{"values":{"a":1,"b":1}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Save(path, []byte(`{"values":{"a":2,"b":1}}`)); err != nil {
		t.Fatal(err)
	}
	// Model a crash after atomic snapshot replacement but before journal truncation.
	if err := os.WriteFile(path, []byte(`{"values":{"a":2,"b":1}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := Load(path)
	if err != nil || string(got) != `{"values":{"a":2,"b":1}}` {
		t.Fatalf("replay over compacted snapshot = %s, %v", got, err)
	}
	if err := Save(path, []byte(`{"values":{"a":2,"b":3}}`)); err != nil {
		t.Fatal(err)
	}
	got, err = Load(path)
	if err != nil || string(got) != `{"values":{"a":2,"b":3}}` {
		t.Fatalf("save after interrupted compaction = %s, %v", got, err)
	}
}

func TestDeletedKeysStayDeleted(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	if err := os.WriteFile(path, []byte(`{"queue":[1],"pause":"later","last":{"s":"x"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Save(path, []byte(`{"queue":[],"last":{}}`)); err != nil {
		t.Fatal(err)
	}
	got, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(got), `"pause"`) || strings.Contains(string(got), `"s"`) || !strings.Contains(string(got), `"queue":[]`) {
		t.Fatalf("deleted state resurrected: %s", got)
	}
}

func TestConcurrentSavesKeepJournalReadable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	if err := os.WriteFile(path, []byte(`{"writer":0,"count":0}`), 0o600); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	errCh := make(chan error, 4)
	for writer := range 4 {
		wg.Add(1)
		go func(writer int) {
			defer wg.Done()
			for n := range 25 {
				state := []byte(`{"writer":` + strconv.Itoa(writer) + `,"count":` + strconv.Itoa(n) + `}`)
				if err := Save(path, state); err != nil {
					errCh <- err
					return
				}
			}
		}(writer)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
	if _, err := Load(path); err != nil {
		t.Fatalf("concurrent journal is unreadable: %v", err)
	}
}
