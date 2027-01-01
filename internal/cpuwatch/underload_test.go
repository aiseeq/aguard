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

func TestRemoteUnderloadFactsUseThresholdQueueAndModes(t *testing.T) {
	now := time.Date(2026, 12, 17, 15, 0, 0, 0, time.UTC)
	future := now.Add(time.Hour).Format(time.RFC3339)
	past := now.Add(-time.Hour).Format(time.RFC3339)
	for _, tc := range []struct {
		quiet, half string
		suppressed  bool
	}{
		{future, "", true}, {past, future, true}, {past, past, false},
	} {
		raw := strings.Replace(reviewRemoteSnapshotV2(), "49.00", "11.00", 1)
		raw = replaceSection(raw, "quiet-until", "OK", tc.quiet)
		if tc.half != "" {
			raw = replaceSection(raw, "half-until", "OK", tc.half)
		}
		pc, err := ParseRemote([]byte(raw), now)
		if err != nil || pc.UnderloadErr != nil {
			t.Fatalf("snapshot: %+v %v", pc, err)
		}
		u := pc.Underload
		if u.Queued != 1 || u.Suppressed != tc.suppressed {
			t.Fatalf("unexpected remote facts: %+v", u)
		}
		if got := (&Host{}).JudgeUnderload(u, 12); got.Under == tc.suppressed {
			t.Fatalf("LA 11 with one live ticket: %+v", got)
		}
		u.Avg1 = 11.99
		if (&Host{}).JudgeUnderload(u, 12).Under == tc.suppressed {
			t.Fatal("LA 11.99 is below the threshold of 12")
		}
		u.Avg1 = 12
		if (&Host{}).JudgeUnderload(u, 12).Under {
			t.Fatal("LA 12 equals the threshold of 12")
		}
	}
}

func TestUnderloadNeedsEveryConditionAndTracksAfterRepeatAndGap(t *testing.T) {
	at := time.Date(2026, 12, 17, 15, 0, 0, 0, time.UTC)
	h := &Host{Every: 10 * time.Minute}
	for _, s := range []UnderloadSample{
		{At: at, Avg1: 11, Queued: 0},
		{At: at.Add(time.Minute), Avg1: 12, Queued: 1},
		{At: at.Add(2 * time.Minute), Avg1: 11, Queued: 1, Suppressed: true},
	} {
		if got := h.JudgeUnderload(s, 12); got.Under {
			t.Fatalf("ineligible sample started series: %+v", got)
		}
	}
	start := at.Add(3 * time.Minute)
	if got := h.JudgeUnderload(UnderloadSample{At: start, Avg1: 11, Queued: 1}, 12); !got.Under || !got.Started {
		t.Fatalf("series did not start: %+v", got)
	}
	long := h.JudgeUnderload(UnderloadSample{At: start.Add(10 * time.Minute), Avg1: 10, Queued: 2}, 12)
	if !long.OwnLong(start.Add(10*time.Minute), 10*time.Minute) || !h.UnderloadDue(start.Add(10*time.Minute), 30*time.Minute) {
		t.Fatalf("after not reached: %+v", long)
	}
	h.UnderloadSent(start.Add(10 * time.Minute))
	if h.UnderloadDue(start.Add(11*time.Minute), 30*time.Minute) {
		t.Fatal("repeat fired too early")
	}
	gap := h.JudgeUnderload(UnderloadSample{At: start.Add(31 * time.Minute), Avg1: 10, Queued: 1}, 12)
	if !gap.Started || !gap.Since.Equal(start.Add(31*time.Minute)) {
		t.Fatalf("sample gap did not restart series: %+v", gap)
	}
}

func TestRemoteUnderloadErrorsPreserveOver(t *testing.T) {
	raw := reviewRemoteSnapshotV2()
	base, _, _ := strings.Cut(raw, "##underload/v3\n")
	for name, bad := range map[string]string{
		"quiet read failure": replaceSection(raw, "quiet-until", "ERROR", ""),
		"empty quiet":        replaceSection(raw, "quiet-until", "OK", ""),
		"empty half":         replaceSection(raw, "half-until", "OK", ""),
		"missing sections":   base + "##tasks\n##end\n",
		"missing queue":      replaceSection(raw, "queue", "ABSENT", ""),
		"bad queue":          replaceSection(raw, "queue", "OK", "bad json"),
		"sent without now":   replaceSection(raw, "queue", "OK", `{"waits":[{"kind":"ticket","alive":true,"scope":"worker pc tree=/x","queued":"2026-12-28T15:00:00Z"}]}`),
		"missing waits":      replaceSection(raw, "queue", "OK", `{}`),
		"invalid base64":     strings.Replace(raw, "queue\tOK\t", "queue\tOK\t!", 1),
		"duplicate":          strings.Replace(raw, "##tasks\n", "half-until\tABSENT\t\n##tasks\n", 1),
		"unexpected marker":  strings.Replace(raw, "queue\tOK", "##tasks\nqueue\tOK", 1),
	} {
		t.Run(name, func(t *testing.T) {
			prev, err := ParseRemote([]byte(raw), time.Now())
			if err != nil || prev.UnderloadErr != nil {
				t.Fatalf("valid sample: %+v %v", prev, err)
			}
			prev.OverloadRatio = DefaultOverloadRatio
			s, err := ParseRemote([]byte(bad), time.Now())
			if err == nil {
				s.OverloadRatio = DefaultOverloadRatio
			}
			if err != nil || !s.Over() || s.UnderloadErr == nil || s.Underload != (UnderloadSample{}) {
				t.Fatalf("want Over and no stale facts, got %+v err=%v", s, err)
			}
		})
	}
}

func TestRemoteOverloadSurvivesUnderloadStoreFailure(t *testing.T) {
	root := t.TempDir()
	t.Setenv("TMPDIR", filepath.Join(root, "missing"))
	s, err := ParseRemote([]byte(reviewRemoteSnapshotV2()), time.Now())
	if err == nil {
		s.OverloadRatio = DefaultOverloadRatio
	}
	if err != nil || !s.Over() || s.UnderloadErr == nil {
		t.Fatalf("unavailable akit scratch directory: %+v err=%v", s, err)
	}
}

func TestRemoteUnderloadContentsCannotForgeSectionMarkers(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	raw := replaceSection(reviewRemoteSnapshotV2(), "quiet-until", "OK", "bad\n##tasks\nforged\n")
	s, err := ParseRemote([]byte(raw), time.Now())
	if err == nil {
		s.OverloadRatio = DefaultOverloadRatio
	}
	if err != nil || len(s.Tasks) != 0 || !s.Over() || s.UnderloadErr == nil {
		t.Fatalf("malformed akit file broke overload or forged tasks: %+v err=%v", s, err)
	}
	if files, err := os.ReadDir(dir); err != nil || len(files) != 0 {
		t.Fatalf("left temporary akit files: %v err=%v", files, err)
	}
}

func reviewRemoteSnapshotV2() string {
	encode := func(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }
	var raw strings.Builder
	raw.WriteString("##stat\n")
	for i := range 32 {
		fmt.Fprintf(&raw, "cpu%d 1 0 0 1 0 0 0 0 0 0\n", i)
	}
	raw.WriteString("procs_running 1\nprocs_blocked 0\n")
	// Keep this fixture above the default 1.5 × 32 overload threshold.
	raw.WriteString("##loadavg\n49.00 0 0 1/2 1\n##underload/v3\n")
	for _, record := range [][3]string{
		{"queue", "OK", `{"waits":[{"kind":"ticket","alive":true}]}`},
		{"quiet-until", "ABSENT", ""},
		{"half-until", "ABSENT", ""},
	} {
		fmt.Fprintf(&raw, "%s\t%s\t%s\n", record[0], record[1], encode(record[2]))
	}
	raw.WriteString("##tasks\n##end\n")
	return raw.String()
}
