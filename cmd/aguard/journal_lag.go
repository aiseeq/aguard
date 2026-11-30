package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aiseeq/aguard/internal/iowatch"
	"github.com/aiseeq/akit/proc"
)

// journalLagEvent is the stable public/report representation of a grouped journal delay.
type journalLagEvent struct {
	Start            time.Time `json:"start"`
	End              time.Time `json:"end"`
	MaxLagMS         int64     `json:"max_lag_ms"`
	Lines            int       `json:"lines"`
	Senders          int       `json:"senders"`
	SingleSource     bool      `json:"single_source"`
	BtrfsCommitMaxMS *int64    `json:"btrfs_commit_max_ms"`
	ClockJump        bool      `json:"clock_jump"`
	SenderKeys       []string  `json:"sender_keys,omitempty"`
}
type publicJournalLagEvent struct {
	Start            string `json:"start"`
	End              string `json:"end"`
	MaxLagMS         int64  `json:"max_lag_ms"`
	Lines            int    `json:"lines"`
	Senders          int    `json:"senders"`
	SingleSource     bool   `json:"single_source"`
	BtrfsCommitMaxMS *int64 `json:"btrfs_commit_max_ms"`
	ClockJump        bool   `json:"clock_jump"`
}
type journalLagLine struct {
	Realtime   string `json:"__REALTIME_TIMESTAMP"`
	Source     string `json:"_SOURCE_REALTIME_TIMESTAMP"`
	Monotonic  string `json:"__MONOTONIC_TIMESTAMP"`
	Transport  string `json:"_TRANSPORT"`
	PID        string `json:"_PID"`
	Identifier string `json:"SYSLOG_IDENTIFIER"`
	Boot       string `json:"_BOOT_ID"`
	Cursor     string `json:"__CURSOR"`
}
type journalLagState struct {
	Cursor          string            `json:"cursor,omitempty"`
	CursorRealtime  time.Time         `json:"cursor_realtime"`
	PendingCursor   string            `json:"pending_cursor,omitempty"`
	PendingRealtime time.Time         `json:"pending_realtime"`
	Events          []journalLagEvent `json:"events"`
	Open            *journalLagEvent  `json:"open,omitempty"`
	Negative        int64             `json:"negative"`
	NegativeAt      []time.Time       `json:"negative_at,omitempty"`
	Restarts        int64             `json:"restarts"`
	Gaps            [][2]time.Time    `json:"gaps,omitempty"`
	// Covered is the legacy per-minute representation; new writes use Coverage ranges.
	Covered          []time.Time            `json:"covered,omitempty"`
	Coverage         []journalCoverageRange `json:"coverage,omitempty"`
	LastRealtime     time.Time              `json:"last_realtime"`
	LastRead         time.Time              `json:"last_read"`
	LastMono         int64                  `json:"last_mono,omitempty"`
	LastBoot         string                 `json:"last_boot,omitempty"`
	Jumps            []time.Time            `json:"jumps,omitempty"`
	LineCursors      []journalCursor        `json:"line_cursors,omitempty"`
	LastSave         time.Time              `json:"-"`
	LastCoverageSave time.Time              `json:"-"`
	Keep             time.Duration          `json:"-"`
	Rows             uint64                 `json:"-"`
	ClosedEvent      bool                   `json:"-"`
	EventChanged     bool                   `json:"-"`
	CoverageChanged  bool                   `json:"-"`
	GapChanged       bool                   `json:"-"`
	Replay           bool                   `json:"-"`
	cursorIndex      map[string]struct{}
}

type journalCoverageRange struct {
	From time.Time `json:"from"`
	To   time.Time `json:"to"`
}

type journalCursor struct {
	Cursor string    `json:"cursor"`
	At     time.Time `json:"at"`
}

const (
	journalMaxEvents             = 10_000
	journalMaxLineCursors        = 20_000
	journalMaxNegativeAt         = 20_000
	journalMaxCovered            = 20_160
	journalMaxJumps              = 4_096
	journalMaxGaps               = 2_048
	journalMaxSenders            = 512
	journalSaveInterval          = 5 * time.Minute
	journalCoverageSaveInterval  = 5 * time.Minute
	journalOpenEventSaveInterval = 5 * time.Second
	journalCursorWindow          = 30 * time.Minute
)

// No truth sample contains a single delayed event above 20,256 lines.

var journalReaderStallTimeout = 60 * time.Second
var journalRetryDelay = 10 * time.Second
var journalStderrFactory = func() *cappedJournalBuffer { return &cappedJournalBuffer{} }

func journalUsec(s string) (time.Time, error) {
	n, e := strconv.ParseInt(s, 10, 64)
	if e != nil {
		return time.Time{}, e
	}
	return time.UnixMicro(n).UTC(), nil
}
func journalMono(s string) (int64, error) { return strconv.ParseInt(s, 10, 64) }
func senderKey(r journalLagLine) string {
	if r.Identifier == "" && r.PID == "" {
		return "?"
	}
	return r.Identifier + "\x00" + r.PID
}
func eventHasSender(e *journalLagEvent, k string) bool {
	return slices.Contains(e.SenderKeys, k)
}
func addJournalSender(e *journalLagEvent, k string) {
	// The bounded sender sample preserves the only report distinction needed: exactly one versus multiple.
	if !eventHasSender(e, k) {
		if len(e.SenderKeys) < journalMaxSenders {
			e.SenderKeys = append(e.SenderKeys, k)
			e.Senders++
		}
	}
	e.SingleSource = e.Senders == 1
}

// applyJournalLagLine is shared by follow and replay so grouping depends only on journal time.
//
//nolint:cyclomatic-complexity // Shared row transition keeps replay and follow behavior identical.
func applyJournalLagLine(s *journalLagState, r journalLagLine, readAt time.Time) error {
	recv, err := journalUsec(r.Realtime)
	if err != nil {
		return err
	}
	if s.Open != nil && recv.Sub(s.Open.End) > 5*time.Second {
		appendJournalClosed(s, *s.Open)
		s.Open = nil
	}
	mono, err := journalMono(r.Monotonic)
	if err != nil {
		return fmt.Errorf("journal monotonic timestamp: %w", err)
	}
	if r.Boot != "" && r.Boot == s.LastBoot && s.LastRealtime.UnixMicro() != 0 && mono >= s.LastMono {
		dr := recv.Sub(s.LastRealtime)
		dm := time.Duration(mono-s.LastMono) * time.Microsecond
		if absDuration(dr-dm) > time.Second {
			s.Jumps = append(s.Jumps, recv)
			if !s.Replay {
				pruneJournalState(s, recv, stateKeep(s))
			}
			if len(s.Jumps) > journalMaxJumps {
				s.Jumps = slices.Clone(s.Jumps[len(s.Jumps)-journalMaxJumps:])
			}
			if len(s.NegativeAt) > journalMaxNegativeAt {
				s.NegativeAt = slices.Clone(s.NegativeAt[len(s.NegativeAt)-journalMaxNegativeAt:])
			}
			refreshJournalClockFlags(s)
		}
	}
	if r.Boot != "" && r.Boot != s.LastBoot {
		s.LastBoot = r.Boot
	}
	if r.Boot != "" && mono < 2*60*1e6 {
		s.LastRealtime = recv
		s.LastMono = mono
		s.LastRead = readAt
		return nil
	}
	if mono > 0 {
		s.LastMono = mono
	}
	s.LastRealtime = recv
	s.LastRead = readAt
	if (r.Transport != "journal" && r.Transport != "syslog") || r.Source == "" {
		return nil
	}
	source, err := journalUsec(r.Source)
	if err != nil {
		return fmt.Errorf("journal source timestamp: %w", err)
	}
	minute := recv.Truncate(time.Minute)
	addJournalCoverage(s, minute)
	s.Rows++
	if !s.Replay && s.Rows%256 == 0 {
		pruneJournalState(s, recv, stateKeep(s))
	}
	lag := recv.Sub(source)
	if lag < 0 {
		s.Negative++
		s.NegativeAt = append(s.NegativeAt, recv)
		if !s.Replay {
			pruneJournalState(s, recv, stateKeep(s))
		}
		if len(s.NegativeAt) > journalMaxNegativeAt+256 {
			s.NegativeAt = slices.Clone(s.NegativeAt[len(s.NegativeAt)-journalMaxNegativeAt:])
		}
		if !s.Replay && s.Rows%256 == 0 {
			pruneJournalState(s, recv, stateKeep(s))
		}
		return nil
	}
	if lag <= 3*time.Second {
		return nil
	}
	return addDelayedJournalLine(s, r, source, recv, lag)
}

func addJournalCoverage(s *journalLagState, minute time.Time) {
	minute = minute.Truncate(time.Minute)
	n := len(s.Coverage)
	if n > 0 {
		last := &s.Coverage[n-1]
		if !minute.After(last.To) {
			return
		}
		if minute.Equal(last.To.Add(time.Minute)) {
			last.To = minute
			s.CoverageChanged = true
			return
		}
	}
	s.Coverage = append(s.Coverage, journalCoverageRange{From: minute, To: minute})
	s.CoverageChanged = true
	if len(s.Coverage) > journalMaxCovered {
		s.Coverage = slices.Clone(s.Coverage[len(s.Coverage)-journalMaxCovered:])
	}
}

func stateKeep(s *journalLagState) time.Duration {
	if s.Keep > 0 {
		return s.Keep
	}
	return iowatch.Default().CasesKeep.D()
}

func addDelayedJournalLine(s *journalLagState, r journalLagLine, source, recv time.Time, lag time.Duration) error {
	line := journalLagEvent{Start: source, End: recv, MaxLagMS: lag.Milliseconds(), Lines: 1}
	line.ClockJump = journalEventHasJump(*s, line)
	if r.Cursor != "" && !s.Replay {
		pruneJournalCursors(s, recv)
		if s.cursorIndex == nil {
			s.cursorIndex = make(map[string]struct{}, len(s.LineCursors))
			for _, c := range s.LineCursors {
				s.cursorIndex[c.Cursor] = struct{}{}
			}
		}
		if _, ok := s.cursorIndex[r.Cursor]; ok {
			return nil
		}
		s.LineCursors = append(s.LineCursors, journalCursor{Cursor: r.Cursor, At: recv})
		s.cursorIndex[r.Cursor] = struct{}{}
		if !s.Replay && len(s.LineCursors) > journalMaxLineCursors+256 {
			s.LineCursors = slices.Clone(s.LineCursors[len(s.LineCursors)-journalMaxLineCursors:])
			s.cursorIndex = make(map[string]struct{}, len(s.LineCursors))
			for _, c := range s.LineCursors {
				s.cursorIndex[c.Cursor] = struct{}{}
			}
		}
	}
	addJournalSender(&line, senderKey(r))
	joinedOpen, joinedClosed := false, false
	changed := true
	for changed {
		changed = false
		for i := len(s.Events) - 1; i >= 0; i-- {
			if s.Events[i].End.Before(line.Start.Add(-2 * time.Second)) {
				break
			}
			if eventDistance(line.Start, line.End, s.Events[i].Start, s.Events[i].End) <= 2*time.Second {
				line = mergeJournalEvent(line, s.Events[i])
				s.Events = append(s.Events[:i], s.Events[i+1:]...)
				joinedClosed = true
				changed = true
				break
			}
		}
		if s.Open != nil && eventDistance(line.Start, line.End, s.Open.Start, s.Open.End) <= 2*time.Second {
			line = mergeJournalEvent(line, *s.Open)
			s.Open = nil
			joinedOpen = true
			changed = true
		}
	}
	if joinedOpen {
		s.Open = &line
	} else if joinedClosed {
		appendJournalClosed(s, line)
	} else if s.Open == nil {
		s.Open = &line
	} else {
		s.Events = append(s.Events, *s.Open)
		s.Open = &line
	}
	s.EventChanged = true
	return nil
}

func journalEventHasJump(s journalLagState, e journalLagEvent) bool {
	for _, j := range s.Jumps {
		if !j.Before(e.Start.Add(-time.Minute)) && !j.After(e.End.Add(time.Minute)) {
			return true
		}
	}
	return false
}

//nolint:reimplemented-stdlib // Duration magnitude must preserve integer precision.
func absDuration(d time.Duration) time.Duration {
	if d < 0 {
		return -d
	}
	return d
}
func eventDistance(a, b, c, d time.Time) time.Duration {
	if !b.Before(c) && !d.Before(a) {
		return 0
	}
	if b.Before(c) {
		return c.Sub(b)
	}
	return a.Sub(d)
}
func mergeJournalEvent(a, b journalLagEvent) journalLagEvent {
	if b.Start.Before(a.Start) {
		a.Start = b.Start
	}
	if b.End.After(a.End) {
		a.End = b.End
	}
	if b.MaxLagMS > a.MaxLagMS {
		a.MaxLagMS = b.MaxLagMS
	}
	a.Lines += b.Lines
	a.ClockJump = a.ClockJump || b.ClockJump
	for _, k := range b.SenderKeys {
		addJournalSender(&a, k)
	}
	if b.BtrfsCommitMaxMS != nil && (a.BtrfsCommitMaxMS == nil || *b.BtrfsCommitMaxMS > *a.BtrfsCommitMaxMS) {
		v := *b.BtrfsCommitMaxMS
		a.BtrfsCommitMaxMS = &v
	}
	return a
}
func closeJournalEvents(s *journalLagState, now time.Time, live bool) {
	if s.Open == nil {
		return
	}
	if live && now.Sub(s.LastRead) >= 5*time.Second && s.LastRead.Sub(s.LastRealtime) <= 2*time.Second {
		appendJournalClosed(s, *s.Open)
		s.Open = nil
	}
}

func appendJournalClosed(s *journalLagState, e journalLagEvent) {
	if len(s.Events) == 0 || !s.Events[len(s.Events)-1].End.After(e.End) {
		s.Events = append(s.Events, e)
	} else {
		i := sort.Search(len(s.Events), func(i int) bool { return s.Events[i].End.After(e.End) })
		s.Events = append(s.Events, journalLagEvent{})
		copy(s.Events[i+1:], s.Events[i:])
		s.Events[i] = e
	}
	s.ClosedEvent = true
	s.EventChanged = true
	if !s.Replay && len(s.Events) > journalMaxEvents+256 {
		s.Events = slices.Clone(s.Events[len(s.Events)-journalMaxEvents:])
	}
}

func refreshJournalClockFlags(s *journalLagState) {
	for i := range s.Events {
		s.Events[i].ClockJump = false
		for _, j := range s.Jumps {
			if !j.Before(s.Events[i].Start.Add(-time.Minute)) && !j.After(s.Events[i].End.Add(time.Minute)) {
				s.Events[i].ClockJump = true
			}
		}
	}
	if s.Open != nil {
		s.Open.ClockJump = false
		for _, j := range s.Jumps {
			if !j.Before(s.Open.Start.Add(-time.Minute)) && !j.After(s.Open.End.Add(time.Minute)) {
				s.Open.ClockJump = true
			}
		}
	}
}

func pruneJournalState(s *journalLagState, now time.Time, keep time.Duration) {
	if keep <= 0 {
		keep = iowatch.Default().CasesKeep.D()
	}
	cut := now.Add(-keep)
	keepEvents := s.Events[:0]
	for _, e := range s.Events {
		if !e.End.Before(cut) {
			keepEvents = append(keepEvents, e)
		}
	}
	s.Events = keepEvents
	if len(s.Events) > journalMaxEvents {
		s.Events = slices.Clone(s.Events[len(s.Events)-journalMaxEvents:])
	}
	keepTimes := func(in []time.Time, maxN int) []time.Time {
		out := in[:0]
		for _, at := range in {
			if !at.Before(cut) {
				out = append(out, at)
			}
		}
		if len(out) > maxN {
			out = out[len(out)-maxN:]
		}
		return out
	}
	s.Covered = keepTimes(s.Covered, journalMaxCovered)
	coverage := s.Coverage[:0]
	minuteCut := cut.Truncate(time.Minute)
	for _, span := range s.Coverage {
		if span.To.Before(minuteCut) {
			continue
		}
		if span.From.Before(minuteCut) {
			span.From = minuteCut
		}
		coverage = append(coverage, span)
	}
	s.Coverage = coverage
	s.NegativeAt = keepTimes(s.NegativeAt, journalMaxNegativeAt)
	s.Jumps = keepTimes(s.Jumps, journalMaxJumps)
	pruneJournalCursors(s, now)
	keepGaps := s.Gaps[:0]
	for _, g := range s.Gaps {
		if g[1].IsZero() || !g[1].Before(cut) {
			keepGaps = append(keepGaps, g)
		}
	}
	if len(keepGaps) > journalMaxGaps {
		keepGaps = keepGaps[len(keepGaps)-journalMaxGaps:]
	}
	s.Gaps = keepGaps
}

// pruneJournalCursors retains only cursors that may be revisited by the 30-minute restart window.
func pruneJournalCursors(s *journalLagState, now time.Time) {
	cut := now.Add(-journalCursorWindow)
	kept := s.LineCursors[:0]
	for _, c := range s.LineCursors {
		if !c.At.Before(cut) {
			kept = append(kept, c)
		}
	}
	if len(kept) > journalMaxLineCursors {
		kept = kept[len(kept)-journalMaxLineCursors:]
	}
	s.LineCursors = kept
	s.cursorIndex = nil
}
func journalAtomicSave(path string, s journalLagState) error {
	b, e := json.Marshal(s)
	if e != nil {
		return e
	}
	if e = os.MkdirAll(filepath.Dir(path), journalStateDirMode); e != nil {
		return e
	}
	f, e := os.CreateTemp(filepath.Dir(path), ".journal-lag-*")
	if e != nil {
		return e
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if _, e = f.Write(b); e == nil {
		e = f.Sync()
	}
	ce := f.Close()
	if e == nil {
		e = ce
	}
	if e != nil {
		return e
	}
	return os.Rename(tmp, path)
}

const journalStateDirMode = 0700

type cappedJournalBuffer struct {
	mu sync.Mutex
	b  []byte
}

func (c *cappedJournalBuffer) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := len(p)
	if len(p) >= 64<<10 {
		c.b = append(c.b[:0], p[len(p)-(64<<10):]...)
	} else if len(c.b)+len(p) > 64<<10 {
		c.b = append(c.b[:0], c.b[len(c.b)+len(p)-(64<<10):]...)
		c.b = append(c.b, p...)
	} else {
		c.b = append(c.b, p...)
	}
	return n, nil
}

func (c *cappedJournalBuffer) Len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.b)
}

func journalLagArgs(from, to time.Time) []string {
	return []string{"-o", "json", "--output-fields=__REALTIME_TIMESTAMP,_SOURCE_REALTIME_TIMESTAMP,__MONOTONIC_TIMESTAMP,_TRANSPORT,_PID,SYSLOG_IDENTIFIER,_BOOT_ID,__CURSOR", "--since", from.Format(time.RFC3339Nano), "--until", to.Format(time.RFC3339Nano)}
}
func readJournalLag(ctx context.Context, from, to time.Time) (journalLagState, error) {
	s := journalLagState{Replay: true}
	for from.Before(to) {
		until := from.Add(time.Hour)
		if until.After(to) {
			until = to
		}
		queryUntil := until
		if until.Before(to) {
			queryUntil = until.Add(-time.Microsecond)
		}
		if err := readJournalLagRange(ctx, journalLagArgs(from, queryUntil), &s); err != nil {
			return s, err
		}
		from = until
	}
	if s.Open != nil {
		appendJournalClosed(&s, *s.Open)
		s.Open = nil
	}
	closeJournalEvents(&s, time.Now(), false)
	sort.Slice(s.Events, func(i, j int) bool { return s.Events[i].Start.Before(s.Events[j].Start) })
	return s, nil
}

func readJournalLagRange(ctx context.Context, args []string, s *journalLagState) error {
	cmd := exec.CommandContext(ctx, "journalctl", args...)
	cmd.Env = journalChildEnv()
	cmd.WaitDelay = 2 * time.Second
	stderr := journalStderrFactory()
	cmd.Stderr = stderr
	stdout, e := cmd.StdoutPipe()
	if e != nil {
		return e
	}
	if e = cmd.Start(); e != nil {
		return e
	}
	waited := false
	defer func() {
		if !waited {
			if cmd.Process != nil {
				_ = cmd.Process.Kill()
			}
			_ = cmd.Wait()
		}
	}()
	scan := bufio.NewScanner(stdout)
	scan.Buffer(make([]byte, 64*1024), 2*1024*1024)
	for scan.Scan() {
		var r journalLagLine
		if json.Unmarshal(scan.Bytes(), &r) != nil {
			continue
		}
		if err := applyJournalLagLine(s, r, time.Now()); err != nil {
			_ = stdout.Close()
			return fmt.Errorf("parse journal row: %w", err)
		}
	}
	se := scan.Err()
	we := cmd.Wait()
	waited = true
	if se != nil {
		return se
	}
	if we != nil {
		return fmt.Errorf("journalctl: %w: %s", we, strings.TrimSpace(string(stderr.b)))
	}
	return nil
}

func (a *app) ioJournalLag(ctx context.Context, args []string) error {
	oldGCPercent := debug.SetGCPercent(50)
	defer debug.SetGCPercent(oldGCPercent)
	f := flag.NewFlagSet("io journal-lag", flag.ContinueOnError)
	from := f.String("from", "", "начало RFC3339")
	to := f.String("to", "", "конец RFC3339")
	js := f.Bool("json", false, "массив событий JSON")
	if err := f.Parse(args); err != nil {
		return fmt.Errorf("parse io journal-lag flags: %w", err)
	}
	if *from == "" || *to == "" {
		return errors.New("aguard io journal-lag: нужны -from и -to (RFC3339)")
	}
	start, e := time.Parse(time.RFC3339, *from)
	if e != nil {
		return e
	}
	end, e := time.Parse(time.RFC3339, *to)
	if e != nil {
		return e
	}
	if !end.After(start) {
		return errors.New("-to должен быть позже -from")
	}
	s, e := readJournalLag(ctx, start, end)
	if e != nil {
		return e
	}
	ranges := make([][2]time.Time, len(s.Events))
	for i := range s.Events {
		ranges[i] = [2]time.Time{s.Events[i].Start, s.Events[i].End}
	}
	if series, seriesErr := iowatch.LoadSeriesForRanges(filepath.Join(a.dir("io"), ioSeriesFile), ranges); seriesErr == nil {
		for i := range s.Events {
			s.Events[i].BtrfsCommitMaxMS = journalLagCommitMax(s.Events[i], series)
		}
	}
	if *js {
		enc := json.NewEncoder(a.out)
		enc.SetIndent("", "  ")
		out := make([]publicJournalLagEvent, 0, len(s.Events))
		for i := range s.Events {
			e := &s.Events[i]
			out = append(out, publicJournalLagEvent{e.Start.Format("2006-01-02T15:04:05.000Z07:00"), e.End.Format("2006-01-02T15:04:05.000Z07:00"), e.MaxLagMS, e.Lines, e.Senders, e.SingleSource, e.BtrfsCommitMaxMS, e.ClockJump})
		}
		return enc.Encode(out)
	}
	for i := range s.Events {
		v := &s.Events[i]
		fmt.Fprintf(a.out, "%s — %s: %d мс, %d строк, отправителей %d\n", v.Start.Format(time.RFC3339Nano), v.End.Format(time.RFC3339Nano), v.MaxLagMS, v.Lines, v.Senders)
	}
	return nil
}

//nolint:cyclomatic-complexity,long-function // Reader, retry, cursor, and gap updates form one lifecycle state machine.
func (a *app) journalLagLoop(ctx context.Context, keepUpdates ...<-chan time.Duration) {
	path := filepath.Join(a.dir("io"), "journal-lag.json")
	var state journalLagState
	if b, err := os.ReadFile(path); err == nil {
		if err := json.Unmarshal(b, &state); err != nil {
			a.warn("io journal-lag", "load", "err", err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		a.warn("io journal-lag", "load", "err", err)
	}
	state.Keep = iowatch.Default().CasesKeep.D()
	if ch := journalKeepUpdate(keepUpdates); ch != nil {
		select {
		case keep := <-ch:
			if keep > 0 {
				state.Keep = keep
			}
		default:
		}
	}
	pruneJournalState(&state, time.Now(), state.Keep)
	var fallbackSince string
	boundary := time.Now()
	if !state.CursorRealtime.IsZero() && time.Since(state.CursorRealtime) > 30*time.Minute {
		boundary = time.Now().Add(-30 * time.Minute)
		fallbackSince = boundary.Format(time.RFC3339Nano)
		closeLoadedJournalGaps(&state, boundary)
		if !state.CursorRealtime.IsZero() {
			state.Gaps = append(state.Gaps, [2]time.Time{state.CursorRealtime, boundary})
			state.GapChanged = true
		}
		state.Cursor = ""
		openJournalGap(&state, boundary)
	} else {
		closeLoadedJournalGaps(&state, boundary)
		if state.Cursor != "" {
			openJournalGap(&state, state.CursorRealtime)
		}
	}
	for ctx.Err() == nil {
		args := []string{"-f", "-o", "json", "--output-fields=__REALTIME_TIMESTAMP,_SOURCE_REALTIME_TIMESTAMP,__MONOTONIC_TIMESTAMP,_TRANSPORT,_PID,SYSLOG_IDENTIFIER,_BOOT_ID,__CURSOR"}
		if state.Cursor != "" {
			args = append(args, "--after-cursor", state.Cursor)
		} else if fallbackSince != "" {
			args = append(args, "--since", fallbackSince)
		} else {
			args = append(args, "-n", "0")
			openJournalGap(&state, time.Now())
		}
		cmd := exec.CommandContext(ctx, "journalctl", args...)
		cmd.Env = journalChildEnv()
		cmd.WaitDelay = 2 * time.Second
		stderr := journalStderrFactory()
		cmd.Stderr = stderr
		stdout, err := cmd.StdoutPipe()
		if err == nil {
			err = cmd.Start()
		}
		if err != nil {
			state.Restarts++
			openJournalGap(&state, state.LastRealtime)
			saveJournalLag(a, path, &state)
			if !waitJournalRetry(ctx, journalRetryDelay) {
				return
			}
			continue
		}
		fallbackSince = ""
		readerCtx, cancelReader := context.WithCancel(ctx)
		lines := make(chan []byte, 32)
		done := make(chan error, 1)
		go func() {
			sc := bufio.NewScanner(stdout)
			sc.Buffer(make([]byte, 64*1024), 2*1024*1024)
			for sc.Scan() {
				b := append([]byte(nil), sc.Bytes()...)
				select {
				case lines <- b:
				case <-readerCtx.Done():
					done <- readerCtx.Err()
					return
				}
			}
			done <- sc.Err()
		}()
		last := time.Now()
		running := true
		readerDone := false
		for running {
			select {
			case keep, ok := <-journalKeepUpdate(keepUpdates):
				if ok && keep > 0 {
					state.Keep = keep
					pruneJournalState(&state, time.Now(), keep)
				}
			case <-ctx.Done():
				running = false
			case raw := <-lines:
				var r journalLagLine
				if json.Unmarshal(raw, &r) != nil {
					continue
				}
				now := time.Now()
				last = now
				if err := a.recordJournalLagRow(path, &state, r, now); err != nil {
					a.warn("io journal-lag", "row", "err", err)
				}
			case <-time.After(time.Second):
				wasOpen := state.Open != nil
				closeJournalEvents(&state, time.Now(), true)
				if state.Open == nil && state.PendingCursor != "" {
					state.Cursor = state.PendingCursor
					state.CursorRealtime = state.PendingRealtime
					state.PendingCursor = ""
					state.PendingRealtime = time.Time{}
				}
				if wasOpen && state.Open == nil {
					saveJournalLag(a, path, &state)
				}
				if time.Since(last) >= journalReaderStallTimeout {
					running = false
				}
			case scanErr := <-done:
				readerDone = true
				if scanErr != nil && !errors.Is(scanErr, context.Canceled) {
					a.warn("io journal-lag", "scan", "err", scanErr)
				}
				for len(lines) > 0 {
					raw := <-lines
					var r journalLagLine
					if json.Unmarshal(raw, &r) == nil {
						if err := a.recordJournalLagRow(path, &state, r, time.Now()); err != nil {
							a.warn("io journal-lag", "row", "err", err)
						}
					}
				}
				running = false
			}
		}
		cancelReader()
		stopJournalChild(a, cmd)
		if !readerDone {
			<-done
		}
		if ctx.Err() != nil {
			if state.Open != nil {
				appendJournalClosed(&state, *state.Open)
				state.Open = nil
			}
			saveJournalLag(a, path, &state)
			return
		}
		if strings.Contains(string(stderr.b), "Failed to seek to cursor") {
			state.Cursor = ""
			openJournalGap(&state, state.CursorRealtime)
		}
		state.Restarts++
		openJournalGap(&state, state.LastRealtime)
		saveJournalLag(a, path, &state)
		if !waitJournalRetry(ctx, journalRetryDelay) {
			return
		}
	}
}

func (a *app) recordJournalLagRow(path string, state *journalLagState, r journalLagLine, now time.Time) error {
	oldCursor := state.Cursor
	initialCheckpoint := state.Cursor == ""
	if err := applyJournalLagLine(state, r, now); err != nil {
		return err
	}
	received, err := journalUsec(r.Realtime)
	if err != nil {
		return err
	}
	closeJournalGap(state, received)
	state.PendingCursor = r.Cursor
	state.PendingRealtime = received
	closeJournalEvents(state, now, true)
	if state.Open == nil || initialCheckpoint {
		state.Cursor = state.PendingCursor
		state.CursorRealtime = state.PendingRealtime
		state.PendingCursor = ""
		state.PendingRealtime = time.Time{}
	}
	cursorChanged := state.Cursor != oldCursor
	coverageDue := state.CoverageChanged && now.Sub(state.LastCoverageSave) >= journalCoverageSaveInterval
	saveDue := state.ClosedEvent || state.EventChanged || state.GapChanged || coverageDue || (cursorChanged && now.Sub(state.LastSave) >= journalSaveInterval) || initialCheckpoint
	if state.Open != nil && !initialCheckpoint && now.Sub(state.LastSave) < journalOpenEventSaveInterval {
		saveDue = false
	}
	if saveDue {
		save := a.journalLagSave
		if save == nil {
			save = journalAtomicSave
		}
		if err := save(path, *state); err != nil {
			return fmt.Errorf("save journal-lag state: %w", err)
		}
		state.LastSave = now
		state.LastCoverageSave = state.LastSave
		state.ClosedEvent = false
		state.EventChanged, state.GapChanged, state.CoverageChanged = false, false, false
	}
	return nil
}

func journalKeepUpdate(channels []<-chan time.Duration) <-chan time.Duration {
	if len(channels) == 0 {
		return nil
	}
	return channels[0]
}

func closeLoadedJournalGaps(s *journalLagState, at time.Time) {
	if at.IsZero() {
		at = time.Now()
	}
	for i := range s.Gaps {
		if s.Gaps[i][1].IsZero() {
			end := at
			if end.Before(s.Gaps[i][0]) {
				end = s.Gaps[i][0]
			}
			s.Gaps[i][1] = end
			s.GapChanged = true
		}
	}
}

func openJournalGap(s *journalLagState, at time.Time) {
	if at.IsZero() {
		at = time.Now()
	}
	if n := len(s.Gaps); n > 0 && s.Gaps[n-1][1].IsZero() {
		return
	}
	s.Gaps = append(s.Gaps, [2]time.Time{at, time.Time{}})
	s.GapChanged = true
	pruneJournalState(s, at, stateKeep(s))
}
func closeJournalGap(s *journalLagState, at time.Time) {
	if n := len(s.Gaps); n > 0 && s.Gaps[n-1][1].IsZero() {
		if at.Before(s.Gaps[n-1][0]) {
			at = s.Gaps[n-1][0]
		}
		s.Gaps[n-1][1] = at
		s.GapChanged = true
	}
}
func journalChildEnv() []string {
	env := os.Environ()
	out := env[:0]
	for _, v := range env {
		if !strings.HasPrefix(v, "LC_ALL=") {
			out = append(out, v)
		}
	}
	return append(out, "LC_ALL=C")
}

func saveJournalLag(a *app, path string, s *journalLagState) {
	if err := journalAtomicSave(path, *s); err != nil {
		a.warn("io journal-lag", "save", "err", err)
	} else {
		s.LastSave = time.Now()
		s.LastCoverageSave = s.LastSave
		s.ClosedEvent = false
		s.EventChanged, s.GapChanged, s.CoverageChanged = false, false, false
	}
}
func stopJournalChild(a *app, cmd *exec.Cmd) {
	if cmd.Process == nil {
		return
	}
	if cmd.ProcessState != nil {
		return
	}
	if _, err := proc.StopChild(cmd.Process.Pid, 0, func() error { return cmd.Process.Kill() }); err != nil {
		a.warn("io journal-lag", "stop journalctl", "err", err)
		_ = cmd.Process.Kill()
	}
	if cmd.ProcessState == nil {
		if err := cmd.Wait(); err != nil {
			var exit *exec.ExitError
			if !errors.As(err, &exit) {
				a.warn("io journal-lag", "wait journalctl", "err", err)
				return
			}
		}
	}
}
func waitJournalRetry(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

var _ io.Writer = (*cappedJournalBuffer)(nil)
var _ = errors.Is
