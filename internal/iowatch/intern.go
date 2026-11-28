package iowatch

import "reflect"

// internStrings заменяет строки в v (указатель на значение) на одну копию из seen: в сводках случаев недели те же
// имена cgroup, командные строки и boot_id повторяются — строковых данных 17,8 МБ, уникальных из них 2,4 МБ
// (rss-growth-1118, замер 28.11). Обходит поля структур, срезы, указатели и карты (ключи тоже).
func internStrings(v any, seen map[string]string) {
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
