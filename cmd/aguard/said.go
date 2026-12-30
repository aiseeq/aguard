// Наблюдатель said: реплики пользователя в сессиях лида, админов и мастеров размечает модель (правило, решение,
// обещание или оперативное); первые три в режиме write дописываются в указатель сказанного ~/.claude/said.tsv.
// Каждый вызов модели с находками и расходом — в дневные файлы ~/.local/state/aguard/said/<день>.jsonl.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/aiseeq/aguard/internal/codexwatch"
	"github.com/aiseeq/aguard/internal/config"
	"github.com/aiseeq/aguard/internal/said"
	"github.com/aiseeq/akit/v2/oneshot"
	"github.com/aiseeq/akit/v2/sessionname"
)

// saidNames — имя событиям без строки agent-name в прочитанном куске (сессия началась до первого прохода): по реестру
// живых сессий, иначе по таблице имён cl и папке запуска. Таблица нужна только безымянным вне реестра; битая и прошлой
// нет — ошибка: по <проект>-master вместо имени из таблицы реплики легли бы чужой сессии.
func (a *app) saidNames(evs []said.Event) error {
	byID := map[string]string{}
	if infos, err := a.reg.List(); err != nil {
		a.warn("said", "реестр сессий", "err", err)
	} else {
		for i := range infos {
			byID[infos[i].SessionID] = infos[i].Name
		}
	}
	need := false
	for i := range evs {
		if ev := &evs[i]; ev.Name == "" {
			ev.Name = byID[ev.Session]
			need = need || ev.Name == ""
		}
	}
	if !need {
		return nil
	}
	table, err := a.namesTable("said")
	if err != nil {
		return err
	}
	for i := range evs {
		if ev := &evs[i]; ev.Name == "" {
			ev.Name = sessionname.For(ev.Cwd, a.home, table)
		}
	}
	return nil
}

func (a *app) saidCmd(ctx context.Context, args []string) error {
	cmd, rest := sub(args)
	if cmd == "status" { // конфиг не нужен: режим и время прохода — в состоянии; битый конфиг (22.11 14:03) — тоже отставание
		fl := flag.NewFlagSet("said status", flag.ContinueOnError)
		maxLag := fl.Duration("max", 0, "код 3, если указатель отстаёт дольше: реплика ждёт разметки или прохода не было (0 — только вывод)")
		asJSON := fl.Bool("json", false, "вывести JSON")
		parse(fl, rest)
		st, err := said.LoadState(filepath.Join(a.dir("said"), "state.json"))
		if err != nil {
			return err
		}
		return saidStatus(a.out, st.Lag(time.Now()), *maxLag, *asJSON)
	}
	cfg, err := a.config()
	if err != nil {
		return err
	}
	switch cmd {
	case "supersede":
		fl := flag.NewFlagSet("said supersede", flag.ContinueOnError)
		ref := fl.String("ref", "", "ref ошибочной записи")
		why := fl.String("why", "", "причина пометки")
		parse(fl, rest)
		entry, err := said.Supersede(cfg.Said.File, *ref, *why)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintf(a.out, "%s заменена записью %s\n", *ref, entry.Ref)
		return err
	case "tick":
		fl := flag.NewFlagSet("said tick", flag.ContinueOnError)
		dry := fl.Bool("dry-run", false, "напечатать реплики в очереди, модель не звать и ничего не писать")
		parse(fl, rest)
		return a.saidRound(ctx, &cfg, *dry)
	case "report":
		fl := flag.NewFlagSet("said report", flag.ContinueOnError)
		since := fl.Duration("since", 7*24*time.Hour, "за какой срок; цена в % недели $100 каждого поставщика отдельно")
		parse(fl, rest)
		st := said.NewStore(a.dir("said"))
		at := time.Now()
		read := func(fn func(*said.Record)) (int, error) {
			return st.Read(time.Now().Add(-*since), fn)
		}
		days, bad, rateErr, err := said.SummaryAt(read, at)
		if rateErr != nil {
			fmt.Fprintf(os.Stderr, "aguard said report: курсы подписки: %v\n", rateErr)
		}
		if err != nil {
			return err
		}
		if bad > 0 {
			a.warn("said", "битые строки журнала", "count", bad)
		}
		return said.Print(a.out, days)
	case "eval":
		fl := flag.NewFlagSet("said eval", flag.ContinueOnError)
		cases := fl.String("cases", "", "TSV файл ref, kind, scope")
		prompt := fl.String("prompt", "", "файл системного промпта вместо встроенного")
		asJSON := fl.Bool("json", false, "вывести JSON")
		parse(fl, rest)
		if *cases == "" {
			return fmt.Errorf("said eval: нужен -cases")
		}
		return a.saidEval(ctx, &cfg, *cases, *prompt, *asJSON)
	}
	usage()
	return nil
}

// saidRound — один проход: новые реплики в очередь, до Batch из очереди — модели. Состояние сохраняется после
// записи журнала: сбой записи — те же реплики размечаются снова.
func (a *app) saidRound(ctx context.Context, c *config.Config, dry bool) error {
	cfg := &c.Said
	if cfg.Mode == said.ModeOff {
		return nil
	}
	now := time.Now()
	path := filepath.Join(a.dir("said"), "state.json")
	st, err := said.LoadState(path)
	if err != nil {
		return err
	}
	evs, err := said.NewTail(a.projects).Pass(st.Tail)
	if err != nil { // ошибки отдельных файлов: остальные реплики всё равно размечаем
		a.warn("said", "часть транскриптов не прочиталась", "err", err)
	}
	if err := a.saidNames(evs); err != nil { // холодный старт с битой таблицей: проход стоит, смещения не сохранены — реплики не теряются
		return err
	}
	cfg.Collect(st, evs)
	st.Unread = ""
	if err != nil {
		st.Unread = err.Error()
	}
	if dry {
		enc := json.NewEncoder(a.out)
		for i := range st.Pending {
			if err := enc.Encode(&st.Pending[i]); err != nil {
				return fmt.Errorf("вывод: %w", err)
			}
		}
		return nil
	}
	recs, err := a.saidClassify(ctx, c, st)
	if err != nil {
		return err
	}
	store := said.NewStore(a.dir("said"))
	if err := store.Append(recs); err != nil {
		return err
	}
	if err := st.Called(store, recs, now); err != nil {
		a.warn("said", "дни вызовов не прочитаны из журнала", "err", err)
	}
	// Проход дошёл до записи: читатель said.tsv видит, что указатель живой. Время конца, не начала: до Batch вызовов
	// модели по Timeout — десятки минут, и метка начала давала бы ложное «проход стоит».
	st.Pass, st.Mode = time.Now(), cfg.Mode
	// Сначала состояние: при несохранённом Signal письмо уходило бы каждый проход.
	if err := st.Save(path); err != nil {
		return err
	}
	if ctx.Err() != nil { // демон останавливается: вызов мог быть отменён, о простое судить не по чему
		return nil
	}
	signal := st.Signal
	a.saidStall(c, st, now)
	if !st.Signal.Equal(signal) {
		if err := st.Save(path); err != nil {
			return err
		}
	}
	a.log.Debug("aguard said", "replies", len(recs), "queue", len(st.Pending))
	return store.Rotate(now, cfg.Keep.D())
}

// saidClassify — до Batch реплик из очереди — модели, находки в режиме write — в указатель. В очереди остаются
// неразмеченные: сверх Batch, с непригодным ответом модели (до Retries попыток), с несохранённой записью и все, если
// модель не ответила: тогда проход кончается и до pause модель не зовётся — лимит или сбой мощности одинаковы для
// всех реплик, попытки не тратятся. Отказ учётки по кредитам не конец прохода: та же реплика идёт следующей учётке.
func (a *app) saidClassify(ctx context.Context, c *config.Config, st *said.State) ([]said.Record, error) {
	cfg := &c.Said
	if len(st.Pending) == 0 || time.Now().Before(st.Pause) {
		return nil, nil
	}
	prior, bad, err := said.Read(cfg.File)
	if err != nil {
		return nil, err
	}
	if bad > 0 {
		a.warn("said", "битые строки указателя", "file", cfg.File, "count", bad)
	}
	var recs []said.Record
	var left []said.Pending
	down := false
	for i := range st.Pending {
		p := &st.Pending[i]
		if i >= cfg.Batch || down || ctx.Err() != nil {
			left = append(left, *p)
			continue
		}
		p.Attempts++
		rec, entries, refused, waiting := a.saidAsk(ctx, c, cfg, p, prior)
		recs = append(recs, refused...)
		if !rec.Down {
			st.Answered()
		}
		switch {
		case rec.Down && ctx.Err() != nil: // демон останавливается: вызов отменён, модель ни при чём — без паузы
			p.Attempts--
			left = append(left, *p)
			continue // в журнал не идёт: вызова модели по сути не было
		case rec.Down && waiting != "": // no model call behind the wait: nothing for the said journal
			a.warn("said", "очередь ждёт учётку", "queue", len(st.Pending), "why", waiting)
			p.Attempts--
			down, st.Pause = true, time.Now().Add(cfg.Pause.D())
			st.Waiting(time.Now(), waiting)
			left = append(left, *p)
			continue
		case rec.Down:
			a.warn("said", "модель не ответила, очередь ждёт", "queue", len(st.Pending), "err", rec.Err)
			p.Attempts--
			down, st.Pause = true, time.Now().Add(cfg.Pause.D())
			st.Down(time.Now(), rec.Err)
			left = append(left, *p)
		case rec.Err != "":
			a.warn("said", "модель не разметила реплику", "ref", rec.Ref, "attempt", p.Attempts, "err", rec.Err)
			if p.Attempts < cfg.Retries {
				left = append(left, *p)
			}
		case cfg.Mode == said.ModeWrite && len(entries) > 0:
			if err := said.Append(cfg.File, entries); err != nil { // реплика остаётся в очереди
				a.warn("said", "указатель не записан", "file", cfg.File, "err", err)
				rec.Err, rec.Items = err.Error(), nil
				left = append(left, *p)
			} else {
				rec.Written = true
				prior = append(prior, entries...)
			}
		}
		recs = append(recs, rec)
	}
	st.Pending = left
	return recs, nil
}

// saidAsk — worker выбирает учётку для реплики; подтверждённый отказ модели передаётся worker для выбора замены.
// refused — отказы перед сменой учётки: каждый вызов идёт в журнал.
type saidWorkerAccount struct {
	Name     string `json:"account"`
	Home     string `json:"codex_home"`
	Accounts []struct {
		Name   string `json:"name"`
		Reason string `json:"reason"`
	} `json:"accounts"`
	// Marked — переданный отказ worker признал отказом по кредитам; сам aguard текст отказа не разбирает.
	Marked bool `json:"marked"`
}

// saidWorkerPick applies the same bounded timeout as neighboring external calls.
func (a *app) saidWorkerPick(ctx context.Context, duration time.Duration, outName, why string) (saidWorkerAccount, string, error) {
	var picked saidWorkerAccount
	if ctx.Err() != nil {
		return picked, "", ctx.Err()
	}
	worker := a.saidWorker
	if worker == "" {
		worker = "worker"
	}
	args := []string{"account", "pick", "--json"}
	args = append(args, "--for", duration.String())
	if outName != "" {
		args = append(args, "--out", outName, "--why", why)
	}
	callCtx, cancel := context.WithTimeout(ctx, codexReadTimeout)
	defer cancel()
	cmd := exec.CommandContext(callCtx, worker, args...)
	cmd.WaitDelay = queueExternalKillWait
	raw, err := cmd.Output()
	code := 0
	if err != nil && ctx.Err() == nil && errors.Is(callCtx.Err(), context.DeadlineExceeded) {
		return picked, "", fmt.Errorf("worker account pick: нет ответа за %s", codexReadTimeout)
	}
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			code = exitErr.ExitCode()
		} else {
			return picked, "", fmt.Errorf("worker account pick: %w", err)
		}
	}
	if code != 0 && code != 1 {
		var stderr []byte
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			stderr = exitErr.Stderr
		}
		detail := strings.TrimSpace(strings.Join([]string{strings.TrimSpace(string(raw)), strings.TrimSpace(string(stderr))}, "\n"))
		return picked, "", fmt.Errorf("worker account pick завершился с кодом %d: %s", code, detail)
	}
	if err := json.Unmarshal(raw, &picked); err != nil {
		return picked, "", fmt.Errorf("worker account pick: битый JSON: %w", err)
	}
	if code == 1 {
		var reasons []string
		for _, acc := range picked.Accounts {
			if acc.Reason != "" {
				reasons = append(reasons, acc.Name+": "+acc.Reason)
			}
		}
		return picked, "нет учётки OpenAI с лимитом: " + strings.Join(reasons, "; "), nil
	}
	if picked.Name == "" || picked.Home == "" {
		return picked, "", fmt.Errorf("worker account pick: JSON без account или codex_home")
	}
	return picked, "", nil
}

// Потолок said оставляет остаток окна бойцам: разметка не должна доводить подписку до 100%; это лимит расхода said.
func (a *app) saidCeiling(c *config.Config, acc saidWorkerAccount, now time.Time) string {
	if !c.Said.OnCodex() || acc.Name == "" {
		return ""
	}
	m, err := codexwatch.LoadState(filepath.Join(a.dir("codex"), acc.Name+".json"))
	if err != nil {
		a.warn("said", "замер выбранной учётки не прочитан", "account", acc.Name, "err", err)
		return ""
	}
	if len(m.Samples) == 0 || m.ResetsAt.IsZero() || !m.ResetsAt.After(now) {
		return ""
	}
	used := m.Samples[len(m.Samples)-1].Used
	if used >= c.Said.Ceiling {
		return fmt.Sprintf("потолок said: %s used %g ≥ %g", acc.Name, used, c.Said.Ceiling)
	}
	return ""
}

func (a *app) saidAsk(ctx context.Context, c *config.Config, cfg *said.Config, p *said.Pending,
	prior []said.Entry) (said.Record, []said.Entry, []said.Record, string) {
	return a.saidAskPrompt(ctx, c, cfg, p, prior, said.Prompt)
}

func (a *app) saidAskPrompt(ctx context.Context, c *config.Config, cfg *said.Config, p *said.Pending,
	prior []said.Entry, prompt string) (rec said.Record, entries []said.Entry, refused []said.Record, waiting string) {
	var selected saidWorkerAccount
	alreadyPicked := false
	refusedAccounts := map[string]bool{}
	for {
		if cfg.OnCodex() && !alreadyPicked {
			var stop bool
			if selected, waiting, stop = a.saidFirstPick(ctx, cfg); stop {
				return said.Record{Down: true, Err: waiting}, nil, refused, waiting
			}
		}
		alreadyPicked = false
		if why := a.saidCeiling(c, selected, time.Now()); why != "" {
			a.warn("said", "выбранная учётка достигла потолка said", "account", selected.Name, "why", why)
			return said.Record{Down: true, Err: why, Account: selected.Name}, nil, refused, why
		}
		model := cfg.OneShotPrompt(selected.Home, prompt)
		if a.saidModel != nil {
			model = a.saidModel(selected.Home, prompt)
		}
		var modelErr error
		trackedModel := func(ctx context.Context, input string) (oneshot.Result, error) {
			out, callErr := model(ctx, input)
			modelErr = callErr
			return out, callErr
		}
		rec, entries = cfg.Classify(ctx, trackedModel, p, a.home, prior, time.Now())
		rec.Account = selected.Name
		if !rec.Down || ctx.Err() != nil || !cfg.OnCodex() || modelErr == nil {
			return rec, entries, refused, ""
		}
		next, waiting, err := a.saidWorkerPick(ctx, cfg.Timeout.D(), selected.Name, modelErr.Error())
		if err != nil {
			if ctx.Err() == nil { // остановка демона — не сбой worker
				a.warn("said", "worker не разобрал отказ модели, учётка прежняя", "account", selected.Name, "err", err)
			}
			return rec, entries, refused, ""
		}
		if !next.Marked {
			return rec, entries, refused, ""
		}
		a.warn("said", "учётка отказала по кредитам", "account", selected.Name, "err", rec.Err)
		refused = append(refused, rec)
		refusedAccounts[selected.Name] = true
		selected = next
		if waiting != "" || ctx.Err() != nil {
			return said.Record{Down: true, Err: waiting}, nil, refused, waiting
		}
		if refusedAccounts[selected.Name] {
			waiting = fmt.Sprintf("worker вернул уже отказавшую учётку %s", selected.Name)
			return said.Record{Down: true, Err: waiting, Account: selected.Name}, nil, refused, waiting
		}
		if why := a.saidCeiling(c, selected, time.Now()); why != "" {
			return said.Record{Down: true, Err: why, Account: selected.Name}, nil, refused, why
		}
		alreadyPicked = true
	}
}

// saidFirstPick — учётка для первого вызова модели; stop — ждать: worker не выбрал учётку (причина в waiting) или
// демон останавливается.
func (a *app) saidFirstPick(ctx context.Context, cfg *said.Config) (selected saidWorkerAccount, waiting string, stop bool) {
	selected, waiting, err := a.saidWorkerPick(ctx, cfg.Timeout.D(), "", "")
	if err != nil {
		waiting = err.Error()
		if ctx.Err() == nil { // остановка демона — не сбой worker
			a.warn("said", "worker не выбрал учётку, очередь ждёт", "err", err)
		}
	}
	return selected, waiting, waiting != "" || ctx.Err() != nil
}

// saidStatus — отставание указателя сказанного для читателя said.tsv (Сон перед сверкой решений): реплики пользователя,
// ещё не размеченные моделью, в файле не видны. Код 3 — отставание больше max (случай 22–23.11: учётки модели без
// лимита 12 ч, ночь Сна прошла по неполному said.tsv, тикет said-observer-gap-1122).
func saidStatus(w io.Writer, lag said.Lag, maxLag time.Duration, asJSON bool) error {
	why := lag.Stale(maxLag)
	if asJSON {
		out := struct {
			said.Lag
			Stale []string `json:"stale,omitempty"`
		}{lag, why}
		if err := json.NewEncoder(w).Encode(out); err != nil {
			return fmt.Errorf("said status: вывод: %w", err)
		}
	} else {
		fmt.Fprintln(w, lag.String())
		for _, s := range why {
			fmt.Fprintln(w, "отстаёт: "+s)
		}
	}
	if len(why) > 0 {
		return exitCode(3)
	}
	return nil
}

// saidStallRepeat — повтор письма о простое, пока модель не отвечает.
const saidStallRepeat = 24 * time.Hour

// saidStall — модель не отвечает дольше Stall: письмо лиду, иначе указатель сказанного молча стоит. Не ушло — повтор на
// следующем проходе. Настоящее письмо — только в режиме write, как и запись в указатель.
func (a *app) saidStall(c *config.Config, st *said.State, now time.Time) {
	if st.DownSince.IsZero() || now.Sub(st.DownSince) < c.Said.Stall.D() || now.Sub(st.Signal) < saidStallRepeat {
		return
	}
	msg := fmt.Sprintf("aguard said: модель не отвечает с %s, очередь %d, указатель %s не пополняется. %s",
		st.DownSince.Format(time.RFC3339), len(st.Pending), c.Said.File, st.Why())
	if c.Said.Mode != said.ModeWrite {
		a.log.Info("aguard said: написал бы", "session", c.Lead, "msg", msg)
		st.Signal = now
		return
	}
	alive, err := a.reg.Alive()
	if err == nil {
		err = a.sendAlive(alive, c.Lead, c.SendAuth, "said.stalled", msg)
	}
	if err != nil {
		if a.quietFailure("said", err) {
			return
		}
		a.warn("said", "письмо о простое не отправлено", "session", c.Lead, "err", err)
		return
	}
	a.log.Info("aguard said: написал", "session", c.Lead, "msg", msg)
	st.Signal = now
}
