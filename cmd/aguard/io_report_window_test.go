package main

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/iowatch"
)

func TestIOReportWindowCountersAndJSONContract(t *testing.T) {
	a, out := testIOApp(t)
	a.sudoJournalSource = func(context.Context, string, string, ...string) ([]journalRecord, error) {
		return nil, nil
	}
	base := time.Now().Round(0).Truncate(time.Second)
	outsideStart, outsideEnd := base.Add(-5*time.Hour), base.Add(-4*time.Hour)
	insideStart, insideEnd := base.Add(-2*time.Hour), base.Add(-time.Hour)
	cases := []iowatch.Case{
		{Start: base.Add(-6 * time.Hour), DurMS: 3000, Culprits: &iowatch.Culprit{Main: "session-c101.scope"}},
		{Start: insideStart, DurMS: 3000, Culprits: &iowatch.Culprit{Main: "session-c104.scope"}},
		{Start: base.Add(-90 * time.Minute), DurMS: 3000, Culprits: &iowatch.Culprit{Main: "session-c102.scope"}},
		{Start: insideEnd, DurMS: 3000, Culprits: &iowatch.Culprit{Main: "session-c103.scope"}},
		{Start: base.Add(-30 * time.Minute), DurMS: 3000, Culprits: &iowatch.Culprit{Main: "session-c105.scope"}},
	}
	path := filepath.Join(t.TempDir(), "cases.jsonl")
	if err := iowatch.SaveCases(path, cases); err != nil {
		t.Fatal(err)
	}

	if err := a.ioReport(context.Background(), path, false, outsideStart, outsideEnd, 0, "", false); err != nil {
		t.Fatal(err)
	}
	if got := out.String(); !strings.Contains(got, "root session-c*: сопоставлено 0 из 0 случаев") {
		t.Fatalf("пустое окно не обнулило счётчики:\n%s", got)
	}

	out.Reset()
	if err := a.ioReport(context.Background(), path, false, insideStart, insideEnd, 0, "", true); err != nil {
		t.Fatal(err)
	}
	var report map[string]json.RawMessage
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatalf("разобрать JSON отчёта: %v\n%s", err, out.String())
	}
	for _, key := range []string{"total", "coverage", "buckets", "cases", "main", "since", "until", "device_stalls", "idle_ms", "culprits"} {
		if _, ok := report[key]; !ok {
			t.Errorf("в JSON нет прежнего поля %q", key)
		}
	}
	preserved, err := json.Marshal(iowatch.Summary{BtrfsLongCommits: 3, BtrfsLongestCommitMS: 1700})
	if err != nil {
		t.Fatal(err)
	}
	var btrfs map[string]json.RawMessage
	if err := json.Unmarshal(preserved, &btrfs); err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]int{"btrfs_long_commits": 3, "btrfs_longest_commit_ms": 1700} {
		var got int
		if err := json.Unmarshal(btrfs[key], &got); err != nil || got != want {
			t.Errorf("%s = %d, err %v; want %d", key, got, err, want)
		}
	}
	for _, key := range []string{"journal_lag_events", "journal_lag_coverage", "journal_lag_negative", "journal_lag_restarts", "journal_lag_gaps", "gui", "gui_slices"} {
		if _, ok := report[key]; ok {
			t.Errorf("поле %q осталось в JSON", key)
		}
	}
	var total int
	if err := json.Unmarshal(report["total"], &total); err != nil || total != 2 {
		t.Errorf("total = %d, err %v; want 2", total, err)
	}
	var found []iowatch.Case
	if err := json.Unmarshal(report["cases"], &found); err != nil || len(found) != 2 {
		t.Errorf("cases len = %d, err %v; want 2", len(found), err)
	}
	var main []iowatch.RankedCases
	if err := json.Unmarshal(report["main"], &main); err != nil || len(main) != 2 {
		t.Errorf("main len = %d, err %v; want 2", len(main), err)
	}

}
