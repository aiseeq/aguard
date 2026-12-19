package queue

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/aiseeq/aguard/internal/record"
)

// ReadPaused returns paused session names and independent row warnings. A missing file means no pauses.
func ReadPaused(path string) (map[string]bool, []string, error) {
	rows, problems, err := PausedRows(path)
	if err != nil {
		return nil, nil, err
	}
	paused := make(map[string]bool, len(rows))
	for _, row := range rows {
		name, _, _ := strings.Cut(row, "\t")
		paused[name] = true
	}
	return paused, problems, nil
}

// PausedRows returns the valid rows as written — name, time and reason — and warnings about the others.
func PausedRows(path string) (rows, problems []string, err error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("список пауз %s: %w", path, err)
	}
	line := 0
	for text := range strings.Lines(string(data)) {
		line++
		text = strings.TrimRight(text, "\r\n")
		trimmed := strings.TrimSpace(text)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		fields := strings.Split(text, "\t")
		problem := ""
		if len(fields) != 3 || strings.TrimSpace(fields[0]) == "" || strings.TrimSpace(fields[2]) == "" {
			problem = "ожидались имя, дата-время и причина через табуляцию"
		} else if _, parseErr := time.Parse(time.RFC3339Nano, fields[1]); parseErr != nil {
			problem = fmt.Sprintf("неверная дата-время с поясом (%v)", parseErr)
		} else {
			rows = append(rows, text)
		}
		if problem != "" {
			problems = append(problems, fmt.Sprintf("%s:%d: %s", path, line, problem))
		}
	}
	return rows, problems, nil
}

// PauseMaster atomically replaces the session's row while preserving all other bytes under an exclusive file lock.
func PauseMaster(path, name, reason string, now time.Time) (bool, error) {
	if err := validatePauseFields(name, reason); err != nil {
		return false, err
	}
	return changePause(path, func(lines [][]byte) ([][]byte, bool) {
		row := []byte(name + "\t" + now.Format(time.RFC3339) + "\t" + reason)
		var out [][]byte
		inserted := false
		for _, line := range lines {
			body := bytes.TrimSuffix(line, []byte("\n"))
			body = bytes.TrimSuffix(body, []byte("\r"))
			first, _, _ := bytes.Cut(body, []byte("\t"))
			if string(first) == name {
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

// ResumeMaster removes the session's row. A missing row is a normal, reportable outcome.
func ResumeMaster(path, name string) (bool, error) {
	if strings.TrimSpace(name) == "" || strings.ContainsAny(name, "\t\r\n") {
		return false, fmt.Errorf("имя сессии пустое или содержит табуляцию/перевод строки")
	}
	return changePause(path, func(lines [][]byte) ([][]byte, bool) {
		out := make([][]byte, 0, len(lines))
		removed := false
		for _, line := range lines {
			body := bytes.TrimSuffix(line, []byte("\n"))
			body = bytes.TrimSuffix(body, []byte("\r"))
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

func validatePauseFields(name, reason string) error {
	if strings.TrimSpace(name) == "" || strings.TrimSpace(reason) == "" {
		return fmt.Errorf("имя сессии и причина обязательны")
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
	defer func() {
		retErr = errors.Join(retErr, syscall.Flock(int(lock.Fd()), syscall.LOCK_UN), lock.Close())
	}()
	data, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, fmt.Errorf("прочитать список пауз: %w", err)
	}
	var lines [][]byte
	if len(data) > 0 {
		for len(data) > 0 {
			i := bytes.IndexByte(data, '\n')
			if i < 0 {
				lines = append(lines, bytes.Clone(data))
				break
			}
			lines = append(lines, bytes.Clone(data[:i+1]))
			data = data[i+1:]
		}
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
