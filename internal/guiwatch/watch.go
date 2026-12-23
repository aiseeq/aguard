package guiwatch

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"

	"golang.org/x/sys/unix"
	"time"

	"github.com/aiseeq/aguard/internal/iowatch"
	"github.com/aiseeq/akit/v2/proc"
)

type Sample struct {
	At     time.Time `json:"-"`
	AtMS   int64     `json:"at_ms"`
	State  string    `json:"state"`
	RunMS  int64     `json:"run_ms"`
	WaitMS int64     `json:"wait_ms"`
	Majflt uint64    `json:"majflt"`
	Wchan  string    `json:"wchan,omitempty"`
}
type Thread struct {
	TID   int    `json:"tid"`
	State string `json:"state"`
	Wchan string `json:"wchan,omitempty"`
}
type Slice struct {
	ID           string            `json:"id,omitempty"`
	Starttime    uint64            `json:"starttime,omitempty"`
	Target       string            `json:"target"`
	PID          int               `json:"pid"`
	TID          int               `json:"tid"`
	Kind         string            `json:"kind"`
	Start        time.Time         `json:"start"`
	End          time.Time         `json:"end"`
	DurationMS   int64             `json:"duration_ms"`
	Suspend      bool              `json:"suspend"`
	Merged       int               `json:"merged"`
	SelfWaitMS   int64             `json:"self_wait_ms"`
	Samples      []Sample          `json:"samples"`
	Threads      []Thread          `json:"threads"`
	Journal      []string          `json:"journal"`
	PSI          map[string]string `json:"psi"`
	Top          []ProcessCPU      `json:"top"`
	Errors       []string          `json:"errors,omitempty"`
	metadataOnly bool
}
type ProcessCPU struct {
	PID   int    `json:"pid"`
	Name  string `json:"name"`
	CPUMS uint64 `json:"cpu_ms"`
}
type SleepStat struct {
	Date      string `json:"date"`
	Target    string `json:"target"`
	Wchan     string `json:"wchan"`
	LongestMS int64  `json:"longest_ms"`
	Over500MS int64  `json:"over_500ms"`
	Over1SMS  int64  `json:"over_1s"`
	Over2SMS  int64  `json:"over_2s"`
	Over5SMS  int64  `json:"over_5s"`
}
type sleepRun struct {
	since time.Time
	last  time.Time
	wchan string
	stat  *SleepStat
}

// dedupeSamples — по одному сэмплу на момент (AtMS), по времени. Слияние склеивает пересекающиеся окна (старые
// сэмплы среза и свежее окно кольца, срез в памяти и его файл на диске): дубли не соседние, их убирает сортировка;
// устойчивая — первым остаётся ранее сохранённый.
func dedupeSamples(in []Sample) []Sample {
	if len(in) < 2 {
		return in
	}
	slices.SortStableFunc(in, func(a, b Sample) int { return cmp.Compare(a.AtMS, b.AtMS) })
	out := in[:0]
	for _, x := range in {
		if len(out) == 0 || out[len(out)-1].AtMS != x.AtMS {
			out = append(out, x)
		}
	}
	return out
}

const (
	DirectoryMode          = 0o700
	privateFileMode        = 0o600
	storedSizeScanInterval = 24 * time.Hour
)

type Document struct {
	Version    int         `json:"version"`
	Slices     []Slice     `json:"slices"`
	Suppressed int         `json:"suppressed"`
	Sleeps     []SleepStat `json:"sleeps"`
}
type Target struct {
	Name  string
	PID   int
	Start uint64
	Main  bool
}

type openFile struct {
	file *os.File
	fd   int
	buf  []byte
}

type watchTick struct {
	C    <-chan time.Time
	stop func()
}

func (t watchTick) Stop() {
	if t.stop != nil {
		t.stop()
	}
}

func (f *openFile) read() ([]byte, error) {
	for {
		n, err := unix.Pread(f.fd, f.buf, 0)
		if err == unix.EINTR {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("pread /proc: %w", err)
		}
		return f.buf[:n], nil
	}
}
func open(path string) (*openFile, error) {
	f, e := os.Open(path)
	if e != nil {
		return nil, e
	}
	return &openFile{file: f, fd: int(f.Fd()), buf: make([]byte, 2048)}, nil
}
func (f *openFile) close() {
	if f != nil && f.file != nil {
		_ = f.file.Close()
	}
}

type targetState struct {
	Target
	files       map[string]*openFile
	run, wait   uint64
	sampled     time.Time
	ring        []Sample
	ringPruned  time.Time
	lastWchan   string
	readErrors  []string
	episode     *episode
	closing     []*episode
	lastWritten time.Time
	journal     []string
}
type episode struct {
	start, end time.Time
	kind       string
	quietSince time.Time
	detected   bool
	suspend    bool
	sliceID    string
	suppressed bool
	closing    bool
	topBase    map[int]topCPU
	topReady   time.Time
	topWait    bool
}
type topCPU struct {
	ticks uint64
	start uint64
}
type Watcher struct {
	ProcRoot, Dir, JournalDir string
	JournalDirError           string
	Config                    Config
	PIDs                      []Target
	newTicker                 func(time.Duration) watchTick
	now                       func() time.Time
	clock                     func() (time.Duration, time.Duration, error)
	boottime, monotonic       time.Duration
	document                  Document
	states                    map[int]*targetState
	lastDiscover              time.Time
	lastAny                   time.Time
	top                       map[int]uint64
	topStart                  map[int]uint64
	topComm                   map[int]string
	topFiles                  map[int]*openFile
	lastTop                   time.Time
	topTracking               bool
	selfWait                  uint64
	lastSelfWait              int64
	selfSched                 *openFile
	sleepStats                map[string]*SleepStat
	sleepCurrent              map[int]sleepRun
	baseSuppressed            int
	dirtySlices               map[string]bool
	storageLoaded             bool
	lastMaxBytesCheck         time.Time
	storageMu                 sync.Mutex
	storedSizes               map[string]int64
	storedSizeTotal           int64
	lastStoredSizeScan        time.Time
	fileInfo                  func(os.DirEntry) (os.FileInfo, error)
	fileStat                  func(string) (os.FileInfo, error)
	OnTargets                 func(string, []string)
	targetSummary             string
	targetIdentity            string
	ReloadConfig              func() (Config, error)
	lastConfigCheck           time.Time
	journalMu                 sync.Mutex
	journalPending            map[string]bool
	journalWG                 sync.WaitGroup
	journalAgain              map[string]journalRequest
	scannedTargets            map[int]Target
	targetStatBuf             []byte
}

var ErrConfigChanged = errors.New("gui config changed")

type journalRequest struct {
	start, end time.Time
}

func New(root, dir string, c Config, targets []Target) *Watcher {
	journalDir, journalDirErr := defaultJournalDir()
	w := &Watcher{ProcRoot: root, Dir: dir, JournalDir: journalDir, Config: c, PIDs: targets, now: time.Now, states: map[int]*targetState{}, document: Document{Version: 1, Slices: []Slice{}}, top: map[int]uint64{}, topStart: map[int]uint64{}, topComm: map[int]string{}, topFiles: map[int]*openFile{}, sleepStats: map[string]*SleepStat{}, sleepCurrent: map[int]sleepRun{}, journalPending: map[string]bool{}, journalAgain: map[string]journalRequest{}, dirtySlices: map[string]bool{}}
	if journalDirErr != nil {
		w.JournalDirError = journalDirErr.Error()
	}
	return w
}

func (w *Watcher) Watch(ctx context.Context) error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if err := os.MkdirAll(w.Dir, DirectoryMode); err != nil {
		return fmt.Errorf("создать каталог срезов: %w", err)
	}
	defer w.closeAll()
	if err := w.load(); err != nil {
		return err
	}
	var tick watchTick
	if w.newTicker != nil {
		tick = w.newTicker(w.Config.Interval.D())
	} else {
		realTicker := time.NewTicker(w.Config.Interval.D())
		tick = watchTick{C: realTicker.C, stop: realTicker.Stop}
	}
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			if err := w.finishAll(w.now(), false); err != nil {
				return err
			}
			for pid, r := range w.sleepCurrent {
				w.finishSleep(r, w.now())
				delete(w.sleepCurrent, pid)
			}
			if err := w.saveSleeps(); err != nil {
				return err
			}
			return w.save()
		case <-tick.C:
			if err := w.step(w.now()); err != nil {
				return err
			}
		}
	}
}

func (w *Watcher) step(at time.Time) error {
	if err := w.checkClock(at); err != nil {
		return err
	}
	discoverDue := w.lastDiscover.IsZero() || at.Sub(w.lastDiscover) >= w.Config.Rediscover.D()
	if w.topTracking || (discoverDue && len(w.PIDs) == 0) {
		if err := w.scanTop(false); err != nil {
			return err
		}
	}
	if discoverDue {
		var err error
		if len(w.PIDs) == 0 && w.scannedTargets != nil {
			err = w.discoverTargets(w.scannedTargets)
		} else {
			err = w.discover()
		}
		if err != nil {
			return err
		}
		w.lastDiscover = at
	}
	for pid, s := range w.states {
		interval := w.sampleEvery(s)
		// допуск — четверть шага тика: тик приходит чуть раньше, а рендерер с шагом длиннее тика не опрашивается чаще своего
		if at.Sub(s.sampled) >= interval-w.Config.Interval.D()/4 {
			if err := w.sample(s, at); err != nil {
				if !procGone(err) {
					return fmt.Errorf("опрос %s pid=%d: %w", s.Name, pid, err)
				}
				if forgetErr := w.forget(pid); forgetErr != nil {
					return forgetErr
				}
				if err := w.discover(); err != nil {
					return err
				}
				w.lastDiscover = at
			}
		}
	}
	w.topTracking = w.hasEpisode()
	w.compactSlices()
	return nil
}

func (w *Watcher) hasEpisode() bool {
	for _, s := range w.states {
		if s.episode != nil && s.episode.sliceID == "" && !s.episode.suppressed {
			return true
		}
		for _, e := range s.closing {
			if e.sliceID == "" && !e.suppressed {
				return true
			}
		}
	}
	return false
}

func (w *Watcher) checkClock(at time.Time) error {
	if w.ReloadConfig != nil && (w.lastConfigCheck.IsZero() || at.Sub(w.lastConfigCheck) >= time.Minute) {
		w.lastConfigCheck = at
		cfg, err := w.ReloadConfig()
		if err != nil {
			return fmt.Errorf("перечитать конфиг gui: %w", err)
		}
		if cfg != w.Config {
			return ErrConfigChanged
		}
	}
	clock := w.clock
	if clock == nil {
		clock = clockTimes
	}
	boot, mono, err := clock()
	if err != nil {
		return fmt.Errorf("часы ядра: %w", err)
	}
	selfWait, err := w.readSelfWait()
	if err != nil {
		return fmt.Errorf("schedstat потока сторожа: %w", err)
	}
	if w.selfWait != 0 && selfWait >= w.selfWait {
		w.lastSelfWait = int64(selfWait-w.selfWait) / 1e6
	}
	w.selfWait = selfWait
	if w.lastAny.IsZero() {
		w.lastAny = at
		w.boottime = boot
		w.monotonic = mono
	}
	gap := at.Sub(w.lastAny)
	sleepDelta := (boot - w.boottime) - (mono - w.monotonic)
	w.lastAny = at
	w.boottime = boot
	w.monotonic = mono
	if sleepDelta > time.Second {
		if err := w.finishAll(at.Add(-sleepDelta), true); err != nil {
			return err
		}
	}
	if gap >= gapLimit(w.Config.Interval.D()) && sleepDelta <= time.Second {
		if err := w.recordSamplerGap(at, gap); err != nil {
			return err
		}
	}
	return nil
}

// gapLimit — пауза между опросами с шагом interval, после которой это уже
// разрыв (пропуск опроса, конец серии сна), а не опоздание тика. Допуск 20% покрывает
// небольшое опоздание после двух ожидаемых тиков.
func gapLimit(interval time.Duration) time.Duration {
	return max(300*time.Millisecond, 2*interval+interval/5)
}

// sampleEvery — шаг опроса цели: главные процессы GUI — Interval, рендереры — RendererEvery.
func (w *Watcher) sampleEvery(s *targetState) time.Duration {
	if s.Main {
		return w.Config.Interval.D()
	}
	return w.Config.RendererEvery.D()
}

func (w *Watcher) readSelfWait() (uint64, error) {
	if w.selfSched == nil {
		f, err := open(filepath.Join(w.ProcRoot, "thread-self", "schedstat"))
		if err != nil {
			return 0, fmt.Errorf("открыть schedstat потока сторожа: %w", err)
		}
		w.selfSched = f
	}
	b, err := w.selfSched.read()
	if err != nil {
		return 0, fmt.Errorf("прочитать schedstat потока сторожа: %w", err)
	}
	_, rest, ok := nextField(b)
	if !ok {
		return 0, fmt.Errorf("schedstat malformed")
	}
	field, _, ok := nextField(rest)
	if !ok {
		return 0, fmt.Errorf("schedstat malformed")
	}
	return parseDecimal(field)
}

func clockTimes() (time.Duration, time.Duration, error) {
	var ts unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_BOOTTIME, &ts); err != nil {
		return 0, 0, fmt.Errorf("CLOCK_BOOTTIME: %w", err)
	}
	b := time.Duration(ts.Sec)*time.Second + time.Duration(ts.Nsec)
	if err := unix.ClockGettime(unix.CLOCK_MONOTONIC, &ts); err != nil {
		return 0, 0, fmt.Errorf("CLOCK_MONOTONIC: %w", err)
	}
	m := time.Duration(ts.Sec)*time.Second + time.Duration(ts.Nsec)
	return b, m, nil
}

func (w *Watcher) discover() error {
	wanted, err := w.findTargets()
	if err != nil {
		return err
	}
	return w.discoverTargets(wanted)
}

func (w *Watcher) discoverTargets(wanted map[int]Target) error {
	for pid, s := range w.states {
		t, ok := wanted[pid]
		if !ok || t.Start != s.Start {
			if err := w.forget(pid); err != nil {
				return err
			}
		}
	}
	for pid, t := range wanted {
		if w.states[pid] != nil {
			continue
		}
		s, err := w.newState(t)
		if procGone(err) {
			continue
		}
		if err != nil {
			return fmt.Errorf("открыть цель %s pid=%d: %w", t.Name, pid, err)
		}
		w.states[pid] = s
	}
	w.reportTargets()
	return nil
}

func (w *Watcher) reportTargets() {
	if w.OnTargets == nil {
		return
	}
	main := map[string][]Target{}
	renderers := 0
	for _, s := range w.states {
		if s.Name == "chrome-renderer" {
			renderers++
		} else if s.Main {
			main[s.Name] = append(main[s.Name], s.Target)
		}
	}
	parts := []string{}
	missing := []string{}
	if len(w.PIDs) > 0 { // заданы -pid: строка о них, свои цели не ищутся и не «отсутствуют»
		alive := map[int]string{}
		for _, s := range w.states {
			alive[s.PID] = s.Name
		}
		for _, t := range w.PIDs {
			if alive[t.PID] == t.Name {
				parts = append(parts, fmt.Sprintf("%s pid %d", t.Name, t.PID))
			} else {
				parts = append(parts, t.Name+" отсутствует")
				missing = append(missing, t.Name)
			}
		}
		w.announceTargets("цели: "+strings.Join(parts, ", "), missing)
		return
	}
	for _, name := range []string{"kwin", "plasmashell", "chrome", "chrome-gpu"} {
		targets := main[name]
		sort.Slice(targets, func(i, j int) bool { return targets[i].PID < targets[j].PID })
		if len(targets) > 0 {
			for _, target := range targets {
				parts = append(parts, fmt.Sprintf("%s pid %d", name, target.PID))
			}
		} else {
			parts = append(parts, fmt.Sprintf("%s отсутствует", name))
			missing = append(missing, name)
		}
	}
	parts = append(parts, fmt.Sprintf("рендереров %d", renderers))
	w.announceTargets("цели: "+strings.Join(parts, ", "), missing)
}

// announceTargets — строка целей наружу, только когда набор сменился.
func (w *Watcher) announceTargets(summary string, missing []string) {
	identity := targetSetIdentity(w.states, missing)
	if identity != w.targetIdentity {
		w.targetIdentity = identity
		w.targetSummary = summary
		w.OnTargets(summary, missing)
	} else {
		w.targetSummary = summary
	}
}

func targetSetIdentity(states map[int]*targetState, missing []string) string {
	targets := make([]Target, 0, len(states))
	for _, state := range states {
		if state.Main && state.Name != "chrome-renderer" {
			targets = append(targets, state.Target)
		}
	}
	sort.Slice(targets, func(i, j int) bool {
		if targets[i].PID == targets[j].PID {
			return targets[i].Start < targets[j].Start
		}
		return targets[i].PID < targets[j].PID
	})
	var b strings.Builder
	for _, target := range targets {
		fmt.Fprintf(&b, "%d:%d;", target.PID, target.Start)
	}
	b.WriteByte('|')
	for _, name := range missing {
		b.WriteString(name)
		b.WriteByte(';')
	}
	return b.String()
}

func (w *Watcher) findTargets() (map[int]Target, error) {
	wanted := map[int]Target{}
	if len(w.PIDs) > 0 {
		for _, t := range w.PIDs {
			start, err := readStart(w.procPath(t.PID, "stat"))
			if procGone(err) {
				continue
			}
			if err != nil {
				return nil, err
			}
			t.Start = start
			if t.Start != 0 {
				wanted[t.PID] = t
			}
		}
	} else {
		entries, err := os.ReadDir(w.ProcRoot)
		if err != nil {
			return nil, fmt.Errorf("прочитать proc: %w", err)
		}
		for _, ent := range entries {
			pid, err := strconv.Atoi(ent.Name())
			if err != nil || pid <= 0 {
				continue
			}
			target, err := w.procTarget(pid, ent.Name())
			if err != nil {
				return nil, err
			}
			if target.PID != 0 {
				wanted[pid] = target
			}
		}
	}
	return wanted, nil
}

func (w *Watcher) procTarget(pid int, dir string) (Target, error) {
	base := filepath.Join(w.ProcRoot, dir)
	stat, err := os.ReadFile(filepath.Join(base, "stat"))
	if procUnreadable(err) {
		return Target{}, nil
	}
	if err != nil {
		return Target{}, fmt.Errorf("прочитать stat pid=%d: %w", pid, err)
	}
	return w.targetFromStat(pid, dir, stat)
}

func (w *Watcher) targetFromStat(pid int, dir string, stat []byte) (Target, error) {
	base := filepath.Join(w.ProcRoot, dir)
	commName := statComm(stat)
	if commName != "kwin_wayland" && commName != "plasmashell" && commName != "chrome" {
		return Target{}, nil
	}
	parsed, err := proc.ParseStat(string(stat))
	if err != nil {
		return Target{}, fmt.Errorf("разобрать starttime pid=%d: %w", pid, err)
	}
	name, main := "", true
	if commName == "kwin_wayland" {
		name = "kwin"
	} else if commName == "plasmashell" {
		name = "plasmashell"
	} else {
		data, err := os.ReadFile(filepath.Join(base, "cmdline"))
		if err != nil {
			if procUnreadable(err) {
				return Target{}, nil
			}
			return Target{}, fmt.Errorf("прочитать cmdline pid=%d: %w", pid, err)
		}
		cmd := cmdlineText(data)
		fields := strings.Fields(cmd)
		if len(fields) == 0 {
			return Target{}, nil
		}
		name, main = targetName(filepath.Base(fields[0]), cmd)
		if name == "" {
			return Target{}, nil
		}
		if name == "chrome-gpu" || name == "chrome-renderer" {
			ok, err := w.hasBrowserAncestor(parsed.Ppid)
			if err != nil {
				return Target{}, err
			}
			if !ok {
				return Target{}, nil
			}
		}
	}
	start, err := strconv.ParseUint(parsed.Start, 10, 64)
	if err != nil {
		return Target{}, fmt.Errorf("starttime pid=%d: %w", pid, err)
	}
	if start == 0 {
		return Target{}, nil
	}
	return Target{Name: name, PID: pid, Start: start, Main: main}, nil
}

func statComm(stat []byte) string {
	left := bytes.IndexByte(stat, '(')
	right := bytes.LastIndexByte(stat, ')')
	if left < 0 || right <= left {
		return ""
	}
	return string(stat[left+1 : right])
}

func targetName(comm, cmd string) (string, bool) {
	switch {
	case comm == "kwin_wayland":
		return "kwin", true
	case comm == "plasmashell":
		return "plasmashell", true
	case isChromeExecutable(cmd) && !strings.Contains(cmd, "--type=") && !hasHeadlessFlag(cmd):
		return "chrome", true
	case strings.Contains(cmd, "--type=gpu-process"):
		return "chrome-gpu", true
	case strings.Contains(cmd, "--type=renderer"):
		return "chrome-renderer", false
	default:
		return "", false
	}
}

// cmdlineText — /proc/<pid>/cmdline одной строкой через пробел: аргументы разделены NUL,
// а Chrome, переписавший заголовок процесса, кладёт всё в один аргумент через пробелы.
func cmdlineText(b []byte) string {
	return strings.ReplaceAll(string(bytes.TrimRight(b, "\x00")), "\x00", " ")
}

func isChromeExecutable(cmd string) bool {
	fields := strings.Fields(cmd)
	return len(fields) > 0 && fields[0] == "/opt/google/chrome/chrome"
}

func hasHeadlessFlag(cmd string) bool {
	for arg := range strings.FieldsSeq(cmd) {
		if strings.HasPrefix(arg, "--headless") {
			return true
		}
	}
	return false
}

func (w *Watcher) hasBrowserAncestor(pid int) (bool, error) {
	for depth := 0; pid > 0 && depth < 4; depth++ {
		stat, err := os.ReadFile(w.procPath(pid, "stat"))
		if procUnreadable(err) {
			return false, nil
		}
		if err != nil {
			return false, fmt.Errorf("прочитать stat предка pid=%d: %w", pid, err)
		}
		parsed, err := proc.ParseStat(string(stat))
		if err != nil {
			return false, fmt.Errorf("разобрать stat предка pid=%d: %w", pid, err)
		}
		if parsed.Comm == "chrome" {
			browser, err := w.isBrowserProcess(pid)
			if err != nil {
				return false, err
			}
			if browser {
				return true, nil
			}
		}
		pid = parsed.Ppid
	}
	return false, nil
}

func (w *Watcher) isBrowserProcess(pid int) (bool, error) {
	cmdline, err := os.ReadFile(w.procPath(pid, "cmdline"))
	if procUnreadable(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("прочитать cmdline предка pid=%d: %w", pid, err)
	}
	cmd := cmdlineText(cmdline)
	fields := strings.Fields(cmd)
	if len(fields) == 0 {
		return false, nil
	}
	name, _ := targetName(filepath.Base(fields[0]), cmd)
	return name == "chrome", nil
}
func (w *Watcher) procPath(pid int, leaf string) string {
	return filepath.Join(w.ProcRoot, strconv.Itoa(pid), leaf)
}
func readStart(path string) (uint64, error) {
	b, e := os.ReadFile(path)
	if e != nil {
		return 0, e
	}
	s, e := proc.ParseStat(string(b))
	if e != nil {
		return 0, fmt.Errorf("разобрать stat: %w", e)
	}
	n, err := strconv.ParseUint(s.Start, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("starttime: %w", err)
	}
	return n, nil
}
func (w *Watcher) newState(t Target) (*targetState, error) {
	base := filepath.Join(w.ProcRoot, strconv.Itoa(t.PID), "task", strconv.Itoa(t.PID))
	s := &targetState{Target: t, files: map[string]*openFile{}}
	for _, n := range []string{"stat", "schedstat", "wchan"} {
		f, e := open(filepath.Join(base, n))
		if e != nil {
			s.close()
			return nil, e
		}
		s.files[n] = f
	}
	return s, nil
}
func (s *targetState) close() {
	for _, f := range s.files {
		f.close()
	}
}
func (w *Watcher) sample(s *targetState, at time.Time) error {
	stat, e := s.files["stat"].read()
	if e != nil {
		if procGone(e) {
			return e
		}
		s.readErrors = append(s.readErrors, "thread stat: "+e.Error())
		s.sampled = at
		return nil
	}
	state, maj, run, wait, err := readSampleCounters(s, stat)
	if err != nil {
		if procGone(err) {
			return err
		}
		s.readErrors = append(s.readErrors, err.Error())
		s.sampled = at
		return nil
	}
	cur := Sample{At: at, State: state, Majflt: maj}
	if s.sampled.IsZero() {
		s.run = run
		s.wait = wait
		s.sampled = at
		return nil
	}
	elapsed := at.Sub(s.sampled)
	if elapsed <= 0 {
		elapsed = w.sampleEvery(s)
	}
	runDelta, waitDelta := run-s.run, wait-s.wait
	cur.RunMS = int64(runDelta) / 1e6
	cur.WaitMS = int64(waitDelta) / 1e6
	s.run, s.wait, s.sampled = run, wait, at
	if state != "R" {
		b, err := s.files["wchan"].read()
		if err != nil {
			return err
		}
		b = bytes.TrimSpace(b)
		if equalStringBytes(s.lastWchan, b) {
			cur.Wchan = s.lastWchan
		} else {
			s.lastWchan = string(b)
			cur.Wchan = s.lastWchan
		}
	}
	w.trackSleep(s, cur, at)
	w.appendSample(s, cur, at)
	return w.judgeFromSample(s, sampleKind(state, runDelta, waitDelta, elapsed), at, at.Add(-elapsed))
}

func sleepKey(date, target, wchan string) string { return date + "\x00" + target + "\x00" + wchan }
func (w *Watcher) trackSleep(s *targetState, x Sample, at time.Time) {
	r, ok := w.sleepCurrent[s.PID]
	if x.State != "S" || (ok && (r.wchan != x.Wchan || at.Sub(r.last) > gapLimit(w.sampleEvery(s)))) {
		if ok {
			w.finishSleep(r, at)
		}
		delete(w.sleepCurrent, s.PID)
		ok = false
	}
	if x.State == "S" {
		if !ok {
			date := at.Format("2006-01-02")
			key := sleepKey(date, s.Name, x.Wchan)
			stat := w.sleepStats[key]
			if stat == nil {
				stat = &SleepStat{Date: date, Target: s.Name, Wchan: x.Wchan}
				w.sleepStats[key] = stat
			}
			r = sleepRun{since: at, last: at, wchan: x.Wchan, stat: stat}
			w.sleepCurrent[s.PID] = r
		}
		w.recordSleep(r, at)
		r.last = at
		w.sleepCurrent[s.PID] = r
	}
}
func (w *Watcher) recordSleep(r sleepRun, at time.Time) {
	stat := r.stat
	if stat == nil {
		return
	}
	d := at.Sub(r.since)
	if d < 0 {
		return
	}
	if d.Milliseconds() > stat.LongestMS {
		stat.LongestMS = d.Milliseconds()
	}
}
func (w *Watcher) finishSleep(r sleepRun, at time.Time) {
	w.recordSleep(r, at)
	stat := r.stat
	if stat == nil {
		return
	}
	d := at.Sub(r.since)
	if d >= 500*time.Millisecond {
		stat.Over500MS++
	}
	if d >= time.Second {
		stat.Over1SMS++
	}
	if d >= 2*time.Second {
		stat.Over2SMS++
	}
	if d >= 5*time.Second {
		stat.Over5SMS++
	}
}

func equalStringBytes(value string, data []byte) bool {
	if len(value) != len(data) {
		return false
	}
	for i := range data {
		if value[i] != data[i] {
			return false
		}
	}
	return true
}

func readSampleCounters(s *targetState, stat []byte) (string, uint64, uint64, uint64, error) {
	right := bytes.LastIndexByte(stat, ')')
	if right < 0 || right+1 >= len(stat) {
		return "", 0, 0, 0, fmt.Errorf("stat: нет закрывающей скобки comm")
	}
	fields := stat[right+1:]
	var state string
	var maj uint64
	for i := 0; i <= 9; i++ {
		field, rest, ok := nextField(fields)
		if !ok {
			return "", 0, 0, 0, fmt.Errorf("stat: majflt отсутствует")
		}
		fields = rest
		if i == 0 {
			state = sampleState(field)
		}
		if i == 9 {
			var e error
			maj, e = parseDecimal(field)
			if e != nil {
				return "", 0, 0, 0, fmt.Errorf("stat majflt: %w", e)
			}
		}
	}
	sched, e := s.files["schedstat"].read()
	if e != nil {
		return "", 0, 0, 0, e
	}
	cpuField, rest, ok := nextField(sched)
	if !ok {
		return "", 0, 0, 0, fmt.Errorf("schedstat malformed")
	}
	waitField, _, ok := nextField(rest)
	if !ok {
		return "", 0, 0, 0, fmt.Errorf("schedstat malformed")
	}
	run, e := parseDecimal(cpuField)
	if e != nil {
		return "", 0, 0, 0, fmt.Errorf("schedstat cpu: %w", e)
	}
	wait, e := parseDecimal(waitField)
	if e != nil {
		return "", 0, 0, 0, fmt.Errorf("schedstat queue: %w", e)
	}
	return state, maj, run, wait, nil
}

func sampleState(field []byte) string {
	if len(field) == 1 {
		switch field[0] {
		case 'R':
			return "R"
		case 'S':
			return "S"
		case 'D':
			return "D"
		case 'T':
			return "T"
		case 't':
			return "t"
		case 'Z':
			return "Z"
		case 'X':
			return "X"
		}
	}
	return string(field)
}

func nextField(data []byte) ([]byte, []byte, bool) {
	i := 0
	for i < len(data) && (data[i] == ' ' || data[i] == '\t' || data[i] == '\n') {
		i++
	}
	start := i
	for i < len(data) && data[i] != ' ' && data[i] != '\t' && data[i] != '\n' {
		i++
	}
	if start == i {
		return nil, nil, false
	}
	return data[start:i], data[i:], true
}

func parseDecimal(data []byte) (uint64, error) {
	if len(data) == 0 {
		return 0, fmt.Errorf("пустое число")
	}
	var value uint64
	for _, digit := range data {
		if digit < '0' || digit > '9' {
			return 0, fmt.Errorf("неверное число %q", data)
		}
		n := uint64(digit - '0')
		if value > (^uint64(0)-n)/10 {
			return 0, fmt.Errorf("число переполнено")
		}
		value = value*10 + n
	}
	return value, nil
}

func (w *Watcher) appendSample(s *targetState, cur Sample, at time.Time) {
	s.ring = append(s.ring, cur)
	if !s.ringPruned.IsZero() && at.Sub(s.ringPruned) < time.Second {
		return
	}
	s.ringPruned = at
	cut := at.Add(-w.Config.Ring.D())
	i := 0
	for i < len(s.ring) && s.ring[i].At.Before(cut) {
		i++
	}
	if i > 0 {
		copy(s.ring, s.ring[i:])
		clear(s.ring[len(s.ring)-i:])
		s.ring = s.ring[:len(s.ring)-i]
	}
}

func sampleKind(state string, runDelta, waitDelta uint64, elapsed time.Duration) string {
	kind := ""
	switch state {
	case "T", "t":
		kind = "stopped"
	case "D":
		kind = "D"
	}
	if kind == "" && state != "S" && float64(runDelta+waitDelta) >= .8*float64(elapsed) {
		if runDelta > waitDelta {
			kind = "busy"
		} else {
			kind = "queue"
		}
	}
	return kind
}

func (w *Watcher) judge(s *targetState, kind string, at time.Time) error {
	return w.judgeFromSample(s, kind, at, at)
}

func (w *Watcher) judgeFromSample(s *targetState, kind string, at, sampleStart time.Time) error {
	e := s.episode
	if err := w.closePendingEpisodes(s, at); err != nil {
		return err
	}
	if kind != "" {
		return w.judgeActiveEpisode(s, e, kind, at, sampleStart)
	}
	if e == nil {
		return nil
	}
	if e.quietSince.IsZero() {
		e.quietSince = at
	}
	if at.Sub(e.quietSince) > w.Config.Gap.D() {
		e.closing = true
		s.episode = nil
		s.closing = append(s.closing, e)
		return w.closeEpisode(s, e, at)
	}
	return nil
}

func (w *Watcher) closePendingEpisodes(s *targetState, at time.Time) error {
	for i := 0; i < len(s.closing); {
		pending := s.closing[i]
		if err := w.closeEpisode(s, pending, at); err != nil {
			return err
		}
		if at.Sub(pending.end) >= w.Config.Context.D() {
			s.closing = append(s.closing[:i], s.closing[i+1:]...)
		} else {
			i++
		}
	}
	return nil
}

func (w *Watcher) judgeActiveEpisode(s *targetState, e *episode, kind string, at, sampleStart time.Time) error {
	if e == nil {
		e = &episode{start: sampleStart, end: at, kind: kind}
		s.episode = e
		if w.episodeHasCapacity(s, at) {
			if err := w.setTopBase(e); err != nil {
				return err
			}
		}
	} else {
		e.end = at
		if kind == "stopped" || kind == "D" {
			e.kind = kind
		}
		if e.topBase == nil && w.episodeHasCapacity(s, at) {
			e.suppressed = false
			if err := w.setTopBase(e); err != nil {
				return err
			}
		}
	}
	e.quietSince = time.Time{}
	if !e.detected && e.end.Sub(e.start) >= w.Config.MinStall.D() {
		if err := w.writeSlice(s, e); err != nil {
			return err
		}
		e.detected = e.sliceID != ""
	} else if e.detected && at.Sub(s.lastWritten) >= time.Second {
		if err := w.writeSlice(s, e); err != nil {
			return err
		}
	}
	return nil
}

func (w *Watcher) closeEpisode(s *targetState, e *episode, at time.Time) error {
	if at.Before(e.end.Add(w.Config.Context.D())) {
		return nil
	}
	if e.detected {
		if err := w.writeSlice(s, e); err != nil {
			return err
		}
		w.queueJournal(e.sliceID, e.start, e.end)
	}
	return nil
}

func (w *Watcher) forget(pid int) error {
	s := w.states[pid]
	if s == nil {
		return nil
	}
	if s.episode != nil && s.episode.detected {
		if err := w.writeSlice(s, s.episode); err != nil {
			return err
		}
		w.queueJournal(s.episode.sliceID, s.episode.start, s.episode.end)
	}
	for _, e := range s.closing {
		if e.detected {
			if err := w.writeSlice(s, e); err != nil {
				return err
			}
			w.queueJournal(e.sliceID, e.start, e.end)
		}
	}
	s.close()
	delete(w.states, pid)
	return nil
}
func (w *Watcher) finishAll(at time.Time, suspend bool) error {
	for _, s := range w.states {
		if suspend {
			if r, ok := w.sleepCurrent[s.PID]; ok {
				w.finishSleep(r, at)
				delete(w.sleepCurrent, s.PID)
			}
		}
		if s.episode != nil {
			if !s.episode.detected {
				s.episode = nil
				continue
			}
			if !s.episode.closing {
				s.episode.end = at
			}
			if suspend && !s.episode.closing {
				s.episode.suspend = true
			}
			if err := w.writeSlice(s, s.episode); err != nil {
				return err
			}
			w.queueJournal(s.episode.sliceID, s.episode.start, s.episode.end)
			s.episode = nil
		}
		for _, e := range s.closing {
			if e.detected {
				if err := w.writeSlice(s, e); err != nil {
					return err
				}
				w.queueJournal(e.sliceID, e.start, e.end)
			}
		}
		s.closing = nil
		if suspend {
			s.sampled = time.Time{}
			s.run = 0
			s.wait = 0
		}
	}
	return nil
}

// closeAll ждёт и сборы журнала срезов: иначе остановка демона теряет сбор последнего эпизода (finishAll), а тест —
// чистит TempDir, пока горутина ещё пишет journal-<id>.json (тикет gui-journal-flake). Каждый сбор ограничен 6 с.
func (w *Watcher) closeAll() {
	w.journalWG.Wait()
	if w.selfSched != nil {
		w.selfSched.close()
		w.selfSched = nil
	}
	for _, s := range w.states {
		s.close()
	}
	for pid, f := range w.topFiles {
		f.close()
		delete(w.topFiles, pid)
	}
}

func (w *Watcher) writeSlice(s *targetState, e *episode) error {
	if e == nil {
		return nil
	}
	if e.detected && e.sliceID != "" {
		item := w.makeSlice(s, e, false)
		for i := range w.document.Slices {
			old := &w.document.Slices[i]
			if old.ID == e.sliceID {
				lost, err := w.loadSliceContents(old)
				if err != nil {
					return err
				}
				item.ID, item.Starttime, item.Merged = old.ID, old.Starttime, old.Merged
				item.Samples = dedupeSamples(append(old.Samples, item.Samples...))
				item.Threads, item.Top = old.Threads, old.Top
				// ошибки прежних снимков эпизода (и потеря файла) остаются в срезе
				item.Errors = unionErrors(old.Errors, item.Errors, lost)
				w.document.Slices[i] = item
				w.markSliceDirty(item.ID)
				break
			}
		}
		s.lastWritten = w.now()
		if err := w.save(); err != nil {
			return err
		}
		return nil
	}
	return w.createSlice(s, e)
}

func (w *Watcher) createSlice(s *targetState, e *episode) error {
	now := w.now()
	merged := w.recentSliceIndex(s, now)
	if merged >= 0 {
		old := &w.document.Slices[merged]
		lost, err := w.loadSliceContents(old)
		if err != nil {
			return err
		}
		old.Errors = unionErrors(old.Errors, nil, lost)
		e.start = old.Start // до makeSlice: AtMS новых сэмплов — от начала слитого среза, как у старых
		item := w.makeSlice(s, e, true)
		old.Merged++
		old.End = item.End
		old.DurationMS = old.End.Sub(old.Start).Milliseconds()
		old.Samples = dedupeSamples(append(old.Samples, item.Samples...))
		w.markSliceDirty(old.ID)
		e.detected = true
		e.sliceID = old.ID
		s.lastWritten = now
		if err := w.save(); err != nil {
			return err
		}
		w.queueJournal(e.sliceID, e.start, e.end)
		return nil
	}
	if w.recentSliceCount(now) >= w.Config.MaxPerHour {
		if !e.suppressed {
			w.document.Suppressed++
			e.suppressed = true
		}
		return w.save()
	}
	if e.topBase == nil {
		if err := w.setTopBase(e); err != nil {
			return err
		}
		// База снята уже после порога среза (прямая запись): ждать вторую секунду нечего.
		e.topWait = false
	}
	if e.topWait && now.Sub(e.topReady) < time.Second {
		return nil
	}
	if err := w.scanTop(true); err != nil {
		return err
	}
	e.topWait = false
	item := w.makeSlice(s, e, true)
	var idBytes [16]byte
	if _, err := rand.Read(idBytes[:]); err != nil {
		return fmt.Errorf("создать id среза: %w", err)
	}
	item.ID = hex.EncodeToString(idBytes[:])
	item.Starttime = s.Start
	w.document.Slices = append(w.document.Slices, item)
	w.markSliceDirty(item.ID)
	e.detected = true
	e.sliceID = item.ID
	s.lastWritten = now
	if err := w.save(); err != nil {
		return err
	}
	w.queueJournal(item.ID, e.start, e.end)
	return nil
}

func (w *Watcher) recentSliceIndex(s *targetState, now time.Time) int {
	for i := range w.document.Slices {
		item := &w.document.Slices[i]
		if item.Target == s.Name && item.PID == s.PID && item.Starttime == s.Start && now.Sub(item.End) < 30*time.Second {
			return i
		}
	}
	return -1
}

func (w *Watcher) recentSliceCount(now time.Time) int {
	count := 0
	cut := now.Add(-time.Hour)
	for i := range w.document.Slices {
		if w.document.Slices[i].End.After(cut) {
			count++
		}
	}
	return count
}

// episodeHasCapacity — получит ли эпизод срез: сольётся с недавним или уложится в max_per_hour.
func (w *Watcher) episodeHasCapacity(s *targetState, now time.Time) bool {
	return w.recentSliceIndex(s, now) >= 0 || w.recentSliceCount(now) < w.Config.MaxPerHour
}

// setTopBase снимает базу CPU процессов для эпизода. Пустой w.top — не база: обход ради поиска целей счётчиков не
// хранит, но отметку времени ставит, поэтому обход здесь идёт мимо секундного предела.
func (w *Watcher) setTopBase(e *episode) error {
	if e.topBase != nil {
		return nil
	}
	if len(w.top) == 0 || w.now().Sub(w.lastTop) >= time.Second {
		if err := w.scanTop(true); err != nil {
			return err
		}
	}
	e.topBase = make(map[int]topCPU, len(w.top))
	for pid, ticks := range w.top {
		e.topBase[pid] = topCPU{ticks: ticks, start: w.topStart[pid]}
	}
	e.topReady = w.now()
	e.topWait = e.end.Sub(e.start) >= w.Config.MinStall.D()
	return nil
}

func (w *Watcher) queueJournal(id string, start, end time.Time) {
	if id == "" {
		return
	}
	w.journalMu.Lock()
	if w.journalPending[id] {
		w.journalAgain[id] = journalRequest{start: start, end: end}
		w.journalMu.Unlock()
		return
	}
	w.journalPending[id] = true
	w.journalMu.Unlock()
	w.journalWG.Add(1)
	go func(req journalRequest) {
		defer w.journalWG.Done()
		defer func() {
			if recovered := recover(); recovered != nil {
				fmt.Fprintf(os.Stderr, "gui journal panic for %s: %v\n", id, recovered)
				w.journalMu.Lock()
				delete(w.journalPending, id)
				delete(w.journalAgain, id)
				w.journalMu.Unlock()
			}
		}()
		for {
			ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
			lines := journalWindow(ctx, req.start, req.end, w.JournalDir, w.JournalDirError)
			cancel()
			b, err := json.Marshal(lines)
			if err != nil {
				panic(fmt.Errorf("encode journal: %w", err))
			}
			tmp := filepath.Join(w.Dir, "journal-"+id+"-tmp.json")
			path := filepath.Join(w.Dir, "journal-"+id+".json")
			if err := os.WriteFile(tmp, b, privateFileMode); err != nil {
				fmt.Fprintf(os.Stderr, "gui journal write error for %s: %v\n", id, err)
			} else if err := os.Rename(tmp, path); err != nil {
				fmt.Fprintf(os.Stderr, "gui journal rename error for %s: %v\n", id, err)
				if removeErr := os.Remove(tmp); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
					fmt.Fprintf(os.Stderr, "gui journal temp cleanup error for %s: %v\n", id, removeErr)
				}
				w.forgetStoredPath(tmp)
			} else {
				w.forgetStoredPath(tmp)
				if err := w.trackStoredPath(path); err != nil {
					fmt.Fprintf(os.Stderr, "gui journal size tracking error for %s: %v\n", id, err)
				}
			}

			w.journalMu.Lock()
			next, again := w.journalAgain[id]
			delete(w.journalAgain, id)
			if !again {
				delete(w.journalPending, id)
				w.journalMu.Unlock()
				return
			}
			w.journalMu.Unlock()
			req = next
		}
	}(journalRequest{start: start, end: end})
}

func (w *Watcher) makeSlice(s *targetState, e *episode, includeThreads bool) Slice {
	start := e.start.Add(-w.Config.Context.D())
	samples := make([]Sample, 0, len(s.ring))
	for _, x := range s.ring {
		if !x.At.Before(start) && !x.At.After(e.end.Add(w.Config.Context.D())) {
			x.AtMS = x.At.Sub(e.start).Milliseconds()
			samples = append(samples, x)
		}
	}
	var threads []Thread
	var snapshotErrors []string
	if includeThreads {
		threads, snapshotErrors = w.threadSnapshot(s.PID)
	}
	psi, psiErrors := readPSI(w.ProcRoot)
	snapshotErrors = append(snapshotErrors, psiErrors...)
	snapshotErrors = append(snapshotErrors, s.readErrors...)
	slice := Slice{Target: s.Name, PID: s.PID, TID: s.PID, Kind: e.kind, Start: e.start, End: e.end, DurationMS: e.end.Sub(e.start).Milliseconds(), Suspend: e.suspend, Samples: samples, Threads: threads, PSI: psi, Top: w.episodeTopSnapshot(e), Errors: snapshotErrors}
	slice.Journal = s.journal
	return slice
}

// episodeTopSnapshot — кто занимал CPU от базы эпизода до последнего обхода. Процесс, которого в базе нет (или PID занят
// заново), родился после неё: всё его время — внутри эпизода.
func (w *Watcher) episodeTopSnapshot(e *episode) []ProcessCPU {
	current := []ProcessCPU{}
	if e.topBase == nil {
		return current
	}
	for pid, ticks := range w.top {
		if base, ok := e.topBase[pid]; ok && base.start == w.topStart[pid] {
			ticks -= min(base.ticks, ticks)
		}
		if ticks > 0 {
			current = append(current, ProcessCPU{PID: pid, Name: w.topComm[pid], CPUMS: ticks * 10})
		}
	}
	sort.Slice(current, func(i, j int) bool {
		if current[i].CPUMS != current[j].CPUMS {
			return current[i].CPUMS > current[j].CPUMS
		}
		return current[i].PID < current[j].PID
	})
	if len(current) > 5 {
		current = current[:5]
	}
	return current
}
func (w *Watcher) recordSamplerGap(at time.Time, d time.Duration) error {
	for _, s := range w.states {
		boundary := s.sampled
		for _, e := range append(append([]*episode(nil), s.closing...), s.episode) {
			if e != nil && e.detected {
				if !boundary.IsZero() && boundary.Before(e.end) {
					e.end = boundary
				}
				if err := w.writeSlice(s, e); err != nil {
					return err
				}
				w.queueJournal(e.sliceID, e.start, e.end)
			}
		}
		s.episode = nil
		s.closing = nil
		s.sampled = time.Time{}
		s.run = 0
		s.wait = 0
	}
	cut := at.Add(-time.Hour)
	count := 0
	for i := range w.document.Slices {
		s := &w.document.Slices[i]
		if s.End.After(cut) {
			count++
		}
	}
	if count >= w.Config.MaxPerHour {
		w.document.Suppressed++
	} else {
		item := Slice{Target: "aguard", Kind: "sampler_gap", Start: at.Add(-d), End: at, DurationMS: d.Milliseconds(), SelfWaitMS: w.lastSelfWait}
		if err := w.assignSliceID(&item); err != nil {
			return err
		}
		w.document.Slices = append(w.document.Slices, item)
		w.markSliceDirty(item.ID)
	}
	return w.save()
}

func (w *Watcher) threadSnapshot(pid int) ([]Thread, []string) {
	dir := filepath.Join(w.ProcRoot, strconv.Itoa(pid), "task")
	ents, e := os.ReadDir(dir)
	if e != nil {
		if procGone(e) {
			return nil, nil
		}
		return nil, []string{"threads: " + e.Error()}
	}
	out := make([]Thread, 0, len(ents))
	var errs []string
	for _, ent := range ents {
		tid, e := strconv.Atoi(ent.Name())
		if e != nil {
			continue
		}
		p := filepath.Join(dir, ent.Name())
		b, e := os.ReadFile(filepath.Join(p, "stat"))
		if e != nil {
			if !procGone(e) {
				errs = append(errs, fmt.Sprintf("thread %d stat: %v", tid, e))
			}
			continue
		}
		st, e := proc.ParseStat(string(b))
		if e != nil {
			errs = append(errs, fmt.Sprintf("thread %d stat: %v", tid, e))
			continue
		}
		th := Thread{TID: tid, State: st.State}
		if st.State != "R" {
			if b, e := os.ReadFile(filepath.Join(p, "wchan")); e == nil {
				th.Wchan = strings.TrimSpace(string(b))
			} else if !procGone(e) {
				errs = append(errs, fmt.Sprintf("thread %d wchan: %v", tid, e))
			}
		}
		out = append(out, th)
	}
	return out, errs
}

func readPSI(root string) (map[string]string, []string) {
	out := map[string]string{}
	var errs []string
	for _, n := range []string{"cpu", "io", "memory"} {
		b, e := os.ReadFile(filepath.Join(root, "pressure", n))
		if e == nil {
			out[n] = string(b)
		} else {
			errs = append(errs, fmt.Sprintf("pressure/%s: %v", n, e))
		}
	}
	return out, errs
}
func defaultJournalDir() (string, error) {
	machineID, err := os.ReadFile("/etc/machine-id")
	if err != nil {
		return "", fmt.Errorf("read machine id: %w", err)
	}
	id := strings.TrimSpace(string(machineID))
	if id == "" {
		return "", fmt.Errorf("machine id is empty")
	}
	return filepath.Join("/var/log/journal", id), nil
}

// userJournalFile — файл журнала пользователя: user-<uid>.journal и его архивы user-<uid>@….journal[~].
func userJournalFile(name string) bool {
	rest, ok := strings.CutPrefix(name, "user-")
	if !ok {
		return false
	}
	digits := 0
	for digits < len(rest) && rest[digits] >= '0' && rest[digits] <= '9' {
		digits++
	}
	return digits > 0 && strings.Contains(rest[digits:], ".journal")
}

// systemJournalFile — файл системного журнала (там и сообщения ядра): system.journal и архивы system@….journal[~].
func systemJournalFile(name string) bool {
	return name == "system.journal" || (strings.HasPrefix(name, "system@") && strings.Contains(name, ".journal"))
}

// freshJournalFiles — файлы журнала, изменённые не раньше начала окна: запись в окне есть только в них. journalctl без
// --file открывает все файлы каталога (на машине 66, 4 ГБ) и при холодном кэше читает сотни мегабайт (замер 01.11:
// -k по всем файлам — 559 МБ с диска, по свежим — 2,3 МБ).
func freshJournalFiles(dir string, windowStart time.Time, match func(string) bool) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("read journal directory %s: %w", dir, err)
	}
	var files []string
	for _, entry := range entries {
		name := entry.Name()
		if !match(name) {
			continue
		}
		// Активный файл (без @) берём всегда: в него пишут через mmap, и mtime отстаёт от записи (замер 01.11 —
		// до 2,1 с при запасе окна 5 с); по mtime отбираются только архивы, их mtime — момент ротации.
		if strings.Contains(name, "@") {
			info, err := entry.Info()
			if err != nil {
				return nil, fmt.Errorf("stat journal file %s: %w", filepath.Join(dir, name), err)
			}
			if info.ModTime().Before(windowStart) {
				continue
			}
		}
		files = append(files, filepath.Join(dir, name))
	}
	sort.Strings(files)
	return files, nil
}

func journalWindow(ctx context.Context, start, end time.Time, journalDir, journalDirError string) []string {
	windowStart := start.Add(-5 * time.Second)
	from := windowStart.Format("2006-01-02 15:04:05")
	to := end.Add(5 * time.Second).Format("2006-01-02 15:04:05")
	var files []string
	var fileErr error
	if journalDirError != "" {
		fileErr = fmt.Errorf("journal directory unavailable: %s", journalDirError)
	} else {
		files, fileErr = freshJournalFiles(journalDir, windowStart, userJournalFile)
	}
	userUnitFlag := "-u"
	if len(files) > 0 {
		userUnitFlag = "--user-unit"
	}
	args := []string{"-o", "short-iso-precise", "--since", from, "--until", to, userUnitFlag, "plasma-kwin_wayland.service", userUnitFlag, "plasma-plasmashell.service", "--no-pager"}
	if len(files) == 0 {
		args = append([]string{"--user"}, args...)
	} else {
		for i := len(files) - 1; i >= 0; i-- {
			args = append([]string{"--file=" + files[i]}, args...)
		}
	}
	cmd := exec.CommandContext(ctx, "journalctl", args...)
	cmd.WaitDelay = 2 * time.Second
	a, err := cmd.Output()
	if err != nil {
		a = []byte("journalctl user error: " + err.Error())
	}
	kernel, kernelNote := kernelJournalWindow(ctx, from, to, windowStart, journalDir, journalDirError)
	lines := append(nonemptyLines(a), kernel...)
	if kernelNote != "" {
		lines = append([]string{kernelNote}, lines...)
	}
	if fileErr != nil {
		lines = append([]string{"journal user fallback: " + fileErr.Error()}, lines...)
	} else if len(files) == 0 {
		lines = append([]string{"journal user fallback: no fresh user journal files in " + journalDir}, lines...)
	}
	return lines
}

// kernelGPU — строки ядра о графике; фильтр в Go, а не journalctl --grep: тот выходит с кодом 1, когда совпадений нет,
// и пустое окно выглядело ошибкой (335 из 339 журналов срезов 01.11). Регистр не важен, как у --grep со строчным образцом.
var kernelGPU = regexp.MustCompile(`(?i)i915|drm`)

// kernelJournalWindow — сообщения ядра о графике в окне, по свежим файлам системного журнала; без них — по всем файлам
// с пометкой отката. Вторым — строка-пометка (откат, ошибка) или пусто.
func kernelJournalWindow(ctx context.Context, from, to string, windowStart time.Time, journalDir, journalDirError string) ([]string, string) {
	args := []string{"-k", "-o", "short-iso-precise", "--since", from, "--until", to, "--no-pager"}
	note := ""
	if journalDirError != "" {
		note = "journal kernel fallback: journal directory unavailable: " + journalDirError
	} else if files, err := freshJournalFiles(journalDir, windowStart, systemJournalFile); err != nil {
		note = "journal kernel fallback: " + err.Error()
	} else if len(files) == 0 {
		note = "journal kernel fallback: no fresh system journal files in " + journalDir
	} else {
		for i := len(files) - 1; i >= 0; i-- {
			args = append([]string{"--file=" + files[i]}, args...)
		}
	}
	cmd := exec.CommandContext(ctx, "journalctl", args...)
	cmd.WaitDelay = 2 * time.Second
	out, err := cmd.Output()
	if err != nil {
		msg := "journalctl kernel error: " + err.Error()
		if note != "" {
			msg = note + "; " + msg
		}
		return nil, msg
	}
	var lines []string
	for _, line := range nonemptyLines(out) {
		if kernelGPU.MatchString(line) {
			lines = append(lines, line)
		}
	}
	return lines, note
}

func nonemptyLines(data []byte) []string {
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" {
		return nil
	}
	return strings.Split(trimmed, "\n")
}

// scanTop обходит процессы; force — мимо секундного предела и со счётчиками CPU, даже если пора искать цели.
func (w *Watcher) scanTop(force bool) error {
	now := w.now()
	collectTargets := len(w.PIDs) == 0 && (w.lastDiscover.IsZero() || now.Sub(w.lastDiscover) >= w.Config.Rediscover.D())
	if !force && !collectTargets && !w.lastTop.IsZero() && now.Sub(w.lastTop) < time.Second {
		return nil
	}
	w.lastTop = now
	next, nextStart, nextComm, targets, err := w.readTopProcesses(collectTargets, force || w.topTracking || !collectTargets)
	if err != nil {
		return err
	}
	if collectTargets {
		w.scannedTargets = targets
	}
	for pid, f := range w.topFiles {
		if _, ok := next[pid]; !ok {
			f.close()
			delete(w.topFiles, pid)
		}
	}
	w.top = next
	w.topStart = nextStart
	w.topComm = nextComm
	return nil
}

func (w *Watcher) readTopProcesses(collectTargets, counters bool) (map[int]uint64, map[int]uint64, map[int]string, map[int]Target, error) {
	ents, e := os.ReadDir(w.ProcRoot)
	if e != nil {
		return nil, nil, nil, nil, fmt.Errorf("перечитать proc для top: %w", e)
	}
	next := map[int]uint64{}
	nextStart := map[int]uint64{}
	nextComm := map[int]string{}
	var targets map[int]Target
	if collectTargets {
		targets = map[int]Target{}
	}
	for _, ent := range ents {
		pid, e := strconv.Atoi(ent.Name())
		if e != nil {
			continue
		}
		var b []byte
		var ok bool
		var err error
		if !counters {
			b, ok, err = w.readTargetStat(pid, ent.Name())
		} else {
			b, ok, err = w.readTopStat(pid, ent.Name())
		}
		if err != nil {
			return nil, nil, nil, nil, err
		}
		if !ok {
			continue
		}
		if collectTargets {
			target, err := w.targetFromStat(pid, ent.Name(), b)
			if err != nil {
				return nil, nil, nil, nil, err
			}
			if target.PID != 0 {
				targets[pid] = target
			}
		}
		// Outside an episode, the scan exists only to rediscover targets. CPU
		// baselines are reset when an episode starts, so parsing and retaining
		// counters for every process here only adds work to the steady-state poll.
		if !counters {
			continue
		}
		total, start, err := parseTopStat(pid, b)
		if err != nil {
			return nil, nil, nil, nil, err
		}
		if old, ok := w.top[pid]; ok && w.topStart[pid] == start && total >= old {
			nextComm[pid] = w.topComm[pid]
		} else {
			nextComm[pid] = statComm(b)
		}
		next[pid] = total
		nextStart[pid] = start
	}
	return next, nextStart, nextComm, targets, nil
}

func (w *Watcher) readTargetStat(pid int, dir string) ([]byte, bool, error) {
	if w.targetStatBuf == nil {
		w.targetStatBuf = make([]byte, 2048)
	}
	f, err := os.Open(filepath.Join(w.ProcRoot, dir, "stat"))
	if err != nil {
		if procUnreadable(err) {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("открыть stat pid=%d для поиска целей: %w", pid, err)
	}
	n, err := unix.Pread(int(f.Fd()), w.targetStatBuf, 0)
	_ = f.Close()
	if err != nil {
		if procUnreadable(err) {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("прочитать stat pid=%d для поиска целей: %w", pid, err)
	}
	if n == 0 {
		return nil, false, nil
	}
	return w.targetStatBuf[:n], true, nil
}

func (w *Watcher) readTopStat(pid int, dir string) ([]byte, bool, error) {
	f := w.topFiles[pid]
	if f == nil {
		var err error
		f, err = open(filepath.Join(w.ProcRoot, dir, "stat"))
		if err != nil {
			if procUnreadable(err) {
				return nil, false, nil
			}
			return nil, false, fmt.Errorf("открыть stat pid=%d для top: %w", pid, err)
		}
		w.topFiles[pid] = f
	}
	b, err := f.read()
	if err == nil && len(b) > 0 {
		return b, true, nil
	}
	f.close()
	delete(w.topFiles, pid)
	if err == nil || procUnreadable(err) {
		return nil, false, nil
	}
	return nil, false, fmt.Errorf("прочитать stat pid=%d для top: %w", pid, err)
}

func parseTopStat(pid int, data []byte) (uint64, uint64, error) {
	right := bytes.LastIndexByte(data, ')')
	if right < 0 || right+1 >= len(data) {
		return 0, 0, fmt.Errorf("разобрать stat pid=%d для top: нет закрывающей скобки comm", pid)
	}
	fields := data[right+1:]
	var cpu uint64
	var start uint64
	for index := 0; index <= 19; index++ {
		field, rest, ok := nextField(fields)
		if !ok {
			return 0, 0, fmt.Errorf("stat pid=%d для top: не хватает полей", pid)
		}
		fields = rest
		if index == 11 || index == 12 || index == 19 {
			value, err := parseDecimal(field)
			if err != nil {
				return 0, 0, fmt.Errorf("stat pid=%d для top, поле %d: %w", pid, index, err)
			}
			if index == 19 {
				start = value
			} else {
				cpu += value
			}
		}
	}
	return cpu, start, nil
}
func (w *Watcher) load() (retErr error) {
	if err := os.MkdirAll(filepath.Join(w.Dir, "slices"), DirectoryMode); err != nil {
		return fmt.Errorf("создать каталог файлов срезов: %w", err)
	}
	lock, err := w.lockSlices()
	if err != nil {
		return err
	}
	defer func() { retErr = errors.Join(retErr, unlockSlices(lock)) }()
	if err := w.migrateSingleFileDocument(); err != nil {
		return err
	}
	if err := w.readSuppressed(); err != nil {
		return err
	}
	items, err := readSlices(w.Dir, true, time.Time{})
	if err != nil {
		return err
	}
	w.document.Slices = append(w.document.Slices, items...)
	w.document.Version = 1
	w.document.Sleeps = []SleepStat{}
	sort.Slice(w.document.Slices, func(i, j int) bool { return w.document.Slices[i].Start.Before(w.document.Slices[j].Start) })
	w.baseSuppressed = w.document.Suppressed
	w.storageLoaded = true
	if err := w.refreshStoredSizes(); err != nil {
		return err
	}
	return nil
}

func (w *Watcher) migrateSingleFileDocument() error {
	path := filepath.Join(w.Dir, "slices.json")
	doc, found, err := readSingleFileDocument(path)
	if err != nil || !found {
		return err
	}
	if doc.Version != 1 {
		return fmt.Errorf("неподдерживаемая версия gui slices: %d", doc.Version)
	}
	for i := range doc.Slices {
		item := &doc.Slices[i]
		if item.ID == "" {
			item.ID = stableSliceID(*item)
		}
		if err := writeSliceIfMissing(w.Dir, item); err != nil {
			return err
		}
	}
	if count, found, err := readSuppressed(w.Dir); err != nil {
		return err
	} else if found {
		doc.Suppressed = max(doc.Suppressed, count)
	}
	if err := writeSuppressed(w.Dir, doc.Suppressed); err != nil {
		return err
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("удалить старый файл срезов %s: %w", path, err)
	}
	return nil
}

func readSingleFileDocument(path string) (Document, bool, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return Document{}, false, nil
	}
	if err != nil {
		return Document{}, false, fmt.Errorf("прочитать %s: %w", path, err)
	}
	var doc Document
	if err := json.Unmarshal(b, &doc); err != nil {
		return Document{}, false, fmt.Errorf("разобрать %s: %w", path, err)
	}
	for i := range doc.Slices {
		for j := range doc.Slices[i].Samples {
			doc.Slices[i].Samples[j].At = doc.Slices[i].Start.Add(time.Duration(doc.Slices[i].Samples[j].AtMS) * time.Millisecond)
		}
	}
	return doc, true, nil
}

func readSlices(dir string, metadataOnly bool, since time.Time) ([]Slice, error) {
	root := filepath.Join(dir, "slices")
	entries, err := os.ReadDir(root)
	if errors.Is(err, os.ErrNotExist) {
		return []Slice{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("прочитать каталог срезов: %w", err)
	}
	var cutoff time.Time
	if !since.IsZero() {
		// End is set when the atomic file is written, so both values come from
		// the same wall clock at the same moment. Only a backward clock step
		// over a day can hide a slice.
		cutoff = since.Add(-24 * time.Hour)
	}
	items := make([]Slice, 0, len(entries))
	for _, ent := range entries {
		if ent.IsDir() || !strings.HasSuffix(ent.Name(), ".json") {
			continue
		}
		if !cutoff.IsZero() {
			info, err := ent.Info()
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				return nil, fmt.Errorf("получить время %s: %w", filepath.Join(root, ent.Name()), err)
			}
			if info.ModTime().Before(cutoff) {
				continue
			}
		}
		path := filepath.Join(root, ent.Name())
		b, err := os.ReadFile(path)
		if errors.Is(err, os.ErrNotExist) { // отчёт читает без блокировки: срез удалила чистка демона после ReadDir
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("прочитать %s: %w", path, err)
		}
		var item Slice
		if err := json.Unmarshal(b, &item); err != nil {
			return nil, fmt.Errorf("разобрать %s: %w", path, err)
		}
		if metadataOnly {
			item = sliceMetadata(item)
		} else {
			for i := range item.Samples {
				item.Samples[i].At = item.Start.Add(time.Duration(item.Samples[i].AtMS) * time.Millisecond)
			}
		}
		items = append(items, item)
	}
	return items, nil
}

// Сводки нужны для склейки, часового лимита и чистки; подробности остаются в файле.
func sliceMetadata(item Slice) Slice {
	item.Samples = nil
	item.Threads = nil
	item.Journal = nil
	item.PSI = nil
	item.Top = nil
	item.Errors = nil
	item.metadataOnly = true
	return item
}

func (w *Watcher) compactSlices() {
	for i := range w.document.Slices {
		item := &w.document.Slices[i]
		if !item.metadataOnly && !w.dirtySlices[item.ID] {
			*item = sliceMetadata(*item)
		}
	}
}

// unionErrors — ошибки a, затем новые из b и extra, без повторов, в порядке появления.
func unionErrors(a, b []string, extra string) []string {
	if len(b) == 0 && extra == "" {
		return a
	}
	out := make([]string, 0, len(a)+len(b)+1)
	seen := make(map[string]bool, cap(out))
	for _, list := range [][]string{a, b, {extra}} {
		for _, e := range list {
			if e != "" && !seen[e] {
				seen[e] = true
				out = append(out, e)
			}
		}
	}
	return out
}

// loadSliceContents дочитывает сокращённый срез с диска. Файл удалили мимо
// демона — прежние подробности потеряны: срез дописывается со сводкой и
// новыми выборками, а lost — строка для его ошибок (отчёт её покажет);
// наблюдатель из-за этого не обрывается.
func (w *Watcher) loadSliceContents(item *Slice) (lost string, err error) {
	if !item.metadataOnly {
		return "", nil
	}
	path := slicePath(w.Dir, item.ID)
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		item.metadataOnly = false
		return "файл среза пропал до дополнения, прежние выборки потеряны: " + path, nil
	}
	if err != nil {
		return "", fmt.Errorf("прочитать %s: %w", path, err)
	}
	var full Slice
	if err := json.Unmarshal(b, &full); err != nil {
		return "", fmt.Errorf("разобрать %s: %w", path, err)
	}
	for i := range full.Samples {
		full.Samples[i].At = full.Start.Add(time.Duration(full.Samples[i].AtMS) * time.Millisecond)
	}
	*item = full
	return "", nil
}

func writeSliceIfMissing(dir string, item *Slice) error {
	path := slicePath(dir, item.ID)
	if _, err := os.Stat(path); err == nil {
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("проверить срез %s: %w", path, err)
	}
	if err := writeJSONAtomic(path, item); err != nil {
		return fmt.Errorf("сохранить мигрированный срез %s: %w", path, err)
	}
	return nil
}

func readSuppressed(dir string) (int, bool, error) {
	path := suppressedPath(dir)
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("прочитать %s: %w", path, err)
	}
	var count int
	if err := json.Unmarshal(b, &count); err != nil {
		return 0, false, fmt.Errorf("разобрать %s: %w", path, err)
	}
	return count, true, nil
}

func (w *Watcher) readSuppressed() error {
	count, found, err := readSuppressed(w.Dir)
	if err != nil {
		return err
	}
	if found {
		w.document.Suppressed = count
	}
	return nil
}

func slicePath(dir, id string) string  { return filepath.Join(dir, "slices", id+".json") }
func suppressedPath(dir string) string { return filepath.Join(dir, "suppressed.json") }

func (w *Watcher) markSliceDirty(id string) {
	if id != "" {
		if w.dirtySlices == nil {
			w.dirtySlices = map[string]bool{}
		}
		w.dirtySlices[id] = true
	}
}

func (w *Watcher) assignSliceID(item *Slice) error {
	if item.ID != "" {
		return nil
	}
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return fmt.Errorf("создать id среза: %w", err)
	}
	item.ID = hex.EncodeToString(id[:])
	return nil
}

func stableSliceID(item Slice) string {
	identity := fmt.Sprintf("%d:%s|%d|%d:%s|%s", len(item.Target), item.Target, item.PID, len(item.Kind), item.Kind, item.Start.UTC().Format(time.RFC3339Nano))
	sum := sha256.Sum256([]byte(identity))
	return hex.EncodeToString(sum[:])
}

func (w *Watcher) lockSlices() (*os.File, error) {
	lock, err := os.OpenFile(filepath.Join(w.Dir, "slices.lock"), os.O_CREATE|os.O_RDWR, privateFileMode)
	if err != nil {
		return nil, fmt.Errorf("открыть блокировку gui: %w", err)
	}
	if err = unix.Flock(int(lock.Fd()), unix.LOCK_EX); err != nil {
		_ = lock.Close()
		return nil, fmt.Errorf("заблокировать срезы gui: %w", err)
	}
	return lock, nil
}

func unlockSlices(lock *os.File) error {
	return errors.Join(unix.Flock(int(lock.Fd()), unix.LOCK_UN), lock.Close())
}

func writeJSONAtomic(path string, value any) error {
	b, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return fmt.Errorf("сериализовать %s: %w", path, err)
	}
	tmp := fmt.Sprintf("%s-%d.tmp", path, os.Getpid())
	if err = os.WriteFile(tmp, b, privateFileMode); err != nil {
		return fmt.Errorf("записать %s: %w", tmp, err)
	}
	if err = os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("переименовать %s: %w", path, err)
	}
	return nil
}

func writeSuppressed(dir string, count int) error { return writeJSONAtomic(suppressedPath(dir), count) }

func (w *Watcher) save() (retErr error) {
	if err := os.MkdirAll(w.Dir, DirectoryMode); err != nil {
		return fmt.Errorf("создать каталог gui: %w", err)
	}
	if err := os.MkdirAll(filepath.Join(w.Dir, "slices"), DirectoryMode); err != nil {
		return fmt.Errorf("создать каталог файлов срезов: %w", err)
	}
	legacyExists := false
	if _, statErr := os.Stat(filepath.Join(w.Dir, "slices.json")); statErr == nil {
		legacyExists = true
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return fmt.Errorf("проверить старый файл срезов: %w", statErr)
	}
	lock, err := w.lockSlices()
	if err != nil {
		return err
	}
	defer func() { retErr = errors.Join(retErr, unlockSlices(lock)) }()
	if err := w.saveSuppressed(); err != nil {
		return err
	}
	if err := w.saveDirtySlices(legacyExists); err != nil {
		return err
	}
	if err := w.prune(); err != nil {
		return err
	}
	w.baseSuppressed = w.document.Suppressed
	w.dirtySlices = map[string]bool{}
	w.storageLoaded = true
	return nil
}

func (w *Watcher) saveSuppressed() error {
	disk, _, err := readSuppressed(w.Dir)
	if err != nil {
		return err
	}
	delta := max(w.document.Suppressed-w.baseSuppressed, 0)
	w.document.Suppressed = disk + delta
	if delta > 0 {
		if err := writeSuppressed(w.Dir, w.document.Suppressed); err != nil {
			return err
		}
		return w.trackStoredPath(suppressedPath(w.Dir))
	}
	return nil
}

func (w *Watcher) saveDirtySlices(wholeFileExists bool) error {
	for i := range w.document.Slices {
		item := &w.document.Slices[i]
		if err := w.assignSliceID(item); err != nil {
			return err
		}
		shouldSave, err := w.shouldSaveSlice(item.ID, wholeFileExists)
		if err != nil {
			return err
		}
		if !shouldSave {
			continue
		}
		if err := w.mergeDiskSlice(item); err != nil {
			return err
		}
		if err := writeJSONAtomic(slicePath(w.Dir, item.ID), item); err != nil {
			return err
		}
		if err := w.trackStoredPath(slicePath(w.Dir, item.ID)); err != nil {
			return err
		}
	}
	return nil
}

func (w *Watcher) shouldSaveSlice(id string, wholeFileExists bool) (bool, error) {
	if w.dirtySlices[id] {
		return true, nil
	}
	if w.storageLoaded || wholeFileExists {
		return false, nil
	}
	_, err := os.Stat(slicePath(w.Dir, id))
	if errors.Is(err, os.ErrNotExist) {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("проверить срез %s: %w", slicePath(w.Dir, id), err)
	}
	return true, nil
}

func (w *Watcher) mergeDiskSlice(item *Slice) error {
	path := slicePath(w.Dir, item.ID)
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("прочитать %s: %w", path, err)
	}
	var old Slice
	if err := json.Unmarshal(b, &old); err != nil {
		return fmt.Errorf("разобрать %s: %w", path, err)
	}
	if old.End.After(item.End) {
		errs := item.Errors
		*item = old
		item.Errors = unionErrors(old.Errors, errs, "")
	} else {
		item.Errors = unionErrors(old.Errors, item.Errors, "")
		item.Merged = max(item.Merged, old.Merged)
		item.Samples = dedupeSamples(append(old.Samples, item.Samples...))
	}
	return nil
}

func (w *Watcher) saveSleeps() error {
	byDate := map[string][]SleepStat{}
	for _, s := range w.sleepStats {
		byDate[s.Date] = append(byDate[s.Date], *s)
	}
	for date, stats := range byDate {
		b, err := json.MarshalIndent(stats, "", "  ")
		if err != nil {
			return fmt.Errorf("сериализовать статистику сна: %w", err)
		}
		p := filepath.Join(w.Dir, "sleeps-"+date+".json")
		if err = os.WriteFile(p, b, privateFileMode); err != nil {
			return fmt.Errorf("сохранить статистику сна: %w", err)
		}
		if err := w.trackStoredPath(p); err != nil {
			return err
		}
	}
	entries, err := os.ReadDir(w.Dir)
	if err != nil {
		return fmt.Errorf("прочитать каталог статистики сна: %w", err)
	}
	cut := w.now().Add(-w.Config.Keep.D()).Format("2006-01-02")
	for _, ent := range entries {
		n := ent.Name()
		if strings.HasPrefix(n, "sleeps-") && strings.HasSuffix(n, ".json") {
			d := strings.TrimSuffix(strings.TrimPrefix(n, "sleeps-"), ".json")
			if d < cut {
				if err := os.Remove(filepath.Join(w.Dir, n)); err != nil && !errors.Is(err, os.ErrNotExist) {
					return fmt.Errorf("удалить старую статистику сна: %w", err)
				}
				w.forgetStoredPath(filepath.Join(w.Dir, n))
			}
		}
	}
	return nil
}
func (w *Watcher) prune() error {
	now := w.now()
	if err := w.pruneByKeep(now); err != nil {
		return err
	}
	w.storageMu.Lock()
	needsScan := w.storedSizes == nil || w.lastStoredSizeScan.IsZero() || !now.Before(w.lastStoredSizeScan.Add(storedSizeScanInterval))
	w.storageMu.Unlock()
	if needsScan {
		if err := w.refreshStoredSizes(); err != nil {
			return err
		}
	}
	if !w.lastMaxBytesCheck.IsZero() && now.Before(w.lastMaxBytesCheck.Add(time.Minute)) {
		return nil
	}
	if err := w.pruneByMaxBytes(); err != nil {
		return err
	}
	w.lastMaxBytesCheck = now
	return nil
}

func (w *Watcher) pruneByKeep(now time.Time) error {
	kept := make([]Slice, 0, len(w.document.Slices))
	for i := range w.document.Slices {
		item := &w.document.Slices[i]
		if !item.End.After(now.Add(-w.Config.Keep.D())) {
			if err := removeSliceFiles(w.Dir, item.ID); err != nil {
				return err
			}
			if err := os.Remove(filepath.Join(w.Dir, "journal-"+item.ID+".json")); err != nil && !errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("удалить journal среза %s: %w", item.ID, err)
			}
			w.forgetStoredPath(slicePath(w.Dir, item.ID))
			w.forgetStoredPath(filepath.Join(w.Dir, "journal-"+item.ID+".json"))
			delete(w.dirtySlices, item.ID)
			continue
		}
		kept = append(kept, *item)
	}
	w.document.Slices = kept
	sort.Slice(w.document.Slices, func(i, j int) bool { return w.document.Slices[i].Start.Before(w.document.Slices[j].Start) })
	return nil
}

func (w *Watcher) pruneByMaxBytes() error {
	w.storageMu.Lock()
	needsScan := w.storedSizes == nil
	w.storageMu.Unlock()
	if needsScan {
		if err := w.refreshStoredSizes(); err != nil {
			return err
		}
	}
	size, _ := w.cachedStoredSizes()
	if size <= w.Config.MaxBytes {
		return nil
	}
	// Удаление допустимо только после сверки с диском: файлы мог изменить другой процесс.
	if err := w.refreshStoredSizes(); err != nil {
		return err
	}
	size, files := w.cachedStoredSizes()
	return w.removeOldestUntilWithinLimit(size, files)
}

func (w *Watcher) scanStoredFiles() (int64, map[string]int64, error) {
	entries, err := os.ReadDir(w.Dir)
	if err != nil {
		return 0, nil, fmt.Errorf("прочитать каталог gui для очистки: %w", err)
	}
	size := int64(0)
	all := make(map[string]int64)
	for _, ent := range entries {
		if ent.Name() == "slices.json" {
			continue
		}
		info, err := w.storedEntryInfo(ent)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return 0, nil, fmt.Errorf("получить размер %s: %w", ent.Name(), err)
		}
		if info.Mode().IsRegular() {
			path := filepath.Join(w.Dir, ent.Name())
			// Журнал пишут после конца среза: старше Keep — среза уже нет, и ротация по срезам журнал не найдёт.
			if strings.HasPrefix(ent.Name(), "journal-") && info.ModTime().Before(w.now().Add(-w.Config.Keep.D())) {
				if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
					return 0, nil, fmt.Errorf("удалить журнал без среза: %w", err)
				}
				continue
			}
			size += info.Size()
			all[path] = info.Size()
		}
	}
	entries, err = os.ReadDir(filepath.Join(w.Dir, "slices"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return 0, nil, fmt.Errorf("прочитать каталог файлов срезов: %w", err)
	}
	for _, ent := range entries {
		info, err := w.storedEntryInfo(ent)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return 0, nil, fmt.Errorf("получить размер slices/%s: %w", ent.Name(), err)
		}
		if info.Mode().IsRegular() {
			size += info.Size()
			all[filepath.Join(w.Dir, "slices", ent.Name())] = info.Size()
		}
	}
	return size, all, nil
}

func (w *Watcher) storedEntryInfo(ent os.DirEntry) (os.FileInfo, error) {
	if w.fileInfo != nil {
		return w.fileInfo(ent)
	}
	return ent.Info()
}

func (w *Watcher) cachedStoredSizes() (int64, map[string]int64) {
	w.storageMu.Lock()
	defer w.storageMu.Unlock()
	files := make(map[string]int64)
	for path, n := range w.storedSizes {
		if id, ok := storedSliceID(w.Dir, path); ok {
			files[id] = n
		}
	}
	return w.storedSizeTotal, files
}

func storedSliceID(dir, path string) (string, bool) {
	if !strings.HasPrefix(path, filepath.Join(dir, "slices")+string(os.PathSeparator)) || !strings.HasSuffix(path, ".json") {
		return "", false
	}
	return strings.TrimSuffix(filepath.Base(path), ".json"), true
}

func (w *Watcher) refreshStoredSizes() error {
	w.storageMu.Lock()
	defer w.storageMu.Unlock()
	total, files, err := w.scanStoredFiles()
	if err != nil {
		return err
	}
	w.storedSizes, w.storedSizeTotal, w.lastStoredSizeScan = files, total, w.now()
	return nil
}

func (w *Watcher) trackStoredPath(path string) error {
	stat := w.fileStat
	if stat == nil {
		stat = os.Stat
	}
	info, err := stat(path)
	if errors.Is(err, os.ErrNotExist) {
		w.forgetStoredPath(path)
		return nil
	}
	if err != nil {
		return fmt.Errorf("получить размер %s после записи: %w", path, err)
	}
	if !info.Mode().IsRegular() {
		return nil
	}
	w.storageMu.Lock()
	if w.storedSizes == nil {
		w.storedSizes = make(map[string]int64)
	}
	if old, ok := w.storedSizes[path]; ok {
		w.storedSizeTotal -= old
	}
	w.storedSizes[path] = info.Size()
	w.storedSizeTotal += info.Size()
	w.storageMu.Unlock()
	return nil
}

func (w *Watcher) forgetStoredPath(path string) {
	w.storageMu.Lock()
	if old, ok := w.storedSizes[path]; ok {
		w.storedSizeTotal -= old
		delete(w.storedSizes, path)
	}
	w.storageMu.Unlock()
}

func (w *Watcher) removeOldestUntilWithinLimit(size int64, files map[string]int64) error {
	if size <= w.Config.MaxBytes { // в пределах: не читаем содержимое срезов; его читаем только при переполнении.
		return nil
	}
	candidates, err := w.oldestSliceFiles(files)
	if err != nil {
		return err
	}
	pruneTarget := w.Config.MaxBytes - w.Config.MaxBytes/10
	for size > pruneTarget && len(candidates) > 0 {
		item := candidates[0]
		candidates = candidates[1:]
		if n, ok := files[item.id]; ok {
			size -= n
			delete(files, item.id)
		}
		journal := filepath.Join(w.Dir, "journal-"+item.id+".json")
		if info, err := os.Stat(journal); err == nil {
			size -= info.Size()
		}
		if err := removeSliceFiles(w.Dir, item.id); err != nil {
			return err
		}
		w.forgetStoredPath(slicePath(w.Dir, item.id))
		delete(w.dirtySlices, item.id)
		if err := os.Remove(journal); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("удалить journal %s: %w", journal, err)
		}
		w.forgetStoredPath(journal)
		kept := w.document.Slices[:0]
		for i := range w.document.Slices {
			if w.document.Slices[i].ID != item.id {
				kept = append(kept, w.document.Slices[i])
			}
		}
		w.document.Slices = kept
	}
	if size > w.Config.MaxBytes {
		return fmt.Errorf("gui max_bytes=%d меньше размера файлов %d", w.Config.MaxBytes, size)
	}
	return nil
}

type slicePruneCandidate struct {
	id           string
	start, mtime time.Time
}

func (w *Watcher) oldestSliceFiles(files map[string]int64) ([]slicePruneCandidate, error) {
	entries, err := os.ReadDir(filepath.Join(w.Dir, "slices"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("прочитать каталог файлов срезов для очистки: %w", err)
	}
	candidates := make([]slicePruneCandidate, 0, len(files))
	for _, ent := range entries {
		if ent.IsDir() || !strings.HasSuffix(ent.Name(), ".json") {
			continue
		}
		info, err := ent.Info()
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("получить время slices/%s: %w", ent.Name(), err)
		}
		path := filepath.Join(w.Dir, "slices", ent.Name())
		b, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("прочитать %s для очистки: %w", path, err)
		}
		var item Slice
		if err := json.Unmarshal(b, &item); err != nil {
			return nil, fmt.Errorf("разобрать %s для очистки: %w", path, err)
		}
		start := item.Start
		if start.IsZero() {
			start = item.End
		}
		if start.IsZero() {
			start = info.ModTime()
		}
		candidates = append(candidates, slicePruneCandidate{strings.TrimSuffix(ent.Name(), ".json"), start, info.ModTime()})
	}
	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].start.Equal(candidates[j].start) {
			if candidates[i].mtime.Equal(candidates[j].mtime) {
				return candidates[i].id < candidates[j].id
			}
			return candidates[i].mtime.Before(candidates[j].mtime)
		}
		return candidates[i].start.Before(candidates[j].start)
	})
	return candidates, nil
}

func removeSliceFiles(dir, id string) error {
	if id == "" {
		return nil
	}
	if err := os.Remove(slicePath(dir, id)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("удалить срез %s: %w", slicePath(dir, id), err)
	}
	return nil
}

func ReadReport(dir string, since time.Time) (Document, error) {
	return readReport(dir, since, nil)
}

func readReport(dir string, since time.Time, until *time.Time) (Document, error) {
	d := Document{Version: 1, Slices: []Slice{}, Sleeps: []SleepStat{}}
	whole, wholeFound, err := readSingleFileDocument(filepath.Join(dir, "slices.json"))
	if err != nil {
		return Document{}, err
	}
	count, countFound, err := readSuppressed(dir)
	if err != nil {
		return Document{}, err
	}
	if countFound {
		d.Suppressed = count
	} else if wholeFound {
		d.Suppressed = whole.Suppressed
	}
	if wholeFound {
		for i := range whole.Slices {
			if whole.Slices[i].ID == "" {
				whole.Slices[i].ID = stableSliceID(whole.Slices[i])
			}
		}
		d.Slices = append(d.Slices, whole.Slices...)
	}
	items, err := readSlices(dir, false, since)
	if err != nil {
		return Document{}, err
	}
	d.Slices = append(d.Slices, items...)
	seen := make(map[string]bool, len(d.Slices))
	deduped := d.Slices[:0]
	for i := range d.Slices {
		item := &d.Slices[i]
		if item.ID == "" {
			item.ID = stableSliceID(*item)
		}
		if seen[item.ID] {
			continue
		}
		seen[item.ID] = true
		deduped = append(deduped, *item)
	}
	d.Slices = deduped
	if err := filterReportSlices(&d, dir, since, until); err != nil {
		return Document{}, err
	}
	d.Sleeps, err = readSleepReport(dir, since, until)
	if err != nil {
		return Document{}, err
	}
	return d, nil
}

// ReadReportWindow returns interface slices whose start falls in [since, until).
func ReadReportWindow(dir string, since, until time.Time) (Document, error) {
	return readReport(dir, since, &until)
}

func filterReportSlices(d *Document, dir string, since time.Time, until *time.Time) error {
	out := d.Slices[:0]
	for i := range d.Slices {
		s := &d.Slices[i]
		if !s.End.After(since) || (until != nil && !iowatch.InWindow(s.Start, since, *until)) {
			continue
		}
		out = append(out, *s)
	}
	d.Slices = out
	sort.Slice(d.Slices, func(i, j int) bool { return d.Slices[i].Start.Before(d.Slices[j].Start) })
	return attachSliceJournals(d, dir)
}

func attachSliceJournals(d *Document, dir string) error {
	for i := range d.Slices {
		if d.Slices[i].ID == "" {
			continue
		}
		path := filepath.Join(dir, "journal-"+d.Slices[i].ID+".json")
		jb, err := os.ReadFile(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return fmt.Errorf("прочитать %s: %w", path, err)
		}
		if err := json.Unmarshal(jb, &d.Slices[i].Journal); err != nil {
			return fmt.Errorf("разобрать %s: %w", path, err)
		}
	}
	return nil
}

func readSleepReport(dir string, since time.Time, until *time.Time) ([]SleepStat, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return []SleepStat{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("прочитать каталог статистики сна: %w", err)
	}
	stats := map[string]SleepStat{}
	throughDate := ""
	if until != nil {
		throughDate = until.Add(-time.Nanosecond).In(time.Local).Format("2006-01-02")
	}
	// Даты в sleeps-*.json — местные (watch.go: at.Format), окно сравнивается в том же поясе.
	sinceDate := since.In(time.Local).Format("2006-01-02")
	for _, ent := range entries {
		n := ent.Name()
		if !strings.HasPrefix(n, "sleeps-") || !strings.HasSuffix(n, ".json") {
			continue
		}
		b, e := os.ReadFile(filepath.Join(dir, n))
		if e != nil {
			return nil, fmt.Errorf("прочитать %s: %w", n, e)
		}
		var day []SleepStat
		if e = json.Unmarshal(b, &day); e != nil {
			return nil, fmt.Errorf("разобрать %s: %w", n, e)
		}
		for _, st := range day {
			if st.Date >= sinceDate && (throughDate == "" || st.Date <= throughDate) {
				key := st.Date + "\x00" + st.Target + "\x00" + st.Wchan
				prev := stats[key]
				if st.LongestMS > prev.LongestMS {
					prev.LongestMS = st.LongestMS
				}
				prev.Date, prev.Target, prev.Wchan = st.Date, st.Target, st.Wchan
				prev.Over500MS += st.Over500MS
				prev.Over1SMS += st.Over1SMS
				prev.Over2SMS += st.Over2SMS
				prev.Over5SMS += st.Over5SMS
				stats[key] = prev
			}
		}
	}
	sleeps := make([]SleepStat, 0, len(stats))
	for _, st := range stats {
		sleeps = append(sleeps, st)
	}
	sort.Slice(sleeps, func(i, j int) bool {
		if sleeps[i].Target != sleeps[j].Target {
			return sleeps[i].Target < sleeps[j].Target
		}
		return sleeps[i].Wchan < sleeps[j].Wchan
	})
	return sleeps, nil
}
func LongestSleep(d Document) time.Duration {
	maxSleep := time.Duration(0)
	for _, s := range d.Sleeps {
		if d := time.Duration(s.LongestMS) * time.Millisecond; d > maxSleep {
			maxSleep = d
		}
	}
	for i := range d.Slices {
		s := &d.Slices[i]
		var start, last time.Time
		var chanName string
		for j := range s.Samples {
			x := &s.Samples[j]
			at := s.Start.Add(time.Duration(x.AtMS) * time.Millisecond)
			if x.State == "S" {
				interval := Default().Interval.D()
				if s.Target == "chrome-renderer" {
					interval = Default().RendererEvery.D()
				}
				if start.IsZero() || x.Wchan != chanName || at.Sub(last) > gapLimit(interval) {
					start = at
					chanName = x.Wchan
				}
				last = at
				if dur := at.Sub(start); dur > maxSleep {
					maxSleep = dur
				}
			} else {
				start = time.Time{}
			}
		}
	}
	return maxSleep
}

// procGone — процесс или поток исчез: файл /proc пропал (ENOENT) или открыт, но процесс умер до чтения (ESRCH).
func procGone(err error) bool {
	return errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ESRCH)
}

// procUnreadable — процесс исчез или его /proc закрыт правами: для поиска целей это «не цель», а не сбой.
func procUnreadable(err error) bool {
	return procGone(err) || errors.Is(err, os.ErrPermission)
}
