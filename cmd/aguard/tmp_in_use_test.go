package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/policy"
	"github.com/aiseeq/aguard/internal/record"
	"github.com/aiseeq/akit/v2/proc"
	"github.com/aiseeq/akit/v2/session"
)

func TestTmpInUseProcessHelper(t *testing.T) {
	file := os.Getenv("AGUARD_TMP_HOLDER_FILE")
	if file == "" {
		return
	}
	f, err := os.Open(file)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	listener, err := net.Listen("unix", os.Getenv("AGUARD_TMP_HOLDER_SOCKET"))
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	if err := os.WriteFile(os.Getenv("AGUARD_TMP_HOLDER_READY"), []byte("ready"), 0o600); err != nil {
		t.Fatal(err)
	}
	for {
		time.Sleep(time.Hour)
	}
}

func TestTmpInUseFindsOpenFileAndUnixListenerThenReleases(t *testing.T) {
	root := t.TempDir()
	fileEntry := t.TempDir()
	socketEntry := root
	for _, path := range []string{fileEntry, socketEntry} {
		if err := os.Chmod(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	file := filepath.Join(fileEntry, "held")
	if err := os.WriteFile(file, []byte("held"), 0o600); err != nil {
		t.Fatal(err)
	}
	socket := filepath.Join(socketEntry, "s")
	ready := filepath.Join(root, "ready")
	child := exec.Command(os.Args[0], "-test.run=^TestTmpInUseProcessHelper$")
	child.Env = append(os.Environ(), "AGUARD_TMP_HOLDER_FILE="+file,
		"AGUARD_TMP_HOLDER_SOCKET="+socket, "AGUARD_TMP_HOLDER_READY="+ready)
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	stopped := false
	t.Cleanup(func() {
		if !stopped {
			if _, err := proc.StopChild(child.Process.Pid, 300*time.Millisecond, func() error {
				return proc.SignalChild(child.Process.Pid, syscall.SIGTERM)
			}); err != nil {
				t.Errorf("остановить дочерний процесс: %v", err)
			}
			_ = child.Wait()
		}
	})
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(ready); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("дочерний процесс не готов")
		}
		time.Sleep(10 * time.Millisecond)
	}

	items := []policy.Item{
		{Entry: record.Entry{Path: fileEntry}},
		{Entry: record.Entry{Path: socketEntry}},
	}
	scanStarted := time.Now()
	holders, _, err := findTmpHolders("/proc", items, "")
	t.Logf("findTmpHolders (/proc live): %s", time.Since(scanStarted))
	if err != nil {
		t.Fatal(err)
	}
	if holders[fileEntry].pid != child.Process.Pid || holders[socketEntry].pid != child.Process.Pid {
		t.Fatalf("не найдены fd и unix LISTEN (pid %d): %+v; file=%s socket=%s",
			child.Process.Pid, holders, fileEntry, socketEntry)
	}
	item := policy.Item{Entry: record.Entry{Path: fileEntry, Born: time.Now().Add(-time.Hour), Bytes: 1 << 30,
		Owner: &record.Owner{Proc: record.Proc{Pid: child.Process.Pid}, Session: &record.Session{Pid: child.Process.Pid, Name: "creator", ProcStart: "1"}}},
		Class: policy.ClassSession, OwnerKey: "owner"}
	groups := []policy.Group{{Key: "owner", Items: []policy.Item{item}}}
	markTmpHolders(groups, holders, nil)
	c := policy.Default(t.TempDir())
	c.Lead = "lead"
	c.Escalation.After = 1
	c.Escalation.TopRepeat = policy.Duration(time.Hour)
	live := tmpInUseLive{creator: policy.Target{Name: "creator", Pid: child.Process.Pid}, lead: policy.Target{Name: "lead", Pid: 1}}
	state := &policy.UserState{}
	send, _ := c.Plan(time.Now(), groups, live, state, 1)
	if state.Alerts[policy.EntryKey(&groups[0].Items[0])].Sent != 0 {
		t.Fatalf("занятая запись продвинула счётчик: %+v", state.Alerts)
	}
	message := c.Message(&send[0], time.Now(), false)
	if !strings.Contains(message, fmt.Sprintf("занята: %s (pid %d)", filepath.Base(os.Args[0]), child.Process.Pid)) ||
		!strings.Contains(message, "не удалять, пока занята") {
		t.Fatalf("сводка не пометила запись занятой: %s", message)
	}

	if _, err := proc.StopChild(child.Process.Pid, 300*time.Millisecond, func() error {
		return proc.SignalChild(child.Process.Pid, syscall.SIGTERM)
	}); err != nil {
		t.Fatal(err)
	}
	stopped = true
	if err := child.Wait(); err != nil {
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) {
			t.Fatal(err)
		}
	}
	holders, _, err = findTmpHolders("/proc", items, "")
	if err != nil {
		t.Fatal(err)
	}
	markTmpHolders(groups, holders, nil)
	if groups[0].Items[0].Busy {
		t.Fatal("запись всё ещё занята после завершения процесса")
	}
	send, _ = c.Plan(time.Now(), groups, live, state, 1)
	if len(send) != 1 || send[0].Target.Name != "creator" || state.Alerts[policy.EntryKey(&groups[0].Items[0])].Sent != 1 {
		t.Fatalf("после освобождения не вернулся обычный порядок: send=%+v state=%+v", send, state.Alerts)
	}
}

func TestTmpInUseDetectsCwd(t *testing.T) {
	procRoot, entry := t.TempDir(), t.TempDir()
	procDir := fakeTmpProc(t, procRoot, 42001)
	if err := os.Symlink(entry, filepath.Join(procDir, "cwd")); err != nil {
		t.Fatal(err)
	}
	holders, _, err := findTmpHolders(procRoot, []policy.Item{{Entry: record.Entry{Path: entry}}}, "")
	if err != nil {
		t.Fatal(err)
	}
	if holders[entry].pid != 42001 {
		t.Fatalf("cwd процесса не найден: %+v", holders)
	}
}

func TestTmpInUseDetectsDeletedFD(t *testing.T) {
	procRoot, entry := t.TempDir(), filepath.Join(t.TempDir(), "gone")
	procDir := fakeTmpProc(t, procRoot, 42002)
	if err := os.Symlink(entry+" (deleted)", filepath.Join(procDir, "fd", "3")); err != nil {
		t.Fatal(err)
	}
	holders, _, err := findTmpHolders(procRoot, []policy.Item{{Entry: record.Entry{Path: entry}}}, "")
	if err != nil {
		t.Fatal(err)
	}
	if holders[entry].pid != 42002 {
		t.Fatalf("fd на удалённый файл не найден: %+v", holders)
	}
}

func TestTmpInUseForeignUIDFilterOnlyAppliesToVarTmp(t *testing.T) {
	tmpRoot, varRoot, procRoot := t.TempDir(), t.TempDir(), t.TempDir()
	tmpEntry := filepath.Join(tmpRoot, "tmp-entry")
	varEntry := filepath.Join(varRoot, "var-entry")
	for _, path := range []string{tmpEntry, varEntry} {
		if err := os.Mkdir(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	varFile := filepath.Join(varEntry, "held")
	if err := os.WriteFile(varFile, []byte("held"), 0o600); err != nil {
		t.Fatal(err)
	}
	foreignUID := os.Getuid() + 1
	foreignTmp := filepath.Join(procRoot, "401")
	if err := os.Mkdir(foreignTmp, 0o700); err != nil {
		t.Fatal(err)
	}
	writeFakeTmpUID(t, foreignTmp, foreignUID)
	if err := os.WriteFile(filepath.Join(foreignTmp, "comm"), []byte("holder\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(foreignTmp, "cmdline"), []byte("holder\x00"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(tmpEntry, filepath.Join(foreignTmp, "cwd")); err != nil {
		t.Fatal(err)
	}
	foreignVar := filepath.Join(procRoot, "402")
	if err := os.MkdirAll(filepath.Join(foreignVar, "fd"), 0o700); err != nil {
		t.Fatal(err)
	}
	writeFakeTmpUID(t, foreignVar, foreignUID)
	if err := os.WriteFile(filepath.Join(foreignVar, "comm"), []byte("foreign-holder\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(foreignVar, "cmdline"), []byte("foreign-holder\x00"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(varFile, filepath.Join(foreignVar, "fd", "3")); err != nil {
		t.Fatal(err)
	}
	items := []policy.Item{{Entry: record.Entry{Path: tmpEntry}}, {Entry: record.Entry{Path: varEntry}}}
	holders, unknown, err := findTmpHolders(procRoot, items, varEntry)
	if err != nil || unknown {
		t.Fatalf("foreign holder scan: unknown=%v err=%v", unknown, err)
	}
	if holders[tmpEntry].pid != 401 {
		t.Fatalf("чужой uid не учтён для /tmp: %+v", holders)
	}
	if _, ok := holders[varEntry]; ok {
		t.Fatalf("чужой uid учтён для /var/tmp: %+v", holders)
	}
	groups := []policy.Group{{Items: []policy.Item{{Entry: record.Entry{Path: tmpEntry}}, {Entry: record.Entry{Path: varEntry}}}}}
	a := &app{}
	a.markTmpHoldersExceptRoot(procRoot, groups, varRoot)
	if !groups[0].Items[0].Busy || groups[0].Items[1].Busy {
		t.Fatalf("общий поиск повторно учёл держателя /var/tmp или пропустил /tmp: tmp=%+v var=%+v", groups[0].Items[0], groups[0].Items[1])
	}

	ownVar := filepath.Join(procRoot, "403")
	if err := os.MkdirAll(filepath.Join(ownVar, "fd"), 0o700); err != nil {
		t.Fatal(err)
	}
	writeFakeTmpUID(t, ownVar, os.Getuid())
	if err := os.WriteFile(filepath.Join(ownVar, "comm"), []byte("holder\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ownVar, "cmdline"), []byte("holder\x00"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(varFile, filepath.Join(ownVar, "fd", "4")); err != nil {
		t.Fatal(err)
	}
	holders, unknown, err = findTmpHolders(procRoot, items, varEntry)
	if err != nil || unknown {
		t.Fatalf("own holder scan: unknown=%v err=%v", unknown, err)
	}
	if holders[tmpEntry].pid != 401 || holders[varEntry].pid != 403 {
		t.Fatalf("держатели двух корней = %+v; ожидаются /tmp:401, /var/tmp:403", holders)
	}
}

func fakeTmpProc(t *testing.T, procRoot string, pid int) string {
	t.Helper()
	procDir := filepath.Join(procRoot, fmt.Sprint(pid))
	if err := os.MkdirAll(filepath.Join(procDir, "fd"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(procDir, "comm"), []byte("holder\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(procDir, "cmdline"), []byte("holder\x00"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(procDir, "status"), fmt.Appendf(nil, "Name:\tholder\nUid:\t%d\t%d\t%d\t%d\n", os.Getuid(), os.Getuid(), os.Getuid(), os.Getuid()), 0o600); err != nil {
		t.Fatal(err)
	}
	return procDir
}

func TestTmpRoundMarksBusyEntry(t *testing.T) {
	a, _ := quietObservedApp(t)
	a.out = &bytes.Buffer{}
	a.uid = os.Getuid()
	root, entryDir := t.TempDir(), t.TempDir()
	file := filepath.Join(entryDir, "held")
	if err := os.WriteFile(file, []byte("held"), 0o600); err != nil {
		t.Fatal(err)
	}
	ready := filepath.Join(root, "ready")
	child := exec.Command(os.Args[0], "-test.run=^TestTmpInUseProcessHelper$")
	child.Env = append(os.Environ(), "AGUARD_TMP_HOLDER_FILE="+file,
		"AGUARD_TMP_HOLDER_SOCKET="+filepath.Join(entryDir, "s"), "AGUARD_TMP_HOLDER_READY="+ready)
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if _, err := proc.StopChild(child.Process.Pid, 300*time.Millisecond, func() error {
			return proc.SignalChild(child.Process.Pid, syscall.SIGTERM)
		}); err != nil {
			t.Errorf("остановить дочерний процесс: %v", err)
		}
		_ = child.Wait()
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(ready); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("дочерний процесс не готов")
		}
		time.Sleep(10 * time.Millisecond)
	}

	stat, err := proc.ReadStat("/proc", os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	a.reg = session.Registry{Dir: filepath.Join(root, "sessions"), ProcRoot: "/proc"}
	if err := os.Mkdir(a.reg.Dir, 0o700); err != nil {
		t.Fatal(err)
	}
	info, err := json.Marshal(session.Info{Pid: os.Getpid(), ProcStart: stat.Start, Name: "lead", SocketPath: "@no-send"})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(a.reg.Dir, fmt.Sprintf("%d.json", os.Getpid())), info, 0o600); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	run, track := t.TempDir(), t.TempDir()
	state, err := json.Marshal(record.State{Updated: now, Entries: []record.Entry{{Path: entryDir, UID: a.uid,
		Born: now.Add(-time.Hour), Bytes: 1 << 30}}})
	if err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{run, track} {
		if err := os.WriteFile(filepath.Join(dir, record.StateFile), state, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cfg := policy.Default(a.home)
	cfg.Mode, cfg.Lead = policy.ModeObserve, "lead"
	cfg.RunDir, cfg.TrackDir = run, track
	cfg.Policy.MinEntry, cfg.Policy.MinOwner, cfg.Policy.BudgetGBM = 1, 1, 0.01
	if err := a.tmpRound(&cfg, true); err != nil {
		t.Fatalf("tmpRound при живом держателе: %v", err)
	}
	text := a.out.(*bytes.Buffer).String()
	if !strings.Contains(text, fmt.Sprintf("занята: %s (pid %d)", filepath.Base(os.Args[0]), child.Process.Pid)) {
		t.Fatalf("tmpRound не пометил занятую запись: %s", text)
	}
	a.out = &bytes.Buffer{}
	if err := a.tmpSendTest(&cfg, "lead", true); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(a.out.(*bytes.Buffer).String(), "не удалять, пока занята") {
		t.Fatalf("send-test не пометил занятую запись: %s", a.out.(*bytes.Buffer).String())
	}
	a.out = &bytes.Buffer{}
	if err := a.tmpReport(&cfg, 0); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(a.out.(*bytes.Buffer).String(), fmt.Sprintf("занята: %s (pid %d)", filepath.Base(os.Args[0]), child.Process.Pid)) {
		t.Fatalf("tmp report не пометил занятую запись: %s", a.out.(*bytes.Buffer).String())
	}
}

func TestTmpMarkHoldersWarnsAndLeavesEntriesUnmarked(t *testing.T) {
	a, logs := quietObservedApp(t)
	root := filepath.Join(t.TempDir(), "proc-file")
	if err := os.WriteFile(root, []byte("not a proc directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	groups := []policy.Group{{Items: []policy.Item{{Entry: record.Entry{Path: "/tmp/test"}}}}}
	cfg := policy.Default(t.TempDir())
	a.markTmpHolders(root, &cfg, groups, tmpInUseLive{})
	if groups[0].Items[0].Busy || !strings.Contains(logs.String(), "занятость записей не проверена") {
		t.Fatalf("ошибка обхода не оставила чистую запись с предупреждением: busy=%v log=%s",
			groups[0].Items[0].Busy, logs.String())
	}
}

// Создатель жив, но внутри записи ничего не держит: обход /proc его не находит, занятость — по самому создателю.
func TestTmpMarkHoldersCountsLiveCreator(t *testing.T) {
	a, _ := quietObservedApp(t)
	cfg := policy.Default(t.TempDir())
	groups := []policy.Group{{Items: []policy.Item{{Entry: record.Entry{Path: filepath.Join(t.TempDir(), "graft-merge-1"),
		Owner: &record.Owner{Proc: record.Proc{Pid: 4242, Start: "777", Comm: "graft"}}}}}}}
	a.markTmpHolders(t.TempDir(), &cfg, groups, tmpCreatorLive{})
	if it := groups[0].Items[0]; !it.Busy || it.BusyCommand != "graft" || it.BusyPid != 4242 {
		t.Fatalf("живой создатель не назван держателем: %+v", it)
	}
}

// fakeGraftMerge — папка graft-merge-<name> с файлом владельца owner, записанным в at.
func fakeGraftMerge(t *testing.T, root, name, owner string, at time.Time) policy.Item {
	t.Helper()
	dir := filepath.Join(root, "graft-merge-"+name)
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if owner != "" {
		file := filepath.Join(dir, ".graft-merge-owner")
		if err := os.WriteFile(file, []byte(owner), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(file, at, at); err != nil {
			t.Fatal(err)
		}
	}
	return policy.Item{Entry: record.Entry{Path: dir}}
}

// fakeGraftProc — процесс comm, запущенный через afterBoot секунд после загрузки boot.
func fakeGraftProc(t *testing.T, procRoot string, pid int, comm string, boot time.Time, afterBoot int) {
	t.Helper()
	dir := fakeTmpProc(t, procRoot, pid)
	stat := fmt.Sprintf("%d (%s) S 1 1 1%s %d\n", pid, comm, strings.Repeat(" 0", 15), afterBoot*100)
	if err := os.WriteFile(filepath.Join(dir, "stat"), []byte(stat), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(procRoot, "stat"), fmt.Appendf(nil, "btime %d\n", boot.Unix()), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestTmpMarkHoldersCountsLiveGraftMerge(t *testing.T) {
	boot := time.Now().Add(-2 * time.Hour).Truncate(time.Second)
	wrote := boot.Add(time.Hour)
	const pid = 4243
	for _, tc := range []struct {
		name, owner, comm string
		afterBoot         int // секунды; 0 — процесса нет
		creator, busy     bool
	}{
		{name: "graft жив", owner: "4243\n/repo/.git\n", comm: "graft", afterBoot: 3500, busy: true},
		{name: "graft завершился", owner: "4243\n/repo/.git\n"},
		{name: "pid у другой программы", owner: "4243\n/repo/.git\n", comm: "make", afterBoot: 3500},
		{name: "часы перевели вперёд на полминуты", owner: "4243\n/repo/.git\n", comm: "graft", afterBoot: 3630, busy: true},
		{name: "pid достался позднему graft", owner: "4243\n/repo/.git\n", comm: "graft", afterBoot: 3700},
		{name: "время старта то же", owner: "4243\n/repo/.git\n350000\n", comm: "graft", afterBoot: 3500, busy: true},
		{name: "время старта другое", owner: "4243\n/repo/.git\n349999\n", comm: "graft", afterBoot: 3500},
		{name: "файла владельца нет", comm: "graft", afterBoot: 3500},
		{name: "создатель известен и завершился", owner: "4243\n/repo/.git\n", comm: "graft", afterBoot: 3500, creator: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			procRoot := t.TempDir()
			if tc.afterBoot > 0 {
				fakeGraftProc(t, procRoot, pid, tc.comm, boot, tc.afterBoot)
			} else {
				fakeGraftProc(t, procRoot, pid+1, "graft", boot, 3500)
			}
			item := fakeGraftMerge(t, t.TempDir(), "123", tc.owner, wrote)
			if tc.creator {
				item.Entry.Owner = &record.Owner{Proc: record.Proc{Pid: 4000, Start: "1", Comm: "graft"}}
			}
			groups := []policy.Group{{Items: []policy.Item{item}}}
			a, log := quietObservedApp(t)
			cfg := policy.Default(t.TempDir())
			a.markTmpHolders(procRoot, &cfg, groups, tmpInUseLive{})
			it := groups[0].Items[0]
			if it.Busy != tc.busy || tc.busy && (it.BusyCommand != "graft" || it.BusyPid != pid) {
				t.Fatalf("занята=%v держатель %s pid %d, ждали занята=%v graft %d", it.Busy, it.BusyCommand, it.BusyPid, tc.busy, pid)
			}
			if strings.Contains(log.String(), "владелец graft merge") {
				t.Fatalf("лишнее предупреждение: %s", log)
			}
			if !tc.busy {
				return
			}
			msg := cfg.Message(&policy.Summary{Lines: []policy.Line{{Item: it}}}, time.Now(), false)
			if strings.Contains(msg, "rm -rf") || !strings.Contains(msg, "не удалять, пока занята") {
				t.Fatalf("сводка не защищает занятую запись: %s", msg)
			}
		})
	}
}

// Pid брошенного слияния достался новому graft merge: занята только его папка, в каком бы порядке они ни шли.
func TestTmpGraftMergeReusedPid(t *testing.T) {
	boot := time.Now().Add(-2 * time.Hour).Truncate(time.Second)
	procRoot, root := t.TempDir(), t.TempDir()
	fakeGraftProc(t, procRoot, 4243, "graft", boot, 3500)
	old := fakeGraftMerge(t, root, "1", "4243\n/repo/.git\n", boot.Add(time.Minute))
	live := fakeGraftMerge(t, root, "2", "4243\n/repo/.git\n", boot.Add(time.Hour))
	for _, items := range [][]policy.Item{{old, live}, {live, old}} {
		holders := map[string]tmpHolder{}
		if failed := addGraftMergeHolders(procRoot, items, holders); len(failed) != 0 {
			t.Fatal(failed)
		}
		if len(holders) != 1 || holders[live.Entry.Path].pid != 4243 {
			t.Fatalf("заняты %v, ждали только %s", holders, live.Entry.Path)
		}
	}
}

// Владельца не проверить (метка негодная, недописанная, закрытая или ссылка, /proc не читается) — папка не занята, а в журнале одна строка на причину.
func TestTmpGraftMergeOwnerWarnsOnce(t *testing.T) {
	boot := time.Now().Add(-2 * time.Hour).Truncate(time.Second)
	procRoot, root := t.TempDir(), t.TempDir()
	fakeGraftProc(t, procRoot, 4243, "graft", boot, 3500)
	bad := fakeGraftMerge(t, root, "1", "мусор\n", boot.Add(time.Hour))
	good := fakeGraftMerge(t, root, "2", "4243\n/repo/.git\n", boot.Add(time.Hour))
	link := fakeGraftMerge(t, root, "3", "", boot)
	if err := os.Symlink(filepath.Join(good.Entry.Path, ".graft-merge-owner"), filepath.Join(link.Entry.Path, ".graft-merge-owner")); err != nil {
		t.Fatal(err)
	}
	cut := fakeGraftMerge(t, root, "4", "4243\n/repo/.git", boot.Add(time.Hour))
	closed := fakeGraftMerge(t, root, "5", "4243\n/repo/.git\n", boot.Add(time.Hour))
	if err := os.Chmod(filepath.Join(closed.Entry.Path, ".graft-merge-owner"), 0); err != nil {
		t.Fatal(err)
	}
	groups := []policy.Group{{Items: []policy.Item{bad, good, link, cut, closed}}}
	a, log := quietObservedApp(t)
	cfg := policy.Default(t.TempDir())
	pass := func(want int) {
		t.Helper()
		log.Reset()
		for range 2 {
			a.markTmpHolders(procRoot, &cfg, groups, tmpInUseLive{})
		}
		if got := strings.Count(log.String(), "владелец graft merge не проверен"); got != want {
			t.Fatalf("строк %d, ждали %d: %s", got, want, log)
		}
	}
	pass(4)
	first := log.String()
	if groups[0].Items[0].Busy || !groups[0].Items[1].Busy || groups[0].Items[2].Busy {
		t.Fatalf("занятость: %+v", groups[0].Items)
	}
	action := func(it policy.Item, unverified bool) {
		t.Helper()
		msg := cfg.Message(&policy.Summary{Lines: []policy.Line{{Item: it, Rel: policy.RelNoCreator}}}, time.Now(), false)
		if strings.Contains(msg, "убедиться, что graft merge в ней не идёт, потом убрать") != unverified || unverified && strings.Contains(msg, "rm -rf") {
			t.Fatalf("владелец не проверен = %v, сводка: %s", unverified, msg)
		}
	}
	for i, unverified := range []bool{true, false, true, true, true} {
		action(groups[0].Items[i], unverified)
	}
	pass(0)
	if !strings.Contains(first, bad.Entry.Path) {
		t.Fatalf("журнал не называет папку: %s", first)
	}
	stat := filepath.Join(procRoot, "4243", "stat")
	if err := os.Chmod(stat, 0); err != nil {
		t.Fatal(err)
	}
	pass(1)
	action(groups[0].Items[1], true)
	if err := os.Chmod(stat, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(procRoot, "stat"), []byte("cpu 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	pass(1)
	action(groups[0].Items[1], true)
	if err := os.Remove(filepath.Join(bad.Entry.Path, ".graft-merge-owner")); err != nil {
		t.Fatal(err)
	}
	pass(0)
	action(groups[0].Items[0], false) // метки нет — обычный порядок
}

// Обход /proc сорвался — метки graft merge всё равно проверены: живое слияние занято, непроверенное — без готового rm.
func TestTmpGraftMergeOwnerWithoutProcWalk(t *testing.T) {
	boot := time.Now().Add(-2 * time.Hour).Truncate(time.Second)
	procRoot, root := t.TempDir(), t.TempDir()
	fakeGraftProc(t, procRoot, 4243, "graft", boot, 3500)
	if err := os.MkdirAll(filepath.Join(procRoot, "net", "unix"), 0o700); err != nil { // папка вместо файла: не прочитать
		t.Fatal(err)
	}
	groups := []policy.Group{{Items: []policy.Item{
		fakeGraftMerge(t, root, "1", "4243\n/repo/.git\n350000\n", boot),
		fakeGraftMerge(t, root, "2", "мусор\n", boot),
	}}}
	a, log := quietObservedApp(t)
	a.markTmpHoldersExceptRoot(procRoot, groups, varTmpRoot)
	if !strings.Contains(log.String(), "занятость записей не проверена") {
		t.Fatalf("обход не сорвался: %s", log)
	}
	if live, broken := groups[0].Items[0], groups[0].Items[1]; !live.Busy || broken.Busy || broken.OwnerUnverified == nil {
		t.Fatalf("живое: %+v\nнепроверенное: %+v", live, broken)
	}
}

type tmpCreatorLive struct{ tmpInUseLive }

func (tmpCreatorLive) ProcAlive(pid int, start string) bool { return pid == 4242 && start == "777" }

type tmpInUseLive struct {
	creator, lead policy.Target
}

func (l tmpInUseLive) ByPid(pid int, _ string) (policy.Target, bool) {
	return l.creator, pid == l.creator.Pid
}
func (l tmpInUseLive) ByName(name string) (policy.Target, bool) {
	if name == l.creator.Name {
		return l.creator, true
	}
	return l.lead, name == l.lead.Name
}
func (tmpInUseLive) WorkerByUnit(string) (policy.WorkerJob, bool, error) {
	return policy.WorkerJob{}, false, nil
}
func (tmpInUseLive) WorkerByPid(int, time.Time) (policy.WorkerJob, bool, error) {
	return policy.WorkerJob{}, false, nil
}

func (tmpInUseLive) ProcAlive(int, string) bool { return false }
