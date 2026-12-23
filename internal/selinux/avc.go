package selinux

import (
	"encoding/hex"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Denial — один отказ (запись AVC аудита).
type Denial struct {
	At       time.Time
	PID      int // процесс (tgid), не поток
	Comm     string
	Action   string // действия через пробел: write, read open
	Target   string // путь; его нет — имя файла, порт или capability
	Dev      string
	Class    string
	SContext string
	TContext string
}

var avcDenied = regexp.MustCompile(`avc:\s+denied\s+\{ ([^}]*) \} for\s+(.*)`)

// Parse разбирает текст записи журнала. Не отказ (granted, другая запись аудита) или отказ не процессу (нет pid,
// pid ядра 0) — ok = false.
func Parse(message string) (d Denial, ok bool, err error) {
	m := avcDenied.FindStringSubmatch(message)
	if m == nil {
		return Denial{}, false, nil
	}
	f := avcFields(m[2])
	if f["pid"] == "" {
		return Denial{}, false, nil
	}
	pid, err := strconv.Atoi(f["pid"])
	if err != nil {
		return Denial{}, false, fmt.Errorf("pid отказа: %w", err)
	}
	if pid <= 0 {
		return Denial{}, false, nil
	}
	d = Denial{PID: pid, Comm: f["comm"], Action: strings.TrimSpace(m[1]), Dev: f["dev"], Class: f["tclass"],
		SContext: f["scontext"], TContext: f["tcontext"]}
	for _, key := range []string{"path", "name", "dest", "src", "capability"} {
		if v := f[key]; v != "" {
			d.Target = v
			if key != "path" && key != "name" {
				d.Target = key + "=" + v
			}
			break
		}
	}
	return d, true, nil
}

// avcFields — поля вида ключ=значение. Строку с пробелом, кавычкой или не-ASCII аудит пишет без кавычек, в hex.
func avcFields(s string) map[string]string {
	out := map[string]string{}
	for s = strings.TrimLeft(s, " "); s != ""; s = strings.TrimLeft(s, " ") {
		key, rest, ok := strings.Cut(s, "=")
		if !ok {
			break
		}
		if i := strings.LastIndexByte(key, ' '); i >= 0 { // слово без значения перед ключом
			key = key[i+1:]
		}
		var value string
		if quoted, ok := strings.CutPrefix(rest, `"`); ok {
			value, s, _ = strings.Cut(quoted, `"`)
		} else {
			value, s, _ = strings.Cut(rest, " ")
			if key == "comm" || key == "path" || key == "name" {
				if b, err := hex.DecodeString(value); err == nil && len(b) > 0 {
					value = strings.TrimRight(string(b), "\x00")
				}
			}
		}
		if _, dup := out[key]; !dup {
			out[key] = value
		}
	}
	return out
}
