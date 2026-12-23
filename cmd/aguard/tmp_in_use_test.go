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
	markTmpHolders(groups, holders)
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
	markTmpHolders(groups, holders)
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

func TestTmpMarkHoldersCountsLiveGraftMergeWithoutCreator(t *testing.T) {
	for _, tc := range []struct {
		name      string
		pid       int
		comm      string
		start     uint64
		ownerFile bool
		ownerLink bool
		ownerBad  bool
		creator   bool
		wantBusy  bool
	}{
		{name: "live graft", pid: 4243, comm: "graft", start: 100, ownerFile: true, wantBusy: true},
		{name: "dead pid", pid: 4244, comm: "graft", start: 100, ownerFile: true},
		{name: "other program", pid: 4245, comm: "make", start: 100, ownerFile: true},
		{name: "process younger than folder", pid: 4246, comm: "graft", start: 730000, ownerFile: true},
		{name: "owner file absent", pid: 4247, comm: "graft", start: 100},
		{name: "owner file symlink", pid: 4248, comm: "graft", start: 100, ownerFile: true, ownerLink: true},
		{name: "owner file garbage", pid: 4249, comm: "graft", start: 100, ownerFile: true, ownerBad: true},
		{name: "known creator keeps old behavior", pid: 4242, comm: "graft", start: 100, ownerFile: true, creator: true, wantBusy: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			procRoot := t.TempDir()
			entryPath := filepath.Join(t.TempDir(), "graft-merge-123")
			if err := os.Mkdir(entryPath, 0o700); err != nil {
				t.Fatal(err)
			}
			base := time.Now().Add(-time.Hour).Truncate(time.Second)
			if err := os.Chtimes(entryPath, base, base); err != nil {
				t.Fatal(err)
			}
			if tc.name != "dead pid" {
				procDir := fakeTmpProc(t, procRoot, tc.pid)
				if err := os.WriteFile(filepath.Join(procDir, "comm"), []byte(tc.comm+"\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(procDir, "cmdline"), []byte(tc.comm+"\x00"), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(procDir, "stat"), fakeTmpStat(tc.pid, tc.start), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(filepath.Join(procRoot, "stat"), fmt.Appendf(nil, "btime %d\n", time.Now().Unix()-7200), 0o600); err != nil {
				t.Fatal(err)
			}
			if tc.ownerFile {
				ownerPath := filepath.Join(entryPath, ".graft-merge-owner")
				data := fmt.Appendf(nil, "%d\n/home/test/repo/.git\n", tc.pid)
				if tc.ownerBad {
					data = []byte("garbage\n")
				}
				if err := os.WriteFile(ownerPath, data, 0o600); err != nil {
					t.Fatal(err)
				}
				if tc.ownerLink {
					if err := os.Remove(ownerPath); err != nil {
						t.Fatal(err)
					}
					if err := os.Symlink("missing", ownerPath); err != nil {
						t.Fatal(err)
					}
				}
			}
			owner := (*record.Owner)(nil)
			live := policy.Live(tmpInUseLive{})
			if tc.creator {
				owner = &record.Owner{Proc: record.Proc{Pid: tc.pid, Start: "777", Comm: "graft"}}
				live = tmpCreatorLive{}
			}
			groups := []policy.Group{{Items: []policy.Item{{Entry: record.Entry{Path: entryPath, Owner: owner}}}}}
			a, _ := quietObservedApp(t)
			cfg := policy.Default(t.TempDir())
			a.markTmpHolders(procRoot, &cfg, groups, live)
			it := groups[0].Items[0]
			if it.Busy != tc.wantBusy {
				t.Fatalf("Busy=%v, ожидалось %v (item=%+v)", it.Busy, tc.wantBusy, it)
			}
			if tc.wantBusy && (it.BusyCommand != "graft" || it.BusyPid != tc.pid) {
				t.Fatalf("держатель = %s pid %d, ожидался graft pid %d", it.BusyCommand, it.BusyPid, tc.pid)
			}
			if tc.name == "live graft" {
				msg := cfg.Message(&policy.Summary{Lines: []policy.Line{{Item: it}}}, time.Now(), false)
				if strings.Contains(msg, "rm -rf") || !strings.Contains(msg, "не удалять, пока занята") {
					t.Fatalf("сводка не защищает занятую запись: %s", msg)
				}
			}
		})
	}
}

func fakeTmpStat(pid int, start uint64) []byte {
	fields := make([]string, 20)
	for i := range fields {
		fields[i] = "0"
	}
	fields[0], fields[1], fields[2], fields[3], fields[19] = "S", "1", "1", "1", fmt.Sprint(start)
	return fmt.Appendf(nil, "%d (graft) %s\n", pid, strings.Join(fields, " "))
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
