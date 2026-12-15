package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/aiseeq/aguard/internal/pressuredelete"
)

func (a *app) rmCmd(ctx context.Context, args []string) error {
	fl := flag.NewFlagSet("rm", flag.ContinueOnError)
	batch := fl.Int("batch", 0, "число файлов в порции (по умолчанию из конфига)")
	dirty := fl.Int64("dirty", -1, "порог Dirty+Writeback в байтах (по умолчанию из конфига)")
	psi := fl.Float64("psi", -1, "порог PSI io full avg10 в процентах (по умолчанию из конфига)")
	wait := fl.Duration("wait", -1, "предел ожидания между порциями (по умолчанию из конфига)")
	parse(fl, args)
	paths := fl.Args()
	if len(paths) == 0 {
		return errors.New("aguard rm: укажите PATH")
	}
	cfg, err := a.config()
	if err != nil {
		return err
	}
	opts := cfg.Remove.Engine()
	if *batch != 0 {
		opts.BatchFiles = *batch
	}
	if *dirty >= 0 {
		opts.DirtyBytes = *dirty
	}
	if *psi >= 0 {
		opts.PSIFullAvg10 = *psi
	}
	if *wait >= 0 {
		opts.WaitMax = *wait
	}
	if opts.BatchFiles <= 0 || opts.DirtyBytes < 0 || opts.PSIFullAvg10 < 0 || opts.WaitMax < 0 {
		return errors.New("aguard rm: batch, dirty, psi и wait должны быть не меньше нуля; batch должен быть больше нуля")
	}
	checked := make([]string, 0, len(paths))
	for _, p := range paths {
		canonical, err := validateRMPath(p, a.home, a.uid)
		if err != nil {
			return fmt.Errorf("aguard rm: %w", err)
		}
		checked = append(checked, canonical)
	}
	write := func(s pressuredelete.Stats) {
		fmt.Fprintf(a.out, "Удалено файлов: %d, байт: %d, порций: %d, ожиданий: %d, предел: %d, ошибок: %d\n", s.Files, s.Bytes, s.Batches, s.Waits, s.WaitLimit, len(s.Errors))
	}
	stats := pressuredelete.Delete(ctx, checked, opts, func(s pressuredelete.Stats) { write(s) })
	write(stats)
	return errors.Join(stats.Errors...)
}

func validateRMPath(path, home string, uid int) (string, error) {
	if strings.TrimSpace(path) == "" {
		return "", errors.New("пустой путь запрещён")
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", fmt.Errorf("путь %s: %w", path, err)
	}
	abs = filepath.Clean(abs)
	homeAbs, err := filepath.Abs(home)
	if err != nil {
		return "", fmt.Errorf("домашняя папка: %w", err)
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(abs))
	if err != nil {
		return "", fmt.Errorf("родитель %s: %w", abs, err)
	}
	checked := filepath.Join(parent, filepath.Base(abs))
	homeAbs = filepath.Clean(homeAbs)
	if checked == string(filepath.Separator) || checked == homeAbs {
		return "", fmt.Errorf("запрещённый путь %s", checked)
	}
	allowed := inside(checked, homeAbs) || inside(checked, "/var/tmp") || inside(checked, "/tmp")
	if !allowed {
		return "", fmt.Errorf("путь вне домашней папки, /var/tmp и /tmp: %s", checked)
	}
	fi, err := os.Lstat(checked)
	if err != nil {
		return "", fmt.Errorf("%s: %w", checked, err)
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || int(st.Uid) != uid {
		return "", fmt.Errorf("путь %s принадлежит не uid %d", checked, uid)
	}
	return checked, nil
}

func inside(path, root string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}
