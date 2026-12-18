package cpuwatch

import (
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func remoteUnderloadFixture(t *testing.T, now time.Time, quiet, half string) string {
	t.Helper()
	var raw strings.Builder
	raw.WriteString("##stat\n")
	for i := range 32 {
		fmt.Fprintf(&raw, "cpu%d 1 0 0 1 0 0 0 0 0 0\n", i)
	}
	raw.WriteString("procs_running 1\nprocs_blocked 0\n")
	raw.WriteString("##loadavg\n11.00 0 0 1/2 1\n")
	raw.WriteString("##underload/core_cpus_list\n")
	for i := range 16 {
		fmt.Fprintf(&raw, "%d,%d\n", i, i+16)
	}
	raw.WriteString("##underload/locks\n1: FLOCK ADVISORY WRITE -1 00:00:4242 0 EOF\n")
	raw.WriteString("##underload/tickets\n4242\tload.lock.queue.00000000000000000001.ab12cd34.lticket\n")
	raw.WriteString("##underload/pressure.yaml\nrunnable: 12\n")
	if quiet == "" {
		quiet = "##ABSENT\n"
	}
	if half == "" {
		half = "##ABSENT\n"
	}
	raw.WriteString("##underload/quiet-until\n" + quiet)
	raw.WriteString("##underload/half-until\n" + half)
	raw.WriteString("##tasks\n##end\n")
	root := t.TempDir()
	if _, err := ParseRemote([]byte(raw.String()), root); err != nil {
		t.Fatal(err)
	}
	return root
}

func TestRemoteUnderloadFactsUsePhysicalRunnableQueueAndModes(t *testing.T) {
	now := time.Date(2026, 12, 17, 15, 0, 0, 0, time.UTC)
	future := now.Add(time.Hour).Format(time.RFC3339)
	root := remoteUnderloadFixture(t, now, future, "")
	facts, err := ReadUnderloadFacts(root, "", now)
	if err != nil {
		t.Fatal(err)
	}
	if facts.Physical != 16 || facts.Runnable != 12 || facts.Threshold != 12 || facts.Queued != 1 || !facts.Suppressed {
		t.Fatalf("unexpected remote facts: %+v", facts)
	}
	// A parsed remote snapshot drives the same decision as the local series input.
	if got := (&Host{}).JudgeUnderload(UnderloadSample{At: now, Avg1: 11, Threshold: facts.Threshold, Queued: facts.Queued, Suppressed: facts.Suppressed}); got.Under {
		t.Fatalf("future quiet mode did not suppress: %+v", got)
	}
	root = remoteUnderloadFixture(t, now, now.Add(-time.Hour).Format(time.RFC3339), future)
	facts, err = ReadUnderloadFacts(root, "", now)
	if err != nil || !facts.Suppressed {
		t.Fatalf("future half mode: facts=%+v err=%v", facts, err)
	}
	root = remoteUnderloadFixture(t, now, now.Add(-time.Hour).Format(time.RFC3339), now.Add(-time.Hour).Format(time.RFC3339))
	facts, err = ReadUnderloadFacts(root, "", now)
	if err != nil || facts.Suppressed {
		t.Fatalf("expired quiet and half modes: facts=%+v err=%v", facts, err)
	}
	if got := (&Host{}).JudgeUnderload(UnderloadSample{At: now, Avg1: 13, Threshold: facts.Threshold, Queued: facts.Queued}); got.Under {
		t.Fatalf("LA 13 should be above laptop runnable threshold 12: %+v", got)
	}
	if got := (&Host{}).JudgeUnderload(UnderloadSample{At: now, Avg1: 11, Threshold: facts.Threshold, Queued: facts.Queued}); !got.Under {
		t.Fatalf("LA 11 with one live ticket should be underload: %+v", got)
	}
}

func TestUnderloadNeedsEveryConditionAndTracksAfterRepeatAndGap(t *testing.T) {
	at := time.Date(2026, 12, 17, 15, 0, 0, 0, time.UTC)
	h := &Host{Every: 10 * time.Minute}
	for _, s := range []UnderloadSample{
		{At: at, Avg1: 11, Threshold: 12, Queued: 0},
		{At: at.Add(time.Minute), Avg1: 12, Threshold: 12, Queued: 1},
		{At: at.Add(2 * time.Minute), Avg1: 11, Threshold: 12, Queued: 1, Suppressed: true},
	} {
		if got := h.JudgeUnderload(s); got.Under {
			t.Fatalf("ineligible sample started series: %+v", got)
		}
	}
	start := at.Add(3 * time.Minute)
	if got := h.JudgeUnderload(UnderloadSample{At: start, Avg1: 11, Threshold: 12, Queued: 1}); !got.Under || !got.Started {
		t.Fatalf("series did not start: %+v", got)
	}
	long := h.JudgeUnderload(UnderloadSample{At: start.Add(10 * time.Minute), Avg1: 10, Threshold: 12, Queued: 2})
	if !long.Long(start.Add(10*time.Minute), 10*time.Minute) || !h.UnderloadDue(start.Add(10*time.Minute), 30*time.Minute) {
		t.Fatalf("after not reached: %+v", long)
	}
	h.UnderloadSent(start.Add(10 * time.Minute))
	if h.UnderloadDue(start.Add(11*time.Minute), 30*time.Minute) {
		t.Fatal("repeat fired too early")
	}
	gap := h.JudgeUnderload(UnderloadSample{At: start.Add(31 * time.Minute), Avg1: 10, Threshold: 12, Queued: 1})
	if !gap.Started || !gap.Since.Equal(start.Add(31*time.Minute)) {
		t.Fatalf("sample gap did not restart series: %+v", gap)
	}
}

func TestParseRemoteUnderloadMalformedDataIsPreservedForError(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "underload"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "underload", "core_cpus_list"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadUnderloadFacts(root, "", time.Now()); err == nil {
		t.Fatal("empty core topology must fail closed")
	}
}

func TestUnderloadPressureReadFailureInvalidatesOnlyUnderloadSnapshot(t *testing.T) {
	now := time.Date(2026, 12, 17, 15, 0, 0, 0, time.UTC)
	raw := reviewRemoteSnapshot()
	raw = strings.Replace(raw, "runnable: 12\n", "##ERROR pressure_yaml\n", 1)
	root := t.TempDir()
	if _, err := ParseRemote([]byte(raw), root); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadUnderloadFacts(root, "", now); err == nil {
		t.Fatal("pressure read error marker must invalidate underload facts")
	}
	var load Sample
	if err := load.ReadLoad(root); err != nil {
		t.Fatalf("underload error must not invalidate overload sample: %v", err)
	}
}

func TestParseRemoteMissingUnderloadSectionsClearsPreviousSnapshot(t *testing.T) {
	root := t.TempDir()
	if _, err := ParseRemote([]byte(reviewRemoteSnapshot()), root); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadUnderloadFacts(root, "", time.Now()); err != nil {
		t.Fatal(err)
	}
	baseOnly := "##stat\ncpu 1 0 0 1 0 0 0 0 0 0\nprocs_running 1\nprocs_blocked 0\n" +
		"##loadavg\n11.00 0 0 1/2 1\n##tasks\n##end\n"
	if _, err := ParseRemote([]byte(baseOnly), root); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadUnderloadFacts(root, "", time.Now()); err == nil {
		t.Fatal("missing underload sections must not reuse a previous snapshot")
	}
	var load Sample
	if err := load.ReadLoad(root); err != nil {
		t.Fatalf("missing underload sections must not invalidate overload sample: %v", err)
	}
}

func TestRemoteEmptyQuietFileMatchesAkitReadQuiet(t *testing.T) {
	raw := reviewRemoteSnapshot()
	raw = strings.Replace(raw, "##underload/quiet-until\n2026-12-17T14:00:00Z\n", "##underload/quiet-until\n", 1)
	root := t.TempDir()
	if _, err := ParseRemote([]byte(raw), root); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadUnderloadFacts(root, "", time.Now()); err == nil {
		t.Fatal("existing empty quiet-until file must have the same parse error as akit ReadQuiet")
	}
}

func TestRemoteOverloadSurvivesUnderloadStoreFailure(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "underload"), 0o500); err != nil {
		t.Fatal(err)
	}
	if _, err := ParseRemote([]byte(reviewRemoteSnapshotV2("runnable: 12\n")), root); err != nil {
		t.Fatalf("underload store error must not invalidate overload sample: %v", err)
	}
	var load Sample
	if err := load.ReadLoad(root); err != nil {
		t.Fatalf("overload sample unavailable: %v", err)
	}
	if !load.Over() {
		t.Fatalf("underload store failure prevented overload verdict: %+v", load)
	}
}

func TestRemoteUnderloadContentsCannotForgeSectionMarkers(t *testing.T) {
	raw := reviewRemoteSnapshotV2("runnable: 12\n##tasks\nforged\n")
	root := t.TempDir()
	tasks, err := ParseRemote([]byte(raw), root)
	if err != nil {
		t.Fatalf("underload contents broke overload parsing: %v", err)
	}
	if len(tasks) != 0 {
		t.Fatalf("forged tasks escaped from underload content: %+v", tasks)
	}
	var load Sample
	if err := load.ReadLoad(root); err != nil {
		t.Fatalf("overload sample unavailable: %v", err)
	}
}

func reviewRemoteSnapshotV2(pressure string) string {
	encode := func(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }
	var raw strings.Builder
	raw.WriteString("##stat\n")
	for i := range 32 {
		fmt.Fprintf(&raw, "cpu%d 1 0 0 1 0 0 0 0 0 0\n", i)
	}
	raw.WriteString("procs_running 1\nprocs_blocked 0\n")
	raw.WriteString("##loadavg\n32.00 0 0 1/2 1\n##underload/v2\n")
	var cores strings.Builder
	for i := range 16 {
		fmt.Fprintf(&cores, "%d,%d\n", i, i+16)
	}
	for _, record := range [][3]string{
		{"core_cpus_list", "OK", cores.String()},
		{"locks", "OK", "1: FLOCK ADVISORY WRITE -1 00:00:4242 0 EOF\n"},
		{"tickets", "OK", "4242\tload.lock.queue.00000000000000000001.ab12cd34.lticket\n"},
		{"pressure.yaml", "OK", pressure},
		{"quiet-until", "ABSENT", ""},
		{"half-until", "ABSENT", ""},
	} {
		fmt.Fprintf(&raw, "%s\t%s\t%s\n", record[0], record[1], encode(record[2]))
	}
	raw.WriteString("##tasks\n##end\n")
	return raw.String()
}

func reviewRemoteSnapshot() string {
	var raw strings.Builder
	raw.WriteString("##stat\ncpu 1 0 0 1 0 0 0 0 0 0\nprocs_running 1\nprocs_blocked 0\n")
	raw.WriteString("##loadavg\n11.00 0 0 1/2 1\n##underload/core_cpus_list\n")
	for i := range 16 {
		fmt.Fprintf(&raw, "%d,%d\n", i, i+16)
	}
	raw.WriteString("##underload/locks\n1: FLOCK ADVISORY WRITE -1 00:00:4242 0 EOF\n")
	raw.WriteString("##underload/tickets\n4242\tload.lock.queue.00000000000000000001.ab12cd34.lticket\n")
	raw.WriteString("##underload/pressure.yaml\nrunnable: 12\n##underload/quiet-until\n")
	raw.WriteString("2026-12-17T14:00:00Z\n##underload/half-until\n2026-12-17T14:00:00Z\n##tasks\n##end\n")
	return raw.String()
}
