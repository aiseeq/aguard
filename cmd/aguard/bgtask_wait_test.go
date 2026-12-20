package main

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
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
// bgtask-stalled-in-graft-queue).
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

// Уведённая по таймауту задача, чей процесс пишет не в вывод, а в свой файл, идёт: боец worker на переднем плане печатает
// только итог, а ход захода codex пишет в attN.jsonl (случай 20.12 03:59, тикет bgtask-stalled-worker-fg). Признак —
// смещение дескриптора на запись сдвинулось между двумя проходами: первый проход запоминает, второй решает. Смещение
// стоит (файл меняет чужой писатель), файл открыт на чтение, это канал или сам вывод задачи — вопрос, как прежде.
func TestBgtaskStalledAutoTaskWritingElsewhereIsNotAsked(t *testing.T) {
	workerTree := []proc.Proc{
		{Pid: 510, Ppid: 500, Comm: "worker", Args: "/home/alice/bin/worker continue 1219-1839-tg --brief b.md"},
		{Pid: 511, Ppid: 510, Comm: "codex", Args: "codex exec resume --json"},
	}
	const write, read = "0102001", "0100000" // O_WRONLY|O_APPEND|O_LARGEFILE и O_RDONLY|O_LARGEFILE
	for _, tc := range []struct {
		name             string
		flags            string
		kind             string // file, fifo или output — сам вывод задачи
		pos1, pos2       int
		letter1, letter2 bool // письмо после первого и после второго прохода
		broken           bool // у worker дескриптор с испорченным fdinfo: предупреждение, codex смотрится всё равно
		renew            bool // во втором проходе — новый дескриптор вместо прежнего: отсрочка не продлевается
		sleeping         bool // оболочка задачи спит в цикле опроса: запись в лог — не ход
	}{
		{"журнал захода растёт", write, "file", 100, 900, false, false, false, false, false},
		{"смещение стоит, файл меняет чужой писатель", write, "file", 100, 100, false, true, false, false, false},
		{"файл открыт на чтение", read, "file", 100, 900, true, true, false, false, false},
		{"на запись открыт канал, а не файл", write, "fifo", 100, 900, true, true, false, false, false},
		{"растёт смещение самого вывода задачи", write, "output", 100, 900, true, true, false, false, false},
		{"ошибка у одного процесса не мешает другому", write, "file", 100, 900, false, false, true, false, false},
		{"новый дескриптор каждый проход", write, "file", 100, 900, false, true, false, true, false},
		{"цикл опроса со sleep пишет в лог", write, "file", 100, 900, true, true, false, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logs strings.Builder
			procs := workerTree
			if tc.sleeping {
				procs = append(slices.Clone(workerTree), proc.Proc{Pid: 512, Ppid: 500, Comm: "sleep", Args: "sleep 60"})
			}
			a := bgtaskWaitApp(t, &logs, "/нет/сокета", "worker continue 1219-1839-tg --brief b.md", procs...)
			transcript := filepath.Join(session.ProjectsDir(a.home), "-home-alice", "s1.jsonl")
			data, err := os.ReadFile(transcript)
			if err != nil {
				t.Fatal(err)
			}
			auto := strings.Replace(string(data), `{"backgroundTaskId":"bwaitcfg"}`,
				`{"backgroundTaskId":"bwaitcfg","timedOutAfterMs":120000}`, 1)
			if err := os.WriteFile(transcript, []byte(auto), 0o600); err != nil {
				t.Fatal(err)
			}
			output, err := os.Readlink(filepath.Join(a.procDir, "500", "fd", "1"))
			if err != nil {
				t.Fatal(err)
			}
			journal := filepath.Join(t.TempDir(), "att2.jsonl")
			switch tc.kind {
			case "output":
				journal = output
			case "fifo":
				if err := syscall.Mkfifo(journal, 0o600); err != nil {
					t.Fatal(err)
				}
			default:
				if err := os.WriteFile(journal, []byte("{}\n"), 0o600); err != nil { // свежий: время файла — не признак
					t.Fatal(err)
				}
			}
			if err := os.Symlink(journal, filepath.Join(a.procDir, "511", "fd", "9")); err != nil {
				t.Fatal(err)
			}
			fdinfo := filepath.Join(a.procDir, "511", "fdinfo")
			if err := os.MkdirAll(fdinfo, 0o700); err != nil {
				t.Fatal(err)
			}
			if tc.broken {
				if err := os.Symlink(journal, filepath.Join(a.procDir, "510", "fd", "7")); err != nil {
					t.Fatal(err)
				}
				if err := os.MkdirAll(filepath.Join(a.procDir, "510", "fdinfo"), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(a.procDir, "510", "fdinfo", "7"), []byte("мусор\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			cfg := bgtask.Default()
			cfg.Mode = bgtask.ModeLog
			cfg.Quiet = 1 // вывод молчит
			for pass, want := range []bool{tc.letter1, tc.letter2} {
				pos, fd := []int{tc.pos1, tc.pos2}[pass], "9"
				if tc.renew && pass == 1 {
					fd = "10"
					if err := os.Rename(filepath.Join(a.procDir, "511", "fd", "9"), filepath.Join(a.procDir, "511", "fd", fd)); err != nil {
						t.Fatal(err)
					}
					if err := os.Remove(filepath.Join(fdinfo, "9")); err != nil {
						t.Fatal(err)
					}
				}
				body := fmt.Sprintf("pos:\t%d\nflags:\t%s\nmnt_id:\t30\n", pos, tc.flags)
				if err := os.WriteFile(filepath.Join(fdinfo, fd), []byte(body), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := a.bgtaskRound(&cfg, false); err != nil {
					t.Fatal(err)
				}
				if got := strings.Contains(logs.String(), "написал бы"); got != want {
					t.Fatalf("проход %d: письмо = %v, ждали %v: %s", pass+1, got, want, logs.String())
				}
			}
			if warned := strings.Contains(logs.String(), "запись задачи"); warned != tc.broken {
				t.Fatalf("предупреждение = %v, ждали %v: %s", warned, tc.broken, logs.String())
			}
		})
	}
}
