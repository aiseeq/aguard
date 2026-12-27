package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/aiseeq/aguard/internal/activity"
)

func TestClassTicketSignalSecondStepOutcomes(t *testing.T) {
	for _, outcome := range []string{"noted", "tracked"} {
		t.Run(outcome, func(t *testing.T) {
			a, _ := diskRouteApp(t)
			letters := liveNamed(t, a, "lead")
			tk, calls := fakeTk(t, t.TempDir(), `[]`)
			path := filepath.Join(a.home, "docs/tasks/disk-grew.md")
			if err := os.WriteFile(filepath.Join(filepath.Dir(tk), "signal-text"), []byte(outcome+" disk-grew "+path+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := a.classTicket(context.Background(), classTicket{watcher: "disk", owner: "lead", lead: "lead", tk: tk,
				base: "disk-grew", note: "заметка", title: "Рост", count: 1, unit: "records",
				text: func(string, string) string { return "новая находка\n" }}); err != nil {
				t.Fatal(err)
			}
			b, err := os.ReadFile(calls)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Count(string(b), "|signal disk-grew") != 2 || !strings.Contains(string(b), "--text - --title Рост --prio MED --diff HUNT\nновая находка") {
				t.Fatalf("шаги tk signal:\n%s", b)
			}
			if outcome == "tracked" {
				if msg := letter(t, letters["lead"], "заметка для тикета, открытого во время создания"); !strings.Contains(msg, "заметка") {
					t.Fatalf("письмо: %s", msg)
				}
			} else {
				noLetter(t, letters["lead"], "заметка, записанная tk")
			}
		})
	}
}

func TestClassTicketSignalMalformedFirstResponseStops(t *testing.T) {
	for _, response := range []string{"", "mystery disk-grew /tmp/ticket.md", "none disk-grew", "none disk-grew docs/tasks/x.md"} {
		t.Run(strings.ReplaceAll(response, " ", "_"), func(t *testing.T) {
			a, _ := diskRouteApp(t)
			tk, calls := fakeTk(t, t.TempDir(), `[]`)
			if err := os.WriteFile(filepath.Join(filepath.Dir(tk), "signal-note"), []byte(response), 0o600); err != nil {
				t.Fatal(err)
			}
			err := a.classTicket(context.Background(), classTicket{watcher: "disk", owner: "lead", lead: "lead", tk: tk,
				base: "disk-grew", note: "заметка", title: "Рост", count: 1, unit: "records",
				text: func(string, string) string { return "новая находка\n" }})
			if err == nil || !strings.Contains(err.Error(), strings.TrimSpace(response)) {
				t.Fatalf("ошибка %v не содержит ответ %q", err, response)
			}
			b, readErr := os.ReadFile(calls)
			if readErr != nil {
				t.Fatal(readErr)
			}
			if strings.Count(string(b), "|signal disk-grew") != 1 || strings.Contains(string(b), "--text -") {
				t.Fatalf("после неверного ответа был лишний вызов:\n%s", b)
			}
		})
	}
}

func TestParseTkSignalAcceptsPathWithSpaces(t *testing.T) {
	got, ok := parseTkSignal("created disk-grew /tmp/project with spaces/tasks/ticket.md\n")
	if !ok || got.outcome != "created" || got.path != "/tmp/project with spaces/tasks/ticket.md" {
		t.Fatalf("разбор ответа: %+v, %v", got, ok)
	}
	if _, ok := parseTkSignal("noted disk-grew /tmp/ticket.md\ncreated other /tmp/other.md\n"); ok {
		t.Fatal("несколько строк приняты как ответ tk")
	}
}

// Сбой tk — ошибка с текстом его stderr: по нему видно, что чинить.
func TestClassTicketSignalFailureNamesReason(t *testing.T) {
	a, _ := diskRouteApp(t)
	tk := filepath.Join(t.TempDir(), "tk")
	if err := os.WriteFile(tk, []byte("#!/bin/sh\necho 'tk: нет папки docs/tasks' >&2\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	err := a.classTicket(context.Background(), classTicket{watcher: "disk", owner: "lead", lead: "lead", tk: tk,
		base: "disk-grew", note: "заметка", title: "Рост", count: 1, unit: "records",
		text: func(string, string) string { return "x\n" }})
	if err == nil || !strings.Contains(err.Error(), "нет папки docs/tasks") {
		t.Fatalf("ошибка без причины: %v", err)
	}
}

// tk с --text не завёл тикет и открытого не назвал — ошибка: молча потерянная находка осталась бы без тикета.
func TestClassTicketSignalNothingCreatedIsError(t *testing.T) {
	a, _ := diskRouteApp(t)
	tk, calls := fakeTk(t, t.TempDir(), `[]`)
	if err := os.WriteFile(filepath.Join(filepath.Dir(tk), "signal-text"), []byte("none\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	err := a.classTicket(context.Background(), classTicket{watcher: "disk", owner: "lead", lead: "lead", tk: tk,
		base: "disk-grew", note: "заметка", title: "Рост", count: 1, unit: "records",
		text: func(string, string) string { return "x\n" }})
	if err == nil {
		b, _ := os.ReadFile(calls)
		t.Fatalf("тикета нет, а ошибки нет:\n%s", b)
	}
}

// Учёт пишет исход и slug из ответа tk: номер серии виден в отчёте, а отсеянные находки в число не входят.
func TestClassTicketSignalActivity(t *testing.T) {
	for outcome, kind := range map[string]string{"created": "ticket_new", "noted": "ticket_note", "tracked": "ticket_note_letter"} {
		t.Run(outcome, func(t *testing.T) {
			a, _ := diskRouteApp(t)
			liveNamed(t, a, "lead")
			a.act = activity.New(filepath.Join(a.home, "act"), time.Now())
			tk, calls := fakeTk(t, t.TempDir(), `[{"slug":"disk-grew-2","status":"готово"}]`)
			prev := filepath.Join(a.home, "docs/tasks/disk-grew-2.md")
			if err := os.MkdirAll(filepath.Dir(prev), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(prev, []byte("# Рост\n\nСтатус: готово\n\n## Журнал\n- 2026-12-01 10:00 готово — lead\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			answer := outcome + " disk-grew-3 " + filepath.Join(a.home, "docs/tasks/disk-grew-3.md") + "\n"
			if err := os.WriteFile(filepath.Join(filepath.Dir(tk), "signal-text"), []byte(answer), 0o600); err != nil {
				t.Fatal(err)
			}
			text := func(string, string) string { return "новая находка\n" }
			if err := a.classTicket(context.Background(), classTicket{watcher: "disk", owner: "lead", lead: "lead", tk: tk,
				base: "disk-grew", note: "замет\x1bка", title: "Рост", count: 5, unit: "records", text: text,
				fresh: func(time.Time, string) (int64, func(string, string) string, string) {
					return 2, text, "три пути"
				}}); err != nil {
				t.Fatal(err)
			}
			if sent, err := os.ReadFile(calls); err != nil || !strings.Contains(string(sent), "замет\uFFFDка") || strings.Contains(string(sent), "\x1b") {
				t.Fatalf("tk получил %q, %v", sent, err)
			}
			if err := a.act.Flush(time.Now(), activityKeep); err != nil {
				t.Fatal(err)
			}
			got := map[string]string{}
			if _, err := activity.NewStore(filepath.Join(a.home, "act")).Read(time.Time{}, func(r *activity.Record) {
				got[r.Kind] = fmt.Sprintf("%s %s %d", r.What, r.Target, r.Max)
			}); err != nil {
				t.Fatal(err)
			}
			if got[kind] != "disk-grew-3 lead 2" || got["ticket_old_series"] != "disk-grew-2 lead 3" {
				t.Fatalf("учёт: %v, ждали %s", got, kind)
			}
		})
	}
}

// Имя файла с переводом строки, битым UTF-8 и очень длинная заметка не лишают находку тикета.
func TestNoteArg(t *testing.T) {
	if got := noteArg("рост ~/a\nb\tc\x1b/\xff\u2028; всё"); got != "рост ~/a\uFFFDb\tc\uFFFD/\uFFFD\uFFFD; всё" {
		t.Errorf("знаки: %q", got)
	}
	plain := "aguard disk: ещё 1: ~/папка (1 ГБ);"
	if got := noteArg(plain); got != plain {
		t.Errorf("обычная заметка изменилась: %q", got)
	}
	got := noteArg("я" + strings.Repeat("ab", 100_000))
	if len(got) > 33<<10 || !strings.HasSuffix(got, "… (обрезано)") {
		t.Errorf("длинная: %d байт", len(got))
	}
	if got := noteArg("a" + strings.Repeat("я", 100_000)); !utf8.ValidString(got) {
		t.Error("обрезана посреди буквы")
	}
}
