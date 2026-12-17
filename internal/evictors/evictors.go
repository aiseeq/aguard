// Package evictors finds cgroups whose anon growth coincides with swap growth in other user cgroups.
package evictors

import (
	"bufio"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync/atomic"
	"text/tabwriter"
	"time"

	"github.com/aiseeq/aguard/internal/jsonstream"
	"github.com/aiseeq/aguard/internal/policy"
)

const (
	DefaultSwapMin = 1 << 20
	DefaultAnonMin = 1 << 20
	Keep           = 60 * 24 * time.Hour
)

// Group is a cgroup memory snapshot from one existing iowatch detail pass.
type Group struct {
	Path        string
	Anon        int64
	Swap        int64
	AnonMissing bool // memory.stat did not contain an anon counter
	SwapMissing bool // no comparable reading, even if the next value is positive
	Session     bool
}

// Change is an in-memory delta. It is consumed immediately and never persisted as a time series.
type Change struct {
	Path      string
	Session   bool
	Anon      int64
	OtherSwap int64
	Sessions  int
	Candidate bool
	Process   string
}

// Interval shares one sorted list of positive swap deltas across all candidates.
// The candidate's own path is excluded when computing totals and pairwise matches.
type Interval struct {
	At      time.Time
	Changes []Change
	Swaps   []swapGrowth
	present map[string]bool // directory names, independent of counter availability
}

// IncludeDirectory retains a directory seen by the walk even when its counters
// could not be read. Called before the interval is handed to the aggregator.
func (in *Interval) IncludeDirectory(path string) {
	in.present[path] = true
}

type swapGrowth struct {
	path  string
	bytes int64
}

// Tracker compares consecutive snapshots. Its first sample only seeds state.
type Tracker struct {
	previous map[string]Group
	swapMin  int64
	anonMin  int64
}

func NewTracker(swapMin, anonMin int64) Tracker {
	if swapMin <= 0 {
		swapMin = DefaultSwapMin
	}
	if anonMin <= 0 {
		anonMin = DefaultAnonMin
	}
	return Tracker{swapMin: swapMin, anonMin: anonMin}
}

// Reset breaks the sequence after a failed detail pass without changing thresholds.
func (t *Tracker) Reset() { t.previous = nil }

// Sample advances the baseline on every tick, including intervals without swap growth.
func (t *Tracker) Sample(at time.Time, groups []Group) *Interval {
	previous := t.previous
	t.previous = make(map[string]Group, len(groups))
	// Only Aggregate.Add knows which passes succeeded. Even a quiet pass
	// carries the current paths, so a discarded interval cannot lose a removal.
	out := &Interval{At: at, present: make(map[string]bool, len(groups))}
	var total int64
	for _, g := range groups {
		out.present[g.Path] = true
		if g.SwapMissing || g.AnonMissing {
			continue // the directory exists, but neither counter is a baseline
		}
		t.previous[g.Path] = g
		old, ok := previous[g.Path]
		if !ok || g.Swap <= old.Swap {
			continue
		}
		delta := g.Swap - old.Swap
		total += delta
		out.Swaps = append(out.Swaps, swapGrowth{g.Path, delta})
	}
	if total >= t.swapMin {
		t.collectChanges(out, previous, total)
	}
	if len(out.Changes) == 0 {
		out.Swaps = nil
	}
	return out
}

func (t *Tracker) collectChanges(out *Interval, previous map[string]Group, total int64) {
	slices.SortFunc(out.Swaps, func(a, b swapGrowth) int { return cmp.Compare(a.path, b.path) })
	for _, candidate := range t.previous {
		old, ok := previous[candidate.Path]
		if !ok {
			continue
		}
		otherSwap, otherSessions := total, len(out.Swaps)
		if candidate.Swap > old.Swap {
			otherSwap -= candidate.Swap - old.Swap
			otherSessions--
		}
		if otherSwap < t.swapMin {
			continue
		}
		anonDelta := candidate.Anon - old.Anon
		if anonDelta == 0 {
			continue
		}
		out.Changes = append(out.Changes, Change{Path: candidate.Path, Session: candidate.Session, Anon: anonDelta,
			OtherSwap: otherSwap, Sessions: otherSessions, Candidate: anonDelta >= t.anonMin})
	}
	slices.SortFunc(out.Changes, func(a, b Change) int { return cmp.Compare(a.Path, b.Path) })
}

// A match keeps only the contribution needed to cut a freeze window inside an hour.
// The hourly totals alone cannot separate two contributions on opposite sides of a freeze.
type match struct {
	At      int64  `json:"at"`               // Unix nanoseconds
	Sample  int    `json:"sample,omitempty"` // 1-based index in Hour.Swaps, zero for old data
	Bytes   int64  `json:"bytes"`
	Process string `json:"process,omitempty"`
}

// Row is an hourly aggregate for one cgroup/session; Process is the latest nonempty source name.
type Row struct {
	Cgroup    string  `json:"cgroup"`
	Process   string  `json:"process,omitempty"`
	Session   bool    `json:"session,omitempty"`
	Anon      int64   `json:"anon"`
	Swap      int64   `json:"swap"`
	Matched   int64   `json:"matched_swap"`
	Intervals int     `json:"intervals"`
	Sessions  int     `json:"sessions"` // count in the last qualifying interval
	Matches   []match `json:"matches,omitempty"`
}

type Hour struct {
	At   time.Time `json:"at"`
	Rows []Row     `json:"rows"`
	// Store paths once per hour and the deltas once per qualifying sample,
	// even when many candidates grew together. Each pair is [path index, bytes].
	SwapPaths []string     `json:"swap_paths,omitempty"`
	Swaps     [][][2]int64 `json:"swaps,omitempty"`
	// Last disappearance per path in this hour, even before the first match.
	SwapGaps map[string]int64 `json:"swap_gaps,omitempty"`
	// Only on disk, once in the last hour of the file.
	Present []string `json:"present,omitempty"`
}

func (h *Hour) addSwaps(growth []swapGrowth) int {
	deltas := make([][2]int64, len(growth))
	for i, g := range growth {
		index := slices.Index(h.SwapPaths, g.path)
		if index < 0 {
			index = len(h.SwapPaths)
			h.SwapPaths = append(h.SwapPaths, g.path)
		}
		deltas[i] = [2]int64{int64(index), g.bytes}
	}
	h.Swaps = append(h.Swaps, deltas)
	return len(h.Swaps)
}

// Aggregate retains hourly totals and the timing of recent matches.
type Aggregate struct {
	Hours       []Hour `json:"hours"`
	known       map[candidateKey]struct{}
	present     map[string]bool // last successful pass
	presentAt   time.Time
	gaps        map[string]int64
	gapRevision map[string]uint64 // disappearance not yet acknowledged by a successful save
	revision    uint64
	saved       atomic.Uint64
}

type candidateKey struct {
	cgroup  string
	session bool
}

func NewAggregate() *Aggregate { return &Aggregate{known: make(map[candidateKey]struct{})} }

func rowKey(a, b Row) int {
	return compareCandidates(candidateKey{a.Cgroup, a.Session}, candidateKey{b.Cgroup, b.Session})
}

func compareCandidates(a, b candidateKey) int {
	if n := cmp.Compare(a.cgroup, b.cgroup); n != 0 {
		return n
	}
	if a.session == b.session {
		return 0
	}
	if a.session {
		return 1
	}
	return -1
}

// Add folds one eligible interval into its hour. Negative anon deltas adjust an existing row's net.
func (a *Aggregate) Add(in *Interval) {
	if in == nil {
		return
	}
	if in.present != nil {
		a.reconcile(in.At, in.present)
	}
	if len(in.Changes) == 0 {
		return
	}
	if a.known == nil {
		a.rebuildKnown()
	}
	hour := in.At.Truncate(time.Hour)
	index := slices.IndexFunc(a.Hours, func(h Hour) bool { return h.At.Equal(hour) })
	var h *Hour
	if index >= 0 {
		h = &a.Hours[index]
	}
	changed := false
	sample := 0
	for _, change := range in.Changes {
		row := Row{Cgroup: change.Path, Session: change.Session}
		key := candidateKey{cgroup: change.Path, session: change.Session}
		at := -1
		if h != nil {
			at = slices.IndexFunc(h.Rows, func(x Row) bool { return rowKey(x, row) == 0 })
		}
		if at < 0 {
			_, known := a.known[key]
			if !change.Candidate && !known {
				continue
			}
			if h == nil {
				a.Hours = append(a.Hours, Hour{At: hour})
				h = &a.Hours[len(a.Hours)-1]
			}
			h.Rows = append(h.Rows, row)
			at = len(h.Rows) - 1
		}
		if change.Candidate {
			a.known[key] = struct{}{}
		}
		x := &h.Rows[at]
		x.Anon += change.Anon
		if change.Process != "" {
			x.Process = change.Process
		}
		if change.Candidate {
			if sample == 0 && len(in.Swaps) > 0 {
				sample = h.addSwaps(in.Swaps)
			}
			x.Swap += change.OtherSwap
			matched := min(change.Anon, change.OtherSwap)
			x.Matched += matched
			x.Matches = append(x.Matches, match{At: in.At.UnixNano(), Sample: sample, Bytes: matched, Process: change.Process})
			x.Intervals++
			x.Sessions = change.Sessions
		}
		changed = true
	}
	if h != nil {
		slices.SortFunc(h.Rows, rowKey)
	}
	if a.prune(in.At.Add(-Keep)) {
		changed = true
	}
	if changed {
		slices.SortFunc(a.Hours, func(x, y Hour) int { return x.At.Compare(y.At) })
		a.revision++
	}
}

// Only accepted passes advance directory presence. On startup the persisted
// paths also need checking because the previous walk is no longer available.
func (a *Aggregate) reconcile(at time.Time, present map[string]bool) {
	previous := a.present
	a.present, a.presentAt = present, at
	// An addition alone also matters if the service stops before a gap.
	if len(previous) < len(present) {
		a.revision++
	}
	missing := make(map[string]int64)
	for path := range previous {
		if !present[path] {
			missing[path] = at.UnixNano()
		}
	}
	if previous != nil && len(missing) == 0 {
		return
	}
	// Clearing a name leaves the other path indices and candidate totals intact.
	for _, h := range a.Hours {
		for i, path := range h.SwapPaths {
			if path != "" && !present[path] {
				h.SwapPaths[i] = ""
				missing[path] = at.UnixNano()
			}
		}
	}
	if len(missing) == 0 {
		return
	}
	// Record the gap in its own hour, including when no candidate has ever
	// matched this path. A later match may share a freeze window with the gap.
	hour := at.Truncate(time.Hour)
	i, found := slices.BinarySearchFunc(a.Hours, hour, func(h Hour, at time.Time) int { return h.At.Compare(at) })
	if !found {
		a.Hours = slices.Insert(a.Hours, i, Hour{At: hour})
	}
	h := &a.Hours[i]
	if h.SwapGaps == nil {
		h.SwapGaps = make(map[string]int64)
	}
	maps.Copy(h.SwapGaps, missing)
	if a.gaps == nil {
		a.gaps = make(map[string]int64)
	}
	maps.Copy(a.gaps, missing)
	a.revision++
	if a.gapRevision == nil {
		a.gapRevision = make(map[string]uint64)
	}
	for path := range missing {
		a.gapRevision[path] = a.revision
	}
}

func (a *Aggregate) prune(since time.Time) bool {
	cut := sort.Search(len(a.Hours), func(i int) bool { return !a.Hours[i].At.Before(since) })
	if cut == 0 {
		return false
	}
	a.Hours = slices.Delete(a.Hours, 0, cut)
	a.rebuildKnown()
	return true
}

func (a *Aggregate) rebuildKnown() {
	a.known = make(map[candidateKey]struct{})
	for _, hour := range a.Hours {
		for _, row := range hour.Rows {
			if row.Intervals > 0 {
				a.known[candidateKey{cgroup: row.Cgroup, session: row.Session}] = struct{}{}
			}
		}
	}
}

func (a *Aggregate) Dirty() bool { return a != nil && a.revision > a.saved.Load() }

// Snapshot clones compact state so serialization and disk I/O can run outside the sampling loop.
func (a *Aggregate) Snapshot() (*Aggregate, uint64) {
	if a == nil {
		return nil, 0
	}
	copy := NewAggregate()
	copy.revision = a.revision
	copy.gaps = maps.Clone(a.gaps)
	copy.present, copy.presentAt = maps.Clone(a.present), a.presentAt
	for key := range a.known {
		copy.known[key] = struct{}{}
	}
	copy.Hours = make([]Hour, len(a.Hours))
	for i, hour := range a.Hours {
		copy.Hours[i] = Hour{At: hour.At, Rows: slices.Clone(hour.Rows),
			SwapPaths: slices.Clone(hour.SwapPaths), Swaps: slices.Clone(hour.Swaps), SwapGaps: maps.Clone(hour.SwapGaps)}
		for j, deltas := range hour.Swaps {
			copy.Hours[i].Swaps[j] = slices.Clone(deltas)
		}
		for j := range hour.Rows {
			copy.Hours[i].Rows[j].Matches = slices.Clone(hour.Rows[j].Matches)
		}
	}
	return copy, a.revision
}

// MarkSaved acknowledges only the snapshot version that reached disk.
func (a *Aggregate) MarkSaved(revision uint64) {
	for current := a.saved.Load(); revision > current; current = a.saved.Load() {
		if a.saved.CompareAndSwap(current, revision) {
			return
		}
	}
}

func (a *Aggregate) Prune(now time.Time) {
	if a.prune(now.Add(-Keep)) {
		a.revision++
	}
	// Keep one spare hour for snapshot collection after the end of the 24 h window.
	since := now.Add(-25 * time.Hour).Truncate(time.Hour)
	maps.DeleteFunc(a.gaps, func(_ string, at int64) bool { return at < since.UnixNano() })
	saved := a.saved.Load()
	maps.DeleteFunc(a.gapRevision, func(path string, rev uint64) bool { return rev <= saved || a.gaps[path] == 0 })
	for j := range a.Hours {
		h := &a.Hours[j]
		if !h.At.Before(since) {
			break
		}
		if len(h.SwapGaps) > 0 {
			a.revision++
		}
		h.SwapPaths, h.Swaps, h.SwapGaps = nil, nil, nil
		for i := range h.Rows {
			if h.Rows[i].Matches != nil {
				h.Rows[i].Matches = nil
				a.revision++
			}
		}
	}
	a.Hours = slices.DeleteFunc(a.Hours, func(h Hour) bool { return len(h.Rows) == 0 && len(h.SwapGaps) == 0 })
}

// Save atomically replaces the compact aggregate file.
func Save(path string, a *Aggregate) error {
	if a == nil {
		return errors.New("нет сводки вытеснений")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("папка сводки вытеснений: %w", err)
	}
	f, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*.tmp")
	if err != nil {
		return fmt.Errorf("временный файл сводки вытеснений: %w", err)
	}
	tmp := f.Name()
	w := bufio.NewWriterSize(f, 64<<10)
	sw := jsonstream.New(w)
	// Keep the array format readable by older versions. Prune removes
	// the metadata-only hour on load when there were no matches or gaps.
	hours := a.Hours
	if len(a.present) > 0 {
		hours = slices.Clone(hours)
		if len(hours) == 0 {
			hours = []Hour{{At: a.presentAt.Truncate(time.Hour)}}
		}
		hours[len(hours)-1].Present = slices.Sorted(maps.Keys(a.present))
	}
	werr := jsonstream.List(sw, hours)
	if werr == nil {
		werr = sw.Err()
	}
	if werr == nil {
		_, werr = w.WriteString("\n")
	}
	if werr == nil {
		werr = w.Flush()
	}
	if werr == nil {
		werr = f.Sync()
	}
	werr = errors.Join(werr, f.Close())
	if werr == nil {
		werr = os.Chmod(tmp, 0o600)
	}
	if werr == nil {
		werr = os.Rename(tmp, path)
	}
	if werr != nil {
		return fmt.Errorf("записать сводку вытеснений: %w", errors.Join(werr, os.Remove(tmp)))
	}
	a.MarkSaved(a.revision)
	return nil
}

// CleanupTemps removes abandoned atomic-save files. It is intended for daemon startup only.
func CleanupTemps(path string) error {
	pattern := filepath.Join(filepath.Dir(path), filepath.Base(path)+".*.tmp")
	tmps, err := filepath.Glob(pattern)
	if err != nil {
		return fmt.Errorf("найти временные сводки вытеснений: %w", err)
	}
	var failures []error
	for _, tmp := range tmps {
		if err := os.Remove(tmp); err != nil && !errors.Is(err, os.ErrNotExist) {
			failures = append(failures, fmt.Errorf("удалить временную сводку %s: %w", tmp, err))
		}
	}
	return errors.Join(failures...)
}

// Load reads an aggregate copy and drops hours outside the retention window.
func Load(path string, now time.Time) (*Aggregate, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return NewAggregate(), nil
	}
	if err != nil {
		return nil, fmt.Errorf("прочитать сводку вытеснений: %w", err)
	}
	a := NewAggregate()
	if err := json.Unmarshal(b, &a.Hours); err != nil {
		return nil, fmt.Errorf("разобрать сводку вытеснений: %w", err)
	}
	slices.SortFunc(a.Hours, func(x, y Hour) int { return x.At.Compare(y.At) })
	a.gaps = make(map[string]int64)
	if len(a.Hours) > 0 {
		last := &a.Hours[len(a.Hours)-1]
		if len(last.Present) > 0 {
			a.presentAt = last.At
			a.present = make(map[string]bool, len(last.Present))
			for _, path := range last.Present {
				a.present[path] = true
			}
			last.Present = nil
		}
	}
	for _, h := range a.Hours {
		for path, at := range h.SwapGaps {
			a.gaps[path] = max(a.gaps[path], at)
		}
	}
	a.Prune(now)
	for i := range a.Hours {
		slices.SortFunc(a.Hours[i].Rows, rowKey)
	}
	a.rebuildKnown()
	return a, nil
}

// Victim records a pairwise coincidence, not an allocation. Two victims can
// both coincide with the same anon growth, so these amounts must not be added.
type Victim struct {
	Cgroup  string    `json:"cgroup"`
	Matched int64     `json:"matched_swap"`
	At      time.Time `json:"at"` // last contribution for this pair
}

// TimedRow represents one candidate across the window, with its latest qualifying sample.
type TimedRow struct {
	Cgroup  string    `json:"cgroup"`
	Process string    `json:"process,omitempty"`
	Session bool      `json:"session,omitempty"`
	Victims []Victim  `json:"victims,omitempty"`
	Matched int64     `json:"matched_swap"`
	At      time.Time `json:"at,omitzero"`
}

// TimedRows ranks matches in [since, until]. The flag marks skipped
// contributions from overlapping hours with no individual timestamps.
func (a *Aggregate) TimedRows(since, until time.Time, top int) ([]TimedRow, bool) {
	return a.timedRows(since, until, top, victimFilter{}, nil)
}

// FreezeGaps follows one expanding freeze window. A disappearance on either
// side must survive a later disappearance of the same path in the aggregate.
type FreezeGaps struct {
	SwapInGaps  map[string]bool  `json:"swapin_gaps,omitempty"`  // inside (from, to]
	SwapInAfter map[string]int64 `json:"swapin_after,omitempty"` // last at or before from, Unix ns
	SwapInNext  map[string]int64 `json:"swapin_next,omitempty"`  // first after to, Unix ns
}

// RememberGaps also keeps gaps within reach of a late extension, even when
// the path has no swap-in yet. Older gaps only need backing up until the
// aggregate containing the cleared paths is on disk.
func (a *Aggregate) RememberGaps(since, from, to time.Time, extension time.Duration, g *FreezeGaps) {
	if a == nil {
		return // cases can be saved without a running collector
	}
	saved := a.saved.Load()
	left, right := from.Add(-extension).UnixNano(), to.Add(extension).UnixNano()
	for path, gap := range a.gaps {
		switch {
		case gap > right || gap < since.UnixNano() || g.SwapInGaps[path]:
			continue
		case gap > to.UnixNano():
			if g.SwapInNext == nil {
				g.SwapInNext = make(map[string]int64)
			}
			if next, ok := g.SwapInNext[path]; !ok || gap < next {
				g.SwapInNext[path] = gap
			}
		case gap > from.UnixNano():
			if g.SwapInGaps == nil {
				g.SwapInGaps = make(map[string]bool)
			}
			g.SwapInGaps[path] = true
		case gap > left || a.gapRevision[path] > saved:
			if g.SwapInAfter == nil {
				g.SwapInAfter = make(map[string]int64)
			}
			g.SwapInAfter[path] = max(g.SwapInAfter[path], gap)
		}
	}
}

// ContinuousSwapIn applies all recorded gaps once, against the actual window.
// Keep the raw pages intact for reporting and subsequent extensions.
func (g *FreezeGaps) ContinuousSwapIn(from, to time.Time, swapIn map[string]int64) map[string]int64 {
	paths := make(map[string]int64, len(swapIn))
	for path, pages := range swapIn {
		next, hasNext := g.SwapInNext[path]
		if g.SwapInGaps[path] || g.SwapInAfter[path] > from.UnixNano() || hasNext && next <= to.UnixNano() {
			continue
		}
		paths[path] = pages
	}
	return paths
}

// FreezeRows keeps all candidates until the caller has selected the ones
// linked to swap-in in this freeze. Display names can merge unrelated scopes.
// saved must be from the same [since, until] window.
func (a *Aggregate) FreezeRows(since, until time.Time, swapIn map[string]int64, saved ...TimedRow) ([]TimedRow, bool) {
	return a.FreezeRowsAfter(since, until, swapIn, nil, saved...)
}

// FreezeRowsAfter also rejects individual contributions from an earlier
// instance of a path when the aggregate on disk predates its disappearance.
func (a *Aggregate) FreezeRowsAfter(since, until time.Time, swapIn, after map[string]int64, saved ...TimedRow) ([]TimedRow, bool) {
	if swapIn == nil {
		swapIn = map[string]int64{}
	}
	return a.timedRows(since, until, -1, victimFilter{swapIn, after}, saved)
}

type victimFilter struct {
	pages map[string]int64
	after map[string]int64
}

func (f victimFilter) allows(path string, at int64) bool {
	if f.pages == nil {
		return true // general ranking
	}
	gap, lost := f.after[path]
	return f.pages[path] > 0 && (!lost || at > gap)
}

func (a *Aggregate) timedRows(since, until time.Time, top int, filter victimFilter, saved []TimedRow) ([]TimedRow, bool) {
	byKey := make(map[candidateKey]TimedRow)
	pairs := make(map[candidateKey]map[string]Victim)
	missing := false
	for hi := range a.Hours {
		h := &a.Hours[hi]
		if h.At.After(until) || !h.At.Add(time.Hour).After(since) {
			continue
		}
		hourMissing := addFreezeHour(h, since, until, filter, byKey, pairs)
		missing = missing || hourMissing
	}
	// Cases and the aggregate are written independently. A missing or
	// smaller total can come from an older file after a failed save.
	// Keep the better reading rather than summing overlapping intervals.
	for _, old := range saved {
		if old.At.IsZero() {
			missing = true
			continue
		}
		key := candidateKey{old.Cgroup, old.Session}
		// A disappearance after the freeze can clear a victim from the
		// aggregate without changing the candidate's total or time.
		mergeSavedVictims(pairs, key, filter, old.Victims)
		current, ok := byKey[key]
		if !ok || current.Matched < old.Matched || current.At.Before(old.At) {
			old.Victims = nil
			byKey[key] = old
		}
	}
	rows := make([]TimedRow, 0, len(byKey))
	for key, row := range byKey {
		for _, v := range pairs[key] {
			row.Victims = append(row.Victims, v)
		}
		slices.SortFunc(row.Victims, func(a, b Victim) int {
			if n := cmp.Compare(b.Matched, a.Matched); n != 0 {
				return n
			}
			return cmp.Compare(a.Cgroup, b.Cgroup)
		})
		rows = append(rows, row)
	}
	slices.SortFunc(rows, func(a, b TimedRow) int {
		if n := cmp.Compare(b.Matched, a.Matched); n != 0 {
			return n
		}
		return compareCandidates(candidateKey{a.Cgroup, a.Session}, candidateKey{b.Cgroup, b.Session})
	})
	if top >= 0 && len(rows) > top {
		rows = rows[:top]
	}
	return rows, missing
}

func mergeSavedVictims(pairs map[candidateKey]map[string]Victim, key candidateKey, filter victimFilter, saved []Victim) {
	for _, v := range saved {
		if !filter.allows(v.Cgroup, v.At.UnixNano()) {
			continue
		}
		if pairs[key] == nil {
			pairs[key] = make(map[string]Victim)
		}
		current, ok := pairs[key][v.Cgroup]
		if !ok || current.Matched < v.Matched || current.At.Before(v.At) {
			pairs[key][v.Cgroup] = v
		}
	}
}

func addFreezeHour(h *Hour, since, until time.Time, filter victimFilter, byKey map[candidateKey]TimedRow, pairs map[candidateKey]map[string]Victim) bool {
	missing := false
	for ri := range h.Rows {
		r := &h.Rows[ri]
		missing = missing || r.Intervals > len(r.Matches)
		key := candidateKey{r.Cgroup, r.Session}
		for mi := range r.Matches {
			addFreezeMatch(h, r, &r.Matches[mi], key, since, until, filter, byKey, pairs)
		}
	}
	return missing
}

func addFreezeMatch(h *Hour, row *Row, match *match, key candidateKey, since, until time.Time, filter victimFilter, byKey map[candidateKey]TimedRow, pairs map[candidateKey]map[string]Victim) {
	at := time.Unix(0, match.At)
	if at.Before(since) || at.After(until) {
		return
	}
	current := byKey[key]
	current.Cgroup, current.Session = row.Cgroup, row.Session
	current.Matched += match.Bytes
	if at.After(current.At) {
		current.At, current.Process = at, match.Process
	}
	byKey[key] = current
	if match.Sample <= 0 || match.Sample > len(h.Swaps) {
		return // pre-collector contribution
	}
	addFreezeVictims(h, row, match, key, at, filter, pairs)
}

func addFreezeVictims(h *Hour, row *Row, match *match, key candidateKey, at time.Time, filter victimFilter, pairs map[candidateKey]map[string]Victim) {
	if pairs[key] == nil {
		pairs[key] = make(map[string]Victim)
	}
	for di := range h.Swaps[match.Sample-1] {
		delta := h.Swaps[match.Sample-1][di]
		if delta[0] < 0 || delta[0] >= int64(len(h.SwapPaths)) {
			continue
		}
		path := h.SwapPaths[delta[0]]
		if path == "" || path == row.Cgroup || !filter.allows(path, match.At) {
			continue
		}
		victim := pairs[key][path]
		victim.Cgroup = path
		// match.Bytes already caps anon by the sum of other positive deltas.
		victim.Matched += min(match.Bytes, delta[1])
		if at.After(victim.At) {
			victim.At = at
		}
		pairs[key][path] = victim
	}
}

// Report ranks candidates by the part of other cgroups' swap coincident with anon growth.
type Report struct {
	Rows []Row
	Bad  int
	From time.Time
	To   time.Time
}

func (a *Aggregate) Report(since time.Time, top int) Report {
	byKey := map[string]*Row{}
	var from, to time.Time
	for _, h := range a.Hours {
		if h.At.Before(since.Truncate(time.Hour)) {
			continue
		}
		includedHour := false
		for _, x := range h.Rows {
			includedHour = includedHour || x.Intervals > 0
			key := Key(x.Cgroup, x.Session)
			r := byKey[key]
			if r == nil {
				copy := x
				copy.Matches = nil
				r = &copy
				byKey[key] = r
			} else {
				r.Anon += x.Anon
				r.Swap += x.Swap
				r.Matched += x.Matched
				r.Intervals += x.Intervals
				if x.Intervals > 0 {
					r.Sessions = x.Sessions
				}
				if x.Process != "" {
					r.Process = x.Process
				}
			}
		}
		if includedHour {
			if from.IsZero() || h.At.Before(from) {
				from = h.At
			}
			if to.IsZero() || h.At.After(to) {
				to = h.At
			}
		}
	}
	r := Report{From: from, To: to}
	for _, row := range byKey {
		if row.Intervals > 0 {
			r.Rows = append(r.Rows, *row)
		}
	}
	slices.SortFunc(r.Rows, func(a, b Row) int {
		if n := cmp.Compare(b.Matched, a.Matched); n != 0 {
			return n
		}
		return rowKey(a, b)
	})
	if top >= 0 && len(r.Rows) > top {
		r.Rows = r.Rows[:top]
	}
	return r
}

// Print shows aggregate-hour range and ranks rows by swap coincident with anon growth.
func (r Report) Print(w io.Writer) error {
	if _, err := fmt.Fprintln(w, "Одновременный рост anon — кандидаты, не доказанная причина."); err != nil {
		return fmt.Errorf("заголовок отчёта кандидатов: %w", err)
	}
	if r.From.IsZero() {
		if _, err := fmt.Fprintln(w, "Период агрегатов: нет данных"); err != nil {
			return fmt.Errorf("период отчёта кандидатов: %w", err)
		}
	} else if _, err := fmt.Fprintf(w, "Период агрегатов: %s — %s\n", r.From.Format("2006-01-02 15:04"), r.To.Add(time.Hour).Format("2006-01-02 15:04")); err != nil {
		return fmt.Errorf("период отчёта кандидатов: %w", err)
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	if _, err := fmt.Fprintln(tw, "кандидат (cgroup)\tпроцесс с наибольшим RssAnon\tчистый прирост anon\tсвоп групп, совпавший с ростом anon\tприрост swap других групп\tинтервалов\tгрупп в последнем интервале"); err != nil {
		return fmt.Errorf("шапка таблицы кандидатов: %w", err)
	}
	if len(r.Rows) == 0 {
		if _, err := fmt.Fprintln(tw, "кандидатов за период нет\t—\t—\t—\t—\t0\t0"); err != nil {
			return fmt.Errorf("строка пустого отчёта кандидатов: %w", err)
		}
	}
	for _, x := range r.Rows {
		name := x.Cgroup
		if x.Session {
			name += " [сессия]"
		}
		process := x.Process
		if process == "" {
			process = "—"
		}
		if _, err := fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%d\t%d\n", name, process, policy.HumanBytes(x.Anon), policy.HumanBytes(x.Matched), policy.HumanBytes(x.Swap), x.Intervals, x.Sessions); err != nil {
			return fmt.Errorf("строка кандидата %s: %w", name, err)
		}
	}
	if err := tw.Flush(); err != nil {
		return fmt.Errorf("таблица кандидатов: %w", err)
	}
	if r.Bad > 0 {
		_, err := fmt.Fprintf(w, "битых записей: %d\n", r.Bad)
		if err != nil {
			return fmt.Errorf("счётчик битых записей: %w", err)
		}
	}
	return nil
}

// Key identifies an hourly candidate independently of its changing process-name attribute.
func Key(cgroup string, session bool) string {
	return strings.Join([]string{cgroup, fmt.Sprint(session)}, "\x00")
}
