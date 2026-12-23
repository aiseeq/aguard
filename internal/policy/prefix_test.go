package policy

import "testing"

func TestLongestPrefix(t *testing.T) {
	values := map[string]string{"/work": "lead", "/work/shop/": "shop"}
	for _, tc := range []struct {
		path, key, value string
	}{
		{path: "/work", key: "/work", value: "lead"},
		{path: "/work/shop", key: "/work/shop/", value: "shop"},
		{path: "/work/shop/repo", key: "/work/shop/", value: "shop"},
		{path: "/workshop", key: "", value: ""},
	} {
		if key, value := LongestPrefix(values, tc.path); key != tc.key || value != tc.value {
			t.Errorf("LongestPrefix(%q) = (%q, %q), want (%q, %q)", tc.path, key, value, tc.key, tc.value)
		}
	}
}
