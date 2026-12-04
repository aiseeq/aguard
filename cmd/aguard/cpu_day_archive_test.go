package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func TestArchiveCPUDayDeduplicatesAndRotatesPerMachine(t *testing.T) {
	path := filepath.Join(t.TempDir(), "days.jsonl")
	for day := 1; day <= 62; day++ {
		d := loadLimitDay{Date: "2026-01-" + fmt.Sprintf("%02d", day), Minutes: day, Owners: map[string]float64{"shop-master": float64(day)}}
		if err := archiveCPUDay(path, "host", d); err != nil {
			t.Fatal(err)
		}
	}
	for day := 1; day <= 62; day++ {
		d := loadLimitDay{Date: "2026-02-" + fmt.Sprintf("%02d", day), Minutes: day}
		if err := archiveCPUDay(path, "other-host", d); err != nil {
			t.Fatal(err)
		}
	}
	if err := archiveCPUDay(path, "host", loadLimitDay{Date: "2026-01-62", Minutes: 999}); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	count := map[string]int{}
	dates := map[string]int{}
	scan := bufio.NewScanner(f)
	for scan.Scan() {
		var row cpuDayRecord
		if err := json.Unmarshal(scan.Bytes(), &row); err != nil {
			t.Fatal(err)
		}
		count[row.Machine]++
		dates[row.Machine+"/"+row.Date]++
		if row.Machine != "host" && row.Machine != "other-host" {
			t.Fatalf("machine = %q", row.Machine)
		}
	}
	if err := scan.Err(); err != nil {
		t.Fatal(err)
	}
	if count["host"] != 60 || count["other-host"] != 60 {
		t.Fatalf("rows per machine = %v, want 60 each", count)
	}
	if dates["host/2026-01-62"] != 1 {
		t.Fatalf("archived day duplicated: count=%d", dates["host/2026-01-62"])
	}
}
