// Наблюдатель restart: aguard отвечает cl в сокет, можно ли сейчас перезапустить сессию на новую версию Claude Code.
// Перезапускает cl; без ответа aguard cl не перезапускает.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"time"

	"github.com/aiseeq/aguard/internal/activity"
	"github.com/aiseeq/aguard/internal/cllog"
	"github.com/aiseeq/aguard/internal/linesock"
	"github.com/aiseeq/aguard/internal/restart"
)

func (a *app) restartCmd(args []string) error {
	cmd, rest := sub(args)
	if cmd == "wave" {
		return a.waveCmd(rest, time.Now())
	}
	if cmd != "ask" {
		usage()
	}
	fl := flag.NewFlagSet("restart ask", flag.ContinueOnError)
	pid := fl.Int("pid", 0, "процесс claude")
	name := fl.String("name", "", "имя сессии, если реестр его не знает")
	claude := fl.String("claude", "", "другая ссылка на установленный claude: проверить решение, как при выходе новой версии")
	parse(fl, rest)
	j := restart.NewJudge(a.home)
	j.Wave = a.newWave(true)
	ans := a.restartAnswer(j, restart.NewRequest(*pid, *name, ""), *claude)
	enc := json.NewEncoder(a.out)
	enc.SetIndent("", "  ")
	if err := enc.Encode(&ans); err != nil {
		return fmt.Errorf("вывод: %w", err)
	}
	return nil
}

// restartAnswer — ответ по свежему конфигу; конфиг не прочитался — ответа нет, cl не перезапустит. claude — замена
// ссылки на установленный claude для ручной проверки, пусто — из конфига.
func (a *app) restartAnswer(j *restart.Judge, req restart.Request, claude string) restart.Answer {
	cfg, err := a.config()
	if err != nil {
		return restart.Answer{V: restart.Version, Error: "конфиг aguard: " + err.Error()}
	}
	if claude != "" {
		cfg.Restart.Claude = claude
	}
	return j.Answer(&cfg.Restart, &cfg.Compact, req, time.Now())
}

// restartLetter — письмо cl своей сессии (письмо-пауза): обычной доставкой, с учётом тишины.
func (a *app) restartLetter(req restart.Request) restart.Answer {
	ans := restart.Answer{V: restart.Version}
	cfg, err := a.config()
	if err != nil {
		ans.Error = "конфиг aguard: " + err.Error()
		return ans
	}
	alive, err := a.reg.Alive()
	if err == nil {
		err = a.sendAlive(alive, req.Name, cfg.SendAuth, "cl.pause", req.Letter)
	}
	if err != nil {
		ans.Error = "письмо: " + err.Error()
		return ans
	}
	ans.LetterSent = true
	return ans
}

// restartServe — сокет для cl до отмены ctx. Сокет берётся из конфига на старте демона: смена пути — после
// перезапуска aguard. Сокет не открылся — остальные наблюдатели работают, cl не получит ответа и не перезапустит.
func (a *app) restartServe(ctx context.Context, j *restart.Judge) {
	cfg, err := a.config()
	if err != nil {
		a.log.Error("aguard restart: конфиг, сокет не открыт", "err", err)
		a.note("restart", activity.KindConfigSkipped, "сокет не открыт", "", 0, "")
		return
	}
	// Журнал cl целиком — до открытия сокета: на первом вопросе он не уложился бы в срок ответа cl (2 с).
	if _, err := a.clJournal().Lifts(cllog.Path(a.home), time.Now()); err != nil {
		a.log.Warn("aguard restart: волна: журнал cl", "err", err)
	}
	ln, err := linesock.Listen(cfg.Restart.Socket)
	if err != nil {
		a.log.Error("aguard restart: сокет не открыт", "err", err)
		a.note("restart", "socket_failed", "", "", 0, "")
		return
	}
	answer := func(req restart.Request) restart.Answer {
		if req.Letter != "" {
			return a.restartLetter(req)
		}
		if req.WaveClear != "" {
			ans := restart.Answer{V: restart.Version}
			if err := j.ClearWave(req.WaveClear, time.Now()); err != nil {
				ans.Error = err.Error()
			}
			return ans
		}
		ans := a.restartAnswer(j, req, "")
		a.note("restart", activity.KindPass, "", "", 0, "")
		switch {
		case ans.Error != "":
			a.note("restart", activity.KindPassFailed, "", "", 0, "")
		case ans.Restart:
			a.note("restart", "can_restart", ans.Name, "", 0, "") // в mode log cl только пишет «перезапустил бы»
		}
		return ans
	}
	if err := restart.Serve(ctx, ln, answer, a.log); err != nil {
		a.log.Error("aguard restart: сокет", "err", err)
		a.note("restart", "socket_failed", "", "", 0, "")
	}
}
