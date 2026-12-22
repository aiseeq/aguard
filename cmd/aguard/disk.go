// Наблюдатель disk: рост папок кэшей и состояний, остатки временного, быстрое наполнение, прогноз запаса (internal/disk).
// Журнал ~/.local/state/aguard/disk/<день>.jsonl; режим log — кому и что сообщил бы, alert — письма и тикеты
// (disk_route.go); замеры между проходами — state.json там же.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/aiseeq/aguard/internal/config"
	"github.com/aiseeq/aguard/internal/disk"
	"github.com/aiseeq/aguard/internal/guide"
	"github.com/aiseeq/aguard/internal/iowatch"
	"github.com/aiseeq/aguard/internal/mounts"
	"github.com/aiseeq/aguard/internal/names"
	"github.com/aiseeq/aguard/internal/noatime"
	"github.com/aiseeq/aguard/internal/policy"
	"github.com/aiseeq/aguard/internal/record"
	"github.com/aiseeq/aguard/internal/statefile"
	"github.com/aiseeq/aguard/internal/track"
	"github.com/aiseeq/aguard/internal/waits"
	"github.com/aiseeq/aguard/internal/yield"
)

type diskFileMtime = statefile.FileStamp

// diskStateMtimes хранит принятые версии state.json и round.json.
type diskStateMtimes struct {
	state diskFileMtime
	round diskFileMtime
}

// diskMtime возвращает отметку файла; отсутствующий файл считается пустой отметкой.
func diskMtime(path string) (diskFileMtime, error) {
	stamp, err := statefile.FileStampOf(path)
	if err != nil {
		return diskFileMtime{}, fmt.Errorf("состояние disk %s: stat: %w", path, err)
	}
	return stamp, nil
}

// readDiskStateMtimes читает отметки обоих файлов состояния disk.
func readDiskStateMtimes(path string) (diskStateMtimes, error) {
	state, err := diskMtime(path)
	if err != nil {
		return diskStateMtimes{}, err
	}
	round, err := diskMtime(disk.RoundStatePath(path))
	if err != nil {
		return diskStateMtimes{}, err
	}
	return diskStateMtimes{state: state, round: round}, nil
}

func (a *app) diskCmd(ctx context.Context, args []string) error {
	cmd, rest := sub(args)
	cfg, err := a.config()
	if err != nil {
		return err
	}
	switch cmd {
	case "tick":
		fl := flag.NewFlagSet("disk tick", flag.ContinueOnError)
		dry := fl.Bool("dry-run", false, "обойти записи сейчас и напечатать замеры, ничего не писать")
		parse(fl, rest)
		if *dry {
			return a.diskDry(ctx, &cfg)
		}
		return a.diskRound(ctx, &cfg)
	case "retro":
		fl := flag.NewFlagSet("disk retro", flag.ContinueOnError)
		days := fl.Int("days", 7, "за сколько дней")
		parse(fl, rest)
		return a.diskRetro(ctx, &cfg, *days)
	case "traces":
		fl := flag.NewFlagSet("disk traces", flag.ContinueOnError)
		all := fl.Bool("all", false, "кроме находок — каждый след")
		parse(fl, rest)
		return a.diskTracesNow(ctx, &cfg, *all)
	case "free-test":
		fl := flag.NewFlagSet("disk free-test", flag.ContinueOnError)
		minFree := fl.String("min", "", "порог вместо free_min (например, 2T — выше нынешнего свободного)")
		to := fl.String("to", "", "кому отправить проверочное письмо (вместо выбранного получателя); пусто — только напечатать")
		parse(fl, rest)
		return a.diskFreeTest(&cfg.Disk, *minFree, *to)
	case "report":
		fl := flag.NewFlagSet("disk report", flag.ContinueOnError)
		since := fl.Duration("since", 7*24*time.Hour, "за какой срок")
		parse(fl, rest)
		var recs []disk.Record
		bad, err := disk.NewStore(a.dir("disk")).Read(time.Now().Add(-*since), func(r *disk.Record) { recs = append(recs, *r) })
		if err != nil {
			return err
		}
		return disk.Print(a.out, recs, bad)
	}
	usage()
	return nil
}

// diskOwners — хозяева записей: таблица конфига, живые сессии, админы, лид. Таблица имён битая и прошлой нет — ошибка.
func (a *app) diskOwners(cfg *config.Config) (*disk.Owners, error) {
	projects, err := a.diskProjects()
	if err != nil {
		return nil, err
	}
	o := &disk.Owners{Table: cfg.Disk.Owners, Admins: cfg.Admins, Lead: cfg.Lead, Projects: projects}
	infos, err := a.reg.List()
	if err != nil { // часть реестра не прочиталась: хозяева — по остальным
		a.warn("disk", "реестр сессий", "err", err)
	}
	for i := range infos {
		if in := &infos[i]; in.Name != "" && a.reg.IsAlive(in.Pid, in.ProcStart) {
			o.Live = append(o.Live, disk.Session{Name: in.Name, ID: in.SessionID, Cwd: in.Cwd})
		}
	}
	return o, nil
}

// diskProjects — имена сессий папок проектов по таблице cl: её папки и проекты прямо в ~/git и ~/work. Таблица битая и
// прошлой нет — ошибка, не пустая таблица: без неё scratchpad в ~ ушёл бы случайной живой сессии из ~ вместо лида, а
// переименованный в таблице мастер — несуществующему <проект>-master.
func (a *app) diskProjects() (map[string]string, error) {
	table, err := a.namesTable("disk")
	if err != nil {
		return nil, err
	}
	dirs := slices.Collect(maps.Keys(table))
	for _, space := range []string{"git", "work"} {
		des, err := noatime.ReadDir(filepath.Join(a.home, space))
		if err != nil {
			a.warn("disk", "папки проектов", "err", err)
			continue
		}
		for _, de := range des {
			if de.IsDir() {
				dirs = append(dirs, filepath.Join(a.home, space, de.Name()))
			}
		}
	}
	out := make(map[string]string, len(dirs))
	for _, d := range dirs {
		if name := names.For(d, a.home, table); name != "" {
			out[disk.ProjectKey(d)] = name
		}
	}
	return out, nil
}

// diskRound — один проход: свободное место, по сроку или тревоге — обход записей и сигналы в журнал.
// Остановка демона посреди обхода — проход бросается без записи: неполный замер дал бы ложные сигналы и следы.
func (a *app) diskRound(ctx context.Context, cfg *config.Config) error {
	now := time.Now()
	entries, entriesErr := cfg.Disk.Entries()
	if entriesErr != nil {
		a.warn("disk", "записи", "err", entriesErr)
	}
	mountList, err := mounts.Read("/proc/self/mountinfo")
	if err != nil {
		return err
	}
	measurements := collectDiskMeasurements(a.home, entries, mountList)
	for _, failure := range measurements.FreeFailures {
		a.warn("disk", "свободное место на "+failure.Name, "err", failure.Err)
	}
	statePath := filepath.Join(a.dir("disk"), "state.json")
	st, err := a.diskRoundState(statePath, cfg, now, measurements.FreeByDisk)
	if err != nil {
		return err
	}
	a.diskFilesystemSignals(cfg, st, now, measurements)
	owners, err := a.diskOwners(cfg)
	if err != nil { // холодный старт с битой таблицей имён: обход ждёт, состояние не тронуто — следующий проход повторит
		return err
	}
	// Пауза обхода на занятой машине — internal/yield (общая с замером слежения).
	yielder := a.pressureYielder("disk", func(err error) { a.warn("disk", "замер машины для паузы обхода", "err", err) }, cfg.Lead, cfg.SendAuth)
	walkReason := st.WalkDueDisks(&cfg.Disk, now, measurements.FreeByDisk)
	var yieldErr error
	measure := func(entries []string) map[string]disk.Usage {
		usage, err := a.measureDiskEntries(ctx, cfg, entries, walkReason, now, yielder)
		if err != nil && yieldErr == nil {
			yieldErr = err
		}
		return usage
	}
	recs, usage, err := st.PassDisks(&cfg.Disk, now, measurements.FreeByDisk, measurements.DiskByPath, func() ([]string, error) { return entries, entriesErr }, measure, owners.Of)
	if stopped, stopErr := a.diskRoundStopped(ctx, statePath, yieldErr); stopped {
		return stopErr
	}
	if err != nil { // список записей неполон: сигналы по прочитанным всё равно пишем
		a.warn("disk", "записи", "err", err)
	}
	for path, u := range usage {
		if u.Unread > 0 {
			a.log.Debug("aguard disk: не прочиталось", "path", path, "unread", u.Unread, "err", u.Err)
		}
	}
	var walk *disk.TraceWalk
	if usage != nil { // был обход: следы по свежим замерам
		var traceRecs []disk.Record
		traceRecs, walk = a.diskTraces(ctx, cfg, st, owners, now, measurements.FreeByDisk, measurements.DiskByPath, usage, err == nil)
		recs = append(recs, traceRecs...)
	}
	journal := a.diskLogRecords(recs)
	if err := a.diskRoute(ctx, &cfg.Disk, st, recs, now, walk); err != nil {
		a.warn("disk", "маршрут находок", "err", err)
	}
	store := disk.NewStore(a.dir("disk"))
	// Принятый риск: журнал пишется до state.json, поэтому сбой сохранения state может повторить строку trace.
	// Обратный порядок теряет её при сбое между state.json и журналом; атомарной общей записи этих файлов нет.
	if err := store.Append(journal); err != nil {
		return err
	}
	if usage != nil {
		if err := a.saveDiskState(st.SaveWalk, statePath, statePath, &a.diskStateMtimes.state); err != nil {
			return err
		}
		a.diskWalkLoaded = true
		if err == nil {
			a.resourceWalk(owners, usage)
		}
	}
	if err := a.saveDiskFrequentState(st, statePath); err != nil {
		return err
	}
	return store.Rotate(now, cfg.Disk.Keep.D())
}

func (a *app) diskRoundStopped(ctx context.Context, statePath string, yieldErr error) (bool, error) {
	if ctx.Err() != nil {
		// Pass обновляет состояние до окончания обхода; остановка демона должна отбросить эти частичные изменения.
		return true, a.restoreDiskRoundState(statePath)
	}
	if yieldErr != nil {
		if err := a.restoreDiskRoundState(statePath); err != nil {
			return true, err
		}
		return true, fmt.Errorf("уступка disk: %w", yieldErr)
	}
	return false, nil
}

type diskFreeFailure struct {
	Name string
	Err  error
}

type diskMeasurements struct {
	Filesystems  []disk.Filesystem
	FreeByDisk   map[string]int64
	DiskByPath   map[string]string
	NameByDev    map[uint64]string
	FreeFailures []diskFreeFailure
}

// collectDiskMeasurements находит реальные ФС записей и один раз назначает системному диску имя /home.
func collectDiskMeasurements(home string, entries []string, list []mounts.Mount) diskMeasurements {
	result := diskMeasurements{Filesystems: disk.Filesystems(list, entries), FreeByDisk: map[string]int64{}, DiskByPath: map[string]string{}, NameByDev: map[uint64]string{}}
	homeMount, haveHome := mounts.Holding(list, home)
	if haveHome {
		found := false
		for _, filesystem := range result.Filesystems {
			if filesystem.Mount.Dev == homeMount.Dev {
				found = true
				break
			}
		}
		if !found {
			result.Filesystems = append(result.Filesystems, disk.Filesystem{Mount: homeMount})
		}
	}
	if len(result.Filesystems) == 0 {
		if !haveHome {
			result.Filesystems = append(result.Filesystems, disk.Filesystem{Mount: mounts.Mount{Point: home}})
		}
		for _, path := range entries {
			result.DiskByPath[path] = "/home"
		}
	}
	for _, filesystem := range result.Filesystems {
		name := filesystem.Mount.Point
		if haveHome && filesystem.Mount.Dev == homeMount.Dev {
			name = "/home"
		} else if !haveHome && filesystem.Mount.Point == home {
			name = "/home"
		}
		result.NameByDev[filesystem.Mount.Dev] = name
		if available, err := disk.Free(filesystem.Mount.Point); err == nil {
			result.FreeByDisk[name] = available
		} else {
			result.FreeFailures = append(result.FreeFailures, diskFreeFailure{Name: name, Err: err})
		}
		for _, path := range filesystem.Entries {
			result.DiskByPath[path] = name
		}
	}
	for _, path := range entries {
		if result.DiskByPath[path] == "" {
			result.DiskByPath[path] = "/home"
		}
	}
	return result
}

func diskForPath(path string, diskByPath map[string]string) (string, error) {
	path = filepath.Clean(path)
	name, longest, bestEntry := "/home", -1, ""
	for entry, diskName := range diskByPath {
		entry = filepath.Clean(entry)
		rel, err := filepath.Rel(entry, path)
		if err != nil {
			return "", fmt.Errorf("путь %s относительно %s: %w", path, entry, err)
		}
		if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			continue
		}
		if len(entry) > longest || len(entry) == longest && (entry < bestEntry || entry == bestEntry && diskName < name) {
			name, longest, bestEntry = diskName, len(entry), entry
		}
	}
	return name, nil
}

// diskLogRecords writes user visible lines and returns records for the journal.
func (a *app) diskLogRecords(recs []disk.Record) []disk.Record {
	journal := make([]disk.Record, 0, len(recs))
	for i := range recs {
		if recs[i].SkipLog {
			continue
		}
		a.log.Info("aguard disk: " + recs[i].Line(a.home))
		journal = append(journal, recs[i])
	}
	return journal
}

func (a *app) measureDiskEntries(ctx context.Context, cfg *config.Config, entries []string, reason disk.WalkReason, started time.Time, yielder *yield.Yielder) (map[string]disk.Usage, error) {
	return a.measureDiskEntriesWith(ctx, entries, reason, started, yielder.Wait, cfg.Disk.MeasureAll, func() (time.Duration, int) {
		return yielder.Paused, yielder.Pauses
	})
}

func (a *app) measureDiskEntriesWith(ctx context.Context, entries []string, reason disk.WalkReason, started time.Time,
	wait func(context.Context) (bool, error), measure func(context.Context, []string, func()) map[string]disk.Usage,
	stats func() (time.Duration, int)) (map[string]disk.Usage, error) {
	readBefore, readErr := iowatch.SelfReadBytes(procRoot)
	walkCtx, cancelWalk := context.WithCancel(ctx)
	defer cancelWalk()
	var yieldErr error
	usage := measure(walkCtx, entries, func() {
		if _, err := wait(walkCtx); err != nil {
			if yieldErr == nil {
				yieldErr = err
			}
			cancelWalk()
		}
	})
	var files, fiemaps int64
	for _, u := range usage {
		files += u.Files
		fiemaps += u.Fiemaps
	}
	paused, pauses := stats()
	attrs := []any{"reason", string(reason), "entries", len(entries), "files", files, "fiemaps", fiemaps,
		"took", time.Since(started).Round(time.Second).String(), "paused", paused.String(), "pauses", pauses,
		"interrupted", ctx.Err() != nil}
	readAfter, err := iowatch.SelfReadBytes(procRoot)
	if readErr = errors.Join(readErr, err); readErr != nil {
		a.warn("disk", "чтение диска за обход", "err", readErr)
	} else {
		attrs = append(attrs, "read_mb", (readAfter-readBefore)/1_000_000)
	}
	a.log.Info("aguard disk: обход", attrs...)
	return usage, yieldErr
}

func (a *app) restoreDiskRoundState(statePath string) error {
	restored, err := disk.Load(statePath)
	if err != nil {
		return err
	}
	a.diskState, a.diskWalkLoaded = restored, true
	return a.refreshDiskStateMtimes(statePath)
}

// saveDiskFrequentState сохраняет отметки прохода, сливая более новые чужие told/letters.
// Flock нужен только на короткий участок чтение/слияние/rename, не на обход записей.
func (a *app) saveDiskFrequentState(st *disk.State, statePath string) (retErr error) {
	roundPath := disk.RoundStatePath(statePath)
	if err := os.MkdirAll(filepath.Dir(roundPath), 0o700); err != nil {
		return fmt.Errorf("состояние disk: %w", err)
	}
	lock, err := os.OpenFile(roundPath+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return fmt.Errorf("состояние disk: lock: %w", err)
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		if closeErr := lock.Close(); closeErr != nil {
			return errors.Join(fmt.Errorf("состояние disk: lock: %w", err), closeErr)
		}
		return fmt.Errorf("состояние disk: lock: %w", err)
	}
	defer func() {
		retErr = errors.Join(retErr, syscall.Flock(int(lock.Fd()), syscall.LOCK_UN), lock.Close())
	}()

	mtime, err := diskMtime(roundPath)
	if err != nil {
		return err
	}
	if mtime != a.diskStateMtimes.round {
		foreign, _, err := disk.LoadRound(statePath)
		if err != nil {
			return err
		}
		mergeDiskTold(st, foreign)
	}
	if err := st.SaveFrequent(statePath); err != nil {
		return err
	}
	mtime, err = diskMtime(roundPath)
	if err != nil {
		return err
	}
	a.diskStateMtimes.round = mtime
	return nil
}

func mergeDiskTold(own, foreign *disk.State) {
	if own.Told == nil {
		own.Told = make(map[string]time.Time)
	}
	for key, at := range foreign.Told {
		if own.Told[key].Before(at) {
			own.Told[key] = at
		}
	}
	if own.Letters == nil {
		own.Letters = make(map[string]disk.FastTold)
	}
	for key, letter := range foreign.Letters {
		if own.Letters[key].At.Before(letter.At) {
			own.Letters[key] = letter
		}
	}
}

// refreshDiskStateMtimes принимает отметки файлов после их загрузки или восстановления.
func (a *app) refreshDiskStateMtimes(path string) error {
	mtimes, err := readDiskStateMtimes(path)
	if err != nil {
		return err
	}
	a.diskStateMtimes = mtimes
	return nil
}

// saveDiskState записывает файл и сразу принимает его новую отметку.
func (a *app) saveDiskState(save func(string) error, savePath, mtimePath string, stamp *diskFileMtime) error {
	if err := save(savePath); err != nil {
		return err
	}
	mtime, err := diskMtime(mtimePath)
	if err != nil {
		return err
	}
	*stamp = mtime
	return nil
}

// diskFilesystemSignals измеряет и предупреждает отдельно на каждой ФС, где лежит отслеживаемая запись.
func (a *app) diskFilesystemSignals(cfg *config.Config, st *disk.State, now time.Time, measurements diskMeasurements) {
	for _, filesystem := range measurements.Filesystems {
		name := measurements.NameByDev[filesystem.Mount.Dev]
		free, ok := measurements.FreeByDisk[name]
		if !ok {
			continue // эта ФС недоступна — сигналы остальных продолжаются
		}
		key := filesystemStatePrefix(name)
		freePath, forecastPath := key+"-free.json", key+"-forecast.json"
		if name == "/home" {
			freePath, forecastPath = "free.json", "forecast.json"
		}
		if cfg.Disk.FreeMode != disk.FreeOff {
			if err := a.diskFree(&cfg.Disk, st, now, free, name, freePath, name == "/home", filesystem.Entries); err != nil {
				a.warn("disk", "сигнал о свободном месте на "+name, "err", err)
			}
		}
		if err := a.diskForecast(&cfg.Disk, now, free, name, forecastPath, filesystem.Entries); err != nil {
			a.warn("disk", "прогноз запаса на "+name, "err", err)
		}
	}
}

func filesystemStatePrefix(name string) string {
	return "fs-" + strings.Trim(strings.ReplaceAll(filepath.Clean(name), string(filepath.Separator), "-"), "-")
}

func (a *app) diskRoundState(path string, cfg *config.Config, now time.Time, freeByDisk map[string]int64) (*disk.State, error) {
	if a.diskState != nil {
		mtimes, err := readDiskStateMtimes(path)
		if err != nil {
			return nil, err
		}
		if mtimes != a.diskStateMtimes {
			a.diskState, a.diskWalkLoaded = nil, false
		}
	}
	if a.diskState == nil {
		// Снимать baseline до чтения: загрузчик может вернуть старое содержимое, а внешний
		// писатель успеть заменить round.json до возврата из LoadRound.
		loadedMtimes, err := readDiskStateMtimes(path)
		if err != nil {
			return nil, err
		}
		loadRound := a.diskLoadRound
		if loadRound == nil {
			loadRound = disk.LoadRound
		}
		st, loaded, err := loadRound(path)
		if err != nil {
			return nil, err
		}
		a.diskState, a.diskWalkLoaded = st, loaded
		a.diskStateMtimes = loadedMtimes
	}
	st := a.diskState
	needsSizes := false
	if cfg.Disk.FreeMode != disk.FreeOff {
		for _, available := range freeByDisk {
			if available < int64(cfg.Disk.FreeMin) {
				needsSizes = true
				break
			}
		}
	}
	if !a.diskWalkLoaded && (needsSizes || st.WalkDueDisks(&cfg.Disk, now, freeByDisk) != "") {
		loadedMtimes, err := readDiskStateMtimes(path)
		if err != nil {
			return nil, err
		}
		loaded, err := disk.Load(path)
		if err != nil {
			return nil, err
		}
		a.diskState, a.diskWalkLoaded = loaded, true
		a.diskStateMtimes = loadedMtimes
		st = loaded
	}
	return st, nil
}

// diskRetro — какие записи выросли бы на grow за день, по ctime файлов, что лежат сейчас (удалённое не видно).
func (a *app) diskRetro(ctx context.Context, cfg *config.Config, days int) error {
	entries, err := cfg.Disk.Entries()
	if err != nil {
		a.warn("disk", "записи", "err", err)
	}
	owners, err := a.diskOwners(cfg)
	if err != nil {
		return err
	}
	y, m, d := time.Now().AddDate(0, 0, -days).Date()
	from := time.Date(y, m, d, 0, 0, 0, 0, time.Local)
	var b strings.Builder
	for _, e := range entries {
		byDay, err := disk.ByDay(ctx, e, !cfg.Disk.IsLasting(e), int64(cfg.Disk.FiemapMin))
		if err != nil { // нечитаемое в записи: прикидка по прочитанному
			a.warn("disk", "retro: не прочиталось "+e, "err", err)
		}
		for day, u := range byDay {
			if !day.Before(from) && u.Bytes >= int64(cfg.Disk.Grow) {
				owner, why := owners.Of(e)
				fmt.Fprintf(&b, "%s\t%s\t%s (%s)\t%s\n", day.Format(time.DateOnly), disk.FormatBytes(u.Bytes, u.EncodedBytes), owner, why, e)
			}
		}
	}
	lines := strings.SplitAfter(b.String(), "\n")
	slices.Sort(lines)
	if _, err := io.WriteString(a.out, strings.Join(lines, "")); err != nil {
		return fmt.Errorf("вывод: %w", err)
	}
	return nil
}

// diskDry — замер всех записей сейчас: размер, файлы, последнее изменение, хозяин.
func (a *app) diskDry(ctx context.Context, cfg *config.Config) error {
	entries, err := cfg.Disk.Entries()
	if err != nil {
		a.warn("disk", "записи", "err", err)
	}
	owners, err := a.diskOwners(cfg)
	if err != nil {
		return err
	}
	usage := cfg.Disk.MeasureAll(ctx, entries, nil)
	enc := json.NewEncoder(a.out)
	for _, e := range entries {
		u := usage[e]
		owner, why := owners.Of(e)
		row := struct {
			Path         string    `json:"path"`
			Size         string    `json:"size"`
			Bytes        int64     `json:"bytes"`
			EncodedBytes int64     `json:"encoded_bytes,omitempty"`
			Blocks       string    `json:"du"`
			Files        int64     `json:"files"`
			Changed      time.Time `json:"changed"`
			Unread       int       `json:"unread,omitempty"`
			Err          string    `json:"err,omitempty"`
			Owner        string    `json:"owner"`
			Why          string    `json:"why"`
		}{Path: e, Size: disk.FormatBytes(u.Bytes, u.EncodedBytes), Bytes: u.Bytes, EncodedBytes: u.EncodedBytes,
			Blocks: policy.HumanBytes(u.Blocks), Files: u.Files, Changed: u.Changed, Unread: u.Unread,
			Err: errText(u.Err), Owner: owner, Why: why}
		if err := enc.Encode(&row); err != nil {
			return fmt.Errorf("вывод: %w", err)
		}
	}
	return nil
}

// errText — текст ошибки или пусто.
func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// graftTimeout — сухой прогон graft worktree clean по одному репозиторию.
const graftTimeout = 2 * time.Minute

// diskFacts — что известно о записях помимо замера: живые сессии, имена сессий по транскриптам (waits), создатели
// по снимку слежения track-home, вердикты graft о worktree, время создания по statx.
func (a *app) diskFacts(ctx context.Context, cfg *config.Config, owners *disk.Owners, list []string) *disk.Facts {
	f := &disk.Facts{Live: map[string]bool{}, Names: map[string]string{}, Created: map[string]disk.Creator{},
		Verdicts: map[string]disk.Verdict{}, Unjudged: map[string]bool{}}
	for _, s := range owners.Live {
		f.Live[s.ID] = true
	}
	if st, err := waits.LoadState(filepath.Join(a.dir("waits"), "offsets.json")); err != nil {
		a.warn("disk", "имена сессий (waits)", "err", err)
	} else {
		for rel, file := range st.Files {
			if id := disk.SessionID(rel); id != "" && file.Name != "" {
				f.Names[id] = file.Name
			}
		}
	}
	a.diskCreators(cfg, f)
	repos, err := disk.WorktreeRepos(list)
	if err != nil { // часть worktree не прочиталась: вердикты по остальным
		a.warn("disk", "репозитории worktree", "err", err)
		f.Partial = true
	}
	for _, repo := range slices.Sorted(maps.Keys(repos)) {
		cmdCtx, cancel := context.WithTimeout(ctx, graftTimeout)
		cmd := exec.CommandContext(cmdCtx, "graft", "worktree", "clean")
		cmd.WaitDelay = queueExternalKillWait
		cmd.Dir = repo
		out, err := cmd.Output()
		cancel()
		disk.ParseVerdicts(out, f.Verdicts)
		if err == nil {
			for _, p := range repos[repo] { // ответ без строки о worktree: вердикт неизвестен, не «не след»
				if _, ok := f.Verdicts[p]; !ok {
					f.Unjudged[p] = true
				}
			}
			continue
		}
		// graft не судит репозиторий (нет remote): его worktree — следы, только если давно не менялись
		why := err.Error()
		if ee, ok := errors.AsType[*exec.ExitError](err); ok && len(ee.Stderr) > 0 {
			why = lastLine(ee.Stderr)
		}
		a.log.Info("aguard disk: graft worktree clean", "repo", repo, "err", why)
		for _, p := range repos[repo] {
			if _, ok := f.Verdicts[p]; !ok {
				f.Verdicts[p] = disk.Verdict{Word: disk.NoVerdict, Reason: why}
			}
		}
	}
	f.Born = func(path string) time.Time {
		t, err := disk.Btime(path)
		if err != nil { // запись исчезла после обхода: время создания неизвестно
			a.log.Debug("aguard disk: время создания", "err", err)
			return time.Time{}
		}
		return t
	}
	return f
}

// diskCreators — создатели записей по самому свежему снимку слежения track-home; снимка нет — создатели неизвестны.
func (a *app) diskCreators(cfg *config.Config, f *disk.Facts) {
	var best *record.State
	for _, path := range cfg.Disk.Track {
		s := track.Snapshot(filepath.Dir(path))
		if s != nil && !s.Updated.IsZero() && (best == nil || s.Updated.After(best.Updated)) {
			best = s
		}
	}
	// Decode disk copies only when no live in-process snapshot exists.
	if best == nil {
		for _, path := range cfg.Disk.Track {
			s, err := record.ReadState(path)
			if err != nil {
				a.warn("disk", "снимок слежения "+path, "err", err)
				continue
			}
			if best == nil || s.Updated.After(best.Updated) {
				best = s
			}
		}
	}
	if best == nil {
		return
	}
	for i := range best.Entries {
		e := &best.Entries[i]
		cr := disk.Creator{Born: e.Born}
		if o := e.Owner; o != nil {
			cr.Command = o.Proc.Args
			if o.Session != nil {
				cr.Session = o.Session.Name
			}
		}
		f.Created[e.Path] = cr
	}
}

// diskTraces — следы среди замеренных записей, записи журнала о них и знание обхода для сверки тикетных следов;
// listed — список записей прочитан целиком, иначе знания нет (nil): исчезнувшее и непрочитанное не различить.
func (a *app) diskTraces(ctx context.Context, cfg *config.Config, st *disk.State, owners *disk.Owners, now time.Time, freeByDisk map[string]int64,
	diskByPath map[string]string, usage map[string]disk.Usage, listed bool) ([]disk.Record, *disk.TraceWalk) {
	list := slices.Sorted(maps.Keys(usage))
	facts := a.diskFacts(ctx, cfg, owners, list)
	traces := cfg.Disk.FindTraces(now, list, usage, facts, owners.Of)
	tickets, err := disk.LoadTickets(filepath.Join(a.dir("disk"), "tickets.json"))
	if err != nil {
		a.warn("disk", "состояние тикетов следов", "err", err)
		tickets = &disk.TicketState{}
	}
	exists := func(path string) bool {
		_, err := os.Lstat(path)
		return !errors.Is(err, fs.ErrNotExist)
	}
	recs := st.AccountWithTickets(&cfg.Disk, now, traces, freeByDisk["/home"], a.home, exists, owners.AdminOf,
		tickets.TraceTicketSent, disk.UnknownTo(listed, usage, facts))
	valid := recs[:0]
	for i := range recs {
		rec := recs[i]
		name, err := diskForPath(rec.Path, diskByPath)
		if err != nil {
			a.warn("disk", "определение ФС следа", "path", rec.Path, "err", err)
			continue
		}
		free, ok := freeByDisk[name]
		if !ok {
			continue
		}
		rec.Disk, rec.Free = name, free
		valid = append(valid, rec)
	}
	if !listed {
		return valid, nil
	}
	return valid, disk.KnownTraces(st.Traces, usage, facts)
}

// diskTracesNow — следы на диске сейчас: обход всех записей, находки по классам, с -all — каждый след; ничего не пишет.
func (a *app) diskTracesNow(ctx context.Context, cfg *config.Config, all bool) error {
	now := time.Now()
	entries, err := cfg.Disk.Entries()
	if err != nil {
		a.warn("disk", "записи", "err", err)
	}
	free, err := disk.Free(a.home)
	if err != nil {
		return err
	}
	owners, err := a.diskOwners(cfg)
	if err != nil {
		return err
	}
	usage := cfg.Disk.MeasureAll(ctx, entries, nil)
	traces := cfg.Disk.FindTraces(now, entries, usage, a.diskFacts(ctx, cfg, owners, entries), owners.Of)
	var b strings.Builder
	findings := cfg.Disk.Findings(now, traces)
	for i := range findings {
		g := &findings[i]
		fmt.Fprintf(&b, "%s → %s (%s)", g.Text(a.home), g.Owner, g.Why)
		if admin := owners.AdminOf(g.Owner); admin != "" {
			fmt.Fprintf(&b, " через %s", admin)
		}
		b.WriteByte('\n')
	}
	if all {
		for _, tc := range cfg.Disk.Traces {
			if !tc.Reference {
				continue
			}
			b.WriteString(tc.ReferenceLine(a.home))
			b.WriteByte('\n')
		}
		sort.Slice(traces, func(i, j int) bool { return traces[i].Bytes > traces[j].Bytes })
		for i := range traces {
			t := &traces[i]
			r := disk.Record{Kind: disk.KindTrace, At: now, Free: free, Path: t.Path, Bytes: t.Bytes, EncodedBytes: t.EncodedBytes,
				Since: t.Born, Owner: t.Owner,
				Why: t.Why, Admin: owners.AdminOf(t.Owner), Trace: t}
			b.WriteString(r.Line(a.home))
			b.WriteByte('\n')
		}
	}
	if _, err := io.WriteString(a.out, b.String()); err != nil {
		return fmt.Errorf("вывод: %w", err)
	}
	return nil
}

// lastLine — последняя непустая строка вывода.
func lastLine(b []byte) string {
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	return lines[len(lines)-1]
}

// diskFree — сигнал «свободно меньше free_min» с отметкой отдельно для файловой системы.
func (a *app) diskFree(cfg *disk.Config, st *disk.State, now time.Time, free int64, name, stateName string, existing bool, entries []string) error {
	path := filepath.Join(a.dir("disk"), stateName)
	told, err := disk.LoadFreeTold(path)
	if err != nil {
		return err
	}
	if !existing {
		if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
			return told.Save(path)
		} else if err != nil {
			return err
		}
	}
	if told.Due(cfg, now, free) {
		messageState := st
		if len(entries) > 0 {
			allowed := make(map[string]bool, len(entries))
			for _, entry := range entries {
				allowed[filepath.Clean(entry)] = true
			}
			messageState = &disk.State{Sizes: map[string][]disk.Point{}}
			for sizePath, points := range st.Sizes {
				if allowed[filepath.Clean(sizePath)] {
					messageState.Sizes[sizePath] = points
				}
			}
		}
		msg := messageState.LowFreeMessage(cfg, free, a.home, name)
		told.Mark(now, a.diskFreeLetter(cfg, cfg.FreeMode == disk.FreeAlert, "free", "disk.low_free", msg, free))
	}
	return told.Save(path)
}

// diskLowFree — письмо «свободно меньше free_min» сессии to; в log — только журнал «написал бы». Ошибка — письмо не ушло.
func (a *app) diskLowFree(cfg *disk.Config, to, msg string, free int64) error {
	return a.diskSend(cfg, cfg.FreeMode == disk.FreeAlert, to, "free", "disk.low_free", msg, free, true)
}

// diskSend — письмо disk сессии to (kind — free, fast, forecast: учёт <kind>_sent и т. п.); не alert — только журнал
// «написал бы». Ошибка — письмо не ушло; тишина — errQuiet без учёта (его ведёт вызывающий).
func (a *app) diskSend(cfg *disk.Config, alert bool, to, kind string, guideKind guide.Kind, msg string, free int64, warnRegistryErr bool) error {
	gb := free >> 30
	if !alert {
		a.log.Info("aguard disk: написал бы", "session", to, "kind", kind, "msg", msg)
		a.note("disk", kind+"_would_send", "", to, gb, "GiB")
		return nil
	}
	alive, err := a.reg.Alive()
	if err != nil && warnRegistryErr {
		a.warn("disk", "реестр сессий", "err", err)
	}
	if err := a.sendAlive(alive, to, cfg.SendAuth, guideKind, msg); err != nil {
		if errors.Is(err, errQuiet) {
			return err
		}
		a.note("disk", kind+"_send_failed", "", to, gb, "GiB")
		return err
	}
	a.log.Info("aguard disk: написал", "session", to, "kind", kind, "msg", msg)
	a.note("disk", kind+"_sent", "", to, gb, "GiB")
	return nil
}

// diskFreeTest — проверка сигнала о свободном месте на пороге min: текст по нынешнему состоянию и, с to, письмо этой
// сессии тем же путём (состояние наблюдателя не меняется).
func (a *app) diskFreeTest(cfg *disk.Config, minFree, to string) error {
	if minFree != "" {
		n, err := policy.ParseSize(minFree)
		if err != nil {
			return fmt.Errorf("-min: %w", err)
		}
		cfg.FreeMin = policy.Size(n)
	}
	free, err := disk.Free(a.home)
	if err != nil {
		return err
	}
	st, err := disk.Load(filepath.Join(a.dir("disk"), "state.json"))
	if err != nil {
		return err
	}
	if !(disk.FreeTold{}).Due(cfg, time.Now(), free) {
		fmt.Fprintf(a.out, "свободно %s не меньше порога %s — письма не было бы\n", policy.HumanBytes(free), policy.HumanBytes(int64(cfg.FreeMin)))
		return nil
	}
	recipient, offline := a.diskFreeRecipient(cfg)
	if to != "" {
		recipient, offline = to, ""
	}
	if offline != "" {
		fmt.Fprintf(a.out, "кому: %s (%s не в сети)\n", recipient, offline)
	} else {
		fmt.Fprintf(a.out, "кому: %s\n", recipient)
	}
	msg := st.LowFreeMessage(cfg, free, a.home, "/home")
	fmt.Fprintln(a.out, msg)
	if to == "" {
		return nil
	}
	cfg.FreeMode = disk.FreeAlert
	return a.diskLowFree(cfg, recipient, msg, free)
}
