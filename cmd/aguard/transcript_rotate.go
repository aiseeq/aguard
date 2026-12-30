package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/aiseeq/aguard/internal/codexwatch"
	"github.com/aiseeq/aguard/internal/config"
	"github.com/aiseeq/aguard/internal/transcriptrotate"
	"github.com/aiseeq/akit/v2/transcriptdb"
)

// tlListTimeout — на один список `tl restore --list`: база собирает каждый файл сессии (64 МБ и 207 файлов — 12 с, 19.12).
const tlListTimeout = 10 * time.Minute

func (a *app) transcriptRotateCmd(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("transcript-rotate", flag.ContinueOnError)
	fs.SetOutput(a.out)
	dry := fs.Bool("dry-run", false, "один отчётный проход без изменений транскриптов")
	act := fs.Bool("act", false, "с -dry-run: план режима act при любом mode в конфиге")
	n := fs.Int("n", 0, "ограничить число файлов в проходе")
	restore := fs.String("restore", "", "вернуть сессию из корзины: id сессии, путь её файла или папка корзины")
	fs.Usage = func() {
		fmt.Fprintln(a.out, "aguard transcript-rotate -dry-run [-act] [-n N]\naguard transcript-rotate -restore <id сессии или путь>")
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
	act := a.transcriptRotateAct(false)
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
		WorkerState: jobs, CodexDirs: codexSessionDirs(c.Codex.Accounts), StatePath: statePath, Limit: limit, Act: a.transcriptRotateAct(dryRun),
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

func (a *app) transcriptRotateAct(dryRun bool) transcriptrotate.Act {
	state := filepath.Join(a.home, ".local", "state")
	return transcriptrotate.Act{
		Home: a.home, Dir: a.dir("transcript-rotate"), DryRun: dryRun,
		LoaderState: filepath.Join(state, "akit", "tlfeed", "state.json"),
		BackupStart: filepath.Join(state, "home-backup", "last-ok-start"),
		List:        a.storedTranscript,
	}
}

// storedTranscript — файлы сессии, какими их отдаёт база; любой код tl, кроме 0, — ошибка.
func (a *app) storedTranscript(ctx context.Context, path string) ([]transcriptrotate.Stored, error) {
	ctx, cancel := context.WithTimeout(ctx, tlListTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "tl", "restore", path, "--list")
	cmd.WaitDelay = queueExternalKillWait
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("tl restore %s --list: %w: %s", path, err, strings.TrimSpace(stderr.String()))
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
