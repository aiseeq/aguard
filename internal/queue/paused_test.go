package queue

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aiseeq/akit/v2/session"
)

func TestPauseReadAndMalformedRowsAreIndependent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "paused")
	if _, _, err := ReadPaused(path); err != nil {
		t.Fatal("missing pause file means empty", err)
	}
	data := "# keep this comment\nbad\tdate\twhy\ngood\t2026-12-19T01:09:15+01:00\tuser asked\n"
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	got, warnings, err := ReadPaused(path)
	if err != nil || len(warnings) != 1 || got["good"].Name != "good" || got["bad"].Name != "" {
		t.Fatalf("parsed=%v warnings=%v err=%v", got, warnings, err)
	}
	rows, _, err := PausedRows(path)
	if err != nil || len(rows) != 1 || rows[0].Raw != "good\t2026-12-19T01:09:15+01:00\tuser asked" || !rows[0].Legacy {
		t.Fatalf("rows=%+v err=%v", rows, err)
	}
}

func TestPauseResumePreserveOtherRowsAndReplaceOwn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "paused")
	original := "# comment\nother\t2026-12-18T10:00:00Z\tother reason\nme\t2026-12-18T10:00:00Z\told\n"
	if err := os.WriteFile(path, []byte(original), 0600); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 19, 1, 9, 15, 0, time.FixedZone("CET", 3600))
	master := session.Info{Name: "me", Pid: 42, ProcStart: "proc-start"}
	if changed, err := PauseMaster(path, master, "tokens low", time.Time{}, now); err != nil || !changed {
		t.Fatalf("pause changed=%v err=%v", changed, err)
	}
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(content), "me\t") != 1 || !strings.Contains(string(content), "# comment\nother\t2026-12-18T10:00:00Z\tother reason\n") || !strings.Contains(string(content), "me\t2026-12-19T01:09:15+01:00\ttokens low\t-\t42\tproc-start\n") {
		t.Fatalf("pause file: %q", content)
	}
	if changed, err := ResumeMaster(path, "absent"); err != nil || changed {
		t.Fatalf("absent resume changed=%v err=%v", changed, err)
	}
	if changed, err := ResumeMaster(path, "me"); err != nil || !changed {
		t.Fatalf("resume changed=%v err=%v", changed, err)
	}
	content, err = os.ReadFile(path)
	if err != nil || string(content) != "# comment\nother\t2026-12-18T10:00:00Z\tother reason\n" {
		t.Fatalf("resume file=%q err=%v", content, err)
	}
}

func TestPauseConcurrentWritersDoNotLoseRows(t *testing.T) {
	path := filepath.Join(t.TempDir(), "paused")
	var wg sync.WaitGroup
	for _, name := range []string{"one", "two"} {
		wg.Add(1)
		go func(name string) {
			defer wg.Done()
			if _, err := PauseMaster(path, session.Info{Name: name, Pid: 42, ProcStart: "start"}, "because", time.Time{}, time.Date(2026, 12, 19, 1, 0, 0, 0, time.UTC)); err != nil {
				t.Errorf("pause %s: %v", name, err)
			}
		}(name)
	}
	wg.Wait()
	got, warnings, err := ReadPaused(path)
	if err != nil || len(warnings) != 0 || len(got) != 2 || got["one"].Name != "one" || got["two"].Name != "two" {
		t.Fatalf("parsed=%v warnings=%v err=%v", got, warnings, err)
	}
}

func TestPauseRejectsInvalidFields(t *testing.T) {
	path := filepath.Join(t.TempDir(), "paused")
	for _, tc := range [][2]string{{"", "reason"}, {"me", ""}, {"me\tother", "reason"}, {"me", "reason\nother"}} {
		if _, err := PauseMaster(path, session.Info{Name: tc[0], Pid: 42, ProcStart: "start"}, tc[1], time.Time{}, time.Now()); err == nil {
			t.Fatalf("accepted invalid fields %q %q", tc[0], tc[1])
		}
	}
}

// Причина любой длины не глушит чтение остальных пауз; имя-комментарий команда не принимает.
func TestPauseLongReasonAndCommentName(t *testing.T) {
	path := filepath.Join(t.TempDir(), "paused")
	for name, reason := range map[string]string{"long": strings.Repeat("д", 100_000), "short": "слова"} {
		if _, err := PauseMaster(path, session.Info{Name: name, Pid: 42, ProcStart: "start"}, reason, time.Time{}, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	got, warnings, err := ReadPaused(path)
	if err != nil || len(warnings) != 0 || got["long"].Name != "long" || got["short"].Name != "short" {
		t.Fatalf("пауз %d, предупреждения %d, ошибка %v", len(got), len(warnings), err)
	}
	if _, err := PauseMaster(path, session.Info{Name: "#name", Pid: 42, ProcStart: "start"}, "слова", time.Time{}, time.Now()); err == nil {
		t.Fatal("имя-комментарий принято")
	}
}

func TestPauseDuplicateRowsWarnAndRemovalUsesLastSnapshot(t *testing.T) {
	path := filepath.Join(t.TempDir(), "paused")
	first := "me\t2026-12-20T10:00:00Z\tfirst\t-\t42\tstart"
	last := "me\t2026-12-20T11:00:00Z\tlast"
	if err := os.WriteFile(path, []byte(first+"\n"+last+"\nother\t2026-12-20T10:00:00Z\tother\n"), 0600); err != nil {
		t.Fatal(err)
	}
	paused, warnings, err := ReadPaused(path)
	if err != nil || paused["me"].Raw != last || len(warnings) != 1 || !strings.Contains(warnings[0], "повтор строки мастера me") {
		t.Fatalf("paused=%+v warnings=%v err=%v", paused, warnings, err)
	}
	if changed, err := RemovePauseSnapshot(path, paused["me"]); err != nil || !changed {
		t.Fatalf("remove changed=%v err=%v", changed, err)
	}
	got, err := os.ReadFile(path)
	if err != nil || strings.Contains(string(got), "me\t") || !strings.Contains(string(got), "other\t") {
		t.Fatalf("duplicate rows not all removed: %q err=%v", got, err)
	}
}

func TestPauseDuplicateRemovalKeepsRowsWhenLastChanged(t *testing.T) {
	path := filepath.Join(t.TempDir(), "paused")
	first := "me\t2026-12-20T10:00:00Z\tfirst\t-\t42\tstart"
	last := "me\t2026-12-20T11:00:00Z\tlast"
	if err := os.WriteFile(path, []byte(first+"\n"+last+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	paused, _, err := ReadPaused(path)
	if err != nil {
		t.Fatal(err)
	}
	changedLast := "me\t2026-12-20T12:00:00Z\treplacement"
	if err := os.WriteFile(path, []byte(first+"\n"+changedLast+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if changed, err := RemovePauseSnapshot(path, paused["me"]); err != nil || changed {
		t.Fatalf("stale remove changed=%v err=%v", changed, err)
	}
	got, err := os.ReadFile(path)
	if err != nil || string(got) != first+"\n"+changedLast+"\n" {
		t.Fatalf("changed rows: %q err=%v", got, err)
	}
}

func TestPauseBrokenLastRowDoesNotBlockRemoval(t *testing.T) {
	path := filepath.Join(t.TempDir(), "paused")
	good := "me\t2026-12-19T01:09:15+01:00\ttokens low\t-\t42\tstart"
	if err := os.WriteFile(path, []byte("other\t2026-12-18T10:00:00Z\tkeep\n"+good+"\nme\tbad\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	paused, warnings, err := ReadPaused(path)
	if err != nil || len(warnings) != 1 || paused["me"].Raw != good {
		t.Fatalf("paused=%+v warnings=%v err=%v", paused, warnings, err)
	}
	if changed, err := RemovePauseSnapshot(path, paused["me"]); err != nil || !changed {
		t.Fatalf("remove changed=%v err=%v", changed, err)
	}
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(content) != "other\t2026-12-18T10:00:00Z\tkeep\n" {
		t.Fatalf("pause file: %q", content)
	}
}
