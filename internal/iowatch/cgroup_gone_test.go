package iowatch

import (
	"os"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"
)

func writeCgroupIOLeaf(t *testing.T, root, rel string, readBytes int64) {
	t.Helper()
	dir := filepath.Join(root, rel)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(dir, "cgroup.procs"), "42\n")
	for _, name := range []string{"io.pressure", "memory.pressure"} {
		writeFile(t, filepath.Join(dir, name), "some avg10=0 total=0\nfull avg10=0 total=0\n")
	}
	writeFile(t, filepath.Join(dir, "io.stat"), "259:0 rbytes="+strconv.FormatInt(readBytes, 10)+" wbytes=0 rios=0 wios=0\n")
	writeFile(t, filepath.Join(dir, "memory.stat"), "anon 0\nfile_dirty 0\nfile_writeback 0\n")
	writeFile(t, filepath.Join(dir, "cpu.stat"), "usage_usec 0\n")
}

func TestCgroupReplacedLeafCountsNewInstanceIO(t *testing.T) {
	root := t.TempDir()
	const rel = "user.slice/app.slice/service.scope"
	writeCgroupIOLeaf(t, root, rel, 0)
	r := newCgroupReader(root, []string{"259:0"})
	defer r.close()
	at := time.Now().Add(time.Hour) // позже создания папок теста: createdAfter не маскирует пометку
	if skipped, err := r.read(&Step{At: at}); err != nil || skipped != nil {
		t.Fatalf("initial read: skipped=%v err=%v", skipped, err)
	}
	oldIOPressure := &r.groups[rel].ioPSI
	oldIOPressure.readAt = func([]byte, int64) (int, error) { return 0, syscall.ENODEV }

	if err := os.RemoveAll(filepath.Join(root, rel)); err != nil {
		t.Fatal(err)
	}
	const want = int64(100 << 20)
	writeCgroupIOLeaf(t, root, rel, want)
	if skipped, err := r.read(&Step{At: at.Add(time.Second)}); err != nil || skipped != nil {
		t.Fatalf("read old instance after replacement: skipped=%v err=%v", skipped, err)
	}
	if len(r.groups) != 0 {
		t.Fatalf("old entry should be discarded after ENODEV: %v", r.groups)
	}
	var got int64
	for pass := 2; pass <= 3; pass++ {
		step := Step{At: at.Add(time.Duration(pass) * time.Second)}
		if skipped, err := r.read(&step); err != nil || skipped != nil {
			t.Fatalf("pass %d: skipped=%v err=%v", pass, skipped, err)
		}
		for _, item := range step.Cgroups {
			if item.Path == "/"+rel {
				got += item.ReadBytes
			}
		}
	}
	if got != want {
		t.Fatalf("new instance IO delta = %d, want %d", got, want)
	}
}

func TestCgroupGoneLeafIsForgottenWhenRemoved(t *testing.T) {
	root := t.TempDir()
	const rel = "user.slice/app.slice/service.scope"
	writeCgroupIOLeaf(t, root, rel, 0)
	r := newCgroupReader(root, []string{"259:0"})
	defer r.close()
	at := time.Now().Add(time.Hour) // позже создания папок теста: createdAfter не маскирует пометку
	if _, err := r.read(&Step{At: at}); err != nil {
		t.Fatal(err)
	}
	r.groups[rel].ioPSI.readAt = func([]byte, int64) (int, error) { return 0, syscall.ENODEV }
	if _, err := r.read(&Step{At: at.Add(time.Second)}); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(root, rel)); err != nil {
		t.Fatal(err)
	}
	if err := r.refresh(at.Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if len(r.gone) != 0 || r.groups[rel] != nil {
		t.Fatalf("removed path retained: gone=%v groups=%v", r.gone, r.groups)
	}
	if _, err := r.read(&Step{At: at.Add(3 * time.Second)}); err != nil {
		t.Fatalf("removed leaf read error: %v", err)
	}
}

// ENOENT у живого экземпляра (файла давления нет) — не замена: базу в учёт не сбрасывает и обход каждый проход не просит.
func TestCgroupMissingFileIsNotReplacement(t *testing.T) {
	root := t.TempDir()
	const rel = "user.slice/app.slice/service.scope"
	writeCgroupIOLeaf(t, root, rel, 100<<20)
	r := newCgroupReader(root, []string{"259:0"})
	defer r.close()
	at := time.Now().Add(time.Hour) // позже создания папок теста: createdAfter не маскирует пометку
	if _, err := r.read(&Step{At: at}); err != nil {
		t.Fatal(err)
	}
	r.groups[rel].ioPSI.readAt = func([]byte, int64) (int, error) { return 0, os.ErrNotExist }
	if _, err := r.read(&Step{At: at.Add(time.Second)}); err != nil {
		t.Fatal(err)
	}
	if len(r.gone) != 0 {
		t.Fatalf("ENOENT marked as replacement: %v", r.gone)
	}
	writeCgroupIOLeaf(t, root, rel, 101<<20)
	var got int64
	for pass := 2; pass <= 14; pass++ {
		step := Step{At: at.Add(time.Duration(pass) * time.Second)}
		if _, err := r.read(&step); err != nil {
			t.Fatal(err)
		}
		for _, item := range step.Cgroups {
			if item.Path == "/"+rel {
				got += item.ReadBytes
			}
		}
	}
	if got > 1<<20 {
		t.Fatalf("same instance counted from zero after ENOENT: %d bytes, want <= %d", got, 1<<20)
	}
}

// io.max предка пересоздан: ENODEV старого дескриптора — переоткрыть по пути в том же обращении и взять новый предел.
func TestCgroupIOMaxReopensAfterENODEV(t *testing.T) {
	root := t.TempDir()
	const parent, rel = "u.slice/evals.slice", "u.slice/evals.slice/a.scope"
	writeCgroupIOLeaf(t, root, rel, 0)
	writeFile(t, filepath.Join(root, parent, "io.max"), "259:0 rbps=80000000 wbps=max riops=max wiops=max\n")
	r := newCgroupReader(root, []string{"259:0"})
	defer r.close()
	at := time.Now()
	pressure := func(n int) { // предел читается только у листа с ростом io full
		writeFile(t, filepath.Join(root, rel, "io.pressure"), "some avg10=0 total=0\nfull avg10=0 total="+strconv.Itoa(1000*n)+"\n")
	}
	if _, err := r.read(&Step{At: at}); err != nil {
		t.Fatal(err)
	}
	pressure(1)
	if _, err := r.read(&Step{At: at.Add(time.Second)}); err != nil {
		t.Fatal(err)
	}
	f := r.capFiles[parent]
	if f == nil || f.f == nil {
		t.Fatalf("io.max of %s not cached: %v", parent, r.capFiles)
	}
	writeFile(t, filepath.Join(root, parent, "io.max"), "259:0 rbps=30000000 wbps=max riops=max wiops=max\n")
	old := f.f
	f.readAt = func([]byte, int64) (int, error) {
		f.readAt = nil // старый экземпляр отвечает ENODEV один раз; дальше — настоящий pread нового дескриптора
		return 0, syscall.ENODEV
	}
	pressure(2)
	step := Step{At: at.Add(2 * time.Second)}
	if _, err := r.read(&step); err != nil {
		t.Fatal(err)
	}
	if f.f == old || f.f == nil {
		t.Fatal("io.max descriptor was not reopened")
	}
	found := false
	for _, item := range step.Cgroups {
		if item.Path == "/"+rel {
			found = true
			if item.Cap != (Cap{Path: "/" + parent, RBps: 30_000_000}) {
				t.Fatalf("cap after ENODEV = %+v", item.Cap)
			}
		}
	}
	if !found {
		t.Fatalf("leaf %s missing from step: %+v", rel, step.Cgroups)
	}
}
