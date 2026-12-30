package codexwatch

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/aiseeq/aguard/internal/daily"
	"github.com/aiseeq/akit/v2/grown"
)

// BothSources — кеш одного демона. После перезапуска восстанавливается
// по текущему окну журналов. Для проверки прошлого окна он не нужен.
type BothSources struct {
	worker workers
	chooks claimLog
}

func (s *BothSources) Close() {
	s.worker.close()
	s.chooks = claimLog{}
}

// Read — запуски за окно объяснения. noSaid доказывает, что за день без файла said модель не звал.
func (s *BothSources) Read(home, saidDir string, now time.Time, noSaid func(day time.Time) error) ([]Launch, error) {
	state := filepath.Join(home, ".local/state")
	jobs, e1 := s.worker.read(filepath.Join(state, "worker"), now)
	chooks, e2 := s.chooks.read(filepath.Join(state, "chooks/claim-check.jsonl"), now)
	said, e3 := saidLaunches(saidDir, now, noSaid)
	return slices.Concat(jobs, chooks, said), errors.Join(e1, e2, e3)
}

// В claim-check есть и строки проверок без вызова судьи. Только вызов
// содержит account (CODEX_HOME). Содержимое запросов и ответов не сохраняем.
type claimLog struct {
	mark           grown.Mark
	recent         []Launch
	uncertainUntil time.Time
}

// При первом чтении ищем начало нужного хвоста крупными шагами назад.
// В журнале встречаются параллельные вызовы, поэтому оставляем запас
// между окном объяснения и границей чтения.
func claimStart(f *os.File, size int64, now time.Time) (int64, error) {
	const step = 512 << 10
	for pos := size - step; pos > 0; pos -= step {
		r := bufio.NewReader(io.NewSectionReader(f, pos, step))
		fragment, err := r.ReadBytes('\n')
		if err != nil && err != io.EOF {
			return 0, err
		}
		line, err := r.ReadBytes('\n')
		if err != nil && err != io.EOF {
			return 0, err
		}
		var row struct{ Time time.Time }
		if json.Unmarshal(line, &row) == nil && !row.Time.IsZero() && row.Time.Before(now.Add(-keep)) {
			return pos + int64(len(fragment)), nil
		}
	}
	return 0, nil
}

func (c *claimLog) read(path string, now time.Time) ([]Launch, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("журнал chooks: %w", err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("журнал chooks: %w", err)
	}
	mark := c.mark
	mark.Inode = 0 // замена с тем же префиксом — продолжение
	state, err := mark.Check(f)
	if err != nil {
		return nil, fmt.Errorf("отметка журнала chooks: %w", err)
	}
	if state == grown.Rewritten {
		// Между проходами мог пропасть хвост старого журнала. Сохраним
		// известные вызовы, но пока не будем делать вывод об их отсутствии.
		mark = grown.Mark{}
		c.uncertainUntil = now.Add(explainWindow)
	}
	from := now.Add(-explainWindow)
	offset := mark.End
	if offset == 0 {
		offset, err = claimStart(f, info.Size(), now)
		if err != nil {
			return nil, fmt.Errorf("начало окна в журнале chooks: %w", err)
		}
	}
	added, offset, incomplete, err := c.launches(f, offset, info.Size(), now)
	if err != nil {
		return nil, fmt.Errorf("журнал chooks: %w", err)
	}
	mark, err = grown.Of(f, offset)
	if err != nil {
		return nil, fmt.Errorf("отметка журнала chooks: %w", err)
	}
	c.mark = mark
	c.recent = slices.DeleteFunc(c.recent, func(l Launch) bool {
		return l.At.Before(from) || state == grown.Rewritten && len(added) > 0 && !l.At.Before(added[0].At)
	})
	c.recent = append(c.recent, added...)
	if incomplete || now.Before(c.uncertainUntil) {
		return c.recent, errors.New("неполный журнал chooks (обрыв, битая запись или ротация)")
	}
	return c.recent, nil
}

// launches — вызовы судьи от смещения до size и смещение после последней целой строки; cut — в конце недописанная строка,
// её дочитает следующий проход.
func (c *claimLog) launches(f io.ReaderAt, offset, size int64, now time.Time) (added []Launch, end int64, cut bool, err error) {
	from := now.Add(-explainWindow)
	r := bufio.NewReader(io.NewSectionReader(f, offset, size-offset))
	for {
		line, err := r.ReadBytes('\n')
		if err == io.EOF {
			return added, offset, len(line) > 0, nil
		}
		if err != nil {
			return nil, 0, false, fmt.Errorf("строка со смещения %d: %w", offset, err)
		}
		offset += int64(len(line))
		var row struct {
			Time    time.Time
			Account string
			Usage   json.RawMessage
		}
		if json.Unmarshal(line, &row) != nil || row.Time.IsZero() {
			c.uncertainUntil = now.Add(explainWindow)
			continue
		}
		if row.Time.Before(from) || row.Account == "" && row.Usage == nil {
			continue
		}
		var account string
		switch filepath.Base(row.Account) {
		case ".codex", "work":
			account = "work"
		case ".codex-personal", "personal":
			account = "personal"
		default:
			c.uncertainUntil = now.Add(explainWindow)
			continue
		}
		added = append(added, Launch{At: row.Time, Account: account, Tool: "chooks"})
	}
}

func saidLaunches(dir string, now time.Time, noCalls func(day time.Time) error) ([]Launch, error) {
	from := now.Add(-explainWindow)
	// daily.Read пропускает дни без файла. Файл появляется с первым вызовом,
	// поэтому день без вызовов отличает от потери журнала состояние said.
	var missing error
	for _, day := range []time.Time{from, now} {
		path := filepath.Join(dir, day.Format(time.DateOnly)+".jsonl")
		if _, err := os.Stat(path); err != nil {
			if _, gzErr := os.Stat(path + ".gz"); gzErr != nil {
				if why := noCalls(day); why != nil {
					missing = errors.Join(err, why)
				}
			}
		}
	}
	type call struct {
		At      time.Time
		Account string
	}
	store := daily.Store[call]{Dir: dir, What: "журнал said", At: func(c *call) time.Time {
		if c.At.IsZero() {
			missing = errors.New("нет времени вызова said")
		}
		return c.At
	}}
	var out []Launch
	bad, err := store.Read(from, func(c *call) {
		if !validAccount(c.Account) {
			missing = errors.New("неизвестная учётка said")
			return
		}
		out = append(out, Launch{At: c.At, Account: c.Account, Tool: "said"})
	})
	if bad > 0 {
		missing = fmt.Errorf("битых строк said: %d", bad)
	}
	return out, errors.Join(missing, err)
}
