// Package graftowner resolves the repository and task encoded in graft heavy scope metadata.
package graftowner

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Resolve returns the repo owner and task label for a kind such as shop:e2e-admin.
func Resolve(kind, home string, nameFor func(string) (string, error)) (string, string, error) {
	repo, task, ok := strings.Cut(kind, ":")
	if !ok || repo == "" || repo == "/" {
		return "", "", nil
	}
	if nameFor == nil {
		return "", task, nil
	}
	for _, dir := range []string{filepath.Join(home, "git", repo), filepath.Join(home, "work", repo)} {
		if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil {
			return "", task, fmt.Errorf("папка репозитория %s: %w", dir, err)
		}
		owner, err := nameFor(dir)
		if err != nil {
			return "", task, err
		}
		if owner != "" {
			return owner, task, nil
		}
	}
	return "", task, nil
}
