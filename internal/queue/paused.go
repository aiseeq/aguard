package queue

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/aiseeq/aguard/internal/record"
	"github.com/aiseeq/akit/v2/session"
)

// Pause is one master's pause as stored in the queue pause file.
type Pause struct {
	Name      string
	At        time.Time
	Reason    string
	Until     time.Time
	Pid       int
	ProcStart string
	Raw       string
	Legacy    bool
}

// ReadPaused returns parsed pauses and independent row warnings. A missing file means no pauses.
func ReadPaused(path string) (map[string]Pause, []string, error) {
	rows, problems, err := PausedRows(path)
	if err != nil {
		return nil, nil, err
	}
	paused := make(map[string]Pause, len(rows))
	for _, row := range rows {
		paused[row.Name] = row
	}
	return paused, problems, nil
}

// PausedRows parses rows; three-field rows are accepted as legacy so the first daemon pass can remove them.
func PausedRows(path string) (rows []Pause, problems []string, err error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("список пауз %s: %w", path, err)
	}
	seen := make(map[string]bool)
	for i, text := range strings.Split(string(data), "\n") {
		p, why, ok := parsePauseLine(text)
		if !ok {
			if why != "" {
				problems = append(problems, fmt.Sprintf("%s:%d: %s", path, i+1, why))
			}
			continue
		}
		if seen[p.Name] {
			problems = append(problems, fmt.Sprintf("%s:%d: повтор строки мастера %s", path, i+1, p.Name))
		}
		seen[p.Name] = true
		rows = append(rows, p)
	}
	return rows, problems, nil
}

// parsePauseLine parses one row; ok=false with empty why means a blank or comment line, with why — a broken row.
func parsePauseLine(text string) (p Pause, why string, ok bool) {
	text = strings.TrimSuffix(text, "\r")
	trimmed := strings.TrimSpace(text)
	if trimmed == "" || strings.HasPrefix(trimmed, "#") {
		return Pause{}, "", false
	}
	f := strings.Split(text, "\t")
	if (len(f) != 3 && len(f) != 6) || strings.TrimSpace(f[0]) == "" || strings.TrimSpace(f[2]) == "" {
		return Pause{}, "ожидались имя, время, причина и поля срока/процесса через табуляцию", false
	}
	at, err := time.Parse(time.RFC3339Nano, f[1])
	if err != nil {
		return Pause{}, fmt.Sprintf("неверное время паузы (%v)", err), false
	}
	p = Pause{Name: f[0], At: at, Reason: f[2], Raw: text, Legacy: len(f) == 3}
	if p.Legacy {
		return p, "", true
	}
	if f[3] != "-" {
		if p.Until, err = time.Parse(time.RFC3339Nano, f[3]); err != nil {
			return Pause{}, fmt.Sprintf("неверный срок (%v)", err), false
		}
	}
	if p.Pid, err = strconv.Atoi(f[4]); err != nil {
		return Pause{}, fmt.Sprintf("неверный pid мастера (%v)", err), false
	}
	p.ProcStart = f[5]
	if p.Pid <= 0 || p.ProcStart == "" || strings.ContainsAny(p.ProcStart, "\t\r\n") {
		return Pause{}, "неверные pid или procStart мастера", false
	}
	return p, "", true
}

// PauseMaster atomically replaces one master's row while preserving all other bytes under an exclusive file lock.
func PauseMaster(path string, in session.Info, reason string, until time.Time, now time.Time) (bool, error) {
	if strings.TrimSpace(reason) == "" {
		reason = "причина не указана"
	}
	if err := validatePauseFields(in.Name, reason); err != nil {
		return false, err
	}
	if in.Pid <= 0 || in.ProcStart == "" {
		return false, fmt.Errorf("нет pid или procStart живой сессии мастера %s", in.Name)
	}
	if !until.IsZero() && until.Before(now) {
		return false, fmt.Errorf("срок паузы уже прошёл")
	}
	return changePause(path, func(lines [][]byte) ([][]byte, bool) {
		end := "-"
		if !until.IsZero() {
			end = until.Format(time.RFC3339Nano)
		}
		row := fmt.Appendf(nil, "%s\t%s\t%s\t%s\t%d\t%s", in.Name, now.Format(time.RFC3339Nano), reason, end, in.Pid, in.ProcStart)
		out := make([][]byte, 0, len(lines)+1)
		inserted := false
		for _, line := range lines {
			body := bytes.TrimSuffix(bytes.TrimSuffix(line, []byte("\n")), []byte("\r"))
			first, _, _ := bytes.Cut(body, []byte("\t"))
			if string(first) == in.Name {
				if !inserted {
					ending := []byte(nil)
					if bytes.HasSuffix(line, []byte("\r\n")) {
						ending = []byte("\r\n")
					} else if bytes.HasSuffix(line, []byte("\n")) {
						ending = []byte("\n")
					}
					out = append(out, append(bytes.Clone(row), ending...))
					inserted = true
				}
				continue
			}
			out = append(out, line)
		}
		if !inserted {
			if len(out) > 0 && len(out[len(out)-1]) > 0 && out[len(out)-1][len(out[len(out)-1])-1] != '\n' {
				out[len(out)-1] = append(out[len(out)-1], '\n')
			}
			out = append(out, append(bytes.Clone(row), '\n'))
		}
		return out, true
	})
}

// ResumeMaster removes the named master's row. A missing row is a normal, reportable outcome.
func ResumeMaster(path, name string) (bool, error) {
	if strings.TrimSpace(name) == "" || strings.ContainsAny(name, "\t\r\n") {
		return false, fmt.Errorf("имя сессии пустое или содержит табуляцию/перевод строки")
	}
	return changePause(path, func(lines [][]byte) ([][]byte, bool) {
		out := make([][]byte, 0, len(lines))
		removed := false
		for _, line := range lines {
			body := bytes.TrimSuffix(bytes.TrimSuffix(line, []byte("\n")), []byte("\r"))
			first, _, _ := bytes.Cut(body, []byte("\t"))
			if string(first) == name {
				removed = true
				continue
			}
			out = append(out, line)
		}
		return out, removed
	})
}

// RemovePauseSnapshot removes every row for the master (broken ones too) if the master's last valid row — the one
// ReadPaused acts on — still matches the snapshot.
func RemovePauseSnapshot(path string, snapshot Pause) (bool, error) {
	return changePause(path, func(lines [][]byte) ([][]byte, bool) {
		last, found := "", false
		for _, line := range lines {
			if p, _, ok := parsePauseLine(strings.TrimSuffix(string(line), "\n")); ok && p.Name == snapshot.Name {
				last, found = p.Raw, true
			}
		}
		if !found || last != snapshot.Raw {
			return lines, false
		}
		out := make([][]byte, 0, len(lines))
		for _, line := range lines {
			body := bytes.TrimSuffix(bytes.TrimSuffix(line, []byte("\n")), []byte("\r"))
			if first, _, _ := bytes.Cut(body, []byte("\t")); string(first) == snapshot.Name {
				continue
			}
			out = append(out, line)
		}
		return out, true
	})
}

func validatePauseFields(name, reason string) error {
	if strings.TrimSpace(name) == "" {
		return fmt.Errorf("имя сессии обязательно")
	}
	if strings.ContainsAny(name+reason, "\t\r\n") {
		return fmt.Errorf("имя сессии и причина не должны содержать табуляцию или перевод строки")
	}
	if strings.HasPrefix(strings.TrimSpace(name), "#") {
		return fmt.Errorf("имя сессии %q читалось бы как комментарий", name)
	}
	return nil
}

func changePause(path string, edit func([][]byte) ([][]byte, bool)) (changed bool, retErr error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return false, fmt.Errorf("создать папку списка пауз: %w", err)
	}
	lock, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return false, fmt.Errorf("открыть замок списка пауз: %w", err)
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return false, errors.Join(fmt.Errorf("запереть список пауз: %w", err), lock.Close())
	}
	defer func() { retErr = errors.Join(retErr, syscall.Flock(int(lock.Fd()), syscall.LOCK_UN), lock.Close()) }()
	data, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, fmt.Errorf("прочитать список пауз: %w", err)
	}
	var lines [][]byte
	for len(data) > 0 {
		i := bytes.IndexByte(data, '\n')
		if i < 0 {
			lines = append(lines, bytes.Clone(data))
			break
		}
		lines = append(lines, bytes.Clone(data[:i+1]))
		data = data[i+1:]
	}
	out, changed := edit(lines)
	if !changed {
		return false, nil
	}
	return true, record.WriteFileAtomicFunc(path, 0o600, func(w io.Writer) error {
		for _, line := range out {
			if _, err := w.Write(line); err != nil {
				return err
			}
		}
		return nil
	})
}
