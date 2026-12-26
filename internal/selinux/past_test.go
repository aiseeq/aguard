package selinux

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/aiseeq/aguard/internal/testutil"
	"github.com/aiseeq/aguard/internal/track"
)

// Отказ rg (pid 500) в момент 2000 тиков; к разбору программа вышла.
func TestInspectPast(t *testing.T) {
	past := func(ppid int, comm string, born, exited int) track.Past {
		p := track.Past{Ppid: ppid, Comm: comm, Born: at(born)}
		if exited > 0 {
			p.Exited = at(exited)
		}
		return p
	}
	unborn := past(102, "rg", 0, 2001)
	unborn.Born = time.Time{}
	root := past(100, "bash", 1990, 2002)
	root.Args = strings.TrimRight(strings.ReplaceAll(bashArgs, "\x00", " "), " ")
	for _, tc := range []struct {
		name    string
		past    map[int]track.Past
		command int // 0 — команду не останавливать
		ended   int
		unit    string
		unknown bool
		why     string
	}{
		{name: "родитель жив", past: map[int]track.Past{500: past(102, "rg", 1999, 2001)}, command: 101, unit: sessionUnit},
		{name: "имя не прочитано", past: map[int]track.Past{500: past(102, "", 1999, 2001)}, command: 101, unit: sessionUnit},
		{name: "родитель тоже вышел", past: map[int]track.Past{500: past(499, "rg", 1999, 2001), 499: past(102, "bash", 1998, 2002)}, command: 101, unit: sessionUnit},
		{name: "вышел корень команды", past: map[int]track.Past{500: past(499, "rg", 1999, 2001), 499: root}, ended: 499, unit: sessionUnit, why: "команда завершилась"},
		{name: "записи нет", past: nil, unknown: true, why: "нет записи о pid 500"},
		{name: "записи о родителе нет", past: map[int]track.Past{500: past(499, "rg", 1999, 2001)}, unknown: true, why: "нет записи о pid 499"},
		{name: "выход не записан", past: map[int]track.Past{500: past(102, "rg", 1999, 0)}, unknown: true, why: "время выхода pid 500"},
		{name: "начало неизвестно", past: map[int]track.Past{500: unborn}, unknown: true, why: "другой процесс"},
		{name: "pid занят после отказа", past: map[int]track.Past{500: past(102, "rg", 2010, 2020)}, unknown: true, why: "другой процесс"},
		{name: "вышел до отказа", past: map[int]track.Past{500: past(102, "rg", 1900, 1950)}, unknown: true, why: "другой процесс"},
		{name: "exec сменил имя", past: map[int]track.Past{500: past(102, "docker", 1999, 2001)}, command: 101, unit: sessionUnit},
		{name: "exec в защищённую программу", past: map[int]track.Past{500: past(102, "worker", 1999, 2001)}, unit: sessionUnit, why: "это worker"},
		{name: "под подставным claude", past: map[int]track.Past{500: past(105, "rg", 1999, 2001)}, command: 101, unit: sessionUnit},
		{name: "родитель вышел раньше потомка", past: map[int]track.Past{500: past(499, "rg", 1999, 2050), 499: past(102, "bash", 1998, 2010)}, unknown: true, why: "другой процесс"},
		{name: "живой родитель моложе отказа", past: map[int]track.Past{500: past(150, "rg", 1999, 2001)}, unknown: true, why: "нет записи о pid 150"},
		{name: "живой родитель моложе потомка", past: map[int]track.Past{500: past(151, "rg", 1200, 2001)}, unknown: true, why: "нет записи о pid 151"},
		{name: "оторван", past: map[int]track.Past{500: past(50, "rg", 1999, 2001)}, unknown: true, why: "оторван"},
		{name: "под вышедшим worker", past: map[int]track.Past{500: past(499, "rg", 1999, 2001), 499: past(102, "worker", 1998, 2002)}, unit: sessionUnit, why: "worker"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			young := fakeProc{pid: 150, ppid: 101, sid: 101, start: 2030, comm: "bash", cgroup: agents + sessionUnit}
			reused := fakeProc{pid: 151, ppid: 101, sid: 101, start: 1995, comm: "bash", cgroup: agents + sessionUnit}
			f := fakeFinder(t, session(young, reused, strayClaude)...)
			f.Past = func(pid int) (track.Past, bool) { p, ok := tc.past[pid]; return p, ok }
			o := f.Inspect(Denial{PID: 500, Comm: "rg", At: at(2000)})
			command, ended := 0, 0
			if o.Command != nil {
				command = o.Command.PID
			}
			if o.Ended != nil {
				ended = o.Ended.PID
				if o.Line == "" || !o.Born.Equal(at(1990)) {
					t.Errorf("завершившаяся команда: %+v, строка %q, начата %v", o.Ended, o.Line, o.Born)
				}
			}
			if command != tc.command || ended != tc.ended || o.Unit != tc.unit || o.Unknown != tc.unknown || !strings.Contains(o.Why, tc.why) {
				t.Fatalf("%+v", o)
			}
		})
	}
}

// В записи только преамбула вызова Bash, до eval она обрезана: команда неизвестна, остальное о ней названо.
func TestInspectPastCutBeforeCommand(t *testing.T) {
	full := strings.TrimRight(strings.ReplaceAll(bashArgs, "\x00", " "), " ")
	preamble, _, ok := strings.Cut(full, "&& eval ")
	if !ok {
		t.Fatalf("в образце нет eval: %q", full)
	}
	past := map[int]track.Past{
		500: {Ppid: 499, Comm: "rg", Born: at(1999), Exited: at(2001)},
		499: {Ppid: 100, Comm: "bash", Born: at(1990), Exited: at(2002), Args: preamble},
	}
	f := fakeFinder(t, session()...)
	f.Past = func(pid int) (track.Past, bool) { p, ok := past[pid]; return p, ok }
	o := f.Inspect(Denial{PID: 500, Comm: "rg", At: at(2000)})
	if o.Line != "" || o.Ended == nil || o.Ended.PID != 499 || !o.Born.Equal(at(1990)) || o.Unit != sessionUnit {
		t.Errorf("завершившаяся команда: %+v, строка %q, начата %v, unit %q", o.Ended, o.Line, o.Born, o.Unit)
	}
}

// Событие выхода приходит чуть позже отказа: поиск его дожидается.
func TestInspectPastWaitsForExit(t *testing.T) {
	f := fakeFinder(t, session()...)
	calls := 0
	f.Past = func(int) (track.Past, bool) {
		calls++
		p := track.Past{Ppid: 102, Comm: "rg", Born: at(1999)}
		if calls > 1 {
			p.Exited = at(2001)
		}
		return p, true
	}
	if o := f.Inspect(Denial{PID: 500, Comm: "rg", At: at(2000)}); o.Command == nil || o.Command.PID != 101 {
		t.Fatalf("%+v", o)
	}
}

// Защищённая программа появилась, когда часть дерева уже заморожена: заморозка снята, SIGKILL не послан.
func TestStopRefusalThaws(t *testing.T) {
	f := fakeFinder(t, session()...)
	got := map[int][]unix.Signal{}
	f.signal = func(p Process, sig unix.Signal) error {
		if len(got) == 0 {
			writeFake(t, f.Root, fakeProc{pid: 104, ppid: 103, sid: 104, start: 1003, comm: "worker", cgroup: agents + sessionUnit})
		}
		got[p.PID] = append(got[p.PID], sig)
		return nil
	}
	if r := f.Stop("x", Process{PID: 101, Start: "1000"}); !r.Refused() {
		t.Fatalf("%+v", r)
	}
	if len(got) != 3 {
		t.Errorf("сигналы: %v", got)
	}
	for pid, sigs := range got {
		if !slices.Equal(sigs, []unix.Signal{unix.SIGSTOP, unix.SIGCONT}) {
			t.Errorf("pid %d: %v", pid, sigs)
		}
	}
}

// Корень уже вышел, а его процесс, известный по прежней попытке, жив: вторая попытка его достаёт.
func TestStopKnownWithoutRoot(t *testing.T) {
	agent := testutil.StartAgentTree(t, "sleep 66; true")
	f := liveFinder()
	root, tree := waitTree(t, f, agent.Commands[0], 2)
	var child Process
	for pid, st := range tree {
		if pid != root.PID {
			child = Process{PID: pid, Start: st.Start}
		}
	}
	gone := Process{PID: root.PID, Start: "1"} // такого процесса нет
	if r := f.Stop("", gone); !errors.Is(r.Err, ErrEnded) {
		t.Fatalf("без известных: %+v", r)
	}
	if r := f.Stop("", gone, child); r.Err != nil || len(r.Left) != 0 || running(child.PID, child.Start) {
		t.Fatalf("известный процесс: %+v", r)
	}
}

// Причина не пишется в чужой файл и в устройство, а stdout-файл команды не портится.
func TestTellTargets(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "result")
	if err := os.WriteFile(file, []byte("данные"), 0o600); err != nil {
		t.Fatal(err)
	}
	fifo := filepath.Join(dir, "fifo")
	if err := unix.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, stdout, stderr string
		uid                  int
	}{
		{"stdout — файл, stderr — устройство", file, "/dev/null", os.Getuid()},
		{"чужой файл", file, file, os.Getuid() + 1},
		{"трубу никто не читает", fifo, fifo, os.Getuid()},
		{"вывод закрыт", filepath.Join(dir, "нет"), filepath.Join(dir, "нет"), os.Getuid()},
	} {
		root := t.TempDir()
		fd := filepath.Join(root, strconv.Itoa(5), "fd")
		if err := os.MkdirAll(fd, 0o700); err != nil {
			t.Fatal(err)
		}
		for name, target := range map[string]string{"1": tc.stdout, "2": tc.stderr} {
			if err := os.Symlink(target, filepath.Join(fd, name)); err != nil {
				t.Fatal(err)
			}
		}
		f := &Finder{Root: root, UID: tc.uid}
		if err := f.tell(5, "причина"); err == nil {
			t.Errorf("%s: записано", tc.name)
		}
		if b, err := os.ReadFile(file); err != nil || string(b) != "данные" {
			t.Errorf("%s: файл изменён: %q %v", tc.name, b, err)
		}
	}
}

// Вывод команды на зависшей сетевой папке не держит дерево замороженным: остановка идёт дальше без причины.
func TestTellHasDeadline(t *testing.T) {
	hung := make(chan struct{})
	defer close(hung)
	begin := time.Now()
	err := within(20*time.Millisecond, func() error { <-hung; return nil })
	if err == nil || time.Since(begin) > 5*time.Second {
		t.Fatalf("за %v: %v", time.Since(begin), err)
	}
	if err := within(5*time.Second, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
}

// Слежение режет строку по словам: от команды остаётся начало, а граница сразу после eval даёт пустой текст.
func TestBashLineFromCutArgs(t *testing.T) {
	const head = "/bin/bash -c source /home/u/.claude/shell-snapshots/snapshot-bash-1.sh 2>/dev/null || true && "
	for _, c := range []struct {
		args, want string
		ok         bool
	}{
		{head + "eval 'rg x /home ", "rg x /home", true},
		{head + "eval ", "", true},
		{head, "source " + strings.TrimPrefix(head, "/bin/bash -c source "), true},
		{"/bin/bash -c source ", "", false},
	} {
		if got, ok := bashLine(c.args); got != c.want || ok != c.ok {
			t.Errorf("bashLine(%q) = %q, %v; ждали %q, %v", c.args, got, ok, c.want, c.ok)
		}
	}
}
