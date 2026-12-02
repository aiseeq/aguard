//go:build linux

package agentwait

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

func statTranscript(path string) (int64, time.Time, error) {
	var info syscall.Stat_t
	if err := syscall.Stat(path, &info); err != nil {
		fallback, fallbackErr := os.Stat(path)
		if fallbackErr != nil {
			return 0, time.Time{}, fmt.Errorf("stat: %w", fallbackErr)
		}
		return fallback.Size(), fallback.ModTime(), nil
	}
	return info.Size, time.Unix(info.Mtim.Sec, info.Mtim.Nsec), nil
}

func openTranscriptDir(path string) (int, error) {
	return unix.Open(path, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
}

func closeTranscriptDir(fd int) { _ = unix.Close(fd) }

func statTranscriptAt(dirFD int, dir, name string) (int64, time.Time, error) {
	if dirFD < 0 {
		return statTranscript(filepath.Join(dir, name))
	}
	var info unix.Stat_t
	if err := unix.Fstatat(dirFD, name, &info, 0); err != nil {
		return 0, time.Time{}, fmt.Errorf("stat: %w", err)
	}
	return info.Size, time.Unix(info.Mtim.Sec, info.Mtim.Nsec), nil
}
