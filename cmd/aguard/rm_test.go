package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/aiseeq/aguard/internal/prune"
)

func TestValidateRMPathRestrictions(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"/", home, filepath.Dir(home)} {
		if _, err := validateRMPath(p, home); err == nil {
			t.Errorf("validateRMPath(%q) succeeded", p)
		}
	}
	outside := "/etc/passwd"
	if _, err := validateRMPath(outside, home); err == nil {
		t.Errorf("outside path %q succeeded", outside)
	}
}

func TestRMCommandRemovesOwnedTempTree(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	root, err := os.MkdirTemp("/tmp", "aguard-rm-test-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(root)
	leaf := filepath.Join(root, "child", "file")
	if err := os.MkdirAll(filepath.Dir(leaf), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(leaf, []byte("payload"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(leaf, 0o600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(leaf)
	if err != nil {
		t.Fatal(err)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		t.Fatal("file stat has no syscall data")
	}
	wantBytes := int64(stat.Blocks) * 512
	var output bytes.Buffer
	a := &app{home: home, uid: os.Getuid(), cfgPath: filepath.Join(t.TempDir(), "missing.toml"), out: &output}
	if err := a.rmCmd(context.Background(), []string{root}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(root); !os.IsNotExist(err) {
		t.Fatalf("root remains: %v", err)
	}
	for _, want := range []string{"Итог: удалено файлов 1", fmt.Sprintf("байт %d", wantBytes), "порций 1"} {
		if !strings.Contains(output.String(), want) {
			t.Errorf("output missing %q: %s", want, output.String())
		}
	}
}

func TestValidateRMPathResolvesSymlinkBeforeDotDot(t *testing.T) {
	home := t.TempDir()
	root := t.TempDir()
	link := filepath.Join(home, "link")
	if err := os.Mkdir(filepath.Join(root, "nested"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "nested"), link); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "victim"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "victim"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	p, err := validateRMPath(link+string(filepath.Separator)+".."+string(filepath.Separator)+"victim", home)
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(root, "victim"); p != want {
		t.Fatalf("resolved path = %q, want %q", p, want)
	}
}

func TestValidateRMPathRejectsKernelENOTDIRPaths(t *testing.T) {
	home := t.TempDir()
	regular := filepath.Join(home, "regular")
	if err := os.WriteFile(regular, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	x := filepath.Join(home, "x")
	if err := os.WriteFile(x, []byte("also keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{regular + string(filepath.Separator) + ".." + string(filepath.Separator) + "x", x + string(filepath.Separator)} {
		if _, err := validateRMPath(path, home); err == nil {
			t.Errorf("validateRMPath(%q) succeeded", path)
		}
	}
	for _, path := range []string{regular, x} {
		if _, err := os.Stat(path); err != nil {
			t.Errorf("path was removed or changed: %s: %v", path, err)
		}
	}
}

func TestRMRejectsDotAndDotDotFinalComponents(t *testing.T) {
	home := t.TempDir()
	proj := filepath.Join(home, "proj", "sub")
	if err := os.MkdirAll(proj, 0o700); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(home, "target")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(target, "keep"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(home, "link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	// «.» и «./» — относительно текущего каталога: без перехода это был бы каталог пакета в исходном
	// дереве, и сломанная защита удалила бы исходники (ревью раунда 5).
	t.Chdir(proj)
	for _, arg := range []string{".", "./", proj + "/..", link + "/."} {
		t.Run(arg, func(t *testing.T) {
			a, _ := reviewApp(t, home)
			if err := a.rmCmd(context.Background(), []string{arg}); err == nil {
				t.Fatalf("rm %q succeeded", arg)
			}
		})
	}
	if _, err := os.Stat(filepath.Join(target, "keep")); err != nil {
		t.Fatalf("link target was changed: %v", err)
	}
	if _, err := os.Stat(proj); err != nil {
		t.Fatalf("current directory was removed: %v", err)
	}
}

func TestRMSymlinkOutsideAndLoopRemoveLinkOnly(t *testing.T) {
	home := t.TempDir()
	outside := t.TempDir()
	keep := filepath.Join(outside, "keep")
	if err := os.WriteFile(keep, []byte("safe"), 0o600); err != nil {
		t.Fatal(err)
	}
	outsideLink := filepath.Join(home, "outside-link")
	if err := os.Symlink(outside, outsideLink); err != nil {
		t.Fatal(err)
	}
	loop := filepath.Join(home, "loop")
	if err := os.Symlink(loop, loop); err != nil {
		t.Fatal(err)
	}
	a, _ := reviewApp(t, home)
	if err := a.rmCmd(context.Background(), []string{outsideLink, loop}); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{outsideLink, loop} {
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Errorf("link remains at %s: %v", path, err)
		}
	}
	if got, err := os.ReadFile(keep); err != nil || string(got) != "safe" {
		t.Fatalf("outside link target changed: %q, %v", got, err)
	}
}

// closedTree — дерево, какое оставляют тесты на отказ доступа: каталоги без чтения и обхода на нескольких уровнях.
func closedTree(t *testing.T, root string, modes ...os.FileMode) {
	t.Helper()
	dirs := []string{root}
	for i := range modes {
		dirs = append(dirs, filepath.Join(dirs[i], fmt.Sprintf("level-%d", i)))
	}
	if err := os.MkdirAll(dirs[len(dirs)-1], 0o700); err != nil {
		t.Fatal(err)
	}
	for _, dir := range dirs {
		if err := os.WriteFile(filepath.Join(dir, "file"), []byte("payload"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for i := len(modes) - 1; i >= 0; i-- {
		if err := os.Chmod(dirs[i+1], modes[i]); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { // что не удалено, должно убираться за тестом
		for _, dir := range dirs {
			if err := os.Chmod(dir, 0o700); err != nil && !os.IsNotExist(err) {
				t.Error(err)
			}
		}
	})
}

func TestRMCommandRemovesOwnClosedDirs(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		modes []os.FileMode
	}{
		{"0000 на двух уровнях", []os.FileMode{0, 0}},
		{"только чтение, без обхода", []os.FileMode{0o400}},
		{"только обход, без чтения", []os.FileMode{0o100}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, err := os.MkdirTemp("/tmp", "aguard-rm-test-")
			if err != nil {
				t.Fatal(err)
			}
			closedTree(t, root, tc.modes...)
			var output bytes.Buffer
			a := &app{home: home, uid: os.Getuid(), cfgPath: filepath.Join(t.TempDir(), "missing.toml"), out: &output}
			if err := a.rmCmd(context.Background(), []string{root}); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Lstat(root); !os.IsNotExist(err) {
				t.Fatalf("root remains: %v", err)
			}
			if want := fmt.Sprintf("удалено файлов %d,", len(tc.modes)+1); !strings.Contains(output.String(), want) || !strings.Contains(output.String(), "ошибок 0") {
				t.Fatalf("итог без %q: %s", want, output.String())
			}
		})
	}
}

// Права меняются только у своего закрытого каталога: чужой uid и запрет одной записи остаются отказом, режим цел.
func TestRemoveOwnedTreeKeepsModeOnRefusal(t *testing.T) {
	for _, tc := range []struct {
		name string
		mode os.FileMode
		uid  int
		want error
	}{
		{"чужой uid", 0, os.Getuid() + 1, prune.ErrCandidateProtected},
		{"закрыт только на запись", 0o500, os.Getuid(), os.ErrPermission},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			closedTree(t, root, tc.mode)
			dir := filepath.Join(root, "level-0")
			if err := prune.RemoveOwnedTree(context.Background(), dir, tc.uid, nil); !errors.Is(err, tc.want) {
				t.Fatalf("ошибка %v, ждали %v", err, tc.want)
			}
			info, err := os.Lstat(dir)
			if err != nil || info.Mode().Perm() != tc.mode {
				t.Fatalf("каталог изменён: %v, err=%v", info, err)
			}
		})
	}
}

func TestRemoveOwnedTreeRejectsForeignUID(t *testing.T) {
	root := t.TempDir()
	file := filepath.Join(root, "foreign")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	err := prune.RemoveOwnedTree(context.Background(), file, os.Getuid()+1, nil)
	if !errors.Is(err, prune.ErrCandidateProtected) {
		t.Fatalf("foreign uid error = %v", err)
	}
	if _, err := os.Stat(file); err != nil {
		t.Fatalf("foreign file changed: %v", err)
	}
}
