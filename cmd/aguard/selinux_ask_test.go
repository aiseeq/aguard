package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/cpuwatch"
	"github.com/aiseeq/aguard/internal/testutil"
	"github.com/aiseeq/aguard/internal/track"
	"github.com/aiseeq/akit/v2/proc"
	"github.com/aiseeq/akit/v2/session"
)

// askRig — задание `worker ask` мастера sc2go-master, запущенное сессией sc2go-helper: worker, codex и его команды.
type askRig struct {
	*selinuxRig
	tree testutil.AskTree
	id   string
}

func newAskRig(t *testing.T, alive []string, commands ...string) *askRig {
	t.Helper()
	tree := testutil.StartAskTree(t, false, commands...)
	r := newSelinuxRig(t, fmt.Sprintf("worker-io-%d.scope", tree.Worker), nil)
	created := time.Now().Add(-time.Minute)
	a := &askRig{selinuxRig: r, tree: tree, id: created.Format("0102-1504") + "-ask-ревью"}
	job := cpuwatch.Job{ID: a.id, Master: "sc2go-master", Pid: tree.Worker, Created: created, Owner: &cpuwatch.JobOwner{Pid: 47310, Start: "33478", Name: "sc2go-helper"}}
	b, err := json.Marshal(job)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(r.a.sigJobs.Dir, a.id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "job.json"), b, 0o600); err != nil {
		t.Fatal(err)
	}
	all := map[string]session.Info{"lead": {Name: "lead"}, "sc2go-master": {Name: "sc2go-master"},
		// имя с запуска сменилось: сессию узнают по процессу
		"sc2go-renamed": {Name: "sc2go-renamed", Pid: 47310, ProcStart: "33478"}}
	r.w.alive = func() (map[string]session.Info, error) {
		live := map[string]session.Info{}
		for _, name := range append(alive, "lead") {
			live[name] = all[name]
		}
		return live, nil
	}
	return a
}

// rg под codex в worker ask: письмо — живой сессии, запустившей задание, затем мастеру, затем лиду; команда остановлена,
// worker и codex живы.
func TestSelinuxAskOwner(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		to    string
		alive []string
	}{
		{"sc2go-renamed", []string{"sc2go-renamed", "sc2go-master"}},
		{"sc2go-master", []string{"sc2go-master"}},
		{"lead", nil},
	} {
		t.Run(tc.to, func(t *testing.T) {
			r := newAskRig(t, tc.alive, "sleep 80; true")
			root, child, pid := selinuxCommand(t, r.tree.Commands[0])
			r.start()
			r.deny("rg", pid)
			l := r.sent(1)[0]
			if l.to != tc.to || len(r.removed) != 0 {
				t.Errorf("письмо %s, сняты %v", l.to, r.removed)
			}
			has(t, l.msg, "боец "+r.id+", мастер sc2go-master", "Остановлено", "боец жив")
			if selinuxRunning(r.tree.Commands[0], root.Start) || selinuxRunning(pid, child.Start) {
				t.Error("команда или её потомок живы")
			}
			for _, pid := range []int{r.tree.Worker, r.tree.Codex} {
				if st, err := proc.ReadStat("/proc", pid); err != nil || st.Ended() {
					t.Errorf("pid %d остановлен: %v", pid, err)
				}
			}
		})
	}
}

// Команда вышла раньше разбора, и само задание успело закончиться: его находят по времени отказа. Хозяин назван,
// останавливать нечего.
func TestSelinuxAskCommandEnded(t *testing.T) {
	t.Parallel()
	r := newAskRig(t, []string{"sc2go-master"})
	now := time.Now()
	r.w.finder.Past = func(pid int) (track.Past, bool) {
		return track.Past{Ppid: r.tree.Codex, Comm: "rg", Args: "rg -ao x /proc/1/cmdline", Born: now, Exited: now.Add(time.Second)}, pid == selinuxGonePID
	}
	r.start()
	status := fmt.Sprintf(`{"ended":%q}`, now.Add(70*time.Millisecond).Format(time.RFC3339Nano))
	if err := os.WriteFile(filepath.Join(r.a.sigJobs.Dir, r.id, "status.json"), []byte(status), 0o600); err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Until(now.Add(100 * time.Millisecond))) // отказ не бывает позже разбора
	r.write(r.record("rg", selinuxGonePID, now.Add(50*time.Millisecond)))
	l := r.sent(1)[0]
	if l.to != "sc2go-master" || len(r.removed) != 0 {
		t.Errorf("письмо %s, сняты %v", l.to, r.removed)
	}
	has(t, l.msg, "боец "+r.id+", мастер sc2go-master", "Ничего не остановлено", "команда завершилась до обработки отказа")
}

const selinuxGonePID = 1 << 30 // больше pid_max: такого процесса нет

// Задания по pid нет: письмо лиду всё равно называет scope, а не «хозяин не найден».
func TestSelinuxAskUnknownJob(t *testing.T) {
	t.Parallel()
	r := newAskRig(t, []string{"sc2go-master"}, "sleep 81; true")
	if err := os.RemoveAll(filepath.Join(r.a.sigJobs.Dir, r.id)); err != nil {
		t.Fatal(err)
	}
	_, _, pid := selinuxCommand(t, r.tree.Commands[0])
	r.start()
	r.deny("rg", pid)
	l := r.sent(1)[0]
	if l.to != "lead" {
		t.Errorf("письмо %s", l.to)
	}
	has(t, l.msg, "боец "+r.unit, "Остановлено")
}

// Лавина и повтор снимают задание целиком, как у бойца в своей службе; на отказ меньше порога оно остаётся.
func TestSelinuxAskRemoved(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		denials []int // отказов каждой следующей команде
		removed bool
		why     string
	}{
		{"меньше порога", []int{19}, false, ""},
		{"серия", []int{20}, true, "серия, отказов подряд 20"},
		{"повтор", []int{1, 1}, true, "повтор после остановки"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newAskRig(t, []string{"sc2go-master"}, "sleep 82; true")
			r.start()
			_, _, pid := selinuxCommand(t, r.tree.Commands[0])
			for i, n := range tc.denials {
				if i > 0 { // новая команда того же задания; старт известен до тика (10 мс), а письмо бывает сразу после остановки
					time.Sleep(2 * r.cfg.Window.D())
					next := testutil.StartAskTree(t, false, "sleep 83; true")
					_, _, pid = selinuxCommand(t, next.Commands[0])
				}
				for range n {
					r.deny("k.test", pid)
				}
				r.wait("письмо", func() bool { return len(r.letters) > i })
			}
			stop := "systemctl --user stop " + r.unit
			if tc.removed {
				r.wait("письмо о снятии", func() bool { return strings.Contains(r.letters[len(r.letters)-1].msg, stop) })
			} else {
				time.Sleep(2 * r.cfg.Window.D())
			}
			r.mu.Lock()
			defer r.mu.Unlock()
			last := r.letters[len(r.letters)-1]
			if last.to != "sc2go-master" || strings.Contains(last.msg, stop) != tc.removed {
				t.Errorf("письмо %+v", last)
			}
			has(t, last.msg, tc.why)
			if want := map[bool][]string{true: {r.unit}}[tc.removed]; !slices.Equal(r.removed, want) {
				t.Errorf("сняты %v, ожидалось %v", r.removed, want)
			}
		})
	}
}

// --fg до конца, со своей остановкой: worker по SIGTERM вышел один, codex добит вместе со scope.
func TestSelinuxAskStopsScope(t *testing.T) {
	t.Parallel()
	r := newAskRig(t, []string{"sc2go-master"}, "sleep 84; true")
	own := r.a.newSelinuxWatch()
	own.finder.Cgroup = r.w.finder.Cgroup
	r.a.cgroupDir = t.TempDir()
	slice := filepath.Join(r.a.cgroupDir, fmt.Sprintf("user.slice/user-%d.slice/user@%d.service/agents.slice", r.a.uid, r.a.uid))
	if _, err := r.a.agentScopeProcs(r.unit); err == nil {
		t.Error("agents.slice нет, а scope будто бы пуст")
	}
	scope := filepath.Join(slice, r.unit)
	if err := os.MkdirAll(scope, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(scope, "cgroup.procs"), []byte(strconv.Itoa(r.tree.Worker)+"\n"+strconv.Itoa(r.tree.Codex)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var commands []string
	r.a.forkguardExec = func(_ context.Context, name string, args ...string) error {
		commands = append(commands, strings.Join(append([]string{name}, args...), " "))
		if st, err := proc.ReadStat("/proc", r.tree.Worker); err == nil && !st.Ended() {
			t.Error("scope остановлен раньше, чем вышел worker")
		}
		return errors.Join(r.tree.EndCodex(), os.RemoveAll(scope))
	}
	if err := own.stopFighter(t.Context(), r.unit, time.Now()); err != nil {
		t.Fatal(err)
	}
	if want := []string{"systemctl --user stop " + r.unit}; !slices.Equal(commands, want) {
		t.Errorf("команды %v, ожидалось %v", commands, want)
	}
	if err := own.stopFighter(t.Context(), r.unit, time.Now()); err != nil || len(commands) != 1 {
		t.Errorf("scope уже нет: %v, команды %v", err, commands)
	}
}

// Снятию передаётся время отказа, а не разбора: по нему задание отличают от нового с тем же pid.
func TestSelinuxAskRemovedByDenialTime(t *testing.T) {
	t.Parallel()
	r := newAskRig(t, []string{"sc2go-master"}, "sleep 85; true")
	_, _, pid := selinuxCommand(t, r.tree.Commands[0])
	denied := make(chan time.Time, 1)
	r.w.stopFighter = func(_ context.Context, _ string, at time.Time) error { denied <- at; return nil }
	first := time.Now()
	r.start()
	time.Sleep(time.Until(first.Add(200 * time.Millisecond))) // разбор заметно позже отказа
	for range r.cfg.FighterDenials {
		r.write(r.record("k.test", pid, first))
	}
	select {
	case at := <-denied:
		if at.Sub(first).Abs() > time.Millisecond {
			t.Errorf("передано %v, отказ был в %v", at, first)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("задание не снято")
	}
}
