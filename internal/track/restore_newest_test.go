package track

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/record"
)

func restoreTracker(t *testing.T, runDir, stateDir string, log *bytes.Buffer) *Tracker {
	t.Helper()
	return &Tracker{cfg: Config{RunDir: runDir, StateDir: stateDir}, entries: map[string]*record.Entry{},
		log: slog.New(slog.NewTextHandler(log, nil)), statMeta: func(string) (meta, error) { return meta{}, nil }}
}

func writeRestoreState(t *testing.T, dir, entry string, updated time.Time) {
	t.Helper()
	raw, err := json.Marshal(record.State{Updated: updated, Entries: []record.Entry{{Path: entry, Born: updated}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, record.StateFile), raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

// Старший снимок целиком не разбирается: его тело битое, а предупреждения «не прочитан» нет — выбор по заголовку
// (rss-growth-1118: два снимка в десятки МБ на экземпляр разбирались оба). Свежий в StateDir берётся и при старшем /run.
func TestRestoreParsesOnlyNewest(t *testing.T) {
	runDir, stateDir := t.TempDir(), t.TempDir()
	now := time.Now()
	older := now.Add(-time.Minute).Format(time.RFC3339Nano)
	if err := os.WriteFile(filepath.Join(runDir, record.StateFile), []byte(`{"updated":"`+older+`","entries":[{"path":`), 0o600); err != nil {
		t.Fatal(err)
	}
	writeRestoreState(t, stateDir, "/tmp/disk-newer", now)
	var log bytes.Buffer
	tr := restoreTracker(t, runDir, stateDir, &log)
	tr.restore()
	if tr.entries["/tmp/disk-newer"] == nil || len(tr.entries) != 1 {
		t.Fatalf("restore не взял свежий снимок: %v", tr.entries)
	}
	if strings.Contains(log.String(), "не прочитан") {
		t.Fatalf("старший снимок разобран целиком: %s", log.String())
	}
}

// Свежий снимок с битым телом — предупреждение и откат на следующий по времени, как при прежнем разборе обоих.
func TestRestoreFallsBackWhenNewestBroken(t *testing.T) {
	runDir, stateDir := t.TempDir(), t.TempDir()
	now := time.Now()
	if err := os.WriteFile(filepath.Join(runDir, record.StateFile), []byte(`{"updated":"`+now.Format(time.RFC3339Nano)+`","entries":[{"path":`), 0o600); err != nil {
		t.Fatal(err)
	}
	writeRestoreState(t, stateDir, "/tmp/disk-older", now.Add(-time.Minute))
	var log bytes.Buffer
	tr := restoreTracker(t, runDir, stateDir, &log)
	tr.restore()
	if tr.entries["/tmp/disk-older"] == nil {
		t.Fatalf("restore не откатился на старший снимок: %v", tr.entries)
	}
	if !strings.Contains(log.String(), "не прочитан") || !strings.Contains(log.String(), runDir) {
		t.Fatalf("битый свежий снимок без предупреждения: %s", log.String())
	}
}

// Свежий в памяти процесса снимок старше файлов — файлы не разбираются; память новее битого файла — берётся память.
func TestRestoreMemoryNewerSkipsFiles(t *testing.T) {
	runDir, stateDir := t.TempDir(), t.TempDir()
	now := time.Now()
	writeRestoreState(t, stateDir, "/tmp/disk-older", now.Add(-time.Minute))
	PublishSnapshot(runDir, &record.State{Updated: now, Entries: []record.Entry{{Path: "/tmp/memory-newer", Born: now}}})
	var log bytes.Buffer
	tr := restoreTracker(t, runDir, stateDir, &log)
	tr.restore()
	if tr.entries["/tmp/memory-newer"] == nil || tr.entries["/tmp/disk-older"] != nil {
		t.Fatalf("restore не взял снимок из памяти: %v", tr.entries)
	}
}

// Восстановление ждёт restoreMu: два экземпляра на старте разбирают снимки по очереди, а не разом.
func TestRestoreSerialized(t *testing.T) {
	runDir, stateDir := t.TempDir(), t.TempDir()
	writeRestoreState(t, stateDir, "/tmp/a", time.Now())
	var log bytes.Buffer
	tr := restoreTracker(t, runDir, stateDir, &log)
	restoreMu.Lock()
	done := make(chan struct{})
	go func() {
		defer close(done)
		tr.restore()
	}()
	select {
	case <-done:
		restoreMu.Unlock()
		t.Fatal("restore прошёл мимо restoreMu")
	case <-time.After(100 * time.Millisecond):
	}
	restoreMu.Unlock()
	<-done
	if tr.entries["/tmp/a"] == nil {
		t.Fatalf("restore после очереди: %v", tr.entries)
	}
}
