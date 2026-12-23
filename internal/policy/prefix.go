package policy

import "strings"

// LongestPrefix returns the value for the most specific directory prefix containing path.
func LongestPrefix(values map[string]string, path string) (key, value string) {
	for prefix, candidate := range values {
		if (path == prefix || strings.HasPrefix(path, strings.TrimSuffix(prefix, "/")+"/")) && len(prefix) > len(key) {
			key, value = prefix, candidate
		}
	}
	return key, value
}
