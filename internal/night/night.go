// Package night проверяет, что Сон, Дайджест и поднятие после окна доверия начались вовремя.
package night

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/aiseeq/aguard/internal/bgtask"
	"github.com/aiseeq/aguard/internal/cllog"
	"github.com/aiseeq/aguard/internal/policy"
)

// Config — раздел [night] конфига aguard.
type Config struct {
	Mode        string          `toml:"mode"`
	Interval    policy.Duration `toml:"interval"`
	DreamPaused string          `toml:"dream_paused"`
	// DreamPauseCheck — статус паузы за ночь {date}: dreamstats -pause-check печатает одно из четырёх слов (PauseHolds),
	// код 2 при битом файле (ParseNightPause в ~/git/dream/internal/night/night_pause.go). Разбор дат один — в dream; зовётся, только если файл есть.
	DreamPauseCheck []string        `toml:"dream_pause_check"`
	DigestBy        string          `toml:"digest_by"`
	DigestMarker    string          `toml:"digest_marker"`
	TrustWait       policy.Duration `toml:"trust_wait"`
	AlsoTo          []string        `toml:"also_to"` // кроме лида: сигнал «лид не поднялся» лиду же не поможет
	// DreamRun — команда ночи Сна; пусто — ночь не запускается.
	DreamRun   string `toml:"dream_run"`
	DreamRunBy string `toml:"dream_run_by"`
	Lead       string `toml:"-"`
	SendAuth   bool   `toml:"-"`
}

const (
	ModeOff   = bgtask.ModeOff
	ModeLog   = bgtask.ModeLog
	ModeAlert = bgtask.ModeAlert
)

// Default returns ночной сторож по умолчанию.
func Default(home string) Config {
	return Config{Mode: ModeAlert, Interval: policy.Duration(time.Minute),
		DreamPaused: filepath.Join(home, ".claude/improve/state/night-paused"), DigestBy: "07:00",
		DigestMarker: filepath.Join(home, ".local/state/digest/started"), TrustWait: policy.Duration(5 * time.Minute),
		DreamPauseCheck: []string{"~/.claude/improve/bin/dreamstats", "-improve", "~/.claude/improve", "-night", "{date}", "-pause-check"},
		AlsoTo:          []string{"git-admin"},
		DreamRun:        "~/.claude/improve/run.sh terra", DreamRunBy: "03:10"}
}

// FallbackWindow — окно после времени запуска ночи Сна, в котором разрешён запуск за местную дату.
const FallbackWindow = 3 * time.Hour

// FallbackDue — пора запускать ночь Сна за дату. Маркеры Claude и предыдущих ночей не участвуют.
func FallbackDue(now time.Time, cfg Config, facts Facts) bool {
	if cfg.DreamRun == "" || facts.DreamPaused {
		return false
	}
	end := FallbackEndAt(now, cfg)
	return !now.Before(end.Add(-FallbackWindow)) && now.Before(end)
}

// FallbackDeadline — до какого времени суток ночь Сна ещё запускается («06:10»).
func FallbackDeadline(cfg Config) string {
	return fallbackBy(cfg).Add(FallbackWindow).Format("15:04")
}

// FallbackEndAt — конец окна ночи Сна за местную дату now: позже о несостоявшемся Сне не пишем.
func FallbackEndAt(now time.Time, cfg Config) time.Time {
	t := fallbackBy(cfg)
	start := time.Date(now.Year(), now.Month(), now.Day(), t.Hour(), t.Minute(), 0, 0, now.Location())
	return start.Add(FallbackWindow)
}

func fallbackBy(cfg Config) time.Time {
	t, err := time.Parse("15:04", cfg.DreamRunBy)
	if err != nil {
		panic(fmt.Sprintf("night: время %q прошло Validate: %v", cfg.DreamRunBy, err))
	}
	return t
}

// FallbackUnit — unit ночи Сна за местную дату now.
func FallbackUnit(now time.Time) string {
	return "dream-night-" + now.Format("2006-01-02")
}

// Recipients — лид и also_to без повторов, лид первым.
func (c Config) Recipients() []string {
	out := []string{c.Lead}
	for _, to := range c.AlsoTo {
		if !slices.Contains(out, to) {
			out = append(out, to)
		}
	}
	return out
}

// Validate проверяет настройки и раскрывает домашнюю папку в путях.
func (c *Config) Validate(home string) error {
	if c.Mode != ModeOff && c.Mode != ModeLog && c.Mode != ModeAlert {
		return fmt.Errorf("night.mode = %q: off, log или alert", c.Mode)
	}
	if c.Interval.D() < 10*time.Second || c.TrustWait.D() < 0 {
		return fmt.Errorf("night.interval >= 10s, night.trust_wait >= 0")
	}
	if !validClock(c.DigestBy) {
		return fmt.Errorf("night.digest_by должно быть ЧЧ:ММ")
	}
	if !validClock(c.DreamRunBy) {
		return fmt.Errorf("night.dream_run_by должно быть ЧЧ:ММ")
	}
	if slices.Contains(c.AlsoTo, "") {
		return fmt.Errorf("night.also_to: пустое имя сессии")
	}
	c.DreamPaused = policy.ExpandHome(c.DreamPaused, home)
	if len(c.DreamPauseCheck) == 0 || !slices.Contains(c.DreamPauseCheck, "{date}") {
		return fmt.Errorf("night.dream_pause_check: команда статуса паузы с {date}")
	}
	for i := range c.DreamPauseCheck {
		c.DreamPauseCheck[i] = policy.ExpandHome(c.DreamPauseCheck[i], home)
	}
	c.DigestMarker = policy.ExpandHome(c.DigestMarker, home)
	return nil
}

func validClock(s string) bool { _, err := time.Parse("15:04", s); return err == nil }

// Facts — уже прочитанные наблюдателем данные, пригодные для чистой проверки.
type Facts struct {
	DreamPaused   bool
	DreamPausedBy string
	// DreamPauseErr — файл паузы есть, а статус за ночь не получен (битый файл, сбой команды): ночь держится, как при
	// паузе, сигнал — хозяевам Сна.
	DreamPauseErr string
	DigestText    string
	TrustEvents   []cllog.TrustEvent
}

// Signal — срабатывание с ключом дедупликации и текстом для человека; To — свои адресаты вместо Recipients.
type Signal struct {
	Key, Text string
	To        []string
}

// Check возвращает события, срок которых наступил для местной даты now.
func Check(now time.Time, cfg Config, facts Facts) []Signal {
	date := now.Format("2006-01-02")
	var out []Signal
	if facts.DreamPauseErr != "" {
		out = append(out, Signal{Key: "dream-pause:" + date, To: []string{cfg.Lead}, Text: fmt.Sprintf("Файл паузы ночи Сна %s не разобран за ночь %s: %s. "+
			"aguard держит ночь на паузе; поправь файл или удали его.",
			cfg.DreamPaused, date, facts.DreamPauseErr)})
	}
	if due(now, cfg.DigestBy) && !strings.Contains(facts.DigestText, date) {
		out = append(out, Signal{Key: "digest:" + date, Text: fmt.Sprintf("Дайджест не стартовал к %s: нет сегодняшней даты в %s. "+
			"Звено: таймер Дайджеста у %s (CronList; окно доверия, лимит, упавшая консоль). %s: запусти Дайджест по скиллу digest.",
			cfg.DigestBy, cfg.DigestMarker, cfg.Lead, cfg.Lead)})
	}
	for _, e := range facts.TrustEvents {
		if now.Sub(e.At) > 24*time.Hour || now.Sub(e.At) < cfg.TrustWait.D() || !e.Recovered.IsZero() {
			continue
		}
		key := "trust:" + e.Name + ":" + e.At.Format(time.RFC3339)
		text := fmt.Sprintf("%s стоит на окне доверия к %s с %s — подтвердить в его консоли: стрелка вниз, Enter", e.Name, e.Dir, e.At.Format("15:04"))
		if e.AccountDialog {
			text = fmt.Sprintf("%s не прошёл окно смены учётки с %s; сессия может ждать ввода в окне Claude Code — проверьте консоль cl", e.Name, e.At.Format("15:04"))
		} else if e.Confirmed {
			text = fmt.Sprintf("%s не поднялась за %s после окна доверия к %s: cl подтвердил его в %s — посмотреть её консоль", e.Name, cfg.TrustWait.D(), e.Dir, e.At.Format("15:04"))
		}
		out = append(out, Signal{Key: key, Text: text})
	}
	return out
}

// due — местное время now не раньше clock (ЧЧ:ММ, проверено Validate) того же дня.
func due(now time.Time, clock string) bool {
	t, err := time.Parse("15:04", clock)
	if err != nil {
		panic(fmt.Sprintf("night: время %q прошло Validate: %v", clock, err))
	}
	return now.Hour()*60+now.Minute() >= t.Hour()*60+t.Minute()
}

// PauseCommand — команда статуса паузы за местную дату now.
func PauseCommand(cfg Config, now time.Time) []string {
	out := slices.Clone(cfg.DreamPauseCheck)
	for i := range out {
		out[i] = strings.ReplaceAll(out[i], "{date}", now.Format("2006-01-02"))
	}
	return out
}

// PauseHolds — держит ли ночь ответ команды статуса: ночь в паузе или файл без дат (держит все ночи) — да; ночь вне
// дат или файла нет — нет; иной ответ — ошибка.
func PauseHolds(answer string) (bool, error) {
	switch s := strings.TrimSpace(answer); s {
	case "paused", "legacy":
		return true, nil
	case "outside", "absent":
		return false, nil
	default:
		return false, fmt.Errorf("неизвестный статус паузы %q", s)
	}
}
