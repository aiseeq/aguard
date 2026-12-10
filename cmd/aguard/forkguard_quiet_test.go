package main

import (
	"os"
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
		a.forkguardHold("gone", "письмо ушедшему")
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
