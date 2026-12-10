package main

import (
	"bufio"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/config"
	"github.com/aiseeq/aguard/internal/disk"
	"github.com/aiseeq/aguard/internal/policy"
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
	after := now.Add(30 * time.Second)
	events := []record.Event{
		{T: after, Ev: record.EvCreate, Path: newHome, Owner: session},
		{T: after, Ev: record.EvCreate, Path: filepath.Join(a.home, "user-file"), Owner: nonAgent},
		{T: after, Ev: record.EvCreate, Path: filepath.Join(a.home, "agent-data", "ticket", "task"), Owner: session},
		{T: after, Ev: record.EvCreate, Path: filepath.Join(a.home, "agent-data", "month", "task"), Owner: session},
		{T: after, Ev: record.EvCreate, Path: filepath.Join(tmpRoot, "claude-tmp", "session", "file"), Owner: session},
		// события до засева, дописанные в журнал позже (запись пересоздана перед засевом), — засеяны
		{T: now.Add(-2 * time.Second), Ev: record.EvDelete, Path: seeded},
		{T: now.Add(-time.Second), Ev: record.EvCreate, Path: seeded, Owner: session},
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
	// Путь временной папки теста (TMPDIR) сам может содержать проверяемые слова: например, /tmp/claude-tmp у graft install.
	body := strings.ReplaceAll(report, os.TempDir(), "<tmp>")
	for _, omit := range []string{"user-file", "ticket", "month", "claude-tmp", "old-before-seed"} {
		if strings.Contains(body, omit) {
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
	if err := os.Remove(trace); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(trace, 0700); err != nil {
		t.Fatal(err)
	}
	writeAgentWriteEvent(t, ownerDir, record.OwnersFile, record.Event{T: now.Add(30 * time.Second), Ev: record.EvCreate, Path: trace, Owner: &record.Owner{Session: &record.Session{Name: "s"}}})
	traces := []disk.TraceClass{{Dir: trace}}
	if _, err := a.agentWritesRoundWithOwners(now.Add(time.Minute), config.AgentWritesConfig{Mode: "log"}, traces, []string{ownerDir}); err != nil {
		t.Fatal(err)
	}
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
	if got := runAgentWrites(t, a, ownerDir, now); got != 0 {
		t.Fatalf("первый проход (засев) прочитал %d байт; ожидалось 0", got)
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
	if report := readAgentWriteReport(t, a, now.Format("2006-01-02")); !strings.Contains(report, "rotation-session → rotated-event") {
		t.Fatalf("круг без новых событий потерял строку дня из состояния:\n%s", report)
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
	// запись дожила порог (здесь 0) и попала в состояние дня, потом удалена
	runAgentWrites(t, a, ownerDir, now.Add(90*time.Second))
	statePath := filepath.Join(a.stateDir, "agent-writes", "state.json")
	state, err := readAgentWritesState(statePath)
	if err != nil {
		t.Fatal(err)
	}
	if len(state.Events) != 1 {
		t.Fatalf("тысяча create одного пути дала %d событий; ожидалось одно", len(state.Events))
	}
	if err := os.Remove(removed); err != nil {
		t.Fatal(err)
	}
	runAgentWrites(t, a, ownerDir, now.Add(2*time.Minute))
	state, err = readAgentWritesState(statePath)
	if err != nil {
		t.Fatal(err)
	}
	if len(state.Events) != 0 {
		t.Fatalf("удалённый временный путь остался в состоянии: %d событий", len(state.Events))
	}

	// живой путь, созданный заново после удаления, дважды доживает порог за день — в состоянии одна пара
	live := filepath.Join(a.home, "live-repeated")
	if err := os.WriteFile(live, []byte("live"), 0600); err != nil {
		t.Fatal(err)
	}
	writeAgentWriteEvent(t, ownerDir, record.OwnersFile, record.Event{T: now.Add(3 * time.Minute), Ev: record.EvCreate, Path: live, Owner: owner})
	runAgentWrites(t, a, ownerDir, now.Add(3*time.Minute+30*time.Second))
	writeAgentWriteEvent(t, ownerDir, record.OwnersFile, record.Event{T: now.Add(3*time.Minute + 40*time.Second), Ev: record.EvDelete, Path: live})
	writeAgentWriteEvent(t, ownerDir, record.OwnersFile, record.Event{T: now.Add(3*time.Minute + 50*time.Second), Ev: record.EvCreate, Path: live, Owner: owner})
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

// Находка 1: первый круг (засев) ставит курсоры в конец журнала и не читает его;
// второй круг читает только дописанное.
func TestAgentWriteFirstRoundSkipsLargeLogAndReadsOnlyAppends(t *testing.T) {
	a, ownerDir, _, tmpRoot := makeAgentWriteApp(t)
	now := time.Date(2026, 12, 8, 10, 0, 0, 0, time.Local)
	old := record.Event{T: now.Add(-time.Hour), Ev: record.EvCreate, Path: filepath.Join(tmpRoot, "old-entry"),
		Owner: &record.Owner{Proc: record.Proc{Comm: "bash", Cgroup: "/user.slice/agents.slice/agent-x.scope", State: record.ProcOK}, Session: &record.Session{Name: "old"}}}
	line, err := json.Marshal(old)
	if err != nil {
		t.Fatal(err)
	}
	line = append(line, '\n')
	f, err := os.Create(filepath.Join(ownerDir, record.OwnersFile))
	if err != nil {
		t.Fatal(err)
	}
	w := bufio.NewWriterSize(f, 1<<20)
	var size int64
	for size < 50<<20 {
		n, err := w.Write(line)
		if err != nil {
			t.Fatal(err)
		}
		size += int64(n)
	}
	if err := w.Flush(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if got := runAgentWrites(t, a, ownerDir, now); got != 0 {
		t.Fatalf("первый круг прочитал %d байт журнала размером %d; ожидалось 0", got, size)
	}
	file := filepath.Join(a.home, "after-seed")
	if err := os.WriteFile(file, []byte("new"), 0600); err != nil {
		t.Fatal(err)
	}
	ev := record.Event{T: now.Add(time.Minute), Ev: record.EvCreate, Path: file, Owner: &record.Owner{Session: &record.Session{Name: "fresh"}}}
	appended, err := json.Marshal(ev)
	if err != nil {
		t.Fatal(err)
	}
	writeAgentWriteEvent(t, ownerDir, record.OwnersFile, ev)
	if got, want := runAgentWrites(t, a, ownerDir, now.Add(2*time.Minute)), int64(len(appended)+1); got != want {
		t.Fatalf("второй круг прочитал %d байт; ожидалось только дописанное: %d", got, want)
	}
	if report := readAgentWriteReport(t, a, "2026-12-08"); !strings.Contains(report, "сессия Claude fresh → after-seed") {
		t.Fatalf("дописанное событие не попало в сводку:\n%s", report)
	}
}

// Находка 2: переименование внутри корня (mv x.tmp x) — создание цели;
// перезапись цели, которая была при засеве (.claude.json), — не новая запись.
func TestAgentWriteRenameInsideRootCountsTarget(t *testing.T) {
	a, ownerDir, _, tmpRoot := makeAgentWriteApp(t)
	now := time.Date(2026, 12, 8, 10, 0, 0, 0, time.Local)
	claudeJSON := filepath.Join(a.home, ".claude.json")
	if err := os.WriteFile(claudeJSON, []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	runAgentWrites(t, a, ownerDir, now)
	session := &record.Owner{Proc: record.Proc{Comm: "mv", State: record.ProcOK}, Session: &record.Session{Name: "dream-master"}}
	tmpFile := filepath.Join(tmpRoot, "day-commits.3")
	homeFile := filepath.Join(a.home, "graft-gittest-7.gitconfig")
	for _, p := range []string{tmpFile, homeFile} {
		if err := os.WriteFile(p, []byte("x"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	t1 := now.Add(time.Minute)
	for _, e := range []record.Event{
		{T: t1, Ev: record.EvCreate, Path: tmpFile + ".tmp", Owner: session},
		{T: t1, Ev: record.EvRename, Path: tmpFile, Old: tmpFile + ".tmp", Owner: session},
		{T: t1, Ev: record.EvCreate, Path: homeFile + ".tmp", Owner: session},
		{T: t1, Ev: record.EvRename, Path: homeFile, Old: homeFile + ".tmp", Owner: session},
		{T: t1, Ev: record.EvCreate, Path: claudeJSON + ".tmp", Owner: session},
		// трекер перед переименованием поверх живой записи закрывает её строкой delete с тем же временем
		{T: t1, Ev: record.EvDelete, Path: claudeJSON},
		{T: t1, Ev: record.EvRename, Path: claudeJSON, Old: claudeJSON + ".tmp", Owner: session},
	} {
		writeAgentWriteEvent(t, ownerDir, record.OwnersFile, e)
	}
	runAgentWrites(t, a, ownerDir, now.Add(2*time.Minute))
	report := readAgentWriteReport(t, a, "2026-12-08")
	if !strings.Contains(report, "→ сессия Claude dream-master → day-commits.3") || !strings.Contains(report, "→ сессия Claude dream-master → graft-gittest-7.gitconfig") {
		t.Fatalf("цель переименования внутри корня потеряна:\n%s", report)
	}
	if strings.Contains(report, ".claude.json") {
		t.Fatalf("перезапись записи из засева посчитана новой:\n%s", report)
	}
}

// Находка 3: создатель — по cgroup под /agents.slice/.
func TestAgentCreatorRecognizesAgentsSliceCgroups(t *testing.T) {
	const base = "/user.slice/user-1000.slice/user@1000.service/"
	chain := []record.Link{{Pid: 2, Comm: "bash"}, {Pid: 1, Comm: "systemd"}}
	for _, tc := range []struct{ cgroup, want string }{
		{base + "agents.slice/agents-graft.slice/graft-heavy-3562796.scope", "очередь graft"},
		{base + "agents.slice/worker-io-12.scope", "боец worker"},
		{base + "agents.slice/agent-aguard-master-16160-r1.scope", "агент (cgroup agent-aguard-master-16160-r1.scope)"},
		{base + "app.slice/app-org.gnome.Terminal.slice/vte-spawn-1.scope", ""},
	} {
		o := &record.Owner{Proc: record.Proc{Comm: "go", Cgroup: tc.cgroup, State: record.ProcOK}, Chain: chain}
		if got := agentCreator(o); got != tc.want {
			t.Fatalf("agentCreator(%s) = %q; ожидалось %q", tc.cgroup, got, tc.want)
		}
	}
	a, ownerDir, _, _ := makeAgentWriteApp(t)
	now := time.Date(2026, 12, 8, 10, 0, 0, 0, time.Local)
	runAgentWrites(t, a, ownerDir, now)
	file := filepath.Join(a.home, "graft-heavy-output")
	if err := os.WriteFile(file, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	writeAgentWriteEvent(t, ownerDir, record.OwnersFile, record.Event{T: now.Add(time.Minute), Ev: record.EvCreate, Path: file,
		Owner: &record.Owner{Proc: record.Proc{Comm: "go", Cgroup: base + "agents.slice/agents-graft.slice/graft-heavy-1.scope", State: record.ProcOK}, Chain: chain}})
	runAgentWrites(t, a, ownerDir, now.Add(2*time.Minute))
	if report := readAgentWriteReport(t, a, "2026-12-08"); !strings.Contains(report, "→ очередь graft → graft-heavy-output") {
		t.Fatalf("запись команды очереди graft не попала в сводку:\n%s", report)
	}
}

// Находка 4: засев действует только на события до момента засева.
func TestAgentWriteSeedNameRecreatedLaterIsReported(t *testing.T) {
	a, ownerDir, _, _ := makeAgentWriteApp(t)
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.Local)
	name := filepath.Join(a.home, "reborn")
	if err := os.WriteFile(name, []byte("old"), 0600); err != nil {
		t.Fatal(err)
	}
	runAgentWrites(t, a, ownerDir, now)
	if err := os.Remove(name); err != nil {
		t.Fatal(err)
	}
	writeAgentWriteEvent(t, ownerDir, record.OwnersFile, record.Event{T: now.Add(time.Hour), Ev: record.EvDelete, Path: name})
	runAgentWrites(t, a, ownerDir, now.Add(2*time.Hour))
	week := now.Add(7 * 24 * time.Hour)
	if err := os.WriteFile(name, []byte("new"), 0600); err != nil {
		t.Fatal(err)
	}
	writeAgentWriteEvent(t, ownerDir, record.OwnersFile, record.Event{T: week, Ev: record.EvCreate, Path: name, Owner: &record.Owner{Session: &record.Session{Name: "later"}}})
	runAgentWrites(t, a, ownerDir, week.Add(time.Minute))
	if report := readAgentWriteReport(t, a, week.Format("2006-01-02")); !strings.Contains(report, "сессия Claude later → reborn") {
		t.Fatalf("имя из засева, созданное агентом заново через неделю, не попало в сводку:\n%s", report)
	}
}

// Находка 5: записи последних минут дня дописываются в сводку вчерашнего дня.
func TestAgentWriteLateEventsGoToPreviousDayReport(t *testing.T) {
	a, ownerDir, _, _ := makeAgentWriteApp(t)
	evening := time.Date(2026, 12, 7, 23, 55, 0, 0, time.Local)
	runAgentWrites(t, a, ownerDir, evening)
	file := filepath.Join(a.home, "late-evening")
	if err := os.WriteFile(file, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	writeAgentWriteEvent(t, ownerDir, record.OwnersFile, record.Event{T: time.Date(2026, 12, 7, 23, 59, 0, 0, time.Local), Ev: record.EvCreate, Path: file, Owner: &record.Owner{Session: &record.Session{Name: "night"}}})
	runAgentWrites(t, a, ownerDir, time.Date(2026, 12, 8, 0, 0, 30, 0, time.Local))
	if report := readAgentWriteReport(t, a, "2026-12-07"); !strings.Contains(report, "сессия Claude night → late-evening") {
		t.Fatalf("запись последних минут дня потеряна:\n%s", report)
	}
	if report := readAgentWriteReport(t, a, "2026-12-08"); strings.Contains(report, "late-evening") {
		t.Fatalf("вчерашняя запись попала в сводку нового дня:\n%s", report)
	}
}

// Строки перезаписи (delete и rename с тем же временем) могут попасть в разные круги:
// цель, которая есть на диске, остаётся известной и rename следующего круга — не новая запись.
func TestAgentWriteOverwriteSplitAcrossRoundsIsNotNew(t *testing.T) {
	a, ownerDir, _, _ := makeAgentWriteApp(t)
	now := time.Date(2026, 12, 8, 10, 0, 0, 0, time.Local)
	claudeJSON := filepath.Join(a.home, ".claude.json")
	if err := os.WriteFile(claudeJSON, []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	runAgentWrites(t, a, ownerDir, now)
	t1 := now.Add(time.Minute)
	writeAgentWriteEvent(t, ownerDir, record.OwnersFile, record.Event{T: t1, Ev: record.EvDelete, Path: claudeJSON})
	runAgentWrites(t, a, ownerDir, t1)
	writeAgentWriteEvent(t, ownerDir, record.OwnersFile, record.Event{T: t1, Ev: record.EvRename, Path: claudeJSON, Old: claudeJSON + ".tmp",
		Owner: &record.Owner{Session: &record.Session{Name: "split"}}})
	runAgentWrites(t, a, ownerDir, now.Add(2*time.Minute))
	if report := readAgentWriteReport(t, a, "2026-12-08"); strings.Contains(report, ".claude.json") {
		t.Fatalf("перезапись, разорванная между кругами, посчитана новой записью:\n%s", report)
	}
}

// Возврат 4, п. 1: в сводку — только запись, прожившая порог от создания. Временная запись
// (удалена через 10 минут) не попадает ни в одну версию сводки, прожившая порог — попадает.
func TestAgentWriteSummaryNeedsMinAge(t *testing.T) {
	a, ownerDir, varTmp, _ := makeAgentWriteApp(t)
	cfg := config.AgentWritesConfig{Mode: "log", MinAge: policy.Duration(30 * time.Minute)}
	run := func(now time.Time) {
		t.Helper()
		if _, err := a.agentWritesRoundWithOwners(now, cfg, nil, []string{ownerDir}); err != nil {
			t.Fatal(err)
		}
	}
	at := func(h, m int) time.Time { return time.Date(2026, 12, 8, h, m, 0, 0, time.Local) }
	run(at(10, 0))
	session := &record.Owner{Session: &record.Session{Name: "builder"}}
	short := filepath.Join(a.home, "go-build-short")
	long := filepath.Join(a.home, "long-lived")
	varShort := filepath.Join(varTmp, "var-short")
	varLong := filepath.Join(varTmp, "var-long")
	for _, p := range []string{short, long, varShort, varLong} {
		if err := os.Mkdir(p, 0700); err != nil {
			t.Fatal(err)
		}
	}
	for _, p := range []string{short, long} {
		writeAgentWriteEvent(t, ownerDir, record.OwnersFile, record.Event{T: at(10, 1), Ev: record.EvCreate, Path: p, Owner: session})
	}
	check := func(when string, want, omit []string) {
		t.Helper()
		report := readAgentWriteReport(t, a, "2026-12-08")
		for _, name := range want {
			if !strings.Contains(report, name) {
				t.Fatalf("%s: в сводке нет %q:\n%s", when, name, report)
			}
		}
		for _, name := range omit {
			if strings.Contains(report, name) {
				t.Fatalf("%s: в сводке временная или не дожившая до порога запись %q:\n%s", when, name, report)
			}
		}
	}
	all := []string{"go-build-short", "long-lived", "var-short", "var-long"}
	run(at(10, 5)) // /var/tmp-записи впервые видны в этом круге
	check("10:05", nil, all)
	if err := os.Remove(short); err != nil {
		t.Fatal(err)
	}
	writeAgentWriteEvent(t, ownerDir, record.OwnersFile, record.Event{T: at(10, 11), Ev: record.EvDelete, Path: short})
	if err := os.Remove(varShort); err != nil {
		t.Fatal(err)
	}
	run(at(10, 15))
	check("10:15", nil, all)
	run(at(10, 30))
	check("10:30", nil, all)
	run(at(10, 31))
	check("10:31", []string{"сессия Claude builder → long-lived"}, []string{"go-build-short", "var-short", "var-long"})
	run(at(10, 36))
	check("10:36", []string{"сессия Claude builder → long-lived", "→ нет → var-long"}, []string{"go-build-short", "var-short"})
}

// Возврат 4, п. 1: запись, созданная в 23:50 и дожившая до 00:20, — в сводку прошлого дня,
// которая дописывается после полуночи; удалённая в 00:00 — ни в одну.
func TestAgentWriteLateRecordMaturesIntoPreviousDay(t *testing.T) {
	a, ownerDir, _, _ := makeAgentWriteApp(t)
	cfg := config.AgentWritesConfig{Mode: "log", MinAge: policy.Duration(30 * time.Minute)}
	run := func(now time.Time) {
		t.Helper()
		if _, err := a.agentWritesRoundWithOwners(now, cfg, nil, []string{ownerDir}); err != nil {
			t.Fatal(err)
		}
	}
	run(time.Date(2026, 12, 7, 23, 40, 0, 0, time.Local))
	session := &record.Owner{Session: &record.Session{Name: "night"}}
	kept := filepath.Join(a.home, "late-kept")
	temp := filepath.Join(a.home, "late-temp")
	for _, p := range []string{kept, temp} {
		if err := os.Mkdir(p, 0700); err != nil {
			t.Fatal(err)
		}
		writeAgentWriteEvent(t, ownerDir, record.OwnersFile, record.Event{T: time.Date(2026, 12, 7, 23, 50, 0, 0, time.Local), Ev: record.EvCreate, Path: p, Owner: session})
	}
	run(time.Date(2026, 12, 7, 23, 55, 0, 0, time.Local))
	if report := readAgentWriteReport(t, a, "2026-12-07"); strings.Contains(report, "late-") {
		t.Fatalf("23:55: запись моложе порога уже в сводке:\n%s", report)
	}
	if err := os.Remove(temp); err != nil {
		t.Fatal(err)
	}
	writeAgentWriteEvent(t, ownerDir, record.OwnersFile, record.Event{T: time.Date(2026, 12, 8, 0, 0, 0, 0, time.Local), Ev: record.EvDelete, Path: temp})
	run(time.Date(2026, 12, 8, 0, 5, 0, 0, time.Local))
	if report := readAgentWriteReport(t, a, "2026-12-07"); strings.Contains(report, "late-") {
		t.Fatalf("00:05: запись моложе порога уже в сводке прошлого дня:\n%s", report)
	}
	run(time.Date(2026, 12, 8, 0, 20, 0, 0, time.Local))
	run(time.Date(2026, 12, 8, 0, 25, 0, 0, time.Local))
	report := readAgentWriteReport(t, a, "2026-12-07")
	if !strings.Contains(report, "сессия Claude night → late-kept") {
		t.Fatalf("запись 23:50, дожившая до 00:20, не дописана в сводку прошлого дня:\n%s", report)
	}
	if strings.Contains(report, "late-temp") {
		t.Fatalf("временная запись попала в сводку прошлого дня:\n%s", report)
	}
	if report := readAgentWriteReport(t, a, "2026-12-08"); strings.Contains(report, "late-") {
		t.Fatalf("вчерашняя запись попала в сводку нового дня:\n%s", report)
	}
	st, err := readAgentWritesState(filepath.Join(a.stateDir, "agent-writes", "state.json"))
	if err != nil || st.PrevDate != "" {
		t.Fatalf("сводка прошлого дня остаётся открытой после созревания: date=%q err=%v", st.PrevDate, err)
	}
}

// Возврат 4, п. 2: трекер не знал исходного файла переименования (переполнение очереди,
// перезапуск) и записал gone и create с тем же временем — это перезапись, а не новая запись.
func TestAgentWriteCreateAfterGoneSameTimeIsOverwrite(t *testing.T) {
	a, ownerDir, _, _ := makeAgentWriteApp(t)
	now := time.Date(2026, 12, 8, 10, 0, 0, 0, time.Local)
	claudeJSON := filepath.Join(a.home, ".claude.json")
	if err := os.WriteFile(claudeJSON, []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	runAgentWrites(t, a, ownerDir, now)
	t1 := now.Add(time.Minute)
	session := &record.Owner{Session: &record.Session{Name: "saver"}}
	writeAgentWriteEvent(t, ownerDir, record.OwnersFile, record.Event{T: t1, Ev: record.EvGone, Path: claudeJSON, Owner: session})
	writeAgentWriteEvent(t, ownerDir, record.OwnersFile, record.Event{T: t1, Ev: record.EvCreate, Path: claudeJSON, Owner: session})
	runAgentWrites(t, a, ownerDir, now.Add(2*time.Minute))
	if report := readAgentWriteReport(t, a, "2026-12-08"); strings.Contains(report, ".claude.json") {
		t.Fatalf("сохранение .claude.json (gone и create с тем же временем) посчитано новой записью:\n%s", report)
	}
}

// Возврат 4, п. 3: битый state.json откладывается в .bad, состояние засевается заново,
// в журнал — строка; сводка не останавливается.
func TestAgentWriteBrokenStateIsSetAsideAndReseeded(t *testing.T) {
	a, ownerDir, _, _ := makeAgentWriteApp(t)
	var logs strings.Builder
	a.log = slog.New(slog.NewTextHandler(&logs, nil))
	now := time.Date(2026, 12, 8, 10, 0, 0, 0, time.Local)
	statePath := filepath.Join(a.stateDir, "agent-writes", "state.json")
	if err := os.MkdirAll(filepath.Dir(statePath), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(statePath, []byte(`{"date":"2026-12-08","seen":`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := a.agentWritesRoundWithOwners(now, config.AgentWritesConfig{Mode: "log"}, nil, []string{ownerDir}); err != nil {
		t.Fatalf("битый state.json остановил сводку: %v", err)
	}
	if b, err := os.ReadFile(statePath + ".bad"); err != nil || string(b) != `{"date":"2026-12-08","seen":` {
		t.Fatalf("битый state.json не отложен в .bad: %q, %v", b, err)
	}
	st, err := readAgentWritesState(statePath)
	if err != nil || !st.Seeded {
		t.Fatalf("состояние не засеяно заново: %+v, %v", st, err)
	}
	if !strings.Contains(logs.String(), "state.json.bad") {
		t.Fatalf("в журнале нет строки об отложенном состоянии:\n%s", logs.String())
	}
	file := filepath.Join(a.home, "after-reseed")
	if err := os.WriteFile(file, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	writeAgentWriteEvent(t, ownerDir, record.OwnersFile, record.Event{T: now.Add(time.Minute), Ev: record.EvCreate, Path: file, Owner: &record.Owner{Session: &record.Session{Name: "reseed"}}})
	runAgentWrites(t, a, ownerDir, now.Add(2*time.Minute))
	if report := readAgentWriteReport(t, a, "2026-12-08"); !strings.Contains(report, "сессия Claude reseed → after-reseed") {
		t.Fatalf("после засева заново сводка не пишется:\n%s", report)
	}
}

func TestAgentWriteBrokenStateKeepsExistingDailyReport(t *testing.T) {
	a, ownerDir, _, _ := makeAgentWriteApp(t)
	a.log = slog.New(slog.DiscardHandler)
	now := time.Date(2026, 12, 8, 10, 0, 0, 0, time.Local)
	runAgentWrites(t, a, ownerDir, now)
	old := filepath.Join(a.home, "already-reported")
	if err := os.WriteFile(old, []byte("old"), 0600); err != nil {
		t.Fatal(err)
	}
	writeAgentWriteEvent(t, ownerDir, record.OwnersFile, record.Event{T: now.Add(time.Minute), Ev: record.EvCreate, Path: old, Owner: &record.Owner{Session: &record.Session{Name: "before-corruption"}}})
	runAgentWrites(t, a, ownerDir, now.Add(2*time.Minute))
	statePath := filepath.Join(a.stateDir, "agent-writes", "state.json")
	if err := os.WriteFile(statePath, []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	runAgentWrites(t, a, ownerDir, now.Add(3*time.Minute))
	if report := readAgentWriteReport(t, a, "2026-12-08"); !strings.Contains(report, "before-corruption → already-reported") {
		t.Fatalf("повторный засев затёр готовую сводку:\n%s", report)
	}
}

func TestAgentWritePendingDeleteCannotBeClaimedByRecreatedName(t *testing.T) {
	a, ownerDir, _, _ := makeAgentWriteApp(t)
	now := time.Date(2026, 12, 8, 10, 0, 0, 0, time.Local)
	path := filepath.Join(a.home, "deleted-then-foreign")
	run := func(at time.Time) {
		t.Helper()
		if _, err := a.agentWritesRoundWithOwners(at, config.AgentWritesConfig{Mode: "log", MinAge: policy.Duration(time.Hour)}, nil, []string{ownerDir}); err != nil {
			t.Fatal(err)
		}
	}
	run(now)
	if err := os.WriteFile(path, []byte("agent"), 0600); err != nil {
		t.Fatal(err)
	}
	writeAgentWriteEvent(t, ownerDir, record.OwnersFile, record.Event{T: now.Add(time.Minute), Ev: record.EvCreate, Path: path, Owner: &record.Owner{Session: &record.Session{Name: "creator"}}})
	run(now.Add(2 * time.Minute))
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	writeAgentWriteEvent(t, ownerDir, record.OwnersFile, record.Event{T: now.Add(3 * time.Minute), Ev: record.EvDelete, Path: path})
	if err := os.WriteFile(path, []byte("foreign"), 0600); err != nil {
		t.Fatal(err)
	}
	run(now.Add(4 * time.Minute))
	run(now.Add(2 * time.Hour))
	if report := readAgentWriteReport(t, a, "2026-12-08"); strings.Contains(report, "deleted-then-foreign") {
		t.Fatalf("удалённое ожидание приписало агенту чужое пересоздание:\n%s", report)
	}
}

func TestAgentWriteOlderOpenDaySurvivesAnotherDateChange(t *testing.T) {
	a, ownerDir, _, _ := makeAgentWriteApp(t)
	cfg := config.AgentWritesConfig{Mode: "log", MinAge: policy.Duration(12 * time.Hour)}
	run := func(at time.Time) {
		t.Helper()
		if _, err := a.agentWritesRoundWithOwners(at, cfg, nil, []string{ownerDir}); err != nil {
			t.Fatal(err)
		}
	}
	day1 := time.Date(2026, 12, 7, 23, 50, 0, 0, time.Local)
	run(day1)
	path := filepath.Join(a.home, "old-day-pending")
	if err := os.WriteFile(path, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	writeAgentWriteEvent(t, ownerDir, record.OwnersFile, record.Event{T: day1.Add(time.Minute), Ev: record.EvCreate, Path: path, Owner: &record.Owner{Session: &record.Session{Name: "old-day"}}})
	run(day1.Add(2 * time.Minute))
	run(time.Date(2026, 12, 8, 0, 5, 0, 0, time.Local))
	run(time.Date(2026, 12, 9, 0, 5, 0, 0, time.Local))
	if report := readAgentWriteReport(t, a, "2026-12-07"); !strings.Contains(report, "old-day-pending") {
		t.Fatalf("смена даты затёрла ещё открытую сводку прошлого дня:\n%s", report)
	}
}

func TestMatureAgentWritesUsesLstatForDanglingSymlink(t *testing.T) {
	path := filepath.Join(t.TempDir(), "dangling")
	if err := os.Symlink(filepath.Join(filepath.Dir(path), "missing-target"), path); err != nil {
		t.Fatal(err)
	}
	st := agentWritesState{Pending: []agentWritePending{{agentWriteOccurrence: agentWriteOccurrence{Path: path, Creator: "test"}, T: time.Unix(1, 0)}}}
	got := matureAgentWrites(&st, time.Unix(2, 0), 0)
	if len(got) != 1 || got[0].Path != path {
		t.Fatalf("dangling symlink was not treated as present: writes=%+v pending=%+v", got, st.Pending)
	}
}

func TestAgentWriteExcludesClaudeCodeConfigSwapFiles(t *testing.T) {
	a, ownerDir, _, _ := makeAgentWriteApp(t)
	now := time.Date(2026, 12, 8, 10, 0, 0, 0, time.Local)
	runAgentWrites(t, a, ownerDir, now)
	owner := &record.Owner{Session: &record.Session{Name: "shop-master"}}
	for _, name := range []string{".claude.json", ".claude.json.backup", ".claude.json.tmp"} {
		path := filepath.Join(a.home, name)
		if err := os.WriteFile(path, []byte("{}"), 0600); err != nil {
			t.Fatal(err)
		}
		writeAgentWriteEvent(t, ownerDir, record.OwnersFile, record.Event{T: now.Add(time.Minute), Ev: record.EvCreate, Path: path, Owner: owner})
	}
	runAgentWrites(t, a, ownerDir, now.Add(2*time.Minute))
	if report := readAgentWriteReport(t, a, "2026-12-08"); strings.Contains(report, ".claude.json") {
		t.Fatalf("Claude Code settings swap noise was reported:\n%s", report)
	}
}

// Записи вчерашнего и позапрошлого дня, дозревшие за простой демона, попадают каждая в свою сводку.
func TestAgentWriteTwoDaysRipenedWhileStopped(t *testing.T) {
	a, ownerDir, _, _ := makeAgentWriteApp(t)
	cfg := config.AgentWritesConfig{Mode: "log", MinAge: policy.Duration(12 * time.Hour)}
	run := func(at time.Time) {
		t.Helper()
		if _, err := a.agentWritesRoundWithOwners(at, cfg, nil, []string{ownerDir}); err != nil {
			t.Fatal(err)
		}
	}
	write := func(name string, at time.Time) {
		t.Helper()
		path := filepath.Join(a.home, name)
		if err := os.WriteFile(path, []byte("x"), 0600); err != nil {
			t.Fatal(err)
		}
		writeAgentWriteEvent(t, ownerDir, record.OwnersFile, record.Event{T: at, Ev: record.EvCreate, Path: path, Owner: &record.Owner{Session: &record.Session{Name: "s"}}})
		run(at.Add(time.Minute))
	}
	day := time.Date(2026, 12, 7, 23, 50, 0, 0, time.Local)
	run(day)
	write("first-day", day.Add(time.Minute))
	write("second-day", day.Add(15*time.Minute)) // 08.12 00:05, первый день ещё открыт
	run(day.AddDate(0, 0, 2))                    // 09.12 23:50 после простоя
	for date, name := range map[string]string{"2026-12-07": "first-day", "2026-12-08": "second-day"} {
		if report := readAgentWriteReport(t, a, date); !strings.Contains(report, name) {
			t.Errorf("сводка %s без %s:\n%s", date, name, report)
		}
	}
}

// Сводка дня, в который состояние потеряно, остаётся целой и после полуночи, пока открыта как прошлая.
func TestAgentWriteKeptReportSurvivesMidnight(t *testing.T) {
	a, ownerDir, _, _ := makeAgentWriteApp(t)
	report := filepath.Join(a.stateDir, "agent-writes", "2026-12-08.md")
	if err := os.MkdirAll(filepath.Dir(report), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(report, []byte("# Записи\nдо сбоя → запись\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := config.AgentWritesConfig{Mode: "log", MinAge: policy.Duration(time.Hour)}
	late := time.Date(2026, 12, 8, 23, 50, 0, 0, time.Local)
	path := filepath.Join(a.home, "late")
	for i, at := range []time.Time{late, late.Add(5 * time.Minute), late.Add(15 * time.Minute), late.Add(20 * time.Minute), late.Add(2 * time.Hour)} {
		if i == 1 {
			if err := os.WriteFile(path, []byte("x"), 0600); err != nil {
				t.Fatal(err)
			}
			writeAgentWriteEvent(t, ownerDir, record.OwnersFile, record.Event{T: at.Add(-time.Minute), Ev: record.EvCreate, Path: path, Owner: &record.Owner{Session: &record.Session{Name: "s"}}})
		}
		if _, err := a.agentWritesRoundWithOwners(at, cfg, nil, []string{ownerDir}); err != nil {
			t.Fatal(err)
		}
	}
	got := readAgentWriteReport(t, a, "2026-12-08")
	if !strings.Contains(got, "до сбоя → запись") || !strings.Contains(got, "late") {
		t.Fatalf("сводка дня сбоя: %s", got)
	}
}

// Удаление и чужое пересоздание за один круг снимают запись, перезапись переименованием поверх живой — нет.
func TestAgentWritesPendingDeleteAndOverwrite(t *testing.T) {
	root := t.TempDir()
	at := time.Date(2026, 12, 8, 10, 0, 0, 0, time.Local)
	agent := &record.Owner{Session: &record.Session{Name: "s"}}
	foreign, rewritten := filepath.Join(root, "foreign"), filepath.Join(root, "rewritten")
	st := agentWritesState{Pending: []agentWritePending{{agentWriteOccurrence: agentWriteOccurrence{Path: rewritten, Creator: "s"}, T: at}}, Present: []string{rewritten}}
	out := agentWritesFromEvents([]record.Event{
		{T: at.Add(time.Minute), Ev: record.EvCreate, Path: foreign, Owner: agent},
		{T: at.Add(2 * time.Minute), Ev: record.EvDelete, Path: foreign},
		{T: at.Add(3 * time.Minute), Ev: record.EvCreate, Path: foreign},
		{T: at.Add(4 * time.Minute), Ev: record.EvDelete, Path: rewritten},
		{T: at.Add(4 * time.Minute), Ev: record.EvRename, Path: rewritten, Old: rewritten + ".tmp"},
	}, &st, []string{root}, t.TempDir(), t.TempDir(), nil)
	got := addAgentWritePending(st.Pending, out)
	if len(got) != 1 || got[0].Path != rewritten || !got[0].T.Equal(at) {
		t.Fatalf("ждут %+v, нужна только перезаписанная с прежним временем", got)
	}
}
