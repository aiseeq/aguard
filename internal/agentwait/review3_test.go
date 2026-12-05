package agentwait

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/aiseeq/aguard/internal/statefile"
)

func TestReview3CorruptDeferredFileJournal(t *testing.T) {
	bad := `{"merge":{"files":{"delete":[],"set":{"k":{"offset":"bad"}}}}}`
	good := `{"merge":{"files":{"delete":[],"set":{"k":{"offset":7}}}}}`
	for _, tc := range []struct {
		name    string
		journal string
	}{
		{name: "last", journal: bad + "\n"},
		{name: "middle before replacement", journal: bad + "\n" + good + "\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "offsets.json")
			if err := os.WriteFile(path, []byte(`{"files":{}}`), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path+".journal", []byte(tc.journal), 0o600); err != nil {
				t.Fatal(err)
			}

			_, gotErr := LoadState(path)
			var mainState State
			_, mainErr := statefile.LoadStream(path,
				func(r io.Reader) error { return decodeStateSnapshot(r, &mainState) },
				func(record []byte) error { return applyAgentJournal(record, &mainState, &mainState.Workers) },
			)
			if got, want := errors.Is(gotErr, statefile.ErrCorrupt), errors.Is(mainErr, statefile.ErrCorrupt); got != want || !got {
				t.Fatalf("ErrCorrupt differs from main: new=%v (%v), main=%v (%v)", got, gotErr, want, mainErr)
			}
		})
	}
}

func TestReview3WorkerTasksNilWithoutTasksField(t *testing.T) {
	path := filepath.Join(t.TempDir(), "offsets.json")
	if err := os.WriteFile(path, []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	workerPath := workerCachePath(path)
	if err := os.WriteFile(workerPath, []byte(`{"root_mod":1}`), 0o600); err != nil {
		t.Fatal(err)
	}

	got, err := LoadState(path)
	if err != nil {
		t.Fatal(err)
	}
	var want workerCache
	if err := decodeWorkerSnapshot(bytes.NewReader([]byte(`{"root_mod":1}`)), &want); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got.Workers, want) || got.Workers.Tasks != nil {
		t.Fatalf("worker cache differs from main: got %#v, want %#v", got.Workers, want)
	}
}
