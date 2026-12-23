package policy

import "strings"

// LongestPrefix returns the value for the most specific directory prefix containing path.
func LongestPrefix(values map[string]string, path string) (key, value string) {
	for prefix, candidate := range values {
		dir := strings.TrimSuffix(prefix, "/")
		if path != dir && !strings.HasPrefix(path, dir+"/") {
			continue
		}
		if len(prefix) > len(key) || len(prefix) == len(key) && prefix < key {
			key, value = prefix, candidate
		}
	}
	return key, value
}
