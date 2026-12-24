package selinux

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/testutil"
	"github.com/aiseeq/akit/v2/proc"
	"golang.org/x/sys/unix"
)

const (
	headlessEnv  = "AGUARD_TEST_HEADLESS"
	headlessLife = 30 * time.Second // процесс завершится сам, если тест его не остановил
)

// Только init наверняка идёт в главном потоке.
func init() {
	if os.Getenv(headlessEnv) == "" {
		return
	}
	go func() {
		time.Sleep(headlessLife)
		os.Exit(1)
	}()
	// Не RawSyscall: он не отдал бы единственный P при GOMAXPROCS=1, и срок не наступил бы.
	_, _, err := unix.Syscall(unix.SYS_EXIT, 0, 0, 0)
	panic(err)
}

// Потомок команды, у которого вышел только главный поток, для ядра — Z, но он работает: его находят как виновника и
// останавливают вместе с командой.
func TestStopProcessWithoutMainThread(t *testing.T) {
	agent := testutil.StartAgentTree(t, headlessEnv+`=1 `+os.Args[0]+` -test.run='^$'; true`)
	f := liveFinder()
	pid, st := waitHeadless(t, agent.Commands[0])
	command, err := proc.ReadStat("/proc", agent.Commands[0])
	if err != nil {
		t.Fatal(err)
	}
	root := Process{PID: agent.Commands[0], Start: command.Start}

	o := f.Inspect(Denial{PID: pid, Comm: st.Comm, At: time.Now()})
	if o.Process != (Process{PID: pid, Start: st.Start}) || o.Command == nil || *o.Command != root {
		t.Errorf("виновник %d или его команда %+v не найдены: %+v", pid, root, o)
	}
	if alive, err := f.alive(Process{PID: pid, Start: st.Start}); err != nil || !alive {
		t.Errorf("процесс %d без главного потока сочтён завершённым: %v", pid, err)
	}
	r := f.Stop("", root)
	if r.Err != nil || len(r.Left) != 0 || r.Stopped != 2 {
		t.Errorf("остановка: %+v, процессов было 2", r)
	}
	if running(pid, st.Start) {
		t.Errorf("процесс %d без главного потока жив", pid)
	}
}

// waitHeadless ждёт у родителя parent потомка без главного потока.
func waitHeadless(t *testing.T, parent int) (int, proc.Stat) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		children, err := os.ReadFile(fmt.Sprintf("/proc/%[1]d/task/%[1]d/children", parent))
		if err != nil {
			t.Fatal(err)
		}
		for child := range strings.FieldsSeq(string(children)) {
			pid, err := strconv.Atoi(child)
			if err != nil {
				t.Fatal(err)
			}
			if st, err := proc.ReadStat("/proc", pid); err == nil && st.State == "Z" && st.Threads > 1 {
				return pid, st
			}
		}
	}
	t.Fatalf("у %d нет потомка без главного потока", parent)
	return 0, proc.Stat{}
}
