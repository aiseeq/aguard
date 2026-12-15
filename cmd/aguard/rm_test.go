package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestValidateRMPathRestrictions(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"/", home, filepath.Dir(home)} {
		if _, err := validateRMPath(p, home, os.Getuid()); err == nil {
			t.Errorf("validateRMPath(%q) succeeded", p)
		}
	}
	outside := "/etc/passwd"
	if _, err := validateRMPath(outside, home, os.Getuid()); err == nil {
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
	var output bytes.Buffer
	a := &app{home: home, uid: os.Getuid(), cfgPath: filepath.Join(t.TempDir(), "missing.toml"), out: &output}
	if err := a.rmCmd(context.Background(), []string{root}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(root); !os.IsNotExist(err) {
		t.Fatalf("root remains: %v", err)
	}
	for _, want := range []string{"Удалено файлов: 1", "байт: 7", "порций: 1"} {
		if !strings.Contains(output.String(), want) {
			t.Errorf("output missing %q: %s", want, output.String())
		}
	}
}
