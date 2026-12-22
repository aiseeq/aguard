package resourcedays

import (
	"bytes"
	"encoding/json"
	"os"
	"testing"
	"time"
)

// BenchmarkTick280 replays anonymized kernel readings. The benchmark starts
// with the raw files in memory and ends with the rows for the current day.
func BenchmarkTick280(b *testing.B) {
	data, err := os.ReadFile("testdata/tree280.jsonl")
	if err != nil {
		b.Fatal(err)
	}
	raw := Raw{Boot: "one", Stat: "cpu 287502871 11689973 126899942 689512585 23523031 11903008 8064737 0 0 0", Disks: [][]string{{"259:0", "252:0"}}, Groups: map[string]RawGroup{}}
	for line := range bytes.Lines(data) {
		var rec struct {
			Path string
			RawGroup
		}
		if err := json.Unmarshal(line, &rec); err != nil {
			b.Fatal(err)
		}
		raw.Groups[rec.Path] = rec.RawGroup
	}
	if len(raw.Groups) != 280 {
		b.Fatal(len(raw.Groups))
	}
	before, err := raw.Parse()
	if err != nil {
		b.Fatal(err)
	}
	for path, g := range before.Groups {
		g.CPU -= g.CPU / 1000
		before.Groups[path] = g
	}
	d := NewDay(start.Format(time.DateOnly))
	d.Sample(start, "laptop", before, resolve)
	base := d.Base["laptop"]
	b.ReportAllocs()
	for b.Loop() {
		cur, err := raw.Parse()
		if err != nil {
			b.Fatal(err)
		}
		d.Base["laptop"] = base
		d.Sample(start.Add(time.Minute), "laptop", cur, resolve)
		d.Rows()
	}
}
