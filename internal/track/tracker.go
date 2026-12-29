// Package track — слежение за записями в демоне aguard: следит за прямыми потомками /tmp и папок-контейнеров
// (/tmp/claude-tmp) через fanotify, в момент создания выясняет создателя (proc connector, цепочка ppid до сессии Claude
// Code, cgroup) и пишет журнал owners.jsonl и снимок размеров state.json. Дескрипторы, требующие root, даёт
// aguard-track-helper (internal/trackfd). Без root недоступны: cwd root-процессов, размер закрытых папок и исходная папка
// переименования из непомеченной (open_by_handle_at), — такая запись заводится как новая.
package track

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"

	"github.com/aiseeq/aguard/internal/intern"
	"github.com/aiseeq/aguard/internal/record"
	"github.com/aiseeq/aguard/internal/trackfd"
	"github.com/aiseeq/akit/v2/atomicfile"
	"github.com/aiseeq/akit/v2/filelock"
)

// Config — настройки одного экземпляра слежения.
type Config struct {
	Remote      bool          // собирать признаки удалённого владельца на PC
	Name        string        // для журнала
	Roots       []string      // помечаемые папки; их прямые потомки — записи
	Containers  []string      // папки-контейнеры: сами не запись, их потомки — записи
	StateDir    string        // журнал и долговременный снимок (диск)
	RunDir      string        // частый снимок (tmpfs)
	Full        time.Duration // полный замер и сверка с диском
	Young       time.Duration // моложе этого — замер чаще
	YoungEvery  time.Duration // частота замера молодых записей
	Persist     time.Duration // как часто копировать снимок на диск
	RotateBytes int64         // размер owners.jsonl до ротации
	MinLife     time.Duration // удалённые моложе этого в журнал не пишутся, только считаются
	// Yield — уступка занятой машине в замере (internal/yield): зовётся перед каждой записью и папкой-контейнером и
	// каждые yieldEvery записей каталога внутри обхода; ошибка замера обрывает неполный замер. nil — без уступки.
	// Зовётся из горутины замера; замеры одного экземпляра идут по одному и при перезапуске цикла (stopMeasure).
	Yield func(context.Context) (bool, error)

	hourly time.Duration // отчёт и повтор меток; ноль — раз в час, меняют только тесты
}

type counters struct {
	events, creates, deletes, renames, overflow int
	vanished                                    int // имени не было к разбору создания или переименования: без создателя и журнала
	brief                                       int // удалены или перезаписаны переименованием моложе MinLife: в журнале их нет
	procOK, procReaped, procUnknown             int
	sessPpid, sessCgroup, noSession             int
	measurePauses                               int // пауз замера на занятой машине
	measurePaused                               time.Duration
}

type rootMarkWarning struct{ root, err string }

// The set is bounded by configured roots and the finite error set returned by fanotify syscalls.
var warnedRootMarks = struct {
	sync.Mutex
	keys map[rootMarkWarning]struct{}
}{keys: make(map[rootMarkWarning]struct{})}

const runSnapshotInterval = 5 * time.Minute

var snapshots = struct {
	sync.RWMutex
	byDir map[string]*atomic.Pointer[record.State] // Два настроенных экземпляра; снимки переживают retry в том же процессе.
}{byDir: make(map[string]*atomic.Pointer[record.State])}

// restoreMu — восстановление снимка идёт по одному экземпляру за раз (Tracker.restore).
var restoreMu sync.Mutex

// Snapshot returns the latest immutable in-process snapshot for a runtime state directory.
func Snapshot(runDir string) *record.State {
	snapshots.RLock()
	ptr := snapshots.byDir[filepath.Clean(runDir)]
	snapshots.RUnlock()
	if ptr == nil {
		return nil
	}
	return ptr.Load()
}

func publishSnapshot(dir string, s *record.State) {
	key := filepath.Clean(dir)
	snapshots.Lock()
	ptr := snapshots.byDir[key]
	if ptr == nil {
		ptr = &atomic.Pointer[record.State]{}
		snapshots.byDir[key] = ptr
	}
	ptr.Store(s)
	snapshots.Unlock()
}

// PublishSnapshot stores an immutable copy for in-process observers.
func PublishSnapshot(runDir string, s *record.State) {
	if s == nil {
		return
	}
	entries := make([]*record.Entry, len(s.Entries))
	for i := range s.Entries {
		entries[i] = &s.Entries[i]
	}
	cloned := cloneState(s, entries)
	publishSnapshot(runDir, cloned)
}

// Tracker — состояние сторожа. Все поля меняет только главная горутина.
type Tracker struct {
	cfg           Config
	fd            int      // группа fanotify: fanotify_mark
	fan           *os.File // она же: чтение через опрос среды, Close будит читателя
	groups        map[uint64]*fanGroup
	openFan       func() (int, error)
	evCh          chan []fevent
	readErr       chan error
	readers       sync.WaitGroup
	done          chan struct{}
	res           *Resolver
	tombs         *Tombs
	owners        *eventLog // owners.jsonl
	log           *slog.Logger
	entries       map[string]*record.Entry
	statMeta      func(string) (meta, error) // подменяется только в тестах восстановления
	markFn        func(int, string) (string, error)
	watchKey      map[string]string // ключ handle папки -> путь
	watched       map[string]string // путь папки -> ключ handle
	unmarkedRoots []string          // корни, на которые fanotify не удалось поставить пометку
	containers    map[string]bool
	started       time.Time
	lastFull      time.Time
	fullLogged    bool
	lastSave      time.Time
	lastRunSave   time.Time
	measuring     bool
	dirty         bool // таблица менялась после последнего снимка
	st            counters
}

type fanGroup struct {
	dev uint64
	fd  int
	fan *os.File
}

type measureJob struct {
	start time.Time
	full  bool
	list  bool
	items []usage // путь и inode на входе
	dirs  []string
}

type measureDone struct {
	job     measureJob
	usages  []usage
	listing map[string][]string
	err     error
	pauses  int           // уступок занятой машине
	paused  time.Duration // их время
	aborted bool          // отменён посреди замера: неполон, не применяется
}

// pollable — дескриптор как файл с опросом: Read просыпается при Close, горутины чтения не остаются.
func pollable(fd int, name string) (*os.File, error) {
	if err := unix.SetNonblock(fd, true); err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	return os.NewFile(uintptr(fd), name), nil
}

// lockWriter — один писатель снимка и журнала: второй экземпляр затёр бы снимок своей неполной таблицей.
func lockWriter(dir string) (release func() error, err error) {
	f, err := filelock.TryLock(filepath.Join(dir, "writer.lock"), filelock.Exclusive)
	if err != nil {
		if errors.Is(err, filelock.ErrBusy) {
			return nil, fmt.Errorf("в %s уже пишет другой экземпляр: %w", dir, err)
		}
		return nil, fmt.Errorf("блокировка писателя: %w", err)
	}
	return func() error { filelock.Unlock(f); return nil }, nil
}

// Run работает на паре дескрипторов до отмены ctx и закрывает её. Ошибка — сторож не поднялся или дальше работать не
// может (чтение fanotify, журнал после ротации); вызывающий берёт новую пару.
func Run(ctx context.Context, cfg Config, pair trackfd.Pair, lg *slog.Logger) error {
	return RunWithFanOpener(ctx, cfg, pair, func() (int, error) {
		return trackfd.FetchFan(trackfd.Socket, 0)
	}, lg)
}

// RunWithFanOpener открывает дополнительные группы тем же способом, что и первая пара.
func RunWithFanOpener(ctx context.Context, cfg Config, pair trackfd.Pair, openFan func() (int, error), lg *slog.Logger) error {
	FilterConnector(pair.Conn, lg)
	fan, err := pollable(pair.Fan, "fanotify")
	if err != nil {
		pair.Close()
		return err
	}
	defer fan.Close()
	conn, err := pollable(pair.Conn, "proc connector")
	if err != nil {
		_ = unix.Close(pair.Conn)
		return err
	}
	defer conn.Close()
	tombs := newTombs(2*time.Minute, lg)
	done := make(chan struct{})
	defer close(done)
	tombs.listen(conn, done)
	return runWithTombs(ctx, cfg, pair.Fan, fan, tombs, openFan, lg)
}

// RunShared — Run на общей таблице процессов tombs; openFan открывает группу fanotify для каждой следующей файловой системы.
func RunShared(ctx context.Context, cfg Config, fanFD int, tombs *Tombs, openFan func() (int, error), lg *slog.Logger) error {
	fan, err := pollable(fanFD, "fanotify")
	if err != nil {
		_ = unix.Close(fanFD)
		return err
	}
	defer fan.Close()
	return runWithTombs(ctx, cfg, fanFD, fan, tombs, openFan, lg)
}

func runWithTombs(ctx context.Context, cfg Config, fanFD int, fan *os.File, tombs *Tombs, openFan func() (int, error), lg *slog.Logger) error {
	t := &Tracker{
		cfg: cfg, log: lg, entries: map[string]*record.Entry{}, watchKey: map[string]string{},
		watched: map[string]string{}, containers: map[string]bool{}, started: time.Now(),
		fd: fanFD, fan: fan, openFan: openFan, groups: make(map[uint64]*fanGroup),
		done: make(chan struct{}),
	}
	defer t.closeGroups()
	defer close(t.done)
	for _, c := range cfg.Containers {
		t.containers[c] = true
	}
	if err := os.MkdirAll(cfg.StateDir, 0o755); err != nil {
		return fmt.Errorf("папка состояния: %w", err)
	}
	if err := os.MkdirAll(cfg.RunDir, 0o755); err != nil {
		return fmt.Errorf("папка частого снимка: %w", err)
	}
	release, err := lockWriter(cfg.RunDir)
	if err != nil {
		return err
	}
	defer func() {
		if err := release(); err != nil {
			lg.Error("aguard слежение: блокировка писателя", "err", err)
		}
	}()
	if t.owners, err = openEventLog(filepath.Join(cfg.StateDir, record.OwnersFile), cfg.RotateBytes, lg); err != nil {
		return err
	}
	defer t.owners.close()
	t.tombs = tombs
	t.res = newResolver(t.tombs, lg)
	t.res.remote = cfg.Remote
	if err := t.markRoots(); err != nil {
		return err
	}
	for _, d := range cfg.Containers {
		if err := t.mark(d); err != nil {
			t.log.Warn("aguard слежение: метка контейнера", "path", d, "err", err)
			if errors.Is(err, errFanMarkCleanup) {
				return err
			}
		}
	}
	if err := t.restore(); err != nil {
		return err
	}
	return t.withFinalSnapshot(func() error { return t.loop(ctx) })
}

func (t *Tracker) withFinalSnapshot(run func() error) error {
	defer t.writeRunSnapshot()
	return run()
}

// loop — главная горутина: события, замеры, снимки и сводка.
func (t *Tracker) loop(parent context.Context) error {
	evCh := make(chan []fevent, 64)
	readErr := make(chan error, 1)
	t.evCh, t.readErr = evCh, readErr
	for _, g := range t.groups {
		t.startGroupReader(g)
	}
	doneCh := make(chan measureDone, 1)
	ctx, cancel := context.WithCancel(parent)
	defer t.stopMeasure(cancel, doneCh)
	tick := time.NewTicker(t.cfg.YoungEvery)
	defer tick.Stop()
	hourly := time.NewTicker(cmp.Or(t.cfg.hourly, time.Hour))
	defer hourly.Stop()
	t.log.Info(fmt.Sprintf("aguard слежение: следим за %v, контейнеры %v, записей при старте %d", t.cfg.Roots, t.cfg.Containers, len(t.entries)))
	t.startInitialMeasure(ctx, doneCh)
	for {
		select {
		case evs := <-evCh:
			for i := range evs {
				if err := t.handle(&evs[i]); err != nil {
					return err
				}
			}
		case err := <-readErr:
			return err
		case d := <-doneCh:
			if err := t.finishMeasure(d); err != nil {
				return err
			}
		case <-tick.C:
			t.startMeasure(ctx, doneCh, time.Since(t.lastFull) >= t.cfg.Full)
		case <-hourly.C:
			t.logStats()
			if err := t.retryMarks(); err != nil {
				return err
			}
		case <-ctx.Done():
			t.log.Info("aguard слежение: остановка, сохраняю снимок", "name", t.cfg.Name)
			t.save(true)
			return nil
		}
		if t.owners.err != nil {
			return t.owners.err
		}
	}
}

// stopMeasure — выход цикла: идущий замер отменяется, и цикл ждёт его горутину. Без этого перезапуск цикла через 30 с
// (trackLoop) шёл бы рядом со старым замером на занятой машине и делил с ним Yield — проверка 10.11: гонка под -race.
func (t *Tracker) stopMeasure(cancel context.CancelFunc, done <-chan measureDone) {
	cancel()
	if t.measuring {
		<-done
		t.measuring = false
	}
}

func (t *Tracker) mark(dir string) error {
	var st unix.Stat_t
	if err := unix.Stat(dir, &st); err != nil {
		return fmt.Errorf("stat %s: %w", dir, err)
	}
	dev := uint64(st.Dev)
	g, ok := t.groups[dev]
	if !ok {
		if len(t.groups) == 0 {
			g = &fanGroup{dev: dev, fd: t.fd, fan: t.fan}
		} else {
			if t.openFan == nil {
				return fmt.Errorf("fanotify для файловой системы %d не доступен", dev)
			}
			fd, err := t.openFan()
			if err != nil {
				return fmt.Errorf("fanotify для файловой системы %d: %w", dev, err)
			}
			fan, err := pollable(fd, "fanotify")
			if err != nil {
				_ = unix.Close(fd)
				return err
			}
			g = &fanGroup{dev: dev, fd: fd, fan: fan}
		}
		if t.groups == nil {
			t.groups = make(map[uint64]*fanGroup)
		}
		t.groups[dev] = g
		if t.evCh != nil {
			t.startGroupReader(g)
		}
	}
	mark := t.markFn
	if mark == nil {
		mark = fanMark
	}
	key, err := mark(g.fd, dir)
	if err != nil {
		return err
	}
	key = watchKeyOf(dev, key)
	if old, ok := t.watched[dir]; ok {
		delete(t.watchKey, old)
	}
	t.watched[dir] = key
	t.watchKey[key] = dir
	return nil
}

// markRoots пропускает корни, которые fanotify не может пометить. Если не удалось ни одного,
// ошибка возвращается вызывающему для обычного повтора сторожа.
func (t *Tracker) markRoots() error {
	var firstErr error
	marked := 0
	t.unmarkedRoots = nil
	for _, root := range t.cfg.Roots {
		if err := t.mark(root); err != nil {
			t.unmarkedRoots = append(t.unmarkedRoots, root)
			t.warnMarkOnce(root, err)
			if errors.Is(err, errFanMarkCleanup) {
				return err // RunShared/Run closes this fanotify group; the retry creates a clean group.
			}
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		marked++
	}
	if marked == 0 && firstErr != nil {
		return firstErr
	}
	return nil
}

// warnMarkOnce — папка осталась без метки: одно предупреждение о причине за жизнь процесса.
func (t *Tracker) warnMarkOnce(dir string, err error) {
	key := rootMarkWarning{root: dir, err: err.Error()}
	warnedRootMarks.Lock()
	_, warned := warnedRootMarks.keys[key]
	warnedRootMarks.keys[key] = struct{}{}
	warnedRootMarks.Unlock()
	if !warned {
		t.log.Warn("aguard слежение: папка без метки", "root", dir, "err", err)
	}
}

func watchKeyOf(dev uint64, handle string) string { return fmt.Sprintf("%d:%s", dev, handle) }

// replaced — на месте помеченной папки стоит другая: метка умерла вместе с прежней.
func (t *Tracker) replaced(dir string) bool {
	var st unix.Stat_t
	if unix.Stat(dir, &st) != nil {
		return false
	}
	key, err := dirKey(dir, unix.NameToHandleAt)
	return err == nil && t.watched[dir] != watchKeyOf(uint64(st.Dev), key)
}

// retryMarks — папки, оставшиеся без метки: helper мог отказать в группе для второй файловой системы, а папка —
// появиться или быть созданной заново там, где родитель не помечен. Содержимое помеченной теперь папки найдёт полная сверка.
func (t *Tracker) retryMarks() error {
	for _, dir := range slices.Concat(t.unmarkedRoots, t.cfg.Containers) {
		if _, ok := t.watched[dir]; ok && !t.replaced(dir) || !exists(dir) {
			continue
		}
		if err := t.mark(dir); err != nil {
			t.warnMarkOnce(dir, err)
			if errors.Is(err, errFanMarkCleanup) {
				return err
			}
			continue
		}
		t.unmarkedRoots = slices.DeleteFunc(slices.Clone(t.unmarkedRoots), func(r string) bool { return r == dir })
		t.lastFull = time.Time{}
	}
	return nil
}

func (t *Tracker) unmarkGone(dir string) {
	if key, ok := t.watched[dir]; ok {
		delete(t.watchKey, key)
		delete(t.watched, dir)
	}
}

// closeGroups закрывает группы с метками; первая группа без меток не читается, её закрывает вызывающий.
func (t *Tracker) closeGroups() {
	// Срок чтения в прошлом будит читателей; закрывать дескриптор можно, только когда они вышли.
	for _, g := range t.groups {
		if g.fan == nil {
			continue
		}
		if err := g.fan.SetReadDeadline(time.Unix(1, 0)); err != nil {
			t.log.Warn("aguard слежение: остановка чтения группы fanotify", "st_dev", g.dev, "err", err)
			_ = g.fan.Close() // будит читателя и без срока
		}
	}
	t.readers.Wait()
	for _, g := range t.groups {
		if g.fan != nil {
			_ = g.fan.Close()
		}
	}
}

// fanReadBuf — буфер одного read(2) группы fanotify.
const fanReadBuf = 256 << 10

func (t *Tracker) startGroupReader(g *fanGroup) {
	t.readers.Go(func() {
		select {
		case t.readErr <- t.readLoop(g, t.evCh):
		case <-t.done:
		}
	})
}

// readLoop читает события fanotify до неустранимой ошибки чтения: по ней главный цикл завершает сторож. nil — только
// после остановки, когда ошибку уже никто не ждёт.
func (t *Tracker) readLoop(g *fanGroup, ch chan<- []fevent) error {
	buf := make([]byte, fanReadBuf)
	for {
		evs, err := readOnce(g.fan, t.log, buf)
		if err != nil {
			return fmt.Errorf("fanotify fs %d fd %d: %w", g.dev, g.fd, err)
		}
		for i := range evs {
			evs[i].group = g.dev
		}
		select {
		case ch <- evs:
		case <-t.done:
			return nil
		}
	}
}

// readOnce — один read(2) и разбор буфера; паника в разборе пишется в лог,
// а чтение продолжается.
func readOnce(fan *os.File, lg *slog.Logger, buf []byte) ([]fevent, error) {
	defer recovered(lg, "разбор событий fanotify")
	n, err := fan.Read(buf)
	if err != nil {
		return nil, fmt.Errorf("read fanotify: %w", err)
	}
	return parseEvents(buf[:n]), nil
}

// dirOf — путь помеченной папки события; непомеченная — ошибка: по handle её путь без root не узнать (open_by_handle_at).
func (t *Tracker) dirOf(fe *fevent, dn *dirName) (path string, watched bool, err error) {
	if dn == nil {
		return "", false, errors.New("в событии нет папки")
	}
	key := dn.key
	if fe.group != 0 {
		key = fmt.Sprintf("%d:%s", fe.group, key)
	}
	if p, ok := t.watchKey[key]; ok {
		return p, true, nil
	}
	return "", false, errors.New("папка не помечена")
}

func (t *Tracker) handle(fe *fevent) error {
	t.st.events++
	if fe.ovf {
		t.st.overflow++
		t.log.Warn("aguard слежение: переполнение очереди fanotify, полная сверка на следующем тике", "st_dev", fe.group)
		t.lastFull = time.Time{}
		return nil
	}
	now := time.Now()
	ownerUsed := false
	owner := func() *record.Owner {
		ownerUsed = true
		o := t.res.Owner(fe.pid, fe.pidfd)
		t.countOwner(o)
		return o
	}
	defer func() {
		if !ownerUsed && fe.pidfd >= 0 {
			unix.Close(fe.pidfd)
		}
	}()
	switch {
	case fe.mask&unix.FAN_RENAME != 0:
		return t.handleRename(fe, owner, now)
	case fe.mask&(unix.FAN_CREATE|unix.FAN_DELETE) != 0:
		return t.handleCreateDelete(fe, owner, now)
	}
	return nil
}

// handleRename — переименование: внутри помеченных папок, внутрь, наружу,
// или запись стала контейнером.
func (t *Tracker) handleRename(fe *fevent, owner func() *record.Owner, now time.Time) error {
	t.st.renames++
	od, ow, oerr := t.dirOf(fe, fe.old)
	nd, nw, nerr := t.dirOf(fe, fe.new)
	if oerr != nil && nerr != nil {
		t.log.Warn("aguard слежение: переименование без папок", "old", oerr, "new", nerr)
		return nil
	}
	op, np := "", ""
	if oerr == nil {
		op = filepath.Join(od, fe.old.name)
	}
	if nerr == nil {
		np = filepath.Join(nd, fe.new.name)
	}
	if ow && t.containers[op] {
		t.unmarkGone(op)
	}
	if nw && t.containers[np] {
		if ow {
			t.remove(op, record.EvDelete, np, now) // запись стала контейнером
		}
		return t.markLogged(np)
	}
	switch {
	case ow && nw:
		t.rename(op, np, fe.isDir(), owner, now)
	case ow:
		t.remove(op, record.EvDelete, np, now)
	case nw:
		t.create(np, fe.isDir(), owner, now)
	}
	return nil
}

// handleCreateDelete — создание и удаление в помеченной папке.
func (t *Tracker) handleCreateDelete(fe *fevent, owner func() *record.Owner, now time.Time) error {
	d, w, err := t.dirOf(fe, fe.dn)
	if err != nil {
		t.log.Warn("aguard слежение: событие без папки", "err", err)
		return nil
	}
	if !w {
		return nil // событие от папки, с которой метку уже сняли
	}
	p := filepath.Join(d, fe.dn.name)
	if t.containers[p] {
		if fe.mask&unix.FAN_CREATE != 0 && exists(p) {
			if err := t.markLogged(p); err != nil {
				return err
			}
		} else if fe.mask&unix.FAN_DELETE != 0 {
			t.unmarkGone(p)
		}
		return nil
	}
	if fe.mask&unix.FAN_CREATE != 0 {
		t.st.creates++
		t.create(p, fe.isDir(), owner, now)
	}
	// create и delete одного имени ядро может слить в одно событие
	if fe.mask&unix.FAN_DELETE != 0 && !exists(p) {
		t.st.deletes++
		t.remove(p, record.EvDelete, "", now)
	}
	return nil
}

// markLogged помечает появившийся контейнер; неудача — в лог, полная сверка
// попробует снова.
func (t *Tracker) markLogged(dir string) error {
	if err := t.mark(dir); err != nil {
		t.log.Warn("aguard слежение: метка контейнера", "path", dir, "err", err)
		if errors.Is(err, errFanMarkCleanup) {
			return err
		}
	}
	return nil
}

func (t *Tracker) countOwner(o *record.Owner) {
	switch o.Proc.State {
	case record.ProcOK:
		t.st.procOK++
	case record.ProcReaped:
		t.st.procReaped++
	default:
		t.st.procUnknown++
	}
	switch {
	case o.Session == nil:
		t.st.noSession++
	case o.Session.Via == "cgroup":
		t.st.sessCgroup++
	default:
		t.st.sessPpid++
	}
}

// create заводит появившуюся запись. Исчезнувшую до разбора события не заводит и создателя её не ищет: имени на
// диске нет, замерить и убрать её слежение не может, а стоит она дороже всего. 24.12 headless Chromium создавал и через
// 0,2 мс удалял в /tmp по 8 тыс. файлов в минуту: половина процессора службы, а журнал в 64 МБ вытеснялся за 4 минуты
// (track-vanished-1224). О создании в журнал не пишется: живая запись видна в снимке, а у закрытой создатель и время
// рождения стоят в строке закрытия.
func (t *Tracker) create(path string, dir bool, owner func() *record.Owner, now time.Time) {
	if old := t.entries[path]; old != nil {
		t.close(old, record.EvGone, "", now) // пропущенное удаление
	}
	m, err := statMeta(path)
	if gone(err) {
		t.st.vanished++
		return
	}
	entry := record.NewEntry(path, dir, -1, 0, now)
	e := &entry
	e.Owner = owner()
	if err != nil { //nolint:silent-error-handling // свойства не прочитаны: uid берём у создателя
		if e.Owner != nil {
			e.UID = e.Owner.Proc.UID
		}
	} else {
		e.Dir, e.Ino, e.UID = dir || m.dir, m.ino, m.uid
	}
	t.entries[path] = e
	t.dirty = true
}

func (t *Tracker) remove(path, ev, to string, now time.Time) {
	if e := t.entries[path]; e != nil {
		t.close(e, ev, to, now)
	}
}

func (t *Tracker) rename(op, np string, dir bool, owner func() *record.Owner, now time.Time) {
	e := t.entries[op]
	if e == nil {
		t.create(np, dir, owner, now)
		return
	}
	if tgt := t.entries[np]; tgt != nil && tgt != e {
		t.close(tgt, record.EvDelete, "", now) // перезаписана переименованием
	}
	delete(t.entries, op)
	e.Path = np
	t.entries[np] = e
	t.dirty = true
	ev := e.Event(now, record.EvRename)
	ev.Old = op
	t.owners.write(ev)
}

func (t *Tracker) close(e *record.Entry, ev, to string, now time.Time) {
	if ev == record.EvDelete && to == "" && now.Sub(e.Born) < t.cfg.MinLife {
		t.st.brief++
	} else {
		line := e.Event(now, ev)
		line.To = to
		t.owners.write(line)
	}
	delete(t.entries, e.Path)
	t.dirty = true
}

// startMeasure запускает du в отдельной горутине, чтобы не задерживать разбор событий.
func (t *Tracker) startMeasure(ctx context.Context, done chan<- measureDone, full bool) {
	t.startMeasureMode(ctx, done, full, full)
}

// startInitialMeasure сверяет список папок после свежего полного замера, не обходя размеры старых записей.
func (t *Tracker) startInitialMeasure(ctx context.Context, done chan<- measureDone) {
	now := time.Now()
	fresh := !t.lastFull.IsZero() && !t.lastFull.After(now) && now.Sub(t.lastFull) < t.cfg.Full
	t.startMeasureMode(ctx, done, !fresh, true)
}

func (t *Tracker) startMeasureMode(ctx context.Context, done chan<- measureDone, full, list bool) {
	if t.measuring {
		return
	}
	now := time.Now()
	job := measureJob{start: now, full: full}
	for _, e := range t.entries {
		if e.Path == "/var/tmp" || strings.HasPrefix(e.Path, "/var/tmp/") {
			continue // отдельный суточный обход tmp-наблюдателя; tracker не замеряет содержимое
		}
		// молодые и ещё ни разу не замеренные (найденные сверкой) — каждый тик
		if full || now.Sub(e.Born) < t.cfg.Young || e.MeasuredAt.IsZero() {
			job.items = append(job.items, usage{path: e.Path, ino: e.Ino})
		}
	}
	if list {
		job.list = true
		for d := range t.watched {
			job.dirs = append(job.dirs, d)
		}
		for c := range t.containers {
			if _, ok := t.watched[c]; !ok {
				job.dirs = append(job.dirs, c) // контейнер появился, а событие пропущено
			}
		}
	}
	if len(job.items) == 0 && !full && !list {
		if t.dirty { // замерять нечего, но удаления и создания должны дойти до снимка
			t.save(false)
		}
		return
	}
	t.measuring = true
	go func() { done <- runMeasure(ctx, job, t.cfg.Yield) }()
}

// runMeasure — замер записей и листинг папок с уступкой занятой машине (yield, nil — без неё): полный замер при холодном
// кэше метаданных читал сотни МБ за секунды и давал фризы диска (тикет io-freeze-aguard). Уступают и
// молодые замеры каждого тика: мелкий замер стоит одного сравнения времени на запись и не больше одного замера машины,
// а в нём бывают и большие записи — свежая распаковка, найденная сверкой и ни разу не замеренная. Отмена ctx — итог
// прерван.
func runMeasure(ctx context.Context, job measureJob, yield func(context.Context) (bool, error)) measureDone {
	d := measureDone{job: job, listing: map[string][]string{}}
	p := &pacer{ctx: ctx, yield: yield}
	for _, it := range job.items {
		proceed, err := p.wait()
		if err != nil {
			d.aborted = true
			if ctx.Err() == nil {
				d.err = err
			}
			break
		}
		if !proceed {
			break
		}
		usage, err := measure(it.path, it.ino, p)
		if err != nil {
			d.aborted = true
			if ctx.Err() == nil {
				d.err = err
			}
			break
		}
		d.usages = append(d.usages, usage)
	}
	for _, dir := range job.dirs {
		if d.aborted {
			break
		}
		proceed, err := p.wait()
		if err != nil {
			d.aborted = true
			if ctx.Err() == nil {
				d.err = err
			}
			break
		}
		if !proceed { // отменён — и в первом цикле: дальше не идём
			break
		}
		if names, err := listDir(dir); err == nil {
			d.listing[dir] = names
		}
	}
	d.pauses, d.paused = p.pauses, p.paused
	d.aborted = d.aborted || p.stopped || ctx.Err() != nil
	return d
}

func (t *Tracker) finishMeasure(d measureDone) error {
	t.measuring = false
	if d.err != nil {
		t.log.Error("aguard слежение: замер прерван", "name", t.cfg.Name, "err", d.err)
		return nil
	}
	if d.aborted {
		return nil // остановка демона посреди замера: неполные размеры и листинг не применяем
	}
	now := time.Now()
	t.st.measurePauses += d.pauses
	t.st.measurePaused += d.paused
	// Полный замер — строкой INFO: первый в процессе всегда, следующие — если были паузы. Молодые — каждую минуту:
	// их паузы только в часовой сводке.
	if d.job.full && (!t.fullLogged || d.pauses > 0) {
		var files int64
		for _, u := range d.usages {
			files += u.files
		}
		t.log.Info("aguard слежение: полный замер", "name", t.cfg.Name, "entries", len(d.job.items), "dirs", len(d.job.dirs),
			"files", files, "took", now.Sub(d.job.start).Round(time.Second).String(), "paused", d.paused.String(), "pauses", d.pauses)
		t.fullLogged = true
	}
	for _, u := range d.usages {
		e := t.entries[u.path]
		if e == nil || !u.ok || (e.Ino != 0 && u.ino != e.Ino) {
			continue
		}
		applyUsage(e, u.bytes, u.files, now)
	}
	if d.job.list || d.job.full {
		if err := t.reconcile(d.listing, d.job.start, now); err != nil {
			return err
		}
	}
	if d.job.full {
		t.lastFull = now
	}
	t.save(now.Sub(t.lastSave) >= t.cfg.Persist)
	return nil
}

// applyUsage обновляет размер и интеграл «размер × время». Между замерами
// размер считаем меняющимся линейно; до первого замера записи, созданной при
// нас, — растущим от нуля, а записи старше сторожа — постоянным.
func applyUsage(e *record.Entry, bytes, files int64, now time.Time) {
	switch {
	case e.MeasuredAt.IsZero() && e.Owner != nil:
		e.ByteSec += float64(bytes) / 2 * now.Sub(e.Born).Seconds()
	case e.MeasuredAt.IsZero():
		e.ByteSec += float64(bytes) * now.Sub(e.Born).Seconds()
	default:
		e.ByteSec += float64(e.Bytes+bytes) / 2 * now.Sub(e.MeasuredAt).Seconds()
	}
	e.Bytes, e.Files, e.MeasuredAt = bytes, files, now
	e.MaxBytes = max(e.MaxBytes, bytes)
	e.MaxFiles = max(e.MaxFiles, files)
}

// reconcile сверяет таблицу с содержимым папок: незнакомое — запись без
// создателя, пропавшее без события — закрыть, в том числе вместе со своей папкой.
func (t *Tracker) reconcile(listing map[string][]string, scanStart, now time.Time) error {
	present := map[string]bool{}
	for dir, names := range listing {
		for _, n := range names {
			p := filepath.Join(dir, n)
			present[p] = true
			if err := t.adopt(p, now); err != nil {
				return err
			}
		}
	}
	for p, e := range t.entries {
		if present[p] || !e.Born.Before(scanStart) {
			continue
		}
		if !exists(p) {
			t.close(e, record.EvGone, "", now)
		}
	}
	return nil
}

// adopt — запись, найденная сверкой: контейнер пометить, незнакомую завести без создателя.
func (t *Tracker) adopt(p string, now time.Time) error {
	if t.containers[p] {
		if _, ok := t.watched[p]; ok {
			return nil
		}
		return t.markLogged(p)
	}
	if t.entries[p] != nil {
		return nil
	}
	m, err := statMeta(p)
	if err != nil { //nolint:silent-error-handling // записи на диске уже нет, хотя листинг её видел: заводить нечего
		return nil
	}
	entry := record.NewEntry(p, m.dir, m.uid, m.ino, m.born)
	e := &entry
	t.entries[p] = e
	t.dirty = true
	t.owners.write(e.Event(now, record.EvPreexisting))
	return nil
}

// restoreMatches использует inode без btime; с btime запись новая, только если
// рождение на диске позже времени события из снимка больше чем на секунду.
func restoreMatches(e record.Entry, m meta) bool {
	return (e.Ino == 0 || m.ino == e.Ino) && (!m.hasBorn || !m.born.After(e.Born.Add(time.Second)))
}

// restore поднимает таблицу из самого свежего снимка: память, /run или долговременная копия.
// Записи, которых больше нет (или inode/btime другой), закрываются как gone.
func (t *Tracker) restore() error {
	// Экземпляры восстанавливаются по очереди, а из снимков разбирается целиком только самый свежий: на старте
	// демона два экземпляра разом разбирали по два снимка в десятки МБ — ступень пика памяти (rss-growth-1118).
	restoreMu.Lock()
	defer restoreMu.Unlock()
	type candidate struct {
		dir     string
		updated time.Time
	}
	var cands []candidate
	for _, dir := range []string{t.cfg.RunDir, t.cfg.StateDir} {
		updated, err := record.ReadStateUpdated(filepath.Join(dir, record.StateFile))
		if err != nil {
			t.log.Warn("aguard слежение: снимок не прочитан", "dir", dir, "err", err)
			continue
		}
		cands = append(cands, candidate{dir: dir, updated: updated})
	}
	// при равном времени — первый по списку (частый снимок /run), как прежде
	slices.SortStableFunc(cands, func(a, b candidate) int { return b.updated.Compare(a.updated) })
	mem := Snapshot(t.cfg.RunDir)
	var st *record.State
	for _, c := range cands {
		if mem != nil && mem.Updated.After(c.updated) {
			break
		}
		s, err := record.ReadState(filepath.Join(c.dir, record.StateFile))
		if err != nil {
			t.log.Warn("aguard слежение: снимок не прочитан", "dir", c.dir, "err", err)
			continue
		}
		for _, p := range s.NoBorn {
			t.log.Warn("aguard слежение: запись снимка без born не восстановлена", "dir", c.dir, "path", p)
		}
		// Командные строки, цепочки предков и сессии записей повторяются: строк 11–12 МБ, уникальных 3–4 (28.11).
		intern.Strings(&s.Entries, map[string]string{})
		st = s
		break
	}
	if st == nil {
		st = mem
	}
	if st == nil {
		return nil
	}
	t.lastFull = st.LastFull
	now := time.Now()
	for i := range st.Entries {
		e := st.Entries[i]
		stat := t.statMeta
		if stat == nil {
			stat = statMeta
		}
		m, err := stat(e.Path)
		if err == nil && restoreMatches(e, m) {
			t.entries[e.Path] = &e
			continue
		}
		t.close(&e, record.EvGone, "", now)
		if err == nil && m.hasBorn && (e.Ino == 0 || m.ino == e.Ino) {
			if adoptErr := t.adopt(e.Path, now); adoptErr != nil {
				t.log.Warn("aguard слежение: контейнер после восстановления не помечен", "path", e.Path, "err", adoptErr)
				if errors.Is(adoptErr, errFanMarkCleanup) {
					return adoptErr
				}
			}
		}
	}
	return nil
}

func (t *Tracker) save(persist bool) {
	now := time.Now()
	s := record.State{Updated: now, Started: t.started, LastFull: t.lastFull, Roots: t.cfg.Roots, UnmarkedRoots: t.unmarkedRoots, Containers: t.cfg.Containers}
	es := make([]*record.Entry, 0, len(t.entries))
	for _, e := range t.entries {
		es = append(es, e)
	}
	sort.Slice(es, func(i, j int) bool { return es[i].Path < es[j].Path })
	t.dirty = false
	// Записи копируются значением, Owner общий с таблицей (контракт — над cloneState): опубликованный State неизменяем.
	published := cloneState(&s, es)
	publishSnapshot(t.cfg.RunDir, published)
	fill := func(w io.Writer) error { return writeState(w, &s, es) }
	// На PC снимок читают только из файла (aguard tmp export): при записи раз в 5 минут сводка называла бы уже убранное.
	if t.cfg.Remote || t.lastRunSave.IsZero() || now.Sub(t.lastRunSave) >= runSnapshotInterval {
		t.writeRunSnapshotAt(now, &s, es)
	}
	if persist {
		if err := atomicfile.WriteFunc(filepath.Join(t.cfg.StateDir, record.StateFile), 0o644, fill); err != nil {
			t.log.Error("aguard слежение: снимок на диск", "err", err)
		}
		t.lastSave = now
	}
}

func (t *Tracker) writeRunSnapshot() {
	now := time.Now()
	s := record.State{Updated: now, Started: t.started, LastFull: t.lastFull, Roots: t.cfg.Roots, UnmarkedRoots: t.unmarkedRoots, Containers: t.cfg.Containers}
	es := make([]*record.Entry, 0, len(t.entries))
	for _, e := range t.entries {
		es = append(es, e)
	}
	sort.Slice(es, func(i, j int) bool { return es[i].Path < es[j].Path })
	t.writeRunSnapshotAt(now, &s, es)
}

func (t *Tracker) writeRunSnapshotAt(now time.Time, s *record.State, es []*record.Entry) {
	fill := func(w io.Writer) error { return writeState(w, s, es) }
	if err := atomicfile.WriteFunc(filepath.Join(t.cfg.RunDir, record.StateFile), 0o644, fill); err != nil {
		t.log.Error("aguard слежение: снимок", "err", err)
		return
	}
	t.lastRunSave = now
}

func cloneStrings(in []string) []string { return slices.Clone(in) }

func cloneLinks(in []record.Link) []record.Link {
	if len(in) == 0 {
		return nil // The JSON encoder omits an empty chain; match the decoded representation.
	}
	out := make([]record.Link, len(in))
	copy(out, in)
	return out
}

// cloneState делит Owner с Session и Chain между таблицей Tracker и опубликованным снимком.
// Owner неизменяем после передачи в таблицу Tracker или в опубликованный снимок; замена — новым
// указателем, правка на месте — гонка со снимком. Разбор файла и сведение строк до передачи могут его править.
func cloneState(s *record.State, es []*record.Entry) *record.State {
	out := *s
	out.Roots = cloneStrings(s.Roots)
	out.UnmarkedRoots = cloneStrings(s.UnmarkedRoots)
	out.Containers = cloneStrings(s.Containers)
	out.NoBorn = cloneStrings(s.NoBorn)
	out.Entries = make([]record.Entry, 0, len(es))
	for _, e := range es {
		if e.Born.IsZero() {
			out.NoBorn = append(out.NoBorn, e.Path)
			continue
		}
		entry := *e
		if e.Owner != nil && len(e.Owner.Chain) == 0 && e.Owner.Chain != nil {
			owner := *e.Owner
			owner.Chain = cloneLinks(e.Owner.Chain)
			entry.Owner = &owner
		}
		out.Entries = append(out.Entries, entry)
	}
	return &out
}

func (t *Tracker) logStats() {
	s := t.st
	tombs, open := t.tombs.size()
	t.log.Info(fmt.Sprintf("aguard слежение: за час событий %d (создано %d, имени не было к разбору %d, удалено %d, переименовано %d, переполнений %d, исчезло моложе %v и без строки в журнале %d); "+
		"создатель: жив %d, восстановлен %d, неизвестен %d; сессия по ppid %d, по cgroup %d, нет %d; "+
		"потерь proc connector %d, ошибок соединения %d; записей %d; надгробий %d (без выхода %d); пауз замера на занятой машине %d (%v)",
		s.events, s.creates, s.vanished, s.deletes, s.renames, s.overflow, t.cfg.MinLife, s.brief, s.procOK, s.procReaped, s.procUnknown,
		s.sessPpid, s.sessCgroup, s.noSession, t.tombs.overrun.Load(), t.tombs.connFailures.Load(), len(t.entries), tombs, open,
		s.measurePauses, s.measurePaused.Round(time.Second)))
	t.st = counters{}
}

// writeState пишет снимок в формате record.State (поле Entries — из es)
// потоком по записи: json.Marshal всего снимка выделял ~70 МБ на 30 тыс.
// записей при живой куче 22 МБ и раздувал службу до MemoryMax=256M со
// свопом (тикет tmpguard-track-swap). Ключи — как теги record.State;
// совпадение формата держит TestWriteStateMatchesMarshal.
func writeState(w io.Writer, s *record.State, es []*record.Entry) error {
	enc := json.NewEncoder(w)
	put := func(lit string, v any) error {
		if _, err := io.WriteString(w, lit); err != nil {
			return err
		}
		return enc.Encode(v)
	}
	for _, f := range []struct {
		lit string
		v   any
	}{{`{"updated":`, s.Updated}, {`,"started":`, s.Started}} {
		if err := put(f.lit, f.v); err != nil {
			return err
		}
	}
	if !s.LastFull.IsZero() {
		if err := put(`,"last_full":`, s.LastFull); err != nil {
			return err
		}
	}
	for _, f := range []struct {
		lit string
		v   any
	}{{`,"roots":`, s.Roots}, {`,"containers":`, s.Containers}} {
		if err := put(f.lit, f.v); err != nil {
			return err
		}
	}
	sep := `,"entries":[`
	for _, e := range es {
		if err := put(sep, e); err != nil {
			return err
		}
		sep = ","
	}
	if len(es) == 0 {
		sep += "]" // пустой снимок: `"entries":[]`, как у json.Marshal
	} else {
		sep = "]"
	}
	_, err := io.WriteString(w, sep+"}")
	return err
}
