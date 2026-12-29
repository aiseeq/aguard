package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/aiseeq/aguard/internal/config"
	"github.com/aiseeq/aguard/internal/forkguard"
	"github.com/aiseeq/aguard/internal/guide"
	"github.com/aiseeq/akit/v2/session"
)

func TestReadForkguardTreeNestedUnlimitedUnit(t *testing.T) {
	root := t.TempDir()
	writeCG := func(dir, current, max, events string) {
		t.Helper()
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
		for name, value := range map[string]string{"pids.current": current, "pids.max": max, "pids.events": events, "pids.peak": current} {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(value), 0644); err != nil {
				t.Fatal(err)
			}
		}
	}
	writeCG(root, "50", "max", "max 3\n")
	nested := filepath.Join(root, "agents-graft.slice")
	writeCG(nested, "30", "max", "max 0\n")
	unit := filepath.Join(nested, "graft-heavy-1.scope")
	writeCG(unit, "12", "max", "max 3\n")
	service := filepath.Join(root, "worker-job-7.service")
	writeCG(service, "8", "4096", "max 1\n")
	writeCG(filepath.Join(service, "nested.scope"), "1", "10", "max 0\n")
	if err := os.WriteFile(filepath.Join(root, "not-a-unit.service"), nil, 0644); err != nil {
		t.Fatal(err)
	}
	s, err := ReadForkguardTree(root, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if s.SliceCurrent != 50 || s.SliceMax != 0 || s.SliceEventsMax != 3 || s.SlicePidsPeak != 50 || len(s.Units) != 2 {
		t.Fatalf("sample: %+v", s)
	}
	seen := map[string]bool{}
	for _, u := range s.Units {
		seen[u.Name] = true
		if u.Inode == 0 {
			t.Errorf("unit inode missing: %+v", u)
		}
		if u.Name == "graft-heavy-1.scope" && (u.Max != 0 || u.EventsMax != 3) {
			t.Fatalf("unlimited unit: %+v", u)
		}
	}
	if !seen["worker-job-7.service"] || !seen["graft-heavy-1.scope"] {
		t.Fatalf("nested traversal missed units: %+v", seen)
	}
}

func TestForkguardGraftHeavyDeliveryAndStopAgree(t *testing.T) {
	for name, want := range map[string]bool{"graft-heavy-42.scope": true, "graft-heavy-x.scope": false, "graft-heavy-0.scope": false} {
		if delivery, stop := isForkguardGraftHeavyScope(name), forkguard.Would(name) != ""; delivery != want || stop != want {
			t.Errorf("%s: доставка %v, остановка %v, нужно %v", name, delivery, stop, want)
		}
	}
}

func TestForkguardAttemptRunsExactWorkerCommandAndRetriesOnce(t *testing.T) {
	var calls [][]string
	a := &app{log: slog.New(slog.NewTextHandler(io.Discard, nil)), workerJobsDir: t.TempDir()}
	a.forkguardExec = func(_ context.Context, name string, args ...string) error {
		calls = append(calls, append([]string{name}, args...))
		if len(calls) == 1 {
			return os.ErrPermission
		}
		return nil
	}
	d := forkguard.Decision{Unit: forkguard.Unit{Name: "worker-round-abc-2.service", Current: 4096}, Reason: "pids.events max increased", Would: "worker stop abc --other-master"}
	attempts, active := map[string]int{}, map[string]bool{"unit": true}
	a.forkguardAttempt(context.Background(), d, "unit", attempts, active, map[string]bool{}, &sync.Mutex{})
	if len(calls) != 2 || strings.Join(calls[0], " ") != "worker stop abc --other-master" || strings.Join(calls[1], " ") != "worker stop abc --other-master" {
		t.Fatalf("commands=%v", calls)
	}
	if attempts["unit"] != 2 || active["unit"] {
		t.Fatalf("attempt state attempts=%v active=%v", attempts, active)
	}
}

func TestForkguardAttemptDoesNotCallThirdTimeAfterTwoFailures(t *testing.T) {
	calls := 0
	a := &app{log: slog.New(slog.NewTextHandler(io.Discard, nil)), forkguardExec: func(context.Context, string, ...string) error {
		calls++
		return errors.New("injected failure")
	}}
	d := forkguard.Decision{Unit: forkguard.Unit{Name: "worker-job-42.service"}, Would: "worker stop 42 --other-master"}
	a.forkguardAttempt(context.Background(), d, "unit", map[string]int{}, map[string]bool{"unit": true}, map[string]bool{}, &sync.Mutex{})
	if calls != 2 {
		t.Fatalf("command calls=%d, want exactly two", calls)
	}
}

func TestForkguardCommandScopeOnlyNotifiesInActAndNeverRunsSystemctl(t *testing.T) {
	jobs := t.TempDir()
	if err := os.MkdirAll(filepath.Join(jobs, "42"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(jobs, "42", "job.json"), []byte(`{"id":"42","master":"master"}`), 0644); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		mode, reason, unit string
		wantTo             string
	}{
		{mode: "act", reason: "hard threshold", unit: "worker-42-command.scope", wantTo: "master"},
		{mode: "act", reason: "pids.events max increased", unit: "worker-42-command.scope", wantTo: "master"},
		{mode: "act", reason: "hard threshold", unit: "worker-43-command.scope", wantTo: "configured-lead"},
		{mode: "act", reason: "rapid growth", unit: "worker-42-command.scope"},
		{mode: "log", reason: "hard threshold", unit: "worker-42-command.scope"},
		{mode: "log", reason: "pids.events max increased", unit: "worker-42-command.scope"},
	} {
		t.Run(tc.mode+"/"+tc.reason, func(t *testing.T) {
			sends := 0
			a := &app{
				log:           slog.New(slog.NewTextHandler(io.Discard, nil)),
				workerJobsDir: jobs,
				forkguardExec: func(_ context.Context, name string, args ...string) error {
					t.Errorf("unexpected command: %s %v", name, args)
					return nil
				},
				forkguardAlive: func() (map[string]session.Info, error) {
					return map[string]session.Info{"master": {Name: "master"}, "configured-lead": {Name: "configured-lead"}}, nil
				},
				forkguardSend: func(_ map[string]session.Info, to string, _ bool, _ guide.Kind, _ string) error {
					sends++
					if to != tc.wantTo {
						t.Errorf("recipient=%q want %q", to, tc.wantTo)
					}
					return nil
				},
			}
			cfg := config.ForkguardConfig{Mode: tc.mode, Lead: "configured-lead"}
			d := forkguard.Decision{Unit: forkguard.Unit{Name: tc.unit, Current: 3500, Max: 4096}, Reason: tc.reason}
			a.forkguardHandleDecision(context.Background(), &cfg, &d, map[string]int{}, map[string]bool{}, map[string]bool{}, &sync.Mutex{})
			a.forkguardWaitLetters()
			wantSends := 0
			if tc.wantTo != "" {
				wantSends = 1
			}
			if sends != wantSends {
				t.Fatalf("letters=%d want %d", sends, wantSends)
			}
		})
	}
}

func TestForkguardLettersUseWorkerMasterAndAgentSession(t *testing.T) {
	jobs := t.TempDir()
	if err := os.MkdirAll(filepath.Join(jobs, "42"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(jobs, "42", "job.json"), []byte(`{"id":"42","master":"master"}`), 0644); err != nil {
		t.Fatal(err)
	}
	a := &app{log: slog.New(slog.NewTextHandler(io.Discard, nil)), workerJobsDir: jobs}
	a.forkguardAlive = func() (map[string]session.Info, error) {
		return map[string]session.Info{"master": {Name: "master"}, "demo": {Name: "demo"}}, nil
	}
	type letter struct {
		to   string
		kind string
		msg  string
	}
	var sent []letter
	a.forkguardSend = func(_ map[string]session.Info, to string, _ bool, kind guide.Kind, msg string) error {
		sent = append(sent, letter{to: to, kind: string(kind), msg: msg})
		return nil
	}
	d := forkguard.Decision{Unit: forkguard.Unit{Name: "worker-job-42.service", Current: 4096, Max: 4096}, Reason: "pids.events max increased", Growth: 1429, Stopping: true}
	a.forkguardLetter(d, "действие выполнено: worker stop 42 --other-master", "")
	d.Unit.Name, d.Stopping = "agent-demo-123.scope", false
	a.forkguardLetter(d, "в сессии лавина процессов, снимать её — решение сессии; диагностика: systemd-cgls agent-demo-123.scope", "")
	d.Unit.Name = "graft-heavy-test.scope"
	a.forkguardLetter(d, "действие выполнено: systemctl --user stop graft-heavy-test.scope", "")
	if len(sent) != 2 || sent[0].to != "master" || sent[1].to != "demo" || sent[0].kind != "forkguard.stopped" || sent[1].kind != "forkguard.warned" {
		t.Fatalf("letters=%+v", sent)
	}
	for _, want := range []string{"worker-job-42.service", "pids.events max increased", "current=4096", "max=4096", "рост=1429", "worker stop 42", "Перезапуск:"} {
		if !strings.Contains(sent[0].msg, want) {
			t.Errorf("worker message missing %q: %s", want, sent[0].msg)
		}
	}
	if !strings.Contains(sent[1].msg, "agent-demo-123.scope") || !strings.Contains(sent[1].msg, "снимать её — решение сессии") || !strings.Contains(sent[1].msg, "systemd-cgls agent-demo-123.scope") {
		t.Errorf("agent message=%s", sent[1].msg)
	}
}

func TestMissingSliceIsAZeroSample(t *testing.T) {
	s, err := ReadForkguardTree(filepath.Join(t.TempDir(), "agents.slice"), time.Now())
	if err != nil || !s.SliceMissing || len(s.Units) != 0 {
		t.Fatalf("missing slice sample=%+v err=%v", s, err)
	}
}

func TestUnitReadErrorIsSkippedAndInodeIsCaptured(t *testing.T) {
	root := t.TempDir()
	writeCG := func(dir string) {
		t.Helper()
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
		for name, value := range map[string]string{"pids.current": "10", "pids.max": "100", "pids.events": "max 1\n", "pids.peak": "10"} {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(value), 0644); err != nil {
				t.Fatal(err)
			}
		}
	}
	writeCG(root)
	unit := filepath.Join(root, "worker-job-1.service")
	writeCG(unit)
	if err := os.Remove(filepath.Join(unit, "pids.events")); err != nil {
		t.Fatal(err)
	}
	s, err := ReadForkguardTree(root, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if len(s.Units) != 0 || len(s.Skipped) != 1 || s.Skipped[0].Inode == 0 {
		t.Fatalf("transient read not skipped with identity: %+v", s)
	}
}

func TestForkguardInstallWarningReportsSSHCode(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", ".graft.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(b)
	for _, part := range []string{"aguard-forkguard на PC не обновлён (ssh: код $rc)", "else rc=$?;"} {
		if !strings.Contains(text, part) {
			t.Fatalf("install warning missing %q", part)
		}
	}
}

func makeFakeForkguardTree(t *testing.T, parents map[int]int, pids []int) (string, string) {
	t.Helper()
	procRoot, cgroup := t.TempDir(), t.TempDir()
	var listed strings.Builder
	for i, pid := range pids {
		if i > 0 {
			listed.WriteByte('\n')
		}
		listed.WriteString(strconv.Itoa(pid))
		dir := filepath.Join(procRoot, strconv.Itoa(pid))
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
		name := "fork"
		if pid == pids[0] {
			name = "main"
		}
		if err := os.WriteFile(filepath.Join(dir, "stat"), []byte(fakeForkStat(pid, name, parents[pid], uint64(i+1))), 0644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(cgroup, "cgroup.procs"), []byte(listed.String()), 0644); err != nil {
		t.Fatal(err)
	}
	return procRoot, cgroup
}

func TestParseForkProcAndSelectCommandTree(t *testing.T) {
	procRoot := t.TempDir()
	cgroup := t.TempDir()
	pids := []int{10, 11, 12, 13, 14, 15}
	parents := map[int]int{10: 1, 11: 10, 12: 11, 13: 10, 14: 13, 15: 12}
	starts := map[int]uint64{10: 5, 11: 10, 12: 11, 13: 12, 14: 13, 15: 14}
	names := map[int]string{10: "claude (main)", 11: "largest", 12: "child", 13: "other", 14: "leaf", 15: "grandchild"}
	for _, pid := range pids {
		dir := filepath.Join(procRoot, strconv.Itoa(pid))
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "stat"), []byte(fakeForkStat(pid, names[pid], parents[pid], starts[pid])), 0644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(cgroup, "cgroup.procs"), []byte("10\n11\n12\n13\n14\n15\n"), 0644); err != nil {
		t.Fatal(err)
	}
	pid, name, count, err := selectForkguardTreeSummary(cgroup, procRoot)
	if err != nil || pid != 11 || name != "largest" || count != 3 {
		t.Fatalf("tree root pid=%d name=%q tasks=%d err=%v", pid, name, count, err)
	}
	parsed, parseErr := parseForkProc(fakeForkStat(99, "has ) paren", 1, 33))
	if parseErr != nil || parsed.ppid != 1 || parsed.startTime != 33 || parsed.name != "has ) paren" {
		t.Fatalf("parsed=%+v err=%v", parsed, parseErr)
	}
	for name, raw := range map[string]string{"обрывок": "broken", "без потоков": fakeForkStatWithThreads(99, "x", 1, 33, 0)} {
		if _, parseErr := parseForkProc(raw); parseErr == nil {
			t.Errorf("%s: malformed stat must return an explicit error", name)
		}
	}
}

func TestSelectForkguardLargestTreeIsIndependentOfMapOrder(t *testing.T) {
	for i := range 1000 {
		procs := make(map[int]forkProc)
		order := []int{30, 10, 11, 1, 20}
		if i%2 == 1 {
			order = []int{20, 1, 11, 10, 30}
		}
		values := map[int]forkProc{
			1:  {ppid: 0, name: "main", startTime: 1, threads: 1},
			10: {ppid: 1, name: "candidate-10", startTime: 10, threads: 1},
			11: {ppid: 10, name: "child-10", startTime: 11, threads: 1},
			20: {ppid: 1, name: "candidate-20", startTime: 20, threads: 1},
			30: {ppid: 20, name: "child", startTime: 30, threads: 1},
		}
		for _, pid := range order {
			procs[pid] = values[pid]
		}
		root, name, count, err := selectForkguardRoot(procs, map[int]bool{1: true, 10: true, 11: true, 20: true, 30: true}, 0)
		if err != nil || root != 10 || name != "candidate-10" || count != 2 {
			t.Fatalf("iteration %d: root=%d name=%q count=%d err=%v", i, root, name, count, err)
		}
	}
}

func fakeForkStat(pid int, name string, ppid int, start uint64) string {
	return fakeForkStatWithThreads(pid, name, ppid, start, 1)
}

func fakeForkStatWithThreads(pid int, name string, ppid int, start uint64, threads int) string {
	fields := []string{"S", strconv.Itoa(ppid)}
	for len(fields) < 19 {
		fields = append(fields, "0")
	}
	fields[17] = strconv.Itoa(threads)
	fields = append(fields, strconv.FormatUint(start, 10))
	return strconv.Itoa(pid) + " (" + name + ") " + strings.Join(fields, " ")
}

type lockedForkguardBuffer struct {
	mu sync.Mutex
	bytes.Buffer
}

func (b *lockedForkguardBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.Buffer.Write(p)
}

func (b *lockedForkguardBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.Buffer.String()
}

// Ядро без pids.peak: замер идёт, пик 0.
func TestSliceWithoutPidsPeak(t *testing.T) {
	root := filepath.Join(t.TempDir(), "agents.slice")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, value := range map[string]string{"pids.current": "12", "pids.max": "max", "pids.events": "max 0\n"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(value), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	s, err := ReadForkguardTree(root, time.Now())
	if err != nil || s.SliceCurrent != 12 || s.SlicePidsPeak != 0 {
		t.Fatalf("без pids.peak: %+v %v", s, err)
	}
}

func TestForkguardRunUsesOnlyActionReasonsAndTickNeverActs(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mode   string
		values []int64
		maxes  []int64
		want   int
	}{
		{name: "act hard", mode: "act", values: []int64{100, 3500}, maxes: []int64{0, 0}, want: 1},
		{name: "act events", mode: "act", values: []int64{100, 200}, maxes: []int64{0, 1}, want: 1},
		{name: "act rapid only", mode: "act", values: []int64{100, 1200, 2300}, maxes: []int64{0, 0, 0}, want: 0},
		{name: "rapid then hard", mode: "act", values: []int64{100, 1200, 2300, 3500}, maxes: []int64{0, 0, 0, 0}, want: 1},
		{name: "log hard", mode: "log", values: []int64{100, 3500}, maxes: []int64{0, 1}, want: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls [][]string
			var callsMu sync.Mutex
			a, cfg, runCtx, cancel := forkguardRunFixture(t, tc.mode, "worker-job-42.service", tc.values, tc.maxes, func(_ context.Context, name string, args ...string) error {
				callsMu.Lock()
				defer callsMu.Unlock()
				calls = append(calls, append([]string{name}, args...))
				return nil
			})
			defer cancel()
			if err := a.forkguardRun(runCtx, &cfg); err != nil {
				t.Fatal(err)
			}
			if tc.want == 0 {
				waitForkguardNoCalls(t, &calls, &callsMu)
			}
			waitForkguardCalls(t, &calls, &callsMu, tc.want)
			callsMu.Lock()
			defer callsMu.Unlock()
			if len(calls) != tc.want {
				t.Fatalf("actions=%v, want %d", calls, tc.want)
			}
			if tc.want > 0 && strings.Join(calls[0], " ") != "worker stop 42 --other-master" {
				t.Fatalf("command=%v", calls[0])
			}
		})
	}
}

func TestForkguardRunWorkerRoundAvalancheStopsOnMaxEvent(t *testing.T) {
	var calls [][]string
	var callsMu sync.Mutex
	a, cfg, runCtx, cancel := forkguardRunFixture(t, "act", "worker-round-991-2.service", []int64{100, 2243, 4096}, []int64{0, 0, 1}, func(_ context.Context, name string, args ...string) error {
		callsMu.Lock()
		defer callsMu.Unlock()
		calls = append(calls, append([]string{name}, args...))
		return nil
	})
	defer cancel()
	if err := a.forkguardRun(runCtx, &cfg); err != nil {
		t.Fatal(err)
	}
	waitForkguardCalls(t, &calls, &callsMu, 1)
	callsMu.Lock()
	defer callsMu.Unlock()
	if len(calls) != 1 || strings.Join(calls[0], " ") != "worker stop 991 --other-master" {
		t.Fatalf("actions=%v", calls)
	}
}

func TestForkguardRunDisappearanceDuringActionSendsOneLetter(t *testing.T) {
	unit := "worker-job-42.service"
	started := make(chan struct{})
	release := make(chan struct{})
	var startedOnce sync.Once
	var callsMu sync.Mutex
	calls := 0
	letterSent := make(chan struct{})
	var letterSentOnce sync.Once
	a, cfg, runCtx, cancel := forkguardRunFixture(t, "act", unit, []int64{100, 4096}, []int64{0, 1}, func(ctx context.Context, name string, args ...string) error {
		startedOnce.Do(func() { close(started) })
		<-release
		return nil
	})
	defer cancel()
	jobs := t.TempDir()
	if err := os.MkdirAll(filepath.Join(jobs, "42"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(jobs, "42", "job.json"), []byte(`{"id":"42","master":"master"}`), 0644); err != nil {
		t.Fatal(err)
	}
	a.workerJobsDir = jobs
	a.forkguardAlive = func() (map[string]session.Info, error) {
		return map[string]session.Info{"master": {Name: "master"}}, nil
	}
	a.forkguardSend = func(_ map[string]session.Info, to string, _ bool, kind guide.Kind, _ string) error {
		if to != "master" || kind != "forkguard.stopped" {
			t.Errorf("letter recipient=%q kind=%q", to, kind)
		}
		callsMu.Lock()
		calls++
		callsMu.Unlock()
		letterSentOnce.Do(func() { close(letterSent) })
		return nil
	}
	unitDir := filepath.Join(a.cgroupDir, "user.slice", "user-1000.slice", "user@1000.service", "agents.slice", unit)
	sampleN := 0
	a.forkguardSampled = func(forkguard.Sample) {
		sampleN++
		if sampleN == 1 {
			writeForkguardRunUnit(t, unitDir, 4096, 1)
		}
		if sampleN == 3 {
			if err := os.RemoveAll(unitDir); err != nil {
				t.Errorf("remove unit: %v", err)
			}
		}
		if sampleN == 4 {
			cancel()
			close(release)
		}
	}
	if err := a.forkguardRun(runCtx, &cfg); err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("worker action did not start")
	}
	select {
	case <-letterSent:
	case <-time.After(time.Second):
		t.Fatal("letter was not sent after action completion")
	}
	callsMu.Lock()
	defer callsMu.Unlock()
	if calls != 1 {
		t.Fatalf("letters=%d, want one after action completion", calls)
	}
}

func TestForkguardAttemptClearsStateWhenUnitDisappearsDuringAction(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	a := &app{log: slog.New(slog.NewTextHandler(io.Discard, nil)), forkguardExec: func(context.Context, string, ...string) error {
		once.Do(func() { close(started) })
		<-release
		return nil
	}}
	key := "worker-job-42.service/7"
	attempts := map[string]int{}
	active := map[string]bool{key: true}
	disappeared := map[string]bool{}
	mu := &sync.Mutex{}
	d := forkguard.Decision{Unit: forkguard.Unit{Name: "worker-job-42.service", Inode: 7}, Reason: "hard threshold", Would: "worker stop 42 --other-master"}
	done := make(chan struct{})
	go func() {
		defer close(done)
		a.forkguardAttempt(context.Background(), d, key, attempts, active, disappeared, mu)
	}()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("action did not start")
	}
	mu.Lock()
	disappeared[key] = true
	mu.Unlock()
	close(release)
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("action did not finish")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(attempts) != 0 || len(active) != 0 || len(disappeared) != 0 {
		t.Fatalf("state after action: attempts=%v active=%v disappeared=%v", attempts, active, disappeared)
	}
}

func TestForkguardRunDisappearedWorkerNotifiesOnlyInAct(t *testing.T) {
	for _, mode := range []string{"act", "log"} {
		t.Run(mode, func(t *testing.T) {
			unit := "worker-job-42.service"
			a, cfg, runCtx, cancel := forkguardRunFixture(t, mode, unit, []int64{100, 200}, []int64{0, 1}, nil)
			defer cancel()
			jobs := t.TempDir()
			if err := os.MkdirAll(filepath.Join(jobs, "42"), 0755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(jobs, "42", "job.json"), []byte(`{"id":"42","master":"master"}`), 0644); err != nil {
				t.Fatal(err)
			}
			a.workerJobsDir = jobs
			a.forkguardAlive = func() (map[string]session.Info, error) {
				return map[string]session.Info{"master": {Name: "master"}}, nil
			}
			letters := 0
			a.forkguardSend = func(_ map[string]session.Info, to string, _ bool, kind guide.Kind, _ string) error {
				if to != "master" || kind != "forkguard.warned" {
					t.Errorf("letter recipient=%q kind=%q", to, kind)
				}
				letters++
				return nil
			}
			unitDir := filepath.Join(a.cgroupDir, "user.slice", "user-1000.slice", "user@1000.service", "agents.slice", unit)
			sampleN := 0
			a.forkguardSampled = func(forkguard.Sample) {
				sampleN++
				if sampleN == 1 {
					writeForkguardRunUnit(t, unitDir, 200, 1)
				}
				if sampleN == 2 {
					if err := os.RemoveAll(unitDir); err != nil {
						t.Errorf("remove unit: %v", err)
					}
				}
				if sampleN == 3 {
					cancel()
				}
			}
			if err := a.forkguardRun(runCtx, &cfg); err != nil {
				t.Fatal(err)
			}
			want := 0
			if mode == "act" {
				want = 1
			}
			if letters != want {
				t.Fatalf("letters=%d, want %d", letters, want)
			}
		})
	}
}

func TestForkguardAgentDisappearanceBeforeActionDoesNotNotify(t *testing.T) {
	var sends int
	a := &app{
		log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		forkguardAlive: func() (map[string]session.Info, error) {
			return map[string]session.Info{"demo": {Name: "demo"}}, nil
		},
		forkguardSend: func(map[string]session.Info, string, bool, guide.Kind, string) error {
			sends++
			return nil
		},
	}
	cfg := config.ForkguardConfig{Mode: "act"}
	d := forkguard.Decision{Unit: forkguard.Unit{Name: "agent-demo-123.scope"}, Reason: "pids.events max increased"}
	a.forkguardHandleDisappearance(&cfg, &d, map[string]int{}, map[string]bool{}, map[string]bool{}, &sync.Mutex{})
	if sends != 0 {
		t.Fatalf("agent disappearance letters=%d, want 0", sends)
	}
}

func writeForkguardRunUnit(t *testing.T, dir string, current, events int64) {
	t.Helper()
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	for name, value := range map[string]string{"pids.current": strconv.FormatInt(current, 10), "pids.max": "4096", "pids.events": "max " + strconv.FormatInt(events, 10) + "\n", "pids.peak": strconv.FormatInt(current, 10)} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(value), 0644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestForkguardRunAgentScopeOnlyWarnsForAllReasons(t *testing.T) {
	for _, tc := range []struct {
		name, mode string
		values     []int64
		maxes      []int64
		letters    int
	}{
		{name: "hard", mode: "act", values: []int64{3600}, maxes: []int64{0}, letters: 1},
		{name: "events max", mode: "act", values: []int64{100, 200}, maxes: []int64{0, 1}, letters: 1},
		{name: "hard log", mode: "log", values: []int64{3600}, maxes: []int64{0}},
		{name: "events max log", mode: "log", values: []int64{100, 200}, maxes: []int64{0, 1}},
		{name: "rapid growth", mode: "act", values: []int64{100, 1200, 2300}, maxes: []int64{0, 0, 0}},
		{name: "rapid growth log", mode: "log", values: []int64{100, 1200, 2300}, maxes: []int64{0, 0, 0}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			unit := "agent-demo-123.scope"
			var callsMu sync.Mutex
			var commands [][]string
			a, cfg, runCtx, cancel := forkguardRunFixture(t, tc.mode, unit, tc.values, tc.maxes, func(_ context.Context, name string, args ...string) error {
				callsMu.Lock()
				defer callsMu.Unlock()
				commands = append(commands, append([]string{name}, args...))
				return nil
			})
			defer cancel()
			unitDir := filepath.Join(a.cgroupDir, "user.slice", "user-1000.slice", "user@1000.service", "agents.slice", unit)
			fakeProc, fakeCG := makeFakeForkguardTree(t, map[int]int{101: 1, 201: 101, 202: 201, 203: 201}, []int{101, 201, 202, 203})
			procs, err := os.ReadFile(filepath.Join(fakeCG, "cgroup.procs"))
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(unitDir, "cgroup.procs"), procs, 0644); err != nil {
				t.Fatal(err)
			}
			a.forkguardProcRoot = fakeProc
			var logs lockedForkguardBuffer
			a.log = slog.New(slog.NewTextHandler(&logs, nil))
			a.forkguardAlive = func() (map[string]session.Info, error) { return map[string]session.Info{"demo": {Name: "demo"}}, nil }
			var lettersMu sync.Mutex
			letters := 0
			a.forkguardSend = func(_ map[string]session.Info, to string, _ bool, kind guide.Kind, msg string) error {
				lettersMu.Lock()
				defer lettersMu.Unlock()
				letters++
				if to != "demo" || kind != "forkguard.warned" || !strings.Contains(msg, "снимать её — решение сессии") || !strings.Contains(msg, "systemd-cgls "+unit) {
					t.Errorf("letter to=%q kind=%q msg=%q", to, kind, msg)
				}
				return nil
			}
			if err := a.forkguardRun(runCtx, &cfg); err != nil {
				t.Fatal(err)
			}
			waitForkguardNoCalls(t, &commands, &callsMu)
			callsMu.Lock()
			gotCommands := len(commands)
			callsMu.Unlock()
			lettersMu.Lock()
			gotLetters := letters
			lettersMu.Unlock()
			if gotCommands != 0 || gotLetters != tc.letters {
				t.Fatalf("commands=%d letters=%d, want 0 and %d", gotCommands, gotLetters, tc.letters)
			}
			if tc.name != "rapid growth" && tc.name != "rapid growth log" && !strings.Contains(logs.String(), "tree_pid=201") {
				t.Fatalf("selected tree missing from log: %s", logs.String())
			}
		})
	}
}

func TestForkguardCommandScopeDisappearanceDoesNotRepeatLetter(t *testing.T) {
	a := &app{
		log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		forkguardAlive: func() (map[string]session.Info, error) {
			return map[string]session.Info{"configured-lead": {Name: "configured-lead"}}, nil
		},
	}
	sends := 0
	a.forkguardSend = func(_ map[string]session.Info, to string, _ bool, _ guide.Kind, _ string) error {
		sends++
		if to != "configured-lead" {
			t.Errorf("recipient=%q", to)
		}
		return nil
	}
	cfg := config.ForkguardConfig{Mode: "act", Lead: "configured-lead"}
	d := forkguard.Decision{Unit: forkguard.Unit{Name: "worker-42-command.scope", Inode: 9, Current: 3500}, Reason: "hard threshold"}
	key := "worker-42-command.scope/9"
	attempts, active, disappeared := map[string]int{}, map[string]bool{}, map[string]bool{}
	mu := &sync.Mutex{}
	a.forkguardHandleDecision(context.Background(), &cfg, &d, attempts, active, disappeared, mu)
	a.forkguardHandleDisappearance(&cfg, &d, attempts, active, disappeared, mu)
	a.forkguardWaitLetters()
	if sends != 1 {
		t.Fatalf("letters=%d, want one", sends)
	}
	if _, ok := disappeared[key]; ok {
		t.Fatalf("disappearance marker was not cleared: %v", disappeared)
	}
}

func TestForkguardAgentScopeNeedsPID(t *testing.T) {
	for name, want := range map[string]bool{"agent-lead-41.scope": true, "agent-lead.scope": false, "agent-abc-x1.scope": false} {
		if got := isForkguardAgentScope(name); got != want {
			t.Errorf("%s: %v, want %v", name, got, want)
		}
	}
}

func TestForkguardRunMalformedWorkerRoundDoesNotAct(t *testing.T) {
	if got := forkguard.Would("worker-round-job.service"); got != "" {
		t.Fatalf("Would malformed round=%q", got)
	}
}

func TestForkguardMissingDisappearanceClearsAttemptState(t *testing.T) {
	a := &app{log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	cfg := config.ForkguardConfig{Mode: "act"}
	d := forkguard.Decision{Unit: forkguard.Unit{Name: "worker-job-42.service", Inode: 7}}
	key := "worker-job-42.service/7"
	attempts, active, disappeared := map[string]int{key: 2}, map[string]bool{}, map[string]bool{}
	a.forkguardHandleDisappearance(&cfg, &d, attempts, active, disappeared, &sync.Mutex{})
	if _, ok := attempts[key]; ok || active[key] || disappeared[key] {
		t.Fatalf("stale attempt state: attempts=%v active=%v disappeared=%v", attempts, active, disappeared)
	}
}

func TestForkguardSecondFailureNotifiesOwner(t *testing.T) {
	jobs := t.TempDir()
	if err := os.MkdirAll(filepath.Join(jobs, "42"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(jobs, "42", "job.json"), []byte(`{"id":"42","master":"master"}`), 0644); err != nil {
		t.Fatal(err)
	}
	var message string
	a := &app{log: slog.New(slog.NewTextHandler(io.Discard, nil)), workerJobsDir: jobs,
		forkguardExec: func(context.Context, string, ...string) error { return errors.New("injected failure") },
		forkguardAlive: func() (map[string]session.Info, error) {
			return map[string]session.Info{"master": {Name: "master"}}, nil
		},
		forkguardSend: func(_ map[string]session.Info, to string, _ bool, _ guide.Kind, msg string) error {
			if to != "master" {
				t.Errorf("recipient=%q", to)
			}
			message = msg
			return nil
		}}
	d := forkguard.Decision{Unit: forkguard.Unit{Name: "worker-job-42.service", Current: 4096}, Would: "worker stop 42 --other-master", Reason: "hard threshold"}
	attempts, active := map[string]int{}, map[string]bool{"unit": true}
	a.forkguardAttempt(context.Background(), d, "unit", attempts, active, map[string]bool{}, &sync.Mutex{})
	a.forkguardWaitLetters()
	if !strings.Contains(message, "действие не выполнено после двух попыток") || !strings.Contains(message, "injected failure") {
		t.Fatalf("second failure letter=%q", message)
	}
}

func TestForkguardStoppingLineAndUTF8StderrLimit(t *testing.T) {
	d := forkguard.Decision{Unit: forkguard.Unit{Name: "worker-job-42.service"}, Would: "worker stop 42 --other-master"}
	if got := d.LogLine(); !strings.Contains(got, "would stop") || strings.Contains(got, "stopping") {
		t.Fatalf("log decision line=%q", got)
	}
	d.Stopping = true
	if got := d.LogLine(); !strings.Contains(got, "stopping") || !strings.Contains(got, "action=worker stop 42 --other-master") {
		t.Fatalf("act decision line=%q", got)
	}
	got := truncateForkguardStderr(strings.Repeat("я", 200))
	if len(got) > 300 || !utf8.ValidString(got) {
		t.Fatalf("stderr truncation is not UTF-8-safe: bytes=%d text=%q", len(got), got)
	}
}

func TestForkguardHandlerLogsStoppingOnlyInAct(t *testing.T) {
	for _, mode := range []string{"log", "act"} {
		t.Run(mode, func(t *testing.T) {
			var logs lockedForkguardBuffer
			started, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
			a := &app{log: slog.New(slog.NewTextHandler(&logs, nil)), workerJobsDir: t.TempDir()}
			a.forkguardExec = func(context.Context, string, ...string) error {
				close(started)
				<-release
				return nil
			}
			if mode == "act" {
				if err := os.MkdirAll(filepath.Join(a.workerJobsDir, "42"), 0755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(a.workerJobsDir, "42", "job.json"), []byte(`{"id":"42","master":"master"}`), 0644); err != nil {
					t.Fatal(err)
				}
			}
			a.forkguardAlive = func() (map[string]session.Info, error) {
				return map[string]session.Info{"master": {Name: "master"}}, nil
			}
			a.forkguardSend = func(map[string]session.Info, string, bool, guide.Kind, string) error { close(done); return nil }
			cfg := config.ForkguardConfig{Mode: mode}
			d := forkguard.Decision{Unit: forkguard.Unit{Name: "worker-job-42.service", Path: t.TempDir(), Current: 3500}, Reason: "hard threshold"}
			a.forkguardHandleDecision(context.Background(), &cfg, &d, map[string]int{}, map[string]bool{}, map[string]bool{}, &sync.Mutex{})
			if mode == "act" {
				<-started
			}
			line := logs.String()
			if mode == "act" && !strings.Contains(line, "forkguard stopping") || mode == "log" && (!strings.Contains(line, "forkguard would stop") || strings.Contains(line, "stopping")) {
				t.Fatalf("mode=%s log=%q", mode, line)
			}
			if mode == "act" {
				close(release)
				<-done
			}
		})
	}
}

func TestForkguardCommandWaitDelayClosesInheritedStderr(t *testing.T) {
	oldKillWait := queueExternalKillWait
	queueExternalKillWait = 100 * time.Millisecond
	t.Cleanup(func() { queueExternalKillWait = oldKillWait })
	bin := t.TempDir()
	worker := filepath.Join(bin, "worker")
	if err := os.WriteFile(worker, []byte("#!/bin/sh\n(sleep 3) &\nprintf 'failure\\n' >&2\nexit 1\n"), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	a := &app{}
	started := time.Now()
	err := a.forkguardRunCommand(context.Background(), "worker-job-42.service")
	if err == nil || time.Since(started) > time.Second {
		t.Fatalf("command err=%v elapsed=%s", err, time.Since(started))
	}
}

func TestForkguardWaitDelayWithSuccessfulExitDoesNotRetry(t *testing.T) {
	oldKillWait := queueExternalKillWait
	queueExternalKillWait = 100 * time.Millisecond
	t.Cleanup(func() { queueExternalKillWait = oldKillWait })
	bin := t.TempDir()
	worker := filepath.Join(bin, "worker")
	countFile := filepath.Join(bin, "calls")
	script := "#!/bin/sh\nprintf x >> '" + countFile + "'\n(sleep 3) &\nexit 0\n"
	if err := os.WriteFile(worker, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	a := &app{log: slog.New(slog.NewTextHandler(io.Discard, nil)), workerJobsDir: t.TempDir()}
	d := forkguard.Decision{Unit: forkguard.Unit{Name: "worker-job-42.service"}, Would: "worker stop 42 --other-master"}
	started := time.Now()
	a.forkguardAttempt(context.Background(), d, "unit", map[string]int{}, map[string]bool{}, map[string]bool{}, &sync.Mutex{})
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("forkguard command waited for inherited stderr: %s", elapsed)
	}
	got, err := os.ReadFile(countFile)
	if err != nil || string(got) != "x" {
		t.Fatalf("worker invocations=%q err=%v, want one invocation", got, err)
	}
}

func TestForkguardTickPrintsWithoutActing(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "user.slice", "user-1000.slice", "user@1000.service", "agents.slice")
	writeCG := func(dir, current, events string) {
		t.Helper()
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
		for n, v := range map[string]string{"pids.current": current, "pids.max": "4096", "pids.events": events, "pids.peak": current} {
			if err := os.WriteFile(filepath.Join(dir, n), []byte(v), 0644); err != nil {
				t.Fatal(err)
			}
		}
	}
	writeCG(root, "4000", "max 1\n")
	writeCG(filepath.Join(root, "worker-job-42.service"), "4000", "max 1\n")
	cfgPath := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(cfgPath, []byte("[forkguard]\nmode = \"act\"\ninterval = \"1s\"\nwindow = \"10s\"\nhard = 3500\nfloor = 1000\nrise = 1000\nslice = \"agents.slice\"\nslice_warn = 80\n"), 0644); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	called := false
	a := &app{out: &out, cfgPath: cfgPath, cgroupDir: filepath.Dir(filepath.Dir(filepath.Dir(filepath.Dir(root)))), uid: 1000, forkguardExec: func(context.Context, string, ...string) error { called = true; return nil }}
	if err := a.forkguardCmd(context.Background(), []string{"tick"}); err != nil {
		t.Fatal(err)
	}
	if called || !strings.Contains(out.String(), "worker stop 42 --other-master") {
		t.Fatalf("tick action=%v output=%q", called, out.String())
	}
}

func forkguardRunFixture(t *testing.T, mode, unit string, values, maxes []int64, execute func(context.Context, string, ...string) error) (*app, config.ForkguardConfig, context.Context, context.CancelFunc) {
	t.Helper()
	root := filepath.Join(t.TempDir(), "user.slice", "user-1000.slice", "user@1000.service", "agents.slice")
	unitDir := filepath.Join(root, unit)
	write := func(dir string, cur, max int64) {
		t.Helper()
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
		for name, value := range map[string]string{"pids.current": strconv.FormatInt(cur, 10), "pids.max": "4096", "pids.events": "max " + strconv.FormatInt(max, 10) + "\n", "pids.peak": strconv.FormatInt(cur, 10)} {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(value), 0644); err != nil {
				t.Fatal(err)
			}
		}
	}
	write(root, values[0], maxes[0])
	write(unitDir, values[0], maxes[0])
	ctx, cancel := context.WithCancel(context.Background())
	a := &app{log: slog.New(slog.NewTextHandler(io.Discard, nil)), cgroupDir: filepath.Dir(filepath.Dir(filepath.Dir(filepath.Dir(root)))), uid: 1000, forkguardExec: execute, workerJobsDir: t.TempDir(), stateDir: t.TempDir()}
	base := time.Unix(1700000000, 0)
	var clockMu sync.Mutex
	clockN := 0
	a.forkguardNow = func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		clockN++
		return base.Add(time.Duration(clockN) * time.Second)
	}
	idx := 0
	a.forkguardSampled = func(forkguard.Sample) {
		if idx+1 < len(values) {
			idx++
			write(root, values[idx], maxes[idx])
			write(unitDir, values[idx], maxes[idx])
		} else {
			cancel()
		}
	}
	cfg := config.ForkguardConfig{Mode: mode, Interval: 1000000, Window: 10000000000, Hard: 3500, Floor: 1000, Rise: 1000, Slice: "agents.slice", SliceWarn: 80}
	return a, cfg, ctx, cancel
}

func TestForkguardHandleResultDoesNotWaitForLetterBeforeWorkerAction(t *testing.T) {
	jobs := t.TempDir()
	if err := os.MkdirAll(filepath.Join(jobs, "42"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(jobs, "42", "job.json"), []byte(`{"id":"42","master":"master"}`), 0644); err != nil {
		t.Fatal(err)
	}
	letterStarted, releaseLetter := make(chan struct{}), make(chan struct{})
	var blockLetter sync.Once
	defer func() {
		select {
		case <-releaseLetter:
		default:
			close(releaseLetter)
		}
	}()
	actionStarted := make(chan struct{})
	a := &app{
		log:           slog.New(slog.NewTextHandler(io.Discard, nil)),
		workerJobsDir: jobs,
		forkguardAlive: func() (map[string]session.Info, error) {
			return map[string]session.Info{"master": {Name: "master"}}, nil
		},
		forkguardSend: func(map[string]session.Info, string, bool, guide.Kind, string) error {
			blockLetter.Do(func() {
				close(letterStarted)
				<-releaseLetter
			})
			return nil
		},
		forkguardExec: func(context.Context, string, ...string) error {
			close(actionStarted)
			return nil
		},
	}
	cfg := config.ForkguardConfig{Mode: "act", Lead: "master"}
	resultDone := make(chan struct{})
	go func() {
		a.forkguardHandleResult(context.Background(), &cfg, forkguard.Result{Decisions: []forkguard.Decision{
			{Unit: forkguard.Unit{Name: "worker-42-command.scope"}, Reason: "hard threshold"},
			{Unit: forkguard.Unit{Name: "worker-job-42.service", Path: jobs}, Reason: "hard threshold"},
		}}, map[string]int{}, map[string]bool{}, map[string]bool{}, &sync.Mutex{})
		close(resultDone)
	}()
	select {
	case <-letterStarted:
	case <-time.After(time.Second):
		t.Fatal("letter send did not start")
	}
	select {
	case <-actionStarted:
	case <-time.After(time.Second):
		t.Fatal("worker stop did not start while letter was blocked")
	}
	select {
	case <-resultDone:
	case <-time.After(time.Second):
		t.Fatal("decision pass waited for blocked letter")
	}
	close(releaseLetter)
}

func TestForkguardLetterQueueBoundDropsAndWorkerAction(t *testing.T) {
	jobs := t.TempDir()
	if err := os.MkdirAll(filepath.Join(jobs, "42"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(jobs, "42", "job.json"), []byte(`{"id":"42","master":"master"}`), 0644); err != nil {
		t.Fatal(err)
	}
	var logOutput bytes.Buffer
	letterStarted, releaseLetter := make(chan struct{}), make(chan struct{})
	var blockLetter sync.Once
	defer func() {
		select {
		case <-releaseLetter:
		default:
			close(releaseLetter)
		}
	}()
	actionStarted := make(chan struct{})
	a := &app{
		log:               slog.New(slog.NewTextHandler(&logOutput, nil)),
		workerJobsDir:     jobs,
		forkguardProcRoot: t.TempDir(),
		forkguardAlive: func() (map[string]session.Info, error) {
			return map[string]session.Info{"master": {Name: "master"}, "demo": {Name: "demo"}}, nil
		},
		forkguardSend: func(map[string]session.Info, string, bool, guide.Kind, string) error {
			blockLetter.Do(func() {
				close(letterStarted)
				<-releaseLetter
			})
			return nil
		},
		forkguardExec: func(context.Context, string, ...string) error {
			close(actionStarted)
			return nil
		},
	}
	cfg := config.ForkguardConfig{Mode: "act", Lead: "master"}
	decisions := make([]forkguard.Decision, 0, 70)
	for range 69 {
		decisions = append(decisions, forkguard.Decision{Unit: forkguard.Unit{Name: "agent-demo-123.scope"}, Reason: "hard threshold"})
	}
	decisions = append(decisions, forkguard.Decision{Unit: forkguard.Unit{Name: "worker-job-42.service", Path: jobs}, Reason: "hard threshold"})
	attempts, active, disappeared := map[string]int{}, map[string]bool{}, map[string]bool{}
	mu := &sync.Mutex{}
	resultDone := make(chan struct{})
	go func() {
		a.forkguardHandleResult(context.Background(), &cfg, forkguard.Result{Decisions: decisions}, attempts, active, disappeared, mu)
		close(resultDone)
	}()
	select {
	case <-letterStarted:
	case <-time.After(time.Second):
		t.Fatal("letter send did not start")
	}
	select {
	case <-actionStarted:
	case <-time.After(time.Second):
		t.Fatal("worker stop did not start while letter was blocked")
	}
	select {
	case <-resultDone:
	case <-time.After(time.Second):
		t.Fatal("decision pass waited for blocked letter")
	}
	a.forkguardLetters.mu.Lock()
	outstanding := len(a.forkguardLetters.queue) + forkguardLetterBoolInt(a.forkguardLetters.inFlight)
	a.forkguardLetters.mu.Unlock()
	if outstanding > forkguardLetterQueueLimit {
		t.Fatalf("outstanding letters=%d, want at most %d", outstanding, forkguardLetterQueueLimit)
	}
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		actionRunning := active["worker-job-42.service/0"]
		mu.Unlock()
		if !actionRunning {
			break
		}
		time.Sleep(time.Millisecond)
	}
	mu.Lock()
	actionRunning := active["worker-job-42.service/0"]
	mu.Unlock()
	if actionRunning {
		t.Fatal("worker stop action did not finish")
	}
	if got := strings.Count(logOutput.String(), "forkguard letters dropped"); got != 1 || !strings.Contains(logOutput.String(), "count=") {
		t.Fatalf("drop warning lines=%d without count, want one; log=%s", got, logOutput.String())
	}
	close(releaseLetter)
	a.forkguardWaitLetters()
}

func TestForkguardWaitLettersHonorsSharedTimeout(t *testing.T) {
	var logOutput bytes.Buffer
	started, release := make(chan struct{}), make(chan struct{})
	var blockLetter sync.Once
	a := &app{
		log:              slog.New(slog.NewTextHandler(&logOutput, nil)),
		forkguardLetters: &forkguardLetterQueue{stopTimeout: 25 * time.Millisecond},
		forkguardAlive: func() (map[string]session.Info, error) {
			return map[string]session.Info{"demo": {Name: "demo"}}, nil
		},
	}
	a.forkguardSend = func(map[string]session.Info, string, bool, guide.Kind, string) error {
		blockLetter.Do(func() {
			close(started)
			<-release
		})
		return nil
	}
	for range 4 {
		a.forkguardEnqueueLetter(forkguard.Decision{Unit: forkguard.Unit{Name: "agent-demo-123.scope"}}, "blocked", "lead")
	}
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("blocked sender did not start")
	}
	waitDone := make(chan struct{})
	go func() {
		a.forkguardWaitLetters()
		close(waitDone)
	}()
	select {
	case <-waitDone:
	case <-time.After(250 * time.Millisecond):
		close(release)
		<-waitDone
		t.Fatalf("letter queue shutdown exceeded injected timeout")
	}
	close(release)
	select {
	case <-a.forkguardLetters.done:
	case <-time.After(time.Second):
		t.Fatal("letter drain did not stop after release")
	}
	if !strings.Contains(logOutput.String(), "forkguard letters not sent") || !strings.Contains(logOutput.String(), "count=") {
		t.Fatalf("missing counted unsent-letter warning: %s", logOutput.String())
	}
}

func TestForkguardEngineHardDisappearanceClearsAttempts(t *testing.T) {
	cfg := config.ForkguardConfig{Mode: "act", Hard: 3500, Floor: 100, Rise: 1000, Window: 1000000000}
	engine := forkguard.New(cfg.EngineConfig())
	at := time.Now()
	unit := forkguard.Unit{Name: "worker-job-42.service", Path: t.TempDir(), Inode: 7, Current: 3500}
	hard := engine.Observe(forkguard.Sample{At: at, Units: []forkguard.Unit{unit}})
	if len(hard.Decisions) != 1 || hard.Decisions[0].Reason != "hard threshold" {
		t.Fatalf("hard decision: %+v", hard.Decisions)
	}
	started, release, actionDone := make(chan struct{}), make(chan struct{}), make(chan struct{})
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	a := &app{log: slog.New(slog.NewTextHandler(io.Discard, nil)), forkguardExec: func(context.Context, string, ...string) error {
		close(started)
		<-release
		return nil
	}}
	attempts, active, disappeared := map[string]int{}, map[string]bool{}, map[string]bool{}
	mu := &sync.Mutex{}
	a.forkguardHandleResult(context.Background(), &cfg, hard, attempts, active, disappeared, mu)
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("hard action did not start")
	}
	for i, current := range []int64{100, 1200, 2300} {
		result := engine.Observe(forkguard.Sample{At: at.Add(time.Duration(i+1) * time.Second), Units: []forkguard.Unit{{Name: unit.Name, Path: unit.Path, Inode: unit.Inode, Current: current}}})
		if current == 2300 && (len(result.Decisions) != 1 || result.Decisions[0].Reason != "rapid growth") {
			t.Fatalf("rapid growth decision: %+v", result.Decisions)
		}
		a.forkguardHandleResult(context.Background(), &cfg, result, attempts, active, disappeared, mu)
	}
	gone := engine.Observe(forkguard.Sample{At: at.Add(4 * time.Second)})
	if len(gone.Disappeared) != 1 {
		t.Fatalf("engine disappearance after hard and rapid growth: %+v", gone)
	}
	a.forkguardHandleResult(context.Background(), &cfg, gone, attempts, active, disappeared, mu)
	close(release)
	go func() {
		for {
			mu.Lock()
			finished := !active["worker-job-42.service/7"]
			mu.Unlock()
			if finished {
				close(actionDone)
				return
			}
			time.Sleep(time.Millisecond)
		}
	}()
	select {
	case <-actionDone:
	case <-time.After(time.Second):
		t.Fatal("worker action did not finish")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(attempts) != 0 || len(active) != 0 || len(disappeared) != 0 {
		t.Fatalf("stale state after engine disappearance: attempts=%v active=%v disappeared=%v", attempts, active, disappeared)
	}
}

func waitForkguardCalls(t *testing.T, calls *[][]string, mu *sync.Mutex, want int) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(*calls)
		mu.Unlock()
		if n >= want {
			return
		}
		time.Sleep(time.Millisecond)
	}
	mu.Lock()
	got := len(*calls)
	mu.Unlock()
	t.Fatalf("timed out waiting for %d calls; got %d", want, got)
}

func waitForkguardNoCalls(t *testing.T, calls *[][]string, mu *sync.Mutex) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Millisecond)
	for time.Now().Before(deadline) {
		mu.Lock()
		got := len(*calls)
		seen := append([][]string(nil), (*calls)...)
		mu.Unlock()
		if got != 0 {
			t.Fatalf("unexpected action calls: %v", seen)
		}
		time.Sleep(time.Millisecond)
	}
}
