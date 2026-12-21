package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/iowatch"
	"github.com/aiseeq/akit/v2/proc"
)

func lagRow(at time.Time, lag time.Duration, transport, ident, pid string) journalLagLine {
	return journalLagLine{Realtime: strconv.FormatInt(at.UnixMicro(), 10), Source: strconv.FormatInt(at.Add(-lag).UnixMicro(), 10), Monotonic: "200000000", Transport: transport, Identifier: ident, PID: pid, Boot: "boot"}
}

func fixtureRow(t *testing.T, row journalLagLine) []byte {
	t.Helper()
	b, err := json.Marshal(row)
	if err != nil {
		t.Fatal(err)
	}
	return append(b, '\n')
}

func stubJournalctl(t *testing.T, fixture []byte, tail string) {
	t.Helper()
	dir := t.TempDir()
	file := filepath.Join(dir, "fixture")
	if err := os.WriteFile(file, fixture, 0600); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "journalctl")
	script := "#!/bin/sh\ncat \"$JOURNAL_FIXTURE\"\n" + tail + "\n"
	if err := os.WriteFile(bin, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	t.Setenv("JOURNAL_FIXTURE", file)
}

func writeJournalState(t *testing.T, a *app, s journalLagState) string {
	t.Helper()
	path := filepath.Join(a.dir("io"), "journal-lag.json")
	if err := journalAtomicSave(path, s); err != nil {
		t.Fatal(err)
	}
	return path
}

func reportLag(t *testing.T, a *app, since, until time.Time) (string, map[string]any) {
	t.Helper()
	var out bytes.Buffer
	a.out = &out
	if err := a.ioReport(context.Background(), filepath.Join(a.dir("io"), "cases.jsonl"), false, since, until, 0, "", true); err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(out.Bytes(), &doc); err != nil {
		t.Fatalf("decode report: %v: %s", err, out.String())
	}
	return out.String(), doc
}

func reportLagText(t *testing.T, a *app, since, until time.Time) string {
	t.Helper()
	var out bytes.Buffer
	a.out = &out
	if err := a.ioReport(context.Background(), filepath.Join(a.dir("io"), "cases.jsonl"), false, since, until, 0, "", false); err != nil {
		t.Fatal(err)
	}
	return out.String()
}

func runLiveUntil(t *testing.T, a *app, done func() bool) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	finished := make(chan struct{})
	go func() { a.journalLagLoop(ctx); close(finished) }()
	deadline := time.Now().Add(12 * time.Second)
	for time.Now().Before(deadline) && !done() {
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	select {
	case <-finished:
	case <-time.After(4 * time.Second):
		t.Fatal("journalLagLoop did not stop")
	}
	if !done() {
		t.Fatal("journal scenario did not reach expected state")
	}
}

func TestJournalLagStdoutOnlyCoverage(t *testing.T) {
	a, _ := testIOApp(t)
	at := time.Now().UTC().Truncate(time.Second)
	r := lagRow(at, 0, "stdout", "", "")
	r.Source = ""
	stubJournalctl(t, fixtureRow(t, r), "exit 0")
	runLiveUntil(t, a, func() bool { return fileExists(filepath.Join(a.dir("io"), "journal-lag.json")) })
	_, doc := reportLag(t, a, at.Add(-time.Minute), at.Add(time.Minute))
	if events, _ := doc["journal_lag_events"].([]any); len(events) != 0 {
		t.Fatalf("events=%v", events)
	}
	if doc["journal_lag_coverage"] != float64(0) {
		t.Fatalf("coverage=%v", doc["journal_lag_coverage"])
	}
	if doc["journal_lag_gaps"] == nil || len(doc["journal_lag_gaps"].([]any)) == 0 {
		t.Fatal("stdout-only window was not marked uncovered")
	}
	if !strings.Contains(reportLagText(t, a, at.Add(-time.Minute), at.Add(time.Minute)), "покрытие 0.0%") {
		t.Fatal("zero journal coverage is missing from the human report")
	}
}

func TestJournalLagCoveragePartialMinuteEdges(t *testing.T) {
	a, _ := testIOApp(t)
	start := time.Date(2026, 11, 29, 12, 0, 30, 0, time.UTC)
	s := journalLagState{Covered: []time.Time{start.Truncate(time.Minute)}}
	writeJournalState(t, a, s)
	_, doc := reportLag(t, a, start, start.Add(time.Minute))
	if doc["journal_lag_coverage"] != float64(0.5) {
		t.Fatalf("partial edge minute coverage=%v", doc["journal_lag_coverage"])
	}
}

func fileExists(path string) bool { _, err := os.Stat(path); return err == nil }

func TestJournalLagSingleSender(t *testing.T) {
	a, _ := testIOApp(t)
	// Середина минуты: окно ±1 мин задевает 3 минутные корзины; на границе минуты их 2, и покрытие было 1/2 (flaky).
	at := time.Now().UTC().Truncate(time.Minute).Add(-90 * time.Second)
	r := lagRow(at, 10*time.Second, "journal", "svc", "42")
	r.Cursor = "single"
	closer := lagRow(at.Add(8*time.Second), 0, "stdout", "", "")
	closer.Source = ""
	stubJournalctl(t, append(fixtureRow(t, r), fixtureRow(t, closer)...), "exit 0")
	s, err := readJournalLag(context.Background(), at.Add(-time.Minute), at.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	writeJournalState(t, a, s)
	text := reportLagText(t, a, at.Add(-time.Minute), at.Add(time.Minute))
	if !strings.Contains(text, "журнал запаздывал: 0 раз (ещё 1 с одним источником)") {
		t.Fatalf("headline missing single-source count: %s", text)
	}
	_, doc := reportLag(t, a, at.Add(-time.Minute), at.Add(time.Minute))
	if doc["journal_lag_coverage"] != float64(1.0/3.0) {
		t.Fatalf("single sender source coverage=%v", doc["journal_lag_coverage"])
	}
}

func TestJournalLagClockJump(t *testing.T) {
	a, _ := testIOApp(t)
	t0 := time.Now().UTC().Truncate(time.Second)
	base := lagRow(t0, 0, "journal", "base", "1")
	base.Monotonic = "200000000"
	delayed := lagRow(t0.Add(11*time.Second), 10*time.Second, "journal", "other", "2")
	delayed.Monotonic = "211000000"
	delayed2 := lagRow(t0.Add(12*time.Second), 10*time.Second, "journal", "third", "3")
	delayed2.Monotonic = "212000000"
	baseBack := lagRow(t0.Add(70*time.Second), 0, "journal", "base-back", "4")
	baseBack.Monotonic = "260000000"
	back := lagRow(t0.Add(80*time.Second), 10*time.Second, "journal", "back", "5")
	back.Monotonic = "280000000"
	lateMerge := lagRow(t0.Add(81*time.Second), 10*time.Second, "journal", "late-merge", "6")
	lateMerge.Monotonic = "281000000"
	rows := append(fixtureRow(t, base), fixtureRow(t, delayed)...)
	rows = append(rows, fixtureRow(t, delayed2)...)
	rows = append(rows, fixtureRow(t, baseBack)...)
	rows = append(rows, fixtureRow(t, back)...)
	rows = append(rows, fixtureRow(t, lateMerge)...)
	stubJournalctl(t, rows, "exit 0")
	s, err := readJournalLag(context.Background(), t0.Add(-time.Minute), t0.Add(3*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	writeJournalState(t, a, s)
	text := reportLagText(t, a, t0.Add(-time.Minute), t0.Add(3*time.Minute))
	if !strings.Contains(text, "журнал запаздывал: 0 раз") {
		t.Fatalf("clock-jump event counted as ordinary: %s", text)
	}
	_, doc := reportLag(t, a, t0.Add(-time.Minute), t0.Add(3*time.Minute))
	events := doc["journal_lag_events"].([]any)
	if len(events) != 2 || events[0].(map[string]any)["clock_jump"] != true || events[1].(map[string]any)["clock_jump"] != true || events[1].(map[string]any)["lines"] != float64(2) {
		t.Fatalf("clock jump event=%v", events)
	}
	if doc["journal_lag_coverage"] == float64(0) {
		t.Fatal("clock jump rows did not contribute journal coverage")
	}
}

func TestJournalLagLongStallKept(t *testing.T) {
	a, _ := testIOApp(t)
	at := time.Now().UTC().Truncate(time.Second)
	r := lagRow(at, 601*time.Second, "syslog", "svc", "9")
	r.Monotonic = "200000000"
	stubJournalctl(t, fixtureRow(t, r), "exit 0")
	state, err := readJournalLag(context.Background(), at.Add(-time.Minute), at.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if len(state.Events) != 1 || state.Events[0].MaxLagMS != 601000 {
		t.Fatalf("events=%+v", state.Events)
	}
	var out bytes.Buffer
	a.out = &out
	args := []string{"-from", at.Add(-time.Minute).Format(time.RFC3339), "-to", at.Add(time.Minute).Format(time.RFC3339), "-json"}
	if err := a.ioJournalLag(context.Background(), args); err != nil {
		t.Fatal(err)
	}
	var public []publicJournalLagEvent
	if err := json.Unmarshal(out.Bytes(), &public); err != nil {
		t.Fatal(err)
	}
	if len(public) != 1 || public[0].MaxLagMS != 601000 {
		t.Fatalf("public replay=%+v", public)
	}
	writeJournalState(t, a, state)
	_, report := reportLag(t, a, at.Add(-time.Minute), at.Add(time.Minute))
	if events, ok := report["journal_lag_events"].([]any); !ok || len(events) != 1 || report["journal_lag_coverage"] == float64(0) {
		t.Fatalf("long stall report=%v", report)
	}
}

func TestJournalLagRestartNoLossNoDup(t *testing.T) {
	oldWaitDelay := journalLagWaitDelay
	journalLagWaitDelay = 25 * time.Millisecond
	t.Cleanup(func() { journalLagWaitDelay = oldWaitDelay })
	a, _ := testIOApp(t)
	at := time.Now().UTC().Add(-20 * time.Second).Truncate(time.Second)
	first := lagRow(at, 10*time.Second, "journal", "svc", "1")
	first.Cursor = "first"
	s := journalLagState{Cursor: "prior", CursorRealtime: at.Add(-time.Second)}
	if err := applyJournalLagLine(&s, first, at); err != nil {
		t.Fatal(err)
	}
	// Save an in-progress event, then have journalctl replay its cursor after restart.
	path := writeJournalState(t, a, s)
	second := lagRow(at.Add(time.Second), 10*time.Second, "journal", "svc", "1")
	second.Cursor = "second"
	closeRow := lagRow(at.Add(8*time.Second), 0, "stdout", "", "")
	closeRow.Source = ""
	closeRow.Cursor = "close"
	stubJournalctl(t, append(append(fixtureRow(t, first), fixtureRow(t, second)...), fixtureRow(t, closeRow)...), "sleep 30")
	runLiveUntil(t, a, func() bool {
		var got journalLagState
		b, _ := os.ReadFile(path)
		_ = json.Unmarshal(b, &got)
		return len(got.Events) == 1
	})
	var got journalLagState
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Events) != 1 || got.Events[0].Lines != 2 {
		t.Fatalf("restart duplicated/lost rows: %+v", got.Events)
	}
	text := reportLagText(t, a, at.Add(-time.Minute), at.Add(time.Minute))
	_, report := reportLag(t, a, at.Add(-time.Minute), at.Add(time.Minute))
	if !strings.Contains(text, "журнал запаздывал: 0 раз (ещё 1 с одним источником)") || report["journal_lag_coverage"] == float64(0) {
		t.Fatalf("restart report=%v", report)
	}
}

func TestJournalLagRestartGapMarked(t *testing.T) {
	oldWaitDelay := journalLagWaitDelay
	journalLagWaitDelay = 25 * time.Millisecond
	t.Cleanup(func() { journalLagWaitDelay = oldWaitDelay })
	a, _ := testIOApp(t)
	at := time.Now().UTC().Add(2 * time.Second).Truncate(time.Second)
	old := at.Add(-40 * time.Minute)
	s := journalLagState{Cursor: "old-cursor", CursorRealtime: old}
	writeJournalState(t, a, s)
	r := lagRow(at, 0, "stdout", "", "")
	r.Source = ""
	stubJournalctl(t, fixtureRow(t, r), "sleep 30")
	runLiveUntil(t, a, func() bool {
		b, err := os.ReadFile(filepath.Join(a.dir("io"), "journal-lag.json"))
		if err != nil {
			return false
		}
		var got journalLagState
		_ = json.Unmarshal(b, &got)
		return len(got.Gaps) >= 2 && !got.Gaps[0][1].IsZero() && absDuration(got.Gaps[0][1].Sub(at.Add(-30*time.Minute))) < 3*time.Second
	})
	_, doc := reportLag(t, a, at.Add(-time.Hour), at.Add(time.Minute))
	if len(doc["journal_lag_gaps"].([]any)) < 2 {
		t.Fatalf("stale cursor gaps absent: %v", doc["journal_lag_gaps"])
	}
	if doc["journal_lag_coverage"] != float64(0) {
		t.Fatalf("restart source coverage=%v", doc["journal_lag_coverage"])
	}
}

func TestJournalLagGroupingByJournalTime(t *testing.T) {
	oldCatchup, oldMaxLag, oldPoll := journalReadCatchupInterval, journalReadCatchupMaxLag, journalReadPollInterval
	journalReadCatchupInterval, journalReadCatchupMaxLag, journalReadPollInterval = 100*time.Millisecond, 2*time.Second, 5*time.Millisecond
	t.Cleanup(func() {
		journalReadCatchupInterval, journalReadCatchupMaxLag, journalReadPollInterval = oldCatchup, oldMaxLag, oldPoll
	})
	a, _ := testIOApp(t)
	at := time.Now().UTC().Truncate(time.Second)
	r1 := lagRow(at, 10*time.Second, "journal", "a", "1")
	r1.Cursor = "one"
	r2 := lagRow(at.Add(4*time.Second), 10*time.Second, "journal", "b", "2")
	r2.Monotonic = "204000000"
	r2.Cursor = "two"
	dir := t.TempDir()
	fixture := filepath.Join(dir, "fixture")
	rows := append(fixtureRow(t, r1), fixtureRow(t, r2)...)
	if err := os.WriteFile(fixture, rows, 0600); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(dir, "second-read")
	bin := filepath.Join(dir, "journalctl")
	script := fmt.Sprintf("#!/bin/sh\nsed -n '1p' %q\nsleep 0.3\nsed -n '2p' %q\necho ready > %q\nexec sleep 30\n", fixture, fixture, marker)
	if err := os.WriteFile(bin, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	path := filepath.Join(a.dir("io"), "journal-lag.json")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { a.journalLagLoop(ctx); close(done) }()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) && !fileExists(marker) {
		time.Sleep(10 * time.Millisecond)
	}
	if !fileExists(marker) {
		cancel()
		<-done
		t.Fatal("second journal row was not emitted")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(4 * time.Second):
		t.Fatal("journal lag reader did not stop")
	}
	var got journalLagState
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Events) != 1 || got.Events[0].Lines != 2 {
		t.Fatalf("grouping used read delay: %+v", got)
	}
	if headline := reportLagText(t, a, at.Add(-time.Minute), at.Add(time.Minute)); !strings.Contains(headline, "журнал запаздывал: 1 раз") {
		t.Fatalf("grouped event missing from main count: %s", headline)
	}
	_, doc := reportLag(t, a, at.Add(-time.Minute), at.Add(time.Minute))
	events, ok := doc["journal_lag_events"].([]any)
	if !ok || len(events) != 1 || events[0].(map[string]any)["lines"] != float64(2) || doc["journal_lag_coverage"] == float64(0) {
		t.Fatalf("grouping report=%v", doc)
	}
}

func TestJournalLagReaderStallAndStderr(t *testing.T) {
	a, _ := testIOApp(t)
	oldTimeout, oldRetry := journalReaderStallTimeout, journalRetryDelay
	journalReaderStallTimeout, journalRetryDelay = 100*time.Millisecond, 10*time.Millisecond
	t.Cleanup(func() { journalReaderStallTimeout, journalRetryDelay = oldTimeout, oldRetry })
	oldFactory := journalStderrFactory
	stderrReady := make(chan *cappedJournalBuffer, 1)
	journalStderrFactory = func() *cappedJournalBuffer {
		b := &cappedJournalBuffer{}
		select {
		case stderrReady <- b:
		default:
		}
		return b
	}
	t.Cleanup(func() { journalStderrFactory = oldFactory })
	dir := t.TempDir()
	bin := filepath.Join(dir, "journalctl")
	trigger := filepath.Join(dir, "release-stderr")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nwhile [ ! -e '"+trigger+"' ]; do sleep 0.01; done\ni=0; while [ $i -lt 24 ]; do head -c 4096 /dev/zero >&2; i=$((i+1)); done; exec sleep 30\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	runtime.GC()
	var heapBefore, heapAfter runtime.MemStats
	runtime.ReadMemStats(&heapBefore)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { a.journalLagLoop(ctx); close(done) }()
	stderrDeadline := time.Now().Add(2 * time.Second)
	var readerStderr *cappedJournalBuffer
	select {
	case readerStderr = <-stderrReady:
	case <-time.After(time.Until(stderrDeadline)):
		cancel()
		<-done
		t.Fatal("journalctl reader did not start")
	}
	// Let exec's copy goroutine settle before measuring; the child is blocked until release-stderr.
	time.Sleep(50 * time.Millisecond)
	runtime.GC()
	runtime.ReadMemStats(&heapBefore)
	if err := os.WriteFile(trigger, nil, 0600); err != nil {
		cancel()
		<-done
		t.Fatal(err)
	}
	writeDeadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(writeDeadline) && readerStderr.Len() < 64<<10 {
		time.Sleep(time.Millisecond)
	}
	runtime.GC()
	runtime.ReadMemStats(&heapAfter)
	if readerStderr.Len() != 64<<10 {
		cancel()
		<-done
		t.Fatalf("journalctl process stderr buffer=%d, want exactly 64 KiB after 96 KiB", readerStderr.Len())
	}
	if heapAfter.HeapAlloc > heapBefore.HeapAlloc+(96<<10) {
		cancel()
		<-done
		t.Fatalf("stderr path retained extra heap after 96 KiB: +%d bytes, limit 96 KiB", heapAfter.HeapAlloc-heapBefore.HeapAlloc)
	}
	path := filepath.Join(a.dir("io"), "journal-lag.json")
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		b, _ := os.ReadFile(path)
		var state journalLagState
		_ = json.Unmarshal(b, &state)
		if state.Restarts > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(4 * time.Second):
		t.Fatal("stalled reader did not stop")
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var state journalLagState
	_ = json.Unmarshal(b, &state)
	if state.Restarts == 0 {
		t.Fatal("idle journalctl was not restarted")
	}
	_, report := reportLag(t, a, time.Now().Add(-time.Minute), time.Now().Add(time.Minute))
	if report["journal_lag_restarts"].(float64) == 0 || report["journal_lag_coverage"] != float64(0) {
		t.Fatalf("reader stall report=%v", report)
	}
	if readerStderr.Len() > 64<<10 || readerStderr.Len() != 64<<10 {
		t.Fatalf("journalctl process stderr buffer=%d, want exactly 64 KiB after 96 KiB", readerStderr.Len())
	}
}

func TestJournalLagCursorSeekFailureSingleGap(t *testing.T) {
	a, _ := testIOApp(t)
	oldRetry := journalRetryDelay
	journalRetryDelay = 10 * time.Millisecond
	t.Cleanup(func() { journalRetryDelay = oldRetry })
	dir := t.TempDir()
	bin := filepath.Join(dir, "journalctl")
	locale := filepath.Join(dir, "locale")
	at := time.Now().UTC().Add(-time.Minute)
	row := lagRow(at, 0, "journal", "svc", "1")
	row.Cursor = "after-fallback"
	fixture := filepath.Join(dir, "row.json")
	if err := os.WriteFile(fixture, fixtureRow(t, row), 0600); err != nil {
		t.Fatal(err)
	}
	script := fmt.Sprintf("#!/bin/sh\nprintf '%%s' \"$LC_ALL\" > %q\ncase \" $* \" in *' --after-cursor '*) echo 'Failed to seek to cursor' >&2; exit 1;; esac\ncat %q\nexec sleep 30\n", locale, fixture)
	if err := os.WriteFile(bin, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	s := journalLagState{Cursor: "old-cursor", CursorRealtime: time.Now().UTC()}
	if err := journalAtomicSave(filepath.Join(a.dir("io"), "journal-lag.json"), s); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(a.dir("io"), "journal-lag.json")
	runLiveUntil(t, a, func() bool {
		b, e := os.ReadFile(path)
		if e != nil {
			return false
		}
		var v journalLagState
		if json.Unmarshal(b, &v) != nil {
			return false
		}
		return v.Cursor == row.Cursor && len(v.Gaps) == 1 && !v.Gaps[0][1].IsZero()
	})
	got, _ := os.ReadFile(locale)
	if string(got) != "C" {
		t.Fatalf("journalctl LC_ALL=%q", got)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(b, &s); err != nil {
		t.Fatal(err)
	}
	if len(s.Gaps) != 1 || s.Gaps[0][1].IsZero() {
		t.Fatalf("cursor fallback gaps=%+v", s.Gaps)
	}
}

func TestJournalLagReplayParseErrorStopsChild(t *testing.T) {
	dir := t.TempDir()
	pidfile := filepath.Join(dir, "pid")
	bin := filepath.Join(dir, "journalctl")
	script := fmt.Sprintf("#!/bin/sh\necho $$ > %q\necho '{\"__REALTIME_TIMESTAMP\":\"bad\",\"__MONOTONIC_TIMESTAMP\":\"1\"}'\nexec sleep 30\n", pidfile)
	if err := os.WriteFile(bin, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	at := time.Now().UTC()
	if _, err := readJournalLag(context.Background(), at.Add(-time.Minute), at); err == nil {
		t.Fatal("invalid timestamp accepted")
	}
	b, err := os.ReadFile(pidfile)
	if err != nil {
		t.Fatal(err)
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	if err := syscall.Kill(pid, 0); err == nil {
		t.Fatalf("replay child %d survived parse failure", pid)
	}
}

func TestJournalLagMalformedReplayRowIsSkippedAndWarnedOnce(t *testing.T) {
	at := time.Now().UTC().Truncate(time.Second)
	row := lagRow(at, 10*time.Second, "journal", "svc", "1")
	good := fixtureRow(t, row)
	bad := []byte(`{"__REALTIME_TIMESTAMP":"` + row.Realtime + `","__MONOTONIC_TIMESTAMP":"200000000","_TRANSPORT":"journal","_PID":"1","SYSLOG_IDENTIFIER":["svc"],"_BOOT_ID":"boot"}` + "\n")
	stubJournalctl(t, append(bad, good...), "exit 0")
	a, out := testIOApp(t)
	var logs bytes.Buffer
	a.log = slog.New(slog.NewTextHandler(&logs, nil))
	args := []string{"-from", at.Add(-time.Minute).Format(time.RFC3339), "-to", at.Add(time.Minute).Format(time.RFC3339), "-json"}
	if err := a.ioJournalLag(context.Background(), args); err != nil {
		t.Fatalf("io journal-lag: %v", err)
	}
	var events []publicJournalLagEvent
	if err := json.Unmarshal(out.Bytes(), &events); err != nil {
		t.Fatalf("decode report: %v: %s", err, out.String())
	}
	if len(events) != 1 || events[0].Lines != 1 {
		t.Fatalf("report events=%+v, want one event from valid row", events)
	}
	if got := strings.Count(logs.String(), "пропущены строки журнала при разборе"); got != 1 || !strings.Contains(logs.String(), "count=1") {
		t.Fatalf("warnings=%d log=%q, want one warning with count=1", got, logs.String())
	}
}

func TestStopJournalProcessFallsBackWhenStopChildFails(t *testing.T) {
	stubJournalctl(t, nil, "exec sleep 60")
	a, _ := testIOApp(t)
	var logs bytes.Buffer
	a.log = slog.New(slog.NewTextHandler(&logs, nil))
	childCtx, cancelChild := context.WithCancel(context.Background())
	defer cancelChild()
	cmd := exec.CommandContext(childCtx, "journalctl")
	cmd.Env = journalChildEnv()
	cmd.WaitDelay = 2 * time.Second
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	oldStopChild := journalStopChild
	stopFailure := errors.New("simulated StopChild failure")
	journalStopChild = func(int, time.Duration, func() error) (proc.StopResult, error) {
		return proc.StopResult{}, stopFailure
	}
	t.Cleanup(func() { journalStopChild = oldStopChild })
	done := make(chan struct{})
	go func() { stopJournalChild(a, cmd, cancelChild); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("stopJournalChild hung after StopChild failure")
	}
	if cmd.ProcessState == nil {
		t.Fatalf("child not waited: ProcessState=%v", cmd.ProcessState)
	}
	if got := strings.Count(logs.String(), "stop journalctl"); got != 1 || !strings.Contains(logs.String(), stopFailure.Error()) {
		t.Fatalf("stop warnings=%d log=%q, want one warning with StopChild failure", got, logs.String())
	}
}

func TestStopJournalChildKillsWhenDescriptorsExhausted(t *testing.T) {
	stubJournalctl(t, nil, "exec sleep 60")
	a, _ := testIOApp(t)
	var logs bytes.Buffer
	a.log = slog.New(slog.NewTextHandler(&logs, nil))
	childCtx, cancelChild := context.WithCancel(context.Background())
	defer cancelChild()
	cmd := exec.CommandContext(childCtx, "journalctl")
	cmd.Env = journalChildEnv()
	cmd.WaitDelay = 2 * time.Second
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Fatal(err)
	}
	maxFD := 0
	for _, entry := range entries {
		if n, err := strconv.Atoi(entry.Name()); err == nil && n > maxFD {
			maxFD = n
		}
	}
	var old syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_NOFILE, &old); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = syscall.Setrlimit(syscall.RLIMIT_NOFILE, &old) }()
	lim := old
	lim.Cur = uint64(maxFD + 1)
	if err := syscall.Setrlimit(syscall.RLIMIT_NOFILE, &lim); err != nil {
		t.Fatal(err)
	}
	var filler []*os.File
	defer func() {
		for _, file := range filler {
			_ = file.Close()
		}
	}()
	for {
		file, err := os.Open("/dev/null")
		if err != nil {
			break
		}
		filler = append(filler, file)
	}
	if _, err := os.Open("/proc/self/stat"); err == nil {
		t.Fatal("fd table not exhausted")
	}
	started := time.Now()
	stopJournalChild(a, cmd, cancelChild)
	if elapsed := time.Since(started); elapsed > 5*time.Second {
		t.Fatalf("stopJournalChild took %s under EMFILE", elapsed)
	}
	if cmd.ProcessState == nil {
		t.Fatal("child was not waited after cancellation")
	}
	if !strings.Contains(logs.String(), "stop journalctl") {
		t.Fatalf("missing stop failure warning: %q", logs.String())
	}
}

func TestStopJournalChildExitedDuringRequestNoWarning(t *testing.T) {
	stubJournalctl(t, nil, "exec sleep 60")
	a, _ := testIOApp(t)
	var logs bytes.Buffer
	a.log = slog.New(slog.NewTextHandler(&logs, nil))
	childCtx, cancelChild := context.WithCancel(context.Background())
	defer cancelChild()
	cmd := exec.CommandContext(childCtx, "journalctl")
	cmd.Env = journalChildEnv()
	cmd.WaitDelay = 2 * time.Second
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	oldStopChild := journalStopChild
	t.Cleanup(func() { journalStopChild = oldStopChild })
	journalStopChild = func(_ int, _ time.Duration, request func() error) (proc.StopResult, error) {
		if err := request(); err != nil {
			return proc.StopResult{}, err
		}
		return proc.StopResult{}, os.ErrProcessDone
	}
	stopJournalChild(a, cmd, cancelChild)
	if strings.Contains(logs.String(), "stop journalctl") {
		t.Fatalf("false warning for child that exited during request: %s", logs.String())
	}
}

func TestStopJournalChildWarnsOnceWithJoinedErrors(t *testing.T) {
	stubJournalctl(t, nil, "exec sleep 60")
	a, _ := testIOApp(t)
	var logs bytes.Buffer
	a.log = slog.New(slog.NewTextHandler(&logs, nil))
	childCtx, cancelChild := context.WithCancel(context.Background())
	defer cancelChild()
	cmd := exec.CommandContext(childCtx, "journalctl")
	cmd.Env = journalChildEnv()
	cmd.WaitDelay = 2 * time.Second
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	stopFailure := errors.New("simulated StopChild failure")
	fallbackFailure := errors.New("simulated fallback failure")
	oldStopChild := journalStopChild
	t.Cleanup(func() { journalStopChild = oldStopChild })
	journalStopChild = func(_ int, _ time.Duration, request func() error) (proc.StopResult, error) {
		_ = request()
		return proc.StopResult{}, errors.Join(stopFailure, fallbackFailure)
	}
	stopJournalChild(a, cmd, cancelChild)
	log := logs.String()
	if got := strings.Count(log, "stop journalctl"); got != 1 {
		t.Fatalf("stop warnings=%d, want one: %s", got, log)
	}
	if !strings.Contains(log, stopFailure.Error()) || !strings.Contains(log, fallbackFailure.Error()) {
		t.Fatalf("warning does not contain both errors: %s", log)
	}
}

func TestJournalLagLiveBadRowsOneWarning(t *testing.T) {
	var fixture bytes.Buffer
	for range 100 {
		fixture.WriteString(`{"SYSLOG_IDENTIFIER":["a","b"]}` + "\n")
	}
	stubJournalctl(t, fixture.Bytes(), "exit 0")
	a, _ := testIOApp(t)
	var logs bytes.Buffer
	a.log = slog.New(slog.NewTextHandler(&logs, nil))
	parentCtx := context.Background()
	childCtx, cancelChild := context.WithCancel(parentCtx)
	defer cancelChild()
	cmd := exec.CommandContext(childCtx, "journalctl")
	cmd.Env = journalChildEnv()
	cmd.WaitDelay = 2 * time.Second
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	if !a.consumeJournalLagChild(parentCtx, filepath.Join(t.TempDir(), "state.json"), &journalLagState{}, cmd, stdout, cancelChild, nil) {
		t.Fatal("consumeJournalLagChild unexpectedly stopped parent loop")
	}
	if got := strings.Count(logs.String(), "пропущены строки журнала при разборе"); got != 1 || !strings.Contains(logs.String(), "count=100") {
		t.Fatalf("warnings=%d log=%q, want one warning with count=100", got, logs.String())
	}
}

func TestJournalLagReplayMatchesLive(t *testing.T) {
	oldWaitDelay := journalLagWaitDelay
	journalLagWaitDelay = 25 * time.Millisecond
	t.Cleanup(func() { journalLagWaitDelay = oldWaitDelay })
	a, _ := testIOApp(t)
	at := time.Now().UTC().Add(2 * time.Second).Truncate(time.Second)
	r1 := lagRow(at, 10*time.Second, "journal", "a", "1")
	r1.Cursor = "one"
	r2 := lagRow(at.Add(time.Second), 11*time.Second, "journal", "b", "2")
	r2.Monotonic = "201000000"
	r2.Cursor = "two"
	closer := lagRow(at.Add(8*time.Second), 0, "stdout", "", "")
	closer.Source = ""
	closer.Monotonic = "208000000"
	closer.Cursor = "close"
	rows := append(fixtureRow(t, r1), fixtureRow(t, r2)...)
	rows = append(rows, fixtureRow(t, closer)...)
	stubJournalctl(t, rows, "exit 0")
	replay, err := readJournalLag(context.Background(), at.Add(-time.Minute), at.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	stubJournalctl(t, rows, "sleep 30")
	path := filepath.Join(a.dir("io"), "journal-lag.json")
	runLiveUntil(t, a, func() bool {
		b, err := os.ReadFile(path)
		if err != nil {
			return false
		}
		var s journalLagState
		_ = json.Unmarshal(b, &s)
		return len(s.Events) == 1 && s.Events[0].Lines == 2
	})
	var live journalLagState
	b, _ := os.ReadFile(path)
	_ = json.Unmarshal(b, &live)
	sortJournalEvents(replay.Events)
	sortJournalEvents(live.Events)
	if !reflect.DeepEqual(publicEvents(replay.Events), publicEvents(live.Events)) {
		t.Fatalf("replay/live differ: replay=%+v live=%+v", replay.Events, live.Events)
	}
	text := reportLagText(t, a, at.Add(-time.Minute), at.Add(time.Minute))
	_, report := reportLag(t, a, at.Add(-time.Minute), at.Add(time.Minute))
	if !strings.Contains(text, "журнал запаздывал: 1 раз") || report["journal_lag_coverage"] == float64(0) {
		t.Fatalf("replay/live report=%v", report)
	}
}

func sortJournalEvents(events []journalLagEvent) {
	for i := 1; i < len(events); i++ {
		for j := i; j > 0 && events[j].Start.Before(events[j-1].Start); j-- {
			events[j], events[j-1] = events[j-1], events[j]
		}
	}
}
func publicEvents(events []journalLagEvent) []publicJournalLagEvent {
	out := make([]publicJournalLagEvent, 0, len(events))
	for _, e := range events {
		out = append(out, publicJournalLagEvent{Start: e.Start.Format(time.RFC3339Nano), End: e.End.Format(time.RFC3339Nano), MaxLagMS: e.MaxLagMS, Lines: e.Lines, Senders: e.Senders, SingleSource: e.SingleSource, BtrfsCommitMaxMS: e.BtrfsCommitMaxMS, ClockJump: e.ClockJump})
	}
	return out
}

func TestJournalLagRestartLifecycle(t *testing.T) {
	a, _ := testIOApp(t)
	oldRetry := journalRetryDelay
	journalRetryDelay = 5 * time.Millisecond
	t.Cleanup(func() { journalRetryDelay = oldRetry })
	dir := t.TempDir()
	marker := filepath.Join(dir, "starts")
	pidfile := filepath.Join(dir, "pids")
	bin := filepath.Join(dir, "journalctl")
	script := fmt.Sprintf("#!/bin/sh\necho $$ >> %q\nn=$(cat %q 2>/dev/null || echo 0); n=$((n+1)); echo $n > %q\nexit 0\n", pidfile, marker, marker)
	if err := os.WriteFile(bin, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	base := runtime.NumGoroutine()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { a.journalLagLoop(ctx); close(done) }()
	path := filepath.Join(a.dir("io"), "journal-lag.json")
	deadline := time.Now().Add(4 * time.Second)
	var restarts int64
	for time.Now().Before(deadline) {
		b, _ := os.ReadFile(path)
		var s journalLagState
		_ = json.Unmarshal(b, &s)
		restarts = s.Restarts
		if restarts >= 5 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("loop did not stop")
	}
	for i := 0; i < 100 && runtime.NumGoroutine() > base; i++ {
		runtime.GC()
		time.Sleep(10 * time.Millisecond)
	}
	if n := runtime.NumGoroutine(); n > base {
		t.Fatalf("goroutines leaked: before=%d after=%d", base, n)
	}
	if restarts < 5 {
		t.Fatalf("only %d reader restarts", restarts)
	}
	_, report := reportLag(t, a, time.Now().Add(-time.Minute), time.Now().Add(time.Minute))
	if len(report["journal_lag_gaps"].([]any)) == 0 {
		t.Fatal("reader restarts were not represented as coverage gaps")
	}
	pids, err := os.ReadFile(pidfile)
	if err != nil {
		t.Fatal(err)
	}
	for line := range strings.FieldsSeq(string(pids)) {
		pid, _ := strconv.Atoi(line)
		if err := syscall.Kill(pid, 0); err == nil {
			t.Fatalf("journalctl child %d still alive", pid)
		}
	}
}

func TestJournalLagStateBounded100kRows(t *testing.T) {
	s := journalLagState{}
	s.runtime.keep = 14 * 24 * time.Hour
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	appendState := journalLagState{Events: make([]journalLagEvent, journalMaxEvents+256)}
	appendJournalClosed(&appendState, journalLagEvent{End: start})
	if len(appendState.Events) > journalMaxEvents {
		t.Fatalf("append event limit exceeded: %d", len(appendState.Events))
	}
	const rowCount = 16 * 24 * 60
	const rowStep = time.Minute
	for i := range rowCount {
		at := start.Add(time.Duration(i) * rowStep)
		r := lagRow(at, 4*time.Second, "journal", "svc", "1")
		r.Monotonic = strconv.FormatInt(200_000_000+int64(i)*rowStep.Microseconds(), 10)
		if i%100 == 0 {
			r = lagRow(at, -4*time.Second, "journal", "svc", "1")
			r.Monotonic = strconv.FormatInt(200_000_000+int64(i)*rowStep.Microseconds(), 10)
		}
		r.Cursor = fmt.Sprintf("c%d", i)
		if err := applyJournalLagLine(&s, r, at); err != nil {
			t.Fatal(err)
		}
	}
	lastRowAt := start.Add(time.Duration(rowCount-1) * rowStep)
	s.Events = append(s.Events, journalLagEvent{End: lastRowAt})
	if len(s.Events) <= journalMaxEvents {
		t.Fatalf("test setup did not exceed event limit before final prune: events=%d limit=%d", len(s.Events), journalMaxEvents)
	}
	pruneJournalState(&s, lastRowAt, s.runtime.keep)
	if len(s.Events) > journalMaxEvents || len(s.LineCursors) > journalMaxLineCursors || len(s.Covered) > journalMaxCovered {
		t.Fatalf("unbounded state: events=%d cursors=%d minutes=%d", len(s.Events), len(s.LineCursors), len(s.Covered))
	}
	cut := lastRowAt.Add(-s.runtime.keep)
	if len(s.NegativeAt) == 0 || s.NegativeAt[0].Before(cut) {
		t.Fatalf("expired negative timestamps retained: first=%v cutoff=%v", s.NegativeAt, cut)
	}
	pruneState := journalLagState{Events: make([]journalLagEvent, journalMaxEvents+1)}
	for i := range pruneState.Events {
		pruneState.Events[i] = journalLagEvent{End: start.Add(time.Duration(i) * time.Second)}
	}
	pruneJournalState(&pruneState, start.Add(time.Duration(len(pruneState.Events))*time.Second), s.runtime.keep)
	if len(pruneState.Events) != journalMaxEvents {
		t.Fatalf("prune event limit=%d, want %d", len(pruneState.Events), journalMaxEvents)
	}
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	if len(b) > 8<<20 {
		t.Fatalf("state JSON too large: %d", len(b))
	}
	path := filepath.Join(t.TempDir(), "state.json")
	if err := journalAtomicSave(path, s); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() > 8<<20 {
		t.Fatalf("state file too large: %d", info.Size())
	}
	var restored journalLagState
	stored, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(stored, &restored); err != nil {
		t.Fatal(err)
	}
	if len(restored.Events) > journalMaxEvents || len(restored.LineCursors) > journalMaxLineCursors || len(restored.Covered) > journalMaxCovered {
		t.Fatalf("stored entries exceed bounds")
	}
}

func TestJournalLagCursorWritesThrottled(t *testing.T) {
	a, _ := testIOApp(t)
	path := filepath.Join(t.TempDir(), "state.json")
	at := time.Now().UTC()
	s := journalLagState{}
	row := lagRow(at, 0, "journal", "svc", "1")
	row.Cursor = "one"
	if err := a.recordJournalLagRow(path, &s, row, at); err != nil {
		t.Fatal(err)
	}
	saved := s.runtime.lastSave
	row = lagRow(at.Add(time.Second), 0, "journal", "svc", "1")
	row.Cursor = "two"
	if err := a.recordJournalLagRow(path, &s, row, at.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if !s.runtime.lastSave.Equal(saved) {
		t.Fatalf("cursor row was persisted too soon: %s -> %s", saved, s.runtime.lastSave)
	}
	s.runtime.lastSave = time.Now().Add(-journalSaveInterval - time.Second)
	row = lagRow(at.Add(2*time.Second), 0, "journal", "svc", "1")
	row.Cursor = "three"
	if err := a.recordJournalLagRow(path, &s, row, at.Add(2*time.Second)); err != nil {
		t.Fatal(err)
	}
	if !s.runtime.lastSave.After(saved) {
		t.Fatal("cursor was not persisted after throttle interval")
	}
}

func TestJournalLagCursorWindow30Minutes(t *testing.T) {
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	longCursor := "s=c7c91d8d0da44886ae8f4fdb43aea485;i=0123456789abcdef;b=8ef9c8e2da3a41059157d0979b13ae65;m=166a0f78090;t=6616649674eea;x=c3485e3837132090"
	if len(longCursor) < 130 || len(longCursor) > 150 {
		t.Fatalf("test cursor length=%d, want journald-sized (~140)", len(longCursor))
	}
	state := journalLagState{}
	ages := []time.Duration{31 * time.Minute, 30 * time.Minute, 29 * time.Minute}
	for i, age := range ages {
		recv := now.Add(-age)
		row := lagRow(recv, time.Minute, "journal", "svc", "1")
		row.Cursor = fmt.Sprintf("%s-%d", longCursor, i)
		if err := addDelayedJournalLine(&state, row, recv.Add(-time.Minute), recv, time.Minute); err != nil {
			t.Fatal(err)
		}
	}
	if len(state.LineCursors) != 3 {
		t.Fatalf("pre-prune cursor count=%d, want 3", len(state.LineCursors))
	}
	for i, c := range state.LineCursors {
		age := now.Sub(c.At)
		wantCursor := fmt.Sprintf("%s-%d", longCursor, i)
		if c.Cursor != wantCursor || age != ages[i] || len(c.Cursor) < 130 || len(c.Cursor) > 150 {
			t.Fatalf("pre-prune cursor=%q age=%s, want cursor=%q age=%s", c.Cursor, age, wantCursor, ages[i])
		}
	}
	pruneJournalCursors(&state, now)
	if len(state.LineCursors) != 2 {
		t.Fatalf("30-minute window retained %d cursors, want the 30-minute boundary and newer", len(state.LineCursors))
	}
	for _, c := range state.LineCursors {
		if age := now.Sub(c.At); age > journalCursorWindow {
			t.Fatalf("retained cursor is too old: age=%s", age)
		}
	}
}

func TestJournalLagOpenEventSnapshotSurvivesRestart(t *testing.T) {
	base := time.Now().UTC().Truncate(time.Second)
	eventRows := make([]journalLagLine, 12)
	for i := range eventRows {
		recv := base.Add(time.Duration(i+1) * time.Second)
		lag := 10 * time.Second
		if i == 8 {
			lag = 15 * time.Second
		}
		eventRows[i] = lagRow(recv, lag, "journal", "svc", "1")
		eventRows[i].Cursor = fmt.Sprintf("event-row-%02d", i+1)
		eventRows[i].Monotonic = strconv.FormatInt(200_000_000+recv.Sub(base).Microseconds(), 10)
	}
	closeRow := lagRow(base.Add(20*time.Second), 0, "stdout", "", "")
	closeRow.Source = ""
	closeRow.Cursor = "after-event"
	closeRow.Monotonic = strconv.FormatInt(200_000_000+20_000_000, 10)
	allRows := append(slices.Clone(eventRows), closeRow)
	want := journalLagEvent{Start: base.Add(-9 * time.Second), End: base.Add(12 * time.Second), MaxLagMS: 15_000, Lines: len(eventRows), Senders: 1, SingleSource: true}
	cutPoints := []int{5, 7, 10}
	for _, cut := range cutPoints {
		t.Run(fmt.Sprintf("kill-after-%d", cut), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "state.json")
			state := journalLagState{Cursor: "before-event", CursorRealtime: base}
			state.runtime.lastSave = base
			var savedAt []time.Time
			a := &app{journalLagSave: func(path string, snapshot journalLagState) error {
				if err := journalAtomicSave(path, snapshot); err != nil {
					return err
				}
				if snapshot.Open != nil {
					savedAt = append(savedAt, snapshot.Open.End)
				}
				return nil
			}}
			for i := range cut {
				if err := a.recordJournalLagRow(path, &state, eventRows[i], base.Add(time.Duration(i+1)*time.Second)); err != nil {
					t.Fatal(err)
				}
			}
			var disk journalLagState
			b, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("open event snapshot was not saved before kill: %v", err)
			}
			if err := json.Unmarshal(b, &disk); err != nil {
				t.Fatal(err)
			}
			if disk.Open == nil {
				t.Fatal("disk snapshot has no open event at kill point")
			}
			if len(savedAt) == 0 || savedAt[0].Sub(base) < journalOpenEventSaveInterval || savedAt[0].Sub(base.Add(time.Second)) > journalOpenEventSaveInterval {
				t.Fatalf("first open snapshot missed save threshold: timestamps=%v observed-start=%s", savedAt, base.Add(time.Second))
			}
			if disk.Cursor != "before-event" {
				t.Fatalf("open event snapshot cursor=%q, want cursor before event", disk.Cursor)
			}

			// Simulate startup by loading disk and replaying from its committed cursor.
			resumed := journalLagState{}
			if err := json.Unmarshal(b, &resumed); err != nil {
				t.Fatal(err)
			}
			cursorIndex := -1
			for i, row := range allRows {
				if row.Cursor == resumed.Cursor {
					cursorIndex = i
					break
				}
			}
			for _, row := range allRows[cursorIndex+1:] {
				recv, err := journalUsec(row.Realtime)
				if err != nil {
					t.Fatal(err)
				}
				if err := a.recordJournalLagRow(path, &resumed, row, recv); err != nil {
					t.Fatal(err)
				}
			}
			if len(resumed.Events) != 1 || resumed.Open != nil {
				t.Fatalf("replayed event count=%d open=%+v", len(resumed.Events), resumed.Open)
			}
			got := resumed.Events[0]
			if !got.Start.Equal(want.Start) || !got.End.Equal(want.End) || got.MaxLagMS != want.MaxLagMS || got.Lines != want.Lines {
				t.Fatalf("replayed event=%+v, want %+v", got, want)
			}
		})
	}
}

func TestJournalLagBurstWrites(t *testing.T) {
	base := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	state := journalLagState{}
	state.runtime.keep = 14 * 24 * time.Hour
	const rowsPerDay = 1_440
	cursorFor := func(k int) string {
		return fmt.Sprintf("s=c7c91d8d0da44886ae8f4fdb43aea485;i=%x;b=8ef9c8e2da3a41059157d0979b13ae65;m=166a0f78090;t=6616649674eea;x=c3485e3837132090", k)
	}
	k := 0
	for day := range 14 {
		for i := range rowsPerDay {
			recv := base.Add(time.Duration(day)*24*time.Hour + time.Duration(i)*24*time.Hour/rowsPerDay)
			lag := time.Duration(0)
			if i%42 == 0 && i/42 < 34 {
				lag = 4 * time.Second
			}
			row := lagRow(recv, lag, "journal", "svc", "1")
			row.Monotonic = strconv.FormatInt(200_000_000+recv.Sub(base).Microseconds(), 10)
			row.Cursor = cursorFor(k)
			k++
			if err := applyJournalLagLine(&state, row, recv); err != nil {
				t.Fatal(err)
			}
			state.Cursor, state.CursorRealtime = row.Cursor, recv
		}
	}
	start := base.Add(14*24*time.Hour + time.Hour)
	state.runtime.lastSave, state.runtime.lastCoverageSave = start, start
	state.runtime.closedEvent = false
	state.runtime.eventChanged, state.runtime.coverageChanged, state.runtime.gapChanged = false, false, false
	const n = 800
	const trailingRows = 400
	var saves, bytes int64
	a := &app{journalLagSave: func(_ string, snapshot journalLagState) error {
		encoded, err := json.Marshal(snapshot)
		if err != nil {
			return err
		}
		saves++
		bytes += int64(len(encoded))
		return nil
	}}
	path := filepath.Join(t.TempDir(), "state.json")
	for j := range n + trailingRows {
		recv := start.Add(time.Duration(j) * 25 * time.Millisecond)
		lag := time.Duration(0)
		if j < n {
			lag = 4 * time.Second
		}
		row := lagRow(recv, lag, "journal", "svc", "1")
		row.Monotonic = strconv.FormatInt(200_000_000+recv.Sub(base).Microseconds(), 10)
		row.Cursor = cursorFor(k)
		k++
		if err := a.recordJournalLagRow(path, &state, row, recv); err != nil {
			t.Fatal(err)
		}
	}
	t.Logf("burst n=%d saves=%d bytes=%d", n, saves, bytes)
	if bytes > 2_500_000 {
		t.Fatalf("snapshot writes during burst=%d bytes, want <= 2500000", bytes)
	}
	if saves < 4 {
		t.Fatalf("open event was not periodically saved during burst: saves=%d, want at least 4", saves)
	}
}

func TestJournalLagInitialCursorSurvivesRestart(t *testing.T) {
	a, _ := testIOApp(t)
	at := time.Now().UTC().Add(-2 * time.Minute)
	r := lagRow(at, 10*time.Second, "journal", "svc", "7")
	r.Cursor = "first-row"
	stubJournalctl(t, fixtureRow(t, r), "exec sleep 30")
	path := filepath.Join(a.dir("io"), "journal-lag.json")
	ctx, cancel := context.WithCancel(context.Background())
	finished := make(chan struct{})
	go func() { a.journalLagLoop(ctx); close(finished) }()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		b, err := os.ReadFile(path)
		var s journalLagState
		if err == nil && json.Unmarshal(b, &s) == nil && s.Cursor == r.Cursor && s.Open != nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	var saved journalLagState
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &saved); err != nil {
		t.Fatal(err)
	}
	if saved.Open == nil || saved.Open.Lines != 1 {
		t.Fatalf("initial event not atomically saved: %+v", saved)
	}
	cancel()
	select {
	case <-finished:
	case <-time.After(3 * time.Second):
		t.Fatal("first reader did not stop")
	}
	dir := t.TempDir()
	marker := filepath.Join(dir, "args")
	bin := filepath.Join(dir, "journalctl")
	if err := os.WriteFile(bin, fmt.Appendf(nil, "#!/bin/sh\nprintf '%%s' \"$*\" > %q\nexec sleep 30\n", marker), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	ctx2, cancel2 := context.WithCancel(context.Background())
	finished2 := make(chan struct{})
	go func() { a.journalLagLoop(ctx2); close(finished2) }()
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if fileExists(marker) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	args, err := os.ReadFile(marker)
	if err != nil {
		t.Fatal("restart did not launch journalctl")
	}
	cancel2()
	select {
	case <-finished2:
	case <-time.After(3 * time.Second):
		t.Fatal("restarted reader did not stop")
	}
	if !strings.Contains(string(args), "--after-cursor first-row") {
		t.Fatalf("restart did not resume from persisted cursor: %s", args)
	}
	b, err = os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &saved); err != nil {
		t.Fatal(err)
	}
	if len(saved.Events) != 1 || saved.Events[0].Lines != 1 {
		t.Fatalf("restart lost or duplicated first event: %+v", saved.Events)
	}
}

func TestJournalLagFirstRowAfterCursorErrorSurvivesRestart(t *testing.T) {
	a, _ := testIOApp(t)
	oldRetry := journalRetryDelay
	journalRetryDelay = 10 * time.Millisecond
	t.Cleanup(func() { journalRetryDelay = oldRetry })
	dir := t.TempDir()
	count := filepath.Join(dir, "count")
	fixture := filepath.Join(dir, "row")
	at := time.Now().UTC().Add(-2 * time.Minute)
	r := lagRow(at, 10*time.Second, "journal", "svc", "7")
	r.Cursor = "first-delayed"
	if err := os.WriteFile(fixture, fixtureRow(t, r), 0600); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "journalctl")
	script := fmt.Sprintf("#!/bin/sh\nn=0; [ -f %q ] && n=$(cat %q); n=$((n+1)); echo $n > %q\nif [ $n -eq 1 ]; then echo 'Failed to seek to cursor' >&2; exit 1; fi\ncat %q\nexec sleep 30\n", count, count, count, fixture)
	if err := os.WriteFile(bin, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	path := filepath.Join(a.dir("io"), "journal-lag.json")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { a.journalLagLoop(ctx); close(done) }()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		b, err := os.ReadFile(path)
		var s journalLagState
		if err == nil && json.Unmarshal(b, &s) == nil && s.Cursor == r.Cursor && s.Open != nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var first journalLagState
	if err = json.Unmarshal(b, &first); err != nil || first.Cursor != r.Cursor || first.Open == nil {
		t.Fatalf("first delayed row was not checkpointed: %+v err=%v", first, err)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("reader did not stop")
	}
	ctx2, cancel2 := context.WithCancel(context.Background())
	done2 := make(chan struct{})
	go func() { a.journalLagLoop(ctx2); close(done2) }()
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		b, err := os.ReadFile(path)
		var s journalLagState
		if err == nil && json.Unmarshal(b, &s) == nil && len(s.Events)+boolInt(s.Open != nil) == 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel2()
	select {
	case <-done2:
	case <-time.After(3 * time.Second):
		t.Fatal("restarted reader did not stop")
	}
	b, err = os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var saved journalLagState
	if err = json.Unmarshal(b, &saved); err != nil {
		t.Fatal(err)
	}
	if saved.Cursor != r.Cursor || len(saved.Events)+boolInt(saved.Open != nil) != 1 {
		t.Fatalf("first delayed row lost/duplicated: cursor=%s events=%+v open=%+v", saved.Cursor, saved.Events, saved.Open)
	}
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func TestJournalLagReplayHourSeamInclusiveJournalctl(t *testing.T) {
	from := time.Date(2026, 11, 27, 0, 0, 0, 0, time.UTC)
	seam := from.Add(time.Hour)
	rows := []journalLagLine{lagRow(seam.Add(-time.Second), 10*time.Second, "journal", "a", "1"), lagRow(seam, 10*time.Second, "journal", "b", "2"), lagRow(seam.Add(time.Second), 10*time.Second, "journal", "c", "3")}
	dir := t.TempDir()
	fixture, calls := filepath.Join(dir, "fixture"), filepath.Join(dir, "calls")
	var data []byte
	for _, row := range rows {
		recv, _ := strconv.ParseInt(row.Realtime, 10, 64)
		data = append(data, fmt.Appendf(nil, "%d\t", recv)...)
		data = append(data, fixtureRow(t, row)...)
	}
	if err := os.WriteFile(fixture, data, 0600); err != nil {
		t.Fatal(err)
	}
	script := `#!/bin/sh
since=0; until=99999999999999999
while [ $# -gt 0 ]; do case "$1" in --since) since=$(date -d "$2" +%s%6N); shift;; --until) until=$(date -d "$2" +%s%6N); shift;; esac; shift; done
echo "$since $until" >> "$JOURNAL_CALLS"
awk -F '\t' -v s="$since" -v u="$until" '($1+0) >= (s+0) && ($1+0) <= (u+0) {print $2}' "$JOURNAL_FIXTURE"
`
	bin := filepath.Join(dir, "journalctl")
	if err := os.WriteFile(bin, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	t.Setenv("JOURNAL_FIXTURE", fixture)
	t.Setenv("JOURNAL_CALLS", calls)
	s, err := readJournalLag(context.Background(), from, from.Add(2*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(s.Events) != 1 || s.Events[0].Lines != 3 {
		t.Fatalf("inclusive replay seam duplicated/lost line: %+v", s.Events)
	}
}

func TestJournalLagHumanReportUsesLocalEventAndGapTimes(t *testing.T) {
	old := time.Local
	time.Local = time.FixedZone("test-local", 2*60*60)
	t.Cleanup(func() { time.Local = old })
	at := time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)
	s := &iowatch.Summary{Since: at.Add(-time.Hour), Until: at.Add(time.Hour), JournalLagEvents: []iowatch.JournalLagSummary{{End: at, MaxLagMS: 5000, Senders: 2}}, JournalLagGaps: []iowatch.JournalLagGap{{From: at, To: at.Add(time.Minute), Why: "test"}}}
	var out bytes.Buffer
	writeIOReport(&out, s)
	text := out.String()
	if !strings.Contains(text, "самое долгое 5 с в 14:00:00") || !strings.Contains(text, "не покрыто: 01.11 14:00:00 — 01.11 14:01:00") || strings.Contains(text, "5 с с в") {
		t.Fatalf("unexpected journal lag report: %s", text)
	}
}

func TestJournalLagSilenceCloseUsesReadCatchup(t *testing.T) {
	oldCatchup, oldMaxLag, oldPoll := journalReadCatchupInterval, journalReadCatchupMaxLag, journalReadPollInterval
	journalReadCatchupInterval, journalReadCatchupMaxLag, journalReadPollInterval = 100*time.Millisecond, 250*time.Millisecond, 5*time.Millisecond
	t.Cleanup(func() {
		journalReadCatchupInterval, journalReadCatchupMaxLag, journalReadPollInterval = oldCatchup, oldMaxLag, oldPoll
	})
	for _, tc := range []struct {
		name       string
		age        time.Duration
		wantClosed bool
	}{{"caught-up", 0, true}, {"behind", time.Second, false}} {
		t.Run(tc.name, func(t *testing.T) {
			a, _ := testIOApp(t)
			at := time.Now().UTC().Add(-tc.age)
			r := lagRow(at, 10*time.Second, "journal", "svc", "8")
			r.Cursor = tc.name
			stubJournalctl(t, fixtureRow(t, r), "exec sleep 30")
			path := filepath.Join(a.dir("io"), "journal-lag.json")
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan struct{})
			go func() { a.journalLagLoop(ctx); close(done) }()
			t.Cleanup(func() {
				cancel()
				select {
				case <-done:
				case <-time.After(3 * time.Second):
					t.Error("reader did not stop")
				}
			})
			deadline := time.Now().Add(time.Second)
			for time.Now().Before(deadline) {
				b, err := os.ReadFile(path)
				var s journalLagState
				if err == nil && json.Unmarshal(b, &s) == nil && ((tc.wantClosed && s.Open == nil && len(s.Events) > 0) || (!tc.wantClosed && s.Open != nil && time.Since(s.LastRead) >= 2*journalReadCatchupInterval)) {
					break
				}
				time.Sleep(5 * time.Millisecond)
			}
			b, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			var s journalLagState
			if err := json.Unmarshal(b, &s); err != nil {
				t.Fatal(err)
			}
			closed := s.Open == nil && len(s.Events) > 0
			if closed != tc.wantClosed {
				t.Fatalf("closed=%v open=%+v events=%d lastRead=%s realtime=%s", closed, s.Open, len(s.Events), s.LastRead, s.LastRealtime)
			}
			cancel()
			select {
			case <-done:
			case <-time.After(3 * time.Second):
				t.Fatal("reader did not stop")
			}
		})
	}
}

func TestJournalLagStdoutClockJumpStateBounded(t *testing.T) {
	s := journalLagState{}
	s.runtime.keep = time.Hour
	base := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	const rows = journalMaxJumps + 100
	for i := range rows {
		at := base.Add(time.Duration(i) * time.Second)
		r := journalLagLine{Realtime: strconv.FormatInt(at.UnixMicro(), 10), Monotonic: strconv.FormatInt(int64(i)*1_000_000, 10), Boot: "boot", Transport: "stdout"}
		if i%2 == 1 {
			r.Realtime = strconv.FormatInt(at.Add(3*time.Second).UnixMicro(), 10)
		}
		if err := applyJournalLagLine(&s, r, at); err != nil {
			t.Fatal(err)
		}
	}
	if len(s.Jumps) > journalMaxJumps {
		t.Fatalf("unbounded stdout clock jumps: %d", len(s.Jumps))
	}
	if len(s.Jumps) == 0 {
		t.Fatal("stdout clock jumps were not recorded")
	}
	cut := base.Add(time.Duration(rows)*time.Second - time.Hour)
	for _, at := range s.Jumps {
		if at.Before(cut) {
			t.Fatalf("expired jump retained: %s < %s", at, cut)
		}
	}
}

func TestJournalLagProductionWatchdogValues(t *testing.T) {
	if journalReaderStallTimeout != 60*time.Second {
		t.Fatalf("reader stall timeout=%s", journalReaderStallTimeout)
	}
	if journalRetryDelay != 10*time.Second {
		t.Fatalf("retry delay=%s", journalRetryDelay)
	}
	if journalReadCatchupInterval != 5*time.Second {
		t.Fatalf("journal read catchup interval=%s", journalReadCatchupInterval)
	}
	if journalReadCatchupMaxLag != 2*time.Second {
		t.Fatalf("journal read catchup max lag=%s", journalReadCatchupMaxLag)
	}
	if journalReadPollInterval != time.Second {
		t.Fatalf("journal read poll interval=%s", journalReadPollInterval)
	}
}

func TestJournalLagOpenMergeAtTwoSeconds(t *testing.T) {
	base := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	// Exercise a two second open-event boundary directly; reception time can close it first in applyJournalLagLine.
	s := journalLagState{Open: &journalLagEvent{Start: base, End: base.Add(4 * time.Second), Lines: 1, Senders: 1, SingleSource: true}}
	r := journalLagLine{Cursor: "boundary", Identifier: "svc", PID: "1"}
	if err := addDelayedJournalLine(&s, r, base.Add(6*time.Second), base.Add(10*time.Second), 4*time.Second); err != nil {
		t.Fatal(err)
	}
	if s.Open == nil || s.Open.Lines != 2 || len(s.Events) != 0 {
		t.Fatalf("exact two second open boundary did not merge: open=%+v events=%+v", s.Open, s.Events)
	}
}

func TestJournalLagReplayIgnoresLiveRetentionLimits(t *testing.T) {
	s := journalLagState{}
	s.runtime.replay, s.runtime.keep = true, time.Second
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := range journalMaxEvents + 5 {
		recv := base.Add(time.Duration(i) * 10 * time.Second)
		r := lagRow(recv, 4*time.Second, "journal", "svc", "1")
		r.Monotonic = strconv.FormatInt(200_000_000+int64(i)*10_000_000, 10)
		r.Cursor = fmt.Sprint(i)
		if err := applyJournalLagLine(&s, r, recv); err != nil {
			t.Fatal(err)
		}
	}
	if s.Open != nil {
		appendJournalClosed(&s, *s.Open)
		s.Open = nil
	}
	if len(s.Events) != journalMaxEvents+5 {
		t.Fatalf("replay truncated requested range: got %d events", len(s.Events))
	}
	if !s.Events[0].Start.Equal(base.Add(-4 * time.Second)) {
		t.Fatalf("replay pruned old result: %s", s.Events[0].Start)
	}
}

func TestJournalLagEqualMonotonicDetectsJump(t *testing.T) {
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	s := journalLagState{}
	for i := range 2 {
		r := lagRow(base.Add(time.Duration(i)*2*time.Second), 0, "stdout", "", "")
		r.Source = ""
		r.Monotonic = "200000000"
		if err := applyJournalLagLine(&s, r, base.Add(time.Duration(i)*2*time.Second)); err != nil {
			t.Fatal(err)
		}
	}
	if len(s.Jumps) != 1 {
		t.Fatalf("equal monotonic readings failed to detect realtime jump: %+v", s.Jumps)
	}
}

func TestJournalLagLoadedOpenGapStaysSingle(t *testing.T) {
	for _, tc := range []struct {
		name string
		age  time.Duration
	}{{"fresh", time.Minute}, {"stale", 40 * time.Minute}} {
		t.Run(tc.name, func(t *testing.T) {
			a, _ := testIOApp(t)
			now := time.Now().UTC()
			old := now.Add(-tc.age)
			writeJournalState(t, a, journalLagState{Cursor: "old", CursorRealtime: old, Gaps: [][2]time.Time{{old.Add(-time.Minute), {}}}})
			r := lagRow(now, 0, "journal", "svc", "1")
			r.Cursor = "new"
			stubJournalctl(t, fixtureRow(t, r), "exec sleep 30")
			path := filepath.Join(a.dir("io"), "journal-lag.json")
			runLiveUntil(t, a, func() bool {
				b, err := os.ReadFile(path)
				if err != nil {
					return false
				}
				var s journalLagState
				return json.Unmarshal(b, &s) == nil && s.Cursor == "new"
			})
			b, _ := os.ReadFile(path)
			var got journalLagState
			_ = json.Unmarshal(b, &got)
			open := 0
			for _, g := range got.Gaps {
				if g[1].IsZero() {
					open++
				}
			}
			if open != 0 {
				t.Fatalf("startup left %d open gaps: %+v", open, got.Gaps)
			}
		})
	}
}

func TestJournalLagRestartGapSpansCursorToFirstRow(t *testing.T) {
	a, _ := testIOApp(t)
	now := time.Now().UTC()
	cursorAt := now.Add(-10 * time.Second)
	s := journalLagState{Cursor: "before", CursorRealtime: cursorAt}
	writeJournalState(t, a, s)
	r := lagRow(now, 0, "stdout", "", "")
	r.Source = ""
	r.Cursor = "first-after-restart"
	stubJournalctl(t, fixtureRow(t, r), "exec sleep 30")
	path := filepath.Join(a.dir("io"), "journal-lag.json")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { a.journalLagLoop(ctx); close(done) }()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		b, err := os.ReadFile(path)
		var got journalLagState
		if err == nil && json.Unmarshal(b, &got) == nil && got.Cursor == r.Cursor && len(got.Gaps) > 0 && !got.Gaps[len(got.Gaps)-1][1].IsZero() {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("reader did not stop")
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var got journalLagState
	if err = json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Gaps) != 1 || !got.Gaps[0][0].Equal(cursorAt) || !got.Gaps[0][1].Equal(time.UnixMicro(now.UnixMicro())) {
		t.Fatalf("restart gap=%+v, want [%s,%s]", got.Gaps, cursorAt, now)
	}
}

func TestJournalLagSourceLessJumpPrunesAllTimedHistories(t *testing.T) {
	base := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	s := journalLagState{
		NegativeAt: make([]time.Time, journalMaxNegativeAt+1),
		Jumps:      make([]time.Time, journalMaxJumps+1),
	}
	s.runtime.keep = time.Hour
	expired := base.Add(-2 * time.Hour)
	for i := range s.NegativeAt {
		s.NegativeAt[i] = expired
	}
	for i := range s.Jumps {
		s.Jumps[i] = expired
	}
	const rows = 2
	for i := range rows {
		at := base.Add(time.Duration(i) * time.Second)
		r := journalLagLine{Realtime: strconv.FormatInt(at.UnixMicro(), 10), Monotonic: strconv.FormatInt(int64(i)*1_000_000, 10), Boot: "boot", Transport: "stdout"}
		if i%2 != 0 {
			r.Realtime = strconv.FormatInt(at.Add(3*time.Second).UnixMicro(), 10)
		}
		if err := applyJournalLagLine(&s, r, at); err != nil {
			t.Fatal(err)
		}
	}
	// The second source timestamp jumps 3s ahead of the monotonic timeline.
	cut := base.Add(time.Duration(rows-1)*time.Second + 3*time.Second - s.runtime.keep)
	if len(s.Jumps) > journalMaxJumps || len(s.NegativeAt) > journalMaxNegativeAt {
		t.Fatalf("histories exceed caps: jumps=%d negatives=%d", len(s.Jumps), len(s.NegativeAt))
	}
	for _, at := range s.NegativeAt {
		if at.Before(cut) {
			t.Fatalf("expired negative timestamp retained: %s", at)
		}
	}
	for _, at := range s.Jumps {
		if at.Before(cut) {
			t.Fatalf("expired jump retained: %s", at)
		}
	}
}

func TestJournalLagLateRowMergesTwoClosedEventsAndExactBoundary(t *testing.T) {
	base := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	closed := func(a, b time.Duration, lines int) journalLagEvent {
		return journalLagEvent{Start: base.Add(a), End: base.Add(b), Lines: lines, Senders: 1, SingleSource: true, SenderKeys: []string{"svc\x001"}}
	}
	s := journalLagState{Events: []journalLagEvent{closed(0, 10*time.Second, 1), closed(14*time.Second, 20*time.Second, 1), closed(22*time.Second, 25*time.Second, 1)}}
	if err := addDelayedJournalLine(&s, journalLagLine{Identifier: "svc", PID: "1"}, base.Add(11*time.Second), base.Add(12*time.Second), time.Second); err != nil {
		t.Fatal(err)
	}
	if len(s.Events) != 1 || s.Events[0].Lines != 4 || !s.Events[0].Start.Equal(base) || !s.Events[0].End.Equal(base.Add(25*time.Second)) {
		t.Fatalf("late transitive merge did not replace both records: %+v", s.Events)
	}
	s = journalLagState{Events: []journalLagEvent{closed(14*time.Second, 20*time.Second, 1)}}
	if err := addDelayedJournalLine(&s, journalLagLine{Identifier: "svc", PID: "1"}, base.Add(11*time.Second), base.Add(12*time.Second), time.Second); err != nil {
		t.Fatal(err)
	}
	if len(s.Events) != 1 || s.Events[0].Lines != 2 {
		t.Fatalf("exact 2s closed boundary did not merge: %+v", s.Events)
	}
}

func TestJournalLagBootGraceBoundary(t *testing.T) {
	base := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		mono int64
		want bool
	}{{119_999_999, false}, {120_000_000, true}} {
		s := journalLagState{}
		r := lagRow(base, 10*time.Second, "journal", "svc", "1")
		r.Monotonic = strconv.FormatInt(tc.mono, 10)
		if err := applyJournalLagLine(&s, r, base); err != nil {
			t.Fatal(err)
		}
		if (s.Open != nil) != tc.want {
			t.Fatalf("mono=%d open=%v want %v", tc.mono, s.Open != nil, tc.want)
		}
	}
}

func TestJournalLagSteadyStateSize(t *testing.T) {
	base := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	keep := 14 * 24 * time.Hour
	state := journalLagState{}
	state.runtime.keep, state.runtime.lastSave, state.runtime.lastCoverageSave = keep, base, base
	path := filepath.Join(t.TempDir(), "state.json")
	var day14Bytes int64
	var day14Saves int
	a := &app{journalLagSave: func(_ string, snapshot journalLagState) error {
		if snapshot.LastRead.Before(base.Add(13 * 24 * time.Hour)) {
			return nil
		}
		encoded, err := json.Marshal(snapshot)
		if err != nil {
			return err
		}
		day14Bytes += int64(len(encoded))
		day14Saves++
		return nil
	}}
	const rowsPerDay = 1_440
	const cursorWindowLimit = rowsPerDay / 72
	cursorFor := func(k int) string {
		return fmt.Sprintf("s=c7c91d8d0da44886ae8f4fdb43aea485;i=%016x;b=8ef9c8e2da3a41059157d0979b13ae65;m=166a0f78090;t=6616649674eea;x=c3485e3837132090", k)
	}
	for day := range 14 {
		for i := range rowsPerDay {
			recv := base.Add(time.Duration(day)*24*time.Hour + time.Duration(i)*(24*time.Hour/rowsPerDay))
			lag := time.Duration(0)
			if i%42 == 0 && i/42 < 34 {
				lag = 4 * time.Second
			}
			r := lagRow(recv, lag, "journal", "svc", "1")
			r.Monotonic = strconv.FormatInt(200_000_000+recv.Sub(base).Microseconds(), 10)
			r.Cursor = cursorFor(day*rowsPerDay + i)
			if err := a.recordJournalLagRow(path, &state, r, recv); err != nil {
				t.Fatal(err)
			}
		}
	}
	if len(state.Coverage) > 1 || len(state.Covered) != 0 {
		t.Fatalf("coverage was not range-compressed: ranges=%d legacy=%d", len(state.Coverage), len(state.Covered))
	}
	if day14Bytes > 50<<20 {
		t.Fatalf("day-14 snapshot writes=%d bytes, exceeds 50 MiB", day14Bytes)
	}
	if len(state.Events) > journalMaxEvents || len(state.LineCursors) > journalMaxLineCursors {
		t.Fatalf("retention limits exceeded: events=%d cursors=%d", len(state.Events), len(state.LineCursors))
	}
	if len(state.LineCursors) > cursorWindowLimit {
		t.Fatalf("30-minute cursor window exceeded: %d > %d", len(state.LineCursors), cursorWindowLimit)
	}
	t.Logf("steady state day 14: snapshot=%d bytes; saves=%d; bytes/day=%d; events=%d cursors=%d coverage ranges=%d", mustJSONSize(t, state), day14Saves, day14Bytes, len(state.Events), len(state.LineCursors), len(state.Coverage))
}

func TestJournalKeepPublishNeverBlocksWithoutReader(t *testing.T) {
	ch := make(chan time.Duration)
	done := make(chan struct{})
	go func() { publishJournalKeep(ch, time.Hour); close(done) }()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("publishing keep blocked without a reader")
	}
	buffered := make(chan time.Duration, 1)
	publishJournalKeep(buffered, time.Hour)
	done = make(chan struct{})
	go func() { publishJournalKeep(buffered, 2*time.Hour); close(done) }()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("replacing an unread keep value blocked")
	}
	if got := <-buffered; got != 2*time.Hour {
		t.Fatalf("pending keep=%s, want latest value", got)
	}
}

func TestJournalLagGapCloseDoesNotEndBeforeStart(t *testing.T) {
	from := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	s := journalLagState{Gaps: [][2]time.Time{{from, {}}}}
	closeJournalGap(&s, from.Add(-time.Second))
	if got := s.Gaps[0][1]; got.Before(from) {
		t.Fatalf("gap ends before it starts: from=%s to=%s", from, got)
	}
}

func mustJSONSize(t *testing.T, v any) int {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return len(b)
}

func TestJournalLagRuntimeFootprint(t *testing.T) {
	a, _ := testIOApp(t)
	dir := t.TempDir()
	bin := filepath.Join(dir, "journalctl")
	pidFile := filepath.Join(dir, "pid")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\necho $$ > \"$JOURNAL_PID_FILE\"\nexec sleep 30\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	t.Setenv("JOURNAL_PID_FILE", pidFile)
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	daemonRSSBefore := procRSS(os.Getpid())
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { a.journalLagLoop(ctx); close(done) }()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && !fileExists(pidFile) {
		time.Sleep(10 * time.Millisecond)
	}
	if !fileExists(pidFile) {
		cancel()
		<-done
		t.Fatal("fake journalctl did not start")
	}
	pidBytes, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	childPID, err := strconv.Atoi(strings.TrimSpace(string(pidBytes)))
	if err != nil {
		t.Fatal(err)
	}
	childRSS := procRSS(childPID)
	childCPUBefore := procCPU(childPID)
	time.Sleep(250 * time.Millisecond)
	childCPUDelta := procCPU(childPID) - childCPUBefore
	runtime.GC()
	runtime.ReadMemStats(&after)
	daemonRSSAfter := procRSS(os.Getpid())
	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("footprint reader did not stop")
	}
	t.Logf("synthetic footprint: journalctl child RSS=%d kB CPU=%d ticks/250ms; daemon test-process RSS delta=%d kB heap delta=%d bytes; goroutines=%d", childRSS, childCPUDelta, daemonRSSAfter-daemonRSSBefore, int64(after.HeapAlloc)-int64(before.HeapAlloc), runtime.NumGoroutine())
}

func procRSS(pid int) int64 {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	if err != nil {
		return 0
	}
	for line := range strings.SplitSeq(string(b), "\n") {
		if strings.HasPrefix(line, "VmRSS:") {
			fields := strings.Fields(line)
			if len(fields) > 1 {
				n, _ := strconv.ParseInt(fields[1], 10, 64)
				return n
			}
		}
	}
	return 0
}

func procCPU(pid int) int64 {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return 0
	}
	fields := strings.Fields(string(b[strings.LastIndexByte(string(b), ')')+1:]))
	if len(fields) <= 12 {
		return 0
	}
	utime, _ := strconv.ParseInt(fields[11], 10, 64)
	stime, _ := strconv.ParseInt(fields[12], 10, 64)
	return utime + stime
}

func TestJournalUsecKeepsUTC(t *testing.T) {
	got, err := journalUsec("1766275200000000")
	if err != nil {
		t.Fatal(err)
	}
	if got.Location() != time.UTC || !got.Equal(time.UnixMicro(1766275200000000)) {
		t.Fatalf("journalUsec = %v (%v), want the same instant in UTC", got, got.Location())
	}
}
