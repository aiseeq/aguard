// Package intern сводит одинаковые строки загруженного значения к одной копии: в сводках io и записях слежения
// те же имена cgroup, командные строки и цепочки предков повторяются тысячи раз (rss-growth-1118).
package intern

import "reflect"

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
		for _, field := range v.Fields() {
			internValue(field, seen) // неэкспортированные поля не меняются: у них CanSet ложно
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
