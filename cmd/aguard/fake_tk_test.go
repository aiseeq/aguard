package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fakeTk — tk: ls отдаёт содержимое ls.json, остальные вызовы — строкой в calls.log (аргументы и stdin).
func fakeTk(t *testing.T, dir, lsJSON string) (tk, calls string) {
	t.Helper()
	tk, calls = filepath.Join(dir, "tk"), filepath.Join(dir, "calls.log")
	if err := os.WriteFile(filepath.Join(dir, "ls.json"), []byte(lsJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\nif [ \"$1\" = ls ]; then cat " + filepath.Join(dir, "ls.json") + "; exit 0; fi\n" +
		"echo \"$PWD|$*\" >> " + calls + "\nif [ \"$1\" = new ]; then cat >> " + calls + "; fi\n"
	if err := os.WriteFile(tk, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return tk, calls
}

// assertTkCalls — вызовы поддельного tk (fakeTk): want == nil — вызовов нет; иначе все want есть, ни одного not.
func assertTkCalls(t *testing.T, name, calls string, want, not []string) {
	t.Helper()
	b, err := os.ReadFile(calls)
	if want == nil {
		if err == nil {
			t.Fatalf("%s: лишний вызов tk:\n%s", name, b)
		}
		return
	}
	for _, w := range want {
		if !strings.Contains(string(b), w) {
			t.Fatalf("%s: нет %q в\n%s", name, w, b)
		}
	}
	for _, w := range not {
		if strings.Contains(string(b), w) {
			t.Fatalf("%s: лишнее %q в\n%s", name, w, b)
		}
	}
}
