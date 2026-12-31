package selinux

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/aiseeq/akit/v2/proc"

	"github.com/aiseeq/aguard/internal/testutil"
)

func startOf(t *testing.T, pid int) Process {
	t.Helper()
	st, err := proc.ReadStat("/proc", pid)
	if err != nil {
		t.Fatal(err)
	}
	return Process{PID: pid, Start: st.Start}
}

// Задание снято, только когда в scope нет процессов: worker получает SIGTERM, оставшееся останавливает scope.
func TestStopAsk(t *testing.T) {
	for _, tc := range []struct {
		name       string
		graceful   bool
		at         time.Duration
		stopFails  bool
		scopeStops int
		alive      bool // задание осталось
		err        string
		other      bool // под этим pid уже другое задание
	}{
		{name: "ask сам завершает codex", graceful: true},
		{name: "--fg оставляет codex", scopeStops: 1},
		{name: "scope не остановился", stopFails: true, scopeStops: 1, alive: true, err: "остались процессы"},
		{name: "worker моложе отказа", at: -time.Hour, alive: true, other: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tree := testutil.StartAskTree(t, tc.graceful)
			worker, codex := startOf(t, tree.Worker), startOf(t, tree.Codex)
			stops := 0
			scope := AskScope{Unit: "worker-io-" + strconv.Itoa(worker.PID) + ".scope", Grace: 5 * time.Second,
				Procs: func() (left []int, err error) {
					for _, p := range []Process{worker, codex} {
						if running(p.PID, p.Start) {
							left = append(left, p.PID)
						}
					}
					return left, nil
				},
				Stop: func(context.Context) error {
					stops++
					if tc.stopFails {
						return errors.New("systemctl: отказ")
					}
					err := tree.EndCodex()
					for deadline := time.Now().Add(5 * time.Second); running(codex.PID, codex.Start) && time.Now().Before(deadline); {
						time.Sleep(time.Millisecond)
					}
					return err
				}}
			err := liveFinder().StopAsk(t.Context(), scope, time.Now().Add(tc.at))
			if (err != nil) != (tc.err != "") || err != nil && !strings.Contains(err.Error(), tc.err) {
				t.Fatalf("ошибка %v, ожидалась %q", err, tc.err)
			}
			if stops != tc.scopeStops || running(codex.PID, codex.Start) != tc.alive {
				t.Errorf("остановок scope %d, codex жив: %v", stops, running(codex.PID, codex.Start))
			}
			if running(worker.PID, worker.Start) != tc.other {
				t.Errorf("worker жив: %v", !tc.other)
			}
			if tc.stopFails { // вторая попытка: worker уже вышел, дело только за scope
				tc.stopFails = false
				if err := liveFinder().StopAsk(t.Context(), scope, time.Now()); err != nil || stops != 2 || running(codex.PID, codex.Start) {
					t.Errorf("вторая попытка: %v, остановок scope %d", err, stops)
				}
			}
		})
	}
}

// worker не вышел к сроку: ждать его дальше незачем, scope останавливается вместе с ним.
func TestStopAskStubbornWorker(t *testing.T) {
	const pid = 300
	f := fakeFinder(t, ask()...)
	var sent []unix.Signal
	f.signal = func(p Process, sig unix.Signal) error {
		if p.PID != pid {
			t.Errorf("сигнал процессу %d", p.PID)
		}
		sent = append(sent, sig)
		return nil
	}
	left, stops := []int{pid, 302}, 0
	err := f.StopAsk(t.Context(), AskScope{Unit: askUnit, Grace: time.Millisecond,
		Procs: func() ([]int, error) { return left, nil },
		Stop:  func(context.Context) error { stops++; left = nil; return errors.New("Unit not loaded") }}, at(2000))
	if err != nil || stops != 1 || !slices.Equal(sent, []unix.Signal{unix.SIGTERM}) {
		t.Fatalf("ошибка %v, остановок %d, сигналы %v", err, stops, sent)
	}
}

// Процессов в scope нет — и делать нечего; список не прочитан — это не «задание снято».
func TestStopAskProcs(t *testing.T) {
	broken := errors.New("cgroup не прочитан")
	for _, want := range []error{nil, broken} {
		err := liveFinder().StopAsk(t.Context(), AskScope{Unit: askUnit, Procs: func() ([]int, error) { return nil, want },
			Stop: func(context.Context) error { t.Error("остановлен scope"); return nil }}, time.Now())
		if !errors.Is(err, want) {
			t.Errorf("ошибка %v, ожидалась %v", err, want)
		}
	}
}

// Команда сессии, внутри которой идёт worker ask, не останавливается: вместе с ней погибло бы задание.
func TestStopKeepsAskInsideCommand(t *testing.T) {
	f := fakeFinder(t, ask()...)
	f.signal = func(p Process, sig unix.Signal) error {
		if sig == unix.SIGKILL {
			t.Errorf("SIGKILL процессу %d", p.PID)
		}
		return nil
	}
	if r := f.Stop("", Process{PID: 101, Start: "1000"}); !r.Refused() || !strings.Contains(r.Err.Error(), "worker") {
		t.Fatalf("%+v", r)
	}
}

// Сигнал получает только worker этого scope: ни процесс другой программы под его pid, ни worker вне scope.
func TestStopAskSignalsOnlyItsWorker(t *testing.T) {
	procs := ask()
	for i := range procs {
		if procs[i].pid == 300 {
			procs[i].comm = "bash"
		}
	}
	for name, tc := range map[string]struct {
		procs []fakeProc
		scope []int
	}{
		"pid занят другой программой": {procs, []int{300, 302}},
		"worker не в этом scope":      {ask(), []int{302}},
	} {
		f, stops := fakeFinder(t, tc.procs...), 0
		f.signal = func(p Process, sig unix.Signal) error {
			t.Errorf("%s: %v процессу %d", name, sig, p.PID)
			return nil
		}
		err := f.StopAsk(t.Context(), AskScope{Unit: askUnit, Grace: time.Millisecond, Procs: func() ([]int, error) { return tc.scope, nil },
			Stop: func(context.Context) error { stops++; tc.scope = nil; return nil }}, at(2000))
		if err != nil || stops != 1 {
			t.Errorf("%s: ошибка %v, остановок scope %d", name, err, stops)
		}
	}
}

// Срок попытки вышел, пока worker заканчивает: это сбой, а не снятое задание.
func TestStopAskCancelled(t *testing.T) {
	f := fakeFinder(t, ask()...)
	f.signal = func(Process, unix.Signal) error { return nil }
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	err := f.StopAsk(ctx, AskScope{Unit: askUnit, Grace: time.Minute, Procs: func() ([]int, error) { return []int{300}, nil },
		Stop: func(context.Context) error { t.Error("остановлен scope"); return nil }}, at(2000))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("ошибка %v", err)
	}
}
