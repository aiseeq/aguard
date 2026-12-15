// Package pressuredelete provides a per-pass pacer for destructive loops.
package pressuredelete

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

const (
	MemInfoPath  = "/proc/meminfo"
	PressurePath = "/proc/pressure/io"
)

// Config controls batch size and pressure thresholds.
type Config struct {
	BatchFiles   int
	DirtyBytes   int64
	PSIFullAvg10 float64
	WaitMax      time.Duration
	PollInterval time.Duration
	ReadMemInfo  func() (int64, error)
	ReadPSI      func() (float64, error)
	Now          func() time.Time
	Sleep        func(context.Context, time.Duration) error
}

// Stats summarizes successful file removals and actual waits.
type Stats struct {
	Files              int64
	Bytes              int64
	Batches            int64
	Waits              int64
	Waited             time.Duration
	WaitLimit          int64
	PressureReadErrors int64
}

// Defaults use the measured settings: batches of 2000 files, Dirty+Writeback
// below 64 MiB and PSI io full avg10 below 1%, with at most 30 s of waiting.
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
	if c.Now == nil {
		c.Now = time.Now
	}
	if c.Sleep == nil {
		c.Sleep = sleep
	}
	return c
}

// Pacer belongs to one deletion pass. Call Done only after a successful unlink,
// then Tick immediately; no path is retained or re-resolved here.
type Pacer struct {
	cfg     Config
	stats   Stats
	pending int
}

func New(c Config) *Pacer { return &Pacer{cfg: normalize(c)} }

func (p *Pacer) Done(n int) {
	if n > 0 {
		p.stats.Files += int64(n)
		p.pending += n
	}
}
func (p *Pacer) AddBytes(n int64) {
	if n > 0 {
		p.stats.Bytes += n
	}
}

// Flush accounts for the final partial batch at the end of a pass.
func (p *Pacer) Flush() {
	if p.pending > 0 {
		p.stats.Batches++
		p.pending = 0
	}
}
func (p *Pacer) Stats() Stats { return p.stats }

// Tick waits at every complete batch boundary. Proc read failures are counted
// and treated as pressure until the deadline; they never imply a clear system.
func (p *Pacer) Tick(ctx context.Context) error {
	for p.pending >= p.cfg.BatchFiles {
		p.pending -= p.cfg.BatchFiles
		p.stats.Batches++
		waited, limited, readErrors, err := waitPressure(ctx, p.cfg)
		p.stats.Waited += waited
		p.stats.PressureReadErrors += readErrors
		if waited > 0 {
			p.stats.Waits++
		}
		if limited {
			p.stats.WaitLimit++
		}
		if err != nil {
			return err
		}
	}
	return ctx.Err()
}

var ErrPressureRead = errors.New("pressure source unavailable")

var errPressureRead = ErrPressureRead

func waitPressure(ctx context.Context, c Config) (time.Duration, bool, int64, error) {
	start := c.Now()
	deadline := start.Add(c.WaitMax)
	var waited time.Duration
	readErrors := int64(0)
	unavailable := false
	for {
		if err := ctx.Err(); err != nil {
			return waited, false, readErrors, err
		}
		dirty, e1 := c.ReadMemInfo()
		psi, e2 := c.ReadPSI()
		if e1 != nil || e2 != nil {
			readErrors++
			unavailable = true
		} else {
			unavailable = false
			if dirty < c.DirtyBytes && psi < c.PSIFullAvg10 {
				return waited, false, readErrors, nil
			}
		}
		remaining := deadline.Sub(c.Now())
		if c.WaitMax == 0 || remaining <= 0 {
			if unavailable {
				return waited, true, readErrors, errPressureRead
			}
			return waited, true, readErrors, nil
		}
		d := min(c.PollInterval, remaining)
		before := c.Now()
		err := c.Sleep(ctx, d)
		elapsed := min(max(c.Now().Sub(before), 0), d)
		waited += elapsed
		if err != nil {
			return waited, false, readErrors, err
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
	gotDirty, gotWriteback := false, false
	s := bufio.NewScanner(strings.NewReader(text))
	for s.Scan() {
		f := strings.Fields(s.Text())
		if len(f) == 0 {
			continue
		}
		key := strings.TrimSuffix(f[0], ":")
		if key != "Dirty" && key != "Writeback" {
			continue
		}
		if len(f) != 3 || f[2] != "kB" {
			return 0, fmt.Errorf("invalid %s unit", key)
		}
		n, e := strconv.ParseInt(f[1], 10, 64)
		if e != nil || n < 0 {
			return 0, fmt.Errorf("invalid %s value", key)
		}
		if key == "Dirty" {
			dirty = n * 1024
			gotDirty = true
		} else {
			writeback = n * 1024
			gotWriteback = true
		}
	}
	if err := s.Err(); err != nil {
		return 0, fmt.Errorf("parse meminfo: %w", err)
	}
	if !gotDirty || !gotWriteback {
		return 0, errors.New("meminfo missing Dirty or Writeback")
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
	for line := range strings.SplitSeq(text, "\n") {
		f := strings.Fields(line)
		if len(f) == 0 || f[0] != "full" {
			continue
		}
		for _, field := range f[1:] {
			k, v, ok := strings.Cut(field, "=")
			if ok && k == "avg10" {
				n, e := strconv.ParseFloat(v, 64)
				if e != nil || n < 0 {
					return 0, errors.New("invalid PSI full avg10")
				}
				return n, nil
			}
		}
	}
	return 0, errors.New("PSI io: нет строки full avg10")
}
