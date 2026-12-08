//go:build !race

// Под детектором гонок sync.Pool намеренно теряет часть объектов (буферы encoding/json),
// и выделения Save растут до размера файла: мера выделений осмысленна только без -race.

package evictors

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

// Защита от возврата json.Marshal(a.Hours): Save должен аллоцировать менее четверти полного JSON.
func TestSaveAllocationsBounded(t *testing.T) {
	a := NewAggregate()
	rows := make([]Row, 6000)
	for i := range rows {
		rows[i] = Row{Cgroup: fmt.Sprintf("/system.slice/service-%05d.service", i), Process: "worker-with-a-long-name", Anon: int64(i), Swap: int64(i * 2), Matched: int64(i), Intervals: 12, Sessions: 4}
	}
	start := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	a.Hours = make([]Hour, 60)
	for i := range a.Hours {
		a.Hours[i] = Hour{At: start.Add(time.Duration(i) * time.Hour), Rows: rows[i*100 : (i+1)*100]}
	}
	path := filepath.Join(t.TempDir(), "evictors.json")
	if err := Save(path, a); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	alloc := testing.AllocsPerRun(5, func() {
		if err := Save(path, a); err != nil {
			panic(err)
		}
	})
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	if err := Save(path, a); err != nil {
		t.Fatal(err)
	}
	runtime.ReadMemStats(&after)
	allocated := after.TotalAlloc - before.TotalAlloc
	if allocated >= uint64(info.Size()/4) {
		t.Fatalf("Save allocated %d B for %d B JSON (%.2f allocs/run)", allocated, info.Size(), alloc)
	}
}
