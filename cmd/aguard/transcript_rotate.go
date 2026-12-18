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
	"github.com/aiseeq/akit/transcriptdb"
)

func (a *app) transcriptRotateCmd(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("transcript-rotate", flag.ContinueOnError)
	fs.SetOutput(a.out)
	dry := fs.Bool("dry-run", false, "один отчётный проход без изменений транскриптов")
	n := fs.Int("n", 0, "ограничить число файлов в проходе")
	fs.Usage = func() { fmt.Fprintln(a.out, "aguard transcript-rotate -dry-run [-n N]"); fs.PrintDefaults() }
	if err := fs.Parse(args); err != nil {
		return err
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
	line := transcriptRotateLine("pass", res.Summary)
	fmt.Fprintln(a.out, line)
	fmt.Fprintln(a.out, transcriptRotateLine("total", res.Total))
	a.log.Info(line)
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
	a.log.Info("aguard transcript-rotate", "pass", summaryFields(res.Summary), "total", summaryFields(res.Total), "elapsed", time.Since(started))
	if err != nil {
		a.log.Warn("aguard transcript-rotate: проход завершён с предупреждением", "err", err)
	}
	return err
}

func (a *app) runTranscriptRotate(ctx context.Context, c config.Config, limit int, dryRun bool) (transcriptrotate.Result, error) {
	db, err := transcriptdb.NewFromEnv()
	if err != nil {
		return transcriptrotate.Result{}, err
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

func transcriptRotateLine(label string, s transcriptrotate.Summary) string {
	return fmt.Sprintf("transcript-rotate %s candidates=%d checked=%d match=%d diff=%d gone=%d live=%d open=%d worker=%d rollouts=%d budget=%d changed=%d cached=%d errors=%d bytes=%d", label, s.Candidates, s.Checked, s.Match, s.Diff, s.Gone, s.Live, s.Open, s.Worker, s.Rollouts, s.Budget, s.Changed, s.Cached, s.Errors, s.Bytes)
}

func summaryFields(s transcriptrotate.Summary) map[string]any {
	return map[string]any{"candidates": s.Candidates, "checked": s.Checked, "match": s.Match, "diff": s.Diff, "gone": s.Gone, "live": s.Live, "open": s.Open, "worker": s.Worker, "budget": s.Budget, "changed": s.Changed, "cached": s.Cached, "errors": s.Errors, "bytes": s.Bytes}
}

func (a *app) transcriptRotateEvery(c *config.Config) time.Duration {
	return c.TranscriptRotate.Every.D()
}
