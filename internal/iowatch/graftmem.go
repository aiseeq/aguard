package iowatch

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/aiseeq/akit/v2/proc"
)

// GraftSliceMemReader caches the list of slices for one minute and reads each memory.current once per sample.
type GraftSliceMemReader struct {
	root     string
	uid      int
	paths    []string
	nextList time.Time
	listed   bool
}

func NewGraftSliceMemReader(root string, uid int) *GraftSliceMemReader {
	return &GraftSliceMemReader{root: root, uid: uid}
}

// Sample sums current memory for all graft slices. A failed listing is retried on the next call.
func (r *GraftSliceMemReader) Sample(now time.Time) (int64, error) {
	var listErr error
	if !r.listed || !now.Before(r.nextList) {
		paths, err := proc.SlicesBelow(proc.UserManagerCgroup(r.root, r.uid), "-graft.slice")
		if err != nil {
			listErr = err
			r.nextList = now
		} else {
			r.paths = outermost(paths)
			r.listed = true
			r.nextList = now.Add(time.Minute)
		}
	}
	var total int64
	var errs []error
	if listErr != nil {
		errs = append(errs, listErr)
	}
	for _, path := range r.paths {
		b, err := os.ReadFile(filepath.Join(path, "memory.current"))
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				r.nextList = now
				continue
			}
			errs = append(errs, fmt.Errorf("%s: %w", path, err))
			r.nextList = now
			continue
		}
		v, err := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", path, err))
			r.nextList = now
			continue
		}
		total += v
	}
	return total, errors.Join(errs...)
}

// outermost drops the slices inside another one of the list, which is in path order: the memory of the outer includes theirs.
func outermost(paths []string) []string {
	var out []string
	for _, path := range paths {
		if !slices.ContainsFunc(out, func(outer string) bool { return strings.HasPrefix(path, outer+string(filepath.Separator)) }) {
			out = append(out, path)
		}
	}
	return out
}
