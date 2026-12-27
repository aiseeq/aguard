// Package unitname contains aguard-specific unit kinds that are narrower than proc.ParseUnitName.
package unitname

import (
	"strings"

	"github.com/aiseeq/akit/v2/proc"
)

// TaskInfo returns IDs for worker service names, including the older truncated form without a suffix.
func TaskInfo(unit string) (proc.UnitInfo, bool) {
	unit = proc.UnescapeUnit(unit)
	if !strings.HasSuffix(unit, ".service") && !strings.HasSuffix(unit, ".scope") {
		unit += ".service"
	}
	info := proc.ParseUnitName(unit)
	if info.Kind != proc.UnitWorker || info.TaskID == "" || strings.HasPrefix(unit, "worker-round-") && info.Round == 0 {
		return proc.UnitInfo{}, false
	}
	return info, true
}

// FighterIDs returns task ids only for the two worker service forms treated as fighters.
func FighterIDs(unit string) []string {
	if !strings.HasSuffix(proc.UnescapeUnit(unit), ".service") {
		return nil
	}
	info, ok := TaskInfo(unit)
	if !ok {
		return nil
	}
	name := proc.UnescapeUnit(unit)
	if !strings.HasPrefix(name, "worker-job-") && !strings.HasPrefix(name, "worker-round-") {
		return nil
	}
	ids := make([]string, 0, 2)
	if info.TaskID != "" {
		ids = append(ids, info.TaskID)
	}
	if info.AlternateTaskID != "" {
		ids = append(ids, info.AlternateTaskID)
	}
	return ids
}

// IsWorkerScope recognizes any worker-*.scope for resource attribution, also the names proc.ParseUnitName leaves unknown.
func IsWorkerScope(unit string) bool {
	unit = proc.UnescapeUnit(unit)
	return strings.HasPrefix(unit, "worker-") && strings.HasSuffix(unit, ".scope")
}

// CommandScopeID returns the name carried by a worker command scope.
func CommandScopeID(unit string) (string, bool) {
	unit = proc.UnescapeUnit(unit)
	if !strings.HasPrefix(unit, "worker-") || !strings.HasSuffix(unit, "-command.scope") {
		return "", false
	}
	return strings.TrimSuffix(strings.TrimPrefix(unit, "worker-"), "-command.scope"), true
}

// IsCommandScope recognizes worker command scopes that ParseUnitName leaves unknown.
func IsCommandScope(unit string) bool {
	_, ok := CommandScopeID(unit)
	return ok
}
