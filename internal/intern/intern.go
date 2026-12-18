// Package intern сводит одинаковые строки загруженного значения к одной копии: в сводках io и записях слежения
// те же имена cgroup, командные строки и цепочки предков повторяются тысячи раз (rss-growth-1118).
package intern

import (
	"reflect"
	"sync"
)

// Strings заменяет строки в v (указатель на значение) на одну копию из seen: в сводках случаев недели строковых
// данных 17,8 МБ, уникальных из них 2,4 МБ; в снимках слежения 11,3 и 12,4 МБ, уникальных 4,3 и 2,8 МБ (замер 28.11).
// Обходит поля структур, срезы, указатели и карты (ключи тоже). seen — на одну загрузку: держать его дольше —
// держать все строки загрузки.
func Strings(v any, seen map[string]string) {
	internValue(reflect.ValueOf(v), seen)
}

func internValue(v reflect.Value, seen map[string]string) {
	switch v.Kind() {
	case reflect.String:
		if v.Len() == 0 || !v.CanSet() {
			return
		}
		s := v.String()
		if c, ok := seen[s]; ok {
			v.SetString(c)
			return
		}
		seen[s] = s
	case reflect.Pointer:
		if !v.IsNil() {
			internValue(v.Elem(), seen)
		}
	case reflect.Struct:
		for _, i := range stringFields(v.Type()) {
			internValue(v.Field(i), seen)
		}
	case reflect.Slice, reflect.Array:
		for i := range v.Len() {
			internValue(v.Index(i), seen)
		}
	case reflect.Map:
		if v.Len() == 0 || !v.CanSet() {
			return
		}
		kt, vt := v.Type().Key(), v.Type().Elem()
		out := reflect.MakeMapWithSize(v.Type(), v.Len())
		for it := v.MapRange(); it.Next(); {
			k, e := reflect.New(kt).Elem(), reflect.New(vt).Elem()
			k.Set(it.Key())
			e.Set(it.Value())
			internValue(k, seen)
			internValue(e, seen)
			out.SetMapIndex(k, e)
		}
		v.Set(out)
	}
}

// fieldPlans — номера полей структуры, за которыми бывает строка, по типу. Обход всех полей через Value.Fields
// выделял описание каждого поля заново и занимал 83% загрузки случаев io (замер 18.12).
//
//nolint:unbounded-sync-map ключи — типы, объявленные в программе: их число ограничено кодом, а не данными
var fieldPlans sync.Map // reflect.Type → []int

func stringFields(t reflect.Type) []int {
	cached, _ := fieldPlans.Load(t)
	if plan, ok := cached.([]int); ok {
		return plan
	}
	var plan []int
	for i := range t.NumField() {
		f := t.Field(i)
		// Неэкспортированное поле не меняется, но поля встроенной структуры с таким именем типа доступны.
		if (f.IsExported() || f.Anonymous) && holdsString(f.Type, map[reflect.Type]bool{}) {
			plan = append(plan, i)
		}
	}
	fieldPlans.Store(t, plan)
	return plan
}

// holdsString — достижима ли из значения типа t строка теми же путями, что проходит internValue.
func holdsString(t reflect.Type, visited map[reflect.Type]bool) bool {
	if visited[t] {
		return false // тип, ссылающийся на себя: строку найдёт другой его путь
	}
	visited[t] = true
	switch t.Kind() {
	case reflect.String:
		return true
	case reflect.Pointer, reflect.Slice, reflect.Array:
		return holdsString(t.Elem(), visited)
	case reflect.Map:
		return holdsString(t.Key(), visited) || holdsString(t.Elem(), visited)
	case reflect.Struct:
		for i := range t.NumField() {
			if f := t.Field(i); (f.IsExported() || f.Anonymous) && holdsString(f.Type, visited) {
				return true
			}
		}
	}
	return false
}
