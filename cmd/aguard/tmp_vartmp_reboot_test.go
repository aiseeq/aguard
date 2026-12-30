package main

import (
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/policy"
	"github.com/aiseeq/aguard/internal/record"
	"github.com/aiseeq/aguard/internal/tmpexport"
)

// btrfs раздаёт номера устройств подтомам при монтировании: после перезагрузки у той же записи другой st_dev, а путь и
// inode прежние. Засев и названное обязаны это пережить, иначе хозяевам уходит письмо о давно известном
// (PC, 30.12.2026: письмо о 23 записях, почти все засеяны накануне; тикет pc-tmp-watch-1229).
func TestVarTmpLedgerSurvivesRebootWithNewDevice(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	state := filepath.Join(t.TempDir(), "state.json")
	if err := os.WriteFile(state, []byte(`{"last_scan":"2026-12-29T16:18:39+01:00",
		"seeded":[{"path":"/var/tmp/seeded","dev":39,"ino":1}],
		"reported":[{"path":"/var/tmp/reported","dev":39,"ino":2},{"path":"/var/tmp/replaced","dev":39,"ino":3}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	// ответ PC после перезагрузки: номер устройства другой, у replaced сменился и inode — это новая папка
	var keys []tmpexport.VarKey
	if err := json.Unmarshal([]byte(`[{"path":"/var/tmp/seeded","dev":41,"ino":1},{"path":"/var/tmp/reported","dev":41,"ino":2},
		{"path":"/var/tmp/replaced","dev":41,"ino":30}]`), &keys); err != nil {
		t.Fatal(err)
	}
	var present []string
	current := map[string]varTmpKey{}
	var groups []policy.Group
	for _, k := range keys {
		present = append(present, k.Path)
		current[k.Path] = k
		groups = append(groups, policy.Group{Key: k.Path, Items: []policy.Item{{Entry: record.Entry{Path: k.Path, Ino: k.Ino, Bytes: 1 << 30}}}})
	}
	a := &app{log: slog.New(slog.DiscardHandler)}
	if err := a.varTmpPC.loadVarTmp(state); err != nil {
		t.Fatal(err)
	}
	fresh, seeded := a.varTmpPC.takeVarTmp(now, present, current, keys, groups)
	if seeded || len(fresh) != 1 || fresh[0].Key != "/var/tmp/replaced" {
		t.Fatalf("после смены номера устройства: seeded=%v, названо %+v, ждали только /var/tmp/replaced", seeded, fresh)
	}
}
