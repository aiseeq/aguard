package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/orphans"
	"github.com/aiseeq/akit/v2/proc"
	"github.com/aiseeq/akit/v2/session"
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

func TestGraftIdentityIsRefreshedAfterBinaryReplacement(t *testing.T) {
	binDir, procRoot, home := t.TempDir(), t.TempDir(), t.TempDir()
	graftPath := filepath.Join(binDir, "graft")
	if err := os.WriteFile(graftPath, []byte("old graft"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir)
	first, err := currentGraftExecutable()
	if err != nil {
		t.Fatal(err)
	}
	hardlink := filepath.Join(binDir, "renamed-worker")
	if err := os.Link(graftPath, hardlink); err != nil {
		t.Fatal(err)
	}
	newBinary := filepath.Join(binDir, "graft.new")
	if err := os.WriteFile(newBinary, []byte("new graft"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(newBinary, graftPath); err != nil {
		t.Fatal(err)
	}
	current, err := currentGraftExecutable()
	if err != nil {
		t.Fatal(err)
	}
	if first.Inode == current.Inode && first.Device == current.Device {
		t.Fatal("PATH lookup retained the replaced graft inode")
	}
	identityApp := &app{graftExecutable: currentGraftExecutable, graftIdentities: []orphans.GraftIdentity{{Device: first.Device, Inode: first.Inode}}}
	refreshed, err := identityApp.refreshGraftExecutable()
	if err != nil {
		t.Fatal(err)
	}
	if len(refreshed.Seen) != 2 || refreshed.Seen[0] != (orphans.GraftIdentity{Device: first.Device, Inode: first.Inode}) || refreshed.Seen[1] != (orphans.GraftIdentity{Device: current.Device, Inode: current.Inode}) {
		t.Fatalf("PATH refresh did not retain both graft identities: %+v", refreshed.Seen)
	}
	if err := os.MkdirAll(filepath.Join(procRoot, "72", "fd"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(hardlink, filepath.Join(procRoot, "72", "exe")); err != nil {
		t.Fatal(err)
	}
	current.Seen = []orphans.GraftIdentity{{Device: first.Device, Inode: first.Inode}}
	_, unknown, err := orphans.ReadGraftWaitState(procRoot, home, current)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := unknown[72]; !ok {
		t.Fatalf("new hardlinked graft was not recognized by refreshed identity: %v", unknown)
	}
	p := &proc.Proc{Pid: 72, StartRaw: "72"}
	trees := []orphans.Tree{{Root: p, Members: []*proc.Proc{p}, Verdict: orphans.Reap}}
	snapshot := orphans.LockSnapshot{}
	snapshot.AddUnknownGraftWaiters(unknown)
	state := &orphans.State{}
	snapshot.Apply(trees, state, nil, time.Unix(1_800_000_000, 0), time.Hour, time.Hour, "test-boot")
	snapshot.Apply(trees, state, nil, time.Unix(1_800_000_000, 0).Add(time.Hour), 2*time.Hour, time.Hour, "test-boot")
	if trees[0].Verdict != orphans.Busy {
		t.Fatalf("new graft wait could be stopped after quiet window: %+v", trees[0])
	}
	a := quietTestApp(t)
	a.procDir, a.cgroupDir = procRoot, t.TempDir()
	if err := os.MkdirAll(a.dir("orphans"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(procRoot, "72", "fd"), 0o700); err != nil {
		t.Fatal(err)
	}
	writeFakeProcFile(t, filepath.Join(procRoot, "stat"), "btime 1000000000\n")
	writeFakeProcFile(t, filepath.Join(procRoot, "locks"), "")
	writeFakeProcFile(t, filepath.Join(procRoot, "72", "stat"), fakeProcStat(72, 77, 0, 0))
	writeFakeProcFile(t, filepath.Join(procRoot, "72", "io"), "rchar: 0\nwchar: 0\n")
	now := time.Unix(1_800_000_000, 0)
	p = &proc.Proc{Pid: 72, UID: os.Getuid(), Session: 555, SessionID: "dead-session", Comm: "worker", Start: 77, StartRaw: "77", StartAt: now.Add(-3 * time.Hour)}
	a.orphansNow = func() time.Time { return now }
	a.orphansAwake = func() time.Duration { return 2 * time.Hour }
	a.orphansSnapshot = func(_ string, _ int, at time.Time) (*proc.Snapshot, error) {
		return &proc.Snapshot{Now: at, Procs: map[int]*proc.Proc{72: p}}, nil
	}
	a.orphansAlive = func() (map[string]session.Info, error) { return map[string]session.Info{}, nil }
	a.graftExecutable = currentGraftExecutable
	a.graftIdentities = []orphans.GraftIdentity{{Device: first.Device, Inode: first.Inode}}
	key := "72@77"
	state = &orphans.State{
		Seen:    map[string]time.Time{(orphans.SessionKey{Pid: 555, ID: "dead-session"}).String(): now.Add(-4 * time.Hour)},
		Windows: map[string]orphans.WindowBase{key: {At: now.Add(-2 * time.Hour), Awake: time.Hour, BootID: "test-boot", Known: true, Counters: map[string]orphans.Counters{key: {}}}},
	}
	if err := state.Save(a.orphansState()); err != nil {
		t.Fatal(err)
	}
	stops := 0
	a.orphansStop = func(context.Context, []*orphans.Tree, time.Duration, string) []orphans.Outcome { stops++; return nil }
	cfg := orphans.Default(a.home)
	cfg.Mode = orphans.ModeAct
	planned := orphans.Plan(&proc.Snapshot{Now: now, Procs: map[int]*proc.Proc{72: p}}, &cfg, state.Seen)
	if len(planned) != 1 || planned[0].Verdict != orphans.Reap {
		t.Fatalf("act fixture does not produce a reap candidate: %+v", planned)
	}
	if err := a.orphansRound(t.Context(), &cfg, false); err != nil {
		t.Fatal(err)
	}
	if stops != 0 {
		t.Fatalf("act called Stop %d times for the replaced graft inode", stops)
	}
	acted, err := orphans.LoadState(a.orphansState())
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := acted.LockSince[key]; !ok {
		t.Fatalf("replaced graft did not enter the graft-wait window: %+v", acted)
	}
}

func TestOrphansActUsesSeenGraftIdentityWhenPATHLookupFails(t *testing.T) {
	binDir, procRoot := t.TempDir(), t.TempDir()
	graftPath := filepath.Join(binDir, "graft")
	if err := os.WriteFile(graftPath, []byte("old graft"), 0o700); err != nil {
		t.Fatal(err)
	}
	hardlink := filepath.Join(binDir, "renamed-worker")
	if err := os.Link(graftPath, hardlink); err != nil {
		t.Fatal(err)
	}
	identity, err := orphans.IdentifyGraftExecutable(graftPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(procRoot, "73", "fd"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(hardlink, filepath.Join(procRoot, "73", "exe")); err != nil {
		t.Fatal(err)
	}

	a := quietTestApp(t)
	a.procDir, a.cgroupDir = procRoot, t.TempDir()
	if err := os.MkdirAll(a.dir("orphans"), 0o700); err != nil {
		t.Fatal(err)
	}
	writeFakeProcFile(t, filepath.Join(procRoot, "stat"), "btime 1000000000\n")
	writeFakeProcFile(t, filepath.Join(procRoot, "locks"), "")
	writeFakeProcFile(t, filepath.Join(procRoot, "73", "stat"), fakeProcStat(73, 77, 0, 0))
	writeFakeProcFile(t, filepath.Join(procRoot, "73", "io"), "rchar: 0\nwchar: 0\n")
	now := time.Unix(1_800_000_000, 0)
	p := &proc.Proc{Pid: 73, UID: os.Getuid(), Session: 555, SessionID: "dead-session", Comm: "worker", Start: 77, StartRaw: "77", StartAt: now.Add(-3 * time.Hour)}
	a.orphansNow = func() time.Time { return now }
	a.orphansAwake = func() time.Duration { return 2 * time.Hour }
	a.orphansSnapshot = func(_ string, _ int, at time.Time) (*proc.Snapshot, error) {
		return &proc.Snapshot{Now: at, Procs: map[int]*proc.Proc{73: p}}, nil
	}
	a.orphansAlive = func() (map[string]session.Info, error) { return map[string]session.Info{}, nil }
	first := orphans.GraftIdentity{Device: identity.Device, Inode: identity.Inode}
	a.graftIdentities = []orphans.GraftIdentity{first}
	for i := 1; i < 16; i++ {
		a.graftIdentities = append(a.graftIdentities, orphans.GraftIdentity{Device: uint64(i + 100), Inode: uint64(i + 200)})
	}
	second := a.graftIdentities[1]
	newest := orphans.GraftIdentity{Device: 999, Inode: 1000}
	identities := []orphans.GraftExecutable{
		{Device: first.Device, Inode: first.Inode, Valid: true},
		{Device: newest.Device, Inode: newest.Inode, Valid: true},
	}
	a.graftExecutable = func() (orphans.GraftExecutable, error) {
		if len(identities) > 0 {
			current := identities[0]
			identities = identities[1:]
			return current, nil
		}
		return orphans.GraftExecutable{}, errors.New("graft missing from PATH")
	}
	if _, err := a.refreshGraftExecutable(); err != nil {
		t.Fatal(err)
	}
	if got := a.graftIdentities[len(a.graftIdentities)-1]; got != first {
		t.Fatalf("reobserved graft identity was not moved to newest position: last=%+v", got)
	}
	if _, err := a.refreshGraftExecutable(); err != nil {
		t.Fatal(err)
	}
	if slices.Contains(a.graftIdentities, second) || !slices.Contains(a.graftIdentities, first) {
		t.Fatalf("new observation did not evict the least recently observed inode: %+v", a.graftIdentities)
	}
	key := "73@77"
	state := &orphans.State{
		Seen:    map[string]time.Time{(orphans.SessionKey{Pid: 555, ID: "dead-session"}).String(): now.Add(-4 * time.Hour)},
		Windows: map[string]orphans.WindowBase{key: {At: now.Add(-2 * time.Hour), Awake: time.Hour, BootID: "test-boot", Known: true, Counters: map[string]orphans.Counters{key: {}}}},
	}
	if err := state.Save(a.orphansState()); err != nil {
		t.Fatal(err)
	}
	stops := 0
	a.orphansStop = func(context.Context, []*orphans.Tree, time.Duration, string) []orphans.Outcome { stops++; return nil }
	cfg := orphans.Default(a.home)
	cfg.Mode = orphans.ModeAct
	planned := orphans.Plan(&proc.Snapshot{Now: now, Procs: map[int]*proc.Proc{73: p}}, &cfg, state.Seen)
	if len(planned) != 1 || planned[0].Verdict != orphans.Reap {
		t.Fatalf("act fixture does not produce a reap candidate: %+v", planned)
	}
	if err := a.orphansRound(t.Context(), &cfg, false); err != nil {
		t.Fatal(err)
	}
	if stops != 0 {
		t.Fatalf("act called Stop %d times after PATH lookup failed for a seen graft", stops)
	}
	acted, err := orphans.LoadState(a.orphansState())
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := acted.LockSince[key]; !ok {
		t.Fatalf("seen graft was not protected by unknown-wait window: %+v", acted)
	}
}

func TestOrphansRoundRemembersGraftIdentityWithoutOrphanTrees(t *testing.T) {
	binDir, procRoot := t.TempDir(), t.TempDir()
	graftPath := filepath.Join(binDir, "graft")
	if err := os.WriteFile(graftPath, []byte("graft B"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir)
	identityB, err := orphans.IdentifyGraftExecutable(graftPath)
	if err != nil {
		t.Fatal(err)
	}
	hardlinkB := filepath.Join(binDir, "renamed-worker")
	if err := os.Link(graftPath, hardlinkB); err != nil {
		t.Fatal(err)
	}

	a := quietTestApp(t)
	a.procDir, a.cgroupDir = procRoot, t.TempDir()
	if err := os.MkdirAll(a.dir("orphans"), 0o700); err != nil {
		t.Fatal(err)
	}
	writeFakeProcFile(t, filepath.Join(procRoot, "stat"), "btime 1000000000\n")
	writeFakeProcFile(t, filepath.Join(procRoot, "locks"), "")
	now := time.Unix(1_800_000_000, 0)
	a.orphansNow = func() time.Time { return now }
	a.orphansAwake = func() time.Duration { return 2 * time.Hour }
	empty := true
	var p *proc.Proc
	a.orphansSnapshot = func(_ string, _ int, at time.Time) (*proc.Snapshot, error) {
		if empty {
			return &proc.Snapshot{Now: at, Procs: map[int]*proc.Proc{}}, nil
		}
		return &proc.Snapshot{Now: at, Procs: map[int]*proc.Proc{74: p}}, nil
	}
	a.graftExecutable = currentGraftExecutable
	if err := a.orphansRound(t.Context(), &orphans.Config{}, false); err != nil {
		t.Fatal(err)
	}
	if len(a.graftIdentities) != 1 || a.graftIdentities[0] != (orphans.GraftIdentity{Device: identityB.Device, Inode: identityB.Inode}) {
		t.Fatalf("empty-tree pass did not record graft B: %+v", a.graftIdentities)
	}

	if err := os.WriteFile(filepath.Join(binDir, "graft.new"), []byte("graft C"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(binDir, "graft.new"), graftPath); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(procRoot, "74", "fd"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(hardlinkB, filepath.Join(procRoot, "74", "exe")); err != nil {
		t.Fatal(err)
	}
	writeFakeProcFile(t, filepath.Join(procRoot, "74", "stat"), fakeProcStat(74, 78, 0, 0))
	writeFakeProcFile(t, filepath.Join(procRoot, "74", "io"), "rchar: 0\nwchar: 0\n")
	p = &proc.Proc{Pid: 74, UID: os.Getuid(), Session: 556, SessionID: "dead-session-B", Comm: "worker", Start: 78, StartRaw: "78", StartAt: now.Add(-3 * time.Hour)}
	empty = false
	key := "74@78"
	state := &orphans.State{
		Seen:    map[string]time.Time{(orphans.SessionKey{Pid: 556, ID: "dead-session-B"}).String(): now.Add(-4 * time.Hour)},
		Windows: map[string]orphans.WindowBase{key: {At: now.Add(-2 * time.Hour), Awake: time.Hour, BootID: "test-boot", Known: true, Counters: map[string]orphans.Counters{key: {}}}},
	}
	if err := state.Save(a.orphansState()); err != nil {
		t.Fatal(err)
	}
	stops := 0
	a.orphansStop = func(context.Context, []*orphans.Tree, time.Duration, string) []orphans.Outcome { stops++; return nil }
	cfg := orphans.Default(a.home)
	cfg.Mode = orphans.ModeAct
	if err := a.orphansRound(t.Context(), &cfg, false); err != nil {
		t.Fatal(err)
	}
	if stops != 0 {
		t.Fatalf("act called Stop %d times for graft B after graft C replaced PATH binary", stops)
	}
	if len(a.graftIdentities) != 2 {
		t.Fatalf("second pass did not retain B and record C: %+v", a.graftIdentities)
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
	if msg := <-received; !strings.Contains(msg, "kill -TERM 12345") || !strings.Contains(msg, "прирост за окно") ||
		!strings.Contains(msg, "делает пользователь") || strings.Contains(msg, "Снимите после разбора") {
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

func TestOrphansBusyReasonChangeWithinLockWaitDoesNotRepeat(t *testing.T) {
	a, cfg, trees, info, state, now := busyOrphanFixture(t)
	trees[0].Reason = orphans.ReasonLockWait
	sent := 0
	a.orphansBusySend = func(session.Info, bool, string) error { sent++; return nil }
	alive := map[string]session.Info{"lead": {Pid: 44, Name: "lead", SocketPath: "alive"}}
	a.orphansBusyAct(cfg, trees, info, alive, &state, now)
	trees[0].Reason = orphans.ReasonLockUnknown // /proc/locks failed, then recovered
	a.orphansBusyAct(cfg, trees, info, alive, &state, now.Add(10*time.Minute))
	trees[0].Reason = orphans.ReasonLockWait
	a.orphansBusyAct(cfg, trees, info, alive, &state, now.Add(20*time.Minute))
	if sent != 1 {
		t.Fatalf("смена причины внутри ожидания дала %d писем, ожидалось одно", sent)
	}
}

func TestOrphansBusyProgressUnknownToGraftUnknownSharesDailyLimit(t *testing.T) {
	a, cfg, trees, info, state, now := busyOrphanFixture(t)
	trees[0].Reason = "прогресс неизвестен"
	state.LastWindow[trees[0].RootKey()] = orphans.WindowResult{Progress: "unknown"}
	sent := 0
	a.orphansBusySend = func(session.Info, bool, string) error { sent++; return nil }
	alive := map[string]session.Info{"lead": {Pid: 44, Name: "lead", SocketPath: "alive"}}
	a.orphansBusyAct(cfg, trees, info, alive, &state, now)
	trees[0].Reason = orphans.ReasonGraftUnknown
	a.orphansBusyAct(cfg, trees, info, alive, &state, now.Add(time.Hour))
	if sent != 1 {
		t.Fatalf("смена причины с неизвестного прогресса на ожидание graft дала %d писем, ожидалось одно", sent)
	}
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

// Сигнал процессу мёртвой сессии агенту не даст agent-signal-guard: журнал и план называют исполнителем пользователя,
// контейнер агент останавливает сам.
func TestOrphansBusyActionNamesUser(t *testing.T) {
	_, _, trees, _, _, _ := busyOrphanFixture(t)
	if action := busyAction(&trees[0], orphans.WindowResult{}); !strings.Contains(action, "kill -TERM") || !strings.Contains(action, "посылает пользователь") {
		t.Fatalf("строка журнала: %q", action)
	}
	trees[0].Container = "abcdef0123456789"
	if action := busyAction(&trees[0], orphans.WindowResult{}); !strings.Contains(action, "podman ") || strings.Contains(action, "пользователь") {
		t.Fatalf("строка журнала контейнера: %q", action)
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

func TestOrphansRecipientUsesKnownProjectMaster(t *testing.T) {
	a, cfg, _, _, _, now := busyOrphanFixture(t)
	project := filepath.Join(a.home, "git", "project")
	cwd := filepath.Join(project, "subdir")
	if err := os.MkdirAll(filepath.Join(a.home, ".config", "cl"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(a.home, ".config", "cl", "names.tsv"), []byte(project+"\tproject-master\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg.Admins = map[string]string{project: "space-admin"}
	alive := map[string]session.Info{
		"project-master": {Pid: 41, SocketPath: "master"},
		"space-admin":    {Pid: 42, SocketPath: "admin"},
		"lead":           {Pid: 43, SocketPath: "lead"},
	}
	to, note := a.recipient(cfg, cwd, alive, now)
	if to != "project-master" || note != "" {
		t.Fatalf("recipient = %q (%q), want project master", to, note)
	}
}

func TestOrphansRecipientResolvesWorktreeProjectWithoutNamesEntry(t *testing.T) {
	a, cfg, _, _, _, now := busyOrphanFixture(t)
	repo := filepath.Join(a.home, "git", "aguard")
	worktreeRoot := filepath.Join(a.home, ".cache", "worktrees", "aguard", "branch")
	cwd := filepath.Join(worktreeRoot, "cmd", "aguard")
	if err := os.MkdirAll(cwd, 0o700); err != nil {
		t.Fatal(err)
	}
	gitDir := filepath.Join(repo, ".git", "worktrees", "branch")
	if err := os.WriteFile(filepath.Join(worktreeRoot, ".git"), []byte("gitdir: "+gitDir+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(a.home, ".config", "cl"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(a.home, ".config", "cl", "names.tsv"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg.Lead = "lead"
	cfg.Admins = map[string]string{}
	alive := map[string]session.Info{"aguard-master": {Pid: 41, SocketPath: "master"}, "lead": {Pid: 43, SocketPath: "lead"}}
	to, note := a.recipient(cfg, cwd, alive, now)
	if to != "aguard-master" || note != "" {
		t.Fatalf("recipient = %q (%q), want worktree project master", to, note)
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
		Windows: map[string]orphans.WindowBase{rootKey: {At: now.Add(-time.Hour), Awake: awake - time.Hour, BootID: "test-boot", Known: true, Counters: map[string]orphans.Counters{"12345@77": {}}}},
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

// Демон и ручной tick переносят журнал по очереди: дозапись ждёт блокировку другого процесса, иначе второй перенос затёр
// бы journal.log.1 свежим коротким журналом.
func TestOrphansJournalWaitsForLock(t *testing.T) {
	a := quietTestApp(t)
	if err := os.MkdirAll(a.dir("orphans"), 0o700); err != nil {
		t.Fatal(err)
	}
	held, err := os.OpenFile(filepath.Join(a.dir("orphans"), ".journal.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	if err := syscall.Flock(int(held.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		a.appendJournal([]string{"после блокировки"})
		close(done)
	}()
	select {
	case <-done:
		t.Fatal("журнал дописан, пока блокировку держит другой")
	case <-time.After(200 * time.Millisecond):
	}
	if err := syscall.Flock(int(held.Fd()), syscall.LOCK_UN); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("журнал не дописан после снятия блокировки")
	}
}

// Журнал orphans не растёт без предела: больше orphansJournalMax он уходит в .1, прежний .1 пропадает.
func TestOrphansJournalRotates(t *testing.T) {
	a := quietTestApp(t)
	if err := os.MkdirAll(a.dir("orphans"), 0o700); err != nil {
		t.Fatal(err)
	}
	old := a.orphansJournal() + ".1"
	if err := os.WriteFile(old, []byte("позапрошлый"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(a.orphansJournal(), bytes.Repeat([]byte("x"), orphansJournalMax+1), 0o600); err != nil {
		t.Fatal(err)
	}
	a.appendJournal([]string{"первая"})
	a.appendJournal([]string{"вторая"})
	got, err := os.ReadFile(a.orphansJournal())
	if err != nil || string(got) != "первая\nвторая\n" {
		t.Fatalf("журнал %q, %v", got, err)
	}
	if info, err := os.Stat(old); err != nil || info.Size() != orphansJournalMax+1 {
		t.Fatalf("прежний журнал: %v, %v", info, err)
	}
}
