package main

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/queue"
	"github.com/aiseeq/akit/v2/proc"
	"github.com/aiseeq/akit/v2/session"
)

func queuePauseWorld(t *testing.T, now time.Time, free bool) (*queueBench, session.Info, fakeJudge) {
	t.Helper()
	b := newQueueBench(t, `[{"repo":"p","slug":"x","status":"открыт","prio":"MED","title":"work item","back":"lead","path":"docs/tasks/20261221-0700-MED-x.md"}]`, `[]`)
	b.a.log = slog.New(slog.NewTextHandler(b.a.out, nil))
	b.c.Queue.Paused = filepath.Join(b.dir, "paused")
	b.c.Queue.GitRoots = []string{filepath.Join(b.dir, "git")}
	b.c.Queue.Mode = queue.ModeLog
	b.a.projects = filepath.Join(b.dir, "projects")
	project := filepath.Join(b.dir, "git", "p")
	if err := os.MkdirAll(filepath.Join(project, "docs", "tasks"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(project, "docs", "tasks", "20261221-0700-MED-x.md"), []byte("task\n"), 0600); err != nil {
		t.Fatal(err)
	}
	tk := filepath.Join(b.dir, "tk-pause")
	tkBody := "#!/bin/sh\nif [ \"$1\" = next ]; then printf '%s\\n' '{\"source\":\"local\",\"path\":\"docs/tasks/20261221-0700-MED-x.md\",\"slug\":\"x\",\"prio\":\"MED\",\"status\":\"открыт\"}'; exit 0; fi\nfor arg in \"$@\"; do if [ \"$arg\" = --root ]; then cat " + filepath.Join(b.dir, "git.json") + "; exit 0; fi; done\ncase \"$PWD\" in " + filepath.Join(b.dir, "git") + "/*) cat " + filepath.Join(b.dir, "git.json") + " ;; *) cat " + filepath.Join(b.dir, "docs.json") + " ;; esac\n"
	if err := os.WriteFile(tk, []byte(tkBody), 0700); err != nil {
		t.Fatal(err)
	}
	b.c.Queue.Tk = tk
	if err := os.MkdirAll(b.a.reg.Dir, 0700); err != nil {
		t.Fatal(err)
	}
	stat, err := proc.ReadStat("/proc", os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	in := session.Info{Name: "lead", Pid: os.Getpid(), ProcStart: stat.Start, SessionID: "queue-pause-test-session", Cwd: project}
	b.a.reg.ProcRoot = "/proc"
	data, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(b.a.reg.Dir, "session.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
	// Registry filenames are pid based.
	if err := os.Rename(filepath.Join(b.a.reg.Dir, "session.json"), filepath.Join(b.a.reg.Dir, strconv.Itoa(in.Pid)+".json")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(b.a.projects, 0700); err != nil {
		t.Fatal(err)
	}
	b.a.queueWorkers = func() ([]string, error) { return nil, nil }
	judge := fakeJudge{free: true, wakeFree: free}
	return b, in, judge
}

func putQueuePause(t *testing.T, b *queueBench, in session.Info, at, until time.Time, now time.Time) queue.Pause {
	t.Helper()
	if _, err := queue.PauseMaster(b.c.Queue.Paused, in, "закончить начатое", until, at); err != nil {
		t.Fatal(err)
	}
	rows, _, err := queue.PausedRows(b.c.Queue.Paused)
	if err != nil || len(rows) != 1 {
		t.Fatalf("pause rows=%+v err=%v", rows, err)
	}
	return rows[0]
}

func queuePauseCommandWorld(t *testing.T) (*queueBench, session.Info) {
	t.Helper()
	now := time.Now()
	b, in, _ := queuePauseWorld(t, now, false)
	b.a.cfgPath = filepath.Join(b.dir, "config.toml")
	config := "[queue]\npaused = \"" + b.c.Queue.Paused + "\"\n"
	if err := os.WriteFile(b.a.cfgPath, []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	return b, in
}

func TestQueuePauseCommandRequiresLiveMasterAndPreservesFile(t *testing.T) {
	b, in := queuePauseCommandWorld(t)
	if err := os.Remove(filepath.Join(b.a.reg.Dir, strconv.Itoa(in.Pid)+".json")); err != nil {
		t.Fatal(err)
	}
	err := b.a.queueCmd(context.Background(), []string{"pause", "--by", "lead", "--reason", "finish current work"})
	if err == nil {
		t.Fatal("pause без живой сессии прошёл")
	}
	if _, err := os.Stat(b.c.Queue.Paused); !os.IsNotExist(err) {
		t.Fatalf("файл пауз создан: stat err=%v", err)
	}
}

func TestQueuePauseCommandUntilRejectsPastAndStoresFuture(t *testing.T) {
	b, _ := queuePauseCommandWorld(t)
	original := []byte("# keep bytes\n")
	if err := os.WriteFile(b.c.Queue.Paused, original, 0600); err != nil {
		t.Fatal(err)
	}
	err := b.a.queueCmd(context.Background(), []string{"pause", "--by", "lead", "--reason", "finish current work", "--until", "30m"})
	if err == nil {
		t.Fatal("прошедший срок 30m прошёл")
	}
	got, err := os.ReadFile(b.c.Queue.Paused)
	if err != nil || string(got) != string(original) {
		t.Fatalf("прошедший срок изменил файл: %q err=%v", got, err)
	}
	future := time.Now().Add(time.Hour).Truncate(time.Second)
	err = b.a.queueCmd(context.Background(), []string{"pause", "--by", "lead", "--reason", "finish current work", "--until", future.Format(time.RFC3339)})
	if err != nil {
		t.Fatal(err)
	}
	rows, problems, err := queue.PausedRows(b.c.Queue.Paused)
	got, readErr := os.ReadFile(b.c.Queue.Paused)
	if err != nil || readErr != nil || len(problems) != 0 || len(rows) != 1 || !rows[0].Until.Equal(future) || !strings.HasPrefix(string(got), string(original)) {
		t.Fatalf("срок не записан: rows=%+v problems=%v err=%v", rows, problems, err)
	}
}

func TestQueuePausedCommandShowsDeadlineAndNoDeadline(t *testing.T) {
	b, in := queuePauseCommandWorld(t)
	now := time.Now().Truncate(time.Second)
	deadline := now.Add(time.Hour)
	putQueuePause(t, b, in, now, deadline, now)
	if err := b.a.queueCmd(context.Background(), []string{"paused"}); err != nil {
		t.Fatal(err)
	}
	if got := b.a.out.(*strings.Builder).String(); !strings.Contains(got, "до "+deadline.Local().Format("02.01 15:04")) {
		t.Fatalf("queue paused не показал срок: %s", got)
	}
	if _, err := queue.PauseMaster(b.c.Queue.Paused, in, "finish current work", time.Time{}, now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	b.a.out = &strings.Builder{}
	if err := b.a.queueCmd(context.Background(), []string{"paused"}); err != nil {
		t.Fatal(err)
	}
	if got := b.a.out.(*strings.Builder).String(); !strings.Contains(got, "до конца начатого") {
		t.Fatalf("queue paused не показал паузу без срока: %s", got)
	}
}

func TestQueueNoticesPauseEndsOnlyWhenWakeFree(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	b, in, judge := queuePauseWorld(t, now, false)
	putQueuePause(t, b, in, now.Add(-time.Minute), time.Time{}, now)
	if err := b.a.queueNotices(context.Background(), b.c, judge, false, now); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(b.a.out.(*strings.Builder).String(), "есть работа: tk next") {
		t.Fatal("письмо будильника прошло при действующей паузе")
	}
	if rows, _, _ := queue.PausedRows(b.c.Queue.Paused); len(rows) != 1 {
		t.Fatalf("busy master pause removed: %+v", rows)
	}
	judge.wakeFree = true
	if err := b.a.queueNotices(context.Background(), b.c, judge, false, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if rows, _, _ := queue.PausedRows(b.c.Queue.Paused); len(rows) != 0 {
		t.Fatalf("free master pause remains: %+v", rows)
	}
	if !strings.Contains(b.a.out.(*strings.Builder).String(), "есть работа: tk next") {
		t.Fatal("после снятия паузы письмо будильника не появилось в том же проходе")
	}
}

func TestSettleQueuePausesLogsRemovalReason(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	b, in, _ := queuePauseWorld(t, now, false)
	var logs strings.Builder
	b.a.log = slog.New(slog.NewTextHandler(&logs, nil))
	pause := putQueuePause(t, b, in, now.Add(-time.Minute), time.Time{}, now)
	paused := b.a.settleQueuePauses(b.c.Queue.Paused, map[string]queue.Pause{in.Name: pause}, map[string]session.Info{in.Name: in}, func(string) bool { return false }, false, now)
	if !paused[in.Name] || logs.Len() != 0 {
		t.Fatalf("действующая пауза: paused=%v журнал=%q", paused, logs.String())
	}
	logs.Reset()
	paused = b.a.settleQueuePauses(b.c.Queue.Paused, map[string]queue.Pause{in.Name: pause}, map[string]session.Info{in.Name: in}, func(string) bool { return true }, false, now)
	if paused[in.Name] || !strings.Contains(logs.String(), in.Name) || !strings.Contains(logs.String(), "свобод") {
		t.Fatalf("снятие паузы не записано с мастером и причиной: paused=%v журнал=%q", paused, logs.String())
	}
}

func TestQueueNoticesDuplicatePauseRowsRemovedTogether(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	b, in, judge := queuePauseWorld(t, now, true)
	first := in.Name + "\t" + now.Add(-2*time.Minute).Format(time.RFC3339Nano) + "\tfirst\t-\t" + strconv.Itoa(in.Pid) + "\t" + in.ProcStart
	legacy := in.Name + "\t" + now.Add(-time.Minute).Format(time.RFC3339Nano) + "\tlegacy reason"
	if err := os.WriteFile(b.c.Queue.Paused, []byte(first+"\n"+legacy+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := b.a.queueNotices(context.Background(), b.c, judge, false, now); err != nil {
		t.Fatal(err)
	}
	rows, _, err := queue.PausedRows(b.c.Queue.Paused)
	if err != nil || len(rows) != 0 {
		t.Fatalf("duplicate pause rows remain: %+v err=%v", rows, err)
	}
	if !strings.Contains(b.a.out.(*strings.Builder).String(), "есть работа: tk next") {
		t.Fatal("wake letter missing in pass that removed duplicate pauses")
	}
}

func TestQueueNoticesDuplicatePauseReplacementStaysPaused(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	b, in, judge := queuePauseWorld(t, now, true)
	first := in.Name + "\t" + now.Add(-2*time.Minute).Format(time.RFC3339Nano) + "\tfirst\t-\t" + strconv.Itoa(in.Pid) + "\t" + in.ProcStart
	last := in.Name + "\t" + now.Add(-time.Minute).Format(time.RFC3339Nano) + "\tlast reason"
	if err := os.WriteFile(b.c.Queue.Paused, []byte(first+"\n"+last+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	b.a.queueRemovePause = func(path string, snapshot queue.Pause) (bool, error) {
		replacement := in.Name + "\t" + now.Format(time.RFC3339Nano) + "\tnew reason"
		if err := os.WriteFile(path, []byte(first+"\n"+replacement+"\n"), 0600); err != nil {
			return false, err
		}
		return queue.RemovePauseSnapshot(path, snapshot)
	}
	if err := b.a.queueNotices(context.Background(), b.c, judge, false, now); err != nil {
		t.Fatal(err)
	}
	rows, _, err := queue.PausedRows(b.c.Queue.Paused)
	if err != nil || len(rows) != 2 || rows[0].Raw != first || rows[1].Reason != "new reason" {
		t.Fatalf("replacement rows changed: %+v err=%v", rows, err)
	}
	if strings.Contains(b.a.out.(*strings.Builder).String(), "есть работа: tk next") {
		t.Fatal("wake letter passed while replacement pause remained")
	}
}

func TestQueueNoticesPauseUntilAndLegacy(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	t.Run("until", func(t *testing.T) {
		b, in, judge := queuePauseWorld(t, now, true)
		putQueuePause(t, b, in, now.Add(-time.Minute), now.Add(time.Minute), now)
		if err := b.a.queueNotices(context.Background(), b.c, judge, false, now); err != nil {
			t.Fatal(err)
		}
		if rows, _, _ := queue.PausedRows(b.c.Queue.Paused); len(rows) != 1 {
			t.Fatalf("пауза снята до срока: %+v", rows)
		}
		if strings.Contains(b.a.out.(*strings.Builder).String(), "есть работа: tk next") {
			t.Fatal("wake letter passed before deadline")
		}
		if err := b.a.queueNotices(context.Background(), b.c, judge, false, now.Add(2*time.Minute)); err != nil {
			t.Fatal(err)
		}
		if rows, _, _ := queue.PausedRows(b.c.Queue.Paused); len(rows) != 0 {
			t.Fatalf("пауза осталась после срока: %+v", rows)
		}
		if !strings.Contains(b.a.out.(*strings.Builder).String(), "есть работа: tk next") {
			t.Fatal("wake letter missing in pass after deadline")
		}
	})
	t.Run("legacy", func(t *testing.T) {
		b, _, judge := queuePauseWorld(t, now, true)
		if err := os.WriteFile(b.c.Queue.Paused, []byte("lead\t"+now.Format(time.RFC3339Nano)+"\tстарый формат\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := b.a.queueNotices(context.Background(), b.c, judge, false, now); err != nil {
			t.Fatal(err)
		}
		if rows, _, _ := queue.PausedRows(b.c.Queue.Paused); len(rows) != 0 {
			t.Fatalf("старая пауза не снята первым проходом: %+v", rows)
		}
	})
}

func TestQueueNoticesPauseHoldsWithoutLiveMasterAndEndsOnNewPID(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	t.Run("master not live", func(t *testing.T) {
		b, in, judge := queuePauseWorld(t, now, true)
		putQueuePause(t, b, in, now.Add(-time.Minute), time.Time{}, now)
		if err := os.Remove(filepath.Join(b.a.reg.Dir, strconv.Itoa(in.Pid)+".json")); err != nil {
			t.Fatal(err)
		}
		if err := b.a.queueNotices(context.Background(), b.c, judge, false, now); err != nil {
			t.Fatal(err)
		}
		if rows, _, _ := queue.PausedRows(b.c.Queue.Paused); len(rows) != 1 {
			t.Fatalf("пауза снята при мёртвом мастере: %+v", rows)
		}
	})
	t.Run("pid changed", func(t *testing.T) {
		b, in, judge := queuePauseWorld(t, now, false)
		putQueuePause(t, b, in, now, time.Time{}, now)
		if err := os.Remove(filepath.Join(b.a.reg.Dir, strconv.Itoa(in.Pid)+".json")); err != nil {
			t.Fatal(err)
		}
		pid := os.Getppid()
		stat, err := proc.ReadStat("/proc", pid)
		if err != nil {
			t.Fatal(err)
		}
		restarted := session.Info{Name: in.Name, Pid: pid, ProcStart: stat.Start, SessionID: "new-console-session", Cwd: in.Cwd}
		data, err := json.Marshal(restarted)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(b.a.reg.Dir, strconv.Itoa(pid)+".json"), data, 0600); err != nil {
			t.Fatal(err)
		}
		if err := b.a.queueNotices(context.Background(), b.c, judge, false, now); err != nil {
			t.Fatal(err)
		}
		if rows, _, _ := queue.PausedRows(b.c.Queue.Paused); len(rows) != 0 {
			t.Fatalf("пауза пережила смену PID: %+v", rows)
		}
	})
	t.Run("procStart changed with same pid", func(t *testing.T) {
		b, in, judge := queuePauseWorld(t, now, false)
		inPaused := in
		inPaused.ProcStart = "old-proc-start"
		if _, err := queue.PauseMaster(b.c.Queue.Paused, inPaused, "finish current work", time.Time{}, now); err != nil {
			t.Fatal(err)
		}
		if err := b.a.queueNotices(context.Background(), b.c, judge, false, now); err != nil {
			t.Fatal(err)
		}
		if rows, _, _ := queue.PausedRows(b.c.Queue.Paused); len(rows) != 0 {
			t.Fatalf("пауза пережила смену procStart при том же PID: %+v", rows)
		}
	})
	t.Run("until survives console restart", func(t *testing.T) {
		b, in, judge := queuePauseWorld(t, now, true)
		inPaused := in
		inPaused.ProcStart = "old-proc-start"
		if _, err := queue.PauseMaster(b.c.Queue.Paused, inPaused, "до 18:00", now.Add(time.Hour), now); err != nil {
			t.Fatal(err)
		}
		if err := b.a.queueNotices(context.Background(), b.c, judge, false, now); err != nil {
			t.Fatal(err)
		}
		if rows, _, _ := queue.PausedRows(b.c.Queue.Paused); len(rows) != 1 {
			t.Fatalf("срок пользователя снят перезапуском консоли: %+v", rows)
		}
		if strings.Contains(b.a.out.(*strings.Builder).String(), "есть работа: tk next") {
			t.Fatal("wake letter passed before user's deadline after restart")
		}
	})
	t.Run("expired until without live master", func(t *testing.T) {
		b, in, judge := queuePauseWorld(t, now, true)
		putQueuePause(t, b, in, now.Add(-2*time.Hour), now.Add(-time.Hour), now.Add(-2*time.Hour))
		if err := os.Remove(filepath.Join(b.a.reg.Dir, strconv.Itoa(in.Pid)+".json")); err != nil {
			t.Fatal(err)
		}
		if err := b.a.queueNotices(context.Background(), b.c, judge, false, now); err != nil {
			t.Fatal(err)
		}
		if rows, _, _ := queue.PausedRows(b.c.Queue.Paused); len(rows) != 0 {
			t.Fatalf("истёкшая пауза осталась у не живого мастера: %+v", rows)
		}
	})
	t.Run("new daemon keeps pause while master busy", func(t *testing.T) {
		b, in, judge := queuePauseWorld(t, now, false)
		putQueuePause(t, b, in, now.Add(-time.Minute), time.Time{}, now)
		restarted := *b.a
		restarted.out = &strings.Builder{}
		restarted.log = slog.New(slog.NewTextHandler(restarted.out, nil))
		b2 := *b
		b2.a = &restarted
		if err := b2.a.queueNotices(context.Background(), b2.c, judge, false, now); err != nil {
			t.Fatal(err)
		}
		if rows, _, _ := queue.PausedRows(b2.c.Queue.Paused); len(rows) != 1 {
			t.Fatalf("пауза снята после рестарта демона при занятом мастере: %+v", rows)
		}
		if strings.Contains(restarted.out.(*strings.Builder).String(), "есть работа: tk next") {
			t.Fatal("wake letter passed after daemon restart while pause held")
		}
	})
}

func TestQueueNoticesPauseRemovalErrorAndReplacementStayPaused(t *testing.T) {
	for _, replace := range []bool{false, true} {
		t.Run(map[bool]string{false: "error", true: "replacement"}[replace], func(t *testing.T) {
			now := time.Now().Truncate(time.Second)
			b, in, judge := queuePauseWorld(t, now, true)
			old := putQueuePause(t, b, in, now.Add(-time.Minute), time.Time{}, now)
			b.a.queueRemovePause = func(path string, snapshot queue.Pause) (bool, error) {
				if replace {
					if _, err := queue.PauseMaster(path, in, "новая пауза", time.Time{}, now.Add(time.Second)); err != nil {
						return false, err
					}
					return queue.RemovePauseSnapshot(path, snapshot)
				}
				return false, errors.New("test remove failed")
			}
			if err := b.a.queueNotices(context.Background(), b.c, judge, false, now); err != nil {
				t.Fatal(err)
			}
			rows, _, err := queue.PausedRows(b.c.Queue.Paused)
			if err != nil || len(rows) != 1 {
				t.Fatalf("snapshot=%+v rows=%+v err=%v", old, rows, err)
			}
			if replace && !strings.Contains(rows[0].Reason, "новая пауза") {
				t.Fatalf("replacement lost: %+v", rows)
			}
			if strings.Contains(b.a.out.(*strings.Builder).String(), "есть работа: tk next") {
				t.Fatal("wake letter passed after failed or stale pause removal")
			}
		})
	}
}

func TestQueueNoticesDryRunDoesNotChangePauseBytes(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	b, in, judge := queuePauseWorld(t, now, true)
	putQueuePause(t, b, in, now.Add(-time.Minute), time.Time{}, now)
	before, err := os.ReadFile(b.c.Queue.Paused)
	if err != nil {
		t.Fatal(err)
	}
	if err := b.a.queueNotices(context.Background(), b.c, judge, true, now); err != nil {
		t.Fatal(err)
	}
	after, err := os.ReadFile(b.c.Queue.Paused)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(before) {
		t.Fatalf("dry-run changed pause bytes: %q => %q", before, after)
	}
	if !strings.Contains(b.a.out.(*strings.Builder).String(), "снял бы: закончить начатое") {
		t.Fatal(b.a.out)
	}
}
