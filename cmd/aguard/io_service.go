package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime/debug"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/aiseeq/aguard/internal/activity"
	"github.com/aiseeq/aguard/internal/evictors"
	"github.com/aiseeq/aguard/internal/ioroute"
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

// publishJournalKeep replaces a pending retention update without blocking ioLoop.
func publishJournalKeep(ch chan time.Duration, keep time.Duration) {
	select {
	case ch <- keep:
		return
	default:
	}
	select {
	case <-ch:
	default:
	}
	select {
	case ch <- keep:
	default:
	}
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
	detail.SetEvictorThresholds(cfg.EvictorSwapMin, cfg.EvictorAnonMin)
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
	res.step, res.skipped, res.err = r.ReadWithEvictors(now)
	return res
}

const (
	ioReloadEvery      = 10 * time.Second // конфиг перечитывается на ходу
	ioCleanupEvery     = time.Minute      // старые ручные снимки удаляются
	ioSaveEvery        = time.Hour        // сводки случаев — копией в файл: на случай падения без остановки
	ioEvictorSaveEvery = 10 * time.Minute
	ioWarnEvery        = time.Minute    // одно и то же предупреждение — не чаще
	ioPassEvery        = time.Minute    // цикл 100 мс — не safePass: проход в учёт отмечает сам, не чаще
	ioNoDeviceEvery    = 24 * time.Hour // нет диска из device — напоминание раз в сутки
	ioCgroupsEvery     = time.Minute    // кончились ли cgroup профилей (папки нет) — не в цикле 100 мс
	ioWorkerEvery      = 24 * time.Hour // вид cgroup неполон (класс бойца, вид задачи graft) — напоминание раз в сутки
)

// kindUnknownWhat — предупреждение о неполном виде профиля по источнику (iowatch.KindUnknownError.Source).
var kindUnknownWhat = map[string]string{
	iowatch.KindSourceWorker: "класс бойца не найден, вид " + iowatch.KindWorkerUnknown,
	iowatch.KindSourceGraft:  "вид задачи graft для scope graft-heavy не найден, вид service:<scope>",
}

// errIORestart — изменились параметры замера (mode, step, detail, ring, device): цикл строится заново.
var errIORestart = errors.New("io: параметры замера изменились")

// observerStopWait — сколько run ждёт выхода наблюдателя фриза пользователя: шаг его цикла — секунда, обход cgroup
// и чтение ввода короче; дольше — остановка не ждёт, открытый эпизод калибровки может не попасть в журнал.
const observerStopWait = 2 * time.Second

// ioService — наблюдатель io в демоне: сводки случаев фриза в памяти, их копия в файл, письма о
// длинных случаях, ручной снимок буфера. Всё состояние — у горутины ioLoop; конфиг, чистка, запись
// файлов и письма идут в своих горутинах и возвращаются через extra: быстрый цикл не ждёт ни диска,
// ни сокетов.
type ioService struct {
	a            *app
	ctx          context.Context
	dir          string // ручные снимки
	path         string // сводки случаев
	coverPath    string // учёт покрытия замера
	seriesPath   string
	profilesPath string
	growthPath   string
	cgroupRoot   string              // /sys/fs/cgroup: конец cgroup профиля
	kindSources  iowatch.KindSources // класс бойца из job.json, вид задачи graft по scope
	cfg          iowatch.Config
	// Ряд, накопление профилей и живое состояние — дольше цикла замера: каждый Recorder получает их
	// через Attach. live читают и соединения сокета (под своим мьютексом).
	series   *iowatch.Series
	profiles *iowatch.Profiles
	live     *iowatch.Live
	ended    []iowatch.Profile // профили кончившихся cgroup в сроке profiles_keep
	rec      *iowatch.Recorder
	extra    chan func()
	saveMu   sync.Mutex
	saveSeq  atomic.Uint64
	// kwinCursor — место в журнале kwin, дочитанное после фриза, чей случай ещё не на диске; пусто — в файле последнее.
	kwinCursor          string
	restart             context.CancelFunc
	restarted           bool
	gen                 int // номер цикла замера: итог фоновой работы прошлого цикла не применяется
	warnings            ioWarningLimiter
	passAt              time.Time // следующая отметка прохода в учёте срабатываний
	cases               []iowatch.Case
	routeCandidates     routeCaseCandidates
	freezeClosedThrough time.Time        // latest upper bound closed by the snapshot timer
	cover               *iowatch.Coverer // учёт покрытия замера: шаги продлевают интервал, перезапуск цикла — новый
	offSaveAt           time.Time        // mode=off: следующая копия учёта (housekeep не идёт)
	// Маршрут случаев от alert_min (тикет alert-async): письма хозяину или лиду, тикеты — горутиной tickets.
	route               *ioroute.Router
	owners              *ioOwnerFinder
	tickets             *ioTicketer
	letters             sync.WaitGroup // первые попытки и письма хозяевам
	leadLetters         ioLetterer
	sudoWorkers         sync.WaitGroup // async sudo attribution is drained before persisting closed cases
	tickAt              time.Time
	evictors            *evictors.Aggregate
	evictorPath         string
	evictorSaveDone     chan error                              // only the io sampling goroutine starts and collects this writer
	evictorWriter       func(string, *evictors.Aggregate) error // injectable file writer for tests
	evictorStoreBlocked bool                                    // quarantine failed; never overwrite unreadable history
	evictorLoadError    string
	dailyPath           string
	dailyDate           string
	dailyLastAt         int64
	dailySamples        []iowatch.DailySample
	dailySaveDone       chan error
	dailyWriter         func(string, iowatch.DailyMemory) error
	sudoCache           *sudoLookupCache
	bootID              string
	growthAlertActive   bool
}

func newIOService(ctx context.Context, a *app) *ioService {
	state := a.dir("io")
	def := iowatch.Default()
	bootID, bootErr := a.systemBootID()
	if bootErr != nil {
		a.debugSudoError("read boot id for io cases", bootErr)
	}
	return &ioService{route: ioroute.New(def.Route()), owners: a.ioOwners(&def), a: a, ctx: ctx, dir: filepath.Join(state, "events"), path: filepath.Join(state, ioCasesFile),
		coverPath: filepath.Join(state, ioCoverageFile), cover: iowatch.NewCoverer(iowatch.CoverRecord{}, time.Now()),
		seriesPath: filepath.Join(state, ioSeriesFile), profilesPath: filepath.Join(state, ioProfilesFile), growthPath: filepath.Join(state, "weekly-growth-alert"),
		dailyPath:   filepath.Join(state, ioDailyFile),
		evictorPath: evictorStorePath(a), evictors: evictors.NewAggregate(),
		cgroupRoot: iowatch.SystemRoots().Cgroup, kindSources: iowatch.KindSources{WorkerState: filepath.Join(a.home, ".local", "state", "worker"), GraftHeavy: iowatch.GraftHeavyDir(record.RuntimeDir())},
		series: iowatch.NewSeries(max(iowatch.Default().SeriesKeep.D(), ioSeriesMinKeep)), profiles: iowatch.NewProfiles(), live: iowatch.NewLive(),
		extra: make(chan func(), 16), sudoCache: newSudoLookupCache(), bootID: bootID,
		tickets:     &ioTicketer{a: a, dir: filepath.Join(state, "tickets"), queue: make(chan ioTicketJob, 64)},
		leadLetters: ioLetterer{files: ioJobFiles[ioLetterJob]{a: a, dir: filepath.Join(state, "letters")}, slots: make(chan struct{}, ioTicketRetryMax)}}
}

// Копии в папке состояния io: сводки случаев, посекундный ряд машины, профили cgroup.
const (
	ioCasesFile     = "cases.jsonl"
	ioSeriesFile    = "series.jsonl"
	ioProfilesFile  = "profiles.jsonl"
	ioDailyFile     = "graft-mem-daily.jsonl"
	ioCoverageFile  = "coverage.json" // учёт покрытия замера: рядом со сводками, срок — cases_keep
	ioSeriesMinKeep = 26 * time.Hour
)

// ioLoop — наблюдатель io: mode=off — не замеряет совсем; паника или ошибка цикла — warn и перезапуск.
// usr2 — SIGUSR2, ручной снимок буфера (`aguard io dump`); подписка — в начале run демона,
// чтобы сигнал до старта наблюдателя не убил процесс. При остановке сводки пишутся в файл.
func (a *app) ioLoop(ctx context.Context, usr2 <-chan os.Signal) {
	var journalCancel context.CancelFunc
	var journalDone chan struct{}
	journalKeep := make(chan time.Duration, 1)
	stopJournal := func() {
		if journalCancel != nil {
			journalCancel()
			<-journalDone
			journalCancel = nil
			journalDone = nil
		}
	}
	s := newIOService(ctx, a)
	s.load()
	go s.serve()
	ticketsDone := make(chan struct{})
	go func() { defer close(ticketsDone); s.tickets.run(ctx) }()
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
			stopJournal()
			s.offPass(time.Now())
			s.wait(ioReloadEvery)
			continue
		}
		if journalCancel == nil {
			publishJournalKeep(journalKeep, c.IO.CasesKeep.D())
			journalCtx, cancel := context.WithCancel(ctx)
			journalCancel, journalDone = cancel, make(chan struct{})
			go func(done chan struct{}) { defer close(done); a.journalLagLoop(journalCtx, journalKeep) }(journalDone)
		} else {
			publishJournalKeep(journalKeep, c.IO.CasesKeep.D())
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
	stopJournal()
	s.shutdown(ticketsDone, time.Now())
}

func (s *ioService) shutdown(ticketsDone <-chan struct{}, now time.Time) {
	s.drainSudoWorkers()
	if s.leadLetters.alert.Load() {
		// Последний замер мог попасть между Tick. Провести маршрут до границы, по которой его засеет загрузка.
		s.cover.Break()
		s.act(s.route.Tick(s.stoppedAt(now)))
	}
	s.stopRoute(ticketsDone)
	s.saveStop(now)
}

// ioStopWait — столько остановка ждёт начатые письма и тикет.
const ioStopWait = 10 * time.Second

// stopRoute — после отмены контекста дождаться записи писем и исхода уже начатой доставки.
func (s *ioService) stopRoute(ticketsDone <-chan struct{}) {
	letters := make(chan struct{})
	go func() { defer close(letters); s.leadLetters.pending.Wait(); s.letters.Wait() }()
	stop := time.After(ioStopWait)
	for _, done := range []<-chan struct{}{letters, ticketsDone} {
		select {
		case <-done:
		case <-stop:
			s.a.warn("io", "остановка не дождалась писем или тикета о фризе", "wait", ioStopWait)
			s.tickets.drain()
			return
		}
	}
	s.tickets.drain()
}

func (s *ioService) drainSudoWorkers() {
	done := make(chan struct{})
	go func() {
		s.sudoWorkers.Wait()
		close(done)
	}()
	for {
		select {
		case action := <-s.extra:
			runIOExtra(action)
		case <-done:
			for {
				select {
				case action := <-s.extra:
					runIOExtra(action)
				default:
					return
				}
			}
		}
	}
}

func runIOExtra(action func()) {
	if action != nil {
		action()
	}
}

// offPass — проход цикла в mode=off: учёт пишет off (пробел mode_off, а не not_running); копия учёта раз в
// ioSaveEvery — housekeep в off не идёт.
func (s *ioService) offPass(now time.Time) {
	s.leadLetters.alert.Store(false)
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

// saveStop — копии сводок, профилей, ряда и учёта покрытия при остановке, в горутине цикла.
func (s *ioService) saveStop(now time.Time) {
	s.saveMu.Lock()
	defer s.saveMu.Unlock()
	s.saveSeq.Add(1) // ждущая замка часовая копия старше этой: не пишется
	if err := iowatch.SaveCases(s.path, s.casesForSave(now)); err != nil {
		s.a.warn("io", "сводки случаев при остановке", "err", err)
	} else if err := s.saveKwinCursor(s.kwinCursor); err != nil {
		s.a.warn("io", "курсор журнала kwin при остановке", "err", err)
	}
	if err := iowatch.SaveCoverage(s.coverPath, s.keptCover(now)); err != nil {
		s.a.warn("io", "учёт покрытия при остановке", "err", err)
	}
	if err := iowatch.SaveProfiles(s.profilesPath, s.keptProfiles(now)); err != nil {
		s.a.warn("io", "профили cgroup при остановке", "err", err)
	}
	if err := iowatch.SaveSeries(s.seriesPath, s.series.Rows(time.Time{}).Seconds()); err != nil {
		s.a.warn("io", "ряд машины при остановке", "err", err)
	}
	if err := s.saveEvictorsStop(now); err != nil {
		s.a.warn("io", "сводка кандидатов при остановке", "err", err)
	}
	if err := s.saveDailyStop(); err != nil {
		s.a.warn("io", "суточная свёртка памяти при остановке", "err", err)
	}
}

// load — сводки, ряд и профили прошлых запусков в сроке из конфига (не прочитался — по умолчанию).
func (s *ioService) load() {
	cfg := iowatch.Default()
	c, cfgErr := s.a.config()
	if cfgErr == nil {
		cfg = c.IO
	}
	s.cfg = cfg
	now := time.Now()
	s.cases = loadIOFile(s, s.path, "сводки случаев", iowatch.LoadCases)
	markLoadedIORoutes(s.cases, now)
	s.routeCandidates.sync(s)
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
	s.ended = loadIOFile(s, s.profilesPath, "профили cgroup", func(path string) ([]iowatch.Profile, error) {
		return iowatch.LoadProfiles(path, now.Add(-cfg.ProfilesKeep.D()))
	})
	s.loadEvictors(now)
	s.seedRoute(cfg, now)
	s.leadLetters.alert.Store(cfgErr == nil && cfg.Mode == iowatch.ModeAlert)
	s.seedWeeklyGrowth(cfg, now)
	for _, saved := range s.leadLetters.files.saved(ioLetterJob.validate) {
		if !s.leadLetters.expire(saved.job, saved.path) {
			s.leadLetters.start(s.ctx, &s.letters, saved.job, saved.path)
		}
	}
}

func markLoadedIORoutes(cases []iowatch.Case, now time.Time) {
	for i := range cases {
		c := &cases[i]
		// Фриз пользователя загрузка не трогает: неотправленный уйдёт первым проходом маршрута, давний
		// маршрут отметит без письма (userFreezeStale). Routed хранит решение маршрута, незавершённая
		// доставка идёт из отдельных файлов. При аварии до записи Routed возможен повтор.
		if c.UserFreeze != nil {
			continue
		}
		// Свежий неотправленный случай уйдёт первым проходом маршрута: демон остановили до срока его маршрута.
		if !now.Before(c.End.Add(userFreezeRouteWait + userFreezeStale)) {
			c.AlertRouted = true
		}
	}
}

func (s *ioService) loadEvictors(now time.Time) {
	if err := evictors.CleanupTemps(s.evictorPath); err != nil {
		s.a.warn("io", "удаление временных сводок кандидатов", "err", err)
	}
	a, err := evictors.Load(s.evictorPath, now)
	if err == nil {
		s.evictors = a
		s.evictorLoadError = ""
		return
	}
	s.evictorLoadError = err.Error()
	bad := s.evictorPath + ".bad" // одна копия: прежняя затирается
	s.a.warn("io", "сводка кандидатов не разобрана, файл отложен", "err", err, "path", bad)
	if renameErr := os.Rename(s.evictorPath, bad); renameErr != nil {
		s.a.warn("io", "отложить битую сводку кандидатов", "err", renameErr, "path", bad)
		s.evictorStoreBlocked = true
	}
	s.evictors = evictors.NewAggregate()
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
	s.routeCandidates.sync(s)
	return s.cases
}

// Агрегат пишется независимо и может остаться старым. Перед каждой
// записью случаев обновляем только отметки разрывов, не закрывая окна.
func (s *ioService) casesForSave(now time.Time) []iowatch.Case {
	cases := s.kept(now)
	for i := range cases {
		if cases[i].UserFreeze != nil {
			s.rememberFreezeGaps(&cases[i])
		}
	}
	return cases
}

// keptCover — учёт в сроке cases_keep на now.
func (s *ioService) keptCover(now time.Time) iowatch.CoverRecord {
	s.cover.Trim(now.Add(-s.keepCfg().CasesKeep.D()))
	return s.cover.Record(now)
}

// keptProfiles — профили в сроке profiles_keep.
func (s *ioService) keptProfiles(now time.Time) []iowatch.Profile {
	since := now.Add(-s.keepCfg().ProfilesKeep.D())
	// Удаление на месте, без второго среза на все профили (rss-growth-1118). Порядок по End не гарантирован:
	// LoadProfiles сохраняет порядок старого файла, поэтому проходится весь срез.
	write := 0
	for read := range s.ended {
		if s.ended[read].End.Before(since) {
			continue
		}
		s.ended[write] = s.ended[read]
		write++
	}
	clear(s.ended[write:])
	if write < len(s.ended) {
		s.ended = s.ended[:write]
	}
	return s.ended
}

// save — часовая копия сводок, профилей и учёта покрытия в файлы своей горутиной.
func (s *ioService) save() {
	now := time.Now()
	cases, profiles, cover := iowatch.CloneCases(s.casesForSave(now)), slices.Clone(s.keptProfiles(now)), s.keptCover(now)
	seq, cursor := s.saveSeq.Add(1), s.kwinCursor
	go func() {
		s.saveMu.Lock()
		defer s.saveMu.Unlock()
		if seq != s.saveSeq.Load() {
			return
		}
		if err := iowatch.SaveCases(s.path, cases); err != nil {
			s.postWarn(s.ctx, time.Now(), "save", "сводки случаев", err)
		} else if cursor != "" {
			s.saveKwinCursorAfterCases(cursor)
		}
		s.postWarn(s.ctx, time.Now(), "save-coverage", "учёт покрытия", iowatch.SaveCoverage(s.coverPath, cover))
		s.postWarn(s.ctx, time.Now(), "save-profiles", "профили cgroup", iowatch.SaveProfiles(s.profilesPath, profiles))
	}()
}

// saveKwinCursorAfterCases пишет курсор журнала kwin к записанным случаям; дочитанный дальше ждёт следующей копии.
func (s *ioService) saveKwinCursorAfterCases(cursor string) {
	if err := s.saveKwinCursor(cursor); err != nil {
		s.postWarn(s.ctx, time.Now(), "save-kwin-cursor", "курсор журнала kwin", err)
		return
	}
	s.post(s.ctx, func() {
		if s.kwinCursor == cursor {
			s.kwinCursor = ""
		}
	})
}

// wait — пауза, в которой исполняются действия extra (запросы сигналов, итог письма).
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
	s.setRoute(cfg)
	s.rec = iowatch.NewRecorder(cfg)
	s.resizeSeries(cfg)
	s.rec.Attach(s.series, s.profiles, s.live)
	go s.housekeep(ctx, s.gen, cfg.Keep.D())
	// Наблюдатель на выходе пишет открытые эпизоды калибровки; run ждёт его не дольше observerStopWait, чтобы
	// строка успела в журнал, но остановка не зависла на чтении ввода или обходе cgroup (ревью 1214-1618).
	// Курсор KWin читается здесь, до горутины: его сбрасывает сохранение случаев.
	observerDone, cursor := make(chan struct{}), s.kwinCursor
	go func() {
		defer close(observerDone)
		s.runUserFreezeObservation(ctx, cfg, cursor)
	}()
	defer func() {
		cancel()
		select {
		case <-observerDone:
		case <-time.After(observerStopWait):
		}
	}()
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
	s.routeReadyUserFreezes(st.At)
	s.routeReadyMachineCases(st.At)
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
	if !st.At.Before(s.tickAt) {
		s.tickAt = st.At.Add(time.Second)
		s.act(s.route.Tick(st.At))
	}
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
	ev := st.TakeEvictorInterval()
	s.rec.Detail(st)
	s.a.saveCPUDetail(st)
	s.evictors.Add(ev)
	// The sample was timestamped before the asynchronous read. The timer
	// may have closed its window while this result was still in flight.
	if !st.At.After(s.freezeClosedThrough) {
		for i := range s.cases {
			c := &s.cases[i]
			if c.UserFreeze != nil && c.UserFreeze.SnapshotComplete &&
				st.At.After(c.Start.Add(-userFreezeOverlapWindow)) && !st.At.After(c.End.Add(userFreezeOverlapWindow)) {
				s.captureUserFreezeEvidence(c)
			}
		}
	}
}

func (s *ioService) saveEvictors(now time.Time) error {
	if s.evictors == nil || s.evictorStoreBlocked {
		return nil
	}
	if s.evictorSaveDone != nil {
		select {
		case err := <-s.evictorSaveDone:
			s.evictorSaveDone = nil
			if err != nil {
				return err
			}
		default:
			return nil // Never wait for a previous disk write in the sampling loop.
		}
	}
	s.evictors.Prune(now)
	if !s.evictors.Dirty() {
		return nil
	}
	snapshot, revision := s.evictors.Snapshot()
	done := make(chan error, 1)
	s.evictorSaveDone = done
	writer := s.evictorWriter
	if writer == nil {
		writer = evictors.Save
	}
	go func() {
		err := writer(s.evictorPath, snapshot)
		if err == nil {
			s.evictors.MarkSaved(revision)
		}
		done <- err
	}()
	return nil
}

// saveEvictorsStop waits for any periodic copy and persists the last dirty snapshot before shutdown.
func (s *ioService) saveEvictorsStop(now time.Time) error {
	var saveErr error
	if s.evictorSaveDone != nil {
		if err := <-s.evictorSaveDone; err != nil {
			saveErr = err
		}
		s.evictorSaveDone = nil
	}
	if err := s.saveEvictors(now); err != nil {
		saveErr = errors.Join(saveErr, err)
	}
	if s.evictorSaveDone != nil {
		if err := <-s.evictorSaveDone; err != nil {
			saveErr = errors.Join(saveErr, err)
		}
		s.evictorSaveDone = nil
	}
	return saveErr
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
	cleanAt, saveAt, cgroupsAt := time.Time{}, time.Now().Add(ioSaveEvery), time.Now().Add(ioCgroupsEvery)
	evictorSaveAt := time.Now().Add(ioEvictorSaveEvery)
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
		if now.After(cgroupsAt) {
			cgroupsAt = now.Add(ioCgroupsEvery)
			s.checkCgroups(ctx, now)
		}
		if now.After(evictorSaveAt) {
			evictorSaveAt = now.Add(ioEvictorSaveEvery)
			saveAt := now
			s.post(ctx, func() {
				if err := s.saveEvictors(saveAt); err != nil {
					s.warn(saveAt, "evictors-save", "сводка кандидатов вытеснения", err)
				}
			})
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
	if next.Mode == iowatch.ModeOff || next.Step != s.cfg.Step || next.Detail != s.cfg.Detail || next.DetailIdle != s.cfg.DetailIdle || next.Ring != s.cfg.Ring || next.Device != s.cfg.Device || next.EvictorSwapMin != s.cfg.EvictorSwapMin || next.EvictorAnonMin != s.cfg.EvictorAnonMin {
		s.restarted = true
		s.restart()
		return
	}
	s.cfg = next
	s.setRoute(next)
	s.rec.SetConfig(next)
	s.resizeSeries(next)
	s.rec.Attach(s.series, s.profiles, s.live)
}

// resizeSeries — ряд под series_keep из конфига: строки, которые влезают, сохраняются.
func (s *ioService) resizeSeries(cfg iowatch.Config) {
	keep := max(cfg.SeriesKeep.D(), ioSeriesMinKeep)
	if s.series.Keep() != keep {
		s.series = s.series.Resize(keep)
	}
}

// checkCgroups — из горутины housekeep: какие cgroup профилей кончились (папки нет) и их вид;
// закрывает их горутина цикла (endProfiles). Пути берутся у неё же.
func (s *ioService) checkCgroups(ctx context.Context, now time.Time) {
	paths := make(chan []string, 1)
	s.post(ctx, func() { paths <- s.profiles.Open() })
	var open []string
	select {
	case open = <-paths:
	case <-ctx.Done():
		return
	}
	gone := map[string]string{}
	for _, path := range open {
		ok, err := iowatch.CgroupGone(s.cgroupRoot, path)
		if err != nil {
			s.postWarn(ctx, now, "cgroup-gone", "проверка конца cgroup", err)
			continue
		}
		if !ok {
			continue
		}
		gone[path] = iowatch.ProfileKind(path, s.kindSources, func(e *iowatch.KindUnknownError) { // вид годен, но неполон: предупреждение — раз в сутки на источник
			s.post(ctx, func() { s.warnEvery(now, e.Source, ioWorkerEvery, kindUnknownWhat[e.Source], e.Err) })
		})
	}
	if len(gone) > 0 {
		s.post(ctx, func() { s.endProfiles(gone, now) })
	}
}

// endProfiles — профили кончившихся cgroup в память; свод по видам для now обновляется.
func (s *ioService) endProfiles(gone map[string]string, now time.Time) {
	ended := s.profiles.End(gone, s.keepCfg().Detail.D())
	if len(ended) == 0 {
		return
	}
	s.ended = append(s.ended, ended...)
	iowatch.SortProfiles(s.ended)
	s.keptProfiles(now)
}

// closed — случай в сводки; от case_min — строка журнала, от alert_min — в маршрут (письмо или тикет).
func (s *ioService) closed(c iowatch.Case) {
	if c.BootID == "" {
		c.BootID = s.bootID
	}
	s.cases = append(s.cases, c)
	s.routeCandidates.sync(s)
	if c.UserFreeze == nil {
		s.refreshUserFreezeOverlapsNear(c)
	}
	if c.Dur() < s.cfg.CaseMin.D() {
		return
	}
	if hasRootSessionCandidate(&c) {
		s.enrichRootCase(c)
		return
	}
	s.finishClosedCase(c)
}

func (s *ioService) enrichRootCase(snapshot iowatch.Case) {
	s.sudoWorkers.Go(func() {
		if err := s.a.sudoInfo(s.ctx, &snapshot, s.sudoCache, true); err != nil {
			s.a.debugSudoError("enrich closed io case", err)
		}
		s.extra <- func() {
			if index := s.findCase(snapshot); index >= 0 {
				s.cases[index].Sudo, s.cases[index].ForeignSudo = snapshot.Sudo, snapshot.ForeignSudo
			}
			s.finishClosedCase(snapshot)
		}
	})
}

func (s *ioService) findCase(key iowatch.Case) int {
	main := caseSessionPath(key.Culprits, false)
	for i := range s.cases {
		candidate := &s.cases[i]
		if candidate.Start.Equal(key.Start) && caseSessionPath(candidate.Culprits, false) == main {
			return i
		}
	}
	return -1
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

func (s *ioService) finishClosedCase(value iowatch.Case) {
	c := &value
	s.a.log.Info("aguard io: " + ioCaseLine(c))
	s.a.note("io", closedCaseKind(c), c.Start.Format(time.RFC3339), "", c.DurMS, "ms")
	s.checkWeeklyGrowth(c, s.cfg, time.Now())
}

// routeReadyMachineCases waits for the same overlap window as user freezes, then assigns a shared event once.
func (s *ioService) routeReadyMachineCases(now time.Time) {
	candidates := s.routeCandidates.machinesForPass(s)
	pending := candidates[:0]
	for _, i := range candidates {
		c := &s.cases[i]
		if c.AlertRouted || c.UserFreeze != nil || !s.dayAlertable(c, s.cfg) {
			continue
		}
		if now.Before(c.End.Add(userFreezeOverlapWindow)) {
			pending = append(pending, i)
			continue
		}
		wait, covered := s.machineCaseFreezeRoute(c)
		if wait && !covered {
			pending = append(pending, i)
			continue // фриз пользователя уходит не позже userFreezeRouteWait
		}
		c.AlertRouted = true
		if covered {
			continue
		}
		s.routeOne(c)
	}
	s.routeCandidates.machines = pending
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
