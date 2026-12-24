// Волна перезапусков cl на новую версию Claude Code: письмо о поломке и команда aguard restart wave. Решает волну
// restart.Wave.
package main

import (
	"cmp"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"time"

	"github.com/aiseeq/aguard/internal/cllog"
	"github.com/aiseeq/aguard/internal/config"
	"github.com/aiseeq/aguard/internal/linesock"
	"github.com/aiseeq/aguard/internal/night"
	"github.com/aiseeq/aguard/internal/restart"
)

// waveMaster — хозяин cl и aguard: исправление за ним.
const waveMaster = "aguard-master"

func (a *app) wavePath() string { return filepath.Join(a.dir("restart"), "wave.json") }

// clJournal — один разбор журнала cl на весь процесс. Демон заводит его в run до запуска наблюдателей.
func (a *app) clJournal() *cllog.Log {
	if a.clLog == nil {
		a.clLog = &cllog.Log{}
	}
	return a.clLog
}

func (a *app) newWave(readOnly bool) *restart.Wave {
	lg := a.log
	if lg == nil {
		lg = slog.New(slog.DiscardHandler)
	}
	return restart.NewWave(a.wavePath(), cllog.Path(a.home), a.clJournal(), lg, readOnly)
}

// waveLetter — письмо о сломанном подъёме лиду и мастеру aguard: одно каждому на поломку, недошедшее — в следующий
// проход.
func (a *app) waveLetter(cfg *config.Config, now time.Time) error {
	wave, err := restart.ReadWave(a.wavePath())
	if err != nil {
		return err
	}
	b := wave.Broken
	if b == nil {
		return nil
	}
	path := filepath.Join(a.dir("restart"), "wave-letters.json")
	if a.waveSent == nil {
		if a.waveSent, err = loadNightState(path); err != nil {
			return fmt.Errorf("письмо о волне: %w", err)
		}
	}
	key := fmt.Sprintf("wave:%s:%s:%s", wave.Version, b.Name, b.Lift.Format(time.RFC3339))
	text := fmt.Sprintf("Подъём на Claude Code %s сломан: сессия %s (%s) в %s — %s", wave.Version, b.Name, b.Session, b.Lift.Format("15:04:05"), b.Line)
	if b.Name == "пустая проба" {
		text = wave.Text()
	}
	signal := night.Signal{Key: key, Text: fmt.Sprintf("%s. Перезапуски и письма-паузы остановлены. Снять: %s", text, restart.WaveClearHint)}
	alive, regErr := a.reg.Alive()
	before := len(a.waveSent[key].Channels)
	sent, failures := dispatchNight(nightState{key: a.waveSent[key]}, []night.Signal{signal}, nightAddressees([]string{cfg.Lead}, []string{waveMaster}), now,
		func(to, msg, _ string) error {
			if regErr != nil {
				return fmt.Errorf("реестр сессий: %w", regErr)
			}
			return a.sendAlive(alive, to, cfg.SendAuth, "restart.wave", msg)
		})
	for _, f := range failures {
		if !a.quietFailure("restart", f.Err) {
			a.log.Warn("aguard restart: письмо о волне", "to", f.Channel, "err", f.Err)
		}
	}
	a.waveSent = sent
	if len(sent[key].Channels) == before {
		return nil
	}
	return saveNightState(path, sent)
}

// waveCmd — aguard restart wave [-clear [-why «что исправлено»]]: состояние волны; -clear просит демон снять остановку.
func (a *app) waveCmd(args []string, now time.Time) error {
	fl := flag.NewFlagSet("restart wave", flag.ContinueOnError)
	clearStop := fl.Bool("clear", false, "снять остановку: исправление установлено")
	why := fl.String("why", "", "что исправлено")
	parse(fl, args)
	if *clearStop {
		reason := cmp.Or(strings.TrimSpace(*why), "причина не указана") // пустой WaveClear служба читает как обычный вопрос
		cfg, err := a.config()
		if err != nil {
			return err
		}
		var ans restart.Answer
		err = linesock.Ask(cfg.Restart.Socket, linesock.Timeout, restart.Request{V: restart.Version, WaveClear: reason}, &ans)
		if errors.Is(err, linesock.ErrNoServer) {
			return fmt.Errorf("служба aguard не запущена, остановка не снята: %w", err)
		}
		if err != nil {
			return fmt.Errorf("остановка не снята: %w", err)
		}
		if ans.Error != "" {
			return errors.New("остановка не снята: " + ans.Error)
		}
	}
	s, err := restart.ReadWave(a.wavePath())
	if err != nil {
		return err
	}
	printWave(a, s, now)
	return nil
}

func printWave(a *app, s restart.WaveState, now time.Time) {
	stamp := func(t time.Time) string { return t.In(now.Location()).Format("02.01 15:04:05") }
	if c := s.Cleared; c != nil {
		fmt.Fprintf(a.out, "остановка снята %s: %s\n", stamp(c.At), c.Why)
	}
	switch {
	case s.Broken != nil: // причина ниже; статус пробы мог остаться от прерванной
	case s.DryStatus == "running":
		fmt.Fprintln(a.out, "пустая проба идёт")
	case s.DryStatus == "passed", s.DryStatus == "" && s.DryPassed:
		fmt.Fprintln(a.out, "пустая проба прошла")
	case s.DryStatus == "unavailable":
		fmt.Fprintln(a.out, "пустая проба недоступна; используется живая проба")
	}
	switch p := s.Probe; {
	case s.Version == "":
		fmt.Fprintln(a.out, "подъёмов на новую версию ещё не было")
	case s.Broken != nil:
		if s.Broken.Name == "пустая проба" {
			fmt.Fprintf(a.out, "%s; перезапуски и письма-паузы остановлены\nснять: %s\n", s.Text(), restart.WaveClearHint)
		} else {
			fmt.Fprintf(a.out, "%s\nсессия %s, перезапуск %s; перезапуски и письма-паузы остановлены\nснять: %s\n",
				s.Text(), s.Broken.Session, stamp(s.Broken.Lift), restart.WaveClearHint)
		}
	case p == nil:
		fmt.Fprintf(a.out, "%s: удачного подъёма ещё не было, первой перезапустится одна сессия\n", s.Version)
	case !p.Passed:
		fmt.Fprintf(a.out, "%s: первый подъём проверяется: %s с %s\n", s.Version, p.Name, stamp(p.At))
	default:
		fmt.Fprintf(a.out, "%s: первый подъём удался: %s, %s\n", s.Version, p.Name, stamp(p.At))
	}
}
