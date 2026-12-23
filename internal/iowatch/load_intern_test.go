package iowatch

import (
	"encoding/json"
	"path/filepath"
	"reflect"
	"testing"
	"time"
	"unsafe"
)

func sameData(a, b string) bool { return unsafe.StringData(a) == unsafe.StringData(b) }

// TestLoadCasesInternsAndKeepsValue: LoadCases отдаёт те же случаи, что разбор без сведения, а одинаковые строки
// разных случаев делят одну копию.
func TestLoadCasesInternsAndKeepsValue(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cases.jsonl")
	at := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	in := []Case{
		{Culprits: &Culprit{Main: "/a.scope"}, Start: at, End: at.Add(time.Second), DurMS: 1000},
		{Culprits: &Culprit{Main: "/a.scope"}, Start: at.Add(time.Minute), End: at.Add(time.Minute + time.Second), DurMS: 1000},
		{Culprits: &Culprit{Main: "/b.scope"}, Start: at.Add(2 * time.Minute), End: at.Add(2*time.Minute + time.Second), DurMS: 1000},
	}
	if err := SaveCases(path, in); err != nil {
		t.Fatal(err)
	}
	plain, err := loadLinesMap(path, whatCases, false, func(dec *json.Decoder) (item Case, err error) { err = dec.Decode(&item); return })
	if err != nil {
		t.Fatal(err)
	}
	got, err := LoadCases(path)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, plain) {
		t.Fatalf("LoadCases изменил значения:\n got %+v\nwant %+v", got, plain)
	}
	if sameData(plain[0].Culprits.Main, plain[1].Culprits.Main) {
		t.Fatalf("без сведения разбор уже делит строку: проверка ничего не ловит")
	}
	if !sameData(got[0].Culprits.Main, got[1].Culprits.Main) {
		t.Errorf("главная cgroup двух случаев не сведён к одной копии")
	}
}
