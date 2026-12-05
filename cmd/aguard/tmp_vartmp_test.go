package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/policy"
	"github.com/aiseeq/aguard/internal/record"
)

func TestVarTmpGroupsAgeAndLiveProcess(t *testing.T) {
	root, procRoot := t.TempDir(), t.TempDir()
	now := time.Now().Truncate(time.Second)
	makeEntry := func(name string, mtimes ...time.Duration) policy.Item {
		path := filepath.Join(root, name)
		if err := os.MkdirAll(path, 0o700); err != nil {
			t.Fatal(err)
		}
		for i, age := range mtimes {
			file := filepath.Join(path, "file-"+string(rune('a'+i)))
			if err := os.WriteFile(file, []byte("data"), 0o600); err != nil {
				t.Fatal(err)
			}
			stamp := now.Add(-age)
			if err := os.Chtimes(file, stamp, stamp); err != nil {
				t.Fatal(err)
			}
		}
		return policy.Item{Entry: record.Entry{Path: path, Dir: true, Bytes: 100}, Class: policy.ClassNonAgent, OwnerKey: "c:writer"}
	}
	old := makeEntry("old", 9*24*time.Hour)
	live := makeEntry("live", 9*24*time.Hour)
	fdLive := makeEntry("fd-live", 9*24*time.Hour)
	fresh := makeEntry("fresh", 6*24*time.Hour)
	newestWins := makeEntry("newest", 10*24*time.Hour, 6*24*time.Hour)
	tmp := policy.Item{Entry: record.Entry{Path: "/tmp/old", Bytes: 100}, OwnerKey: "tmp"}

	pidDir := filepath.Join(procRoot, "123")
	if err := os.MkdirAll(filepath.Join(pidDir, "fd"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pidDir, "comm"), []byte("live-writer\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pidDir, "cmdline"), []byte("live-writer\x00"), 0o600); err != nil {
		t.Fatal(err)
	}
	writeFakeTmpUID(t, pidDir, os.Getuid())
	if err := os.Symlink(live.Entry.Path, filepath.Join(pidDir, "cwd")); err != nil {
		t.Fatal(err)
	}
	fdDir := filepath.Join(procRoot, "124", "fd")
	if err := os.MkdirAll(fdDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(fdLive.Entry.Path, "file-a"), filepath.Join(fdDir, "3")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(procRoot, "124", "comm"), []byte("fd-writer\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(procRoot, "124", "cmdline"), []byte("fd-writer\x00"), 0o600); err != nil {
		t.Fatal(err)
	}
	writeFakeTmpUID(t, filepath.Join(procRoot, "124"), os.Getuid())
	groups, _, err := varTmpGroups(context.Background(), root, []policy.Item{old, live, fdLive, fresh, newestWins, tmp}, now, 7*24*time.Hour, 100, os.Getuid(), procRoot, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(groups) != 1 || len(groups[0].Items) != 1 || groups[0].Items[0].Entry.Path != old.Entry.Path {
		t.Fatalf("кандидаты /var/tmp = %+v; ожидается только старая запись без процесса", groups)
	}
	if !groups[0].Items[0].IgnoreCreatorLive {
		t.Fatal("для записи /var/tmp должна отключаться проверка живого создателя: проверка cwd/fd уже выполнена отдельно")
	}
}

func TestVarTmpAgeIgnoresRecentDirectoryAndLinkTimes(t *testing.T) {
	root, procRoot := t.TempDir(), t.TempDir()
	now := time.Now().Truncate(time.Second)
	entryPath := filepath.Join(root, "old")
	nested := filepath.Join(entryPath, "recent-dir")
	if err := os.MkdirAll(nested, 0o700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(nested, "old-file")
	if err := os.WriteFile(file, make([]byte, 4096), 0o600); err != nil {
		t.Fatal(err)
	}
	oldStamp := now.Add(-9 * 24 * time.Hour)
	if err := os.Chtimes(file, oldStamp, oldStamp); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(nested, now, now); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(entryPath, "recent-link")
	if err := os.Symlink(file, link); err != nil {
		t.Fatal(err)
	}
	item := policy.Item{Entry: record.Entry{Path: entryPath, Dir: true}, OwnerKey: "writer"}
	groups, _, err := varTmpGroups(context.Background(), root, []policy.Item{item}, now, 7*24*time.Hour,
		1, os.Getuid(), procRoot, nil)
	if err != nil || len(groups) != 1 || len(groups[0].Items) != 1 {
		t.Fatalf("старая запись с недавним каталогом/ссылкой не стала кандидатом: groups=%+v err=%v", groups, err)
	}
	got := groups[0].Items[0].DiskLastModified
	if !got.Equal(oldStamp) {
		t.Fatalf("mtime записи = %s; нужен mtime обычного файла %s", got, oldStamp)
	}
	c := policy.Default(t.TempDir())
	summary := policy.Summary{Target: policy.Target{Name: "lead"}, Lines: []policy.Line{{Item: groups[0].Items[0], Rel: policy.RelNoCreator}}}
	message := c.Message(&summary, now, false)
	if !strings.Contains(message, "не менялась 9 д") {
		t.Fatalf("сводка не называет возраст обычного файла: %s", message)
	}
}

func TestVarTmpAgeFallsBackToEntryMtimeWithoutRegularFiles(t *testing.T) {
	root := t.TempDir()
	now := time.Now().Truncate(time.Second)
	entryPath := filepath.Join(root, "empty")
	if err := os.Mkdir(entryPath, 0o700); err != nil {
		t.Fatal(err)
	}
	oldStamp := now.Add(-9 * 24 * time.Hour)
	if err := os.Chtimes(entryPath, oldStamp, oldStamp); err != nil {
		t.Fatal(err)
	}
	seen := 0
	newest, _, fresh, err := inspectVarTmpEntry(context.Background(), entryPath, now.Add(-7*24*time.Hour), &seen, nil)
	if err != nil || fresh || !newest.Equal(oldStamp) {
		t.Fatalf("mtime пустой записи = %s, fresh=%v err=%v; want %s", newest, fresh, err, oldStamp)
	}
}

func TestVarTmpGroupsExcludeForeignUIDEntry(t *testing.T) {
	root, procRoot := t.TempDir(), t.TempDir()
	now := time.Now().Truncate(time.Second)
	path := filepath.Join(root, "old")
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(path, "old-file")
	if err := os.WriteFile(file, make([]byte, 128), 0o600); err != nil {
		t.Fatal(err)
	}
	stamp := now.Add(-9 * 24 * time.Hour)
	if err := os.Chtimes(file, stamp, stamp); err != nil {
		t.Fatal(err)
	}
	item := policy.Item{Entry: record.Entry{Path: path, Dir: true}, OwnerKey: "owner"}
	groups, _, err := varTmpGroups(context.Background(), root, []policy.Item{item}, now, 7*24*time.Hour,
		1, os.Getuid()+1, procRoot, nil)
	if err != nil || len(groups) != 0 {
		t.Fatalf("запись чужого uid попала в сводку: groups=%+v err=%v", groups, err)
	}
}

func TestVarTmpBadEntryDoesNotStopScanAndMinEntryApplies(t *testing.T) {
	root, procRoot := t.TempDir(), t.TempDir()
	now := time.Now().Truncate(time.Second)
	makeItem := func(name string, bytes int64) policy.Item {
		path := filepath.Join(root, name)
		if err := os.MkdirAll(path, 0o700); err != nil {
			t.Fatal(err)
		}
		file := filepath.Join(path, "old")
		data := []byte("x")
		if bytes < 100 {
			data = nil
		}
		if err := os.WriteFile(file, data, 0o600); err != nil {
			t.Fatal(err)
		}
		stamp := now.Add(-9 * 24 * time.Hour)
		if err := os.Chtimes(file, stamp, stamp); err != nil {
			t.Fatal(err)
		}
		return policy.Item{Entry: record.Entry{Path: path, Dir: true, Bytes: bytes}, OwnerKey: name}
	}
	good := makeItem("good", 101)
	tooSmall := makeItem("too-small", 99)
	denied := makeItem("denied", 101)
	if err := os.Mkdir(filepath.Join(denied.Entry.Path, "secret"), 0o000); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(filepath.Join(denied.Entry.Path, "secret"), 0o700)
	gone := policy.Item{Entry: record.Entry{Path: filepath.Join(root, "gone"), Dir: true, Bytes: 101}, OwnerKey: "gone"}
	groups, errs, err := varTmpGroups(context.Background(), root, []policy.Item{denied, gone, tooSmall, good}, now, 7*24*time.Hour, 100, os.Getuid(), procRoot, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(errs) != 2 {
		t.Fatalf("ошибок отдельных записей = %d, want 2: %v", len(errs), errs)
	}
	if len(groups) != 1 || len(groups[0].Items) != 1 || groups[0].Items[0].Entry.Path != good.Entry.Path {
		t.Fatalf("после плохих записей группы = %+v, want только good", groups)
	}
}

func TestVarTmpUnknownFDOnlySuppressesSameUID(t *testing.T) {
	root, procRoot := t.TempDir(), t.TempDir()
	now := time.Now().Truncate(time.Second)
	path := filepath.Join(root, "old")
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(path, "old-file")
	if err := os.WriteFile(file, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	stamp := now.Add(-9 * 24 * time.Hour)
	if err := os.Chtimes(file, stamp, stamp); err != nil {
		t.Fatal(err)
	}
	item := policy.Item{Entry: record.Entry{Path: path, Dir: true}, OwnerKey: "owner"}
	writeProc := func(pid string, uid int) string {
		dir := filepath.Join(procRoot, pid)
		if err := os.MkdirAll(filepath.Join(dir, "fd"), 0o700); err != nil {
			t.Fatal(err)
		}
		writeFakeTmpUID(t, dir, uid)
		if err := os.Chmod(filepath.Join(dir, "fd"), 0); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	foreign := writeProc("401", 0)
	defer os.Chmod(filepath.Join(foreign, "fd"), 0o700)
	groups, _, err := varTmpGroups(context.Background(), root, []policy.Item{item}, now, 7*24*time.Hour, 1, os.Getuid(), procRoot, nil)
	if err != nil || len(groups) != 1 || groups[0].Items[0].UnknownHolders != 0 {
		t.Fatalf("чужой uid с недоступным fd повлиял на кандидата: groups=%+v err=%v", groups, err)
	}
	unknownUID := filepath.Join(procRoot, "400")
	if err := os.MkdirAll(filepath.Join(unknownUID, "fd"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(unknownUID, "fd"), 0); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(filepath.Join(unknownUID, "fd"), 0o700)
	groups, _, err = varTmpGroups(context.Background(), root, []policy.Item{item}, now, 7*24*time.Hour, 1, os.Getuid(), procRoot, nil)
	if err != nil || len(groups) != 1 {
		t.Fatalf("процесс без читаемого uid подавил кандидата: groups=%+v err=%v", groups, err)
	}
	if err := os.RemoveAll(foreign); err != nil {
		t.Fatal(err)
	}
	own := writeProc("402", os.Getuid())
	defer os.Chmod(filepath.Join(own, "fd"), 0o700)
	groups, errs, err := varTmpGroups(context.Background(), root, []policy.Item{item}, now, 7*24*time.Hour, 1, os.Getuid(), procRoot, nil)
	if err != nil || len(groups) != 1 || groups[0].Items[0].UnknownHolders != 1 || len(errs) != 0 {
		t.Fatalf("недоступный fd своего uid должен оставить кандидата с пометкой: groups=%+v errors=%v err=%v", groups, errs, err)
	}
	cfg := policy.Default(t.TempDir())
	line := policy.Line{Item: groups[0].Items[0], Rel: policy.RelNonAgent}
	message := cfg.Message(&policy.Summary{Lines: []policy.Line{line}}, now, false)
	if !strings.Contains(message, "держатели проверены не все (1 процессов недоступны)") {
		t.Fatalf("нет пометки о непроверенных держателях: %s", message)
	}
}

func TestVarTmpUnknownProcReferenceAnnotatesCandidates(t *testing.T) {
	root, procRoot := t.TempDir(), t.TempDir()
	now := time.Now().Truncate(time.Second)
	path := filepath.Join(root, "old")
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(path, "file")
	if err := os.WriteFile(file, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	stamp := now.Add(-9 * 24 * time.Hour)
	if err := os.Chtimes(file, stamp, stamp); err != nil {
		t.Fatal(err)
	}
	pid := filepath.Join(procRoot, "345")
	if err := os.MkdirAll(filepath.Join(pid, "fd"), 0o700); err != nil {
		t.Fatal(err)
	}
	writeFakeTmpUID(t, pid, os.Getuid())
	if err := os.Chmod(filepath.Join(pid, "fd"), 0); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(filepath.Join(pid, "fd"), 0o700)
	groups, errs, err := varTmpGroups(context.Background(), root,
		[]policy.Item{{Entry: record.Entry{Path: path, Dir: true, Bytes: 101}, OwnerKey: "writer"}},
		now, 7*24*time.Hour, 100, os.Getuid(), procRoot, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(groups) != 1 || groups[0].Items[0].UnknownHolders != 1 || len(errs) != 0 {
		t.Fatalf("неизвестный держатель должен аннотировать кандидата: groups=%+v errors=%v", groups, errs)
	}
}

func TestVarTmpHardlinkFDMarksEntryBusy(t *testing.T) {
	root, procRoot := t.TempDir(), t.TempDir()
	now := time.Now().Truncate(time.Second)
	entryPath := filepath.Join(root, "old")
	if err := os.Mkdir(entryPath, 0o700); err != nil {
		t.Fatal(err)
	}
	inside := filepath.Join(entryPath, "held")
	outside := filepath.Join(root, "outside-held")
	if err := os.WriteFile(inside, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(inside, outside); err != nil {
		t.Fatal(err)
	}
	stamp := now.Add(-9 * 24 * time.Hour)
	if err := os.Chtimes(inside, stamp, stamp); err != nil {
		t.Fatal(err)
	}
	procDir := fakeTmpProc(t, procRoot, 451)
	writeFakeTmpUID(t, procDir, os.Getuid())
	if err := os.Symlink(outside, filepath.Join(procDir, "fd", "3")); err != nil {
		t.Fatal(err)
	}
	item := policy.Item{Entry: record.Entry{Path: entryPath, Dir: true}, OwnerKey: "owner"}
	groups, _, err := varTmpGroups(context.Background(), root, []policy.Item{item}, now, 7*24*time.Hour,
		1, os.Getuid(), procRoot, nil)
	if err != nil || len(groups) != 0 {
		t.Fatalf("открытая внешняя жёсткая ссылка не заняла запись: groups=%+v err=%v", groups, err)
	}
}

func TestTmpGroupsScansVarTmpOnDailySchedule(t *testing.T) {
	a := &app{uid: os.Getuid(), varTmpLastScan: time.Now().Add(-time.Hour)}
	cfg := policy.Default(t.TempDir())
	cfg.Roots = []string{"/tmp", varTmpRoot}
	cfg.VarTmpInterval = policy.Duration(24 * time.Hour)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	items := []policy.Item{{Entry: record.Entry{Path: filepath.Join(varTmpRoot, "candidate")}}}
	tmpItems, groups, _, _, err := a.tmpGroups(ctx, &cfg, time.Now(), items)
	if err != nil {
		t.Fatalf("/var/tmp обходился до суточного срока: %v", err)
	}
	if len(tmpItems) != 0 || len(groups) != 0 {
		t.Fatalf("/var/tmp не должен попадать в обычный проход между суточными проверками: items=%+v groups=%+v", tmpItems, groups)
	}
}

func TestVarTmpScanFailureDoesNotAdvanceDailySchedule(t *testing.T) {
	a, _ := quietObservedApp(t)
	a.uid, a.procDir = os.Getuid(), t.TempDir()
	now := time.Now()
	a.varTmpLastScan = now.Add(-25 * time.Hour)
	previous := a.varTmpLastScan
	cfg := policy.Default(t.TempDir())
	cfg.Roots, cfg.VarTmpInterval = []string{"/tmp", varTmpRoot}, policy.Duration(24*time.Hour)
	items := []policy.Item{{Entry: record.Entry{Path: filepath.Join(varTmpRoot, "gone")}}}
	_, _, _, scanned, err := a.tmpGroups(context.Background(), &cfg, now, items)
	if err != nil || !scanned || !a.varTmpLastScan.Equal(previous) {
		t.Fatalf("сбор заранее зафиксировал проход: scanned=%v last=%s err=%v", scanned, a.varTmpLastScan, err)
	}
	a.finishVarTmpScan(now, scanned, true)
	_, _, _, scanned, err = a.tmpGroups(context.Background(), &cfg, now.Add(time.Minute), items)
	if err != nil || !scanned || !a.varTmpLastScan.Equal(previous) {
		t.Fatalf("после ошибки отправки следующий цикл не повторил сбор: scanned=%v last=%s err=%v", scanned, a.varTmpLastScan, err)
	}
	a.finishVarTmpScan(now.Add(time.Minute), scanned, false)
	if !a.varTmpLastScan.Equal(now.Add(time.Minute)) {
		t.Fatalf("успешно отправленный проход не зафиксирован: %s", a.varTmpLastScan)
	}
	_, _, _, scanned, err = a.tmpGroups(context.Background(), &cfg, now.Add(time.Hour), items)
	if err != nil || scanned {
		t.Fatalf("после успеха проход повторился раньше суточного срока: scanned=%v err=%v", scanned, err)
	}
}

func TestUnlistedVarTmpCandidateRetriesAfterSendFailure(t *testing.T) {
	a, _ := quietObservedApp(t)
	now := time.Now()
	a.varTmpLastScan = now.Add(-25 * time.Hour)
	summary := policy.Summary{Unlisted: 5, UnlistedVarTmp: 1}
	if !summaryHasVarTmp(&summary) {
		t.Fatal("непоказанный кандидат /var/tmp не учитывается при ошибке отправки")
	}
	a.finishVarTmpScan(now, true, summaryHasVarTmp(&summary))
	if !a.varTmpLastScan.Before(now) {
		t.Fatal("ошибка письма с непоказанным кандидатом зафиксировала суточный проход")
	}
	_, _, _, scanned, err := a.tmpGroups(context.Background(), &policy.Config{
		Roots: []string{varTmpRoot}, VarTmpInterval: policy.Duration(24 * time.Hour),
	}, now.Add(time.Minute), []policy.Item{{Entry: record.Entry{Path: filepath.Join(varTmpRoot, "candidate")}}})
	if err != nil || !scanned {
		t.Fatalf("после ошибки отправки следующий цикл не обошёл /var/tmp: scanned=%v err=%v", scanned, err)
	}
}

func writeFakeTmpUID(t *testing.T, procDir string, uid int) {
	t.Helper()
	text := fmt.Sprintf("Name:\tfake\nUid:\t%d\t%d\t%d\t%d\n", uid, uid, uid, uid)
	if err := os.WriteFile(filepath.Join(procDir, "status"), []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestNewestRegularFileYieldsAndStopsOnCancellation(t *testing.T) {
	dir := t.TempDir()
	for i := range 300 {
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("file-%03d", i)), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	calls := 0
	_, err := newestRegularFile(ctx, dir, new(int), func(context.Context) (bool, error) {
		calls++
		cancel()
		return false, nil
	})
	if !errors.Is(err, context.Canceled) || calls != 1 {
		t.Fatalf("scan cancellation = err %v, yield calls %d; want canceled and 1 yield", err, calls)
	}
}

func TestVarTmpFreshFileStopsEntryWalkEarly(t *testing.T) {
	dir := t.TempDir()
	fresh := filepath.Join(dir, "a-fresh")
	if err := os.WriteFile(fresh, []byte("fresh"), 0o600); err != nil {
		t.Fatal(err)
	}
	stamp := time.Now()
	if err := os.Chtimes(fresh, stamp, stamp); err != nil {
		t.Fatal(err)
	}
	for i := range 40 {
		if err := os.WriteFile(filepath.Join(dir, "z-old-"+fmt.Sprint(i)), []byte("old"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	seen := 0
	_, _, freshFound, err := inspectVarTmpEntry(context.Background(), dir, time.Now().Add(-7*24*time.Hour), &seen, nil)
	if err != nil || !freshFound || seen >= 42 {
		t.Fatalf("свежая запись не завершила обход рано: fresh=%v seen=%d err=%v", freshFound, seen, err)
	}
}

func TestVarTmpRootConfigDefaultAndOverride(t *testing.T) {
	c := policy.Default(t.TempDir())
	if len(c.Roots) != 1 || c.Roots[0] != "/tmp" {
		t.Fatalf("корни по умолчанию = %v", c.Roots)
	}
	c.Roots = []string{"/tmp", "/var/tmp"}
	if err := c.Validate(t.TempDir()); err != nil {
		t.Fatal(err)
	}
}

func TestTrackInstancesUsesConfiguredTmpRoots(t *testing.T) {
	home := t.TempDir()
	configPath := filepath.Join(home, "config.toml")
	if err := os.WriteFile(configPath, []byte("[tmp]\nroots = [\"/tmp\", \"/var/tmp\"]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	a := &app{home: home, cfgPath: configPath, stateDir: filepath.Join(home, "state"), uid: os.Getuid(), log: slog.Default()}
	instances := a.trackInstances()
	if len(instances) == 0 || instances[0].Name != "track" || len(instances[0].Roots) != 2 || instances[0].Roots[1] != "/var/tmp" {
		t.Fatalf("корни tracker = %+v; ожидались /tmp и /var/tmp", instances)
	}
}
