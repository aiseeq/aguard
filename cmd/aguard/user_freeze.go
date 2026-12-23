package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aiseeq/aguard/internal/iowatch"
	"github.com/aiseeq/akit/v2/pressure"
	"golang.org/x/sys/unix"
)

const (
	userFreezeWindow        = 5 * time.Second
	userFreezeMerge         = 10 * time.Second
	userFreezeOverlapWindow = 20 * time.Second
	userFreezeCaseWaitLimit = 2 * time.Minute
	userFreezeRouteWait     = userFreezeOverlapWindow + userFreezeCaseWaitLimit
	// userFreezeStale — после срока маршрута и этого запаса неотправленный фриз не шлётся: демон стоял
	// или читает старый журнал, письмо задним числом не нужно. Перезапуск (секунды) фриз не теряет.
	userFreezeStale     = 10 * time.Minute
	userInputFresh      = 60 * time.Second
	userInputFuture     = 5 * time.Second // ввод после времени зависания допускается только с этим небольшим опережением
	userJournalStale    = 5 * time.Second // более старые строки журнала сохраняются с неизвестной достоверностью ввода
	userInputRescan     = time.Minute
	userFreezeDefaultMS = int64(2000)
	minLetterKeyCodes   = 4 // pseudo buttons may expose a few letters, but not a usable keyboard.
	// Linux input-event KEY_A through KEY_Z codes, used to reject power/media buttons.
	keyA = 30
	keyB = 48
	keyC = 46
	keyD = 32
	keyE = 18
	keyF = 33
	keyG = 34
	keyH = 35
	keyI = 23
	keyJ = 36
	keyK = 37
	keyL = 38
	keyM = 50
	keyN = 49
	keyO = 24
	keyP = 25
	keyQ = 16
	keyR = 19
	keyS = 31
	keyT = 20
	keyU = 22
	keyV = 47
	keyW = 17
	keyX = 45
	keyY = 21
	keyZ = 44
)

var errPSIFullTotalMissing = errors.New("PSI full total missing")

// inputObserver retains only event timestamps. Raw input_event bytes are discarded after each read.
type inputObserver struct {
	mu        sync.Mutex
	devices   map[string]int
	last      time.Time
	rescanned time.Time
	since     time.Time // наблюдение за вводом идёт отсюда: о фризе до этого момента ввод неизвестен
}

func newInputObserver() *inputObserver {
	return &inputObserver{devices: map[string]int{}}
}

func inputEventPaths(procDevices []byte) []string {
	var out []string
	for block := range strings.SplitSeq(string(procDevices), "\n\n") {
		var name, handlers, keys, rel, abs string
		for line := range strings.SplitSeq(block, "\n") {
			line = strings.TrimSpace(line)
			switch {
			case strings.HasPrefix(line, "N: Name="):
				name = strings.ToLower(line)
			case strings.HasPrefix(line, "H: Handlers="):
				handlers = strings.TrimPrefix(line, "H: Handlers=")
			case strings.HasPrefix(line, "B: KEY="):
				keys = strings.TrimPrefix(line, "B: KEY=")
			case strings.HasPrefix(line, "B: REL="):
				rel = strings.TrimPrefix(line, "B: REL=")
			case strings.HasPrefix(line, "B: ABS="):
				abs = strings.TrimPrefix(line, "B: ABS=")
			}
		}
		if isInputPseudoDevice(name) || (!hasLetterKey(keys) && !hasCapability(rel) && !(strings.Contains(name, "touchpad") && hasCapability(abs))) {
			continue
		}
		for field := range strings.FieldsSeq(handlers) {
			if strings.HasPrefix(field, "event") {
				out = append(out, filepath.Join("/dev/input", field))
			}
		}
	}
	sort.Strings(out)
	return out
}

func isInputPseudoDevice(name string) bool {
	for _, pseudo := range []string{"sleep button", "power button", "video bus", "intel hid", "pc speaker", "extra buttons"} {
		if strings.Contains(name, pseudo) {
			return true
		}
	}
	return false
}

func hasCapability(bits string) bool {
	for word := range strings.FieldsSeq(bits) {
		if value, err := strconv.ParseUint(word, 16, 64); err == nil && value != 0 {
			return true
		}
	}
	return false
}

func hasLetterKey(bits string) bool {
	words := strings.Fields(bits)
	count := 0
	for _, key := range [...]uint{keyA, keyB, keyC, keyD, keyE, keyF, keyG, keyH, keyI, keyJ, keyK, keyL, keyM, keyN, keyO, keyP, keyQ, keyR, keyS, keyT, keyU, keyV, keyW, keyX, keyY, keyZ} {
		word, bit := key/64, key%64
		word = uint(len(words)-1) - word // /proc prints bitmap words most-significant first
		if len(words) > 0 && int(word) < len(words) {
			value, err := strconv.ParseUint(words[word], 16, 64)
			if err == nil && value&(uint64(1)<<bit) != 0 {
				count++
			}
		}
	}
	return count >= minLetterKeyCodes
}

func (o *inputObserver) poll(now time.Time, procDevices []byte, scan bool) (bool, error) {
	return o.pollWith(now, procDevices, scan, unix.Open, unix.IoctlSetPointerInt)
}

type inputOpenFunc func(string, int, uint32) (int, error)
type inputClockFunc func(int, uint, int) error

type inputDeviceError struct {
	path string
	err  error
}

func (e inputDeviceError) Error() string { return fmt.Sprintf("%s: %v", e.path, e.err) }
func (e inputDeviceError) Unwrap() error { return e.err }

func (o *inputObserver) pollWith(now time.Time, procDevices []byte, scan bool, openDevice inputOpenFunc, setClock inputClockFunc) (bool, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	var pollErr error
	if scan && (o.rescanned.IsZero() || now.Sub(o.rescanned) >= userInputRescan) {
		want := map[string]bool{}
		for _, path := range inputEventPaths(procDevices) {
			want[path] = true
		}
		for path, fd := range o.devices {
			if !want[path] {
				_ = unix.Close(fd)
				delete(o.devices, path)
			}
		}
		for path := range want {
			if _, exists := o.devices[path]; exists {
				continue
			}
			fd, err := openDevice(path, unix.O_RDONLY|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
			if err == nil {
				// evdev defaults to CLOCK_REALTIME; use the observer's monotonic clock.
				if err := setClock(fd, 0x400445a0, unix.CLOCK_MONOTONIC); err != nil {
					pollErr = errors.Join(pollErr, inputDeviceError{path: path, err: fmt.Errorf("set EVIOCSCLOCKID(CLOCK_MONOTONIC): %w", err)})
					_ = unix.Close(fd)
					continue
				}
				o.devices[path] = fd
			} else {
				pollErr = errors.Join(pollErr, inputDeviceError{path: path, err: fmt.Errorf("open input device: %w", err)})
			}
		}
		o.rescanned = now
	}
	var mono unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_MONOTONIC, &mono); err != nil {
		return len(o.devices) > 0, fmt.Errorf("read monotonic clock for input events: %w", err)
	}
	monoNS := mono.Nano()
	for path, fd := range o.devices {
		last, err := readInputEvents(fd, now, monoNS, o.last)
		o.last = last
		if err != nil {
			pollErr = errors.Join(pollErr, fmt.Errorf("read input events from %s: %w", path, err))
			if closeErr := unix.Close(fd); closeErr != nil {
				pollErr = errors.Join(pollErr, fmt.Errorf("close input device %s: %w", path, closeErr))
			}
			delete(o.devices, path)
		}
	}
	return len(o.devices) > 0, pollErr
}

func (s *ioService) warnInputPoll(ctx context.Context, now time.Time, err error) {
	if err == nil {
		return
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		for _, child := range joined.Unwrap() {
			s.warnInputPoll(ctx, now, child)
		}
		return
	}
	var deviceErr inputDeviceError
	if errors.As(err, &deviceErr) {
		key := "user-freeze-input-device-" + deviceErr.path
		s.postUserFreezeWarnEvery(ctx, now, key, "устройство ввода "+deviceErr.path, deviceErr.err)
		return
	}
	s.postUserFreezeWarnEvery(ctx, now, "user-freeze-input-read", "устройства ввода", err)
}

// maxInputReads — предел чтений одного устройства за проход: 256 × 64 события — больше, чем evdev даёт за секунду
// шага наблюдателя; остаток дочитывается следующим проходом. Без предела источник, который не отдаёт EAGAIN, держал
// наблюдатель и мьютекс ввода бесконечно — остановка демона не дожидалась записи калибровки (ревью 1214-1618).
const maxInputReads = 256

func readInputEvents(fd int, now time.Time, monoNS int64, last time.Time) (time.Time, error) {
	var buf [24 * 64]byte
	for range maxInputReads {
		n, err := unix.Read(fd, buf[:])
		if n >= 24 { // event codes and values never leave this stack buffer
			last = consumeInputEvents(buf[:n], now, monoNS, last)
		}
		if err == unix.EINTR {
			continue
		}
		if err == unix.EAGAIN || n == 0 {
			return last, nil
		}
		if err != nil {
			return last, fmt.Errorf("read evdev event bytes: %w", err)
		}
	}
	return last, nil
}

func consumeInputEvents(buf []byte, now time.Time, monoNS int64, last time.Time) time.Time {
	last = latestInputEvent(buf, now, monoNS, last)
	clear(buf)
	return last
}

func latestInputEvent(buf []byte, now time.Time, monoNS int64, last time.Time) time.Time {
	for offset := 0; offset+24 <= len(buf); offset += 24 {
		sec := int64(binary.LittleEndian.Uint64(buf[offset : offset+8]))
		usec := int64(binary.LittleEndian.Uint64(buf[offset+8 : offset+16]))
		eventNS := sec*int64(time.Second) + usec*int64(time.Microsecond)
		at := now.Add(time.Duration(eventNS - monoNS))
		if at.After(last) {
			last = at
		}
	}
	return last
}

func (o *inputObserver) age(at, observedAt time.Time) (*int64, bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if len(o.devices) == 0 {
		return nil, true
	}
	last := o.last
	if last.IsZero() {
		return nil, false
	}
	if last.After(observedAt) {
		return nil, false
	}
	age := at.Sub(last).Milliseconds()
	return &age, false
}

func (o *inputObserver) close() {
	o.mu.Lock()
	defer o.mu.Unlock()
	for _, fd := range o.devices {
		_ = unix.Close(fd)
	}
	o.devices = map[string]int{}
}

type userFreezeJournalLine struct {
	Cursor     string `json:"__CURSOR"`
	Unit       string `json:"_SYSTEMD_UNIT"`
	UserUnit   string `json:"_SYSTEMD_USER_UNIT"`
	Identifier string `json:"SYSLOG_IDENTIFIER"`
	Message    string `json:"MESSAGE"`
	Realtime   string `json:"__REALTIME_TIMESTAMP"`
}

func seedJournalCursor(ctx context.Context) (string, error) {
	out, err := exec.CommandContext(ctx, "journalctl", "-n", "0", "--show-cursor", "--no-pager").Output()
	if err != nil {
		return "", fmt.Errorf("journalctl seed cursor: %w", err)
	}
	for line := range strings.SplitSeq(string(out), "\n") {
		if after, ok := strings.CutPrefix(line, "-- cursor: "); ok {
			return after, nil
		}
	}
	return "", errors.New("journalctl did not return cursor")
}

func readUserFreezeCursor(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", nil
		}
		return "", fmt.Errorf("read kwin journal cursor %q: %w", path, err)
	}
	return strings.TrimSpace(string(b)), nil
}

func saveUserFreezeCursor(path, cursor string) error {
	if cursor == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("create kwin cursor directory: %w", err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*.tmp")
	if err != nil {
		return fmt.Errorf("create temporary kwin cursor: %w", err)
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("set kwin cursor permissions: %w", err)
	}
	if _, err := fmt.Fprintln(tmp, cursor); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write kwin cursor: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close kwin cursor: %w", err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("replace kwin cursor: %w", err)
	}
	return nil
}

// kwinLineFunc принимает прочитанную строку журнала kwin: hang — фриз или nil. save — курсор можно писать в файл сейчас;
// нет — в нём фриз, чей случай ещё не на диске: курсор запишет save случаев.
type kwinLineFunc func(cursor string, hang *iowatch.UserFreezeSource) (save bool)

// followKwinJournal читает журнал kwin с cursor; пустой — с сохранённого в cursorPath.
func followKwinJournal(ctx context.Context, cursorPath, cursor string, line kwinLineFunc, warn func(error)) {
	if cursor == "" {
		var err error
		if cursor, err = readUserFreezeCursor(cursorPath); err != nil {
			warn(err)
			return
		}
	}
	if cursor == "" {
		seedCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		seeded, err := seedJournalCursor(seedCtx)
		cancel()
		if err != nil {
			warn(fmt.Errorf("seed kwin journal cursor: %w", err))
			return
		}
		if err := saveUserFreezeCursor(cursorPath, seeded); err != nil {
			warn(err)
			return
		}
		cursor = seeded // first run intentionally starts at the current journal end
	}
	for ctx.Err() == nil {
		var stop, invalidCursor bool
		cursor, stop, invalidCursor = followKwinJournalOnce(ctx, cursor, cursorPath, line, warn)
		if stop {
			return
		}
		if invalidCursor {
			warn(errors.New("kwin journal cursor is invalid; reseeding at journal end"))
			seedCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			seeded, seedErr := seedJournalCursor(seedCtx)
			cancel()
			if seedErr == nil && line(seeded, nil) { // принятый фриз ещё не на диске — место запишется вместе со случаями
				seedErr = saveUserFreezeCursor(cursorPath, seeded)
			}
			if seedErr != nil {
				warn(fmt.Errorf("reseed kwin journal cursor: %w", seedErr))
			} else {
				cursor = seeded
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Second):
		}
	}
}

func followKwinJournalOnce(ctx context.Context, cursor, cursorPath string, accept kwinLineFunc, warn func(error)) (string, bool, bool) {
	args := []string{"--follow", "--no-pager", "--output=json", "--after-cursor=" + cursor, "_SYSTEMD_USER_UNIT=plasma-kwin_wayland.service", "SYSLOG_IDENTIFIER=kwin_wayland"}
	cmd := exec.CommandContext(ctx, "journalctl", args...)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		warn(fmt.Errorf("open journalctl output: %w", err))
		return cursor, true, false
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		warn(fmt.Errorf("start journalctl: %w", err))
		return cursor, true, false
	}
	scan := bufio.NewScanner(stdout)
	scan.Buffer(make([]byte, 4096), 1024*1024)
	for scan.Scan() {
		line, ok := parseKwinJournalLine(scan.Bytes())
		if !ok {
			continue
		}
		at, isHang, parseErr := kwinHangTime(line)
		if parseErr != nil {
			warn(fmt.Errorf("parse kwin journal timestamp %q: %w", line.Realtime, parseErr))
		}
		var hang *iowatch.UserFreezeSource
		if isHang {
			hang = &iowatch.UserFreezeSource{Kind: "kwin", At: at}
		}
		save := accept(line.Cursor, hang)
		if ctx.Err() != nil {
			return cursor, true, false
		}
		cursor = line.Cursor
		if !save {
			continue
		}
		if err := saveUserFreezeCursor(cursorPath, cursor); err != nil {
			warn(fmt.Errorf("save kwin journal cursor: %w", err))
		}
	}
	invalidCursor := false
	if err := cmd.Wait(); err != nil && ctx.Err() == nil {
		detail := strings.TrimSpace(stderr.String())
		warn(fmt.Errorf("wait for journalctl: %w (stderr: %s)", err, detail))
		invalidCursor = journalctlCursorInvalid(detail)
	}
	if err := scan.Err(); err != nil && ctx.Err() == nil {
		warn(fmt.Errorf("scan journalctl output: %w", err))
	}
	return cursor, false, invalidCursor
}

func journalctlCursorInvalid(stderr string) bool {
	text := strings.ToLower(stderr)
	return strings.Contains(text, "cursor") && (strings.Contains(text, "invalid") || strings.Contains(text, "failed to seek") || strings.Contains(text, "not found") || strings.Contains(text, "no such entry"))
}

func parseKwinJournalLine(raw []byte) (userFreezeJournalLine, bool) {
	var line userFreezeJournalLine
	if json.Unmarshal(raw, &line) != nil || line.Cursor == "" {
		return line, false
	}
	return line, true
}

func kwinHangTime(line userFreezeJournalLine) (time.Time, bool, error) {
	if line.UserUnit != "plasma-kwin_wayland.service" || line.Identifier != "kwin_wayland" ||
		!strings.Contains(line.Message, "The main thread was hanging temporarily!") {
		return time.Time{}, false, nil
	}
	at, err := journalTimestamp(line.Realtime)
	if err != nil {
		return time.Time{}, false, fmt.Errorf("parse realtime microseconds: %w", err)
	}
	if at.UnixMicro() <= 0 {
		return time.Time{}, false, errors.New("timestamp must be positive")
	}
	return at, true, nil
}

func sessionCgroupPath(path string) bool {
	clean := filepath.Clean(path)
	parts := strings.Split(strings.Trim(clean, "/"), "/")
	if len(parts) < 4 || parts[0] != "user.slice" || !strings.HasPrefix(parts[1], "user-") ||
		!strings.HasSuffix(parts[1], ".slice") || parts[2] != "user@"+strings.TrimSuffix(strings.TrimPrefix(parts[1], "user-"), ".slice")+".service" {
		return false
	}
	switch parts[3] {
	case "session.slice":
		return true // Include aggregate session PSI plus Plasma, shell, audio and portal service cgroups.
	case "app.slice":
	default:
		return false
	}
	if len(parts) < 5 {
		return false
	}
	unit := parts[4]
	for _, excluded := range []string{"google-workspace-mcp", "aguard-forkguard", "drkonqi-"} {
		if strings.Contains(unit, excluded) {
			return false
		}
	}
	return strings.HasPrefix(unit, "app-") && (strings.HasSuffix(unit, ".scope") ||
		strings.Contains(unit, "@") && strings.HasSuffix(unit, ".service"))
}

type psiPoint struct {
	from, to     time.Time
	io, mem, cpu int64
	cpuKind      string
}
type psiTotals struct {
	at           time.Time
	io, mem, cpu int64
	cpuKind      string
	ioValid      bool
	memValid     bool
	cpuValid     bool
}
type userFreezeCalibrationEpisode struct {
	start           time.Time
	peakAt          time.Time
	peakResource    string
	peakFullUS      int64
	inputAgeMS      *int64
	inputAgeUnknown bool
	fired           bool
}
type sessionPSIState struct {
	totals      psiTotals
	history     []psiPoint
	fired       bool
	calibration *userFreezeCalibrationEpisode
}

func userFreezeThreshold(cfg iowatch.Config) int64 {
	threshold := cfg.UserFreezeThreshold.D().Microseconds()
	if threshold <= 0 {
		return userFreezeDefaultMS * 1000
	}
	return threshold
}

func userFreezePSIWindow(history []psiPoint, now time.Time, thresholdUS int64) (resource string, fullUS int64, ready, candidate bool) {
	cutoff := now.Add(-userFreezeWindow)
	if len(history) == 0 || history[0].from.After(cutoff) {
		return "", 0, false, false
	}
	var ioUS, memUS, cpuUS int64
	cpuKind := "cpu-full"
	for _, point := range history {
		span := point.to.Sub(point.from)
		if span <= 0 {
			continue
		}
		from, to := iowatch.MaxTime(point.from, cutoff), iowatch.MinTime(point.to, now)
		overlap := to.Sub(from)
		if overlap <= 0 {
			continue
		}
		ioUS += point.io * int64(overlap) / int64(span)
		memUS += point.mem * int64(overlap) / int64(span)
		cpuUS += point.cpu * int64(overlap) / int64(span)
		if point.cpuKind == "cpu-some" {
			cpuKind = "cpu-some"
		}
	}
	resource, fullUS = "io", ioUS
	if memUS > ioUS {
		resource, fullUS = "memory", memUS
	}
	if cpuUS > fullUS {
		resource, fullUS = cpuKind, cpuUS
	}
	return resource, fullUS, true, fullUS >= thresholdUS
}

func readFullPSI(path string) (int64, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, fmt.Errorf("read PSI file %q: %w", path, err)
	}
	_, full, err := parseUserPressure(b)
	return full, err
}

func readCPUPSI(path string) (int64, string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, "", fmt.Errorf("read PSI file %q: %w", path, err)
	}
	some, full, err := parseUserPressure(b)
	if err == nil {
		return full, "cpu-full", nil
	}
	if !errors.Is(err, errPSIFullTotalMissing) {
		return 0, "", err
	}
	return some, "cpu-some", nil
}

func parseUserPressure(b []byte) (int64, int64, error) {
	var some, full int64
	seen := false
	rowOK := false
	var parseErr error
	pressure.ScanPSI(b, func(record pressure.ProcRecord) {
		if record.Row {
			rowOK = record.State == pressure.Valid
			if string(record.Kind) == "full" {
				seen = true
			}
			if !rowOK && (string(record.Kind) == "some" || string(record.Kind) == "full") {
				parseErr = fmt.Errorf("parse PSI: invalid %s row", record.Kind)
			}
			return
		}
		if !rowOK || !record.HasValue || string(record.Key) != "total" {
			return
		}
		if !record.IntOK {
			parseErr = fmt.Errorf("parse PSI %s total %q: invalid number", record.Kind, record.Raw)
			return
		}
		switch string(record.Kind) {
		case "some":
			some = record.Int
		case "full":
			full = record.Int
		}
	})
	if parseErr != nil {
		return 0, 0, parseErr
	}
	if !seen {
		return some, full, errPSIFullTotalMissing
	}
	return some, full, nil
}

func userFreezeInputAccept(age *int64, unknown bool) bool {
	return unknown || age != nil && *age <= userInputFresh.Milliseconds() && *age >= -userInputFuture.Milliseconds()
}

func allSessionCgroups(root string) ([]string, error) {
	var paths []string
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil // cgroup was removed during traversal
			}
			return err
		}
		if !entry.IsDir() {
			return nil
		}
		if path != root && sessionCgroupPath(strings.TrimPrefix(path, root)) {
			paths = append(paths, path)
		}
		return nil
	})
	return paths, err
}

func sessionCgroups(root string) ([]string, error) {
	return allSessionCgroups(root)
}

// kwinLine — строка журнала kwin в цикле io: фриз становится случаем, и курсор с этого места держится в kwinCursor,
// пока случаи не на диске: после аварии журнал перечитывается с курсора в файле, фриз не теряется.
func (s *ioService) kwinLine(cursor string, hang *iowatch.UserFreezeSource, inputs *inputObserver) (save bool) {
	if (hang == nil || !s.acceptUserFreeze(*hang, inputs)) && s.kwinCursor == "" {
		return true
	}
	s.kwinCursor = cursor
	return false
}

// saveKwinCursor пишет курсор журнала kwin, прочитанный к записанной копии случаев.
func (s *ioService) saveKwinCursor(cursor string) error {
	return saveUserFreezeCursor(filepath.Join(filepath.Dir(s.path), kwinCursorFile), cursor)
}

// kwinCursorFile — курсор журнала kwin рядом со случаями.
const kwinCursorFile = "kwin.cursor"

// runUserFreezeObservation ведёт фризы пользователя; cursor — место в журнале kwin, ещё не записанное на диск.
func (s *ioService) runUserFreezeObservation(ctx context.Context, cfg iowatch.Config, cursor string) {
	inputs := newInputObserver()
	inputs.since = time.Now()
	defer inputs.close()
	sources := make(chan iowatch.UserFreezeSource, 128)
	// Open and configure evdev before journal replay can emit a current kwin record.
	procDevices, listErr := os.ReadFile("/proc/bus/input/devices")
	if listErr != nil {
		s.postUserFreezeWarnEvery(ctx, time.Now(), "user-freeze-input-list", "список устройств ввода", listErr)
	}
	if _, pollErr := inputs.poll(time.Now(), procDevices, true); pollErr != nil {
		s.warnInputPoll(ctx, time.Now(), pollErr)
	}
	line := func(cursor string, hang *iowatch.UserFreezeSource) bool {
		save := make(chan bool, 1)
		s.post(ctx, func() { save <- ctx.Err() == nil && s.kwinLine(cursor, hang, inputs) }) // цикл сменился — строку прочтёт новый
		select {
		case ok := <-save:
			return ok
		case <-ctx.Done():
			return false
		}
	}
	go followKwinJournal(ctx, filepath.Join(filepath.Dir(s.path), kwinCursorFile), cursor, line, func(err error) {
		now := time.Now()
		s.post(ctx, func() { s.warn(now, "user-freeze-kwin", "журнал kwin", err) })
	})
	var paths []string
	var lastScan time.Time
	states := map[string]*sessionPSIState{}
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	s.runUserFreezeObservationLoop(ctx, states, sources, ticker.C, func(source iowatch.UserFreezeSource) {
		s.post(ctx, func() { s.acceptUserFreeze(source, inputs) })
	}, func(now time.Time) {
		s.post(ctx, func() { s.refreshUserFreezeSnapshots(now) })
		procDevices = s.refreshInputDevices(ctx, now, inputs, procDevices)
		if _, err := inputs.poll(now, procDevices, true); err != nil {
			s.warnInputPoll(ctx, now, err)
		}
		paths, lastScan = s.refreshSessionCgroups(ctx, now, paths, lastScan)
		s.observeSessionPSI(ctx, cfg, now, paths, states, inputs, sources)
	})
}

func (s *ioService) runUserFreezeObservationLoop(ctx context.Context, states map[string]*sessionPSIState, sources <-chan iowatch.UserFreezeSource, ticks <-chan time.Time, onSource func(iowatch.UserFreezeSource), onTick func(time.Time)) {
	for {
		select {
		case <-ctx.Done():
			now := time.Now()
			for path, st := range states {
				s.finishUserFreezeCalibration(path, now, st, "stopped")
			}
			return
		case source := <-sources:
			onSource(source)
		case now := <-ticks:
			onTick(now)
		}
	}
}

func (s *ioService) refreshInputDevices(ctx context.Context, now time.Time, inputs *inputObserver, current []byte) []byte {
	if !inputs.rescanned.IsZero() && now.Sub(inputs.rescanned) < userInputRescan {
		return current
	}
	devices, err := os.ReadFile("/proc/bus/input/devices")
	if err != nil {
		s.postUserFreezeWarnEvery(ctx, now, "user-freeze-input-list", "список устройств ввода", err)
		return current
	}
	return devices
}

func (s *ioService) refreshSessionCgroups(ctx context.Context, now time.Time, paths []string, lastScan time.Time) ([]string, time.Time) {
	if now.Sub(lastScan) < userInputRescan {
		return paths, lastScan
	}
	fresh, err := sessionCgroups(s.cgroupRoot)
	if err != nil {
		s.postWarn(ctx, now, "user-freeze-cgroups", "cgroup сессии", err)
		return paths, lastScan
	}
	return fresh, now
}

func trimPSIHistory(st *sessionPSIState, now time.Time) {
	cutoff := now.Add(-userFreezeWindow)
	for len(st.history) > 0 && !st.history[0].to.After(cutoff) {
		st.history = st.history[1:]
	}
}

func (s *ioService) observeSessionPSI(ctx context.Context, cfg iowatch.Config, now time.Time, paths []string, states map[string]*sessionPSIState, inputs *inputObserver, sources chan<- iowatch.UserFreezeSource) {
	live := make(map[string]bool, len(paths))
	for _, path := range paths {
		live[path] = true
		s.observeSessionCgroup(ctx, cfg, now, path, states, inputs, sources)
	}
	for path := range states {
		if !live[path] {
			s.finishUserFreezeCalibration(path, now, states[path], "cgroup_missing")
			delete(states, path)
		}
	}
}

func (s *ioService) observeSessionCgroup(ctx context.Context, cfg iowatch.Config, now time.Time, path string, states map[string]*sessionPSIState, inputs *inputObserver, sources chan<- iowatch.UserFreezeSource) {
	st := states[path]
	if st == nil {
		st = &sessionPSIState{}
		states[path] = st
	}
	ioTotal, ioErr := readFullPSI(filepath.Join(path, "io.pressure"))
	memTotal, memErr := readFullPSI(filepath.Join(path, "memory.pressure"))
	cpuTotal, cpuKind, cpuErr := readCPUPSI(filepath.Join(path, "cpu.pressure"))
	for _, failure := range []struct {
		resource string
		err      error
	}{{"io", ioErr}, {"memory", memErr}, {"cpu", cpuErr}} {
		if failure.err != nil {
			s.postUserFreezeWarnEvery(ctx, now, "user-freeze-psi-"+failure.resource+":"+path,
				"PSI "+failure.resource+" cgroup "+path, failure.err)
		}
	}
	ioOK, memOK, cpuOK := ioErr == nil, memErr == nil, cpuErr == nil
	readAt := time.Now()
	interruptedEpisode := st.calibration
	reset := advanceSessionPSI(st, readAt, ioTotal, ioOK, memTotal, memOK, cpuTotal, cpuKind, cpuOK)
	if reset && interruptedEpisode != nil {
		s.logUserFreezeCalibration(path, readAt, interruptedEpisode, "history_reset")
	}
	trimPSIHistory(st, readAt)
	s.considerSessionPSI(ctx, cfg, readAt, path, st, inputs, sources)
}

func advanceSessionPSI(st *sessionPSIState, readAt time.Time, ioTotal int64, ioOK bool, memTotal int64, memOK bool, cpuTotal int64, cpuKind string, cpuOK bool) bool {
	lost := func(valid, ok bool, total, previous int64) bool { return valid && (!ok || total < previous) }
	reset := !st.totals.at.IsZero() && readAt.Sub(st.totals.at) > 1500*time.Millisecond ||
		lost(st.totals.ioValid, ioOK, ioTotal, st.totals.io) ||
		lost(st.totals.memValid, memOK, memTotal, st.totals.mem) ||
		lost(st.totals.cpuValid, cpuOK, cpuTotal, st.totals.cpu) ||
		st.totals.cpuValid && cpuOK && st.totals.cpuKind != "" && cpuKind != st.totals.cpuKind
	if reset {
		// A PSI total only gives an aggregate delta. Across a long sampling gap its
		// time distribution is unknowable, so attributing any part to the 5 s window
		// could invent a user freeze. A counter that vanished, went back or changed
		// its kind means another cgroup instance. Start over and wait for a full window.
		st.history, st.fired, st.calibration = nil, false, nil
	}
	ioDelta, _ := psiCounterDelta(ioTotal, st.totals.io, ioOK, st.totals.ioValid)
	memDelta, _ := psiCounterDelta(memTotal, st.totals.mem, memOK, st.totals.memValid)
	cpuDelta, cpuComparable := psiCounterDelta(cpuTotal, st.totals.cpu, cpuOK, st.totals.cpuValid)
	if cpuOK && !cpuComparable {
		// A newly available or reset counter only establishes a baseline.
		cpuKind = ""
	}
	if !st.totals.at.IsZero() && !reset {
		st.history = append(st.history, psiPoint{from: st.totals.at, to: readAt, io: ioDelta, mem: memDelta, cpu: cpuDelta, cpuKind: cpuKind})
	}
	st.totals.at = readAt
	if ioOK {
		st.totals.io, st.totals.ioValid = ioTotal, true
	} else {
		st.totals.ioValid = false
	}
	if memOK {
		st.totals.mem, st.totals.memValid = memTotal, true
	} else {
		st.totals.memValid = false
	}
	if cpuOK {
		st.totals.cpu, st.totals.cpuKind, st.totals.cpuValid = cpuTotal, cpuKind, true
	} else {
		st.totals.cpuValid = false
	}
	return reset
}

func psiCounterDelta(current, previous int64, currentOK, previousOK bool) (int64, bool) {
	if !currentOK || !previousOK || current < previous {
		return 0, false
	}
	return current - previous, true
}

func (s *ioService) postUserFreezeWarnEvery(ctx context.Context, now time.Time, key, what string, err error) {
	if err == nil {
		return
	}
	s.post(ctx, func() { s.warnEvery(now, key, time.Minute, what, err) })
}

func (s *ioService) considerSessionPSI(ctx context.Context, cfg iowatch.Config, now time.Time, path string, st *sessionPSIState, inputs *inputObserver, sources chan<- iowatch.UserFreezeSource) {
	resource, value, ready, candidate := userFreezePSIWindow(st.history, now, userFreezeThreshold(cfg))
	if !ready {
		return
	}
	s.logUserFreezeCalibrationWindow(path, now, resource, value, st, inputs)
	if !candidate {
		st.fired = false
	}
	if st.fired || !candidate {
		return
	}
	age, unknown := inputs.age(now, now)
	if !userFreezeInputAccept(age, unknown) {
		return
	}
	st.fired = true
	source := iowatch.UserFreezeSource{Kind: "psi", At: now, Cgroup: strings.TrimPrefix(path, s.cgroupRoot), Resource: resource, FullMS: value / 1000}
	select {
	case sources <- source:
		if st.calibration != nil {
			st.calibration.fired = true
		}
	default:
		s.post(ctx, func() {
			s.warn(now, "user-freeze-events", "очередь событий", errors.New("очередь заполнена"))
		})
	}
}

func (s *ioService) logUserFreezeCalibrationWindow(path string, now time.Time, resource string, value int64, st *sessionPSIState, inputs *inputObserver) {
	if value < 500_000 {
		s.finishUserFreezeCalibration(path, now, st, "below_threshold")
		return
	}
	if st.calibration == nil {
		st.calibration = &userFreezeCalibrationEpisode{start: now}
	}
	episode := st.calibration
	if value > episode.peakFullUS {
		episode.peakAt, episode.peakResource, episode.peakFullUS = now, resource, value
		episode.inputAgeMS, _ = inputs.age(now, now)
		episode.inputAgeUnknown = episode.inputAgeMS == nil
	}
}

func (s *ioService) finishUserFreezeCalibration(path string, now time.Time, st *sessionPSIState, reason string) {
	if st == nil || st.calibration == nil {
		return
	}
	s.logUserFreezeCalibration(path, now, st.calibration, reason)
	st.calibration = nil
}

func (s *ioService) logUserFreezeCalibration(path string, end time.Time, episode *userFreezeCalibrationEpisode, reason string) {
	inputAge := any("неизвестен")
	if !episode.inputAgeUnknown && episode.inputAgeMS != nil {
		inputAge = *episode.inputAgeMS
	}
	s.a.log.Info("aguard io: user-freeze psi calibration",
		"cgroup", path,
		"resource", episode.peakResource,
		"peak_full_ms", episode.peakFullUS/1000,
		"start", episode.start,
		"end", end,
		"peak_at", episode.peakAt,
		"input_age_ms", inputAge,
		"user_freeze_fired", episode.fired,
		"interrupted", reason != "below_threshold",
		"end_reason", reason)
}

func (s *ioService) refreshUserFreezeSnapshots(now time.Time) {
	for i := range s.cases {
		c := &s.cases[i]
		if c.UserFreeze == nil || c.UserFreeze.SnapshotComplete || !now.After(c.End.Add(userFreezeOverlapWindow)) {
			continue
		}
		s.captureUserFreezeEvidence(c)
		c.UserFreeze.SnapshotComplete = true
		if to := c.End.Add(userFreezeOverlapWindow); to.After(s.freezeClosedThrough) {
			s.freezeClosedThrough = to
		}
	}
}

// Со случаем сохраняем и разрывы до первого снимка, и разрывы за его
// границами, которые могут попасть в окно после запоздалого KWin.
func (s *ioService) rememberFreezeGaps(c *iowatch.Case) {
	from, to := c.Start.Add(-userFreezeOverlapWindow), c.End.Add(userFreezeOverlapWindow)
	s.evictors.RememberGaps(c.End.Add(-24*time.Hour), from, to, userFreezeMerge, &c.UserFreeze.FreezeGaps)
}

// Срезы по группам и процессам берём за то же окно, что и посекундный ряд.
// Рост anon после конца фриза в кандидаты не включаем, даже в том же часу.
func (s *ioService) captureUserFreezeEvidence(c *iowatch.Case) {
	uf := c.UserFreeze
	// После перезапуска ряд и кольцо могут быть пусты. Не затираем
	// уже записанную со случаем часть снимка из раннего письма.
	if s.series != nil {
		rows := userFreezeMachineRange(s.series, c.Start, c.End)
		all := append(rows, uf.Machine...)
		sort.SliceStable(all, func(i, j int) bool { return all[i].At.Before(all[j].At) })
		kept := 0
		for i := range all {
			if kept > 0 && all[kept-1].At.Equal(all[i].At) {
				continue
			}
			all[kept] = all[i]
			kept++
		}
		clear(all[kept:])
		uf.Machine = all[:kept]
	}
	if s.rec != nil {
		uf.Evidence = s.rec.ExtendFreezeEvidence(c.Start.Add(-userFreezeOverlapWindow), c.End.Add(userFreezeOverlapWindow), uf.Evidence)
	}
	if uf.EvictorLoadError == "" {
		uf.EvictorLoadError = s.evictorLoadError
	}
	if s.evictors == nil {
		return
	}
	s.rememberFreezeGaps(c)
	var swapIn map[string]int64
	if e := uf.Evidence; e != nil {
		swapIn = uf.ContinuousSwapIn(c.Start.Add(-userFreezeOverlapWindow), c.End.Add(userFreezeOverlapWindow), e.SwapInPaths)
	}
	rows, missing := s.evictors.FreezeRowsAfter(c.End.Add(-24*time.Hour), c.End, swapIn, uf.SwapInAfter, uf.Evictors...)
	uf.EvictorTimesMissing = uf.EvictorTimesMissing || missing
	uf.Evictors = nil
	// Первые места общего рейтинга и рейтинга связанных с жертвами: хвост в тысячу строк на фриз никто не читал, а в
	// cases.jsonl и в памяти демона он занимал 147 из 196 МБ (rss-growth-1118).
	linked := 0
	for i := range rows {
		if len(rows[i].Victims) > 0 {
			linked++
		}
		if i >= freezeEvictorsKept && (len(rows[i].Victims) == 0 || linked > freezeEvictorsKept) {
			continue
		}
		if len(rows[i].Victims) > freezeVictimsKept {
			rows[i].Victims = slices.Clone(rows[i].Victims[:freezeVictimsKept]) // без Clone хвост остался бы в памяти
		}
		uf.Evictors = append(uf.Evictors, rows[i])
	}
}

// freezeEvictorsKept и freezeVictimsKept — сколько вытесняющих и жертв каждого хранит случай.
const (
	freezeEvictorsKept = 15
	freezeVictimsKept  = 10
)

func userFreezeMachineWindow(series *iowatch.Series, start time.Time) []iowatch.MachineSecond {
	return userFreezeMachineRange(series, start, start)
}

func userFreezeMachineRange(series *iowatch.Series, start, end time.Time) []iowatch.MachineSecond {
	rows := series.Rows(start.Add(-20 * time.Second)).Seconds()
	first := 0
	for first < len(rows) && rows[first].At.Before(start.Add(-20*time.Second)) {
		first++
	}
	last := first
	for last < len(rows) && !rows[last].At.After(end.Add(20*time.Second)) {
		last++
	}
	return append([]iowatch.MachineSecond(nil), rows[first:last]...)
}

func (s *ioService) acceptUserFreeze(source iowatch.UserFreezeSource, inputs *inputObserver) bool {
	return s.acceptUserFreezeAt(source, inputs, time.Now())
}

// acceptUserFreezeAt добавляет признак фриза в случай; нет — признак отброшен или уже принят (журнал перечитан).
func (s *ioService) acceptUserFreezeAt(source iowatch.UserFreezeSource, inputs *inputObserver, observedAt time.Time) bool {
	if s.knownKwinHang(source) {
		return false
	}
	age, unknown := inputs.age(source.At, observedAt)
	if observedAt.Sub(source.At) > userJournalStale || source.At.Before(inputs.since) {
		unknown, age = true, nil // delayed journal delivery is retained, with input confidence marked unknown
	} else if !userFreezeInputAccept(age, unknown) {
		return false
	}
	for i := range s.cases {
		c := &s.cases[i]
		if c.UserFreeze == nil || source.At.Sub(c.End) > userFreezeMerge || source.At.Before(c.Start.Add(-userFreezeMerge)) {
			continue
		}
		s.extendUserFreeze(c, source.At)
		c.DurMS = max(int64(0), c.End.Sub(c.Start).Milliseconds())
		c.UserFreeze.Sources = append(c.UserFreeze.Sources, source)
		if unknown {
			c.UserFreeze.InputUnknown = true
			c.UserFreeze.InputAgeMS = nil
		} else if !c.UserFreeze.InputUnknown {
			c.UserFreeze.InputAgeMS = age
		}
		s.refreshUserFreezeOverlapsFor(c)
		return true
	}
	uf := &iowatch.UserFreeze{Sources: []iowatch.UserFreezeSource{source}, InputUnknown: unknown}
	if !unknown {
		uf.InputAgeMS = age
	}
	start := source.At
	uf.Machine = userFreezeMachineWindow(s.series, start)
	s.cases = append(s.cases, iowatch.Case{Start: start, End: start, DurMS: 0, UserFreeze: uf, BootID: s.bootID})
	s.routeCandidates.sync(s)
	s.refreshUserFreezeOverlapsFor(&s.cases[len(s.cases)-1])
	s.a.log.Info("aguard io: фриз пользователя", "source", source.Kind, "cgroup", source.Cgroup, "input_unknown", unknown)
	return true
}

// Запоздавшая строка журнала может расширить уже отправленный эпизод.
// Обновляем имеющийся снимок сразу и оставляем таймеру сбор конца окна.
func (s *ioService) extendUserFreeze(c *iowatch.Case, at time.Time) {
	uf := c.UserFreeze
	hadSnapshot := uf.SnapshotComplete || uf.Evidence != nil || len(uf.Evictors) > 0
	switch {
	case at.Before(c.Start):
		c.Start = at
	case at.After(c.End):
		c.End = at
		// При сдвиге конца меняются обе границы суток кандидатов.
		uf.Evictors, uf.EvictorTimesMissing = nil, false
	default:
		return
	}
	uf.SnapshotComplete = false
	if hadSnapshot {
		s.captureUserFreezeEvidence(c)
	}
}

// knownKwinHang — фриз журнала kwin с этим моментом уже есть в случаях.
func (s *ioService) knownKwinHang(source iowatch.UserFreezeSource) bool {
	if source.Kind != "kwin" {
		return false
	}
	for i := range s.cases {
		if s.cases[i].UserFreeze == nil {
			continue
		}
		for _, known := range s.cases[i].UserFreeze.Sources {
			if known.Kind == source.Kind && known.At.Equal(source.At) {
				return true
			}
		}
	}
	return false
}

func (s *ioService) refreshUserFreezeOverlapsNear(machine iowatch.Case) {
	start, end := machine.Start.Add(-userFreezeOverlapWindow), machine.End.Add(userFreezeOverlapWindow)
	for i := range s.cases {
		ufCase := &s.cases[i]
		if ufCase.UserFreeze == nil || ufCase.Start.After(end) || ufCase.End.Before(start) {
			continue
		}
		s.refreshUserFreezeOverlapsFor(ufCase)
	}
}

func (s *ioService) refreshUserFreezeOverlapsFor(ufCase *iowatch.Case) {
	if ufCase.UserFreeze == nil {
		return
	}
	ufCase.UserFreeze.Overlaps = nil
	start, end := ufCase.Start.Add(-userFreezeOverlapWindow), ufCase.End.Add(userFreezeOverlapWindow)
	for i := range s.cases {
		machine := &s.cases[i]
		if machine.UserFreeze != nil || !machine.Start.Before(end) || !machine.End.After(start) {
			continue
		}
		ufCase.UserFreeze.Overlaps = append(ufCase.UserFreeze.Overlaps, machine.Start)
	}
}

func (s *ioService) markUserFreezeStale(c *iowatch.Case, now time.Time) {
	c.UserFreeze.Routed, c.UserFreeze.Unsent = true, true
	if s.a != nil {
		s.a.note("io", "фриз пользователя давний, без письма", c.Start.Format(time.RFC3339), "", int64(now.Sub(c.End)/time.Second), "s")
	}
}

// routeReadyUserFreezes waits for the complete +/-20s machine window before choosing an owner.
func (s *ioService) routeReadyUserFreezes(now time.Time) {
	candidates := s.routeCandidates.usersForPass(s)
	pending := candidates[:0]
	for _, i := range candidates {
		c := &s.cases[i]
		if c.UserFreeze == nil || c.UserFreeze.Routed {
			continue
		}
		if now.Before(c.End.Add(userFreezeOverlapWindow)) {
			pending = append(pending, i)
			continue
		}
		if !now.Before(c.End.Add(userFreezeRouteWait + userFreezeStale)) {
			s.markUserFreezeStale(c, now)
			continue
		}
		pendingText := ""
		if s.rec != nil {
			open, queued := s.rec.PendingCaseOverlap(c.Start.Add(-userFreezeOverlapWindow), c.End.Add(userFreezeOverlapWindow))
			if (open || queued) && now.Before(c.End.Add(userFreezeRouteWait)) {
				pending = append(pending, i)
				continue
			}
			if open {
				pendingText = "; машинный случай ещё идёт"
			} else if queued {
				pendingText = "; машинный случай ещё ждёт деталей"
			}
		}
		s.routeUserFreezePending(c, pendingText)
		c.UserFreeze.Routed = true
	}
	s.routeCandidates.users = pending
}
