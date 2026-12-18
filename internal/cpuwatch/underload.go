package cpuwatch

import (
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/aiseeq/aguard/internal/orphans"
	"github.com/aiseeq/akit/pressure"
)

type akitPaths struct {
	limits, quiet, half string
}

// LocalUnderload дополняет уже снятые LA1 и число потоков данными этой машины.
func (s *Sample) LocalUnderload(procRoot, home string) (UnderloadSample, error) {
	entries, err := filepath.Glob("/sys/devices/system/cpu/cpu[0-9]*/topology/core_cpus_list")
	if err != nil {
		return UnderloadSample{}, fmt.Errorf("find physical core topology: %w", err)
	}
	var cores []byte
	for _, path := range entries {
		b, err := os.ReadFile(path)
		if err != nil {
			return UnderloadSample{}, fmt.Errorf("read physical core topology: %w", err)
		}
		cores = append(cores, b...)
		cores = append(cores, '\n')
	}
	queued, err := orphans.ReadLiveGraftTickets(procRoot, filepath.Join(home, ".cache", "graft"))
	if err != nil {
		return UnderloadSample{}, fmt.Errorf("read live graft queue: %w", err)
	}
	var paths akitPaths
	if paths.limits, err = pressure.LimitsPath(); err != nil {
		return UnderloadSample{}, fmt.Errorf("find akit pressure limits: %w", err)
	}
	if paths.quiet, err = pressure.QuietPath(); err != nil {
		return UnderloadSample{}, fmt.Errorf("find akit quiet state: %w", err)
	}
	if paths.half, err = pressure.HalfPath(); err != nil {
		return UnderloadSample{}, fmt.Errorf("find akit half state: %w", err)
	}
	return s.underload(cores, queued, paths)
}

func (s *Sample) underload(cores []byte, queued int, paths akitPaths) (UnderloadSample, error) {
	unique := map[string]bool{}
	for _, core := range strings.Fields(string(cores)) {
		unique[core] = true
	}
	if len(unique) == 0 {
		return UnderloadSample{}, errors.New("physical core topology is empty")
	}
	limits, err := pressure.ReadLimits(paths.limits)
	if err != nil {
		return UnderloadSample{}, fmt.Errorf("read akit pressure limits: %w", err)
	}
	runnable := limits.Runnable
	if runnable == 0 {
		runnable = float64(s.Threads)
	}
	quiet, err := pressure.ReadQuiet(paths.quiet)
	if err != nil {
		return UnderloadSample{}, fmt.Errorf("read akit quiet state: %w", err)
	}
	half, err := pressure.ReadQuiet(paths.half)
	if err != nil {
		return UnderloadSample{}, fmt.Errorf("read akit half state: %w", err)
	}
	return UnderloadSample{At: s.At, Avg1: s.Load.Avg1, Physical: len(unique), Runnable: runnable,
		Threshold: min(float64(len(unique)), runnable), Queued: queued,
		Suppressed: s.At.Before(quiet) || s.At.Before(half)}, nil
}

func (s *Sample) remoteUnderload(body string) (UnderloadSample, error) {
	sections, err := underloadSections(body)
	if err != nil {
		return UnderloadSample{}, err
	}
	queued, err := orphans.CountLiveGraftTicketManifest(sections["locks"], sections["tickets"])
	if err != nil {
		return UnderloadSample{}, fmt.Errorf("count remote graft tickets: %w", err)
	}

	// Только akit требует пути. При ABSENT файла нет,
	// OK с пустым содержимым создаёт файл, чтобы akit сам проверил его.
	dir, err := os.MkdirTemp("", "aguard-akit-*")
	if err != nil {
		return UnderloadSample{}, fmt.Errorf("create temporary akit directory: %w", err)
	}
	defer os.RemoveAll(dir)
	for _, name := range []string{"pressure.yaml", "quiet-until", "half-until"} {
		if data, present := sections[name]; present {
			if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
				return UnderloadSample{}, fmt.Errorf("write temporary akit file: %w", err)
			}
		}
	}
	return s.underload(sections["core_cpus_list"], queued, akitPaths{
		limits: filepath.Join(dir, "pressure.yaml"), quiet: filepath.Join(dir, "quiet-until"), half: filepath.Join(dir, "half-until"),
	})
}

// В порядке RemoteScript. Пустая строка данных при OK отличается от ABSENT.
func underloadSections(body string) (map[string][]byte, error) {
	header, body, _ := strings.Cut(body, "\n")
	if header != "##underload/v2" {
		return nil, errors.New("missing remote underload snapshot")
	}
	sections := make(map[string][]byte)
	for _, name := range []string{"core_cpus_list", "locks", "tickets", "pressure.yaml", "quiet-until", "half-until"} {
		var line string
		line, body, _ = strings.Cut(body, "\n")
		fields := strings.Split(line, "\t")
		if len(fields) != 3 || fields[0] != name {
			return nil, fmt.Errorf("missing or invalid underload section %s", name)
		}
		switch fields[1] {
		case "OK":
			data, err := base64.StdEncoding.DecodeString(fields[2])
			if err != nil {
				return nil, fmt.Errorf("decode underload section %s: %w", name, err)
			}
			sections[name] = data
		case "ABSENT":
			if fields[2] != "" || name != "pressure.yaml" && name != "quiet-until" && name != "half-until" {
				return nil, fmt.Errorf("invalid ABSENT for underload section %s", name)
			}
		default:
			return nil, fmt.Errorf("remote underload section %s: %s", name, fields[1])
		}
	}
	if body != "" {
		return nil, errors.New("extra remote underload data")
	}
	return sections, nil
}
