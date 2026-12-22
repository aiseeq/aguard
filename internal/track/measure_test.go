package track

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/aiseeq/aguard/internal/record"
)

// measureFixture — большая запись (папка big/d с 3·yieldEvery файлами и 10 файлов big/z* после неё: в обходе 779
// записей каталога), три мелкие и их папка как контейнер для сверки.
func measureFixture(t *testing.T) measureJob {
	t.Helper()
	root := t.TempDir()
	big := filepath.Join(root, "big")
	if err := os.MkdirAll(filepath.Join(big, "d"), 0o700); err != nil {
		t.Fatal(err)
	}
	for i := range 3 * yieldEvery {
		if err := os.WriteFile(filepath.Join(big, "d", fmt.Sprintf("f%d", i)), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for i := range 10 {
		if err := os.WriteFile(filepath.Join(big, fmt.Sprintf("z%d", i)), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	job := measureJob{start: time.Now(), full: true, items: []usage{{path: big}}, dirs: []string{root}}
	for _, n := range []string{"a", "b", "c"} {
		p := filepath.Join(root, n)
		if err := os.WriteFile(p, []byte(n), 0o600); err != nil {
			t.Fatal(err)
		}
		job.items = append(job.items, usage{path: p})
	}
	return job
}

func TestMeasureYieldErrorStopsIncompletePass(t *testing.T) {
	job := measureFixture(t)
	want := errors.New("pressure unavailable")
	d := runMeasure(t.Context(), job, func(context.Context) (bool, error) { return true, want })
	if !d.aborted || !errors.Is(d.err, want) || len(d.usages) != 0 {
		t.Fatalf("yield failure did not abort safely: aborted=%v err=%v usages=%d", d.aborted, d.err, len(d.usages))
	}
}

func TestMeasureContinuesAfterPressureFailurePause(t *testing.T) {
	job := measureFixture(t)
	calls := 0
	d := runMeasure(t.Context(), job, func(context.Context) (bool, error) {
		calls++
		return true, nil // yield.Wait converts a failed pressure sample to a busy pause
	})
	if d.aborted || d.err != nil || calls == 0 || d.pauses != calls || len(d.usages) != len(job.items) {
		t.Fatalf("track did not finish in portions after pressure failure: aborted=%v err=%v calls=%d pauses=%d usages=%d", d.aborted, d.err, calls, d.pauses, len(d.usages))
	}
}

// Уступка — перед каждой записью и папкой-контейнером и каждые yieldEvery записей каталога внутри обхода большой
// записи: 4 записи + 1 папка + 3 внутри обхода.
func TestMeasureYieldsBetweenEntriesAndInsideWalk(t *testing.T) {
	job := measureFixture(t)
	calls := 0
	d := runMeasure(t.Context(), job, func(context.Context) (bool, error) { calls++; return false, nil })
	if want := len(job.items) + len(job.dirs) + 3; calls != want {
		t.Fatalf("уступка спрошена %d раз, ждал %d", calls, want)
	}
	if d.aborted || d.pauses != 0 || len(d.usages) != len(job.items) || d.usages[0].files != 3*yieldEvery+10 {
		t.Fatalf("замер без пауз: aborted %v, пауз %d, записей %d, файлов большой %d", d.aborted, d.pauses,
			len(d.usages), d.usages[0].files)
	}
}

// Ничего не потеряли: замер с паузами даёт те же размеры и листинг, что без уступки; паузы и их время — в итоге.
func TestMeasurePausedSameResult(t *testing.T) {
	job := measureFixture(t)
	plain := runMeasure(t.Context(), job, nil)
	paused := runMeasure(t.Context(), job, func(context.Context) (bool, error) { time.Sleep(time.Millisecond); return true, nil })
	if !reflect.DeepEqual(plain.usages, paused.usages) || !reflect.DeepEqual(plain.listing, paused.listing) {
		t.Fatalf("замер с паузами другой:\n%+v\n%+v", plain.usages, paused.usages)
	}
	if paused.aborted || paused.pauses != 8 || paused.paused < 8*time.Millisecond || plain.pauses != 0 {
		t.Fatalf("паузы: %d за %v (без уступки %d), aborted %v", paused.pauses, paused.paused, plain.pauses, paused.aborted)
	}
}

func TestFullMeasureDoesNotUpdateDirectoryAtime(t *testing.T) {
	root := t.TempDir()
	child := filepath.Join(root, "child")
	if err := os.Mkdir(child, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(child, "file"), []byte("content"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Force relatime to update on a filesystem that implements it: atime is older than mtime.
	now := time.Now()
	atime := now.Add(-48 * time.Hour)
	mtime := now.Add(-24 * time.Hour)
	for _, path := range []string{root, child, filepath.Join(child, "file")} {
		if err := os.Chtimes(path, atime, mtime); err != nil {
			t.Fatal(err)
		}
	}
	before := make(map[string]time.Time)
	for _, path := range []string{root, child, filepath.Join(child, "file")} {
		var st unix.Stat_t
		if err := unix.Stat(path, &st); err != nil {
			t.Fatal(err)
		}
		before[path] = time.Unix(st.Atim.Sec, st.Atim.Nsec)
	}

	job := measureJob{full: true, items: []usage{{path: root}}, dirs: []string{root}}
	done := runMeasure(context.Background(), job, nil)
	if done.aborted || done.err != nil || len(done.usages) != 1 || len(done.listing) != 1 {
		t.Fatalf("полный замер не завершился: %+v", done)
	}
	for path, want := range before {
		var st unix.Stat_t
		if err := unix.Stat(path, &st); err != nil {
			t.Fatal(err)
		}
		got := time.Unix(st.Atim.Sec, st.Atim.Nsec)
		if !got.Equal(want) {
			t.Errorf("замер изменил atime %s: было %s, стало %s", path, want, got)
		}
	}
}

func TestTrackerDoesNotMeasureVarTmpEntries(t *testing.T) {
	now := time.Now()
	tr := &Tracker{
		cfg: Config{Young: time.Minute},
		entries: map[string]*record.Entry{
			"/var/tmp/aguard-measure-sentinel": {Path: "/var/tmp/aguard-measure-sentinel", Born: now.Add(-time.Hour), MeasuredAt: now},
		},
	}
	done := make(chan measureDone, 1)
	tr.startMeasureMode(context.Background(), done, false, false)
	if tr.measuring {
		<-done
		t.Fatal("tracker started a content measurement for /var/tmp")
	}
}

// Отмена в паузе (остановка демона): замер выходит сразу, обход дальше не идёт (ни во вложенной папке, ни в
// записи-родителе), итог помечен прерванным.
func TestMeasureCancelInPause(t *testing.T) {
	job := measureFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	inPause := make(chan struct{})
	calls := 0
	yield := func(ctx context.Context) (bool, error) {
		if calls++; calls == 2 { // первая уступка внутри обхода большой записи
			close(inPause)
			<-ctx.Done()
			return true, nil
		}
		return false, nil
	}
	got := make(chan measureDone, 1)
	go func() { got <- runMeasure(ctx, job, yield) }()
	<-inPause
	cancel()
	select {
	case d := <-got:
		if !d.aborted || calls != 2 || len(d.usages) != 1 || d.usages[0].files >= yieldEvery || len(d.listing) != 0 {
			t.Fatalf("после отмены: aborted %v, уступок %d, записей %d, листинг %d папок", d.aborted, calls, len(d.usages), len(d.listing))
		}
	case <-time.After(5 * time.Second):
		t.Fatal("замер висит в паузе после отмены")
	}
}

// Прерванный замер не трогает записи и снимок; первый полный после старта процесса и полные с паузами — строкой INFO.
func TestFinishMeasureLogsAndSkipsAborted(t *testing.T) {
	dir := t.TempDir()
	e := filepath.Join(dir, "e")
	if err := os.WriteFile(e, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	var logged bytes.Buffer
	tr := &Tracker{
		cfg:     Config{Name: "track", RunDir: dir, StateDir: dir, Persist: time.Hour},
		log:     slog.New(slog.NewTextHandler(&logged, nil)),
		entries: map[string]*record.Entry{e: {Path: e, Born: time.Now().Add(-time.Hour)}},
	}
	tr.measuring = true
	tr.finishMeasure(measureDone{aborted: true, job: measureJob{full: true}, usages: []usage{{path: e, ok: true, bytes: 5}}})
	if tr.measuring || tr.entries[e].Bytes != 0 || !tr.lastFull.IsZero() {
		t.Fatalf("прерванный замер: measuring %v, байт %d, lastFull %v", tr.measuring, tr.entries[e].Bytes, tr.lastFull)
	}
	if _, err := os.Stat(filepath.Join(dir, record.StateFile)); err == nil {
		t.Fatal("прерванный замер записал снимок")
	}
	tr.lastFull = time.Now().Add(-time.Hour) // восстановленный недавний полный не считается полным в этом процессе
	full := func(pauses int) measureDone {
		return measureDone{job: measureJob{start: time.Now().Add(-3 * time.Second), full: true, items: []usage{{path: e}}},
			usages: []usage{{path: e, ok: true, bytes: 5, files: 1}}, listing: map[string][]string{},
			pauses: pauses, paused: time.Duration(pauses) * 2 * time.Second}
	}
	tr.finishMeasure(full(0))
	if s := logged.String(); !strings.Contains(s, "полный замер") || !strings.Contains(s, "pauses=0") ||
		!strings.Contains(s, "entries=1") || !strings.Contains(s, "name=track") {
		t.Fatalf("замер на старте не в журнале:\n%s", s)
	}
	logged.Reset()
	tr.finishMeasure(full(0))
	if logged.Len() != 0 {
		t.Fatalf("полный замер без пауз не на старте — в журнале:\n%s", logged.String())
	}
	tr.finishMeasure(full(2))
	if s := logged.String(); !strings.Contains(s, "pauses=2") || !strings.Contains(s, "paused=4s") {
		t.Fatalf("полный замер с паузами не в журнале:\n%s", s)
	}
	logged.Reset()
	young := full(1)
	young.job.full = false
	tr.finishMeasure(young)
	if logged.Len() != 0 || tr.st.measurePauses != 3 || tr.st.measurePaused != 6*time.Second {
		t.Fatalf("молодой замер: журнал %q, пауз в сводке %d за %v", logged.String(), tr.st.measurePauses, tr.st.measurePaused)
	}
}

// Замер сторожа берёт уступку из Config.Yield.
func TestStartMeasureUsesConfigYield(t *testing.T) {
	job := measureFixture(t)
	calls := 0
	tr := &Tracker{cfg: Config{Yield: func(context.Context) (bool, error) { calls++; return false, nil }}, entries: map[string]*record.Entry{}}
	for _, it := range job.items {
		tr.entries[it.path] = &record.Entry{Path: it.path}
	}
	done := make(chan measureDone, 1)
	tr.startMeasure(t.Context(), done, false)
	d := <-done
	if calls != len(job.items)+3 || len(d.usages) != len(job.items) {
		t.Fatalf("уступок %d, записей %d", calls, len(d.usages))
	}
}

// Проверка 10.11 13:07: цикл слежения вышел (ошибка чтения или журнала), а замер в паузе — выход цикла отменяет замер и
// ждёт его горутину: перезапуск через 30 с не делит с ней уступку (Yielder не для разных горутин, гонка под -race).
func TestStopMeasureWaitsGoroutine(t *testing.T) {
	job := measureFixture(t)
	entered := make(chan struct{}, 1)
	var returned atomic.Bool
	yield := func(ctx context.Context) bool {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-ctx.Done() // пауза занятой машины, пока замер не отменят
		return true
	}
	tr := &Tracker{cfg: Config{Yield: func(ctx context.Context) (bool, error) { r := yield(ctx); returned.Store(true); return r, nil }},
		entries: map[string]*record.Entry{}}
	for _, it := range job.items {
		tr.entries[it.path] = &record.Entry{Path: it.path}
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan measureDone, 1)
	tr.startMeasure(ctx, done, true)
	<-entered
	tr.stopMeasure(cancel, done)
	if !returned.Load() || tr.measuring {
		t.Fatalf("выход цикла не дождался замера: уступка вернулась %v, measuring %v", returned.Load(), tr.measuring)
	}
	select {
	case d := <-done:
		t.Fatalf("итог замера остался в канале: %+v", d)
	default:
	}
}

// Проба проверки 10.11 13:28 через сам цикл: чтение fanotify кончилось (EOF) при замере в паузе — loop возвращается только
// после горутины замера; уступка после выхода не идёт, второй цикл с тем же Yield её не делит.
func TestLoopExitWaitsMeasure(t *testing.T) {
	job := measureFixture(t)
	var inside atomic.Int32
	entered := make(chan struct{}, 8)
	yield := func(ctx context.Context) (bool, error) {
		inside.Add(1)
		defer inside.Add(-1)
		select {
		case entered <- struct{}{}:
		default:
		}
		<-ctx.Done()
		time.Sleep(50 * time.Millisecond) // уступка доходит до конца не сразу: невыжданная горутина ещё внутри
		return true, nil
	}
	cfg := Config{Name: "probe", Yield: yield, YoungEvery: time.Hour, Full: time.Hour, Young: time.Hour}
	lg := slog.New(slog.NewTextHandler(io.Discard, nil))
	for round := range 2 {
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		owners, err := openEventLog(filepath.Join(t.TempDir(), "owners.jsonl"), 1<<20, lg)
		if err != nil {
			t.Fatal(err)
		}
		tr := &Tracker{cfg: cfg, log: lg, entries: map[string]*record.Entry{}, watchKey: map[string]string{},
			watched: map[string]string{}, containers: map[string]bool{}, started: time.Now(),
			groups: map[uint64]*fanGroup{1: {dev: 1, fan: r}}, done: make(chan struct{}), owners: owners}
		for _, it := range job.items {
			tr.entries[it.path] = &record.Entry{Path: it.path}
		}
		res := make(chan error, 1)
		go func() { res <- tr.loop(t.Context()) }()
		<-entered
		start := time.Now()
		_ = w.Close() // EOF чтения: цикл выходит с ошибкой
		if err := <-res; err == nil {
			t.Fatalf("круг %d: цикл вышел без ошибки", round)
		}
		if n := inside.Load(); n != 0 {
			t.Fatalf("круг %d: цикл вышел, а уступка замера ещё идёт (%d)", round, n)
		}
		if d := time.Since(start); d > 2*time.Second {
			t.Fatalf("круг %d: выход цикла затянулся: %v", round, d)
		}
		close(tr.done)
		_ = r.Close()
	}
}
