package iowatch

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestHistoryOffsetsAndCorruption(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.jsonl")
	first := `{"name":"` + strings.Repeat("a", 128<<10) + `","procs":[{"name":"test"}]}`
	second := `{"kind":"agent"}`
	if err := os.WriteFile(path, []byte(first+"\r\n  "+second), 0600); err != nil {
		t.Fatal(err)
	}
	var rows []FileRow
	var got []Profile
	f, err := ScanProfiles(path, func(p *Profile, r FileRow) { rows = append(rows, r); got = append(got, *p) })
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 || got[1].Name != "" || got[1].Procs != nil || got[1].Kind != "agent" {
		t.Fatalf("rows %v", rows)
	}
	for i, want := range []string{first, second} {
		b := make([]byte, rows[i].Size)
		if _, err := f.ReadAt(b, rows[i].Offset); err != nil || string(b) != want {
			t.Fatalf("row %d: %v", i, err)
		}
	}
	if err := os.WriteFile(path, []byte(first+"\n{"), 0600); err != nil {
		t.Fatal(err)
	}
	broken, err := ScanProfiles(path, func(*Profile, FileRow) {})
	if broken != nil {
		t.Fatal("open snapshot after decode error")
	}
	if err == nil || !strings.Contains(err.Error(), "запись 2") {
		t.Fatalf("bad record: %v", err)
	}
}

func TestHistoryStreaming(t *testing.T) {
	a := Answer{V: 1, Profiles: []Profile{{Name: "a"}, {Name: "b"}}}
	want, err := json.Marshal(a)
	if err != nil {
		t.Fatal(err)
	}
	src := func(emit func([]byte) error) error {
		for _, p := range a.Profiles {
			raw, err := json.Marshal(p)
			if err != nil {
				return err
			}
			if err := emit(raw); err != nil {
				return err
			}
		}
		return nil
	}
	var buf bytes.Buffer
	streamed := Answer{V: 1, ProfilesSource: src}
	if err := streamed.StreamJSON(&buf); err != nil || !bytes.Equal(buf.Bytes(), want) {
		t.Fatalf("stream %s %v", buf.Bytes(), err)
	}
	stop := errors.New("read failure")
	streamed.ProfilesSource = func(func([]byte) error) error { return stop }
	if err := streamed.StreamJSON(&buf); !errors.Is(err, stop) {
		t.Fatalf("error: %v", err)
	}
}

// И файловый отчёт, и служба должны принять один и тот же префикс.
// Соседние значения JSON могут не иметь разделителя новой строки.
func TestHistoryFilePrefix(t *testing.T) {
	for _, suffix := range []string{"]\n{}", " } junk", "{", "null", "???", "\r\n"} {
		t.Run(suffix, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "history.jsonl")
			if err := os.WriteFile(path, []byte(`{"name":"a","wr_b":1}{"name":"b","wr_b":2}`+suffix), 0o600); err != nil {
				t.Fatal(err)
			}
			want, loadErr := LoadProfiles(path, time.Time{})
			var got []Profile
			file, err := ScanProfiles(path, func(p *Profile, _ FileRow) { got = append(got, *p) })
			if (err != nil) != (loadErr != nil) || err == nil && !reflect.DeepEqual(got, want) || err != nil && file != nil {
				t.Fatalf("profiles: loaded %v %v, scanned %v %v", want, loadErr, got, err)
			}
		})
	}
}
