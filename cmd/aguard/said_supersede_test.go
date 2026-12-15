package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/said"
)

func TestSaidSupersedeCommand(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, ".claude"), 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, ".claude", "said.tsv")
	old := said.Entry{Time: time.Now().Add(-time.Hour), Session: "12345678-session", Name: "master", Project: "~/git/p", Scope: "~/git/p", Kind: said.KindDecision, Words: "пауза работа", Quote: "Пауза", Ref: "12345678:42"}
	if err := said.Append(path, []said.Entry{old}); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	a := &app{home: dir, cfgPath: filepath.Join(dir, "missing.toml"), out: &out}
	if err := a.saidCmd(context.Background(), []string{"supersede", "-ref", old.Ref, "-why", "разовая остановка"}); err != nil {
		t.Fatal(err)
	}
	entries, bad, err := said.Read(path)
	if err != nil || bad != 0 || len(entries) != 2 {
		t.Fatalf("read: %v bad=%d entries=%+v", err, bad, entries)
	}
	mark := entries[1]
	if mark.Supersedes != old.Ref || mark.Ref != "12345678:42#s1" || mark.Kind != said.KindDecision || mark.Words != "said-supersede служебная пометка" || !strings.Contains(mark.Quote, "запись 12345678:42 ошибочна. разовая остановка") {
		t.Fatalf("marker: %+v", mark)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
	fields := strings.Split(lines[2], "\t")
	if len(fields) != 10 || fields[8] != mark.Ref || fields[9] != old.Ref {
		t.Fatalf("prior fields: %q", lines[2])
	}
	if got := said.Candidates(entries, old.Scope, "пауза работа разовая остановка", old.Session, 10); len(got) != 0 {
		t.Fatalf("cancelled entry or marker in candidates: %+v", got)
	}
	before := string(data)
	for _, ref := range []string{"87654321:99", old.Ref} {
		if err := a.saidCmd(context.Background(), []string{"supersede", "-ref", ref, "-why", "ошибка"}); err == nil {
			t.Fatalf("ref %s: ожидалась ошибка", ref)
		}
	}
	data, err = os.ReadFile(path)
	if err != nil || string(data) != before {
		t.Fatalf("ошибка изменила файл: %v", err)
	}
}

func TestSaidSupersedeNoTrailingNewline(t *testing.T) {
	path := filepath.Join(t.TempDir(), "said.tsv")
	old := said.Entry{Time: time.Now(), Session: "12345678-session", Scope: "~", Kind: said.KindDecision, Ref: "12345678:1", Quote: "стоп"}
	if err := os.WriteFile(path, []byte(said.Header+"\n"+strings.TrimSuffix(old.Line(), "\n")), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := said.Supersede(path, old.Ref, "разовая команда"); err != nil {
		t.Fatal(err)
	}
	entries, bad, err := said.Read(path)
	if err != nil || bad != 0 || len(entries) != 2 || entries[1].Supersedes != old.Ref {
		t.Fatalf("entries=%+v bad=%d err=%v", entries, bad, err)
	}
}

func TestSaidSupersedeRefNamespace(t *testing.T) {
	path := filepath.Join(t.TempDir(), "said.tsv")
	first := said.Entry{Time: time.Now(), Session: "12345678-session", Scope: "~", Kind: said.KindDecision, Ref: "12345678:1", Quote: "стоп"}
	second := first
	second.Ref = "12345678:1#2" // реальная вторая находка классификатора
	if err := said.Append(path, []said.Entry{first, second}); err != nil {
		t.Fatal(err)
	}
	one, err := said.Supersede(path, first.Ref, "первое")
	if err != nil {
		t.Fatal(err)
	}
	two, err := said.Supersede(path, second.Ref, "второе")
	if err != nil {
		t.Fatal(err)
	}
	if one.Ref != "12345678:1#s1" || two.Ref != "12345678:1#s2" {
		t.Fatalf("refs: %q %q", one.Ref, two.Ref)
	}
	entries, bad, err := said.Read(path)
	if err != nil || bad != 0 || len(entries) != 4 || entries[2].Supersedes != first.Ref || entries[3].Supersedes != second.Ref {
		t.Fatalf("entries=%+v bad=%d err=%v", entries, bad, err)
	}
}
