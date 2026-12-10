package main

import (
	"testing"
	"time"
)

func TestPauseDueRemembersSendAndRepeatsOnlyAfterThreshold(t *testing.T) {
	home := t.TempDir()
	start := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	if due, drain, err := pauseDue(home, "master", "2.1.330", "2.1.341", start); err != nil || due || drain {
		t.Fatalf("first observation: due=%v drain=%v err=%v", due, drain, err)
	}
	if due, drain, err := pauseDue(home, "master", "2.1.330", "2.1.341", start.Add(time.Hour-time.Nanosecond)); err != nil || due || drain {
		t.Fatalf("before threshold: due=%v drain=%v err=%v", due, drain, err)
	}
	if due, drain, err := pauseDue(home, "master", "2.1.330", "2.1.341", start.Add(time.Hour)); err != nil || !due || drain {
		t.Fatalf("threshold: due=%v drain=%v err=%v", due, drain, err)
	}
	if err := markPauseSent(home, "master", "2.1.341", start.Add(restartPauseThreshold)); err != nil {
		t.Fatal(err)
	}
	if due, drain, err := pauseDue(home, "master", "2.1.330", "2.1.341", start.Add(2*restartPauseThreshold-time.Second)); err != nil || due || !drain {
		t.Fatalf("just after send: due=%v drain=%v err=%v", due, drain, err)
	}
	if due, drain, err := pauseDue(home, "master", "2.1.330", "2.1.341", start.Add(2*restartPauseThreshold)); err != nil || !due || !drain {
		t.Fatalf("repeat threshold: due=%v drain=%v err=%v", due, drain, err)
	}
}

func TestPauseLogPlansNoNoticeAndNoRestart(t *testing.T) {
	plan := planPauseRequest(modeLog, true, false)
	if plan.notify || !plan.dryLog || !plan.suppressRestart {
		t.Fatalf("log plan = %+v", plan)
	}
	plan = planPauseRequest(modeAct, true, false)
	if !plan.notify || plan.dryLog || plan.suppressRestart {
		t.Fatalf("act plan = %+v", plan)
	}
}
