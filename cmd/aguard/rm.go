package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/aiseeq/aguard/internal/pressuredelete"
	"github.com/aiseeq/aguard/internal/prune"
)

func (a *app) rmCmd(ctx context.Context, args []string) error {
	fl := flag.NewFlagSet("rm", flag.ContinueOnError)
	batch := fl.Int("batch", 0, "число файлов в порции (по умолчанию из конфига)")
	dirty := fl.Int64("dirty", -1, "порог Dirty+Writeback в байтах")
	psi := fl.Float64("psi", -1, "порог PSI io full avg10 в процентах")
	wait := fl.Duration("wait", -1, "предел ожидания между порциями")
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
		return errors.New("aguard rm: batch должен быть больше нуля, остальные параметры — не меньше нуля")
	}
	checked := make([]string, 0, len(paths))
	for _, path := range paths {
		p, e := validateRMPath(path, a.home)
		if e != nil {
			return fmt.Errorf("aguard rm: %w", e)
		}
		checked = append(checked, p)
	}
	pacer := pressuredelete.New(opts)
	var tickErr error
	after := func(n int64) error {
		pacer.Done(1)
		pacer.AddBytes(n)
		tickErr = pacer.Tick(ctx)
		s := pacer.Stats()
		if s.Files > 0 && s.Files%int64(opts.BatchFiles) == 0 {
			fmt.Fprintf(a.out, "Удалено файлов: %d; ожиданий: %d; предел: %d\n", s.Files, s.Waits, s.WaitLimit)
		}
		return tickErr
	}
	var errs []error
	for _, path := range checked {
		if err := prune.RemoveOwnedTree(ctx, path, a.uid, after); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", path, err))
			if ctx.Err() != nil {
				break
			}
		}
	}
	pacer.Flush()
	s := pacer.Stats()
	fmt.Fprintf(a.out, "Итог: удалено файлов %d, байт %d, порций %d, ожиданий %d (%s), пределов %d, ошибок %d\n", s.Files, s.Bytes, s.Batches, s.Waits, s.Waited, s.WaitLimit, len(errs))
	return errors.Join(errs...)
}

func validateRMPath(path, home string) (string, error) {
	if strings.TrimSpace(path) == "" {
		return "", errors.New("пустой путь запрещён")
	}
	canonical, err := evalRMPath(path)
	if err != nil {
		return "", fmt.Errorf("разрешить %s: %w", path, err)
	}
	canonical, err = filepath.Abs(canonical)
	if err != nil {
		return "", fmt.Errorf("сделать путь абсолютным: %w", err)
	}
	canonical = filepath.Clean(canonical)
	homeCanonical, err := filepath.EvalSymlinks(home)
	if err != nil {
		return "", fmt.Errorf("разрешить HOME: %w", err)
	}
	homeCanonical, err = filepath.Abs(homeCanonical)
	if err != nil {
		return "", fmt.Errorf("сделать HOME абсолютным: %w", err)
	}
	homeCanonical = filepath.Clean(homeCanonical)
	if canonical == string(filepath.Separator) || canonical == homeCanonical || inside(homeCanonical, canonical) {
		return "", fmt.Errorf("запрещённый путь %s", canonical)
	}
	allowed := inside(canonical, homeCanonical) || inside(canonical, "/tmp") || inside(canonical, "/var/tmp")
	if !allowed {
		return "", fmt.Errorf("путь вне домашней папки, /var/tmp и /tmp: %s", canonical)
	}
	return canonical, nil
}

// filepath.EvalSymlinks cleans `..` before resolving symlinks. Resolve
// components in order so a `..` after a symlink uses the symlink target's
// parent, as filesystem path resolution does.
func evalRMPath(path string) (string, error) {
	if !filepath.IsAbs(path) {
		cwd, err := os.Getwd()
		if err != nil {
			return "", fmt.Errorf("получить текущий каталог: %w", err)
		}
		path = cwd + string(filepath.Separator) + path
	}
	current := string(filepath.Separator)
	parts := strings.Split(strings.TrimPrefix(path, current), current)
	links := 0
	for len(parts) > 0 {
		part := parts[0]
		parts = parts[1:]
		switch part {
		case "", ".":
			continue
		case "..":
			current = filepath.Dir(current)
			continue
		}
		candidate := filepath.Join(current, part)
		info, err := os.Lstat(candidate)
		if err != nil {
			return "", fmt.Errorf("проверить компонент %s: %w", candidate, err)
		}
		if info.Mode()&os.ModeSymlink == 0 {
			current = candidate
			continue
		}
		links++
		if links > 40 {
			return "", errors.New("слишком много символьных ссылок")
		}
		target, err := os.Readlink(candidate)
		if err != nil {
			return "", fmt.Errorf("прочитать ссылку %s: %w", candidate, err)
		}
		if filepath.IsAbs(target) {
			current = string(filepath.Separator)
		}
		parts = append(strings.Split(target, string(filepath.Separator)), parts...)
	}
	return current, nil
}

func inside(path, root string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}
