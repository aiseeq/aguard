package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/restart"
)

func TestPauseNoticeClaimIsOncePerConversationAndVersion(t *testing.T) {
	home := t.TempDir()
	start := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	if due, drain, _, err := pauseDue(home, "master", "sid-a", "2.1.330", "2.1.341", start); err != nil || due || drain {
		t.Fatalf("first observation: due=%v drain=%v err=%v", due, drain, err)
	}
	if due, drain, _, err := pauseDue(home, "master", "sid-a", "2.1.330", "2.1.341", start.Add(restartPauseThreshold-time.Nanosecond)); err != nil || due || drain {
		t.Fatalf("before threshold: due=%v drain=%v err=%v", due, drain, err)
	}
	if due, drain, _, err := pauseDue(home, "master", "sid-a", "2.1.330", "2.1.341", start.Add(restartPauseThreshold)); err != nil || !due || drain {
		t.Fatalf("threshold: due=%v drain=%v err=%v", due, drain, err)
	}
	sentAt := start.Add(restartPauseThreshold)
	if claimed, err := claimPauseSent(home, "sid-a", "2.1.341", sentAt); err != nil || !claimed {
		t.Fatalf("first claim=%v err=%v", claimed, err)
	}
	if claimed, err := claimPauseSent(home, "sid-a", "2.1.341", sentAt.Add(time.Minute)); err != nil || claimed {
		t.Fatalf("duplicate claim=%v err=%v", claimed, err)
	}
	if due, drain, gotAt, err := pauseDue(home, "master", "sid-a", "2.1.330", "2.1.341", sentAt.Add(time.Hour)); err != nil || due || !drain || !gotAt.Equal(sentAt) {
		t.Fatalf("sent marker: due=%v drain=%v at=%v err=%v", due, drain, gotAt, err)
	}
	if due, drain, _, err := pauseDue(home, "master", "sid-b", "2.1.330", "2.1.341", sentAt.Add(time.Hour)); err != nil || !due || drain {
		t.Fatalf("new sid must not inherit old marker: due=%v drain=%v err=%v", due, drain, err)
	}
	if due, drain, _, err := pauseDue(home, "master", "sid-a", "2.1.330", "2.1.342", sentAt.Add(time.Hour)); err != nil || due || drain {
		t.Fatalf("new version first observation: due=%v drain=%v err=%v", due, drain, err)
	}
}

func TestPauseModesPreserveOldRestartAndRespectLogRestartMode(t *testing.T) {
	plan := planPauseRequest(modeOff, modeAct, true, false)
	if plan.notify || plan.drain || plan.dryLog {
		t.Fatalf("off plan = %+v", plan)
	}
	plan = planPauseRequest(modeLog, modeAct, true, false)
	if plan.notify || !plan.dryLog || !plan.drain {
		t.Fatalf("log plan = %+v", plan)
	}
	plan = planPauseRequest(modeAct, modeLog, true, false)
	if plan.notify || plan.dryLog || plan.drain {
		t.Fatalf("act with restart log plan = %+v", plan)
	}
	plan = planPauseRequest(modeAct, modeAct, true, false)
	if !plan.notify || plan.dryLog {
		t.Fatalf("act plan = %+v", plan)
	}
}

func TestPauseInputFreshnessBoundary(t *testing.T) {
	if pauseInputSafe(119 * time.Second) {
		t.Fatal("119 seconds must still protect recent typing")
	}
	if !pauseInputSafe(2 * time.Minute) {
		t.Fatal("2 minutes is the safe boundary")
	}
}

// Пробный режим спрашивается каждый такт: одинаковая строка в журнал — один раз, изменившаяся — снова.
func TestPauseLogPlanWritesChangedLineOnce(t *testing.T) {
	var state watchTickState
	state.cfg.Restart.Journal = filepath.Join(t.TempDir(), "restart.log")
	l := launcher{name: "writer-master"}
	for _, safe := range []bool{false, false, true, true} {
		state.last.pause = l.logPausePlan(state, 1, pauseRequestPlan{dryLog: true}, restart.Answer{PauseDelivered: safe}, nil)
	}
	b, err := os.ReadFile(state.cfg.Restart.Journal)
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(b), "\n"); n != 2 {
		t.Fatalf("%d строк вместо 2:\n%s", n, b)
	}
}
