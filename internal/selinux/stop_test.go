package selinux

import (
	"os"
	"slices"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/testutil"
	"github.com/aiseeq/akit/v2/proc"
)

func liveFinder() *Finder {
	return &Finder{Root: "/proc", UID: os.Getuid(), Cgroup: func(int) (string, error) { return agents + sessionUnit, nil }}
}

// waitTree ждёт, пока у команды pid станет n процессов.
func waitTree(t *testing.T, f *Finder, pid, n int) (Process, map[int]proc.Stat) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		st, err := proc.ReadStat("/proc", pid)
		if err != nil || st.Sid != pid {
			continue
		}
		root := Process{PID: pid, Start: st.Start}
		if tree, err := f.tree(root); err == nil && len(tree) == n {
			return root, tree
		}
	}
	t.Fatalf("у команды %d не набралось %d процессов", pid, n)
	return Process{}, nil
}

func running(p int, start string) bool {
	st, err := proc.ReadStat("/proc", p)
	return err == nil && st.Start == start && !st.Ended()
}

// Своё дерево процессов: команда с потомками (не слушает SIGTERM, свой сеанс, сирота) остановлена, клиент и соседняя
// команда того же клиента живы.
func TestStopCommandTreeOnly(t *testing.T) {
	agent := testutil.StartAgentTree(t,
		`trap "" TERM; setsid sleep 61 & (sleep 62 & sleep 0) ; sleep 63 & sleep 64; true`,
		`sleep 65; true`)
	f := liveFinder()
	root, tree := waitTree(t, f, agent.Commands[0], 5)
	neighbour, others := waitTree(t, f, agent.Commands[1], 2)
	t.Cleanup(func() { f.Stop("", neighbour) })
	client, err := proc.ReadStat("/proc", agent.Client)
	if err != nil {
		t.Fatal(err)
	}
	sessions := map[int]bool{}
	var offender int
	for pid, st := range tree {
		sessions[st.Sid] = true
		if st.Sid != root.PID {
			offender = pid
		}
	}
	if len(sessions) != 2 {
		t.Fatalf("в дереве сеансов %d, нужно два: %v", len(sessions), tree)
	}

	o := f.Inspect(Denial{PID: offender, Comm: "sleep", At: time.Now()})
	if o.Command == nil || *o.Command != root {
		t.Fatalf("команда не найдена: %+v", o)
	}
	r := f.Stop("", *o.Command)
	if r.Err != nil || len(r.Left) != 0 || r.Stopped != len(tree) {
		t.Fatalf("остановка: %+v, процессов было %d", r, len(tree))
	}
	for pid, st := range tree {
		if running(pid, st.Start) {
			t.Errorf("жив потомок команды %d (%s)", pid, st.Comm)
		}
	}
	if !running(agent.Client, client.Start) {
		t.Error("остановлен клиент агента")
	}
	for pid, st := range others {
		if !running(pid, st.Start) {
			t.Errorf("остановлен сосед %d (%s)", pid, st.Comm)
		}
	}
	if got := f.Inspect(Denial{PID: offender, At: time.Now()}); !got.Gone() {
		t.Errorf("завершённый процесс найден: %+v", got)
	}
}

// Команда, которая непрерывно плодит процессы, не оставляет потомков.
func TestStopForkingCommand(t *testing.T) {
	agent := testutil.StartAgentTree(t, `n=0; while [ $n -lt 3000 ]; do sleep 30 & n=$((n+1)); sleep 0.01; done; true`)
	f := liveFinder()
	var root Process
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		st, err := proc.ReadStat("/proc", agent.Commands[0])
		if err == nil && st.Sid == agent.Commands[0] {
			root = Process{PID: agent.Commands[0], Start: st.Start}
			if tree, err := f.tree(root); err == nil && len(tree) > 10 {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("команда не расплодилась")
		}
	}
	if r := f.Stop("", root); r.Err != nil || len(r.Left) != 0 {
		t.Fatalf("остановка: %+v", r)
	}
	entries, err := os.ReadDir("/proc")
	if err != nil {
		t.Fatal(err)
	}
	pids := []int{}
	for _, e := range entries {
		var pid int
		for _, c := range e.Name() {
			if c < '0' || c > '9' {
				pid = 0
				break
			}
			pid = pid*10 + int(c-'0')
		}
		if pid == 0 {
			continue
		}
		if st, err := proc.ReadStat("/proc", pid); err == nil && st.Sid == root.PID && !st.Ended() {
			pids = append(pids, pid)
		}
	}
	if len(pids) != 0 {
		slices.Sort(pids)
		t.Fatalf("живы процессы сеанса команды: %v", pids)
	}
}
