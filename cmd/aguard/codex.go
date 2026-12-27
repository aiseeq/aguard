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
	"syscall"
	"time"

	"github.com/aiseeq/aguard/internal/bgtask"
	"github.com/aiseeq/aguard/internal/codexwatch"
	"github.com/aiseeq/aguard/internal/guide"
	"github.com/aiseeq/akit/v2/codexlimit"
)

// codexReadTimeout — срок одного вызова app-server: отвечает меньше чем за 8 с (замер 02.11), как в dreamstats.
// Переменная — тест зависшего consume укорачивает её, чтобы проверить срок без 20 с ожидания.
var codexReadTimeout = 20 * time.Second

// codexReader — один замер лимита учётки с CODEX_HOME=home через app-server по пути codex.
type codexReader func(ctx context.Context, codex, home string, now time.Time) (codexwatch.Reading, error)

// codexConsumer — досрочный сброс окна учётки (account/rateLimitResetCredit/consume) с ключом идемпотентности; ответ — outcome.
type codexConsumer func(ctx context.Context, codex, home, key string) (string, error)

// codexApprovals — «да» пользователя на окно с плановым сбросом resetsAt из файла одобрений; "" — нет.
type codexApprovals func(ctx context.Context, path string, resetsAt time.Time) (string, error)

// codexNoter — строка в тикет ~/git через tk.
type codexNoter func(ctx context.Context, tk, root, ticket, text string) error

var errCodexTicketTracked = errors.New("codex ticket file is tracked by git")

// appServer — `codex app-server` учётки home: без CODEX_HOME codex взял бы ~/.codex, чужой лимит и чужой кредит.
func appServer(ctx context.Context, codex, home string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, codex, "app-server")
	cmd.WaitDelay = queueExternalKillWait
	cmd.Env = append(os.Environ(), "CODEX_HOME="+home)
	return cmd
}

// readCodex — замер через `codex app-server` (akit/codexlimit, общий с dreamstats).
func readCodex(ctx context.Context, codex, home string, now time.Time) (codexwatch.Reading, error) {
	ctx, cancel := context.WithTimeout(ctx, codexReadTimeout)
	defer cancel()
	l, err := codexlimit.Read(ctx, appServer(ctx, codex, home))
	if err != nil {
		return codexwatch.Reading{}, fmt.Errorf("%s app-server (CODEX_HOME=%s): %w", codex, home, err)
	}
	return codexwatch.Reading{At: now, Used: l.UsedPercent, ResetsAt: l.ResetsAt, Allowed: l.OrdinaryUsageAllowed,
		Available: l.Resets.Available}, nil
}

// consumeCodex — досрочный сброс через `codex app-server` (akit/codexlimit); кредит выбирает сервер.
func consumeCodex(ctx context.Context, codex, home, key string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, codexReadTimeout)
	defer cancel()
	out, err := codexlimit.Consume(ctx, appServer(ctx, codex, home), key, "")
	if err != nil {
		return "", fmt.Errorf("%s app-server consume (CODEX_HOME=%s): %w", codex, home, err)
	}
	return string(out), nil
}

// noteTicket — `tk note` только для файла тикета вне индекса git.
func noteTicket(ctx context.Context, tk, root, ticket, text string) error {
	ctx, cancel := context.WithTimeout(ctx, codexReadTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, tk, "ls", "--all", "--slug", ticket, "--json")
	cmd.WaitDelay = queueExternalKillWait
	cmd.Dir = root
	out, err := cmd.Output()
	if err != nil {
		return fmt.Errorf("tk ls %s: %w", ticket, err)
	}
	var rows []struct {
		Slug string `json:"slug"`
		Path string `json:"path"` // от папки проекта
	}
	if err := json.Unmarshal(out, &rows); err != nil {
		return fmt.Errorf("tk ls %s: %w", ticket, err)
	}
	path := ""
	for _, row := range rows {
		if row.Slug == ticket {
			path = row.Path
			break
		}
	}
	if path == "" {
		return fmt.Errorf("tk ls %s: ticket path not found", ticket)
	}
	tracked, err := ticketFileTracked(ctx, root, path)
	if err != nil {
		return fmt.Errorf("git tracking check for %s: %w", ticket, err)
	}
	if tracked {
		return errCodexTicketTracked
	}
	cmd = exec.CommandContext(ctx, tk, "note", ticket, text, "--by", "aguard")
	cmd.WaitDelay = queueExternalKillWait
	cmd.Dir = root
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("tk note %s: %w: %s", ticket, err, out)
	}
	return nil
}

// approvedCodex — «да» на окно: строка ближе codexlimit.ApprovalTolerance к resetsAt (akit/codexlimit, общий с dreamstats).
func approvedCodex(path string, resetsAt time.Time) (string, error) {
	ap, err := codexlimit.ReadApproved(path)
	if err != nil {
		return "", fmt.Errorf("одобрения сброса: %w", err)
	}
	src, _ := ap.For(resetsAt)
	return src, nil
}

func (a *app) codexCmd(ctx context.Context, args []string) error {
	cmd, rest := sub(args)
	cfg, err := a.config()
	if err != nil {
		if cmd == "approve" {
			fmt.Fprintf(os.Stderr, "aguard codex approve: конфиг: %v\n", err)
			return resetBadArgs
		}
		return err
	}
	if cmd == "approve" {
		return a.codexApprove(ctx, &cfg.Codex, rest)
	}
	if cmd != "tick" {
		usage()
		return nil
	}
	fl := flag.NewFlagSet("codex tick", flag.ContinueOnError)
	dry := fl.Bool("dry-run", false, "показать замер, темп, прогноз и решение, ничего не отправлять, не сохранять и не сбрасывать")
	parse(fl, rest)
	return a.codexRound(ctx, &cfg.Codex, *dry)
}

// codexApprove записывает «да» на текущее окно выбранной учётки.
func (a *app) codexApprove(ctx context.Context, cfg *codexwatch.Config, args []string) error {
	acc, said, err := codexApprovalInput(args, cfg.Accounts)
	if err != nil {
		fmt.Fprintf(os.Stderr, "aguard codex approve: %v\n", err)
		return resetBadArgs
	}
	reader := a.codexRead
	if reader == nil {
		reader = readCodex
	}
	r, err := reader(ctx, cfg.Codex, acc.Home, a.currentTime())
	if err != nil || r.ResetsAt.IsZero() {
		fmt.Fprintf(os.Stderr, "aguard codex approve: resetsAt учётки %s не получен", acc.Name)
		if err != nil {
			fmt.Fprintf(os.Stderr, ": %v", err)
		}
		fmt.Fprintln(os.Stderr)
		return resetRefused
	}
	deadline := cfg.EarlyResetDeadline(r.ResetsAt)
	if !a.currentTime().Before(deadline) {
		fmt.Fprintf(a.out, "до планового сброса меньше %s: aguard не сбросит; плановый сброс %s\n",
			bgtask.Span(cfg.MinIdle.D()), r.ResetsAt.Format(time.RFC3339))
		return resetRefused
	}
	resolve := a.codexUserRef
	if resolve == nil {
		resolve = tlUserRef
	}
	// Форма реплики (цитата «…», ссылка tl на слово пользователя в окне) — находка, а не отказ: слово
	// пользователя на эту проверку косвенное (ответ «в» на карточку 94, 14.12, walls-indirect-1214).
	// Демон при сбросе проверяет строку ещё раз и без реплики сброс не выполнит.
	if err := checkCodexApproval(ctx, resolve, said, r.ResetsAt, a.currentTime()); err != nil {
		fmt.Fprintf(a.out, "aguard codex approve: предупреждение: %v — демон при сбросе проверит строку ещё раз и без реплики пользователя сброс не выполнит\n", err)
	}
	line := r.ResetsAt.Format(time.RFC3339) + "\t" + said
	duplicate, err := a.appendCodexApproval(acc.Approvals, line, r.ResetsAt, said)
	if duplicate && err == nil {
		fmt.Fprintf(os.Stderr, "aguard codex approve: одобрение окна %s уже есть\n", r.ResetsAt.Format(time.RFC3339))
		return resetRefused
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "aguard codex approve: запись одобрения: %v\n", err)
		return resetBadArgs
	}
	fmt.Fprintln(a.out, line)
	fmt.Fprintf(a.out, "aguard может выполнить сброс при 100%% до %s\n", deadline.Format(time.RFC3339))
	if cfg.Mode != codexwatch.ModeAlert {
		fmt.Fprintf(a.out, "режим %s: aguard сброс не выполнит\n", cfg.Mode)
	}
	return nil
}

func codexApprovalInput(args []string, accounts []codexwatch.Account) (*codexwatch.Account, string, error) {
	fl := flag.NewFlagSet("codex approve", flag.ContinueOnError)
	account := fl.String("account", "", "учётка Codex: work или personal")
	said := fl.String("said", "", "реплика пользователя с датой и tl")
	parse(fl, args)
	if fl.NArg() > 0 || *account == "" || strings.TrimSpace(*said) == "" || strings.ContainsAny(*said, "\r\n\t") {
		return nil, "", errors.New("нужны --account work|personal и --said <реплика одним рядом>")
	}
	var acc *codexwatch.Account
	for i := range accounts {
		if accounts[i].Name == *account {
			acc = &accounts[i]
			break
		}
	}
	if acc == nil {
		return nil, "", fmt.Errorf("неизвестная учётка %q", *account)
	}
	return acc, *said, nil
}

func (a *app) appendCodexApproval(path, line string, resetsAt time.Time, source string) (duplicate bool, retErr error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return false, fmt.Errorf("каталог одобрений: %w", err)
	}
	lock, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return false, fmt.Errorf("файл блокировки одобрений: %w", err)
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return false, errors.Join(fmt.Errorf("блокировка одобрений: %w", err), lock.Close())
	}
	defer func() {
		retErr = errors.Join(retErr, syscall.Flock(int(lock.Fd()), syscall.LOCK_UN), lock.Close())
	}()
	return a.appendCodexApprovalLocked(path, line, resetsAt, source)
}

func (a *app) appendCodexApprovalLocked(path, line string, resetsAt time.Time, source string) (bool, error) {
	approvals, err := codexlimit.ReadApproved(path)
	if err != nil {
		return false, fmt.Errorf("файл одобрений: %w", err)
	}
	if _, ok := approvals.For(resetsAt); ok {
		return true, nil
	}
	contents, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, fmt.Errorf("файл одобрений: %w", err)
	}
	flags := os.O_CREATE | os.O_WRONLY | os.O_APPEND
	open := a.codexApprovalOpen
	if open == nil {
		open = os.OpenFile
	}
	f, err := open(path, flags, 0o600)
	if err != nil {
		return false, fmt.Errorf("файл одобрений: %w", err)
	}
	var payload []byte
	if len(contents) > 0 && contents[len(contents)-1] != '\n' {
		payload = append(payload, '\n')
	}
	payload = append(payload, line...)
	payload = append(payload, '\n')
	write := a.codexApprovalWrite
	if write == nil {
		write = (*os.File).Write
	}
	n, writeErr := write(f, payload)
	if writeErr == nil && n != len(payload) {
		writeErr = io.ErrShortWrite
	}
	if writeErr != nil {
		writeErr = errors.Join(writeErr, f.Truncate(int64(len(contents))))
	}
	closeErr := f.Close()
	if err := errors.Join(writeErr, closeErr); err != nil {
		return false, err
	}
	verified, err := codexlimit.ReadApproved(path)
	if err != nil {
		return false, fmt.Errorf("проверка одобрения: %w", err)
	}
	if src, ok := verified.For(resetsAt); !ok || src != source {
		return false, errors.New("записанное одобрение не найдено при проверке")
	}
	return false, nil
}

// codexLock — исключительная блокировка прохода: ручной `codex tick` и демон не вызывают consume вдвоём (противник
// взвода 02.11, сценарий 5). Занято — ошибка, проход пропускается.
func codexLock(path string) (release func(), err error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("блокировка codex: %w", err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		closeErr := f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, errors.Join(errors.New("проход codex уже идёт в другом процессе"), closeErr)
		}
		return nil, errors.Join(fmt.Errorf("блокировка codex: %w", err), closeErr)
	}
	return func() {
		// Одного закрытия мало: копию дескриптора мог унаследовать процесс, который сейчас запускает другая горутина.
		if err := errors.Join(syscall.Flock(int(f.Fd()), syscall.LOCK_UN), f.Close()); err != nil {
			fmt.Fprintln(os.Stderr, "aguard codex: блокировка:", err)
		}
	}, nil
}

// codexRound — проход по учёткам: замер каждой, затем по каждой решение, при взводе — consume, письма и доставка
// исходов; сбой одной не мешает другой. Шаг до следующего прохода — в a.codexStep, меньший из шагов учёток: у самых 100%
// и при неудачном consume он короче.
func (a *app) codexRound(ctx context.Context, cfg *codexwatch.Config, dry bool) error {
	a.codexStep = 0
	if cfg.Mode == codexwatch.ModeOff {
		return nil
	}
	if a.codexRead == nil || a.codexConsume == nil || a.codexApproved == nil || a.codexNote == nil {
		return errors.New("замер, сброс, одобрения или тикет codex не подключены")
	}
	if !dry {
		release, err := codexLock(filepath.Join(a.dir("codex"), "pass.lock"))
		if err != nil {
			return err
		}
		defer release()
	}
	readings, failed, errs := a.codexReadAll(ctx, cfg)
	stale := false // consume в этом проходе: замер снят до сброса, про лимит учётки он уже ничего не говорит
	for i := range readings {
		name := readings[i].Account.Name
		readings[i].Others = codexwatch.Others(readings, failed, name)
		consumed, err := a.codexAccount(ctx, cfg, readings[i], dry)
		if err != nil {
			errs = append(errs, fmt.Errorf("учётка %s: %w", name, err))
		}
		stale = stale || consumed
	}
	if !stale {
		if err := a.codexFleet(readings, failed, dry); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// codexReadAll — замер и «да» на окно каждой учётки; не вышел — имя в failed и ошибка, остальные идут дальше.
func (a *app) codexReadAll(ctx context.Context, cfg *codexwatch.Config) ([]codexwatch.Reading, []string, []error) {
	var readings []codexwatch.Reading
	var failed []string
	var errs []error
	if a.log != nil {
		ctx = codexUserRefFallbackWarningContext(ctx, func(ref string, cause error) {
			a.warn("codex", "событие найдено по файлам после ошибки базы транскриптов", "ref", ref, "err", cause)
		})
	}
	for _, acc := range cfg.Accounts {
		r, err := a.codexRead(ctx, cfg.Codex, acc.Home, time.Now())
		if err != nil {
			failed = append(failed, acc.Name)
			errs = append(errs, fmt.Errorf("замер лимита учётки %s: %w", acc.Name, err))
			continue
		}
		r.Account = acc
		if r.Armed, err = a.codexApproved(ctx, acc.Approvals, r.ResetsAt); err != nil {
			// без «да» consume не зовётся; письмо лиду — только при отказе строке (ArmRejected): её перепишет он
			what := "файл одобрений не прочитан — взвод не действует"
			switch {
			case errors.Is(err, errTLUnavailable):
				what = "поиск события по ссылке не ответил — строка «да» не проверена, взвод на этот проход не действует"
				r.ArmUnavailable = err.Error()
			case errors.Is(err, errApprovalRejected):
				what = "строка «да» на окно не держится на реплике пользователя — взвод не действует"
				r.ArmRejected = err.Error()
			}
			a.warn("codex", what, "account", acc.Name, "file", acc.Approvals, "err", err)
			r.Armed = ""
		}
		readings = append(readings, r)
	}
	return readings, failed, errs
}

// codexFleet — строка журнала «все учётки без лимита» при переходе.
func (a *app) codexFleet(readings []codexwatch.Reading, failed []string, dry bool) error {
	path := filepath.Join(a.dir("codex"), "fleet.json")
	fleet, err := codexwatch.LoadFleet(path)
	if err != nil {
		return err
	}
	msg := fleet.Apply(readings, failed)
	if dry {
		if msg != "" {
			fmt.Fprintf(a.out, "все учётки: %s\n", msg)
		}
		return nil
	}
	if msg != "" {
		a.log.Info(msg)
		a.note("codex", "all_out", "", "", 0, "")
	}
	return fleet.Save(path)
}

// codexAccount — решение по учётке, при взводе — consume, журналирование и доставка исхода в тикет; true — consume.
func (a *app) codexAccount(ctx context.Context, cfg *codexwatch.Config, r codexwatch.Reading, dry bool) (bool, error) {
	statePath := filepath.Join(a.dir("codex"), r.Account.Name+".json")
	st, err := codexwatch.LoadState(statePath)
	if err != nil {
		return false, err
	}
	f, notices, consume := st.Apply(r, cfg)
	step := st.Step(r, f, cfg)
	if dry {
		a.codexDry(r, f, &st, step, notices, consume)
		return consume, nil
	}
	a.codexShorten(step)
	a.log.Info("aguard codex: замер", "account", r.Account.Name, "used", r.Used, "allowed", r.Allowed, "credits", r.Available,
		"rate", f.Rate, "full_at", f.At, "resets_at", r.ResetsAt, "armed", r.Armed)
	// флаги и ключ — до письма и вызова: падение демона после них не повторит письмо и не заведёт другой ключ
	if err := st.Save(statePath); err != nil {
		return consume, err
	}
	if consume {
		if err := a.codexConsumeNow(ctx, cfg, &st, r, statePath); err != nil {
			a.warn("codex", "consume не вышел — повтор тем же ключом", "account", r.Account.Name, "key", st.Reset.Key, "err", err)
			a.note("codex", "consume_failed", "", r.Account.Name, 1, "")
			a.codexShorten(cfg.Fast.D()) // бойцы стоят: повтор скоро, а не через interval
		}
	}
	for _, n := range notices {
		if n.Kind != codexwatch.KindRejected {
			a.log.Info(n.Message)
			a.note("codex", codexNoteKind(n.Kind), "", r.Account.Name, 0, "")
			continue
		}
		kind := codexGuideKind()
		if err := a.codexSend(cfg, kind, n.Message); err != nil {
			if a.quietFailure("codex", err) {
				st.UnsentRejected()
				continue
			}
			a.warn("codex", "письмо не отправлено", "account", r.Account.Name, "session", cfg.Lead, "kind", n.Kind, "err", err)
			a.note("codex", "send_failed", string(n.Kind), cfg.Lead, 1, "")
			st.UnsentRejected()
			continue
		}
		sent := "sent"
		if cfg.Mode == codexwatch.ModeLog {
			sent = "would_send"
		}
		a.note("codex", sent, string(n.Kind), r.Account.Name, 1, "")
	}
	a.codexDeliver(ctx, cfg, &st)
	return consume, st.Save(statePath)
}

// codexNoteKind — вид строки учёта: прогноз 100% — «forecast», а не «warn», иначе отчёт считает его предупреждением демона.
func codexNoteKind(k codexwatch.Kind) string {
	if k == codexwatch.KindWarn {
		return "forecast"
	}
	return string(k)
}

// codexConsumeNow — consume с ключом окна; false — ответа нет, повтор на следующем проходе. mode=log — только строка.
func (a *app) codexConsumeNow(ctx context.Context, cfg *codexwatch.Config, st *codexwatch.State, r codexwatch.Reading,
	statePath string) error {
	if cfg.Mode == codexwatch.ModeLog {
		a.log.Info("aguard codex: вызвал бы consume", "account", r.Account.Name, "key", st.Reset.Key, "armed", r.Armed)
		a.note("codex", "would_consume", "", r.Account.Name, 1, "")
		return nil
	}
	st.Calling()
	if err := st.Save(statePath); err != nil {
		return fmt.Errorf("состояние до вызова не сохранено, consume отложен: %w", err)
	}
	outcome, err := a.codexConsume(ctx, cfg.Codex, r.Account.Home, st.Reset.Key)
	if err != nil {
		return fmt.Errorf("consume без ответа: %w", err)
	}
	a.log.Info("aguard codex: consume", "account", r.Account.Name, "outcome", outcome, "key", st.Reset.Key)
	a.note("codex", "consume", outcome, r.Account.Name, 1, "")
	st.Done(outcome, r)
	if err := st.Save(statePath); err != nil {
		a.warn("codex", "исход consume не сохранён — сохраню в конце прохода", "outcome", outcome, "err", err)
	}
	return nil
}

// codexDeliver — исходы взвода: запись в тикет до успеха, строка журнала — один раз, когда исход записан.
func (a *app) codexDeliver(ctx context.Context, cfg *codexwatch.Config, st *codexwatch.State) {
	for i := range st.Pending {
		d := &st.Pending[i]
		if d.Ticket {
			continue
		}
		if cfg.Mode == codexwatch.ModeLog {
			a.log.Info("aguard codex: записал бы в тикет", "ticket", cfg.Ticket, "note", d.Note)
		} else if err := a.codexNote(ctx, cfg.Tk, cfg.TicketRoot, cfg.Ticket, d.Note); err != nil {
			if errors.Is(err, errCodexTicketTracked) {
				a.log.Info("aguard codex: заметка не записана в тикет под git", "ticket", cfg.Ticket, "note", d.Note)
				a.note("codex", "ticket_note_tracked", cfg.Ticket, "", 1, "note")
			} else {
				a.warn("codex", "исход не записан в тикет", "ticket", cfg.Ticket, "err", err)
				continue
			}
		}
		d.Ticket = true
		a.log.Info(d.Message)
		a.note("codex", "outcome", "", "", 0, "")
	}
	st.Delivered()
}

func (a *app) codexDry(r codexwatch.Reading, f codexwatch.Forecast, st *codexwatch.State, step time.Duration,
	notices []codexwatch.Notice, consume bool) {
	fmt.Fprintf(a.out, "%s %s used=%.0f%% allowed=%v сбросов=%d плановый сброс %s взвод=%q\n", r.Account.Name, r.At.Local().Format("02.01 15:04"),
		r.Used, r.Allowed, r.Available, r.ResetsAt.Local().Format("02.01 15:04"), r.Armed)
	if f.At.IsZero() {
		fmt.Fprintf(a.out, "  темп %.1f %%/ч, прогноза нет; замеров окна %d; шаг %v\n", f.Rate, len(st.Samples), step)
	} else {
		fmt.Fprintf(a.out, "  темп %.1f %%/ч, 100%% около %s; замеров окна %d; шаг %v\n", f.Rate,
			f.At.Local().Format("02.01 15:04"), len(st.Samples), step)
	}
	for _, n := range notices {
		fmt.Fprintf(a.out, "  %s: %s\n", n.Kind, n.Message)
	}
	if consume {
		fmt.Fprintf(a.out, "  consume: вызвал бы с ключом %s\n", st.Reset.Key)
	}
	for _, d := range st.Pending {
		fmt.Fprintf(a.out, "  исход к записи в тикет (записан %v): %s\n", d.Ticket, d.Message)
	}
}

// codexSend — письмо об отклонённой строке «да»; mode=log — строка «написал бы».
func (a *app) codexSend(cfg *codexwatch.Config, kind guide.Kind, msg string) error {
	if cfg.Mode == codexwatch.ModeLog {
		a.log.Info("aguard codex: написал бы", "session", cfg.Lead, "msg", msg)
		return nil
	}
	alive, err := a.reg.Alive()
	if err != nil {
		return fmt.Errorf("реестр сессий: %w", err)
	}
	if err := a.sendAlive(alive, cfg.Lead, cfg.SendAuth, kind, msg); err != nil {
		return err
	}
	a.log.Info("aguard codex: написал", "session", cfg.Lead, "msg", msg)
	return nil
}

// codexShorten — шаг следующего прохода не длиннее step.
func (a *app) codexShorten(step time.Duration) {
	if a.codexStep == 0 || step < a.codexStep {
		a.codexStep = step
	}
}

// codexEvery — шаг наблюдателя codex: выбранный прошлым проходом, без него — interval.
func (a *app) codexEvery(cfg *codexwatch.Config) time.Duration {
	if a.codexStep > 0 {
		return a.codexStep
	}
	return cfg.Interval.D()
}
