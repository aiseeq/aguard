package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/config"
	"github.com/aiseeq/aguard/internal/disk"
	"github.com/aiseeq/aguard/internal/record"
)

func writeAgentWriteEvent(t *testing.T, dir, name string, e record.Event) {
	t.Helper()
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(e)
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(filepath.Join(dir, name), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.Write(append(b, '\n')); err != nil {
		t.Fatal(err)
	}
	if err = f.Close(); err != nil {
		t.Fatal(err)
	}
}

func makeAgentWriteApp(t *testing.T) (*app, string, string, string) {
	t.Helper()
	home := t.TempDir()
	stateDir := t.TempDir()
	varTmp := t.TempDir()
	tmpRoot := t.TempDir()
	ownerDir := t.TempDir()
	for _, dir := range []string{filepath.Join(home, "Documents"), filepath.Join(home, "agent-data")} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	a := &app{home: home, stateDir: stateDir, varTmpRootDir: varTmp, agentWritesTmpRootDir: tmpRoot}
	return a, ownerDir, varTmp, tmpRoot
}

func runAgentWrites(t *testing.T, a *app, ownerDir string, now time.Time) int64 {
	t.Helper()
	readBytes, err := a.agentWritesRoundWithOwners(now, config.AgentWritesConfig{Mode: "log"}, nil, []string{ownerDir})
	if err != nil {
		t.Fatal(err)
	}
	return readBytes
}

func readAgentWriteReport(t *testing.T, a *app, date string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(a.stateDir, "agent-writes", date+".md"))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestAgentWriteSummaryFiltersAndSeeds(t *testing.T) {
	a, ownerDir, _, tmpRoot := makeAgentWriteApp(t)
	now := time.Now().Truncate(time.Second)
	date := now.Format("2006-01-02")
	seeded := filepath.Join(a.home, "old-before-seed")
	if err := os.WriteFile(seeded, []byte("old"), 0600); err != nil {
		t.Fatal(err)
	}
	writeAgentWriteEvent(t, ownerDir, record.OwnersFile, record.Event{T: now.Add(-time.Minute), Ev: record.EvCreate, Path: seeded, Owner: &record.Owner{Session: &record.Session{Name: "luna"}}})
	runAgentWrites(t, a, ownerDir, now)

	session := &record.Owner{Proc: record.Proc{State: record.ProcOK}, Session: &record.Session{Name: "luna"}}
	nonAgent := &record.Owner{Proc: record.Proc{State: record.ProcOK, Comm: "vim"}}
	newHome := filepath.Join(a.home, "new-log")
	if err := os.WriteFile(newHome, []byte("new"), 0600); err != nil {
		t.Fatal(err)
	}
	events := []record.Event{
		{T: now, Ev: record.EvCreate, Path: newHome, Owner: session},
		{T: now, Ev: record.EvCreate, Path: filepath.Join(a.home, "user-file"), Owner: nonAgent},
		{T: now, Ev: record.EvCreate, Path: filepath.Join(a.home, "agent-data", "ticket", "task"), Owner: session},
		{T: now, Ev: record.EvCreate, Path: filepath.Join(a.home, "agent-data", "month", "task"), Owner: session},
		{T: now, Ev: record.EvCreate, Path: filepath.Join(tmpRoot, "claude-tmp", "session", "file"), Owner: session},
		{T: now, Ev: record.EvCreate, Path: seeded, Owner: session},
	}
	for _, event := range events {
		if event.Path != newHome {
			if err := os.MkdirAll(filepath.Dir(event.Path), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(event.Path, []byte("fixture"), 0600); err != nil {
				t.Fatal(err)
			}
		}
		writeAgentWriteEvent(t, ownerDir, record.OwnersFile, event)
	}
	runAgentWrites(t, a, ownerDir, now.Add(time.Minute))
	report := readAgentWriteReport(t, a, date)
	if !strings.Contains(report, "сессия Claude luna → new-log") {
		t.Fatalf("сводка не содержит новую запись:\n%s", report)
	}
	for _, omit := range []string{"user-file", "ticket", "month", "claude-tmp", "old-before-seed"} {
		if strings.Contains(report, omit) {
			t.Fatalf("сводка содержит исключённое %q:\n%s", omit, report)
		}
	}
}

func TestAgentWriteSummaryHonorsDiskTracePaths(t *testing.T) {
	a, ownerDir, _, _ := makeAgentWriteApp(t)
	now := time.Now().Truncate(time.Second)
	trace := filepath.Join(a.home, "outside-structure")
	if err := os.WriteFile(trace, []byte("trace"), 0600); err != nil {
		t.Fatal(err)
	}
	runAgentWrites(t, a, ownerDir, now)
	writeAgentWriteEvent(t, ownerDir, record.OwnersFile, record.Event{T: now, Ev: record.EvCreate, Path: trace, Owner: &record.Owner{Session: &record.Session{Name: "s"}}})
	runAgentWrites(t, a, ownerDir, now.Add(time.Minute))
	if report := readAgentWriteReport(t, a, now.Format("2006-01-02")); strings.Contains(report, "outside-structure") {
		t.Fatalf("след disk.traces попал в сводку:\n%s", report)
	}
}

func TestAgentWriteRotationKeepsDailyRowsAndReadsOnlyAppends(t *testing.T) {
	a, ownerDir, _, _ := makeAgentWriteApp(t)
	now := time.Date(2026, 12, 8, 10, 0, 0, 0, time.Local)
	rotated := filepath.Join(ownerDir, record.RotatedOwner)
	active := filepath.Join(ownerDir, record.OwnersFile)
	if err := os.WriteFile(rotated, []byte("old rotated contents\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(active, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if got := runAgentWrites(t, a, ownerDir, now); got != int64(len("old rotated contents\n")) {
		t.Fatalf("первый проход прочитал %d байт; ожидалось %d", got, len("old rotated contents\n"))
	}
	file := filepath.Join(a.home, "rotated-event")
	if err := os.WriteFile(file, []byte("live"), 0600); err != nil {
		t.Fatal(err)
	}
	writeAgentWriteEvent(t, ownerDir, record.OwnersFile, record.Event{T: now.Add(time.Minute), Ev: record.EvCreate, Path: file, Owner: &record.Owner{Session: &record.Session{Name: "rotation-session"}}})
	// Новая ротация заменяет старый owners.jsonl.1. Событие остаётся в файле,
	// inode которого был owners.jsonl при прошлом проходе.
	if err := os.Rename(active, rotated); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(active, nil, 0600); err != nil {
		t.Fatal(err)
	}
	readBytes := runAgentWrites(t, a, ownerDir, now.Add(2*time.Minute))
	if readBytes == 0 {
		t.Fatal("круг после ротации не прочитал добавленную строку")
	}
	report := readAgentWriteReport(t, a, now.Format("2006-01-02"))
	if !strings.Contains(report, "rotation-session → rotated-event") {
		t.Fatalf("событие до ротации потеряно:\n%s", report)
	}
	if got := runAgentWrites(t, a, ownerDir, now.Add(3*time.Minute)); got != 0 {
		t.Fatalf("повторный круг без добавлений перечитал %d байт", got)
	}
}

func TestAgentWriteSummaryRequiresLiveUnseededPaths(t *testing.T) {
	a, ownerDir, _, _ := makeAgentWriteApp(t)
	now := time.Date(2026, 12, 8, 10, 0, 0, 0, time.Local)
	seeded := filepath.Join(a.home, ".claude.json")
	if err := os.WriteFile(seeded, []byte("seed"), 0600); err != nil {
		t.Fatal(err)
	}
	runAgentWrites(t, a, ownerDir, now)
	if err := os.Remove(seeded); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(a.home, "temporary"), []byte("temp"), 0600); err != nil {
		t.Fatal(err)
	}
	newFile := filepath.Join(a.home, "live-new")
	if err := os.WriteFile(newFile, []byte("new"), 0600); err != nil {
		t.Fatal(err)
	}
	session := &record.Owner{Session: &record.Session{Name: "live"}}
	for _, path := range []string{seeded, filepath.Join(a.home, "temporary"), newFile} {
		writeAgentWriteEvent(t, ownerDir, record.OwnersFile, record.Event{T: now.Add(time.Minute), Ev: record.EvCreate, Path: path, Owner: session})
	}
	if err := os.Remove(filepath.Join(a.home, "temporary")); err != nil {
		t.Fatal(err)
	}
	if eligibleAgentWritePath(filepath.Join(a.home, "temporary"), a.home, a.agentWritesTmpRoot(), nil) {
		t.Fatal("удалённый путь признан существующим при проверке строк сводки")
	}
	runAgentWrites(t, a, ownerDir, now.Add(2*time.Minute))
	report := readAgentWriteReport(t, a, "2026-12-08")
	if !strings.Contains(report, "live-new") || strings.Contains(report, ".claude.json") || strings.Contains(report, "temporary") {
		t.Fatalf("фильтр живых и незасеянных имён неверен:\n%s", report)
	}
}

func TestAgentWriteStateDropsMissingPathsAndDeduplicates(t *testing.T) {
	a, ownerDir, _, _ := makeAgentWriteApp(t)
	now := time.Date(2026, 12, 8, 10, 0, 0, 0, time.Local)
	date := now.Format("2006-01-02")
	runAgentWrites(t, a, ownerDir, now)
	owner := &record.Owner{Session: &record.Session{Name: "compact"}}
	removed := filepath.Join(a.home, "removed-temp")
	if err := os.WriteFile(removed, []byte("temporary"), 0600); err != nil {
		t.Fatal(err)
	}
	for range 1000 {
		writeAgentWriteEvent(t, ownerDir, record.OwnersFile, record.Event{T: now.Add(time.Minute), Ev: record.EvCreate, Path: removed, Owner: owner})
	}
	if err := os.Remove(removed); err != nil {
		t.Fatal(err)
	}
	runAgentWrites(t, a, ownerDir, now.Add(2*time.Minute))
	statePath := filepath.Join(a.stateDir, "agent-writes", "state.json")
	state, err := readAgentWritesState(statePath)
	if err != nil {
		t.Fatal(err)
	}
	if len(state.Events) != 0 {
		t.Fatalf("удалённый временный путь остался в состоянии: %d событий", len(state.Events))
	}

	live := filepath.Join(a.home, "live-repeated")
	if err := os.WriteFile(live, []byte("live"), 0600); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		writeAgentWriteEvent(t, ownerDir, record.OwnersFile, record.Event{T: now.Add(3 * time.Minute), Ev: record.EvCreate, Path: live, Owner: owner})
	}
	runAgentWrites(t, a, ownerDir, now.Add(4*time.Minute))
	state, err = readAgentWritesState(statePath)
	if err != nil {
		t.Fatal(err)
	}
	if len(state.Events) != 1 || state.Events[0] != (agentWriteOccurrence{Path: live, Creator: "сессия Claude compact"}) {
		t.Fatalf("живой путь не схлопнулся до одной пары путь+создатель: %+v", state.Events)
	}
	if report := readAgentWriteReport(t, a, date); !strings.Contains(report, "live-repeated") || strings.Contains(report, "removed-temp") {
		t.Fatalf("сводка неверна после очистки состояния:\n%s", report)
	}
}

func TestAgentWriteRoundSeedsDirectNameFallbacks(t *testing.T) {
	a, ownerDir, varTmp, _ := makeAgentWriteApp(t)
	dataRoot := filepath.Join(a.home, "agent-data")
	if err := os.Mkdir(filepath.Join(dataRoot, "already-here"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(varTmp, "old-entry"), 0700); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 8, 10, 0, 0, 0, time.Local)
	runAgentWrites(t, a, ownerDir, now)
	for _, path := range []string{"new-entry", ".trash", "ticket", "month"} {
		if err := os.Mkdir(filepath.Join(dataRoot, path), 0700); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"new-var-entry", "new-var-entry-2", "new-var-entry-3", "new-var-entry-4", "new-var-entry-5"} {
		if err := os.Mkdir(filepath.Join(varTmp, name), 0700); err != nil {
			t.Fatal(err)
		}
	}
	traces := []disk.TraceClass{{Dir: filepath.Join(varTmp, "new-var-entry-2")}}
	if _, err := a.agentWritesRoundWithOwners(now.Add(time.Minute), config.AgentWritesConfig{Mode: "log"}, traces, []string{ownerDir}); err != nil {
		t.Fatal(err)
	}
	report := readAgentWriteReport(t, a, now.Format("2006-01-02"))
	if !strings.Contains(report, "→ нет → new-entry") || !strings.Contains(report, "→ нет → new-var-entry") {
		t.Fatalf("сводка пропустила имя из резервного сравнения:\n%s", report)
	}
	if strings.Contains(report, "new-var-entry-5") || strings.Contains(report, "new-var-entry-2") || strings.Count(report, "→ нет →") != 2 {
		t.Fatalf("исключения или предел в три примера не соблюдены:\n%s", report)
	}
	for _, omit := range []string{"already-here", ".trash", "ticket", "month", "old-entry"} {
		if strings.Contains(report, omit) {
			t.Fatalf("засев или исключение пропущено для %q:\n%s", omit, report)
		}
	}
}
