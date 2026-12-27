package said

import (
	"path/filepath"
	"testing"

	"github.com/aiseeq/aguard/internal/testutil"
)

// Замок — на самом файле данных: chooks и прежние версии запирают его же.
func TestEntriesWaitForLock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "said.tsv")
	entry := Entry{Session: "fixture", Name: "fixture", Kind: KindRule, Words: "слова", Quote: "слова", Ref: "fixture:1"}
	testutil.WriterWaits(t, path, func() error { return Append(path, []Entry{entry}) })
	testutil.WriterWaits(t, path, func() error { _, err := Supersede(path, entry.Ref, "проверка"); return err })
}
