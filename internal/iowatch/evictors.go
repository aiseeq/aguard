package iowatch

import (
	"strings"
	"time"
)

// ReadWithEvictors supplies the collector with the directories in the existing
// walk, including leaves skipped on counter errors. The extra step only reads the lists.
func (r *DetailReader) ReadWithEvictors(now time.Time) (Step, error, error) {
	s, skipped, err := r.Read(now)
	if err != nil {
		return s, skipped, err
	}
	cg := r.cgroups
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
	return s, skipped, nil
}
