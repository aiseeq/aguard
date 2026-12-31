package selinux

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/akit/v2/proc"
	"golang.org/x/sys/unix"
)

func TestFighterRejectsGenericWorkerUnitNames(t *testing.T) {
	for _, unit := range []string{"worker-settle.service", "worker-prune.service", "worker-1120-1045-legacy.service"} {
		if Fighter(unit) {
			t.Errorf("Fighter(%q) = true", unit)
		}
	}
}

const (
	agents      = "/user.slice/user-1000.slice/user@1000.service/agents.slice/"
	sessionUnit = "agent-demo-master-90.scope"
	fighterUnit = "worker-job-1222-1457-army.service"
	bashArgs    = "/bin/bash\x00-c\x00source /home/u/.claude/shell-snapshots/snapshot-bash-abc.sh 2>/dev/null || true && eval 'go test -run '\"'\"'A|B'\"'\"' ./... < /dev/null' < /dev/null && pwd -P >| /tmp/x"
)

// fakeProc — процесс подставного /proc.
type fakeProc struct {
	pid, ppid, sid, start   int
	comm, cgroup, args, env string
	state                   string
}

func fakeFinder(t *testing.T, procs ...fakeProc) *Finder {
	t.Helper()
	root := t.TempDir()
	boot := time.Unix(1_797_000_000, 0)
	for _, p := range procs {
		writeFake(t, root, p)
	}
	return &Finder{Root: root, UID: os.Getuid(), Boot: func() time.Time { return boot }}
}

func writeFake(t *testing.T, root string, p fakeProc) {
	t.Helper()
	dir := filepath.Join(root, strconv.Itoa(p.pid))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if p.state == "" {
		p.state = "S"
	}
	stat := fmt.Sprintf("%d (%s) %s %d %d %d %s%d 0 0", p.pid, p.comm, p.state, p.ppid, p.sid, p.sid, strings.Repeat("0 ", 15), p.start)
	for name, body := range map[string]string{"stat": stat, "cgroup": "0::" + p.cgroup + "\n", "cmdline": p.args + "\x00", "environ": p.env + "\x00"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// session — claude под cl и его команда Bash (pid 101), в ней k.test (103).
func session(extra ...fakeProc) []fakeProc {
	return append([]fakeProc{
		{pid: 50, ppid: 1, sid: 50, start: 10, comm: "systemd", cgroup: "/user.slice/user-1000.slice/user@1000.service/init.scope"},
		{pid: 90, ppid: 50, sid: 90, start: 20, comm: "cl", cgroup: "/user.slice/user-1000.slice/user@1000.service/app.slice/tab(1).scope"},
		{pid: 100, ppid: 90, sid: 100, start: 30, comm: "claude", cgroup: agents + sessionUnit, args: "claude"},
		{pid: 101, ppid: 100, sid: 101, start: 1000, comm: "bash", cgroup: agents + sessionUnit, args: bashArgs},
		{pid: 102, ppid: 101, sid: 101, start: 1001, comm: "go", cgroup: agents + sessionUnit, args: "go\x00test"},
		{pid: 103, ppid: 102, sid: 101, start: 1002, comm: "k.test", cgroup: agents + "agents-graft.slice/graft-heavy-102.scope", args: "k.test"},
	}, extra...)
}

// strayClaude — подставной claude песочницы внутри graft-heavy команды 101.
var strayClaude = fakeProc{pid: 105, ppid: 102, sid: 101, start: 1003, comm: "claude", cgroup: agents + "agents-graft.slice/graft-heavy-102.scope", args: "/tmp/decoy/claude"}

func fighter(extra ...fakeProc) []fakeProc {
	cg := agents + fighterUnit
	return append([]fakeProc{
		{pid: 50, ppid: 1, sid: 50, start: 10, comm: "systemd", cgroup: "/init.scope"},
		{pid: 200, ppid: 50, sid: 200, start: 20, comm: "worker", cgroup: cg, args: "worker\x00job"},
		{pid: 201, ppid: 200, sid: 200, start: 21, comm: "graft", cgroup: cg, args: "graft\x00reap"},
		{pid: 202, ppid: 201, sid: 200, start: 22, comm: "codex", cgroup: cg, args: "codex\x00exec"},
		{pid: 203, ppid: 202, sid: 200, start: 23, comm: "codex-code-mode", cgroup: cg, args: "codex-code-mode-host"},
		{pid: 210, ppid: 202, sid: 210, start: 1000, comm: "rg", cgroup: cg, args: "rg\x00x\x00/proc", env: "A=1\x00CODEX_TOOL_CALL_ID=call_1"},
	}, extra...)
}

const askUnit = "worker-io-300.scope"

// ask — `worker ask` из команды Bash (101) сессии: у worker и codex свой scope, но сеанс той же команды.
func ask(extra ...fakeProc) []fakeProc {
	cg := agents + askUnit
	return session(append([]fakeProc{
		{pid: 300, ppid: 101, sid: 101, start: 1100, comm: "worker", cgroup: cg, args: "worker\x00ask"},
		{pid: 301, ppid: 300, sid: 101, start: 1101, comm: "graft", cgroup: cg, args: "graft\x00reap"},
		{pid: 302, ppid: 301, sid: 101, start: 1102, comm: "codex", cgroup: cg, args: "codex\x00exec"},
		{pid: 310, ppid: 302, sid: 310, start: 1200, comm: "rg", cgroup: cg, args: "rg\x00-ao", env: "CODEX_TOOL_CALL_ID=call_1"},
	}, extra...)...)
}

// at — момент в тиках после загрузки подставной машины.
func at(ticks int) time.Time {
	return time.Unix(1_797_000_000, 0).Add(time.Duration(ticks) * 10 * time.Millisecond)
}

func TestInspectOrigin(t *testing.T) {
	cg := agents + sessionUnit
	for _, tc := range []struct {
		name    string
		procs   []fakeProc
		pid, at int
		unit    string
		command int // 0 — останавливать нельзя
		why     string
	}{
		{name: "команда сессии, процесс в graft-heavy", procs: session(), pid: 103, at: 2000, unit: sessionUnit, command: 101},
		{name: "сам Bash", procs: session(), pid: 101, at: 2000, unit: sessionUnit, command: 101},
		{name: "команда бойца после exec", procs: fighter(), pid: 210, at: 2000, unit: fighterUnit, command: 210},
		{name: "команда в worker ask", procs: ask(), pid: 310, at: 2000, unit: askUnit, command: 310},
		{name: "сам worker ask", procs: ask(), pid: 300, at: 2000, unit: askUnit, why: "сам worker"},
		{name: "graft в worker ask", procs: ask(), pid: 301, at: 2000, unit: askUnit, why: "работает worker"},
		{name: "scope worker вне agents.slice", procs: session(fakeProc{pid: 1600, ppid: 50, sid: 1600, start: 40, comm: "rg", cgroup: "/user.slice/user-1000.slice/user@1000.service/app.slice/" + askUnit}), pid: 1600, at: 2000, why: "не из cgroup агентов"},
		{name: "процесса уже нет", procs: session(), pid: 999, at: 2000, why: "завершился"},
		{name: "pid занял процесс моложе отказа", procs: session(), pid: 103, at: 900, why: "завершился"},
		{name: "зомби", procs: session(fakeProc{pid: 110, ppid: 101, sid: 101, start: 1003, comm: "rg", state: "Z", cgroup: cg}), pid: 110, at: 2000, why: "завершился"},
		{name: "сам claude", procs: session(), pid: 100, at: 2000, unit: sessionUnit, why: "сам claude"},
		{name: "сам codex", procs: fighter(), pid: 202, at: 2000, unit: fighterUnit, why: "сам codex"},
		{name: "служебный процесс codex", procs: fighter(), pid: 203, at: 2000, unit: fighterUnit, why: "сам codex-code-mode"},
		{name: "graft над codex", procs: fighter(), pid: 201, at: 2000, unit: fighterUnit, why: "работает worker"},
		{name: "хук claude — тоже лидер сеанса", procs: session(fakeProc{pid: 120, ppid: 100, sid: 120, start: 1005, comm: "chooks-hook", cgroup: cg, args: "/home/u/bin/chooks-hook\x00claim-stop"}), pid: 120, at: 2000, unit: sessionUnit, why: "хук"},
		{name: "хук claude через sh -c", procs: session(fakeProc{pid: 120, ppid: 100, sid: 120, start: 1005, comm: "sh", cgroup: cg, args: "/bin/sh\x00-c\x00rg x /home/u/.claude/shell-snapshots/snapshot-bash-abc.sh"}), pid: 120, at: 2000, unit: sessionUnit, why: "хук"},
		{name: "MCP-сервер в сеансе claude", procs: session(fakeProc{pid: 130, ppid: 100, sid: 100, start: 1006, comm: "node", cgroup: cg, args: "node\x00mcp.js"}), pid: 130, at: 2000, unit: sessionUnit, why: "служебный"},
		{name: "хук codex без приметы вызова", procs: fighter(fakeProc{pid: 220, ppid: 202, sid: 220, start: 1005, comm: "chooks", cgroup: agents + fighterUnit, args: "chooks\x00pre-tool-use"}), pid: 220, at: 2000, unit: fighterUnit, why: "хук"},
		{name: "оторвался от клиента", procs: session(fakeProc{pid: 140, ppid: 50, sid: 139, start: 1007, comm: "sleep", cgroup: cg}), pid: 140, at: 2000, unit: sessionUnit, why: "оторван"},
		{name: "системная служба", procs: session(fakeProc{pid: 1404, ppid: 1, sid: 1404, start: 40, comm: "dbus-broker", cgroup: "/system.slice/dbus-broker.service"}), pid: 1404, at: 2000, why: "не из cgroup агентов"},
		{name: "программа пользователя", procs: session(fakeProc{pid: 1500, ppid: 50, sid: 1500, start: 40, comm: "rg", cgroup: "/user.slice/user-1000.slice/user@1000.service/app.slice/tab(2).scope"}), pid: 1500, at: 2000, why: "не из cgroup агентов"},
		{name: "claude в терминале пользователя", procs: session(
			fakeProc{pid: 300, ppid: 90, sid: 300, start: 40, comm: "claude", cgroup: "/user.slice/app.slice/tab(3).scope"},
			fakeProc{pid: 301, ppid: 300, sid: 301, start: 41, comm: "bash", cgroup: agents + "agents-graft.slice/graft-heavy-301.scope", args: bashArgs}), pid: 301, at: 2000, why: "не в cgroup агента"},
		{name: "под подставным claude в graft-heavy", procs: session(strayClaude,
			fakeProc{pid: 106, ppid: 105, sid: 106, start: 1004, comm: "bash", cgroup: agents + "agents-graft.slice/graft-heavy-102.scope", args: bashArgs}), pid: 106, at: 2000, unit: sessionUnit, command: 101},
		{name: "сам подставной claude", procs: session(strayClaude), pid: 105, at: 2000, unit: sessionUnit, command: 101},
		{name: "claude без клиента над ним", procs: session(
			fakeProc{pid: 300, ppid: 50, sid: 300, start: 40, comm: "claude", cgroup: "/user.slice/app.slice/tab(3).scope"},
			fakeProc{pid: 301, ppid: 300, sid: 301, start: 41, comm: "bash", cgroup: agents + "agents-graft.slice/graft-heavy-301.scope", args: bashArgs}), pid: 301, at: 2000, why: "не в cgroup агента"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := fakeFinder(t, tc.procs...).Inspect(Denial{PID: tc.pid, At: at(tc.at)})
			got := 0
			if o.Command != nil {
				got = o.Command.PID
			}
			if o.Unit != tc.unit || got != tc.command || (tc.command == 0) != (o.Why != "") || !strings.Contains(o.Why, tc.why) {
				t.Fatalf("unit=%q команда=%d почему=%q; ожидалось unit=%q команда=%d почему=%q", o.Unit, got, o.Why, tc.unit, tc.command, tc.why)
			}
		})
	}
	o := fakeFinder(t, session()...).Inspect(Denial{PID: 103, At: at(2000)})
	if o.Line != "go test -run 'A|B' ./... < /dev/null" || o.Chain[len(o.Chain)-1] != 100 {
		t.Fatalf("командная строка %q, цепочка %v", o.Line, o.Chain)
	}
}

// Имя живого процесса уже не то, что в отказе: его сменил exec.
func TestInspectRenamedLive(t *testing.T) {
	for _, tc := range []struct {
		name, comm string
		stray      bool
		command    int
		why        string
	}{
		{name: "exec", comm: "bash", command: 101},
		{name: "exec из worker", comm: "worker", why: "отказ получил worker"},
		{name: "exec из worker в claude", comm: "worker", stray: true, why: "отказ получил worker"},
	} {
		procs, pid := session(), 103
		if tc.stray {
			procs, pid = session(strayClaude), 105
		}
		o := fakeFinder(t, procs...).Inspect(Denial{PID: pid, Comm: tc.comm, At: at(2000)})
		if got := o.Command != nil && o.Command.PID == tc.command; got != (tc.command != 0) || o.Command != nil && tc.command == 0 ||
			o.Unknown || !strings.Contains(o.Why, tc.why) {
			t.Errorf("%s: %+v", tc.name, o)
		}
	}
}

// Вся команда бойца в worker-*-command.scope: корня под клиентом нет, команда — сам unit.
func TestInspectCommandScope(t *testing.T) {
	o := fakeFinder(t, fakeProc{pid: 400, ppid: 1, sid: 400, start: 5, comm: "rg", cgroup: agents + "worker-x-command.scope", args: "rg"}).Inspect(Denial{PID: 400, At: at(100)})
	if !o.Scope || o.Command == nil || o.Unit != "worker-x-command.scope" {
		t.Fatalf("%+v", o)
	}
}

// Отказ от остановки — до первого сигнала: в дереве защищённая программа или процесс вне cgroup агентов.
func TestStopRefusesUnsafeTree(t *testing.T) {
	for name, extra := range map[string]fakeProc{
		"worker в команде":    {pid: 104, ppid: 102, sid: 101, start: 1003, comm: "worker", cgroup: agents + sessionUnit},
		"подставной claude":   strayClaude,
		"claude в команде":    {pid: 104, ppid: 102, sid: 104, start: 1003, comm: "claude", cgroup: agents + sessionUnit},
		"процесс вне агентов": {pid: 104, ppid: 102, sid: 101, start: 1003, comm: "podman", cgroup: "/user.slice/libpod.scope"},
		"сеанс вне потомков":  {pid: 104, ppid: 50, sid: 101, start: 1003, comm: "cl", cgroup: agents + sessionUnit},
	} {
		f := fakeFinder(t, session(extra)...)
		f.signal = func(p Process, _ unix.Signal) error {
			t.Errorf("%s: сигнал сеансу %d", name, p.PID)
			return nil
		}
		if r := f.Stop("", Process{PID: 101, Start: "1000"}); !r.Refused() || r.Stopped != 0 {
			t.Errorf("%s: %+v", name, r)
		}
	}
	// Корень сменился процессом с тем же pid.
	f := fakeFinder(t, session()...)
	f.signal = func(p Process, _ unix.Signal) error {
		t.Errorf("сигнал чужому pid %d", p.PID)
		return nil
	}
	if r := f.Stop("", Process{PID: 101, Start: "999"}); r.Err == nil {
		t.Errorf("переиспользованный pid: %+v", r)
	}
}

// Процесс другого пользователя в дереве команды: остановки нет, даже если его cgroup — агента.
func TestStoppableRefusesForeignProcess(t *testing.T) {
	f := fakeFinder(t, session()...)
	tree := map[int]proc.Stat{103: {Comm: "k.test"}}
	if err := f.stoppable(tree); err != nil {
		t.Fatalf("свой процесс: %v", err)
	}
	f.UID++
	if err := f.stoppable(tree); err == nil || !strings.Contains(err.Error(), "другого пользователя") {
		t.Fatalf("чужой процесс: %v", err)
	}
}

// Процесс сменил имя на worker между сверкой дерева и SIGSTOP: и при вышедшем сроке заморозки его отпускают.
func TestStopRechecksAfterDeadline(t *testing.T) {
	procs := session()
	f := fakeFinder(t, procs...)
	f.Freeze = time.Nanosecond
	resumed := false
	f.signal = func(p Process, sig unix.Signal) error {
		switch {
		case sig == unix.SIGKILL:
			t.Errorf("SIGKILL pid %d", p.PID)
		case sig == unix.SIGCONT && p.PID == 103:
			resumed = true
		case sig == unix.SIGSTOP && p.PID == 103:
			writeFake(t, f.Root, fakeProc{pid: 103, ppid: 102, sid: 101, start: 1002, comm: "worker", cgroup: agents + sessionUnit})
		}
		return nil
	}
	if r := f.Stop("", Process{PID: 101, Start: "1000"}); !r.Refused() || !resumed {
		t.Errorf("%+v, отпущен %v", r, resumed)
	}
}

// Дерево плодит процессы быстрее срока заморозки: не удержанный новый процесс назван в остатке, а не остановленным.
func TestStopReportsProcessesBornAfterDeadline(t *testing.T) {
	procs := session()
	f := fakeFinder(t, procs...)
	f.Freeze = time.Nanosecond
	f.signal = func(p Process, sig unix.Signal) error {
		switch sig {
		case unix.SIGSTOP:
			if p.PID == 103 {
				writeFake(t, f.Root, fakeProc{pid: 110, ppid: 103, sid: 101, start: 3000, comm: "k.test", cgroup: agents + sessionUnit})
			}
		case unix.SIGKILL:
			return os.RemoveAll(filepath.Join(f.Root, strconv.Itoa(p.PID)))
		}
		return nil
	}
	if r := f.Stop("", Process{PID: 101, Start: "1000"}); len(r.Left) != 1 || r.Left[0] != (Process{PID: 110, Start: "3000"}) || r.Stopped != 3 {
		t.Errorf("новый процесс не назван в остатке: %+v", r)
	}
}

// Сбой чтения /proc виден в причине, а не выдаётся за «другой процесс» или «это не вызов Bash».
func TestInspectReadErrors(t *testing.T) {
	for _, tc := range []struct {
		name, file string
		unknown    bool
		why        string
	}{
		{"stat виновника", "103/stat", true, "процесс не прочитан: stat pid 103"},
		{"stat предка", "102/stat", false, "stat pid 102"},
		{"командная строка", "101/cmdline", false, "примета вызова Bash не прочитана: командная строка pid 101"},
	} {
		f := fakeFinder(t, session()...)
		path := filepath.Join(f.Root, tc.file)
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(path, 0o700); err != nil { // чтение папки — ошибка, но не «процесса нет»
			t.Fatal(err)
		}
		o := f.Inspect(Denial{PID: 103, Comm: "k.test", At: at(2000)})
		if o.Command != nil || o.Unknown != tc.unknown || !strings.Contains(o.Why, tc.why) {
			t.Errorf("%s: %+v", tc.name, o)
		}
	}
}
