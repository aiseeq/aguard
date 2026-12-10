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
	"github.com/aiseeq/aguard/internal/guide"
	"github.com/aiseeq/aguard/internal/linesock"
	"github.com/aiseeq/aguard/internal/restart"
)

func (a *app) restartCmd(args []string) error {
	cmd, rest := sub(args)
	if cmd != "ask" {
		usage()
	}
	fl := flag.NewFlagSet("restart ask", flag.ContinueOnError)
	pid := fl.Int("pid", 0, "процесс claude")
	name := fl.String("name", "", "имя сессии, если реестр его не знает")
	claude := fl.String("claude", "", "другая ссылка на установленный claude: проверить решение, как при выходе новой версии")
	parse(fl, rest)
	ans := a.restartAnswer(restart.NewJudge(a.home), restart.NewRequest(*pid, *name, ""), *claude)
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

// restartServe — сокет для cl до отмены ctx. Сокет берётся из конфига на старте демона: смена пути — после
// перезапуска aguard. Сокет не открылся — остальные наблюдатели работают, cl не получит ответа и не перезапустит.
func (a *app) restartServe(ctx context.Context, j *restart.Judge) {
	cfg, err := a.config()
	if err != nil {
		a.log.Error("aguard restart: конфиг, сокет не открыт", "err", err)
		a.note("restart", activity.KindConfigSkipped, "сокет не открыт", "", 0, "")
		return
	}
	ln, err := linesock.Listen(cfg.Restart.Socket)
	if err != nil {
		a.log.Error("aguard restart: сокет не открыт", "err", err)
		a.note("restart", "socket_failed", "", "", 0, "")
		return
	}
	answer := func(req restart.Request) restart.Answer {
		ans := a.restartAnswer(j, req, "")
		if req.PauseLog && ans.Error == "" && !ans.Fresh {
			a.log.Info("cl restart pause: отправил бы письмо", "to", req.Name, "running", ans.Running, "installed", ans.Installed)
		}
		if req.PauseNotice && ans.Error == "" && !ans.Fresh {
			if alive, err := a.reg.Alive(); err != nil {
				ans.Error = "реестр для письма-паузы: " + err.Error()
			} else if cfg, err := a.config(); err != nil {
				ans.Error = "конфиг для письма-паузы: " + err.Error()
			} else if err := a.sendAlive(alive, req.Name, cfg.SendAuth, guide.Kind("queue.wake"), "Поставь работу на паузу: доведи начатое, новых фоновых задач, кроме `worker wait`, не запускай, закончи ход — будет перезапуск."); err != nil {
				ans.Error = "письмо-пауза: " + err.Error()
			} else {
				ans.PauseDelivered = true
			}
		}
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
