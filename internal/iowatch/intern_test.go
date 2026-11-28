package iowatch

import (
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
	"unsafe"
)

// fresh даёт строку с новыми байтами: литералы компилятор сводит в одну копию, такие не проверить.
func fresh(s string) string { return strings.Clone(s) }

func sameData(a, b string) bool { return unsafe.StringData(a) == unsafe.StringData(b) }

type internInner struct {
	Name string
}

type internProbe struct {
	S      string
	P      *internInner
	List   []internInner
	Arr    [2]string
	M      map[string]string
	MS     map[string][]string
	hidden string
	Empty  string
}

// TestInternStringsEveryKind: повторы строки в поле, за указателем, в срезе, массиве, ключе и значении карты сводятся
// к первой копии, значение не меняется, неэкспортированное поле не трогается.
func TestInternStringsEveryKind(t *testing.T) {
	a := internProbe{
		S:      fresh("cg"),
		P:      &internInner{Name: fresh("cg")},
		List:   []internInner{{Name: fresh("cg")}, {Name: fresh("other")}},
		Arr:    [2]string{fresh("cg"), fresh("other")},
		M:      map[string]string{fresh("cg"): fresh("other")},
		MS:     map[string][]string{fresh("k"): {fresh("cg")}},
		hidden: fresh("cg"),
	}
	b := internProbe{S: fresh("cg"), P: &internInner{Name: fresh("other")}, M: map[string]string{fresh("cg"): fresh("cg")}}
	want := []internProbe{a, b}
	want[0].P = &internInner{Name: a.P.Name}
	want[1].P = &internInner{Name: b.P.Name}
	hiddenBefore := a.hidden

	seen := map[string]string{}
	internStrings(&a, seen)
	internStrings(&b, seen)

	got := []internProbe{a, b}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("значение изменилось:\n got %+v\nwant %+v", got, want)
	}
	cg, other := a.S, a.List[1].Name
	checks := []struct {
		where string
		s, c  string
	}{
		{"указатель", a.P.Name, cg},
		{"срез", a.List[0].Name, cg},
		{"массив", a.Arr[0], cg},
		{"массив, второе", a.Arr[1], other},
		{"значение карты", a.M[cg], other},
		{"срез в значении карты", a.MS["k"][0], cg},
		{"второе значение", b.S, cg},
		{"указатель второго", b.P.Name, other},
		{"значение карты второго", b.M["cg"], cg},
	}
	for _, c := range checks {
		if !sameData(c.s, c.c) {
			t.Errorf("%s: строка %q не сведена к общей копии", c.where, c.s)
		}
	}
	for k := range a.M {
		if !sameData(k, cg) {
			t.Errorf("ключ карты %q не сведён к общей копии", k)
		}
	}
	for k := range b.M {
		if !sameData(k, cg) {
			t.Errorf("ключ карты второго %q не сведён к общей копии", k)
		}
	}
	if !sameData(a.hidden, hiddenBefore) {
		t.Errorf("неэкспортированное поле подменено")
	}
}

// TestLoadCasesInternsAndKeepsValue: LoadCases отдаёт те же случаи, что разбор без сведения, а одинаковые строки
// разных случаев делят одну копию.
func TestLoadCasesInternsAndKeepsValue(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cases.jsonl")
	at := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	in := []Case{
		{BootID: "boot-1", Start: at, End: at.Add(time.Second), DurMS: 1000},
		{BootID: "boot-1", Start: at.Add(time.Minute), End: at.Add(time.Minute + time.Second), DurMS: 1000},
		{BootID: "boot-2", Start: at.Add(2 * time.Minute), End: at.Add(2*time.Minute + time.Second), DurMS: 1000},
	}
	if err := SaveCases(path, in); err != nil {
		t.Fatal(err)
	}
	plain, err := loadLines[Case](path, whatCases)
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
	if sameData(plain[0].BootID, plain[1].BootID) {
		t.Fatalf("без сведения разбор уже делит строку: проверка ничего не ловит")
	}
	if !sameData(got[0].BootID, got[1].BootID) {
		t.Errorf("boot_id двух случаев не сведён к одной копии")
	}
}
