package intern

import (
	"reflect"
	"strings"
	"testing"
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
	Strings(&a, seen)
	Strings(&b, seen)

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

type internEmbedded struct{ Name string }

type internNode struct {
	Count int
	Next  *internNode
	Kids  []internNode
	Label string
}

type internShapes struct {
	internEmbedded
	Numbers []int
	Node    internNode
}

// TestInternStringsFieldPlan: строки встроенной структуры, типа, ссылающегося на себя, и поля после чисел сводятся;
// повторный обход того же типа (план уже посчитан) даёт то же.
func TestInternStringsFieldPlan(t *testing.T) {
	seen := map[string]string{}
	for range 2 {
		v := internShapes{
			internEmbedded: internEmbedded{Name: fresh("cg")},
			Numbers:        []int{1, 2},
			Node: internNode{Count: 3, Label: fresh("cg"), Next: &internNode{Label: fresh("cg")},
				Kids: []internNode{{Kids: []internNode{{Label: fresh("cg")}}}}},
		}
		Strings(&v, seen)
		for where, s := range map[string]string{"встроенная": v.Name, "узел": v.Node.Label, "следующий": v.Node.Next.Label,
			"внук": v.Node.Kids[0].Kids[0].Label} {
			if s != "cg" || !sameData(s, seen["cg"]) {
				t.Errorf("%s: строка %q не сведена к общей копии", where, s)
			}
		}
		if v.Numbers[1] != 2 || v.Node.Count != 3 {
			t.Errorf("числа изменились: %+v", v)
		}
	}
}
