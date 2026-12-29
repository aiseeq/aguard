package track

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/record"
	"github.com/aiseeq/aguard/internal/trackfd"
	"golang.org/x/sys/unix"
)

func TestApplyUsageIntegral(t *testing.T) {
	born := time.Unix(1000, 0)
	e := &record.Entry{Born: born, Owner: &record.Owner{}}
	applyUsage(e, 100, 1, born.Add(10*time.Second)) // рост от нуля: 100/2*10
	if e.ByteSec != 500 {
		t.Fatalf("первый замер: %v", e.ByteSec)
	}
	applyUsage(e, 300, 2, born.Add(20*time.Second)) // трапеция (100+300)/2*10
	if e.ByteSec != 2500 || e.MaxBytes != 300 || e.Bytes != 300 {
		t.Fatalf("второй замер: %+v", e)
	}
	applyUsage(e, 0, 0, born.Add(30*time.Second))
	if e.MaxBytes != 300 || e.MaxFiles != 2 || e.ByteSec != 4000 {
		t.Fatalf("после удаления содержимого: %+v", e)
	}
	old := &record.Entry{Born: born} // старше сторожа: размер считаем постоянным
	applyUsage(old, 100, 1, born.Add(10*time.Second))
	if old.ByteSec != 1000 {
		t.Fatalf("запись без создателя: %v", old.ByteSec)
	}
}

func TestMarkRootsSkipsFailedRootAndWarnsOnce(t *testing.T) {
	bad, good := t.TempDir(), t.TempDir()
	var logs bytes.Buffer
	tr := &Tracker{
		cfg:     Config{Roots: []string{bad, good}},
		log:     slog.New(slog.NewTextHandler(&logs, nil)),
		watched: map[string]string{}, watchKey: map[string]string{},
		openFan: unprivFan,
	}
	var marked []string
	tr.markFn = func(_ int, root string) (string, error) {
		if root == bad {
			return "", fmt.Errorf("fanotify_mark %s: %w", root, unix.EXDEV)
		}
		marked = append(marked, root)
		return "tmp-handle", nil
	}
	if err := tr.markRoots(); err != nil {
		t.Fatalf("ошибка одного корня остановила сторож: %v", err)
	}
	if len(marked) != 1 || marked[0] != good || !strings.HasSuffix(tr.watched[good], ":tmp-handle") {
		t.Fatalf("отмеченные корни = %v, watched = %v", marked, tr.watched)
	}
	if len(tr.unmarkedRoots) != 1 || tr.unmarkedRoots[0] != bad {
		t.Fatalf("неотмеченные корни = %v", tr.unmarkedRoots)
	}
	if got := strings.Count(logs.String(), "папка без метки"); got != 1 {
		t.Fatalf("WARN о пропущенном корне = %d, лог: %s", got, logs.String())
	}
	tr2 := &Tracker{cfg: Config{Roots: []string{bad, good}},
		log: slog.New(slog.NewTextHandler(&logs, nil)), watched: map[string]string{}, watchKey: map[string]string{},
		openFan: unprivFan,
		markFn: func(_ int, root string) (string, error) {
			if root == bad {
				return "", fmt.Errorf("fanotify_mark %s: %w", root, unix.EXDEV)
			}
			return "tmp-handle", nil
		}}
	if err := tr2.markRoots(); err != nil || strings.Count(logs.String(), "папка без метки") != 1 {
		t.Fatalf("повторный трекер вернул %v, WARN count=%d: %s", err, strings.Count(logs.String(), "папка без метки"), logs.String())
	}
}

func TestFanMarkRemovesMarkWhenHandleLookupFails(t *testing.T) {
	var calls []uint
	mark := func(_ int, flags uint, _ uint64, _ int, _ string) error {
		calls = append(calls, flags)
		return nil
	}
	wantErr := errors.New("handle lookup failed")
	key, err := fanMarkWith(12, "/fake", mark, func(int, string, int) (unix.FileHandle, int, error) {
		return unix.FileHandle{}, 0, wantErr
	})
	if key != "" || !errors.Is(err, wantErr) {
		t.Fatalf("fanMarkWith = %q, %v; want lookup error", key, err)
	}
	if len(calls) != 2 || calls[0] != unix.FAN_MARK_ADD || calls[1] != unix.FAN_MARK_REMOVE {
		t.Fatalf("метки = %v; ожидаются ADD затем REMOVE", calls)
	}
}

func TestFanMarkCleanupFailureRequiresFreshGroup(t *testing.T) {
	var calls []uint
	removeErr := errors.New("remove denied")
	_, err := fanMarkWith(12, "/bad-handle", func(_ int, flags uint, _ uint64, _ int, _ string) error {
		calls = append(calls, flags)
		if flags == unix.FAN_MARK_REMOVE {
			return removeErr
		}
		return nil
	}, func(int, string, int) (unix.FileHandle, int, error) {
		return unix.FileHandle{}, 0, unix.EXDEV
	})
	if !errors.Is(err, errFanMarkCleanup) || !errors.Is(err, removeErr) || len(calls) != 2 {
		t.Fatalf("cleanup failure = %v calls=%v; expected fatal cleanup failure", err, calls)
	}
	badRoot := t.TempDir()
	tr := &Tracker{cfg: Config{Roots: []string{badRoot, "/tmp"}}, log: slog.New(slog.DiscardHandler),
		watched: map[string]string{}, watchKey: map[string]string{},
		markFn: func(_ int, root string) (string, error) {
			if root == badRoot {
				return "", err
			}
			return "tmp-handle", nil
		}, openFan: unprivFan}
	if err := tr.markRoots(); !errors.Is(err, errFanMarkCleanup) || tr.watched["/tmp"] != "" {
		t.Fatalf("небезопасная группа продолжила разбор событий: err=%v watched=%v", err, tr.watched)
	}
}

func TestMarkRootsReturnsErrorWhenAllRootsFail(t *testing.T) {
	tr := &Tracker{cfg: Config{Roots: []string{t.TempDir()}}, log: slog.New(slog.DiscardHandler),
		watched: map[string]string{}, watchKey: map[string]string{},
		markFn: func(int, string) (string, error) { return "", unix.EXDEV }}
	if err := tr.markRoots(); !errors.Is(err, unix.EXDEV) {
		t.Fatalf("ошибка всех корней = %v, ожидался EXDEV", err)
	}
}

// Tracker должен разнести метки по группам, когда корни находятся на разных ФС.
func TestFanotifyMarksRootsOnTwoFilesystems(t *testing.T) {
	fs := []string{os.Getenv("HOME"), filepath.Join(os.Getenv("HOME"), "agent-data")}
	if fs[0] == "" {
		t.Fatal("HOME не задан")
	}
	roots := make([]string, 2)
	devs := make([]uint64, 2)
	for i, base := range fs {
		var baseStat unix.Stat_t
		if err := unix.Stat(base, &baseStat); err != nil {
			if i == 1 && errors.Is(err, unix.ENOENT) {
				t.Skip("~/agent-data отсутствует: второй ФС нет")
			}
			t.Fatalf("stat корня файловой системы %s до fanotify: %v", base, err)
		}
		root, err := os.MkdirTemp(base, "aguard-two-fs-")
		if err != nil {
			t.Fatalf("временная папка на %s: %v", base, err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(root) })
		var st unix.Stat_t
		if err := unix.Stat(root, &st); err != nil {
			t.Fatal(err)
		}
		roots[i], devs[i] = root, uint64(st.Dev)
		var fsStat unix.Statfs_t
		if err := unix.Statfs(root, &fsStat); err != nil {
			t.Fatal(err)
		}
		t.Logf("файловая система %d: path=%s st_dev=%d fsid=%x type=%x", i+1, root, st.Dev, fsStat.Fsid, fsStat.Type)
	}
	if devs[0] == devs[1] {
		t.Skipf("второй файловой системы нет: выбранные корни имеют st_dev=%d", devs[0])
	}
	pair := unprivPair(t)
	t.Cleanup(func() { _ = unix.Close(pair.Conn) })
	tr := &Tracker{cfg: Config{Roots: roots}, log: slog.New(slog.DiscardHandler), watched: map[string]string{}, watchKey: map[string]string{}, fd: pair.Fan}
	defer tr.closeGroups()
	tr.openFan = unprivFan
	if err := tr.markRoots(); err != nil {
		t.Fatalf("метки корней разных ФС: %v", err)
	}
	if len(tr.groups) != 2 || len(tr.watched) != 2 {
		t.Fatalf("группы=%d, метки=%v", len(tr.groups), tr.watched)
	}
	for i, root := range roots {
		var st unix.Stat_t
		_ = unix.Stat(root, &st)
		if !strings.HasPrefix(tr.watched[root], fmt.Sprintf("%d:", st.Dev)) {
			t.Fatalf("корень %d не привязан к группе своей ФС: %s -> %s", i+1, root, tr.watched[root])
		}
	}
}

func TestRunTracksCreateRenameDeleteOnTwoFilesystems(t *testing.T) {
	bases := []string{os.Getenv("HOME"), filepath.Join(os.Getenv("HOME"), "agent-data")}
	if bases[0] == "" {
		t.Fatal("HOME не задан")
	}
	roots := make([]string, len(bases))
	var dev [2]uint64
	for i, base := range bases {
		if _, err := os.Stat(base); err != nil && i == 1 && errors.Is(err, os.ErrNotExist) {
			t.Skip("~/agent-data отсутствует: второй ФС нет")
		}
		root, err := os.MkdirTemp(base, "aguard-two-fs-run-")
		if err != nil {
			t.Fatalf("новая папка на %s: %v", base, err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(root) })
		var st unix.Stat_t
		if err := unix.Stat(root, &st); err != nil {
			t.Fatal(err)
		}
		roots[i], dev[i] = root, uint64(st.Dev)
	}
	if dev[0] == dev[1] {
		t.Skipf("второй файловой системы нет: выбранные корни имеют st_dev=%d", dev[0])
	}
	cfg := runConfig(t, roots[0])
	cfg.Roots = roots
	for _, root := range roots {
		cfg.Containers = append(cfg.Containers, filepath.Join(root, "third-fs-late-container"))
	}
	for _, root := range roots {
		cfg.Containers = append(cfg.Containers, filepath.Join(root, "late-container"))
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	res := make(chan error, 1)
	joined := false
	t.Cleanup(func() {
		cancel()
		if !joined {
			select {
			case <-res:
			case <-time.After(10 * time.Second):
				t.Error("сторож не завершился при очистке теста")
			}
		}
	})
	pair := unprivPair(t)
	openFan := unprivFan
	tombs := newTombs(time.Minute, slog.New(slog.DiscardHandler))
	var trackLogs lockedBuffer
	lg := slog.New(slog.NewTextHandler(&trackLogs, nil))
	go func() {
		res <- RunShared(ctx, cfg, pair.Fan, tombs, openFan, lg)
	}()
	logPath := filepath.Join(cfg.StateDir, record.OwnersFile)
	if !waitForTrackerStart(&trackLogs, time.Now().Add(10*time.Second)) {
		t.Fatalf("сторож на двух ФС не поднялся: %s", trackLogs.String())
	}
	want := make(map[string]map[string]bool)
	for i, root := range roots {
		a := filepath.Join(root, "created")
		b := filepath.Join(root, "renamed")
		if err := os.WriteFile(a, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		// Запись, исчезнувшая до разбора события, в журнал не идёт: каждый шаг ждёт следа прошлого.
		if !waitForEntry(cfg.RunDir, a, time.Now().Add(10*time.Second)) {
			t.Fatalf("созданная запись не появилась в снимке с создателем: %s; log=%s", a, trackLogs.String())
		}
		if err := os.Rename(a, b); err != nil {
			t.Fatal(err)
		}
		if !waitForJournalEvent(logPath, b, record.EvRename, time.Now().Add(10*time.Second)) {
			t.Fatalf("переименование не дошло до журнала: %s; log=%s", b, trackLogs.String())
		}
		if err := os.Remove(b); err != nil {
			t.Fatal(err)
		}
		container := filepath.Join(root, "late-container")
		if err := os.Mkdir(container, 0o700); err != nil {
			t.Fatal(err)
		}
		// Повторяем разные имена до события: оно подтверждает, что метка
		// появившегося контейнера уже установлена.
		want[b] = map[string]bool{record.EvRename: false, record.EvDelete: false}
		deadline := time.Now().Add(10 * time.Second)
		for attempt := 0; ; attempt++ {
			select {
			case err := <-res:
				joined = true
				t.Fatalf("сторож завершился до поздней папки %s: %v; log=%s", container, err, trackLogs.String())
			default:
			}
			inner := filepath.Join(container, fmt.Sprintf("inner-created-%d-%d", i, attempt))
			if err := os.WriteFile(inner, []byte("y"), 0o600); err != nil {
				t.Fatal(err)
			}
			window := time.Now().Add(50 * time.Millisecond)
			if window.After(deadline) {
				window = deadline
			}
			if waitForEntry(cfg.RunDir, inner, window) {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("поздно созданная папка не отслеживает файлы: %s; log=%s", container, trackLogs.String())
			}
		}
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		f, err := os.Open(logPath)
		if err == nil {
			_, _ = record.ParseEvents(f, func(e record.Event) {
				if kinds := want[e.Path]; kinds != nil {
					if _, ok := kinds[e.Ev]; ok {
						kinds[e.Ev] = e.Owner != nil && e.Owner.Proc.Pid == os.Getpid()
					}
				}
			})
			_ = f.Close()
		}
		done := true
		for _, kinds := range want {
			for _, ok := range kinds {
				done = done && ok
			}
		}
		if done {
			break
		}
		select {
		case err := <-res:
			joined = true
			t.Fatalf("сторож завершился до событий: %v", err)
		default:
		}
		if time.Now().After(deadline) {
			b, _ := os.ReadFile(logPath)
			t.Fatalf("не все пути и создатели пришли с обеих ФС: wanted=%v journal=%s", want, b)
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	select {
	case err := <-res:
		joined = true
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("сторож не закрыл группу после отмены")
	}
}

func TestRunTracksThirdFilesystem(t *testing.T) {
	baseA, baseB := os.Getenv("HOME"), filepath.Join(os.Getenv("HOME"), "agent-data")
	var stA, stB, stTmp unix.Stat_t
	if err := unix.Stat(baseA, &stA); err != nil {
		t.Fatal(err)
	}
	if err := unix.Stat(baseB, &stB); errors.Is(err, unix.ENOENT) {
		t.Skip("~/agent-data отсутствует: второй ФС нет")
	} else if err != nil {
		t.Fatal(err)
	}
	if err := unix.Stat("/tmp", &stTmp); err != nil {
		t.Fatalf("stat /tmp до слежения: %v", err)
	}
	if stA.Dev == stB.Dev {
		t.Skip("~/agent-data не на второй ФС")
	}
	if stTmp.Dev == stA.Dev || stTmp.Dev == stB.Dev {
		t.Fatalf("/tmp не добавляет третью ФС: st_dev=%d, корни=%d и %d", stTmp.Dev, stA.Dev, stB.Dev)
	}
	roots := make([]string, 0, 3)
	for _, base := range []string{baseA, baseB, "/tmp"} {
		root, err := os.MkdirTemp(base, "aguard-three-fs-")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(root) })
		roots = append(roots, root)
	}
	cfg := runConfig(t, roots[0])
	cfg.Roots = roots
	for _, root := range roots {
		cfg.Containers = append(cfg.Containers, filepath.Join(root, "third-fs-late-container"))
	}
	pair := unprivPair(t)
	t.Cleanup(func() { _ = unix.Close(pair.Conn) })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	res := make(chan error, 1)
	joined := false
	t.Cleanup(func() {
		cancel()
		if !joined {
			select {
			case <-res:
			case <-time.After(10 * time.Second):
				t.Error("сторож не завершился при очистке теста")
			}
		}
	})
	var logs lockedBuffer
	lg := slog.New(slog.NewTextHandler(&logs, nil))
	tombs := newTombs(time.Minute, slog.New(slog.DiscardHandler))
	go func() {
		res <- RunShared(ctx, cfg, pair.Fan, tombs, unprivFan, lg)
	}()
	if !waitForTrackerStart(&logs, time.Now().Add(10*time.Second)) {
		t.Fatalf("сторож не поднялся: %s", logs.String())
	}
	for _, root := range roots {
		p := filepath.Join(root, "third-fs-created")
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if !waitForEntry(cfg.RunDir, p, time.Now().Add(10*time.Second)) {
			t.Fatalf("нет записи с создателем для %s", p)
		}
		container := filepath.Join(root, "third-fs-late-container")
		if err := os.Mkdir(container, 0o700); err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(10 * time.Second)
		for attempt := 0; ; attempt++ {
			inner := filepath.Join(container, fmt.Sprintf("late-%d", attempt))
			if err := os.WriteFile(inner, []byte("y"), 0o600); err != nil {
				t.Fatal(err)
			}
			window := time.Now().Add(50 * time.Millisecond)
			if window.After(deadline) {
				window = deadline
			}
			if waitForEntry(cfg.RunDir, inner, window) {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("поздний контейнер не отслеживается: %s", container)
			}
		}
	}
	cancel()
	select {
	case err := <-res:
		joined = true
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("сторож не завершился")
	}
}

func waitForTrackerStart(logs *lockedBuffer, deadline time.Time) bool {
	for time.Now().Before(deadline) {
		if strings.Contains(logs.String(), "следим за") {
			return true
		}
		time.Sleep(5 * time.Millisecond)
	}
	return false
}

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestWatchKeyIncludesFilesystem(t *testing.T) {
	tr := &Tracker{watchKey: map[string]string{"55:same-handle": "/home/root", "64513:same-handle": "/xfs/root"}}
	for _, tc := range []struct {
		dev  uint64
		want string
	}{{55, "/home/root"}, {64513, "/xfs/root"}} {
		got, watched, err := tr.dirOf(&fevent{group: tc.dev}, &dirName{key: "same-handle"})
		if err != nil || !watched || got != tc.want {
			t.Fatalf("ФС %d: path=%q watched=%v err=%v", tc.dev, got, watched, err)
		}
	}
}

// Переполнение любой группы ведёт к полной сверке, и сорванный замер её не отменяет.
func TestOverflowRequestsFullReconcile(t *testing.T) {
	tr := &Tracker{log: slog.New(slog.DiscardHandler), lastFull: time.Now()}
	if err := tr.handle(&fevent{ovf: true, group: 64513}); err != nil {
		t.Fatal(err)
	}
	if !tr.lastFull.IsZero() {
		t.Fatal("после переполнения полная сверка не назначена")
	}
	if err := tr.finishMeasure(measureDone{job: measureJob{full: true}, err: context.Canceled}); err != nil {
		t.Fatal(err)
	}
	if !tr.lastFull.IsZero() {
		t.Fatal("сорванный замер снял назначенную сверку")
	}
}

// fanGroups — открытые группы fanotify этого процесса.
func fanGroups(t *testing.T) (n int) {
	t.Helper()
	fds, err := filepath.Glob("/proc/self/fd/*")
	if err != nil {
		t.Fatal(err)
	}
	for _, fd := range fds {
		if to, err := os.Readlink(fd); err == nil && to == "anon_inode:[fanotify]" {
			n++
		}
	}
	return n
}

// Контейнер появился на ходу и лежит на новой файловой системе: её группа открывается и читается без перезапуска, а
// первый отказ helper исправляет часовой повтор. После остановки открытых групп не остаётся.
func TestRunSharedReadsGroupOpenedLater(t *testing.T) {
	for _, tc := range []struct {
		name  string
		fails int32
	}{{"сразу", 0}, {"после отказа helper", 1}} {
		t.Run(tc.name, func(t *testing.T) { runGroupOpenedLater(t, tc.fails) })
	}
}

func runGroupOpenedLater(t *testing.T, fails int32) {
	t.Helper()
	root := t.TempDir()
	if !exists("/dev/shm") {
		t.Skip("нет /dev/shm: вторая файловая система не найдена")
	}
	other, err := os.MkdirTemp("/dev/shm", "aguard-late-fs-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(other) })
	var a, b unix.Stat_t
	if err := errors.Join(unix.Stat(root, &a), unix.Stat(other, &b)); err != nil {
		t.Fatal(err)
	}
	if a.Dev == b.Dev {
		t.Skip("/dev/shm на той же файловой системе, что временная папка")
	}
	cfg := runConfig(t, root)
	cfg.hourly = 100 * time.Millisecond
	late := filepath.Join(root, "late")
	cfg.Containers = []string{late}
	runtime.GC() // группы прежних тестов, брошенные без Close, закрывает сборщик мусора
	before := fanGroups(t)
	fd, err := unprivFan()
	if err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	open := func() (int, error) {
		if calls.Add(1) <= fails {
			return -1, errors.New("helper занят")
		}
		return unprivFan()
	}
	var logs lockedBuffer
	lg := slog.New(slog.NewTextHandler(&logs, nil))
	ctx, cancel := context.WithCancel(t.Context())
	res := make(chan error, 1)
	go func() { res <- RunShared(ctx, cfg, fd, newTombs(time.Minute, lg), open, lg) }()
	defer func() {
		cancel()
		if err := <-res; err != nil {
			t.Error(err)
		}
		if after := fanGroups(t); after != before {
			t.Errorf("групп fanotify до запуска %d, после остановки %d", before, after)
		}
	}()
	if !waitForTrackerStart(&logs, time.Now().Add(10*time.Second)) {
		t.Fatalf("сторож не поднялся: %s", logs.String())
	}
	if err := os.Symlink(other, late); err != nil {
		t.Fatal(err)
	}
	for attempt := range 100 { // метка ставится по событию: файл, созданный раньше неё, событием не придёт
		name := fmt.Sprintf("inner-%d", attempt)
		if err := os.WriteFile(filepath.Join(other, name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if waitForEntry(cfg.RunDir, filepath.Join(late, name), time.Now().Add(100*time.Millisecond)) {
			return
		}
	}
	t.Fatalf("события новой файловой системы не читаются, групп запрошено %d: %s", calls.Load(), logs.String())
}

// Ни одной папки ещё нет: слежение ждёт их и по отмене выходит сразу.
func TestRunSharedStopsWithoutMarks(t *testing.T) {
	cfg := runConfig(t, "")
	cfg.Roots, cfg.Containers = nil, []string{filepath.Join(t.TempDir(), "absent")}
	fd, err := unprivFan()
	if err != nil {
		t.Fatal(err)
	}
	var logs lockedBuffer
	lg := slog.New(slog.NewTextHandler(&logs, nil))
	ctx, cancel := context.WithCancel(t.Context())
	res := make(chan error, 1)
	go func() { res <- RunShared(ctx, cfg, fd, newTombs(time.Minute, lg), unprivFan, lg) }()
	if !waitForTrackerStart(&logs, time.Now().Add(10*time.Second)) {
		t.Fatalf("сторож не поднялся: %s", logs.String())
	}
	cancel()
	select {
	case err := <-res:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("сторож без меток не остановился")
	}
}

// Разовый отказ helper в группе для второй файловой системы не лишает корень слежения до перезапуска; то же с
// контейнером, появившимся под непомеченным родителем.
func TestRetryMarksAfterTransientFailure(t *testing.T) {
	root, late, fail := t.TempDir(), filepath.Join(t.TempDir(), "late"), true
	tr := &Tracker{cfg: Config{Roots: []string{root}, Containers: []string{late}}, log: slog.New(slog.DiscardHandler), lastFull: time.Now(),
		watched: map[string]string{}, watchKey: map[string]string{}, markFn: func(_ int, dir string) (string, error) {
			if fail {
				return "", errors.New("helper занят")
			}
			return dir, nil
		}}
	if err := tr.markRoots(); err == nil || len(tr.unmarkedRoots) != 1 {
		t.Fatalf("корень помечен при отказе: err=%v unmarked=%v", err, tr.unmarkedRoots)
	}
	fail = false
	if err := os.Mkdir(late, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := tr.retryMarks(); err != nil {
		t.Fatal(err)
	}
	if tr.watched[root] == "" || tr.watched[late] == "" || len(tr.unmarkedRoots) != 0 || !tr.lastFull.IsZero() {
		t.Fatalf("после повтора watched=%v unmarked=%v lastFull=%v", tr.watched, tr.unmarkedRoots, tr.lastFull)
	}
}

// Контейнер удалён и создан заново под непомеченным родителем: часовой повтор ставит метку на новую папку, а
// нетронутую второй раз не метит.
func TestRetryMarksRecreatedContainer(t *testing.T) {
	kept, again := t.TempDir(), filepath.Join(t.TempDir(), "again")
	mkdir := func() {
		t.Helper()
		if err := os.Mkdir(again, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	mkdir()
	var marked []string
	tr := &Tracker{cfg: Config{Containers: []string{kept, again}}, log: slog.New(slog.DiscardHandler), lastFull: time.Now(),
		watched: map[string]string{}, watchKey: map[string]string{}, markFn: func(_ int, dir string) (string, error) {
			marked = append(marked, dir)
			return dirKey(dir, unix.NameToHandleAt)
		}}
	round := func(want ...string) {
		t.Helper()
		marked = nil
		if err := tr.retryMarks(); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(marked, want) {
			t.Fatalf("помечены %v, нужны %v", marked, want)
		}
	}
	round(kept, again)
	tr.lastFull = time.Now()
	round()
	if tr.lastFull.IsZero() {
		t.Fatal("полная сверка без новых меток")
	}
	old := tr.watched[again]
	if err := os.Remove(again); err != nil {
		t.Fatal(err)
	}
	round() // папки нет: метить нечего
	mkdir()
	round(again)
	if key := tr.watched[again]; key == old || tr.watchKey[key] != again || tr.watchKey[old] != "" || !tr.lastFull.IsZero() {
		t.Fatalf("ключ %q (был %q), обратные ключи %v, сверка %v", key, old, tr.watchKey, tr.lastFull)
	}
}

func TestLegacyFanHelperSkipsSecondFilesystem(t *testing.T) {
	home := os.Getenv("HOME")
	other := filepath.Join(home, "agent-data")
	var a, b unix.Stat_t
	if err := unix.Stat(home, &a); err != nil {
		t.Fatal(err)
	}
	if err := unix.Stat(other, &b); errors.Is(err, unix.ENOENT) {
		t.Skip("~/agent-data отсутствует: второй ФС нет")
	} else if err != nil {
		t.Fatal(err)
	}
	if a.Dev == b.Dev {
		t.Skip("~/agent-data не на второй ФС")
	}
	first, err := os.MkdirTemp(home, "aguard-legacy-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(first) })
	second, err := os.MkdirTemp(other, "aguard-legacy-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(second) })
	pair := unprivPair(t)
	t.Cleanup(func() { _ = unix.Close(pair.Conn) })
	cfg := runConfig(t, first)
	cfg.Roots = []string{first, second}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	res := make(chan error, 1)
	joined := false
	t.Cleanup(func() {
		cancel()
		if !joined {
			select {
			case <-res:
			case <-time.After(10 * time.Second):
				t.Error("сторож не завершился при очистке теста")
			}
		}
	})
	var logs lockedBuffer
	lg := slog.New(slog.NewTextHandler(&logs, nil))
	go func() {
		res <- RunShared(ctx, cfg, pair.Fan, newTombs(time.Minute, slog.New(slog.DiscardHandler)),
			func() (int, error) { return -1, errors.New("helper does not support F") }, lg)
	}()
	if !waitForTrackerStart(&logs, time.Now().Add(10*time.Second)) {
		t.Fatalf("сторож со старым helper не поднялся: %s", logs.String())
	}
	p := filepath.Join(first, "still-tracked")
	if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !waitForEntry(cfg.RunDir, p, time.Now().Add(10*time.Second)) {
		t.Fatalf("первая ФС не отслеживается старым helper; log=%s", logs.String())
	}
	cancel()
	select {
	case err := <-res:
		joined = true
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("сторож со старым helper не завершился")
	}
	if !strings.Contains(logs.String(), "папка без метки") {
		t.Fatalf("корень второй ФС не пропущен с WARN: %s", logs.String())
	}
}

// waitForEntry ждёт в снимке запись target, созданную этим процессом.
func waitForEntry(runDir, target string, deadline time.Time) bool {
	for time.Now().Before(deadline) {
		if s := Snapshot(runDir); s != nil && slices.ContainsFunc(s.Entries, func(e record.Entry) bool {
			return e.Path == target && e.Owner != nil && e.Owner.Proc.Pid == os.Getpid()
		}) {
			return true
		}
		time.Sleep(5 * time.Millisecond)
	}
	return false
}

func waitForJournalEvent(path, target, kind string, deadline time.Time) bool {
	for time.Now().Before(deadline) {
		f, err := os.Open(path)
		if err == nil {
			found := false
			_, _ = record.ParseEvents(f, func(e record.Event) { found = found || (e.Path == target && e.Ev == kind) })
			_ = f.Close()
			if found {
				return true
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	return false
}

func TestParseDirName(t *testing.T) {
	h := []byte{1, 2, 3, 4, 5, 6, 7, 8}
	body := make([]byte, 8+8)
	binary.LittleEndian.PutUint32(body[8:], uint32(len(h)))
	binary.LittleEndian.PutUint32(body[12:], 0x81)
	body = append(append(body, h...), []byte("claude-tmp\x00\x00\x00")...)
	dn := parseDirName(body)
	if dn == nil || dn.name != "claude-tmp" || dn.key != "129:0102030405060708" {
		t.Fatalf("parseDirName: %+v", dn)
	}
	if parseDirName(body[:10]) != nil {
		t.Error("короткая запись разобрана")
	}
}

// Удаление должно доходить до журнала и снимка, даже когда замерять нечего
// (все записи старые и уже замерены) — иначе отчёт показывал бы удалённое.
func TestDeleteReachesLogAndSnapshot(t *testing.T) {
	dir := t.TempDir()
	l, err := openEventLog(filepath.Join(dir, record.OwnersFile), 0, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	defer l.close()
	now := time.Now()
	born := now.Add(-48 * time.Hour)
	tr := &Tracker{
		cfg:     Config{RunDir: dir, StateDir: dir, Young: 15 * time.Minute, Persist: time.Hour},
		owners:  l,
		log:     slog.New(slog.DiscardHandler),
		entries: map[string]*record.Entry{},
		watched: map[string]string{},
	}
	for _, p := range []string{"/tmp/old-a", "/tmp/old-b"} {
		tr.entries[p] = &record.Entry{Path: p, Born: born, Bytes: 100 << 20, MaxBytes: 100 << 20, MeasuredAt: now}
	}
	tr.save(false)
	tr.remove("/tmp/old-a", record.EvDelete, "", now)
	if !tr.dirty {
		t.Fatal("удаление не пометило таблицу изменённой")
	}
	tr.startMeasure(t.Context(), make(chan measureDone, 1), false) // молодых нет: замера не будет
	if tr.measuring {
		t.Fatal("замер запущен без записей")
	}
	st := Snapshot(dir)
	if st == nil {
		t.Fatal("снимок в памяти не опубликован")
	}
	if len(st.Entries) != 1 || st.Entries[0].Path != "/tmp/old-b" {
		t.Fatalf("в снимке осталось удалённое: %+v", st.Entries)
	}
	f, err := os.Open(filepath.Join(dir, record.OwnersFile))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var got []record.Event
	if _, err := record.ParseEvents(f, func(e record.Event) { got = append(got, e) }); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Ev != record.EvDelete || got[0].LifeS < 47*3600 || got[0].MaxBytes != 100<<20 || !got[0].Measured {
		t.Fatalf("строка удаления: %+v", got)
	}
}

// Потоковый снимок читается в то же, что json.Marshal(record.State).
func TestWriteStateMatchesMarshal(t *testing.T) {
	now := time.Date(2026, 11, 2, 2, 40, 0, 0, time.UTC)
	own := &record.Owner{Proc: record.Proc{Pid: 7, Comm: "node", Args: `node <x> & "y"`, UID: 1000, State: record.ProcOK},
		Chain: []record.Link{{Pid: 6, Comm: "claude"}}, Session: &record.Session{Pid: 6, Via: "ppid"}}
	for _, es := range [][]*record.Entry{
		nil,
		{{Path: "/tmp/a", Ino: 1, UID: 0, Born: now}, {Path: "/tmp/b", Dir: true, Ino: 2, UID: 1000, Born: now, Owner: own, Bytes: 4096, MeasuredAt: now}},
	} {
		s := record.State{Updated: now, Started: now.Add(-time.Hour), Roots: []string{"/tmp"}}
		var buf bytes.Buffer
		if err := writeState(&buf, &s, es); err != nil {
			t.Fatal(err)
		}
		want := s
		want.Entries = make([]record.Entry, 0, len(es))
		for _, e := range es {
			want.Entries = append(want.Entries, *e)
		}
		wb, err := json.Marshal(want)
		if err != nil {
			t.Fatal(err)
		}
		var got, exp any
		if err := json.Unmarshal(buf.Bytes(), &got); err != nil {
			t.Fatalf("снимок не JSON: %v\n%s", err, buf.String())
		}
		if err := json.Unmarshal(wb, &exp); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, exp) {
			t.Fatalf("снимок расходится с json.Marshal:\n%s\n%s", buf.String(), wb)
		}
	}
}

func TestStartInitialMeasure(t *testing.T) {
	dir := t.TempDir()
	watchedExtra := t.TempDir()
	container := filepath.Join(dir, "container")
	if err := os.Mkdir(container, 0o755); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour)
	cases := []struct {
		name     string
		lastFull time.Time
		full     bool
	}{
		{name: "recent", lastFull: time.Now().Add(-time.Hour), full: false},
		{name: "missing", full: true},
		{name: "expired", lastFull: time.Now().Add(-7 * time.Hour), full: true},
		{name: "future", lastFull: time.Now().Add(time.Hour), full: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tr := &Tracker{
				cfg:        Config{Full: 6 * time.Hour, Young: 2 * time.Hour},
				lastFull:   tc.lastFull,
				entries:    map[string]*record.Entry{},
				watched:    map[string]string{dir: "root-key", watchedExtra: "extra-key"},
				containers: map[string]bool{container: true},
			}
			tr.entries[filepath.Join(dir, "young")] = &record.Entry{Path: filepath.Join(dir, "young"), Born: time.Now().Add(-time.Hour), MeasuredAt: old}
			tr.entries[filepath.Join(dir, "old-measured")] = &record.Entry{Path: filepath.Join(dir, "old-measured"), Born: time.Now().Add(-24 * time.Hour), MeasuredAt: old}
			tr.entries[filepath.Join(dir, "old-unmeasured")] = &record.Entry{Path: filepath.Join(dir, "old-unmeasured"), Born: time.Now().Add(-24 * time.Hour)}
			done := make(chan measureDone, 1)
			tr.startInitialMeasure(t.Context(), done)
			got := <-done
			wantDirs := map[string]bool{dir: true, watchedExtra: true, container: true}
			gotDirs := make(map[string]bool, len(got.job.dirs))
			for _, d := range got.job.dirs {
				gotDirs[d] = true
			}
			if got.job.full != tc.full || !got.job.list || !reflect.DeepEqual(gotDirs, wantDirs) {
				t.Fatalf("стартовое задание: full=%v list=%v dirs=%v", got.job.full, got.job.list, got.job.dirs)
			}
			wantItems := map[string]bool{
				filepath.Join(dir, "young"):          true,
				filepath.Join(dir, "old-unmeasured"): true,
			}
			if tc.full {
				wantItems[filepath.Join(dir, "old-measured")] = true
			}
			gotItems := make(map[string]bool, len(got.job.items))
			for _, it := range got.job.items {
				gotItems[it.path] = true
			}
			if !reflect.DeepEqual(gotItems, wantItems) {
				t.Fatalf("записи в задании: got %v, want %v", gotItems, wantItems)
			}
		})
	}
}

// Папка переехала, удалена или стала файлом: её записи закрываются, хотя листинга у неё нет; запись, которую не удалось
// проверить или которая на месте, остаётся.
func TestReconcileClosesEntriesOfGoneDirs(t *testing.T) {
	dir := t.TempDir()
	file, unlisted := filepath.Join(dir, "file"), filepath.Join(dir, "unlisted")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(unlisted, 0o700); err != nil {
		t.Fatal(err)
	}
	owners, err := openEventLog(filepath.Join(dir, record.OwnersFile), 0, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	defer owners.close()
	kept := filepath.Join(unlisted, "b")
	if err := os.WriteFile(kept, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	tr := &Tracker{log: slog.New(slog.DiscardHandler), owners: owners, entries: map[string]*record.Entry{}}
	gone := []string{filepath.Join(dir, "moved", "a"), filepath.Join(file, "c")}
	for _, p := range append([]string{kept}, gone...) {
		tr.entries[p] = &record.Entry{Path: p, Born: time.Now().Add(-time.Hour)}
	}
	if err := tr.reconcile(map[string][]string{dir: {}}, time.Now(), time.Now()); err != nil {
		t.Fatal(err)
	}
	if tr.entries[gone[0]] != nil || tr.entries[gone[1]] != nil || tr.entries[kept] == nil {
		t.Fatalf("после сверки: %v", tr.entries)
	}
}

func TestFinishListingWithoutFullReconciles(t *testing.T) {
	dir := t.TempDir()
	newPath := filepath.Join(dir, "new")
	if err := os.WriteFile(newPath, []byte("new"), 0o600); err != nil {
		t.Fatal(err)
	}
	oldPath := filepath.Join(dir, "gone")
	lastFull := time.Now().Add(-time.Hour).Round(0)
	owners, err := openEventLog(filepath.Join(dir, record.OwnersFile), 0, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	defer owners.close()
	tr := &Tracker{
		cfg:      Config{Name: "track", RunDir: dir, StateDir: dir, Persist: time.Hour},
		log:      slog.New(slog.DiscardHandler),
		owners:   owners,
		entries:  map[string]*record.Entry{oldPath: {Path: oldPath, Born: time.Now().Add(-24 * time.Hour)}},
		lastFull: lastFull,
	}
	tr.finishMeasure(measureDone{
		job:     measureJob{start: time.Now(), list: true},
		listing: map[string][]string{dir: {"new"}},
	})
	if tr.entries[oldPath] != nil {
		t.Fatalf("пропавшая запись осталась: %+v", tr.entries[oldPath])
	}
	added := tr.entries[newPath]
	if added == nil || !added.MeasuredAt.IsZero() {
		t.Fatalf("новая запись отсутствует или уже замерена: %+v", added)
	}
	if len(tr.entries) != 1 {
		t.Fatalf("таблица содержит дубли или лишние записи: %+v", tr.entries)
	}
	if !tr.lastFull.Equal(lastFull) {
		t.Fatalf("листинг без полного изменил lastFull: %v, хотели %v", tr.lastFull, lastFull)
	}
}

func TestRestoreBtimeDirectionOwnerGoneAndNoBtime(t *testing.T) {
	path := filepath.Join(t.TempDir(), "entry")
	if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	disk, err := statMeta(path)
	if err != nil {
		t.Fatal(err)
	}

	owner := &record.Owner{Proc: record.Proc{Pid: 77, Comm: "creator"}, Session: &record.Session{Name: "creator-master"}}
	makeTracker := func(entry record.Entry, override func(string) (meta, error)) (*Tracker, string) {
		t.Helper()
		dir := t.TempDir()
		b, err := json.Marshal(record.State{Updated: time.Now(), Entries: []record.Entry{entry}})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, record.StateFile), b, 0o600); err != nil {
			t.Fatal(err)
		}
		owners, err := openEventLog(filepath.Join(dir, record.OwnersFile), 0, slog.New(slog.DiscardHandler))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(owners.close)
		tr := &Tracker{cfg: Config{RunDir: dir, StateDir: dir}, entries: map[string]*record.Entry{}, owners: owners,
			log: slog.New(slog.DiscardHandler), statMeta: override}
		return tr, dir
	}

	t.Run("born after btime keeps creator", func(t *testing.T) {
		if !disk.hasBorn {
			t.Skip("файловая система не сообщает STATX_BTIME")
		}
		oldBorn := disk.born.Add(3 * time.Second)
		tr, _ := makeTracker(record.Entry{Path: path, Ino: disk.ino, Born: oldBorn, Owner: owner}, nil)
		tr.restore()
		got := tr.entries[path]
		if got == nil || !got.Born.Equal(oldBorn) || got.Owner == nil || got.Owner.Session == nil || got.Owner.Session.Name != owner.Session.Name {
			t.Fatalf("снимок с Born позже btime должен восстановиться с создателем: %+v", got)
		}
	})

	t.Run("new btime closes old and adopts current", func(t *testing.T) {
		if !disk.hasBorn {
			t.Skip("файловая система не сообщает STATX_BTIME")
		}
		oldBorn := disk.born.Add(-10 * time.Second)
		tr, dir := makeTracker(record.Entry{Path: path, Ino: disk.ino, Born: oldBorn, Owner: owner}, nil)
		tr.restore()
		got := tr.entries[path]
		if got == nil || !got.Born.Equal(disk.born) || got.Owner != nil {
			t.Fatalf("новая запись должна получить disk btime без старого создателя: %+v", got)
		}
		b, err := os.ReadFile(filepath.Join(dir, record.OwnersFile))
		if err != nil {
			t.Fatal(err)
		}
		var foundGone bool
		for line := range strings.SplitSeq(strings.TrimSpace(string(b)), "\n") {
			var event record.Event
			if err := json.Unmarshal([]byte(line), &event); err != nil {
				t.Fatal(err)
			}
			if event.Ev == record.EvGone && event.Path == path && event.Owner != nil && event.Owner.Session != nil {
				foundGone = true
			}
		}
		if !foundGone {
			t.Fatalf("нет события gone для старой записи с создателем: %s", b)
		}
	})

	t.Run("filesystem without btime restores by inode", func(t *testing.T) {
		oldBorn := disk.born.Add(-20 * time.Second)
		statWithoutBorn := func(string) (meta, error) {
			return meta{ino: disk.ino, born: disk.born.Add(time.Hour), hasBorn: false}, nil
		}
		tr, _ := makeTracker(record.Entry{Path: path, Ino: disk.ino, Born: oldBorn, Owner: owner}, statWithoutBorn)
		tr.restore()
		got := tr.entries[path]
		if got == nil || !got.Born.Equal(oldBorn) || got.Owner == nil {
			t.Fatalf("без btime должны восстановиться born и создатель снимка: %+v", got)
		}
	})
}

func TestRestoreMatchesBtimeBoundary(t *testing.T) {
	born := time.Unix(1_000, 0)
	e := record.Entry{Ino: 42, Born: born}
	for _, tc := range []struct {
		name  string
		btime time.Time
		want  bool
	}{
		{"ровно секунда", born.Add(time.Second), true},
		{"секунда и наносекунда", born.Add(time.Second + time.Nanosecond), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := restoreMatches(e, meta{ino: 42, born: tc.btime, hasBorn: true}); got != tc.want {
				t.Fatalf("restoreMatches при btime %v = %v, ожидалось %v", tc.btime, got, tc.want)
			}
		})
	}
}

func TestLastFullSaveRestore(t *testing.T) {
	dir := t.TempDir()
	lastFull := time.Now().Add(-time.Hour).Round(0)
	tr := &Tracker{cfg: Config{RunDir: dir, StateDir: dir}, lastFull: lastFull,
		entries: map[string]*record.Entry{}, log: slog.New(slog.DiscardHandler)}
	tr.save(true)
	restored := &Tracker{cfg: tr.cfg, entries: map[string]*record.Entry{}, log: slog.New(slog.DiscardHandler)}
	restored.restore()
	if !restored.lastFull.Equal(lastFull) {
		t.Fatalf("lastFull после restore: %v, хотели %v", restored.lastFull, lastFull)
	}
}

// Сохранение снимка не держит его целиком в памяти: на 3 000 записей —
// не больше ~50 выделений на запись (было: копия всех записей и буфер во весь JSON).
func BenchmarkSave(b *testing.B) {
	dir := b.TempDir()
	tr := &Tracker{cfg: Config{RunDir: dir, StateDir: dir}, entries: map[string]*record.Entry{}, log: slog.New(slog.DiscardHandler)}
	own := &record.Owner{Proc: record.Proc{Pid: 7, Comm: "chrome", Args: strings.Repeat("--flag=value ", 40), UID: 1000, State: record.ProcOK},
		Chain: []record.Link{{Pid: 6, Comm: "node"}, {Pid: 5, Comm: "claude"}}}
	for i := range 3000 {
		p := fmt.Sprintf("/tmp/playwright-artifacts-%06d", i)
		tr.entries[p] = &record.Entry{Path: p, Dir: true, Ino: uint64(i), UID: 1000, Born: time.Now(), Owner: own}
	}
	b.ReportAllocs()
	for b.Loop() {
		tr.save(false)
	}
}

// unprivPair — пара без root: fanotify без pidfd (свой pid ядро показывает) и труба вместо proc connector; остальное — как
// на настоящей паре от помощника.
func unprivPair(t *testing.T) trackfd.Pair {
	t.Helper()
	fan, err := unprivFan()
	if err != nil {
		t.Fatalf("fanotify без root: %v", err)
	}
	var p [2]int
	if err := unix.Pipe2(p[:], unix.O_CLOEXEC); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = unix.Close(p[1]) })
	return trackfd.Pair{Fan: fan, Conn: p[0]}
}

// unprivFan — группа без root. Владеет ею Tracker: он оборачивает номер в os.File, и закрытие номера ещё и здесь
// попало бы в дескриптор соседнего теста.
func unprivFan() (int, error) {
	return unix.FanotifyInit(unix.FAN_CLASS_NOTIF|unix.FAN_CLOEXEC|unix.FAN_REPORT_DFID_NAME_TARGET, unix.O_RDONLY|unix.O_LARGEFILE)
}

func runConfig(t *testing.T, root string) Config {
	t.Helper()
	dir := t.TempDir()
	return Config{Name: "t", Roots: []string{root}, StateDir: filepath.Join(dir, "state"), RunDir: filepath.Join(dir, "run"),
		Full: time.Hour, Young: time.Minute, YoungEvery: 10 * time.Millisecond, Persist: time.Hour, RotateBytes: 1 << 20}
}

// Весь путь внутри демона: запись создана — в снимке; отмена — снимок на диске и Run выходит, горутины чтения не держат
// его; второй экземпляр на те же папки — ошибка, а не затёртый снимок.
func TestRunStopsOnCancelAndSingleWriter(t *testing.T) {
	root := t.TempDir()
	cfg := runConfig(t, root)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	res := make(chan error, 1)
	go func() { res <- Run(ctx, cfg, unprivPair(t), slog.New(slog.DiscardHandler)) }()
	lock := filepath.Join(cfg.RunDir, "writer.lock")
	for end := time.Now().Add(10 * time.Second); ; {
		if _, err := os.Stat(filepath.Join(cfg.StateDir, record.OwnersFile)); err == nil {
			break
		}
		if time.Now().After(end) {
			t.Fatal("сторож не поднялся")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if _, err := os.Stat(lock); err != nil {
		t.Fatal(err)
	}
	if err := Run(ctx, cfg, unprivPair(t), slog.New(slog.DiscardHandler)); err == nil || !strings.Contains(err.Error(), "другой экземпляр") {
		t.Fatalf("второй писатель: %v", err)
	}
	entry := filepath.Join(root, "created")
	if err := os.WriteFile(entry, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !waitForEntry(cfg.RunDir, entry, time.Now().Add(10*time.Second)) {
		t.Fatal("созданной записи нет в снимке")
	}
	cancel()
	select {
	case err := <-res:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Run не вышел по отмене")
	}
	s, err := record.ReadState(filepath.Join(cfg.StateDir, record.StateFile))
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for i := range s.Entries {
		found = found || s.Entries[i].Path == entry
	}
	if !found {
		t.Fatalf("в снимке при остановке нет записи: %+v", s.Entries)
	}
}

// Переименование из непомеченной папки: новая запись заводится, ошибки в обработке нет (open_by_handle_at без root нет).
func TestDirOfUnmarked(t *testing.T) {
	tr := &Tracker{watchKey: map[string]string{"k": "/tmp"}}
	if p, w, err := tr.dirOf(&fevent{}, &dirName{key: "k"}); p != "/tmp" || !w || err != nil {
		t.Fatalf("%q %v %v", p, w, err)
	}
	if _, w, err := tr.dirOf(&fevent{}, &dirName{key: "другая"}); w || err == nil {
		t.Fatalf("непомеченная: %v %v", w, err)
	}
}

// Чужой процесс (root) cwd не показывает: остальное о нём известно. Проверяется на настоящем pid 1, если он чужой.
// Живой чужой процесс (pid 1): на сигнал 0 ядро отвечает EPERM, это не «процесс ушёл».
func TestLiveForeignRootProcess(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("под root все процессы свои")
	}
	if _, err := os.Readlink("/proc/1/cwd"); !errors.Is(err, fs.ErrPermission) {
		t.Skipf("pid 1 здесь не чужой: %v", err)
	}
	pidfd, err := unix.PidfdOpen(1, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(pidfd)
	lg := slog.New(slog.DiscardHandler)
	r := newResolver(newTombs(time.Minute, lg), lg)
	o := &record.Owner{}
	if _, err := r.live(o, 1, pidfd); err != nil {
		t.Fatalf("живой чужой процесс принят за ушедший: %v", err)
	}
	if o.Proc.State != record.ProcOK || o.Proc.Comm == "" || o.Proc.Cwd != "" {
		t.Fatalf("живой чужой процесс: %+v", o.Proc)
	}
}

// Удаление незнакомой записи: создатель не нужен, а pidfd события всё равно закрывается.
func TestHandleClosesPidfdWithoutOwner(t *testing.T) {
	var p [2]int
	if err := unix.Pipe2(p[:], 0); err != nil {
		t.Fatal(err)
	}
	defer unix.Close(p[1])
	tr := &Tracker{log: slog.New(slog.DiscardHandler), entries: map[string]*record.Entry{},
		watchKey: map[string]string{"k": "/tmp"}, watched: map[string]string{"/tmp": "k"}, containers: map[string]bool{}}
	ev := fevent{mask: unix.FAN_DELETE, pidfd: p[0], dn: &dirName{key: "k", name: "aguard-review-no-such-entry"}}
	tr.handle(&ev)
	if _, err := unix.FcntlInt(uintptr(p[0]), unix.F_GETFD, 0); !errors.Is(err, unix.EBADF) {
		t.Fatalf("pidfd события не закрыт: %v", err)
	}
}

// Удалённая моложе MinLife только считается, прожившая дольше закрывается строкой с создателем и сроком жизни. Вынос и
// пропажа без события пишутся при любом возрасте: файл жив в другой папке или срок его жизни неизвестен.
func TestCloseSkipsBrief(t *testing.T) {
	logger := slog.New(slog.DiscardHandler)
	logPath := filepath.Join(t.TempDir(), record.OwnersFile)
	owners, err := openEventLog(logPath, 0, logger)
	if err != nil {
		t.Fatal(err)
	}
	defer owners.close()
	tr := &Tracker{cfg: Config{MinLife: time.Second}, owners: owners, log: logger, entries: map[string]*record.Entry{}, tombs: newTombs(time.Minute, logger)}
	born := time.Now()
	dir := t.TempDir()
	for name, life := range map[string]time.Duration{"brief": time.Second - 1, "long": time.Second} {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		tr.create(p, false, func() *record.Owner { return &record.Owner{Proc: record.Proc{Pid: 7}} }, born)
		tr.remove(p, record.EvDelete, "", born.Add(life))
	}
	moved := &record.Entry{Path: filepath.Join(dir, "moved"), Born: born}
	tr.entries[moved.Path] = moved
	tr.remove(moved.Path, record.EvDelete, "/elsewhere/moved", born) // файл жив в другой папке
	lost := &record.Entry{Path: filepath.Join(dir, "lost"), Born: born}
	tr.entries[lost.Path] = lost
	tr.close(lost, record.EvGone, "", born)
	var got []string
	f, err := os.Open(logPath)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	bad, err := record.ParseEvents(f, func(e record.Event) {
		got = append(got, e.Ev+" "+filepath.Base(e.Path))
		if filepath.Base(e.Path) == "long" && (e.Owner == nil || e.Owner.Proc.Pid != 7 || e.LifeS != 1 || !e.Born.Equal(born)) {
			t.Errorf("строка закрытия неполна: %+v", e)
		}
	})
	if err != nil || bad != 0 || !slices.Equal(got, []string{"delete long", "delete moved", "gone lost"}) || len(tr.entries) != 0 {
		t.Fatalf("журнал %v, битых %d, записей %d, ошибка %v", got, bad, len(tr.entries), err)
	}
	for _, c := range Instances(t.TempDir()) {
		if c.MinLife != time.Second {
			t.Errorf("служба, %s: MinLife %v", c.Name, c.MinLife)
		}
	}
	var logs bytes.Buffer
	tr.log = slog.New(slog.NewTextHandler(&logs, nil))
	tr.logStats()
	if !strings.Contains(logs.String(), "исчезло моложе 1s и без строки в журнале 1)") {
		t.Fatalf("часовая строка молчит о коротких: %s", logs.String())
	}
}

// Запись исчезла до разбора: создатель не ищется, журнал и таблица чисты; прежняя запись того же пути закрывается, а живой
// файл и файл под нечитаемым путём заводятся с создателем.
func TestCreateSkipsVanished(t *testing.T) {
	dir := t.TempDir()
	logger := slog.New(slog.DiscardHandler)
	logPath := filepath.Join(t.TempDir(), record.OwnersFile)
	owners, err := openEventLog(logPath, 0, logger)
	if err != nil {
		t.Fatal(err)
	}
	defer owners.close()
	tr := &Tracker{owners: owners, log: logger, entries: map[string]*record.Entry{}}
	asked := 0
	owner := func() *record.Owner {
		asked++
		return &record.Owner{Proc: record.Proc{Pid: 7, UID: 42}}
	}
	now := time.Now()
	missing := filepath.Join(dir, "missing")
	tr.create(missing, false, owner, now)
	tr.rename(filepath.Join(dir, "unknown"), missing, false, owner, now)
	if asked != 0 || len(tr.entries) != 0 || owners.size != 0 || tr.st.vanished != 2 {
		t.Fatalf("исчезнувшая запись заведена: создателя искали %d раз, записей %d, журнал %d байт, исчезло %d", asked, len(tr.entries), owners.size, tr.st.vanished)
	}
	var logs bytes.Buffer
	tr.log, tr.tombs = slog.New(slog.NewTextHandler(&logs, nil)), newTombs(time.Minute, logger)
	tr.logStats()
	if !strings.Contains(logs.String(), "имени не было к разбору 2,") {
		t.Fatalf("часовая строка молчит об исчезнувших: %s", logs.String())
	}
	tr.entries[missing] = &record.Entry{Path: missing, Born: now.Add(-time.Hour)}
	tr.create(missing, false, owner, now)
	if len(tr.entries) != 0 || owners.size == 0 {
		t.Fatal("прежняя запись исчезнувшего пути не закрыта")
	}
	live := filepath.Join(dir, "live")
	if err := os.WriteFile(live, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	tr.create(live, false, owner, now)
	if e := tr.entries[live]; asked != 1 || e == nil || e.Owner == nil || e.Owner.Proc.Pid != 7 {
		t.Fatalf("живой файл не заведён с создателем: %+v, спрошено %d", tr.entries[live], asked)
	}
	unreadable := filepath.Join(dir, strings.Repeat("n", 300)) // ENAMETOOLONG: свойств нет, но и пропажа не доказана
	tr.create(unreadable, false, owner, now)
	if e := tr.entries[unreadable]; e == nil || e.UID != 42 {
		t.Fatalf("запись с непрочитанными свойствами потеряна: %+v", e)
	}
}

// Процесс другой учётки: закрытый реестр её сессий не повод для предупреждения на каждое событие.
func TestSessionAtForeignUIDSilent(t *testing.T) {
	logs := &bytes.Buffer{}
	lg := slog.New(slog.NewTextHandler(logs, nil))
	r := newResolver(newTombs(time.Minute, lg), lg)
	foreign := os.Geteuid() + 1
	closed := filepath.Join(t.TempDir(), ".claude", "sessions")
	if err := os.MkdirAll(closed, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(closed, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chmod(closed, 0o755); err != nil {
			t.Error(err)
		}
	})
	r.homes[foreign] = filepath.Dir(filepath.Dir(closed))
	if s := r.sessionAt(1, "1", foreign); s != nil {
		t.Fatalf("сессия чужой учётки: %+v", s)
	}
	if logs.Len() != 0 {
		t.Fatalf("предупреждение о чужом реестре: %s", logs.String())
	}
}

func TestReadProcForeignWithoutCwd(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("под root все процессы свои")
	}
	if _, err := os.Readlink("/proc/1/cwd"); !errors.Is(err, fs.ErrPermission) {
		t.Skipf("pid 1 показывает cwd: %v", err)
	}
	d, err := readProc(1)
	if err != nil || d.comm == "" || d.cwd != "" {
		t.Fatalf("%+v, %v", d, err)
	}
}

// Ушедший процесс — ошибка, а не uid-заглушка: вызывающий не примет её за учётку.
func TestProcUID(t *testing.T) {
	uid, err := procUID(os.Getpid())
	if err != nil || uid != os.Geteuid() {
		t.Fatalf("свой процесс: uid %d, err %v, хотим %d", uid, err, os.Geteuid())
	}
	cmd := exec.Command("true")
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	if uid, err := procUID(cmd.Process.Pid); err == nil {
		t.Fatalf("умерший процесс %d: uid %d без ошибки", cmd.Process.Pid, uid)
	}
}

func TestSnapshotConcurrentPublishAndRead(t *testing.T) {
	dir := t.TempDir()
	owner := &record.Owner{Proc: record.Proc{Args: "node workload"}, Chain: []record.Link{{Pid: 1, Comm: "node"}}, Session: &record.Session{Name: "leader"}}
	entry := &record.Entry{Path: "/tmp/immutable", Born: time.Now(), Owner: owner}
	publish := func() { publishSnapshot(dir, cloneState(&record.State{Updated: time.Now()}, []*record.Entry{entry})) }
	publish()
	start := make(chan struct{})
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			<-start
			for range 2000 {
				s := Snapshot(dir)
				if s == nil || len(s.Entries) != 1 {
					t.Errorf("повреждён опубликованный снимок: %+v", s)
					return
				}
				e := s.Entries[0]
				if e.Path == "" || e.Bytes < 0 || e.MaxBytes < 0 || e.ByteSec < 0 || e.Owner == nil || e.Owner.Proc.Args != "node workload" ||
					len(e.Owner.Chain) != 1 || e.Owner.Chain[0] != (record.Link{Pid: 1, Comm: "node"}) || e.Owner.Session.Name != "leader" {
					t.Errorf("повреждён опубликованный снимок: %+v", e)
					return
				}
			}
		})
	}
	wg.Go(func() {
		<-start
		for i := 1; i <= 2000; i++ {
			entry.Path = fmt.Sprintf("/tmp/entry-%d", i) // rename
			applyUsage(entry, int64(i), int64(i%7), time.Now())
			publish()
		}
	})
	close(start)
	wg.Wait()
}

func BenchmarkSnapshotAccess(b *testing.B) {
	entries := make([]*record.Entry, 1000)
	for i := range entries {
		entries[i] = &record.Entry{Path: fmt.Sprintf("/tmp/entry-%d", i), Born: time.Now(), Owner: &record.Owner{
			Proc:    record.Proc{Pid: i + 1, Args: "node --synthetic workload", State: record.ProcOK},
			Chain:   []record.Link{{Pid: i + 2, Comm: "claude"}},
			Session: &record.Session{Pid: i + 2, Name: "synthetic-lead", Via: "ppid"},
		}}
	}
	s := &record.State{Updated: time.Now()}
	cloned := cloneState(s, entries)
	dir := b.TempDir()
	publishSnapshot(dir, cloned)
	raw, _ := json.Marshal(cloned)
	b.Run("before-json-read", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			var state record.State
			if err := json.Unmarshal(raw, &state); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("clone-on-save", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			_ = cloneState(s, entries)
		}
	})
	b.Run("after-atomic-pointer", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			_ = Snapshot(dir)
		}
	})
}

func TestRevMemoryEqualsFile(t *testing.T) {
	runDir, stateDir := t.TempDir(), t.TempDir()
	ownerLog, err := openEventLog(filepath.Join(stateDir, record.OwnersFile), 0, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	defer ownerLog.close()
	now := time.Now()
	tr := &Tracker{cfg: Config{RunDir: runDir, StateDir: stateDir, Persist: time.Hour, Roots: []string{"/tmp"}, Containers: []string{"/tmp/c"}},
		owners: ownerLog, log: slog.New(slog.DiscardHandler), entries: map[string]*record.Entry{}, started: now.Add(-time.Hour), lastFull: now.Add(-time.Minute)}
	tr.entries["/tmp/b"] = &record.Entry{Path: "/tmp/b", Born: now.Add(-time.Hour), Bytes: 5, MeasuredAt: now,
		Owner: &record.Owner{Proc: record.Proc{Pid: 7, Args: "x y", State: "ok"}, Chain: []record.Link{{Pid: 3, Comm: "c"}}, Session: &record.Session{Pid: 3, Name: "lead", Via: "ppid"}}}
	tr.entries["/tmp/a"] = &record.Entry{Path: "/tmp/a", Born: now.Add(-2 * time.Hour), Dir: true}
	tr.entries["/tmp/noborn"] = &record.Entry{Path: "/tmp/noborn"}
	tr.entries["/tmp/emptychain"] = &record.Entry{Path: "/tmp/emptychain", Born: now, Owner: &record.Owner{Chain: []record.Link{}}}
	tr.save(true)
	mem := Snapshot(runDir)
	file, err := record.ReadState(filepath.Join(runDir, record.StateFile))
	if err != nil {
		t.Fatal(err)
	}
	diskCopy, err := record.ReadState(filepath.Join(stateDir, record.StateFile))
	if err != nil {
		t.Fatal(err)
	}
	mj, _ := json.Marshal(mem)
	fj, _ := json.Marshal(file)
	dj, _ := json.Marshal(diskCopy)
	if string(mj) != string(fj) || string(fj) != string(dj) {
		t.Fatalf("json differs:\nmem %s\nfile %s\ndisk %s", mj, fj, dj)
	}
	if !reflect.DeepEqual(mem.NoBorn, file.NoBorn) {
		t.Fatalf("NoBorn memory %v file %v", mem.NoBorn, file.NoBorn)
	}
	normalize := func(s *record.State) *record.State {
		c := *s
		c.Updated, c.Started, c.LastFull = c.Updated.Round(0), c.Started.Round(0), c.LastFull.Round(0)
		c.Entries = append([]record.Entry(nil), s.Entries...)
		for i := range c.Entries {
			c.Entries[i].Born = c.Entries[i].Born.Round(0)
			c.Entries[i].MeasuredAt = c.Entries[i].MeasuredAt.Round(0)
		}
		return &c
	}
	if !reflect.DeepEqual(normalize(mem), normalize(file)) {
		t.Fatalf("struct differs:\nmem %#v\nfile %#v", mem.Entries, file.Entries)
	}
}

func TestRevRestoreAfterErrorSeesLatest(t *testing.T) {
	runDir, stateDir := t.TempDir(), t.TempDir()
	ownerLog, err := openEventLog(filepath.Join(stateDir, record.OwnersFile), 0, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	defer ownerLog.close()
	makeTracker := func() *Tracker {
		return &Tracker{cfg: Config{RunDir: runDir, StateDir: stateDir, Young: 15 * time.Minute, Persist: time.Hour}, owners: ownerLog,
			log: slog.New(slog.DiscardHandler), entries: map[string]*record.Entry{}, watched: map[string]string{}, started: time.Now().Add(-time.Hour),
			statMeta: func(string) (meta, error) { return meta{}, nil }}
	}
	tr := makeTracker()
	now := time.Now()
	tr.entries["/tmp/a"] = &record.Entry{Path: "/tmp/a", Born: now.Add(-time.Hour)}
	tr.save(true)
	tr.entries["/tmp/new"] = &record.Entry{Path: "/tmp/new", Born: now, Owner: &record.Owner{Proc: record.Proc{Pid: 42, State: "ok"}}}
	tr.save(false) // error before the 5-minute runtime-file deadline
	restarted := makeTracker()
	restarted.restore()
	if restarted.entries["/tmp/new"] == nil {
		t.Fatal("restore не взял более свежий снимок из памяти")
	}
	_ = restarted.withFinalSnapshot(func() error { return errors.New("injected tracker error") })
	diskCopy, err := record.ReadState(filepath.Join(runDir, record.StateFile))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range diskCopy.Entries {
		if e.Path == "/tmp/new" {
			return
		}
	}
	t.Fatalf("deferred runtime write lacks latest entry: %d entries", len(diskCopy.Entries))
}

func TestSaveRunSnapshotThrottle(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	tr := &Tracker{cfg: Config{RunDir: dir, StateDir: dir, Persist: time.Hour}, entries: map[string]*record.Entry{}, log: slog.New(slog.DiscardHandler), started: now}
	tr.entries["/tmp/old"] = &record.Entry{Path: "/tmp/old", Born: now}
	tr.save(false)
	path := filepath.Join(dir, record.StateFile)
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	tr.entries["/tmp/new"] = &record.Entry{Path: "/tmp/new", Born: now}
	tr.lastRunSave = time.Now().Add(-runSnapshotInterval + time.Second)
	tr.save(false)
	within, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, within) {
		t.Fatal("runtime-файл обновился раньше 5 минут")
	}
	priorWrite := tr.lastRunSave
	tr.lastRunSave = time.Now().Add(-runSnapshotInterval)
	tr.save(false)
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(within, after) {
		t.Fatal("runtime-файл не обновился по истечении 5 минут")
	}
	if !tr.lastRunSave.After(priorWrite) {
		t.Fatal("время последней runtime-записи не обновлено")
	}
}

func TestSaveRunSnapshotEveryTimeOnPC(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	tr := &Tracker{cfg: Config{RunDir: dir, StateDir: dir, Persist: time.Hour, Remote: true}, entries: map[string]*record.Entry{}, log: slog.New(slog.DiscardHandler), started: now}
	tr.entries["/tmp/gone"] = &record.Entry{Path: "/tmp/gone", Born: now}
	tr.save(false)
	delete(tr.entries, "/tmp/gone")
	tr.save(false)
	s, err := record.ReadState(filepath.Join(dir, record.StateFile))
	if err != nil {
		t.Fatal(err)
	}
	if len(s.Entries) != 0 {
		t.Fatalf("убранная запись осталась в файле снимка: %+v", s.Entries)
	}
}

func TestCloneStateSharesOwnerCopiesEntry(t *testing.T) {
	now := time.Now()
	shared := &record.Owner{Proc: record.Proc{Args: "shared"}, Chain: []record.Link{{Pid: 1}}, Session: &record.Session{Name: "leader"}}
	emptyOwner := &record.Owner{Proc: record.Proc{Args: "empty"}, Chain: []record.Link{}, Session: &record.Session{Name: "empty-session"}}
	// Без цепочки — Owner, созданный самой сессией (resolve.go): частый случай, его тоже нельзя копировать.
	noChain := &record.Owner{Proc: record.Proc{Args: "self"}, Session: &record.Session{Name: "self-session"}}
	state := &record.State{Roots: []string{"/tmp"}, Containers: []string{"/tmp/c"}, Entries: []record.Entry{
		{Path: "/nil", Born: now}, {Path: "/shared", Bytes: 1, MeasuredAt: now, MaxBytes: 2, ByteSec: 3, Born: now, Owner: shared},
		{Path: "/empty", Born: now, Owner: emptyOwner}, {Path: "/nochain", Born: now, Owner: noChain},
	}}
	es := []*record.Entry{&state.Entries[0], &state.Entries[1], &state.Entries[2], &state.Entries[3]}
	cloned := cloneState(state, es)
	es[1].Path, es[1].Bytes, es[1].MeasuredAt, es[1].MaxBytes, es[1].ByteSec = "/changed", 11, now.Add(time.Hour), 12, 13
	state.Roots[0], state.Containers[0] = "/changed", "/changed"
	if cloned.Entries[1].Path != "/shared" || cloned.Entries[1].Bytes != 1 || !cloned.Entries[1].MeasuredAt.Equal(now) || cloned.Entries[1].MaxBytes != 2 || cloned.Entries[1].ByteSec != 3 {
		t.Fatalf("Entry не скопирован значением: %+v", cloned.Entries[1])
	}
	if cloned.Entries[0].Owner != nil || cloned.Entries[1].Owner != shared || cloned.Entries[3].Owner != noChain {
		t.Fatalf("неожиданный Owner nil/shared: %+v", cloned.Entries)
	}
	if cloned.Entries[2].Owner == emptyOwner || cloned.Entries[2].Owner.Chain != nil || emptyOwner.Chain == nil || len(emptyOwner.Chain) != 0 {
		t.Fatalf("неверно обработан пустой Chain: clone=%+v source=%+v", cloned.Entries[2].Owner, emptyOwner)
	}
	if cloned.Roots[0] != "/tmp" || cloned.Containers[0] != "/tmp/c" {
		t.Fatalf("срезы State разделяют источник: %+v", cloned)
	}
	empty := cloneState(&record.State{Containers: []string{}}, nil)
	if empty.Containers == nil {
		t.Fatal("clone lost non-nil empty Containers")
	}
}

func TestCloneStateAllocsConstant(t *testing.T) {
	allocs := func(count int) float64 {
		es := make([]*record.Entry, count)
		for i := range es {
			es[i] = &record.Entry{Path: "/entry", Born: time.Now(), Owner: &record.Owner{
				Proc: record.Proc{Args: "worker args"}, Chain: []record.Link{{Pid: 1, Comm: "worker"}}, Session: &record.Session{Name: "leader"},
			}}
		}
		return testing.AllocsPerRun(10, func() { _ = cloneState(&record.State{}, es) })
	}
	small, large := allocs(1000), allocs(10000)
	if small > 5 || large > 5 || small != large {
		t.Fatalf("cloneState allocs grow with Entry count: 1000=%.1f 10000=%.1f", small, large)
	}
}

func TestTrackerNeverMutatesOwner(t *testing.T) {
	dir, stateDir := t.TempDir(), t.TempDir()
	logger := slog.New(slog.DiscardHandler)
	owners, err := openEventLog(filepath.Join(stateDir, record.OwnersFile), 0, logger)
	if err != nil {
		t.Fatal(err)
	}
	defer owners.close()
	tr := &Tracker{cfg: Config{RunDir: dir, StateDir: stateDir, Persist: time.Hour}, owners: owners, log: logger,
		entries: map[string]*record.Entry{}, watched: map[string]string{}, statMeta: func(string) (meta, error) { return meta{}, errors.New("gone") }}
	owner := &record.Owner{Proc: record.Proc{Args: "creator --work", Pid: 17}, Chain: []record.Link{{Pid: 18, Comm: "parent"}},
		Session: &record.Session{Pid: 19, Name: "lead", Via: "ppid"}}
	deepOwner := func(o *record.Owner) *record.Owner {
		copy := *o
		copy.Chain = append([]record.Link(nil), o.Chain...)
		if o.Session != nil {
			session := *o.Session
			copy.Session = &session
		}
		return &copy
	}
	checkOwner := func(label string, got *record.Owner, want *record.Owner) {
		t.Helper()
		if got != owner || !reflect.DeepEqual(got, want) {
			t.Fatalf("%s changed Owner: ptr=%p want=%p got=%+v want=%+v", label, got, owner, got, want)
		}
	}
	want := deepOwner(owner)
	path := filepath.Join(dir, "created")
	now := time.Now()
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	tr.create(path, false, func() *record.Owner { return owner }, now)
	entry := tr.entries[path]
	checkOwner("create", entry.Owner, want)
	tr.rename(path, path+"-renamed", false, func() *record.Owner { return nil }, now.Add(time.Second))
	path += "-renamed"
	checkOwner("rename", tr.entries[path].Owner, want)
	tr.finishMeasure(measureDone{usages: []usage{{path: path, ok: true, bytes: 42, files: 3}}})
	checkOwner("finishMeasure", tr.entries[path].Owner, want)
	tr.reconcile(map[string][]string{dir: {filepath.Base(path)}}, now.Add(-time.Minute), now.Add(2*time.Second))
	checkOwner("reconcile", tr.entries[path].Owner, want)
	tr.save(false)
	snapshot := Snapshot(dir)
	if len(snapshot.Entries) != 1 || snapshot.Entries[0].Owner != owner {
		t.Fatalf("save не разделил Entry и Owner: %+v", snapshot.Entries)
	}
	checkOwner("save", entry.Owner, want)
	tr.close(entry, record.EvDelete, "", now.Add(3*time.Second))
	checkOwner("close", entry.Owner, want)
	tr.save(false)
	checkOwner("second save", entry.Owner, want)

	adoptPath := filepath.Join(dir, "adopted")
	if err := os.WriteFile(adoptPath, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	tr.adopt(adoptPath, now)
	adopted := tr.entries[adoptPath]
	if adopted == nil || adopted.Owner != nil {
		t.Fatalf("adopt создал неожиданного Owner: %+v", adopted)
	}
	tr.save(false)
	var adoptedSnapshot *record.Entry
	adoptedState := Snapshot(dir)
	for i := range adoptedState.Entries {
		if adoptedState.Entries[i].Path == adoptPath {
			adoptedSnapshot = &adoptedState.Entries[i]
			break
		}
	}
	if adoptedSnapshot == nil || adoptedSnapshot.Owner != adopted.Owner {
		t.Fatalf("adopt: снимок не разделяет Owner таблицы: table=%p snapshot=%p", adopted.Owner, adoptedSnapshot)
	}
	tr.reconcile(map[string][]string{dir: {filepath.Base(adoptPath)}}, now.Add(-time.Minute), now.Add(time.Second))
	tr.save(false)
	if adopted.Owner != nil || adoptedSnapshot.Owner != adopted.Owner {
		t.Fatal("последующие шаги изменили Owner принятой записи")
	}

	memDir, memStateDir := t.TempDir(), t.TempDir()
	memoryLog, err := openEventLog(filepath.Join(memStateDir, record.OwnersFile), 0, logger)
	if err != nil {
		t.Fatal(err)
	}
	defer memoryLog.close()
	memoryOwner := &record.Owner{Proc: record.Proc{Args: "memory-owner"}, Chain: []record.Link{{Pid: 31}}, Session: &record.Session{Name: "memory-session"}}
	PublishSnapshot(memDir, &record.State{Updated: time.Now(), Entries: []record.Entry{{Path: "/tmp/memory", Born: time.Now(), Owner: memoryOwner}}})
	published := Snapshot(memDir)
	if published == nil || len(published.Entries) != 1 || published.Entries[0].Owner != memoryOwner {
		t.Fatal("не подготовлен опубликованный снимок с тем же Owner")
	}
	restored := &Tracker{cfg: Config{RunDir: memDir, StateDir: memStateDir}, log: logger, owners: memoryLog, entries: map[string]*record.Entry{},
		statMeta: func(string) (meta, error) { return meta{ino: 1}, nil }}
	restored.restore()
	restoredEntry := restored.entries["/tmp/memory"]
	if restoredEntry == nil || restoredEntry.Owner != published.Entries[0].Owner {
		t.Fatal("restore не взял Owner из опубликованной памяти")
	}
	memoryWant := deepOwner(memoryOwner)
	restored.rename("/tmp/memory", "/tmp/memory-renamed", false, nil, time.Now())
	if !reflect.DeepEqual(published.Entries[0].Owner, memoryWant) {
		t.Fatal("rename восстановленной записи изменил Owner опубликованного снимка")
	}
	restored.finishMeasure(measureDone{usages: []usage{{path: "/tmp/memory-renamed", ok: true, bytes: 99, files: 2}}})
	if !reflect.DeepEqual(published.Entries[0].Owner, memoryWant) {
		t.Fatal("finishMeasure восстановленной записи изменил Owner опубликованного снимка")
	}
}

// A failed startup before restore must not write an empty runtime snapshot.
func TestRev2FailedStartKeepsRunSnapshot(t *testing.T) {
	runDir, stateDir := t.TempDir(), t.TempDir()
	lg := slog.New(slog.DiscardHandler)
	ownerLog, err := openEventLog(filepath.Join(stateDir, record.OwnersFile), 0, lg)
	if err != nil {
		t.Fatal(err)
	}
	defer ownerLog.close()
	cfg := Config{RunDir: runDir, StateDir: stateDir, Young: 15 * time.Minute, Persist: time.Hour}
	live := &Tracker{cfg: cfg, owners: ownerLog, log: lg, entries: map[string]*record.Entry{}, watched: map[string]string{}, started: time.Now()}
	live.entries["/tmp/a"] = &record.Entry{Path: "/tmp/a", Born: time.Now().Add(-time.Hour)}
	live.save(true)
	release, err := lockWriter(runDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := release(); err != nil {
			t.Error(err)
		}
	})
	if err := runWithTombs(t.Context(), cfg, -1, nil, nil, nil, lg); err == nil {
		t.Fatal("second writer started under a held lock")
	}
	st, err := record.ReadState(filepath.Join(runDir, record.StateFile))
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Entries) != 1 {
		t.Fatalf("failed second instance rewrote /run: %d entries (want 1)", len(st.Entries))
	}
	restored := &Tracker{cfg: cfg, owners: ownerLog, log: lg, entries: map[string]*record.Entry{}, watched: map[string]string{},
		statMeta: func(string) (meta, error) { return meta{}, nil }}
	restored.restore()
	if restored.entries["/tmp/a"] == nil {
		t.Fatal("restore after failed start lost entries")
	}
}

func TestRestorePrefersNewerRunFileOverMemory(t *testing.T) {
	runDir, stateDir := t.TempDir(), t.TempDir()
	now := time.Now()
	writeStateFile := func(path, entry string, updated time.Time) {
		t.Helper()
		state := record.State{Updated: updated, Entries: []record.Entry{{Path: entry, Born: now}}}
		raw, err := json.Marshal(state)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeStateFile(filepath.Join(runDir, record.StateFile), "/tmp/run-newer", now)
	writeStateFile(filepath.Join(stateDir, record.StateFile), "/tmp/disk-older", now.Add(-time.Minute))
	PublishSnapshot(runDir, &record.State{Updated: now.Add(-time.Minute), Entries: []record.Entry{{Path: "/tmp/memory-older", Born: now}}})
	tr := &Tracker{cfg: Config{RunDir: runDir, StateDir: stateDir}, entries: map[string]*record.Entry{}, log: slog.New(slog.DiscardHandler),
		statMeta: func(string) (meta, error) { return meta{}, nil }}
	tr.restore()
	if tr.entries["/tmp/run-newer"] == nil || tr.entries["/tmp/memory-older"] != nil {
		t.Fatalf("restore did not select newer /run snapshot: entries=%v", tr.entries)
	}
}

func TestContainerMarkCleanupFailurePropagatesToFreshGroup(t *testing.T) {
	root := t.TempDir()
	container := filepath.Join(root, "container")
	if err := os.Mkdir(container, 0o700); err != nil {
		t.Fatal(err)
	}
	want := fmt.Errorf("%w: test remove failed", errFanMarkCleanup)
	tr := &Tracker{cfg: Config{}, log: slog.New(slog.DiscardHandler), watched: map[string]string{root: "root-handle"}, watchKey: map[string]string{"root-handle": root}, containers: map[string]bool{container: true}, markFn: func(int, string) (string, error) { return "", want }}
	fe := &fevent{mask: unix.FAN_CREATE | unix.FAN_ONDIR, pidfd: -1, dn: &dirName{key: "root-handle", name: "container"}}
	if err := tr.handle(fe); !errors.Is(err, errFanMarkCleanup) {
		t.Fatalf("container cleanup failure did not escape event loop: %v", err)
	}

	runDir, stateDir := t.TempDir(), t.TempDir()
	entry := record.Entry{Path: container, Dir: true, Ino: 1, Born: time.Now().Add(-time.Hour)}
	data, err := json.Marshal(record.State{Updated: time.Now(), Entries: []record.Entry{entry}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(runDir, record.StateFile), data, 0o600); err != nil {
		t.Fatal(err)
	}
	owners, err := openEventLog(filepath.Join(t.TempDir(), "owners.jsonl"), 0, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	defer owners.close()
	tr = &Tracker{cfg: Config{RunDir: runDir, StateDir: stateDir}, owners: owners, log: slog.New(slog.DiscardHandler), entries: map[string]*record.Entry{},
		containers: map[string]bool{container: true}, watched: map[string]string{}, watchKey: map[string]string{},
		statMeta: func(string) (meta, error) {
			return meta{ino: 1, born: time.Now().Add(time.Hour), hasBorn: true, dir: true}, nil
		},
		markFn: func(int, string) (string, error) { return "", want }}
	if err := tr.restore(); !errors.Is(err, errFanMarkCleanup) {
		t.Fatalf("container cleanup failure during restore did not request a fresh group: %v", err)
	}
}

// Копию дескриптора замка на миг держит и процесс между fork и exec: после release слежение поднимается сразу.
func TestLockWriterReleasedDespiteForkedCopy(t *testing.T) {
	dir := t.TempDir()
	release, err := lockWriter(dir)
	if err != nil {
		t.Fatal(err)
	}
	fds, err := filepath.Glob("/proc/self/fd/*")
	if err != nil {
		t.Fatal(err)
	}
	copied := false
	for _, link := range fds {
		if target, err := os.Readlink(link); err != nil || target != filepath.Join(dir, "writer.lock") {
			continue
		}
		fd, err := strconv.Atoi(filepath.Base(link))
		if err != nil {
			t.Fatal(err)
		}
		dup, err := unix.Dup(fd)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = unix.Close(dup) })
		copied = true
	}
	if !copied {
		t.Fatal("дескриптор замка не найден")
	}
	if err := release(); err != nil {
		t.Fatal(err)
	}
	again, err := lockWriter(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := again(); err != nil {
		t.Fatal(err)
	}
}
