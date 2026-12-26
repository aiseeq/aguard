package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aiseeq/aguard/internal/cpuwatch"
	"github.com/aiseeq/aguard/internal/disk"
	"github.com/aiseeq/aguard/internal/noatime"
	"github.com/aiseeq/aguard/internal/prune"
	"github.com/aiseeq/aguard/internal/record"
	"github.com/aiseeq/akit/v2/session"
)

const loadLimitMinutes = 30
const loadLimitRetryInterval = 10 * time.Minute
const loadLimitMaxLine = 8 * 1024 * 1024
const loadLimitEpisodeGap = 2 * time.Minute

var errSkipMalformedJSONLine = errors.New("пропущена битая строка JSONL")

type loadLimitDay struct {
	Date           string               `json:"date,omitempty"`
	Minutes        int                  `json:"minutes,omitempty"`
	Episodes       int                  `json:"episodes,omitempty"`
	CurrentEpisode int                  `json:"current_episode,omitempty"`
	Longest        int                  `json:"longest,omitempty"`
	Threshold      float64              `json:"threshold,omitempty"`
	RetryAfter     map[string]time.Time `json:"retry_after,omitempty"`
	LastRound      time.Time            `json:"last_round"`
	Owners         map[string]float64   `json:"owners,omitempty"`
	Unowned        float64              `json:"unowned,omitempty"`
	GraftUnowned   float64              `json:"graft_unowned,omitempty"`
	Sent           map[string]bool      `json:"sent,omitempty"`
	// Night — минуты ночного окна [quiet] overload: в письмо не входят, в архив суток входят.
	Night *loadLimitDay `json:"night,omitempty"`
}

// addNight — замер внутри ночного окна.
func (d *loadLimitDay) addNight(at time.Time, threshold float64, la1 float64, loads []cpuwatch.Load) {
	if date := at.Format(time.DateOnly); d.Date != date {
		*d = loadLimitDay{Date: date}
	}
	if d.Night == nil {
		d.Night = &loadLimitDay{}
	}
	d.Night.add(at, threshold, la1, loads)
}

// total — сутки целиком, с ночным окном.
func (d loadLimitDay) total() loadLimitDay {
	n := d.Night
	d.Night = nil
	if n == nil || d.Threshold != 0 && n.Threshold != d.Threshold { // порог сменили среди суток: минуты по разным порогам не складываются
		return d
	}
	d.Minutes += n.Minutes
	d.Episodes += n.Episodes
	d.Longest = max(d.Longest, n.Longest)
	if d.Threshold == 0 {
		d.Threshold = n.Threshold
	}
	d.Unowned += n.Unowned
	d.GraftUnowned += n.GraftUnowned
	owners := maps.Clone(n.Owners)
	if owners == nil {
		owners = map[string]float64{}
	}
	for name, cpu := range d.Owners {
		owners[name] += cpu
	}
	d.Owners = owners
	return d
}

func (d *loadLimitDay) add(at time.Time, threshold float64, la1 float64, loads []cpuwatch.Load) {
	date := at.Format(time.DateOnly)
	if d.Date != date {
		*d = loadLimitDay{Date: date, Owners: map[string]float64{}, Sent: map[string]bool{}}
	}
	if d.Threshold != 0 && d.Threshold != threshold { // порог сменили среди суток: счёт заново, отметки о письмах остаются
		*d = loadLimitDay{Date: date, Night: d.Night, Sent: d.Sent, RetryAfter: d.RetryAfter}
	}
	if !d.LastRound.IsZero() && at.Sub(d.LastRound) > loadLimitEpisodeGap {
		d.CurrentEpisode = 0
	}
	d.LastRound = at
	if d.Owners == nil {
		d.Owners = map[string]float64{}
	}
	if d.Sent == nil {
		d.Sent = map[string]bool{}
	}
	d.Threshold = threshold
	if la1 <= threshold {
		d.CurrentEpisode = 0
		return
	}
	d.Minutes++
	if d.CurrentEpisode == 0 {
		d.Episodes++
	}
	d.CurrentEpisode++
	if d.CurrentEpisode > d.Longest {
		d.Longest = d.CurrentEpisode
	}
	for _, l := range loads {
		if l.CPU > 0 && l.Owner.Master != "" {
			d.Owners[l.Owner.Master] += l.CPU
		} else if l.CPU > 0 && l.Owner.Label == "graft-heavy без хозяина" {
			d.GraftUnowned += l.CPU
		} else if l.CPU > 0 {
			d.Unowned += l.CPU
		}
	}
}

func (d *loadLimitDay) topOwners() []string {
	type entry struct {
		name string
		cpu  float64
	}
	all := make([]entry, 0, len(d.Owners))
	for n, c := range d.Owners {
		if c > 0 {
			all = append(all, entry{n, c})
		}
	}
	sort.Slice(all, func(i, j int) bool {
		if all[i].cpu != all[j].cpu {
			return all[i].cpu > all[j].cpu
		}
		return all[i].name < all[j].name
	})
	if len(all) > 3 {
		all = all[:3]
	}
	out := make([]string, 0, len(all))
	for _, e := range all {
		out = append(out, e.name)
	}
	return out
}

func (a *app) cpuLoadLimitDay(cfg *cpuwatch.Config, h *cpuHost, s *cpuwatch.Sample, now time.Time) error {
	ops := a.cpuDayOps
	if ops == nil {
		ops = &cpuDayOperations{
			alive: a.reg.Alive,
			past:  pastLoadSummary,
			send: func(cfg *cpuwatch.Config, alive map[string]session.Info, to string, msg string, value int64) error {
				return a.cpuSend(cfg, alive, to, "cpu.day", msg, value)
			},
			persist: func(h *cpuHost) error { return saveCPUHostState(h.state, h) },
		}
	}
	return a.cpuLoadLimitDayWithOps(cfg, h, s, now, ops)
}

type cpuDayOperations struct {
	alive   func() (map[string]session.Info, error)
	past    func(string, string, string, time.Time, time.Time) (pastLoadResult, error)
	send    func(*cpuwatch.Config, map[string]session.Info, string, string, int64) error
	persist func(*cpuHost) error
}

func (a *app) cpuLoadLimitDayWithOps(cfg *cpuwatch.Config, h *cpuHost, s *cpuwatch.Sample, now time.Time, ops *cpuDayOperations) error {
	if h.day.Date != "" && h.day.Date != now.Format(time.DateOnly) {
		h.pendingDays = append(h.pendingDays, h.day)
		h.day = loadLimitDay{}
	}
	if err := a.archivePendingCPUDays(h); err != nil {
		a.warn("cpu", "итог суток не сохранён; повторю на следующем проходе", "host", h.win.Name, "err", err)
	}
	threshold := s.OverloadThreshold()
	if a.overloadQuiet(now) {
		h.day.addNight(now, threshold, s.Load.Avg1, s.CPULoads)
		return nil
	}
	h.day.add(now, threshold, s.Load.Avg1, s.CPULoads)
	if !loadLimitReady(h.day) {
		return nil
	}
	recipients := append([]string{cfg.Lead}, h.day.topOwners()...)
	recipients = unsentLoadLimitRecipients(recipients, h.day.Sent)
	if len(recipients) == 0 {
		return nil
	}
	var alive map[string]session.Info
	if cfg.Mode == cpuwatch.ModeAlert {
		var err error
		alive, err = ops.alive()
		if err != nil {
			return fmt.Errorf("живые сессии: %w", err)
		}
	}
	if cfg.Mode == cpuwatch.ModeAlert {
		recipients = liveLoadLimitRecipients(recipients, alive)
	}
	recipients = dueLoadLimitRecipients(recipients, h.day.RetryAfter, now)
	if len(recipients) == 0 {
		return nil
	}
	home := a.home
	cache := filepath.Join(home, ".cache", "graft")
	dayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	past, err := ops.past(filepath.Join(cache, "admissions.jsonl"), filepath.Join(cache, "stats.jsonl"), home, dayStart, now.Add(time.Nanosecond))
	if err != nil {
		return fmt.Errorf("сводка --past-load: %w", err)
	}
	if past.ProjectsErr != nil {
		a.warn("cpu", "сводка --past-load: проекты папок s/<N>", "err", past.ProjectsErr)
	}
	message := h.day.message(past.Rows, past.Skipped)
	send := func(to, body string) error { return ops.send(cfg, alive, to, body, int64(h.day.Minutes)) }
	err = dispatchLoadLimitRecipientsAt(&h.day, recipients, message, now, send, func() error { return ops.persist(h) })
	if quietOnly(err) {
		a.quietFailure("cpu", err)
	}
	return err
}

func (a *app) archivePendingCPUDays(h *cpuHost) error {
	if len(h.pendingDays) == 0 {
		return nil
	}
	if a.stateDir == "" {
		return errors.New("пустой каталог состояния CPU")
	}
	path := filepath.Join(a.dir("cpu"), "days.jsonl")
	var errs []error
	kept := h.pendingDays[:0]
	for _, day := range h.pendingDays {
		if err := archiveCPUDay(path, h.win.Name, day); err != nil {
			errs = append(errs, err)
			kept = append(kept, day)
		}
	}
	h.pendingDays = kept
	return errors.Join(errs...)
}

type cpuDayRecord struct {
	Machine      string             `json:"machine"`
	Date         string             `json:"date"`
	Minutes      int                `json:"minutes"`
	Episodes     int                `json:"episodes"`
	Longest      int                `json:"longest"`
	Threshold    float64            `json:"threshold"`
	Owners       map[string]float64 `json:"owners,omitempty"`
	Unowned      float64            `json:"unowned,omitempty"`
	GraftUnowned float64            `json:"graft_unowned,omitempty"`
}

func archiveCPUDay(path, machine string, day loadLimitDay) error {
	day = day.total()
	if strings.TrimSpace(path) == "" {
		return errors.New("пустой путь архива CPU")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("create CPU day archive directory: %w", err)
	}
	var rows []cpuDayRecord
	if data, err := os.ReadFile(path); err == nil {
		for line := range bytes.SplitSeq(data, []byte{'\n'}) {
			if len(bytes.TrimSpace(line)) == 0 {
				continue
			}
			var row cpuDayRecord
			if json.Unmarshal(line, &row) == nil {
				rows = append(rows, row)
			}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	for _, row := range rows {
		if row.Machine == machine && row.Date == day.Date {
			return nil
		}
	}
	rows = append(rows, cpuDayRecord{Machine: machine, Date: day.Date, Minutes: day.Minutes, Episodes: day.Episodes, Longest: day.Longest, Threshold: day.Threshold, Owners: day.Owners, Unowned: day.Unowned, GraftUnowned: day.GraftUnowned})
	seen, kept := 0, make([]cpuDayRecord, 0, len(rows))
	for i := len(rows) - 1; i >= 0; i-- {
		if rows[i].Machine == machine {
			seen++
			if seen > 60 {
				continue
			}
		}
		kept = append(kept, rows[i])
	}
	rows = kept
	var out bytes.Buffer
	for i := len(rows) - 1; i >= 0; i-- {
		b, err := json.Marshal(rows[i])
		if err != nil {
			return fmt.Errorf("marshal CPU day archive row: %w", err)
		}
		out.Write(b)
		out.WriteByte('\n')
	}
	return record.WriteFileAtomic(path, out.Bytes(), 0o600)
}

func quietOnly(err error) bool {
	if err == nil {
		return false
	}
	if many, ok := err.(interface{ Unwrap() []error }); ok {
		parts := many.Unwrap()
		if len(parts) == 0 {
			return false
		}
		for _, part := range parts {
			if !quietOnly(part) {
				return false
			}
		}
		return true
	}
	if one, ok := err.(interface{ Unwrap() error }); ok {
		return quietOnly(one.Unwrap())
	}
	return err == errQuiet
}

func loadLimitReady(day loadLimitDay) bool { return day.Minutes >= loadLimitMinutes }

func liveLoadLimitRecipients(recipients []string, alive map[string]session.Info) []string {
	var live []string
	seen := map[string]bool{}
	for _, to := range recipients {
		if to == "" || seen[to] {
			continue
		}
		if info, ok := alive[to]; ok && info.SocketPath != "" {
			live = append(live, to)
			seen[to] = true
		}
	}
	return live
}

func unsentLoadLimitRecipients(recipients []string, sent map[string]bool) []string {
	var unsent []string
	for _, to := range recipients {
		if to != "" && !sent[to] {
			unsent = append(unsent, to)
		}
	}
	return unsent
}

func dueLoadLimitRecipients(recipients []string, retryAfter map[string]time.Time, now time.Time) []string {
	var due []string
	for _, to := range recipients {
		if until := retryAfter[to]; until.IsZero() || !now.Before(until) {
			due = append(due, to)
		}
	}
	return due
}

func dispatchLoadLimitRecipientsAt(day *loadLimitDay, recipients []string, message string, now time.Time, send func(string, string) error, persist func() error) error {
	// If both sending and persisting the rollback fail, disk may retain Sent=true;
	// after a restart that recipient can be suppressed without a retry.
	if day.Sent == nil {
		day.Sent = map[string]bool{}
	}
	seen := map[string]bool{}
	var sendErrors []error
	for _, to := range recipients {
		if to == "" || seen[to] || day.Sent[to] {
			continue
		}
		seen[to] = true
		day.Sent[to] = true
		if err := persist(); err != nil {
			delete(day.Sent, to)
			return err
		}
		if err := send(to, message); err != nil {
			delete(day.Sent, to)
			if day.RetryAfter == nil {
				day.RetryAfter = map[string]time.Time{}
			}
			day.RetryAfter[to] = now.Add(loadLimitRetryInterval)
			if saveErr := persist(); saveErr != nil {
				return errors.Join(err, saveErr)
			}
			sendErrors = append(sendErrors, err)
		} else if day.RetryAfter != nil {
			delete(day.RetryAfter, to)
		}
	}
	return errors.Join(sendErrors...)
}

func (d loadLimitDay) message(past []pastLoadRow, skipped int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "За %s LA1 выше порога перегрузки %.2f держался %d %s; эпизодов: %d, самый долгий: %d %s.\n", d.Date, d.Threshold, d.Minutes, russianMinutes(d.Minutes), d.Episodes, d.Longest, russianMinutes(d.Longest))
	if d.Night != nil {
		b.WriteString("Минуты ночного окна [quiet] overload сюда не входят; окно --past-load считается от полуночи.\n")
	}
	owners := d.topOwners()
	total := 0.0
	ownerNames := slices.Sorted(maps.Keys(d.Owners))
	for _, name := range ownerNames {
		total += d.Owners[name]
	}
	total += d.Unowned
	total += d.GraftUnowned
	if len(owners) > 0 {
		b.WriteString("Главные владельцы по ядро-минутам:\n")
		for _, n := range owners {
			pct := 0.0
			if total > 0 {
				pct = 100 * d.Owners[n] / total
			}
			fmt.Fprintf(&b, "%s — %.1f%%\n", n, pct)
		}
	}
	if d.Unowned > 0 {
		fmt.Fprintf(&b, "без хозяина — %.1f%%\n", d.Unowned*100/total)
	}
	if d.GraftUnowned > 0 {
		fmt.Fprintf(&b, "graft-heavy без хозяина — %.1f%%\n", d.GraftUnowned*100/total)
	}
	if len(past) == 0 {
		b.WriteString("Допуски graft с --past-load: нет\n")
	} else {
		b.WriteString("Допуски graft с --past-load:\n")
	}
	for _, r := range past {
		fmt.Fprintf(&b, "%s\t%d\t%s\n", r.Project, r.Count, r.Reason)
	}
	fmt.Fprintf(&b, "Битых строк среди отобранных admissions/stats: %d\n", skipped)
	return strings.TrimSpace(b.String())
}

func russianMinutes(n int) string {
	lastTwo := n % 100
	if lastTwo >= 11 && lastTwo <= 14 {
		return "минут"
	}
	switch n % 10 {
	case 1:
		return "минута"
	case 2, 3, 4:
		return "минуты"
	default:
		return "минут"
	}
}

type pastLoadRow struct {
	Project string
	Count   int
	Reason  string
}
type pastAdmission struct {
	Time     string `json:"time"`
	Run      string `json:"run"`
	Kind     string `json:"kind"`
	Verdict  string `json:"verdict"`
	PastLoad string `json:"past_load"`
}
type pastStat struct {
	Run     string `json:"run"`
	Repo    string `json:"repo"`
	Project string `json:"project"`
}

// Graft records admissions through internal/loadgate/admission.go:writeAdmission and
// stats through internal/stats.Append; both use encoding/json's compact Marshal output.
// Their keys, separators and ASCII run values therefore have the compact encoding searched below.

func rotationFilesSince(path string, since time.Time) ([]string, error) {
	matches, err := filepath.Glob(path + ".*")
	if err != nil {
		return nil, fmt.Errorf("поиск ротаций %s: %w", path, err)
	}
	var files []string
	candidates := append([]string{path}, matches...)
	for _, p := range candidates {
		if p != path {
			suffix := strings.TrimPrefix(p, path+".")
			if suffix == "" {
				continue
			}
			if _, e := strconv.Atoi(suffix); e != nil {
				continue
			}
		}
		info, e := os.Stat(p)
		if errors.Is(e, os.ErrNotExist) {
			continue
		}
		if e != nil {
			return nil, fmt.Errorf("проверка файла %s: %w", p, e)
		}
		if !info.ModTime().Before(since.Add(-24 * time.Hour)) {
			files = append(files, p)
		}
	}
	sort.Slice(files, func(i, j int) bool {
		if files[i] == path {
			return false
		}
		if files[j] == path {
			return true
		}
		iSuffix := strings.TrimPrefix(files[i], path+".")
		jSuffix := strings.TrimPrefix(files[j], path+".")
		iNum, iErr := strconv.Atoi(iSuffix)
		jNum, jErr := strconv.Atoi(jSuffix)
		if iErr != nil || jErr != nil {
			return files[i] < files[j]
		}
		return iNum > jNum
	})
	return files, nil
}

func scanJSONLines(paths []string, open func(string) (io.ReadCloser, error), fn func([]byte) error) (int, error) {
	skipped := 0
	for _, p := range paths {
		f, e := open(p)
		if e != nil {
			if errors.Is(e, os.ErrNotExist) {
				continue
			}
			return skipped, e
		}
		r := bufio.NewReaderSize(f, 64*1024)
		var line []byte
		tooLong := false
		for {
			part, readErr := r.ReadSlice('\n')
			complete := len(part) > 0 && part[len(part)-1] == '\n'
			if !tooLong {
				if len(line)+len(part) > loadLimitMaxLine {
					tooLong = true
					line = nil
				} else {
					line = append(line, part...)
				}
			}
			if errors.Is(readErr, bufio.ErrBufferFull) {
				continue
			}
			if readErr != nil && !errors.Is(readErr, io.EOF) {
				_ = f.Close()
				return skipped, readErr
			}
			if complete {
				bad := tooLong
				var lineErr error
				if !tooLong {
					bad, lineErr = processJSONLine(bytes.TrimSuffix(line, []byte{'\n'}), fn)
				}
				if bad {
					skipped++
				}
				if lineErr != nil {
					_ = f.Close()
					return skipped, lineErr
				}
			}
			line = nil
			tooLong = false
			if errors.Is(readErr, io.EOF) {
				// Unterminated suffix may still be in the writer's buffer; only LF commits a JSONL record.
				break
			}
		}
		ce := f.Close()
		if ce != nil {
			return skipped, ce
		}
	}
	return skipped, nil
}

func processJSONLine(line []byte, fn func([]byte) error) (bool, error) {
	err := fn(line)
	if errors.Is(err, errSkipMalformedJSONLine) {
		return true, nil
	}
	return false, err
}

type pastLoadResult struct {
	Rows        []pastLoadRow
	Skipped     int
	IndexedRuns int
	// ProjectsErr — хозяева папок s/<N> не прочитались: допуски из них остались без проекта, остальная сводка верна.
	ProjectsErr error
}

type windowAdmission struct {
	Run, Kind, PastLoad string
}

func pastLoadSummary(admissionsPath, statsPath, home string, since, until time.Time) (pastLoadResult, error) {
	open := func(path string) (io.ReadCloser, error) { return os.Open(path) }
	return pastLoadSummaryWithOpen(admissionsPath, statsPath, home, since, until, open)
}

func pastLoadSummaryWithOpen(admissionsPath, statsPath, home string, since, until time.Time, open func(string) (io.ReadCloser, error)) (pastLoadResult, error) {
	admFiles, err := rotationFilesSince(admissionsPath, since)
	if err != nil {
		return pastLoadResult{}, fmt.Errorf("ротации admissions: %w", err)
	}
	admissions, neededRuns, skipped, err := windowAdmissions(admFiles, since, until, open)
	if err != nil {
		return pastLoadResult{}, fmt.Errorf("чтение admissions: %w", err)
	}
	var statsFiles []string
	if len(neededRuns) > 0 {
		statsFiles, err = rotationFilesSince(statsPath, since)
	}
	if err != nil {
		return pastLoadResult{}, fmt.Errorf("ротации stats: %w", err)
	}
	paths, err := newProjectPaths(home)
	if err != nil {
		return pastLoadResult{}, fmt.Errorf("пути проектов: %w", err)
	}
	byRun, badStats, err := statsByRun(statsFiles, neededRuns, open)
	if err != nil {
		return pastLoadResult{}, fmt.Errorf("индексация stats: %w", err)
	}
	counts, err := pastAdmissionCounts(admissions, byRun, paths)
	if err != nil {
		return pastLoadResult{}, fmt.Errorf("подсчёт admissions: %w", err)
	}
	return pastLoadResult{Rows: sortedPastRows(counts), Skipped: skipped + badStats, IndexedRuns: len(byRun), ProjectsErr: paths.err}, nil
}

func windowAdmissions(files []string, since, until time.Time, open func(string) (io.ReadCloser, error)) ([]windowAdmission, map[string]bool, int, error) {
	var admissions []windowAdmission
	needed := map[string]bool{}
	longLines, err := scanJSONLines(files, open, func(line []byte) error {
		if !bytes.Contains(line, []byte{'"', 'p', 'a', 's', 't', '_', 'l', 'o', 'a', 'd', '"', ':'}) {
			return nil
		}
		var admission pastAdmission
		if err := json.Unmarshal(line, &admission); err != nil {
			return errSkipMalformedJSONLine
		}
		if admission.Verdict != "admitted" || admission.PastLoad == "" {
			return nil
		}
		at, err := time.Parse(time.RFC3339Nano, admission.Time)
		if err != nil {
			return errSkipMalformedJSONLine
		}
		if at.Before(since) || !at.Before(until) {
			return nil
		}
		admissions = append(admissions, windowAdmission{admission.Run, admission.Kind, admission.PastLoad})
		if admission.Run != "" {
			needed[admission.Run] = true
		}
		return nil
	})
	if err != nil {
		return nil, nil, longLines, fmt.Errorf("скан admissions: %w", err)
	}
	return admissions, needed, longLines, nil
}

func statsByRun(files []string, needed map[string]bool, open func(string) (io.ReadCloser, error)) (map[string]pastStat, int, error) {
	byRun := map[string]pastStat{}
	longLines, err := scanJSONLines(files, open, func(line []byte) error {
		if !containsNeededRun(line, needed) {
			return nil
		}
		var stat pastStat
		if err := json.Unmarshal(line, &stat); err != nil {
			return errSkipMalformedJSONLine
		}
		if stat.Run != "" && needed[stat.Run] {
			if _, exists := byRun[stat.Run]; !exists {
				byRun[stat.Run] = stat
			}
		}
		return nil
	})
	if err != nil {
		return nil, longLines, fmt.Errorf("чтение stats: %w", err)
	}
	return byRun, longLines, nil
}

func containsNeededRun(line []byte, needed map[string]bool) bool {
	key := []byte{'"', 'r', 'u', 'n', '"', ':'}
	for offset := 0; offset < len(line); {
		rel := bytes.Index(line[offset:], key)
		if rel < 0 {
			return false
		}
		start := offset + rel + len(key)
		if start < len(line) && line[start] == '"' {
			end := bytes.IndexByte(line[start+1:], '"')
			if end >= 0 && needed[string(line[start+1:start+1+end])] {
				return true
			}
		}
		offset = start
	}
	return false
}

// projectPaths — по чему путь запуска относят к проекту.
type projectPaths struct {
	home  string
	known []string // папки проектов (knownProjectPaths)
	// scratchpads — «claude-1000/s/<N>» -> id сессии -> папка её проекта; читается, когда встретился такой путь.
	scratchpads func() (map[string]map[string]string, error)
	err         error // почему scratchpads не прочитались
}

func newProjectPaths(home string) (*projectPaths, error) {
	known, err := knownProjectPaths(home)
	if err != nil {
		return nil, err
	}
	return &projectPaths{home: home, known: known, scratchpads: sync.OnceValues(func() (map[string]map[string]string, error) {
		return prune.ScratchpadOwners(filepath.Join(home, ".claude", "projects"))
	})}, nil
}

func knownProjectPaths(home string) ([]string, error) {
	var known []string
	for _, base := range []string{"git", "work"} {
		root := filepath.Join(home, base)
		entries, err := noatime.ReadDir(root)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("список проектов %s: %w", root, err)
		}
		for _, entry := range entries {
			if entry.IsDir() {
				known = append(known, filepath.Join(root, entry.Name()))
			}
		}
	}
	sort.Strings(known)
	return known, nil
}

func pastAdmissionCounts(admissions []windowAdmission, byRun map[string]pastStat, paths *projectPaths) (map[string]int, error) {
	counts := map[string]int{}
	for _, admission := range admissions {
		name := ""
		if stat, ok := byRun[admission.Run]; ok {
			var err error
			name, err = paths.projectName(stat.Repo, stat.Project)
			if err != nil {
				return nil, fmt.Errorf("проект для run %q: %w", admission.Run, err)
			}
		}
		if name == "" {
			kind, _, _ := strings.Cut(admission.Kind, ":")
			name = "?" + kind
		}
		counts[name+"\x00"+admission.PastLoad]++
	}
	return counts, nil
}

func sortedPastRows(counts map[string]int) []pastLoadRow {
	rows := make([]pastLoadRow, 0, len(counts))
	for key, count := range counts {
		parts := strings.SplitN(key, "\x00", 2)
		rows = append(rows, pastLoadRow{parts[0], count, parts[1]})
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].Project != rows[j].Project {
			return rows[i].Project < rows[j].Project
		}
		if rows[i].Count != rows[j].Count {
			return rows[i].Count > rows[j].Count
		}
		return rows[i].Reason < rows[j].Reason
	})
	return rows
}

func (p *projectPaths) projectName(repo, project string) (string, error) {
	for _, path := range []string{repo, project} {
		if path == "" {
			continue
		}
		path = strings.TrimSuffix(path, "/.git")
		if name, ok, err := worktreeProject(p.home, path); err != nil {
			return "", err
		} else if ok {
			return name, nil
		}
		if name := p.claudeTmpProject(path); name != "" {
			return name, nil
		}
		if name := gitWorkProject(path, p.known); name != "" {
			return name, nil
		}
	}
	return "", nil
}

func worktreeProject(home, path string) (string, bool, error) {
	root := filepath.Join(home, ".cache", "worktrees")
	if !strings.HasPrefix(path, root+string(os.PathSeparator)) {
		return "", false, nil
	}
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return "", false, fmt.Errorf("путь worktree %q: %w", path, err)
	}
	return strings.Split(rel, string(os.PathSeparator))[0], true, nil
}

// claudeTmpProject — проект временной папки сессии: claude-<uid>/<папка проекта>/<сессия> или claude-<uid>/s/<N>.
func (p *projectPaths) claudeTmpProject(path string) string {
	rel, ok := strings.CutPrefix(path, filepath.Join(p.home, ".cache", "claude-tmp")+string(os.PathSeparator))
	if !ok {
		return ""
	}
	parts := strings.Split(rel, string(os.PathSeparator))
	if len(parts) < 2 {
		return ""
	}
	folders := []string{parts[1]}
	if parts[1] == "s" {
		if len(parts) < 3 {
			return ""
		}
		pads, err := p.scratchpads()
		if err != nil {
			p.err = err
			return ""
		}
		folders = slices.Collect(maps.Values(pads[filepath.Join(parts[:3]...)]))
	}
	for _, project := range p.known {
		if slices.Contains(folders, disk.ProjectKey(project)) {
			return filepath.Base(project)
		}
	}
	return ""
}

func gitWorkProject(path string, known []string) string {
	for _, project := range known {
		if path == project || strings.HasPrefix(path, project+string(os.PathSeparator)) {
			return filepath.Base(project)
		}
	}
	return ""
}

func (a *app) cpuPastLoad(args []string) error {
	fs := flag.NewFlagSet("cpu past-load", flag.ContinueOnError)
	adm := fs.String("admissions", "", "admissions.jsonl")
	stats := fs.String("stats", "", "stats.jsonl")
	lo := fs.String("since", "", "начало окна RFC3339")
	hi := fs.String("until", "", "конец окна RFC3339")
	if err := fs.Parse(args); err != nil {
		return fmt.Errorf("флаги cpu past-load: %w", err)
	}
	home := a.home
	if home == "" {
		return errors.New("домашняя папка не задана")
	}
	cache := filepath.Join(home, ".cache")
	if *adm == "" {
		*adm = filepath.Join(cache, "graft", "admissions.jsonl")
	}
	if *stats == "" {
		*stats = filepath.Join(cache, "graft", "stats.jsonl")
	}
	now := time.Now()
	loc := now.Location()
	start := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, loc)
	end := now
	var err error
	if *lo != "" {
		start, err = time.Parse(time.RFC3339, *lo)
		if err != nil {
			return fmt.Errorf("--since: %w", err)
		}
	}
	if *hi != "" {
		end, err = time.Parse(time.RFC3339, *hi)
		if err != nil {
			return fmt.Errorf("--until: %w", err)
		}
	}
	rows, err := pastLoadSummary(*adm, *stats, home, start, end)
	if err != nil {
		return fmt.Errorf("сводка --past-load: %w", err)
	}
	if rows.ProjectsErr != nil {
		fmt.Fprintf(os.Stderr, "aguard cpu past-load: проекты папок s/<N> не прочитаны: %v\n", rows.ProjectsErr)
	}
	for _, r := range rows.Rows {
		fmt.Fprintf(a.writer(), "%s\t%d\t%s\n", r.Project, r.Count, r.Reason)
	}
	fmt.Fprintf(os.Stderr, "aguard cpu past-load: битых строк среди отобранных admissions/stats: %d\n", rows.Skipped)
	return nil
}

func (a *app) writer() io.Writer {
	if a.out != nil {
		return a.out
	}
	return os.Stdout
}
