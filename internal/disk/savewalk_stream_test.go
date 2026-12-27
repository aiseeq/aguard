package disk

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

// TestSaveWalkMatchesMarshal: потоковая запись состояния обхода даёт те же байты, что json.Marshal прежней
// структуры, и читается Load в то же состояние — с журналом следов и без, с окном и без.
func TestSaveWalkMatchesMarshal(t *testing.T) {
	at := time.Date(2026, 11, 28, 14, 41, 0, 0, time.Local)
	full := State{
		Sizes: map[string][]Point{
			"/home/aisee/b": {{At: at, Bytes: 10}, {At: at.Add(time.Hour), Bytes: 20, EncodedBytes: 5}},
			"/home/aisee/a": nil,
			"/tmp/<&>":      {{At: at, Bytes: 1}},
		},
		LastWalk: at, LastWalkFree: 123, LastWindow: "2026-11-28",
		Traces:      map[string]Trace{"/var/tmp/x": {Path: "/var/tmp/x", Class: "dir", Kind: "k", Owner: "o", Why: "w"}},
		TraceLogged: map[string]time.Time{"/var/tmp/x": at},
	}
	cases := map[string]State{
		"полное":         full,
		"без следов":     {Sizes: full.Sizes, LastWalk: at, LastWalkFree: 1},
		"пустые карты":   {Sizes: map[string][]Point{}, Traces: map[string]Trace{}, LastWalk: at},
		"без замеров":    {LastWalk: at, LastWindow: "w"},
		"пустое целиком": {},
	}
	for name, s := range cases {
		path := filepath.Join(t.TempDir(), "state.json")
		if err := s.SaveWalk(path); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		want, err := json.Marshal(struct {
			Sizes        map[string][]Point   `json:"sizes"`
			LastWalk     time.Time            `json:"last_walk"`
			LastWalkFree int64                `json:"last_walk_free"`
			LastWindow   string               `json:"last_window,omitempty"`
			Traces       map[string]Trace     `json:"traces,omitempty"`
			TraceLogged  map[string]time.Time `json:"trace_logged,omitempty"`
		}{s.Sizes, s.LastWalk, s.LastWalkFree, s.LastWindow, s.Traces, s.TraceLogged})
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != string(want) {
			t.Errorf("%s:\n got %s\nwant %s", name, got, want)
		}
		var back State
		if err := json.Unmarshal(got, &back); err != nil {
			t.Fatalf("%s: файл не читается: %v", name, err)
		}
		if len(s.Sizes) > 0 && !reflect.DeepEqual(back.Sizes, s.Sizes) {
			t.Errorf("%s: Sizes после чтения другие", name)
		}
	}
}

// TestSaveWalkKeepsOldFileOnError: запись не удалась — прежний файл цел, временных не осталось.
func TestSaveWalkKeepsOldFileOnError(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	if err := os.WriteFile(path, []byte(`{"old":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	bad := State{Sizes: map[string][]Point{"x": {{At: time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC)}}}} // год вне RFC 3339 — ошибка Marshal
	if err := bad.SaveWalk(path); err == nil {
		t.Fatalf("ошибка разбора потеряна")
	}
	b, err := os.ReadFile(path)
	if err != nil || string(b) != `{"old":true}` {
		t.Fatalf("прежний файл испорчен: %q %v", b, err)
	}
	left, _ := filepath.Glob(filepath.Join(dir, ".*.tmp-*"))
	if len(left) != 0 {
		t.Errorf("остались временные файлы: %v", left)
	}
}

// Переименование не удалось (на месте файла папка) — временного файла не осталось.
func TestWriteStateStreamRenameFailureLeavesNothing(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	if err := os.MkdirAll(filepath.Join(path, "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := writeStateAtomic(path, []byte("{}")); err == nil {
		t.Fatal("запись поверх папки прошла")
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("в папке остались %v %v, ждали только state.json", entries, err)
	}
}
