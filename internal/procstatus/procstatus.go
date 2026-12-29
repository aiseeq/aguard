// Package procstatus — поля памяти из /proc/<pid>/status. internal/meminfo их не читает: в /proc/meminfo после
// двоеточия пробел, здесь — табуляция.
package procstatus

import (
	"fmt"
	"strings"

	"github.com/aiseeq/akit/v2/proc"
)

// KB — значение поля key (без двоеточия) в кБ; поля нет или строка не «<число> kB» — ошибка.
func KB(data []byte, key string) (int64, error) {
	for line := range strings.SplitSeq(string(data), "\n") {
		name, value, ok := strings.Cut(line, ":")
		if !ok || name != key {
			continue
		}
		n, err := proc.ParseMemoryKB(value)
		if err != nil {
			return 0, fmt.Errorf("неверное значение %s: %w", key, err)
		}
		return n, nil
	}
	return 0, fmt.Errorf("нет %s", key)
}
