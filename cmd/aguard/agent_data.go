package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/aiseeq/aguard/internal/agentdata"
	"github.com/aiseeq/aguard/internal/config"
	"github.com/aiseeq/aguard/internal/daily"
	"github.com/aiseeq/aguard/internal/prune"
	"github.com/aiseeq/aguard/internal/record"
	"github.com/aiseeq/aguard/internal/yield"
)

func (a *app) agentDataRound(ctx context.Context, cfg *config.Config) error {
	c := cfg.AgentData
	c.Remove = cfg.Remove.Engine()
	now := time.Now()
	if !prune.InWindow(c.Window, now) {
		return nil
	}
	day := prune.WindowKey(c.Window, now)
	state := filepath.Join(a.dir("agent-data"), "last-window")
	if done, err := claudeTmpWindowDone(state, day); err != nil || done {
		return err
	}
	yielder := yield.New(procRoot, func(err error) { a.warn("agent-data", "замер занятости", "err", err) })
	endClock, err := time.ParseInLocation("15:04", c.Window[6:], time.Local)
	if err != nil {
		return fmt.Errorf("agent-data window: %w", err)
	}
	dayStart, err := time.ParseInLocation("2006-01-02", day, time.Local)
	if err != nil {
		return fmt.Errorf("agent-data window date: %w", err)
	}
	deadline := time.Date(dayStart.Year(), dayStart.Month(), dayStart.Day(), endClock.Hour(), endClock.Minute(), 0, 0, time.Local)
	if !deadline.After(now) {
		deadline = deadline.AddDate(0, 0, 1)
	}
	passCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	restoreIdle, idleErr := prune.SetThreadIdle()
	if idleErr != nil {
		a.warn("agent-data", "низкий приоритет IO", "err", idleErr)
	} else {
		defer func() {
			if err := restoreIdle(); err != nil {
				a.warn("agent-data", "восстановление приоритета IO", "err", err)
			}
		}()
	}
	r := agentdata.Run(passCtx, c, agentdata.Hooks{
		Now:   time.Now,
		Yield: func(ctx context.Context) error { return yielder.WaitSafe(ctx) },
		References: func(ctx context.Context) (map[string]bool, error) {
			return prune.OpenTicketAgentDataReferences(ctx, c.Home, func(ctx context.Context) error { return yielder.WaitSafe(ctx) })
		},
	})
	if err := a.writeAgentDataSummary(day, c.Mode, r); err != nil {
		return err
	}
	for _, item := range r.Items {
		verb := "удалил бы"
		if item.Removed {
			verb = "удалил"
		}
		a.log.Info("aguard agent-data: "+verb, "path", item.Path, "term", item.Term, "reason", item.Reason)
	}
	for _, path := range r.TrashRemoved {
		verb := "удалил бы"
		if c.Mode == agentdata.ModeAct {
			verb = "удалил"
		}
		a.log.Info("aguard agent-data: корзина, "+verb, "path", path)
	}
	for _, skipped := range r.TrashSkipped {
		a.log.Info("aguard agent-data: пропущена папка корзины с некорректным именем", "path", skipped.Path, "reason", skipped.Reason)
	}
	for _, entryErr := range r.EntryErrors {
		a.log.Warn("aguard agent-data: ошибка записи", "path", entryErr.Path, "err", entryErr.Reason)
	}
	if r.Err != nil {
		return r.Err
	}
	if err := record.WriteFileAtomic(state, []byte(day), 0o600); err != nil {
		return fmt.Errorf("agent-data window state: %w", err)
	}
	a.log.Info("aguard agent-data: сводка", "path", filepath.Join(a.dir("agent-data"), day+".txt"), "items", len(r.Items), "mode", c.Mode, "removed_files", r.Removal.Files, "removed_bytes", r.Removal.Bytes, "batches", r.Removal.Batches, "waits", r.Removal.Waits, "waited", r.Removal.Waited, "wait_limit", r.Removal.WaitLimit, "pressure_read_errors", r.Removal.PressureReadErrors)
	return nil
}

func (a *app) writeAgentDataSummary(day, mode string, r agentdata.Report) error {
	var b strings.Builder
	for _, item := range r.Items {
		verb := "удалил бы"
		if item.Removed {
			verb = "удалил"
		}
		fmt.Fprintf(&b, "%s\t%s\t%s\t%s\n", verb, item.Path, item.Term, item.Reason)
	}
	for _, path := range r.TrashRemoved {
		verb := "удалил бы"
		if mode == agentdata.ModeAct {
			verb = "удалил"
		}
		fmt.Fprintf(&b, "%s\t%s\tкорзина старше срока\n", verb, path)
	}
	for _, skipped := range r.TrashSkipped {
		fmt.Fprintf(&b, "пропущено\t%s\t%s\n", skipped.Path, skipped.Reason)
	}
	for _, entryErr := range r.EntryErrors {
		fmt.Fprintf(&b, "ошибка\t%s\t%s\n", entryErr.Path, entryErr.Reason)
	}
	if r.Err != nil {
		fmt.Fprintf(&b, "ошибка\t%s\n", r.Err)
	}
	path := filepath.Join(a.dir("agent-data"), day+".txt")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("create agent-data summary directory: %w", err)
	}
	if err := daily.Prune(filepath.Dir(path), ".txt", time.Now(), activityKeep); err != nil {
		return err
	}
	old, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("read agent-data summary %s: %w", path, err)
	}
	content := b.String()
	if len(old) > 0 && content != "" {
		if old[len(old)-1] != '\n' {
			old = append(old, '\n')
		}
		old = append(old, '\n')
		old = append(old, content...)
	} else if len(old) == 0 {
		old = []byte(content)
	}
	if err := record.WriteFileAtomic(path, old, 0o600); err != nil {
		return fmt.Errorf("write agent-data summary %s: %w", path, err)
	}
	return nil
}
