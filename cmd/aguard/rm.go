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
	// Preserve kernel path-walk semantics when EvalSymlinks cleans `..` or a
	// trailing slash: these raw path forms still fail after a regular file.
	if err := validateRMRawPath(path); err != nil {
		return "", err
	}
	canonical, err := resolveRMArgument(path)
	if err != nil {
		return "", err
	}
	info, err := os.Lstat(canonical)
	if err != nil {
		return "", fmt.Errorf("проверить %s: %w", canonical, err)
	}
	homeCanonical, err := resolveRMHome(home)
	if err != nil {
		return "", err
	}
	if err := validateRMResolvedPath(canonical, homeCanonical); err != nil {
		return "", err
	}
	if err := validateRMDirectoryLinkTarget(canonical, info, homeCanonical); err != nil {
		return "", err
	}
	return canonical, nil
}

func validateRMRawPath(path string) error {
	if _, err := os.Lstat(path); err != nil {
		return fmt.Errorf("проверить %s: %w", path, err)
	}
	return nil
}

func resolveRMArgument(path string) (string, error) {
	trimmed := strings.TrimRight(path, string(filepath.Separator))
	if trimmed == "" {
		trimmed = string(filepath.Separator)
	}
	parentArg, base := filepath.Split(trimmed)
	if parentArg == "" {
		parentArg = "."
	}
	var canonical string
	var err error
	if base == "." || base == ".." {
		// These final components name the directory reached by normal path
		// resolution; there is no final symlink name to unlink.
		canonical, err = filepath.EvalSymlinks(path)
	} else {
		// Resolve only the parent. Resolving the final component would turn a
		// symlink argument into its target and make rm delete the target tree.
		parent, resolveErr := filepath.EvalSymlinks(parentArg)
		if resolveErr != nil {
			return "", fmt.Errorf("разрешить родитель %s: %w", path, resolveErr)
		}
		canonical = filepath.Join(parent, base)
	}
	if err != nil {
		return "", fmt.Errorf("разрешить %s: %w", path, err)
	}
	canonical, err = filepath.Abs(canonical)
	if err != nil {
		return "", fmt.Errorf("сделать путь абсолютным: %w", err)
	}
	return filepath.Clean(canonical), nil
}

func resolveRMHome(home string) (string, error) {
	homeCanonical, err := filepath.EvalSymlinks(home)
	if err != nil {
		return "", fmt.Errorf("разрешить HOME: %w", err)
	}
	homeCanonical, err = filepath.Abs(homeCanonical)
	if err != nil {
		return "", fmt.Errorf("сделать HOME абсолютным: %w", err)
	}
	return filepath.Clean(homeCanonical), nil
}

func validateRMDirectoryLinkTarget(canonical string, info os.FileInfo, home string) error {
	// The link itself is removed, but do not accept a directory link whose
	// target escapes the same safety boundary (or names a protected path).
	if info.Mode()&os.ModeSymlink != 0 {
		if targetInfo, statErr := os.Stat(canonical); statErr == nil && targetInfo.IsDir() {
			target, resolveErr := filepath.EvalSymlinks(canonical)
			if resolveErr != nil {
				return fmt.Errorf("разрешить цель ссылки %s: %w", canonical, resolveErr)
			}
			target, resolveErr = filepath.Abs(target)
			if resolveErr != nil {
				return fmt.Errorf("сделать цель ссылки абсолютной: %w", resolveErr)
			}
			if err := validateRMResolvedPath(filepath.Clean(target), home); err != nil {
				return fmt.Errorf("цель ссылки: %w", err)
			}
		} else if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
			return fmt.Errorf("проверить цель ссылки %s: %w", canonical, statErr)
		}
	}
	return nil
}

func validateRMResolvedPath(path, home string) error {
	if path == string(filepath.Separator) || path == home || inside(home, path) {
		return fmt.Errorf("запрещённый путь %s", path)
	}
	if !inside(path, home) && !inside(path, "/tmp") && !inside(path, "/var/tmp") {
		return fmt.Errorf("путь вне домашней папки, /var/tmp и /tmp: %s", path)
	}
	return nil
}

func inside(path, root string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}
