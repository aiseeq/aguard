package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/aiseeq/aguard/internal/codexwatch"
	"github.com/aiseeq/aguard/internal/config"
	"github.com/aiseeq/aguard/internal/transcriptrotate"
	"github.com/aiseeq/akit/v2/session"
	"github.com/aiseeq/akit/v2/transcriptdb"
)

// tlListTimeout — на один список `tl restore --list`: база собирает каждый файл сессии (64 МБ и 207 файлов — 12 с, 19.12).
const tlListTimeout = 10 * time.Minute

// tlNoSession — код tl: база ответила, сессии в ней нет. Код 4 — база не ответила или запись собрана не вся.
const tlNoSession = 2

// codexThreadTimeout — на одно чтение или удаление в базах Codex: 0,2–0,7 с на базе в 218 МБ (31.12). Занятую базу sqlite3
// ждёт до 5 с, а codex delete отказывает через 16 с.
const codexThreadTimeout = 30 * time.Second

func (a *app) transcriptRotateCmd(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("transcript-rotate", flag.ContinueOnError)
	fs.SetOutput(a.out)
	dry := fs.Bool("dry-run", false, "один отчётный проход без изменений транскриптов")
	act := fs.Bool("act", false, "с -dry-run: план режима act при любом mode в конфиге")
	n := fs.Int("n", 0, "ограничить число файлов в проходе")
	restore := fs.String("restore", "", "вернуть сессию из корзины: id сессии, путь её файла или папка корзины")
	fs.Usage = func() {
		fmt.Fprintln(a.out, "aguard transcript-rotate -dry-run [-act] [-n N]\naguard transcript-rotate -restore <id сессии или путь>\nВозвращённую сессию Codex продолжает `codex exec resume <id>`: запись в базах учётки ему не нужна.")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return fmt.Errorf("transcript-rotate: %w", err)
	}
	if *restore != "" {
		if *dry || *act || *n != 0 || fs.NArg() != 0 {
			return errors.New("transcript-rotate: -restore <id сессии или путь> — без других аргументов")
		}
		return a.transcriptRestore(ctx, *restore)
	}
	if !*dry {
		return errors.New("transcript-rotate: требуется -dry-run или -restore (-act — только с -dry-run)")
	}
	if fs.NArg() != 0 || *n < 0 {
		return errors.New("transcript-rotate: ожидается -dry-run [-n N], N не меньше нуля")
	}
	cfg, err := a.config()
	if err != nil {
		return err
	}
	if *act {
		cfg.TranscriptRotate.Mode = "act"
	}
	res, err := a.runTranscriptRotate(ctx, cfg, *n, true)
	for _, p := range res.Diffs {
		fmt.Fprintf(a.out, "transcript-rotate diff path=%q\n", p)
	}
	for _, e := range res.Errors {
		fmt.Fprintf(a.out, "transcript-rotate error %s\n", e)
	}
	fmt.Fprintln(a.out, "transcript-rotate pass", res.Summary)
	fmt.Fprintln(a.out, "transcript-rotate total", res.Total)
	for _, line := range res.Stays {
		fmt.Fprintln(a.out, "transcript-rotate stay", line)
	}
	for _, line := range res.Moves {
		fmt.Fprintln(a.out, "transcript-rotate would", line)
	}
	if line := rotateTrashLine(cfg.TranscriptRotate.Mode, &res); line != "" {
		fmt.Fprintln(a.out, "transcript-rotate", line)
	}
	if err != nil {
		a.log.Warn("aguard transcript-rotate: проход завершён с предупреждением", "err", err)
	}
	return err
}

// rotateTrashLine — в act все числа, в log только непустая корзина: сам он её не разбирает.
func rotateTrashLine(mode string, res *transcriptrotate.Result) string {
	if mode == "act" {
		return "act " + res.Act.String()
	}
	if res.Act.Trash == 0 && res.Act.Damaged == 0 {
		return ""
	}
	return fmt.Sprintf("trash entries=%d bytes=%d damaged=%d", res.Act.Trash, res.Act.TrashBytes, res.Act.Damaged)
}

func (a *app) transcriptRestore(ctx context.Context, which string) error {
	if strings.ContainsRune(which, filepath.Separator) {
		abs, err := filepath.Abs(which)
		if err != nil {
			return fmt.Errorf("transcript-rotate: %w", err)
		}
		which = abs
	}
	act := a.transcriptRotateAct("", false) // возврату базы Codex не нужны
	paths, err := act.Restore(ctx, which)
	for _, p := range paths {
		fmt.Fprintf(a.out, "transcript-rotate restored path=%q\n", p)
	}
	if err != nil {
		return fmt.Errorf("transcript-rotate: %w", err)
	}
	return nil
}

func (a *app) transcriptRotateRound(ctx context.Context, c config.Config) error {
	started := time.Now()
	res, err := a.runTranscriptRotate(ctx, c, 0, false)
	for _, p := range res.Diffs {
		a.log.Warn("aguard transcript-rotate: расхождение", "path", p)
	}
	for _, e := range res.Errors {
		a.log.Warn("aguard transcript-rotate: ошибка файла", "error", e)
	}
	a.log.Info("aguard transcript-rotate", "pass", res.Summary.String(), "total", res.Total.String(), "elapsed", time.Since(started))
	for _, line := range res.Moves {
		a.log.Info("aguard transcript-rotate: файлы", "done", line)
	}
	if line := rotateTrashLine(c.TranscriptRotate.Mode, &res); line != "" {
		a.log.Info("aguard transcript-rotate: корзина", "report", line)
	}
	if err != nil {
		a.log.Warn("aguard transcript-rotate: проход завершён с предупреждением", "err", err)
	}
	return err
}

func (a *app) runTranscriptRotate(ctx context.Context, c config.Config, limit int, dryRun bool) (transcriptrotate.Result, error) {
	db, err := transcriptdb.NewFromEnv()
	if err != nil {
		return transcriptrotate.Result{}, fmt.Errorf("transcript-rotate: %w", err)
	}
	jobs := a.workerJobsDir
	if jobs == "" {
		jobs = filepath.Join(a.home, ".local", "state", "worker")
	}
	statePath := filepath.Join(a.dir("transcript-rotate"), "state.json")
	if dryRun && c.TranscriptRotate.Mode != "act" { // One-shot dry runs are independent probes, not daemon state mutations.
		statePath = "" // In the mode act the plan depends on what the daemon has checked: the state is read, not written.
	}
	return transcriptrotate.Run(ctx, c.TranscriptRotate, transcriptrotate.Hooks{
		Database: db, Registry: a.reg, Now: a.currentTime, ProcRoot: a.procDir,
		WorkerState: jobs, CodexDirs: codexSessionDirs(c.Codex.Accounts), StatePath: statePath, Limit: limit, Act: a.transcriptRotateAct(c.Codex.Codex, dryRun),
	})
}

// codexSessionDirs — куда codex exec, запущенный мимо worker, пишет сессии каждой учётки.
func codexSessionDirs(accounts []codexwatch.Account) []string {
	dirs := make([]string, 0, len(accounts))
	for _, acc := range accounts {
		dirs = append(dirs, filepath.Join(acc.Home, "sessions"))
	}
	return dirs
}

func (a *app) transcriptRotateAct(codex string, dryRun bool) transcriptrotate.Act {
	state := filepath.Join(a.home, ".local", "state")
	return transcriptrotate.Act{
		Home: a.home, Dir: a.dir("transcript-rotate"), DryRun: dryRun,
		LoaderState:  filepath.Join(state, "akit", "tlfeed", "state.json"),
		BackupStart:  filepath.Join(state, "home-backup", "last-ok-start"),
		List:         a.storedTranscript,
		Threads:      codexThreads,
		DeleteThread: func(ctx context.Context, home, id string) error { return deleteCodexThread(ctx, codex, home, id) },
	}
}

// codexThreads — сессии из базы состояния учётки Codex. Номер в имени базы растёт с её схемой, и прежнюю codex оставляет
// рядом: берём наибольший.
func codexThreads(ctx context.Context, home string) (transcriptrotate.Threads, error) {
	var none transcriptrotate.Threads
	files, err := os.ReadDir(home)
	if err != nil {
		return none, fmt.Errorf("базы Codex: %w", err)
	}
	base, newest := "", -1
	for _, f := range files {
		number, ok := strings.CutPrefix(f.Name(), "state_")
		n, err := strconv.Atoi(strings.TrimSuffix(number, ".sqlite"))
		if ok && err == nil && n > newest {
			base, newest = filepath.Join(home, f.Name()), n
		}
	}
	if base == "" {
		return none, fmt.Errorf("в %s нет базы state_*.sqlite", home)
	}
	ctx, cancel := context.WithTimeout(ctx, codexThreadTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "sqlite3", "-readonly", "-json", "-cmd", ".timeout 5000", base, codexThreadsSQL)
	cmd.WaitDelay = queueExternalKillWait
	out, err := outputOf(cmd)
	if err != nil {
		return none, fmt.Errorf("сессии из %s: %w", base, err)
	}
	threads, err := parseCodexThreads(out)
	if err != nil {
		return none, fmt.Errorf("сессии из %s: %w", base, err)
	}
	return threads, nil
}

// codexThreadsSQL — все сессии и все связи с сессиями суб-агентов: строка со связью отличается непустым parent.
const codexThreadsSQL = `SELECT id, rollout_path AS rollout, updated_at AS updated, '' AS parent FROM threads
 UNION ALL SELECT child_thread_id, '', 0, parent_thread_id FROM thread_spawn_edges ORDER BY updated, id`

func parseCodexThreads(out []byte) (threads transcriptrotate.Threads, err error) {
	if len(bytes.TrimSpace(out)) == 0 { // без строк sqlite3 не печатает и скобок
		return threads, nil
	}
	var rows []struct {
		ID, Rollout, Parent string
		Updated             int64
	}
	if err := json.Unmarshal(out, &rows); err != nil {
		return threads, fmt.Errorf("ответ sqlite3: %w", err)
	}
	children := map[string][]string{}
	for _, r := range rows {
		switch {
		case !session.IsID(r.ID):
			return threads, fmt.Errorf("не id сессии: %+v", r)
		case r.Parent != "":
			children[r.Parent] = append(children[r.Parent], r.ID)
		case !filepath.IsAbs(r.Rollout) || r.Updated <= 0:
			return threads, fmt.Errorf("неверная строка: %+v", r)
		default:
			threads.List = append(threads.List, transcriptrotate.Thread{ID: r.ID, Rollout: r.Rollout, Updated: time.Unix(r.Updated, 0)})
		}
	}
	threads.Children = children
	return threads, nil
}

// deleteCodexThread — сессия с этим id уходит из всех баз учётки home, а вместе с ней сессии её суб-агентов и их файлы.
func deleteCodexThread(ctx context.Context, codex, home, id string) error {
	ctx, cancel := context.WithTimeout(ctx, codexThreadTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, codex, "delete", "--force", id)
	cmd.WaitDelay = queueExternalKillWait
	cmd.Env = append(os.Environ(), "CODEX_HOME="+home)
	if _, err := outputOf(cmd); err != nil {
		return fmt.Errorf("codex delete (CODEX_HOME=%s): %w", home, err)
	}
	return nil
}

// outputOf — вывод команды; в ошибке её stderr.
func outputOf(cmd *exec.Cmd) ([]byte, error) {
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("%w: %s", err, strings.TrimSpace(stderr.String()))
	}
	return out, nil
}

// storedTranscript — файлы сессии, какими их отдаёт база; любой код tl, кроме 0, — ошибка.
func (a *app) storedTranscript(ctx context.Context, path string) ([]transcriptrotate.Stored, error) {
	ctx, cancel := context.WithTimeout(ctx, tlListTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "tl", "restore", path, "--list")
	cmd.WaitDelay = queueExternalKillWait
	out, err := outputOf(cmd)
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == tlNoSession {
		return nil, fmt.Errorf("%w: %w", transcriptrotate.ErrUnlisted, err)
	}
	if err != nil {
		return nil, fmt.Errorf("tl restore %s --list: %w", path, err)
	}
	list, err := transcriptrotate.ParseStored(string(out))
	if err != nil {
		return nil, fmt.Errorf("tl restore %s --list: %w", path, err)
	}
	return list, nil
}

func (a *app) transcriptRotateEvery(c *config.Config) time.Duration {
	return c.TranscriptRotate.Every.D()
}
