package prune

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/policy"
	"github.com/aiseeq/aguard/internal/pressuredelete"
	"golang.org/x/sys/unix"
)

func TestRequireOwner(t *testing.T) {
	if err := requireOwner(uint32(os.Getuid()), os.Getuid()); err != nil {
		t.Fatalf("current uid rejected: %v", err)
	}
	if err := requireOwner(uint32(os.Getuid()+1), os.Getuid()); !errors.Is(err, ErrCandidateProtected) {
		t.Fatalf("foreign uid error = %v", err)
	}
}

func TestRemoveOwnedTreeParentSwapToSymlinkStaysInOpenedPath(t *testing.T) {
	root := t.TempDir()
	parent := filepath.Join(root, "parent")
	if err := os.Mkdir(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(parent, "victim"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	neighbor := filepath.Join(root, "neighbor")
	if err := os.Mkdir(neighbor, 0o700); err != nil {
		t.Fatal(err)
	}
	neighborVictim := filepath.Join(neighbor, "victim")
	if err := os.WriteFile(neighborVictim, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(parent, "victim")
	if err := os.Rename(parent, filepath.Join(root, "original-parent")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(neighbor, parent); err != nil {
		t.Fatal(err)
	}
	err := RemoveOwnedTree(context.Background(), target, os.Getuid(), nil)
	if err == nil {
		t.Fatal("removal followed replaced parent symlink")
	}
	if _, err := os.Stat(neighborVictim); err != nil {
		t.Fatalf("neighbor tree changed: %v", err)
	}
}

func TestRemoveOwnedAtRejectsChildSwappedToSymlink(t *testing.T) {
	root := t.TempDir()
	child := filepath.Join(root, "child")
	neighbor := t.TempDir()
	if err := os.Mkdir(child, 0o700); err != nil {
		t.Fatal(err)
	}
	victim := filepath.Join(neighbor, "victim")
	if err := os.WriteFile(victim, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	fd, err := unix.Open(root, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(fd)
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		t.Fatal(err)
	}
	mount, err := mountIDAt(fd, "", unix.AT_EMPTY_PATH)
	if err != nil {
		t.Fatal(err)
	}
	swapped := false
	err = removeOwnedAtWithOpen(context.Background(), fd, "child", st.Dev, mount, os.Getuid(), nil,
		func(dirfd int, name string, flags int, mode uint32) (int, error) {
			if !swapped {
				swapped = true
				if err := os.Rename(child, filepath.Join(root, "opened-child")); err != nil {
					return -1, err
				}
				if err := os.Symlink(neighbor, child); err != nil {
					return -1, err
				}
			}
			return unix.Openat(dirfd, name, flags, mode)
		})
	if err == nil {
		t.Fatal("opened child after it was replaced by a symlink")
	}
	if b, err := os.ReadFile(victim); err != nil || string(b) != "keep" {
		t.Fatalf("neighbor tree changed: %q, %v", b, err)
	}
}

// Закрытый каталог подменён другим между сверкой и сменой прав: права чужого для прохода каталога не меняются.
func TestRemoveOwnedAtKeepsModeOfSwappedClosedDir(t *testing.T) {
	root := t.TempDir()
	child, moved, other := filepath.Join(root, "child"), filepath.Join(root, "moved"), filepath.Join(root, "other")
	for _, dir := range []string{child, other} {
		if err := os.Mkdir(dir, 0); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		for _, dir := range []string{child, moved} {
			if err := os.Chmod(dir, 0o700); err != nil {
				t.Error(err)
			}
		}
	})
	fd, err := unix.Open(root, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(fd)
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		t.Fatal(err)
	}
	mount, err := mountIDAt(fd, "", unix.AT_EMPTY_PATH)
	if err != nil {
		t.Fatal(err)
	}
	swapped := false
	err = removeOwnedAtWithOpen(context.Background(), fd, "child", st.Dev, mount, os.Getuid(), nil,
		func(dirfd int, name string, flags int, mode uint32) (int, error) {
			if !swapped {
				swapped = true
				if err := os.Rename(child, moved); err != nil {
					return -1, err
				}
				if err := os.Rename(other, child); err != nil {
					return -1, err
				}
			}
			return unix.Openat(dirfd, name, flags, mode)
		})
	if err == nil {
		t.Fatal("подменённый каталог удалён")
	}
	for _, dir := range []string{child, moved} {
		if info, err := os.Lstat(dir); err != nil || info.Mode().Perm() != 0 {
			t.Fatalf("права %s изменены: %v, err=%v", dir, info, err)
		}
	}
}

func TestRemoveOwnedTreePacesTopLevelRegularFile(t *testing.T) {
	root := t.TempDir()
	file := filepath.Join(root, "one-file")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	var calls int
	err := RemoveOwnedTree(context.Background(), file, os.Getuid(), func(n int64) error {
		calls++
		if n <= 0 {
			t.Fatalf("invalid bytes=%d", n)
		}
		return nil
	})
	if err != nil || calls != 1 {
		t.Fatalf("err=%v afterUnlink calls=%d", err, calls)
	}
}

func TestRemoveOwnedTreePreservesCallbackError(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "child"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	err := RemoveOwnedTree(context.Background(), root, os.Getuid(), func(int64) error {
		return context.Canceled
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error=%v, want context cancellation", err)
	}
	if strings.Contains(err.Error(), "read owned directory") {
		t.Fatalf("callback error was mislabeled as a directory read error: %v", err)
	}
}

func TestRemoveRootEntryPacesTopLevelRegularFile(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "one-file"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	pc := pressuredelete.New(pressuredelete.Config{BatchFiles: 1, DirtyBytes: 10, PSIFullAvg10: 1, WaitMax: time.Second,
		ReadMemInfo: func() (int64, error) { return 0, nil }, ReadPSI: func() (float64, error) { return 0, nil },
	})
	item := &Candidate{ID: "candidate"}
	pass := scanPass{ctx: context.Background(), hooks: Hooks{Live: func(context.Context) (map[string]bool, error) { return map[string]bool{}, nil }}, pacer: pc, owners: map[string]map[string]bool{}}
	err := removeRootEntryPaced(root, "one-file", func(context.Context) error { return nil }, context.Background(), &openedDirs{}, nil, pass.afterUnlinkFor(item, ""))
	if err != nil {
		t.Fatal(err)
	}
	if s := pc.Stats(); s.Files != 1 || s.Batches != 1 {
		t.Fatalf("top-level file not paced: %+v", s)
	}
}

func TestAfterUnlinkOnlyChecksLiveAfterActualWait(t *testing.T) {
	pc := pressuredelete.New(pressuredelete.Config{BatchFiles: 1, DirtyBytes: 10, PSIFullAvg10: 1, WaitMax: time.Second,
		ReadMemInfo: func() (int64, error) { return 0, nil }, ReadPSI: func() (float64, error) { return 0, nil },
	})
	calls := 0
	pass := scanPass{ctx: context.Background(), hooks: Hooks{Live: func(context.Context) (map[string]bool, error) {
		calls++
		return nil, errors.New("unexpected live check")
	}}, pacer: pc}
	if err := pass.afterUnlinkFor(&Candidate{ID: "candidate"}, "")(1); err != nil {
		t.Fatal(err)
	}
	if calls != 0 {
		t.Fatalf("Live called without a pressure wait: %d", calls)
	}
}

func TestAfterUnlinkMatchesLowercaseLiveOwner(t *testing.T) {
	now := time.Unix(0, 0)
	dirty, psi := int64(10), 2.0
	pc := pressuredelete.New(pressuredelete.Config{BatchFiles: 1, DirtyBytes: 1, PSIFullAvg10: 1, WaitMax: time.Second, PollInterval: time.Second,
		Now: func() time.Time { return now }, ReadMemInfo: func() (int64, error) { return dirty, nil }, ReadPSI: func() (float64, error) { return psi, nil },
		Sleep: func(_ context.Context, d time.Duration) error { now = now.Add(d); dirty, psi = 0, 0; return nil },
	})
	item := &Candidate{ID: "candidate"}
	pass := scanPass{ctx: context.Background(), hooks: Hooks{Live: func(context.Context) (map[string]bool, error) {
		return map[string]bool{"abcd": true}, nil
	}}, pacer: pc, owners: map[string]map[string]bool{"candidate": {"AbCd": true}}}
	err := pass.afterUnlinkFor(item, "")(1)
	if !errors.Is(err, ErrLiveSession) || item.Reason != "живая сессия" {
		t.Fatalf("err=%v candidate=%+v", err, item)
	}
}

func TestRemoveOwnedDirectoryChecksOpenedUID(t *testing.T) {
	root := t.TempDir()
	child := filepath.Join(root, "child")
	if err := os.Mkdir(child, 0o700); err != nil {
		t.Fatal(err)
	}
	fd, err := unix.Open(root, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(fd)
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		t.Fatal(err)
	}
	mount, err := mountIDAt(fd, "", unix.AT_EMPTY_PATH)
	if err != nil {
		t.Fatal(err)
	}
	err = removeOwnedDirectoryAt(context.Background(), fd, "child", st.Dev, mount, os.Getuid()+1, nil, unix.Openat)
	if !errors.Is(err, ErrCandidateProtected) {
		t.Fatalf("opened directory uid not checked: %v", err)
	}
	if _, err := os.Lstat(child); err != nil {
		t.Fatalf("directory removed: %v", err)
	}
}

func TestRemoveSessionProjectDoesNotFollowSymlink(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "root")
	target := filepath.Join(base, "target")
	const project = "project-link"
	const id = "12345678-1234-4234-8234-123456789abc"
	if err := os.MkdirAll(filepath.Join(root), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(target, id), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(target, id, "victim"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(root, project)); err != nil {
		t.Fatal(err)
	}
	err := removeSessionPaced(root, project, id, func(context.Context) error { return nil }, context.Background(), &openedDirs{}, nil, nil)
	if err == nil {
		t.Fatal("followed project symlink")
	}
	if _, err := os.Lstat(filepath.Join(target, id, "victim")); err != nil {
		t.Fatalf("symlink target tree changed: %v", err)
	}
}

func TestRemoveSessionDoesNotFollowSwappedSessionSymlink(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "root")
	target := filepath.Join(base, "target")
	const project = "project"
	const id = "12345678-1234-4234-8234-123456789abc"
	session := filepath.Join(root, project, id)
	if err := os.MkdirAll(session, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(session, "original"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(target, 0o700); err != nil {
		t.Fatal(err)
	}
	victim := filepath.Join(target, "victim")
	if err := os.WriteFile(victim, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	var yields int
	err := removeSessionPaced(root, project, id, func(context.Context) error {
		yields++
		// Calls 1–2 cover the preflight directory and its child. Replace the
		// session name at call 3, immediately before removeDirAtPaced opens it.
		if yields == 3 {
			if err := os.Rename(session, session+".moved"); err != nil {
				return err
			}
			if err := os.Symlink(target, session); err != nil {
				return err
			}
		}
		return nil
	}, context.Background(), &openedDirs{}, nil, nil)
	if err == nil {
		t.Fatal("session removal followed swapped symlink")
	}
	if _, err := os.Lstat(victim); err != nil {
		t.Fatalf("symlink target was changed: %v", err)
	}
}

func TestOpenAbsoluteDirNoFollowRejectsSymlinkParent(t *testing.T) {
	root := t.TempDir()
	neighbor := t.TempDir()
	if err := os.Mkdir(filepath.Join(neighbor, "nested"), 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "parent")
	if err := os.Symlink(neighbor, link); err != nil {
		t.Fatal(err)
	}
	fd, err := openAbsoluteDirNoFollow(filepath.Join(link, "nested"))
	if err == nil {
		_ = unix.Close(fd)
		t.Fatal("opened a path through a symlink parent")
	}
}

func TestRemoveSessionPacesAfterTwoThousandUnlinks(t *testing.T) {
	root := t.TempDir()
	session := filepath.Join(root, "session")
	if err := os.Mkdir(session, 0o700); err != nil {
		t.Fatal(err)
	}
	for i := range 2001 {
		if err := os.WriteFile(filepath.Join(session, fmt.Sprintf("%04d", i)), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Unix(1, 0)
	dirty, psi := int64(100), 2.0
	pacer := pressuredelete.New(pressuredelete.Config{
		BatchFiles: 2000, DirtyBytes: 1, PSIFullAvg10: 1, WaitMax: time.Second, PollInterval: time.Second,
		Now:         func() time.Time { return now },
		ReadMemInfo: func() (int64, error) { return dirty, nil },
		ReadPSI:     func() (float64, error) { return psi, nil },
		Sleep:       func(_ context.Context, d time.Duration) error { now = now.Add(d); dirty, psi = 0, 0; return nil },
	})
	const flags = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_CLOEXEC | unix.O_NOFOLLOW
	fd, err := unix.Open(root, flags, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(fd)
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		t.Fatal(err)
	}
	mount, err := mountIDAt(fd, "", unix.AT_EMPTY_PATH)
	if err != nil {
		t.Fatal(err)
	}
	err = removeDirAtPaced(fd, "session", st.Dev, mount, func(context.Context) error { return nil }, context.Background(), func(bytes int64) error {
		pacer.Done(1)
		pacer.AddBytes(bytes)
		return pacer.Tick(context.Background())
	})
	if err != nil {
		t.Fatal(err)
	}
	pacer.Flush()
	stats := pacer.Stats()
	if stats.Files != 2001 || stats.Batches != 2 || stats.Waits != 1 || stats.Waited != time.Second {
		t.Fatalf("pacer stats: %+v", stats)
	}
}

func TestReportItemTotalsCountBytesForEveryRemoval(t *testing.T) {
	gotRemoved, gotBytes, gotSkipped := (Report{Items: []Candidate{
		{Removed: true, Bytes: 7},
		{Removed: true, Bytes: 11},
		{Removed: true, Bytes: 19},
		{Reason: "живая сессия", Bytes: 23},
	}}).ItemTotals()
	if gotRemoved != 3 || gotBytes != 37 || gotSkipped != 1 {
		t.Fatalf("removed totals=(%d,%d,%d), want (3,37,1)", gotRemoved, gotBytes, gotSkipped)
	}
}

func TestRemovedSessionReportsMeasuredBytesThroughRun(t *testing.T) {
	c, now := world(t)
	project := filepath.Join(c.Root, "-bytes-check")
	id := "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	session := filepath.Join(project, id)
	if err := os.MkdirAll(session, 0700); err != nil {
		t.Fatal(err)
	}
	payload := []byte("measured session payload")
	if err := os.WriteFile(filepath.Join(session, "transcript.jsonl"), payload, 0600); err != nil {
		t.Fatal(err)
	}
	old := now.Add(-10 * 24 * time.Hour)
	if err := os.Chtimes(filepath.Join(session, "transcript.jsonl"), old, old); err != nil {
		t.Fatal(err)
	}
	future := now.Add(10 * 24 * time.Hour)
	c.Mode, c.Window = ModeAct, windowAround(future)
	h := baseHooks(t, future)
	r := Run(context.Background(), c, h)
	if r.Err != nil {
		t.Fatal(r.Err)
	}
	if exists(t, session) {
		t.Fatal("eligible session was not removed")
	}
	var removed *Candidate
	for i := range r.Items {
		if r.Items[i].ID == id && r.Items[i].Removed {
			removed = &r.Items[i]
			break
		}
	}
	if removed == nil || removed.Bytes != int64(len(payload)) {
		t.Fatalf("removed session bytes=%v, want %d; report=%+v", removed, len(payload), r.Items)
	}
	count, bytes, _ := r.ItemTotals()
	var actualCount int64
	for _, item := range r.Items {
		if item.Removed {
			actualCount++
		}
	}
	if count != actualCount || bytes < int64(len(payload)) {
		t.Fatalf("removal summary=(%d,%d), want %d removals including at least %d bytes", count, bytes, actualCount, len(payload))
	}
}

func makeOutside(t *testing.T, c Config, name string, mtime time.Time) string {
	t.Helper()
	p := filepath.Join(filepath.Dir(c.Root), name)
	if err := os.MkdirAll(p, 0700); err != nil {
		t.Fatal(err)
	}
	f := filepath.Join(p, "data")
	if err := os.WriteFile(f, []byte("payload"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(f, mtime, mtime); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(p, mtime, mtime); err != nil {
		t.Fatal(err)
	}
	return p
}

func emptyProcRoot(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "proc")
	if err := os.MkdirAll(filepath.Join(p, "net"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(p, "self"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(p, "net", "unix"), []byte("Num RefCount Protocol Flags Type St Inode Path\n"), 0600); err != nil {
		t.Fatal(err)
	}
	mount, err := statxInode(p)
	if err != nil {
		t.Fatal(err)
	}
	mountLine := fmt.Sprintf("%d 0 %d:%d / / rw - tmpfs tmpfs rw\n", mount.MountID, unix.Major(mount.Dev), unix.Minor(mount.Dev))
	if err := os.WriteFile(filepath.Join(p, "self", "mountinfo"), []byte(mountLine), 0600); err != nil {
		t.Fatal(err)
	}
	oldReadSelf := readSelfFDInfo
	readSelfFDInfo = func(fd int) ([]byte, error) {
		var st unix.Statx_t
		if err := unix.Statx(fd, "", unix.AT_EMPTY_PATH, unix.STATX_INO|unix.STATX_MNT_ID, &st); err != nil {
			return nil, err
		}
		return fmt.Appendf(nil, "mnt_id:\t%d\nino:\t%d\n", st.Mnt_id, st.Ino), nil
	}
	t.Cleanup(func() { readSelfFDInfo = oldReadSelf })
	return p
}

func addTestProc(t *testing.T, root, pid string, uid int) string {
	t.Helper()
	base := filepath.Join(root, pid)
	if err := os.MkdirAll(filepath.Join(base, "fd"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(base, "fdinfo"), 0700); err != nil {
		t.Fatal(err)
	}
	status := fmt.Sprintf("Name:\ttest\nUid:\t%d\t%d\t%d\t%d\n", uid, uid, uid, uid)
	if err := os.WriteFile(filepath.Join(base, "status"), []byte(status), 0600); err != nil {
		t.Fatal(err)
	}
	mountInfo, err := os.ReadFile(filepath.Join(root, "self", "mountinfo"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(base, "mountinfo"), mountInfo, 0600); err != nil {
		t.Fatal(err)
	}
	return base
}

func addTestFDInfo(t *testing.T, base, fdName, target string) {
	t.Helper()
	id, err := statxInode(target)
	if err != nil {
		t.Fatal(err)
	}
	data := fmt.Sprintf("pos:\t0\nflags:\t0100000\nmnt_id:\t%d\nino:\t%d\n", id.MountID, id.Ino)
	if err := os.WriteFile(filepath.Join(base, "fdinfo", fdName), []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
}

func outsideHooks(h Hooks, now time.Time) Hooks {
	h.Now = func() time.Time { return now.Add(8*24*time.Hour + time.Second) }
	return h
}

func probeTickets(t *testing.T, c Config, body string) {
	t.Helper()
	dir := filepath.Join(c.Home, "docs", "tasks")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "open.md"), []byte("Статус: открыт\n"+body), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestOutsideModeAgeTicketAndExactName(t *testing.T) {
	c, now := world(t)
	c.OutsideMode = ModeAct
	old := now.Add(-10 * 24 * time.Hour)
	linked := makeOutside(t, c, "rev", old)
	neighbor := makeOutside(t, c, "rev-fin2", old)
	fresh := makeOutside(t, c, "fresh", now.Add(2*24*time.Hour))
	oldFile := filepath.Join(filepath.Dir(c.Root), "old-file")
	if err := os.WriteFile(oldFile, []byte("old"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(oldFile, old, old); err != nil {
		t.Fatal(err)
	}
	freshChild := makeOutside(t, c, "fresh-child", old)
	if err := os.Chtimes(filepath.Join(freshChild, "data"), now.Add(2*24*time.Hour), now.Add(2*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	tickets := filepath.Join(c.Home, "docs", "tasks")
	if err := os.MkdirAll(tickets, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tickets, "open.md"), []byte("Статус: открыт\nclaude-tmp/rev\n"), 0600); err != nil {
		t.Fatal(err)
	}
	h := outsideHooks(baseHooks(t, now), now)
	h.ProcRoot = emptyProcRoot(t)
	h.References = func(ctx context.Context, since time.Time, y func(context.Context) error) (*References, error) {
		return NewReferencesState(ctx, c.Home, c.Projects, "", since, y)
	}
	r := Run(context.Background(), c, h)
	if r.Err != nil {
		t.Fatal(r.Err)
	}
	if !exists(t, linked) || exists(t, neighbor) || !exists(t, fresh) || exists(t, oldFile) || !exists(t, freshChild) {
		t.Fatalf("outside eligibility mismatch: %+v", r.Outside)
	}
	got := map[string]string{}
	for _, item := range r.Outside {
		got[filepath.Base(item.Path)] = item.Reason
	}
	if got["rev"] != "ссылка из открытого тикета" || got["fresh"] != "свежее порога" || got["fresh-child"] != "свежее порога" || !strings.Contains(got["rev-fin2"], "удалил") {
		t.Fatalf("outside reasons: %#v", got)
	}
	if got["old-file"] != "удалил" {
		t.Fatalf("top-level file should use its own mtime and be removed: %#v", got)
	}
}

// closedTree — запись base с закрытой (000) папкой, а в ней ещё одной закрытой с файлом; возвращает внешнюю закрытую.
func closedTree(t *testing.T, base string) string {
	t.Helper()
	closed := filepath.Join(base, "work")
	inner := filepath.Join(closed, "work")
	if err := os.MkdirAll(inner, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(inner, "file"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{inner, closed} {
		if err := os.Chmod(dir, 0); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		if exists(t, base) {
			_, _ = os.Chmod(base, 0o700), os.Chmod(closed, 0o700)
			_ = os.Chmod(inner, 0o700)
		}
	})
	return closed
}

// Закрытую для владельца папку (рабочий каталог overlayfs) уборка снимает и в s/<N>, и вне claude-1000, и когда закрыта
// сама запись; у записи, которая остаётся, права не меняются (claude-tmp-unreadable-own-dirs).
func TestClosedOwnDirectories(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	for _, tc := range []struct {
		name, mode string
		days       int
		removed    bool
	}{{"старая", ModeAct, 20, true}, {"свежая", ModeAct, 1, false}, {"режим log", ModeLog, 20, false}} {
		t.Run(tc.name, func(t *testing.T) {
			c, now := world(t)
			at := now.Add(time.Duration(tc.days) * 24 * time.Hour)
			scratch := filepath.Join(c.Root, "s", "123456789012")
			outside := filepath.Join(filepath.Dir(c.Root), "overlay-probe")
			root := filepath.Join(filepath.Dir(c.Root), "closed-root")
			dirs := []string{closedTree(t, scratch), closedTree(t, outside)}
			closedTree(t, root)
			if err := os.Chmod(root, 0); err != nil {
				t.Fatal(err)
			}
			session := filepath.Join(c.Root, "-project", "11111111-2222-4333-8444-555555555555")
			dirs = append(dirs, closedTree(t, session))
			ownScratchpads(t, c, deadSession, now.Add(-10*24*time.Hour), "123456789012")
			c.Mode, c.OutsideMode, c.Window = tc.mode, tc.mode, windowAround(at)
			h := baseHooks(t, at)
			h.References = func(ctx context.Context, since time.Time, y func(context.Context) error) (*References, error) {
				return NewReferencesState(ctx, c.Home, c.Projects, "", since, y)
			}
			r := Run(context.Background(), c, h)
			if r.Err != nil {
				t.Fatal(r.Err)
			}
			for _, entry := range []string{scratch, outside, root, session} {
				if exists(t, entry) == tc.removed {
					t.Errorf("%s: want removed=%v; items=%+v outside=%+v", entry, tc.removed, r.Items, r.Outside)
				}
			}
			if tc.removed {
				return
			}
			for _, dir := range append(dirs, root) {
				if info, err := os.Lstat(dir); err != nil || info.Mode().Perm() != 0 {
					t.Errorf("%s: %v %v, want mode 000", dir, info, err)
				}
			}
		})
	}
}

// Скрытое в закрытой папке проверяется до первого удаления теми же правилами, что видимое: при отказе запись остаётся
// целой, а права — прежними (ревью 39fc94a).
func TestClosedDirectoryContentsKeepEntry(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	for name, tc := range map[string]struct {
		session bool
		prepare func(t *testing.T, file, closed string, at time.Time, h *Hooks)
	}{
		"свежий файл": {prepare: func(t *testing.T, file, _ string, at time.Time, _ *Hooks) {
			hiddenTimes(t, file, at)
		}},
		"свежий файл в папке сессии": {session: true, prepare: func(t *testing.T, file, _ string, at time.Time, _ *Hooks) {
			hiddenTimes(t, file, at)
		}},
		"чужой файл": {prepare: func(t *testing.T, file, _ string, _ time.Time, _ *Hooks) {
			hidden(t, file, func() { markForeign(t, file, func() bool { return true }) })
		}},
		"окно кончилось после открытия": {prepare: func(_ *testing.T, _, closed string, _ time.Time, h *Hooks) {
			h.Yield = func(context.Context) error {
				if info, err := os.Lstat(closed); err != nil || info.Mode().Perm() != 0 {
					return errors.New("busy machine")
				}
				return nil
			}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			c, now := world(t)
			at := now.Add(20 * 24 * time.Hour)
			entry := filepath.Join(filepath.Dir(c.Root), "overlay-probe")
			if tc.session {
				entry = filepath.Join(c.Root, "-project", "11111111-2222-4333-8444-555555555555")
			}
			sibling := filepath.Join(entry, "a-first", "own")
			writeOwnFile(t, sibling)
			closed := closedTree(t, entry)
			c.Mode, c.OutsideMode, c.Window = ModeAct, ModeAct, windowAround(at)
			h := baseHooks(t, at)
			tc.prepare(t, filepath.Join(closed, "work", "file"), closed, at, &h)
			r := Run(context.Background(), c, h)
			if !exists(t, sibling) {
				t.Fatalf("запись удалена частично: %+v %+v err=%v", r.Items, r.Outside, r.Err)
			}
			if info, err := os.Lstat(closed); err != nil || info.Mode().Perm() != 0 {
				t.Fatalf("права закрытой папки: %v %v, want 000", info, err)
			}
			hidden(t, filepath.Join(closed, "work", "file"), func() {
				if !exists(t, filepath.Join(closed, "work", "file")) {
					t.Error("скрытый файл удалён")
				}
			})
		})
	}
}

// Время ctime от нашего chmod записи не молодит, от чужого — молодит, и чужой каталог под тем же именем — тоже.
func TestOpenedDirectoryChangeTime(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	for name, tc := range map[string]struct {
		touch   func(t *testing.T, closed string)
		removed bool
	}{
		"только наш chmod": {func(*testing.T, string) {}, true},
		"чужой chmod": {func(t *testing.T, closed string) {
			if err := os.Chmod(closed, 0o750); err != nil {
				t.Error(err)
			}
		}, false},
		"подменённый каталог": {func(t *testing.T, closed string) {
			old := closed + ".old"
			if err := errors.Join(os.Rename(closed, old), os.Mkdir(closed, 0o700)); err != nil {
				t.Error(err)
			}
			t.Cleanup(func() { _, _ = os.Chmod(old, 0o700), os.Chmod(filepath.Join(old, "work"), 0o700) })
		}, false},
	} {
		t.Run(name, func(t *testing.T) {
			c, _ := world(t)
			c.Age = policy.Duration(50 * time.Millisecond)
			entry := filepath.Join(filepath.Dir(c.Root), "overlay-probe")
			closed := closedTree(t, entry)
			time.Sleep(200 * time.Millisecond) // ctime задать нельзя: запись стареет по-настоящему
			at := time.Now()
			c.Mode, c.OutsideMode, c.Window = ModeAct, ModeAct, windowAround(at)
			h := baseHooks(t, at)
			var once sync.Once
			h.Yield = func(context.Context) error {
				if info, err := os.Lstat(closed); err == nil && info.Mode().Perm() != 0 {
					once.Do(func() { tc.touch(t, closed) })
				}
				return nil
			}
			r := Run(context.Background(), c, h)
			if r.Err != nil {
				t.Fatal(r.Err)
			}
			if exists(t, entry) == tc.removed {
				t.Fatalf("want removed=%v: %+v", tc.removed, r.Outside)
			}
		})
	}
}

func writeOwnFile(t *testing.T, path string) {
	t.Helper()
	if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o700), os.WriteFile(path, []byte("x"), 0o600)); err != nil {
		t.Fatal(err)
	}
}

func hiddenTimes(t *testing.T, file string, at time.Time) {
	t.Helper()
	hidden(t, file, func() {
		if err := os.Chtimes(file, at, at); err != nil {
			t.Fatal(err)
		}
	})
}

// hidden открывает две закрытые папки над file на время do.
func hidden(t *testing.T, file string, do func()) {
	t.Helper()
	inner := filepath.Dir(file)
	outer := filepath.Dir(inner)
	if err := errors.Join(os.Chmod(outer, 0o700), os.Chmod(inner, 0o700)); err != nil {
		t.Fatal(err)
	}
	do()
	if err := errors.Join(os.Chmod(inner, 0), os.Chmod(outer, 0)); err != nil {
		t.Fatal(err)
	}
}

func TestOutsideTicketPunctuationAndWildcardProtectNames(t *testing.T) {
	c, now := world(t)
	c.Mode, c.OutsideMode = ModeLog, ModeAct
	old := now.Add(-10 * 24 * time.Hour)
	names := []string{"rev", "kgx", "acc", "pipe", "paren", "colon", "single", "dot-fin2", "aguard-test-one", "aguard-test-two"}
	paths := make(map[string]string, len(names))
	for _, name := range names {
		paths[name] = makeOutside(t, c, name, old)
	}
	neighbor := makeOutside(t, c, "aguard-tests-other", old)
	probeTickets(t, c, "`claude-tmp/rev` **claude-tmp/kgx** «claude-tmp/acc» |claude-tmp/pipe| )claude-tmp/paren): claude-tmp/colon: *claude-tmp/single* См. claude-tmp/dot-fin2. claude-tmp/aguard-test-*\n")
	h := outsideHooks(baseHooks(t, now), now)
	h.ProcRoot = emptyProcRoot(t)
	h.References = func(ctx context.Context, since time.Time, y func(context.Context) error) (*References, error) {
		return NewReferencesState(ctx, c.Home, c.Projects, "", since, y)
	}
	r := Run(context.Background(), c, h)
	if r.Err != nil {
		t.Fatal(r.Err)
	}
	for _, name := range names {
		if !exists(t, paths[name]) {
			t.Errorf("ticket syntax did not protect %q: %+v", name, r.Outside)
		}
	}
	if exists(t, neighbor) {
		t.Fatal("wildcard reference protected a non-matching name")
	}
}

func TestOutsideLogReportsTicketAndProcessProtections(t *testing.T) {
	c, now := world(t)
	linked := makeOutside(t, c, "ticket-log", now.Add(-10*24*time.Hour))
	busy := makeOutside(t, c, "busy-log", now.Add(-10*24*time.Hour))
	probeTickets(t, c, "См. claude-tmp/ticket-log\n")
	proc := emptyProcRoot(t)
	owner := addTestProc(t, proc, "780", os.Getuid())
	if err := os.Symlink(busy, filepath.Join(owner, "cwd")); err != nil {
		t.Fatal(err)
	}
	h := outsideHooks(baseHooks(t, now), now)
	h.ProcRoot = proc
	h.References = func(ctx context.Context, since time.Time, yield func(context.Context) error) (*References, error) {
		return NewReferencesState(ctx, c.Home, c.Projects, "", since, yield)
	}
	c.Mode, c.OutsideMode = ModeAct, ModeLog
	r := Run(context.Background(), c, h)
	if r.Err != nil || !exists(t, linked) || !exists(t, busy) {
		t.Fatalf("log must preserve both records: %+v", r)
	}
	if got := outsideReasonFor(r.Outside, linked); got != "ссылка из открытого тикета" {
		t.Fatalf("ticket log reason=%q", got)
	}
	if got := outsideReasonFor(r.Outside, busy); got != "открытый файл или cwd живого процесса" {
		t.Fatalf("busy log reason=%q", got)
	}
}

func TestOutsideTaskCwdAndMapsProtectInLog(t *testing.T) {
	c, now := world(t)
	taskRecord := makeOutside(t, c, "task-owner", now.Add(-10*24*time.Hour))
	mapRecord := makeOutside(t, c, "map-owner", now.Add(-10*24*time.Hour))
	proc := emptyProcRoot(t)
	taskProc := addTestProc(t, proc, "781", os.Getuid())
	taskCwd := filepath.Join(taskProc, "task", "781", "cwd")
	if err := os.MkdirAll(filepath.Dir(taskCwd), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(taskRecord, taskCwd); err != nil {
		t.Fatal(err)
	}
	mapProc := addTestProc(t, proc, "782", os.Getuid())
	mapFile := filepath.Join(mapRecord, "data")
	mapLine := "00400000-00401000 r--p 00000000 08:01 12345 " + mapFile + "\n"
	if err := os.WriteFile(filepath.Join(mapProc, "maps"), []byte(strings.Repeat(mapLine, 40)), 0600); err != nil {
		t.Fatal(err)
	}
	h := outsideHooks(baseHooks(t, now), now)
	h.ProcRoot = proc
	c.Mode, c.OutsideMode = ModeAct, ModeLog
	r := Run(context.Background(), c, h)
	if r.Err != nil {
		t.Fatal(r.Err)
	}
	for _, path := range []string{taskRecord, mapRecord} {
		if !exists(t, path) {
			t.Fatalf("proc target did not protect %s: %+v", path, r.Outside)
		}
		if got := outsideReasonFor(r.Outside, path); got != "открытый файл или cwd живого процесса" {
			t.Errorf("%s reason=%q", filepath.Base(path), got)
		}
	}
}

func TestOutsideRootAndExeProtectInLog(t *testing.T) {
	c, now := world(t)
	rootRecord := makeOutside(t, c, "root-owner", now.Add(-10*24*time.Hour))
	exeRecord := makeOutside(t, c, "exe-owner", now.Add(-10*24*time.Hour))
	proc := emptyProcRoot(t)
	rootProc := addTestProc(t, proc, "783", os.Getuid())
	if err := os.Symlink(rootRecord, filepath.Join(rootProc, "root")); err != nil {
		t.Fatal(err)
	}
	exeProc := addTestProc(t, proc, "784", os.Getuid())
	if err := os.Symlink(filepath.Join(exeRecord, "data"), filepath.Join(exeProc, "exe")); err != nil {
		t.Fatal(err)
	}
	h := outsideHooks(baseHooks(t, now), now)
	h.ProcRoot = proc
	c.Mode, c.OutsideMode = ModeAct, ModeLog
	r := Run(context.Background(), c, h)
	if r.Err != nil {
		t.Fatal(r.Err)
	}
	for _, path := range []string{rootRecord, exeRecord} {
		if !exists(t, path) || outsideReasonFor(r.Outside, path) != "открытый файл или cwd живого процесса" {
			t.Fatalf("root/exe did not protect %s: %+v", path, r.Outside)
		}
	}
}

func TestOutsideProcPathScopeAndDedupBeforeStat(t *testing.T) {
	c, now := world(t)
	unmapped := makeOutside(t, c, "unmapped", now.Add(-10*24*time.Hour))
	mapRecord := makeOutside(t, c, "mapped", now.Add(-10*24*time.Hour))
	proc := emptyProcRoot(t)
	base := addTestProc(t, proc, "785", os.Getuid())
	insidePath := filepath.Join(mapRecord, "data")
	foreignPath := "/run/containerd/s/not-under-root"
	line := "00400000-00401000 r--p 00000000 08:01 12345 " + insidePath + "\n"
	maps := strings.Repeat(line, 80) + "00401000-00402000 r--p 00000000 08:01 12346 " + foreignPath + "\n"
	if err := os.WriteFile(filepath.Join(base, "maps"), []byte(maps), 0600); err != nil {
		t.Fatal(err)
	}
	unixTable := "Num RefCount Protocol Flags Type St Inode Path\n0000000000000000: 00000002 00000000 00010000 0001 01 12345 " + foreignPath + "\n"
	if err := os.WriteFile(filepath.Join(proc, "net", "unix"), []byte(unixTable), 0600); err != nil {
		t.Fatal(err)
	}
	oldStat := openProcTarget
	mapStats, foreignStats := 0, 0
	openProcTarget = func(path string) (Inode, error) {
		switch path {
		case insidePath:
			mapStats++
		case foreignPath:
			foreignStats++
			return Inode{}, syscall.EACCES
		}
		return oldStat(path)
	}
	t.Cleanup(func() { openProcTarget = oldStat })
	h := outsideHooks(baseHooks(t, now), now)
	h.ProcRoot = proc
	c.Mode, c.OutsideMode = ModeAct, ModeAct
	r := Run(context.Background(), c, h)
	if r.Err != nil {
		t.Fatal(r.Err)
	}
	if exists(t, unmapped) {
		t.Fatalf("out-of-scope EACCES path created doubt: %+v", r.Outside)
	}
	if !exists(t, mapRecord) {
		t.Fatal("in-scope maps path did not protect mapped record")
	}
	if mapStats != 2 || foreignStats != 0 {
		t.Fatalf("map path stats=%d foreign path stats=%d; want one per snapshot and 0", mapStats, foreignStats)
	}
}

func TestProcScanCostSynthetic(t *testing.T) {
	if os.Getenv("AGUARD_PROC_SCAN_COST") != "1" {
		t.Skip("set AGUARD_PROC_SCAN_COST=1 for the one-shot synthetic proc scan measurement")
	}
	const processCount, fdPerProcess, uniquePaths, mapLinesPerProcess = 128, 8, 40, 64
	scopeRoot := filepath.Join(t.TempDir(), "claude-tmp")
	if err := os.MkdirAll(scopeRoot, 0700); err != nil {
		t.Fatal(err)
	}
	mapFiles := make([]string, uniquePaths)
	for i := range mapFiles {
		mapFiles[i] = filepath.Join(scopeRoot, fmt.Sprintf("mapped-%03d", i))
		if err := os.WriteFile(mapFiles[i], []byte("x"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	procRoot := emptyProcRoot(t)
	for i := range processCount {
		pid := strconv.Itoa(1000 + i)
		base := addTestProc(t, procRoot, pid, os.Getuid())
		for fd := range fdPerProcess {
			target := mapFiles[(i*fdPerProcess+fd)%uniquePaths]
			fdName := strconv.Itoa(fd)
			if err := os.Symlink(target, filepath.Join(base, "fd", fdName)); err != nil {
				t.Fatal(err)
			}
			addTestFDInfo(t, base, fdName, target)
		}
		var maps strings.Builder
		for line := range mapLinesPerProcess {
			fmt.Fprintf(&maps, "00400000-00401000 r--p 00000000 08:01 12345 %s\n", mapFiles[line%uniquePaths])
		}
		if err := os.WriteFile(filepath.Join(base, "maps"), []byte(maps.String()), 0600); err != nil {
			t.Fatal(err)
		}
	}
	stats := 0
	oldStat := openProcTarget
	openProcTarget = func(path string) (Inode, error) {
		within, err := pathWithinRoot(scopeRoot, path)
		if err == nil && within {
			stats++
		}
		return oldStat(path)
	}
	t.Cleanup(func() { openProcTarget = oldStat })
	started := time.Now()
	targets, err := collectProcTargets(context.Background(), procRoot, scopeRoot, os.Getuid(), nil)
	elapsed := time.Since(started)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("synthetic proc scan: elapsed=%s processes=%d fd=%d unique_paths=%d map_lines=%d target_inodes=%d", elapsed, processCount, processCount*fdPerProcess, stats, processCount*mapLinesPerProcess, len(targets.Inodes))
	if stats != uniquePaths {
		t.Fatalf("map path stat count=%d, want deduplicated %d", stats, uniquePaths)
	}
}

func TestOutsideOldMtimeWithFreshCtimeIsPreserved(t *testing.T) {
	c, now := world(t)
	c.Mode, c.OutsideMode = ModeLog, ModeAct
	path := makeOutside(t, c, "rev-copy", now.Add(-10*24*time.Hour))
	h := baseHooks(t, now)
	h.ProcRoot = emptyProcRoot(t)
	r := Run(context.Background(), c, h)
	if r.Err != nil {
		t.Fatal(r.Err)
	}
	if !exists(t, path) {
		t.Fatal("copy with fresh ctime and preserved old mtime was removed")
	}
	for _, item := range r.Outside {
		if item.Path == path && item.Reason != "свежее порога" {
			t.Fatalf("reason=%q", item.Reason)
		}
	}
}

func TestOutsideForeignUIDDoesNotCauseUncertainty(t *testing.T) {
	c, now := world(t)
	c.Mode, c.OutsideMode = ModeLog, ModeLog
	path := makeOutside(t, c, "foreign-cwd", now.Add(-10*24*time.Hour))
	proc := emptyProcRoot(t)
	foreign := addTestProc(t, proc, "9001", os.Getuid()+1)
	if err := os.Symlink(path, filepath.Join(foreign, "cwd")); err != nil {
		t.Fatal(err)
	}
	h := outsideHooks(baseHooks(t, now), now)
	h.ProcRoot = proc
	r := Run(context.Background(), c, h)
	if r.Err != nil {
		t.Fatal(r.Err)
	}
	for _, item := range r.Outside {
		if item.Path == path && item.Reason != "удалил бы" {
			t.Fatalf("foreign UID caused uncertainty: %q", item.Reason)
		}
	}
}

func TestOutsideUnixSocketInodeProtectsRecord(t *testing.T) {
	c, now := world(t)
	c.Mode, c.OutsideMode = ModeLog, ModeAct
	old := now.Add(-10 * 24 * time.Hour)
	path := makeOutside(t, c, "srv", old)
	aliasDir, err := os.MkdirTemp("", "sock-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(aliasDir) })
	aliasRecord := filepath.Join(aliasDir, "record")
	if err := os.Symlink(path, aliasRecord); err != nil {
		t.Fatal(err)
	}
	socketPath := filepath.Join(aliasRecord, "s")
	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	if err := os.Chtimes(socketPath, old, old); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	proc := emptyProcRoot(t)
	unixTable := "Num RefCount Protocol Flags Type St Inode Path\n0000000000000000: 00000002 00000000 00010000 0001 01 12345 " + filepath.Join(path, "s") + "\n"
	if err := os.WriteFile(filepath.Join(proc, "net", "unix"), []byte(unixTable), 0600); err != nil {
		t.Fatal(err)
	}
	h := outsideHooks(baseHooks(t, now), now)
	h.ProcRoot = proc
	r := Run(context.Background(), c, h)
	if r.Err != nil {
		t.Fatal(r.Err)
	}
	if !exists(t, path) {
		t.Fatal("live unix socket did not protect its containing record")
	}
	for _, item := range r.Outside {
		if item.Path == path && item.Reason != "открытый файл или cwd живого процесса" {
			t.Fatalf("socket reason=%q", item.Reason)
		}
	}
}

func TestOutsidePreflightRefreshesProcSnapshot(t *testing.T) {
	c, now := world(t)
	c.Mode, c.OutsideMode = ModeLog, ModeAct
	path := makeOutside(t, c, "late-cwd", now.Add(-10*24*time.Hour))
	procRoot := emptyProcRoot(t)
	armed, planted := false, false
	h := outsideHooks(baseHooks(t, now), now)
	h.ProcRoot = procRoot
	h.Measure = func(ctx context.Context, measured string) (int64, time.Time, error) {
		bytes, changed, err := measure(measured, nil, ctx)
		if measured == path {
			armed = true
		}
		return bytes, changed, err
	}
	h.Yield = func(context.Context) error {
		if armed && !planted {
			planted = true
			proc := addTestProc(t, procRoot, "300", os.Getuid())
			if err := os.Symlink(path, filepath.Join(proc, "cwd")); err != nil {
				t.Fatal(err)
			}
		}
		return nil
	}
	r := Run(context.Background(), c, h)
	if r.Err != nil {
		t.Fatal(r.Err)
	}
	if !planted || !exists(t, path) {
		t.Fatalf("proc change during preflight was missed: %+v", r.Outside)
	}
	for _, item := range r.Outside {
		if item.Path == path && item.Reason != "открытый файл или cwd живого процесса" {
			t.Fatalf("reason=%q", item.Reason)
		}
	}
}

func TestOutsideFreshProcSnapshotFindsLateUnixSocket(t *testing.T) {
	c, now := world(t)
	path := makeOutside(t, c, "late-socket", now.Add(-10*24*time.Hour))
	proc := emptyProcRoot(t)
	aliasDir, err := os.MkdirTemp("", "late-sock-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(aliasDir) })
	aliasRecord := filepath.Join(aliasDir, "record")
	if err := os.Symlink(path, aliasRecord); err != nil {
		t.Fatal(err)
	}
	listenerPath := filepath.Join(aliasRecord, "s")
	var listener net.Listener
	armed, planted := false, false
	h := outsideHooks(baseHooks(t, now), now)
	h.ProcRoot = proc
	h.Measure = func(ctx context.Context, measured string) (int64, time.Time, error) {
		bytes, changed, err := measure(measured, nil, ctx)
		if measured == path {
			armed = true
		}
		return bytes, changed, err
	}
	h.Yield = func(context.Context) error {
		if armed && !planted {
			planted = true
			listener, err = net.Listen("unix", listenerPath)
			if err != nil {
				return err
			}
			unixPath := filepath.Join(path, "s")
			table := "Num RefCount Protocol Flags Type St Inode Path\n0000000000000000: 00000002 00000000 00010000 0001 01 12345 " + unixPath + "\n"
			if err := os.WriteFile(filepath.Join(proc, "net", "unix"), []byte(table), 0600); err != nil {
				return err
			}
		}
		return nil
	}
	defer func() {
		if listener != nil {
			_ = listener.Close()
		}
	}()
	c.Mode, c.OutsideMode = ModeLog, ModeAct
	r := Run(context.Background(), c, h)
	if r.Err != nil {
		t.Fatal(r.Err)
	}
	if !planted || !exists(t, path) {
		t.Fatalf("fresh /proc/net/unix snapshot missed late socket: %+v", r.Outside)
	}
	if got := outsideReasonFor(r.Outside, path); got != "открытый файл или cwd живого процесса" {
		t.Fatalf("late socket reason=%q", got)
	}
}

func TestOutsideSameNamespaceFDUsesMountIDAndInode(t *testing.T) {
	c, now := world(t)
	path := makeOutside(t, c, "fd-mount-id", now.Add(-10*24*time.Hour))
	proc := emptyProcRoot(t)
	// Simulate btrfs subvolume st_dev differing from the mountinfo device.
	id, err := statxInode(filepath.Join(path, "data"))
	if err != nil {
		t.Fatal(err)
	}
	fakeDev := fmt.Sprintf("%d:%d", unix.Major(id.Dev), unix.Minor(id.Dev)+1)
	if err := os.WriteFile(filepath.Join(proc, "self", "mountinfo"), fmt.Appendf(nil, "%d 0 %s / / rw - btrfs /dev/test rw\n", id.MountID, fakeDev), 0600); err != nil {
		t.Fatal(err)
	}
	base := addTestProc(t, proc, "7911", os.Getuid())
	fdTarget := filepath.Join(path, "data")
	if err := os.Symlink(fdTarget, filepath.Join(base, "fd", "3")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(base, "fdinfo", "3"), fmt.Appendf(nil, "mnt_id:\t%d\nino:\t%d\n", id.MountID, id.Ino), 0600); err != nil {
		t.Fatal(err)
	}
	targets, err := collectProcTargets(context.Background(), proc, filepath.Dir(c.Root), os.Getuid(), nil)
	if err != nil {
		t.Fatal(err)
	}
	tree, err := measureOutside(path, targets, nil, context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !tree.Busy {
		t.Fatal("fdinfo (mnt_id, ino) did not protect target when mountinfo dev differed")
	}
}

func TestOutsideDeletedSuffixDirectoryIsProtected(t *testing.T) {
	c, now := world(t)
	c.Mode, c.OutsideMode = ModeLog, ModeLog
	path := makeOutside(t, c, "literal (deleted)", now.Add(-10*24*time.Hour))
	proc := emptyProcRoot(t)
	base := addTestProc(t, proc, "7920", os.Getuid())
	selfMountInfo, err := os.ReadFile(filepath.Join(proc, "self", "mountinfo"))
	if err != nil {
		t.Fatal(err)
	}
	mountFields := strings.Fields(string(selfMountInfo))
	if len(mountFields) < 3 {
		t.Fatalf("bad self mountinfo fixture: %q", selfMountInfo)
	}
	pathID, err := statxInode(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(base, "mountinfo"), fmt.Appendf(nil, "%d 0 %s / / rw - tmpfs tmpfs rw\n", pathID.MountID+1, mountFields[2]), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(path, filepath.Join(base, "cwd")); err != nil {
		t.Fatal(err)
	}
	h := outsideHooks(baseHooks(t, now), now)
	h.ProcRoot = proc
	r := Run(context.Background(), c, h)
	if r.Err != nil || !exists(t, path) {
		t.Fatalf("cwd in directory ending with ' (deleted)' was not protected: %+v", r)
	}
	if got := outsideReasonFor(r.Outside, path); got != "открытый файл или cwd живого процесса" {
		t.Fatalf("reason=%q", got)
	}
}

const bindAliasChildEnv = "AGUARD_PRUNE_BIND_ALIAS_CHILD"

func TestOutsideProcBindAliasProtection(t *testing.T) {
	if role := os.Getenv(bindAliasChildEnv); role != "" {
		testOutsideProcBindAliasChild(t, role)
		return
	}
	unshare, err := exec.LookPath("unshare")
	if err != nil {
		t.Skipf("bind alias probe requires unshare: %v", err)
	}
	for _, role := range []string{"cwd", "fd"} {
		t.Run(role, func(t *testing.T) {
			cmd := exec.Command(unshare, "-rm", "--fork", "--", os.Args[0], "-test.run=^TestOutsideProcBindAliasProtection$")
			cmd.Env = withEnv(os.Environ(), bindAliasChildEnv+"="+role)
			output, err := cmd.CombinedOutput()
			if err != nil {
				if unsharePermissionDenied(string(output)) {
					t.Skipf("unshare refused private user/mount namespace: %s", strings.TrimSpace(string(output)))
				}
				t.Fatalf("bind alias child failed: %v\n%s", err, output)
			}
			t.Logf("isolated bind alias child: %s", strings.TrimSpace(string(output)))
		})
	}
}

func testOutsideProcBindAliasChild(t *testing.T, role string) {
	c, now := world(t)
	c.Mode, c.OutsideMode = ModeLog, ModeLog
	path := makeOutside(t, c, "bind-source", now.Add(-10*24*time.Hour))
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Mkdir(alias, 0700); err != nil {
		t.Fatal(err)
	}
	if err := unix.Mount(path, alias, "", unix.MS_BIND, ""); err != nil {
		t.Fatalf("bind mount failed: %v", err)
	}
	defer unix.Unmount(alias, unix.MNT_DETACH)
	var held *os.File
	if role == "cwd" {
		if err := os.Chdir(alias); err != nil {
			t.Fatal(err)
		}
	} else {
		var err error
		held, err = os.Open(filepath.Join(alias, "data"))
		if err != nil {
			t.Fatal(err)
		}
		defer held.Close()
	}
	proc := emptyProcRoot(t)
	base := addTestProc(t, proc, "7921", os.Getuid())
	aliasInfo, err := statxInode(alias)
	if err != nil {
		t.Fatal(err)
	}
	selfMountPath := filepath.Join(proc, "self", "mountinfo")
	selfMountData, err := os.ReadFile(selfMountPath)
	if err != nil {
		t.Fatal(err)
	}
	mountFields := strings.Fields(string(selfMountData))
	if len(mountFields) < 3 {
		t.Fatalf("bad self mountinfo fixture: %q", selfMountData)
	}
	aliasMountLine := fmt.Appendf(nil, "%d 0 %s / %s rw - none none rw\n", aliasInfo.MountID, mountFields[2], alias)
	if err := os.WriteFile(selfMountPath, append(selfMountData, aliasMountLine...), 0600); err != nil {
		t.Fatal(err)
	}
	processMountPath := filepath.Join(base, "mountinfo")
	processMountData, err := os.ReadFile(processMountPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(processMountPath, append(processMountData, aliasMountLine...), 0600); err != nil {
		t.Fatal(err)
	}
	if role == "cwd" {
		if err := os.Symlink(alias, filepath.Join(base, "cwd")); err != nil {
			t.Fatal(err)
		}
	} else {
		fdTarget := filepath.Join(alias, "data")
		if err := os.Symlink(fdTarget, filepath.Join(base, "fd", "3")); err != nil {
			t.Fatal(err)
		}
		addTestFDInfo(t, base, "3", fdTarget)
	}
	h := outsideHooks(baseHooks(t, now), now)
	h.ProcRoot = proc
	r := Run(context.Background(), c, h)
	if r.Err != nil || !exists(t, path) {
		t.Fatalf("%s through bind alias did not protect source record: %+v", role, r)
	}
	if got := outsideReasonFor(r.Outside, path); got != "открытый файл или cwd живого процесса" {
		t.Fatalf("%s alias reason=%q", role, got)
	}
}

func TestOutsideBtrfsChildOpenFDProtectsRecord(t *testing.T) {
	base := t.TempDir()
	var fsStat unix.Statfs_t
	if err := unix.Statfs(base, &fsStat); err != nil {
		t.Fatal(err)
	}
	if uint64(fsStat.Type) != 0x9123683e {
		t.Skipf("btrfs fd regression requires btrfs temp filesystem, got type %#x", uint64(fsStat.Type))
	}
	path := filepath.Join(base, "candidate")
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	fdTarget := filepath.Join(path, "held")
	if err := os.WriteFile(fdTarget, []byte("held"), 0600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("sh", "-c", `cd /; exec 3<"$1"; echo ready; read line`, "sh", fdTarget)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = stdin.Write([]byte("stop\n")); _ = stdin.Close(); _ = cmd.Wait() }()
	if line, err := bufio.NewReader(stdout).ReadString('\n'); err != nil || strings.TrimSpace(line) != "ready" {
		t.Fatalf("btrfs fd child not ready: %q %v", line, err)
	}
	id, err := statxInode(fdTarget)
	if err != nil {
		t.Fatal(err)
	}
	proc := emptyProcRoot(t)
	if err := os.WriteFile(filepath.Join(proc, "self", "mountinfo"), fmt.Appendf(nil, "%d 0 0:37 / / rw - btrfs /dev/test rw\n", id.MountID), 0600); err != nil {
		t.Fatal(err)
	}
	process := addTestProc(t, proc, "7914", os.Getuid())
	if err := os.Symlink(fdTarget, filepath.Join(process, "fd", "3")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(process, "fdinfo", "3"), fmt.Appendf(nil, "mnt_id:\t%d\nino:\t%d\n", id.MountID, id.Ino), 0600); err != nil {
		t.Fatal(err)
	}
	targets, err := collectProcTargets(context.Background(), proc, base, os.Getuid(), nil)
	if err != nil {
		t.Fatal(err)
	}
	tree, err := measureOutside(path, targets, nil, context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !tree.Busy {
		t.Fatal("real btrfs child open fd did not protect candidate")
	}
}

func TestOutsideUnmappedFDMountIDsAreIgnored(t *testing.T) {
	c, now := world(t)
	path := makeOutside(t, c, "pipe-socket-fds", now.Add(-10*24*time.Hour))
	proc := emptyProcRoot(t)
	base := addTestProc(t, proc, "7912", os.Getuid())
	for _, name := range []string{"pipe:[123]", "socket:[456]", "anon_inode:[eventpoll]"} {
		fd := filepath.Join(base, "fd", strconv.Itoa(len(name)))
		if err := os.Symlink(name, fd); err != nil {
			t.Fatal(err)
		}
		data := fmt.Sprintf("mnt_id:\t999\nino:\t%d\n", len(name))
		if err := os.WriteFile(filepath.Join(base, "fdinfo", strconv.Itoa(len(name))), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	targets, err := collectProcTargets(context.Background(), proc, filepath.Dir(c.Root), os.Getuid(), nil)
	if err != nil {
		t.Fatalf("unmapped pipe/socket mount IDs caused uncertainty: %v", err)
	}
	tree, err := measureOutside(path, targets, nil, context.Background())
	if err != nil || tree.Busy {
		t.Fatalf("unmapped fd targets should not protect or fail scan: tree=%+v err=%v", tree, err)
	}
}

func TestOutsideUnknownFDMountIDNeedsScopedLink(t *testing.T) {
	t.Run("non-tree fd links and unreadable link are ignored", func(t *testing.T) {
		c, now := world(t)
		c.Mode, c.OutsideMode = ModeLog, ModeLog
		path := makeOutside(t, c, "unknown-fd-nontree", now.Add(-10*24*time.Hour))
		proc := emptyProcRoot(t)
		base := addTestProc(t, proc, "7919", os.Getuid())
		links := []string{"/memfd:x (deleted)", "/dmabuf:", "/run/systemd/inhibit/7.ref"}
		for i, link := range links {
			fd := strconv.Itoa(i + 3)
			if err := os.Symlink(link, filepath.Join(base, "fd", fd)); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(base, "fdinfo", fd), []byte("mnt_id:\t0\nino:\t123\n"), 0600); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Symlink(filepath.Join(path, "data"), filepath.Join(base, "fd", "6")); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(base, "fdinfo", "6"), []byte("mnt_id:\t0\nino:\t123\n"), 0600); err != nil {
			t.Fatal(err)
		}
		oldReadlink := readProcLink
		readProcLink = func(name string) (string, error) {
			if strings.HasSuffix(name, "/fd/6") {
				return "", syscall.EIO
			}
			return oldReadlink(name)
		}
		t.Cleanup(func() { readProcLink = oldReadlink })
		h := outsideHooks(baseHooks(t, now), now)
		h.ProcRoot = proc
		r := Run(context.Background(), c, h)
		if r.Err != nil {
			t.Fatal(r.Err)
		}
		if got := outsideReasonFor(r.Outside, path); got != "удалил бы" {
			t.Fatalf("unmapped non-tree fd links caused doubt: reason=%q", got)
		}
	})

	t.Run("deleted path in prune root causes doubt", func(t *testing.T) {
		c, now := world(t)
		c.Mode, c.OutsideMode = ModeAct, ModeLog
		path := makeOutside(t, c, "unknown-fd-tree", now.Add(-10*24*time.Hour))
		proc := emptyProcRoot(t)
		base := addTestProc(t, proc, "7922", os.Getuid())
		if err := os.Symlink(filepath.Join(path, "data")+" (deleted)", filepath.Join(base, "fd", "3")); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(base, "fdinfo", "3"), []byte("mnt_id:\t999999\nino:\t123\n"), 0600); err != nil {
			t.Fatal(err)
		}
		h := outsideHooks(baseHooks(t, now), now)
		h.ProcRoot = proc
		r := Run(context.Background(), c, h)
		if r.Err != nil {
			t.Fatal(r.Err)
		}
		if !exists(t, path) {
			t.Fatal("scoped fd with unknown mount ID was deleted")
		}
		if got := outsideReasonFor(r.Outside, path); !strings.Contains(got, "сомнение: ошибка чтения /proc") {
			t.Fatalf("scoped fd reason=%q, want /proc uncertainty", got)
		}
	})
}

func TestOutsideEmptyMountDevicesAreUncertain(t *testing.T) {
	c, now := world(t)
	path := makeOutside(t, c, "empty-mount-devices", now.Add(-10*24*time.Hour))
	_, err := measureOutside(path, procTargets{Inodes: map[inodeKey]struct{}{}, MountDevices: map[uint64]uint64{}}, nil, context.Background())
	if err == nil || !strings.Contains(err.Error(), "absent from self mountinfo") {
		t.Fatalf("empty mount device map must make tree measurement uncertain, got %v", err)
	}
}

func TestOutsideProcFailureBranchesFailClosed(t *testing.T) {
	for _, name := range []string{"unknown-cwd-mount", "mountinfo-eio", "self-fdinfo-eio", "scoped-path-unknown-mount", "malformed-fdinfo", "malformed-mountinfo"} {
		t.Run(name, func(t *testing.T) {
			c, now := world(t)
			c.Mode, c.OutsideMode = ModeAct, ModeAct
			path := makeOutside(t, c, "failure-"+name, now.Add(-10*24*time.Hour))
			proc := emptyProcRoot(t)
			base := addTestProc(t, proc, "7916", os.Getuid())
			target := filepath.Join(path, "data")
			restore := func() {}
			switch name {
			case "unknown-cwd-mount":
				if err := os.Symlink(path, filepath.Join(base, "cwd")); err != nil {
					t.Fatal(err)
				}
				old := openProcTarget
				openProcTarget = func(p string) (Inode, error) {
					if strings.HasSuffix(p, "/cwd") {
						return Inode{Ino: 99, MountID: 999999}, nil
					}
					return old(p)
				}
				restore = func() { openProcTarget = old }
			case "mountinfo-eio":
				old := openMountInfo
				openMountInfo = func(p string) (*os.File, error) {
					if p == filepath.Join(base, "mountinfo") {
						return nil, syscall.EIO
					}
					return old(p)
				}
				restore = func() { openMountInfo = old }
			case "self-fdinfo-eio":
				if err := os.Symlink(path, filepath.Join(base, "cwd")); err != nil {
					t.Fatal(err)
				}
				old := readSelfFDInfo
				calls := 0
				readSelfFDInfo = func(int) ([]byte, error) { calls++; return nil, syscall.EIO }
				restore = func() { readSelfFDInfo = old }
				_, directErr := openProcTarget(filepath.Join(base, "cwd"))
				if !errors.Is(directErr, syscall.EIO) || calls == 0 {
					t.Fatalf("O_PATH target fdinfo EIO was not surfaced: err=%v calls=%d", directErr, calls)
				}
				restore()
				return
			case "scoped-path-unknown-mount":
				if err := os.WriteFile(filepath.Join(base, "maps"), []byte("1000-2000 r--p 0 08:01 1 "+target+"\n"), 0600); err != nil {
					t.Fatal(err)
				}
				old := openProcTarget
				openProcTarget = func(p string) (Inode, error) {
					if p == target {
						return Inode{Ino: 77, MountID: 999999}, nil
					}
					return old(p)
				}
				restore = func() { openProcTarget = old }
			case "malformed-fdinfo":
				if err := os.Symlink(target, filepath.Join(base, "fd", "3")); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(base, "fdinfo", "3"), []byte("mnt_id: nope\nino: 1\n"), 0600); err != nil {
					t.Fatal(err)
				}
			case "malformed-mountinfo":
				if err := os.WriteFile(filepath.Join(base, "mountinfo"), []byte("not-a-mountinfo-line\n"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			defer restore()
			h := outsideHooks(baseHooks(t, now), now)
			h.ProcRoot = proc
			r := Run(context.Background(), c, h)
			if r.Err != nil {
				t.Fatal(r.Err)
			}
			if !exists(t, path) {
				t.Fatalf("%s uncertainty allowed deletion", name)
			}
			got := outsideReasonFor(r.Outside, path)
			if !strings.Contains(got, "сомнение: ошибка чтения /proc") {
				t.Fatalf("reason=%q, want /proc uncertainty", got)
			}
		})
	}
}

func TestOutsideFDInfoEIOIsUncertain(t *testing.T) {
	c, now := world(t)
	path := makeOutside(t, c, "fdinfo-eio", now.Add(-10*24*time.Hour))
	proc := emptyProcRoot(t)
	base := addTestProc(t, proc, "7913", os.Getuid())
	if err := os.Symlink(filepath.Join(path, "data"), filepath.Join(base, "fd", "3")); err != nil {
		t.Fatal(err)
	}
	oldRead := readProcFile
	readProcFile = func(name string) ([]byte, error) {
		if strings.HasSuffix(name, "/fdinfo/3") {
			return nil, syscall.EIO
		}
		return oldRead(name)
	}
	t.Cleanup(func() { readProcFile = oldRead })
	_, err := collectProcTargets(context.Background(), proc, filepath.Dir(c.Root), os.Getuid(), nil)
	if !errors.Is(err, syscall.EIO) {
		t.Fatalf("fdinfo EIO must produce uncertainty, got %v", err)
	}
}

func TestOutsideSkipsAllClaudeNumberRoots(t *testing.T) {
	c, now := world(t)
	c.Mode, c.OutsideMode = ModeLog, ModeAct
	path := makeOutside(t, c, "claude-1001", now.Add(-10*24*time.Hour))
	h := outsideHooks(baseHooks(t, now), now)
	h.ProcRoot = emptyProcRoot(t)
	r := Run(context.Background(), c, h)
	if r.Err != nil {
		t.Fatal(r.Err)
	}
	if !exists(t, path) {
		t.Fatal("claude-1001 must be excluded like claude-1000")
	}
	for _, item := range r.Outside {
		if item.Path == path {
			t.Fatal("claude-1001 appeared as an outside candidate")
		}
	}
}

func TestOutsideModeDefaultsToLogIndependently(t *testing.T) {
	c, now := world(t)
	c.Mode, c.OutsideMode = ModeAct, ModeLog
	path := makeOutside(t, c, "old-agent", now.Add(-10*24*time.Hour))
	h := outsideHooks(baseHooks(t, now), now)
	h.ProcRoot = emptyProcRoot(t)
	r := Run(context.Background(), c, h)
	if r.Err != nil {
		t.Fatal(r.Err)
	}
	if !exists(t, path) {
		t.Fatal("outside_mode=log removed a record while session mode=act")
	}
	for _, item := range r.Outside {
		if item.Path == path && item.Reason != "удалил бы" {
			t.Fatalf("reason=%q", item.Reason)
		}
	}
}

func TestOutsideTicketLinkIsRecheckedBeforeDeletion(t *testing.T) {
	c, now := world(t)
	c.Mode = ModeLog
	c.OutsideMode = ModeAct
	path := makeOutside(t, c, "ticket-arrived", now.Add(-10*24*time.Hour))
	calls := 0
	h := outsideHooks(baseHooks(t, now), now)
	h.ProcRoot = emptyProcRoot(t)
	h.Tickets = func(context.Context) (map[string]bool, error) {
		calls++
		if calls < 3 {
			return map[string]bool{}, nil
		}
		return map[string]bool{"outside:ticket-arrived": true}, nil
	}
	r := Run(context.Background(), c, h)
	if r.Err != nil || !exists(t, path) || calls != 3 {
		t.Fatalf("late ticket reference did not protect entry: %+v", r)
	}
	if len(r.Outside) != 1 || r.Outside[0].Reason != "ссылка из открытого тикета" {
		t.Fatalf("late ticket reason: %+v", r.Outside)
	}
}

func TestOutsideActUnlinksSymlinkWithoutFollowingIt(t *testing.T) {
	c, now := world(t)
	c.OutsideMode = ModeAct
	old := now.Add(-10 * 24 * time.Hour)
	target := filepath.Join(t.TempDir(), "precious")
	if err := os.WriteFile(target, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(filepath.Dir(c.Root), "old-link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if err := unix.UtimesNanoAt(unix.AT_FDCWD, link, []unix.Timespec{unix.NsecToTimespec(old.UnixNano()), unix.NsecToTimespec(old.UnixNano())}, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		t.Fatal(err)
	}
	h := outsideHooks(baseHooks(t, now), now)
	h.ProcRoot = emptyProcRoot(t)
	r := Run(context.Background(), c, h)
	if r.Err != nil {
		t.Fatal(r.Err)
	}
	if exists(t, link) || !exists(t, target) {
		t.Fatalf("symlink cleanup followed target: report=%+v", r.Outside)
	}
}

func TestOutsideProcLinksProtectCwdAndOpenFDAndErrorsFailClosed(t *testing.T) {
	c, now := world(t)
	old := now.Add(-10 * 24 * time.Hour)
	cwdPath := makeOutside(t, c, "cwd-owner", old)
	fdPath := makeOutside(t, c, "fd-owner", old)
	proc := emptyProcRoot(t)
	for pid, target := range map[string]string{"101": cwdPath, "102": filepath.Join(fdPath, "data")} {
		base := addTestProc(t, proc, pid, os.Getuid())
		if err := os.Symlink(target, filepath.Join(base, "cwd")); err != nil {
			t.Fatal(err)
		}
		if pid == "102" {
			if err := os.Symlink(target, filepath.Join(base, "fd", "7")); err != nil {
				t.Fatal(err)
			}
			addTestFDInfo(t, base, "7", target)
		}
	}
	c.OutsideMode = ModeAct
	h := outsideHooks(baseHooks(t, now), now)
	h.ProcRoot = proc
	oldStat := openProcTarget
	fdTargetStats := 0
	openProcTarget = func(path string) (Inode, error) {
		if strings.Contains(path, "/fd/") {
			fdTargetStats++
			return Inode{}, syscall.EIO
		}
		return oldStat(path)
	}
	t.Cleanup(func() { openProcTarget = oldStat })
	r := Run(context.Background(), c, h)
	if r.Err != nil || !exists(t, cwdPath) || !exists(t, fdPath) {
		t.Fatalf("proc protections failed: %+v", r)
	}
	if fdTargetStats != 0 {
		t.Fatalf("collector statted fd targets %d times instead of using fdinfo", fdTargetStats)
	}

	failed := makeOutside(t, c, "proc-error", old)
	h.ProcRoot = filepath.Join(t.TempDir(), "missing-proc")
	r = Run(context.Background(), c, h)
	if r.Err != nil || !exists(t, failed) {
		t.Fatalf("proc read error did not fail closed: %+v", r)
	}
	for _, item := range r.Outside {
		if item.Path == failed && !strings.Contains(item.Reason, "ошибка чтения /proc") {
			t.Fatalf("proc error reason=%q", item.Reason)
		}
	}
}

func TestOutsideOwnUIDPermissionDeniedIsInvisible(t *testing.T) {
	c, now := world(t)
	actPath := makeOutside(t, c, "own-proc-eacces-act", now.Add(-10*24*time.Hour))
	proc := emptyProcRoot(t)
	base := addTestProc(t, proc, "777", os.Getuid())
	if err := os.Symlink(actPath, filepath.Join(base, "cwd")); err != nil {
		t.Fatal(err)
	}
	oldStat := openProcTarget
	openProcTarget = func(path string) (Inode, error) {
		if strings.HasSuffix(path, "/cwd") {
			return Inode{}, syscall.EACCES
		}
		return oldStat(path)
	}
	t.Cleanup(func() { openProcTarget = oldStat })
	h := outsideHooks(baseHooks(t, now), now)
	h.ProcRoot = proc
	c.OutsideMode = ModeAct
	r := Run(context.Background(), c, h)
	if r.Err != nil {
		t.Fatal(r.Err)
	}
	if exists(t, actPath) {
		t.Fatalf("EACCES should mean invisible, not uncertain: %+v", r.Outside)
	}
	logPath := makeOutside(t, c, "own-proc-eacces-log", now.Add(-10*24*time.Hour))
	c.OutsideMode = ModeLog
	r = Run(context.Background(), c, h)
	if r.Err != nil || !exists(t, logPath) {
		t.Fatalf("log run unexpectedly removed candidate: %+v", r)
	}
	if got := outsideReasonFor(r.Outside, logPath); got != "удалил бы" {
		t.Fatalf("EACCES log reason=%q, want удалил бы", got)
	}
}

func TestOutsideUnexpectedProcStatErrorIsUncertain(t *testing.T) {
	c, now := world(t)
	path := makeOutside(t, c, "proc-eio", now.Add(-10*24*time.Hour))
	proc := emptyProcRoot(t)
	base := addTestProc(t, proc, "778", os.Getuid())
	if err := os.Symlink(path, filepath.Join(base, "cwd")); err != nil {
		t.Fatal(err)
	}
	oldStat := openProcTarget
	openProcTarget = func(path string) (Inode, error) {
		if strings.HasSuffix(path, "/cwd") {
			return Inode{}, syscall.EIO
		}
		return oldStat(path)
	}
	t.Cleanup(func() { openProcTarget = oldStat })
	h := outsideHooks(baseHooks(t, now), now)
	h.ProcRoot = proc
	c.OutsideMode = ModeAct
	r := Run(context.Background(), c, h)
	if r.Err != nil || !exists(t, path) {
		t.Fatalf("EIO should fail closed: %+v", r)
	}
	if got := outsideReasonFor(r.Outside, path); !strings.Contains(got, "сомнение: ошибка чтения /proc") {
		t.Fatalf("EIO reason=%q", got)
	}
}

func TestOutsideStatusReadErrorIsUncertain(t *testing.T) {
	c, now := world(t)
	path := makeOutside(t, c, "status-error", now.Add(-10*24*time.Hour))
	proc := emptyProcRoot(t)
	base := addTestProc(t, proc, "779", os.Getuid())
	status := filepath.Join(base, "status")
	if err := os.Remove(status); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(base, status); err != nil {
		t.Fatal(err)
	}
	h := outsideHooks(baseHooks(t, now), now)
	h.ProcRoot = proc
	c.OutsideMode = ModeAct
	r := Run(context.Background(), c, h)
	if r.Err != nil || !exists(t, path) {
		t.Fatalf("status read error should fail closed: %+v", r)
	}
	if got := outsideReasonFor(r.Outside, path); !strings.Contains(got, "сомнение: ошибка чтения /proc") {
		t.Fatalf("status error reason=%q", got)
	}
}

func TestOutsideOwnUIDFDDirectoryEIOIsUncertain(t *testing.T) {
	c, now := world(t)
	path := makeOutside(t, c, "fd-dir-eio", now.Add(-10*24*time.Hour))
	proc := emptyProcRoot(t)
	base := addTestProc(t, proc, "7801", os.Getuid())
	oldReadDir := readProcDir
	readProcDir = func(path string) ([]os.DirEntry, error) {
		if path == filepath.Join(base, "fd") {
			return nil, syscall.EIO
		}
		return oldReadDir(path)
	}
	t.Cleanup(func() { readProcDir = oldReadDir })
	h := outsideHooks(baseHooks(t, now), now)
	h.ProcRoot = proc
	c.OutsideMode = ModeLog
	r := Run(context.Background(), c, h)
	if r.Err != nil {
		t.Fatal(r.Err)
	}
	if !exists(t, path) {
		t.Fatal("fd directory EIO did not preserve candidate")
	}
	if got := outsideReasonFor(r.Outside, path); !strings.Contains(got, "сомнение: ошибка чтения /proc") {
		t.Fatalf("fd directory EIO reason=%q", got)
	}
}

func outsideReasonFor(items []Candidate, path string) string {
	for _, item := range items {
		if item.Path == path {
			return item.Reason
		}
	}
	return "candidate absent"
}

func TestOutsideProcessChildCwdAndOpenFile(t *testing.T) {
	if os.Getenv("AGUARD_PRUNE_CHILD") == "1" {
		f, err := os.Open(os.Getenv("AGUARD_PRUNE_FILE"))
		if err != nil {
			os.Exit(2)
		}
		defer f.Close()
		fmt.Fprintln(os.Stdout, "ready")
		_, _ = bufio.NewReader(os.Stdin).ReadString('\n')
		os.Exit(0)
	}
	c, now := world(t)
	target := makeOutside(t, c, "child-live", now.Add(-10*24*time.Hour))
	cmd := exec.Command(os.Args[0], "-test.run=^TestOutsideProcessChildCwdAndOpenFile$")
	cmd.Dir = target
	cmd.Env = append(os.Environ(), "AGUARD_PRUNE_CHILD=1", "AGUARD_PRUNE_FILE="+filepath.Join(target, "data"))
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = stdin.Write([]byte("stop\n")); _ = stdin.Close(); _ = cmd.Wait() }()
	if line, err := bufio.NewReader(stdout).ReadString('\n'); err != nil || strings.TrimSpace(line) != "ready" {
		t.Fatalf("child not ready: %q %v", line, err)
	}
	fdTarget := filepath.Join(target, "data")
	// Feed synthetic proc links for the child. Tests never scan the host's live /proc.
	procRoot := emptyProcRoot(t)
	child := addTestProc(t, procRoot, "123", os.Getuid())
	if err := os.Symlink(target, filepath.Join(child, "cwd")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(fdTarget, filepath.Join(child, "fd", "3")); err != nil {
		t.Fatal(err)
	}
	addTestFDInfo(t, child, "3", fdTarget)
	targets, err := collectProcTargets(context.Background(), procRoot, filepath.Dir(c.Root), os.Getuid(), nil)
	if err != nil {
		t.Fatal(err)
	}
	tree, err := measureOutside(target, targets, nil, context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !tree.Busy {
		t.Fatal("child cwd/open fd did not protect outside record")
	}
}

const oldID = "12345678-1234-4234-8234-123456789abc"
const otherID = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"

func TestGlintProbesUsesAgePerChildDirectory(t *testing.T) {
	c, now := world(t)
	probeRoot := filepath.Join(filepath.Dir(c.Root), "glint-probes")
	fresh := filepath.Join(probeRoot, "fresh")
	oldA := filepath.Join(probeRoot, "old-a")
	oldB := filepath.Join(probeRoot, "old-b")
	for _, dir := range []string{fresh, oldA, oldB} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "data"), []byte("payload"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chtimes(filepath.Join(fresh, "data"), now.Add(9*24*time.Hour), now.Add(9*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{oldA, oldB} {
		if err := os.Chtimes(filepath.Join(dir, "data"), now.Add(-10*24*time.Hour), now.Add(-10*24*time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	future := now.Add(10 * 24 * time.Hour)
	c.Mode, c.OutsideMode, c.Window = ModeLog, ModeAct, windowAround(future)
	r := Run(context.Background(), c, baseHooks(t, future))
	if r.Err != nil {
		t.Fatal(r.Err)
	}
	if !exists(t, probeRoot) || !exists(t, fresh) || exists(t, oldA) || exists(t, oldB) {
		t.Fatalf("glint-probes should retain root and fresh child, and remove stale children: report=%+v", r.Outside)
	}
}

func TestGlintProbesNestedTicketProtectsOnlyLinkedChildAndRootFilesAge(t *testing.T) {
	c, now := world(t)
	probeRoot := filepath.Join(filepath.Dir(c.Root), "glint-probes")
	needed := filepath.Join(probeRoot, "needed")
	stale := filepath.Join(probeRoot, "stale")
	for _, dir := range []string{needed, stale} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "data"), []byte("payload"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(filepath.Join(dir, "data"), now.Add(-10*24*time.Hour), now.Add(-10*24*time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	rootFile := filepath.Join(probeRoot, "old-root-file")
	if err := os.WriteFile(rootFile, []byte("old"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(rootFile, now.Add(-10*24*time.Hour), now.Add(-10*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	future := now.Add(10 * 24 * time.Hour)
	c.Mode, c.OutsideMode, c.Window = ModeLog, ModeAct, windowAround(future)
	probeTickets(t, c, "claude-tmp/glint-probes/needed\n")
	h := baseHooks(t, future)
	h.Tickets = func(context.Context) (map[string]bool, error) {
		return openTicketIDs(context.Background(), c.Home, nil)
	}
	r := Run(context.Background(), c, h)
	if r.Err != nil {
		t.Fatal(r.Err)
	}
	if !exists(t, needed) || exists(t, stale) || exists(t, rootFile) || !exists(t, probeRoot) {
		t.Fatalf("nested reference/root file handling: outside=%+v", r.Outside)
	}
}

func TestScratchpadScanRemovesOldAndProtectsLiveCwd(t *testing.T) {
	c, now := world(t)
	for _, id := range []string{oldID, otherID} {
		if err := os.Chtimes(filepath.Join(c.Root, "-project", id, "scratch.txt"), now, now); err != nil {
			t.Fatal(err)
		}
	}
	sRoot := filepath.Join(c.Root, "s")
	deadID, liveID := "123456789012", "210987654321"
	for _, id := range []string{deadID, liveID, "notdigits", "12345"} {
		path := filepath.Join(sRoot, id)
		if err := os.MkdirAll(path, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(path, "scratch"), []byte("payload"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	ownScratchpads(t, c, deadSession, now, deadID, liveID)
	future := now.Add(10 * 24 * time.Hour)
	c.Mode, c.Window = ModeAct, windowAround(future)
	h := baseHooks(t, future)
	proc := addTestProc(t, h.ProcRoot, "4242", os.Getuid())
	task := filepath.Join(proc, "task", "4242")
	if err := os.MkdirAll(task, 0700); err != nil {
		t.Fatal(err)
	}
	for _, link := range []string{filepath.Join(proc, "cwd"), filepath.Join(task, "cwd")} {
		if err := os.Symlink(filepath.Join(sRoot, liveID), link); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(task, "status"), []byte("State:\tS (sleeping)\n"), 0600); err != nil {
		t.Fatal(err)
	}
	h.Live = func(context.Context) (map[string]bool, error) {
		return map[string]bool{oldID: true, otherID: true}, nil
	}
	c.Mode = ModeLog
	logged := Run(context.Background(), c, h)
	if logged.Err != nil {
		t.Fatal(logged.Err)
	}
	reasons := map[string]string{}
	for _, item := range logged.Items {
		reasons[item.ID] = item.Reason
	}
	if reasons["claude-1000/s/"+deadID] != "удалил бы" || reasons["claude-1000/s/"+liveID] != "открытый файл или cwd живого процесса" {
		t.Fatalf("log pass must see the live cwd at selection: %+v", logged.Items)
	}
	c.Mode = ModeAct
	r := Run(context.Background(), c, h)
	if r.Err != nil {
		t.Fatal(r.Err)
	}
	if exists(t, filepath.Join(sRoot, deadID)) || !exists(t, filepath.Join(sRoot, liveID)) {
		t.Fatalf("stale scratchpad should be removed and live cwd retained: %+v", r.Items)
	}
	for _, id := range []string{"notdigits", "12345"} {
		if !exists(t, filepath.Join(sRoot, id)) {
			t.Fatalf("malformed scratchpad directory %q was touched", id)
		}
	}
	for _, item := range r.Items {
		if name := filepath.Base(item.Path); name == "notdigits" || name == "12345" {
			t.Fatalf("malformed scratchpad directory %q is not a scratchpad and must stay out of the report: %+v", name, item)
		}
	}
	var sawDead, sawLive bool
	for _, item := range r.Items {
		if item.ID == "claude-1000/s/"+deadID {
			sawDead = item.Removed && item.Bytes > 0
		}
		if item.ID == "claude-1000/s/"+liveID {
			sawLive = item.Reason == "открытый файл или cwd живого процесса"
		}
	}
	if !sawDead || !sawLive {
		t.Fatalf("scratchpad report missing removal bytes or cwd protection: %+v", r.Items)
	}
}

func makeProbe(t *testing.T, dir string, mtime time.Time) {
	t.Helper()
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "data"), []byte("payload"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(filepath.Join(dir, "data"), mtime, mtime); err != nil {
		t.Fatal(err)
	}
}

func ticketHooks(t *testing.T, c Config, now time.Time) Hooks {
	h := baseHooks(t, now)
	h.Tickets = func(ctx context.Context) (map[string]bool, error) { return openTicketIDs(ctx, c.Home, nil) }
	return h
}

func TestScratchpadTicketReferenceProtectsExactDir(t *testing.T) {
	c, now := world(t)
	old := now.Add(-10 * 24 * time.Hour)
	sRoot := filepath.Join(c.Root, "s")
	linked, plain, prefixOfLonger := filepath.Join(sRoot, "123456789012"), filepath.Join(sRoot, "210987654321"), filepath.Join(sRoot, "111111111111")
	for _, dir := range []string{linked, plain, prefixOfLonger} {
		makeProbe(t, dir, old)
	}
	ownScratchpads(t, c, deadSession, old, "123456789012", "210987654321", "111111111111")
	probeTickets(t, c, "Писал в /home/u/.cache/claude-tmp/claude-1000/s/123456789012/scratchpad/out.txt\n"+
		"сессия claude-tmp/claude-1000/-project/"+oldID+"/x\nclaude-tmp/claude-1000/s/1111111111119\nclaude-tmp/claude-1000/s/\n")
	future := now.Add(10 * 24 * time.Hour)
	c.Mode, c.OutsideMode, c.Window = ModeAct, ModeLog, windowAround(future)
	r := Run(context.Background(), c, ticketHooks(t, c, future))
	if r.Err != nil {
		t.Fatal(r.Err)
	}
	if !exists(t, linked) || exists(t, plain) || exists(t, prefixOfLonger) {
		t.Fatalf("only the scratchpad named by the ticket stays: linked=%v plain=%v prefix=%v items=%+v", exists(t, linked), exists(t, plain), exists(t, prefixOfLonger), r.Items)
	}
	for _, item := range r.Items {
		if item.Path == linked && item.Reason != "ссылка из открытого тикета" {
			t.Fatalf("linked scratchpad reason=%q", item.Reason)
		}
	}
}

func TestGlintProbesParentReferenceDoesNotProtectChildren(t *testing.T) {
	c, now := world(t)
	old := now.Add(-10 * 24 * time.Hour)
	probeRoot := filepath.Join(filepath.Dir(c.Root), "glint-probes")
	stale, kept := filepath.Join(probeRoot, "stale"), filepath.Join(probeRoot, "keep-1")
	makeProbe(t, stale, old)
	makeProbe(t, kept, old)
	probeTickets(t, c, "весь каталог claude-tmp/glint-probes, ещё claude-tmp/glint-probes/ и claude-tmp/glint-*\n"+
		"а эти нужны: claude-tmp/glint-probes/keep-*\n")
	future := now.Add(10 * 24 * time.Hour)
	c.Mode, c.OutsideMode, c.Window = ModeLog, ModeAct, windowAround(future)
	r := Run(context.Background(), c, ticketHooks(t, c, future))
	if r.Err != nil {
		t.Fatal(r.Err)
	}
	if !exists(t, probeRoot) || exists(t, stale) || !exists(t, kept) {
		t.Fatalf("parent reference must not protect children, own-level wildcard must: root=%v stale=%v kept=%v outside=%+v", exists(t, probeRoot), exists(t, stale), exists(t, kept), r.Outside)
	}
}

func TestGlintProbesRootFileAgesByMtimeNotCtime(t *testing.T) {
	c, now := world(t)
	old := now.Add(-10 * 24 * time.Hour)
	probeRoot := filepath.Join(filepath.Dir(c.Root), "glint-probes")
	childDir := filepath.Join(probeRoot, "copied-dir")
	makeProbe(t, childDir, old)
	rootFile := filepath.Join(probeRoot, "copied-file.json")
	topFile := filepath.Join(filepath.Dir(c.Root), "copied-top-file")
	for _, file := range []string{rootFile, topFile} {
		if err := os.WriteFile(file, []byte("old"), 0600); err != nil {
			t.Fatal(err)
		}
		// Chtimes sets an old mtime and a current ctime, as cp -p or tar extraction does.
		if err := os.Chtimes(file, old, old); err != nil {
			t.Fatal(err)
		}
	}
	c.Mode, c.OutsideMode = ModeLog, ModeAct
	r := Run(context.Background(), c, baseHooks(t, now))
	if r.Err != nil {
		t.Fatal(r.Err)
	}
	if exists(t, rootFile) || !exists(t, childDir) || !exists(t, topFile) || !exists(t, probeRoot) {
		t.Fatalf("root file of glint-probes ages by mtime, other entries by ctime: rootFile=%v childDir=%v topFile=%v outside=%+v", exists(t, rootFile), exists(t, childDir), exists(t, topFile), r.Outside)
	}
}

// dryRunHooks builds the hooks of a read-only pass with the same reference snapshot as the
// daemon (cmd/aguard claudeTmpHooks): open tickets and fresh transcripts under c.Home and c.Projects.
func dryRunHooks(c Config, procRoot string, now time.Time) Hooks {
	return Hooks{
		Now:     nowFunc(now),
		SetIdle: func() (func() error, error) { return func() error { return nil }, nil },
		Live:    func(context.Context) (map[string]bool, error) { return map[string]bool{}, nil },
		References: func(ctx context.Context, since time.Time, pause func(context.Context) error) (*References, error) {
			return NewReferencesState(ctx, c.Home, c.Projects, "", since, pause)
		},
		ProcRoot: procRoot,
	}
}

type dryRunCount struct {
	entries int
	bytes   int64
}

// dryRunTotals counts what a log pass would remove in glint-probes and claude-1000/s.
func dryRunTotals(r Report) (glint, scratch dryRunCount) {
	for _, item := range r.Outside {
		if strings.HasPrefix(item.ID, "glint-probes/") && item.Reason == "удалил бы" {
			glint.entries++
			glint.bytes += item.Bytes
		}
	}
	for _, item := range r.Items {
		if strings.HasPrefix(item.ID, "claude-1000/s/") && item.Reason == "удалил бы" {
			scratch.entries++
			scratch.bytes += item.Bytes
		}
	}
	return glint, scratch
}

func ticketRefs(t *testing.T, body string) map[string]bool {
	t.Helper()
	path := filepath.Join(t.TempDir(), "ticket.md")
	if err := os.WriteFile(path, []byte("Статус: открыт\n"+body+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	ids := map[string]bool{}
	if err := collectTicketFile(path, ids); err != nil {
		t.Fatal(err)
	}
	return ids
}

func TestTicketReferenceReadsWholePathComponent(t *testing.T) {
	for _, tc := range []struct {
		body          string
		protects, not []string
	}{
		{"claude-tmp/glint-probes/needed+data", []string{"glint-probes/needed+data"}, []string{"glint-probes/needed"}},
		{"claude-tmp/glint-probes/a-b-c/out", []string{"glint-probes/a-b-c"}, []string{"glint-probes/a-b", "glint-probes/a"}},
		{"claude-tmp/glint-probes/v1.2.json", []string{"glint-probes/v1.2.json"}, []string{"glint-probes/v1", "glint-probes/v1.2"}},
		{"claude-tmp/glint-probes/snake_case_1", []string{"glint-probes/snake_case_1"}, []string{"glint-probes/snake"}},
		{"claude-tmp/glint-probes/k=v", []string{"glint-probes/k=v"}, []string{"glint-probes/k"}},
		{"claude-tmp/glint-probes/Проба-ёж", []string{"glint-probes/проба-ёж"}, []string{"glint-probes/проба"}},
		{"«claude-tmp/glint-probes/ёлка»", []string{"glint-probes/ёлка"}, nil},
		{`"claude-tmp/glint-probes/my probe"`, []string{"glint-probes/my probe"}, []string{"glint-probes/my probe\""}},
		{"`~/.cache/claude-tmp/glint-probes/my probe/out.json` и дальше", []string{"glint-probes/my probe"}, nil},
		{"см. claude-tmp/glint-probes/end.", []string{"glint-probes/end", "glint-probes/end."}, nil},
		{"(claude-tmp/glint-probes/paren)", []string{"glint-probes/paren"}, nil},
		{"**claude-tmp/glint-probes/run**", []string{"glint-probes/run", "glint-probes/run*", "glint-probes/run**", "glint-probes/run-1"}, []string{"glint-probes/other"}},
		{"claude-tmp/glint-probes/literal*", []string{"glint-probes/literal*", "glint-probes/literal-1"}, []string{"glint-probes/other", "literal*"}},
		{"claude-tmp/glint-probes/*", []string{"glint-probes/*", "glint-probes/run-1", "glint-probes/other"}, []string{"rev", "claude-1000/s/123456789012"}},
		{"claude-tmp/glint-probes/run-*", []string{"glint-probes/run-1"}, []string{"glint-probes/other"}},
		{"claude-tmp/glint-probes/needed", []string{"glint-probes/needed"}, []string{"glint-probes/needed2"}},
		{"приёмка: glint-probes/tscpar/accept.sh", []string{"glint-probes/tscpar"}, []string{"glint-probes/tscpa", "glint-probes/tscpar2"}},
		{"xglint-probes/tscpar", nil, []string{"glint-probes/tscpar"}},
		{"(glint-probes/paren) [glint-probes/sq] {glint-probes/cur}", []string{"glint-probes/paren", "glint-probes/sq", "glint-probes/cur"}, nil},
		{"`glint-probes/my probe/out.json`", []string{"glint-probes/my probe"}, nil},
		{"см. /tmp/claude-1000/s/123456789012/x", []string{"claude-1000/s/123456789012"}, []string{"claude-1000/s/12345678901"}},
		{"glint-probes/* целиком", []string{"glint-probes/any"}, nil},
		{"claude-tmp/claude-1000/s/123456789012abc", []string{"claude-1000/s/123456789012abc"}, []string{"claude-1000/s/123456789012"}},
		{"claude-tmp/claude-1000/s/1234567890123", nil, []string{"claude-1000/s/123456789012"}},
		{"claude-tmp/claude-1000/s/123456789012/x", []string{"claude-1000/s/123456789012"}, []string{"claude-1000/s/12345678901"}},
	} {
		refs := ticketRefs(t, tc.body)
		for _, id := range tc.protects {
			if !outsideTicketLinked(id, refs) {
				t.Errorf("%q must protect %q; refs=%v", tc.body, id, refs)
			}
		}
		for _, id := range tc.not {
			if outsideTicketLinked(id, refs) {
				t.Errorf("%q must not protect %q; refs=%v", tc.body, id, refs)
			}
		}
	}
}

func TestTicketReferenceExactComponentThroughRun(t *testing.T) {
	c, now := world(t)
	old := now.Add(-10 * 24 * time.Hour)
	probeRoot := filepath.Join(filepath.Dir(c.Root), "glint-probes")
	plusName, needed, needed2 := filepath.Join(probeRoot, "needed+data"), filepath.Join(probeRoot, "needed"), filepath.Join(probeRoot, "needed2")
	scratch := filepath.Join(c.Root, "s", "123456789012")
	for _, dir := range []string{plusName, needed, needed2, scratch} {
		makeProbe(t, dir, old)
	}
	ownScratchpads(t, c, deadSession, old, "123456789012")
	probeTickets(t, c, "claude-tmp/glint-probes/needed+data claude-tmp/glint-probes/needed\nclaude-tmp/claude-1000/s/123456789012abc\n")
	future := now.Add(10 * 24 * time.Hour)
	c.Mode, c.OutsideMode, c.Window = ModeAct, ModeAct, windowAround(future)
	r := Run(context.Background(), c, ticketHooks(t, c, future))
	if r.Err != nil {
		t.Fatal(r.Err)
	}
	if !exists(t, plusName) || !exists(t, needed) || exists(t, needed2) || exists(t, scratch) {
		t.Fatalf("whole-component references: needed+data=%v needed=%v needed2=%v s=%v outside=%+v items=%+v",
			exists(t, plusName), exists(t, needed), exists(t, needed2), exists(t, scratch), r.Outside, r.Items)
	}
}

func writeTranscript(t *testing.T, c Config, id, body string, mtime time.Time) {
	t.Helper()
	path := filepath.Join(c.Projects, "-project", id+".jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, mtime, mtime); err != nil {
		t.Fatal(err)
	}
}

const deadSession = "44444444-4444-4444-8444-444444444444"

func scratchpadAttachment(n string) string {
	return `{"type":"attachment","attachment":{"scratchpadDirectory":"/home/u/.cache/claude-tmp/claude-1000/s/` + n + `/scratchpad"}}` + "\n"
}

// ownScratchpads writes the main transcript of session that records each scratchpad as its scratchpadDirectory.
func ownScratchpads(t *testing.T, c Config, session string, mtime time.Time, scratchpads ...string) {
	t.Helper()
	var body strings.Builder
	for _, n := range scratchpads {
		body.WriteString(scratchpadAttachment(n))
	}
	writeTranscript(t, c, session, body.String(), mtime)
}

func writeSubagentTranscript(t *testing.T, c Config, parent, body string, mtime time.Time) {
	t.Helper()
	path := filepath.Join(c.Projects, "-project", parent, "subagents", "agent-a1b2c3.jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, mtime, mtime); err != nil {
		t.Fatal(err)
	}
}

// TestScratchpadGoesOnlyWithKnownDeadOwner: an old claude-1000/s/<N> goes only when a main or subagent transcript
// names it as scratchpadDirectory and none of those sessions is live; with no such transcript it stays and is counted.
func TestScratchpadGoesOnlyWithKnownDeadOwner(t *testing.T) {
	c, now := world(t)
	old := now.Add(-10 * 24 * time.Hour)
	future := now.Add(10 * 24 * time.Hour)
	sRoot := filepath.Join(c.Root, "s")
	const (
		fresh, liveOwned, deadOwned, nobody = "123456789012", "333333333333", "444444444444", "210987654321"
		subFresh, subLive, subDead          = "555555555555", "666666666666", "777777777777"
		unknownSession                      = "888888888888"
	)
	for _, n := range []string{fresh, liveOwned, deadOwned, nobody, subFresh, subLive, subDead, unknownSession} {
		makeProbe(t, filepath.Join(sRoot, n), old)
	}
	freshID, liveID := "11111111-1111-4111-8111-111111111111", "22222222-2222-4222-8222-222222222222"
	liveParent, liveParent2, deadParent := "55555555-5555-4555-8555-555555555555", "66666666-6666-4666-8666-666666666666", "77777777-7777-4777-8777-777777777777"
	writeTranscript(t, c, freshID, `{"message":"tmp: claude-tmp/claude-1000/s/`+fresh+`/scratchpad/out.txt"}`+"\n", future.Add(-time.Hour))
	ownScratchpads(t, c, liveID, old, liveOwned)
	ownScratchpads(t, c, deadSession, old, deadOwned)
	writeSubagentTranscript(t, c, liveParent, scratchpadAttachment(subFresh), future.Add(-time.Hour))
	writeSubagentTranscript(t, c, liveParent2, scratchpadAttachment(subLive), old)
	writeSubagentTranscript(t, c, deadParent, scratchpadAttachment(subDead), old)
	writeTranscript(t, c, "notes", scratchpadAttachment(unknownSession), old)
	c.Mode, c.OutsideMode, c.Window = ModeAct, ModeLog, windowAround(future)
	h := dryRunHooks(c, emptyProcRoot(t), future)
	h.Live = func(context.Context) (map[string]bool, error) {
		return map[string]bool{liveID: true, liveParent: true, liveParent2: true, oldID: true, otherID: true}, nil
	}
	r := Run(context.Background(), c, h)
	if r.Err != nil {
		t.Fatal(r.Err)
	}
	reasons := map[string]string{}
	for _, item := range r.Items {
		reasons[filepath.Base(item.Path)] = item.Reason
	}
	for n, want := range map[string]string{
		fresh: "упоминание в свежем транскрипте", liveOwned: "scratchpad живой сессии", nobody: ReasonScratchpadNoOwner,
		subFresh: "упоминание в свежем транскрипте", subLive: "scratchpad живой сессии",
		unknownSession: "сомнение: транскрипт-хозяин без id сессии",
	} {
		if !exists(t, filepath.Join(sRoot, n)) || reasons[n] != want {
			t.Errorf("s/%s must stay with reason %q, got %q (exists=%v)", n, want, reasons[n], exists(t, filepath.Join(sRoot, n)))
		}
	}
	for _, n := range []string{deadOwned, subDead} {
		if exists(t, filepath.Join(sRoot, n)) || reasons[n] != "удалил" {
			t.Errorf("s/%s of a dead session named by its transcript must go: reason=%q", n, reasons[n])
		}
	}
	if count, bytes := r.OwnerlessScratchpads(); count != 2 || bytes != 14 {
		t.Errorf("ownerless scratchpads (%s and %s) count=%d bytes=%d, want 2 and 14", fresh, nobody, count, bytes)
	}
}

func TestFreshScratchpadMentionExpiresAtTwiceAge(t *testing.T) {
	c, now := world(t)
	const before, exact = "123456789012", "210987654321"
	age := c.Age.D()
	future := now.Add(20 * 24 * time.Hour)
	for name, delta := range map[string]time.Duration{before: 2*age - time.Second, exact: 2 * age} {
		path := filepath.Join(c.Root, "s", name)
		makeProbe(t, path, future.Add(-delta))
		if err := os.Chtimes(path, future.Add(-delta), future.Add(-delta)); err != nil {
			t.Fatal(err)
		}
	}
	ownScratchpads(t, c, deadSession, now.Add(-2*age), before, exact)
	mentionSession := "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	writeTranscript(t, c, mentionSession, "inspection mentions s/"+before+" and s/"+exact+"\n", future.Add(-time.Hour))
	c.Mode, c.OutsideMode, c.Window = ModeAct, ModeAct, windowAround(future)
	r := Run(context.Background(), c, dryRunHooks(c, emptyProcRoot(t), future))
	if r.Err != nil {
		t.Fatal(r.Err)
	}
	if !exists(t, filepath.Join(c.Root, "s", before)) || exists(t, filepath.Join(c.Root, "s", exact)) {
		t.Fatalf("fresh mention boundary: before=%v exact=%v items=%+v", exists(t, filepath.Join(c.Root, "s", before)), exists(t, filepath.Join(c.Root, "s", exact)), r.Items)
	}
}

func TestOutsideFileChangedBetweenWalkAndRemovalStays(t *testing.T) {
	c, now := world(t)
	c.Mode, c.OutsideMode = ModeAct, ModeAct
	path := makeOutside(t, c, "changed-during-prune", now.Add(-10*24*time.Hour))
	file := filepath.Join(path, "payload")
	if err := os.WriteFile(file, []byte("old"), 0600); err != nil {
		t.Fatal(err)
	}
	future := now.Add(20 * 24 * time.Hour)
	old := future.Add(-10 * 24 * time.Hour)
	if err := os.Chtimes(file, old, old); err != nil {
		t.Fatal(err)
	}
	initial, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	initialChanged := statChangeTime(initial)
	if initial.ModTime().After(initialChanged) {
		initialChanged = initial.ModTime()
	}
	if future.Sub(initialChanged) <= c.Age.D() {
		t.Fatalf("fixture is not old: age=%v", future.Sub(initialChanged))
	}
	changed := future.Add(time.Hour)
	if err := os.Chtimes(file, changed, changed); err != nil {
		t.Fatal(err)
	}
	h := baseHooks(t, future)
	p := newScanPass(context.Background(), c, h, future)
	p.yield = p.guardedYield
	p.index = newTranscriptIndex()
	slot := outsideSlot{parent: filepath.Dir(path), name: filepath.Base(path), id: "changed-during-prune", mode: ModeAct}
	protected := ""
	item := Candidate{Path: path, ID: slot.id}
	err = p.beforeRemoveOutside(&item, slot, &openedDirs{}, &protected)
	if !errors.Is(err, ErrCandidateProtected) || protected != "свежее порога" || !exists(t, path) {
		t.Fatalf("fresh child was not caught by removal recheck: err=%v protected=%q exists=%v item=%+v", err, protected, exists(t, path), item)
	}
}

func TestOutsideReadOnlyAndClosedTreeIsRemoved(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	for _, tc := range []struct {
		name    string
		inner   os.FileMode
		removed bool
	}{{"read-only", 0o555, true}, {"closed", 0, true}, {"names-only", 0o400, true}, {"no-list", 0o300, true}} {
		t.Run(tc.name, func(t *testing.T) {
			c, now := world(t)
			root := filepath.Join(filepath.Dir(c.Root), "tree-"+tc.name)
			outer := filepath.Join(root, "outer")
			inner := filepath.Join(outer, "inner")
			if err := os.MkdirAll(inner, 0o700); err != nil {
				t.Fatal(err)
			}
			for _, file := range []string{filepath.Join(outer, "a"), filepath.Join(inner, "b")} {
				if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			for _, dir := range []struct {
				path string
				mode os.FileMode
			}{{inner, tc.inner}, {outer, 0o555}} {
				if err := os.Chmod(dir.path, dir.mode); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() {
					if exists(t, root) {
						_ = os.Chmod(outer, 0o700)
						_ = os.Chmod(inner, 0o700)
					}
				})
			}
			future := now.Add(20 * 24 * time.Hour)
			c.Mode, c.OutsideMode, c.Window = ModeAct, ModeAct, windowAround(future)
			r := Run(context.Background(), c, baseHooks(t, future))
			if r.Err != nil {
				t.Fatal(r.Err)
			}
			if exists(t, root) == tc.removed {
				t.Fatalf("exists=%v, want removed=%v: %+v", exists(t, root), tc.removed, r.Outside)
			}
			if tc.removed {
				return
			}
			info, err := os.Stat(outer)
			if err != nil {
				t.Fatal(err)
			}
			if !exists(t, filepath.Join(outer, "a")) || info.Mode().Perm() != 0o555 {
				t.Fatalf("tree with an unreadable directory was touched: mode=%#o", info.Mode().Perm())
			}
		})
	}
}

func TestOldScratchpadProtections(t *testing.T) {
	const n, liveSession = "314159265358", "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	tests := []struct {
		name                                                     string
		liveMention, unreadable, ownerLive, unknownOwner, ticket bool
		reason                                                   string
	}{
		{name: "control removable"},
		{name: "live foreign session mentions path", liveMention: true, reason: "упоминание в транскрипте живой сессии"},
		{name: "live transcript unreadable", unreadable: true, reason: "сомнение: прямая проверка транскриптов живых сессий"},
		{name: "owner live", ownerLive: true, reason: "scratchpad живой сессии"},
		{name: "unknown owner", unknownOwner: true, reason: ReasonScratchpadNoOwner},
		{name: "open ticket link", ticket: true, reason: "ссылка из открытого тикета"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c, now := world(t)
			future := now.Add(20 * 24 * time.Hour)
			path := filepath.Join(c.Root, "s", n)
			makeProbe(t, path, future.Add(-2*c.Age.D()-time.Hour))
			if !tc.unknownOwner {
				ownScratchpads(t, c, deadSession, now.Add(-20*24*time.Hour), n)
			}
			livePath := filepath.Join(c.Projects, "-project", liveSession+".jsonl")
			body := "unrelated transcript\n"
			if tc.liveMention {
				body = "inspection mentions s/" + n + "\n" // only a mention: the session does not own the directory
			}
			writeTranscript(t, c, liveSession, body, now)
			if tc.unreadable {
				t.Cleanup(func() { openLiveTranscript = os.Open })
				openLiveTranscript = func(name string) (*os.File, error) {
					if name == livePath {
						return nil, fs.ErrPermission
					}
					return os.Open(name)
				}
			}
			c.Mode, c.OutsideMode, c.Window = ModeAct, ModeAct, windowAround(future)
			h := baseHooks(t, future)
			h.Live = func(context.Context) (map[string]bool, error) {
				live := map[string]bool{liveSession: true}
				if tc.ownerLive {
					live[deadSession] = true
				}
				return live, nil
			}
			if tc.ticket {
				h.Tickets = func(context.Context) (map[string]bool, error) {
					return map[string]bool{"outside:claude-1000/s/" + n: true}, nil
				}
			}
			r := Run(context.Background(), c, h)
			if r.Err != nil {
				t.Fatal(r.Err)
			}
			if exists(t, path) != (tc.reason != "") {
				t.Fatalf("path existence=%v, want reason %q: %+v", exists(t, path), tc.reason, r.Items)
			}
			reason := "no item"
			for _, item := range r.Items {
				if item.Path == path {
					reason = item.Reason
				}
			}
			if tc.reason != "" && !strings.HasPrefix(reason, tc.reason) {
				t.Fatalf("reason %q, want %q", reason, tc.reason)
			}
		})
	}
}

// TestFreshScratchpadWithoutOwnerIsCounted: the ownerless count covers entries kept for any reason, fresh ones too.
func TestFreshScratchpadWithoutOwnerIsCounted(t *testing.T) {
	c, now := world(t)
	makeProbe(t, filepath.Join(c.Root, "s", "123456789012"), now)
	c.Mode, c.OutsideMode = ModeLog, ModeLog
	r := Run(context.Background(), c, baseHooks(t, now))
	if r.Err != nil {
		t.Fatal(r.Err)
	}
	if count, bytes := r.OwnerlessScratchpads(); count != 1 || bytes != 7 {
		t.Fatalf("fresh ownerless scratchpad count=%d bytes=%d, want 1 and 7: %+v", count, bytes, r.Items)
	}
}

// TestScratchpadOfLiveSessionSurvivesStaleIndex: the two cases of review 5. An old s/<N> has a dead owner in the
// index, and a live session names it too, but the saved index does not show that: its transcript was rewritten
// with the same length and mtime, or its index entry was emptied. The direct read of live transcripts keeps it.
func TestScratchpadOfLiveSessionSurvivesStaleIndex(t *testing.T) {
	const n, liveSession = "123456789012", "99999999-9999-4999-8999-999999999999"
	for _, tc := range []struct {
		name  string
		live  string // transcript of the live session before the index is built
		after func(t *testing.T, c Config, state string, old time.Time)
	}{
		{"same length and mtime rewrite", strings.Repeat("x", len(scratchpadAttachment(n))-1) + "\n", func(t *testing.T, c Config, _ string, old time.Time) {
			writeTranscript(t, c, liveSession, scratchpadAttachment(n), old)
		}},
		{"emptied index entry", scratchpadAttachment(n), func(t *testing.T, _ Config, state string, _ time.Time) {
			tamperIndex(t, state, false, func(files map[string]map[string]any) {
				for _, entry := range files {
					if entry["session"] == liveSession {
						entry["scratchpads"], entry["mentions"] = map[string]any{}, map[string]any{}
					}
				}
			})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, now := world(t)
			old := now.Add(-10 * 24 * time.Hour)
			future := now.Add(10 * 24 * time.Hour)
			scratch := filepath.Join(c.Root, "s", n)
			makeProbe(t, scratch, old)
			ownScratchpads(t, c, deadSession, old, n)
			writeTranscript(t, c, liveSession, tc.live, old)
			state := filepath.Join(t.TempDir(), "transcripts.json")
			if _, err := NewReferencesState(t.Context(), c.Home, c.Projects, state, future.Add(-7*24*time.Hour), nil); err != nil {
				t.Fatal(err)
			}
			tc.after(t, c, state, old)
			c.Mode, c.OutsideMode, c.Window = ModeAct, ModeLog, windowAround(future)
			h := dryRunHooks(c, emptyProcRoot(t), future)
			h.References = func(ctx context.Context, since time.Time, pause func(context.Context) error) (*References, error) {
				return NewReferencesState(ctx, c.Home, c.Projects, state, since, pause)
			}
			h.Live = func(context.Context) (map[string]bool, error) {
				return map[string]bool{liveSession: true, oldID: true, otherID: true}, nil
			}
			r := Run(context.Background(), c, h)
			if r.Err != nil {
				t.Fatal(r.Err)
			}
			if !exists(t, scratch) {
				t.Fatalf("scratchpad named by a live session was removed: %+v", r.Items)
			}
		})
	}
}

// TestScratchpadNamedOnlyInOldLiveTranscriptStays: only the direct read sees an old transcript of a live session that
// names the scratchpad without owning it.
func TestScratchpadNamedOnlyInOldLiveTranscriptStays(t *testing.T) {
	const n, liveSession = "123456789012", "99999999-9999-4999-8999-999999999999"
	c, now := world(t)
	old := now.Add(-10 * 24 * time.Hour)
	future := now.Add(10 * 24 * time.Hour)
	scratch, other := filepath.Join(c.Root, "s", n), filepath.Join(c.Root, "s", "210987654321")
	makeProbe(t, scratch, old)
	makeProbe(t, other, old)
	ownScratchpads(t, c, deadSession, old, n, "210987654321")
	writeTranscript(t, c, liveSession, `{"message":"cat /home/u/.cache/claude-tmp/claude-1000/s/`+n+`/scratchpad/out.txt and claude-tmp/claude-1000/s/2109876543210"}`+"\n", old)
	c.Mode, c.OutsideMode, c.Window = ModeLog, ModeLog, windowAround(future)
	h := dryRunHooks(c, emptyProcRoot(t), future)
	h.Live = func(context.Context) (map[string]bool, error) {
		return map[string]bool{liveSession: true, oldID: true, otherID: true}, nil
	}
	logged := Run(context.Background(), c, h)
	if logged.Err != nil {
		t.Fatal(logged.Err)
	}
	for _, item := range logged.Items {
		if filepath.Base(item.Path) == n && item.Reason != "упоминание в транскрипте живой сессии" {
			t.Fatalf("log pass must read live transcripts directly too: reason=%q", item.Reason)
		}
	}
	c.Mode = ModeAct
	r := Run(context.Background(), c, h)
	if r.Err != nil {
		t.Fatal(r.Err)
	}
	reasons := map[string]string{}
	for _, item := range r.Items {
		reasons[filepath.Base(item.Path)] = item.Reason
	}
	if !exists(t, scratch) || reasons[n] != "упоминание в транскрипте живой сессии" {
		t.Fatalf("scratchpad named in an old live transcript: exists=%v reason=%q", exists(t, scratch), reasons[n])
	}
	if exists(t, other) {
		t.Fatalf("a longer number must not keep s/210987654321: %+v", r.Items)
	}
}

// TestScratchpadMentionRule: the one rule of the index and of the direct check (decision of the master, return 7):
// s/<N> with a component boundary left of "s" and the end of <N> right of it, any prefix or none.
func TestScratchpadMentionRule(t *testing.T) {
	const n = "123456789012"
	for _, tc := range []struct {
		text string
		want []string
	}{
		{"cat /tmp/claude-tmp/claude-1000/s/" + n + "/output\n", []string{n}},
		{"claude-tmp/claude-1000/s/" + n + "\n", []string{n}},
		{"see claude-1000/s/" + n + "/output\n", []string{n}},
		{"s/" + n + "/output\n", []string{n}},
		{"ls s/" + n + ".\n", []string{n}},
		{`{"m":"s/` + n + `"}` + "\n", []string{n}},
		{"(s/" + n + ")\n", []string{n}},
		{"`s/" + n + "`\n", []string{n}},
		{"путь:s/" + n + "\n", []string{n}},
		{`{"m":"one\ns/` + n + `/x"}` + "\n", []string{n}},
		{`{"m":"\tclaude-1000/s/` + n + `"}` + "\n", []string{n}},
		{`{"m":"\u0022s/` + n + `"}` + "\n", []string{n}},
		{"xs/" + n + "/output\n", nil},
		{"tests/" + n + "\n", nil},
		{"_s/" + n + "\n", nil},
		{"-s/" + n + "\n", nil},
		{".s/" + n + "\n", nil},
		{"яs/" + n + "\n", nil},
		{"9s/" + n + "\n", nil},
		{`{"m":"\\ns/` + n + `"}` + "\n", nil},
		{"s/" + n + "3\n", nil},
		{"s/" + n + "x\n", nil},
		{"s/12345678901\n", nil},
		{"s/" + n, nil},
		{"s/111111111111 s/222222222222/a\n", []string{"111111111111", "222222222222"}},
	} {
		var got []string
		eachScratchpadMention([]byte(tc.text), func(name []byte) bool {
			got = append(got, string(name))
			return true
		})
		if strings.Join(got, ",") != strings.Join(tc.want, ",") {
			t.Errorf("%q: got %v, want %v", tc.text, got, tc.want)
		}
	}
}

// TestFreshTranscriptShortScratchpadPathKeepsScratchpad: a fresh transcript naming s/<N> in any short form keeps
// the old scratchpad of a known dead owner in act; "xs/<N>" and a longer number do not.
func TestFreshTranscriptShortScratchpadPathKeepsScratchpad(t *testing.T) {
	const n, writer = "123456789012", "55555555-5555-4555-8555-555555555555"
	for _, tc := range []struct {
		line string
		keep bool
	}{
		{`{"message":"cat claude-1000/s/` + n + `/output"}`, true},
		{`{"message":"cat s/` + n + `/output"}`, true},
		{`{"message":"one\ns/` + n + `/output"}`, true},
		{`{"message":"cat xs/` + n + `/output"}`, false},
		{`{"message":"cat s/` + n + `3/output"}`, false},
	} {
		c, now := world(t)
		old := now.Add(-10 * 24 * time.Hour)
		future := now.Add(10 * 24 * time.Hour)
		scratch := filepath.Join(c.Root, "s", n)
		makeProbe(t, scratch, old)
		ownScratchpads(t, c, deadSession, old, n)
		writeTranscript(t, c, writer, tc.line+"\n", future.Add(-time.Hour))
		c.Mode, c.OutsideMode, c.Window = ModeAct, ModeLog, windowAround(future)
		h := dryRunHooks(c, emptyProcRoot(t), future)
		h.Live = func(context.Context) (map[string]bool, error) {
			return map[string]bool{oldID: true, otherID: true}, nil
		}
		r := Run(context.Background(), c, h)
		if r.Err != nil {
			t.Fatal(r.Err)
		}
		reason := ""
		for _, item := range r.Items {
			if filepath.Base(item.Path) == n {
				reason = item.Reason
			}
		}
		if tc.keep && (!exists(t, scratch) || reason != "упоминание в свежем транскрипте") {
			t.Fatalf("%s: scratchpad named in a fresh transcript: exists=%v reason=%q", tc.line, exists(t, scratch), reason)
		}
		if !tc.keep && exists(t, scratch) {
			t.Fatalf("%s: must not keep s/%s: reason=%q", tc.line, n, reason)
		}
	}
}

// TestLiveTranscriptShortScratchpadPathKeepsScratchpad: the direct check reads s/<N> without a leading "/" in the
// transcript of a live session too. The transcript is older than the age window, so the index does not count
// its mention and only the direct check can keep the entry.
func TestLiveTranscriptShortScratchpadPathKeepsScratchpad(t *testing.T) {
	const n, liveSession = "123456789012", "99999999-9999-4999-8999-999999999999"
	for _, tc := range []struct {
		line string
		keep bool
	}{
		{`{"message":"s/` + n + `/output"}`, true},
		{`{"message":"see claude-1000/s/` + n + `"}`, true},
		{`{"message":"xs/` + n + `/output"}`, false},
		{`{"message":"s/` + n + `3"}`, false},
	} {
		c, now := world(t)
		old := now.Add(-10 * 24 * time.Hour)
		future := now.Add(10 * 24 * time.Hour)
		scratch := filepath.Join(c.Root, "s", n)
		makeProbe(t, scratch, old)
		ownScratchpads(t, c, deadSession, old, n)
		writeTranscript(t, c, liveSession, tc.line+"\n", old)
		c.Mode, c.OutsideMode, c.Window = ModeAct, ModeLog, windowAround(future)
		h := dryRunHooks(c, emptyProcRoot(t), future)
		h.Live = func(context.Context) (map[string]bool, error) {
			return map[string]bool{liveSession: true, oldID: true, otherID: true}, nil
		}
		r := Run(context.Background(), c, h)
		if r.Err != nil {
			t.Fatal(r.Err)
		}
		reason := ""
		for _, item := range r.Items {
			if filepath.Base(item.Path) == n {
				reason = item.Reason
			}
		}
		if tc.keep && (!exists(t, scratch) || reason != "упоминание в транскрипте живой сессии") {
			t.Fatalf("%s: scratchpad named in a live transcript: exists=%v reason=%q", tc.line, exists(t, scratch), reason)
		}
		if !tc.keep && exists(t, scratch) {
			t.Fatalf("%s: must not keep s/%s: reason=%q", tc.line, n, reason)
		}
	}
}

// TestScratchpadOwnerTurnsLiveBeforeRemoval: liveness is asked again right before an s/<N> goes.
func TestScratchpadOwnerTurnsLiveBeforeRemoval(t *testing.T) {
	c, now := world(t)
	old := now.Add(-10 * 24 * time.Hour)
	future := now.Add(10 * 24 * time.Hour)
	scratch := filepath.Join(c.Root, "s", "444444444444")
	makeProbe(t, scratch, old)
	ownScratchpads(t, c, deadSession, old, "444444444444")
	c.Mode, c.OutsideMode, c.Window = ModeAct, ModeLog, windowAround(future)
	h := dryRunHooks(c, emptyProcRoot(t), future)
	calls := 0
	h.Live = func(context.Context) (map[string]bool, error) {
		calls++
		return map[string]bool{deadSession: calls > 1, oldID: true, otherID: true}, nil
	}
	r := Run(context.Background(), c, h)
	if r.Err != nil {
		t.Fatal(r.Err)
	}
	if !exists(t, scratch) {
		t.Fatalf("scratchpad of a session that became live was removed: %+v", r.Items)
	}
}

func TestScratchpadCandidateReportsLiveAfterPressureWait(t *testing.T) {
	c, now := world(t)
	future := now.Add(10 * 24 * time.Hour)
	scratch := filepath.Join(c.Root, "s", "555555555555")
	makeProbe(t, scratch, now.Add(-10*24*time.Hour))
	ownScratchpads(t, c, deadSession, now.Add(-10*24*time.Hour), "555555555555")
	if err := os.RemoveAll(filepath.Join(c.Root, "-project")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(c.Root, "-project"), 0o700); err != nil {
		t.Fatal(err)
	}
	c.Mode, c.OutsideMode, c.Window = ModeAct, ModeLog, windowAround(future)
	c.Remove.BatchFiles, c.Remove.DirtyBytes, c.Remove.PSIFullAvg10 = 1, 1, 1
	c.Remove.WaitMax, c.Remove.PollInterval = time.Second, time.Second
	clock := time.Unix(0, 0)
	dirty, psi := int64(2), 2.0
	c.Remove.Now = func() time.Time { return clock }
	c.Remove.ReadMemInfo = func() (int64, error) { return dirty, nil }
	c.Remove.ReadPSI = func() (float64, error) { return psi, nil }
	c.Remove.Sleep = func(_ context.Context, d time.Duration) error { clock = clock.Add(d); dirty, psi = 0, 0; return nil }
	h := dryRunHooks(c, emptyProcRoot(t), future)
	liveCalls := 0
	h.Live = func(context.Context) (map[string]bool, error) {
		liveCalls++
		return map[string]bool{deadSession: liveCalls > 2}, nil
	}
	r := Run(context.Background(), c, h)
	if r.Err != nil {
		t.Fatal(r.Err)
	}
	var item Candidate
	ok := false
	for _, candidate := range r.Items {
		if candidate.Path == scratch {
			item, ok = candidate, true
			break
		}
	}
	if !ok || item.Reason != "живая сессия" || !exists(t, scratch) {
		t.Fatalf("candidate after pressure wait = %+v present=%v report=%+v", item, exists(t, scratch), r)
	}
}

func TestSessionStopsAfterPressureWaitWhenItBecomesLive(t *testing.T) {
	root := t.TempDir()
	const session = "12345678-1234-4234-8234-123456789abc"
	sessionDir := filepath.Join(root, "-project", session)
	if err := os.MkdirAll(sessionDir, 0o700); err != nil {
		t.Fatal(err)
	}
	for i := range 2001 {
		if err := os.WriteFile(filepath.Join(sessionDir, fmt.Sprintf("%04d", i)), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Unix(1, 0)
	dirty, psi := int64(2), 2.0
	liveCalls := 1 // initial pre-delete liveness snapshot; the next call follows the pressure pause.
	item := &Candidate{ID: session}
	pass := scanPass{ctx: context.Background(), hooks: Hooks{Live: func(context.Context) (map[string]bool, error) {
		liveCalls++
		return map[string]bool{session: liveCalls > 1}, nil
	}}}
	pass.pacer = pressuredelete.New(pressuredelete.Config{
		BatchFiles: 2000, DirtyBytes: 1, PSIFullAvg10: 1, WaitMax: time.Second, PollInterval: time.Second,
		Now:         func() time.Time { return now },
		ReadMemInfo: func() (int64, error) { return dirty, nil },
		ReadPSI:     func() (float64, error) { return psi, nil },
		Sleep: func(_ context.Context, d time.Duration) error {
			now = now.Add(d)
			dirty, psi = 0, 0
			return nil
		},
	})
	err := removeSessionPaced(root, "-project", session, func(context.Context) error { return nil }, context.Background(), &openedDirs{}, nil, pass.afterUnlinkFor(item, session))
	if !errors.Is(err, ErrLiveSession) {
		t.Fatalf("removeSessionPaced error %v", err)
	}
	entries, err := os.ReadDir(sessionDir)
	if err != nil {
		t.Fatalf("session directory removed: %v", err)
	}
	if len(entries) != 1 || item.Reason != "живая сессия" || pass.pacer.Stats().Files != 2000 {
		t.Fatalf("remaining=%d reason=%q stats=%+v", len(entries), item.Reason, pass.pacer.Stats())
	}
}

func TestPrunePressureAndCancellationErrorsReachReport(t *testing.T) {
	for _, mode := range []string{"psi unavailable", "cancelled"} {
		t.Run(mode, func(t *testing.T) {
			c, now := world(t)
			future := now.Add(10 * 24 * time.Hour)
			c.Mode, c.Window = ModeAct, windowAround(future)
			c.Remove.BatchFiles, c.Remove.DirtyBytes, c.Remove.PSIFullAvg10 = 1, 1, 1
			c.Remove.WaitMax, c.Remove.PollInterval = time.Second, time.Second
			c.Remove.Now = func() time.Time { return now }
			c.Remove.ReadMemInfo = func() (int64, error) { return 2, nil }
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if mode == "psi unavailable" {
				c.Remove.ReadPSI = func() (float64, error) { return 0, errors.New("no PSI") }
				c.Remove.Sleep = func(_ context.Context, d time.Duration) error { now = now.Add(d); return nil }
			} else {
				c.Remove.ReadPSI = func() (float64, error) { return 2, nil }
				c.Remove.Sleep = func(context.Context, time.Duration) error { cancel(); return context.Canceled }
			}
			h := dryRunHooks(c, emptyProcRoot(t), future)
			r := Run(ctx, c, h)
			if mode == "psi unavailable" && !errors.Is(r.Err, pressuredelete.ErrPressureRead) {
				t.Fatalf("Report.Err=%v", r.Err)
			}
			if mode == "cancelled" && !errors.Is(r.Err, context.Canceled) {
				t.Fatalf("Report.Err=%v", r.Err)
			}
			if r.Err != nil && strings.Contains(r.Err.Error(), "read session directory") {
				t.Fatalf("operation error mislabeled as a directory read error: %v", r.Err)
			}
		})
	}
}

// TestGlintProbesStarReferenceReadsLiteralAndWildcard: "literal*" keeps the entry of that name and its
// wildcard matches; "glint-probes/*" keeps every child.
func TestGlintProbesStarReferenceReadsLiteralAndWildcard(t *testing.T) {
	for _, tc := range []struct {
		ticket     string
		keep, gone []string
	}{
		{"нужен claude-tmp/glint-probes/literal* целиком", []string{"literal*", "literal-2"}, []string{"other"}},
		{"всё в claude-tmp/glint-probes/*", []string{"literal*", "literal-2", "other"}, nil},
	} {
		t.Run(tc.ticket, func(t *testing.T) {
			c, now := world(t)
			old := now.Add(-10 * 24 * time.Hour)
			probeRoot := filepath.Join(filepath.Dir(c.Root), "glint-probes")
			for _, name := range append(append([]string(nil), tc.keep...), tc.gone...) {
				makeProbe(t, filepath.Join(probeRoot, name), old)
			}
			probeTickets(t, c, tc.ticket+"\n")
			future := now.Add(10 * 24 * time.Hour)
			c.Mode, c.OutsideMode, c.Window = ModeLog, ModeAct, windowAround(future)
			r := Run(context.Background(), c, ticketHooks(t, c, future))
			if r.Err != nil {
				t.Fatal(r.Err)
			}
			for _, name := range tc.keep {
				if !exists(t, filepath.Join(probeRoot, name)) {
					t.Errorf("%q must keep %q: %+v", tc.ticket, name, r.Outside)
				}
			}
			for _, name := range tc.gone {
				if exists(t, filepath.Join(probeRoot, name)) {
					t.Errorf("%q must not keep %q", tc.ticket, name)
				}
			}
		})
	}
}

func TestDryRunHooksReadRealTickets(t *testing.T) {
	c, now := world(t)
	probeRoot := filepath.Join(filepath.Dir(c.Root), "glint-probes")
	for _, dir := range []string{filepath.Join(probeRoot, "linked"), filepath.Join(probeRoot, "loose"), filepath.Join(c.Root, "s", "123456789012"), filepath.Join(c.Root, "s", "210987654321")} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "data"), []byte("payload"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	ownScratchpads(t, c, deadSession, now, "123456789012", "210987654321")
	probeTickets(t, c, "claude-tmp/glint-probes/linked/out.json\nclaude-tmp/claude-1000/s/123456789012/x\n")
	future := now.Add(10 * 24 * time.Hour)
	c.Mode, c.OutsideMode, c.Window = ModeLog, ModeLog, windowAround(future)
	r := Run(context.Background(), c, dryRunHooks(c, emptyProcRoot(t), future))
	if r.Err != nil {
		t.Fatal(r.Err)
	}
	glint, scratch := dryRunTotals(r)
	if glint.entries != 1 || scratch.entries != 1 || glint.bytes != 7 || scratch.bytes != 7 {
		t.Fatalf("dry run must honour ticket links: glint=%+v s=%+v items=%+v outside=%+v", glint, scratch, r.Items, r.Outside)
	}
}

func nowFunc(now time.Time) func() time.Time { return func() time.Time { return now } }

func world(t *testing.T) (Config, time.Time) {
	t.Helper()
	base := t.TempDir()
	now := time.Now().In(time.Local)
	root := filepath.Join(base, ".cache", "claude-tmp", "claude-1000")
	projects := filepath.Join(base, ".claude", "projects")
	for _, id := range []string{oldID, otherID} {
		p := filepath.Join(root, "-project", id)
		if e := os.MkdirAll(p, 0700); e != nil {
			t.Fatal(e)
		}
		f := filepath.Join(p, "scratch.txt")
		if e := os.WriteFile(f, []byte("payload"), 0600); e != nil {
			t.Fatal(e)
		}
		if e := os.Chtimes(f, now.Add(-10*24*time.Hour), now.Add(-10*24*time.Hour)); e != nil {
			t.Fatal(e)
		}
		if e := os.Chtimes(p, now.Add(-10*24*time.Hour), now.Add(-10*24*time.Hour)); e != nil {
			t.Fatal(e)
		}
	}
	if e := os.MkdirAll(projects, 0700); e != nil {
		t.Fatal(e)
	}
	return Config{Mode: ModeAct, Age: policy.Duration(7 * 24 * time.Hour), Window: windowAround(now), Root: root, Projects: projects, Home: base}, now
}

func windowAround(now time.Time) string {
	minute := now.Hour()*60 + now.Minute()
	start, end := (minute+1439)%1440, (minute+2)%1440
	return fmt.Sprintf("%02d:%02d-%02d:%02d", start/60, start%60, end/60, end%60)
}
func baseHooks(t *testing.T, now time.Time) Hooks {
	return Hooks{Now: func() time.Time { return now }, SetIdle: func() (func() error, error) { return func() error { return nil }, nil }, Live: func(context.Context) (map[string]bool, error) { return map[string]bool{}, nil }, Tickets: func(context.Context) (map[string]bool, error) { return map[string]bool{}, nil }, ProcRoot: emptyProcRoot(t)}
}
func exists(t *testing.T, p string) bool { t.Helper(); _, e := os.Stat(p); return e == nil }

// Main acceptance fixture: session liveness, freshness, ticket UUID matching and strict scope.
func TestPruneSyntheticTreeSafety(t *testing.T) {
	c, now := world(t)
	c.Mode = ModeLog
	transcript := filepath.Join(c.Projects, "-project", "new-session.jsonl")
	if e := os.MkdirAll(filepath.Dir(transcript), 0700); e != nil {
		t.Fatal(e)
	}
	if e := os.WriteFile(transcript, []byte(`{"scratch":"claude-tmp/claude-1000/-project/`+oldID+`"}`), 0600); e != nil {
		t.Fatal(e)
	}
	_ = os.Chtimes(transcript, now, now)
	linked := filepath.Join(c.Root, "-project", otherID)
	h := baseHooks(t, now)
	h.Live = func(context.Context) (map[string]bool, error) { return map[string]bool{}, nil }
	h.Tickets = func(context.Context) (map[string]bool, error) { return map[string]bool{otherID: true}, nil }
	r := Run(context.Background(), c, h)
	if r.Err != nil {
		t.Fatal(r.Err)
	}
	if len(r.Items) != 2 || !exists(t, filepath.Join(c.Root, "-project", oldID)) || !exists(t, linked) {
		t.Fatalf("log changed fixture or missed candidates: %+v", r)
	}
	if r.Items[0].Reason != "свежий транскрипт или упоминание" {
		t.Errorf("transcript liveness=%q", r.Items[0].Reason)
	}
	c.Mode = ModeAct
	h.Live = func(context.Context) (map[string]bool, error) { return map[string]bool{oldID: true}, nil }
	h.Tickets = func(context.Context) (map[string]bool, error) { return map[string]bool{otherID: true}, nil }
	// Remove fresh transcript so session status for the act pass comes from the test hook.
	if e := os.Remove(transcript); e != nil {
		t.Fatal(e)
	}
	// One unrelated old UUID is deleted, and entries outside session UUID slots remain.
	extra := filepath.Join(c.Root, "bundled-skills")
	if e := os.MkdirAll(extra, 0700); e != nil {
		t.Fatal(e)
	}
	third := filepath.Join(c.Root, "-project", "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb")
	if e := os.MkdirAll(third, 0700); e != nil {
		t.Fatal(e)
	}
	if e := os.Chtimes(third, now.Add(-10*24*time.Hour), now.Add(-10*24*time.Hour)); e != nil {
		t.Fatal(e)
	}
	r = Run(context.Background(), c, h)
	if r.Err != nil {
		t.Fatal(r.Err)
	}
	if exists(t, third) || !exists(t, extra) || !exists(t, filepath.Join(c.Root, "-project", oldID)) || !exists(t, linked) {
		t.Fatalf("act scope/live/link incorrect: %+v", r)
	}
}

func TestPruneWindowAndIdle(t *testing.T) {
	c, now := world(t)
	h := baseHooks(t, now)
	idle := false
	h.SetIdle = func() (func() error, error) { idle = true; return func() error { return nil }, nil }
	inside := c.Window
	c.Window = windowAround(now.Add(12 * time.Hour))
	r := Run(context.Background(), c, h)
	if r.Err != nil || len(r.Items) != 0 || idle {
		t.Fatalf("outside window ran: %+v idle=%v", r, idle)
	}
	c.Window = inside
	_ = Run(context.Background(), c, h)
	if !idle {
		t.Fatal("idle IO priority not requested")
	}
}

func TestThreadIOPriorityIsIdle(t *testing.T) {
	restore, err := SetThreadIdle()
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := restore(); err != nil {
			t.Errorf("restore ioprio: %v", err)
		}
	}()
	priority, _, errno := unix.Syscall(unix.SYS_IOPRIO_GET, 1, uintptr(unix.Gettid()), 0)
	if errno != 0 {
		t.Fatal(errno)
	}
	if priority>>13 != 3 {
		t.Fatalf("ioprio class=%d, want idle (3)", priority>>13)
	}
}

func TestRunMeasuresAndDeletesOnPinnedIdleThread(t *testing.T) {
	c, now := world(t)
	h := baseHooks(t, now)
	h.Live = func(context.Context) (map[string]bool, error) { return map[string]bool{}, nil }
	h.Tickets = func(context.Context) (map[string]bool, error) { return map[string]bool{}, nil }
	setThread := 0
	h.SetIdle = func() (func() error, error) {
		restore, err := SetThreadIdle()
		if err != nil {
			return nil, err
		}
		setThread = unix.Gettid()
		return restore, nil
	}
	var measureThreads []int
	var measureErr error
	h.Measure = func(context.Context, string) (int64, time.Time, error) {
		measureThreads = append(measureThreads, unix.Gettid())
		priority, _, errno := unix.Syscall(unix.SYS_IOPRIO_GET, 1, uintptr(unix.Gettid()), 0)
		if errno != 0 {
			measureErr = errno
			return 0, time.Time{}, nil
		}
		if priority>>13 != 3 && measureErr == nil {
			measureErr = fmt.Errorf("measure ran at ioprio class %d, want idle", priority>>13)
		}
		return 1, now.Add(-10 * 24 * time.Hour), nil
	}
	r := Run(context.Background(), c, h)
	if r.Err != nil {
		t.Fatal(r.Err)
	}
	if measureErr != nil {
		t.Fatal(measureErr)
	}
	if len(measureThreads) == 0 {
		t.Fatal("measure hook did not run")
	}
	for _, tid := range measureThreads {
		if tid != setThread {
			t.Fatalf("measure moved from IO-idle thread %d to %d", setThread, tid)
		}
	}
	if exists(t, filepath.Join(c.Root, "-project", oldID)) {
		t.Fatal("act pass did not remove its synthetic candidate")
	}
}

func TestRestoreIOPriorityFailureKeepsThreadPinned(t *testing.T) {
	unlocked := false
	restore := restoreIOPriority(func() error { return os.ErrPermission }, func() { unlocked = true })
	if err := restore(); err == nil {
		t.Fatal("restore error was hidden")
	}
	if unlocked {
		t.Fatal("thread was unlocked after failed priority restoration")
	}
}

func TestOvernightWindowKeyUsesStartDate(t *testing.T) {
	now := time.Date(2026, 11, 21, 1, 0, 0, 0, time.Local)
	if got := WindowKey("22:00-03:00", now); got != "2026-11-20" {
		t.Fatalf("overnight key=%q", got)
	}
}

func TestPruneDeletesOldDeadSessionAndReportsOutsideClaude1000(t *testing.T) {
	c, now := world(t)
	// Keep one old session eligible and make all its descendants old as well.
	h := baseHooks(t, now)
	h.ProcRoot = emptyProcRoot(t)
	h.Live = func(context.Context) (map[string]bool, error) { return map[string]bool{otherID: true}, nil }
	outside := filepath.Join(filepath.Dir(c.Root), "tmp.agent-review")
	if e := os.MkdirAll(outside, 0700); e != nil {
		t.Fatal(e)
	}
	f := filepath.Join(outside, "artifact")
	if e := os.WriteFile(f, []byte("outside"), 0600); e != nil {
		t.Fatal(e)
	}
	old := now.Add(-9 * 24 * time.Hour)
	_ = os.Chtimes(f, old, old)
	_ = os.Chtimes(outside, old, old)
	linkedOutside := filepath.Join(c.Root, "-project", oldID, "external-link")
	if e := os.Symlink(outside, linkedOutside); e != nil {
		t.Fatal(e)
	}
	times := []unix.Timespec{unix.NsecToTimespec(old.UnixNano()), unix.NsecToTimespec(old.UnixNano())}
	if e := unix.UtimesNanoAt(unix.AT_FDCWD, linkedOutside, times, unix.AT_SYMLINK_NOFOLLOW); e != nil {
		t.Fatal(e)
	}
	if e := os.Chtimes(filepath.Dir(linkedOutside), old, old); e != nil {
		t.Fatal(e)
	}
	r := Run(context.Background(), c, outsideHooks(h, now))
	if r.Err != nil {
		t.Fatal(r.Err)
	}
	if exists(t, filepath.Join(c.Root, "-project", oldID)) || !exists(t, outside) {
		t.Fatalf("old dead / out-of-scope handling wrong: %+v", r)
	}
	if !exists(t, f) {
		t.Fatal("deleting a session followed its symlink outside the allowed tree")
	}
	if len(r.Outside) != 1 || r.Outside[0].Bytes != 7 || r.Outside[0].Age < 8*24*time.Hour {
		t.Fatalf("outside entry missing size/age: %+v", r.Outside)
	}
}

func TestPruneFreshCatalogDoesNotDelete(t *testing.T) {
	c, now := world(t)
	p := filepath.Join(c.Root, "-project", oldID, "scratch.txt")
	if e := os.Chtimes(p, now, now); e != nil {
		t.Fatal(e)
	}
	r := Run(context.Background(), c, baseHooks(t, now))
	if r.Err != nil {
		t.Fatal(r.Err)
	}
	if !exists(t, filepath.Join(c.Root, "-project", oldID)) || r.Items[0].Reason != "свежее порога" {
		t.Fatalf("fresh entry not protected: %+v", r)
	}
}

func TestPruneLogModeOnlyReportsOldCandidate(t *testing.T) {
	c, now := world(t)
	c.Mode = ModeLog
	r := Run(context.Background(), c, baseHooks(t, now))
	if r.Err != nil {
		t.Fatal(r.Err)
	}
	if !exists(t, filepath.Join(c.Root, "-project", oldID)) || r.Items[0].Reason != "удалил бы" {
		t.Fatalf("log mode changed or misreported candidate: %+v", r)
	}
}

func TestPruneTranscriptOldIDAfterClearAndReadOnlyFreshness(t *testing.T) {
	c, now := world(t)
	h := baseHooks(t, now)
	h.Live = func(context.Context) (map[string]bool, error) { return map[string]bool{}, nil }
	p := filepath.Join(c.Projects, "p", "resumed.jsonl")
	if e := os.MkdirAll(filepath.Dir(p), 0700); e != nil {
		t.Fatal(e)
	}
	if e := os.WriteFile(p, []byte("resume wrote claude-tmp/claude-1000/-project/"+oldID+"/scratchpad"), 0600); e != nil {
		t.Fatal(e)
	}
	_ = os.Chtimes(p, now, now)
	beforeInfo, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	before := beforeInfo.ModTime()
	r := Run(context.Background(), c, h)
	if r.Err != nil {
		t.Fatal(r.Err)
	}
	if r.Items[0].Reason != "свежий транскрипт или упоминание" || !exists(t, filepath.Join(c.Root, "-project", oldID)) {
		t.Fatalf("scratchpad old ID not protected: %+v", r)
	}
	afterInfo, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	if !afterInfo.ModTime().Equal(before) {
		t.Fatal("read changed transcript mtime")
	}
}

func TestPruneTicketMatchesUUIDAndNotNeighbor(t *testing.T) {
	c, now := world(t)
	tasks := filepath.Join(c.Home, "docs", "tasks")
	if e := os.MkdirAll(tasks, 0700); e != nil {
		t.Fatal(e)
	}
	body := "Статус: на проверке\nСм. ~/cache/" + oldID + "/scratch.txt\n"
	if e := os.WriteFile(filepath.Join(tasks, "ticket.md"), []byte(body), 0600); e != nil {
		t.Fatal(e)
	}
	h := baseHooks(t, now)
	h.Live = func(context.Context) (map[string]bool, error) { return map[string]bool{}, nil }
	h.Tickets = func(ctx context.Context) (map[string]bool, error) { return openTicketIDs(ctx, c.Home, nil) }
	r := Run(context.Background(), c, h)
	if r.Err != nil {
		t.Fatal(r.Err)
	}
	if r.Items[0].Reason != "ссылка из открытого тикета" || exists(t, filepath.Join(c.Root, "-project", otherID)) {
		t.Fatalf("UUID link matching failed: %+v", r)
	}
}

func TestPruneRechecksImmediatelyBeforeDelete(t *testing.T) {
	c, now := world(t)
	h := baseHooks(t, now)
	calls := 0
	h.Live = func(context.Context) (map[string]bool, error) {
		calls++
		if calls > 1 {
			return map[string]bool{oldID: true}, nil
		}
		return map[string]bool{}, nil
	}
	r := Run(context.Background(), c, h)
	if r.Err != nil {
		t.Fatal(r.Err)
	}
	for _, i := range r.Items {
		if i.ID == oldID && (i.Reason != "живая сессия" || !exists(t, i.Path)) {
			t.Fatalf("resume race not caught: %+v", i)
		}
	}
}

func TestPruneMeasurementFailureSkips(t *testing.T) {
	c, now := world(t)
	h := baseHooks(t, now)
	h.Measure = func(_ context.Context, p string) (int64, time.Time, error) {
		if strings.Contains(p, oldID) {
			return 0, time.Time{}, os.ErrPermission
		}
		return 1, now.Add(-10 * 24 * time.Hour), nil
	}
	r := Run(context.Background(), c, h)
	if r.Err != nil {
		t.Fatal(r.Err)
	}
	if !exists(t, filepath.Join(c.Root, "-project", oldID)) {
		t.Fatal("measurement error led to deletion")
	}
}

func TestPruneTicketRecheck(t *testing.T) {
	c, now := world(t)
	h := baseHooks(t, now)
	calls := 0
	h.Tickets = func(context.Context) (map[string]bool, error) {
		calls++
		if calls > 1 {
			return map[string]bool{oldID: true}, nil
		}
		return map[string]bool{}, nil
	}
	r := Run(context.Background(), c, h)
	if r.Err != nil {
		t.Fatal(r.Err)
	}
	if !exists(t, filepath.Join(c.Root, "-project", oldID)) {
		t.Fatal("ticket race should skip before removal")
	}
}

func TestPruneStopsAtWindowEndAndYieldErrorPauses(t *testing.T) {
	c, now := world(t)
	h := baseHooks(t, now)
	n := 0
	h.Yield = func(context.Context) error {
		n++
		if n > 4 {
			return context.Canceled
		}
		return nil
	}
	// Simulate clock reaching window end while traversing candidate files.
	current := now
	h.Now = func() time.Time { return current }
	h.Yield = func(context.Context) error {
		n++
		if n > 4 {
			current = now.Add(3 * time.Hour)
		}
		return nil
	}
	r := Run(context.Background(), c, h)
	if r.Err != nil {
		t.Fatal(r.Err)
	}
	for _, i := range r.Items {
		if i.Removed {
			t.Fatalf("continued deletion after the window ended: %+v yields=%d", r, n)
		}
	}
	current = now
	h.Yield = func(context.Context) error { return context.DeadlineExceeded }
	r = Run(context.Background(), c, h)
	if r.Err == nil || !exists(t, filepath.Join(c.Root, "-project", oldID)) {
		t.Fatalf("yield error did not pause safely: %+v", r)
	}
}

// EINVAL на mountinfo — задача без пространств имён (завершается). Запись не держит, только если все потоки
// зомби или исчезли; живой поток (главный после pthread_exit — зомби) или живое состояние — сомнение, как прежде.
// Случай 23.11 02:16: один завершающийся pid сделал «сомнением» все 20 созревших записей вне claude-1000.
func TestOutsideMountinfoEINVALOfExitedProcess(t *testing.T) {
	cases := []struct {
		name    string
		threads map[string]string // tid → State; nil — каталога task нет (процесс убран)
		deleted bool
	}{
		{"all-threads-zombie", map[string]string{"7916": "Z (zombie)", "7917": "X (dead)"}, true},
		{"reaped-no-task-dir", nil, true},
		{"zombie-leader-live-thread", map[string]string{"7916": "Z (zombie)", "7917": "S (sleeping)"}, false},
		{"running", map[string]string{"7916": "R (running)"}, false},
		{"state-missing", map[string]string{"7916": ""}, false},
		{"task-dir-unreadable", map[string]string{"7916": "Z (zombie)"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, now := world(t)
			c.Mode, c.OutsideMode = ModeAct, ModeAct
			path := makeOutside(t, c, "einval-"+tc.name, now.Add(-10*24*time.Hour))
			proc := emptyProcRoot(t)
			base := addTestProc(t, proc, "7916", os.Getuid())
			for tid, state := range tc.threads {
				dir := filepath.Join(base, "task", tid)
				if err := os.MkdirAll(dir, 0700); err != nil {
					t.Fatal(err)
				}
				body := "Name:\ttest\n"
				if state != "" {
					body += "State:\t" + state + "\n"
				}
				if err := os.WriteFile(filepath.Join(dir, "status"), []byte(body), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if tc.name == "task-dir-unreadable" {
				oldDir := readProcDir
				readProcDir = func(p string) ([]os.DirEntry, error) {
					if p == filepath.Join(base, "task") {
						return nil, syscall.EIO
					}
					return oldDir(p)
				}
				defer func() { readProcDir = oldDir }()
			}
			old := openMountInfo
			openMountInfo = func(p string) (*os.File, error) {
				if p == filepath.Join(base, "mountinfo") {
					return nil, syscall.EINVAL
				}
				return old(p)
			}
			defer func() { openMountInfo = old }()
			h := outsideHooks(baseHooks(t, now), now)
			h.ProcRoot = proc
			r := Run(context.Background(), c, h)
			if r.Err != nil {
				t.Fatal(r.Err)
			}
			if exists(t, path) == tc.deleted {
				t.Fatalf("удалена=%v, хотим %v; причина %q", !exists(t, path), tc.deleted, outsideReasonFor(r.Outside, path))
			}
			if tc.name == "task-dir-unreadable" && !strings.Contains(outsideReasonFor(r.Outside, path), "read threads") {
				t.Fatalf("причина %q, хотим ошибку чтения task/", outsideReasonFor(r.Outside, path))
			}
			if !tc.deleted && !strings.Contains(outsideReasonFor(r.Outside, path), "сомнение: ошибка чтения /proc") {
				t.Fatalf("причина %q, хотим сомнение /proc", outsideReasonFor(r.Outside, path))
			}
		})
	}
}

// Гонка exec: первый обход task/ видит зомби-главного и уже ушедший поток (de_thread поменял tid), второй —
// живой процесс под тем же pid. Запись остаётся под сомнением.
func TestOutsideMountinfoEINVALExecRace(t *testing.T) {
	c, now := world(t)
	c.Mode, c.OutsideMode = ModeAct, ModeAct
	path := makeOutside(t, c, "einval-exec-race", now.Add(-10*24*time.Hour))
	proc := emptyProcRoot(t)
	base := addTestProc(t, proc, "7916", os.Getuid())
	if err := os.MkdirAll(filepath.Join(base, "task", "7916"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(base, "task", "7916", "status"), []byte("State:\tZ (zombie)\n"), 0600); err != nil {
		t.Fatal(err)
	}
	reads, raceAt := 0, 1 // с какого чтения status под pid живёт бывший t2
	oldFile := readProcFile
	readProcFile = func(p string) ([]byte, error) {
		if p == filepath.Join(base, "task", "7916", "status") {
			reads++
			if reads > raceAt {
				return []byte("State:\tS (sleeping)\n"), nil // после exec под pid живёт бывший t2
			}
		}
		return oldFile(p)
	}
	defer func() { readProcFile = oldFile }()
	old := openMountInfo
	openMountInfo = func(p string) (*os.File, error) {
		if p == filepath.Join(base, "mountinfo") {
			return nil, syscall.EINVAL
		}
		return old(p)
	}
	defer func() { openMountInfo = old }()
	if exited, err := processSurelyExited(base); err != nil || exited {
		t.Fatal("гонка exec: второй проход видит живой поток, процесс не завершён")
	}
	// В Run решение принимает повторная проверка перед удалением (scanOutside — чтения 1–2, beforeRemoveOutside — 3–4):
	// гонка во втором проходе повторной проверки. Один проход вместо двух прочёл бы там Z и удалил запись.
	reads, raceAt = 0, 3
	h := outsideHooks(baseHooks(t, now), now)
	h.ProcRoot = proc
	r := Run(context.Background(), c, h)
	if r.Err != nil {
		t.Fatal(r.Err)
	}
	if !exists(t, path) {
		t.Fatal("гонка exec: запись живого процесса удалена")
	}
	if got := outsideReasonFor(r.Outside, path); !strings.Contains(got, "сомнение: ошибка чтения /proc") {
		t.Fatalf("причина %q, хотим сомнение /proc", got)
	}
}

// TestScratchpadNamedRightBeforeRemovalStays: a live transcript that names the scratchpad only after selection is
// still read directly right before removal.
func TestScratchpadNamedRightBeforeRemovalStays(t *testing.T) {
	const n, liveSession = "123456789012", "99999999-9999-4999-8999-999999999999"
	c, now := world(t)
	old := now.Add(-10 * 24 * time.Hour)
	future := now.Add(10 * 24 * time.Hour)
	scratch := filepath.Join(c.Root, "s", n)
	makeProbe(t, scratch, old)
	ownScratchpads(t, c, deadSession, old, n)
	writeTranscript(t, c, liveSession, `{"message":"nothing yet"}`+"\n", old)
	c.Mode, c.OutsideMode, c.Window = ModeAct, ModeLog, windowAround(future)
	h := dryRunHooks(c, emptyProcRoot(t), future)
	calls := 0
	h.Live = func(context.Context) (map[string]bool, error) {
		calls++
		if calls == 2 {
			writeTranscript(t, c, liveSession, `{"message":"use /tmp/x/claude-tmp/claude-1000/s/`+n+`"}`+"\n", old)
		}
		return map[string]bool{liveSession: true, oldID: true, otherID: true}, nil
	}
	r := Run(context.Background(), c, h)
	if r.Err != nil {
		t.Fatal(r.Err)
	}
	if calls < 2 || !exists(t, scratch) {
		t.Fatalf("mention written before removal was missed: calls=%d items=%+v", calls, r.Items)
	}
}

// TestShortTicketPathProtectsGlintProbe: a ticket path without "claude-tmp/" keeps the entry it names when a
// component boundary stands left of it; "xglint-probes/..." is another name and keeps nothing.
func TestShortTicketPathProtectsGlintProbe(t *testing.T) {
	for _, tc := range []struct {
		ticket string
		keep   bool
	}{
		{"Скрипт приёмки: glint-probes/tscpar/accept.sh\n", true},
		{"не то: xglint-probes/tscpar/accept.sh\n", false},
	} {
		t.Run(tc.ticket, func(t *testing.T) {
			c, now := world(t)
			old := now.Add(-10 * 24 * time.Hour)
			probe := filepath.Join(filepath.Dir(c.Root), "glint-probes", "tscpar")
			makeProbe(t, probe, old)
			probeTickets(t, c, tc.ticket)
			future := now.Add(10 * 24 * time.Hour)
			c.Mode, c.OutsideMode, c.Window = ModeLog, ModeAct, windowAround(future)
			r := Run(context.Background(), c, ticketHooks(t, c, future))
			if r.Err != nil {
				t.Fatal(r.Err)
			}
			if exists(t, probe) != tc.keep {
				t.Fatalf("%q: tscpar exists=%v, want %v: %+v", tc.ticket, exists(t, probe), tc.keep, r.Outside)
			}
		})
	}
}

// TestLiveTranscriptSearchErrorKeepsScratchpad: a directory that cannot be read, or a transcript listed and gone
// before it is opened, is a doubt that keeps the entry, not "no mention".
func TestLiveTranscriptSearchErrorKeepsScratchpad(t *testing.T) {
	const liveSession = "99999999-9999-4999-8999-999999999999"
	projects := filepath.Join(t.TempDir(), "projects")
	project := filepath.Join(projects, "-p")
	if err := os.MkdirAll(project, 0o700); err != nil {
		t.Fatal(err)
	}
	transcript := filepath.Join(project, liveSession+".jsonl")
	for _, tc := range []struct {
		name    string
		readDir func(string) ([]fs.DirEntry, error)
	}{
		{"projects unreadable", func(path string) ([]fs.DirEntry, error) {
			if path == projects {
				return nil, fs.ErrPermission
			}
			return os.ReadDir(path)
		}},
		{"project unreadable", func(path string) ([]fs.DirEntry, error) {
			if path == project {
				return nil, fs.ErrPermission
			}
			return os.ReadDir(path)
		}},
		{"transcript gone after listing", func(path string) ([]fs.DirEntry, error) {
			entries, err := os.ReadDir(path)
			if path == project {
				if rmErr := os.Remove(transcript); rmErr != nil {
					t.Fatal(rmErr)
				}
			}
			return entries, err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(transcript, []byte(`{"message":"nothing"}`+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			p := &scanPass{ctx: t.Context(), cfg: Config{Projects: projects}, live: map[string]bool{liveSession: true}, readDir: tc.readDir}
			reason, err := p.liveTranscriptReason("claude-1000/s/123456789012")
			if err != nil || !strings.HasPrefix(reason, "сомнение: прямая проверка") {
				t.Fatalf("search error must keep the entry: reason=%q err=%v", reason, err)
			}
		})
	}
}

// TestIndexRebuildPassKeepsScratchpads: a pass that dropped a damaged index removes no s/<N>; the next one does.
func TestIndexRebuildPassKeepsScratchpads(t *testing.T) {
	const n = "123456789012"
	c, now := world(t)
	old := now.Add(-10 * 24 * time.Hour)
	future := now.Add(10 * 24 * time.Hour)
	scratch := filepath.Join(c.Root, "s", n)
	makeProbe(t, scratch, old)
	ownScratchpads(t, c, deadSession, old, n)
	state := filepath.Join(t.TempDir(), "transcripts.json")
	if _, err := NewReferencesState(t.Context(), c.Home, c.Projects, state, future.Add(-7*24*time.Hour), nil); err != nil {
		t.Fatal(err)
	}
	tamperIndex(t, state, false, func(files map[string]map[string]any) {
		for _, entry := range files {
			entry["tail"] = 1.0
		}
	})
	c.Mode, c.OutsideMode, c.Window = ModeAct, ModeLog, windowAround(future)
	h := dryRunHooks(c, emptyProcRoot(t), future)
	h.References = func(ctx context.Context, since time.Time, pause func(context.Context) error) (*References, error) {
		return NewReferencesState(ctx, c.Home, c.Projects, state, since, pause)
	}
	h.Live = func(context.Context) (map[string]bool, error) {
		return map[string]bool{oldID: true, otherID: true}, nil
	}
	first := Run(context.Background(), c, h)
	if first.Err != nil {
		t.Fatal(first.Err)
	}
	reason := ""
	for _, item := range first.Items {
		if filepath.Base(item.Path) == n {
			reason = item.Reason
		}
	}
	if !exists(t, scratch) || reason != ReasonIndexRebuilt {
		t.Fatalf("pass that rebuilt the index: exists=%v reason=%q", exists(t, scratch), reason)
	}
	second := Run(context.Background(), c, h)
	if second.Err != nil {
		t.Fatal(second.Err)
	}
	if exists(t, scratch) {
		t.Fatalf("next pass with a sound index must remove the dead owner's scratchpad: %+v", second.Items)
	}
}
