package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/config"
	"github.com/aiseeq/aguard/internal/guide"
	"github.com/aiseeq/aguard/internal/policy"
	"github.com/aiseeq/aguard/internal/record"
	"github.com/aiseeq/akit/v2/proc"
	"github.com/aiseeq/akit/v2/session"
)

func BenchmarkVarTmpGroupsWithKeys(b *testing.B) {
	const entryCount = 200
	const filesPerEntry = 100
	root, procRoot := b.TempDir(), b.TempDir()
	items := make([]policy.Item, 0, entryCount)
	keys := make(map[string]varTmpKey, entryCount)
	stamp := time.Now().Add(-30 * 24 * time.Hour)
	for entryIndex := range entryCount {
		path := filepath.Join(root, fmt.Sprintf("entry-%03d", entryIndex))
		if err := os.Mkdir(path, 0o700); err != nil {
			b.Fatal(err)
		}
		for fileIndex := range filesPerEntry {
			file := filepath.Join(path, fmt.Sprintf("file-%03d", fileIndex))
			if entryIndex > 0 && fileIndex == 0 {
				if err := os.Link(filepath.Join(root, "entry-000", "file-000"), file); err != nil {
					b.Fatal(err)
				}
				continue
			}
			if err := os.WriteFile(file, []byte("benchmark payload"), 0o600); err != nil {
				b.Fatal(err)
			}
			if err := os.Chtimes(file, stamp, stamp); err != nil {
				b.Fatal(err)
			}
		}
		info, err := os.Stat(path)
		if err != nil {
			b.Fatal(err)
		}
		stat := info.Sys().(*syscall.Stat_t)
		items = append(items, policy.Item{Entry: record.Entry{Path: path, Dir: true, UID: os.Getuid()}, OwnerKey: "benchmark"})
		keys[path] = varTmpKey{Path: path, Dev: uint64(stat.Dev), Ino: stat.Ino}
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, _, _, err := varTmpGroupsWithKeys(context.Background(), root, items, keys, time.Now(), 7*24*time.Hour, 1, os.Getuid(), procRoot, nil); err != nil {
			b.Fatal(err)
		}
	}
}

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
	a := &app{uid: os.Getuid(), varTmpLedger: varTmpLedger{varTmpLastScan: time.Now().Add(-time.Hour)}}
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
	a.uid, a.procDir, a.varTmpRootDir = os.Getuid(), t.TempDir(), filepath.Join(t.TempDir(), "missing-root")
	now := time.Now()
	a.varTmpLastScan = now.Add(-25 * time.Hour)
	previous := a.varTmpLastScan
	cfg := policy.Default(t.TempDir())
	cfg.Roots, cfg.VarTmpInterval = []string{"/tmp", varTmpRoot}, policy.Duration(24*time.Hour)
	items := []policy.Item{{Entry: record.Entry{Path: filepath.Join(varTmpRoot, "gone")}}}
	_, _, _, scanned, err := a.tmpGroups(context.Background(), &cfg, now, items)
	if err != nil || scanned || !a.varTmpLastScan.Equal(previous) {
		t.Fatalf("сбор заранее зафиксировал проход: scanned=%v last=%s err=%v", scanned, a.varTmpLastScan, err)
	}
	a.finishVarTmpScan(now, scanned, true, false)
	_, _, _, scanned, err = a.tmpGroups(context.Background(), &cfg, now.Add(time.Minute), items)
	if err != nil || scanned || !a.varTmpLastScan.Equal(previous) {
		t.Fatalf("после ошибки отправки следующий цикл не повторил сбор: scanned=%v last=%s err=%v", scanned, a.varTmpLastScan, err)
	}
}

func TestUnlistedVarTmpCandidateRetriesAfterSendFailure(t *testing.T) {
	a, _ := quietObservedApp(t)
	a.uid, a.procDir, a.varTmpRootDir = os.Getuid(), t.TempDir(), t.TempDir()
	now := time.Now()
	a.varTmpLastScan = now.Add(-25 * time.Hour)
	summary := policy.Summary{Unlisted: 5, UnlistedVarTmp: 1}
	if !summaryHasVarTmp(&summary) {
		t.Fatal("непоказанный кандидат /var/tmp не учитывается при ошибке отправки")
	}
	a.finishVarTmpScan(now, true, summaryHasVarTmp(&summary), false)
	if !a.varTmpLastScan.Before(now) {
		t.Fatal("ошибка письма с непоказанным кандидатом зафиксировала суточный проход")
	}
	_, _, _, scanned, err := a.tmpGroups(context.Background(), &policy.Config{
		Roots: []string{varTmpRoot}, VarTmp: true, VarTmpInterval: policy.Duration(24 * time.Hour),
	}, now.Add(time.Minute), []policy.Item{{Entry: record.Entry{Path: filepath.Join(varTmpRoot, "candidate")}}})
	if err != nil || !scanned {
		t.Fatalf("после ошибки отправки следующий цикл не обошёл /var/tmp: scanned=%v err=%v", scanned, err)
	}
}

func writeFakeTmpUID(t *testing.T, procDir string, uid int) {
	t.Helper()
	text := fmt.Sprintf("Name:	fake\nUid:	%d	%d	%d	%d\n", uid, uid, uid, uid)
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

// Живой обход 05.12 21:11: Yielder.Wait без паузы отвечает (false, nil), и обход /var/tmp
// отменял сам себя на каждой записи крупнее track.YieldEvery файлов.
func TestNewestRegularFileContinuesWhenYieldDoesNotPause(t *testing.T) {
	dir := t.TempDir()
	for i := range 300 {
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("file-%03d", i)), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	newest := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(filepath.Join(dir, "file-299"), newest, newest); err != nil {
		t.Fatal(err)
	}
	for i := range 299 {
		old := newest.Add(-time.Hour)
		if err := os.Chtimes(filepath.Join(dir, fmt.Sprintf("file-%03d", i)), old, old); err != nil {
			t.Fatal(err)
		}
	}
	for _, paused := range []bool{false, true} {
		calls := 0
		got, err := newestRegularFile(context.Background(), dir, new(int), func(context.Context) (bool, error) {
			calls++
			return paused, nil
		})
		if err != nil || calls == 0 || !got.Equal(newest) {
			t.Fatalf("paused=%v: newest %v err %v yield calls %d; want %v, nil, >0", paused, got, err, calls, newest)
		}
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
	if !varTmpScanDue(&c, time.Time{}, time.Now()) {
		t.Fatal("обход /var/tmp по умолчанию не включён без корня в tmp.roots")
	}
	c.VarTmp = false
	if varTmpScanDue(&c, time.Time{}, time.Now()) {
		t.Fatal("tmp.var_tmp=false не отключил обход")
	}
}

func TestVarTmpIndependentRootFindsEntriesAndChecksHolders(t *testing.T) {
	root, procRoot, stateDir := t.TempDir(), t.TempDir(), t.TempDir()
	var logs bytes.Buffer
	a := &app{uid: os.Getuid(), procDir: procRoot, stateDir: stateDir, varTmpRootDir: root,
		log: slog.New(slog.NewTextHandler(&logs, nil))}
	cfg := policy.Default(t.TempDir())
	cfg.Policy.MinEntry = 1
	cfg.VarTmpAge = policy.Duration(7 * 24 * time.Hour)
	first, _, _, scanned, err := a.tmpGroups(context.Background(), &cfg, time.Now(), nil)
	if err != nil || !scanned || len(first) != 0 {
		t.Fatalf("первый независимый обход пустого корня: items=%v scanned=%v err=%v", first, scanned, err)
	}
	if !strings.Contains(logs.String(), "засев /var/tmp: 0 записей") {
		t.Fatalf("нет строки засева: %s", logs.String())
	}
	if err := a.finishVarTmpScan(time.Now(), true, false, false); err != nil {
		t.Fatal(err)
	}
	makeOld := func(name string) string {
		t.Helper()
		path := filepath.Join(root, name)
		if err := os.Mkdir(path, 0o700); err != nil {
			t.Fatal(err)
		}
		file := filepath.Join(path, "data")
		if err := os.WriteFile(file, []byte("old contents"), 0o600); err != nil {
			t.Fatal(err)
		}
		stamp := time.Now().Add(-9 * 24 * time.Hour)
		if err := os.Chtimes(file, stamp, stamp); err != nil {
			t.Fatal(err)
		}
		return path
	}
	unheld := makeOld("unheld")
	held := makeOld("held")
	proc := filepath.Join(procRoot, "778")
	if err := os.MkdirAll(proc, 0o700); err != nil {
		t.Fatal(err)
	}
	writeFakeTmpUID(t, proc, os.Getuid())
	if err := os.WriteFile(filepath.Join(proc, "comm"), []byte("holder\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(proc, "cmdline"), []byte("holder\x00"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(held, filepath.Join(proc, "cwd")); err != nil {
		t.Fatal(err)
	}
	a.varTmpLastScan = time.Now().Add(-25 * time.Hour)
	_, groups, _, scanned, err := a.tmpGroups(context.Background(), &cfg, time.Now(), nil)
	if err != nil || !scanned || len(groups) != 1 || len(groups[0].Items) != 1 || groups[0].Items[0].Entry.Path != unheld {
		t.Fatalf("обход корня/проверка держателей: groups=%+v scanned=%v err=%v", groups, scanned, err)
	}
	send, _ := cfg.Plan(time.Now(), groups, tmpPlanLive{target: policy.Target{Name: cfg.Lead}}, &policy.UserState{}, 1)
	if len(send) != 1 || send[0].Target.Name != cfg.Lead {
		t.Fatalf("старая запись неизвестного владельца не направлена лиду: %+v", send)
	}
}

func TestVarTmpSeedPersistsAcrossRestartAndAllowsNewlyExpiredEntry(t *testing.T) {
	root, stateDir := t.TempDir(), t.TempDir()
	now := time.Now().Truncate(time.Second)
	makeEntry := func(name string, stamp time.Time) string {
		t.Helper()
		path := filepath.Join(root, name)
		if err := os.Mkdir(path, 0o700); err != nil {
			t.Fatal(err)
		}
		file := filepath.Join(path, "data")
		if err := os.WriteFile(file, []byte("seed test data"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(file, stamp, stamp); err != nil {
			t.Fatal(err)
		}
		return file
	}
	oldFile := makeEntry("already-old", now.Add(-9*24*time.Hour))
	appFor := func() *app {
		return &app{uid: os.Getuid(), procDir: t.TempDir(), stateDir: stateDir, varTmpRootDir: root,
			log: slog.New(slog.DiscardHandler)}
	}
	cfg := policy.Default(t.TempDir())
	cfg.Policy.MinEntry = 1
	cfg.VarTmpAge = policy.Duration(7 * 24 * time.Hour)
	a1 := appFor()
	_, groups, _, scanned, err := a1.tmpGroups(context.Background(), &cfg, now, nil)
	if err != nil || !scanned || len(groups) != 0 {
		t.Fatalf("первый обход не должен уведомлять о старой записи: groups=%+v scanned=%v err=%v", groups, scanned, err)
	}
	if err := a1.finishVarTmpScan(now, scanned, false, false); err != nil {
		t.Fatal(err)
	}
	seedData, err := os.ReadFile(filepath.Join(stateDir, "tmp", "var-tmp-state.json"))
	if err != nil {
		t.Fatalf("файл засева не записан: %v", err)
	}
	var seeded varTmpPersistentState
	if err := json.Unmarshal(seedData, &seeded); err != nil || len(seeded.Seeded) != 1 || seeded.Seeded[0].Path != filepath.Dir(oldFile) {
		t.Fatalf("содержимое засева = %+v err=%v", seeded, err)
	}
	a2 := appFor()
	_, groups, _, scanned, err = a2.tmpGroups(context.Background(), &cfg, now.Add(time.Minute), nil)
	if err != nil || scanned || len(groups) != 0 {
		t.Fatalf("засев не пережил перезапуск: groups=%+v scanned=%v err=%v", groups, scanned, err)
	}
	a2.varTmpLastScan = now.Add(-25 * time.Hour)
	newFile := makeEntry("newly-expired", now)
	stamp := now.Add(-8 * 24 * time.Hour)
	if err := os.Chtimes(newFile, stamp, stamp); err != nil {
		t.Fatal(err)
	}
	_, groups, _, scanned, err = a2.tmpGroups(context.Background(), &cfg, now.Add(2*time.Minute), nil)
	if err != nil || !scanned || len(groups) != 1 || groups[0].Items[0].Entry.Path != filepath.Dir(newFile) {
		t.Fatalf("новая состарившаяся запись не попала в сводку: groups=%+v scanned=%v err=%v", groups, scanned, err)
	}
}

func TestVarTmpEntryErrorsAreSkippedAndLaterOldEntryIsReported(t *testing.T) {
	root, stateDir := t.TempDir(), t.TempDir()
	now := time.Now().Truncate(time.Second)
	makeOld := func(name string, stamp time.Time) string {
		t.Helper()
		path := filepath.Join(root, name)
		if err := os.Mkdir(path, 0o700); err != nil {
			t.Fatal(err)
		}
		file := filepath.Join(path, "data")
		if err := os.WriteFile(file, []byte("old data"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(file, stamp, stamp); err != nil {
			t.Fatal(err)
		}
		return path
	}
	seeded := makeOld("seeded", now.Add(-9*24*time.Hour))
	brokenLink := filepath.Join(root, "broken-link")
	if err := os.Symlink(filepath.Join(root, "missing-target"), brokenLink); err != nil {
		t.Fatal(err)
	}
	disappeared := makeOld("disappeared", now.Add(-9*24*time.Hour))
	var logs bytes.Buffer
	a := &app{uid: os.Getuid(), procDir: t.TempDir(), stateDir: stateDir, varTmpRootDir: root,
		log: slog.New(slog.NewTextHandler(&logs, nil)), varTmpStat: func(path string) (os.FileInfo, error) {
			if path == disappeared {
				return nil, os.ErrNotExist
			}
			return os.Stat(path)
		}}
	cfg := policy.Default(t.TempDir())
	cfg.Policy.MinEntry = 1
	cfg.VarTmpAge = policy.Duration(7 * 24 * time.Hour)
	_, groups, _, scanned, err := a.tmpGroups(context.Background(), &cfg, now, nil)
	if err != nil || !scanned || len(groups) != 0 {
		t.Fatalf("засев не прошёл при ошибках отдельных записей: groups=%+v scanned=%v err=%v", groups, scanned, err)
	}
	if err := a.finishVarTmpScan(now, scanned, false, false); err != nil {
		t.Fatal(err)
	}
	seedData, err := os.ReadFile(filepath.Join(stateDir, "tmp", "var-tmp-state.json"))
	if err != nil {
		t.Fatal(err)
	}
	var seedState varTmpPersistentState
	if err := json.Unmarshal(seedData, &seedState); err != nil || len(seedState.Seeded) != 1 || seedState.Seeded[0].Path != seeded {
		t.Fatalf("засев после пропущенных записей = %+v, err=%v", seedState.Seeded, err)
	}
	if !strings.Contains(logs.String(), brokenLink) || !strings.Contains(logs.String(), disappeared) {
		t.Fatalf("журнал не называет оба пропущенных пути: %s", logs.String())
	}
	newEntry := makeOld("new-expired", now.Add(-9*24*time.Hour))
	a.varTmpLastScan = now.Add(-25 * time.Hour)
	_, groups, _, scanned, err = a.tmpGroups(context.Background(), &cfg, now.Add(time.Hour), nil)
	if err != nil || !scanned || len(groups) != 1 || groups[0].Items[0].Entry.Path != newEntry {
		t.Fatalf("новая старая запись после засева не отобрана: groups=%+v scanned=%v err=%v", groups, scanned, err)
	}
}

func TestVarTmpReportedStateAndScanTimeSurviveRestart(t *testing.T) {
	root, stateDir := t.TempDir(), t.TempDir()
	path := filepath.Join(root, "reported")
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	f := filepath.Join(path, "data")
	if err := os.WriteFile(f, []byte("old data"), 0o600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-9 * 24 * time.Hour)
	if err := os.Chtimes(f, old, old); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	st := info.Sys().(*syscall.Stat_t)
	key := varTmpKey{Path: path, Dev: uint64(st.Dev), Ino: st.Ino}
	now := time.Now()
	state := varTmpPersistentState{LastScan: now, Reported: []varTmpKey{key}}
	data, _ := json.Marshal(state)
	statePath := filepath.Join(stateDir, "tmp", "var-tmp-state.json")
	if err := os.MkdirAll(filepath.Dir(statePath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(statePath, data, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := policy.Config{VarTmp: true, VarTmpInterval: policy.Duration(24 * time.Hour), VarTmpAge: policy.Duration(7 * 24 * time.Hour), Policy: policy.LimitsConfig{MinEntry: 1}}
	appFor := func() *app {
		return &app{stateDir: stateDir, uid: os.Getuid(), procDir: t.TempDir(), varTmpRootDir: root}
	}
	a := appFor()
	_, groups, _, scanned, err := a.tmpGroups(context.Background(), &cfg, now.Add(25*time.Hour), nil)
	if err != nil || !scanned || len(groups) != 0 {
		t.Fatalf("повторное сообщение: groups=%+v scanned=%v err=%v", groups, scanned, err)
	}
	if err := a.finishVarTmpScan(now.Add(25*time.Hour), true, false, false); err != nil {
		t.Fatal(err)
	}
	restarted := appFor()
	_, groups, _, scanned, err = restarted.tmpGroups(context.Background(), &cfg, now.Add(26*time.Hour), nil)
	if err != nil || scanned || len(groups) != 0 {
		t.Fatalf("внеочередной обход после рестарта: groups=%+v scanned=%v err=%v", groups, scanned, err)
	}
	_, groups, _, scanned, err = restarted.tmpGroups(context.Background(), &cfg, now.Add(50*time.Hour), nil)
	if err != nil || !scanned || len(groups) != 0 {
		t.Fatalf("повтор после суточного обхода: groups=%+v scanned=%v err=%v", groups, scanned, err)
	}
	if err := os.RemoveAll(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	f = filepath.Join(path, "data")
	if err := os.WriteFile(f, []byte("replacement"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(f, old, old); err != nil {
		t.Fatal(err)
	}
	restarted.varTmpLastScan = now.Add(-25 * time.Hour)
	_, groups, _, scanned, err = restarted.tmpGroups(context.Background(), &cfg, now.Add(51*time.Hour), nil)
	if err != nil || !scanned || len(groups) != 1 {
		t.Fatalf("новый inode не сообщён: groups=%+v scanned=%v err=%v", groups, scanned, err)
	}
}

func TestVarTmpReportedKeysRespectMaxListed(t *testing.T) {
	var candidates []varTmpKey
	sum := &policy.Summary{}
	for i := range 16 {
		path := filepath.Join("/var/tmp", fmt.Sprintf("entry-%02d", i))
		candidates = append(candidates, varTmpKey{Path: path, Dev: 1, Ino: uint64(i + 1)})
		sum.Lines = append(sum.Lines, policy.Line{Item: policy.Item{Entry: record.Entry{Path: path}}})
	}
	first := varTmpSummaryKeys(sum, candidates, 15)
	cfg := policy.Default(t.TempDir())
	cfg.Policy.MaxListed = 15
	message := cfg.Message(sum, time.Now(), false)
	if !strings.Contains(message, candidates[14].Path) || strings.Contains(message, candidates[15].Path) {
		t.Fatalf("первая сводка нарушила max_listed: %s", message)
	}
	if len(first) != 15 || first[0].Path != candidates[0].Path || first[14].Path != candidates[14].Path {
		t.Fatalf("ключи первой сводки = %+v; ожидаются первые 15", first)
	}
	remaining := candidates[15:]
	sum.Lines = sum.Lines[15:]
	second := varTmpSummaryKeys(sum, remaining, 15)
	message = cfg.Message(sum, time.Now(), false)
	if !strings.Contains(message, candidates[15].Path) {
		t.Fatalf("следующая сводка не назвала шестнадцатую запись: %s", message)
	}
	if len(second) != 1 || second[0] != candidates[15] {
		t.Fatalf("ключи следующей сводки = %+v; ожидается шестнадцатая запись", second)
	}
}

func TestVarTmpCorruptStateDoesNotSuppressTmpGroups(t *testing.T) {
	stateDir, root := t.TempDir(), t.TempDir()
	var logs bytes.Buffer
	a := &app{uid: os.Getuid(), stateDir: stateDir, varTmpRootDir: root, log: slog.New(slog.NewTextHandler(&logs, nil))}
	statePath := a.varTmpStatePath()
	if err := os.MkdirAll(filepath.Dir(statePath), 0o700); err != nil {
		t.Fatal(err)
	}
	corrupt := []byte("{broken")
	if err := os.WriteFile(statePath, corrupt, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := policy.Default(t.TempDir())
	cfg.VarTmp = true
	cfg.Policy.MinEntry, cfg.Policy.MinOwner, cfg.Policy.BudgetGBM = 1, 1, 0.01
	now := time.Now()
	item := policy.Item{Entry: record.Entry{Path: "/tmp/old", Born: now.Add(-24 * time.Hour), Bytes: 1 << 20}, Class: policy.ClassNonAgent, OwnerKey: "tmp-owner"}
	tmpItems, groups, varGroups, _, scanned, err := a.tmpGroupsDetailed(context.Background(), &cfg, now, []policy.Item{item})
	if err != nil || len(tmpItems) != 1 || len(groups) == 0 || len(varGroups) != 0 || scanned || !strings.Contains(logs.String(), "состояние обхода /var/tmp не прочитано") {
		t.Fatalf("повреждённое состояние затронуло /tmp: items=%d groups=%+v varGroups=%+v scanned=%v err=%v", len(tmpItems), groups, varGroups, scanned, err)
	}
	disabled := cfg
	disabled.VarTmp = false
	other := &app{uid: os.Getuid(), stateDir: stateDir, varTmpRootDir: root, log: slog.New(slog.NewTextHandler(&logs, nil))}
	tmpItems, groups, varGroups, _, scanned, err = other.tmpGroupsDetailed(context.Background(), &disabled, now, []policy.Item{item})
	if err != nil || len(tmpItems) != 1 || len(groups) == 0 || len(varGroups) != 0 || scanned {
		t.Fatalf("var_tmp=false затронуло /tmp: items=%d groups=%+v scanned=%v err=%v", len(tmpItems), groups, scanned, err)
	}
	after, err := os.ReadFile(statePath)
	if err != nil || !bytes.Equal(after, corrupt) {
		t.Fatalf("повреждённое состояние изменилось: data=%q err=%v", after, err)
	}
}

func TestVarTmpSummaryReportedOnlyAfterSuccessfulAlertSend(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	path := filepath.Join(t.TempDir(), "old-entry")
	key := varTmpKey{Path: path, Dev: 11, Ino: 22}
	item := policy.Item{Entry: record.Entry{Path: path, Born: now.Add(-8 * 24 * time.Hour), Bytes: 1024}}
	group := policy.Group{Items: []policy.Item{item}}
	target := policy.Target{Name: "lead", Pid: 123, Socket: "socket"}
	summary := varTmpSummary(target, []policy.Group{group}, now, 1)
	newApp := func() *app {
		return &app{
			log:          slog.New(slog.DiscardHandler),
			varTmpLedger: varTmpLedger{varTmpPending: &varTmpPersistentState{}, varTmpPendingKeys: []varTmpKey{key}},
		}
	}
	cfg := policy.Default(t.TempDir())
	cfg.Policy.MaxListed = 15
	var sends int
	var sentMessage string
	send := func(_ *policy.Config, _ policy.Target, _ guide.Kind, msg string) error {
		sends++
		sentMessage = msg
		return nil
	}

	a := newApp()
	cfg.Mode = policy.ModeObserve
	if failed := a.sendVarTmpSummary(&cfg, summary, now, send); failed {
		t.Fatal("observe вернул ошибку отправки")
	}
	if len(a.varTmpPending.Reported) != 0 || sends != 0 {
		t.Fatalf("observe отметил запись сообщённой: Reported=%+v sends=%d", a.varTmpPending.Reported, sends)
	}

	cfg.Mode = policy.ModeAlert
	if failed := a.sendVarTmpSummary(&cfg, summary, now, send); failed {
		t.Fatal("успешная alert-отправка отмечена как ошибка")
	}
	if sends != 1 || !strings.Contains(sentMessage, path) || len(a.varTmpPending.Reported) != 1 || a.varTmpPending.Reported[0] != key {
		t.Fatalf("успешная отправка не сообщила запись: sends=%d message=%q Reported=%+v", sends, sentMessage, a.varTmpPending.Reported)
	}

	failedApp := newApp()
	cfg.Mode = policy.ModeAlert
	if failed := failedApp.sendVarTmpSummary(&cfg, summary, now, func(*policy.Config, policy.Target, guide.Kind, string) error {
		return errors.New("send failed")
	}); !failed {
		t.Fatal("ошибка отправки не была возвращена")
	}
	if len(failedApp.varTmpPending.Reported) != 0 {
		t.Fatalf("неуспешная отправка добавила Reported: %+v", failedApp.varTmpPending.Reported)
	}
}

func TestVarTmpRoundContextSendsNewExpiredUnheldEntryOnce(t *testing.T) {
	root, procRoot, stateDir := t.TempDir(), t.TempDir(), t.TempDir()
	now := time.Now().Truncate(time.Second)
	sock := filepath.Join(t.TempDir(), "lead.sock")
	listener, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	received := make(chan string, 2)
	stopAccept := make(chan struct{})
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			message, readErr := io.ReadAll(conn)
			_ = conn.Close()
			if readErr != nil {
				received <- "read error: " + readErr.Error()
			} else {
				received <- string(message)
			}
			select {
			case <-stopAccept:
				return
			default:
			}
		}
	}()
	defer close(stopAccept)

	stat, err := proc.ReadStat("/proc", os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	a := &app{uid: os.Getuid(), procDir: procRoot, stateDir: stateDir, varTmpRootDir: root,
		reg: session.Registry{Dir: filepath.Join(t.TempDir(), "sessions"), ProcRoot: "/proc"},
		log: slog.New(slog.DiscardHandler), now: func() time.Time { return now }}
	if err := os.MkdirAll(a.reg.Dir, 0o700); err != nil {
		t.Fatal(err)
	}
	info, err := json.Marshal(session.Info{Pid: os.Getpid(), ProcStart: stat.Start, Name: "lead", SocketPath: sock})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(a.reg.Dir, fmt.Sprintf("%d.json", os.Getpid())), info, 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := policy.Default(t.TempDir())
	cfg.Mode = policy.ModeAlert
	cfg.VarTmpAge = policy.Duration(7 * 24 * time.Hour)
	cfg.Policy.MinEntry, cfg.Policy.MinOwner = 1, 1
	cfg.RunDir, cfg.TrackDir = t.TempDir(), t.TempDir()
	for _, dir := range []string{cfg.RunDir, cfg.TrackDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		b, err := json.Marshal(record.State{Updated: now})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, record.StateFile), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := a.tmpRoundContext(context.Background(), &cfg, false); err != nil {
		t.Fatalf("первичный засев /var/tmp: %v", err)
	}

	makeOld := func(name string) string {
		t.Helper()
		path := filepath.Join(root, name)
		if err := os.Mkdir(path, 0o700); err != nil {
			t.Fatal(err)
		}
		file := filepath.Join(path, "data")
		if err := os.WriteFile(file, []byte("old entry"), 0o600); err != nil {
			t.Fatal(err)
		}
		stamp := now.Add(-8 * 24 * time.Hour)
		if err := os.Chtimes(file, stamp, stamp); err != nil {
			t.Fatal(err)
		}
		return path
	}
	unheld := makeOld("new-unheld")
	held := makeOld("new-held")
	procDir := fakeTmpProc(t, procRoot, 781)
	writeFakeTmpUID(t, procDir, os.Getuid())
	if err := os.WriteFile(filepath.Join(procDir, "comm"), []byte("holder\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(procDir, "cmdline"), []byte("holder\x00"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(held, filepath.Join(procDir, "cwd")); err != nil {
		t.Fatal(err)
	}

	a.varTmpLastScan = now.Add(-25 * time.Hour)
	if err := a.tmpRoundContext(context.Background(), &cfg, false); err != nil {
		t.Fatalf("обход и отправка /var/tmp: %v", err)
	}
	select {
	case message := <-received:
		if !strings.Contains(message, unheld) || strings.Contains(message, held) {
			t.Fatalf("письмо должно содержать только незанятую запись %q: %s", unheld, message)
		}
	case <-time.After(time.Second):
		t.Fatal("письмо лиду не пришло")
	}

	a.varTmpLastScan = now.Add(-25 * time.Hour)
	if err := a.tmpRoundContext(context.Background(), &cfg, false); err != nil {
		t.Fatalf("повторный проход /var/tmp: %v", err)
	}
	select {
	case message := <-received:
		t.Fatalf("повторный проход повторно отправил письмо: %s", message)
	case <-time.After(100 * time.Millisecond):
	}
}

func TestTmpPlanForgetsMissingEntriesWithoutVarTmp(t *testing.T) {
	cfg := policy.Default(t.TempDir())
	gone := policy.Item{Entry: record.Entry{Path: "/tmp/gone", Born: time.Now().Add(-time.Hour)}}
	key := policy.EntryKey(&gone)
	live := policy.Item{Entry: record.Entry{Path: "/tmp/live", Born: time.Now()}}
	liveKey := policy.EntryKey(&live)
	st := &policy.UserState{Mode: cfg.Mode, Alerts: map[string]*policy.AlertState{
		key: {}, liveKey: {},
	}}
	planTmp(&cfg, time.Now(), nil, nil, st, 1, []policy.Item{live})
	if _, ok := st.Alerts[key]; ok {
		t.Fatal("исчезнувшая запись /tmp осталась в состоянии планировщика")
	}
	if _, ok := st.Alerts[liveKey]; !ok {
		t.Fatal("Forget стёр состояние живой записи /tmp")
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
	if len(instances) == 0 || instances[0].Name != "track" || len(instances[0].Roots) != 1 || instances[0].Roots[0] != "/tmp" {
		t.Fatalf("корни tracker = %+v; ожидался только /tmp", instances)
	}
}

// Слежение за следами берёт папки из [[disk.traces]]: список в коде отстал бы от настройки, как с переездом
// sc2go-scene-orders в /var/tmp. Справочные строки не отслеживаются.
func TestTrackInstancesUsesConfiguredTraces(t *testing.T) {
	home := t.TempDir()
	configPath := filepath.Join(home, "config.toml")
	row := "[[disk.traces]]\ndir = %q\nkind = \"прогон\"\nwhat = \"следы\"\nowner = \"lead\"\ncleanup = \"сам\"\n%s\n"
	text := fmt.Sprintf(row, "/var/tmp/runs", `lifetime = "24h"`) + fmt.Sprintf(row, "~/.cache/runs", `lifetime = "24h"`) +
		fmt.Sprintf(row, "~/.npm", "reference = true")
	if err := os.WriteFile(configPath, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	a := &app{home: home, cfgPath: configPath, stateDir: filepath.Join(home, "state"), uid: os.Getuid(), log: slog.Default()}
	got := map[string][]string{}
	for _, c := range a.trackInstances() {
		got[c.Name] = c.Containers
	}
	if want := []string{"/var/tmp/runs", filepath.Join(home, ".cache/runs")}; !slices.Equal(got["track-home"], want) {
		t.Fatalf("папки следов = %v; ожидались %v", got, want)
	}
}

func TestVarTmpConfigDefaultAndFalseOverride(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, "config.toml")
	if err := os.WriteFile(path, []byte("[tmp]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := config.Load(path, home, os.Getuid())
	if err != nil {
		t.Fatal(err)
	}
	if !c.Tmp.VarTmp || len(c.Tmp.Roots) != 1 || c.Tmp.Roots[0] != "/tmp" {
		t.Fatalf("дефолт tmp = roots %v, var_tmp %v", c.Tmp.Roots, c.Tmp.VarTmp)
	}
	if err := os.WriteFile(path, []byte("[tmp]\nvar_tmp = false\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err = config.Load(path, home, os.Getuid())
	if err != nil {
		t.Fatal(err)
	}
	if c.Tmp.VarTmp {
		t.Fatal("var_tmp=false загружен как включённый")
	}
}

func TestVarTmpUnreadableSeedIsRetained(t *testing.T) {
	root, stateDir := t.TempDir(), t.TempDir()
	path := filepath.Join(root, "old")
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(path, "data")
	if err := os.WriteFile(file, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-9 * 24 * time.Hour)
	if err := os.Chtimes(file, old, old); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	stat := info.Sys().(*syscall.Stat_t)
	key := varTmpKey{Path: path, Dev: uint64(stat.Dev), Ino: stat.Ino}
	now := time.Now()
	state := varTmpPersistentState{LastScan: now.Add(-25 * time.Hour), Seeded: []varTmpKey{key}}
	data, _ := json.Marshal(state)
	statePath := filepath.Join(stateDir, "tmp", "var-tmp-state.json")
	if err := os.MkdirAll(filepath.Dir(statePath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(statePath, data, 0o600); err != nil {
		t.Fatal(err)
	}
	fail := true
	a := &app{uid: os.Getuid(), stateDir: stateDir, procDir: t.TempDir(), varTmpRootDir: root, log: slog.New(slog.DiscardHandler), varTmpStat: func(p string) (os.FileInfo, error) {
		if fail && p == path {
			return nil, os.ErrPermission
		}
		return os.Stat(p)
	}}
	cfg := policy.Config{VarTmp: true, VarTmpInterval: policy.Duration(time.Hour), VarTmpAge: policy.Duration(7 * 24 * time.Hour), Policy: policy.LimitsConfig{MinEntry: 1}}
	_, groups, _, scanned, err := a.tmpGroups(context.Background(), &cfg, now, nil)
	if err != nil || !scanned || len(groups) != 0 {
		t.Fatalf("нечитаемая запись должна пропускаться: groups=%+v scanned=%v err=%v", groups, scanned, err)
	}
	if err := a.finishVarTmpScan(now, true, false, false); err != nil {
		t.Fatal(err)
	}
	written, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	var got varTmpPersistentState
	if err := json.Unmarshal(written, &got); err != nil || len(got.Seeded) != 1 || got.Seeded[0] != key {
		t.Fatalf("засев после Stat ошибки=%+v err=%v", got.Seeded, err)
	}
	fail = false
	a.varTmpLastScan = now.Add(-25 * time.Hour)
	_, groups, _, scanned, err = a.tmpGroups(context.Background(), &cfg, now.Add(time.Minute), nil)
	if err != nil || !scanned || len(groups) != 0 {
		t.Fatalf("после восстановления старая запись должна остаться засеянной: groups=%+v scanned=%v err=%v", groups, scanned, err)
	}
}

func TestVarTmpCorruptStateIsNotOverwrittenAndDryRunDoesNotWrite(t *testing.T) {
	root, stateDir := t.TempDir(), t.TempDir()
	path := filepath.Join(stateDir, "tmp", "var-tmp-state.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	bad := []byte("{broken")
	if err := os.WriteFile(path, bad, 0o600); err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	a := &app{uid: os.Getuid(), stateDir: stateDir, varTmpRootDir: root, log: slog.New(slog.NewTextHandler(&logs, nil))}
	cfg := policy.Config{VarTmp: true, VarTmpInterval: policy.Duration(time.Hour)}
	_, groups, _, scanned, err := a.tmpGroups(context.Background(), &cfg, time.Now(), nil)
	if err != nil || scanned || len(groups) != 0 || !strings.Contains(logs.String(), "состояние обхода /var/tmp не прочитано") {
		t.Fatalf("битое состояние: groups=%v scanned=%v err=%v logs=%s", groups, scanned, err, logs.String())
	}
	got, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(got, bad) {
		t.Fatalf("битый файл изменён: %q err=%v", got, err)
	}
	state := varTmpPersistentState{LastScan: time.Now(), Seeded: []varTmpKey{{Path: "/present"}}}
	data, _ := json.Marshal(state)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	a = &app{stateDir: stateDir, varTmpLedger: varTmpLedger{varTmpPending: &varTmpPersistentState{LastScan: time.Now().Add(time.Hour)}}}
	if err := a.finishVarTmpScan(time.Now(), true, false, true); err != nil {
		t.Fatal(err)
	}
	got, err = os.ReadFile(path)
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("dry-run изменил state file: %q err=%v", got, err)
	}
}

func TestVarTmpOneInitialStatAndVanishingEntryDoesNotStopScan(t *testing.T) {
	root, stateDir := t.TempDir(), t.TempDir()
	vanish := filepath.Join(root, "vanish")
	stay := filepath.Join(root, "stay")
	for _, p := range []string{vanish, stay} {
		if err := os.Mkdir(p, 0o700); err != nil {
			t.Fatal(err)
		}
		f := filepath.Join(p, "data")
		if err := os.WriteFile(f, []byte("old"), 0o600); err != nil {
			t.Fatal(err)
		}
		old := time.Now().Add(-9 * 24 * time.Hour)
		if err := os.Chtimes(f, old, old); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now()
	calls := map[string]int{}
	statePath := filepath.Join(stateDir, "tmp", "var-tmp-state.json")
	if err := os.MkdirAll(filepath.Dir(statePath), 0o700); err != nil {
		t.Fatal(err)
	}
	initial, _ := json.Marshal(varTmpPersistentState{LastScan: now.Add(-25 * time.Hour)})
	if err := os.WriteFile(statePath, initial, 0o600); err != nil {
		t.Fatal(err)
	}
	a := &app{uid: os.Getuid(), stateDir: stateDir, procDir: t.TempDir(), varTmpRootDir: root, log: slog.New(slog.DiscardHandler), varTmpStat: func(p string) (os.FileInfo, error) {
		calls[p]++
		info, err := os.Stat(p)
		if p == vanish && err == nil {
			if e := os.RemoveAll(p); e != nil {
				return nil, e
			}
		}
		return info, err
	}}
	cfg := policy.Config{VarTmp: true, VarTmpInterval: policy.Duration(time.Hour), VarTmpAge: policy.Duration(7 * 24 * time.Hour), Policy: policy.LimitsConfig{MinEntry: 1}}
	_, groups, _, scanned, err := a.tmpGroups(context.Background(), &cfg, now, nil)
	if err != nil || !scanned || len(groups) != 1 || groups[0].Items[0].Entry.Path != stay {
		t.Fatalf("исчезающая запись остановила проход: groups=%+v scanned=%v err=%v", groups, scanned, err)
	}
	if calls[vanish] != 1 || calls[stay] != 1 {
		t.Fatalf("Stat вызван повторно: %v", calls)
	}
	if err := a.finishVarTmpScan(now, true, false, false); err != nil {
		t.Fatal(err)
	}
	var state varTmpPersistentState
	data, err := os.ReadFile(a.varTmpStatePath())
	if err != nil || json.Unmarshal(data, &state) != nil || !state.LastScan.Equal(now) {
		t.Fatalf("время успешного обхода не сохранено: state=%+v err=%v", state, err)
	}
}

// Внешнюю ссылку удалили после поиска держателей: у файла записи одна ссылка, но открытый fd держит тот же inode —
// держатель находится без отбора по Nlink (ревью 1 var-tmp-pass-memory).
func TestVarTmpHardlinkHolderMatchesSingleLinkInode(t *testing.T) {
	entryPath := filepath.Join(t.TempDir(), "old")
	if err := os.Mkdir(entryPath, 0o700); err != nil {
		t.Fatal(err)
	}
	held := filepath.Join(entryPath, "held")
	if err := os.WriteFile(held, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(held)
	if err != nil {
		t.Fatal(err)
	}
	stat := info.Sys().(*syscall.Stat_t)
	holders := map[tmpFileID]tmpHolder{{device: uint64(stat.Dev), inode: stat.Ino}: {pid: 451, command: "holder"}}
	seen := 0
	holder, live, err := findVarTmpHardlinkHolder(context.Background(), entryPath, holders, &seen, nil)
	if err != nil || !live || holder.pid != 451 {
		t.Fatalf("держатель inode с одной ссылкой не найден: holder=%+v live=%v err=%v", holder, live, err)
	}
	if _, _, err := findVarTmpHardlinkHolder(context.Background(), filepath.Join(entryPath, "gone"), holders, &seen, nil); err == nil {
		t.Fatal("исчезнувшая запись не вернула ошибку второго обхода")
	}
}

// Быстрый путь без filepath.Rel держит границу компонента: «/var/tmp/ab» не внутри «/var/tmp/a» (ревью 1 var-tmp-pass-memory).
func TestInTmpEntryPrefixKeepsComponentBoundary(t *testing.T) {
	for path, want := range map[string]bool{
		"/var/tmp/a":     true,
		"/var/tmp/a/b":   true,
		"/var/tmp/ab":    false,
		"/var/tmp/ab/c":  false,
		"/var/tmp":       false,
		"/var/tmp/a/../": false,
	} {
		if got := inTmpEntry(path, []string{"/var/tmp/a"}); got != want {
			t.Errorf("inTmpEntry(%q, /var/tmp/a) = %v, want %v", path, got, want)
		}
	}
}
