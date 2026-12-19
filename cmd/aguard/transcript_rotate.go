package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"path/filepath"
	"time"

	"github.com/aiseeq/aguard/internal/config"
	"github.com/aiseeq/aguard/internal/transcriptrotate"
	"github.com/aiseeq/akit/v2/transcriptdb"
)

func (a *app) transcriptRotateCmd(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("transcript-rotate", flag.ContinueOnError)
	fs.SetOutput(a.out)
	dry := fs.Bool("dry-run", false, "один отчётный проход без изменений транскриптов")
	n := fs.Int("n", 0, "ограничить число файлов в проходе")
	fs.Usage = func() { fmt.Fprintln(a.out, "aguard transcript-rotate -dry-run [-n N]"); fs.PrintDefaults() }
	if err := fs.Parse(args); err != nil {
		return fmt.Errorf("transcript-rotate: %w", err)
	}
	if !*dry {
		return errors.New("transcript-rotate: требуется -dry-run")
	}
	if fs.NArg() != 0 || *n < 0 {
		return errors.New("transcript-rotate: ожидается -dry-run [-n N], N не меньше нуля")
	}
	cfg, err := a.config()
	if err != nil {
		return err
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
	if err != nil {
		a.log.Warn("aguard transcript-rotate: проход завершён с предупреждением", "err", err)
	}
	return err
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
	if dryRun { // One-shot dry runs are independent probes, not daemon state mutations.
		statePath = ""
	}
	return transcriptrotate.Run(ctx, c.TranscriptRotate, transcriptrotate.Hooks{
		Database: db, Registry: a.reg, Now: a.currentTime, ProcRoot: a.procDir,
		WorkerState: jobs, StatePath: statePath, Limit: limit,
	})
}

func (a *app) transcriptRotateEvery(c *config.Config) time.Duration {
	return c.TranscriptRotate.Every.D()
}
