// Package iowatch — телеметрия диска, свопа и PSI для наблюдателя io: быстрые шаги машины и
// детальные записи по cgroup и процессам (замер), кольцевой буфер и сводки случаев фриза (случай),
// их хранение и итог за период (сводка), ручной снимок буфера и его чтение по окну (снимок).
package iowatch

import (
	"errors"
	"fmt"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/aiseeq/aguard/internal/bgtask"
	"github.com/aiseeq/aguard/internal/policy"
)

const (
	ModeOff = bgtask.ModeOff
	ModeLog = bgtask.ModeLog
)

// Config — параметры наблюдателя [io].
type Config struct {
	Mode       string            `toml:"mode"`        // off | log
	Step       policy.Duration   `toml:"step"`        // быстрый шаг: PSI, vmstat, diskstats
	Detail     policy.Duration   `toml:"detail"`      // детальная запись: cgroup и процессы
	DetailIdle policy.Duration   `toml:"detail_idle"` // детальная запись в покое
	Ring       policy.Duration   `toml:"ring"`        // сколько сырых записей держать в памяти
	Trigger    float64           `toml:"trigger"`     // доля шага простоя PSI full: шаг с простоем
	Gap        policy.Duration   `toml:"gap"`         // спокойный промежуток до стольких не делит случай
	CaseMin    policy.Duration   `toml:"case_min"`    // случай от такой длительности — с виновниками
	Context    policy.Duration   `toml:"context"`     // виновники ищутся и за столько до начала случая
	Owners     map[string]string `toml:"owners"`      // служба (unit) или контейнер docker (имя), можно с «*», → сессия-хозяин; agent-*.scope и бойцы worker — сами
	Wrappers   []string          `toml:"wrappers"`    // имена обёрток; сравниваются после нормализации регистра, точек и хвостов -N
	QuietBytes int64             `toml:"quiet_bytes"` // обмен с диском меньше — случай тихий (простой без трафика)
	CasesKeep  policy.Duration   `toml:"cases_keep"`  // срок сводок случаев
	Keep       policy.Duration   `toml:"keep"`        // срок файлов ручных снимков буфера
	Device     string            `toml:"device"`      // диск в /proc/diskstats и /sys/block; пусто — диск под Home, как бы он ни назывался (Config.Disk)
	Home       string            `toml:"-"`
	// Посекундный ряд машины — в памяти службы; файл — его копия при остановке.
	SeriesKeep policy.Duration `toml:"series_keep"` // срок посекундного ряда в памяти

	BtrfsSysfsRoot      string `toml:"-"`
	BtrfsCommitReportMS int64  `toml:"btrfs_commit_report_ms"`

	// Socket — сокет моментального состояния диска (запросы now, series, cases); смена — с перезапуском
	// службы. По умолчанию $XDG_RUNTIME_DIR/io-state.sock (DefaultSocket).
	Socket string `toml:"socket"`
}

func Default() Config {
	return Config{
		Mode:       ModeLog,
		Step:       policy.Duration(100 * time.Millisecond),
		Detail:     policy.Duration(time.Second),
		DetailIdle: policy.Duration(5 * time.Second),
		Ring:       policy.Duration(5 * time.Minute),
		Trigger:    .5,
		Gap:        policy.Duration(300 * time.Millisecond),
		CaseMin:    policy.Duration(500 * time.Millisecond),
		Context:    policy.Duration(5 * time.Second),
		QuietBytes: 1 << 20,
		CasesKeep:  policy.Duration(14 * 24 * time.Hour),
		Keep:       policy.Duration(7 * 24 * time.Hour),
		Wrappers:   []string{"codex", "claude", "bash", "sh", "node", "worker", "python3", "timeout", "conmon"},
		SeriesKeep: policy.Duration(24 * time.Hour),

		BtrfsCommitReportMS: 2000,
	}
}

// DefaultSocket — сокет моментального состояния в папке runtime ($XDG_RUNTIME_DIR). Имя без aguard:
// клиент (akit) знает нейтральный контракт «источник моментального состояния диска», а не службу.
func DefaultSocket(runtime string) string { return filepath.Join(runtime, "io-state.sock") }

func (c *Config) Validate() error {
	if c.Mode != ModeOff && c.Mode != ModeLog {
		return errors.New("mode: off или log")
	}
	if err := c.validateIntervals(); err != nil {
		return err
	}
	if c.Ring.D() < time.Minute || c.Trigger <= 0 || c.Trigger > 1 {
		return errors.New("ring >= 1m, trigger в (0, 1]")
	}
	if c.Gap.D() < 0 || c.CaseMin.D() < 0 || c.Context.D() < 0 {
		return errors.New("gap, case_min и context не отрицательны")
	}
	if c.Context.D()+c.DetailIdle.D() >= c.Ring.D() {
		return errors.New("context + detail_idle должны быть меньше ring: виновники берутся из буфера")
	}
	if c.CasesKeep.D() <= 0 || c.Keep.D() <= 0 || c.QuietBytes < 0 || c.BtrfsCommitReportMS <= 0 {
		return errors.New("cases_keep, keep и btrfs_commit_report_ms должны быть положительными; quiet_bytes — не отрицательным")
	}
	if err := c.validateOwners(); err != nil {
		return err
	}
	return c.validateLive()
}

func (c *Config) validateIntervals() error {
	step, detail, idle := c.Step.D(), c.Detail.D(), c.DetailIdle.D()
	if step < 50*time.Millisecond || detail < step || detail%step != 0 || idle < detail || idle%detail != 0 {
		return errors.New("step >= 50ms, detail >= step и кратен ему, detail_idle >= detail и кратен ему")
	}
	return nil
}

// validateOwners — таблица хозяев служб.
func (c *Config) validateOwners() error {
	for unit, owner := range c.Owners {
		if unit == "" || owner == "" {
			return fmt.Errorf("owners: пустая служба или хозяин (%q = %q)", unit, owner)
		}
		if _, err := path.Match(unit, ""); err != nil {
			return fmt.Errorf("owners: образец %q: %w", unit, err)
		}
	}
	return nil
}

// validateLive — ряд и сокет моментального состояния.
func (c *Config) validateLive() error {
	if c.SeriesKeep.D() < time.Minute || c.SeriesKeep.D() > 7*24*time.Hour {
		return errors.New("series_keep от 1m до 168h (ряд держится в памяти)")
	}
	if c.Socket == "" {
		return errors.New("socket не должен быть пустым")
	}
	return nil
}

// Stalled — шаг с простоем: PSI full не меньше доли интервала. Частые шаги не
// уменьшают порог ниже номинального шага.
func Stalled(s Step, c Config, interval time.Duration) bool {
	interval = max(interval, c.Step.D())
	return Idle(s) >= int64(float64(interval.Microseconds())*c.Trigger)
}

// Idle — простой шага, мкс: больший из PSI full io и memory. Одна мера для случаев и окна `at`.
func Idle(s Step) int64 { return max(s.IOFullUS, s.MemFullUS) }

// AwaitMS — среднее ожидание одной операции устройства, мс.
func AwaitMS(ms, operations int64) int64 {
	if operations == 0 {
		return 0
	}
	return ms / operations
}

// UnitOwner — хозяин службы или контейнера name из [io.owners]: точное имя, иначе самый длинный подходящий образец с «*».
func UnitOwner(owners map[string]string, name string) string {
	if owner := owners[name]; owner != "" {
		return owner
	}
	best := ""
	for pattern := range owners {
		if !strings.Contains(pattern, "*") {
			continue
		}
		ok, _ := path.Match(pattern, name) //nolint:ignored-error // единственная ошибка Match — ErrBadPattern, образцы проверены в Validate
		if ok && (len(pattern) > len(best) || len(pattern) == len(best) && pattern < best) {
			best = pattern
		}
	}
	return owners[best]
}
