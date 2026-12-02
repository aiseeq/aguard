//go:build !linux

package agentwait

import (
	"fmt"
	"os"
	"path/filepath"
	"time"
)

func statTranscript(path string) (int64, time.Time, error) {
	info, err := os.Stat(path)
	if err != nil {
		return 0, time.Time{}, fmt.Errorf("stat: %w", err)
	}
	return info.Size(), info.ModTime(), nil
}

func openTranscriptDir(string) (int, error) { return -1, nil }
func closeTranscriptDir(int)                {}

func statTranscriptAt(_ int, dir, name string) (int64, time.Time, error) {
	return statTranscript(filepath.Join(dir, name))
}
