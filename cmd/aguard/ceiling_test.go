package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/aiseeq/aguard/internal/activity"
	"github.com/aiseeq/aguard/internal/ceiling"
	"github.com/aiseeq/akit/v2/session"
	"golang.org/x/sys/unix"
)

func TestParseCeilingOOM(t *testing.T) {
	log := strings.Join([]string{
		`{"MESSAGE":"oom-kill:constraint=CONSTRAINT_MEMCG,oom_memcg=/user.slice/agents.slice/agent-demo-42.scope,task_memcg=/user.slice/agents.slice/agent-demo-42.scope,task=cc1,pid=99,uid=1000","__REALTIME_TIMESTAMP":"1000000000"}`,
		`{"MESSAGE":"Memory cgroup out of memory: Killed process 99 (cc1) total-vm:100kB, anon-rss: 2048kB, file-rss:0kB","__REALTIME_TIMESTAMP":"1001000000"}`,
	}, "\n")
	got, _, err := parseCeilingOOMJSON(log, "agent-demo-42.scope", time.Time{})
	if err != nil || len(got) != 1 || got[0].PID != 99 || got[0].Name != "cc1" || got[0].RSS != 2<<20 {
		t.Fatalf("victims: %+v err=%v", got, err)
	}
	other, _, err := parseCeilingOOMJSON(log, "agent-other-3.scope", time.Time{})
	if err != nil || len(other) != 0 {
		t.Fatalf("wrong scope victims: %+v err=%v", other, err)
	}
}

// Жертва принадлежит cgroup из своего заголовка; без заголовка решает множество PID scope.
func TestParseCeilingOOMAttribution(t *testing.T) {
	const own, foreign = "/agents.slice/agent-demo-1.scope", "/agents.slice/agent-other-2.scope"
	header := func(kind, cgroup string, pid int) string {
		return fmt.Sprintf("oom-kill:constraint=%s,task_memcg=%s,task=worker,pid=%d,uid=1000", kind, cgroup, pid)
	}
	memcg := "CONSTRAINT_MEMCG,nodemask=(null),cpuset=user.slice,mems_allowed=0,oom_memcg=" + own
	global := "CONSTRAINT_NONE,nodemask=(null),cpuset=user.slice,mems_allowed=0,global_oom"
	victim := func(pid int) string {
		return fmt.Sprintf("Memory cgroup out of memory: Killed process %d (worker) total-vm:1kB, anon-rss:4096kB, file-rss:0kB", pid)
	}
	cases := []struct {
		name string
		rows []string
		pids map[int]bool
		want []int
	}{
		{name: "свой OOM", rows: []string{header(memcg, own, 42), victim(42)}, want: []int{42}},
		{name: "вложенная cgroup своей сессии", rows: []string{header(memcg, own+"/child", 42), victim(42)}, want: []int{42}},
		{name: "похожее имя", rows: []string{header(memcg, own+"x", 42), victim(42)}},
		{name: "общий OOM после своего", rows: []string{header(memcg, own, 42), victim(42), header(global, foreign, 77), victim(77)}, want: []int{42}},
		{name: "общий OOM снял своего", rows: []string{header(global, own, 42), victim(42)}, want: []int{42}},
		{name: "чужая жертва без заголовка после своей", rows: []string{header(memcg, own, 42), victim(42), victim(77)}, want: []int{42}},
		{name: "свой заголовок без жертвы, затем чужая", rows: []string{header(memcg, own, 42), victim(77)}},
		{name: "PID выдан снова, второго заголовка нет", rows: []string{header(memcg, own, 42), victim(42), victim(42)}, want: []int{42}},
		{name: "своя без заголовка", rows: []string{victim(42)}, pids: map[int]bool{42: true}, want: []int{42}},
		{name: "заголовок сильнее старого PID", rows: []string{header(memcg, foreign, 42), victim(42)}, pids: map[int]bool{42: true}},
		{name: "строки двух OOM вперемешку", rows: []string{header(memcg, own, 42), header(memcg, foreign, 77), "Tasks state (memory values in pages):", victim(77), victim(42)}, want: []int{42}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var raw []string
			for i, message := range tc.rows {
				b, err := json.Marshal(map[string]string{"MESSAGE": message, "__REALTIME_TIMESTAMP": strconv.Itoa(2000000000 + i)})
				if err != nil {
					t.Fatal(err)
				}
				raw = append(raw, string(b))
			}
			victims, _, err := parseCeilingOOMJSONForPIDs(strings.Join(raw, "\n"), "agent-demo-1.scope", time.Time{}, tc.pids)
			if err != nil {
				t.Fatal(err)
			}
			var got []int
			for _, v := range victims {
				got = append(got, v.PID)
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("жертвы %v, нужны %v", got, tc.want)
			}
		})
	}
}

// Пауза после настоящего прохода: по обе стороны от проверяемой сессии — далёкие от потолка (memory.max 1 ГиБ).
func TestCeilingPauseAfterRound(t *testing.T) {
	const gib = int64(1 << 30)
	const fast = 200 * time.Millisecond
	write := func(t *testing.T, path, text string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cases := []struct {
		name     string
		interval time.Duration
		prepare  func(t *testing.T, a *app, root string, st *ceiling.State)
		broken   func(t *testing.T, a *app, state string) // после записи состояний
		want     time.Duration
	}{
		{name: "все далеко", interval: fast, want: time.Second},
		{name: "ровно половина", interval: fast, want: time.Second, prepare: func(t *testing.T, _ *app, root string, _ *ceiling.State) {
			write(t, filepath.Join(root, "memory.current"), strconv.FormatInt(gib/2, 10))
		}},
		{name: "одна выше половины", interval: fast, want: fast, prepare: func(t *testing.T, _ *app, root string, _ *ceiling.State) {
			write(t, filepath.Join(root, "memory.current"), strconv.FormatInt(gib/2+1, 10))
		}},
		{name: "настройка длиннее секунды", interval: 1500 * time.Millisecond, want: 1500 * time.Millisecond},
		{name: "письмо ждёт жертв", interval: fast, want: fast, prepare: func(_ *testing.T, _ *app, _ string, st *ceiling.State) {
			st.OOMPendingCount, st.OOMPendingAt = 1, time.Now().Add(time.Hour)
		}},
		{name: "письмо ушло, запись ожидания осталась", interval: fast, want: time.Second, prepare: func(_ *testing.T, _ *app, _ string, st *ceiling.State) {
			st.OOM, st.OOMNotified, st.OOMPendingCount, st.OOMPendingAt = 1, 1, 1, time.Now().Add(-time.Hour)
		}},
		{name: "письмо ушло, записи о нём нет", interval: fast, want: time.Second, prepare: func(_ *testing.T, a *app, _ string, st *ceiling.State) {
			st.OOMPendingCount, st.OOMPendingAt = 1, time.Now().Add(-time.Hour)
			a.ceilingNotified = map[string]int64{st.Unit: 1}
		}},
		{name: "новый OOM", interval: fast, want: fast, prepare: func(t *testing.T, _ *app, root string, _ *ceiling.State) {
			write(t, filepath.Join(root, "memory.events"), "oom_kill 1\n")
		}},
		{name: "письмо не ушло", interval: fast, want: fast, prepare: func(t *testing.T, a *app, root string, st *ceiling.State) {
			write(t, filepath.Join(root, "memory.events"), "oom_kill 1\n")
			st.OOMPendingCount, st.OOMPendingAt = 1, time.Now().Add(-time.Hour)
			a.ceilingJournalSource = func(context.Context, string, time.Time) ([]oomVictim, time.Time, error) {
				return []oomVictim{{PID: 42, Name: "worker"}}, time.Now(), nil
			}
			a.ceilingNoticeSend = func(ceiling.State, []oomVictim, int64, int64, int64, map[string]session.Info, error) error {
				return errors.New("нет связи")
			}
		}},
		{name: "scope пропал", interval: fast, want: fast, prepare: func(t *testing.T, _ *app, root string, _ *ceiling.State) {
			if err := os.RemoveAll(root); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "замер не прочитан", interval: fast, want: fast, prepare: func(t *testing.T, _ *app, root string, _ *ceiling.State) {
			if err := os.Remove(filepath.Join(root, "memory.current")); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "состояние не разобрано", interval: fast, want: fast, broken: func(t *testing.T, _ *app, state string) {
			write(t, state, "{")
		}},
		{name: "файл состояния недоступен", interval: fast, want: fast, broken: func(t *testing.T, _ *app, state string) {
			if err := os.Remove(state); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("no-such", state); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "scope не проверен", interval: fast, want: fast, prepare: func(t *testing.T, _ *app, root string, _ *ceiling.State) {
			if err := os.RemoveAll(root); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(filepath.Base(root), root); err != nil { // ссылка на себя: ELOOP
				t.Fatal(err)
			}
		}},
		{name: "реестр сессий не прочитан", interval: fast, want: fast, broken: func(_ *testing.T, a *app, _ string) {
			a.ceilingAliveAt, a.ceilingAliveErr = time.Now().Add(time.Hour), errors.New("нет реестра")
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			slice := filepath.Join(home, "cg")
			a := scenarioApp(home)
			for _, unit := range []string{"agent-far-2.scope", "agent-near-1.scope", "agent-zfar-3.scope"} {
				reviewCeilingScope(t, slice, unit, "oom_kill 0\n")
				st := ceiling.State{Unit: unit, Base: gib, By: "cl", OOMSeen: true}
				if tc.prepare != nil && unit == "agent-near-1.scope" {
					tc.prepare(t, a, filepath.Join(slice, unit), &st)
				}
				if err := ceiling.Write(ceiling.StatePath(home, unit), st); err != nil {
					t.Fatal(err)
				}
			}
			if tc.broken != nil {
				tc.broken(t, a, ceiling.StatePath(home, "agent-near-1.scope"))
			}
			old := ceilingPoll
			t.Cleanup(func() { ceilingPoll = old })
			got := time.Duration(-1)
			ceilingPoll = func(_ []unix.PollFd, ms int) (int, error) {
				got = time.Duration(ms) * time.Millisecond
				return 0, nil
			}
			if err := a.ceilingIteration(context.Background(), context.Background(), slice, tc.interval, nil); err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Fatalf("пауза %s, нужна %s", got, tc.want)
			}
		})
	}
}

// Каталог состояний не прочитан: следить не за чем, пауза короткая по часам.
func TestCeilingPauseAfterFailedPass(t *testing.T) {
	a := scenarioApp(t.TempDir())
	old := ceilingReadDir
	t.Cleanup(func() { ceilingReadDir = old })
	ceilingReadDir = func(string) ([]os.DirEntry, error) { return nil, errors.New("нет чтения") }
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		err := a.ceilingIteration(t.Context(), t.Context(), "", 200*time.Millisecond, nil)
		if took := time.Since(start); err == nil || took != 200*time.Millisecond {
			t.Fatalf("пауза %s, ошибка %v", took, err)
		}
	})
}

func TestCeilingPauseWithoutWait(t *testing.T) {
	if got := ceilingPause(0, false); got != 0 {
		t.Fatalf("проход без сна получил паузу %s", got)
	}
}

// Событие memory.events (POLLPRI) прерывает и длинную паузу.
func TestCeilingEventWakesLongPause(t *testing.T) {
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = unix.Close(fds[1]) })
	if err := unix.Sendto(fds[1], []byte{1}, unix.MSG_OOB, nil); err != nil {
		t.Fatal(err)
	}
	a := scenarioApp(t.TempDir())
	start := time.Now()
	a.waitCeiling(context.Background(), 30*time.Second, []*os.File{os.NewFile(uintptr(fds[0]), "events")})
	if took := time.Since(start); took > 10*time.Second {
		t.Fatalf("событие не разбудило цикл: ждал %s", took)
	}
}

func TestCeilingJournalTimestampFiltering(t *testing.T) {
	log := strings.Join([]string{
		`{"MESSAGE":"oom-kill:constraint=CONSTRAINT_MEMCG,oom_memcg=/agents.slice/agent-demo-1.scope,task_memcg=/agents.slice/agent-demo-1.scope,task=old,pid=10,uid=1000","__REALTIME_TIMESTAMP":"999000000"}`,
		`{"MESSAGE":"Memory cgroup out of memory: Killed process 10 (old) total-vm:1kB, anon-rss: 1kB","__REALTIME_TIMESTAMP":"999100000"}`,
		`{"MESSAGE":"oom-kill:constraint=CONSTRAINT_MEMCG,oom_memcg=/agents.slice/agent-demo-1.scope,task_memcg=/agents.slice/agent-demo-1.scope,task=new,pid=11,uid=1000","__REALTIME_TIMESTAMP":"1001000000"}`,
		`{"MESSAGE":"Memory cgroup out of memory: Killed process 11 (new) total-vm:1kB, anon-rss: 2kB","__REALTIME_TIMESTAMP":"1002000000"}`,
	}, "\n")
	victims, latest, err := parseCeilingOOMJSON(log, "agent-demo-1.scope", time.Unix(1000, 0))
	if err != nil || len(victims) != 1 || victims[0].Name != "new" || !latest.Equal(time.Unix(1002, 0)) {
		t.Fatalf("victims=%+v latest=%v err=%v", victims, latest, err)
	}
}

func reviewCeilingScope(t *testing.T, slice, unit, events string) {
	t.Helper()
	dir := filepath.Join(slice, unit)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	for name, value := range map[string]string{
		"memory.stat":    "file 0\nshmem 0\n",
		"memory.current": "0\n",
		"memory.max":     "1073741824\n",
		"memory.events":  events,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
}

func emptyCeilingJournalSource() func(context.Context, string, time.Time) ([]oomVictim, time.Time, error) {
	return func(context.Context, string, time.Time) ([]oomVictim, time.Time, error) {
		return nil, time.Time{}, nil
	}
}

func TestCeilingNoticePersistedBeforePropertyFailure(t *testing.T) {
	home := t.TempDir()
	slice, unit := filepath.Join(home, "cg"), "agent-demo-1.scope"
	reviewCeilingScope(t, slice, unit, "oom_kill 1\n")
	statePath := ceiling.StatePath(home, unit)
	if err := ceiling.Write(statePath, ceiling.State{Unit: unit, Base: 2 << 30, By: "cl", OOMSeen: true}); err != nil {
		t.Fatal(err)
	}
	old := ceilingSetProperty
	ceilingSetProperty = func(string, int64) error { return errors.New("unit not loaded") }
	t.Cleanup(func() { ceilingSetProperty = old })
	sent := 0
	a := &app{home: home, log: slog.New(slog.DiscardHandler), act: activity.New(filepath.Join(home, "act"), time.Now()),
		ceilingAlive: map[string]session.Info{}, ceilingAliveAt: time.Now().Add(time.Hour),
		ceilingJournalSource: func(context.Context, string, time.Time) ([]oomVictim, time.Time, error) {
			return []oomVictim{{PID: 5, Name: "grow", RSS: 1 << 30}}, time.Now(), nil
		},
		ceilingNoticeSend: func(_ ceiling.State, _ []oomVictim, count, _, _ int64, _ map[string]session.Info, _ error) error {
			sent += int(count)
			return nil
		},
	}
	for range 3 {
		if err := a.ceilingIteration(context.Background(), context.Background(), slice, 0, nil); err != nil {
			t.Fatal(err)
		}
	}
	if sent != 1 {
		t.Fatalf("one OOM counted %d times", sent)
	}
}

func TestCeilingGoneBoundsFailedNoticeAndUsesEventCount(t *testing.T) {
	home := t.TempDir()
	unit := "agent-demo-3.scope"
	path := ceiling.StatePath(home, unit)
	state := ceiling.State{Unit: unit, Base: 1 << 30, By: "cl", OOM: 7, OOMNotified: 4, MissingAt: time.Now().Add(-time.Hour)}
	if err := ceiling.Write(path, state); err != nil {
		t.Fatal(err)
	}
	queries, notices := 0, 0
	a := &app{home: home, log: slog.New(slog.DiscardHandler), act: activity.New(filepath.Join(home, "act"), time.Now()),
		ceilingAlive: map[string]session.Info{}, ceilingAliveAt: time.Now().Add(time.Hour),
		ceilingJournalSource: func(context.Context, string, time.Time) ([]oomVictim, time.Time, error) {
			queries++
			return []oomVictim{{PID: 5, Name: "grow", RSS: 1 << 30}}, time.Now(), nil
		},
		ceilingNoticeSend: func(_ ceiling.State, _ []oomVictim, count, _, _ int64, _ map[string]session.Info, _ error) error {
			notices += int(count)
			return errors.New("session unavailable")
		},
	}
	a.ceilingGone(context.Background(), path, state)
	if queries != 1 || notices != 3 {
		t.Fatalf("queries=%d notified count=%d", queries, notices)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("old failed state retained: %v", err)
	}
}

func TestCeilingMissingAtClearedWhenScopeAppears(t *testing.T) {
	home := t.TempDir()
	unit := "agent-demo-2.scope"
	slice := filepath.Join(home, "cg")
	path := ceiling.StatePath(home, unit)
	state := ceiling.State{Unit: unit, Base: 1 << 30, By: "cl"}
	if err := ceiling.Write(path, state); err != nil {
		t.Fatal(err)
	}
	a := &app{home: home, log: slog.New(slog.DiscardHandler), act: activity.New(filepath.Join(home, "act"), time.Now()),
		ceilingAlive: map[string]session.Info{}, ceilingAliveAt: time.Now().Add(time.Hour),
		ceilingJournalSource: emptyCeilingJournalSource(),
	}
	if err := a.ceilingIteration(context.Background(), context.Background(), slice, 0, nil); err != nil {
		t.Fatal(err)
	}
	reviewCeilingScope(t, slice, unit, "oom_kill 0\n")
	if err := a.ceilingIteration(context.Background(), context.Background(), slice, 0, nil); err != nil {
		t.Fatal(err)
	}
	got, err := ceiling.Read(path)
	if err != nil || !got.MissingAt.IsZero() {
		t.Fatalf("MissingAt=%v err=%v", got.MissingAt, err)
	}
}

func TestParseCeilingOOMUsesScopePIDWithoutHeader(t *testing.T) {
	raw := `{"MESSAGE":"Memory cgroup out of memory: Killed process 42 (worker) total-vm:1kB, anon-rss: 4096kB","__REALTIME_TIMESTAMP":"2000000000"}`
	victims, _, err := parseCeilingOOMJSONForPIDs(raw, "agent-demo-1.scope", time.Time{}, map[int]bool{42: true})
	if err != nil || len(victims) != 1 || victims[0].Name != "worker" || victims[0].RSS != 4<<20 {
		t.Fatalf("victims=%+v err=%v", victims, err)
	}
	if _, _, err := parseCeilingOOMJSON(`{"MESSAGE":"Killed process bad (x) anon-rss: 1kB","__REALTIME_TIMESTAMP":"2000000000"}`, "agent-demo-1.scope", time.Time{}); err == nil {
		t.Fatal("malformed pid was silently ignored")
	}
}

func TestCeilingEventCountSendsWithoutJournalVictims(t *testing.T) {
	home := t.TempDir()
	slice, unit := filepath.Join(home, "cg"), "agent-count-1.scope"
	reviewCeilingScope(t, slice, unit, "oom_kill 4\n")
	path := ceiling.StatePath(home, unit)
	if err := ceiling.Write(path, ceiling.State{Unit: unit, Base: 100 << 20, By: "cl", OOMSeen: true, OOM: 3, OOMNotified: 3}); err != nil {
		t.Fatal(err)
	}
	count, victims := int64(0), -1
	old := ceilingSetProperty
	ceilingSetProperty = func(string, int64) error { return nil }
	t.Cleanup(func() { ceilingSetProperty = old })
	a := &app{home: home, log: slog.New(slog.DiscardHandler), act: activity.New(filepath.Join(home, "act"), time.Now()),
		ceilingAlive: map[string]session.Info{}, ceilingAliveAt: time.Now().Add(time.Hour),
		ceilingJournalSource: emptyCeilingJournalSource(),
		ceilingNoticeSend: func(_ ceiling.State, got []oomVictim, n, _, _ int64, _ map[string]session.Info, _ error) error {
			victims, count = len(got), n
			return nil
		},
	}
	if err := a.ceilingIteration(context.Background(), context.Background(), slice, 0, nil); err != nil {
		t.Fatal(err)
	}
	state, err := ceiling.Update(path, func(state *ceiling.State) error {
		state.OOMPendingAt = time.Now().Add(-3 * time.Second)
		return nil
	})
	if err != nil || state.OOMPendingAt.IsZero() {
		t.Fatalf("set elapsed journal grace: %+v %v", state, err)
	}
	if err := a.ceilingIteration(context.Background(), context.Background(), slice, 0, nil); err != nil {
		t.Fatal(err)
	}
	if count != 1 || victims != 0 {
		t.Fatalf("count=%d victims=%d", count, victims)
	}
}

func TestCeilingStateNotRewrittenWhenUnchanged(t *testing.T) {
	home := t.TempDir()
	unit := "agent-stable-8.scope"
	slice := filepath.Join(home, "cg")
	root := filepath.Join(slice, unit)
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	for name, value := range map[string]string{
		"memory.stat":    "file 0\nshmem 0\n",
		"memory.current": "0\n",
		"memory.max":     "134217728\n",
		"memory.events":  "oom_kill 0\n",
	} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	path := ceiling.StatePath(home, unit)
	if err := ceiling.Write(path, ceiling.State{Unit: unit, Base: 128 << 20, By: "cl"}); err != nil {
		t.Fatal(err)
	}
	a := &app{home: home, log: slog.New(slog.DiscardHandler), act: activity.New(filepath.Join(home, "act"), time.Now()),
		ceilingAlive: map[string]session.Info{}, ceilingAliveAt: time.Now().Add(time.Hour),
		ceilingJournalSource: emptyCeilingJournalSource(),
	}
	if err := a.ceilingIteration(context.Background(), context.Background(), slice, 0, nil); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(20 * time.Millisecond)
	if err := a.ceilingIteration(context.Background(), context.Background(), slice, 0, nil); err != nil {
		t.Fatal(err)
	}
	after, err := os.Stat(path)
	if err != nil || !after.ModTime().Equal(before.ModTime()) {
		t.Fatalf("unchanged state rewritten: before=%v after=%v err=%v", before.ModTime(), after.ModTime(), err)
	}
}

func TestCeilingRoundContinuesAfterScopeError(t *testing.T) {
	home := t.TempDir()
	stateDir := filepath.Join(home, ".local", "state", "aguard", "ceiling")
	slice := filepath.Join(home, "cg", "agents.slice")
	if err := os.MkdirAll(stateDir, 0700); err != nil {
		t.Fatal(err)
	}
	for _, unit := range []string{"agent-a-1.scope", "agent-b-2.scope"} {
		if err := ceiling.Write(ceiling.StatePath(home, unit), ceiling.State{Unit: unit, Base: 200 << 20, Swap: ceilingState{}.Swap, By: "cl"}); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(slice, "agent-a-1.scope"), 0700); err != nil {
		t.Fatal(err)
	}
	good := filepath.Join(slice, "agent-b-2.scope")
	if err := os.MkdirAll(good, 0700); err != nil {
		t.Fatal(err)
	}
	for name, value := range map[string]string{"memory.stat": "file 0\nshmem 0\n", "memory.current": "0\n", "memory.max": "100\n", "memory.events": "oom_kill 0\n"} {
		if err := os.WriteFile(filepath.Join(good, name), []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	var set []string
	old := ceilingSetProperty
	ceilingSetProperty = func(unit string, n int64) error { set = append(set, unit); return nil }
	t.Cleanup(func() { ceilingSetProperty = old })
	a := &app{home: home, stateDir: filepath.Join(home, ".local", "state", "aguard"), cgroupDir: filepath.Join(home, "cg", "agents.slice"), log: slog.Default(), act: activity.New(filepath.Join(home, "activity"), time.Now()),
		ceilingJournalSource: emptyCeilingJournalSource(),
	}
	if err := a.ceilingIteration(context.Background(), context.Background(), slice, 0, nil); err != nil {
		t.Fatal(err)
	}
	if len(set) != 1 || set[0] != "agent-b-2.scope" {
		t.Fatalf("scope failure interrupted pass: %v", set)
	}
}

func TestCeilingGoneSendsJournalNoticeBeforeRemovingState(t *testing.T) {
	home := t.TempDir()
	path := ceiling.StatePath(home, "agent-race-123.scope")
	st := ceiling.State{Unit: "agent-race-123.scope", Base: 1 << 30, Swap: 256 << 20, By: "cl", OOM: 1, OOMNotified: 0, MissingAt: time.Now().Add(-3 * time.Minute)}
	if err := ceiling.Write(path, st); err != nil {
		t.Fatal(err)
	}
	notified := false
	a := &app{
		home:           home,
		log:            slog.Default(),
		ceilingLimits:  map[string]int64{st.Unit: 2 << 30},
		ceilingShmem:   map[string]int64{st.Unit: 64 << 20},
		ceilingAlive:   map[string]session.Info{},
		ceilingAliveAt: time.Now(),
		ceilingJournalSource: func(_ context.Context, unit string, after time.Time) ([]oomVictim, time.Time, error) {
			if unit != st.Unit || !after.Before(time.Now()) {
				t.Fatalf("journal query unit=%s after=%v", unit, after)
			}
			return []oomVictim{{PID: 900, Name: "cc1", RSS: 8 << 20}}, time.Now(), nil
		},
		ceilingNoticeSend: func(got ceiling.State, victims []oomVictim, count, max, shmem int64, _ map[string]session.Info, _ error) error {
			if _, err := os.Stat(path); err != nil {
				t.Fatalf("state disappeared before notice: %v", err)
			}
			if got.Unit != st.Unit || len(victims) != 1 || count != 1 || max != 2<<30 || shmem != 64<<20 {
				t.Fatalf("notice state=%+v victims=%+v count=%d max=%d shmem=%d", got, victims, count, max, shmem)
			}
			notified = true
			return nil
		},
	}
	a.ceilingGone(context.Background(), path, st)
	if !notified {
		t.Fatal("journal OOM notice was not delivered")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("state was not removed after notice: %v", err)
	}
}

func TestCeilingOOMClaudePIDRoutesToLead(t *testing.T) {
	to, killed := ceilingOOMRoute("demo", []oomVictim{{PID: 77, Name: "cc1"}}, map[string]session.Info{"demo": {Pid: 77}}, 77)
	if to != "lead" || !killed {
		t.Fatalf("route %q killed=%v", to, killed)
	}
	to, killed = ceilingOOMRoute("demo", []oomVictim{{PID: 78, Name: "claude"}}, map[string]session.Info{"demo": {Pid: 77}}, 77)
	if to != "demo" || killed {
		t.Fatalf("name-based false match: %q %v", to, killed)
	}
}

func TestCeilingPassNoteAtMostEveryTenMinutes(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	due, next := ceilingPassNext(start, time.Time{})
	if !due {
		t.Fatal("initial note not due")
	}
	for i := 1; i < 3000; i++ {
		now := start.Add(time.Duration(i) * 200 * time.Millisecond)
		due, next = ceilingPassNext(now, next)
		if due {
			t.Fatalf("extra pass note after %s", now.Sub(start))
		}
	}
	due, _ = ceilingPassNext(start.Add(10*time.Minute), next)
	if !due {
		t.Fatal("10 minute pass note missing")
	}
}

func TestCeilingUnlimitedScopeIsNotManaged(t *testing.T) {
	home := t.TempDir()
	unit := "agent-demo-55.scope"
	slice := filepath.Join(home, "cg", "agents.slice")
	root := filepath.Join(slice, unit)
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	for name, value := range map[string]string{
		"memory.stat":    "file 0\nshmem 0\n",
		"memory.current": "0\n",
		"memory.max":     "max\n",
		"memory.events":  "oom_kill 0\n",
	} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := ceiling.Write(ceiling.StatePath(home, unit), ceiling.State{Unit: unit, Base: 1 << 30, By: "cl"}); err != nil {
		t.Fatal(err)
	}
	procRoot := filepath.Join(home, "proc")
	if err := os.MkdirAll(filepath.Join(procRoot, "self"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(procRoot, "self/cgroup"), []byte("0::/agents.slice/"+unit+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	var set int
	old := ceilingSetProperty
	ceilingSetProperty = func(string, int64) error { set++; return nil }
	t.Cleanup(func() { ceilingSetProperty = old })
	var out bytes.Buffer
	a := &app{home: home, procDir: procRoot, cgroupDir: filepath.Join(home, "cg"), out: &out,
		log: slog.New(slog.DiscardHandler), act: activity.New(filepath.Join(home, "act"), time.Now()),
		ceilingAlive: map[string]session.Info{}, ceilingAliveAt: time.Now().Add(time.Hour)}
	if err := a.ceilingIteration(context.Background(), context.Background(), slice, 0, nil); err != nil {
		t.Fatal(err)
	}
	if set != 0 {
		t.Fatalf("unlimited scope got a ceiling: %d", set)
	}
	if err := a.ceilingCmd(nil); err != nil || strings.TrimSpace(out.String()) != "потолка нет" {
		t.Fatalf("output=%q err=%v", out.String(), err)
	}
}

func TestCeilingCommandNoScope(t *testing.T) {
	dir := t.TempDir()
	stateDir := filepath.Join(dir, ".local", "state", "aguard")
	proc := filepath.Join(dir, "proc")
	if err := os.MkdirAll(filepath.Join(proc, "self"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(proc, "self/cgroup"), []byte("0::/user.slice\n"), 0600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	a := &app{out: &out, home: dir, stateDir: stateDir, procDir: proc, cgroupDir: filepath.Join(dir, "cg")}
	if err := a.ceilingCmd([]string{"8G"}); err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(out.String()) != "потолка нет" {
		t.Fatalf("output %q", out.String())
	}
	if _, err := os.Stat(filepath.Join(a.stateDir, "ceiling")); !os.IsNotExist(err) {
		t.Fatalf("unexpected state: %v", err)
	}
}

func TestCeilingCommandRaisesAndDefersLowering(t *testing.T) {
	dir := t.TempDir()
	stateDir := filepath.Join(dir, ".local", "state", "aguard", "ceiling")
	proc := filepath.Join(dir, "proc")
	scope := "agent-demo-123.scope"
	rel := "user.slice/agents.slice/" + scope
	if err := os.MkdirAll(filepath.Join(proc, "self"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(proc, "self/cgroup"), []byte("0::/"+rel+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cg := filepath.Join(dir, "cg", rel)
	if err := os.MkdirAll(cg, 0700); err != nil {
		t.Fatal(err)
	}
	for name, value := range map[string]string{"memory.max": "104857600\n", "memory.stat": "file 0\nshmem 0\n", "memory.current": "200000000\n"} {
		if err := os.WriteFile(filepath.Join(cg, name), []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(stateDir, 0700); err != nil {
		t.Fatal(err)
	}
	statePath := ceiling.StatePath(dir, scope)
	seed := ceilingState{Unit: scope, Base: 80 << 20, Swap: 256 << 20, By: "cl"}
	if err := ceiling.Write(statePath, seed); err != nil {
		t.Fatal(err)
	}
	var calls []string
	old := ceilingSetProperty
	ceilingSetProperty = func(unit string, n int64) error { calls = append(calls, unit+":"+strconv.FormatInt(n, 10)); return nil }
	t.Cleanup(func() { ceilingSetProperty = old })
	var out bytes.Buffer
	a := &app{out: &out, home: dir, stateDir: filepath.Join(dir, ".local", "state", "aguard"), procDir: proc, cgroupDir: filepath.Join(dir, "cg")}
	if err := a.ceilingCmd([]string{"200M"}); err != nil {
		t.Fatal(err)
	}
	if len(calls) != 1 || calls[0] != scope+":"+strconv.FormatInt(ceiling.Target(200<<20, 0), 10) {
		t.Fatalf("raise calls %v", calls)
	}
	calls = nil
	if err := a.ceilingCmd([]string{"50M"}); err != nil {
		t.Fatal(err)
	}
	if len(calls) != 0 {
		t.Fatalf("lowering must be deferred, calls %v", calls)
	}
	got, err := ceiling.Read(statePath)
	if err != nil {
		t.Fatal(err)
	}
	if got.Base != 50<<20 || got.By != "demo" || got.At.IsZero() {
		t.Fatalf("updated ceiling state %+v", got)
	}
}

func TestCeilingIterationReadsInputsOnce(t *testing.T) {
	home := t.TempDir()
	slice, unit := filepath.Join(home, "cg"), "agent-once-1.scope"
	reviewCeilingScope(t, slice, unit, "oom_kill 0\n")
	statePath := ceiling.StatePath(home, unit)
	if err := ceiling.Write(statePath, ceiling.State{Unit: unit, Base: 1 << 30, By: "cl", OOMSeen: true}); err != nil {
		t.Fatal(err)
	}
	oldDir, oldOpenEvents, oldReadEvents := ceilingReadDir, ceilingOpenEvents, ceilingReadEventValues
	dirReads, stateReads, eventOpens, eventReads := 0, 0, 0, 0
	ceilingReadDir = func(path string) ([]os.DirEntry, error) { dirReads++; return oldDir(path) }
	ceilingOpenEvents = func(path string) (*os.File, error) { eventOpens++; return oldOpenEvents(path) }
	ceilingReadEventValues = func(path string, reader io.Reader) (map[string]int64, error) {
		eventReads++
		return oldReadEvents(path, reader)
	}
	t.Cleanup(func() {
		ceilingReadDir, ceilingOpenEvents, ceilingReadEventValues = oldDir, oldOpenEvents, oldReadEvents
	})
	t.Cleanup(ceiling.SetReadUnlockedObserver(func(path string) {
		if path == statePath {
			stateReads++
		}
	}))
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	cancel()
	oldPoll := ceilingPoll
	t.Cleanup(func() { ceilingPoll = oldPoll })
	var polls []int // мс каждого ожидания; настоящий poll проверяет TestCeilingEventWakesLongPause
	ceilingPoll = func(_ []unix.PollFd, ms int) (int, error) { polls = append(polls, ms); return 0, nil }
	a := scenarioApp(home)
	if err := a.ceilingIteration(ctx, context.Background(), slice, time.Second, nil); err != nil {
		t.Fatal(err)
	}
	if err := a.ceilingIteration(context.Background(), context.Background(), slice, time.Millisecond, nil); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(polls, []int{int(ceilingFarPause.Milliseconds())}) {
		t.Fatalf("ожидания %v мс, want одно на %s", polls, ceilingFarPause)
	}
	if dirReads != 2 || stateReads != 1 || eventOpens != 2 || eventReads != 2 {
		t.Fatalf("reads per iteration: directory=%d state=%d memory.events opens=%d reads=%d", dirReads, stateReads, eventOpens, eventReads)
	}
}

func TestCeilingPassFailureRecordedBeforeWait(t *testing.T) {
	home := t.TempDir()
	oldReadDir := ceilingReadDir
	ceilingReadDir = func(string) ([]os.DirEntry, error) { return nil, errors.New("read failed") }
	t.Cleanup(func() { ceilingReadDir = oldReadDir })
	a := scenarioApp(home)
	ctx, cancel := context.WithCancel(context.Background())
	timer := time.AfterFunc(100*time.Millisecond, cancel)
	t.Cleanup(func() { timer.Stop(); cancel() })
	if err := a.ceilingIteration(ctx, context.Background(), filepath.Join(home, "cg"), time.Minute, nil); err == nil {
		t.Fatal("expected pass error")
	}
	if err := a.act.Flush(time.Now(), activityKeep); err != nil {
		t.Fatal(err)
	}
	var failed bool
	if _, err := activity.NewStore(filepath.Join(home, "act")).Read(time.Time{}, func(r *activity.Record) {
		if r.Watcher == "ceiling" && r.Kind == activity.KindPassFailed {
			failed = true
		}
	}); err != nil {
		t.Fatal(err)
	}
	if !failed {
		t.Fatal("KindPassFailed missing after cancellation during the wait")
	}
}

func TestCeilingCanceledPassDoesNotLogFailure(t *testing.T) {
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, "act"), 0700); err != nil {
		t.Fatal(err)
	}
	oldReadDir := ceilingReadDir
	ctx, cancel := context.WithCancel(context.Background())
	readStarted := false
	ceilingReadDir = func(string) ([]os.DirEntry, error) {
		readStarted = true
		cancel()
		return nil, context.Canceled
	}
	t.Cleanup(func() { ceilingReadDir = oldReadDir; cancel() })
	a := scenarioApp(home)
	var logs bytes.Buffer
	a.log = slog.New(slog.NewTextHandler(&logs, nil))
	if err := a.ceilingIteration(ctx, ctx, filepath.Join(home, "cg"), 0, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("pass error = %v, want context.Canceled", err)
	}
	if !readStarted || !errors.Is(ctx.Err(), context.Canceled) {
		t.Fatalf("pass did not cancel while reading: read=%v ctx=%v", readStarted, ctx.Err())
	}
	if strings.Contains(logs.String(), "level=ERROR") {
		t.Fatalf("canceled ceiling pass logged an error: %s", logs.String())
	}
	if err := a.act.Flush(time.Now(), activityKeep); err != nil {
		t.Fatal(err)
	}
	var failed bool
	if _, err := activity.NewStore(filepath.Join(home, "act")).Read(time.Time{}, func(r *activity.Record) {
		if r.Watcher == "ceiling" && r.Kind == activity.KindPassFailed {
			failed = true
		}
	}); err != nil {
		t.Fatal(err)
	}
	if failed {
		t.Fatal("canceled ceiling pass recorded KindPassFailed")
	}
}

func TestCeilingOwnerUpdateDuringPass(t *testing.T) {
	t.Run("final save merges owner and observer", func(t *testing.T) {
		home := t.TempDir()
		slice, unit := filepath.Join(home, "cg"), "agent-owner-1.scope"
		reviewCeilingScope(t, slice, unit, "oom_kill 3\n")
		root := filepath.Join(slice, unit)
		if err := os.WriteFile(filepath.Join(root, "memory.max"), []byte("536870912\n"), 0600); err != nil {
			t.Fatal(err)
		}
		path := ceiling.StatePath(home, unit)
		if err := ceiling.Write(path, ceiling.State{Unit: unit, Base: 1 << 30, By: "cl", OOMSeen: true, OOM: 3}); err != nil {
			t.Fatal(err)
		}
		oldSet := ceilingSetProperty
		ceilingSetProperty = func(string, int64) error {
			_, err := ceiling.Update(path, func(state *ceiling.State) error {
				state.Base, state.By = 2<<30, "owner"
				return nil
			})
			return err
		}
		t.Cleanup(func() { ceilingSetProperty = oldSet })
		a := scenarioApp(home)
		if err := a.ceilingIteration(context.Background(), context.Background(), slice, 0, nil); err != nil {
			t.Fatal(err)
		}
		got, err := ceiling.Read(path)
		if err != nil {
			t.Fatal(err)
		}
		if got.Base != 2<<30 || got.By != "owner" || got.OOMNotified != 3 {
			t.Fatalf("state after pass: Base=%d By=%q OOMNotified=%d", got.Base, got.By, got.OOMNotified)
		}
	})

	t.Run("pending save returns fresh owner state", func(t *testing.T) {
		home := t.TempDir()
		slice, unit := filepath.Join(home, "cg"), "agent-owner-2.scope"
		reviewCeilingScope(t, slice, unit, "oom_kill 4\n")
		root := filepath.Join(slice, unit)
		if err := os.WriteFile(filepath.Join(root, "memory.max"), []byte("536870912\n"), 0600); err != nil {
			t.Fatal(err)
		}
		path := ceiling.StatePath(home, unit)
		if err := ceiling.Write(path, ceiling.State{Unit: unit, Base: 1 << 30, By: "cl", OOMSeen: true, OOM: 3, OOMNotified: 2}); err != nil {
			t.Fatal(err)
		}
		oldOpen := ceilingOpenEvents
		ceilingOpenEvents = func(file string) (*os.File, error) {
			_, err := ceiling.Update(path, func(state *ceiling.State) error {
				state.Base, state.By = 2<<30, "owner"
				return nil
			})
			if err != nil {
				return nil, err
			}
			return oldOpen(file)
		}
		t.Cleanup(func() { ceilingOpenEvents = oldOpen })
		var setMax int64
		oldSet := ceilingSetProperty
		ceilingSetProperty = func(_ string, n int64) error { setMax = n; return nil }
		t.Cleanup(func() { ceilingSetProperty = oldSet })
		a := scenarioApp(home)
		if err := a.ceilingIteration(context.Background(), context.Background(), slice, 0, nil); err != nil {
			t.Fatal(err)
		}
		if setMax != ceiling.Target(2<<30, 0) {
			t.Fatalf("set-property used stale Base: max=%d want=%d", setMax, ceiling.Target(2<<30, 0))
		}
	})

	t.Run("OOM count change is persisted", func(t *testing.T) {
		home := t.TempDir()
		slice, unit := filepath.Join(home, "cg"), "agent-owner-3.scope"
		reviewCeilingScope(t, slice, unit, "oom_kill 4\n")
		path := ceiling.StatePath(home, unit)
		if err := ceiling.Write(path, ceiling.State{Unit: unit, Base: 1 << 30, By: "cl", OOMSeen: true, OOM: 3, OOMNotified: 4}); err != nil {
			t.Fatal(err)
		}
		a := scenarioApp(home)
		if err := a.ceilingIteration(context.Background(), context.Background(), slice, 0, nil); err != nil {
			t.Fatal(err)
		}
		got, err := ceiling.Read(path)
		if err != nil {
			t.Fatal(err)
		}
		if got.OOM != 4 {
			t.Fatalf("OOM count = %d, want 4", got.OOM)
		}
	})
}

func BenchmarkCeilingIteration(b *testing.B) {
	for _, count := range []int{1, 8} {
		b.Run(strconv.Itoa(count)+"_scope", func(b *testing.B) {
			home := b.TempDir()
			slice := filepath.Join(home, "cg")
			for i := range count {
				unit := "agent-bench-" + strconv.Itoa(i+1) + ".scope"
				root := filepath.Join(slice, unit)
				if err := os.MkdirAll(root, 0700); err != nil {
					b.Fatal(err)
				}
				for name, value := range map[string]string{"memory.stat": "file 0\nshmem 0\n", "memory.current": "0\n", "memory.max": "1073741824\n", "memory.events": "oom_kill 0\n", "cgroup.procs": ""} {
					if err := os.WriteFile(filepath.Join(root, name), []byte(value), 0600); err != nil {
						b.Fatal(err)
					}
				}
				if err := ceiling.Write(ceiling.StatePath(home, unit), ceiling.State{Unit: unit, Base: 1 << 30, By: "cl", OOMSeen: true}); err != nil {
					b.Fatal(err)
				}
			}
			a := scenarioApp(home)
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				if err := a.ceilingIteration(context.Background(), context.Background(), slice, 0, nil); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
