// Package evictors finds cgroups whose anon growth coincides with swap growth in other user cgroups.
package evictors

import (
	"bufio"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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

// Instance identifies a cgroup v2 directory within one boot.
type Instance struct {
	Inode uint64 `json:"inode"`
}

// Group is a cgroup memory snapshot from one existing iowatch detail pass.
type Group struct {
	Path        string
	Instance    Instance
	Anon        int64
	Swap        int64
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
}

type victimKey struct {
	path     string
	instance Instance
}

type swapGrowth struct {
	victimKey
	bytes int64
}

// Tracker compares consecutive snapshots; its first sample seeds state without an event.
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

// Sample advances the baseline on every tick, including intervals without swap growth.
func (t *Tracker) Sample(at time.Time, groups []Group) *Interval {
	previous := t.previous
	t.previous = make(map[string]Group, len(groups))
	out := &Interval{At: at}
	var total int64
	for _, g := range groups {
		t.previous[g.Path] = g
		old, ok := previous[g.Path]
		if !ok || old.Instance != g.Instance || old.SwapMissing || g.SwapMissing || g.Swap <= old.Swap {
			continue
		}
		delta := g.Swap - old.Swap
		total += delta
		out.Swaps = append(out.Swaps, swapGrowth{victimKey{g.Path, g.Instance}, delta})
	}
	if total < t.swapMin {
		return nil
	}
	slices.SortFunc(out.Swaps, func(a, b swapGrowth) int { return cmp.Compare(a.path, b.path) })
	for _, candidate := range groups {
		old, ok := previous[candidate.Path]
		ok = ok && old.Instance == candidate.Instance
		otherSwap, otherSessions := total, len(out.Swaps)
		if ok && !old.SwapMissing && !candidate.SwapMissing && candidate.Swap > old.Swap {
			otherSwap -= candidate.Swap - old.Swap
			otherSessions--
		}
		if otherSwap < t.swapMin {
			continue
		}
		anonDelta := candidate.Anon
		if ok {
			anonDelta -= old.Anon
		}
		if anonDelta == 0 {
			continue
		}
		out.Changes = append(out.Changes, Change{Path: candidate.Path, Session: candidate.Session, Anon: anonDelta,
			OtherSwap: otherSwap, Sessions: otherSessions, Candidate: anonDelta >= t.anonMin})
	}
	if len(out.Changes) == 0 {
		return nil
	}
	slices.SortFunc(out.Changes, func(a, b Change) int { return cmp.Compare(a.Path, b.Path) })
	return out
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
	SwapBootID string       `json:"swap_boot_id,omitempty"`
	SwapPaths  []string     `json:"swap_paths,omitempty"`
	SwapIDs    []Instance   `json:"swap_ids,omitempty"` // parallel to SwapPaths, absent in older hours
	Swaps      [][][2]int64 `json:"swaps,omitempty"`
}

func (h *Hour) victim(i int) victimKey {
	key := victimKey{path: h.SwapPaths[i]}
	if i < len(h.SwapIDs) {
		key.instance = h.SwapIDs[i]
	}
	return key
}

func (h *Hour) victimIndex(key victimKey) int {
	for i := range h.SwapPaths {
		if h.victim(i) == key {
			return i
		}
	}
	// An hour loaded from an older daemon may already have path-only entries.
	for len(h.SwapIDs) < len(h.SwapPaths) {
		h.SwapIDs = append(h.SwapIDs, Instance{})
	}
	h.SwapPaths = append(h.SwapPaths, key.path)
	h.SwapIDs = append(h.SwapIDs, key.instance)
	return len(h.SwapPaths) - 1
}

func (h *Hour) addSwaps(growth []swapGrowth) int {
	deltas := make([][2]int64, len(growth))
	for i, g := range growth {
		index := h.victimIndex(g.victimKey)
		deltas[i] = [2]int64{int64(index), g.bytes}
	}
	h.Swaps = append(h.Swaps, deltas)
	return len(h.Swaps)
}

// Aggregate retains hourly totals and the timing of recent matches.
type Aggregate struct {
	Hours    []Hour `json:"hours"`
	bootID   string
	known    map[candidateKey]struct{}
	revision uint64
	saved    atomic.Uint64
}

type candidateKey struct {
	cgroup  string
	session bool
}

func NewAggregate() *Aggregate { return &Aggregate{known: make(map[candidateKey]struct{})} }

// StartBoot scopes saved inode numbers to this kernel boot. Keep historical
// totals and paths even when the previous boot is unknown or different.
func (a *Aggregate) StartBoot(id string) {
	a.bootID = id
	for i := range a.Hours {
		h := &a.Hours[i]
		if id == "" || h.SwapBootID != id {
			h.SwapIDs = nil
			h.SwapBootID = ""
		}
	}
}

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
				h.SwapBootID = a.bootID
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
	copy.bootID = a.bootID
	copy.revision = a.revision
	for key := range a.known {
		copy.known[key] = struct{}{}
	}
	copy.Hours = make([]Hour, len(a.Hours))
	for i, hour := range a.Hours {
		copy.Hours[i] = Hour{At: hour.At, Rows: slices.Clone(hour.Rows), SwapBootID: hour.SwapBootID,
			SwapPaths: slices.Clone(hour.SwapPaths), SwapIDs: slices.Clone(hour.SwapIDs), Swaps: slices.Clone(hour.Swaps)}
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
	for j := range a.Hours {
		h := &a.Hours[j]
		if !h.At.Before(since) {
			break
		}
		h.SwapBootID = ""
		h.SwapPaths, h.SwapIDs, h.Swaps = nil, nil, nil
		for i := range h.Rows {
			if h.Rows[i].Matches != nil {
				h.Rows[i].Matches = nil
				a.revision++
			}
		}
	}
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
	werr := jsonstream.List(sw, a.Hours)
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
	Instance Instance  `json:"instance,omitzero"`
	Cgroup   string    `json:"cgroup"`
	Matched  int64     `json:"matched_swap"`
	At       time.Time `json:"at"` // last contribution for this pair
}

// TimedRow represents one candidate across the window, with its latest qualifying sample.
type TimedRow struct {
	Cgroup, Process string
	Session         bool
	Matched         int64
	At              time.Time
	Victims         []Victim
}

func (h *Hour) addVictims(pairs map[victimKey]Victim, m match, at time.Time, candidate string, swapIn map[string][]Instance) {
	if m.Sample <= 0 || m.Sample > len(h.Swaps) {
		return
	}
	for _, d := range h.Swaps[m.Sample-1] {
		if d[0] < 0 || d[0] >= int64(len(h.SwapPaths)) {
			continue
		}
		key := h.victim(int(d[0]))
		if key.path == candidate {
			continue
		}
		// Path-only history is still available in TimedRows, but cannot
		// establish that the group doing swap-in was alive at this match.
		if swapIn != nil && (key.instance.Inode == 0 || !slices.Contains(swapIn[key.path], key.instance)) {
			continue
		}
		v := pairs[key]
		v.Cgroup, v.Instance = key.path, key.instance
		// m.Bytes already caps anon by the sum of other positive deltas.
		v.Matched += min(m.Bytes, d[1])
		if at.After(v.At) {
			v.At = at
		}
		pairs[key] = v
	}
}

// TimedRows ranks matches in [since, until]. The flag marks skipped
// contributions from overlapping hours with no individual timestamps.
func (a *Aggregate) TimedRows(since, until time.Time, top int) ([]TimedRow, bool) {
	return a.timedRows(since, until, top, nil)
}

// FreezeRows keeps all candidates until the caller has selected the ones
// linked to swap-in in this freeze. Display names can merge unrelated scopes.
func (a *Aggregate) FreezeRows(since, until time.Time, swapIn map[string][]Instance) ([]TimedRow, bool) {
	if swapIn == nil {
		swapIn = map[string][]Instance{}
	}
	return a.timedRows(since, until, -1, swapIn)
}

func (a *Aggregate) timedRows(since, until time.Time, top int, swapIn map[string][]Instance) ([]TimedRow, bool) {
	byKey := make(map[candidateKey]TimedRow)
	pairs := make(map[candidateKey]map[victimKey]Victim)
	missing := false
	for _, h := range a.Hours {
		if h.At.After(until) || !h.At.Add(time.Hour).After(since) {
			continue
		}
		for _, r := range h.Rows {
			missing = missing || r.Intervals > len(r.Matches)
			key := candidateKey{r.Cgroup, r.Session}
			for _, m := range r.Matches {
				at := time.Unix(0, m.At)
				if at.Before(since) || at.After(until) {
					continue
				}
				x := byKey[key]
				x.Cgroup, x.Session = r.Cgroup, r.Session
				x.Matched += m.Bytes
				if at.After(x.At) {
					x.At, x.Process = at, m.Process
				}
				byKey[key] = x
				if pairs[key] == nil {
					pairs[key] = make(map[victimKey]Victim)
				}
				h.addVictims(pairs[key], m, at, r.Cgroup, swapIn)
			}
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
			return cmp.Or(cmp.Compare(a.Cgroup, b.Cgroup),
				cmp.Compare(a.Instance.Inode, b.Instance.Inode))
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
