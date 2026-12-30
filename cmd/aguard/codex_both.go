package main

import (
	"errors"
	"flag"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/aiseeq/aguard/internal/codexwatch"
	"github.com/aiseeq/aguard/internal/said"
)

func (a *app) codexBothTest(cfg *codexwatch.Config, args []string) error {
	fl := flag.NewFlagSet("codex both-test", flag.ContinueOnError)
	to := fl.String("to", cfg.Lead, "сессия для пробного письма")
	if err := fl.Parse(args); err != nil {
		return fmt.Errorf("codex both-test: %w", err)
	}
	if fl.NArg() != 0 || strings.TrimSpace(*to) == "" {
		return errors.New("aguard codex both-test [-to СЕССИЯ]")
	}
	return a.sendBoth(cfg.SendAuth, codexwatch.BothLetter{To: *to, Message: "aguard codex (проба). Расходуются обе учётки ChatGPT. Пример за 2 ч — work +1%, personal +2%. Запуски вперемешку. За час work — 4, personal — 5, одной сменой учётки этого не объяснить.\nНовые задачи worker за час — personal 5.\nСудья chooks за час — work 4 (причина не записана)."})
}

func (a *app) sendBoth(auth bool, p codexwatch.BothLetter) error {
	to, msg := p.To, p.Message
	if a.bothSend != nil {
		return a.bothSend(to, auth, msg)
	}
	alive, err := a.reg.Alive()
	if err != nil {
		return fmt.Errorf("живые сессии: %w", err)
	}
	if p.Key {
		return a.sendAlive(alive, to, auth, "codex.key", msg)
	}
	return a.sendAlive(alive, to, auth, "codex.both", msg)
}

func (a *app) queueBoth(st *codexwatch.BothState, lead string, alert bool, p codexwatch.BothLetter) {
	for _, to := range slices.Compact([]string{lead, "llmark-master"}) {
		if alert {
			p.To = to
			st.Pending = append(st.Pending, p)
		} else {
			a.log.Info("aguard codex: написал бы", "session", to, "msg", p.Message)
			a.note("codex", "would_send", p.Kind(), to, 1, "")
		}
	}
}

// saidNoCalls — доказательство, что в день без журнала said модель не звали: его состояние.
func (a *app) saidNoCalls(now time.Time) func(day time.Time) error {
	return func(day time.Time) error {
		st, err := said.LoadState(filepath.Join(a.dir("said"), "state.json"))
		if err != nil {
			return err
		}
		return st.NoCalls(day, now)
	}
}

// codexBoth выполняется под pass.lock. Сначала фиксируем случай вместе с
// письмами, затем по одному убираем получателей при подтверждении доставки.
func (a *app) codexBoth(cfg *codexwatch.Config, readings []codexwatch.Reading) error {
	path := filepath.Join(a.dir("codex"), "both.json")
	st, err := codexwatch.LoadBoth(path)
	if err != nil {
		return err
	}
	alert := cfg.Mode == codexwatch.ModeAlert && cfg.BothMode == codexwatch.ModeAlert
	now := a.currentTime()
	// Негодный замер откладывает только сравнение расхода: случай с ключом от замеров не зависит.
	due, measureErr := st.Measure(a.dir("codex"), readings, now)
	keyDue := now.Sub(st.KeyChecked) >= codexwatch.BothStep
	if due || keyDue {
		xs, err := a.bothSources.Read(a.home, a.dir("said"), now, a.saidNoCalls(now))
		if err != nil {
			a.warn("codex", "не все запуски известны, проверка расхода мимо worker отложена", "err", err)
		}
		if due {
			if msg := st.Check(now, xs, err == nil); msg != "" {
				extra, err := codexwatch.BothContext(a.home, cfg.Accounts, now)
				if err != nil {
					a.warn("codex", "письмо о двух учётках: прямые запуски посчитаны не все", "err", err)
				}
				msg += extra
				a.queueBoth(&st, cfg.Lead, alert, codexwatch.BothLetter{Message: msg})
			}
		}
		if keyDue {
			if msg := st.CheckKey(now, xs, readings, err == nil); msg != "" {
				a.queueBoth(&st, cfg.Lead, alert, codexwatch.BothLetter{Message: msg, Key: true})
			}
		}
	}
	if len(readings) == 2 || keyDue {
		if err := st.Save(path); err != nil {
			return errors.Join(measureErr, err)
		}
	}
	if !alert {
		return measureErr
	}
	for i := 0; i < len(st.Pending); {
		p := st.Pending[i]
		if err := a.sendBoth(cfg.SendAuth, p); err != nil {
			if !a.quietFailure("codex", err) {
				a.warn("codex", "письмо не отправлено", "kind", p.Kind(), "session", p.To, "err", err)
				a.note("codex", "send_failed", p.Kind(), p.To, 1, "")
			}
			i++
			continue
		}
		a.note("codex", "sent", p.Kind(), p.To, 1, "")
		st.Pending = slices.Delete(st.Pending, i, i+1)
		if err := st.Save(path); err != nil {
			return errors.Join(measureErr, err)
		}
	}
	return measureErr
}
