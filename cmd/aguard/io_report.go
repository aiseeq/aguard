package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/aiseeq/aguard/internal/guiwatch"
	"github.com/aiseeq/aguard/internal/ioroute"
	"github.com/aiseeq/aguard/internal/iowatch"
	"github.com/aiseeq/aguard/internal/noatime"
)

// Сводки случаев фриза: строка и разбор случая, итог за период (`aguard io report`) и перевод
// старых снимков событий в случаи (`aguard io import`).

// ioCaseLine — строка случая: начало, длительность, простой и чей он, главный виновник.
func ioCaseLine(c *iowatch.Case) string {
	cause := "io"
	if c.MemFullMS > c.IOFullMS {
		cause = "память"
	}
	line := fmt.Sprintf("%s, %s (простой %s, %s; пик шага %d мс)", c.Start.Format("02.01 15:04:05"), ioSeconds(c.DurMS),
		ioSeconds(c.IdleMS), cause, c.PeakMS)
	if c.DeviceStall {
		line += ", остановка устройства"
		if c.DeviceStallAwaitMS > 0 {
			line += fmt.Sprintf("; устройство NVMe стояло (задержка записи до %d мс)", c.DeviceStallAwaitMS)
		} else {
			line += "; устройство NVMe стояло (задержка записи неизвестна)"
		}
	}
	if c.BtrfsCommitMaxMS >= 1000 {
		line += fmt.Sprintf(", коммит btrfs до %d мс", c.BtrfsCommitMaxMS)
	}
	if c.VRateMin != nil && *c.VRateMin < 100 {
		line += ", iocost vrate до " + formatIOVRate(*c.VRateMin) + " %"
		if c.VRateBeforeCase != nil {
			line += " (за 5 с до — " + formatIOVRate(*c.VRateBeforeCase) + " %)"
		}
	}
	if attribution := ioCaseAttribution(c); attribution != "" {
		line += ", " + attribution
	}
	line += cloneWriterAttribution(c.Culprits)
	line += sudoAttribution(c.Sudo, c.Culprits, false, "главная")
	if c.Sudo == nil || c.ForeignSudo == nil || c.Sudo.Session == "" || c.Sudo.Session != c.ForeignSudo.Session {
		line += sudoAttribution(c.ForeignSudo, c.Culprits, true, "чужая")
	}
	if c.Culprits != nil && len(c.Culprits.CappedIdle) > 0 {
		who := make([]string, 0, len(c.Culprits.CappedIdle))
		for _, g := range c.Culprits.CappedIdle {
			who = append(who, fmt.Sprintf("%s %d мс", g.Name, g.Value))
		}
		line += fmt.Sprintf("; ожидание под потолком io.max (%s); вне потолка простой до %d мс", strings.Join(who, ", "), c.OutsideIdleMS)
		if c.Capped {
			line += ", не фриз машины"
		}
	}
	if c.DiscardOps != 0 || c.DiscardMS != 0 {
		line += fmt.Sprintf("; discard %d ops, задержки %d мс", c.DiscardOps, c.DiscardMS)
	}
	return line
}

func cloneWriterAttribution(c *iowatch.Culprit) string {
	if c == nil || len(c.CloneWriters) == 0 {
		return ""
	}
	writer := c.CloneWriters[0]
	certainty := "вероятно"
	if 2*writer.RChar >= writer.WChar {
		certainty = "возможно"
	}
	line := fmt.Sprintf("; %s, клон файлов (copy_file_range): %s", certainty, writer.Name)
	if c.CloneWriterOthers > 0 {
		line += fmt.Sprintf(" и ещё %d процесса", c.CloneWriterOthers)
	}
	return line + "; так виден только клон через copy_file_range"
}

func formatIOVRate(value float64) string {
	return strings.ReplaceAll(strconv.FormatFloat(value, 'f', -1, 64), ".", ",")
}

// ioCaseAttribution — одна подпись виновника для заголовка и кратких списков случаев.
func ioCaseAttribution(c *iowatch.Case) string {
	if c.OtherDisk {
		return "простой другого диска, не фриз"
	}
	if c.Culprits == nil {
		return ""
	}
	k := c.Culprits
	if c.Waiting {
		if k.Main != "" {
			return "ожидание cgroup " + iowatch.CgroupName(k.Main) + ", не фриз машины"
		}
		return "ожидание cgroup, не фриз машины"
	}
	main := ""
	if k.Main != "" {
		main = "главная cgroup " + iowatch.CgroupName(k.Main)
		if k.ReadMostly() {
			main += " (в основном чтение)"
		}
	}
	if k.Main == "" {
		switch {
		case k.SnapshotDeletion():
			return fmt.Sprintf("удаление снапшотов btrfs (btrfs-cleaner, CPU %d мс за окно): фон ядра %.0f МБ, %d%% записи устройства",
				k.CleanerMS, megabytes(k.KernelWrite), k.KernelPercent())
		case k.KernelOver():
			return fmt.Sprintf("фон ядра (writeback, коммит btrfs): %.0f МБ, %d%% записи устройства",
				megabytes(k.KernelWrite), k.KernelPercent())
		case k.Foreign.Value > 0:
			return fmt.Sprintf("чужая cgroup %s (чужой uid, I/O по io.stat): %.0f МБ",
				k.Foreign.Name, megabytes(k.Foreign.Value))
		case len(k.CgroupSwapIn) > 0:
			names := make([]string, 0, 3)
			for _, g := range k.CgroupSwapIn[:min(3, len(k.CgroupSwapIn))] {
				names = append(names, g.Name)
			}
			if len(names) > 0 {
				return "главной нет, жертвы вытеснения: " + strings.Join(names, ", ")
			}
		}
		return ""
	}
	// Foreign задан, только когда его I/O больше меры главной (ForeignOver), включая старые случаи без MainValue.
	switch {
	case k.SnapshotDeletion():
		return fmt.Sprintf("удаление снапшотов btrfs (btrfs-cleaner, CPU %d мс за окно): фон ядра %.0f МБ, %d%% записи устройства; %s",
			k.CleanerMS, megabytes(k.KernelWrite), k.KernelPercent(), main)
	case k.KernelOver():
		return fmt.Sprintf("фон ядра (writeback, коммит btrfs): %.0f МБ, %d%% записи устройства; %s",
			megabytes(k.KernelWrite), k.KernelPercent(), main)
	case k.Foreign.Value > 0:
		return fmt.Sprintf("чужая cgroup %s (чужой uid, I/O по io.stat): %.0f МБ; %s",
			k.Foreign.Name, megabytes(k.Foreign.Value), main)
	}
	return main
}

func sudoAttribution(info *iowatch.SudoInfo, cul *iowatch.Culprit, foreign bool, where string) string {
	if info == nil {
		return ""
	}
	info = sudoInfoForPath(info, caseSessionPath(cul, foreign))
	return fmt.Sprintf(", sudo (%s) %s (TTY %s, PWD %s, пользователь %s, хозяин %s)", where, info.Command, info.TTY, info.PWD, info.User, sudoOwnerLabel(info))
}

func sudoOwnerLabel(info *iowatch.SudoInfo) string {
	if info.OwnerLabel != "" {
		return info.OwnerLabel
	}
	if info.Owner != "" {
		return info.Owner
	}
	return "запуск root"
}

// writeIOCase — машина за случай и до names виновников на меру.
func writeIOCase(w io.Writer, c *iowatch.Case, names int) {
	for _, entry := range []struct {
		where   string
		foreign bool
		info    *iowatch.SudoInfo
	}{{"главная", false, c.Sudo}, {"чужая", true, c.ForeignSudo}} {
		if entry.info != nil {
			info := sudoInfoForPath(entry.info, caseSessionPath(c.Culprits, entry.foreign))
			fmt.Fprintf(w, "sudo %s: %s; TTY %s; PWD %s; пользователь %s; хозяин %s\n", entry.where, info.Command, info.TTY, info.PWD, info.User, sudoOwnerLabel(info))
		}
	}
	fmt.Fprintf(w, "машина: своп in/out %d/%d стр, majflt %d, диск R/W %.0f/%.0f МБ, занят %d мс, ожидание R/W %d/%d мс, очередь до %d, flush %d, dirty %.0f МБ, writeback %.0f МБ\n",
		c.SwapIn, c.SwapOut, c.Majflt, megabytes(c.ReadB), megabytes(c.WriteB), c.BusyMS, c.RAwaitMS, c.WAwaitMS, c.InFlight,
		c.Flushes, megabytes(c.Dirty), megabytes(c.Writeback))
	k := c.Culprits
	if k == nil {
		return
	}
	fmt.Fprintf(w, "виновники с %s:\n", k.From.Format("15:04:05"))
	if k.CleanerMS > 0 {
		fmt.Fprintf(w, "CPU btrfs-cleaner за окно: %d мс\n", k.CleanerMS)
	}
	if k.DeviceWrite > 0 {
		fmt.Fprintf(w, "запись диска за окно %.0f МБ, из них фон ядра %.0f МБ (writeback, коммит и метаданные btrfs вне cgroup — "+
			"порождает их запись процессов ниже)\n", megabytes(k.DeviceWrite), megabytes(k.KernelWrite))
	}
	top := func(list []iowatch.Ranked) []iowatch.Ranked { return list[:min(names, len(list))] }
	if k.UnownedDirtyWriteback != nil {
		fmt.Fprintf(w, "dirty + writeback вне листьев в начале окна: %.0f МБ (пропущено листьев: %d; оценка: замеры в разное время)\n", megabytes(*k.UnownedDirtyWriteback), k.CgroupPagesSkipped)
	}
	if k.UnownedDirtyWriteback != nil || len(k.CgroupDirtyPages) > 0 || len(k.CgroupWriteback) > 0 {
		writeIOTop(w, "грязные страницы cgroup в начале окна", top(k.CgroupDirtyPages), ioBytes)
		writeIOTop(w, "writeback cgroup: пик за окно", top(k.CgroupWriteback), ioBytes)
	}
	if len(k.CappedIdle) > 0 {
		fmt.Fprintln(w, "ожидание под потолком — за случай; соседи — целые детальные записи, пересекающие случай:")
		writeIOTop(w, "ожидание ограниченных cgroup", top(k.CappedIdle), ioMillis)
		writeIOTop(w, "простой вне потолка", top(k.OutsideIdle), ioMillis)
		writeIOTop(w, "majflt вне потолка", top(k.OutsideMajflt), ioMajflt)
		writeIOTop(w, "своп in вне потолка", top(k.OutsideSwapIn), ioPages)
	}
	writeProcessIOTop(w, "запись процессов (данные и метаданные)", top(k.ProcWrite), ioBytes, k.ProcessDetails)
	writeProcessIOTop(w, "чтение процессов", top(k.ProcRead), ioBytes, k.ProcessDetails)
	writeIOTop(w, "своп процессов", top(k.ProcMajflt), ioMajflt)
	if k.CgroupDirty != nil { // случаи до 30.10 — без неё
		writeIOTop(w, "запись процессов по cgroup", top(k.CgroupDirty), ioBytes)
	}
	writeIOCgroupWrite(w, top(k.CgroupWrite), k.CgroupOwn)
	writeIOTop(w, "чтение cgroup", top(k.CgroupRead), ioBytes)
	writeIOTop(w, "жертвы вытеснения", top(k.CgroupSwapIn), ioPages)
	writeIOTop(w, "простой IO cgroup", top(k.CgroupIdle), ioMillis)
}

// writeProcessIOTop дополняет первые три процесса командой и cwd из детальной записи.
func writeProcessIOTop(w io.Writer, label string, top []iowatch.Ranked, unit int, details map[string]iowatch.ProcessDetails) {
	writeIOTop(w, label, top, unit)
	for _, item := range top[:min(3, len(top))] {
		info := details[item.Name]
		if info.Cmdline == "" {
			continue
		}
		// имя в строке: процесс без команды (поток ядра) пропущен — порядок строк не сопоставить с топом
		if info.CWD == "" {
			fmt.Fprintf(w, "  cmd %s: %s\n", item.Name, info.Cmdline)
		} else {
			fmt.Fprintf(w, "  cmd %s: %s (в %s)\n", item.Name, info.Cmdline, info.CWD)
		}
	}
}

// writeIOCgroupWrite — запись cgroup по io.stat с пометкой коммита по fsync; cgroup не из own — процессы чужого uid;
// own nil — случай до 30.10, без пометок.
func writeIOCgroupWrite(w io.Writer, top []iowatch.Ranked, own map[string]int64) {
	if len(top) == 0 {
		fmt.Fprintf(w, "запись cgroup (io.stat): нет\n")
		return
	}
	parts := make([]string, len(top))
	for i, item := range top {
		note := ""
		mine, ok := own[item.Name]
		switch {
		case own == nil:
		case !ok:
			note = " (процессы чужого uid — своя запись не видна)"
		case iowatch.FsyncOverage(item.Value, mine):
			// своих 0 — процессы cgroup не попали в топ шага: доли не знаем
			note = fmt.Sprintf(" (своих %.0f — коммит btrfs по её fsync)", megabytes(mine))
		}
		parts[i] = ioValue(item.Name, item.Value, ioBytes) + note
	}
	fmt.Fprintf(w, "запись cgroup (io.stat): %s\n", strings.Join(parts, ", "))
}

// ioSeconds — длительность в мс человеку: до секунды — мс, дальше — секунды с десятыми.
func ioSeconds(ms int64) string {
	if ms < 1000 {
		return fmt.Sprintf("%d мс", ms)
	}
	return ioDecimal(float64(ms)/1000) + " с"
}

// ioDecimal — число с десятыми через запятую: «1,1».
func ioDecimal(x float64) string {
	return strings.Replace(strconv.FormatFloat(x, 'f', 1, 64), ".", ",", 1)
}

// ioCasesLoad — сводки случаев и учёт покрытия замера с источником (iowatch.CoverService или CoverFile).
type ioCasesLoad struct {
	cases  []iowatch.Case
	cover  iowatch.CoverRecord
	source string
}

// ioLoadCases — сводки случаев и учёт покрытия: у службы (live), не запущена — из файлов как есть (учёт — рядом
// со сводками, ioCoverageFile). Служба без учёта в ответе (старее его) — пустой учёт: no_record на всё окно.
// withCover — читать ли учёт покрытия из файла: replay маршрута (io route) его не смотрит и на битом учёте не падает.
func (a *app) ioLoadCases(cfg *iowatch.Config, path string, live, withCover bool, since time.Time) (ioCasesLoad, error) {
	if live {
		ans, err := askIO(cfg.Socket, iowatch.Request{Q: iowatch.QueryCases, Since: since.Format(time.RFC3339)})
		if err == nil {
			out := ioCasesLoad{cases: ans.Cases, source: iowatch.CoverService}
			if ans.Coverage != nil {
				out.cover = *ans.Coverage
			}
			iowatch.ReattributeCases(out.cases)
			return out, nil
		}
		if !errors.Is(err, errIONotRunning) {
			return ioCasesLoad{}, err
		}
		a.log.Warn("aguard io: служба не запущена, сводки — из файла как есть")
	}
	cases, err := iowatch.LoadCases(path)
	if err != nil {
		return ioCasesLoad{}, err
	}
	out := ioCasesLoad{cases: cases, source: iowatch.CoverFile}
	iowatch.ReattributeCases(out.cases)
	if !withCover {
		return out, nil
	}
	if out.cover, err = iowatch.LoadCoverage(filepath.Join(filepath.Dir(path), ioCoverageFile)); err != nil {
		return ioCasesLoad{}, err
	}
	return out, nil
}

// ioReport — итог случаев [since, until), с who — только случаев, где он виновник (iowatch.FilterCases): live
// запрашивает сводки из службы, без службы читает файл.
func (a *app) ioReport(ctx context.Context, path string, live bool, since, until time.Time, minDur time.Duration, who string, asJSON bool) error {
	return a.ioReportKind(ctx, path, live, since, until, minDur, who, "", asJSON)
}

func (a *app) ioReportKind(ctx context.Context, path string, live bool, since, until time.Time, minDur time.Duration, who, kind string, asJSON bool) error {
	started := time.Now()
	trace := os.Getenv("AGUARD_IO_REPORT_TIMING") != ""
	defer func() {
		ioReportTiming(trace, "total", started, "")
	}()
	stage := time.Now()
	cfg, err := a.ioConfig()
	ioReportTiming(trace, "config", stage, "")
	if err != nil {
		return err
	}
	if minDur <= 0 {
		minDur = cfg.CaseMin.D()
	}
	stage = time.Now()
	got, err := a.ioLoadCases(&cfg, path, live, true, since)
	ioReportTiming(trace, "cases", stage, fmt.Sprintf("count=%d source=%s", len(got.cases), got.source))
	if err != nil {
		return err
	}
	seriesKeep := max(cfg.SeriesKeep.D(), ioSeriesMinKeep)
	seriesSince, seriesClipped := ioReportSeriesWindow(since, until, seriesKeep)
	stage = time.Now()
	series, seriesErr := a.ioReportSeries(&cfg, path, live, seriesSince)
	ioReportTiming(trace, "series", stage, fmt.Sprintf("count=%d", len(series)))
	stage = time.Now()
	filtered := make([]iowatch.Case, 0, len(got.cases))
	for i := range got.cases {
		c := got.cases[i]
		if kind == "user" && c.UserFreeze == nil || kind == "machine" && c.UserFreeze != nil {
			continue
		}
		filtered = append(filtered, c)
	}
	sudoStats := a.ioReportSudoStats(ctx, filtered, since, until)
	ioReportTiming(trace, "sudo", stage, fmt.Sprintf("loaded-cases=%d root-sessions=%d matched=%d", len(filtered), sudoStats.sessions, sudoStats.matched))
	stage = time.Now()
	sum := iowatch.Summarize(iowatch.FilterCases(filtered, who), since, until, minDur)
	if seriesErr != nil {
		sum.BtrfsUnavailable = oneLineError(seriesErr)
		if seriesClipped {
			sum.BtrfsUnavailable += "; за последние " + ioSpan(seriesKeep.Milliseconds())
		}
	} else {
		sumBtrfsCommits(&sum, series, filtered, seriesSince, until, cfg.BtrfsCommitReportMS)
		if sum.BtrfsHasData {
			sum.BtrfsCommitReportMS = cfg.BtrfsCommitReportMS
			if seriesClipped {
				sum.BtrfsWindow = "за последние " + ioSpan(seriesKeep.Milliseconds())
			}
		}
	}
	cover := iowatch.Cover(got.cover, got.source, since, until, time.Now().Add(-cfg.CasesKeep.D()))
	sum.Coverage = &cover
	sum.JournalLagEvents = []iowatch.JournalLagSummary{}
	ioReportTiming(trace, "aggregate", stage, "")
	stage = time.Now()
	if err := a.ioReportJournalLag(&sum, series, since, until); err != nil {
		return err
	}
	ioReportTiming(trace, "journal-lag", stage, "")
	if asJSON {
		stage = time.Now()
		enc := json.NewEncoder(a.out)
		enc.SetIndent("", "  ")
		err := enc.Encode(sum)
		ioReportTiming(trace, "write-json", stage, "")
		return err
	}
	stage = time.Now()
	writeIOReport(a.out, &sum)
	fmt.Fprintf(a.out, "root session-c*: сопоставлено %d из %d случаев; найден хозяин-агент у %d\n", sudoStats.matched, sudoStats.sessions, sudoStats.agentOwners)
	if sudoStats.journalErrorCases > 0 {
		fmt.Fprintf(a.out, "не сопоставлено из-за ошибки журнала: %d (первая ошибка: %s)\n", sudoStats.journalErrorCases, sudoStats.firstJournalError)
	}
	ioReportTiming(trace, "write-text", stage, "")
	stage = time.Now()
	gui, guiErr := guiwatch.ReadReportWindow(a.dir("gui"), since, until)
	ioReportTiming(trace, "gui", stage, fmt.Sprintf("slices=%d", len(gui.Slices)))
	if guiErr != nil {
		return fmt.Errorf("прочитать отчёт gui: %w", guiErr)
	}
	fmt.Fprintf(a.out, "срезов интерфейса: %d, самый длинный S по wchan: %s\n", len(gui.Slices), guiwatch.LongestSleep(gui))
	return nil
}

func ioReportTiming(enabled bool, stage string, started time.Time, detail string) {
	if !enabled {
		return
	}
	if detail == "" {
		fmt.Fprintf(os.Stderr, "aguard io report timing: %s=%s\n", stage, time.Since(started).Round(time.Millisecond))
		return
	}
	fmt.Fprintf(os.Stderr, "aguard io report timing: %s=%s %s\n", stage, time.Since(started).Round(time.Millisecond), detail)
}

func journalLagCoverage(lag journalLagState, since, until time.Time) float64 {
	lastMinute := until.Add(-time.Nanosecond).Truncate(time.Minute)
	minutes := int(lastMinute.Sub(since.Truncate(time.Minute))/time.Minute) + 1
	if minutes <= 0 {
		return 0
	}
	seen := map[time.Time]bool{}
	mark := func(at time.Time) {
		minute := at.Truncate(time.Minute)
		if minute.Add(time.Minute).After(since) && minute.Before(until) {
			seen[minute] = true
		}
	}
	for _, at := range lag.Covered {
		mark(at)
	}
	for _, span := range lag.Coverage {
		for minute := span.From.Truncate(time.Minute); !minute.After(span.To); minute = minute.Add(time.Minute) {
			mark(minute)
		}
	}
	return float64(len(seen)) / float64(minutes)
}

func journalLagCommitMax(ev journalLagEvent, series []iowatch.MachineSecond) *int64 {
	var maxCommit int64
	hasRow := false
	if ev.BtrfsCommitMaxMS != nil {
		maxCommit = *ev.BtrfsCommitMaxMS
	}
	for i := range series {
		sec := &series[i]
		if !sec.At.Before(ev.Start) && !sec.At.After(ev.End) {
			hasRow = true
		}
		for _, duration := range []int64{sec.BtrfsCommitCurMS, sec.BtrfsCommitLastMS} {
			if duration > maxCommit && iowatch.BtrfsCommitOverlaps(sec.At, duration, ev.Start, ev.End) {
				maxCommit = duration
			}
		}
	}
	if !hasRow && maxCommit == 0 {
		return nil
	}
	return &maxCommit
}

func ioReportSeriesWindow(since, until time.Time, keep time.Duration) (time.Time, bool) {
	cutoff := until.Add(-keep)
	if since.Before(cutoff) {
		return cutoff, true
	}
	return since, false
}

func sumBtrfsCommits(sum *iowatch.Summary, seconds []iowatch.MachineSecond, cases []iowatch.Case, since, until time.Time, threshold int64) {
	for i := range seconds {
		sec := &seconds[i]
		if sec.At.Before(since) || !sec.At.Before(until) {
			continue
		}
		if sec.BtrfsCommitCurMS != 0 || sec.BtrfsCommits != 0 || sec.BtrfsCommitLastMS != 0 {
			sum.BtrfsHasData = true
		}
		if sec.BtrfsCommits <= 0 || sec.BtrfsCommitLastMS < threshold {
			continue
		}
		sum.BtrfsLongCommits++
		if sec.BtrfsCommitLastMS > sum.BtrfsLongestCommitMS {
			sum.BtrfsLongestCommitMS = sec.BtrfsCommitLastMS
			sum.BtrfsLongestCommitAt = sec.At
		}
		inCase := false
		for i := range cases {
			if iowatch.BtrfsCommitOverlaps(sec.At, sec.BtrfsCommitLastMS, cases[i].Start, cases[i].End) {
				inCase = true
				break
			}
		}
		if !inCase {
			sum.BtrfsOutsideCases++
		}
	}
}

func (a *app) ioReportSeries(cfg *iowatch.Config, casesPath string, live bool, since time.Time) ([]iowatch.MachineSecond, error) {
	if live {
		ans, err := askIO(cfg.Socket, iowatch.Request{Q: iowatch.QuerySeries, Since: since.Format(time.RFC3339)})
		if err == nil {
			seconds := make([]iowatch.MachineSecond, len(ans.Series))
			for i := range ans.Series {
				seconds[i] = ans.Series[i].MachineSecond()
			}
			return seconds, nil
		}
		if !errors.Is(err, errIONotRunning) {
			return nil, err
		}
	}
	return iowatch.LoadSeries(filepath.Join(filepath.Dir(casesPath), ioSeriesFile), since)
}

type ioReportSudoStats struct {
	matched           int
	sessions          int
	agentOwners       int
	journalErrorCases int
	firstJournalError string
}

func (a *app) ioReportSudoStats(ctx context.Context, cases []iowatch.Case, since, until time.Time) ioReportSudoStats {
	stats := ioReportSudoStats{}
	cache := newSudoLookupCache()
	for i := range cases {
		if !iowatch.InWindow(cases[i].Start, since, until) {
			continue
		}
		c := &cases[i]
		err := a.sudoInfoWithTimeout(ctx, c, cache, false, sudoReportJournalTimeout)
		if err != nil {
			a.debugSudoError("io report", err)
		}
		if !hasRootSessionCandidate(c) {
			continue
		}
		stats.sessions++
		matched := c.Sudo != nil || c.ForeignSudo != nil
		if matched {
			stats.matched++
		}
		if (c.Sudo != nil && c.Sudo.Owner != "") || (c.ForeignSudo != nil && c.ForeignSudo.Owner != "") {
			stats.agentOwners++
		}
		if err == nil || matched {
			continue
		}
		stats.journalErrorCases++
		if stats.firstJournalError == "" {
			stats.firstJournalError = oneLineError(firstJoinedError(err))
		}
	}
	return stats
}

func firstJoinedError(err error) error {
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		if errs := joined.Unwrap(); len(errs) > 0 {
			return errs[0]
		}
	}
	return err
}

func oneLineError(err error) string {
	message := strings.ReplaceAll(err.Error(), "\r\n", "\n")
	message = strings.ReplaceAll(message, "\r", "; ")
	return strings.ReplaceAll(message, "\n", "; ")
}

// ioReportCases — сколько самых длинных случаев в тексте итога.
const ioReportCases = 10

// writeIOReport — итог текстом: корзины длительности, часы, главные виновники, самые длинные случаи.
func writeIOReport(w io.Writer, s *iowatch.Summary) {
	if s.UserFreezeTotal > 0 {
		fmt.Fprintf(w, "фризы пользователя: %d (ввод неизвестен: %d)\n", s.UserFreezeTotal, s.UserFreezeUnknown)
		if s.Coverage != nil { // в пробелах замера фриз пользователя не пойман
			writeIOCoverage(w, s.Coverage)
		}
		for i := range s.UserFreezeCases {
			writeUserFreezeCase(w, &s.UserFreezeCases[i])
		}
	}
	if s.Total == 0 && s.UserFreezeTotal > 0 {
		return
	}
	fmt.Fprintf(w, "Случаи фриза %s — %s: %d, простой всего %s\n", s.Since.Format("02.01 15:04"), s.Until.Format("02.01 15:04"),
		s.Total, ioSeconds(s.IdleMS))
	if s.Coverage != nil && s.UserFreezeTotal == 0 {
		writeIOCoverage(w, s.Coverage)
	}
	var stallPercent float64
	if s.Total > 0 {
		stallPercent = 100 * float64(s.DeviceStalls) / float64(s.Total)
	}
	fmt.Fprintf(w, "остановка устройства: %d из %d случаев за окно (%.1f%%)\n", s.DeviceStalls, s.Total, stallPercent)
	writeJournalLagReport(w, s)
	writeBtrfsReport(w, s)
	writeIOCategoryReport(w, s)
	if s.Total == 0 {
		return
	}
	writeIOCaseSummary(w, s)
}

func writeUserFreezeCase(w io.Writer, c *iowatch.Case) {
	uf := c.UserFreeze
	input := "неизвестно"
	if !uf.InputUnknown && uf.InputAgeMS != nil {
		input = ioMillisSeconds(*uf.InputAgeMS)
	}
	fmt.Fprintf(w, "- %s; возраст ввода %s", c.Start.Format("02.01 15:04:05"), input)
	for _, src := range uf.Sources {
		if src.Kind == "kwin" {
			fmt.Fprintf(w, "; kwin %s", src.At.Format("15:04:05"))
			continue
		}
		fmt.Fprintf(w, "; PSI %s %s %d мс", src.Cgroup, src.Resource, src.FullMS)
	}
	if len(uf.Overlaps) > 0 {
		fmt.Fprintf(w, "; пересекает случаи: %s", strings.Join(timeLabels(uf.Overlaps), ", "))
	}
	fmt.Fprintln(w)
	writeFreezeDetails(w, uf, 15, true)
	for i := range uf.Machine {
		row := &uf.Machine[i]
		fmt.Fprintf(w, "  %s: диск R/W %.0f/%.0f МБ; %s; PSI CPU %d мс; память доступна %.0f МБ, своп занят %.0f МБ; коммит btrfs %d мс\n",
			row.At.Format("15:04:05"), megabytes(row.ReadB), megabytes(row.WriteB), freezeSwap(row), row.CPUSomeMS,
			megabytes(row.MemAvail), megabytes(row.SwapUsed), max(row.BtrfsCommitCurMS, row.BtrfsCommitLastMS))
	}
}

func freezeSwap(row *iowatch.MachineSecond) string {
	if row.SwapOut == nil {
		return fmt.Sprintf("своп in %d стр", row.SwapIn)
	}
	return fmt.Sprintf("своп in/out %d/%d стр", row.SwapIn, *row.SwapOut)
}

// Только текст для лида. В очереди маршрута и в тикетах остаются исходные строки.
func (s *ioService) leadLetterCases(cases []ioroute.Case) []ioroute.Case {
	out := slices.Clone(cases)
	for i := range out {
		if !out[i].UserFreeze {
			continue
		}
		if c := s.freezeForLetter(out[i].Start); c != nil {
			out[i].Text = s.freezeLetterText(out[i].Text, c)
		}
	}
	return out
}

func (s *ioService) freezeForLetter(start time.Time) *iowatch.Case {
	for j := len(s.cases) - 1; j >= 0; j-- {
		c := &s.cases[j]
		if c.UserFreeze != nil && !start.Before(c.Start) && !start.After(c.End) {
			return c
		}
	}
	return nil
}

func (s *ioService) freezeLetterText(header string, c *iowatch.Case) string {
	// До тика снимка сохраняем уже доступные данные вместе со случаем.
	// Сам тик ещё сможет дополнить их последними замерами окна.
	uf := c.UserFreeze
	if !uf.SnapshotComplete {
		s.captureUserFreezeEvidence(c)
	}
	var b strings.Builder
	b.WriteString(header)
	b.WriteByte('\n')
	writeFreezeDetails(&b, uf, 3, false)
	for i := range uf.Machine {
		row := &uf.Machine[i]
		fmt.Fprintf(&b, "  %s: %s\n", row.At.Format("15:04:05"), freezeSwap(row))
	}
	return strings.TrimRight(b.String(), "\n")
}

// Сначала распределяем место между случаями. Подробная машинная сводка
// остаётся в конце письма и занимает только остаток.
func (s *ioService) shortLeadLetter(act ioroute.Action, full []iowatch.Case, owners []string) string {
	const note = "\nписьмо сокращено, всё — aguard io report"
	limit := ioLetterMax - jsonTextSize(note)
	heading := ioRouteHeading(act, owners)
	available := limit - jsonTextSize(heading)
	// Если целиком не влезают даже заголовки, сохраняем время каждого
	// случая. При переполнении и этого списка приоритет у свежих случаев.
	const minLine = len("- 02.01 15:04:05") + 6 // перевод строки в оценке truncateJSON
	n := min(len(act.Cases), max(1, available/minLine))
	cases := slices.Clone(act.Cases[len(act.Cases)-n:])
	available -= n * jsonTextSize("- \n")
	// Сначала оставляем место под предупреждения и первую жертву каждого фриза.
	// Только остаток делим поровну, чтобы эти строки не вытесняли номер
	// кандидата в одном блоке при свободном месте в соседних.
	const minHeader = 64
	freezes := make([]*iowatch.Case, n)
	reserved := make([]int, n)
	left := available
	for i := range cases {
		if !cases[i].UserFreeze || available < n*minHeader {
			continue
		}
		if c := s.freezeForLetter(cases[i].Start); c != nil {
			freezes[i] = c
			reserved[i] = jsonTextSize(tightFreezeWarnings(c.UserFreeze)) + jsonTextSize(compactFreezeVictim(c.UserFreeze))
			left -= reserved[i]
		}
	}
	if left < n*minHeader {
		clear(reserved)
		left = available
	}
	share := left / max(n, 1)
	for i := range cases {
		rc := &cases[i]
		switch {
		case share < minHeader:
			rc.Text = rc.Start.Format("02.01 15:04:05")
		case freezes[i] != nil:
			rc.Text = shortFreezeText(rc.Text, freezes[i], share+reserved[i])
		default:
			rc.Text = truncateJSON(rc.Text, share)
		}
	}
	var b strings.Builder
	b.WriteString(heading)
	writeRouteCases(&b, cases)
	if len(full) > 0 {
		text, _ := ioAlertText(full, s.cfg.AlertMin.D())
		b.WriteString(text)
	}
	return truncateJSON(strings.TrimRight(b.String(), "\n"), limit) + note
}

// В короткой строке приоритет у заголовка, первых строк рейтингов и
// секунды конца эпизода. Из остальных секунд оставляем ближайшие к ней.
func shortFreezeText(header string, c *iowatch.Case, budget int) string {
	uf := c.UserFreeze
	var b strings.Builder
	b.WriteString(truncateJSON(header, max(80, budget/4)))
	b.WriteByte('\n')
	writeFreezeDetails(&b, uf, 1, false)
	details := strings.TrimSuffix(b.String(), "\n")
	left := budget - jsonTextSize(details)
	rows := uf.Machine
	end := len(rows) - 1
	for end > 0 && rows[end].At.Unix() > c.End.Unix() {
		end--
	}
	endSize := 0
	if end >= 0 {
		endSize = jsonTextSize(freezeSecondLine(&rows[end]))
	}
	if left < endSize {
		details = compactFreezeText(header, c, min(budget, max(80, budget-endSize)))
		left = budget - jsonTextSize(details)
	}
	if end < 0 {
		return details
	}
	// Начиная с конца фриза, добавляем целые строки попеременно до и после него.
	lo, hi := end, end
	lines := make([]string, len(rows))
	for lo > 0 || hi < len(rows) {
		j := hi
		if hi == len(rows) || lo > 0 && hi-end > end-lo {
			j = lo - 1
		}
		line := freezeSecondLine(&rows[j])
		left -= jsonTextSize(line)
		if left < 0 {
			break
		}
		lines[j] = line
		lo, hi = min(lo, j), max(hi, j+1)
	}
	return details + strings.Join(lines[lo:hi], "")
}

func freezeSecondLine(row *iowatch.MachineSecond) string {
	return fmt.Sprintf("\n  %s: %s", row.At.Format("15:04:05"), freezeSwap(row))
}

const compactNameBytes = 48 // место на имя жертвы или процесса в коротком письме

func compactFreezeVictim(uf *iowatch.UserFreeze) string {
	if uf.Evidence == nil || len(uf.Evidence.CgroupSwapIn) == 0 {
		return ""
	}
	top := uf.Evidence.CgroupSwapIn[0]
	return fmt.Sprintf("swap-in %s %d стр", truncateJSON(top.Name, compactNameBytes), top.Value)
}

func missingEvictorTimes(uf *iowatch.UserFreeze) bool {
	return uf.EvictorTimesMissing || slices.ContainsFunc(uf.Evictors, func(row iowatch.UserFreezeEvictor) bool { return row.At.IsZero() })
}

func compactFreezeText(header string, c *iowatch.Case, budget int) string {
	uf := c.UserFreeze
	var b strings.Builder
	b.WriteString(truncateJSON(header, 80))
	if uf.EvictorLoadError != "" {
		b.WriteString("\n  Ошибка загрузки сводки.")
	}
	if missingEvictorTimes(uf) {
		b.WriteString("\n  Вклады без времени пропущены.")
	}
	if uf.Evidence != nil && uf.Evidence.Partial {
		b.WriteString("\n  Детали: неполное окно.")
	}
	victim := compactFreezeVictim(uf)
	if i := slices.IndexFunc(uf.Evictors, func(row iowatch.UserFreezeEvictor) bool { return !row.At.IsZero() }); i >= 0 {
		row := &uf.Evictors[i]
		label := "\n  Кандидат (рост anon и свопа, связь не доказана): "
		match := fmt.Sprintf(" %.1f МиБ, %s", megabytes(row.Matched), row.At.Format("02.01 15:04:05"))
		left := budget - jsonTextSize(b.String())
		name := compactCandidateName(row.Cgroup, 64)
		if victim != "" && jsonTextSize(label+name+match+"\n  "+victim) > left {
			if text := tightFreezeText(c, row.Cgroup, match, victim, budget); text != "" {
				return text
			}
		}
		if jsonTextSize(label+name+match) > left {
			label = "\n  Кандидат (связь не доказана): "
			name = compactCandidateName(row.Cgroup, left-jsonTextSize(label))
		}
		b.WriteString(label)
		b.WriteString(name)
		// Многоточие при обрезке следующей строки не должно съесть конец имени.
		if jsonTextSize(match) > budget-jsonTextSize(b.String()) {
			return truncateJSON(b.String(), budget)
		}
		b.WriteString(match)
	}
	if e := uf.Evidence; e != nil {
		if victim != "" {
			b.WriteString("\n  " + victim)
		}
		if len(e.ProcessMajflt) > 0 {
			fmt.Fprintf(&b, ", majflt %s %d", truncateJSON(e.ProcessMajflt[0].Name, compactNameBytes), e.ProcessMajflt[0].Value)
		}
	} else {
		b.WriteString("\n  Детальные данные окна не сохранены.")
	}
	return truncateJSON(b.String(), budget)
}

func tightFreezeWarnings(uf *iowatch.UserFreeze) string {
	var warnings string
	if uf.EvictorLoadError != "" {
		warnings += ", ошибка загрузки сводки"
	}
	if uf.Evidence != nil && uf.Evidence.Partial {
		warnings += ", неполное окно"
	}
	if missingEvictorTimes(uf) {
		warnings += ", без времени — пропуск"
	}
	return warnings
}

// В тесной сводке сокращаем заголовок и подписи. До обрезки пути
// резервируем место для суммы, времени вклада и первой жертвы swap-in.
func tightFreezeText(c *iowatch.Case, path, match, victim string, budget int) string {
	header := "фриз " + c.Start.Format("02.01 15:04:05") + tightFreezeWarnings(c.UserFreeze)
	header += "\n  Кандидат (связь не доказана): "
	tail := match + ", " + victim
	name := compactCandidateName(path, budget-jsonTextSize(header+tail))
	if name == "" {
		return ""
	}
	return header + name + tail
}

// Общий префикс пути у сессий один. При тесном лимите оставляем конец
// имени с номером экземпляра, учитывая экранирование при отправке.
func compactCandidateName(path string, budget int) string {
	if jsonTextSize(path) <= budget {
		return path
	}
	name := filepath.Base(path)
	size := jsonTextSize(name)
	if size+len("…/") <= budget {
		return "…/" + name
	}
	if size <= budget {
		return name
	}
	for i, r := range name {
		if size+len("…") <= budget {
			return "…" + name[i:]
		}
		size -= jsonRuneSize(r)
	}
	return ""
}

func writeFreezeDetails(w io.Writer, uf *iowatch.UserFreeze, limit int, showVictims bool) {
	if e := uf.Evidence; e == nil {
		fmt.Fprintln(w, "  Детальные данные окна не сохранены. Жертвы swap-in и вытесняющий неизвестны.")
	} else {
		if e.Partial {
			fmt.Fprintln(w, "  Доступно неполное окно детальных замеров.")
		}
		fmt.Fprintf(w, "  Детали окна %s–%s:\n", e.From.Format("15:04:05"), e.To.Format("15:04:05"))
		writeUserFreezeRanks(w, "жертвы swap-in по cgroup", e.CgroupSwapIn, " стр", limit)
		writeUserFreezeRanks(w, "swap-out по cgroup", e.CgroupSwapOut, " стр", limit)
		writeUserFreezeRanks(w, "majflt процессов", e.ProcessMajflt, "", limit)
	}
	if uf.EvictorLoadError != "" {
		fmt.Fprintf(w, "  Ошибка загрузки сводки вытеснений: %s\n", uf.EvictorLoadError)
	}
	// Старые почасовые суммы могут включать вклад после конца фриза.
	missing := uf.EvictorTimesMissing
	shown := 0
	rows := uf.Evictors
	if showVictims {
		// Report linked candidates first without reordering the saved ranking.
		rows = slices.Clone(rows)
		slices.SortStableFunc(rows, func(a, b iowatch.UserFreezeEvictor) int {
			return min(1, len(b.Victims)) - min(1, len(a.Victims))
		})
	}
	for _, row := range rows {
		if row.At.IsZero() {
			missing = true
			continue
		}
		if shown == limit {
			continue
		}
		if shown == 0 {
			fmt.Fprintln(w, "  Кандидаты: рост anon при росте свопа других групп за 24 ч до конца фриза, связь с жертвами не доказана.")
		}
		fmt.Fprintf(w, "    %s: совпало %.1f МиБ, время последнего вклада %s\n",
			strings.TrimSpace(row.Process+" "+row.Cgroup), megabytes(row.Matched), row.At.Format("02.01 15:04:05"))
		if showVictims {
			for _, v := range row.Victims {
				fmt.Fprintf(w, "      Возможная жертва со swap-in %s, совпало %.1f МиБ, последний вклад %s\n",
					v.Cgroup, megabytes(v.Matched), v.At.Format("02.01 15:04:05"))
			}
		}
		shown++
	}
	if missing {
		fmt.Fprintln(w, "  В старой сводке время вкладов не сохранялось. Вклады без времени пропущены, их попадание в окно неизвестно.")
	} else if shown == 0 && uf.Evidence != nil && uf.EvictorLoadError == "" {
		fmt.Fprintln(w, "  В сводке нет кандидатов за 24 ч до конца фриза.")
	}
}

func writeUserFreezeRanks(w io.Writer, label string, rows []iowatch.Ranked, unit string, limit int) {
	if len(rows) == 0 {
		fmt.Fprintf(w, "    %s: нет данных\n", label)
		return
	}
	fmt.Fprintf(w, "    %s:\n", label)
	for _, row := range rows[:min(limit, len(rows))] {
		fmt.Fprintf(w, "      %s: %d%s\n", row.Name, row.Value, unit)
	}
}

func timeLabels(times []time.Time) []string {
	labels := make([]string, len(times))
	for i, at := range times {
		labels[i] = at.Format("02.01 15:04:05")
	}
	return labels
}

func writeJournalLagReport(w io.Writer, s *iowatch.Summary) {
	if s.JournalLagEvents != nil || s.JournalLagCoverage != 0 || s.JournalLagNegative != 0 || s.JournalLagRestarts != 0 || len(s.JournalLagGaps) != 0 {
		var ordinary, single, jumped int
		var longest int64
		var longestAt time.Time
		for _, e := range s.JournalLagEvents {
			if e.SingleSource {
				single++
			}
			if e.ClockJump {
				jumped++
			}
			if e.SingleSource || e.ClockJump {
				continue
			}
			ordinary++
			if e.MaxLagMS > longest {
				longest, longestAt = e.MaxLagMS, e.End
			}
		}
		if ordinary > 0 {
			fmt.Fprintf(w, "журнал запаздывал: %d раз (ещё %d с одним источником), самое долгое %s в %s; скачков часов %d; отрицательных задержек %d; покрытие %.1f%%; перезапусков читателя %d\n", ordinary, single, ioMillisSeconds(longest), longestAt.Local().Format("15:04:05"), jumped, s.JournalLagNegative, s.JournalLagCoverage*100, s.JournalLagRestarts)
		} else {
			fmt.Fprintf(w, "журнал запаздывал: %d раз (ещё %d с одним источником); скачков часов %d; отрицательных задержек %d; покрытие %.1f%%; перезапусков читателя %d\n", ordinary, single, jumped, s.JournalLagNegative, s.JournalLagCoverage*100, s.JournalLagRestarts)
		}
		for _, gap := range s.JournalLagGaps {
			fmt.Fprintf(w, "не покрыто: %s — %s (%s)\n", gap.From.Local().Format("02.01 15:04:05"), gap.To.Local().Format("02.01 15:04:05"), gap.Why)
		}
	}
}

func writeBtrfsReport(w io.Writer, s *iowatch.Summary) {
	if s.BtrfsUnavailable != "" {
		line := "коммиты btrfs: ряд недоступен: " + s.BtrfsUnavailable
		if s.BtrfsWindow != "" {
			line += "; " + s.BtrfsWindow
		}
		fmt.Fprintln(w, line)
	} else if s.BtrfsHasData {
		line := fmt.Sprintf("долгие коммиты btrfs (≥ %s): 0", ioMillisSeconds(s.BtrfsCommitReportMS))
		if s.BtrfsLongCommits > 0 {
			line = fmt.Sprintf("долгие коммиты btrfs (≥ %s): %d, самый долгий %s с в %s; из них вне случаев фриза: %d",
				ioMillisSeconds(s.BtrfsCommitReportMS), s.BtrfsLongCommits, ioDecimal(float64(s.BtrfsLongestCommitMS)/1000),
				s.BtrfsLongestCommitAt.Format("15:04:05"), s.BtrfsOutsideCases)
		}
		if s.BtrfsWindow != "" {
			line += "; " + s.BtrfsWindow
		}
		fmt.Fprintln(w, line)
	}
}

func writeIOCategoryReport(w io.Writer, s *iowatch.Summary) {
	if s.Quiet > 0 {
		fmt.Fprintf(w, "тихих (простой без обмена с диском, не фриз): %d, простой %s; кто ждал (случаев от %s): %s\n", s.Quiet,
			ioSeconds(s.QuietIdleMS), ioSeconds(s.Min), ioRankedCases(s.QuietWho, -1))
	}
	if s.Capped > 0 {
		fmt.Fprintf(w, "под потолком io.max (ждали придержанный потолком IO, остальные — нет; не фриз): %d, простой %s; чей потолок: %s\n",
			s.Capped, ioSeconds(s.CappedIdleMS), ioRankedCases(s.CappedWho, -1))
	}
	if s.OtherDisk > 0 {
		fmt.Fprintf(w, "на другом диске (системный простаивал, не фриз): %d, простой %s\n", s.OtherDisk, ioSeconds(s.OtherDiskIdleMS))
	}
	if s.Waiting > 0 {
		fmt.Fprintf(w, "ожидание cgroup при малой занятости диска (не фриз машины): %d, простой %s; кто ждал: %s\n",
			s.Waiting, ioSeconds(s.WaitingIdleMS), ioRankedCases(s.WaitingWho, -1))
	}
}

func writeIOCaseSummary(w io.Writer, s *iowatch.Summary) {
	parts := make([]string, 0, len(s.Buckets))
	for _, b := range s.Buckets {
		parts = append(parts, fmt.Sprintf("%s %d", b.Label, b.Count))
	}
	fmt.Fprintf(w, "по длительности: %s\n", strings.Join(parts, " · "))
	fmt.Fprintf(w, "по часам (случаев / от %s / самый длинный):\n", ioSeconds(s.Min))
	for _, h := range s.Hours {
		fmt.Fprintf(w, "  %s  %d / %d / %s\n", h.Hour.Format("02.01 15:00"), h.Count, h.Long, ioSeconds(h.MaxDurMS))
	}
	if len(s.Cases) == 0 {
		return
	}
	fmt.Fprintf(w, "случаев от %s: %d; главная cgroup (случаев): %s\n", ioSeconds(s.Min), len(s.Cases), ioRankedCases(s.Main, -1))
	k := &s.Culprits
	for _, row := range []struct {
		label string
		list  []iowatch.RankedCases
		unit  int
	}{
		{"запись процессов", k.ProcWrite, ioBytes}, {"чтение процессов", k.ProcRead, ioBytes}, {"своп процессов (majflt)", k.ProcMajflt, ioMajflt},
		{"запись cgroup", k.CgroupWrite, ioBytes}, {"чтение cgroup", k.CgroupRead, ioBytes}, {"жертвы вытеснения", k.CgroupSwapIn, ioPages},
		{"простой IO cgroup", k.CgroupIdle, ioMillis},
	} {
		fmt.Fprintf(w, "%s: %s\n", row.label, ioRankedCases(row.list, row.unit))
	}
	fmt.Fprintf(w, "самые длинные:\n")
	for i := range s.Cases[:min(ioReportCases, len(s.Cases))] {
		c := &s.Cases[i]
		fmt.Fprintf(w, "- %s\n", ioCaseLine(c))
		k := c.Culprits
		if k == nil || len(k.ProcessDetails) == 0 { // случаи до 31.10 — без команд
			continue
		}
		// главная читала — топ чтения: писатели такого случая — не она (08.11 04:25:48: chrome 4 МБ записи при ugrep 3 355 МБ чтения)
		if k.ReadMostly() {
			writeProcessIOTop(w, "  чтение процессов", k.ProcRead[:min(3, len(k.ProcRead))], ioBytes, k.ProcessDetails)
		} else {
			writeProcessIOTop(w, "  запись процессов", k.ProcWrite[:min(3, len(k.ProcWrite))], ioBytes, k.ProcessDetails)
		}
	}
}

func ioMillisSeconds(ms int64) string {
	if ms%1000 == 0 {
		return fmt.Sprintf("%d с", ms/1000)
	}
	return ioDecimal(float64(ms)/1000) + " с"
}

// ioCoverWhy — причина пробела покрытия человеку.
var ioCoverWhy = map[string]string{
	iowatch.GapNotRunning: "замера не было (служба или цикл не шли)",
	iowatch.GapModeOff:    "mode = off",
	iowatch.GapBeforeKeep: "глубже cases_keep",
	iowatch.GapNoRecord:   "до начала учёта (не знаем)",
}

// ioCoverSource — источник учёта человеку.
var ioCoverSource = map[string]string{iowatch.CoverService: "служба", iowatch.CoverFile: "файл"}

// writeIOCoverage — строка покрытия: сколько окна замер шёл и каждый пробел с причиной: в нём мог быть и непойманный
// фриз пользователя.
func writeIOCoverage(w io.Writer, c *iowatch.Coverage) {
	pct := int64(0)
	if c.WindowMS > 0 {
		pct = c.CoveredMS * 100 / c.WindowMS
	}
	line := fmt.Sprintf("покрытие замера (%s): %s из %s (%d%%)", ioCoverSource[c.Source], ioSpan(c.CoveredMS), ioSpan(c.WindowMS), pct)
	if len(c.Modes) > 0 {
		line += ", режим " + strings.Join(c.Modes, ", ")
	}
	if len(c.Gaps) > 0 {
		parts := make([]string, 0, len(c.Gaps))
		for _, g := range c.Gaps {
			parts = append(parts, fmt.Sprintf("%s–%s %s", g.From.Format("02.01 15:04:05"), g.To.Format("02.01 15:04:05"), ioCoverWhy[g.Why]))
		}
		line += "; пробелы: " + strings.Join(parts, "; ")
	}
	fmt.Fprintln(w, line)
}

// ioSpan — длительность в мс человеку целыми: «12 с», «5 мин», «2 ч 05 мин».
func ioSpan(ms int64) string {
	d := time.Duration(ms) * time.Millisecond
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%d с", int64(d/time.Second))
	case d < time.Hour:
		return fmt.Sprintf("%d мин", int64(d/time.Minute))
	case d%time.Hour < time.Minute:
		return fmt.Sprintf("%d ч", int64(d/time.Hour))
	}
	return fmt.Sprintf("%d ч %02d мин", int64(d/time.Hour), int64(d%time.Hour/time.Minute))
}

// ioRankedCases — «имя N ед в K случаях, …»; unit < 0 — только число случаев.
func ioRankedCases(list []iowatch.RankedCases, unit int) string {
	if len(list) == 0 {
		return "нет"
	}
	parts := make([]string, len(list))
	for i, r := range list {
		if unit < 0 {
			parts[i] = fmt.Sprintf("%s %d", r.Name, r.Cases)
			continue
		}
		parts[i] = fmt.Sprintf("%s в %d", ioValue(r.Name, r.Value, unit), r.Cases)
	}
	return strings.Join(parts, ", ")
}

// ioImport — снимки событий прежнего наблюдателя (до сводок случаев) через тот же Recorder, случаи —
// к сводкам в path. В файл службы (live) — только пока она стоит: при остановке она перепишет его
// своей памятью.
func (a *app) ioImport(dir, path string, live, remove bool) error {
	if live {
		if err := ioSignal(0); !errors.Is(err, errIONotRunning) {
			if err == nil {
				return errors.New("aguard io import: служба aguard запущена — остановите её (systemctl --user stop aguard), иначе она перепишет сводки")
			}
			return err
		}
	}
	cfg, err := a.ioConfig()
	if err != nil {
		return err
	}
	entries, err := noatime.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("папка снимков: %w", err)
	}
	var files []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".jsonl") && !iowatch.IsManual(e.Name()) {
			files = append(files, filepath.Join(dir, e.Name()))
		}
	}
	slices.Sort(files) // имя — начало события: по времени
	rec := iowatch.NewRecorder(cfg)
	var found []iowatch.Case
	for _, file := range files {
		if err := ioReplay(file, rec, &found, a.ioSnapshotWarn); err != nil {
			return err
		}
	}
	found = append(found, rec.Close()...)
	old, err := iowatch.LoadCases(path)
	if err != nil {
		return err
	}
	if err := iowatch.SaveCases(path, iowatch.MergeCases(old, found, time.Now().Add(-cfg.CasesKeep.D()))); err != nil {
		return err
	}
	long := 0
	for i := range found {
		if found[i].Dur() >= cfg.CaseMin.D() {
			long++
		}
	}
	fmt.Fprintf(a.out, "снимков %d, случаев %d (от %s — %d) → %s\n", len(files), len(found), ioSeconds(cfg.CaseMin.D().Milliseconds()), long, path)
	if !remove {
		return nil
	}
	for _, file := range files {
		if err := os.Remove(file); err != nil {
			return fmt.Errorf("удалить снимок: %w", err)
		}
	}
	return nil
}

// ioReplay — записи снимка в Recorder по порядку; готовые случаи — в found.
func ioReplay(file string, rec *iowatch.Recorder, found *[]iowatch.Case, warn func(error)) error {
	f, err := os.Open(file)
	if err != nil {
		return fmt.Errorf("снимок: %w", err)
	}
	defer f.Close()
	return iowatch.ParseSnapshot(f, func(r iowatch.Record) {
		if r.Kind == iowatch.KindDetail {
			rec.Detail(r.Step)
			return
		}
		*found = append(*found, rec.Step(r.Step)...)
	}, warn)
}

// ioReportJournalLag добавляет в сводку отчёта события и покрытие сторожа журнала из journal-lag.json; нет файла — сводка без них.
func (a *app) ioReportJournalLag(sum *iowatch.Summary, series []iowatch.MachineSecond, since, until time.Time) error {
	raw, err := os.ReadFile(filepath.Join(a.dir("io"), "journal-lag.json"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("прочитать состояние journal-lag: %w", err)
	}
	var lag journalLagState
	if err := json.Unmarshal(raw, &lag); err != nil {
		return fmt.Errorf("разобрать состояние journal-lag: %w", err)
	}
	for _, at := range lag.NegativeAt {
		if !at.Before(since) && !at.After(until) {
			sum.JournalLagNegative++
		}
	}
	sum.JournalLagRestarts = lag.Restarts
	for _, gap := range lag.Gaps {
		end := gap[1]
		if end.IsZero() {
			end = until
		}
		if end.After(since) && gap[0].Before(until) {
			sum.JournalLagGaps = append(sum.JournalLagGaps, iowatch.JournalLagGap{From: gap[0], To: end, Why: "reader_restart_or_cursor"})
		}
	}
	sum.JournalLagCoverage = journalLagCoverage(lag, since, until)
	for i := range lag.Events {
		ev := &lag.Events[i]
		if !ev.End.Before(since) && ev.Start.Before(until) {
			commit := journalLagCommitMax(*ev, series)
			sum.JournalLagEvents = append(sum.JournalLagEvents, iowatch.JournalLagSummary{Start: ev.Start, End: ev.End, MaxLagMS: ev.MaxLagMS, Lines: ev.Lines, Senders: ev.Senders, SingleSource: ev.SingleSource, BtrfsCommitMaxMS: commit, ClockJump: ev.ClockJump})
		}
	}
	return nil
}
