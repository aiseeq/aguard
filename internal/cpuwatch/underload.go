package cpuwatch

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/aiseeq/aguard/internal/orphans"
	"github.com/aiseeq/akit/pressure"
)

// UnderloadFacts are the machine-specific inputs for the underload decision.
type UnderloadFacts struct {
	Physical   int
	Runnable   float64
	Threshold  float64
	Queued     int
	Suppressed bool
}

// ReadUnderloadFacts reads either the local machine or a remote snapshot stored by ParseRemote.
func ReadUnderloadFacts(procRoot, home string, now time.Time) (UnderloadFacts, error) {
	if b, err := os.ReadFile(filepath.Join(procRoot, ".underload-sample-error")); err == nil {
		return UnderloadFacts{}, fmt.Errorf("remote underload sample: %s", strings.TrimSpace(string(b)))
	} else if !errors.Is(err, os.ErrNotExist) {
		return UnderloadFacts{}, fmt.Errorf("read remote underload sample status: %w", err)
	}
	remoteRoot := filepath.Join(procRoot, "underload")
	if b, err := os.ReadFile(filepath.Join(remoteRoot, "sample_error")); err == nil {
		return UnderloadFacts{}, fmt.Errorf("remote underload sample: %s", strings.TrimSpace(string(b)))
	} else if !errors.Is(err, os.ErrNotExist) {
		return UnderloadFacts{}, fmt.Errorf("read remote underload sample status: %w", err)
	}
	if _, err := os.Stat(filepath.Join(remoteRoot, "core_cpus_list")); err == nil {
		return readRemoteUnderloadFacts(procRoot, remoteRoot, now)
	}
	if _, err := os.Stat(filepath.Join(remoteRoot, "core_cpus_list")); err != nil && !errors.Is(err, os.ErrNotExist) {
		return UnderloadFacts{}, err
	}
	return readLocalUnderloadFacts(procRoot, home, now)
}

func readLocalUnderloadFacts(procRoot, home string, now time.Time) (UnderloadFacts, error) {
	coreRoot := "/sys/devices/system/cpu"
	entries, err := filepath.Glob(filepath.Join(coreRoot, "cpu[0-9]*", "topology", "core_cpus_list"))
	if err != nil {
		return UnderloadFacts{}, fmt.Errorf("find physical core topology: %w", err)
	}
	var data []byte
	for _, path := range entries {
		b, err := os.ReadFile(path)
		if err != nil {
			return UnderloadFacts{}, fmt.Errorf("read physical cores %s: %w", path, err)
		}
		data = append(data, b...)
		data = append(data, '\n')
	}
	if len(entries) == 0 {
		return UnderloadFacts{}, fmt.Errorf("physical core topology unavailable: %s", coreRoot)
	}
	return factsFromData(procRoot, procRoot, home, now, data, underloadPathOverrides{})
}

func readRemoteUnderloadFacts(procRoot, root string, now time.Time) (UnderloadFacts, error) {
	cores, err := os.ReadFile(filepath.Join(root, "core_cpus_list"))
	if err != nil {
		return UnderloadFacts{}, fmt.Errorf("read remote physical core topology: %w", err)
	}
	pressurePath := filepath.Join(root, "pressure.yaml")
	quietPath := filepath.Join(root, "quiet-until")
	halfPath := filepath.Join(root, "half-until")
	queuePath := filepath.Join(root, "tickets")
	locksRoot := filepath.Join(root)
	paths := underloadPathOverrides{limits: pressurePath, quiet: quietPath, half: halfPath, manifest: queuePath}
	for _, name := range remoteUnderloadV2Names {
		path := filepath.Join(root, name)
		_, err := os.ReadFile(path)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) && (name == "pressure.yaml" || name == "quiet-until" || name == "half-until") {
				continue
			}
			return UnderloadFacts{}, fmt.Errorf("read remote underload section %s: %w", name, err)
		}
	}
	return factsFromData(procRoot, locksRoot, "", now, cores, paths)
}

func factsFromData(loadRoot, lockRoot, home string, now time.Time, cores []byte, paths underloadPathOverrides) (UnderloadFacts, error) {
	physical, err := countPhysicalCores(cores)
	if err != nil {
		return UnderloadFacts{}, err
	}
	runnable, err := runnableLimit(loadRoot, paths.limits)
	if err != nil {
		return UnderloadFacts{}, err
	}
	suppressed, err := underloadSuppressed(now, paths.quiet, paths.half)
	if err != nil {
		return UnderloadFacts{}, err
	}
	queued, err := liveQueueCount(lockRoot, home, paths.manifest)
	if err != nil {
		return UnderloadFacts{}, err
	}
	return UnderloadFacts{Physical: physical, Runnable: runnable, Threshold: min(float64(physical), runnable), Queued: queued, Suppressed: suppressed}, nil
}

type underloadPathOverrides struct {
	limits, quiet, half, manifest string
}

func countPhysicalCores(data []byte) (int, error) {
	unique := map[string]bool{}
	for line := range strings.SplitSeq(string(data), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "##ERROR") {
			return 0, fmt.Errorf("remote underload sample: %s", line)
		}
		if line != "" {
			unique[line] = true
		}
	}
	if len(unique) == 0 {
		return 0, errors.New("physical core topology is empty")
	}
	return len(unique), nil
}

func runnableLimit(loadRoot, path string) (float64, error) {
	if path == "" {
		var err error
		path, err = pressure.LimitsPath()
		if err != nil {
			return 0, fmt.Errorf("find akit pressure limits: %w", err)
		}
	}
	limits, err := pressure.ReadLimits(path)
	if err != nil {
		return 0, fmt.Errorf("read akit pressure limits %s: %w", path, err)
	}
	if limits.Runnable != 0 {
		return limits.Runnable, nil
	}
	var s Sample
	if err := s.ReadLoad(loadRoot); err != nil {
		return 0, fmt.Errorf("read machine thread count: %w", err)
	}
	return float64(s.Threads), nil
}

func underloadSuppressed(now time.Time, quietPath, halfPath string) (bool, error) {
	if quietPath == "" {
		var err error
		quietPath, err = pressure.QuietPath()
		if err != nil {
			return false, fmt.Errorf("find akit quiet path: %w", err)
		}
	}
	quiet, err := pressure.ReadQuiet(quietPath)
	if err != nil {
		return false, fmt.Errorf("read akit quiet state %s: %w", quietPath, err)
	}
	if halfPath == "" {
		halfPath, err = pressure.HalfPath()
		if err != nil {
			return false, fmt.Errorf("find akit half path: %w", err)
		}
	}
	half, err := pressure.ReadQuiet(halfPath)
	if err != nil {
		return false, fmt.Errorf("read akit half state %s: %w", halfPath, err)
	}
	return now.Before(quiet) || now.Before(half), nil
}

func liveQueueCount(lockRoot, home, manifest string) (int, error) {
	if manifest == "" {
		count, err := orphans.ReadLiveGraftTickets(lockRoot, filepath.Join(home, ".cache", "graft"))
		if err != nil {
			return 0, fmt.Errorf("read live graft queue tickets: %w", err)
		}
		return count, nil
	}
	b, err := os.ReadFile(manifest)
	if err != nil {
		return 0, fmt.Errorf("read remote graft ticket manifest %s: %w", manifest, err)
	}
	count, err := orphans.CountLiveGraftTicketManifest(lockRoot, b)
	if err != nil {
		return 0, fmt.Errorf("count live remote graft tickets: %w", err)
	}
	return count, nil
}
