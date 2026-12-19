package main

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/disk"
	"github.com/aiseeq/aguard/internal/ioroute"
	"github.com/aiseeq/akit/v2/session"
)

type ticketTestLogBuffer struct {
	sync.Mutex
	bytes.Buffer
}

func (b *ticketTestLogBuffer) Write(p []byte) (int, error) {
	b.Lock()
	defer b.Unlock()
	return b.Buffer.Write(p)
}

func (b *ticketTestLogBuffer) String() string {
	b.Lock()
	defer b.Unlock()
	return b.Buffer.String()
}

func TestClassTicketNoteDoesNotDirtyTrackedFile(t *testing.T) {
	for _, tracked := range []bool{true, false} {
		name := "outside index"
		if tracked {
			name = "tracked"
		}
		t.Run(name, func(t *testing.T) {
			a, _ := diskRouteApp(t)
			project := a.home
			if err := os.MkdirAll(filepath.Join(project, "tasks"), 0o700); err != nil {
				t.Fatal(err)
			}
			run := func(args ...string) {
				t.Helper()
				cmd := exec.Command("git", args...)
				cmd.Dir = project
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("git %v: %v: %s", args, err, out)
				}
			}
			run("init", "-q")
			run("config", "user.email", "test@example.invalid")
			run("config", "user.name", "Test")
			ticketPath := filepath.Join("tasks", "disk-grew.md")
			if err := os.WriteFile(filepath.Join(project, ticketPath), []byte("ticket\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if tracked {
				run("add", ticketPath)
				run("commit", "-qm", "ticket")
			}
			rows, err := json.Marshal([]tkRow{{Slug: "disk-grew", Status: "в работе", Path: ticketPath}})
			if err != nil {
				t.Fatal(err)
			}
			tk, calls := fakeTk(t, t.TempDir(), string(rows))
			if !tracked {
				tkDir := filepath.Dir(tk)
				quote := func(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'" }
				script := "#!/bin/sh\nif [ \"$1\" = ls ]; then cat " + quote(filepath.Join(tkDir, "ls.json")) + "; exit 0; fi\n" +
					"echo \"$PWD|$*\" >> " + quote(calls) + "\nprintf '\\n- %s\\n' \"$*\" >> \"$PWD/" + ticketPath + "\"\n"
				if err := os.WriteFile(tk, []byte(script), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			letters := liveNamed(t, a, "lead")
			err = a.classTicket(context.Background(), classTicket{watcher: "disk", owner: "lead", lead: "lead", tk: tk,
				base: "disk-grew", note: "заметка наблюдателя", count: 1, unit: "records"})
			if err != nil {
				t.Fatal(err)
			}
			status := exec.Command("git", "-C", project, "status", "--porcelain")
			out, err := status.Output()
			if err != nil {
				t.Fatal(err)
			}
			callLog, err := os.ReadFile(calls)
			if err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			}
			if tracked {
				if len(out) != 0 {
					t.Fatalf("git status --porcelain = %q", out)
				}
				if strings.Contains(string(callLog), "note disk-grew") {
					t.Fatalf("tk note unexpectedly called: %s", callLog)
				}
				select {
				case letter := <-letters["lead"]:
					if !strings.Contains(letter, "заметка наблюдателя") {
						t.Fatalf("letter = %q", letter)
					}
				case <-time.After(time.Second):
					t.Fatal("note letter was not delivered")
				}
			} else {
				if !strings.Contains(string(callLog), "note disk-grew заметка наблюдателя --by aguard") {
					t.Fatalf("tk note missing: %s", callLog)
				}
				body, err := os.ReadFile(filepath.Join(project, ticketPath))
				if err != nil {
					t.Fatal(err)
				}
				if !strings.Contains(string(body), "заметка наблюдателя") {
					t.Fatalf("ticket file did not receive note: %s", body)
				}
				select {
				case letter := <-letters["lead"]:
					t.Fatalf("unexpected letter: %q", letter)
				case <-time.After(20 * time.Millisecond):
				}
			}
		})
	}
}

func TestClassTicketNoteDeliveryFailureRetriesAndUsesTicketOwner(t *testing.T) {
	a, logBuf := diskRouteApp(t)
	project := a.home
	if err := os.MkdirAll(filepath.Join(project, "tasks"), 0o700); err != nil {
		t.Fatal(err)
	}
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = project
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	runGit("init", "-q")
	runGit("config", "user.email", "test@example.invalid")
	runGit("config", "user.name", "Test")
	if err := os.WriteFile(filepath.Join(project, "tasks/disk-grew.md"), []byte("ticket\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit("add", "tasks/disk-grew.md")
	runGit("commit", "-qm", "ticket")
	tk, calls := fakeTk(t, t.TempDir(), `[{"slug":"disk-grew","status":"в работе","path":"tasks/disk-grew.md"}]`)
	cfg := alertDiskConfig()
	cfg.Tk = tk
	owner := "missing-master"
	key := "disk-grew " + owner
	now := time.Now()
	rec := disk.Record{At: now, Kind: disk.KindGrew, Path: filepath.Join(project, ".cache/growing"), Bytes: 2 << 30, Delta: 1 << 30,
		Since: now.Add(-time.Hour), Owner: owner}
	ts := &disk.TicketState{Next: map[string]time.Time{}, Pending: map[string][]disk.Record{key: {rec}}}
	batch := disk.TicketBatch{Class: disk.TicketGrew, Owner: owner, Recs: []disk.Record{rec}}
	a.reg = session.Registry{Dir: filepath.Join(t.TempDir(), "empty-sessions"), ProcRoot: "/proc"}
	if !a.processDiskTicketBatch(t.Context(), &cfg, ts, &batch, now) {
		t.Fatal("failed delivery did not process the attempted batch")
	}
	if len(ts.Pending[key]) != 1 || !ts.Next[key].After(now) {
		t.Fatalf("failed delivery cleared pending finding: pending=%v next=%v", ts.Pending[key], ts.Next[key])
	}
	if !strings.Contains(logBuf.String(), `note="aguard disk: ещё 1:`) || !strings.Contains(logBuf.String(), "выросла на 1.0 ГБ") {
		t.Fatalf("journal omitted note text: %s", logBuf.String())
	}

	got := liveNamed(t, a, "missing-master", "lead")
	retryAt := ts.Next[key]
	ts.Next[key] = time.Time{} // истёк срок повтора
	retry := ts.Due(retryAt)[0]
	if !a.processDiskTicketBatch(t.Context(), &cfg, ts, &retry, retryAt) {
		t.Fatal("retry was not processed")
	}
	if len(ts.Pending[key]) != 0 {
		t.Fatalf("successful delivery left pending finding: %v", ts.Pending[key])
	}
	if msg := letter(t, got["lead"], "лиду — хозяину тикета после перенаправления"); !strings.Contains(msg, "выросла на 1.0 ГБ") {
		t.Fatalf("lead did not receive note: %s", msg)
	}
	noLetter(t, got["missing-master"], "исходному хозяину без папки")
	callLog, err := os.ReadFile(calls)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if strings.Contains(string(callLog), "note disk-grew") {
		t.Fatalf("tk note unexpectedly called for tracked ticket: %s", callLog)
	}
}

func TestIOTicketerRetriesTrackedTicketAfterDeliveryFailure(t *testing.T) {
	a, _ := diskRouteApp(t)
	var logBuf ticketTestLogBuffer
	a.log = slog.New(slog.NewTextHandler(&logBuf, nil))
	project := filepath.Join(a.home, "git", "dream")
	if err := os.MkdirAll(filepath.Join(project, "tasks"), 0o700); err != nil {
		t.Fatal(err)
	}
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = project
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	runGit("init", "-q")
	runGit("config", "user.email", "test@example.invalid")
	runGit("config", "user.name", "Test")
	if err := os.WriteFile(filepath.Join(project, "tasks/io-freeze-go.md"), []byte("ticket\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit("add", "tasks/io-freeze-go.md")
	runGit("commit", "-qm", "ticket")
	tk, calls := fakeTk(t, t.TempDir(), `[{"slug":"io-freeze-go","status":"в работе","path":"tasks/io-freeze-go.md"}]`)
	letters := liveNamed(t, a, "dream-master")
	registry := filepath.Join(a.reg.Dir, strconv.Itoa(os.Getpid())+".json")
	info, err := os.ReadFile(registry)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(registry); err != nil {
		t.Fatal(err)
	}
	c := ioroute.Case{Start: time.Now().Add(-time.Minute), End: time.Now(), DurMS: 3000, Owner: "dream-master", Class: "go", Text: "случай io"}
	tkr := &ioTicketer{a: a, queue: make(chan ioTicketJob, 1), retryAfter: 20 * time.Millisecond}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); tkr.run(ctx) }()
	tkr.add(ioTicketJob{owner: "dream-master", class: "go", cases: []ioroute.Case{c}, tk: tk, lead: "lead"})
	deadline := time.After(time.Second)
	for !strings.Contains(logBuf.String(), "письмо с заметкой не отправлено") {
		select {
		case <-deadline:
			t.Fatal("first delivery failure was not observed")
		case <-time.After(time.Millisecond):
		}
	}
	if err := os.WriteFile(registry, info, 0o600); err != nil {
		t.Fatal(err)
	}
	if msg := letter(t, letters["dream-master"], "повторное письмо io"); !strings.Contains(msg, "случай io") {
		t.Fatalf("letter omitted case note: %s", msg)
	}
	time.Sleep(50 * time.Millisecond)
	noLetter(t, letters["dream-master"], "после успешной доставки")
	b, err := os.ReadFile(calls)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "note io-freeze-go") {
		t.Fatalf("tracked ticket was written by tk: %s", b)
	}
	status := exec.Command("git", "-C", project, "status", "--porcelain")
	out, err := status.Output()
	if err != nil || len(out) != 0 {
		t.Fatalf("git status --porcelain = %q, err=%v", out, err)
	}
	cancel()
	<-done
}
