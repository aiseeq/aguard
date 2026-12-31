package codexwatch

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// BothContext читается лишь при составлении письма. Прямой запуск codex
// не объясняет расход через worker. У farm вовсе нет учётки в журнале.
func BothContext(home string, accounts []Account, now time.Time) (string, error) {
	var b strings.Builder
	var failure error
	from := now.Add(-explainWindow)
	b.WriteString("\nПрямые запуски codex за 140 мин")
	remaining := 3
	for _, acc := range accounts {
		n, dirs, err := directLaunches(acc.Home, from, now, remaining)
		remaining -= len(dirs)
		fmt.Fprintf(&b, ". %s — %d", acc.Name, n)
		if len(dirs) > 0 {
			fmt.Fprintf(&b, " (%s)", strings.Join(dirs, ", "))
		}
		if err != nil {
			b.WriteString(" (данные неполны)")
			failure = errors.Join(failure, err)
		}
	}
	b.WriteString(".")
	farm, err := farmActive(filepath.Join(home, "sc2/demu/bench-data/runs"), from, now)
	if farm {
		b.WriteString("\nВ этом окне работал farm. Учётку он не записывает.")
	}
	return b.String(), errors.Join(failure, err)
}

func directLaunches(home string, from, now time.Time, limit int) (int, []string, error) {
	var n int
	var dirs []string
	var failure error
	days := map[string]bool{}
	// Дата в пути может быть местной или UTC. Границы — по времени самой записи.
	for _, at := range []time.Time{from, now, from.UTC(), now.UTC()} {
		day := at.Format("2006/01/02")
		if days[day] {
			continue
		}
		days[day] = true
		dir := filepath.Join(home, "sessions", day)
		entries, err := os.ReadDir(dir)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			failure = err
		}
		for _, e := range entries {
			if !e.Type().IsRegular() || !strings.HasSuffix(e.Name(), ".jsonl") {
				continue
			}
			info, err := e.Info()
			if err != nil {
				failure = err
				continue
			}
			if info.ModTime().Before(from) {
				continue
			}
			start, cwd, err := sessionStart(filepath.Join(dir, e.Name()))
			if err != nil {
				failure = err
				continue
			}
			if start.Before(from) || start.After(now) {
				continue
			}
			n++
			if len(dirs) < limit && cwd != "" && !slices.Contains(dirs, cwd) {
				dirs = append(dirs, cwd)
			}
		}
	}
	return n, dirs, failure
}

func sessionStart(path string) (time.Time, string, error) {
	f, err := os.Open(path)
	if err != nil {
		return time.Time{}, "", fmt.Errorf("открыть сессию: %w", err)
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(nil, 4<<20)
	if !sc.Scan() {
		return time.Time{}, "", errors.New("нет начала сессии")
	}
	var row struct {
		Timestamp time.Time
		Payload   struct{ Cwd string }
	}
	if err := json.Unmarshal(sc.Bytes(), &row); err != nil {
		return time.Time{}, "", fmt.Errorf("разобрать начало сессии %s: %w", path, err)
	}
	return row.Timestamp, strings.Join(strings.Fields(row.Payload.Cwd), " "), nil
}

// Достаточно одного свежего журнала попытки или вердикта. Не заходим
// в рабочие деревья и каталоги клиентов фермы.
func farmActive(root string, from, now time.Time) (bool, error) {
	runs, err := os.ReadDir(root)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	for _, run := range runs {
		if !run.IsDir() {
			continue
		}
		// Создание журнала попытки или каталога судьи меняет mtime
		// прогона. В старые прогоны ради подсказки в письме не заходим.
		info, err := run.Info()
		if errors.Is(err, os.ErrNotExist) {
			continue // прогон убрали после чтения списка
		}
		if err != nil {
			return false, fmt.Errorf("прогон фермы %s: %w", run.Name(), err)
		}
		if info.ModTime().Before(from) {
			continue
		}
		dir := filepath.Join(root, run.Name())
		for _, pattern := range []string{"attempt-*.jsonl", "judge-*/judge.json"} {
			paths, err := filepath.Glob(filepath.Join(dir, pattern))
			if err != nil {
				return false, fmt.Errorf("журналы прогона %s: %w", run.Name(), err)
			}
			for _, path := range paths {
				if fi, err := os.Stat(path); err == nil && fi.Size() > 0 && !fi.ModTime().Before(from) && !fi.ModTime().After(now) {
					return true, nil
				}
			}
		}
	}
	return false, nil
}
