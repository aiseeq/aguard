package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"time"

	"github.com/aiseeq/aguard/internal/iowatch"
)

// A snapshot owns the descriptor for the exact inode indexed at load/save.
// Readers use ReadAt and keep their generation alive through the last row,
// even if an hourly rename and a second save both finish during the reply.
type ioArchive[K any] struct {
	file *os.File
	rows []ioEntry[K]
}

func (a ioArchive[K]) read(row iowatch.FileRow, buf []byte) ([]byte, error) {
	if int64(cap(buf)) < row.Size {
		buf = make([]byte, row.Size)
	}
	buf = buf[:row.Size]
	_, err := a.file.ReadAt(buf, row.Offset)
	return buf, err
}

type ioEntry[K any] struct {
	key K
	row iowatch.FileRow
}

type ioProfileKey struct {
	end  time.Time
	kind string
}

type ioCaseKey struct {
	start, end   time.Time
	duration     time.Duration // zero for cases excluded from weekly counts
	user         bool
	markRouted   bool // routing decision newer than the pinned file
	ownerOffline bool
}

func profileKey(p *iowatch.Profile) ioProfileKey { return ioProfileKey{p.End, p.Kind} }

func caseKey(c *iowatch.Case) ioCaseKey {
	k := ioCaseKey{start: c.Start, end: c.End, user: c.UserFreeze != nil}
	if !k.user && !c.Quiet && !c.Capped && !c.Waiting {
		k.duration = c.Dur()
	}
	return k
}

// Leave enough detail for resuming a paused letter after downtime, cross-owner
// attribution, and the machine cases overlapping the oldest such freeze.
func ioCaseCutoff(cfg iowatch.Config, now time.Time) time.Time {
	return now.Add(-ioLetterKeep - max(cfg.CrossWindow.D(), cfg.AlertEvery.D(), cfg.SeriesWindow.D()) - userFreezeOverlapWindow)
}

func archiveCase(c *iowatch.Case, cutoff time.Time) bool {
	return c.Start.Before(cutoff) && c.End.Before(cutoff) && (c.UserFreeze == nil || c.UserFreeze.Routed && c.UserFreeze.SnapshotComplete)
}

func compareCaseStart(r ioEntry[ioCaseKey], at time.Time) int {
	return r.key.start.Compare(at)
}

func (s *ioService) loadCases(now time.Time) error {
	cutoff := ioCaseCutoff(s.cfg, now)
	var disk ioArchive[ioCaseKey]
	var tail []iowatch.Case
	file, err := iowatch.ScanHistory(s.path, func(c *iowatch.Case, row iowatch.FileRow) {
		if archiveCase(c, cutoff) {
			k := caseKey(c)
			k.markRouted = !k.user && !c.AlertRouted
			k.ownerOffline = c.OwnerOffline
			disk.rows = append(disk.rows, ioEntry[ioCaseKey]{k, row})
		} else {
			tail = append(tail, *c)
		}
	})
	if err != nil {
		return err
	}
	disk.file = file
	slices.SortStableFunc(disk.rows, func(a, b ioEntry[ioCaseKey]) int { return a.key.start.Compare(b.key.start) })
	// End determines retention, but MergeCases picks the first version by
	// Start in file order. Keep a split group together until the next save.
	var split map[time.Time]bool
	for i := range tail {
		at := tail[i].Start
		if _, ok := slices.BinarySearchFunc(disk.rows, at, compareCaseStart); ok {
			if split == nil {
				split = make(map[time.Time]bool)
			}
			split[at.UTC()] = true
		}
	}
	if len(split) != 0 {
		all, err := iowatch.LoadCases(s.path)
		if err != nil {
			return err
		}
		disk.rows = slices.DeleteFunc(disk.rows, func(e ioEntry[ioCaseKey]) bool { return split[e.key.start.UTC()] })
		tail = tail[:0]
		for _, c := range iowatch.MergeCases(all, nil, time.Time{}) {
			if split[c.Start.UTC()] || !archiveCase(&c, cutoff) {
				tail = append(tail, c)
			}
		}
	}
	disk.rows = slices.CompactFunc(disk.rows, func(a, b ioEntry[ioCaseKey]) bool { return a.key.start.Equal(b.key.start) && a.key.user == b.key.user })
	markLoadedIORoutes(tail, now)
	s.caseArchive, s.cases = disk, tail
	return nil
}

func (s *ioService) loadProfiles(now time.Time) error {
	s.profileSince = now.Add(-s.cfg.ProfilesKeep.D())
	var disk ioArchive[ioProfileKey]
	kinds := map[string]string{}
	file, err := iowatch.ScanHistory(s.profilesPath, func(p *iowatch.Profile, row iowatch.FileRow) {
		if p.End.Before(s.profileSince) {
			return
		}
		if kind, ok := kinds[p.Kind]; ok {
			p.Kind = kind
		} else {
			kinds[p.Kind] = p.Kind
		}
		disk.rows = append(disk.rows, ioEntry[ioProfileKey]{profileKey(p), row})
	})
	if err != nil {
		return err
	}
	disk.file = file
	slices.SortStableFunc(disk.rows, func(a, b ioEntry[ioProfileKey]) int { return a.key.end.Compare(b.key.end) })
	s.profileArchive = disk
	return nil
}

// Both the hourly copy and socket replies merge the same two sorted runs.
// Only the tail requires encoding. No full list is built for either consumer.
type ioHistory[T, K any] struct {
	disk      ioArchive[K]
	tail      []T
	key       func(*T) K
	before    func(K, K) bool
	include   func(K) bool
	normalize func(K, []byte) ([]byte, error)
}

func (h ioHistory[T, K]) walk(emit func(K, []byte, bool) error) error {
	var buf []byte
	old := h.disk.rows
	fresh := h.tail
	for len(old) > 0 || len(fresh) > 0 {
		var k K
		var fromDisk bool
		var raw []byte
		var err error
		if len(fresh) > 0 && (len(old) == 0 || h.before(h.key(&fresh[0]), old[0].key)) {
			item := &fresh[0]
			fresh = fresh[1:]
			k = h.key(item)
			if !h.include(k) {
				continue
			}
			raw, err = json.Marshal(item)
		} else {
			fromDisk = true
			e := old[0]
			old = old[1:]
			k = e.key
			if !h.include(k) {
				continue
			}
			buf, err = h.disk.read(e.row, buf)
			raw = buf
			if err == nil && h.normalize != nil {
				raw, err = h.normalize(k, raw)
			}
		}
		if err != nil {
			return err
		}
		if err = emit(k, raw, fromDisk); err != nil {
			return err
		}
	}
	return nil
}

func (h ioHistory[T, K]) source(emit func([]byte) error) error {
	return h.walk(func(_ K, b []byte, _ bool) error { return emit(b) })
}

func (h ioHistory[T, K]) save(path string, keep func(K) bool) (ioArchive[K], error) {
	disk := ioArchive[K]{rows: make([]ioEntry[K], 0, len(h.disk.rows)+len(h.tail))}
	var offset int64
	err := iowatch.SaveHistory(path, func(emit func([]byte) error) error {
		return h.walk(func(k K, b []byte, fromDisk bool) error {
			size := int64(len(b))
			if fromDisk || keep(k) {
				disk.rows = append(disk.rows, ioEntry[K]{k, iowatch.FileRow{Offset: offset, Size: size}})
			}
			offset += size + 1
			return emit(b)
		})
	})
	if err == nil {
		disk.file, err = os.Open(path)
	}
	return disk, err
}

func decodeArchiveCase(k ioCaseKey, raw []byte, c *iowatch.Case) error {
	if err := json.Unmarshal(raw, c); err != nil {
		return err
	}
	if (c.UserFreeze != nil) != k.user || !c.Start.Equal(k.start) {
		return fmt.Errorf("в архиве ожидался случай %v", k.start)
	}
	if k.markRouted {
		c.AlertRouted, c.OwnerOffline = true, k.ownerOffline
	}
	return nil
}

func routedCaseJSON(k ioCaseKey, raw []byte) ([]byte, error) {
	if !k.markRouted {
		return raw, nil
	}
	var c iowatch.Case
	if err := decodeArchiveCase(k, raw, &c); err != nil {
		return nil, err
	}
	return json.Marshal(&c)
}

func (s *ioService) caseHistory(now, since time.Time) ioHistory[iowatch.Case, ioCaseKey] {
	tail := iowatch.CloneCases(s.kept(now))
	return ioHistory[iowatch.Case, ioCaseKey]{
		disk: s.caseArchive, tail: tail, key: caseKey,
		before:    func(a, b ioCaseKey) bool { return a.start.Before(b.start) },
		normalize: routedCaseJSON,
		include:   func(k ioCaseKey) bool { return !k.end.Before(since) },
	}
}

func (s *ioService) profileHistory(kind string, since time.Time) ioHistory[iowatch.Profile, ioProfileKey] {
	if since.Before(s.profileSince) {
		since = s.profileSince
	}
	tail := slices.Clone(s.ended)
	iowatch.SortProfiles(tail)
	return ioHistory[iowatch.Profile, ioProfileKey]{
		disk: s.profileArchive, tail: tail, key: profileKey,
		before:  func(a, b ioProfileKey) bool { return a.end.Before(b.end) },
		include: func(k ioProfileKey) bool { return !k.end.Before(since) && (kind == "" || k.kind == kind) },
	}
}

// The sampler snapshots its tail and hands a write to the background worker.
// Only a successful worker returns an update for the sampler to apply.
type ioHistoryWrite func() (apply func(), err error)

// Install the new index in the sampler only after the atomic replacement.
// If delayed KWin input touched the old window during the write, leave the
// previous generation and its updated tail together until the next copy.
func (s *ioService) saveCaseHistory(now time.Time) ioHistoryWrite {
	h := s.caseHistory(now, time.Time{})
	cutoff := ioCaseCutoff(s.keepCfg(), now)
	rev := s.caseRevision
	return func() (func(), error) {
		moved := map[ioCaseKey]bool{}
		for i := range h.tail {
			if c := &h.tail[i]; archiveCase(c, cutoff) {
				moved[caseKey(c)] = true
			}
		}
		disk, err := h.save(s.path, func(k ioCaseKey) bool { return moved[k] })
		if err != nil {
			return nil, err
		}
		for i := range disk.rows {
			disk.rows[i].key.markRouted = false
		}
		return func() {
			if rev != s.caseRevision {
				return
			}
			s.caseArchive = disk
			s.cases = slices.DeleteFunc(s.cases, func(c iowatch.Case) bool { return moved[caseKey(&c)] })
		}, nil
	}
}

func (s *ioService) saveProfileHistory(now time.Time) ioHistoryWrite {
	s.trimProfiles(now)
	h := s.profileHistory("", time.Time{})
	return func() (func(), error) {
		disk, err := h.save(s.profilesPath, func(ioProfileKey) bool { return true })
		if err != nil {
			return nil, err
		}
		return func() {
			s.profileArchive = disk
			s.ended = slices.Delete(s.ended, 0, len(h.tail))
		}, nil
	}
}

func (s *ioService) trimProfiles(now time.Time) {
	if since := now.Add(-s.keepCfg().ProfilesKeep.D()); since.After(s.profileSince) {
		s.profileSince = since
	}
}

// The journal reader and the config reload worker decode the pinned archive
// off the sampling loop. A save, a trim or another replay can replace it
// before the sampler gets the result. Never mix different generations.
type ioCaseRead struct {
	disk  ioArchive[ioCaseKey]
	cases []iowatch.Case
}

func (r *ioCaseRead) current(disk ioArchive[ioCaseKey]) bool {
	return r != nil && len(disk.rows) > 0 && len(r.disk.rows) == len(disk.rows) && &r.disk.rows[0] == &disk.rows[0]
}

func readCaseArchive(disk ioArchive[ioCaseKey]) ([]iowatch.Case, error) {
	cases := make([]iowatch.Case, len(disk.rows))
	var buf []byte
	for i, e := range disk.rows {
		var err error
		buf, err = disk.read(e.row, buf)
		if err != nil {
			return nil, err
		}
		if err := decodeArchiveCase(e.key, buf, &cases[i]); err != nil {
			return nil, err
		}
	}
	return cases, nil
}

// Use the ordinary handlers on the same chronological slice as before
// archiving. They update cases in place and may append a freeze. Keep only
// routing flags and amended freezes, never a subslice of the full history.
func (s *ioService) withFullCases(old []iowatch.Case, process func()) {
	disk, tail := s.caseArchive, s.cases
	sources := make(map[*iowatch.UserFreeze]int)
	for i := range old {
		if uf := old[i].UserFreeze; uf != nil {
			sources[uf] = len(uf.Sources)
		}
	}
	s.cases = iowatch.MergeCases(old, tail, time.Time{})
	s.caseArchive.rows = nil // overlaps and counts now see these rows in s.cases
	defer s.splitHistory(disk, old, tail, sources)
	process()
}

func (s *ioService) splitHistory(disk ioArchive[ioCaseKey], old, tail []iowatch.Case, sources map[*iowatch.UserFreeze]int) {
	rows := make([]ioEntry[ioCaseKey], 0, len(old))
	clear(tail)
	tail = tail[:0]
	for i := range s.cases {
		c := &s.cases[i]
		// A KWin amendment may shift Start. The freeze pointer stays
		// the same even when it moves across the cutoff.
		if len(old) == 0 || c.UserFreeze != old[0].UserFreeze || c.UserFreeze == nil && !c.Start.Equal(old[0].Start) {
			tail = append(tail, *c)
			continue
		}
		e := disk.rows[0]
		if uf := c.UserFreeze; uf != nil && len(uf.Sources) != sources[uf] {
			tail = append(tail, *c)
		} else {
			if c.AlertRouted && !old[0].AlertRouted {
				e.key.markRouted, e.key.ownerOffline = true, c.OwnerOffline
			}
			rows = append(rows, e)
		}
		old, disk.rows = old[1:], disk.rows[1:]
	}
	disk.rows = rows
	s.caseArchive, s.cases = disk, tail
	s.caseRevision++
}

func (s *ioService) archivedFreezeAt(at time.Time) bool {
	for _, e := range s.caseArchive.rows {
		if e.key.user && freezeMatches(e.key.start, e.key.end, at) {
			return true
		}
	}
	return false
}

type ioJournalResult struct {
	save bool
	read *ioCaseRead
}

func (s *ioService) journalLine(ctx context.Context, cursor string, hang *iowatch.UserFreezeSource, inputs *inputObserver) bool {
	done := make(chan ioJournalResult, 1)
	var restored *ioCaseRead
	for ctx.Err() == nil {
		s.post(ctx, func() {
			if ctx.Err() != nil {
				return
			}
			var r ioJournalResult
			accept := func() { r.save = s.kwinLine(cursor, hang, inputs) }
			switch {
			case hang == nil || !s.archivedFreezeAt(hang.At):
				accept()
			case restored.current(s.caseArchive):
				s.withFullCases(restored.cases, accept)
			default:
				r.read = &ioCaseRead{disk: s.caseArchive}
			}
			done <- r
		})
		select {
		case <-ctx.Done():
			return false
		case r := <-done:
			if r.read == nil {
				return r.save
			}
			cases, err := readCaseArchive(r.read.disk)
			if err == nil {
				restored = r.read
				restored.cases = cases
				continue
			}
			s.postUserFreezeWarnEvery(ctx, time.Now(), "kwin-history", "чтение случая для поздней записи KWin", err)
			select {
			case <-ctx.Done():
			case <-time.After(time.Second):
			}
		}
	}
	return false
}

func (s *ioService) recheckDayRoute(next iowatch.Config) {
	old := s.cfg
	if next.DayAlertMin == old.DayAlertMin && next.DayStartHour == old.DayStartHour && next.DayEndHour == old.DayEndHour {
		return
	}
	s.caseRevision++
	if s.dayRead == nil {
		s.startDayRead()
	}
}

func (s *ioService) startDayRead() {
	if len(s.caseArchive.rows) == 0 {
		s.dayRead = nil
		return
	}
	r := &ioCaseRead{disk: s.caseArchive}
	s.dayRead = r
	go func() {
		cases, err := readCaseArchive(r.disk)
		s.post(s.ctx, func() {
			if s.dayRead != r {
				return // stopped sampling while reading
			}
			if err != nil {
				s.warn(time.Now(), "day-route", "прочитать прежние случаи при смене дневного порога", err)
				time.AfterFunc(time.Second, func() {
					s.post(s.ctx, func() {
						if s.dayRead == r {
							s.startDayRead()
						}
					})
				})
				return
			}
			r.cases = cases
		})
	}()
}

// Hold back the entire route, including Tick, until we can see older
// decisions. Processing the tail first changes the owner's cooldown.
func (s *ioService) replayDayRoute(now time.Time) {
	r := s.dayRead
	if !r.current(s.caseArchive) {
		s.startDayRead()
		return
	}
	if r.cases == nil {
		return
	}
	s.dayRead = nil
	s.withFullCases(r.cases, func() {
		s.routeReadyUserFreezes(now)
		s.routeReadyMachineCases(now)
	})
}
