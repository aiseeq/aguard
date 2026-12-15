// Package pressuredelete removes files in bounded batches and waits for IO
// pressure to subside between batches.
package pressuredelete

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	MemInfoPath  = "/proc/meminfo"
	PressurePath = "/proc/pressure/io"
)

// Config controls the batch size and pressure thresholds. Zero fields are
// replaced with defaults by DefaultConfig; explicit zero thresholds are valid
// after normalization through New.
type Config struct {
	BatchFiles   int
	DirtyBytes   int64
	PSIFullAvg10 float64
	WaitMax      time.Duration
	PollInterval time.Duration
	ReadMemInfo  func() (int64, error)
	ReadPSI      func() (float64, error)
	RemoveFile   func(string) error
	Now          func() time.Time
	Sleep        func(context.Context, time.Duration) error
}

// Stats summarizes a pass. Errors are per-entry and do not stop later files.
type Stats struct {
	Files     int64
	Bytes     int64
	Batches   int64
	Waits     int64
	WaitLimit int64
	Errors    []error
}

// Defaults returns the measured settings: 2000 files, 64 MiB Dirty+Writeback,
// PSI io full avg10 under 1%, and at most 30 seconds of waiting.
func Defaults() Config {
	return Config{BatchFiles: 2000, DirtyBytes: 64 << 20, PSIFullAvg10: 1, WaitMax: 30 * time.Second, PollInterval: time.Second}
}

func normalize(c Config) Config {
	d := Defaults()
	if c.BatchFiles <= 0 {
		c.BatchFiles = d.BatchFiles
	}
	if c.DirtyBytes < 0 {
		c.DirtyBytes = d.DirtyBytes
	}
	if c.PSIFullAvg10 < 0 {
		c.PSIFullAvg10 = d.PSIFullAvg10
	}
	if c.WaitMax < 0 {
		c.WaitMax = d.WaitMax
	}
	if c.PollInterval <= 0 {
		c.PollInterval = d.PollInterval
	}
	if c.ReadMemInfo == nil {
		c.ReadMemInfo = readDirtyWriteback
	}
	if c.ReadPSI == nil {
		c.ReadPSI = readPSIFullAvg10
	}
	if c.RemoveFile == nil {
		c.RemoveFile = os.Remove
	}
	if c.Now == nil {
		c.Now = time.Now
	}
	if c.Sleep == nil {
		c.Sleep = sleep
	}
	return c
}

// Delete removes the listed paths. Directories are walked without following
// symlinks; files are unlinked in batches, then empty directories are removed.
func Delete(ctx context.Context, paths []string, cfg Config, progress func(Stats)) Stats {
	cfg = normalize(cfg)
	var s Stats
	files, dirs := collect(ctx, paths, &s)
	deleteFiles(ctx, files, cfg, progress, &s)
	removeDirs(ctx, dirs, &s)
	if progress != nil {
		progress(s)
	}
	return s
}

func collect(ctx context.Context, paths []string, s *Stats) ([]string, []string) {
	var files, dirs []string
	for _, root := range paths {
		if err := ctx.Err(); err != nil {
			addError(s, root, err)
			break
		}
		walkErr := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			if err != nil {
				if !errors.Is(err, fs.ErrNotExist) {
					addError(s, path, err)
				}
				return nil
			}
			if d.IsDir() {
				dirs = append(dirs, path)
				return nil
			}
			files = append(files, path)
			return nil
		})
		if walkErr != nil && !errors.Is(walkErr, fs.ErrNotExist) {
			addError(s, root, walkErr)
		}
	}
	return files, dirs
}

func deleteFiles(ctx context.Context, files []string, cfg Config, progress func(Stats), s *Stats) {
	processed := 0
	for i, p := range files {
		if err := ctx.Err(); err != nil {
			addError(s, p, err)
			break
		}
		fi, statErr := os.Lstat(p)
		if statErr != nil {
			if !errors.Is(statErr, fs.ErrNotExist) {
				addError(s, p, statErr)
			}
		} else if err := cfg.RemoveFile(p); err != nil {
			if !errors.Is(err, fs.ErrNotExist) {
				addError(s, p, err)
			}
		} else {
			s.Files++
			if fi.Mode().IsRegular() {
				s.Bytes += fi.Size()
			}
		}
		processed++
		if (i+1)%cfg.BatchFiles == 0 {
			s.Batches++
			if i+1 < len(files) {
				s.Waits++
				_, limit, err := waitPressure(ctx, cfg)
				if limit {
					s.WaitLimit++
				}
				if err != nil {
					addError(s, p, err)
					break
				}
			}
			if progress != nil {
				progress(*s)
			}
		}
	}
	if processed%cfg.BatchFiles != 0 && processed > 0 {
		s.Batches++
	}
}

func removeDirs(ctx context.Context, dirs []string, s *Stats) {
	for i := len(dirs) - 1; i >= 0; i-- {
		if dirs[i] == "" {
			continue
		}
		if err := ctx.Err(); err != nil {
			addError(s, dirs[i], err)
			break
		}
		err := os.Remove(dirs[i])
		if err != nil && !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, syscall.ENOTEMPTY) {
			addError(s, dirs[i], err)
		}
	}
}

func addError(s *Stats, path string, err error) {
	s.Errors = append(s.Errors, fmt.Errorf("%s: %w", path, err))
}

func waitPressure(ctx context.Context, c Config) (bool, bool, error) {
	start := c.Now()
	for {
		if err := ctx.Err(); err != nil {
			return false, false, err
		}
		dirty, err := c.ReadMemInfo()
		if err != nil {
			return false, false, err
		}
		psi, err := c.ReadPSI()
		if err != nil {
			return false, false, err
		}
		if dirty < c.DirtyBytes && psi < c.PSIFullAvg10 {
			return c.Now().After(start), false, nil
		}
		if c.WaitMax == 0 || c.Now().Sub(start) >= c.WaitMax {
			return true, true, nil
		}
		if err := c.Sleep(ctx, c.PollInterval); err != nil {
			return false, false, err
		}
	}
}

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func readDirtyWriteback() (int64, error) {
	f, err := os.Open(MemInfoPath)
	if err != nil {
		return 0, fmt.Errorf("open %s: %w", MemInfoPath, err)
	}
	defer f.Close()
	var b strings.Builder
	s := bufio.NewScanner(f)
	for s.Scan() {
		b.WriteString(s.Text())
		b.WriteByte('\n')
	}
	if err := s.Err(); err != nil {
		return 0, fmt.Errorf("read %s: %w", MemInfoPath, err)
	}
	return parseDirtyWriteback(b.String())
}

func parseDirtyWriteback(text string) (int64, error) {
	var dirty, writeback int64
	s := bufio.NewScanner(strings.NewReader(text))
	for s.Scan() {
		fields := strings.Fields(s.Text())
		if len(fields) < 2 {
			continue
		}
		n, e := strconv.ParseInt(fields[1], 10, 64)
		if e != nil {
			continue
		}
		switch strings.TrimSuffix(fields[0], ":") {
		case "Dirty":
			dirty = n * 1024
		case "Writeback":
			writeback = n * 1024
		}
	}
	if err := s.Err(); err != nil {
		return 0, fmt.Errorf("parse meminfo: %w", err)
	}
	return dirty + writeback, nil
}

func readPSIFullAvg10() (float64, error) {
	b, err := os.ReadFile(PressurePath)
	if err != nil {
		return 0, fmt.Errorf("read %s: %w", PressurePath, err)
	}
	return parsePSIFullAvg10(string(b))
}

func parsePSIFullAvg10(text string) (float64, error) {
	for _, line := range strings.Split(text, "\n") {
		f := strings.Fields(line)
		if len(f) == 0 || f[0] != "full" {
			continue
		}
		for _, field := range f[1:] {
			k, v, ok := strings.Cut(field, "=")
			if ok && k == "avg10" {
				return strconv.ParseFloat(v, 64)
			}
		}
	}
	return 0, errors.New("PSI io: нет строки full avg10")
}
