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
	f, err := ScanHistory(path, func(p *Profile, r FileRow) { rows = append(rows, r); got = append(got, *p) })
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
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
	if broken, err := ScanHistory(path, func(*Profile, FileRow) {}); err == nil || broken != nil || !strings.Contains(err.Error(), "запись 2") {
		t.Fatalf("bad record: %v", err)
	}
}

func TestHistoryRing(t *testing.T) {
	path := filepath.Join(t.TempDir(), "series.jsonl")
	now := time.Now().Truncate(time.Second)
	data := []MachineSecond{
		{At: now.Add(-time.Second), GraftSliceMemKnown: true, GraftSliceMem: 3 << 10},
		{At: now, GraftSliceMemKnown: true},
		{At: now.Add(time.Second), WriteB: 42},
	}
	if err := SaveSeries(path, data); err != nil {
		t.Fatal(err)
	}
	ring := NewSeries(time.Hour)
	if err := RestoreSeries(path, ring, now); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(ring.SeedCoverage(), SeedCoverage(data[1:])) {
		t.Fatalf("coverage %+v", ring.SeedCoverage())
	}
	if err := SaveRing(path, ring); err != nil {
		t.Fatal(err)
	}
	got, err := LoadSeries(path, time.Time{})
	if err != nil || !reflect.DeepEqual(got, data[1:]) {
		t.Fatalf("round trip: %+v %v", got, err)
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
	streamed := Answer{V: 1, ProfilesSource: src, CasesSource: func(func([]byte) error) error { return nil }}
	if err := streamed.StreamJSON(&buf); err != nil || !bytes.Equal(buf.Bytes(), want) {
		t.Fatalf("stream %s %v", buf.Bytes(), err)
	}
	stop := errors.New("read failure")
	streamed.ProfilesSource = func(func([]byte) error) error { return stop }
	if err := streamed.StreamJSON(&buf); !errors.Is(err, stop) {
		t.Fatalf("error: %v", err)
	}
}
