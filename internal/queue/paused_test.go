package queue

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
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
	if err != nil || len(warnings) != 1 || !got["good"] || got["bad"] {
		t.Fatalf("parsed=%v warnings=%v err=%v", got, warnings, err)
	}
	rows, _, err := PausedRows(path)
	if err != nil || len(rows) != 1 || rows[0] != "good\t2026-12-19T01:09:15+01:00\tuser asked" {
		t.Fatalf("rows=%q err=%v", rows, err)
	}
}

func TestPauseResumePreserveOtherRowsAndReplaceOwn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "paused")
	original := "# comment\nother\t2026-12-18T10:00:00Z\tother reason\nme\t2026-12-18T10:00:00Z\told\n"
	if err := os.WriteFile(path, []byte(original), 0600); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 19, 1, 9, 15, 0, time.FixedZone("CET", 3600))
	if changed, err := PauseMaster(path, "me", "tokens low", now); err != nil || !changed {
		t.Fatalf("pause changed=%v err=%v", changed, err)
	}
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(content), "me\t") != 1 || !strings.Contains(string(content), "# comment\nother\t2026-12-18T10:00:00Z\tother reason\n") || !strings.Contains(string(content), "me\t2026-12-19T01:09:15+01:00\ttokens low\n") {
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
			if _, err := PauseMaster(path, name, "because", time.Date(2026, 12, 19, 1, 0, 0, 0, time.UTC)); err != nil {
				t.Errorf("pause %s: %v", name, err)
			}
		}(name)
	}
	wg.Wait()
	got, warnings, err := ReadPaused(path)
	if err != nil || len(warnings) != 0 || len(got) != 2 || !got["one"] || !got["two"] {
		t.Fatalf("parsed=%v warnings=%v err=%v", got, warnings, err)
	}
}

func TestPauseRejectsInvalidFields(t *testing.T) {
	path := filepath.Join(t.TempDir(), "paused")
	for _, tc := range [][2]string{{"", "reason"}, {"me", ""}, {"me\tother", "reason"}, {"me", "reason\nother"}} {
		if _, err := PauseMaster(path, tc[0], tc[1], time.Now()); err == nil {
			t.Fatalf("accepted invalid fields %q %q", tc[0], tc[1])
		}
	}
}

// Причина любой длины не глушит чтение остальных пауз; имя-комментарий команда не принимает.
func TestPauseLongReasonAndCommentName(t *testing.T) {
	path := filepath.Join(t.TempDir(), "paused")
	for name, reason := range map[string]string{"long": strings.Repeat("д", 100_000), "short": "слова"} {
		if _, err := PauseMaster(path, name, reason, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	got, warnings, err := ReadPaused(path)
	if err != nil || len(warnings) != 0 || !got["long"] || !got["short"] {
		t.Fatalf("пауз %d, предупреждения %d, ошибка %v", len(got), len(warnings), err)
	}
	if _, err := PauseMaster(path, "#name", "слова", time.Now()); err == nil {
		t.Fatal("имя-комментарий принято")
	}
}
