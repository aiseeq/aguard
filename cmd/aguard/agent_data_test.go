package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aiseeq/aguard/internal/agentdata"
)

func TestAgentDataSummaryAppendsForRepeatedWindow(t *testing.T) {
	a := &app{stateDir: t.TempDir()}
	first := agentdata.Report{Items: []agentdata.Item{{Path: "/first", Term: "month", Reason: "old"}}}
	second := agentdata.Report{Items: []agentdata.Item{{Path: "/second", Term: "ticket", Reason: "closed"}}}
	if err := a.writeAgentDataSummary("2026-12-08", agentdata.ModeAct, first); err != nil {
		t.Fatal(err)
	}
	if err := a.writeAgentDataSummary("2026-12-08", agentdata.ModeAct, second); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(a.dir("agent-data"), "2026-12-08.txt"))
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/first", "/second"} {
		if !strings.Contains(string(b), path) {
			t.Errorf("summary lost %s: %s", path, b)
		}
	}
}
