package iowatch

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/aiseeq/akit/v2/atomicfile"
)

func TestSeriesRetainsPerSecondSwapOut(t *testing.T) {
	at := time.Date(2026, 12, 12, 19, 56, 8, 0, time.UTC)
	series := NewSeries(time.Minute)
	series.Add(MachineSecond{At: at.Add(-time.Second), SwapIn: 12231}) // legacy
	series.step(&Step{At: at, SwapIn: 3, SwapOut: 4}, 0, time.Second)
	series.step(&Step{At: at.Add(time.Millisecond), SwapIn: 4, SwapOut: 7}, 0, time.Millisecond)
	series.step(&Step{At: at.Add(time.Second)}, 0, time.Second)
	series.step(&Step{At: at.Add(2 * time.Second)}, 0, time.Second)
	path := filepath.Join(t.TempDir(), "series.jsonl")
	if err := SaveSeries(path, series.Rows(time.Time{}).Seconds()); err != nil {
		t.Fatal(err)
	}
	seconds, err := LoadSeries(path, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	reloaded := NewSeries(time.Minute)
	for _, second := range seconds {
		reloaded.Add(second)
	}
	rows := reloaded.Rows(time.Time{}).Seconds()
	if len(rows) != 3 || rows[0].SwapOut != nil || rows[1].SwapIn != 7 || rows[1].SwapOut == nil || *rows[1].SwapOut != 11 ||
		rows[2].SwapOut == nil || *rows[2].SwapOut != 0 {
		t.Fatalf("per-second swap in/out = %+v", rows)
	}
}

func BenchmarkSeriesResponse93600(b *testing.B) {
	const count = 93_600
	series := NewSeries(26 * time.Hour)
	base := time.Unix(1_800_000_000, 0)
	for i := range count {
		series.Add(MachineSecond{At: base.Add(time.Duration(i) * time.Second), IOFullMS: int64(i % 1000),
			ReadB: int64(i) * 4096, WriteB: int64(i) * 2048, MemAvail: 8 << 30,
			GraftSliceMem: int64(i%10000) << 10, GraftSliceMemKnown: true})
	}
	rows := series.Rows(base)
	legacy := func() []MachineSecondFileRow {
		seconds := rows.Seconds()
		out := make([]MachineSecondFileRow, len(seconds))
		for i := range seconds {
			out[i] = MachineSecondFileRowOf(seconds[i])
		}
		return out
	}
	for _, tc := range []struct {
		name string
		rows func() []MachineSecondFileRow
	}{
		{name: "before", rows: legacy},
		{name: "after", rows: func() []MachineSecondFileRow { return rows.FileRows() }},
	} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(count))
			b.ResetTimer()
			for b.Loop() {
				if _, err := json.Marshal(Answer{V: ProtoVersion, Series: tc.rows()}); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func BenchmarkSeriesSaveLoad93600(b *testing.B) {
	const count = 93_600
	seconds := make([]MachineSecond, count)
	base := time.Unix(1_800_000_000, 0)
	for i := range seconds {
		seconds[i] = MachineSecond{At: base.Add(time.Duration(i) * time.Second), IOFullMS: int64(i % 1000),
			ReadB: int64(i) * 4096, WriteB: int64(i) * 2048, MemAvail: 8 << 30, GraftSliceMem: int64(i%10000) << 10, GraftSliceMemKnown: true}
	}
	path := filepath.Join(b.TempDir(), "series.jsonl")
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if err := SaveSeries(path, seconds); err != nil {
			b.Fatal(err)
		}
		loaded, err := LoadSeries(path, time.Time{})
		if err != nil || len(loaded) != count {
			b.Fatalf("loaded %d rows, err %v", len(loaded), err)
		}
	}
}

// Два писателя одного файла друг другу не мешают (копия сводок раз в час и остановка службы — разные горутины): у
// каждого свой временный файл; сбой записи временного файла не оставляет (01c863b).
func TestStoreWriteTwoWritersAndFailure(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "cases.jsonl")
	err := atomicfile.WriteFunc(path, 0o600, func(w io.Writer) error {
		if _, err := io.WriteString(w, "первый\n"); err != nil {
			return err
		}
		return atomicfile.WriteFunc(path, 0o600, func(w io.Writer) error { // второй — пока первый не дописал
			_, err := io.WriteString(w, "второй\n")
			return err
		})
	})
	if err != nil {
		t.Fatalf("два писателя: %v", err)
	}
	if b, err := os.ReadFile(path); err != nil || string(b) != "первый\n" {
		t.Fatalf("файл после двух писателей: %q %v", b, err)
	}
	boom := errors.New("сбой")
	if err := atomicfile.WriteFunc(path, 0o600, func(io.Writer) error { return boom }); !errors.Is(err, boom) {
		t.Fatalf("сбой записи: %v", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "cases.jsonl" {
		names := make([]string, len(entries))
		for i, e := range entries {
			names[i] = e.Name()
		}
		t.Fatalf("после сбоя в папке %v, ждал только cases.jsonl", names)
	}
}

// Временный файл снимка, брошенный падением, уходит вместе со старыми снимками; прочие файлы папки остаются.
func TestCleanupRemovesOldTempPart(t *testing.T) {
	dir := t.TempDir()
	past := time.Now().Add(-2 * time.Hour)
	for name, stays := range map[string]bool{
		"manual-20261029-120000.jsonl.123456.part": false, ".manual-20261029-120000.jsonl.tmp-123456": false, ".notes": true,
	} {
		path := filepath.Join(dir, name)
		writeFile(t, path, "{}\n")
		if err := os.Chtimes(path, past, past); err != nil {
			t.Fatal(err)
		}
		if err := CleanupSnapshots(dir, time.Hour, time.Now()); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(path); os.IsNotExist(err) == stays {
			t.Errorf("%s: остался = %v, ждали %v", name, !os.IsNotExist(err), stays)
		}
	}
}

// -who: случай — где подстрока есть в главной cgroup, в имени процесса топов записи, чтения и свопа или в его
// cmdline; случай без виновников (короче case_min) не подходит; пусто — все случаи.
func TestFilterCasesWho(t *testing.T) {
	at := time.Date(2026, 11, 8, 4, 25, 48, 0, time.Local)
	k := func(c Culprit) *Culprit { return &c }
	cases := []Case{
		{Start: at, Culprits: k(Culprit{Main: "/user.slice/app.slice/snapperd.service"})},
		{Start: at.Add(1), Culprits: k(Culprit{ProcWrite: []Ranked{{Name: "chrome(5788)"}}})},
		{Start: at.Add(2), Culprits: k(Culprit{ProcRead: []Ranked{{Name: "2.1.319(2244828)"}},
			ProcessDetails: map[string]ProcessDetails{"2.1.319(2244828)": {Cmdline: "ugrep -r x /home/aisee/.claude/projects", CWD: "/srv/gocache"}}})},
		{Start: at.Add(3), Culprits: k(Culprit{ProcMajflt: []Ranked{{Name: "gopls(9)"}}})},
		{Start: at.Add(4)},
		{Start: at.Add(5), Culprits: k(Culprit{CgroupWrite: []Ranked{{Name: "chrome"}}, MainProc: "chrome(1)",
			ProcessDetails: map[string]ProcessDetails{"chrome(1)": {Cmdline: "chrome"}, "dd(2)": {Cmdline: "ugrep"}}})},
	}
	for who, want := range map[string][]int{"snapperd": {0}, "chrome": {1}, "ugrep": {2}, "gopls": {3}, "gocache": nil, "": {0, 1, 2, 3, 4, 5}} {
		got := FilterCases(cases, who)
		var idx []int
		for _, c := range got {
			idx = append(idx, int(c.Start.Sub(at)))
		}
		if !slices.Equal(idx, want) {
			t.Errorf("-who %q: случаи %v, ждали %v", who, idx, want)
		}
	}
}
