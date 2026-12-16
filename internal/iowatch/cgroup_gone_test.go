package iowatch

import (
	"os"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"
)

func writeCgroupIOLeafAt(t *testing.T, dir string, readBytes int64, populated bool) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	procs := ""
	if populated {
		procs = "42\n"
	}
	writeFile(t, filepath.Join(dir, "cgroup.procs"), procs)
	for _, name := range []string{"io.pressure", "memory.pressure"} {
		writeFile(t, filepath.Join(dir, name), "some avg10=0 total=0\nfull avg10=0 total=0\n")
	}
	writeFile(t, filepath.Join(dir, "io.stat"), "259:0 rbytes="+strconv.FormatInt(readBytes, 10)+" wbytes=0 rios=0 wios=0\n")
	writeFile(t, filepath.Join(dir, "memory.stat"), "anon 0\nfile_dirty 0\nfile_writeback 0\n")
	writeFile(t, filepath.Join(dir, "cpu.stat"), "usage_usec 0\n")
}

func writeCgroupIOLeaf(t *testing.T, root, rel string, readBytes int64, populated bool) {
	t.Helper()
	writeCgroupIOLeafAt(t, filepath.Join(root, rel), readBytes, populated)
}

// Keep the previous directory alive while installing its replacement so the filesystem cannot
// immediately reuse the old inode.
func replaceCgroupLeaf(t *testing.T, root, rel string, readBytes int64, populated bool) string {
	t.Helper()
	dir := filepath.Join(root, rel)
	old := dir + ".old"
	replacement := dir + ".new"
	writeCgroupIOLeafAt(t, replacement, readBytes, populated)
	if err := os.Rename(dir, old); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(replacement, dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(old) })
	return old
}

func readBytesFor(step Step, rel string) int64 {
	for _, item := range step.Cgroups {
		if item.Path == "/"+rel {
			return item.ReadBytes
		}
	}
	return 0
}

func TestCgroupReplacedLeafCountsNewInstanceIO(t *testing.T) {
	root := t.TempDir()
	const rel = "user.slice/app.slice/service.scope"
	writeCgroupIOLeaf(t, root, rel, 0, true)
	r := newCgroupReader(root, []string{"259:0"})
	defer r.close()
	at := time.Now()
	if skipped, err := r.read(&Step{At: at}); err != nil || skipped != nil {
		t.Fatalf("initial read: skipped=%v err=%v", skipped, err)
	}
	r.groups[rel].ioPSI.readAt = func([]byte, int64) (int, error) { return 0, syscall.ENODEV }
	const want = int64(100 << 20)
	replaceCgroupLeaf(t, root, rel, want, true)
	// Exercise stale-FD detection before the periodic/tree-mtime refresh can run.
	for dir := range r.inner {
		if info, err := os.Stat(dir); err == nil {
			r.inner[dir] = info.ModTime()
		}
	}
	if skipped, err := r.read(&Step{At: at.Add(time.Second)}); err != nil || skipped != nil {
		t.Fatalf("read during replacement: skipped=%v err=%v", skipped, err)
	}
	step := Step{At: at.Add(2 * time.Second)}
	if skipped, err := r.read(&step); err != nil || skipped != nil {
		t.Fatalf("read new instance: skipped=%v err=%v", skipped, err)
	}
	if got := readBytesFor(step, rel); got != want {
		t.Fatalf("new instance IO delta = %d, want %d", got, want)
	}
}

func TestCgroupTemporaryReadErrorKeepsCounterBaseline(t *testing.T) {
	root := t.TempDir()
	const rel = "user.slice/app.slice/service.scope"
	const base = int64(100 << 20)
	writeCgroupIOLeaf(t, root, rel, base, true)
	r := newCgroupReader(root, []string{"259:0"})
	defer r.close()
	at := time.Now()
	if _, err := r.read(&Step{At: at}); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(root, rel, "io.stat"), "259:0 rbytes="+strconv.FormatInt(base+(1<<20), 10)+" wbytes=0 rios=0 wios=0\n")
	r.groups[rel].ioPSI.readAt = func([]byte, int64) (int, error) { return 0, syscall.ENODEV }
	if _, err := r.read(&Step{At: at.Add(time.Second)}); err != nil {
		t.Fatal(err)
	}
	r.groups[rel].ioPSI.readAt = nil
	step := Step{At: at.Add(2 * time.Second)}
	if _, err := r.read(&step); err != nil {
		t.Fatal(err)
	}
	if got, want := readBytesFor(step, rel), int64(1<<20); got != want {
		t.Fatalf("delta after temporary read error = %d, want %d", got, want)
	}
}

func TestCgroupPermanentMissingPressureDoesNotWalkEveryPass(t *testing.T) {
	root := t.TempDir()
	const rel = "user.slice/app.slice/service.scope"
	writeCgroupIOLeaf(t, root, rel, 0, true)
	if err := os.Remove(filepath.Join(root, rel, "io.pressure")); err != nil {
		t.Fatal(err)
	}
	r := newCgroupReader(root, []string{"259:0"})
	defer r.close()
	walks := 0
	walk := r.walkTree
	r.walkTree = func(path string) (cgroupTree, error) {
		walks++
		return walk(path)
	}
	at := time.Now()
	for pass := range 6 {
		if _, err := r.read(&Step{At: at.Add(time.Duration(pass) * time.Second)}); err != nil {
			t.Fatalf("pass %d: %v", pass, err)
		}
	}
	if walks != 1 {
		t.Fatalf("walkCgroups called %d times before cgroupLeavesEvery, want 1", walks)
	}
}

func TestCgroupReplacedEmptyThenActiveCountsNewInstanceIO(t *testing.T) {
	root := t.TempDir()
	const rel = "user.slice/app.slice/service.scope"
	writeCgroupIOLeaf(t, root, rel, 0, true)
	r := newCgroupReader(root, []string{"259:0"})
	defer r.close()
	at := time.Now()
	if _, err := r.read(&Step{At: at}); err != nil {
		t.Fatal(err)
	}
	const want = int64(100 << 20)
	replaceCgroupLeaf(t, root, rel, want, false)
	if _, err := r.read(&Step{At: at.Add(time.Second)}); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(root, rel, "cgroup.procs"), "42\n")
	if err := r.refresh(at.Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	step := Step{At: at.Add(2 * time.Second)}
	if _, err := r.read(&step); err != nil {
		t.Fatal(err)
	}
	if got := readBytesFor(step, rel); got != want {
		t.Fatalf("IO after empty-to-active transition = %d, want %d", got, want)
	}
}

func TestCgroupIOMaxReopensReplacedAncestor(t *testing.T) {
	root := t.TempDir()
	const rel = "user.slice/app.slice/service.scope"
	const parent = "user.slice/app.slice"
	writeCgroupIOLeaf(t, root, rel, 0, true)
	parentPath := filepath.Join(root, parent)
	writeFile(t, filepath.Join(parentPath, "io.max"), "259:0 rbps=10485760 wbps=max riops=max wiops=max\n")
	r := newCgroupReader(root, []string{"259:0"})
	defer r.close()
	first, err := r.capOf(rel)
	if err != nil || first.RBps != 10<<20 {
		t.Fatalf("initial cap: cap=%+v err=%v", first, err)
	}
	file := r.capFiles[parent]
	path := filepath.Join(parentPath, "io.max")
	calls := 0
	file.readAt = func(buf []byte, _ int64) (int, error) {
		calls++
		if calls == 1 {
			return 0, syscall.ENODEV
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return 0, err
		}
		return copy(buf, data), nil
	}
	oldParent := parentPath + ".old"
	if err := os.Rename(parentPath, oldParent); err != nil {
		t.Fatal(err)
	}
	newParent := parentPath + ".new"
	writeCgroupIOLeafAt(t, filepath.Join(newParent, "service.scope"), 0, true)
	writeFile(t, filepath.Join(newParent, "io.max"), "259:0 rbps=20971520 wbps=max riops=max wiops=max\n")
	if err := os.Rename(newParent, parentPath); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(oldParent) })
	clear(r.capPass)
	got, err := r.capOf(rel)
	if err != nil || got.RBps != 20<<20 || calls != 2 {
		t.Fatalf("reopened cap: cap=%+v calls=%d err=%v", got, calls, err)
	}
}
