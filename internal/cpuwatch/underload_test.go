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

func replaceSection(raw, name, status, data string) string {
	before, rest, ok := strings.Cut(raw, "\n"+name+"\t")
	if !ok {
		panic("missing fixture section " + name)
	}
	_, after, _ := strings.Cut(rest, "\n")
	return before + "\n" + name + "\t" + status + "\t" + base64.StdEncoding.EncodeToString([]byte(data)) + "\n" + after
}

func TestRemoteUnderloadFactsUsePhysicalRunnableQueueAndModes(t *testing.T) {
	now := time.Date(2026, 12, 17, 15, 0, 0, 0, time.UTC)
	future := now.Add(time.Hour).Format(time.RFC3339)
	past := now.Add(-time.Hour).Format(time.RFC3339)
	for _, tc := range []struct {
		quiet, half string
		suppressed  bool
	}{
		{future, "", true}, {past, future, true}, {past, past, false},
	} {
		raw := strings.Replace(reviewRemoteSnapshotV2("runnable: 12\n"), "32.00", "11.00", 1)
		raw = replaceSection(raw, "quiet-until", "OK", tc.quiet)
		if tc.half != "" {
			raw = replaceSection(raw, "half-until", "OK", tc.half)
		}
		pc, err := ParseRemote([]byte(raw), now)
		if err != nil || pc.UnderloadErr != nil {
			t.Fatalf("snapshot: %+v %v", pc, err)
		}
		u := pc.Underload
		if u.Physical != 16 || u.Runnable != 12 || u.Threshold != 12 || u.Queued != 1 || u.Suppressed != tc.suppressed {
			t.Fatalf("unexpected remote facts: %+v", u)
		}
		if got := (&Host{}).JudgeUnderload(u); got.Under == tc.suppressed {
			t.Fatalf("LA 11 with one live ticket: %+v", got)
		}
		u.Avg1 = 13
		if (&Host{}).JudgeUnderload(u).Under {
			t.Fatal("LA 13 should be above laptop runnable threshold 12")
		}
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

func TestRemoteUnderloadErrorsPreserveOver(t *testing.T) {
	raw := reviewRemoteSnapshotV2("runnable: 12\n")
	base, _, _ := strings.Cut(raw, "##underload/v2\n")
	for name, bad := range map[string]string{
		"empty topology":        replaceSection(raw, "core_cpus_list", "OK", ""),
		"pressure read failure": replaceSection(raw, "pressure.yaml", "ERROR", ""),
		"empty quiet":           replaceSection(raw, "quiet-until", "OK", ""),
		"empty half":            replaceSection(raw, "half-until", "OK", ""),
		"missing sections":      base + "##tasks\n##end\n",
		"missing locks":         replaceSection(raw, "locks", "ABSENT", ""),
		"bad locks":             replaceSection(raw, "locks", "OK", "1: FLOCK ADVISORY WRITE -1 00:00:bad 0 EOF\n"),
		"bad tickets":           replaceSection(raw, "tickets", "OK", "bad row\n"),
		"invalid base64":        strings.Replace(raw, "tickets\tOK\t", "tickets\tOK\t!", 1),
		"duplicate":             strings.Replace(raw, "##tasks\n", "half-until\tABSENT\t\n##tasks\n", 1),
		"unexpected marker":     strings.Replace(raw, "tickets\tOK", "##tasks\ntickets\tOK", 1),
	} {
		t.Run(name, func(t *testing.T) {
			prev, err := ParseRemote([]byte(raw), time.Now())
			if err != nil || prev.UnderloadErr != nil {
				t.Fatalf("valid sample: %+v %v", prev, err)
			}
			s, err := ParseRemote([]byte(bad), time.Now())
			if err != nil || !s.Over() || s.UnderloadErr == nil || s.Underload != (UnderloadSample{}) {
				t.Fatalf("want Over and no stale facts, got %+v err=%v", s, err)
			}
		})
	}
}

func TestRemoteOverloadSurvivesUnderloadStoreFailure(t *testing.T) {
	root := t.TempDir()
	t.Setenv("TMPDIR", filepath.Join(root, "missing"))
	s, err := ParseRemote([]byte(reviewRemoteSnapshotV2("runnable: 12\n")), time.Now())
	if err != nil || !s.Over() || s.UnderloadErr == nil {
		t.Fatalf("unavailable akit scratch directory: %+v err=%v", s, err)
	}
}

func TestRemoteUnderloadContentsCannotForgeSectionMarkers(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	raw := reviewRemoteSnapshotV2("runnable: 12\n##tasks\nforged\n")
	s, err := ParseRemote([]byte(raw), time.Now())
	if err != nil || len(s.Tasks) != 0 || !s.Over() || s.UnderloadErr == nil {
		t.Fatalf("malformed YAML broke overload or forged tasks: %+v err=%v", s, err)
	}
	if files, err := os.ReadDir(dir); err != nil || len(files) != 0 {
		t.Fatalf("left temporary akit files: %v err=%v", files, err)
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
