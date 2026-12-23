package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"

	"github.com/aiseeq/aguard/internal/activity"
	"github.com/aiseeq/aguard/internal/iowatch"
	"github.com/aiseeq/aguard/internal/record"
)

// Замер io: свой цикл с тикером без дрейфа (не общий loop «проход + пауза»), детальный проход —
// в своей горутине со своим DetailReader, общих изменяемых данных с быстрым шагом нет.

// ioSink — получатель замеров главного цикла: служба или `aguard io record`. Вызывается только из
// горутины цикла.
type ioSink interface {
	step(s iowatch.Step)
	detail(s iowatch.Step)
	sampleErr(key string, err error) // замер не удался: цикл идёт дальше
}

type ioPressureSink interface{ pressure() bool }

// ioDiskSink узнаёт, какой диск меряет начатый цикл.
type ioDiskSink interface {
	disk(name string, devices []string)
}

type ioDetailChange struct {
	interval  time.Duration
	immediate bool
}

type ioDetailSchedule struct {
	interval time.Duration
	next     time.Time
}

func newIODetailSchedule(at time.Time, interval time.Duration) ioDetailSchedule {
	return ioDetailSchedule{interval: interval, next: at.Add(interval)}
}

func (s *ioDetailSchedule) Change(at time.Time, change ioDetailChange) {
	s.interval = change.interval
	s.next = at.Add(s.interval)
	if change.immediate {
		s.next = at
	}
}

func (s *ioDetailSchedule) Recorded(at time.Time) { s.next = at.Add(s.interval) }
func (s ioDetailSchedule) Due(at time.Time) bool  { return !at.Before(s.next) }

func (s ioDetailSchedule) Wait(at time.Time) time.Duration {
	if !at.Before(s.next) {
		return 0
	}
	return s.next.Sub(at)
}

type ioPressureState struct {
	pressured bool
	quietTill time.Time
}

type ioBtrfsPending struct {
	curMS, commits, lastMS int64
}

func (p *ioBtrfsPending) add(curMS, commits, lastMS int64) {
	p.curMS = max(p.curMS, curMS)
	p.commits += commits
	p.lastMS = max(p.lastMS, lastMS)
}

func (p *ioBtrfsPending) take() (curMS, commits, lastMS int64) {
	curMS, commits, lastMS = p.curMS, p.commits, p.lastMS
	p.curMS, p.commits, p.lastMS = 0, 0, 0
	return curMS, commits, lastMS
}

func (p *ioPressureState) update(at time.Time, open bool, context time.Duration) (pressured, entered bool) {
	if open {
		p.quietTill = time.Time{}
	} else if p.pressured && p.quietTill.IsZero() {
		p.quietTill = at.Add(context)
	}
	pressured = open || at.Before(p.quietTill)
	entered = pressured && !p.pressured
	p.pressured = pressured
	return pressured, entered
}

// runIOSampling — быстрые шаги по тикеру здесь, детальные записи из своей горутины, extra —
// действия других горутин (сигнал, итог разбора), исполняются здесь же. Возвращается по ctx.
func runIOSampling(ctx context.Context, cfg iowatch.Config, roots iowatch.Roots, sink ioSink, extra <-chan func()) error {
	disk, err := cfg.Disk(roots)
	if err != nil {
		return err
	}
	devices, err := iowatch.BenchBlockDevices(roots.Block, disk)
	if err != nil {
		return err
	}
	fast, err := iowatch.NewFastReaderWithCgroup(roots.Proc, roots.Block, disk, roots.Cgroup)
	if err != nil {
		return err
	}
	defer fast.Close()
	if _, err := fast.Read(time.Now()); err != nil { // первое чтение — только точка отсчёта
		return err
	}
	if err := fast.LastVRateError(); err != nil {
		sink.sampleErr("vrate", err)
	}
	detail, err := iowatch.NewDetailReader(roots, disk)
	if err != nil {
		return err
	}
	if s, ok := sink.(ioDiskSink); ok { // после всех отказов: цикл с ошибкой повторяется каждую секунду
		s.disk(disk, devices)
	}
	detail.SetGraftHeavyDir(iowatch.GraftHeavyDir(record.RuntimeDir()))
	var btrfsCommits iowatch.BtrfsCommitSampler
	btrfsCommits.Root = cfg.BtrfsSysfsRoot
	var pendingBtrfs ioBtrfsPending
	curMS, count, lastMS, commitErr := btrfsCommits.Sample()
	pendingBtrfs.add(curMS, count, lastMS)
	if commitErr != nil {
		sink.sampleErr("btrfs_commit", commitErr)
	}
	commitTicker := time.NewTicker(time.Second)
	defer commitTicker.Stop()
	details := make(chan ioDetailResult, 4)
	control := make(chan ioDetailChange, 1)
	detailCtx, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer detail.Close()
		runIODetail(detailCtx, cfg.DetailIdle.D(), detail, details, control)
	}()
	defer func() {
		stop()
		<-done
	}()
	ticker := time.NewTicker(cfg.Step.D())
	defer ticker.Stop()
	var pressure ioPressureState
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			// Время шага — момент чтения: буфер тикера после задержки цикла отдаёт старый тик, а PSI уже за всю задержку.
			s, err := fast.Read(time.Now())
			if err != nil {
				sink.sampleErr("fast", err)
				continue
			}
			if err := fast.LastVRateError(); err != nil {
				sink.sampleErr("vrate", err)
			}
			s.BtrfsCommitCurMS, s.BtrfsCommits, s.BtrfsCommitLastMS = pendingBtrfs.take()
			advanceIOFastStep(sink, s, cfg, &pressure, control)
		case <-commitTicker.C:
			var curMS, count, lastMS int64
			curMS, count, lastMS, err = btrfsCommits.Sample()
			pendingBtrfs.add(curMS, count, lastMS)
			if err != nil {
				sink.sampleErr("btrfs_commit", err)
			}
		case r := <-details:
			if r.err != nil {
				sink.sampleErr("detail", r.err)
				continue
			}
			if r.skipped != nil {
				sink.sampleErr("skipped", r.skipped) // процессы и листья cgroup с ошибкой; остальные записаны
			}
			sink.detail(r.step)
		case f := <-extra:
			f()
		}
	}
}

func advanceIOFastStep(sink ioSink, sample iowatch.Step, cfg iowatch.Config, pressure *ioPressureState, control chan ioDetailChange) {
	sink.step(sample)
	active := false
	if state, ok := sink.(ioPressureSink); ok {
		active = state.pressure()
	}
	wasPressured := pressure.pressured
	pressured, entered := pressure.update(sample.At, active, cfg.Context.D())
	if pressured != wasPressured {
		setIODetailInterval(control, cfg.DetailIdle.D(), cfg.Detail.D(), pressured, entered)
	}
}

func setIODetailInterval(control chan ioDetailChange, idle, active time.Duration, pressured, immediate bool) {
	interval := idle
	if pressured {
		interval = active
	}
	change := ioDetailChange{interval: interval, immediate: immediate}
	select {
	case control <- change:
	default:
		select {
		case <-control:
		default:
		}
		control <- change
	}
}

type ioDetailResult struct {
	step    iowatch.Step
	skipped error // пропущенные процессы: запись годна без них
	err     error
}

// runIODetail — детальный проход раз в interval; паника прохода — ошибкой, цикл идёт дальше.
func runIODetail(ctx context.Context, interval time.Duration, r *iowatch.DetailReader, out chan<- ioDetailResult, control <-chan ioDetailChange) {
	runIODetailRead(ctx, interval, func(now time.Time) ioDetailResult {
		return readIODetail(r, now)
	}, out, control)
}

func runIODetailRead(ctx context.Context, interval time.Duration, read func(time.Time) ioDetailResult, out chan<- ioDetailResult, control <-chan ioDetailChange) {
	schedule := newIODetailSchedule(time.Now(), interval)
	timer := time.NewTimer(schedule.Wait(time.Now()))
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case change, ok := <-control:
			if !ok {
				return
			}
			now := time.Now()
			schedule.Change(now, change)
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			timer.Reset(schedule.Wait(time.Now()))
		case <-timer.C:
			// Детальный проход тоже снимает дельты, поэтому At должен быть временем чтения.
			res := read(time.Now())
			select {
			case out <- res:
			case <-ctx.Done():
				return
			}
			schedule.Recorded(time.Now())
			timer.Reset(schedule.Wait(time.Now()))
		}
	}
}

func readIODetail(r *iowatch.DetailReader, now time.Time) (res ioDetailResult) {
	defer func() {
		if v := recover(); v != nil {
			res.err = fmt.Errorf("паника детального прохода: %v\n%s", v, debug.Stack())
		}
	}()
	res.step, res.skipped, res.err = r.Read(now)
	return res
}

const (
	ioReloadEvery  = 10 * time.Second // конфиг перечитывается на ходу
	ioCleanupEvery = time.Minute      // старые ручные снимки удаляются
	ioSaveEvery    = time.Hour        // сводки случаев — копией в файл: на случай падения без остановки

	ioWarnEvery     = time.Minute    // одно и то же предупреждение — не чаще
	ioPassEvery     = time.Minute    // цикл 100 мс — не safePass: проход в учёт отмечает сам, не чаще
	ioNoDeviceEvery = 24 * time.Hour // нет диска из device — напоминание раз в сутки

)

// errIORestart — изменились параметры замера (mode, step, detail, ring, device): цикл строится заново.
var errIORestart = errors.New("io: параметры замера изменились")

// ioService — наблюдатель io в демоне: сводки случаев фриза в памяти, их копия в файл, ручной снимок
// буфера. Всё состояние — у горутины ioLoop; конфиг, чистка и запись файлов идут в своих горутинах и
// возвращаются через extra: быстрый цикл не ждёт диска.
type ioService struct {
	a          *app
	ctx        context.Context
	cgroupRoot string
	dir        string // ручные снимки
	path       string // сводки случаев
	coverPath  string // учёт покрытия замера
	seriesPath string
	cfg        iowatch.Config
	// Ряд и живое состояние — дольше цикла замера: каждый Recorder получает их через Attach.
	// live читают и соединения сокета (под своим мьютексом).
	series  *iowatch.Series
	live    *iowatch.Live
	rec     *iowatch.Recorder
	extra   chan func()
	saveMu  sync.Mutex
	saveSeq atomic.Uint64

	restart   context.CancelFunc
	restarted bool
	gen       int // номер цикла замера: итог фоновой работы прошлого цикла не применяется
	warnings  ioWarningLimiter
	passAt    time.Time // следующая отметка прохода в учёте срабатываний
	cases     []iowatch.Case

	cover     *iowatch.Coverer // учёт покрытия замера: шаги продлевают интервал, перезапуск цикла — новый
	offSaveAt time.Time        // mode=off: следующая копия учёта (housekeep не идёт)

	dailyPath     string
	dailyDate     string
	dailyLastAt   int64
	dailySamples  []iowatch.DailySample
	dailySaveDone chan error
	dailyWriter   func(string, iowatch.DailyMemory) error
}

func newIOService(ctx context.Context, a *app) *ioService {
	state := a.dir("io")
	return &ioService{a: a, ctx: ctx, cgroupRoot: a.cgroupRoot(), dir: filepath.Join(state, "events"), path: filepath.Join(state, ioCasesFile),
		coverPath: filepath.Join(state, ioCoverageFile), cover: iowatch.NewCoverer(iowatch.CoverRecord{}, time.Now()),
		seriesPath: filepath.Join(state, ioSeriesFile),
		dailyPath:  filepath.Join(state, ioDailyFile),

		series: iowatch.NewSeries(max(iowatch.Default().SeriesKeep.D(), ioSeriesMinKeep)), live: iowatch.NewLive(),
		extra: make(chan func(), 16)}
}

// Копии в папке состояния io: сводки случаев и посекундный ряд машины.
const (
	ioCasesFile     = "cases.jsonl"
	ioSeriesFile    = "series.jsonl"
	ioDailyFile     = "graft-mem-daily.jsonl"
	ioCoverageFile  = "coverage.json" // учёт покрытия замера: рядом со сводками, срок — cases_keep
	ioSeriesMinKeep = 26 * time.Hour
)

// ioLoop — наблюдатель io: mode=off — не замеряет совсем; паника или ошибка цикла — warn и перезапуск.
// usr2 — SIGUSR2, ручной снимок буфера (`aguard io dump`); подписка — в начале run демона,
// чтобы сигнал до старта наблюдателя не убил процесс. При остановке сводки пишутся в файл.
func (a *app) ioLoop(ctx context.Context, usr2 <-chan os.Signal) {
	s := newIOService(ctx, a)
	s.load()
	go s.serve()
	go func() {
		for {
			var f func()
			select {
			case <-ctx.Done():
				return
			case <-usr2:
				f = s.dump
			}
			select {
			case s.extra <- f:
			default: // очередь полна: запрос уже в пути
			}
		}
	}()
	for ctx.Err() == nil {
		c, err := a.config()
		if err != nil {
			s.warn(time.Now(), "config", "конфиг не прочитан, замер ждёт", err)
			s.wait(ioReloadEvery)
			continue
		}
		if c.IO.Mode == iowatch.ModeOff {
			s.offPass(time.Now())
			s.wait(ioReloadEvery)
			continue
		}
		err = s.run(c.IO)
		switch {
		case ctx.Err() != nil || errors.Is(err, errIORestart):
		case errors.Is(err, iowatch.ErrNoDevice):
			s.warnEvery(time.Now(), "device", ioNoDeviceEvery, "замер не идёт: диск не найден", err)
			s.wait(ioReloadEvery)
		default:
			s.warn(time.Now(), "loop", "цикл замеров перезапускается", err)
			s.wait(time.Second)
		}
	}
	s.saveStop(time.Now())
}

// offPass — проход цикла в mode=off: учёт пишет off (пробел mode_off, а не not_running); копия учёта раз в
// ioSaveEvery — housekeep в off не идёт.
func (s *ioService) offPass(now time.Time) {
	s.cover.Mark(now, iowatch.ModeOff)
	if now.Before(s.offSaveAt) {
		return
	}
	s.offSaveAt = now.Add(ioSaveEvery)
	rec := s.keptCover(now)
	go func() {
		s.postWarn(s.ctx, now, "save-coverage", "учёт покрытия", iowatch.SaveCoverage(s.coverPath, rec))
	}()
}

// saveStop — копии сводок, ряда и учёта покрытия при остановке, в горутине цикла.
func (s *ioService) saveStop(now time.Time) {
	s.saveMu.Lock()
	defer s.saveMu.Unlock()
	s.saveSeq.Add(1) // ждущая замка часовая копия старше этой: не пишется
	if err := iowatch.SaveCases(s.path, s.kept(now)); err != nil {
		s.a.warn("io", "сводки случаев при остановке", "err", err)
	}
	if err := iowatch.SaveCoverage(s.coverPath, s.keptCover(now)); err != nil {
		s.a.warn("io", "учёт покрытия при остановке", "err", err)
	}

	if err := iowatch.SaveSeries(s.seriesPath, s.series.Rows(time.Time{}).Seconds()); err != nil {
		s.a.warn("io", "ряд машины при остановке", "err", err)
	}
	if err := s.saveDailyStop(); err != nil {
		s.a.warn("io", "суточная свёртка памяти при остановке", "err", err)
	}
}

// load — сводки и ряд прошлых запусков в сроке из конфига (не прочитался — по умолчанию).
func (s *ioService) load() {
	cfg := iowatch.Default()
	if c, err := s.a.config(); err == nil {
		cfg = c.IO
	}
	s.cfg = cfg
	now := time.Now()
	s.cases = loadIOFile(s, s.path, "сводки случаев", iowatch.LoadCases)
	seconds := loadIOFile(s, s.seriesPath, "ряд машины", func(path string) ([]iowatch.MachineSecond, error) {
		return iowatch.LoadSeries(path, now.Add(-max(cfg.SeriesKeep.D(), ioSeriesMinKeep)))
	})
	s.series = iowatch.NewSeries(max(cfg.SeriesKeep.D(), ioSeriesMinKeep))
	for i := range seconds {
		s.series.Add(seconds[i])
	}
	loadIOFile(s, s.dailyPath, "суточные свёртки памяти", iowatch.LoadDaily)
	s.seedDailyDate(now)
	s.loadCover(seconds, now)

}

// loadCover — учёт покрытия прошлых запусков; файла нет — засев из посекундного ряда (до учёта замер шёл там,
// где есть секунды ряда); файл битый — отложен, учёт с now (раньше — no_record, а не пустое покрытие).
func (s *ioService) loadCover(seconds []iowatch.MachineSecond, now time.Time) {
	rec, err := iowatch.LoadCoverage(s.coverPath)
	switch {
	case err != nil:
		broken := s.coverPath + ".broken"
		s.a.warn("io", "учёт покрытия не прочитан, файл отложен", "err", err, "path", broken)
		if err := os.Rename(s.coverPath, broken); err != nil {
			s.a.warn("io", "отложить файл: учёт покрытия", "err", err)
		}
		rec = iowatch.CoverRecord{}
	case rec.Start.IsZero():
		rec = iowatch.SeedCoverage(seconds)
	}
	s.cover = iowatch.NewCoverer(rec, now)
}

// loadIOFile — копия прошлого запуска; файл не читается — он сохраняется рядом с пометкой (одна копия, прежняя
// затирается), история
// начинается заново (иначе следующая запись затёрла бы его).
func loadIOFile[T any](s *ioService, path, what string, load func(string) ([]T, error)) []T {
	items, err := load(path)
	if err == nil {
		return items
	}
	broken := path + ".broken"
	s.a.warn("io", what+" не прочитаны, файл отложен", "err", err, "path", broken)
	if err := os.Rename(path, broken); err != nil {
		s.a.warn("io", "отложить файл: "+what, "err", err)
	}
	return nil
}

// keepCfg — сроки по текущему циклу; замер не шёл — по умолчанию.
func (s *ioService) keepCfg() iowatch.Config {
	if s.cfg.CasesKeep.D() <= 0 {
		return iowatch.Default()
	}
	return s.cfg
}

// kept — сводки в сроке cases_keep.
func (s *ioService) kept(now time.Time) []iowatch.Case {
	s.cases = iowatch.MergeCases(s.cases, nil, now.Add(-s.keepCfg().CasesKeep.D()))
	return s.cases
}

// keptCover — учёт в сроке cases_keep на now.
func (s *ioService) keptCover(now time.Time) iowatch.CoverRecord {
	s.cover.Trim(now.Add(-s.keepCfg().CasesKeep.D()))
	return s.cover.Record(now)
}

// save — часовая копия сводок и учёта покрытия в файлы своей горутиной.
func (s *ioService) save() {
	now := time.Now()
	cases, cover := iowatch.CloneCases(s.kept(now)), s.keptCover(now)
	seq := s.saveSeq.Add(1)
	go func() {
		s.saveMu.Lock()
		defer s.saveMu.Unlock()
		if seq != s.saveSeq.Load() {
			return
		}
		if err := iowatch.SaveCases(s.path, cases); err != nil {
			s.postWarn(s.ctx, time.Now(), "save", "сводки случаев", err)
		}
		s.postWarn(s.ctx, time.Now(), "save-coverage", "учёт покрытия", iowatch.SaveCoverage(s.coverPath, cover))

	}()
}

// wait — пауза, в которой исполняются действия extra (запросы сигналов).
func (s *ioService) wait(d time.Duration) {
	timer := time.NewTimer(d)
	defer timer.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-timer.C:
			return
		case f := <-s.extra:
			f()
		}
	}
}

// run — один цикл замера до остановки, перезапуска или паники; идущий случай закрывается, интервал учёта
// покрытия — тоже (следующий цикл начнёт новый).
func (s *ioService) run(cfg iowatch.Config) (err error) {
	defer func() {
		s.cover.Break()
		if v := recover(); v != nil {
			err = fmt.Errorf("паника в цикле io: %v\n%s", v, debug.Stack())
		}
		if s.rec == nil {
			return
		}
		closed := s.rec.Close()
		for i := range closed {
			s.closed(closed[i])
		}
		s.rec = nil
	}()
	ctx, cancel := context.WithCancel(s.ctx)
	defer cancel()
	s.gen++
	s.cfg, s.restart, s.restarted = cfg, cancel, false
	s.rec = iowatch.NewRecorder(cfg)
	s.resizeSeries(cfg)
	s.rec.Attach(s.series, s.live)
	go s.housekeep(ctx, s.gen, cfg.Keep.D())
	err = runIOSampling(ctx, cfg, iowatch.SystemRoots(), s, s.extra)
	if s.restarted {
		return errIORestart
	}
	return err
}

func (s *ioService) disk(name string, devices []string) {
	s.a.log.Info("aguard io: замер диска", "disk", name, "devices", devices)
}

func (s *ioService) step(st iowatch.Step) {
	if !st.At.Before(s.passAt) {
		s.a.note("io", activity.KindPass, "", "", 0, "")
		s.passAt = st.At.Add(ioPassEvery)
	}
	s.cover.Mark(st.At, s.cfg.Mode)
	closed := s.rec.Step(st)
	for i := range closed {
		s.closed(closed[i])
	}
	s.collectDailySave(st.At)
	s.collectDailyRows()
	day := st.At.In(time.Local).Format("2006-01-02")
	if s.dailyDate == "" {
		s.seedDailyDate(st.At)
	}
	if day != s.dailyDate && s.startDailySave(s.dailyDate) {
		s.dailyDate = day
	}
	s.collectDailyRows()
}

func (s *ioService) seedDailyDate(now time.Time) {
	s.dailySamples = nil
	at, ok := s.series.LastAt()
	if !ok {
		s.dailyDate = now.In(time.Local).Format("2006-01-02")
		s.dailyLastAt = 0
		return
	}
	s.dailyDate = at.In(time.Local).Format("2006-01-02")
	s.dailyLastAt = at.Unix()
	start, err := time.ParseInLocation("2006-01-02", s.dailyDate, time.Local)
	if err != nil {
		s.a.warn("io", "дата последней секунды ряда", "err", err)
		s.dailyDate = now.In(time.Local).Format("2006-01-02")
		s.dailySamples = nil
		return
	}
	s.series.VisitSince(start, func(sec iowatch.MachineSecond) {
		if sec.At.In(time.Local).Format("2006-01-02") == s.dailyDate {
			s.addDailySecond(sec)
		}
	})
}

func (s *ioService) collectDailyRows() {
	last, ok := s.series.LastAt()
	if !ok || last.Unix() <= s.dailyLastAt {
		return
	}
	since := time.Time{}
	if s.dailyLastAt != 0 {
		since = time.Unix(s.dailyLastAt+1, 0)
	}
	consumedAt := s.dailyLastAt
	s.series.VisitSince(since, func(sec iowatch.MachineSecond) {
		if sec.At.In(time.Local).Format("2006-01-02") != s.dailyDate {
			return
		}
		s.addDailySecond(sec)
		consumedAt = sec.At.Unix()
	})
	s.dailyLastAt = consumedAt
}

func (s *ioService) addDailySecond(sec iowatch.MachineSecond) {
	if sample, ok := iowatch.DailySampleFor(sec, s.dailyDate, time.Local); ok {
		s.dailySamples = append(s.dailySamples, sample)
	}
}

// startDailySave snapshots the previous local date in the sampling loop; decoding and disk I/O run elsewhere.
func (s *ioService) startDailySave(date string) bool {
	if s.dailySaveDone != nil {
		return false
	}
	if len(s.dailySamples) == 0 {
		return true
	}
	done := make(chan error, 1)
	s.dailySaveDone = done
	samples := s.dailySamples
	s.dailySamples = nil
	path, loc := s.dailyPath, time.Local
	go func() {
		entry := iowatch.SummarizeDaily(samples, date, loc)
		if entry.Seconds == 0 {
			done <- nil
			return
		}
		writer := s.dailyWriter
		if writer == nil {
			writer = iowatch.SaveDaily
		}
		done <- writer(path, entry)
	}()
	return true
}

func (s *ioService) collectDailySave(now time.Time) {
	if s.dailySaveDone == nil {
		return
	}
	select {
	case err := <-s.dailySaveDone:
		s.dailySaveDone = nil
		if err != nil {
			s.warnEvery(now, "daily-memory", ioWarnEvery, "суточная свёртка памяти", err)
		}
	default:
	}
}

func (s *ioService) saveDailyStop() error {
	if s.dailySaveDone == nil {
		return nil
	}
	err := <-s.dailySaveDone
	s.dailySaveDone = nil
	return err
}

func (s *ioService) pressure() bool { return s.rec.Pressure() }

func (s *ioService) detail(st iowatch.Step) {
	s.rec.Detail(st)
	s.a.saveCPUDetail(st)
}

func (s *ioService) sampleErr(key string, err error) {
	s.sampleErrAt(time.Now(), key, err)
}

func (s *ioService) sampleErrAt(now time.Time, key string, err error) {
	if key == "vrate" {
		s.warnEvery(now, key, time.Hour, "cost.vrate не прочитан", err)
		return
	}
	s.warn(now, key, "замер не удался", err)
}

// warn — предупреждение не чаще ioWarnEvery на ключ.
func (s *ioService) warn(now time.Time, key, what string, err error) {
	s.warnEvery(now, key, ioWarnEvery, what, err)
}

func (s *ioService) warnEvery(now time.Time, key string, every time.Duration, what string, err error) {
	if !s.warnings.allow(now, key, every) {
		return
	}
	s.a.warn("io", what, "err", err)
}

// housekeep — своя горутина цикла замера: срок ручных снимков, копия сводок раз в час и конфиг на
// ходу; итог — через extra.
func (s *ioService) housekeep(ctx context.Context, gen int, keep time.Duration) {
	reload := time.NewTicker(ioReloadEvery)
	defer reload.Stop()
	cleanAt, saveAt := time.Time{}, time.Now().Add(ioSaveEvery)
	for {
		now := time.Now()
		if now.After(cleanAt) {
			cleanAt = now.Add(ioCleanupEvery)
			s.postWarn(ctx, now, "cleanup", "удаление старых снимков", iowatch.CleanupSnapshots(s.dir, keep, now))
		}
		if now.After(saveAt) {
			saveAt = now.Add(ioSaveEvery)
			s.post(ctx, s.save)
		}

		select {
		case <-ctx.Done():
			return
		case <-reload.C:
		}
		c, err := s.a.config()
		if err == nil {
			keep = c.IO.Keep.D()
		}
		s.post(ctx, func() { s.reconfigure(gen, c.IO, err) })
	}
}

// postWarn — предупреждение err (nil — нет) из своей горутины в горутину цикла.
func (s *ioService) postWarn(ctx context.Context, now time.Time, key, what string, err error) {
	if err == nil {
		return
	}
	s.post(ctx, func() { s.warn(now, key, what, err) })
}

// post — действие в горутину цикла; цикл остановлен — не нужно.
func (s *ioService) post(ctx context.Context, f func()) {
	select {
	case s.extra <- f:
	case <-ctx.Done():
	}
}

// reconfigure — новый конфиг на ходу: параметры замера — перезапуск цикла, остальное — сразу.
func (s *ioService) reconfigure(gen int, next iowatch.Config, err error) {
	if gen != s.gen || s.rec == nil {
		return // цикл, для которого читали, уже кончился
	}
	if err != nil {
		s.warn(time.Now(), "config", "конфиг не прочитан, работаю по прежнему", err)
		return
	}
	if next.Mode == iowatch.ModeOff || next.Step != s.cfg.Step || next.Detail != s.cfg.Detail || next.DetailIdle != s.cfg.DetailIdle || next.Ring != s.cfg.Ring || next.Device != s.cfg.Device {
		s.restarted = true
		s.restart()
		return
	}
	s.cfg = next
	s.rec.SetConfig(next)
	s.resizeSeries(next)
	s.rec.Attach(s.series, s.live)
}

// resizeSeries — ряд под series_keep из конфига: строки, которые влезают, сохраняются.
func (s *ioService) resizeSeries(cfg iowatch.Config) {
	keep := max(cfg.SeriesKeep.D(), ioSeriesMinKeep)
	if s.series.Keep() != keep {
		s.series = s.series.Resize(keep)
	}
}

// closed — случай в сводки; от case_min — строка журнала.
func (s *ioService) closed(c iowatch.Case) {
	s.cases = append(s.cases, c)
	if c.Dur() < s.cfg.CaseMin.D() {
		return
	}
	s.a.log.Info("aguard io: " + ioCaseLine(&c))
	s.a.note("io", closedCaseKind(&c), c.Start.Format(time.RFC3339), "", c.DurMS, "ms")
}

// closedCaseKind — вид закрытого случая для журнала activity.
func closedCaseKind(c *iowatch.Case) string {
	switch {
	case c.OtherDisk:
		return "другой диск"
	case c.Quiet:
		return "тихий"
	case c.Capped:
		return "под потолком"
	}
	return "фриз"
}

// dump — ручной снимок буфера по SIGUSR2; файл пишет своя горутина.
func (s *ioService) dump() {
	if s.rec == nil {
		s.a.warn("io", "ручной снимок: замер не идёт (mode = off или перезапуск)")
		return
	}
	snap := s.rec.Dump(s.dir, time.Now())
	go func() {
		if err := snap.Wait(); err != nil {
			s.a.warn("io", "ручной снимок", "err", err)
			return
		}
		s.a.log.Info("aguard io: снимок", "path", snap.Path)
	}()
}
