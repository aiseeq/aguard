package main

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aiseeq/aguard/internal/iowatch"
	"golang.org/x/sys/unix"
)

const (
	userFreezeWindow    = 5 * time.Second
	userFreezeMerge     = 10 * time.Second
	userInputFresh      = 60 * time.Second
	userInputRescan     = time.Minute
	userFreezeDefaultMS = int64(2000)
)

// inputObserver retains only event timestamps. Raw input_event bytes are discarded after each read.
type inputObserver struct {
	mu        sync.Mutex
	devices   map[string]int
	last      time.Time
	rescanned time.Time
}

func newInputObserver() *inputObserver {
	return &inputObserver{devices: map[string]int{}}
}

func inputEventPaths(procDevices []byte) []string {
	var out []string
	for line := range strings.SplitSeq(string(procDevices), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "H:") {
			continue
		}
		_, handlers, ok := strings.Cut(line, "Handlers=")
		if !ok {
			continue
		}
		fields := strings.Fields(handlers)
		selected := false
		for _, field := range fields {
			selected = selected || field == "kbd" || strings.HasPrefix(field, "mouse")
		}
		if !selected {
			continue
		}
		for _, field := range fields {
			if strings.HasPrefix(field, "event") {
				out = append(out, filepath.Join("/dev/input", field))
			}
		}
	}
	return out
}

func (o *inputObserver) poll(now time.Time, procDevices []byte, scan bool) (bool, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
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
			fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
			if err == nil {
				o.devices[path] = fd
			}
		}
		o.rescanned = now
	}
	var mono unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_MONOTONIC, &mono); err != nil {
		return len(o.devices) > 0, fmt.Errorf("read monotonic clock for input events: %w", err)
	}
	monoNS := mono.Nano()
	var pollErr error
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

func readInputEvents(fd int, now time.Time, monoNS int64, last time.Time) (time.Time, error) {
	var buf [24 * 64]byte
	for {
		n, err := unix.Read(fd, buf[:])
		if n >= 24 { // event codes and values never leave this stack buffer
			last = latestInputEvent(buf[:n], now, monoNS, last)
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

func followKwinJournal(ctx context.Context, cursorPath string, out chan<- iowatch.UserFreezeSource, warn func(error)) {
	cursor, err := readUserFreezeCursor(cursorPath)
	if err != nil {
		warn(err)
		return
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
		var stop bool
		cursor, stop = followKwinJournalOnce(ctx, cursor, cursorPath, out, warn)
		if stop {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Second):
		}
	}
}

func followKwinJournalOnce(ctx context.Context, cursor, cursorPath string, out chan<- iowatch.UserFreezeSource, warn func(error)) (string, bool) {
	args := []string{"--follow", "--no-pager", "--output=json", "--after-cursor=" + cursor, "_SYSTEMD_USER_UNIT=plasma-kwin_wayland.service", "SYSLOG_IDENTIFIER=kwin_wayland"}
	cmd := exec.CommandContext(ctx, "journalctl", args...)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		warn(fmt.Errorf("open journalctl output: %w", err))
		return cursor, true
	}
	if err := cmd.Start(); err != nil {
		warn(fmt.Errorf("start journalctl: %w", err))
		return cursor, true
	}
	scan := bufio.NewScanner(stdout)
	scan.Buffer(make([]byte, 4096), 1024*1024)
	for scan.Scan() {
		line, ok := parseKwinJournalLine(scan.Bytes())
		if !ok {
			continue
		}
		cursor = line.Cursor
		if err := saveUserFreezeCursor(cursorPath, cursor); err != nil {
			warn(fmt.Errorf("save kwin journal cursor: %w", err))
		}
		at, isHang, parseErr := kwinHangTime(line)
		if parseErr != nil {
			warn(fmt.Errorf("parse kwin journal timestamp %q: %w", line.Realtime, parseErr))
		}
		if isHang {
			select {
			case out <- iowatch.UserFreezeSource{Kind: "kwin", At: at}:
			case <-ctx.Done():
				return cursor, true
			}
		}
	}
	if err := cmd.Wait(); err != nil && ctx.Err() == nil {
		warn(fmt.Errorf("wait for journalctl: %w", err))
	}
	if err := scan.Err(); err != nil && ctx.Err() == nil {
		warn(fmt.Errorf("scan journalctl output: %w", err))
	}
	return cursor, false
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
	usec, err := strconv.ParseInt(line.Realtime, 10, 64)
	if err != nil {
		return time.Time{}, false, fmt.Errorf("parse realtime microseconds: %w", err)
	}
	if usec <= 0 {
		return time.Time{}, false, errors.New("timestamp must be positive")
	}
	return time.UnixMicro(usec), true, nil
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
	at      time.Time
	io, mem int64
}
type sessionPSIState struct {
	totals            psiPoint
	history           []psiPoint
	fired, calibrated bool
}

func userFreezeThreshold(cfg iowatch.Config) int64 {
	threshold := cfg.UserFreezeThreshold.D().Microseconds()
	if threshold <= 0 {
		return userFreezeDefaultMS * 1000
	}
	return threshold
}

func userFreezePSIWindow(history []psiPoint, now time.Time, thresholdUS int64) (resource string, fullUS int64, ready, candidate bool) {
	if len(history) < 4 || now.Sub(history[0].at) < 4*time.Second {
		return "", 0, false, false
	}
	var ioUS, memUS int64
	for _, point := range history {
		ioUS += point.io
		memUS += point.mem
	}
	resource, fullUS = "io", ioUS
	if memUS > ioUS {
		resource, fullUS = "memory", memUS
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

func parseUserPressure(b []byte) (int64, int64, error) {
	var some, full int64
	seen := false
	for line := range strings.SplitSeq(string(b), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		var value int64
		for _, f := range fields[1:] {
			if after, ok := strings.CutPrefix(f, "total="); ok {
				n, err := strconv.ParseInt(after, 10, 64)
				if err != nil {
					return 0, 0, fmt.Errorf("parse PSI full total %q: %w", after, err)
				}
				value = n
			}
		}
		switch fields[0] {
		case "some":
			some = value
		case "full":
			full = value
			seen = true
		}
	}
	if !seen {
		return 0, 0, errors.New("PSI full total missing")
	}
	return some, full, nil
}

func userFreezeInputAccept(age *int64, unknown bool) bool {
	return unknown || age != nil && *age <= userInputFresh.Milliseconds()
}

func allSessionCgroups(root string) ([]string, error) {
	var paths []string
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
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

func (s *ioService) runUserFreezeObservation(ctx context.Context, cfg iowatch.Config) {
	inputs := newInputObserver()
	defer inputs.close()
	sources := make(chan iowatch.UserFreezeSource, 128)
	go followKwinJournal(ctx, filepath.Join(filepath.Dir(s.path), "kwin.cursor"), sources, func(err error) {
		now := time.Now()
		s.post(ctx, func() { s.warn(now, "user-freeze-kwin", "журнал kwin", err) })
	})
	var paths []string
	var lastScan time.Time
	states := map[string]*sessionPSIState{}
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	procDevices := []byte(nil)
	for {
		select {
		case <-ctx.Done():
			return
		case source := <-sources:
			s.post(ctx, func() { s.acceptUserFreeze(source, inputs) })
		case now := <-ticker.C:
			s.post(ctx, func() { s.refreshUserFreezeSnapshots(now) })
			procDevices = s.refreshInputDevices(ctx, now, inputs, procDevices)
			if _, err := inputs.poll(now, procDevices, true); err != nil {
				s.postUserFreezeWarnEvery(ctx, now, "user-freeze-input-read", "устройства ввода", err)
			}
			paths, lastScan = s.refreshSessionCgroups(ctx, now, paths, lastScan)
			s.observeSessionPSI(ctx, cfg, now, paths, states, inputs, sources)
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
	for len(st.history) > 0 && now.Sub(st.history[0].at) > userFreezeWindow {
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
			delete(states, path)
		}
	}
}

func (s *ioService) observeSessionCgroup(ctx context.Context, cfg iowatch.Config, now time.Time, path string, states map[string]*sessionPSIState, inputs *inputObserver, sources chan<- iowatch.UserFreezeSource) {
	ioTotal, err := readFullPSI(filepath.Join(path, "io.pressure"))
	if err != nil {
		s.postUserFreezeWarnEvery(ctx, now, "user-freeze-psi-io-"+path, "PSI io cgroup сессии", err)
		return
	}
	memTotal, err := readFullPSI(filepath.Join(path, "memory.pressure"))
	if err != nil {
		s.postUserFreezeWarnEvery(ctx, now, "user-freeze-psi-memory-"+path, "PSI memory cgroup сессии", err)
		return
	}
	st := states[path]
	if st == nil {
		st = &sessionPSIState{}
		states[path] = st
	}
	if !st.totals.at.IsZero() && (now.Sub(st.totals.at) > 1500*time.Millisecond || ioTotal < st.totals.io || memTotal < st.totals.mem) {
		st.history, st.fired, st.calibrated = nil, false, false
	}
	if !st.totals.at.IsZero() {
		st.history = append(st.history, psiPoint{at: now, io: ioTotal - st.totals.io, mem: memTotal - st.totals.mem})
	}
	st.totals = psiPoint{at: now, io: ioTotal, mem: memTotal}
	trimPSIHistory(st, now)
	s.considerSessionPSI(ctx, cfg, now, path, st, inputs, sources)
}

func (s *ioService) postUserFreezeWarnEvery(ctx context.Context, now time.Time, key, what string, err error) {
	if err == nil {
		return
	}
	s.post(ctx, func() { s.warnEvery(now, key, time.Minute, what, err) })
}

func (s *ioService) considerSessionPSI(ctx context.Context, cfg iowatch.Config, now time.Time, path string, st *sessionPSIState, inputs *inputObserver, sources chan<- iowatch.UserFreezeSource) {
	resource, value, ready, candidate := s.evaluateUserFreezeWindow(cfg, now, path, st)
	if !ready {
		return
	}
	s.logUserFreezeCalibration(path, resource, value, st)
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
	default:
		s.post(ctx, func() {
			s.warn(now, "user-freeze-events", "очередь событий", errors.New("очередь заполнена"))
		})
	}
}

func (s *ioService) evaluateUserFreezeWindow(cfg iowatch.Config, now time.Time, path string, st *sessionPSIState) (string, int64, bool, bool) {
	resource, value, ready, candidate := userFreezePSIWindow(st.history, now, userFreezeThreshold(cfg))
	if ready {
		s.logUserFreezeCalibration(path, resource, value, st)
	}
	return resource, value, ready, candidate
}

func (s *ioService) logUserFreezeCalibration(path, resource string, value int64, st *sessionPSIState) {
	if value >= 500_000 && !st.calibrated {
		st.calibrated = true
		s.a.log.Info("aguard io: user-freeze psi calibration", "cgroup", path, "resource", resource, "full_ms", value/1000)
	}
	if value < 500_000 {
		st.calibrated = false
	}
}

func (s *ioService) refreshUserFreezeSnapshots(now time.Time) {
	changed := false
	for i := range s.cases {
		c := &s.cases[i]
		if c.UserFreeze == nil || c.UserFreeze.SnapshotComplete || !now.After(c.Start.Add(20*time.Second)) {
			continue
		}
		c.UserFreeze.Machine = userFreezeMachineWindow(s.series, c.Start)
		c.UserFreeze.SnapshotComplete = true
		changed = true
	}
	if changed {
		s.save()
	}
}

func userFreezeMachineWindow(series *iowatch.Series, start time.Time) []iowatch.MachineSecond {
	rows := series.Rows(start.Add(-20 * time.Second)).Seconds()
	first := 0
	for first < len(rows) && rows[first].At.Before(start.Add(-20*time.Second)) {
		first++
	}
	last := first
	for last < len(rows) && !rows[last].At.After(start.Add(20*time.Second)) {
		last++
	}
	return append([]iowatch.MachineSecond(nil), rows[first:last]...)
}

func (s *ioService) acceptUserFreeze(source iowatch.UserFreezeSource, inputs *inputObserver) {
	s.acceptUserFreezeAt(source, inputs, time.Now())
}

func (s *ioService) acceptUserFreezeAt(source iowatch.UserFreezeSource, inputs *inputObserver, observedAt time.Time) {
	age, unknown := inputs.age(source.At, observedAt)
	if !userFreezeInputAccept(age, unknown) {
		return
	}
	for i := range s.cases {
		c := &s.cases[i]
		if c.UserFreeze == nil || source.At.Sub(c.End) > userFreezeMerge || source.At.Before(c.Start.Add(-userFreezeMerge)) {
			continue
		}
		if source.At.Before(c.Start) {
			c.Start = source.At
		}
		if source.At.After(c.End) {
			c.End = source.At
		}
		c.DurMS = max(int64(0), c.End.Sub(c.Start).Milliseconds())
		c.UserFreeze.Sources = append(c.UserFreeze.Sources, source)
		if unknown {
			c.UserFreeze.InputUnknown = true
			c.UserFreeze.InputAgeMS = nil
		} else if !c.UserFreeze.InputUnknown {
			c.UserFreeze.InputAgeMS = age
		}
		s.save()
		return
	}
	uf := &iowatch.UserFreeze{Sources: []iowatch.UserFreezeSource{source}, InputUnknown: unknown}
	if !unknown {
		uf.InputAgeMS = age
	}
	start := source.At
	uf.Machine = userFreezeMachineWindow(s.series, start)
	for i := range s.cases {
		prev := &s.cases[i]
		if prev.Start.Before(start.Add(20*time.Second)) && prev.End.After(start.Add(-20*time.Second)) {
			uf.Overlaps = append(uf.Overlaps, prev.Start)
		}
	}
	s.cases = append(s.cases, iowatch.Case{Start: start, End: start, DurMS: 0, UserFreeze: uf, BootID: s.bootID})
	s.a.log.Info("aguard io: фриз пользователя", "source", source.Kind, "cgroup", source.Cgroup, "input_unknown", unknown)
	s.save()
}
