package track

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
	"unsafe"

	"github.com/aiseeq/aguard/internal/record"
)

// Восстановленные записи делят одинаковые строки (командная строка, цепочка, сессия) и равны записям снимка.
func TestRestoreInternsEntryStrings(t *testing.T) {
	runDir, stateDir := t.TempDir(), t.TempDir()
	now := time.Now().UTC().Round(time.Second)
	owner := func() *record.Owner {
		return &record.Owner{Proc: record.Proc{Pid: 7, Args: "node /usr/lib/claude --resume", State: record.ProcOK},
			Chain: []record.Link{{Pid: 3, Comm: "claude"}}, Session: &record.Session{Pid: 3, Name: "aguard-master", Via: "ppid"}}
	}
	want := []record.Entry{{Path: "/tmp/a", Born: now, Owner: owner()}, {Path: "/tmp/b", Born: now, Owner: owner()}}
	raw, err := json.Marshal(record.State{Updated: now, Entries: want})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, record.StateFile), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	var log bytes.Buffer
	tr := restoreTracker(t, runDir, stateDir, &log)
	tr.restore()
	a, b := tr.entries["/tmp/a"], tr.entries["/tmp/b"]
	if a == nil || b == nil {
		t.Fatalf("записи не восстановлены: %v; журнал: %s", tr.entries, log.String())
	}
	for i, got := range []*record.Entry{a, b} {
		if !reflect.DeepEqual(got.Owner, want[i].Owner) {
			t.Fatalf("запись %s изменилась: %+v", got.Path, got.Owner)
		}
	}
	same := func(x, y string) bool { return unsafe.StringData(x) == unsafe.StringData(y) }
	if !same(a.Owner.Proc.Args, b.Owner.Proc.Args) || !same(a.Owner.Chain[0].Comm, b.Owner.Chain[0].Comm) ||
		!same(a.Owner.Session.Name, b.Owner.Session.Name) {
		t.Errorf("одинаковые строки двух записей не сведены к одной копии")
	}
}
