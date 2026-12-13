package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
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

type ioEntry[K any] struct {
	key K
	row iowatch.FileRow
}

type ioProfileKey struct {
	end  time.Time
	kind string
}

type ioCaseKey struct {
	start, end time.Time
	duration   time.Duration // zero for cases excluded from weekly counts
	user       bool
	pending    bool // a machine case from this run may qualify after a change to the daytime threshold
	markRouted bool // old machine case from a file predating the last restart
}

func profileKey(p *iowatch.Profile) ioProfileKey { return ioProfileKey{p.End, p.Kind} }

func caseKey(c *iowatch.Case) ioCaseKey {
	k := ioCaseKey{start: c.Start, end: c.End, user: c.UserFreeze != nil}
	if !k.user && !c.Quiet && !c.Capped && !c.Waiting {
		k.duration = c.Dur()
		k.pending = !c.AlertRouted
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

func (s *ioService) loadCases(now time.Time) error {
	cutoff := ioCaseCutoff(s.cfg, now)
	var disk ioArchive[ioCaseKey]
	var tail []iowatch.Case
	file, err := iowatch.ScanHistory(s.path, func(c *iowatch.Case, row iowatch.FileRow) {
		if archiveCase(c, cutoff) {
			k := caseKey(c)
			k.markRouted = !k.user && !c.AlertRouted
			k.pending = false // the restart already seeded this machine case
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
			if int64(cap(buf)) < e.row.Size {
				buf = make([]byte, e.row.Size)
			}
			raw = buf[:e.row.Size]
			_, err = h.disk.file.ReadAt(raw, e.row.Offset)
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

func routedCaseJSON(k ioCaseKey, raw []byte) ([]byte, error) {
	if !k.markRouted {
		return raw, nil
	}
	var c iowatch.Case
	if err := json.Unmarshal(raw, &c); err != nil {
		return nil, err
	}
	c.AlertRouted = true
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

// A delayed KWin event can amend an already archived user freeze. The
// sampler selects the record but leaves disk I/O to the journal goroutine.
type ioJournalResult struct {
	save  bool
	file  *os.File
	entry ioEntry[ioCaseKey]
}

func readHistoryCase(f *os.File, e ioEntry[ioCaseKey]) (*iowatch.Case, error) {
	row := e.row
	var c iowatch.Case
	if err := json.NewDecoder(io.NewSectionReader(f, row.Offset, row.Size)).Decode(&c); err != nil {
		return nil, err
	}
	if (c.UserFreeze != nil) != e.key.user || !c.Start.Equal(e.key.start) {
		return nil, fmt.Errorf("в %s по смещению %d ожидался фриз %v", f.Name(), row.Offset, e.key.start)
	}
	return &c, nil
}

// Recheck the index on the sampler after the read. An hourly save or
// retention trim may have intervened. Older replies still use the old slice.
func (s *ioService) restoreForKwin(at time.Time, restored *iowatch.Case) ioJournalResult {
	rows := s.caseArchive.rows
	for i, e := range rows {
		k := e.key
		if !k.user || at.Sub(k.end) > userFreezeMerge || at.Before(k.start.Add(-userFreezeMerge)) {
			continue
		}
		if restored == nil || !restored.Start.Equal(k.start) {
			return ioJournalResult{file: s.caseArchive.file, entry: e}
		}
		s.caseArchive.rows = slices.Concat(rows[:i], rows[i+1:])
		s.cases = append(s.cases, *restored)
		s.caseRevision++
		break
	}
	return ioJournalResult{}
}

func (s *ioService) journalLine(ctx context.Context, cursor string, hang *iowatch.UserFreezeSource, inputs *inputObserver) bool {
	done := make(chan ioJournalResult, 1)
	var restored *iowatch.Case
	for ctx.Err() == nil {
		s.post(ctx, func() {
			if ctx.Err() != nil {
				return
			}
			var r ioJournalResult
			if hang != nil {
				r = s.restoreForKwin(hang.At, restored)
			}
			if r.file == nil {
				r.save = s.kwinLine(cursor, hang, inputs)
			}
			done <- r
		})
		select {
		case <-ctx.Done():
			return false
		case r := <-done:
			if r.file == nil {
				return r.save
			}
			var err error
			restored, err = readHistoryCase(r.file, r.entry)
			if err != nil {
				// Do not advance the cursor past an unread record. A new cycle
				// can resume from the previous cursor if this one stops.
				s.postUserFreezeWarnEvery(ctx, time.Now(), "kwin-history", "чтение случая для поздней записи KWin", err)
				select {
				case <-ctx.Done():
				case <-time.After(time.Second):
				}
			}
		}
	}
	return false
}

// A lower daytime threshold or a wider time window used to pick up old
// unreported machine cases on the next step. Reopen only those candidates
// and their overlapping freezes. A restart clears pending in loadCases.
func (s *ioService) recheckDayRoute(next iowatch.Config) {
	old := s.cfg
	if next.DayAlertMin == old.DayAlertMin && next.DayStartHour == old.DayStartHour && next.DayEndHour == old.DayEndHour {
		return
	}
	s.caseRevision++ // the concurrent save selected its tail under the old rules
	disk := s.caseArchive
	if len(disk.rows) == 0 {
		return
	}
	go func() {
		cases, err := dayRouteHistory(disk, next)
		if err != nil {
			s.postWarn(s.ctx, time.Now(), "day-route", "прочитать прежние случаи при смене дневного порога", err)
			return
		}
		if len(cases) == 0 {
			return
		}
		s.post(s.ctx, func() {
			// Rows may have expired or moved to the tail while the read ran.
			rows := slices.Clone(s.caseArchive.rows)
			s.caseArchive.rows = slices.DeleteFunc(rows, func(e ioEntry[ioCaseKey]) bool {
				c, ok := cases[e.key]
				if ok {
					s.cases = append(s.cases, c)
				}
				return ok
			})
			s.caseRevision++
		})
	}()
}

func dayRouteHistory(disk ioArchive[ioCaseKey], cfg iowatch.Config) (map[ioCaseKey]iowatch.Case, error) {
	cases := map[ioCaseKey]iowatch.Case{}
	var machines []ioCaseKey
	for _, e := range disk.rows {
		k := e.key
		if k.pending && dayAlertable(&iowatch.Case{Start: k.start, DurMS: k.duration.Milliseconds()}, cfg) {
			machines = append(machines, k)
			cases[k] = iowatch.Case{}
		}
	}
	if len(machines) == 0 {
		return nil, nil
	}
	for _, e := range disk.rows {
		_, selected := cases[e.key]
		if !selected && (!e.key.user || !slices.ContainsFunc(machines, e.key.near)) {
			continue
		}
		c, err := readHistoryCase(disk.file, e)
		if err != nil {
			return nil, err
		}
		cases[e.key] = *c
	}
	return cases, nil
}
