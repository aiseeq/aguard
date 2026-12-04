package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/orphans"
	"github.com/aiseeq/akit/proc"
	"github.com/aiseeq/akit/session"
)

func TestOrphansRoundUsesFakeProcAndClockForProgressWindow(t *testing.T) {
	a := quietTestApp(t)
	a.procDir, a.cgroupDir = t.TempDir(), t.TempDir()
	if err := os.MkdirAll(a.dir("orphans"), 0o700); err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1_800_000_000, 0)
	awake := 6 * time.Hour
	root := &proc.Proc{Pid: 12345, UID: os.Getuid(), Session: 555, SessionID: "dead-session", Comm: "worker", Start: 77, StartRaw: "77", StartAt: now.Add(-2 * time.Hour)}
	writeFakeProcFile(t, filepath.Join(a.procDir, "stat"), "btime 1000000000\n")
	writeFakeProcFile(t, filepath.Join(a.procDir, "locks"), "")
	writeFakeProcFile(t, filepath.Join(a.procDir, "12345", "stat"), fakeProcStat(12345, 77, 100, 100))
	writeFakeProcFile(t, filepath.Join(a.procDir, "12345", "io"), "rchar: 10\nwchar: 20\n")
	a.orphansNow = func() time.Time { return now }
	a.orphansAwake = func() time.Duration { return awake }
	a.orphansSnapshot = func(_ string, _ int, at time.Time) (*proc.Snapshot, error) {
		return &proc.Snapshot{Now: at, Procs: map[int]*proc.Proc{root.Pid: root}}, nil
	}
	cfg := orphans.Default(a.home)
	seenAt := now.Add(-5 * time.Hour)
	st := &orphans.State{Seen: map[string]time.Time{(orphans.SessionKey{Pid: 555, ID: "dead-session"}).String(): seenAt}}
	if err := st.Save(a.orphansState()); err != nil {
		t.Fatal(err)
	}
	if err := a.orphansRound(t.Context(), &cfg, false); err != nil {
		t.Fatal(err)
	}
	loaded, err := orphans.LoadState(a.orphansState())
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := loaded.Windows["12345@77"]; !ok {
		t.Fatal("первый проход не создал базу окна")
	}
	// Стенные часы ушли на час вперёд, бодрствования 5 минут: окно не закрыто.
	now = now.Add(time.Hour)
	awake += 5 * time.Minute
	if err := a.orphansRound(t.Context(), &cfg, false); err != nil {
		t.Fatal(err)
	}
	if early, err := os.ReadFile(a.orphansJournal()); err == nil && strings.Contains(string(early), "снял бы") {
		t.Fatalf("окно закрыто по стенным часам, а не по бодрствованию: %q", early)
	}
	now = now.Add(time.Hour)
	awake += time.Hour
	if err := a.orphansRound(t.Context(), &cfg, false); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(a.orphansJournal())
	if err != nil || !strings.Contains(string(b), "снял бы") {
		t.Fatalf("час без прироста не достиг Reap: %q, %v", b, err)
	}
}

func busyOrphanFixture(t *testing.T) (*app, *orphans.Config, []orphans.Tree, map[string]orphans.SessionInfo, orphans.State, time.Time) {
	t.Helper()
	a := quietTestApp(t)
	if err := os.MkdirAll(a.dir("orphans"), 0o700); err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1_800_000_000, 0)
	p := &proc.Proc{Pid: 12345, Comm: "worker", Args: "worker --busy", StartAt: now.Add(-2 * time.Hour), StartRaw: "123"}
	tree := orphans.Tree{Root: p, Members: []*proc.Proc{p}, Session: orphans.SessionKey{Pid: 555, ID: "dead-session"}, Verdict: orphans.Busy}
	cfg := &orphans.Config{Lead: "lead"}
	state := orphans.State{
		Busy:       map[string]time.Time{},
		LastWindow: map[string]orphans.WindowResult{tree.RootKey(): {At: now, Progress: "yes", CPU: 60, IO: 2 << 20}},
	}
	return a, cfg, []orphans.Tree{tree}, map[string]orphans.SessionInfo{}, state, now
}

func TestOrphansBusyActRepeatsAfter24Hours(t *testing.T) {
	a, cfg, trees, info, state, now := busyOrphanFixture(t)
	sock, received := quietListener(t)
	alive := map[string]session.Info{"lead": {Pid: 44, Name: "lead", SocketPath: sock}}
	a.orphansBusyAct(cfg, trees, info, alive, &state, now)
	if !state.Busy[trees[0].RootKey()].Equal(now) {
		t.Fatal("успешная доставка не отмечена")
	}
	if msg := <-received; !strings.Contains(msg, "kill -TERM 12345") || !strings.Contains(msg, "прирост за окно") {
		t.Fatalf("неполное письмо: %s", msg)
	}
	// У 23-часового срока активный получатель подтверждает, что отправки нет.
	sock, early := quietListener(t)
	alive["lead"] = session.Info{Pid: 44, Name: "lead", SocketPath: sock}
	a.orphansBusyAct(cfg, trees, info, alive, &state, now.Add(23*time.Hour))
	if !state.Busy[trees[0].RootKey()].Equal(now) {
		t.Fatal("письмо повторилось раньше 24 часов")
	}
	select {
	case msg := <-early:
		t.Fatalf("лишнее письмо через 23 часа: %s", msg)
	case <-time.After(20 * time.Millisecond):
	}
	sock, received = quietListener(t)
	alive["lead"] = session.Info{Pid: 44, Name: "lead", SocketPath: sock}
	a.orphansBusyAct(cfg, trees, info, alive, &state, now.Add(24*time.Hour))
	if !state.Busy[trees[0].RootKey()].Equal(now.Add(24 * time.Hour)) {
		t.Fatal("письмо через 24 часа не отмечено")
	}
	<-received
}

func TestOrphansBusyActRetriesDeliveryErrorWithoutJournalOrMark(t *testing.T) {
	a, cfg, trees, info, state, now := busyOrphanFixture(t)
	missing := filepath.Join(t.TempDir(), "missing.sock")
	alive := map[string]session.Info{"lead": {Pid: 44, Name: "lead", SocketPath: missing}}
	a.orphansBusyAct(cfg, trees, info, alive, &state, now)
	if !state.Busy[trees[0].RootKey()].IsZero() {
		t.Fatal("ошибка доставки отметила уведомление")
	}
	if _, err := os.Stat(a.orphansJournal()); !os.IsNotExist(err) {
		t.Fatalf("ошибка доставки записала журнал: %v", err)
	}
	sock, received := quietListener(t)
	alive["lead"] = session.Info{Pid: 44, Name: "lead", SocketPath: sock}
	a.orphansBusyAct(cfg, trees, info, alive, &state, now.Add(time.Minute))
	if state.Busy[trees[0].RootKey()].IsZero() {
		t.Fatal("повторная доставка не отметилась")
	}
	<-received
	b, err := os.ReadFile(a.orphansJournal())
	if err != nil || !strings.Contains(string(b), "работает, не снял") {
		t.Fatalf("нет записи успешного повтора: %q, %v", b, err)
	}
}

func TestOrphansBusyMessageSaysUnknownProgress(t *testing.T) {
	_, _, trees, _, _, now := busyOrphanFixture(t)
	msg := busyMessage(&trees[0], now, orphans.WindowResult{Progress: "unknown"}, "~/work")
	if !strings.Contains(msg, "прогресс неизвестен") || strings.Contains(msg, "дерево работает") {
		t.Fatalf("неверное начало письма для неизвестного замера: %s", msg)
	}
}

func TestOrphansLockWaitBusyMessageDefersToMaster(t *testing.T) {
	_, _, trees, _, _, now := busyOrphanFixture(t)
	trees[0].Reason = "ждёт замка"
	msg := busyMessage(&trees[0], now, orphans.WindowResult{}, "~/work")
	if !strings.Contains(msg, "ждёт замка, снимать — решение мастера") {
		t.Fatalf("письмо о замке не передаёт решение мастеру: %s", msg)
	}
	if action := busyAction(&trees[0], orphans.WindowResult{}); action != "ждёт замка, снимать — решение мастера" {
		t.Fatalf("строка журнала: %q", action)
	}
}

func TestOrphansBusyObserveLogsAndMarksWithoutEmail(t *testing.T) {
	a, cfg, trees, info, state, now := busyOrphanFixture(t)
	sock, received := quietListener(t)
	alive := map[string]session.Info{"lead": {Pid: 44, Name: "lead", SocketPath: sock}}
	a.orphansBusyObserve(cfg, trees, info, alive, &state, now)
	if !state.Busy[trees[0].RootKey()].Equal(now) {
		t.Fatal("observe не отметил строку")
	}
	select {
	case msg := <-received:
		t.Fatalf("observe отправил письмо: %s", msg)
	case <-time.After(20 * time.Millisecond):
	}
	b, err := os.ReadFile(a.orphansJournal())
	if err != nil || !strings.Contains(string(b), "работает, не снял") {
		t.Fatalf("нет строки observe: %q, %v", b, err)
	}
}

func TestOrphansRoundObserveBusyDoesNotSendEmail(t *testing.T) {
	a := quietTestApp(t)
	a.procDir, a.cgroupDir = t.TempDir(), t.TempDir()
	if err := os.MkdirAll(a.dir("orphans"), 0o700); err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1_800_000_000, 0)
	awake := 20 * time.Hour
	p := &proc.Proc{Pid: 12345, UID: os.Getuid(), Session: 555, SessionID: "dead-session", Comm: "worker", Start: 77, StartRaw: "77", StartAt: now.Add(-2 * time.Hour), Args: "worker --busy"}
	writeFakeProcFile(t, filepath.Join(a.procDir, "stat"), "btime 1000000000\n")
	writeFakeProcFile(t, filepath.Join(a.procDir, "locks"), "")
	writeFakeProcFile(t, filepath.Join(a.procDir, "12345", "stat"), fakeProcStat(12345, 77, 5000, 0))
	writeFakeProcFile(t, filepath.Join(a.procDir, "12345", "io"), "rchar: 0\nwchar: 0\n")
	a.orphansNow = func() time.Time { return now }
	a.orphansAwake = func() time.Duration { return awake }
	a.orphansSnapshot = func(_ string, _ int, at time.Time) (*proc.Snapshot, error) {
		return &proc.Snapshot{Now: at, Procs: map[int]*proc.Proc{p.Pid: p}}, nil
	}
	a.orphansAlive = func() (map[string]session.Info, error) {
		return map[string]session.Info{"lead": {Pid: 44, Name: "lead", SocketPath: "unused"}}, nil
	}
	sent := 0
	a.orphansBusySend = func(session.Info, bool, string) error {
		sent++
		return nil
	}
	cfg := orphans.Default(a.home)
	cfg.Mode, cfg.Lead = orphans.ModeObserve, "lead"
	rootKey := "12345@77"
	state := &orphans.State{
		Seen:    map[string]time.Time{(orphans.SessionKey{Pid: 555, ID: "dead-session"}).String(): now.Add(-5 * time.Hour)},
		Windows: map[string]orphans.WindowBase{rootKey: {At: now.Add(-time.Hour), Awake: awake - time.Hour, Known: true, Counters: map[string]orphans.Counters{"12345@77": {}}}},
	}
	if err := state.Save(a.orphansState()); err != nil {
		t.Fatal(err)
	}
	if err := a.orphansRound(t.Context(), &cfg, false); err != nil {
		t.Fatal(err)
	}
	if sent != 0 {
		t.Fatalf("observe вызвал посыльщика %d раз", sent)
	}
	loaded, err := orphans.LoadState(a.orphansState())
	if err != nil || !loaded.Busy[rootKey].Equal(now) {
		t.Fatalf("отметка observe: %v, %v", loaded, err)
	}
	b, err := os.ReadFile(a.orphansJournal())
	if err != nil || !strings.Contains(string(b), "работает, не снял") {
		t.Fatalf("нет строки observe Busy: %q, %v", b, err)
	}
}
