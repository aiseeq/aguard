// Package procscan contains small, shared readers for live process entries.
package procscan

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/aiseeq/akit/v2/proc"
)

// ReadFDLinks visits the readable symlink targets in a process fd directory.
// A process that exits or a directory hidden by proc permissions is skipped.
func ReadFDLinks(fdDir string, visit func(string)) (unknown bool, err error) {
	return ReadFDLinksWithPath(fdDir, func(_ string, target string) { visit(target) })
}

// ReadFDLinksWithPath visits readable fd symlinks with both their proc path and target.
func ReadFDLinksWithPath(fdDir string, visit func(fdPath, target string)) (unknown bool, err error) {
	fds, err := os.ReadDir(fdDir)
	if proc.Gone(err) {
		return false, nil
	}
	if os.IsPermission(err) {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("open fd directory: %w", err)
	}
	for _, fd := range fds {
		link, err := os.Readlink(filepath.Join(fdDir, fd.Name()))
		if proc.Gone(err) {
			continue
		}
		if os.IsPermission(err) {
			unknown = true
			continue
		}
		if err != nil {
			return unknown, fmt.Errorf("read fd %s: %w", fd.Name(), err)
		}
		visit(filepath.Join(fdDir, fd.Name()), link)
	}
	return unknown, nil
}
