package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/bgtask"
	"github.com/aiseeq/akit/v2/proc"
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
