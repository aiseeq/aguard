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
