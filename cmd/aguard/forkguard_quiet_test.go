package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/config"
	"github.com/aiseeq/aguard/internal/forkguard"
)

// В тишину письмо forkguard (своё и о событии PC, и о пропуске решений PC) ждёт её конца и приходит один раз — и
// через перезапуск демона; вызывающий отказа не видит.
func TestForkguardLetterWaitsForQuietEnd(t *testing.T) {
	for _, restart := range []bool{false, true} {
		a := quietTestApp(t)
		received := liveNamed(t, a, "lead")["lead"]
		a.forkguardAlive = a.reg.Alive
		writeQuietState(t, a, time.Now().Add(time.Hour))
		cfg := &config.ForkguardConfig{Mode: "act", Lead: "lead"}
		d := forkguard.Decision{Unit: forkguard.Unit{Name: "worker-x-command.scope"}, Reason: "hard threshold"}
		a.forkguardLetter(d, "своя лавина", "lead")
		if err := a.forkguardHandlePCEvent(cfg, forkguardEvent{Decision: forkguard.Decision{
			Unit: forkguard.Unit{Name: "worker-proj.0123456789abcdef.scope"}, Reason: "лавина PC"}}, false); err != nil {
			t.Fatalf("событие PC: %v", err)
		}
		if err := a.forkguardSendPCGap(cfg, 3, 7); err != nil {
			t.Fatalf("пропуск PC: %v", err)
		}
		a.forkguardHold(forkguardStopped, "gone", "письмо ушедшему")
		a.forkguardFlushHeld("lead")
		select {
		case msg := <-received:
			t.Fatalf("письмо сквозь тишину: %s", msg)
		default:
		}
		if restart {
			next := quietTestApp(t)
			next.home, next.stateDir, next.forkguardAlive = a.home, a.stateDir, a.forkguardAlive
			next.forkguardLoadHeld()
			a = next
		}
		if err := os.Remove(a.quietPath()); err != nil {
			t.Fatal(err)
		}
		var got strings.Builder
		for range 2 {
			a.forkguardFlushHeld("lead")
		}
		for range 4 {
			select {
			case msg := <-received:
				got.WriteString(msg + "\n")
			case <-time.After(5 * time.Second):
				t.Fatalf("перезапуск=%t: дошло только: %s", restart, got.String())
			}
		}
		for _, want := range []string{"своя лавина", "лавина PC", "Потеряны решения PC с 3 по 7", "письмо ушедшему Хозяину gone не доставлено"} {
			if strings.Count(got.String(), want) != 1 {
				t.Errorf("перезапуск=%t: %q не ровно раз: %s", restart, want, got.String())
			}
		}
		a.forkguardLoadHeld()
		if n := len(a.forkguardHeldQueue().letters); n != 0 {
			t.Errorf("перезапуск=%t: в файле осталось %d писем", restart, n)
		}
	}
}

// Тишина не держит само снятие: лавина останавливается сразу, а письмо о ней приходит хозяину после тишины.
func TestForkguardStopsAvalancheInQuietAndTellsAfter(t *testing.T) {
	stopped := make(chan string, 4)
	run, cfg, ctx, cancel := forkguardRunFixture(t, "act", "worker-job-42.service", []int64{100, 2243, 4096}, []int64{0, 0, 1},
		func(_ context.Context, name string, args ...string) error {
			stopped <- name + " " + strings.Join(args, " ")
			return nil
		})
	defer cancel()
	a := quietTestApp(t)
	a.cgroupDir, a.uid, a.forkguardExec, a.forkguardNow, a.forkguardSampled = run.cgroupDir, run.uid, run.forkguardExec, run.forkguardNow, run.forkguardSampled
	a.workerJobsDir = t.TempDir()
	if err := os.MkdirAll(filepath.Join(a.workerJobsDir, "42"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(a.workerJobsDir, "42", "job.json"), []byte(`{"id":"42","master":"master"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	received := liveNamed(t, a, "master")["master"]
	a.forkguardAlive = a.reg.Alive
	writeQuietState(t, a, time.Now().Add(time.Hour))
	if err := a.forkguardRun(ctx, &cfg); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-stopped:
		if got != "worker stop 42 --other-master" {
			t.Fatalf("снятие: %q", got)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("в тишину лавина не остановлена")
	}
	held := a.forkguardHeldQueue()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		held.mu.Lock()
		n := len(held.letters)
		held.mu.Unlock()
		if n == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("отложено писем: %d", n)
		}
	}
	a.forkguardFlushHeld("lead")
	select {
	case msg := <-received:
		t.Fatalf("письмо сквозь тишину: %s", msg)
	default:
	}
	if err := os.Remove(a.quietPath()); err != nil {
		t.Fatal(err)
	}
	a.forkguardFlushHeld("lead")
	select {
	case msg := <-received:
		if !strings.Contains(msg, "действие выполнено") || !strings.Contains(msg, "worker-job-42.service") {
			t.Fatalf("письмо: %s", msg)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("письмо не дошло после тишины")
	}
}
