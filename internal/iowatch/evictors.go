package iowatch

import (
	"strings"
	"time"
)

// ReadWithEvictors supplies the collector with the directories in the existing
// walk, including leaves skipped on counter errors.
func (r *DetailReader) ReadWithEvictors(now time.Time) (Step, error, error) {
	// Read may have advanced the counters before a later error (e.g. /proc).
	// A panic also discards the pass in readIODetail.
	accepted := false
	defer func() {
		if !accepted {
			r.evictors.Reset()
		}
	}()
	// Active leaves without memory.stat still enter the shared I/O sample
	// with zero anon. Empty leaves enter only after a successful memory read.
	cg := r.cgroups
	r.evictors.HasAnon = func(path string) bool {
		entry := cg.groups[strings.TrimPrefix(path, "/")]
		return entry == nil || entry.memStat.f != nil
	}
	s, skipped, err := r.Read(now)
	if err != nil {
		return s, skipped, err
	}
	// All user leaves already contributed their paths on a complete pass.
	if totals := s.CgroupPageTotals; !totals.Complete || totals.Skipped > 0 {
		for _, leaves := range [][]string{cg.leaves, cg.emptyLeaves} {
			for _, rel := range leaves {
				if strings.HasPrefix(rel, cg.userSlice) {
					s.evictorRow.IncludeDirectory("/" + rel)
				}
			}
		}
	}
	// A leaf becoming a parent does not remove its directory.
	for dir := range cg.inner {
		path := strings.TrimPrefix(dir, strings.TrimRight(cg.root, "/"))
		if strings.HasPrefix(path, "/"+cg.userSlice) {
			s.evictorRow.IncludeDirectory(path)
		}
	}
	accepted = true
	return s, skipped, nil
}
