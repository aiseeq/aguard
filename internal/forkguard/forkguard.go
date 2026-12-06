// Package forkguard decides when agent cgroups show process avalanche growth.
package forkguard

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/aiseeq/aguard/internal/cpuwatch"
)

type Unit struct {
	Name, Path              string
	Inode                   uint64
	Current, Max, EventsMax int64
}

type UnitIdentity struct {
	Name  string
	Inode uint64
	Error string
}

type Sample struct {
	At                                                    time.Time
	Units                                                 []Unit
	Skipped                                               []UnitIdentity // dirs that still exist but could not be sampled this pass
	SliceMissing                                          bool
	SliceCurrent, SliceMax, SliceEventsMax, SlicePidsPeak int64
}

type Config struct {
	Window                       time.Duration
	Hard, Floor, Rise, SliceWarn int64
}

const DefaultHard int64 = 3500
const DefaultFloor int64 = 1500

type Decision struct {
	Unit                      Unit
	Reason, Would             string
	Growth                    int64
	TreePID                   int
	TreeName, TreeUnavailable string
	TreeCount                 int
	Hard                      int64
	Stopping                  bool
	Remote                    bool `json:"-"`
}
type Result struct {
	Decisions   []Decision
	Disappeared []Decision
	Lines       []string
	Summary     string
}

type point struct {
	at              time.Time
	current, events int64
}
type unitState struct {
	history                        []point
	decided, reported, wasRelevant bool
	last                           Unit
	lastReason                     string
	qualifying, riseStreak         int
}
type unitKey struct {
	name  string
	inode uint64
}

type Engine struct {
	cfg                                               Config
	units                                             map[unitKey]*unitState
	sliceHistory                                      []point
	sliceWarnAt, aggregateWarnAt                      time.Time
	minute                                            time.Time
	minutePeak                                        int64
	unitPeak                                          Unit
	maxRiseName                                       string
	maxRise, maxRiseCurrent                           int64
	maxRiseStreak, count                              int
	sliceMissing, sliceKnown, seeded                  bool
	minuteSliceMax, minuteSliceEvents, minutePidsPeak int64
	readErrors                                        map[unitKey]string
}

func New(cfg Config) *Engine {
	if cfg.Window <= 0 {
		cfg.Window = 10 * time.Second
	}
	if cfg.Hard <= 0 {
		cfg.Hard = DefaultHard
	}
	if cfg.Floor <= 0 {
		cfg.Floor = DefaultFloor
	}
	if cfg.Rise <= 0 {
		cfg.Rise = 1000
	}
	if cfg.SliceWarn <= 0 {
		cfg.SliceWarn = 80
	}
	return &Engine{cfg: cfg, units: make(map[unitKey]*unitState), readErrors: make(map[unitKey]string)}
}

func (e *Engine) Observe(s Sample) Result {
	res := Result{}
	if e.units == nil {
		e.units = make(map[unitKey]*unitState)
	}
	if e.readErrors == nil {
		e.readErrors = make(map[unitKey]string)
	}
	if e.minute.IsZero() {
		e.minute = s.At.Truncate(time.Minute)
	}
	if !s.At.Truncate(time.Minute).Equal(e.minute) {
		res.Summary = e.summary()
		e.resetMinute(s.At)
	}
	e.observeSlicePresence(s, &res)
	if !s.SliceMissing {
		e.recordSlice(s)
	}
	maxUnitGrowth := e.observeUnits(s, &res)
	e.observeSliceWarnings(s, maxUnitGrowth, &res)
	return res
}

func (e *Engine) observeSlicePresence(s Sample, res *Result) {
	if s.SliceMissing {
		if !e.sliceKnown || !e.sliceMissing {
			res.Lines = append(res.Lines, "forkguard slice missing")
		}
		e.sliceKnown, e.sliceMissing = true, true
	} else {
		if e.sliceKnown && e.sliceMissing {
			res.Lines = append(res.Lines, "forkguard slice appeared")
			e.seeded = true // слайс появился после старта: всё внутри новое, засева нет
		}
		e.sliceKnown, e.sliceMissing = true, false
	}
}

func (e *Engine) recordSlice(s Sample) {
	if s.SliceCurrent > e.minutePeak {
		e.minutePeak = s.SliceCurrent
	}
	if s.SliceMax > 0 {
		e.minuteSliceMax = s.SliceMax
	}
	if s.SliceEventsMax > e.minuteSliceEvents {
		e.minuteSliceEvents = s.SliceEventsMax
	}
	if s.SlicePidsPeak > e.minutePidsPeak {
		e.minutePidsPeak = s.SlicePidsPeak
	}
	e.sliceHistory = appendWindow(e.sliceHistory, point{at: s.At, current: s.SliceCurrent}, s.At, 2*e.cfg.Window)
}

func (e *Engine) observeUnits(s Sample, res *Result) int64 {
	seedPass := !e.seeded && !s.SliceMissing
	seen := make(map[unitKey]bool, len(s.Units)+len(s.Skipped))
	var maxUnitGrowth int64
	for _, u := range s.Units {
		key := unitKey{u.Name, u.Inode}
		seen[key] = true
		e.clearReadError(key)
		d, growth, streak := e.observeUnit(s.At, u, !seedPass && e.seeded)
		if growth > maxUnitGrowth {
			maxUnitGrowth = growth
		}
		if growth > e.maxRise {
			e.maxRise, e.maxRiseName, e.maxRiseCurrent, e.maxRiseStreak = growth, u.Name, u.Current, streak
		}
		if d != nil {
			res.Decisions = append(res.Decisions, *d)
		}
	}
	for _, skip := range s.Skipped {
		key := unitKey{skip.Name, skip.Inode}
		seen[key] = true
		if skip.Inode == 0 {
			for unitID := range e.units {
				if unitID.name == skip.Name {
					seen[unitID] = true
				}
			}
		}
		if skip.Error != "" && e.readErrors[key] != skip.Error {
			res.Lines = append(res.Lines, fmt.Sprintf("forkguard unit read failed: unit=%s error=%q", skip.Name, skip.Error))
			e.readErrors[key] = skip.Error
		}
	}
	for key, st := range e.units {
		if seen[key] {
			continue
		}
		if st.wasRelevant {
			res.Lines = append(res.Lines, fmt.Sprintf("forkguard unit disappeared: unit=%s inode=%d last_current=%d last_max=%d last_events_max=%d", key.name, key.inode, st.last.Current, st.last.Max, st.last.EventsMax))
			// решение (hard или pids.events) было — даже если позже rapid growth перезаписал lastReason: обработчик чистит attempts
			if st.decided {
				res.Disappeared = append(res.Disappeared, Decision{Unit: st.last, Reason: st.lastReason})
			}
		}
		delete(e.units, key)
		delete(e.readErrors, key)
	}
	e.count = len(s.Units) + len(s.Skipped)
	if seedPass {
		e.seeded = true
	}
	return maxUnitGrowth
}

func (e *Engine) clearReadError(key unitKey) {
	delete(e.readErrors, key)
	delete(e.readErrors, unitKey{name: key.name})
}

func (e *Engine) observeSliceWarnings(s Sample, maxUnitGrowth int64, res *Result) {
	if s.SliceMissing {
		return
	}
	if s.SliceMax > 0 && s.SliceCurrent*100 >= s.SliceMax*e.cfg.SliceWarn && (e.sliceWarnAt.IsZero() || s.At.Sub(e.sliceWarnAt) >= time.Minute) {
		res.Lines = append(res.Lines, fmt.Sprintf("forkguard slice warning: current=%d max=%d percent=%d", s.SliceCurrent, s.SliceMax, s.SliceCurrent*100/s.SliceMax))
		e.sliceWarnAt = s.At
	}
	if b, ok := growthBase(e.sliceHistory, s.At, e.cfg.Window); ok && s.At.Sub(e.aggregateWarnAt) >= time.Minute {
		growth := s.SliceCurrent - b.current
		if growth >= e.cfg.Rise && maxUnitGrowth < e.cfg.Rise { // ни один юнит в одиночку не дал rise
			res.Lines = append(res.Lines, fmt.Sprintf("forkguard aggregate growth without one unit: rise=%d window=%s", growth, e.cfg.Window))
			e.aggregateWarnAt = s.At
		}
	}
}

func (e *Engine) observeUnit(at time.Time, u Unit, lateUnit bool) (*Decision, int64, int) {
	key := unitKey{u.Name, u.Inode}
	st := e.units[key]
	newUnit := st == nil
	if newUnit {
		st = &unitState{}
		e.units[key] = st
	}
	prevEvents := int64(-1)
	if len(st.history) > 0 {
		prevEvents = st.history[len(st.history)-1].events
	}
	st.history = appendWindow(st.history, point{at, u.Current, u.EventsMax}, at, 2*e.cfg.Window)
	growth := int64(0)
	if b, ok := growthBase(st.history, at, e.cfg.Window); ok {
		growth = max(0, u.Current-b.current)
	}
	if growth >= e.cfg.Rise {
		st.riseStreak++
	} else {
		st.riseStreak = 0
	}
	if growth >= e.cfg.Rise && u.Current >= e.cfg.Floor {
		st.qualifying++
	} else {
		st.qualifying = 0
	}
	st.last = u
	if u.Current > e.unitPeak.Current {
		e.unitPeak = u
	}
	reason := ""
	switch {
	case u.Current >= e.cfg.Hard:
		reason = "hard threshold"
	case newUnit && lateUnit && u.EventsMax > 0:
		reason = "new unit has pids.events max"
	case prevEvents >= 0 && u.EventsMax > prevEvents:
		reason = "pids.events max increased"
	case st.qualifying >= 2:
		reason = "rapid growth"
	}
	if reason == "" {
		return nil, growth, st.riseStreak
	}
	st.wasRelevant, st.lastReason = true, reason
	if reason == "rapid growth" {
		if st.reported {
			return nil, growth, st.riseStreak
		}
		st.reported = true
	} else {
		if st.decided {
			return nil, growth, st.riseStreak
		}
		st.decided = true
	}
	return &Decision{Unit: u, Reason: reason, Would: Would(u.Name), Growth: growth}, growth, st.riseStreak
}

// growthBase — значение «окно назад»: самая новая точка не моложе window (после паузы опроса — старше, история хранится
// 2×window); такой нет — самая старая. Одна точка — роста нет.
func growthBase(h []point, now time.Time, window time.Duration) (point, bool) {
	if len(h) < 2 {
		return point{}, false
	}
	for j := len(h) - 2; j >= 0; j-- {
		if now.Sub(h[j].at) >= window {
			return h[j], true
		}
	}
	return h[0], true
}

func appendWindow(h []point, p point, now time.Time, retention time.Duration) []point {
	i := 0
	for i < len(h) && now.Sub(h[i].at) > retention {
		i++
	}
	h = append(h[:0], h[i:]...)
	return append(h, p)
}
func (e *Engine) resetMinute(at time.Time) {
	e.minute = at.Truncate(time.Minute)
	e.minutePeak = 0
	e.unitPeak = Unit{}
	e.maxRiseName = ""
	e.maxRise = 0
	e.maxRiseCurrent = 0
	e.maxRiseStreak = 0
	e.count = 0
	e.minuteSliceMax = 0
	e.minuteSliceEvents = 0
	e.minutePidsPeak = 0
}
func (e *Engine) summary() string {
	return fmt.Sprintf("forkguard minute: slice_peak=%d slice_max=%s slice_events_max=%d slice_pids_peak=%d unit_peak=%s:%d window_rise=%s:%d current=%d rise_streak=%d units=%d", e.minutePeak, limitString(e.minuteSliceMax), e.minuteSliceEvents, e.minutePidsPeak, e.unitPeak.Name, e.unitPeak.Current, e.maxRiseName, e.maxRise, e.maxRiseCurrent, e.maxRiseStreak, e.count)
}
func limitString(n int64) string {
	if n == 0 {
		return "max"
	}
	return strconv.FormatInt(n, 10)
}

func (d Decision) LogLine() string {
	verb := "would stop"
	if d.Stopping {
		verb = "stopping"
	}
	line := fmt.Sprintf("forkguard %s: unit=%s current=%d max=%s events_max=%d rise=%d reason=%q", verb, d.Unit.Name, d.Unit.Current, limitString(d.Unit.Max), d.Unit.EventsMax, d.Growth, d.Reason)
	if d.Would != "" {
		line += " action=" + d.Would
	}
	if d.TreePID > 0 {
		line += fmt.Sprintf(" tree_pid=%d tree_root=%s tree_tasks=%d", d.TreePID, d.TreeName, d.TreeCount)
	}
	if d.TreeUnavailable != "" {
		line += fmt.Sprintf(" tree_warning=%q", d.TreeUnavailable)
	}
	return line
}

func Would(name string) string {
	decoded := cpuwatch.UnescapeUnit(name)
	if strings.HasPrefix(decoded, "worker-job-") {
		ids := cpuwatch.JobIDs(name)
		if len(ids) == 1 {
			return "worker stop " + ids[0] + " --other-master"
		}
	}
	if strings.HasPrefix(decoded, "worker-round-") && strings.HasSuffix(decoded, ".service") {
		stem := strings.TrimSuffix(decoded, ".service")
		last := strings.LastIndexByte(stem, '-')
		if last > len("worker-round-") {
			if _, err := strconv.ParseUint(stem[last+1:], 10, 32); err == nil {
				ids := cpuwatch.JobIDs(name)
				if len(ids) == 1 {
					return "worker stop " + ids[0] + " --other-master"
				}
			}
		}
	}
	if strings.HasPrefix(name, "graft-heavy-") && strings.HasSuffix(name, ".scope") {
		return "systemctl --user stop " + name
	}
	return ""
}

// PCWorkerID returns the tree component of an llmark worker scope. The laptop
// resolves that tree to a live worker job before acting.
func PCWorkerID(name string) string {
	if !strings.HasPrefix(name, "worker-") || !strings.HasSuffix(name, ".scope") {
		return ""
	}
	stem := strings.TrimSuffix(strings.TrimPrefix(name, "worker-"), ".scope")
	if before, ok := strings.CutSuffix(stem, "-command"); ok {
		stem = before
	}
	i := strings.LastIndexByte(stem, '.')
	if i < 1 || len(stem)-i != 17 {
		return ""
	}
	for _, c := range stem[i+1:] {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return ""
		}
	}
	return stem[:i]
}
