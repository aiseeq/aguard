// Package selinux разбирает отказы SELinux из журнала аудита, находит команду агента, из-за которой они идут,
// и останавливает её вместе с потомками.
package selinux

import (
	"fmt"
	"time"

	"github.com/aiseeq/aguard/internal/policy"
)

// Режимы наблюдателя.
const (
	ModeAct   = "act"   // остановка команды и бойца, письма
	ModeAlert = "alert" // только письма
	ModeLog   = "log"   // только журнал
	ModeOff   = "off"
)

// Config — раздел [selinux].
type Config struct {
	Mode           string          `toml:"mode"`
	Window         policy.Duration `toml:"window"`          // столько от первого отказа копится число для письма; остановка его не ждёт
	Gap            policy.Duration `toml:"gap"`             // тишина, после которой серия закрыта, и новый отказ — новая серия
	Stale          policy.Duration `toml:"stale"`           // отказ старше только записывается
	FighterDenials int             `toml:"fighter_denials"` // отказов в одной серии, после которых боец снимается целиком
	FighterRepeat  policy.Duration `toml:"fighter_repeat"`  // новая команда с отказом не позже этого после остановки прежней — повтор
	Lead           string          `toml:"-"`
	SendAuth       bool            `toml:"-"`
}

// Default — умолчания. FighterDenials: в семи одиночных случаях 08–22.12.2026 отказов было один-два, в лавине
// k.test 22.12 — 134 за первые 50 мс и 2006 за 16 с.
func Default() Config {
	return Config{
		Mode: ModeAct, Window: policy.Duration(3 * time.Second), Gap: policy.Duration(time.Hour),
		Stale: policy.Duration(10 * time.Minute), FighterDenials: 20, FighterRepeat: policy.Duration(time.Hour),
	}
}

func (c *Config) Validate() error {
	switch c.Mode {
	case ModeAct, ModeAlert, ModeLog, ModeOff:
	default:
		return fmt.Errorf("mode = %q: ожидается act, alert, log или off", c.Mode)
	}
	if c.Window.D() <= 0 || c.Gap.D() <= 0 || c.Stale.D() <= 0 || c.FighterRepeat.D() <= 0 {
		return fmt.Errorf("window, gap, stale и fighter_repeat должны быть положительными")
	}
	if c.FighterDenials < 3 {
		return fmt.Errorf("fighter_denials = %d: нужно не меньше 3, одиночный случай даёт до двух отказов", c.FighterDenials)
	}
	return nil
}
