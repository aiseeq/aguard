package resourcedays

import (
	"bytes"
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func read(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	must(t, err)
	return b
}

func rows(t *testing.T, path string) []Row {
	t.Helper()
	var out []Row
	for line := range bytes.Lines(read(t, path)) {
		var r Row
		must(t, json.Unmarshal(line, &r))
		out = append(out, r)
	}
	return out
}

func tick(t *testing.T, s *Store, minutes int, seconds int64) {
	t.Helper()
	must(t, s.Tick(start.Add(time.Duration(minutes)*time.Minute), map[string]Snapshot{"pc": snap(seconds)}, resolve))
}

func TestDayFileAllOrNothing(t *testing.T) {
	s := Store{Dir: t.TempDir()}
	tick(t, &s, 0, 100)
	tick(t, &s, 5, 200)
	path := filepath.Join(s.Dir, "days", "2026-12-01.jsonl")
	// Encoding fails on the last project, after the laptop row was written.
	pc := s.day.Hosts["pc"]
	pc.RAMSeconds = 1
	broken := pc.total(Owner{Project: "git/Z"})
	broken.RAM = true
	broken.ByteSeconds = math.NaN()
	if err := s.Tick(start.Add(10*time.Minute), nil, nil); err == nil {
		t.Fatal("expected failed write")
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("partial day visible: %v", err)
	}
	retry := Store{Dir: s.Dir}
	tick(t, &retry, 10, 220)
	got := rows(t, path)
	if len(got) != 4 { // итоги двух машин, расход PC без хозяина и его часть «ядро»
		t.Fatalf("rows: %+v", got)
	}
	row(t, got, "laptop", "*", "")
	row(t, got, "pc", "", "ядро")
	for _, project := range []string{"*", ""} {
		check(t, row(t, got, "pc", project, "").CPU, 100./3600)
	}
}

func TestDayCrashBeforeStateSaved(t *testing.T) {
	s := Store{Dir: t.TempDir()}
	path := filepath.Join(s.Dir, "days", "2026-12-01.jsonl")
	state := filepath.Join(s.Dir, "state.json")
	tick(t, &s, 3, 200)
	tick(t, &s, 8, 300)
	old := read(t, state)
	tick(t, &s, 9, 350)
	tick(t, &s, 10, 370)
	closed := read(t, path)
	check(t, row(t, rows(t, path), "pc", "*", "").CPU, 150./3600)
	check(t, row(t, rows(t, filepath.Join(s.Dir, "today.jsonl")), "pc", "*", "").CPU, 20./3600)
	// Simulate the old checkpoint surviving the crash after the day rename.
	must(t, os.WriteFile(state, old, 0600))
	retry := Store{Dir: s.Dir}
	tick(t, &retry, 11, 390)
	tick(t, &retry, 16, 410)
	if !bytes.Equal(read(t, path), closed) {
		t.Fatal("closed day rewritten")
	}
	check(t, row(t, rows(t, filepath.Join(s.Dir, "today.jsonl")), "pc", "*", "").CPU, 20./3600)
}

func TestMachineMissingWholeDay(t *testing.T) {
	s := Store{Dir: t.TempDir()}
	tick(t, &s, 0, 200)
	retry := Store{Dir: s.Dir}
	tick(t, &retry, 24*60+20, 200+12*3600)
	for _, name := range []string{"days/2026-12-01.jsonl", "days/2026-12-02.jsonl", "today.jsonl"} {
		got := rows(t, filepath.Join(s.Dir, name))
		if len(got) != 2 {
			t.Fatalf("%s: %+v", name, got)
		}
		for _, host := range []string{"laptop", "pc"} {
			r := row(t, got, host, "*", "")
			if r.Hours != 0 || r.CPU != nil || r.Proc != nil || r.Peak != nil || r.Read != nil || r.Disk != nil {
				t.Fatal(r)
			}
		}
	}
}

func TestResumeAndGap(t *testing.T) {
	s := Store{Dir: t.TempDir()}
	tick(t, &s, 0, 100)
	tick(t, &s, 1, 105)
	must(t, s.Save(start.Add(time.Minute)))
	retry := Store{Dir: s.Dir}
	cur := snap(200, map[string]Group{"/A.scope": {Inode: 2, RAM: new(int64(10e9))}})
	must(t, retry.Tick(start.Add(9*time.Minute), map[string]Snapshot{"pc": cur}, resolve))
	r := row(t, rows(t, filepath.Join(s.Dir, "today.jsonl")), "pc", "*", "")
	check(t, r.CPU, 100./3600)
	if r.Avg != nil || r.Peak != nil || r.Hours != 9./60 {
		t.Fatal(r)
	}
}

func TestBrokenCheckpointStartsWithBaseline(t *testing.T) {
	s := Store{Dir: t.TempDir()}
	must(t, os.WriteFile(filepath.Join(s.Dir, "state.json"), []byte("{"), 0600))
	if err := s.Tick(start, nil, nil); err == nil {
		t.Fatal("no diagnostic for corrupt state")
	}
	tick(t, &s, 1, 1000)
	if r := row(t, s.day.Rows(), "pc", "*", ""); r.CPU != nil || r.Hours != 0 {
		t.Fatal(r)
	}
	tick(t, &s, 2, 1010)
	check(t, row(t, s.day.Rows(), "pc", "*", "").CPU, 10./3600)
}

func TestMissingBlockTreeKeepsCPU(t *testing.T) {
	dir := t.TempDir()
	must(t, os.MkdirAll(filepath.Join(dir, "sys/kernel/random"), 0700))
	must(t, os.WriteFile(filepath.Join(dir, "sys/kernel/random/boot_id"), []byte("one\n"), 0600))
	must(t, os.WriteFile(filepath.Join(dir, "stat"), []byte("cpu 10 0 0 99 0 0 0 0"), 0600))
	root := filepath.Join(dir, "cgroup")
	must(t, os.MkdirAll(root, 0700))
	must(t, os.WriteFile(filepath.Join(root, "cpu.stat"), []byte("usage_usec 70000\n"), 0600))
	s, err := Local(dir, root, filepath.Join(dir, "no-block"), func() string { // журнал спрашивают после обхода
		must(t, os.MkdirAll(filepath.Join(root, "late.scope"), 0o700))
		must(t, os.WriteFile(filepath.Join(root, "late.scope/cpu.stat"), []byte("usage_usec 1\n"), 0o600))
		return ""
	})
	if !errors.Is(err, os.ErrNotExist) || len(s.Groups) != 1 || s.Groups["/"].CPU != 70000 || s.Groups["/"].IO != nil {
		t.Fatalf("snapshot %+v, err %v", s, err)
	}
}
