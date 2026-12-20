package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/bgtask"
	"github.com/aiseeq/akit/v2/proc"
	"github.com/aiseeq/akit/v2/session"
)

// Срок — у ожидания, а не у прогона: задача, которая дождалась и теперь работает, письма «сними» не получает.
func TestBgtaskWaitLetterOnlyWhileWaiting(t *testing.T) {
	const waitThenRun = "for i in $(seq 60); do [ -f ready ] && break; sleep 2; done; graft e2e -- a.spec.ts"
	script := filepath.Join(t.TempDir(), "series.sh")
	if err := os.WriteFile(script, []byte("until test -f x; do sleep 20; done\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	child := func(pid, ppid int, comm, args string) proc.Proc {
		return proc.Proc{Pid: pid, Ppid: ppid, Comm: comm, Args: args}
	}
	for _, tc := range []struct {
		name, command string
		children      []proc.Proc
		letter        bool
	}{
		{"цикл ещё ждёт", waitThenRun, []proc.Proc{child(510, 500, "sleep", "sleep 2")}, true},
		{"дождалась, идёт прогон", waitThenRun, []proc.Proc{child(510, 500, "graft", "graft e2e -- a.spec.ts")}, false},
		{"sleep внутри прогона", waitThenRun, []proc.Proc{child(510, 500, "graft", "graft e2e -- a.spec.ts"),
			child(511, 510, "bash", "bash serve.sh"), child(512, 511, "sleep", "sleep 5")}, false},
		{"между двумя sleep", waitThenRun, nil, false},
		{"sleep в скрипте прогона", "until test -f x; do sleep 20; done; bash -euo pipefail run-tests.sh",
			[]proc.Proc{child(510, 500, "bash", "bash -euo pipefail run-tests.sh"), child(511, 510, "sleep", "sleep 5")}, false},
		{"скрипт ожидания", "bash wait-ci.sh; graft merge w/x",
			[]proc.Proc{child(510, 500, "bash", "bash wait-ci.sh"), child(511, 510, "sleep", "sleep 30")}, true},
		{"вложенная оболочка с pipefail", "bash -euo pipefail -c 'until test -f x; do sleep 20; done'",
			[]proc.Proc{child(510, 500, "bash", "bash -euo pipefail -c until"), child(511, 510, "sleep", "sleep 20")}, true},
		{"ожидание в тексте скрипта", "bash " + script, []proc.Proc{child(510, 500, "bash", "bash "+script),
			child(511, 510, "sleep", "sleep 20")}, true},
		{"скрипт дождался и запустил прогон скриптом", "bash " + script, []proc.Proc{child(510, 500, "bash", "bash "+script),
			child(511, 510, "bash", "bash run-tests.sh"), child(512, 511, "sleep", "sleep 5")}, false},
		{"wfor, потом влитие", "wfor exit 4123 --timeout 30m; graft merge w/x",
			[]proc.Proc{child(510, 500, "wfor", "wfor exit 4123 --timeout 30m")}, true},
		{"worker wait", "worker wait 1219-1; graft merge w/x",
			[]proc.Proc{child(510, 500, "worker", "/home/alice/bin/worker wait 1219-1")}, true},
		{"после wfor идёт worker run", "wfor exit 4123; worker run --diff DO x",
			[]proc.Proc{child(510, 500, "worker", "worker run --diff DO wait")}, false},
		{"ожидание под timeout и вложенной оболочкой", "timeout 50m bash -c 'until test -f x; do sleep 20; done'",
			[]proc.Proc{child(510, 500, "timeout", "timeout 50m bash -c until"), child(511, 510, "bash", "bash -c until"),
				child(512, 511, "sleep", "sleep 20")}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logs strings.Builder
			a := bgtaskWaitApp(t, &logs, "/нет/сокета", tc.command, tc.children...)
			cfg := bgtask.Default()
			cfg.Mode = bgtask.ModeLog
			if err := a.bgtaskRound(&cfg, false); err != nil {
				t.Fatal(err)
			}
			if got := strings.Contains(logs.String(), "написал бы"); got != tc.letter {
				t.Fatalf("письмо = %v, ждали %v: %s", got, tc.letter, logs.String())
			}
		})
	}
}

// Между двумя sleep цикла ждущего процесса нет: решение откладывается до следующего прохода, а не теряется.
func TestBgtaskWaitMissedOnceIsJudgedAgain(t *testing.T) {
	var logs strings.Builder
	a := bgtaskWaitApp(t, &logs, "/нет/сокета", "until test -f x; do sleep 20; done")
	cfg := bgtask.Default()
	cfg.Mode = bgtask.ModeLog
	cfg.Quiet = 1 // вывод молчит: без отсрочки задача записалась бы как прогон, и письма не было бы никогда
	round := func() {
		t.Helper()
		if err := a.bgtaskRound(&cfg, false); err != nil {
			t.Fatal(err)
		}
	}
	round()
	if strings.Contains(logs.String(), "написал бы") || strings.Contains(logs.String(), "фоновый прогон") {
		t.Fatalf("решение принято без ждущего процесса: %s", logs.String())
	}
	snap, err := a.bgtaskSnapshot("", 0, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	snap.Procs[510] = &proc.Proc{Pid: 510, Ppid: bgtaskTaskPid, UID: 1000, Comm: "sleep", Args: "sleep 20"}
	round()
	if !strings.Contains(logs.String(), "написал бы") {
		t.Fatalf("ожидание пропущено насовсем: %s", logs.String())
	}
}

// Уведённая по таймауту команда, чей graft ждёт очереди или замка, молчит часами, но не зависла: вопроса «Нужна ли?
// TaskStop» нет, пока graft ждёт; допущен и молчит дальше — вопрос, как прежде (случай 20.12 00:45, тикет
// bgtask-stalled-in-graft-queue). Так же боец worker на переднем плане: печатает только итог, срок ставит сам (случай
// 20.12 03:59, тикет bgtask-stalled-worker-fg).
func TestBgtaskStalledAutoTaskInGraftQueueIsNotAsked(t *testing.T) {
	const queue = "/home/alice/.cache/graft/load.lock.queue.00000000000000216542.2196501501.lticket"
	child := func(pid, ppid int, comm, args string) proc.Proc {
		return proc.Proc{Pid: pid, Ppid: ppid, Comm: comm, Args: args}
	}
	for _, tc := range []struct {
		name     string
		children []proc.Proc
		open     map[int]string
		toFile   []int // вывод этих процессов — в свой файл (graft merge > log): в Task.Pids их нет
		broken   int   // у этого процесса дескриптор не читается: предупреждение, решение как без признака
		letter   bool
	}{
		{"graft в очереди тяжёлых", []proc.Proc{child(510, 500, "graft", "graft release v2.4.0")},
			map[int]string{510: queue}, nil, 0, false},
		{"graft ждёт замка репо", []proc.Proc{child(510, 500, "graft", "graft merge w/x")},
			map[int]string{510: "/home/alice/git/x/.git/graft.lock.2243835142.lwaiter"}, nil, 0, false},
		{"graft глубже, под скриптом", []proc.Proc{child(510, 500, "bash", "bash release.sh"),
			child(511, 510, "graft", "graft release v2.4.0")}, map[int]string{511: queue + " (deleted)"}, nil, 0, false},
		{"graft с выводом в файл", []proc.Proc{child(510, 500, "graft", "graft merge w/x")},
			map[int]string{510: queue}, []int{510}, 0, false},
		{"graft допущен и молчит", []proc.Proc{child(510, 500, "graft", "graft release v2.4.0")},
			map[int]string{510: "/home/alice/.cache/graft/load.lock.2759018562.admitted"}, nil, 0, true},
		{"без graft", []proc.Proc{child(510, 500, "make", "make release")}, nil, nil, 0, true},
		{"боец worker на переднем плане", []proc.Proc{child(510, 500, "worker",
			"/home/alice/bin/worker continue 1219-1839-tg --brief b.md --fg")}, nil, nil, 0, false},
		{"боец под скриптом и timeout", []proc.Proc{child(510, 500, "bash", "bash run.sh"), child(511, 510, "timeout",
			"timeout 2h worker run --brief b.md --dir w"), child(512, 511, "worker", "worker run --brief b.md --dir w")},
			nil, nil, 0, false},
		{"worker ask", []proc.Proc{child(510, 500, "worker", "worker ask --diff HUNT --msg-file q.md")}, nil, nil, 0, false},
		{"worker status — не прогон", []proc.Proc{child(510, 500, "worker", "worker status --all")}, nil, nil, 0, true},
		{"дескриптор graft не читается", []proc.Proc{child(510, 500, "graft", "graft release v2.4.0")}, nil, nil, 510, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logs strings.Builder
			a := bgtaskWaitApp(t, &logs, "/нет/сокета", "graft release v2.4.0", tc.children...)
			transcript := filepath.Join(session.ProjectsDir(a.home), "-home-alice", "s1.jsonl")
			data, err := os.ReadFile(transcript)
			if err != nil {
				t.Fatal(err)
			}
			auto := strings.Replace(string(data), `{"backgroundTaskId":"bwaitcfg"}`,
				`{"backgroundTaskId":"bwaitcfg","timedOutAfterMs":120000}`, 1)
			if auto == string(data) {
				t.Fatal("в транскрипте заготовки нет результата задачи")
			}
			if err := os.WriteFile(transcript, []byte(auto), 0o600); err != nil {
				t.Fatal(err)
			}
			for _, pid := range tc.toFile {
				fd1 := filepath.Join(a.procDir, fmt.Sprint(pid), "fd", "1")
				if err := os.Remove(fd1); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(filepath.Join(t.TempDir(), "merge.log"), fd1); err != nil {
					t.Fatal(err)
				}
			}
			if tc.broken != 0 { // не ссылка: readlink отвечает EINVAL
				if err := os.WriteFile(filepath.Join(a.procDir, fmt.Sprint(tc.broken), "fd", "7"), nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			for pid, path := range tc.open {
				if err := os.Symlink(path, filepath.Join(a.procDir, fmt.Sprint(pid), "fd", "5")); err != nil {
					t.Fatal(err)
				}
			}
			cfg := bgtask.Default()
			cfg.Mode = bgtask.ModeLog
			cfg.Quiet = 1 // вывод молчит
			if err := a.bgtaskRound(&cfg, false); err != nil {
				t.Fatal(err)
			}
			if warned := strings.Contains(logs.String(), "очередь graft задачи"); warned != (tc.broken != 0) {
				t.Fatalf("предупреждение = %v, ждали %v: %s", warned, tc.broken != 0, logs.String())
			}
			if got := strings.Contains(logs.String(), "написал бы"); got != tc.letter {
				t.Fatalf("письмо = %v, ждали %v: %s", got, tc.letter, logs.String())
			}
		})
	}
}
