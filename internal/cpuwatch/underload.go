package cpuwatch

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/aiseeq/aguard/internal/unitname"
	"github.com/aiseeq/akit/v2/pressure"
)

// graftQueueTimeout — срок ответа graft об очереди: он ждёт её общий замок без предела. На PC тот же срок стоит в
// RemoteScript.
const graftQueueTimeout = 2 * time.Second

// graftQueueKillWait — сколько после срока ждать потомка graft, который держит его вывод.
const graftQueueKillWait = time.Second

type akitPaths struct {
	quiet, half string
}

// LocalUnderload дополняет уже снятый LA1 данными этой машины.
func (s *Sample) LocalUnderload(ctx context.Context) (UnderloadSample, error) {
	answer, err := graftQueue(ctx)
	if err != nil {
		return UnderloadSample{}, err
	}
	live, err := liveTickets(answer)
	if err != nil {
		return UnderloadSample{}, err
	}
	var paths akitPaths
	if paths.quiet, err = pressure.QuietPath(); err != nil {
		return UnderloadSample{}, fmt.Errorf("find akit quiet state: %w", err)
	}
	if paths.half, err = pressure.HalfPath(); err != nil {
		return UnderloadSample{}, fmt.Errorf("find akit half state: %w", err)
	}
	return s.underload(live.queued, paths)
}

func graftQueue(ctx context.Context) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, graftQueueTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "graft", "queue", "--json")
	cmd.WaitDelay = graftQueueKillWait
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	answer, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("graft queue --json: %w: %s", errors.Join(ctx.Err(), err), strings.TrimSpace(stderr.String()))
	}
	return answer, nil
}

// tickets — живые билеты load.lock одной машины; придержки rush в счёт не идут.
type tickets struct {
	queued   int
	sent     int           // сколько из них отправлено с ноутбука
	sentWait time.Duration // сколько ждёт самый старый из отправленных
}

// liveTickets разбирает ответ `graft queue --json`. Поля scope и now дописывает RemoteScript, на ноутбуке их нет.
// Билет без queued (graft не знает, с каких пор он ждёт) в sent входит, а в sentWait — нет.
func liveTickets(answer []byte) (live tickets, err error) {
	var queue struct {
		Now   time.Time `json:"now"`
		Waits []struct {
			Kind   string    `json:"kind"`
			Alive  bool      `json:"alive"`
			Scope  string    `json:"scope"`
			Queued time.Time `json:"queued"`
		} `json:"waits"`
	}
	if err := json.Unmarshal(answer, &queue); err != nil {
		return tickets{}, fmt.Errorf("decode graft queue: %w", err)
	}
	if queue.Waits == nil {
		return tickets{}, errors.New("decode graft queue: no waits")
	}
	for _, wait := range queue.Waits {
		if wait.Kind != "ticket" || !wait.Alive {
			continue
		}
		live.queued++
		if !SentScope(unitname.Description(wait.Scope)) {
			continue
		}
		live.sent++
		if wait.Queued.IsZero() {
			continue
		}
		if queue.Now.IsZero() {
			return tickets{}, errors.New("decode graft queue: no now")
		}
		live.sentWait = max(live.sentWait, queue.Now.Sub(wait.Queued))
	}
	return live, nil
}

func (s *Sample) underload(queued int, paths akitPaths) (UnderloadSample, error) {
	quiet, err := pressure.ReadQuiet(paths.quiet)
	if err != nil {
		return UnderloadSample{}, fmt.Errorf("read akit quiet state: %w", err)
	}
	half, err := pressure.ReadQuiet(paths.half)
	if err != nil {
		return UnderloadSample{}, fmt.Errorf("read akit half state: %w", err)
	}
	return UnderloadSample{At: s.At, Avg1: s.Load.Avg1, Queued: queued,
		Suppressed: s.At.Before(quiet) || s.At.Before(half)}, nil
}

func (s *Sample) remoteUnderload(body string) (UnderloadSample, error) {
	sections, err := underloadSections(body)
	if err != nil {
		return UnderloadSample{}, err
	}
	live, err := liveTickets(sections["queue"])
	if err != nil {
		return UnderloadSample{}, fmt.Errorf("remote underload section queue: %w", err)
	}

	// Только akit требует пути. При ABSENT файла нет,
	// OK с пустым содержимым создаёт файл, чтобы akit сам проверил его.
	dir, err := os.MkdirTemp("", "aguard-akit-*")
	if err != nil {
		return UnderloadSample{}, fmt.Errorf("create temporary akit directory: %w", err)
	}
	defer os.RemoveAll(dir)
	for _, name := range []string{"quiet-until", "half-until"} {
		if data, present := sections[name]; present {
			if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
				return UnderloadSample{}, fmt.Errorf("write temporary akit file: %w", err)
			}
		}
	}
	u, err := s.underload(live.queued, akitPaths{
		quiet: filepath.Join(dir, "quiet-until"), half: filepath.Join(dir, "half-until"),
	})
	if err != nil {
		return UnderloadSample{}, err
	}
	u.Sent, u.SentWait = live.sent, live.sentWait
	return u, nil
}

// В порядке RemoteScript. Пустая строка данных при OK отличается от ABSENT.
func underloadSections(body string) (map[string][]byte, error) {
	header, body, _ := strings.Cut(body, "\n")
	if header != "##underload/v3" {
		return nil, errors.New("missing remote underload snapshot")
	}
	sections := make(map[string][]byte)
	for _, name := range []string{"queue", "quiet-until", "half-until"} {
		var line string
		line, body, _ = strings.Cut(body, "\n")
		fields := strings.Split(line, "\t")
		if len(fields) != 3 || fields[0] != name {
			return nil, fmt.Errorf("missing or invalid underload section %s", name)
		}
		switch fields[1] {
		case "OK":
			data, err := base64.StdEncoding.DecodeString(fields[2])
			if err != nil {
				return nil, fmt.Errorf("decode underload section %s: %w", name, err)
			}
			sections[name] = data
		case "ABSENT":
			if fields[2] != "" || name != "quiet-until" && name != "half-until" {
				return nil, fmt.Errorf("invalid ABSENT for underload section %s", name)
			}
		case "ERROR":
			reason, err := base64.StdEncoding.DecodeString(fields[2])
			if err != nil {
				return nil, fmt.Errorf("decode underload section %s: %w", name, err)
			}
			return nil, fmt.Errorf("remote underload section %s: ERROR %s", name, reason)
		default:
			return nil, fmt.Errorf("remote underload section %s: %s", name, fields[1])
		}
	}
	if body != "" {
		return nil, errors.New("extra remote underload data")
	}
	return sections, nil
}
