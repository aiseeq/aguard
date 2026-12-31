// Package unitname contains aguard-specific unit kinds that are narrower than proc.ParseUnitName.
package unitname

import (
	"strings"

	"github.com/aiseeq/akit/v2/proc"
)

// JobIDs returns the ids of the worker task (its folder in the worker state) in the order to try them, nil for a unit
// that is not a fighter: worker-settle, worker-prune, worker-io-<pid>.scope. Names come from llmark
// tool/cmd/worker/job.go: worker-job-<id>.service is the id, worker-round-<id>-<n>.service is the id without -<n>. The
// older worker-<id>.service may end with a number of its own or with the number of a repeat, so the whole name goes
// first, then the one without -<n>. A name cut before its suffix is read as a service.
func JobIDs(unit string) []string {
	unit = proc.UnescapeUnit(unit)
	if !strings.HasSuffix(unit, ".service") && !strings.HasSuffix(unit, ".scope") {
		unit += ".service"
	}
	info := proc.ParseUnitName(unit)
	if info.Kind != proc.UnitWorker || info.TaskID == "" || strings.HasPrefix(unit, "worker-round-") && info.Round == 0 {
		return nil
	}
	ids := []string{info.TaskID}
	if info.AlternateTaskID != "" {
		ids = append(ids, info.AlternateTaskID)
	}
	return ids
}

// FighterIDs returns the ids of JobIDs only for the two present forms of the service, named in full.
func FighterIDs(unit string) []string {
	name := proc.UnescapeUnit(unit)
	if !strings.HasSuffix(name, ".service") || !strings.HasPrefix(name, "worker-job-") && !strings.HasPrefix(name, "worker-round-") {
		return nil
	}
	return JobIDs(unit)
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

// Description is the text of a unit from the value of Description= in its file in systemd/transient: systemd doubles every
// percent sign there. What `systemctl show` and the journal print is that text already.
func Description(raw string) string { return strings.ReplaceAll(raw, "%%", "%") }
