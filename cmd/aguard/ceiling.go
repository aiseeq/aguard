package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/aiseeq/aguard/internal/activity"
	"github.com/aiseeq/aguard/internal/ceiling"
	"github.com/aiseeq/aguard/internal/config"
	"github.com/aiseeq/aguard/internal/meminfo"
	"github.com/aiseeq/aguard/internal/noatime"
	"github.com/aiseeq/akit/v2/pause"
	"github.com/aiseeq/akit/v2/proc"
	"github.com/aiseeq/akit/v2/session"
	"golang.org/x/sys/unix"
)

type ceilingState = ceiling.State

var oomTaskMemcgRE = regexp.MustCompile(`task_memcg=([^ ,]+)`)
var oomHeaderPIDRE = regexp.MustCompile(`(?:^|,)pid=([0-9]+)(?:,|$)`)
var oomVictimRE = regexp.MustCompile(`Killed process ([0-9]+) \(([^)]+)\).*anon-rss:\s*([0-9]+)kB`)
var ceilingReadDir = noatime.ReadDir
var ceilingOpenEvents = os.Open
var ceilingReadEventValues = readCeilingValuesFrom
var ceilingReadStat = readCeilingValues
var ceilingNow = time.Now
var ceilingPoll = unix.Poll

const ceilingStatRefreshDelta = int64(1 << 20)
const ceilingStatRefreshInterval = 5 * time.Second

// ceilingFarDivisor — занято не больше memory.max/2: сессия далеко от потолка. При потолке 10,5 ГиБ остаётся не меньше
// 5,25 ГиБ; за ceilingFarPause их проходит только запись быстрее 5,1 ГиБ/с, самый быстрый рост shmem 22.12 — 168 МиБ/с.
const ceilingFarDivisor = 2

// ceilingFarPause — пауза цикла, когда все сессии далеко от потолка; max и OOM в memory.events будят раньше.
const ceilingFarPause = time.Second

// ceilingDefaultPause — пауза, когда настройки нет или она не прочиталась.
const ceilingDefaultPause = 200 * time.Millisecond

// ceilingStatNearMax — current ближе этого к memory.max: кеш memory.stat не берётся (квант потолка, ceiling.Target).
// Замер 28.11 в scope с MemoryMax=300M: shmem +150 МиБ, current гулял в пределах 1,2 МиБ — file-кеш уступал место.
const ceilingStatNearMax = int64(64 << 20)

type ceilingStatCacheEntry struct {
	values  map[string]int64
	current int64
	readAt  time.Time
}

type ceilingStateCacheEntry struct {
	state   ceiling.State
	modTime time.Time
	size    int64
}

type oomVictim struct {
	PID  int
	Name string
	RSS  int64
}

type ceilingOpError struct {
	kind string
	err  error
}

func (e *ceilingOpError) Error() string { return e.err.Error() }
func (e *ceilingOpError) Unwrap() error { return e.err }

type ceilingSeedRetry struct {
	Attempts int
	Next     time.Time
}

type ceilingObserveResult struct {
	persisted bool
	err       error
}

const ceilingPIDRetention = 30 * time.Second

var errCeilingUnavailable = errors.New("потолка нет")

func parseCeilingOOMJSON(raw, unit string, after time.Time) ([]oomVictim, time.Time, error) {
	return parseCeilingOOMJSONForPIDs(raw, unit, after, nil)
}

func parseCeilingOOMJSONForPIDs(raw, unit string, after time.Time, pids map[int]bool) ([]oomVictim, time.Time, error) {
	var victims []oomVictim
	headers := map[int]bool{} // PID из заголовка oom-kill -> жертва этого scope
	var latest time.Time
	rows, err := parseJournalJSON(raw)
	if err != nil {
		return nil, latest, err
	}
	for _, row := range rows {
		at, err := journalTimestamp(row.Timestamp)
		if err != nil {
			return nil, latest, err
		}
		if strings.Contains(row.Message, "oom-kill:") {
			memcg := oomTaskMemcgRE.FindStringSubmatch(row.Message)
			header := oomHeaderPIDRE.FindStringSubmatch(row.Message)
			if memcg == nil || header == nil {
				continue
			}
			pid, err := strconv.Atoi(header[1])
			if err != nil {
				return nil, latest, fmt.Errorf("journal header pid: %w", err)
			}
			headers[pid] = strings.Contains(memcg[1]+"/", "/"+unit+"/") // вложенная cgroup scope — тоже его
			continue
		}
		m := oomVictimRE.FindStringSubmatch(row.Message)
		if m == nil {
			if strings.Contains(row.Message, "Killed process") {
				return nil, latest, fmt.Errorf("journal victim line malformed: %q", row.Message)
			}
			continue
		}
		pid, pidErr := strconv.Atoi(m[1])
		rss, rssErr := strconv.ParseInt(m[3], 10, 64)
		if pidErr != nil || rssErr != nil {
			return nil, latest, fmt.Errorf("journal victim fields: %w", errors.Join(pidErr, rssErr))
		}
		ours, known := headers[pid]
		delete(headers, pid) // PID могут выдать снова
		if !known {          // ядро прореживает заголовки, строку жертвы — нет
			ours = pids[pid]
		}
		if at.After(after) && ours {
			victims = append(victims, oomVictim{PID: pid, Name: m[2], RSS: rss * 1024})
			if at.After(latest) {
				latest = at
			}
		}
	}
	return victims, latest, nil
}

func (a *app) ceilingCmd(args []string) error {
	fl := flag.NewFlagSet("aguard memory ceiling", flag.ContinueOnError)
	fl.SetOutput(a.out)
	fl.Usage = func() {
		fmt.Fprintln(a.out, "Использование: aguard memory ceiling [размер] | --default")
		fmt.Fprintln(a.out, "  без размера — показать потолок своей сессии: unit, база, своп, MemoryMax и shmem сейчас")
		fmt.Fprintln(a.out, "  с размером (5G, 512M) — сменить базу потолка своей сессии; рост — сразу, снижение — наблюдатель, когда память опустится ниже цели")
		fmt.Fprintln(a.out, "  база действует до конца scope сессии: новый scope (запуск cl, подъём claude, /compact) снова берёт memory.max из конфига cl")
		fl.PrintDefaults()
	}
	defaultBase := fl.Bool("default", false, "показать базу потолка из конфига cl (~/.config/cl/config.json или $CL_CONFIG) в байтах")
	if err := fl.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return fmt.Errorf("разбор флагов memory ceiling: %w", err)
	}
	args = fl.Args()
	if *defaultBase {
		if len(args) != 0 {
			return fmt.Errorf("aguard memory ceiling --default не принимает размер")
		}
		return a.ceilingDefault()
	}
	if len(args) > 1 {
		return fmt.Errorf("aguard memory ceiling [размер]")
	}
	name, unit, root, statePath, st, err := a.ceilingCommandState()
	if errors.Is(err, errCeilingUnavailable) {
		fmt.Fprintln(a.out, "потолка нет")
		return nil
	}
	if err != nil {
		return err
	}
	if len(args) == 0 {
		return a.ceilingShow(unit, root, st)
	}
	return a.ceilingSet(name, unit, root, statePath, st, args[0])
}

func (a *app) ceilingDefault() error {
	path := ceiling.ClConfigPath(a.home)
	mem, err := ceiling.ReadMemoryConfig(path)
	if err != nil {
		return err
	}
	base, enabled, err := ceiling.ConfiguredBase(mem)
	if err != nil {
		return fmt.Errorf("конфиг cl %s: %w", path, err)
	}
	if !enabled {
		fmt.Fprintln(a.out, "потолка нет")
		return nil
	}
	fmt.Fprintln(a.out, base)
	return nil
}

func (a *app) ceilingCommandState() (string, string, string, string, ceiling.State, error) {
	cg, err := os.ReadFile(filepath.Join(a.ceilingProcRoot(), "self/cgroup"))
	if err != nil {
		a.log.Info("aguard memory ceiling: cgroup процесса недоступен", "err", err)
		return "", "", "", "", ceiling.State{}, errCeilingUnavailable
	}
	var cgroup string
	for line := range strings.SplitSeq(string(cg), "\n") {
		if after, ok := strings.CutPrefix(line, "0::"); ok {
			cgroup = after
		}
	}
	name, _, ok := proc.SessionScope(cgroup)
	if !ok {
		return "", "", "", "", ceiling.State{}, errCeilingUnavailable
	}
	unit := filepath.Base(cgroup)
	statePath := a.ceilingStatePath(unit)
	st, err := ceiling.Read(statePath)
	if errors.Is(err, os.ErrNotExist) {
		return "", "", "", "", ceiling.State{}, errCeilingUnavailable
	}
	if err != nil {
		return "", "", "", "", ceiling.State{}, err
	}
	root := filepath.Join(a.ceilingCgroupRoot(), strings.TrimPrefix(cgroup, "/"))
	max, err := ceiling.CurrentMax(root)
	if err != nil {
		return "", "", "", "", ceiling.State{}, err
	}
	if max == ceiling.Unlimited {
		return "", "", "", "", ceiling.State{}, errCeilingUnavailable
	}
	return name, unit, root, statePath, st, nil
}

func (a *app) ceilingShow(unit, root string, st ceiling.State) error {
	vals, err := readCeilingValues(filepath.Join(root, "memory.stat"))
	if err != nil {
		return err
	}
	max, err := ceiling.CurrentMax(root)
	if err != nil {
		return err
	}
	fmt.Fprintf(a.out, "unit %s, base %s, swap %s, MemoryMax %s, shmem %s\n", unit, formatBytes(st.Base), formatBytes(st.Swap), formatLimit(max), formatBytes(vals["shmem"]))
	return nil
}

func (a *app) ceilingSet(name, unit, root, statePath string, st ceiling.State, size string) error {
	newBase, err := ceiling.ParseConfiguredSize(size)
	if err != nil {
		return err
	}
	available, availableErr := availableMemory()
	if availableErr != nil {
		fmt.Fprintln(a.out, "подсказка: доступную память прочитать не удалось:", availableErr)
	} else if newBase > available {
		fmt.Fprintf(a.out, "подсказка: размер больше доступной памяти (%s)\n", formatBytes(available))
	}
	vals, err := readCeilingValues(filepath.Join(root, "memory.stat"))
	if err != nil {
		return err
	}
	current, err := ceiling.CurrentMax(root)
	if err != nil {
		return err
	}
	previous := st
	_, err = ceiling.Update(statePath, func(currentState *ceiling.State) error {
		currentState.Base, currentState.By, currentState.At = newBase, name, time.Now()
		return nil
	})
	if err != nil {
		return err
	}
	target := ceiling.Target(newBase, vals["shmem"])
	if target > current {
		if err := ceilingSetProperty(unit, target); err != nil {
			_, rollbackErr := ceiling.Update(statePath, func(currentState *ceiling.State) error {
				currentState.Base, currentState.By, currentState.At = previous.Base, previous.By, previous.At
				return nil
			})
			return errors.Join(err, rollbackErr)
		}
	} else if newBase < previous.Base {
		fmt.Fprintln(a.out, "снижение выполнит наблюдатель, когда memory.current − file + shmem станет ниже цели")
	}
	return nil
}

func (a *app) ceilingProcRoot() string {
	if a.procDir != "" {
		return a.procDir
	}
	return procRoot
}
func (a *app) ceilingCgroupRoot() string {
	if a.cgroupDir != "" {
		return a.cgroupDir
	}
	return "/sys/fs/cgroup"
}
func (a *app) ceilingStatePath(unit string) string { return ceiling.StatePath(a.home, unit) }

func formatBytes(n int64) string {
	const mib = int64(1 << 20)
	const gib = int64(1 << 30)
	if n >= gib {
		return fmt.Sprintf("%.2f ГиБ", float64(n)/float64(gib))
	}
	return fmt.Sprintf("%.0f МиБ", float64(n)/float64(mib))
}
func formatLimit(n int64) string {
	if n == ceiling.Unlimited {
		return "max"
	}
	return formatBytes(n)
}
func availableMemory() (int64, error) {
	values, err := meminfo.Read("MemAvailable:")
	if err != nil {
		return 0, err
	}
	return values["MemAvailable:"], nil
}

func readCeilingValues(path string) (map[string]int64, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	return parseCeilingValues(path, string(b))
}

func readCeilingValuesFrom(path string, reader io.Reader) (map[string]int64, error) {
	b, err := io.ReadAll(reader)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	return parseCeilingValues(path, string(b))
}

func parseCeilingValues(path, raw string) (map[string]int64, error) {
	v, err := ceiling.Values(raw)
	if err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	return v, nil
}

// setCeiling finishes an already-issued systemd property update during shutdown; WaitDelay bounds inherited pipes.
func setCeiling(unit string, n int64) error {
	cmd := exec.Command("systemctl", "--user", "set-property", "--runtime", unit, "MemoryMax="+strconv.FormatInt(n, 10))
	cmd.WaitDelay = queueExternalKillWait
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("systemctl set-property: %w: %s", err, out)
	}
	return nil
}

var ceilingSetProperty = setCeiling

func (a *app) ceilingLoop(ctx context.Context) {
	const configEvery = 10 * time.Second
	cfgNext, nextNote := time.Time{}, time.Time{}
	cfgValid := false
	var cfg config.Config
	for ctx.Err() == nil {
		now := time.Now()
		if cfgNext.IsZero() || !now.Before(cfgNext) {
			loaded, err := a.config()
			cfgNext = now.Add(configEvery)
			if err != nil {
				cfgValid = false
				a.log.Error("aguard ceiling: конфиг", "err", err)
				a.note("ceiling", activity.KindConfigSkipped, "", "", 0, "")
			} else {
				cfg = loaded
				cfgValid = true
			}
		}
		pause := ceilingDefaultPause
		if cfgValid {
			pause = cfg.Ceiling.Interval.D()
			if pause <= 0 {
				pause = ceilingDefaultPause
			}
		}
		var due bool
		due, nextNote = ceilingPassNext(now, nextNote)
		if cfgValid {
			_ = a.ceilingIteration(ctx, ctx, cfg.Memory.Slice, pause, func() { //nolint:ignored-error // Ошибка обработана внутри ceilingIteration.
				if due {
					a.note("ceiling", activity.KindPass, "", "", 0, "")
				}
			})
		} else {
			if due {
				a.note("ceiling", activity.KindPass, "", "", 0, "")
			}
			waitCeilingContext(ctx, pause)
		}
		if ctx.Err() != nil {
			return
		}
	}
}

// ceilingIteration — проход и сон до следующего: interval — пауза, когда хоть одной сессии нужен быстрый цикл.
func (a *app) ceilingIteration(waitCtx, roundCtx context.Context, slice string, interval time.Duration, afterRound func()) error {
	watches, near, err := a.ceilingRoundWithWatches(roundCtx, slice)
	if afterRound != nil {
		afterRound()
	}
	if err != nil && !errors.Is(err, context.Canceled) {
		a.log.Error("aguard ceiling: проход", "err", err)
		a.note("ceiling", activity.KindPassFailed, "", "", 0, "")
	}
	a.waitCeiling(waitCtx, ceilingPause(interval, near || err != nil), watches)
	return err
}

// ceilingPause — сон цикла: interval или, если всем далеко до потолка, не меньше ceilingFarPause; 0 — без сна.
func ceilingPause(interval time.Duration, near bool) time.Duration {
	if near || interval <= 0 {
		return interval
	}
	return max(interval, ceilingFarPause)
}

// ceilingNear — сессии нужен быстрый цикл: занято больше половины потолка, письмо об OOM ждёт жертв или не отправлено.
func (a *app) ceilingNear(st *ceiling.State, current, maxNow int64) bool {
	// Отметка в памяти нужна, когда письмо ушло, а запись состояния сорвалась: на диске ожидание остаётся навсегда.
	return current > maxNow/ceilingFarDivisor || st.OOMPendingCount > max(st.OOMNotified, a.ceilingNotified[st.Unit])
}

// ceilingRoundWithWatches — near: хоть одной сессии нужен быстрый цикл, в том числе если её scope пропал или не прочитан.
func (a *app) ceilingRoundWithWatches(ctx context.Context, slice string) (watches []*os.File, near bool, err error) {
	dir := filepath.Dir(a.ceilingStatePath("x"))
	entries, err := ceilingReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, true, fmt.Errorf("read ceiling states %s: %w", dir, err)
	}
	alive, aliveErr := a.ceilingSessions(time.Now())
	if aliveErr != nil {
		near = true
		a.ceilingFailure("registry_read_failed", "", aliveErr)
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		select {
		case <-ctx.Done():
			return watches, near, ctx.Err()
		default:
		}
		if e := a.ceilingRoundEntry(ctx, dir, slice, entry.Name(), alive, aliveErr, &watches, &near); e != nil {
			return watches, near, e
		}
	}
	return watches, near, nil
}

func (a *app) ceilingRoundEntry(ctx context.Context, dir, slice, name string, alive map[string]session.Info, aliveErr error, watches *[]*os.File, near *bool) error {
	path := filepath.Join(dir, name)
	info, err := os.Stat(path)
	if err != nil {
		*near = true
		a.ceilingFailure("read_failed", name, err)
		return nil
	}
	st, err := a.ceilingState(path, name, info)
	if err != nil {
		*near = true
		a.ceilingFailure("read_failed", name, err)
		return nil
	}
	root := filepath.Join(slice, st.Unit)
	if _, err = os.Stat(root); errors.Is(err, os.ErrNotExist) {
		*near = true
		delete(a.ceilingStateCache, name)
		a.ceilingGone(ctx, path, st)
		return nil
	} else if err != nil {
		*near = true
		a.ceilingFailure("read_failed", st.Unit, err)
		return nil
	}
	if err = a.ceilingScope(ctx, path, root, &st, alive, aliveErr, watches, near); err != nil {
		*near = true
		kind := "read_failed"
		var op *ceilingOpError
		if errors.As(err, &op) {
			kind = op.kind
		}
		a.ceilingFailure(kind, st.Unit, err)
	}
	if after, statErr := os.Stat(path); statErr != nil || !os.SameFile(info, after) || info.Size() != after.Size() || !info.ModTime().Equal(after.ModTime()) {
		delete(a.ceilingStateCache, name)
	}
	return nil
}

func (a *app) ceilingState(path, name string, info os.FileInfo) (ceiling.State, error) {
	cached, ok := a.ceilingStateCache[name]
	if ok && cached.modTime.Equal(info.ModTime()) && cached.size == info.Size() {
		return cached.state, nil
	}
	st, err := ceiling.Read(path)
	if err != nil {
		return ceiling.State{}, err
	}
	if a.ceilingStateCache == nil {
		a.ceilingStateCache = make(map[string]ceilingStateCacheEntry)
	}
	a.ceilingStateCache[name] = ceilingStateCacheEntry{state: st, modTime: info.ModTime(), size: info.Size()}
	return st, nil
}

func clearCeilingMissing(path string, st *ceiling.State) error {
	if st.MissingAt.IsZero() {
		return nil
	}
	st.MissingAt, st.MissingCheckAt, st.MissingAttempts = time.Time{}, time.Time{}, 0
	updated, err := ceiling.SaveObserved(path, *st)
	if err == nil {
		*st = updated
	}
	return err
}

func (a *app) ceilingScope(ctx context.Context, statePath, root string, st *ceiling.State, alive map[string]session.Info, aliveErr error, watches *[]*os.File, near *bool) error {
	if err := clearCeilingMissing(statePath, st); err != nil {
		return &ceilingOpError{kind: "state_write_failed", err: err}
	}
	persisted := *st
	name, _, ok := proc.ScopeName(st.Unit)
	if ok && aliveErr == nil {
		if info, exists := alive[name]; exists {
			st.ClaudePID = info.Pid
		}
	}
	current, err := ceiling.ReadInt(filepath.Join(root, "memory.current"))
	if err != nil {
		return err
	}
	maxNow, err := ceiling.CurrentMax(root)
	if err != nil {
		return err
	}
	if maxNow == ceiling.Unlimited {
		return nil
	}
	// У потолка ядро отдаёт место под shmem, вытесняя file-кеш, и memory.current стоит: там memory.stat — каждый раунд.
	nearMax := current >= maxNow-ceilingStatNearMax
	stat, err := a.ceilingMemoryStat(st.Unit, filepath.Join(root, "memory.stat"), current, nearMax, ceilingNow())
	if err != nil {
		return err
	}
	observed := a.ceilingObserveOOM(ctx, statePath, root, st, maxNow, stat["shmem"], alive, aliveErr, watches)
	*near = *near || a.ceilingNear(st, current, maxNow)
	if observed.err != nil {
		return observed.err
	}
	if observed.persisted {
		persisted = *st
	}
	want := ceiling.Target(st.Base, stat["shmem"])
	nextMax := maxNow
	if want > maxNow || want < maxNow && ceiling.MayLower(current, stat["file"], stat["shmem"], want) {
		if err = ceilingSetProperty(st.Unit, want); err != nil {
			return &ceilingOpError{kind: "set_failed", err: err}
		}
		nextMax = want
		a.note("ceiling", "changed", fmt.Sprintf("%s by=%s was=%d shmem=%d", st.Unit, st.By, maxNow, stat["shmem"]), "", want, "bytes")
	}
	if a.ceilingLimits == nil {
		a.ceilingLimits = make(map[string]int64)
		a.ceilingShmem = make(map[string]int64)
	}
	a.ceilingLimits[st.Unit], a.ceilingShmem[st.Unit] = nextMax, stat["shmem"]
	if a.ceilingUnpersisted[st.Unit] {
		return nil
	}
	if ceiling.SameObserved(persisted, *st) {
		return nil
	}
	updated, err := ceiling.SaveObserved(statePath, *st)
	if err != nil {
		return &ceilingOpError{kind: "state_write_failed", err: err}
	}
	*st = updated
	return nil
}

// ceilingMemoryStat — memory.stat scope: прошлое чтение, пока memory.current сдвинулся меньше чем на 1 МиБ и не прошло
// 5 с (при неизменном current shmem к потолку не приближает); nearMax — current у потолка, читать всегда.
func (a *app) ceilingMemoryStat(unit, path string, current int64, nearMax bool, now time.Time) (map[string]int64, error) {
	entry, ok := a.ceilingStatCache[unit]
	delta := current - entry.current
	if delta < 0 {
		delta = -delta
	}
	if ok && !nearMax && delta < ceilingStatRefreshDelta && now.Sub(entry.readAt) < ceilingStatRefreshInterval {
		return entry.values, nil
	}
	values, err := ceilingReadStat(path)
	if err != nil {
		return nil, err
	}
	if a.ceilingStatCache == nil {
		a.ceilingStatCache = make(map[string]ceilingStatCacheEntry)
	}
	a.ceilingStatCache[unit] = ceilingStatCacheEntry{values: values, current: current, readAt: now}
	return values, nil
}
func (a *app) ceilingObserveOOM(ctx context.Context, statePath, root string, st *ceiling.State, maxNow, shmem int64, alive map[string]session.Info, aliveErr error, watches *[]*os.File) ceilingObserveResult {
	path := filepath.Join(root, "memory.events")
	f, err := ceilingOpenEvents(path)
	if err != nil {
		return ceilingObserveResult{err: err}
	}
	events, err := ceilingReadEventValues(path, f)
	if err != nil {
		_ = f.Close()
		return ceilingObserveResult{err: err}
	}
	*watches = append(*watches, f)
	currentPIDs, err := scopePIDs(root)
	if err != nil {
		return ceilingObserveResult{err: err}
	}
	if a.ceilingPIDs == nil {
		a.ceilingPIDs = make(map[string]map[int]time.Time)
	}
	pids := a.ceilingRememberPIDs(st.Unit, currentPIDs, time.Now())
	var persisted bool
	err = a.ceilingOOMEvents(ctx, statePath, st, events["oom_kill"], maxNow, shmem, pids, alive, aliveErr, &persisted)
	return ceilingObserveResult{persisted: persisted, err: err}
}

func (a *app) ceilingRememberPIDs(unit string, current []int, now time.Time) map[int]bool {
	if a.ceilingPIDs == nil {
		a.ceilingPIDs = make(map[string]map[int]time.Time)
	}
	seen := a.ceilingPIDs[unit]
	if seen == nil {
		seen = make(map[int]time.Time)
		a.ceilingPIDs[unit] = seen
	}
	for pid, at := range seen {
		if now.Sub(at) > ceilingPIDRetention {
			delete(seen, pid)
		}
	}
	for _, pid := range current {
		seen[pid] = now
	}
	set := make(map[int]bool, len(seen))
	for pid := range seen {
		set[pid] = true
	}
	return set
}

func (a *app) ceilingOOMEvents(ctx context.Context, statePath string, st *ceiling.State, eventCount, maxNow, shmem int64, pids map[int]bool, alive map[string]session.Info, aliveErr error, persisted *bool) error {
	if !st.OOMSeen {
		seeded, err := a.ceilingSeedOOM(ctx, st, eventCount, pids)
		if err != nil {
			return err
		}
		if seeded {
			return nil
		}
	}
	if st.OOMNotified == 0 && st.OOM > 0 {
		st.OOMNotified = st.OOM
	}
	notified := max(st.OOMNotified, a.ceilingNotified[st.Unit])
	delta := eventCount - notified
	if delta <= 0 {
		if eventCount > st.OOM {
			st.OOM = eventCount
		}
		return nil
	}
	if a.ceilingUnpersisted != nil {
		a.ceilingUnpersisted[st.Unit] = false
	}
	if st.OOMPendingCount != eventCount || st.OOMPendingAt.IsZero() {
		st.OOMPendingAt, st.OOMPendingCount = time.Now(), eventCount
		updated, err := ceiling.SaveObserved(statePath, *st)
		if err != nil {
			return &ceilingOpError{kind: "state_write_failed", err: err}
		}
		*st = updated
		*persisted = true
		return nil
	}
	if st.OOMAttempts > 0 && time.Since(st.OOMAttemptAt) < time.Second {
		return nil
	}
	victims, cursor, journalErr := a.ceilingJournalCursor(ctx, st.Unit, st.OOMCursor, time.Time{}, pids)
	if journalErr != nil {
		a.ceilingFailure("read_failed", st.Unit, journalErr)
		victims = nil
	}
	if int64(len(victims)) < delta && time.Since(st.OOMPendingAt) < 2*time.Second {
		return nil
	}
	err := a.ceilingDeliverOOM(statePath, st, victims, cursor, eventCount, delta, maxNow, shmem, alive, aliveErr)
	if err == nil {
		*persisted = true
	}
	return err
}

func (a *app) ceilingSeedOOM(ctx context.Context, st *ceiling.State, eventCount int64, pids map[int]bool) (bool, error) {
	if a.ceilingBaseline == nil {
		a.ceilingBaseline = make(map[string]int64)
	}
	if a.ceilingCursors == nil {
		a.ceilingCursors = make(map[string]string)
	}
	if a.ceilingUnpersisted == nil {
		a.ceilingUnpersisted = make(map[string]bool)
	}
	if a.ceilingSeedRetries == nil {
		a.ceilingSeedRetries = make(map[string]ceilingSeedRetry)
	}
	base, exists := a.ceilingBaseline[st.Unit]
	if !exists {
		base = eventCount
		a.ceilingBaseline[st.Unit] = base
		a.ceilingUnpersisted[st.Unit] = true
	}
	cursor, cursorReady := a.ceilingCursors[st.Unit]
	if !cursorReady {
		retry := a.ceilingSeedRetries[st.Unit]
		if !time.Now().Before(retry.Next) {
			_, foundCursor, err := a.ceilingJournalCursor(ctx, st.Unit, "", time.Time{}, pids)
			if err != nil {
				retry.Attempts++
				retry.Next = time.Now().Add(time.Second << min(retry.Attempts-1, 5))
				a.ceilingSeedRetries[st.Unit] = retry
				a.ceilingFailure("read_failed", st.Unit, err)
			} else {
				cursor = foundCursor
				a.ceilingCursors[st.Unit] = cursor
				delete(a.ceilingSeedRetries, st.Unit)
			}
		}
	}
	st.OOMSeen, st.OOM, st.OOMNotified, st.OOMCursor = true, base, base, cursor
	return eventCount == base, nil
}

func (a *app) ceilingDeliverOOM(statePath string, st *ceiling.State, victims []oomVictim, cursor string, eventCount, delta, maxNow, shmem int64, alive map[string]session.Info, aliveErr error) error {
	if err := a.sendCeilingOOMNotice(*st, victims, delta, maxNow, shmem, alive, aliveErr); err != nil {
		return a.ceilingOOMSendFailed(statePath, st, err, eventCount, delta, cursor)
	}
	st.OOM, st.OOMNotified = eventCount, eventCount
	st.OOMCursor = cursor
	st.OOMPendingAt, st.OOMPendingCount = time.Time{}, 0
	st.OOMAttempts, st.OOMAttemptAt = 0, time.Time{}
	if a.ceilingNotified == nil {
		a.ceilingNotified = make(map[string]int64)
	}
	a.ceilingNotified[st.Unit] = eventCount
	updated, err := ceiling.SaveObserved(statePath, *st)
	if err != nil {
		return &ceilingOpError{kind: "state_write_failed", err: err}
	}
	*st = updated
	return nil
}

func (a *app) ceilingOOMSendFailed(statePath string, st *ceiling.State, sendErr error, eventCount, delta int64, cursor string) error {
	st.OOMAttempts++
	st.OOMAttemptAt = time.Now()
	a.note("ceiling", "send_failed", st.Unit, sendErr.Error(), delta, "processes")
	if st.OOMAttempts >= 5 {
		st.OOM, st.OOMNotified, st.OOMCursor = eventCount, eventCount, cursor
		st.OOMPendingAt, st.OOMPendingCount = time.Time{}, 0
		if a.ceilingNotified == nil {
			a.ceilingNotified = make(map[string]int64)
		}
		a.ceilingNotified[st.Unit] = eventCount
	}
	updated, err := ceiling.SaveObserved(statePath, *st)
	if err == nil {
		*st = updated
	}
	return err
}

func scopePIDs(root string) ([]int, error) {
	data, err := os.ReadFile(filepath.Join(root, "cgroup.procs"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read cgroup.procs: %w", err)
	}
	var pids []int
	for field := range strings.FieldsSeq(string(data)) {
		pid, err := strconv.Atoi(field)
		if err != nil {
			return nil, fmt.Errorf("parse cgroup.procs pid %q: %w", field, err)
		}
		pids = append(pids, pid)
	}
	return pids, nil
}

func (a *app) ceilingSessions(now time.Time) (map[string]session.Info, error) {
	if !a.ceilingAliveAt.IsZero() && now.Sub(a.ceilingAliveAt) < 2*time.Second {
		return a.ceilingAlive, a.ceilingAliveErr
	}
	a.ceilingAlive, a.ceilingAliveErr = a.reg.Alive()
	a.ceilingAliveAt = now
	return a.ceilingAlive, a.ceilingAliveErr
}

func (a *app) ceilingJournalCursor(ctx context.Context, unit, cursor string, after time.Time, pids map[int]bool) ([]oomVictim, string, error) {
	if a.ceilingJournalSource != nil {
		victims, _, err := a.ceilingJournalSource(ctx, unit, after)
		return victims, cursor, err
	}
	args := []string{"-k"}
	if cursor != "" {
		args = append(args, "--after-cursor="+cursor)
	} else {
		args = append(args, "-n", "1")
	}
	args = append(args, "--show-cursor", "--no-pager", "-o", "json")
	cmd := exec.CommandContext(ctx, "journalctl", args...)
	cmd.WaitDelay = queueExternalKillWait
	out, err := cmd.Output()
	if err != nil {
		return nil, cursor, fmt.Errorf("journalctl -k: %w", err)
	}
	text := string(out)
	var next string
	lines := strings.Split(text, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if after0, ok := strings.CutPrefix(line, "-- cursor: "); ok {
			next = after0
			lines = lines[:i]
			break
		}
	}
	victims, _, err := parseCeilingOOMJSONForPIDs(strings.Join(lines, "\n"), unit, time.Time{}, pids)
	if err != nil {
		return nil, cursor, err
	}
	if next == "" {
		next = cursor
	}
	return victims, next, nil
}

func (a *app) ceilingGone(ctx context.Context, path string, st ceiling.State) {
	now := time.Now()
	runtimeMax, runtimeShmem := a.ceilingLimits[st.Unit], a.ceilingShmem[st.Unit]
	runtimePIDs := slices.Sorted(maps.Keys(a.ceilingPIDs[st.Unit]))
	st, due, err := prepareCeilingGone(path, st, now)
	if err != nil {
		a.ceilingFailure("state_write_failed", st.Unit, err)
		return
	}
	if !due {
		return
	}
	if err := a.ceilingGoneNotify(ctx, path, &st, runtimePIDs, runtimeMax, runtimeShmem, now); err != nil {
		a.ceilingFailure("state_write_failed", st.Unit, err)
	}
	const missingGrace = 2 * time.Minute
	const missingMaxAttempts = 5
	if now.Sub(st.MissingAt) >= missingGrace || st.MissingAttempts >= missingMaxAttempts {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			a.ceilingFailure("state_remove_failed", st.Unit, err)
		} else {
			a.ceilingForgetUnit(st.Unit)
		}
	}
}

func (a *app) ceilingForgetUnit(unit string) {
	delete(a.ceilingPIDs, unit)
	delete(a.ceilingBaseline, unit)
	delete(a.ceilingCursors, unit)
	delete(a.ceilingLimits, unit)
	delete(a.ceilingShmem, unit)
	delete(a.ceilingNotified, unit)
	delete(a.ceilingUnpersisted, unit)
	delete(a.ceilingSeedRetries, unit)
	delete(a.ceilingStatCache, unit)
	delete(a.ceilingStateCache, unit+".json")
}

func (a *app) ceilingGoneNotify(ctx context.Context, path string, st *ceiling.State, runtimePIDs []int, maxNow, shmem int64, now time.Time) error {
	pids := pidSet(runtimePIDs)
	for pid := range a.ceilingPIDs[st.Unit] {
		pids[pid] = true
	}
	victims, cursor, err := a.ceilingJournalCursor(ctx, st.Unit, st.OOMCursor, time.Time{}, pids)
	if err != nil {
		a.ceilingFailure("read_failed", st.Unit, err)
		victims = nil
	}
	count := max(st.OOM, st.OOMPendingCount) - max(st.OOMNotified, a.ceilingNotified[st.Unit])
	if count <= 0 || int64(len(victims)) < count && time.Since(st.OOMPendingAt) < 2*time.Second {
		return nil
	}
	if st.OOMAttempts > 0 && time.Since(st.OOMAttemptAt) < time.Second {
		return nil
	}
	st.OOMCursor, st.OOM = cursor, max(st.OOM, st.OOMPendingCount)
	if err := a.ceilingGoneNotice(path, st, victims, count, maxNow, shmem, now); err != nil {
		return a.ceilingGoneSendFailed(path, st, err, count)
	}
	st.OOMPendingAt, st.OOMPendingCount = time.Time{}, 0
	st.OOMAttempts, st.OOMAttemptAt = 0, time.Time{}
	_, err = ceiling.SaveObserved(path, *st)
	return err
}

func (a *app) ceilingGoneSendFailed(path string, st *ceiling.State, sendErr error, count int64) error {
	st.OOMAttempts++
	st.OOMAttemptAt = time.Now()
	a.note("ceiling", "send_failed", st.Unit, sendErr.Error(), count, "processes")
	if st.OOMAttempts >= 5 {
		st.OOMNotified = st.OOMPendingCount
		st.OOMPendingAt, st.OOMPendingCount = time.Time{}, 0
	}
	_, err := ceiling.SaveObserved(path, *st)
	return err
}

func prepareCeilingGone(path string, st ceiling.State, now time.Time) (ceiling.State, bool, error) {
	if st.MissingAt.IsZero() {
		st.MissingAt = now
	}
	if !st.MissingCheckAt.IsZero() && now.Sub(st.MissingCheckAt) < time.Second {
		return st, false, nil
	}
	st.MissingCheckAt = now
	st.MissingAttempts++
	updated, err := ceiling.SaveObserved(path, st)
	return updated, err == nil, err
}

func (a *app) ceilingGoneNotice(path string, st *ceiling.State, victims []oomVictim, count, maxNow, shmem int64, now time.Time) error {
	if len(victims) == 0 && count <= 0 {
		return nil
	}
	alive, aliveErr := a.ceilingSessions(now)
	if aliveErr != nil {
		a.ceilingFailure("registry_read_failed", st.Unit, aliveErr)
		alive, aliveErr = map[string]session.Info{}, nil
	}
	if err := a.sendCeilingOOMNotice(*st, victims, count, maxNow, shmem, alive, aliveErr); err != nil {
		return err
	}
	st.OOMNotified = st.OOM
	if a.ceilingNotified == nil {
		a.ceilingNotified = make(map[string]int64)
	}
	a.ceilingNotified[st.Unit] = st.OOM
	updated, err := ceiling.SaveObserved(path, *st)
	if err == nil {
		*st = updated
	}
	return err
}

func pidSet(pids []int) map[int]bool {
	set := make(map[int]bool, len(pids))
	for _, pid := range pids {
		set[pid] = true
	}
	return set
}

func (a *app) ceilingFailure(kind, unit string, err error) {
	a.log.Error("aguard ceiling: scope", "unit", unit, "err", err)
	a.note("ceiling", kind, unit, "", 1, "error")
}

func (a *app) waitCeiling(ctx context.Context, pause time.Duration, watches []*os.File) {
	defer func() {
		for _, f := range watches {
			_ = f.Close()
		}
	}()
	if pause <= 0 || ctx.Err() != nil {
		return
	}
	if len(watches) == 0 {
		waitCeilingContext(ctx, pause)
		return
	}
	polls := make([]unix.PollFd, 0, len(watches))
	for _, f := range watches {
		polls = append(polls, unix.PollFd{Fd: int32(f.Fd()), Events: unix.POLLPRI})
	}
	ms := max(int(math.Ceil(float64(pause)/float64(time.Millisecond))), 1)
	for ctx.Err() == nil {
		_, err := ceilingPoll(polls, ms)
		if err == unix.EINTR {
			continue
		}
		if err != nil {
			a.ceilingFailure("poll_failed", "", err)
		}
		return
	}
}
func waitCeilingContext(ctx context.Context, d time.Duration) {
	_ = pause.For(ctx, d) //nolint:ignored-error // ошибка здесь — только отмена, вызывающий видит её по ctx
}

func (a *app) sendCeilingOOMNotice(st ceiling.State, victims []oomVictim, count, current, shmem int64, alive map[string]session.Info, aliveErr error) error {
	if a.ceilingNoticeSend != nil {
		return a.ceilingNoticeSend(st, victims, count, current, shmem, alive, aliveErr)
	}
	return a.ceilingOOMNotice(st, victims, count, current, shmem, alive, aliveErr)
}

func (a *app) ceilingOOMNotice(st ceiling.State, victims []oomVictim, count, current, shmem int64, alive map[string]session.Info, aliveErr error) error {
	name, _, ok := proc.ScopeName(st.Unit)
	if !ok {
		return fmt.Errorf("scope name %q is not a session", st.Unit)
	}
	cfg, err := a.config()
	if err != nil {
		return fmt.Errorf("read config for OOM notice: %w", err)
	}
	if aliveErr != nil {
		return fmt.Errorf("read live session registry: %w", aliveErr)
	}
	to, claudeVictim := ceilingOOMRoute(name, victims, alive, st.ClaudePID)
	type topVictim struct {
		name  string
		rss   int64
		count int
	}
	byName := map[string]*topVictim{}
	for _, v := range victims {
		t := byName[v.Name]
		if t == nil {
			t = &topVictim{name: v.Name}
			byName[v.Name] = t
		}
		t.rss += v.RSS
		t.count++
	}
	ordered := make([]topVictim, 0, len(byName))
	for _, v := range byName {
		ordered = append(ordered, *v)
	}
	sort.Slice(ordered, func(i, j int) bool {
		if ordered[i].rss != ordered[j].rss {
			return ordered[i].rss > ordered[j].rss
		}
		return ordered[i].name < ordered[j].name
	})
	var top []string
	for _, v := range ordered[:min(3, len(ordered))] {
		top = append(top, fmt.Sprintf("%s ×%d, суммарный RSS %s", v.name, v.count, formatBytes(v.rss)))
	}
	countText := strconv.FormatInt(count, 10)
	if count < 0 {
		countText = "неизвестно: scope исчез до чтения memory.events"
	}
	incomplete := count < 0 || int64(len(victims)) < count
	if len(top) == 0 {
		top = append(top, "имена не все: ядро прорядило журнал")
	}
	if incomplete && len(top) > 0 && !strings.Contains(strings.Join(top, "; "), "имена не все") {
		top = append(top, "имена не все: ядро прорядило журнал")
	}
	leadLine := ""
	if claudeVictim {
		to = cfg.Lead
		leadLine = fmt.Sprintf(" Снят сам claude сессии %s.", name)
	} else if _, aliveNow := alive[name]; !aliveNow {
		to = cfg.Lead
		leadLine = fmt.Sprintf(" Сессия %s уже завершилась.", name)
	}
	msg := fmt.Sprintf("aguard: потолок памяти сессии %s (%s) снял процессов по memory.events: %s; крупнейшие: %s. MemoryMax %s, shmem %s. Поднять: aguard memory ceiling <N> или graft exec --heavy --memory-max <N>.%s", name, st.Unit, countText, strings.Join(top, "; "), formatBytes(current), formatBytes(shmem), leadLine)
	if err := a.sendUrgent(alive, to, cfg.SendAuth, "ceiling.oom", msg); err != nil {
		return fmt.Errorf("send OOM notice to %s: %w", to, err)
	}
	a.note("ceiling", "oom_notice", st.Unit, to, count, "processes")
	return nil
}

func ceilingOOMRoute(sessionName string, victims []oomVictim, alive map[string]session.Info, claudePID int) (string, bool) {
	if claudePID == 0 {
		claudePID = alive[sessionName].Pid
	}
	for _, victim := range victims {
		if claudePID > 0 && victim.PID == claudePID {
			return "lead", true
		}
	}
	if _, ok := alive[sessionName]; !ok {
		return "lead", false
	}
	return sessionName, false
}

func ceilingPassNext(now, next time.Time) (bool, time.Time) {
	if !next.IsZero() && now.Before(next) {
		return false, next
	}
	return true, now.Add(10 * time.Minute)
}
