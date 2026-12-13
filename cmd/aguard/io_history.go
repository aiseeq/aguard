package main

import (
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"time"

	"github.com/aiseeq/aguard/internal/iowatch"
)

// Данные снимка и индекс неизменны, пока их читают сокет или писатель.
type ioProfileArchive struct {
	file      io.ReaderAt
	rows      []ioProfileRow
	unordered bool // исходный порядок файла до первого завершения cgroup
	normalize bool // файл при запуске может содержать строки старой схемы
}

type ioProfileRow struct {
	end  time.Time
	kind string
	iowatch.FileRow
}

func (s *ioService) loadProfiles(now time.Time) error {
	since := now.Add(-s.cfg.ProfilesKeep.D())
	var rows []ioProfileRow
	kinds := map[string]string{}
	file, err := iowatch.ScanProfiles(s.profilesPath, func(p *iowatch.Profile, row iowatch.FileRow) {
		if p.End.Before(since) {
			return
		}
		kind, ok := kinds[p.Kind]
		if !ok {
			kind = p.Kind
			kinds[kind] = kind
		}
		rows = append(rows, ioProfileRow{p.End, kind, row})
	})
	if err != nil {
		return err
	}
	s.profileArchive = ioProfileArchive{file: file, rows: rows, unordered: !slices.IsSortedFunc(rows, compareProfileEnd), normalize: true}
	return nil
}

func compareProfileEnd(a, b ioProfileRow) int { return a.end.Compare(b.end) }

// Срок применяется только к уже завершённым профилям. У cgroup, закрытой
// после увеличения profiles_keep, последний замер может быть старше прежней границы.
func (s *ioService) trimProfiles(now time.Time) {
	since := now.Add(-s.keepCfg().ProfilesKeep.D())
	rows := s.profileArchive.rows
	if s.profileArchive.unordered {
		// Как у прежнего списка, до первого завершения срок проверяется
		// по первой строке. При обрезке сохраняется порядок остальных.
		if len(s.ended) == 0 {
			if !rows[0].end.Before(since) {
				return
			}
			rows = slices.DeleteFunc(slices.Clone(rows), func(r ioProfileRow) bool { return r.end.Before(since) })
			s.profileArchive.rows = rows
			s.profileArchive.unordered = !slices.IsSortedFunc(rows, compareProfileEnd)
			s.profileRevision++
			return
		}
		// Начатые ответы и уже запущенная запись сохраняют прежний порядок.
		rows = slices.Clone(rows)
		slices.SortStableFunc(rows, compareProfileEnd)
		s.profileArchive.unordered = false
		s.profileRevision++
	}
	start, _ := slices.BinarySearchFunc(rows, since, func(row ioProfileRow, at time.Time) int { return row.end.Compare(at) })
	s.profileArchive.rows = rows[start:]
	for i := range s.ended {
		if s.ended[i].End.Before(since) {
			s.ended = iowatch.FilterProfiles(s.ended, "", since)
			s.profileRevision++
			return
		}
	}
	if start != 0 {
		s.profileRevision++
	}
}

type ioProfileHistory struct {
	disk  ioProfileArchive
	tail  []iowatch.Profile
	kind  string
	since time.Time
}

func (s *ioService) profileHistory(kind string, since time.Time) ioProfileHistory {
	tail := slices.Clone(s.ended)
	iowatch.SortProfiles(tail)
	return ioProfileHistory{s.profileArchive, tail, kind, since}
}

// Ответ и часовая копия сливают два отсортированных списка. При равном End
// сохранённые записи идут первыми, как при стабильной сортировке после append.
func (h ioProfileHistory) walk(emit func(ioProfileRow, []byte) error) error {
	var buf []byte
	old, fresh := h.disk.rows, h.tail
	for len(old) > 0 || len(fresh) > 0 {
		var row ioProfileRow
		var p *iowatch.Profile
		if len(fresh) > 0 && (len(old) == 0 || fresh[0].End.Before(old[0].end)) {
			p, fresh = &fresh[0], fresh[1:]
			row.end, row.kind = p.End, p.Kind
		} else {
			row, old = old[0], old[1:]
		}
		if row.end.Before(h.since) || h.kind != "" && row.kind != h.kind {
			continue
		}
		if p == nil {
			if int64(cap(buf)) < row.Size {
				buf = make([]byte, row.Size)
			}
			buf = buf[:row.Size]
			if _, err := h.disk.file.ReadAt(buf, row.Offset); err != nil {
				return fmt.Errorf("чтение профиля по смещению %d: %w", row.Offset, err)
			}
			if h.disk.normalize {
				p = new(iowatch.Profile)
				if err := json.Unmarshal(buf, p); err != nil {
					return fmt.Errorf("разбор профиля по смещению %d: %w", row.Offset, err)
				}
			}
		}
		raw := buf
		if p != nil {
			var err error
			raw, err = json.Marshal(p)
			if err != nil {
				return fmt.Errorf("кодирование профиля %q: %w", p.Name, err)
			}
		}
		if err := emit(row, raw); err != nil {
			return err
		}
	}
	return nil
}

func (h ioProfileHistory) source(emit func([]byte) error) error {
	return h.walk(func(_ ioProfileRow, b []byte) error { return emit(b) })
}

// Цикл передаёт снимок писателю, а новый индекс принимает через extra.
// За время записи могли добавиться профили. Если при этом прошла обрезка,
// прежний индекс и изменённый хвост остаются вместе до следующей записи.
func (s *ioService) saveProfileHistory(now time.Time) func() (func(), error) {
	s.trimProfiles(now)
	h := s.profileHistory("", time.Time{})
	rev := s.profileRevision
	return func() (func(), error) {
		rows := make([]ioProfileRow, 0, len(h.disk.rows)+len(h.tail))
		var offset int64
		file, err := iowatch.SaveProfileSnapshot(s.profilesPath, func(emit func([]byte) error) error {
			return h.walk(func(row ioProfileRow, b []byte) error {
				row.Offset, row.Size = offset, int64(len(b))
				rows = append(rows, row)
				offset += row.Size + 1
				return emit(b)
			})
		})
		if err != nil {
			return nil, err
		}
		return func() {
			if rev != s.profileRevision {
				return
			}
			s.profileArchive = ioProfileArchive{file: file, rows: rows, unordered: h.disk.unordered}
			s.ended = slices.Delete(s.ended, 0, len(h.tail))
		}, nil
	}
}
