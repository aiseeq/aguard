package main

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/record"
	"github.com/aiseeq/aguard/internal/tmpexport"
	"github.com/aiseeq/akit/v2/session"
)

func TestTmpExportSnapshotAndCleaning(t *testing.T) {
	home := t.TempDir()
	runtime := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", runtime)
	a := &app{home: home, uid: os.Getuid(), log: slog.New(slog.DiscardHandler), reg: session.ForHome(home)}
	req := tmpexport.Request{MinEntry: 1, StaleAfter: time.Hour, CacheMax: 1, CleanOlder: time.Hour}
	if got := a.exportTmp(context.Background(), req); len(got.Problems) == 0 {
		t.Fatal("missing snapshot must be reported")
	}
	cache := filepath.Join(t.TempDir(), "cache")
	if err := os.Mkdir(cache, 0700); err != nil {
		t.Fatal(err)
	}
	old := filepath.Join(cache, "old")
	fresh := filepath.Join(cache, "fresh")
	for _, p := range []string{old, fresh} {
		if err := os.WriteFile(p, []byte("test"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	past := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(old, past, past); err != nil {
		t.Fatal(err)
	}
	state := record.State{Updated: past, UnmarkedRoots: []string{"/tmp"}, Entries: []record.Entry{{Path: cache, UID: os.Getuid(), Born: past, Bytes: 4096}}}
	dir := record.TrackRunDir("track")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, record.StateFile), b, 0600); err != nil {
		t.Fatal(err)
	}
	req.CachePaths = []string{cache}
	got := a.exportTmp(context.Background(), req)
	if len(got.Problems) < 2 {
		t.Fatalf("stale and unmarked: %v", got.Problems)
	}
	if _, err := os.Stat(old); err != nil {
		t.Fatal(err)
	}
	req.Clean = true
	got = a.exportTmp(context.Background(), req)
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatalf("old cache remains: %v, %+v", err, got.Cleaned)
	}
	if _, err := os.Stat(fresh); err != nil {
		t.Fatal(err)
	}
	for _, v := range []any{req, got} {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		if !json.Valid(b) || strings.Contains(string(b), "NaN") {
			t.Fatalf("bad JSON: %s", b)
		}
	}
}

func TestTmpExportHolderAndRoundTrip(t *testing.T) {
	home := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	a := &app{home: home, uid: os.Getuid(), log: slog.New(slog.DiscardHandler), reg: session.ForHome(home), varTmpRootDir: filepath.Join(t.TempDir(), "absent")}
	f, err := os.CreateTemp(t.TempDir(), "entry")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	state := record.State{Updated: time.Now(), Entries: []record.Entry{{Path: f.Name(), UID: os.Getuid(), Born: time.Now(), Bytes: 4096}}}
	dir := record.TrackRunDir("track")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, record.StateFile), b, 0600); err != nil {
		t.Fatal(err)
	}
	req := tmpexport.Request{MinEntry: 1, StaleAfter: time.Hour}
	b, err = json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	var decoded tmpexport.Request
	if err := json.Unmarshal(b, &decoded); err != nil || decoded.MinEntry != req.MinEntry {
		t.Fatalf("request: %+v %v", decoded, err)
	}
	got := a.exportTmp(context.Background(), decoded)
	if got.VarTmp != nil {
		t.Fatal("unexpected var tmp scan")
	}
	if h, ok := got.Holders[f.Name()]; !ok || h.Pid != os.Getpid() {
		t.Fatalf("holder: %+v, problems %v", got.Holders, got.Problems)
	}
	b, err = json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	var reply tmpexport.Reply
	if err := json.Unmarshal(b, &reply); err != nil || reply.Holders[f.Name()].Pid != os.Getpid() {
		t.Fatalf("reply: %+v %v", reply.Holders, err)
	}
}

// Засеваются все старые записи, как на ноутбуке: иначе малая, выросшая после первого обхода, была бы названа новой.
func TestTmpExportVarTmp(t *testing.T) {
	root := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	home := t.TempDir()
	a := &app{home: home, uid: os.Getuid(), log: slog.New(slog.DiscardHandler), reg: session.ForHome(home), varTmpRootDir: root}
	past := time.Now().Add(-10 * time.Hour)
	for name, size := range map[string]int{"old-big": 1 << 20, "old-small": 1, "fresh": 1 << 20} {
		path := filepath.Join(root, name)
		if err := os.WriteFile(path, make([]byte, size), 0o600); err != nil {
			t.Fatal(err)
		}
		if name != "fresh" {
			if err := os.Chtimes(path, past, past); err != nil {
				t.Fatal(err)
			}
		}
	}
	req := tmpexport.Request{MinEntry: 1 << 19, VarTmp: true, VarTmpAge: time.Hour}
	names := func(keys []tmpexport.VarKey) string {
		var out []string
		for _, k := range keys {
			out = append(out, filepath.Base(k.Path))
		}
		slices.Sort(out)
		return strings.Join(out, " ")
	}
	got := a.exportTmp(context.Background(), req).VarTmp
	if got == nil || got.Err != "" || names(got.Present) != "fresh old-big old-small" || names(got.Eligible) != "old-big old-small" ||
		len(got.Entries) != 1 || filepath.Base(got.Entries[0].Entry.Path) != "old-big" {
		t.Fatalf("обход: %+v", got)
	}
	a.varTmpStat = func(string) (os.FileInfo, error) { return nil, os.ErrPermission }
	if got := a.exportTmp(context.Background(), req).VarTmp; got.Err == "" {
		t.Fatalf("ошибка обхода выглядит как «чисто»: %+v", got)
	}
}
