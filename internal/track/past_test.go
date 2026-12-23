package track

import (
	"encoding/binary"
	"log/slog"
	"os"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// Past отдаёт вышедший процесс со временем ядра; имя после exec, который не успели прочитать, неизвестно.
func TestSharedTombsPast(t *testing.T) {
	s := newSharedTombs(time.Minute, slog.New(slog.DiscardHandler))
	if _, ok := s.Past(1); ok {
		t.Fatal("запись без слежения")
	}
	s.start = func(*Tombs) (func(), error) { return func() {}, nil }
	tb, err := s.Acquire(time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Release()

	var ts unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_MONOTONIC, &ts); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	ago := func(msg []byte, d time.Duration) []byte { // событие ядра d назад
		binary.LittleEndian.PutUint64(msg[20+8:], uint64(ts.Nano()-int64(d)))
		return msg
	}
	near := func(got time.Time, d time.Duration) bool { return got.Sub(now.Add(-d)).Abs() < 20*time.Millisecond }

	const gone = 1 << 30 // такого процесса в /proc нет
	tb.m[7] = &tomb{comm: "bash", args: "bash -c x", seen: now}
	tb.handle(ago(forkMsg(7, gone), 3*time.Second))
	p, ok := s.Past(gone)
	if !ok || p.Ppid != 7 || p.Comm != "bash" || !near(p.Born, 3*time.Second) || !p.Exited.IsZero() {
		t.Fatalf("после fork: %+v", p)
	}
	tb.handle(ago(execMsg(gone), 2*time.Second))
	tb.handle(ago(exitMsg(gone, 8), time.Second))
	p, _ = s.Past(gone)
	if p.Ppid != 8 || p.Comm != "" || p.Args != "" || !near(p.Born, 3*time.Second) || !near(p.Exited, time.Second) {
		t.Fatalf("после exec и выхода: %+v", p)
	}

	// exec уже идущего процесса: имя известно, начала слежение не видело.
	tb.handle(execMsg(os.Getpid()))
	if p, ok = s.Past(os.Getpid()); !ok || p.Comm == "" || !p.Born.IsZero() {
		t.Fatalf("свой процесс: %+v", p)
	}
}

// Процесс, которого родитель забрал раньше события выхода, приходит с родителем 0 (под нагрузкой 41 из 6000): остаётся
// родитель из fork.
func TestExitWithoutParentKeepsFork(t *testing.T) {
	tb := newTombs(time.Minute, slog.New(slog.DiscardHandler))
	tb.handle(forkMsg(7, 1<<30))
	tb.handle(exitMsg(1<<30, 0))
	if x, _ := tb.lookup(1 << 30); x.ppid != 7 || x.exited.IsZero() {
		t.Fatalf("%+v", x)
	}
}
