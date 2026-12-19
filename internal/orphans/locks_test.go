package orphans

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/aiseeq/akit/v2/proc"
)

func graftTicketPath(t *testing.T, path, home string) bool {
	t.Helper()
	got, err := graftTicketFile(path, home)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func TestLockWaitersParsesOnlyPositiveWaiterPIDs(t *testing.T) {
	root := t.TempDir()
	contents := "1: -> FLOCK ADVISORY WRITE 1234 08:01:42 17 0 EOF\n" +
		"2: FLOCK ADVISORY WRITE 2345 08:01:42 18 0 EOF\n" +
		"3: -> POSIX ADVISORY READ -1 08:01:42 19 0 EOF\n" +
		"4: -> POSIX ADVISORY WRITE 3456 08:01:42 20 0 EOF\n" +
		"5: -> FLOCK ADVISORY WRITE 0 08:01:42 21 0 EOF\n"
	if err := os.WriteFile(filepath.Join(root, "locks"), []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	snapshot, err := ReadLocks(root)
	if err != nil {
		t.Fatal(err)
	}
	got := snapshot.waiters
	if len(got) != 2 {
		t.Fatalf("ожидающий PID: %v", got)
	}
	if _, ok := got[1234]; !ok {
		t.Fatalf("PID 1234 не распознан: %v", got)
	}
	if _, ok := got[3456]; !ok {
		t.Fatalf("ожидающий POSIX PID 3456 не распознан: %v", got)
	}
}

func TestMalformedLockWaiterMakesSnapshotUnknown(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "locks"), []byte("garbled ->\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	snapshot, err := ReadLocks(root)
	if err == nil || snapshot.known {
		t.Fatalf("битая строка ожидания должна дать неизвестный замер: known=%v err=%v", snapshot.known, err)
	}
}

func TestReadLiveGraftTicketsCountsOnlyLockedTicketInodes(t *testing.T) {
	procRoot, cache := t.TempDir(), t.TempDir()
	name := "load.lock.queue.00000000000000000001.ab12cd34.lticket"
	path := filepath.Join(cache, name)
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	stat := info.Sys().(*syscall.Stat_t)
	locks := fmt.Sprintf("1: FLOCK ADVISORY WRITE -1 00:00:%d 0 EOF\n", stat.Ino)
	if err := os.WriteFile(filepath.Join(procRoot, "locks"), []byte(locks), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cache, "load.lock.queue.00000000000000000002.deadbeef.lticket"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := ReadLiveGraftTickets(procRoot, cache)
	if err != nil || got != 1 {
		t.Fatalf("live tickets = %d, err %v; want 1", got, err)
	}
}

type failedTicket struct {
	os.DirEntry
	err error
}

func (f failedTicket) Info() (os.FileInfo, error) { return nil, f.err }

func TestLocalTicketStat(t *testing.T) {
	cache := t.TempDir()
	for i := range 2 {
		name := fmt.Sprintf("load.lock.queue.%020d.id.lticket", i)
		if err := os.WriteFile(filepath.Join(cache, name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	entries, err := os.ReadDir(cache)
	if err != nil {
		t.Fatal(err)
	}
	info, err := entries[1].Info()
	if err != nil {
		t.Fatal(err)
	}
	locks := LockSnapshot{flockInodes: map[uint64]struct{}{info.Sys().(*syscall.Stat_t).Ino: {}}}
	first := entries[0]
	// Info может быть закэширован, поэтому задаём оба результата lstat явно.
	entries[0] = failedTicket{first, &os.PathError{Op: "lstat", Path: first.Name(), Err: syscall.ENOENT}}
	if n, err := locks.countLiveGraftTickets(entries); err != nil || n != 1 {
		t.Fatalf("one ticket left after ReadDir: n=%d err=%v", n, err)
	}
	entries[0] = failedTicket{first, os.ErrPermission}
	if _, err := locks.countLiveGraftTickets(entries); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("stat permission failure: %v", err)
	}
}

func TestQueueTicketReadersExcludeSettleTickets(t *testing.T) {
	procRoot, cache := t.TempDir(), t.TempDir()
	name := "load.settle.lock.queue.00000000000000000001.ab12cd34.lticket"
	path := filepath.Join(cache, name)
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	inode := info.Sys().(*syscall.Stat_t).Ino
	locks := fmt.Sprintf("1: FLOCK ADVISORY WRITE -1 00:00:%d 0 EOF\n", inode)
	if err := os.WriteFile(filepath.Join(procRoot, "locks"), []byte(locks), 0o600); err != nil {
		t.Fatal(err)
	}
	local, err := ReadLiveGraftTickets(procRoot, cache)
	if err != nil || local != 0 {
		t.Fatalf("local settle ticket count = %d, err %v; want 0", local, err)
	}
	remote, err := CountLiveGraftTicketManifest([]byte(locks), fmt.Appendf(nil, "%d\t%s\n", inode, name))
	if err != nil || remote != 0 {
		t.Fatalf("remote settle ticket count = %d, err %v; want 0", remote, err)
	}
}

func TestReadGraftWaitersFindsOpenQueueFilesInFakeProc(t *testing.T) {
	procRoot, home := t.TempDir(), t.TempDir()
	graftDir := filepath.Join(home, ".cache", "graft")
	if err := os.MkdirAll(graftDir, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, pid := range []string{"123", "333", "456", "789", "987"} {
		if err := os.MkdirAll(filepath.Join(procRoot, pid, "fd"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	repo := t.TempDir()
	makeFakeGitDir(t, filepath.Join(repo, ".git"))
	links := map[string]string{
		"123": filepath.Join(graftDir, "load.lock.queue.00000000000000000001.ab12cd34.lticket"),
		"456": filepath.Join(graftDir, "load.lock.queue.lock.123.lholder"),
		"789": filepath.Join(graftDir, "load.lock"),
		"987": filepath.Join(graftDir, "other.lock.queue.1.lticket"),
		"333": filepath.Join(repo, ".git", "graft.lock.queue.00000000000000000001.ab12cd34.lticket"),
	}
	for pid, target := range links {
		if err := os.Symlink("/usr/bin/graft", filepath.Join(procRoot, pid, "exe")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, filepath.Join(procRoot, pid, "fd", "3")); err != nil {
			t.Fatal(err)
		}
	}
	got, _, err := ReadGraftWaitState(procRoot, home, GraftExecutable{})
	if err != nil {
		t.Fatal(err)
	}
	for _, pid := range []int{123, 333, 456, 789} {
		if _, ok := got[pid]; !ok {
			t.Errorf("PID %d with graft fd not recognized: %v", pid, got)
		}
	}
	if _, ok := got[987]; ok {
		t.Errorf("unrelated fd recognized as graft wait: %v", got)
	}
	tree := Tree{Root: &proc.Proc{Pid: 123}, Members: []*proc.Proc{{Pid: 123}}, Verdict: Reap}
	st := &State{}
	snapshot := LockSnapshot{known: true}
	snapshot.AddWaiters(got)
	trees := []Tree{tree}
	snapshot.Apply(trees, st, nil, time.Unix(100, 0), 2*time.Hour, time.Hour, "test-boot")
	snapshot.Apply(trees, st, nil, time.Unix(100, 0).Add(time.Hour), 3*time.Hour, time.Hour, "test-boot")
	if trees[0].Verdict != Busy || trees[0].Reason != ReasonLockWait {
		t.Fatalf("graft queue waiter was not protected: %+v", trees[0])
	}
}

func TestReadGraftWaitersSkipsInaccessiblePIDAndContinues(t *testing.T) {
	procRoot, home := t.TempDir(), t.TempDir()
	graftDir := filepath.Join(home, ".cache", "graft")
	if err := os.MkdirAll(graftDir, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, pid := range []string{"1", "2"} {
		if err := os.MkdirAll(filepath.Join(procRoot, pid, "fd"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(procRoot, "1", "status"), fmt.Appendf(nil, "Uid:\t%d\t%d\t%d\t%d\n", os.Getuid(), os.Getuid(), os.Getuid(), os.Getuid()), 0o600); err != nil {
		t.Fatal(err)
	}
	ticket := filepath.Join(graftDir, "load.lock.queue.00000000000000000001.2.lticket")
	if err := os.Symlink("/usr/bin/graft", filepath.Join(procRoot, "2", "exe")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(ticket, filepath.Join(procRoot, "2", "fd", "3")); err != nil {
		t.Fatal(err)
	}
	readDir := func(path string) ([]os.DirEntry, error) {
		if path == filepath.Join(procRoot, "1", "fd") {
			return nil, &os.PathError{Op: "readdir", Path: path, Err: syscall.EACCES}
		}
		return os.ReadDir(path)
	}
	waiters, _, err := readGraftWaitState(procRoot, home, GraftExecutable{}, readDir, os.Readlink, os.ReadFile, os.Stat)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := waiters[2]; !ok {
		t.Fatalf("второй PID с билетом не распознан после EACCES первого: %v", waiters)
	}
}

func TestGraftWithoutVisibleWaitIsProtectedButOrdinaryTreeCanReap(t *testing.T) {
	procRoot := t.TempDir()
	for _, pid := range []string{"20", "30"} {
		if err := os.MkdirAll(filepath.Join(procRoot, pid, "fd"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("/usr/bin/graft", filepath.Join(procRoot, "20", "exe")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/usr/bin/worker", filepath.Join(procRoot, "30", "exe")); err != nil {
		t.Fatal(err)
	}
	readDir := func(path string) ([]os.DirEntry, error) {
		if path == filepath.Join(procRoot, "30", "fd") {
			return nil, &os.PathError{Op: "readdir", Path: path, Err: syscall.EACCES}
		}
		return os.ReadDir(path)
	}
	_, graftUnknown, err := readGraftWaitState(procRoot, t.TempDir(), GraftExecutable{}, readDir, os.Readlink, os.ReadFile, os.Stat)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := graftUnknown[20]; !ok {
		t.Fatalf("graft без билета не отмечен ожиданием неизвестным: %v", graftUnknown)
	}
	if _, ok := graftUnknown[30]; ok {
		t.Fatalf("недоступный fd неграфт-процесса стал неизвестным ожиданием: %v", graftUnknown)
	}
	for _, tc := range []struct {
		pid         int
		wantVerdict Verdict
		wantReason  string
	}{
		{pid: 20, wantVerdict: Busy, wantReason: ReasonGraftUnknown},
		{pid: 30, wantVerdict: Reap},
	} {
		p := &proc.Proc{Pid: tc.pid, StartRaw: fmt.Sprint(tc.pid)}
		trees := []Tree{{Root: p, Members: []*proc.Proc{p}, Verdict: Reap}}
		state := &State{}
		snapshot := LockSnapshot{known: true}
		snapshot.AddUnknownGraftWaiters(graftUnknown)
		now := time.Unix(100, 0)
		snapshot.Apply(trees, state, nil, now, time.Hour, time.Hour, "test-boot")
		snapshot.Apply(trees, state, nil, now.Add(time.Hour), 2*time.Hour, time.Hour, "test-boot")
		if trees[0].Verdict != tc.wantVerdict || trees[0].Reason != tc.wantReason {
			t.Fatalf("pid %d: got %+v; wanted verdict=%v reason=%q", tc.pid, trees[0], tc.wantVerdict, tc.wantReason)
		}
	}
}

func TestReadGraftWaitStateTicketHolderAlsoSignalsQueueGuard(t *testing.T) {
	procRoot, gitDir := t.TempDir(), filepath.Join(t.TempDir(), ".git")
	makeFakeGitDir(t, gitDir)
	repoLock := filepath.Join(gitDir, "graft.lock")
	for _, pid := range []string{"10", "20"} {
		if err := os.MkdirAll(filepath.Join(procRoot, pid, "fd"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for fd, name := range map[string]string{
		"10": repoLock + ".queue.00000000000000000001.10.lticket",
		"11": repoLock + ".queue.lock",
	} {
		if err := os.Symlink(name, filepath.Join(procRoot, "10", "fd", fd)); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("/usr/bin/graft", filepath.Join(procRoot, "10", "exe")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/usr/bin/graft", filepath.Join(procRoot, "20", "exe")); err != nil {
		t.Fatal(err)
	}
	waiters, unknown, err := ReadGraftWaitState(procRoot, t.TempDir(), GraftExecutable{})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := waiters[10]; !ok {
		t.Fatalf("repository ticket and open guard not recognized: %v", waiters)
	}
	if _, ok := unknown[20]; !ok {
		t.Fatalf("ticket holder's open queue guard did not protect graft without a ticket: %v", unknown)
	}
}

func TestReadGraftWaitersDoesNotTreatOpenCacheDirectoryAsQueue(t *testing.T) {
	procRoot, home := t.TempDir(), t.TempDir()
	graftDir := filepath.Join(home, ".cache", "graft")
	if err := os.MkdirAll(graftDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(procRoot, "77", "fd"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(graftDir, filepath.Join(procRoot, "77", "fd", "3")); err != nil {
		t.Fatal(err)
	}
	got, unknown, err := ReadGraftWaitState(procRoot, home, GraftExecutable{})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 || len(unknown) != 0 {
		t.Fatalf("открытый каталог graft ошибочно принят за ожидание: tickets=%v unknown=%v", got, unknown)
	}
}

func TestGraftHardlinkIdentityAndQueueLocationAndDescendant(t *testing.T) {
	procRoot, home := t.TempDir(), t.TempDir()
	graftDir := filepath.Join(home, ".cache", "graft")
	if err := os.MkdirAll(graftDir, 0o700); err != nil {
		t.Fatal(err)
	}
	binary := filepath.Join(t.TempDir(), "graft")
	if err := os.WriteFile(binary, []byte("fake graft binary"), 0o700); err != nil {
		t.Fatal(err)
	}
	hardlink := filepath.Join(t.TempDir(), "renamed-worker")
	if err := os.Link(binary, hardlink); err != nil {
		t.Fatal(err)
	}
	identity, err := IdentifyGraftExecutable(binary)
	if err != nil || !identity.Valid {
		t.Fatal("could not stat fake graft binary")
	}
	for _, pid := range []string{"40", "41", "42", "50", "60"} {
		if err := os.MkdirAll(filepath.Join(procRoot, pid, "fd"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(hardlink, filepath.Join(procRoot, "40", "exe")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(procRoot, "40", "stat"), []byte("40 (renamed-worker) S 1 0 0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/tmp/other/jobs.queue.lock", filepath.Join(procRoot, "41", "fd", "3")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(procRoot, "41", "stat"), []byte("41 (child) S 40 0 0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(graftDir, "load.lock.queue.00000000000000000001.41.lticket"), filepath.Join(procRoot, "41", "fd", "4")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(procRoot, "42", "stat"), []byte("42 (child) S 40 0 0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/tmp/other/jobs.queue.lock", filepath.Join(procRoot, "42", "fd", "3")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/usr/bin/worker", filepath.Join(procRoot, "50", "exe")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/tmp/other/jobs.queue.lock", filepath.Join(procRoot, "50", "fd", "3")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/usr/bin/worker", filepath.Join(procRoot, "60", "exe")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(procRoot, "60", "cmdline"), []byte("/opt/tools/graft\x00deploy\x00"), 0o600); err != nil {
		t.Fatal(err)
	}
	waiters, unknown, err := ReadGraftWaitState(procRoot, home, identity)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := unknown[40]; !ok {
		t.Fatalf("hardlinked graft without ticket is not unknown: %v", unknown)
	}
	if _, ok := waiters[41]; !ok {
		t.Fatalf("graft descendant's in-location ticket not recognized: %v", waiters)
	}
	if _, ok := waiters[50]; ok {
		t.Fatalf("unrelated /tmp queue filename recognized: %v", waiters)
	}
	if _, ok := waiters[42]; ok {
		t.Fatalf("graft descendant's queue-shaped file outside graft paths recognized: %v", waiters)
	}
	if _, ok := unknown[60]; !ok {
		t.Fatalf("argv[0] graft process not recognized: %v", unknown)
	}
	root := &proc.Proc{Pid: 40, StartRaw: "40"}
	trees := []Tree{{Root: root, Members: []*proc.Proc{root}, Verdict: Reap}}
	snapshot := LockSnapshot{known: true, graftUnknownWaiters: unknown}
	state := &State{}
	now := time.Unix(100, 0)
	snapshot.Apply(trees, state, nil, now, time.Hour, time.Hour, "test-boot")
	snapshot.Apply(trees, state, nil, now.Add(time.Hour), 2*time.Hour, time.Hour, "test-boot")
	if trees[0].Verdict != Busy || trees[0].Reason != ReasonGraftUnknown {
		t.Fatalf("hardlinked graft wait was not protected after quiet window: %+v", trees[0])
	}
}

func TestGraftQueuePathsAreRestrictedToCreatedLocations(t *testing.T) {
	home := t.TempDir()
	cache := filepath.Join(home, ".cache", "graft")
	if err := os.MkdirAll(filepath.Join(cache, "other"), 0o700); err != nil {
		t.Fatal(err)
	}
	if graftTicketPath(t, filepath.Join(cache, "other", "jobs.queue.lock"), home) {
		t.Fatal("nested, unknown cache queue path accepted")
	}
	if graftTicketPath(t, filepath.Join(cache, "other", "load.lock.queue.lock"), home) {
		t.Fatal("nested known queue name outside its created location accepted")
	}
	fakeGit := filepath.Join(t.TempDir(), ".git")
	if err := os.MkdirAll(fakeGit, 0o700); err != nil {
		t.Fatal(err)
	}
	if graftTicketPath(t, filepath.Join(fakeGit, "graft-fake.queue.lock"), home) {
		t.Fatal("queue-shaped path outside a repository accepted")
	}
	repo := filepath.Join(t.TempDir(), ".git")
	makeFakeGitDir(t, repo)
	if !graftTicketPath(t, filepath.Join(repo, "graft.lock.queue.00000000000000000001.7.lticket"), home) {
		t.Fatal("actual repository FIFO ticket not recognized")
	}
}

func TestGraftQueueRecognizesUserCacheDirAndExternalGitDirs(t *testing.T) {
	home := t.TempDir()
	xdgCache := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", xdgCache)
	cacheTicket := filepath.Join(xdgCache, "graft", "load.lock.queue.00000000000000000001.7.lticket")
	if !graftTicketPath(t, cacheTicket, home) {
		t.Fatal("XDG UserCacheDir graft ticket was not recognized")
	}

	commonDir := filepath.Join(t.TempDir(), "git-common-dir")
	makeFakeGitDir(t, commonDir)
	commonTicket := filepath.Join(commonDir, "graft.lock.queue.00000000000000000001.8.lticket")
	if !graftTicketPath(t, commonTicket, home) {
		t.Fatal("Git common dir outside .git was not recognized")
	}

	worktreeGitDir := filepath.Join(t.TempDir(), "metadata", "linked-checkout")
	if err := os.MkdirAll(worktreeGitDir, 0o700); err != nil {
		t.Fatal(err)
	}
	commondir, err := filepath.Rel(worktreeGitDir, commonDir)
	if err != nil {
		t.Fatal(err)
	}
	for name, contents := range map[string]string{
		"HEAD":      "ref: refs/heads/topic\n",
		"gitdir":    "/other/location/.git\n",
		"commondir": commondir + "\n",
	} {
		if err := os.WriteFile(filepath.Join(worktreeGitDir, name), []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	worktreeTicket := filepath.Join(worktreeGitDir, "graft.lock.queue.00000000000000000001.9.lticket")
	if !graftTicketPath(t, worktreeTicket, home) {
		t.Fatal("Git worktree dir outside .git path was not recognized")
	}
}

func TestGraftQueueChecksNestedUserCacheRootAfterDefaultRoot(t *testing.T) {
	home := t.TempDir()
	xdgCache := filepath.Join(home, ".cache", "graft", "nested")
	if err := os.MkdirAll(xdgCache, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_CACHE_HOME", xdgCache)
	ticket := filepath.Join(xdgCache, "graft", "load.lock.queue.00000000000000000001.10.lticket")
	if !graftTicketPath(t, ticket, home) {
		t.Fatal("XDG graft ticket was missed after the default cache root did not match")
	}
}

func TestGraftRecognizesOrdinaryLockHolderAndWorktreeTicket(t *testing.T) {
	home := t.TempDir()
	commonDir := filepath.Join(t.TempDir(), ".git")
	makeFakeGitDir(t, commonDir)
	if !graftTicketPath(t, filepath.Join(commonDir, "graft.lock.123.lholder"), home) {
		t.Fatal("ordinary graft.lock holder note was not recognized")
	}
	worktreeGitDir := filepath.Join(commonDir, "worktrees", "topic")
	if err := os.MkdirAll(worktreeGitDir, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, contents := range map[string]string{
		"HEAD":      "ref: refs/heads/topic\n",
		"gitdir":    "/tmp/topic/.git\n",
		"commondir": "../..\n",
	} {
		if err := os.WriteFile(filepath.Join(worktreeGitDir, name), []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	ticket := filepath.Join(worktreeGitDir, "graft.lock.queue.00000000000000000001.9.lticket")
	if !graftTicketPath(t, ticket, home) {
		t.Fatal("worktree gitdir FIFO ticket was not recognized")
	}
}

func TestAllowedGraftQueueFdMustBelongToGraftOrDescendant(t *testing.T) {
	procRoot, home := t.TempDir(), t.TempDir()
	cache := filepath.Join(home, ".cache", "graft")
	if err := os.MkdirAll(cache, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(procRoot, "70", "fd"), 0o700); err != nil {
		t.Fatal(err)
	}
	ticket := filepath.Join(cache, "load.lock.queue.00000000000000000001.70.lticket")
	if err := os.Symlink(ticket, filepath.Join(procRoot, "70", "fd", "3")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/usr/bin/worker", filepath.Join(procRoot, "70", "exe")); err != nil {
		t.Fatal(err)
	}
	waiters, unknown, err := ReadGraftWaitState(procRoot, home, GraftExecutable{})
	if err != nil {
		t.Fatal(err)
	}
	if len(waiters) != 0 || len(unknown) != 0 {
		t.Fatalf("non-graft owner of allowed queue path was treated as graft: tickets=%v unknown=%v", waiters, unknown)
	}
	p := &proc.Proc{Pid: 70, StartRaw: "70"}
	trees := []Tree{{Root: p, Members: []*proc.Proc{p}, Verdict: Reap}}
	snapshot := LockSnapshot{known: true, graftUnknownWaiters: unknown}
	snapshot.Apply(trees, &State{}, nil, time.Unix(100, 0), time.Hour, time.Hour, "test-boot")
	if trees[0].Verdict != Reap {
		t.Fatalf("ordinary tree was protected by unrelated queue fd: %+v", trees[0])
	}
}

func TestGraftLockWaiterFilesProtectGraftAcrossLocations(t *testing.T) {
	procRoot, home := t.TempDir(), t.TempDir()
	userCache := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", userCache)
	t.Setenv("GOCACHE", filepath.Join(t.TempDir(), "go-build"))

	commonDir := filepath.Join(t.TempDir(), "git-common-dir")
	makeFakeGitDir(t, commonDir)
	paths := []string{
		filepath.Join(commonDir, "graft-locks", "deploy-target.lock.123.lwaiter"),
		filepath.Join(userCache, "graft", "testdb", "pg.lock.123.lwaiter"),
		os.Getenv("GOCACHE") + ".graft-trim.lock.123.lwaiter",
	}
	for i, path := range paths {
		pid := fmt.Sprint(80 + i)
		fdDir := filepath.Join(procRoot, pid, "fd")
		if err := os.MkdirAll(fdDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("/usr/bin/graft", filepath.Join(procRoot, pid, "exe")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(path, filepath.Join(fdDir, "3")); err != nil {
			t.Fatal(err)
		}
	}
	// These names have a waiter suffix but do not identify a lock waiter,
	// and an unrelated process must not become a graft waiter by holding one.
	for pid, target := range map[string]string{
		"90": filepath.Join(userCache, "graft", "testdb", "pg.lwaiter"),
		"91": filepath.Join(userCache, "graft", "testdb", "pg.lock.123.lwaiter"),
	} {
		fdDir := filepath.Join(procRoot, pid, "fd")
		if err := os.MkdirAll(fdDir, 0o700); err != nil {
			t.Fatal(err)
		}
		exe := "/usr/bin/graft"
		if pid == "91" {
			exe = "/usr/bin/worker"
		}
		if err := os.Symlink(exe, filepath.Join(procRoot, pid, "exe")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, filepath.Join(fdDir, "3")); err != nil {
			t.Fatal(err)
		}
	}

	snapshot := LockSnapshot{known: true}
	if err := snapshot.AddGraftWaitState(procRoot, home, GraftExecutable{}); err != nil {
		t.Fatal(err)
	}
	waiters, unknown := snapshot.waiters, snapshot.graftUnknownWaiters
	for pid := 80; pid < 83; pid++ {
		if _, ok := waiters[pid]; !ok {
			t.Errorf("graft PID %d holding .lwaiter was not recognized: %v", pid, waiters)
		}
		if _, ok := unknown[pid]; ok {
			t.Errorf("graft PID %d with visible waiter was marked unknown: %v", pid, unknown)
		}
		p := &proc.Proc{Pid: pid, StartRaw: fmt.Sprint(pid)}
		trees := []Tree{{Root: p, Members: []*proc.Proc{p}, Verdict: Reap}}
		state := &State{}
		now := time.Now()
		snapshot.Apply(trees, state, nil, now, time.Hour, time.Hour, "test-boot")
		snapshot.Apply(trees, state, nil, now.Add(time.Hour), 2*time.Hour, time.Hour, "test-boot")
		if trees[0].Verdict != Busy || trees[0].Reason != ReasonLockWait {
			t.Errorf("graft PID %d was not retained for lock wait: %+v", pid, trees[0])
		}
	}
	for _, pid := range []int{90, 91} {
		if _, ok := waiters[pid]; ok {
			t.Errorf("PID %d was incorrectly recognized as a graft waiter: %v", pid, waiters)
		}
	}
}

func TestDeletedGraftExeIsRecognized(t *testing.T) {
	procRoot := t.TempDir()
	if err := os.MkdirAll(filepath.Join(procRoot, "71", "fd"), 0o700); err != nil {
		t.Fatal(err)
	}
	deleted := filepath.Join(t.TempDir(), "graft (deleted)")
	if err := os.WriteFile(deleted, []byte("graft"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(deleted, filepath.Join(procRoot, "71", "exe")); err != nil {
		t.Fatal(err)
	}
	_, unknown, err := ReadGraftWaitState(procRoot, t.TempDir(), GraftExecutable{})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := unknown[71]; !ok {
		t.Fatalf("graft (deleted) process not recognized: %v", unknown)
	}
}

func makeFakeGitDir(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, "objects"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "HEAD"), []byte("ref: refs/heads/main\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestUnreadableProcRootMakesLockSnapshotUnknown(t *testing.T) {
	snapshot := LockSnapshot{known: true}
	err := snapshot.AddGraftWaitState(filepath.Join(t.TempDir(), "missing-proc"), t.TempDir(), GraftExecutable{})
	if err == nil {
		t.Fatal("ошибка обхода /proc не возвращена")
	}
	p := &proc.Proc{Pid: 321, StartRaw: "1"}
	tree := Tree{Root: p, Members: []*proc.Proc{p}, Verdict: Reap}
	trees := []Tree{tree}
	snapshot.Apply(trees, &State{}, nil, time.Unix(100, 0), 2*time.Hour, time.Hour, "test-boot")
	if trees[0].Verdict == Reap {
		t.Fatalf("неизвестный proc-снимок разрешил снятие: %+v", trees[0])
	}
}

func TestLockApplyResetsWindowAndOnlyChangesReap(t *testing.T) {
	for _, verdict := range []Verdict{Reap, Wait, Busy, Skip} {
		t.Run(verdict.String(), func(t *testing.T) {
			p := &proc.Proc{Pid: 321, StartRaw: "1"}
			tree := Tree{Root: p, Members: []*proc.Proc{p}, Verdict: verdict, Reason: "original"}
			key := tree.RootKey()
			now := time.Unix(100, 0)
			st := &State{Windows: map[string]WindowBase{key: {At: now.Add(-time.Hour), Awake: time.Hour}}}
			measure := Measurement{Known: true, Counters: map[string]Counters{"321@1": {CPU: 2}}}
			snapshot := LockSnapshot{known: true, waiters: map[int]struct{}{321: {}}}
			trees := []Tree{tree}
			snapshot.Apply(trees, st, map[string]Measurement{key: measure}, now, 2*time.Hour, time.Hour, "test-boot")
			if verdict == Skip && !st.Windows[key].At.Equal(now.Add(-time.Hour)) {
				t.Fatalf("исключённое дерево изменило базу окна: %+v", st.Windows[key])
			}
			if verdict == Reap && (trees[0].Verdict != Wait || st.LockSince[key] != now) {
				t.Fatalf("короткое ожидание не отложено: tree=%+v since=%v", trees[0], st.LockSince[key])
			}
			if verdict != Reap && (trees[0].Verdict != verdict || trees[0].Reason != "original") {
				t.Fatalf("решение/причина изменились: %+v", trees[0])
			}
			if verdict != Skip && (!st.Windows[key].At.Equal(now) || st.Windows[key].Awake != 2*time.Hour || st.Windows[key].Counters["321@1"].CPU != 2) {
				t.Fatalf("база окна не сброшена: %+v", st.Windows[key])
			}
			if verdict != Skip {
				trees[0].Verdict, trees[0].Reason = verdict, "original"
				snapshot.Apply(trees, st, map[string]Measurement{key: measure}, now.Add(time.Hour), 3*time.Hour, time.Hour, "test-boot")
				wantReason := ReasonLockWait
				if trees[0].Verdict != Busy || trees[0].Reason != wantReason {
					t.Fatalf("долгое ожидание не стало Busy: %+v", trees[0])
				}
			}
		})
	}
}

func TestLockWaitEndKeepsBusyRepeatDeadline(t *testing.T) {
	p := &proc.Proc{Pid: 321, StartRaw: "1"}
	key := "321@1"
	now := time.Unix(100, 0)
	lastNotice := now.Add(-time.Hour)
	st := &State{
		Windows:    map[string]WindowBase{key: {At: now.Add(-time.Hour), Awake: time.Hour}},
		LastWindow: map[string]WindowResult{key: {At: now, Progress: "yes"}},
		Busy:       map[string]time.Time{key: lastNotice},
		BusyReason: map[string]string{key: ReasonLockWait},
		LockSince:  map[string]time.Time{key: now.Add(-2 * time.Hour)},
	}
	trees := []Tree{{Root: p, Members: []*proc.Proc{p}, Verdict: Busy, Reason: ReasonLockWait}}
	LockSnapshot{known: true}.Apply(trees, st, map[string]Measurement{key: {Known: true}}, now, 2*time.Hour, time.Hour, "test-boot")
	if !st.Busy[key].Equal(lastNotice) || st.BusyReason[key] != "" {
		t.Fatalf("потерян срок письма после ожидания замка: busy=%v reason=%q", st.Busy[key], st.BusyReason[key])
	}
	if _, ok := st.LastWindow[key]; ok {
		t.Fatal("старое окно прогресса осталось после ожидания замка")
	}
}

func TestLockWaitTracksNonRootMember(t *testing.T) {
	root, child := &proc.Proc{Pid: 100, StartRaw: "100"}, &proc.Proc{Pid: 200}
	trees := []Tree{{Root: root, Members: []*proc.Proc{root, child}, Verdict: Reap}}
	st := &State{}
	locks := LockSnapshot{known: true, waiters: map[int]struct{}{child.Pid: {}}}
	now := time.Unix(100, 0)
	locks.Apply(trees, st, nil, now, time.Hour, time.Hour, "test-boot")
	locks.Apply(trees, st, nil, now.Add(time.Hour), 2*time.Hour, time.Hour, "test-boot")
	if trees[0].Verdict != Busy || trees[0].Reason != ReasonLockWait {
		t.Fatalf("ожидающий потомок не удержал дерево: %+v", trees[0])
	}
}

func TestLockApplyChecksPOSIXAndSavedConmonDescendants(t *testing.T) {
	root := &proc.Proc{Pid: 100, StartRaw: "100"}
	child := &proc.Proc{Pid: 200}
	tree := Tree{Root: root, Members: []*proc.Proc{root}, LockMembers: []*proc.Proc{root, child}, Verdict: Reap}
	trees := []Tree{tree}
	st := &State{}
	now := time.Unix(100, 0)
	locks := LockSnapshot{known: true, waiters: map[int]struct{}{200: {}}}
	locks.Apply(trees, st, nil, now, time.Hour, time.Hour, "test-boot")
	locks.Apply(trees, st, nil, now.Add(time.Hour), 2*time.Hour, time.Hour, "test-boot")
	if trees[0].Verdict != Busy || trees[0].Reason != ReasonLockWait {
		t.Fatalf("ожидание потомка conmon не распознано: %+v", trees[0])
	}

	posix := LockSnapshot{known: true, waiters: map[int]struct{}{100: {}}}
	trees[0].Verdict = Reap
	posix.Apply(trees, st, nil, now.Add(2*time.Hour), 3*time.Hour, time.Hour, "test-boot")
	posix.Apply(trees, st, nil, now.Add(3*time.Hour), 4*time.Hour, time.Hour, "test-boot")
	if trees[0].Verdict != Busy {
		t.Fatalf("ожидание POSIX не распознано: %+v", trees[0])
	}
}

func TestUnknownLockSnapshotOnlyChangesReap(t *testing.T) {
	p := &proc.Proc{Pid: 321, StartRaw: "1"}
	key := "321@1"
	for _, verdict := range []Verdict{Reap, Wait, Busy, Skip} {
		trees := []Tree{{Root: p, Members: []*proc.Proc{p}, Verdict: verdict, Reason: "original"}}
		st := &State{}
		LockSnapshot{}.Apply(trees, st, nil, time.Unix(100, 0), time.Hour, time.Hour, "test-boot")
		if verdict == Reap && (trees[0].Verdict != Wait || !st.LockSince[key].Equal(time.Unix(100, 0))) {
			t.Fatalf("неизвестный замер не начал отсчёт: %+v", trees[0])
		}
		if verdict != Reap && (trees[0].Verdict != verdict || trees[0].Reason != "original") {
			t.Fatalf("изменилось исходное решение %v: %+v", verdict, trees[0])
		}
		if verdict != Skip && !st.Windows[key].At.Equal(time.Unix(100, 0)) {
			t.Fatalf("не сброшена база для %v: %+v", verdict, st.Windows[key])
		}
		if verdict != Skip {
			LockSnapshot{}.Apply(trees, st, nil, time.Unix(100, 0).Add(time.Hour), 2*time.Hour, time.Hour, "test-boot")
			wantReason := ReasonLockUnknown
			if trees[0].Verdict != Busy || trees[0].Reason != wantReason {
				t.Fatalf("долгое неизвестное ожидание: %+v", trees[0])
			}
		}
	}
}
