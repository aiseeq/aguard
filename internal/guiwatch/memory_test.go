package guiwatch

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

const loadSliceFileCount = 800

// Образец структуры и выборок — slices/0001e6dc834a0d531b17917891e2c313.json от 04.11.2026.
func TestLoadSliceMemory(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "slices")
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	start := time.Date(2026, 11, 4, 0, 4, 11, 0, time.UTC)
	item := Slice{Target: "chrome-renderer", PID: 2817335, TID: 2817335, Starttime: 153374723, Kind: "D", Start: start, End: start.Add(time.Second), PSI: map[string]string{"cpu": "some avg10=0.00 avg60=0.00 avg300=0.00 total=123456789"}}
	for i := range 130 {
		item.Samples = append(item.Samples, Sample{AtMS: int64(i*250 - 5000), State: "S", Majflt: 365788, Wchan: "futex_do_wait"})
	}
	item.ID = fmt.Sprintf("%032x", 0)
	template, err := json.MarshalIndent(item, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	var decoded Slice
	if err := json.Unmarshal(template, &decoded); err != nil {
		t.Fatal(err)
	}
	if len(decoded.Samples) != 130 {
		t.Fatalf("образец содержит %d выборок, want 130", len(decoded.Samples))
	}
	if len(template) < 19000 || len(template) > 23000 {
		t.Fatalf("размер образца %d байт, want 19000–23000", len(template))
	}
	idField := []byte(item.ID)
	idOffset := bytes.Index(template, idField)
	if idOffset < 0 {
		t.Fatal("не найдено поле ID в образце")
	}
	data := bytes.Clone(template)
	for i := range loadSliceFileCount {
		item.ID = fmt.Sprintf("%032x", i)
		copy(data[idOffset:idOffset+len(idField)], item.ID)
		if err := os.WriteFile(filepath.Join(root, item.ID+".json"), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	w := New("", dir, Default(), nil)
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	if err := w.load(); err != nil {
		t.Fatal(err)
	}
	if got := len(w.document.Slices); got != loadSliceFileCount {
		t.Fatalf("загружено %d срезов, want %d", got, loadSliceFileCount)
	}
	runtime.GC()
	runtime.ReadMemStats(&after)
	runtime.KeepAlive(w)
	used := int64(after.HeapAlloc) - int64(before.HeapAlloc)
	t.Logf("%d срезов: %d байт (%.2f МиБ)", loadSliceFileCount, used, float64(used)/(1<<20))
	const memoryBudget = 2 << 20 // 10 MiB × 800 files / original 4000 files.
	if used > memoryBudget {
		t.Fatalf("срезы занимают больше %d байт", memoryBudget)
	}
}

func TestCompactSliceMergeAndUpdate(t *testing.T) {
	dir := t.TempDir()
	at := time.Now()
	w := New(t.TempDir(), dir, Default(), nil)
	w.now = func() time.Time { return at.Add(10 * time.Second) }
	t.Setenv("PATH", t.TempDir())
	defer w.closeAll()
	old := Slice{ID: "original", Target: "victim", PID: 4321, TID: 4321, Starttime: 100, Kind: "D", Start: at, End: at.Add(time.Second), Samples: []Sample{{AtMS: -1000, State: "D"}}, Threads: []Thread{{TID: 4321, State: "D"}}}
	w.document.Slices = []Slice{old}
	if err := w.save(); err != nil {
		t.Fatal(err)
	}
	w.compactSlices()
	if got := w.document.Slices[0]; !got.metadataOnly || got.Samples != nil || got.Threads != nil {
		t.Fatalf("срез не освобождён: %#v", got)
	}
	s := &targetState{Target: Target{Name: "victim", PID: 4321, Start: 100}, ring: []Sample{{At: at.Add(2 * time.Second), State: "D"}}}
	e := &episode{start: at.Add(2 * time.Second), end: at.Add(3 * time.Second), kind: "D"}
	if err := w.writeSlice(s, e); err != nil {
		t.Fatal(err)
	}
	w.compactSlices()
	s.ring = append(s.ring, Sample{At: at.Add(4 * time.Second), State: "D"})
	e.end = at.Add(4 * time.Second)
	if err := w.writeSlice(s, e); err != nil {
		t.Fatal(err)
	}
	doc, err := ReadReport(dir, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if len(doc.Slices) != 1 {
		t.Fatalf("срезы отчёта: %#v", doc.Slices)
	}
	got := doc.Slices[0]
	// сэмпл at+2 с — один, от начала слитого среза (2000), а не ещё раз как 0 от начала второго эпизода (merge-atms)
	if got.Merged != 1 || len(got.Samples) != 3 || got.Samples[0].AtMS != -1000 || got.Samples[1].AtMS != 2000 || got.Samples[2].AtMS != 4000 || len(got.Threads) != 1 {
		t.Fatalf("потеряны данные при склейке или дополнении: %#v", got)
	}
}

// Файл сокращённого среза удалили мимо демона: склейка не обрывает
// наблюдатель, срез дописывается новыми выборками, потеря — в его ошибках.
func TestCompactSliceMissingFileMerges(t *testing.T) {
	dir := t.TempDir()
	at := time.Now()
	w := New(t.TempDir(), dir, Default(), nil)
	w.now = func() time.Time { return at.Add(10 * time.Second) }
	t.Setenv("PATH", t.TempDir())
	defer w.closeAll()
	old := Slice{ID: "original", Target: "victim", PID: 4321, TID: 4321, Starttime: 100, Kind: "D", Start: at, End: at.Add(time.Second), Samples: []Sample{{AtMS: -1000, State: "D"}}}
	w.document.Slices = []Slice{old}
	if err := w.save(); err != nil {
		t.Fatal(err)
	}
	w.compactSlices()
	if err := os.Remove(slicePath(dir, "original")); err != nil {
		t.Fatal(err)
	}
	s := &targetState{Target: Target{Name: "victim", PID: 4321, Start: 100}, ring: []Sample{{At: at.Add(2 * time.Second), State: "D"}}}
	e := &episode{start: at.Add(2 * time.Second), end: at.Add(3 * time.Second), kind: "D"}
	if err := w.writeSlice(s, e); err != nil {
		t.Fatalf("пропавший файл оборвал запись среза: %v", err)
	}
	doc, err := ReadReport(dir, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if len(doc.Slices) != 1 {
		t.Fatalf("срезы отчёта: %#v", doc.Slices)
	}
	got := doc.Slices[0]
	if got.ID != "original" || got.Merged != 1 || !slices.ContainsFunc(got.Errors, func(s string) bool { return strings.Contains(s, "файл среза пропал") }) {
		t.Fatalf("склейка после пропажи файла: %#v", got)
	}
	// следующее дополнение того же эпизода не стирает строку о потере
	w.compactSlices()
	s.ring = append(s.ring, Sample{At: at.Add(4 * time.Second), State: "D"})
	e.end = at.Add(4 * time.Second)
	if err := w.writeSlice(s, e); err != nil {
		t.Fatal(err)
	}
	if doc, err = ReadReport(dir, time.Time{}); err != nil {
		t.Fatal(err)
	}
	if got := doc.Slices[0]; len(got.Samples) < 2 || !slices.ContainsFunc(got.Errors, func(s string) bool { return strings.Contains(s, "файл среза пропал") }) {
		t.Fatalf("дополнение после пропажи файла потеряло строку о потере или выборки: %#v", got)
	}
}

// Дисковая версия среза новее памяти (mergeDiskSlice заменяет срез): ошибки
// обеих версий остаются, без повторов.
func TestMergeDiskSliceNewerKeepsErrors(t *testing.T) {
	dir := t.TempDir()
	w := New(t.TempDir(), dir, Default(), nil)
	defer w.closeAll()
	at := time.Now()
	disk := Slice{ID: "s1", Target: "victim", Start: at, End: at.Add(2 * time.Second), Errors: []string{"на диске", "общая"}}
	if err := os.MkdirAll(filepath.Join(dir, "slices"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := writeJSONAtomic(slicePath(dir, "s1"), &disk); err != nil {
		t.Fatal(err)
	}
	item := Slice{ID: "s1", Target: "victim", Start: at, End: at.Add(time.Second), Errors: []string{"общая", "файл среза пропал до дополнения"}}
	if err := w.mergeDiskSlice(&item); err != nil {
		t.Fatal(err)
	}
	if !item.End.Equal(disk.End) || !slices.Equal(item.Errors, []string{"на диске", "общая", "файл среза пропал до дополнения"}) {
		t.Fatalf("слияние с более новым диском: End %v, Errors %q", item.End, item.Errors)
	}
}
