package statefile

import (
	"io"
	"path/filepath"
	"testing"

	"github.com/aiseeq/aguard/internal/testutil"
)

func TestStateWaitsForLock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	lock := path + ".lock"
	testutil.WriterWaits(t, lock, func() error { return Save(path, []byte(`{"a":1}`)) })
	testutil.WriterWaits(t, lock, func() error {
		_, err := SaveAtomic(path, func(w io.Writer) error { _, err := io.WriteString(w, `{"a":2}`); return err })
		return err
	})
	testutil.ReaderWaits(t, lock, func() error { _, err := Load(path); return err })
	if state, err := Load(path); err != nil || string(state) != `{"a":2}` {
		t.Fatalf("%s %v", state, err)
	}
	testutil.WriterWaits(t, lock, func() error { return Reset(path) })
	if state, err := Load(filepath.Join(t.TempDir(), "absent", "state.json")); err != nil || string(state) != "{}" {
		t.Fatalf("папки нет: %s %v", state, err)
	}
}
