package meminfo

import (
	"bytes"
	"fmt"
	"os"

	"github.com/aiseeq/akit/v2/pressure"
)

// Parse returns selected /proc/meminfo fields in bytes; missing keys and malformed values are errors.
func Parse(data []byte, keys ...string) (map[string]int64, error) {
	wanted := make(map[string]bool, len(keys))
	for _, key := range keys {
		wanted[key] = true
	}
	values := make(map[string]int64, len(keys))
	var parseErr error
	pressure.ScanMeminfo(data, func(record pressure.ProcRecord) {
		if parseErr != nil {
			return
		}
		key := string(record.Key) + ":"
		if !wanted[key] {
			return
		}
		if record.State != pressure.Valid || !record.IntOK || record.Int < 0 {
			parseErr = fmt.Errorf("%s: invalid value %q", key, record.Raw)
			return
		}
		n := record.Int
		if bytes.Equal(record.Unit, []byte("kB")) {
			n *= 1024
		}
		values[key] = n
	})
	if parseErr != nil {
		return nil, parseErr
	}
	missing := 0
	for _, key := range keys {
		if _, ok := values[key]; !ok {
			missing++
		}
	}
	if missing > 0 {
		return nil, fmt.Errorf("meminfo: из %d полей найдено %d", len(keys), len(keys)-missing)
	}
	return values, nil
}

func Read(keys ...string) (map[string]int64, error) {
	data, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return nil, fmt.Errorf("read /proc/meminfo: %w", err)
	}
	return Parse(data, keys...)
}
