package main

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/activity"
	"github.com/aiseeq/aguard/internal/config"
	"github.com/aiseeq/aguard/internal/cpuwatch"
	"github.com/aiseeq/aguard/internal/disk"
	"github.com/aiseeq/aguard/internal/ioroute"
	"github.com/aiseeq/aguard/internal/iowatch"
	"github.com/aiseeq/akit/session"
)

func TestKernelOverWithMainRoutesKernelWithoutOwnerTicket(t *testing.T) {
	c := iowatch.Case{DurMS: 3000, Culprits: &iowatch.Culprit{Main: "chrome.service", MainValue: 370 << 20,
		MainWrite: 195 << 20, MainRead: 175 << 20, KernelWrite: 1096 << 20, DeviceWrite: 1291 << 20}}
	o := &ioOwnerFinder{units: map[string]string{"chrome.service": "chrome-master"}}
	rc, err := o.routeCase(&c)
	if err != nil || rc.Class != "kernel" || rc.Owner != "" || rc.TicketOwner != "" || !rc.Generic {
		t.Fatalf("route = %+v, err = %v", rc, err)
	}
	cfg := iowatch.Default()
	urgent := rc
	urgent.DurMS = cfg.Route().UrgentMin.Milliseconds()
	acts := ioroute.New(cfg.Route()).Route(urgent, func(string) bool { return true })
	letterToLead := false
	for _, act := range acts {
		if act.To == "chrome-master" || act.Owner == "chrome-master" || act.Kind == ioroute.Ticket {
			t.Fatalf("kernel case went to main owner or ticket: %+v", acts)
		}
		letterToLead = letterToLead || act.Kind == ioroute.Letter && act.To == cfg.Route().Lead
	}
	if !letterToLead {
		t.Fatalf("urgent kernel case: no letter to lead: %+v", acts)
	}
	writer := iowatch.Case{DurMS: 3000, Culprits: &iowatch.Culprit{Main: "/user.slice/clickhouse.service", MainWrite: 1033 << 20,
		KernelWrite: 1236 << 20}}
	writerRoute, err := (&ioOwnerFinder{units: map[string]string{"clickhouse.service": "akit-master"}}).routeCase(&writer)
	if err != nil || writerRoute.Class != "clickhouse" || writerRoute.Owner != "akit-master" || writerRoute.NoTicket {
		t.Fatalf("real kernel-over main writer lost its route: %+v, err=%v", writerRoute, err)
	}
	statWriter := iowatch.Case{DurMS: 3000, Culprits: &iowatch.Culprit{Main: "/system.slice/docker.service", MainValue: 5 << 20, MainWrite: 5 << 20,
		CgroupWrite: []iowatch.Ranked{{Name: "docker.service", Value: 107 << 20}}, KernelWrite: 200 << 20}}
	statRoute, err := (&ioOwnerFinder{units: map[string]string{"docker.service": "docker-master"}}).routeCase(&statWriter)
	if err != nil || statRoute.Class != "docker" || statRoute.Owner != "docker-master" {
		t.Fatalf("io.stat writer lost its route: %+v, err=%v", statRoute, err)
	}
	control := c
	control.Culprits = &iowatch.Culprit{Main: "chrome.service", MainValue: 800 << 20,
		MainWrite: 800 << 20, KernelWrite: 200 << 20, DeviceWrite: 1000 << 20}
	controlRoute, err := o.routeCase(&control)
	if err != nil || controlRoute.Class == "kernel" || controlRoute.NoTicket {
		t.Fatalf("main writer control changed: %+v, err=%v", controlRoute, err)
	}
}

func TestSystemdRunUnitUsesExistingDiskPathOwner(t *testing.T) {
	root := "/home/aisee/sc2/demu"
	o := &ioOwnerFinder{home: "/home/aisee", table: map[string]string{}, pathOwners: &disk.Owners{
		Lead: "lead", Table: map[string]string{root: "llmark-master"},
	}}
	c := iowatch.Case{DurMS: 2600, Culprits: &iowatch.Culprit{Main: "/user.slice/user-1000.slice/user@1000.service/app.slice/llmark-bfs-t.service",
		MainProc: "bash(10)", ProcessDetails: map[string]iowatch.ProcessDetails{"bash(10)": {Cmdline: "/bin/bash /home/aisee/sc2/demu/bench-data/archive/r5/lane.sh", CWD: "/"}}}}
	rc, err := o.routeCase(&c)
	if err != nil || rc.Owner != "llmark-master" {
		t.Fatalf("unit route = %+v, %v; want llmark-master", rc, err)
	}
}

func TestCommandOwnerUsesExecutableOrInterpreterScriptOnly(t *testing.T) {
	root := "/home/aisee/git/writer"
	o := &ioOwnerFinder{home: "/home/aisee", table: map[string]string{}, pathOwners: &disk.Owners{
		Lead: "lead", Table: map[string]string{root: "writer-master"},
	}}
	owner, err := o.byProcess(iowatch.ProcessDetails{Cmdline: "/usr/bin/cat /home/aisee/git/writer/large-file", CWD: "/tmp"})
	if err != nil || owner != "" {
		t.Fatalf("data argument assigned owner %q, err=%v", owner, err)
	}
	for _, cmd := range []string{"/bin/bash /home/aisee/git/writer/bin/job.sh", "/usr/bin/python3 /home/aisee/git/writer/bin/job.py", "/usr/bin/node /home/aisee/git/writer/bin/job.js", "/usr/local/go/bin/go run /home/aisee/git/writer/cmd/job.go"} {
		owner, err = o.byProcess(iowatch.ProcessDetails{Cmdline: cmd, CWD: "/tmp"})
		if err != nil || owner != "writer-master" {
			t.Errorf("%q owner = %q, err=%v", cmd, owner, err)
		}
	}
}

func TestProjectAppScopeKeepsCwdOwner(t *testing.T) {
	o := &ioOwnerFinder{home: "/home/aisee", table: map[string]string{}, pathOwners: &disk.Owners{
		Lead: "lead", Table: map[string]string{"/home/aisee/git/writer": "writer-master"},
	}}
	c := &iowatch.Culprit{Main: "/user.slice/user-1000.slice/user@1000.service/app.slice/app-project-cmd-123.scope",
		MainProc: "cmd(10)", ProcessDetails: map[string]iowatch.ProcessDetails{"cmd(10)": {Cmdline: "/tmp/cmd", CWD: "/home/aisee/git/writer"}}}
	if owner, err := o.byCulpritProcess(c); err != nil || owner != "writer-master" {
		t.Fatalf("project scope owner = %q, err=%v", owner, err)
	}
}

func TestExecStartScriptOwnerFindsLinkedWorktreeRoot(t *testing.T) {
	tmp := t.TempDir()
	repo := filepath.Join(tmp, "git", "writer")
	work := filepath.Join(tmp, "worktrees", "writer-task")
	gitDir := filepath.Join(repo, ".git")
	if err := os.MkdirAll(filepath.Join(gitDir, "worktrees", "writer-task"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(work, "bin"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, ".git"), []byte("gitdir: "+filepath.Join(gitDir, "worktrees", "writer-task")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	o := &ioOwnerFinder{home: tmp, table: map[string]string{repo: "writer-master"}}
	owner, found, err := o.commandPathOwner(filepath.Join(work, "bin", "job.sh"))
	if err != nil || !found || owner != "writer-master" {
		t.Fatalf("worktree script owner = %q found=%t err=%v", owner, found, err)
	}
}

func TestCommandOwnerPaths(t *testing.T) {
	for cmd, want := range map[string]string{
		"bash /p/job.sh /p/data":    "/p/job.sh",
		"/usr/bin/python3 /p/a.py":  "/p/a.py",
		"go run /p/main.go":         "/p/main.go",
		"bash -s /p/data":           "",
		"bash -lc /p/command":       "",
		"python3 -W ignore /p/a.py": "",
		"bash job.sh":               "",
		"bash":                      "",
		"/bin/cat /p/data":          "/bin/cat",
		"cat /p/data":               "",
		"":                          "",
	} {
		if got := strings.Join(commandOwnerPaths(cmd), " "); got != want {
			t.Errorf("%q = %q, want %q", cmd, got, want)
		}
	}
}

// По таблице имён ~ — лид: программа из ~/bin или ~/.local/bin ему не принадлежит.
func TestCommandPathOwnerStopsAtHome(t *testing.T) {
	home := t.TempDir()
	o := &ioOwnerFinder{home: home, table: map[string]string{home: "lead"}}
	for _, path := range []string{filepath.Join(home, "bin", "worker"), filepath.Join(home, ".local", "bin", "claude"), "/usr/bin/cat"} {
		if owner, found, err := o.commandPathOwner(path); owner != "" || found || err != nil {
			t.Errorf("%s: owner=%q found=%t err=%v", path, owner, found, err)
		}
	}
}

func TestMachineCaseRouteWithOverlappingUserFreeze(t *testing.T) {
	at := time.Date(2026, 12, 9, 12, 0, 0, 0, time.Local)
	for _, tc := range []struct {
		name       string
		freeze     iowatch.UserFreeze
		wantRouted bool
		wantLetter bool
	}{
		{"freeze waits", iowatch.UserFreeze{}, false, false},
		{"freeze sent with case", iowatch.UserFreeze{Routed: true, RoutedWith: []time.Time{at.UTC()}}, true, false},
		{"freeze sent before case closed", iowatch.UserFreeze{Routed: true}, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, _ := testIOApp(t)
			s := testIOService(t, a)
			cfg := iowatch.Default()
			cfg.Mode, cfg.Lead = iowatch.ModeLog, "lead"
			s.cfg = cfg
			s.setRoute(cfg)
			machine := alertCase(at, 12000)
			s.cases = []iowatch.Case{machine, {Start: machine.Start, End: machine.End, UserFreeze: &tc.freeze}}
			s.routeReadyMachineCases(machine.End.Add(userFreezeOverlapWindow))
			s.letters.Wait()
			// OwnerOffline ставит только routeOne: случай пошёл своим маршрутом.
			if s.cases[0].AlertRouted != tc.wantRouted || s.cases[0].OwnerOffline != tc.wantLetter {
				t.Fatalf("routed=%t own route=%t, want %t %t", s.cases[0].AlertRouted, s.cases[0].OwnerOffline, tc.wantRouted, tc.wantLetter)
			}
		})
	}
}

// Давний фриз письма не даёт, и пересекающийся машинный случай идёт своим маршрутом в том же проходе.
func TestStaleUserFreezeLeavesMachineCase(t *testing.T) {
	a, _ := testIOApp(t)
	s := testIOService(t, a)
	cfg := iowatch.Default()
	cfg.Mode, cfg.Lead = iowatch.ModeLog, "lead"
	s.cfg = cfg
	s.setRoute(cfg)
	machine := alertCase(time.Date(2026, 12, 9, 12, 0, 0, 0, time.Local), 14*60*1000)
	s.cases = []iowatch.Case{machine, {Start: machine.Start, End: machine.Start, UserFreeze: &iowatch.UserFreeze{Overlaps: []time.Time{machine.Start}}}}
	now := machine.End.Add(userFreezeOverlapWindow)
	s.routeReadyUserFreezes(now)
	s.routeReadyMachineCases(now)
	s.letters.Wait()
	if !s.cases[1].UserFreeze.Routed || !s.cases[0].OwnerOffline {
		t.Fatalf("stale freeze swallowed the machine case: %+v", s.cases)
	}
}

// Письмо о фризе забирает виновника без хозяина, но не случай с хозяином: тот о нём из письма лиду не узнает.
func TestUserFreezeLeavesCaseOfAnotherOwner(t *testing.T) {
	a, _ := testIOApp(t)
	s := testIOService(t, a)
	cfg := iowatch.Default()
	cfg.Mode, cfg.Lead = iowatch.ModeLog, "lead"
	s.cfg = cfg
	s.setRoute(cfg)
	s.owners = a.ioOwners(&cfg)
	at := time.Date(2026, 12, 9, 12, 0, 0, 0, time.Local)
	owned, ownerless := alertCase(at, 6000), alertCase(at.Add(time.Second), 9000)
	ownerless.Culprits = nil
	if rc, err := s.owners.routeCase(&owned); err != nil || rc.TicketTo() == "" {
		t.Fatalf("test case has no owner: %+v err=%v", rc, err)
	}
	s.cases = []iowatch.Case{owned, ownerless, {Start: at, End: at, UserFreeze: &iowatch.UserFreeze{Overlaps: []time.Time{owned.Start, ownerless.Start}}}}
	s.routeReadyUserFreezes(at.Add(userFreezeRouteWait))
	s.letters.Wait()
	if got := s.cases[2].UserFreeze.RoutedWith; len(got) != 1 || !got[0].Equal(ownerless.Start) {
		t.Fatalf("routed_with = %v, want only the ownerless culprit", got)
	}
}

// Письмо о фризе запоминает случаи, с которыми ушло: позже закрывшийся случай в Overlaps его не получает.
func TestUserFreezeRouteRecordsMachineCases(t *testing.T) {
	a, _ := testIOApp(t)
	s := testIOService(t, a)
	cfg := iowatch.Default()
	cfg.Mode, cfg.Lead = iowatch.ModeLog, "lead"
	s.cfg = cfg
	s.setRoute(cfg)
	at := time.Date(2026, 12, 9, 12, 0, 0, 0, time.Local)
	s.cases = []iowatch.Case{alertCase(at, 12000), {Start: at, End: at, UserFreeze: &iowatch.UserFreeze{Overlaps: []time.Time{at}}}}
	s.routeReadyUserFreezes(at.Add(userFreezeRouteWait))
	s.letters.Wait()
	uf := s.cases[1].UserFreeze
	uf.Overlaps = append(uf.Overlaps, at.Add(time.Second))
	if len(uf.RoutedWith) != 1 || !uf.RoutedWith[0].Equal(at) {
		t.Fatalf("routed_with = %v", uf.RoutedWith)
	}
}

func TestLiveLlmarkUnitOwnerFromCurrentConfig(t *testing.T) {
	if os.Getenv("AGUARD_LIVE_OWNER_CHECK") != "1" {
		t.Skip("set AGUARD_LIVE_OWNER_CHECK=1 for the laptop's current config")
	}
	home := "/home/aisee"
	a := &app{home: home, cfgPath: config.Path(home), uid: os.Getuid(), log: slog.New(slog.NewTextHandler(os.Stderr, nil))}
	cfg := iowatch.Default()
	o := a.ioOwners(&cfg)
	c := &iowatch.Culprit{Main: "/user.slice/user-1000.slice/user@1000.service/app.slice/llmark-bfs-t.service",
		MainProc: "bash(10)", ProcessDetails: map[string]iowatch.ProcessDetails{"bash(10)": {
			Cmdline: "/bin/bash /home/aisee/sc2/demu/bench-data/archive/r5/lane.sh", CWD: home,
		}}}
	owner, err := o.byCulpritProcess(c)
	if err != nil {
		t.Fatalf("live owner lookup: %v", err)
	}
	t.Logf("current config maps /home/aisee/sc2/demu/bench-data/archive/r5/lane.sh (cwd %s) to %q", home, owner)
}

func TestCulpritOwnerIgnoresOtherCgroupProcesses(t *testing.T) {
	root := "/home/aisee/sc2/demu"
	o := &ioOwnerFinder{home: "/home/aisee", table: map[string]string{}, pathOwners: &disk.Owners{
		Lead: "lead", Table: map[string]string{root: "llmark-master"},
	}}
	c := &iowatch.Culprit{Main: "/user.slice/user-1000.slice/user@1000.service/app.slice/llmark-bfs-t.service",
		MainProc: "lane(10)", ProcessDetails: map[string]iowatch.ProcessDetails{
			"lane(10)":   {Cmdline: "glint check .", CWD: "/unknown"},
			"chooks(20)": {Cmdline: "/home/aisee/git/chooks/bin/chooks", CWD: "/home/aisee/git/chooks"},
		}}
	if owner, err := o.byCulpritProcess(c); err != nil || owner != "" {
		t.Fatalf("foreign process assigned owner %q, err=%v", owner, err)
	}
}

func TestCulpritOwnerUsesFullCgroupPathWhenShortNamesCollide(t *testing.T) {
	root := "/home/aisee/git/chooks"
	o := &ioOwnerFinder{home: "/home/aisee", table: map[string]string{}, pathOwners: &disk.Owners{
		Lead: "lead", Table: map[string]string{root: "chooks-master", "/home/aisee/sc2/demu": "llmark-master"},
	}}
	selected := "/user.slice/user-1000.slice/user@1000.service/app.slice/llmark-bfs-t.service"
	other := "/user.slice/user-1000.slice/user@1000.service/app.slice/other/llmark-bfs-t.service"
	c := &iowatch.Culprit{Main: selected,
		CgroupMainProc:     map[string]string{"llmark-bfs-t.service": "chooks(20)"},
		CgroupMainProcPath: map[string]string{selected: "lane(10)", other: "chooks(20)"},
		ProcessDetails: map[string]iowatch.ProcessDetails{
			"lane(10)":   {Cmdline: "/bin/bash /home/aisee/sc2/demu/bench-data/archive/r5/lane.sh", CWD: "/unknown"},
			"chooks(20)": {Cmdline: "/home/aisee/git/chooks/bin/chooks", CWD: "/home/aisee/git/chooks"},
		}}
	if owner, err := o.byCulpritProcess(c); err != nil || owner != "llmark-master" {
		t.Fatalf("full-path cgroup owner = %q, err=%v; want llmark-master", owner, err)
	}
}

func TestUserFreezeChoosesLongestOverlapEvenWithoutOwner(t *testing.T) {
	a, _ := testIOApp(t)
	var logged bytes.Buffer
	a.log = slog.New(slog.NewTextHandler(&logged, nil))
	s := testIOService(t, a)
	cfg := iowatch.Default()
	cfg.Mode, cfg.Lead = iowatch.ModeLog, "lead"
	s.cfg = cfg
	s.setRoute(cfg)
	s.owners = &ioOwnerFinder{units: map[string]string{"known.service": "known-master"}}
	at := time.Now()
	unknown := iowatch.Case{Start: at.Add(-2 * time.Second), End: at, DurMS: 2600, Culprits: &iowatch.Culprit{Main: "llmark-bfs-t.service"}}
	known := iowatch.Case{Start: at.Add(-time.Second), End: at, DurMS: 700, Culprits: &iowatch.Culprit{Main: "/system.slice/known.service"}}
	user := iowatch.Case{Start: at, End: at, UserFreeze: &iowatch.UserFreeze{InputUnknown: true, Overlaps: []time.Time{unknown.Start, known.Start}}}
	s.cases = []iowatch.Case{unknown, known, user}
	s.routeUserFreeze(&s.cases[2])
	s.letters.Wait()
	if !strings.Contains(logged.String(), "виновник:") || !strings.Contains(logged.String(), "llmark-bfs-t.service") || !strings.Contains(logged.String(), "to=lead") {
		t.Fatalf("longest ownerless culprit was lost or misrouted: %s", logged.String())
	}
}

func TestUserFreezeTicketKeyUsesGenericClassAcrossProcessNames(t *testing.T) {
	a, _ := testIOApp(t)
	var logged bytes.Buffer
	a.log = slog.New(slog.NewTextHandler(&logged, nil))
	s := testIOService(t, a)
	cfg := iowatch.Default()
	cfg.Mode, cfg.Lead = iowatch.ModeLog, "lead"
	s.cfg = cfg
	s.setRoute(cfg)
	at := time.Now()
	for i, process := range []string{"worker-a(10)", "worker-b(20)"} {
		machine := iowatch.Case{Start: at.Add(time.Duration(i) * time.Second), End: at.Add(time.Duration(i) * time.Second), DurMS: 6000,
			Culprits: &iowatch.Culprit{Main: "/system.slice/job.service", MainProc: process}}
		user := iowatch.Case{Start: machine.Start, End: machine.End, DurMS: 1000, UserFreeze: &iowatch.UserFreeze{InputUnknown: true, Overlaps: []time.Time{machine.Start}}}
		s.owners = &ioOwnerFinder{units: map[string]string{"job.service": "chooks"}}
		s.cases = []iowatch.Case{machine, user}
		s.routeUserFreeze(&s.cases[1])
	}
	if len(s.tickets.queue) != 2 {
		t.Fatalf("ticket jobs = %d, want one per freeze in log mode", len(s.tickets.queue))
	}
	jobs := make([]ioTicketJob, 0, 2)
	for range 2 {
		job := <-s.tickets.queue
		if job.owner != "chooks" || job.class != "user-freeze" {
			t.Fatalf("ticket key = owner %q class %q; want chooks/user-freeze", job.owner, job.class)
		}
		job.log = false
		job.lead = "lead"
		jobs = append(jobs, job)
	}
	project := filepath.Join(a.home, "git", "chooks")
	if err := os.MkdirAll(project, 0o700); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	tk, calls := fakeTk(t, dir, `[]`)
	jobs[0].tk, jobs[1].tk = tk, tk
	tkr := &ioTicketer{a: a}
	if err := tkr.apply(context.Background(), jobs[0]); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "ls.json"), []byte(`[{"slug":"io-freeze-user-freeze","status":"в работе"}]`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := tkr.apply(context.Background(), jobs[1]); err != nil {
		t.Fatal(err)
	}
	callLog, err := os.ReadFile(calls)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(callLog); strings.Count(got, "new io-freeze-user-freeze") != 1 || !strings.Contains(got, "note io-freeze-user-freeze") {
		t.Fatalf("same-owner freezes should create once then note: %s", got)
	}
}

func TestUserFreezeSimilarOwnersKeepDistinctTicketKeys(t *testing.T) {
	a, _ := testIOApp(t)
	s := testIOService(t, a)
	cfg := iowatch.Default()
	cfg.Mode, cfg.Lead = iowatch.ModeLog, "lead"
	s.cfg = cfg
	s.setRoute(cfg)
	at := time.Now()
	for i, owner := range []string{"example", "example-deadbee"} {
		machine := iowatch.Case{Start: at.Add(time.Duration(i) * time.Second), End: at.Add(time.Duration(i) * time.Second), DurMS: 3000,
			Culprits: &iowatch.Culprit{Main: "/system.slice/job.service"}}
		user := iowatch.Case{Start: machine.Start, End: machine.End, UserFreeze: &iowatch.UserFreeze{Overlaps: []time.Time{machine.Start}}}
		s.owners = &ioOwnerFinder{units: map[string]string{"job.service": owner}}
		s.cases = []iowatch.Case{machine, user}
		s.routeUserFreeze(&s.cases[1])
	}
	got := map[string]bool{}
	for range 2 {
		var job ioTicketJob
		select {
		case job = <-s.tickets.queue:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for owner ticket")
		}
		got[job.owner+"/"+job.class] = true
	}
	if !got["example/user-freeze"] || !got["example-deadbee/user-freeze"] || len(got) != 2 {
		t.Fatalf("similar project names collapsed ticket owners: %v", got)
	}
}

func TestUserFreezeRoutesToLeadWithoutMachineOverlap(t *testing.T) {
	a, _ := testIOApp(t)
	var logged bytes.Buffer
	a.log = slog.New(slog.NewTextHandler(&logged, nil))
	s := testIOService(t, a)
	cfg := iowatch.Default()
	cfg.Mode, cfg.Lead = iowatch.ModeLog, "lead"
	s.cfg = cfg
	s.setRoute(cfg)
	s.owners = &ioOwnerFinder{units: map[string]string{"clickhouse.service": "clickhouse-master"}}
	at := time.Now()
	unrelated := iowatch.Case{Start: at.Add(-time.Second), End: at, DurMS: 12_000,
		Culprits: &iowatch.Culprit{Main: "/system.slice/clickhouse.service", MainWrite: 10 << 20}}
	c := iowatch.Case{Start: at, End: at, UserFreeze: &iowatch.UserFreeze{InputUnknown: true,
		Evidence: &iowatch.UserFreezeEvidence{CgroupSwapIn: []iowatch.Ranked{{Name: "chrome", Value: 5}}}}}
	s.cases = []iowatch.Case{unrelated, c}
	s.routeReadyUserFreezes(at.Add(userFreezeOverlapWindow - time.Nanosecond))
	s.letters.Wait()
	if logged.Len() != 0 {
		t.Fatalf("user freeze routed before its overlap window closed: %s", logged.String())
	}
	s.routeReadyUserFreezes(at.Add(userFreezeOverlapWindow))
	s.letters.Wait()
	if !strings.Contains(logged.String(), "to=lead") || strings.Contains(logged.String(), "to=clickhouse-master") || len(s.tickets.queue) != 0 {
		t.Fatalf("user freeze without overlap must reach lead: %s", logged.String())
	}
}

func TestUserFreezeSwapInRoutesToAgentEvictorOwner(t *testing.T) {
	a, _ := testIOApp(t)
	var logged bytes.Buffer
	a.log = slog.New(slog.NewTextHandler(&logged, nil))
	registryFile := filepath.Join(t.TempDir(), "broken-session-registry")
	if err := os.WriteFile(registryFile, []byte("broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	a.reg = session.Registry{Dir: registryFile, ProcRoot: "/proc"}
	s := testIOService(t, a)
	cfg := iowatch.Default()
	cfg.Mode, cfg.Lead = iowatch.ModeLog, "lead"
	s.cfg, s.route, s.owners = cfg, ioroute.New(cfg.Route()), &ioOwnerFinder{}
	at := time.Now()
	candidate := "/user.slice/user-1000.slice/user@1000.service/app.slice/agent-swapin-123.scope"
	for i := 0; i < 5; i++ {
		start := at.Add(-time.Duration(5-i) * time.Minute)
		s.cases = append(s.cases, iowatch.Case{Start: start, End: start, DurMS: 0, UserFreeze: &iowatch.UserFreeze{Routed: true}})
	}
	c := iowatch.Case{Start: at, End: at, DurMS: 0, UserFreeze: &iowatch.UserFreeze{
		Evidence: &iowatch.UserFreezeEvidence{CgroupSwapIn: []iowatch.Ranked{{Name: "chrome", Value: 300}}, CgroupSwapInPaths: []iowatch.Ranked{{Name: "/user.slice/user-1000.slice/user@1000.service/app.slice/chrome.scope", Value: 300}}},
		Evictors: []iowatch.UserFreezeEvictor{{Cgroup: candidate,
			Process: "agent", Session: true, Matched: 30 << 20, Victims: []iowatch.UserFreezeVictim{{Cgroup: "/user.slice/user-1000.slice/user@1000.service/app.slice/chrome.scope", Matched: 30 << 20}}}}}}
	s.cases = append(s.cases, c)
	urgentMin := cfg.Route().UrgentMin.Milliseconds()
	if len(s.cases) != 6 {
		t.Fatalf("persisted user freeze count = %d, want 6", len(s.cases))
	}
	for i := range s.cases {
		if s.cases[i].DurMS >= urgentMin {
			t.Fatalf("freeze %d duration %dms reached urgent threshold %dms", i, s.cases[i].DurMS, urgentMin)
		}
	}
	s.routeUserFreezePending(&s.cases[5], "")
	s.letters.Wait()
	if !strings.Contains(logged.String(), "to=swapin") || strings.Contains(logged.String(), "to=lead") || len(s.tickets.queue) != 0 {
		t.Fatalf("freeze with Chrome victim went to wrong recipient: %s", logged.String())
	}
}

func TestUserFreezeEvictorRouteLeavesOtherOwnerMachineCaseUncovered(t *testing.T) {
	a, _ := testIOApp(t)
	var logged bytes.Buffer
	a.log = slog.New(slog.NewTextHandler(&logged, nil))
	registryFile := filepath.Join(t.TempDir(), "broken-session-registry")
	if err := os.WriteFile(registryFile, []byte("broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	a.reg = session.Registry{Dir: registryFile, ProcRoot: "/proc"}
	s := testIOService(t, a)
	cfg := iowatch.Default()
	cfg.Mode, cfg.Lead = iowatch.ModeLog, "lead"
	s.cfg = cfg
	s.setRoute(cfg)
	s.owners = &ioOwnerFinder{units: map[string]string{"agent.service": "swapin", "other.service": "other-owner"}}
	at := time.Date(2026, 12, 9, 12, 0, 0, 0, time.Local)
	victim := "/user.slice/chrome.service"
	machine := iowatch.Case{Start: at.Add(-time.Second), End: at, DurMS: 12_000,
		Culprits: &iowatch.Culprit{Main: "/system.slice/other.service", MainWrite: 10 << 20}}
	freeze := iowatch.Case{Start: at, End: at, UserFreeze: &iowatch.UserFreeze{SnapshotComplete: true,
		Overlaps: []time.Time{machine.Start}, Evidence: &iowatch.UserFreezeEvidence{
			CgroupSwapIn:      []iowatch.Ranked{{Name: victim, Value: 300}},
			CgroupSwapInPaths: []iowatch.Ranked{{Name: victim, Value: 300}},
		}, Evictors: []iowatch.UserFreezeEvictor{{Cgroup: "/system.slice/agent.service", Process: "agent", Session: true,
			Victims: []iowatch.UserFreezeVictim{{Cgroup: victim, Matched: 30 << 20}}}}}}
	s.cases = []iowatch.Case{machine, freeze}
	now := at.Add(userFreezeOverlapWindow)
	s.routeReadyUserFreezes(now)
	s.letters.Wait()
	if !s.cases[1].UserFreeze.Routed || len(s.cases[1].UserFreeze.RoutedWith) != 0 {
		t.Fatalf("freeze coverage should exclude the other owner's case: %+v", s.cases[1].UserFreeze)
	}
	s.routeReadyMachineCases(now)
	s.letters.Wait()
	if !s.cases[0].AlertRouted || !strings.Contains(logged.String(), "to=swapin") || !strings.Contains(logged.String(), "to=other-owner") {
		t.Fatalf("evictor route swallowed the other owner's machine alert: cases=%+v log=%s", s.cases, logged.String())
	}
}

func TestLinkedFreezeEvictorRequiresVictimRelationAndRanksContribution(t *testing.T) {
	victims := []iowatch.Ranked{{Name: "/chrome", Value: 900}}
	rows := []iowatch.UserFreezeEvictor{
		{Cgroup: "/chrome", Session: true, Victims: []iowatch.UserFreezeVictim{{Cgroup: "/chrome", Matched: 900 << 10}}}, // victim cannot evict itself
		{Cgroup: "/small", Session: true, Victims: []iowatch.UserFreezeVictim{{Cgroup: "/chrome", Matched: 1 << 20}}},
		{Cgroup: "/large", Session: true, Victims: []iowatch.UserFreezeVictim{{Cgroup: "/chrome", Matched: 80 << 20}}},
		{Cgroup: "/unrelated", Session: true, Victims: []iowatch.UserFreezeVictim{{Cgroup: "/other", Matched: 500 << 20}}},
		{Cgroup: "/non-agent", Session: false, Victims: []iowatch.UserFreezeVictim{{Cgroup: "/chrome", Matched: 900 << 20}}},
	}
	got, ok := linkedFreezeEvictor(rows, victims)
	if !ok || got.Cgroup != "/non-agent" {
		t.Fatalf("linked evictor = %+v, %v", got, ok)
	}
	if _, ok := linkedFreezeEvictor(rows[:1], victims); ok {
		t.Fatal("victim cgroup selected as its own evictor")
	}
	if _, ok := linkedFreezeEvictor(rows[3:4], victims); ok {
		t.Fatal("unrelated candidate selected without victim link")
	}
	if got, ok := linkedFreezeEvictor(rows[4:], victims); !ok || got.Cgroup != "/non-agent" {
		t.Fatalf("non-agent attribution was discarded before route classification: %+v, %v", got, ok)
	}
}

func TestLinkedNonAgentFreezeEvictorRoutesToLeadWithReason(t *testing.T) {
	a, _ := testIOApp(t)
	var logged bytes.Buffer
	a.log = slog.New(slog.NewTextHandler(&logged, nil))
	s := testIOService(t, a)
	cfg := iowatch.Default()
	cfg.Mode, cfg.Lead = iowatch.ModeLog, "lead"
	s.cfg, s.route = cfg, ioroute.New(cfg.Route())
	s.owners = &ioOwnerFinder{units: map[string]string{"chrome.service": "chrome-owner"}}
	at := time.Now()
	c := iowatch.Case{Start: at, End: at, UserFreeze: &iowatch.UserFreeze{
		Evidence: &iowatch.UserFreezeEvidence{CgroupSwapIn: []iowatch.Ranked{{Name: "/victim", Value: 300}},
			CgroupSwapInPaths: []iowatch.Ranked{{Name: "/victim", Value: 300}}},
		Evictors: []iowatch.UserFreezeEvictor{{Cgroup: "/system.slice/chrome.service", Process: "chrome", Session: false,
			Victims: []iowatch.UserFreezeVictim{{Cgroup: "/victim", Matched: 20 << 20}}}},
	}}
	s.cases = []iowatch.Case{c}
	s.routeUserFreezePending(&s.cases[0], "")
	s.letters.Wait()
	if !strings.Contains(logged.String(), "to=lead") || strings.Contains(logged.String(), "to=chrome-owner") || !strings.Contains(s.cases[0].UserFreeze.EvictorReason, "не является сессией агента") {
		t.Fatalf("linked non-agent evictor route=%+v log=%s", s.cases[0].UserFreeze, logged.String())
	}
}

func TestFreezeEvictorOwnerLookupFailureHasExplicitLeadReason(t *testing.T) {
	a, _ := testIOApp(t)
	s := testIOService(t, a)
	cfg := iowatch.Default()
	cfg.Mode, cfg.Lead = iowatch.ModeLog, "lead"
	s.cfg, s.route = cfg, ioroute.New(cfg.Route())
	jobDir := filepath.Join(t.TempDir(), "J")
	if err := os.MkdirAll(jobDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(jobDir, "job.json"), []byte("broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	s.owners = &ioOwnerFinder{jobs: &cpuwatch.Jobs{Dir: filepath.Dir(jobDir)}}
	c := iowatch.Case{Start: time.Now(), End: time.Now(), UserFreeze: &iowatch.UserFreeze{
		Evidence: &iowatch.UserFreezeEvidence{CgroupSwapIn: []iowatch.Ranked{{Name: "/chrome", Value: 300}},
			CgroupSwapInPaths: []iowatch.Ranked{{Name: "/chrome", Value: 300}}},
		Evictors: []iowatch.UserFreezeEvictor{{Cgroup: "/user.slice/user-1000.slice/user@1000.service/agents.slice/worker-job-J.service", Process: "agent", Session: true,
			Victims: []iowatch.UserFreezeVictim{{Cgroup: "/chrome", Matched: 8 << 20}}}},
	}}
	s.cases = []iowatch.Case{c}
	s.routeUserFreezePending(&s.cases[0], "")
	s.letters.Wait()
	reason := s.cases[0].UserFreeze.EvictorReason
	if !strings.Contains(reason, "ошибка поиска хозяина") || strings.Contains(reason, "не является сессией") || !s.cases[0].UserFreeze.RouteForceLead {
		t.Fatalf("owner lookup failure was misreported: reason=%q route=%+v", reason, s.cases[0].UserFreeze)
	}
}

func TestSeedRoutedFreezePreservesEvictorOwnerAfterRestart(t *testing.T) {
	a, _ := testIOApp(t)
	s := testIOService(t, a)
	cfg := iowatch.Default()
	cfg.Mode, cfg.Lead = iowatch.ModeLog, "lead"
	s.cfg = cfg
	now := time.Now()
	s.cases = []iowatch.Case{{Start: now.Add(-time.Minute), End: now.Add(-time.Minute), UserFreeze: &iowatch.UserFreeze{
		Routed: true, ChosenEvictor: "/user.slice/agent.service", RouteOwner: "agent-owner",
	}}}
	s.seedRoute(cfg, now)
	if pending := s.route.Pending(); pending != 0 {
		t.Fatalf("already routed evictor freeze reentered notification route: pending=%d", pending)
	}
}

func TestUserFreezeWaitsForOpenMachineCaseThenCapsAtTwoMinutes(t *testing.T) {
	a, _ := testIOApp(t)
	var logged bytes.Buffer
	a.log = slog.New(slog.NewTextHandler(&logged, nil))
	s := testIOService(t, a)
	cfg := iowatch.Default()
	cfg.Mode, cfg.Lead = iowatch.ModeLog, "lead"
	s.cfg = cfg
	s.setRoute(cfg)
	start := time.Now().Truncate(time.Second)
	s.rec = iowatch.NewRecorder(cfg)
	s.rec.Step(iowatch.Step{At: start, IOFullUS: 600_000})
	freezeAt := start.Add(time.Second)
	s.cases = []iowatch.Case{{Start: freezeAt, End: freezeAt, UserFreeze: &iowatch.UserFreeze{InputUnknown: true}}}
	s.routeReadyUserFreezes(freezeAt.Add(userFreezeOverlapWindow))
	if s.cases[0].UserFreeze.Routed {
		t.Fatal("freeze routed while overlapping machine case was open")
	}
	s.routeReadyUserFreezes(freezeAt.Add(userFreezeOverlapWindow + userFreezeCaseWaitLimit))
	s.letters.Wait()
	if !s.cases[0].UserFreeze.Routed || !strings.Contains(logged.String(), "машинный случай ещё идёт") || !strings.Contains(logged.String(), "to=lead") {
		t.Fatalf("open case did not time out to lead with status: %s", logged.String())
	}
}

func TestUserFreezeWaitsForClosedMachineCaseQueuedForDetails(t *testing.T) {
	a, _ := testIOApp(t)
	var logged bytes.Buffer
	a.log = slog.New(slog.NewTextHandler(&logged, nil))
	s := testIOService(t, a)
	cfg := iowatch.Default()
	cfg.Mode, cfg.Lead = iowatch.ModeLog, "lead"
	s.cfg = cfg
	s.setRoute(cfg)
	start := time.Now().Truncate(time.Second)
	s.rec = iowatch.NewRecorder(cfg)
	s.rec.Step(iowatch.Step{At: start, IOFullUS: 600_000})
	s.rec.Step(iowatch.Step{At: start.Add(4 * time.Second)}) // closes it, but detail coverage keeps it queued
	freezeAt := start.Add(5 * time.Second)
	if open, queued := s.rec.PendingCaseOverlap(freezeAt.Add(-userFreezeOverlapWindow), freezeAt.Add(userFreezeOverlapWindow)); open || !queued {
		t.Fatalf("machine case state before freeze = open:%t queued:%t, want queued", open, queued)
	}
	s.cases = []iowatch.Case{{Start: freezeAt, End: freezeAt, UserFreeze: &iowatch.UserFreeze{InputUnknown: true}}}
	s.routeReadyUserFreezes(freezeAt.Add(userFreezeOverlapWindow))
	if s.cases[0].UserFreeze.Routed {
		t.Fatal("freeze routed before the closed machine case's details were ready")
	}
	s.routeReadyUserFreezes(freezeAt.Add(userFreezeOverlapWindow + userFreezeCaseWaitLimit))
	s.letters.Wait()
	if !s.cases[0].UserFreeze.Routed || !strings.Contains(logged.String(), "машинный случай ещё ждёт деталей") {
		t.Fatalf("queued case did not time out with details status: %s", logged.String())
	}
}

func TestUserFreezeOverlapRoutesToMachineOwner(t *testing.T) {
	a, _ := testIOApp(t)
	var logged bytes.Buffer
	a.log = slog.New(slog.NewTextHandler(&logged, nil))
	s := testIOService(t, a)
	cfg := iowatch.Default()
	cfg.Mode, cfg.Lead = iowatch.ModeLog, "lead"
	s.cfg = cfg
	s.setRoute(cfg)
	s.owners = &ioOwnerFinder{units: map[string]string{"clickhouse.service": "clickhouse-master"}}
	at := time.Now()
	machine := iowatch.Case{Start: at.Add(-time.Second), End: at, DurMS: 12_000,
		Culprits: &iowatch.Culprit{Main: "/system.slice/clickhouse.service", MainWrite: 10 << 20}}
	user := iowatch.Case{Start: at, End: at, UserFreeze: &iowatch.UserFreeze{InputUnknown: true,
		Overlaps: []time.Time{machine.Start}}}
	s.cases = []iowatch.Case{machine, user}
	s.routeReadyUserFreezes(at.Add(userFreezeOverlapWindow))
	s.letters.Wait()
	if strings.Contains(logged.String(), "to=lead") || strings.Contains(logged.String(), "to=clickhouse-master") {
		t.Fatalf("non-urgent user freeze should create a project ticket without a letter: %s", logged.String())
	}
	select {
	case job := <-s.tickets.queue:
		if job.owner != "clickhouse-master" {
			t.Fatalf("overlapping machine culprit ticket routed to %q", job.owner)
		}
		if len(job.cases) != 1 || job.cases[0].DurMS != user.DurMS || !strings.Contains(job.cases[0].Text, "виновник:") {
			t.Fatalf("ticket lost user-freeze duration or machine culprit: %+v", job.cases)
		}
	default:
		t.Fatalf("offline overlapping machine owner did not get project ticket: %s", logged.String())
	}
}

func TestUserFreezeNonUrgentOverlapCreatesProjectTicket(t *testing.T) {
	a, _ := testIOApp(t)
	var logged bytes.Buffer
	a.log = slog.New(slog.NewTextHandler(&logged, nil))
	s := testIOService(t, a)
	cfg := iowatch.Default()
	cfg.Mode, cfg.Lead = iowatch.ModeLog, "lead"
	s.cfg = cfg
	s.setRoute(cfg)
	s.owners = &ioOwnerFinder{units: map[string]string{"clickhouse.service": "clickhouse-master"}}
	at := time.Now()
	machine := iowatch.Case{Start: at.Add(-time.Second), End: at, DurMS: 3000,
		Culprits: &iowatch.Culprit{Main: "/system.slice/clickhouse.service", MainWrite: 10 << 20}}
	user := iowatch.Case{Start: at, End: at, UserFreeze: &iowatch.UserFreeze{Overlaps: []time.Time{machine.Start}}}
	s.cases = []iowatch.Case{machine, user}
	s.routeReadyUserFreezes(at.Add(userFreezeOverlapWindow))
	select {
	case job := <-s.tickets.queue:
		if job.owner != "clickhouse-master" {
			t.Fatalf("non-urgent user freeze ticket owner = %q", job.owner)
		}
	default:
		t.Fatal("non-urgent user freeze did not create culprit project ticket")
	}
	s.letters.Wait()
	if strings.Contains(logged.String(), "to=clickhouse-master") {
		t.Fatalf("non-urgent user freeze emailed owner instead of creating a ticket: %s", logged.String())
	}
}

func TestUserFreezeTinyUnownedOverlapStillReachesLead(t *testing.T) {
	a, _ := testIOApp(t)
	var logged bytes.Buffer
	a.log = slog.New(slog.NewTextHandler(&logged, nil))
	s := testIOService(t, a)
	cfg := iowatch.Default()
	cfg.Mode, cfg.Lead = iowatch.ModeLog, "lead"
	s.cfg = cfg
	s.setRoute(cfg)
	s.owners = &ioOwnerFinder{}
	at := time.Now().Add(-time.Minute)
	machine := iowatch.Case{Start: at, End: at.Add(300 * time.Millisecond), DurMS: 300,
		Culprits: &iowatch.Culprit{Main: "", MainWrite: 1}}
	user := iowatch.Case{Start: at, End: at.Add(2 * time.Second), DurMS: 2000,
		UserFreeze: &iowatch.UserFreeze{Overlaps: []time.Time{machine.Start}}}
	s.cases = []iowatch.Case{machine, user}
	s.routeReadyUserFreezes(user.End.Add(userFreezeOverlapWindow))
	s.letters.Wait()
	if !strings.Contains(logged.String(), "to=lead") || !strings.Contains(logged.String(), "фриз пользователя") {
		t.Fatalf("tiny overlap left user freeze in summary: %s", logged.String())
	}
}

func TestUserFreezeSelectsBestAttributableOverlap(t *testing.T) {
	a, _ := testIOApp(t)
	s := testIOService(t, a)
	cfg := iowatch.Default()
	cfg.Mode, cfg.Lead = iowatch.ModeLog, "lead"
	s.cfg = cfg
	s.setRoute(cfg)
	s.owners = &ioOwnerFinder{units: map[string]string{"short.service": "short-master", "long.service": "long-master"}}
	at := time.Now().Add(-time.Minute)
	short := iowatch.Case{Start: at, End: at.Add(time.Second), DurMS: 1000,
		Culprits: &iowatch.Culprit{Main: "/system.slice/short.service", MainWrite: 1 << 20}}
	long := iowatch.Case{Start: at.Add(time.Second), End: at.Add(13 * time.Second), DurMS: 12_000,
		Culprits: &iowatch.Culprit{Main: "/system.slice/long.service", MainWrite: 12 << 20}}
	user := iowatch.Case{Start: at.Add(2 * time.Second), End: at.Add(3 * time.Second), DurMS: 1000,
		UserFreeze: &iowatch.UserFreeze{Overlaps: []time.Time{short.Start, long.Start}}}
	s.cases = []iowatch.Case{short, long, user}
	s.routeReadyUserFreezes(user.End.Add(userFreezeOverlapWindow))
	select {
	case job := <-s.tickets.queue:
		if job.owner != "long-master" || len(job.cases) != 1 || job.cases[0].DurMS != user.DurMS || !strings.Contains(job.cases[0].Text, "long.service") {
			t.Fatalf("user freeze attribution = %+v, want longest overlapping culprit and freeze duration", job)
		}
	default:
		t.Fatal("user freeze with attributable overlap did not reach culprit project")
	}
}

func TestUserFreezeNoTicketAttributionGoesToLead(t *testing.T) {
	a, _ := testIOApp(t)
	var logged bytes.Buffer
	a.log = slog.New(slog.NewTextHandler(&logged, nil))
	s := testIOService(t, a)
	cfg := iowatch.Default()
	cfg.Mode, cfg.Lead = iowatch.ModeLog, "lead"
	s.cfg = cfg
	s.setRoute(cfg)
	s.owners = &ioOwnerFinder{units: map[string]string{"scratch.service": "scratch-master"}}
	at := time.Now().Add(-time.Minute)
	machine := iowatch.Case{Start: at, End: at.Add(8 * time.Second), DurMS: 8000, DeviceStall: true,
		Culprits: &iowatch.Culprit{Main: "/system.slice/scratch.service", MainWrite: 1, DeviceWrite: 100}}
	user := iowatch.Case{Start: at, End: at.Add(time.Second), DurMS: 1000,
		UserFreeze: &iowatch.UserFreeze{Overlaps: []time.Time{machine.Start}}}
	s.cases = []iowatch.Case{machine, user}
	s.routeReadyUserFreezes(user.End.Add(userFreezeOverlapWindow))
	s.letters.Wait()
	if len(s.tickets.queue) != 0 || !strings.Contains(logged.String(), "to=lead") {
		t.Fatalf("no-ticket attribution must go to lead without ticket: tickets=%d log=%s", len(s.tickets.queue), logged.String())
	}
}

func TestDayCaseAndUserFreezeRouteOnce(t *testing.T) {
	a, _ := testIOApp(t)
	var logged bytes.Buffer
	a.log = slog.New(slog.NewTextHandler(&logged, nil))
	s := testIOService(t, a)
	cfg := iowatch.Default()
	cfg.Mode, cfg.Lead = iowatch.ModeLog, "lead"
	s.cfg = cfg
	s.setRoute(cfg)
	s.owners = &ioOwnerFinder{units: map[string]string{"clickhouse.service": "clickhouse-master"}}
	at := time.Date(2026, 12, 9, 12, 0, 0, 0, time.Local).Add(-time.Minute)
	machine := iowatch.Case{Start: at, End: at.Add(6 * time.Second), DurMS: 6000,
		Culprits: &iowatch.Culprit{Main: "/system.slice/clickhouse.service", MainWrite: 10 << 20}}
	user := iowatch.Case{Start: at.Add(time.Second), End: at.Add(3 * time.Second), DurMS: 2000,
		UserFreeze: &iowatch.UserFreeze{Overlaps: []time.Time{machine.Start}}}
	s.cases = []iowatch.Case{user}
	s.closed(machine)
	now := machine.End.Add(userFreezeOverlapWindow)
	s.routeReadyUserFreezes(now)
	s.routeReadyMachineCases(now)
	if got := len(s.tickets.queue); got != 1 {
		t.Fatalf("overlapping machine/user episode made %d ticket jobs, want 1; log=%s", got, logged.String())
	}
	s.letters.Wait()
	if strings.Count(logged.String(), "написал бы") > 1 {
		t.Fatalf("overlapping episode produced multiple notices: %s", logged.String())
	}
}

func TestUserFreezeRoutedOnlyOnceAcrossSteps(t *testing.T) {
	a, _ := testIOApp(t)
	var logged bytes.Buffer
	a.log = slog.New(slog.NewTextHandler(&logged, nil))
	s := testIOService(t, a)
	cfg := iowatch.Default()
	cfg.Mode, cfg.Lead = iowatch.ModeLog, "lead"
	s.cfg = cfg
	s.setRoute(cfg)
	at := time.Now().Add(-time.Minute)
	s.cases = []iowatch.Case{{Start: at, End: at.Add(time.Second), DurMS: 1000,
		UserFreeze: &iowatch.UserFreeze{InputUnknown: true}}}
	ready := at.Add(time.Second + userFreezeOverlapWindow)
	s.routeReadyUserFreezes(ready)
	s.routeReadyUserFreezes(ready.Add(time.Second))
	s.letters.Wait()
	if got := strings.Count(logged.String(), "написал бы"); got != 1 {
		t.Fatalf("routed episode %d times, want once: %s", got, logged.String())
	}
	if !s.cases[0].UserFreeze.Routed {
		t.Fatal("user freeze was not marked routed after dispatch")
	}
}

func TestUserFreezeWaitsForOpenMachineCaseStartedThirtySecondsEarlier(t *testing.T) {
	a, _ := testIOApp(t)
	var logged bytes.Buffer
	a.log = slog.New(slog.NewTextHandler(&logged, nil))
	s := testIOService(t, a)
	cfg := iowatch.Default()
	cfg.Mode, cfg.Lead = iowatch.ModeLog, "lead"
	s.cfg = cfg
	s.setRoute(cfg)
	base := time.Now().Add(-time.Minute)
	s.rec = iowatch.NewRecorder(cfg)
	s.rec.Step(iowatch.Step{At: base, IOFullUS: 600_000})
	freezeAt := base.Add(30 * time.Second)
	for at := base.Add(time.Second); !at.After(freezeAt); at = at.Add(time.Second) {
		s.rec.Step(iowatch.Step{At: at, IOFullUS: 600_000})
	}
	if open, queued := s.rec.PendingCaseOverlap(freezeAt.Add(-userFreezeOverlapWindow), freezeAt.Add(userFreezeOverlapWindow)); !open || queued {
		t.Fatalf("machine case state before freeze = open:%t queued:%t, want open", open, queued)
	}
	s.cases = []iowatch.Case{{Start: freezeAt, End: freezeAt, DurMS: 1000, UserFreeze: &iowatch.UserFreeze{InputUnknown: true}}}
	ready := freezeAt.Add(userFreezeOverlapWindow + time.Second)
	s.routeReadyUserFreezes(ready)
	if s.cases[0].UserFreeze.Routed {
		t.Fatal("user freeze routed while an overlapping machine case was still open")
	}
	stepsToCoverDetails := int((s.cfg.DetailIdle.D() + s.cfg.Detail.D() + s.cfg.Gap.D() + 4*s.cfg.Step.D()) / s.cfg.Step.D())
	for i := 1; i <= stepsToCoverDetails; i++ {
		s.rec.Step(iowatch.Step{At: freezeAt.Add(time.Duration(i) * time.Second)})
	}
	finishedAt := freezeAt.Add(time.Duration(stepsToCoverDetails) * time.Second)
	if open, queued := s.rec.PendingCaseOverlap(freezeAt.Add(-userFreezeOverlapWindow), freezeAt.Add(userFreezeOverlapWindow)); open || queued {
		t.Fatalf("machine case remained pending after closure/detail coverage: open:%t queued:%t", open, queued)
	}
	s.routeReadyUserFreezes(finishedAt)
	if !s.cases[0].UserFreeze.Routed {
		t.Fatal("user freeze stayed pending after the machine case closed")
	}
	s.letters.Wait()
}

func TestOverlappedMachineCaseDoesNotSeedSeriesOrWeeklyCount(t *testing.T) {
	a, _ := testIOApp(t)
	s := testIOService(t, a)
	cfg := iowatch.Default()
	now := time.Now()
	machine := iowatch.Case{Start: now.Add(-time.Hour), End: now.Add(-time.Hour), DurMS: 6000}
	user := iowatch.Case{Start: machine.Start, End: machine.End, UserFreeze: &iowatch.UserFreeze{}}
	s.cases = []iowatch.Case{machine, user}
	if !s.machineCaseHasUserFreeze(&s.cases[0]) {
		t.Fatal("machine case overlap not detected")
	}
	if current, previous := s.weeklyCounts(cfg, now); current != 0 || previous != 0 {
		t.Fatalf("shared event counted as machine growth: current=%d previous=%d", current, previous)
	}
}

func TestLoadedFreezeRouteFlagsLeaveUserFreezes(t *testing.T) {
	now := time.Now()
	cases := []iowatch.Case{
		{Start: now.Add(-20 * time.Minute), End: now.Add(-20 * time.Minute), UserFreeze: &iowatch.UserFreeze{}},
		{Start: now.Add(-3 * time.Minute), End: now.Add(-3 * time.Minute), UserFreeze: &iowatch.UserFreeze{Routed: true}},
		{Start: now.Add(-time.Second), End: now.Add(-time.Second), UserFreeze: &iowatch.UserFreeze{}},
		{Start: now.Add(-time.Second), End: now.Add(-time.Second)},
		{Start: now.Add(-time.Hour), End: now.Add(-time.Hour)},
	}
	markLoadedIORoutes(cases, now)
	if cases[0].UserFreeze.Routed || !cases[1].UserFreeze.Routed || cases[2].UserFreeze.Routed || cases[3].AlertRouted || !cases[4].AlertRouted {
		t.Fatalf("loaded route flags = %+v", cases)
	}
}

// Давний неотправленный фриз (стоявший демон, старая строка журнала) маршрут отмечает без письма;
// за 1 нс до отсечки — шлёт.
func TestUserFreezeStaleCutoffBoundary(t *testing.T) {
	for _, tc := range []struct {
		name string
		age  time.Duration
		sent bool
	}{
		{"restart minutes after deadline", userFreezeRouteWait + 9*time.Minute, true},
		{"before cutoff", userFreezeRouteWait + userFreezeStale - time.Nanosecond, true},
		{"at cutoff", userFreezeRouteWait + userFreezeStale, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, _ := testIOApp(t)
			var logged bytes.Buffer
			a.log = slog.New(slog.NewTextHandler(&logged, nil))
			s := testIOService(t, a)
			cfg := iowatch.Default()
			cfg.Mode, cfg.Lead = iowatch.ModeLog, "lead"
			s.cfg = cfg
			s.setRoute(cfg)
			at := time.Now().Add(-time.Hour).Truncate(time.Second)
			s.cases = []iowatch.Case{{Start: at, End: at, UserFreeze: &iowatch.UserFreeze{}}}
			s.routeReadyUserFreezes(at.Add(tc.age))
			s.letters.Wait()
			if !s.cases[0].UserFreeze.Routed {
				t.Fatal("freeze not marked routed")
			}
			if sent := strings.Contains(logged.String(), "написал бы"); sent != tc.sent {
				t.Fatalf("sent=%t want %t: %s", sent, tc.sent, logged.String())
			}
		})
	}
}

func TestLoadedFreezeAtDeadlineRoutesOnFirstPass(t *testing.T) {
	testCases := []struct {
		name  string
		delta time.Duration
	}{
		{name: "exactly at deadline"},
		{name: "after deadline", delta: 5 * time.Second},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			a, _ := testIOApp(t)
			var logged bytes.Buffer
			a.log = slog.New(slog.NewTextHandler(&logged, nil))
			s := testIOService(t, a)
			cfg := iowatch.Default()
			cfg.Mode, cfg.Lead = iowatch.ModeLog, "lead"
			s.cfg = cfg
			s.setRoute(cfg)
			at := time.Now().Add(-5 * time.Minute).Truncate(time.Second)
			s.cases = []iowatch.Case{{Start: at, End: at, UserFreeze: &iowatch.UserFreeze{}}}
			loadedAt := at.Add(userFreezeRouteWait + tc.delta)
			markLoadedIORoutes(s.cases, loadedAt)
			if s.cases[0].UserFreeze.Routed {
				t.Fatal("load marked an unsent freeze routed")
			}
			s.routeReadyUserFreezes(loadedAt)
			s.letters.Wait()
			if !s.cases[0].UserFreeze.Routed || !strings.Contains(logged.String(), "написал бы") {
				t.Fatalf("expired loaded freeze was not routed on first pass: routed=%t log=%s", s.cases[0].UserFreeze.Routed, logged.String())
			}
		})
	}
}

func TestLoadSeedsExistingWeeklyGrowthEpisode(t *testing.T) {
	a, _ := testIOApp(t)
	s := testIOService(t, a)
	now := time.Now()
	var cases []iowatch.Case
	for i := range 2 {
		at := now.Add(-8*24*time.Hour + time.Duration(i)*time.Hour)
		cases = append(cases, iowatch.Case{Start: at, End: at, DurMS: 3000})
	}
	for i := range 4 {
		at := now.Add(-time.Duration(i+1) * time.Hour)
		cases = append(cases, iowatch.Case{Start: at, End: at, DurMS: 3000})
	}
	if err := iowatch.SaveCases(s.path, cases); err != nil {
		t.Fatal(err)
	}
	s.load()
	if !s.growthAlertActive {
		t.Fatal("startup failed to seed an existing weekly growth episode")
	}
}

func TestWeeklyCountsIgnoreCasesOlderThanRetentionWindow(t *testing.T) {
	cfg := iowatch.Default()
	now := time.Now()
	s := &ioService{cases: []iowatch.Case{{Start: now.Add(-15 * 24 * time.Hour), End: now.Add(-15 * 24 * time.Hour), DurMS: 3000}}}
	if current, previous := s.weeklyCounts(cfg, now); current != 0 || previous != 0 {
		t.Fatalf("out-of-retention cases counted in weekly growth: current=%d previous=%d", current, previous)
	}
}

func TestWeeklyGrowthIgnoresIneligibleCase(t *testing.T) {
	a, _ := testIOApp(t)
	cfg := iowatch.Default()
	now := time.Now()
	s := &ioService{a: a, cfg: cfg, growthAlertActive: true, growthPath: filepath.Join(t.TempDir(), "growth")}
	ineligible := iowatch.Case{Start: now, End: now, DurMS: 3000, Quiet: true}
	s.checkWeeklyGrowth(&ineligible, cfg, now)
	if !s.growthAlertActive {
		t.Fatal("an ineligible case changed the active growth episode")
	}
}

func TestUserFreezeOverlapListExcludesOtherUserFreezes(t *testing.T) {
	at := time.Now()
	machine := iowatch.Case{Start: at.Add(time.Second), End: at.Add(2 * time.Second)}
	first := iowatch.Case{Start: at, End: at.Add(3 * time.Second), UserFreeze: &iowatch.UserFreeze{}}
	otherUser := iowatch.Case{Start: at.Add(time.Second / 2), End: at.Add(time.Second), UserFreeze: &iowatch.UserFreeze{}}
	s := &ioService{cases: []iowatch.Case{first, otherUser, machine}}
	s.refreshUserFreezeOverlapsFor(&s.cases[0])
	if len(s.cases[0].UserFreeze.Overlaps) != 1 || !s.cases[0].UserFreeze.Overlaps[0].Equal(machine.Start) {
		t.Fatalf("overlaps include non-machine episode: %v", s.cases[0].UserFreeze.Overlaps)
	}
}

func TestSeedRouteDoesNotQueueNightCasesForLaterTick(t *testing.T) {
	a, _ := testIOApp(t)
	var logged bytes.Buffer
	a.log = slog.New(slog.NewTextHandler(&logged, nil))
	s := testIOService(t, a)
	cfg := iowatch.Default()
	cfg.Mode, cfg.Lead = iowatch.ModeLog, "lead"
	s.cfg = cfg
	seedAt := time.Date(2026, 12, 9, 3, 1, 0, 0, time.Local)
	for i := range 6 {
		start := seedAt.Add(-5*time.Minute + time.Duration(i)*30*time.Second)
		s.cases = append(s.cases, iowatch.Case{Start: start, End: start.Add(3 * time.Second), DurMS: 3000,
			Culprits: &iowatch.Culprit{Main: "/system.slice/clickhouse.service", MainWrite: 10 << 20}})
	}
	s.owners = &ioOwnerFinder{units: map[string]string{"clickhouse.service": "clickhouse-master"}}
	s.seedRoute(cfg, seedAt)
	if pending := s.route.Pending(); pending != 0 {
		t.Fatalf("night cases entered a notification series during startup seed: pending=%d", pending)
	}
	s.act(s.route.Tick(seedAt.Add(10 * time.Minute)))
	s.letters.Wait()
	if len(s.tickets.queue) != 0 || strings.Contains(logged.String(), "to=") {
		t.Fatalf("night cases generated a startup notification: queue=%d log=%s", len(s.tickets.queue), logged.String())
	}
}

// Письмо о фризе ждало конца паузы лида, демон перезапустили: после паузы оно уходит один раз.
func TestSeedRouteKeepsPendingUserFreeze(t *testing.T) {
	a, _ := testIOApp(t)
	lead := liveNamed(t, a, "lead")["lead"]
	now := time.Now()
	cfg := iowatch.Default()
	cfg.Mode, cfg.Lead, cfg.SendAuth = iowatch.ModeAlert, "lead", false
	freeze := func(ago time.Duration) iowatch.Case {
		at := now.Add(-ago)
		return iowatch.Case{Start: at, End: at, DurMS: 3000, UserFreeze: &iowatch.UserFreeze{Routed: true}}
	}
	s := testIOService(t, a)
	s.cfg = cfg
	s.cases = []iowatch.Case{freeze(50 * time.Minute), freeze(time.Minute)} // о первом лиду писали, второй — в паузе
	s.seedRoute(cfg, now)
	if got := s.route.Pending(); got != 1 {
		t.Fatalf("ждут конца паузы: %d, want 1", got)
	}
	s.act(s.route.Tick(now.Add(5 * time.Minute)))
	s.letters.Wait()
	if len(lead) != 0 {
		t.Fatal("письмо до конца паузы")
	}
	for range 2 {
		s.act(s.route.Tick(now.Add(11 * time.Minute)))
		s.letters.Wait()
	}
	select {
	case msg := <-lead:
		if !strings.Contains(msg, "фриз") {
			t.Errorf("письмо %q", msg)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("письмо потеряно")
	}
	select {
	case msg := <-lead:
		t.Errorf("второе письмо: %q", msg)
	case <-time.After(100 * time.Millisecond):
	}
}

// Пауза лида кончилась, пока демон стоял: письмо уходит при запуске; кончилась до остановки — уже отправлено.
func TestSeedRouteSendsLetterDueWhileStopped(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct {
		name    string
		stopped time.Time
		pending int
	}{
		{"в простой", now.Add(-5 * time.Minute), 1},
		{"до остановки", now.Add(-30 * time.Second), 0},
	} {
		a, _ := testIOApp(t)
		s := testIOService(t, a)
		cfg := iowatch.Default()
		cfg.Mode, cfg.Lead = iowatch.ModeLog, "lead"
		s.cfg = cfg
		s.cover = iowatch.NewCoverer(iowatch.CoverRecord{Start: now.Add(-time.Hour), Spans: []iowatch.Span{{From: now.Add(-time.Hour), To: tc.stopped, Mode: iowatch.ModeLog}}}, now)
		for _, ago := range []time.Duration{61 * time.Minute, 6 * time.Minute} {
			at := now.Add(-ago)
			s.cases = append(s.cases, iowatch.Case{Start: at, End: at, DurMS: 3000, UserFreeze: &iowatch.UserFreeze{Routed: true}})
		}
		s.seedRoute(cfg, now)
		if got := s.route.Pending(); got != tc.pending {
			t.Errorf("%s: ждут письма %d, want %d", tc.name, got, tc.pending)
		}
		if got := len(s.route.Tick(now)); got != tc.pending {
			t.Errorf("%s: действий при запуске %d, want %d", tc.name, got, tc.pending)
		}
	}
}

// Демон остановили до срока маршрута случая: новый запуск маршрутит его один раз, отправленный прежде — не трогает.
func TestLoadRoutesCaseClosedBeforeStop(t *testing.T) {
	a, _ := testIOApp(t)
	lead := liveNamed(t, a, "lead")["lead"]
	day := time.Now().Add(-5 * time.Minute)
	cfg := iowatch.Default()
	cfg.Mode, cfg.Lead, cfg.SendAuth, cfg.DayStartHour = iowatch.ModeAlert, "lead", false, 0
	s := testIOService(t, a)
	s.cfg = cfg
	unsent, sent := alertCase(day, 12000), alertCase(day.Add(-3*time.Hour), 12000)
	sent.AlertRouted = true
	s.cases = []iowatch.Case{sent, unsent}
	now := unsent.End.Add(3 * time.Minute)
	markLoadedIORoutes(s.cases, now)
	s.seedRoute(cfg, now)
	s.owners = &ioOwnerFinder{}
	for range 2 {
		s.routeReadyMachineCases(now)
		s.letters.Wait()
	}
	select {
	case <-lead:
	case <-time.After(5 * time.Second):
		t.Fatal("письмо потеряно")
	}
	select {
	case msg := <-lead:
		t.Errorf("второе письмо: %q", msg)
	case <-time.After(100 * time.Millisecond):
	}
}

func TestMachineRouteDayThresholdAndNightSuppression(t *testing.T) {
	cfg := iowatch.Default()
	s := &ioService{}
	night := time.Date(2026, 12, 9, 2, 0, 0, 0, time.Local)
	if s.dayAlertable(&iowatch.Case{Start: night, DurMS: 3000}, cfg) {
		t.Fatal("3-second night case must remain report-only")
	}
	day := time.Date(2026, 12, 9, 10, 0, 0, 0, time.Local)
	if !s.dayAlertable(&iowatch.Case{Start: day, DurMS: 5000}, cfg) {
		t.Fatal("5-second day case must enter route")
	}
	if s.dayAlertable(&iowatch.Case{Start: day, DurMS: 4999}, cfg) {
		t.Fatal("case below day threshold entered route")
	}
	late := time.Date(2026, 12, 9, 20, 0, 0, 0, time.Local)
	ended := cfg
	ended.DayEndHour = 20
	if s.dayAlertable(&iowatch.Case{Start: late, DurMS: 5000}, ended) {
		t.Fatal("day window end must be exclusive")
	}
	if !s.dayAlertable(&iowatch.Case{Start: late.Add(3*time.Hour + 59*time.Minute), DurMS: 5000}, cfg) {
		t.Fatal("default day window must cover 23:59, when the user is at the machine")
	}
	if s.dayAlertable(&iowatch.Case{Start: time.Date(2026, 12, 9, 8, 59, 0, 0, time.Local), DurMS: 5000}, cfg) {
		t.Fatal("default day window must start at 09:00")
	}

	// Exercise the closed-case route: a 3s night event stays journal-only, while the 5s daytime event
	// reaches its owner's ticket queue.
	a, _ := testIOApp(t)
	var logged bytes.Buffer
	a.log = slog.New(slog.NewTextHandler(&logged, nil))
	routed := testIOService(t, a)
	cfg.Mode, cfg.Lead = iowatch.ModeAlert, "lead"
	routed.cfg = cfg
	routed.setRoute(cfg)
	routed.owners = &ioOwnerFinder{units: map[string]string{"clickhouse.service": "clickhouse-master"}}
	routed.closed(iowatch.Case{Start: night, End: night.Add(3 * time.Second), DurMS: 3000,
		Culprits: &iowatch.Culprit{Main: "/system.slice/clickhouse.service", MainWrite: 10 << 20}})
	if len(routed.tickets.queue) != 0 || strings.Contains(logged.String(), "to=clickhouse-master") {
		t.Fatalf("night machine case was routed: queue=%d log=%s", len(routed.tickets.queue), logged.String())
	}
	routed.closed(iowatch.Case{Start: day, End: day.Add(5 * time.Second), DurMS: 5000,
		Culprits: &iowatch.Culprit{Main: "/system.slice/clickhouse.service", MainWrite: 10 << 20}})
	routed.routeReadyMachineCases(day.Add(5*time.Second + userFreezeOverlapWindow))
	if len(routed.tickets.queue) != 1 {
		t.Fatalf("daytime threshold case did not create one ticket job: queue=%d log=%s", len(routed.tickets.queue), logged.String())
	}
}

func TestStartupDoesNotRouteHistoricalDayCase(t *testing.T) {
	a, _ := testIOApp(t)
	var logged bytes.Buffer
	a.log = slog.New(slog.NewTextHandler(&logged, nil))
	s := testIOService(t, a)
	cfg := iowatch.Default()
	cfg.Mode, cfg.Lead = iowatch.ModeLog, "lead"
	s.cfg = cfg
	s.cases = []iowatch.Case{{Start: time.Now().Add(-time.Hour), End: time.Now().Add(-time.Hour).Add(6 * time.Second), DurMS: 6000,
		Culprits: &iowatch.Culprit{Main: "/system.slice/clickhouse.service", MainWrite: 10 << 20}}}
	s.owners = &ioOwnerFinder{units: map[string]string{"clickhouse.service": "clickhouse-master"}}
	s.seedRoute(cfg, time.Now())
	if len(s.tickets.queue) != 0 || strings.Contains(logged.String(), "to=") {
		t.Fatalf("startup routed a historical daytime case: queue=%d log=%s", len(s.tickets.queue), logged.String())
	}
}

func TestWeeklyGrowthSendsOneLeadLetterAndSeedsExistingGrowth(t *testing.T) {
	a, _ := testIOApp(t)
	var logged bytes.Buffer
	a.log = slog.New(slog.NewTextHandler(&logged, nil))
	s := testIOService(t, a)
	cfg := iowatch.Default()
	cfg.Mode, cfg.Lead = iowatch.ModeLog, "lead"
	cfg.WeeklyGrowth = .5
	s.cfg = cfg
	s.growthPath = filepath.Join(t.TempDir(), "state", "io", "weekly-growth-alert")
	if err := os.MkdirAll(filepath.Dir(s.growthPath), 0o700); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.Local)
	// Existing counts are balanced; the new alert_min case crosses the configured growth threshold.
	s.cases = []iowatch.Case{
		{Start: now.Add(-8 * 24 * time.Hour), End: now.Add(-8 * 24 * time.Hour), DurMS: 3000},
		{Start: now.Add(-time.Hour), End: now.Add(-time.Hour), DurMS: 3000},
		{Start: now.Add(-30 * time.Minute), End: now.Add(-30 * time.Minute), DurMS: 3000},
	}
	s.checkWeeklyGrowth(&s.cases[1], cfg, now)
	if !s.growthAlertActive {
		t.Fatal("threshold crossing did not mark weekly notification")
	}
	s.letters.Wait()
	if got := logged.String(); !strings.Contains(got, "to=lead") || !strings.Contains(got, "2 случаев за 7 дней против 1") {
		t.Fatalf("growth letter missing counts: %s", got)
	}
	before := logged.Len()
	s.checkWeeklyGrowth(&s.cases[1], cfg, now)
	s.letters.Wait()
	if logged.Len() != before {
		t.Fatalf("more than one growth letter in the same episode: %s", logged.String())
	}
	// Falling below the threshold rearms a later distinct growth episode.
	s.cases = s.cases[:1]
	s.checkWeeklyGrowth(nil, cfg, now)
	if s.growthAlertActive {
		t.Fatal("growth episode stayed active after the rolling window fell below threshold")
	}
	s.cases = append(s.cases,
		iowatch.Case{Start: now.Add(-time.Minute), End: now.Add(-time.Minute), DurMS: 3000},
		iowatch.Case{Start: now.Add(-30 * time.Second), End: now.Add(-30 * time.Second), DurMS: 3000})
	s.checkWeeklyGrowth(&s.cases[len(s.cases)-1], cfg, now)
	s.letters.Wait()
	if got := strings.Count(logged.String(), "to=lead"); got != 2 {
		t.Fatalf("distinct growth episode sent %d lead letters, want 2: %s", got, logged.String())
	}

	seeded := &ioService{a: a, growthPath: filepath.Join(t.TempDir(), "growth"), cases: []iowatch.Case{
		{Start: now.Add(-8 * 24 * time.Hour), End: now.Add(-8 * 24 * time.Hour), DurMS: 3000},
		{Start: now.Add(-time.Hour), End: now.Add(-time.Hour), DurMS: 3000},
		{Start: now.Add(-30 * time.Minute), End: now.Add(-30 * time.Minute), DurMS: 3000},
	}}
	seeded.seedWeeklyGrowth(cfg, now)
	if !seeded.growthAlertActive {
		t.Fatal("existing weekly rise was not seeded at startup")
	}
	beforeSeeded := logged.Len()
	seeded.checkWeeklyGrowth(&seeded.cases[2], cfg, now)
	seeded.letters.Wait()
	if logged.Len() != beforeSeeded {
		t.Fatalf("restart repeated a historical growth letter: %s", logged.String())
	}
}

func TestWeeklyGrowthThresholdBoundary(t *testing.T) {
	if !weeklyGrowth(3, 2, 0.5) {
		t.Fatal("exactly 50% growth must meet the configured threshold")
	}
	if weeklyGrowth(2, 2, 0.5) || weeklyGrowth(2, 2, 0) {
		t.Fatal("a flat count must not count as growth")
	}
	if !weeklyGrowth(4, 2, 1) || weeklyGrowth(3, 2, 1) {
		t.Fatal("default threshold is 100% growth")
	}
}

// fakeTk — tk: ls отдаёт содержимое ls.json, остальные вызовы — строкой в calls.log (аргументы и stdin).
func fakeTk(t *testing.T, dir, lsJSON string) (tk, calls string) {
	t.Helper()
	tk, calls = filepath.Join(dir, "tk"), filepath.Join(dir, "calls.log")
	if err := os.WriteFile(filepath.Join(dir, "ls.json"), []byte(lsJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\nif [ \"$1\" = ls ]; then cat " + filepath.Join(dir, "ls.json") + "; exit 0; fi\n" +
		"echo \"$PWD|$*\" >> " + calls + "\nif [ \"$1\" = new ]; then cat >> " + calls + "; fi\n"
	if err := os.WriteFile(tk, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return tk, calls
}

func TestIOTicketerNewNoteAndNext(t *testing.T) {
	a, _ := testIOApp(t)
	proj := filepath.Join(a.home, "git", "dream")
	if err := os.MkdirAll(proj, 0o700); err != nil {
		t.Fatal(err)
	}
	c := ioroute.Case{Start: time.Now().Add(-time.Minute), End: time.Now(), DurMS: 3000, Owner: "dream-master", Class: "go", Text: "08.11 13:12:00, 3,0 с"}
	job := ioTicketJob{owner: "dream-master", class: "go", cases: []ioroute.Case{c}, lead: "lead"}
	tkr := &ioTicketer{a: a}
	cases := []struct {
		name, ls, want string
	}{
		{"нет тикета — новый", `[{"slug":"io-freeze-gopls","status":"открыт"}]`, proj + "|new io-freeze-go --prio MED --diff HUNT --by aguard"},
		{"открыт — заметка", `[{"slug":"io-freeze-go","status":"в работе"}]`, proj + "|note io-freeze-go aguard io: ещё 1: 08.11 13:12:00, 3,0 с; --by aguard"},
		{"закрыт — следующий номер со ссылкой", `[{"slug":"io-freeze-go","status":"готово"},{"slug":"io-freeze-go-2","status":"отклонён"}]`,
			proj + "|new io-freeze-go-3 --prio MED"},
	}
	for _, tc := range cases {
		dir := t.TempDir()
		job.tk, _ = fakeTk(t, dir, tc.ls)
		if err := tkr.apply(context.Background(), job); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		b, err := os.ReadFile(filepath.Join(dir, "calls.log"))
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if !strings.Contains(string(b), tc.want) {
			t.Fatalf("%s: вызовы\n%s\nнет %q", tc.name, b, tc.want)
		}
		if strings.Contains(tc.name, "закрыт") && !strings.Contains(string(b), "Прежний тикет класса: io-freeze-go-2") {
			t.Fatalf("%s: нет ссылки на прежний:\n%s", tc.name, b)
		}
		// Приёмка без окна наблюдения (пользователь 18.11, tl 17c958f7:893): закрыть сразу после проверенной правки.
		if strings.Contains(tc.want, "|new ") && (!strings.Contains(string(b), "тикет закрывается сразу") || strings.Contains(string(b), "неделю после правки")) {
			t.Fatalf("%s: приёмка с окном наблюдения:\n%s", tc.name, b)
		}
	}
}

// Повтор класса после закрытия считается по началу случая (лид 18.11 11:54, io-freeze-rg-3): случай, начавшийся до
// закрытия прежнего тикета, разобран в нём — нового тикета нет; начавшийся после — новый тикет только с ним.
// Время закрытия — из журнала, не из поздней заметки.
func TestIOTicketerOldSeriesAfterClose(t *testing.T) {
	journal := "# x\n\nСтатус: готово\n\n## Журнал\n- 2026-11-18 10:09 открыт — aguard\n- 2026-11-18 11:00 note — aguard: 10:39\n" +
		"- 2026-11-18 11:21 готово — lead: правка\n- 2026-11-18 11:40 note — lead: поздняя заметка\n"
	at := func(hm string) time.Time {
		tm, err := time.ParseInLocation("2006-01-02 15:04:05", "2026-11-18 "+hm, time.Local)
		if err != nil {
			t.Fatal(err)
		}
		return tm
	}
	old := ioroute.Case{Start: at("10:39:39"), End: at("10:49:45"), DurMS: 606000, Class: "rg", Text: "18.11 10:39:39 старый"}
	edge := ioroute.Case{Start: at("11:21:00"), End: at("11:21:05"), DurMS: 5000, Class: "rg", Text: "18.11 11:21:00 на минуте закрытия"}
	// Начался за секунду до минуты закрытия и кончился после — старая серия: граница по началу, не по концу.
	straddle := ioroute.Case{Start: at("11:20:59"), End: at("11:23:00"), DurMS: 121000, Class: "rg", Text: "18.11 11:20:59 через закрытие"}
	late := ioroute.Case{Start: at("11:30:00"), End: at("11:30:05"), DurMS: 5000, Class: "rg", Text: "18.11 11:30:00 после закрытия, до поздней заметки"}
	ls := `[{"slug":"io-freeze-rg","status":"готово"},{"slug":"io-freeze-rg-2","status":"готово","path":"docs/tasks/rg-2.md"}]`
	started := `started="2026-11-18 10:39:39, 2026-11-18 11:20:59"`
	for _, tc := range []struct {
		name  string
		cases []ioroute.Case
		want  []string // в вызовах; nil — вызовов нет
		not   []string
		log   string // в строке журнала демона «находки старой серии»; "" — строки нет
		oldN  int64  // учёт ticket_old_series: число отсеянных; 0 — записи нет
		newN  int64  // учёт ticket_new: случаев в новом тикете
		more  int    // ранних сверх показанных и начало первого и последнего из них
		from  string
		to    string
	}{
		{"только старые — без тикета", []ioroute.Case{old, straddle}, nil, nil, started + " fresh=0", 2, 0, 0, "", ""},
		{"старые и новые — новый тикет без старых", []ioroute.Case{old, straddle, edge, late},
			[]string{"|new io-freeze-rg-3", "Прежний тикет класса: io-freeze-rg-2", edge.Text, late.Text}, []string{old.Text, straddle.Text},
			started + " fresh=2", 2, 2, 0, "", ""},
		{"только новые — строки старой серии нет", []ioroute.Case{edge, late},
			[]string{"|new io-freeze-rg-3", edge.Text, late.Text}, nil, "", 0, 2, 0, "", ""},
		{"ранние все после закрытия — точное число", []ioroute.Case{late},
			[]string{"|new io-freeze-rg-3", "и ещё 3 раньше"}, []string{"до 3"}, "", 0, 4, 3, "11:25:00", "11:28:00"},
		{"ранние через закрытие — число как верхняя граница", []ioroute.Case{late},
			[]string{"|new io-freeze-rg-3", "и ещё до 3 раньше"}, nil, "", 0, 4, 3, "11:00:00", "11:28:00"},
		{"ранние все до закрытия — не в счёт", []ioroute.Case{late},
			[]string{"|new io-freeze-rg-3", late.Text}, []string{"раньше"}, "", 0, 1, 3, "10:00:00", "11:10:00"},
	} {
		a, _ := testIOApp(t)
		var logBuf bytes.Buffer
		a.log = slog.New(slog.NewTextHandler(&logBuf, nil))
		proj := filepath.Join(a.home, "git", "dream")
		if err := os.MkdirAll(filepath.Join(proj, "docs", "tasks"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(proj, "docs", "tasks", "rg-2.md"), []byte(journal), 0o600); err != nil {
			t.Fatal(err)
		}
		tkr := &ioTicketer{a: a}
		dir := t.TempDir()
		tk, calls := fakeTk(t, dir, ls)
		job := ioTicketJob{owner: "dream-master", class: "rg", cases: tc.cases, tk: tk, lead: "lead", more: tc.more}
		if tc.more > 0 {
			job.moreFrom, job.moreTo = at(tc.from), at(tc.to)
		}
		if err := tkr.apply(context.Background(), job); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		assertOldSeriesAccounting(t, a, logBuf.String(), tc.name, tc.log, tc.oldN, tc.newN)
		assertTkCalls(t, tc.name, calls, tc.want, tc.not)
	}
}

func TestTicketClosedAt(t *testing.T) {
	dir := t.TempDir()
	write := func(name, s string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	// Переоткрыт и снова закрыт — последняя строка закрытия; «отклонён» и «перенесён» — тоже закрытие.
	p := write("a.md", "- 2026-11-18 09:00 открыт — x\n- 2026-11-18 10:00 готово — x\n- 2026-11-18 10:30 в работе — y\n- 2026-11-18 12:05 отклонён — z: дубль\n- 2026-11-18 13:00 note — z\n")
	got, body, ok, err := ticketClosedAt(p)
	if want := time.Date(2026, 11, 18, 12, 5, 0, 0, time.Local); !ok || err != nil || !got.Equal(want) {
		t.Errorf("закрытие %v %v %v, ждали %v", got, ok, err, want)
	}
	// Текст — до последней строки закрытия: поздняя заметка (13:00) в разборе не участвовала.
	if want := "- 2026-11-18 09:00 открыт — x\n- 2026-11-18 10:00 готово — x\n- 2026-11-18 10:30 в работе — y\n"; body != want {
		t.Errorf("текст до закрытия %q, ждали %q", body, want)
	}
	if _, _, ok, err := ticketClosedAt(write("b.md", "- 2026-11-18 10:00 открыт — x\n- 2026-11-18 10:01 note — x: готово\n")); ok || err != nil {
		t.Errorf("без строки закрытия — нет времени и ошибки: %v %v", ok, err)
	}
	if _, _, ok, err := ticketClosedAt(filepath.Join(dir, "нет.md")); ok || err != nil {
		t.Errorf("нет файла — нет времени и ошибки: %v %v", ok, err)
	}
	if _, _, ok, err := ticketClosedAt(dir); ok || err == nil { // папка вместо файла: ошибка чтения не прячется
		t.Errorf("ошибка чтения: %v %v", ok, err)
	}
	if _, _, ok, err := ticketClosedAt(write("d.md", "- 2026-13-40 10:00 готово — x\n")); ok || err == nil {
		t.Errorf("невозможная дата закрытия — ошибка: %v %v", ok, err)
	}
	if got, _, ok, err := ticketClosedAt(write("c.md", "- 2026-11-18 09:00 перенесён — x\n")); !ok || err != nil || got.Hour() != 9 {
		t.Errorf("перенесён: %v %v %v", got, ok, err)
	}
}

// Папки хозяина нет — тикет лиду в домашней папке с именем хозяина.
func TestIOTicketerUnknownOwnerToLead(t *testing.T) {
	a, _ := testIOApp(t)
	dir := t.TempDir()
	tk, calls := fakeTk(t, dir, `[]`)
	c := ioroute.Case{Start: time.Now(), End: time.Now(), DurMS: 3000, Owner: "nobody-master", Class: "go", Text: "x"}
	tkr := &ioTicketer{a: a}
	if err := tkr.apply(context.Background(), ioTicketJob{owner: "nobody-master", class: "go", cases: []ioroute.Case{c}, tk: tk, lead: "lead"}); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(calls)
	if !strings.Contains(string(b), a.home+"|new io-freeze-go") || !strings.Contains(string(b), "Папка хозяина не найдена — тикет лиду: lead (за nobody-master)") {
		t.Fatalf("лиду: %s", b)
	}
}

// Демон остановили на незаведённых тикетах (tk new упал, завис, ещё в очереди): новый запуск заводит все, следующий — ничего.
func TestIOTicketerKeepsTicketsOverRestart(t *testing.T) {
	a, _ := testIOApp(t)
	var logged ticketTestLogBuffer
	a.log = slog.New(slog.NewTextHandler(&logged, nil))
	bin, dir := t.TempDir(), filepath.Join(t.TempDir(), "tickets")
	tk, calls := fakeTk(t, bin, "сломан")
	start := func() (tkr *ioTicketer, stop func()) {
		ctx, cancel := context.WithCancel(context.Background())
		tkr = &ioTicketer{a: a, dir: dir, queue: make(chan ioTicketJob, 4)}
		done := make(chan struct{})
		go func() { defer close(done); tkr.run(ctx) }()
		return tkr, func() { cancel(); <-done }
	}
	until := func(what string, ok func() bool) {
		t.Helper()
		for deadline := time.Now().Add(5 * time.Second); !ok(); time.Sleep(time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("не дождался: %s; журнал: %s", what, logged.String())
			}
		}
	}
	files := func() int {
		names, err := filepath.Glob(filepath.Join(dir, "*"))
		if err != nil {
			t.Fatal(err)
		}
		return len(names)
	}
	job := func(class string) ioTicketJob {
		now := time.Now()
		return ioTicketJob{class: class, why: ioroute.WhyOffline, tk: tk, lead: "lead",
			cases: []ioroute.Case{{Start: now, End: now, DurMS: 3000, Class: class, Text: "случай " + class}}}
	}
	tkr, stop := start()
	tkr.add(job("first"))
	until("отказ tk", func() bool { return strings.Contains(logged.String(), "тикет о фризе") })
	stop()
	// tk new висит на первом — второй уже в файле: снятие демона (SIGKILL) его не теряет
	inNew := filepath.Join(bin, "in-new")
	if err := os.WriteFile(tk, []byte("#!/bin/sh\nif [ \"$1\" = ls ]; then echo '[]'; exit 0; fi\nif [ \"$1\" = new ]; then : > "+inNew+"; fi\nexec sleep 60\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	tkr, stop = start()
	tkr.add(job("second"))
	until("tk new начат", func() bool { _, err := os.Stat(inNew); return err == nil })
	until("оба тикета в файлах", func() bool { return files() == 2 })
	stop()
	if got := files(); got != 2 {
		t.Fatalf("после прерванного tk new файлов %d, want 2", got)
	}
	tkr.add(job("third"))
	tkr.drain()
	if got := files(); got != 3 {
		t.Fatalf("файлов незаведённых тикетов %d, want 3", got)
	}
	fakeTk(t, bin, "[]")
	_, stop = start()
	until("тикеты после перезапуска", func() bool { return files() == 0 })
	stop()
	b, err := os.ReadFile(calls)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"|new io-freeze-first ", "случай first", "хозяин не был в сети", "|new io-freeze-second ", "случай second", "случай third"} {
		if strings.Count(string(b), want) == 0 {
			t.Errorf("нет %q: %s", want, b)
		}
	}
	if got := strings.Count(string(b), "|new "); got != 3 {
		t.Errorf("тикетов %d, want 3", got)
	}
	if got := tkr.saved(); len(got) != 0 {
		t.Errorf("следующий запуск завёл бы %d", len(got))
	}
}

func TestTicketClassAndSlugN(t *testing.T) {
	for in, want := range map[string]string{"adream.service": "adream", "com.google.Chrome": "com-google-chrome", "tab(2164408).scope": "tab",
		"plocate-updatedb": "plocate-updatedb", "": "", "dream-evals-1525968.scope": "dream-evals", "docker-99b2d0ff9fc9": "docker",
		"worker-io-3346494.scope": "worker-io", "session-c836.scope": "session-c836", "go": "go", "sc2-replay-sort.service": "sc2-replay-sort"} {
		if got := ioroute.TicketClass(in); got != want {
			t.Errorf("TicketClass(%q) = %q, want %q", in, got, want)
		}
	}
	for slug, want := range map[string]int{"io-freeze-go": 1, "io-freeze-go-2": 2, "io-freeze-gopls": 0, "io-freeze-go-x": 0, "io-freeze-go-1": 0} {
		n, ok := classSlugN(slug, "io-freeze-go")
		if ok != (want > 0) || ok && n != want {
			t.Errorf("classSlugN(%q) = %d %v, want %d", slug, n, ok, want)
		}
	}
}

func TestIOBlameMainDeterminesRouteOwnerAndWaitingIsNotAlertable(t *testing.T) {
	o := &ioOwnerFinder{units: map[string]string{"adream.service": "adream-master"}}
	for _, tc := range []struct {
		name, main, owner, proc string
		waiting                 bool
	}{
		{"writeback preserves normal agent session route", "/user.slice/user-1000.slice/user@1000.service/agents.slice/agent-dream-master-1.scope", "dream-master", "writer(1)", false},
		{"idle device follows waiting service", "/system.slice/adream.service", "adream-master", "", true},
		{"desktop cgroup is not itself an owner", "/user.slice/user-1000.slice/user@1000.service/app.slice/app-com.google.Chrome@123.service", "", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := iowatch.Case{Start: time.Now().Add(-time.Minute), End: time.Now(), DurMS: 3000, Waiting: tc.waiting,
				Culprits: &iowatch.Culprit{Main: tc.main, MainProc: tc.proc, ProcessDetails: map[string]iowatch.ProcessDetails{"writer(1)": {Cmdline: "writer", CWD: "/home/u/.cache/claude-tmp/claude-1000/-home-u-git-dream/12345678-1234-1234-1234-123456789012/scratchpad/x"}}}}
			o.home = "/home/u"
			o.sessions = func(id string) (string, error) {
				if id == "12345678-1234-1234-1234-123456789012" {
					return "dream-master", nil
				}
				return "", nil
			}
			rc, err := o.routeCase(&c)
			if err != nil || rc.Owner != tc.owner {
				t.Fatalf("маршрут: %+v %v, want owner %s", rc, err, tc.owner)
			}
			if tc.waiting && alertable(&c, iowatch.Default()) {
				t.Fatal("локальное ожидание ушло в маршрут фриза")
			}
		})
	}
}

func TestIOStoredCgroupNameRoutesToLead(t *testing.T) {
	dir := t.TempDir()
	writeIOFile(t, filepath.Join(dir, "J", "job.json"), `{"id":"J","master":"worker-master","unit":"worker-J"}`)
	o := &ioOwnerFinder{units: map[string]string{"adream.service": "adream-master"},
		jobs: &cpuwatch.Jobs{Dir: dir, Units: []string{t.TempDir()}}, tools: map[string]string{"rsync": "tool-master"}}
	defaults := iowatch.Default()
	cfg := defaults.Route()
	now := time.Now()
	for _, name := range []string{"adream.service", "worker-J.service", "graft-heavy-1.scope", "session-c492.scope"} {
		t.Run(name, func(t *testing.T) {
			c := iowatch.Case{Start: now.Add(-cfg.UrgentMin), End: now, DurMS: cfg.UrgentMin.Milliseconds(),
				Culprits: &iowatch.Culprit{Main: name, MainProc: "rsync(1)", GraftKind: "dream:exec:rsync"}}
			if name == "session-c492.scope" {
				c.Sudo = &iowatch.SudoInfo{Owner: "sudo-master"}
			}
			rc, err := o.routeCase(&c)
			if err != nil || rc.Class != "unknown" || !rc.Generic || rc.Owner != "" || rc.TicketOwner != "" || !strings.Contains(rc.Text, name) {
				t.Fatalf("route = %+v, err = %v", rc, err)
			}
			if c.Sudo != nil && (!strings.Contains(rc.Text, "хозяин не установлен") || strings.Contains(rc.Text, c.Sudo.Owner)) {
				t.Fatalf("stored sudo owner leaked into route text: %s", rc.Text)
			}
			acts := ioroute.New(cfg).Route(rc, func(string) bool { return true })
			if len(acts) != 1 || acts[0].Kind != ioroute.Letter || acts[0].To != cfg.Lead || acts[0].Why != ioroute.WhyNoOwner {
				t.Fatalf("actions = %+v", acts)
			}
		})
	}
}

func TestIOStoredLeafRequiresMainProcess(t *testing.T) {
	const leaf = "rsync(4059998)"
	o := &ioOwnerFinder{home: "/home/u", tools: map[string]string{"rsync": "tool-master"}, pathOwners: &disk.Owners{
		Lead: "lead", Table: map[string]string{"/home/u/git/writer": "writer-master"},
	}}
	c := iowatch.Case{Culprits: &iowatch.Culprit{Main: "/system.slice/postgresql.service", MainLeafProc: leaf,
		ProcessDetails: map[string]iowatch.ProcessDetails{leaf: {Cmdline: "/usr/bin/rsync", CWD: "/home/u/git/writer"}},
	}}
	path := filepath.Join(t.TempDir(), "cases.jsonl")
	if err := iowatch.SaveCases(path, []iowatch.Case{c}); err != nil {
		t.Fatal(err)
	}
	cases, err := iowatch.LoadCases(path)
	if err != nil {
		t.Fatal(err)
	}
	rc, err := o.routeCase(&cases[0])
	if err != nil || rc.Owner != "" || rc.TicketOwner != "" || rc.Class != "postgresql" {
		t.Errorf("orphan leaf route = %+v, err = %v", rc, err)
	}
	cases[0].Culprits.MainProc = "bash(1)"
	rc, err = o.routeCase(&cases[0])
	if err != nil || rc.Owner != "writer-master" || rc.TicketOwner != "tool-master" || rc.Class != "rsync" {
		t.Errorf("leaf with main process route = %+v, err = %v", rc, err)
	}
}

func TestIOStoredGraftParentsRequireFullPath(t *testing.T) {
	dir := t.TempDir()
	writeIOFile(t, filepath.Join(dir, "J", "job.json"), `{"id":"J","master":"foreign-worker-master","unit":"worker-J"}`)
	o := &ioOwnerFinder{jobs: &cpuwatch.Jobs{Dir: dir, Units: []string{t.TempDir()}}}
	c := iowatch.Case{Culprits: &iowatch.Culprit{Main: "/user.slice/graft-heavy-1.scope", ParentChain: []iowatch.Process{
		{Cgroup: "agent-foreign-1.scope"},
		{Cgroup: "worker-J.service"},
		{Cgroup: "/user.slice/user-1000.slice/user@1000.service/agents.slice/agent-local-2.scope"},
	}}}
	rc, err := o.routeCase(&c)
	if err != nil || rc.Owner != "local" {
		t.Fatalf("route = %+v, err = %v; want owner local", rc, err)
	}
}

func TestIOToolOwnerOverridesSessionOwner(t *testing.T) {
	main := "/user.slice/user-1000.slice/user@1000.service/agents.slice/agent-shop-master-123.scope"
	c := iowatch.Case{Culprits: &iowatch.Culprit{Main: main, MainProc: "tl(474531)"}}
	for _, tc := range []struct {
		name, wantOwner, wantTicketOwner string
		tools                            map[string]string
	}{
		{"tool configured", "shop-master", "akit-master", map[string]string{"tl": "akit-master"}},
		{"tool absent", "shop-master", "", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := &ioOwnerFinder{tools: tc.tools}
			rc, err := o.routeCase(&c)
			if err != nil || rc.Owner != tc.wantOwner || rc.TicketOwner != tc.wantTicketOwner || rc.Class != "tl" || rc.Generic {
				t.Fatalf("route: %+v %v, want owner=%s ticket_owner=%s class=tl generic=false", rc, err, tc.wantOwner, tc.wantTicketOwner)
			}
		})
	}
}

func TestIOWorkerOwnerFallsBackToJobOwnerWithoutMasterSession(t *testing.T) {
	a, _ := testIOApp(t)
	project := filepath.Join(a.home, "git", "existing")
	if err := os.MkdirAll(project, 0o700); err != nil {
		t.Fatal(err)
	}
	writeIOFile(t, filepath.Join(a.home, ".config", "cl", "names.tsv"), project+"\texisting-master\n")
	cfg := iowatch.Default()
	cfg.Lead = "lead"
	cfg.Tools = map[string]string{"podman": "akit-master"}
	main := "/user.slice/user-1000.slice/user@1000.service/agents.slice/worker-job-J.service"
	for _, tc := range []struct{ master, want string }{
		{"measure-dir-master", "launcher-master"},
		{"existing-master", "existing-master"},
	} {
		jobDir := filepath.Join(a.home, ".local", "state", "worker")
		writeIOFile(t, filepath.Join(jobDir, "J", "job.json"), `{"id":"J","master":"`+tc.master+`","owner":{"name":"launcher-master"}}`)
		o := a.ioOwners(&cfg)
		if o.tools["podman"] != "akit-master" {
			t.Fatalf("ioOwners не взял cfg.Tools: %v", o.tools)
		}
		c := iowatch.Case{Culprits: &iowatch.Culprit{Main: main, MainProc: "codex(1)", MainLeafProc: "podman(2)"}}
		rc, err := o.routeCase(&c)
		if err != nil || rc.Owner != tc.want || rc.TicketOwner != "akit-master" || rc.Class != "podman" || rc.Generic {
			t.Fatalf("master %s: route %+v, err=%v, want owner=%s ticket_owner=akit-master class=podman generic=false", tc.master, rc, err, tc.want)
		}
	}
}

func TestIOToolOwnerInTemporaryScope(t *testing.T) {
	o := &ioOwnerFinder{home: "/home/u", table: map[string]string{}}
	o.tools = map[string]string{"tl": "akit-master"}
	c := iowatch.Case{Culprits: &iowatch.Culprit{
		Main:     "/user.slice/user-1000.slice/user@1000.service/app.slice/run-p123-i456.scope",
		MainProc: "tl(7)", ProcessDetails: map[string]iowatch.ProcessDetails{
			"tl(7)": {Cmdline: "tl", CWD: "/home/u/git/store"},
		},
	}}
	rc, err := o.routeCase(&c)
	if err != nil || rc.Owner != "store-master" || rc.TicketOwner != "akit-master" || rc.Class != "tl" || rc.Generic {
		t.Fatalf("временный scope: %+v %v", rc, err)
	}
}

func TestIOToolOwnerSessionScopeUsesOwnerTicketWording(t *testing.T) {
	c := ioroute.Case{Owner: "akit-master", TicketOwner: "akit-master"}
	act := ioroute.Action{Why: ioroute.WhyVictim, Cases: []ioroute.Case{c}}
	got := ioRouteLetter(act, nil, 0, nil)
	if !strings.Contains(got, "ему тикет") || strings.Contains(got, "тикет — владельцу инструмента akit-master") {
		t.Fatalf("письмо при Owner == TicketOwner: %q", got)
	}
}

func TestIORouteNoOwnerLetterNamesToolTicketRecipient(t *testing.T) {
	withTool := ioroute.Action{Why: ioroute.WhyNoOwner, Cases: []ioroute.Case{{TicketOwner: "akit-master"}}}
	got := ioRouteLetter(withTool, nil, 0, nil)
	want := "aguard io: вред сейчас, хозяина виновника нет; тикет — владельцу инструмента akit-master."
	if got != want {
		t.Fatalf("письмо без хозяина не назвало владельца тикета: %q", got)
	}
	withoutTool := ioroute.Action{Why: ioroute.WhyNoOwner, Cases: []ioroute.Case{{}}}
	if got, want := ioRouteLetter(withoutTool, nil, 0, nil), "aguard io: вред сейчас, хозяина виновника нет."; got != want {
		t.Fatalf("письмо без владельца инструмента изменилось: %q, want %q", got, want)
	}
}

func TestIOWorkerOwnerCachesSessionDirectoryCheck(t *testing.T) {
	dir := t.TempDir()
	jobDir := filepath.Join(dir, "J")
	if err := os.MkdirAll(jobDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(jobDir, "job.json"), []byte(`{"id":"J","master":"akit-master","owner":{"name":"launcher-master"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	checks := 0
	o := &ioOwnerFinder{jobs: &cpuwatch.Jobs{Dir: dir}, sessionExists: func(name string) bool {
		checks++
		return name == "akit-master"
	}}
	for i := range 2 {
		owner, err := o.workerOwner("worker-job-J.service")
		if err != nil || owner != "akit-master" {
			t.Fatalf("случай %d: owner=%q err=%v", i, owner, err)
		}
	}
	if checks != 1 {
		t.Fatalf("папка сессии проверена %d раз, want 1", checks)
	}
}

func TestIOClaudeVersionWithoutLeafUsesClaudeClass(t *testing.T) {
	main := "/user.slice/user-1000.slice/user@1000.service/agents.slice/agent-shop-master-123.scope"
	c := iowatch.Case{Culprits: &iowatch.Culprit{Main: main, MainProc: "2.1.328(485370)"}}
	rc, err := (&ioOwnerFinder{}).routeCase(&c)
	if err != nil || rc.Owner != "shop-master" || rc.Class != "claude" || rc.Generic {
		t.Fatalf("версия comm Claude Code: %+v %v", rc, err)
	}
}

func TestIORouteLetterNamesToolTicketOwner(t *testing.T) {
	for _, tc := range []struct {
		why  ioroute.Why
		want string
	}{
		{ioroute.WhyOffline, "хозяин shop-master не в сети — тебе; тикет — владельцу инструмента akit-master"},
		{ioroute.WhyVictim, "может быть жертвой вытеснения, тикет — владельцу инструмента akit-master, письмо тебе"},
	} {
		act := ioroute.Action{Why: tc.why, Cases: []ioroute.Case{{Owner: "shop-master", TicketOwner: "akit-master"}}}
		if got := ioRouteLetter(act, nil, 0, nil); !strings.Contains(got, tc.want) {
			t.Errorf("причина %s: письмо %q не содержит %q", tc.why, got, tc.want)
		}
	}
}

// Хозяин временного scope (проба через systemd-run) — по scratchpad сессии в cmdline главного процесса: живая сессия с
// этим SessionID, иначе мастер проекта по ключу; без scratchpad — по cwd.
func TestIOOwnerByProcess(t *testing.T) {
	home := "/home/u"
	o := &ioOwnerFinder{home: home, table: map[string]string{home: "lead"}, sessions: func(id string) (string, error) {
		if id == "381a85bb-1bde-458a-bed8-2cd4785b78a6" {
			return "dream-master", nil
		}
		return "", nil
	}}
	cmd := "fuse-overlayfs -o lowerdir=/home/u/.cache/claude-tmp/claude-1000/-home-u-git-dream/381a85bb-1bde-458a-bed8-2cd4785b78a6/scratchpad/x"
	for _, tc := range []struct {
		d    iowatch.ProcessDetails
		want string
	}{
		{iowatch.ProcessDetails{Cmdline: cmd, CWD: "/"}, "dream-master"},
		{iowatch.ProcessDetails{Cmdline: strings.ReplaceAll(cmd, "381a85bb", "00000000"), CWD: "/"}, "dream-master"},
		{iowatch.ProcessDetails{Cmdline: "/home/u/.cache/claude-tmp/claude-1000/-home-u-git-aiarena-web/00000000-1bde-458a-bed8-2cd4785b78a6/", CWD: "/"}, "aiarena-web-master"},
		{iowatch.ProcessDetails{Cmdline: "rg x", CWD: "/home/u/work/proj/sub"}, ""},
		{iowatch.ProcessDetails{Cmdline: "rg x", CWD: "/home/u/work/proj"}, "proj-master"},
		{iowatch.ProcessDetails{Cmdline: "chrome", CWD: "/home/u/"}, ""}, // ~ — программы рабочего стола, не лид
		{iowatch.ProcessDetails{}, ""},
	} {
		got, err := o.byProcess(tc.d)
		if err != nil || got != tc.want {
			t.Errorf("%+v: %q %v, want %q", tc.d, got, err, tc.want)
		}
	}
	// Фриз пробы 08.11 13:12:52: чтение 387 МБ при подкачке машины 864 + 721 страниц (~6 МБ) — чтение файлов,
	// главная — виновник: письмо хозяину, лиду ничего (пользователь 08.11, сужение правила 03.11).
	c := iowatch.Case{Start: time.Now().Add(-12600 * time.Millisecond), End: time.Now(), DurMS: 12600, SwapIn: 864, Majflt: 721,
		Culprits: &iowatch.Culprit{
			Main: "/user.slice/user-1000.slice/user@1000.service/app.slice/run-p2016228-i69065841.scope", MainRead: 387 << 20,
			MainProc: "fuse-overlayfs(2016008)", ProcessDetails: map[string]iowatch.ProcessDetails{"fuse-overlayfs(2016008)": {Cmdline: cmd, CWD: "/"}}}}
	rc, err := o.routeCase(&c)
	if err != nil || rc.Owner != "dream-master" || rc.Victim || rc.Class != "fuse-overlayfs" {
		t.Fatalf("run-p scope: %+v %v", rc, err)
	}
	def := iowatch.Default()
	acts := ioroute.New(def.Route()).Route(rc, func(s string) bool { return s == "dream-master" || s == "lead" })
	if len(acts) != 1 || acts[0].Kind != ioroute.Letter || acts[0].To != "dream-master" || acts[0].Why != ioroute.WhyUrgent {
		t.Fatalf("фриз пробы 13:12: %+v", acts)
	}
	// Подкачка — половина чтения и больше: возможная жертва; меньше половины — виновник.
	for _, tc := range []struct {
		pages  int64
		victim bool
	}{{(387 << 20) / 2 / 4096, true}, {(387<<20)/2/4096 - 1, false}} {
		c.SwapIn, c.Majflt = tc.pages, 0
		if rc, err := o.routeCase(&c); err != nil || rc.Victim != tc.victim {
			t.Errorf("подкачка %d стр: Victim %v %v, want %v", tc.pages, rc.Victim, err, tc.victim)
		}
	}
	c.SwapIn, c.Culprits.MainWrite = 1<<20, 388<<20 // пишет больше, чем читает — не жертва при любой подкачке
	if rc, _ := o.routeCase(&c); rc.Victim {
		t.Errorf("пишущая главная — жертва: %+v", rc)
	}
}

func TestIOOwnerGraftHeavyPriority(t *testing.T) {
	a, _ := testIOApp(t)
	repo := filepath.Join(a.home, "git", "dream")
	if err := os.MkdirAll(repo, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(a.home, ".config", "cl"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(a.home, ".config", "cl", "names.tsv"), []byte("~/git\tgit-master\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := iowatch.Default()
	cfg.Lead = "lead"
	o := a.ioOwners(&cfg)
	const main = "/user.slice/user-1000.slice/user@1000.service/app.slice/app-graft.slice/graft-heavy-4018124.scope"
	parentSession := iowatch.Process{PID: 50, PPID: 60, Comm: "bash", Cgroup: "/user.slice/user-1000.slice/user@1000.service/agents.slice/agent-other-master-12.scope"}
	parentWorker := iowatch.Process{PID: 70, PPID: 1, Comm: "worker", Cgroup: "/user.slice/user-1000.slice/user@1000.service/agents.slice/worker-job-J.service"}
	jobDir := filepath.Join(a.home, ".local", "state", "worker", "J")
	if err := os.MkdirAll(jobDir, 0o700); err != nil {
		t.Fatal(err)
	}
	writeIOFile(t, filepath.Join(jobDir, "job.json"), `{"id":"J","master":"worker-master"}`)
	// Случай 21.11 10:05:40: graft heavy запущен из timeout 55m bash … в scope сессии, выше цепочка уходит в systemd --user.
	detached := []iowatch.Process{
		{PID: 3890701, PPID: 3890696, Comm: "bash", Cgroup: "/user.slice/user-1000.slice/user@1000.service/agents.slice/agent-akit-master-1332071.scope"},
		{PID: 3890696, PPID: 3431, Comm: "timeout", Cgroup: "/user.slice/user-1000.slice/user@1000.service/agents.slice/agent-akit-master-1332071.scope"},
		{PID: 3431, PPID: 1, Comm: "systemd", Cgroup: "/user.slice/user-1000.slice/user@1000.service/init.scope"},
	}
	worktree := filepath.Join(a.home, ".cache", "worktrees", "dream", "user-word-cache")
	if err := os.MkdirAll(filepath.Join(worktree, "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	writeIOFile(t, filepath.Join(worktree, ".git"), "gitdir: "+filepath.Join(repo, ".git", "worktrees", "user-word-cache")+"\n")
	notWorktree := filepath.Join(a.home, ".cache", "worktrees", "dream", "plain")
	if err := os.MkdirAll(notWorktree, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, kind, cwd, want string
		chain                 []iowatch.Process
	}{
		{name: "repo from real graft kind without table row wins", kind: "dream:exec:user-word", chain: []iowatch.Process{parentSession}, want: "dream-master"},
		{name: "missing repo directory continues to parent", kind: "shop:test-unit", chain: []iowatch.Process{parentSession}, want: "other-master"},
		{name: "home-name repo without directory continues to parent", kind: "aisee:exec:user-word", chain: []iowatch.Process{parentSession}, want: "other-master"},
		{name: "slash kind falls back to Claude parent", kind: "/:exec:user-word", chain: []iowatch.Process{parentSession}, want: "other-master"},
		{name: "slash kind finds worker parent", kind: "/:exec:user-word", chain: []iowatch.Process{parentWorker}, want: "worker-master"},
		{name: "no kind or parent uses byProcess", cwd: repo, want: "dream-master"},
		{name: "detached parent chain up to systemd finds session scope", kind: "akit:exec:bash", chain: detached, want: "akit-master"},
		{name: "session scope above a non-session parent", kind: "/:exec:bash", chain: append([]iowatch.Process{
			{PID: 80, PPID: 3890701, Comm: "nohup", Cgroup: "/user.slice/user-1000.slice/user@1000.service/app.slice/run-u12.scope"}}, detached...), want: "akit-master"},
		{name: "no kind, cwd in project worktree", cwd: worktree, want: "dream-master"},
		{name: "no kind, cwd below project worktree root", cwd: filepath.Join(worktree, "sub"), want: "dream-master"},
		{name: "folder under worktrees without .git file", cwd: notWorktree, want: ""},
		{name: "worktrees repo folder itself", cwd: filepath.Dir(worktree), want: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := iowatch.Case{Culprits: &iowatch.Culprit{Main: main, MainProc: "user-word(4018124)",
				GraftKind: tc.kind, ProcessDetails: map[string]iowatch.ProcessDetails{"user-word(4018124)": {Cmdline: "user-word", CWD: tc.cwd}}, ParentChain: tc.chain}}
			rc, err := o.routeCase(&c)
			if err != nil || rc.Owner != tc.want {
				t.Fatalf("route %+v, err=%v, want owner %s", rc, err, tc.want)
			}
		})
	}
}

func TestIOGraftHeavyScopeSuffixBoundary(t *testing.T) {
	for _, tc := range []struct {
		path string
		want bool
	}{
		{"/user.slice/graft-heavy-12.scope", true},
		{"/user.slice/graft-heavy-12.scope.extra", false},
		{"/user.slice/graft-heavy-12", false},
	} {
		if got := isGraftHeavy(tc.path); got != tc.want {
			t.Errorf("isGraftHeavy(%q) = %v, want %v", tc.path, got, tc.want)
		}
	}
}

func TestIOOwnerGraftHeavyBrokenNamesTablePropagates(t *testing.T) {
	a, _ := testIOApp(t)
	repo := filepath.Join(a.home, "git", "dream")
	if err := os.MkdirAll(repo, 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := iowatch.Default()
	cfg.Lead = "lead"
	o := a.ioOwners(&cfg)
	o.tableErr = errors.New("broken names table")
	c := iowatch.Case{Culprits: &iowatch.Culprit{Main: "/user.slice/graft-heavy-4018124.scope", GraftKind: "dream:exec:user-word"}}
	if _, err := o.routeCase(&c); err == nil || !strings.Contains(err.Error(), "broken names table") {
		t.Fatalf("broken names table error = %v", err)
	}
}

// Письмо хозяину не ушло (сессии нет в реестре) — его случаи в тикет хозяина; письмо лиду не ушло — тикета нет.
func TestIOLetterFailedToTicket(t *testing.T) {
	a, _ := testIOApp(t)
	s := testIOService(t, a)
	cfg := iowatch.Default()
	cfg.Mode, cfg.Lead = iowatch.ModeAlert, "lead"
	s.cfg = cfg
	s.setRoute(cfg)
	c := ioroute.Case{Start: time.Now().Add(-12 * time.Second), End: time.Now(), DurMS: 12000, Owner: "gone-master", Class: "go"}
	s.act([]ioroute.Action{{Kind: ioroute.Letter, To: "lead", Why: ioroute.WhyNoOwner, Cases: []ioroute.Case{{End: time.Now()}}},
		{Kind: ioroute.Letter, To: "gone-master", Why: ioroute.WhyUrgent, Cases: []ioroute.Case{c}}})
	select {
	case j := <-s.tickets.queue:
		if j.owner != "gone-master" || j.class != "go" || len(j.cases) != 1 {
			t.Fatalf("тикет %+v", j)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("тикета нет")
	}
	select {
	case j := <-s.tickets.queue:
		t.Fatalf("лишний тикет %+v", j)
	case <-time.After(200 * time.Millisecond):
	}
}

// Главная cgroup — unit бойца worker (и его повтор): хозяин — мастер из job.json, ему маршрут, а не лиду
// (io-alert-worker-master: 29 случаев от 2 с у worker-*.service за 29–30.10 доставались только лиду).
func TestIOOwnerWorkerMaster(t *testing.T) {
	dir := t.TempDir()
	writeIOFile(t, filepath.Join(dir, "J", "job.json"), `{"id":"J","master":"sc2go-master","unit":"worker-J"}`)
	o := &ioOwnerFinder{jobs: &cpuwatch.Jobs{Dir: dir, Units: []string{t.TempDir()}}}
	alive := func(s string) bool { return s == "sc2go-master" || s == "lead" }
	for _, unit := range []string{"worker-J.service", "worker-J-2.service"} {
		c := iowatch.Case{Start: time.Now().Add(-2500 * time.Millisecond), End: time.Now(), DurMS: 2500,
			Culprits: &iowatch.Culprit{Main: "/user.slice/user-1000.slice/user@1000.service/app.slice/" + unit,
				MainWrite: 400 << 20, MainProc: "go(4242)"}}
		rc, err := o.routeCase(&c)
		if err != nil || rc.Owner != "sc2go-master" || rc.Victim {
			t.Fatalf("%s: %+v %v", unit, rc, err)
		}
		def := iowatch.Default()
		acts := ioroute.New(def.Route()).Route(rc, alive)
		// 2,5 с — без вреда сейчас: тикет в проект мастера бойца (маршрут agent-mail-async), лиду ничего.
		if len(acts) != 1 || acts[0].Kind != ioroute.Ticket || acts[0].Owner != "sc2go-master" {
			t.Fatalf("%s 2,5 с: %+v", unit, acts)
		}
		c.Start, c.DurMS = time.Now().Add(-12600*time.Millisecond), 12600
		if rc, err = o.routeCase(&c); err != nil {
			t.Fatal(err)
		}
		acts = ioroute.New(def.Route()).Route(rc, alive)
		if len(acts) != 1 || acts[0].Kind != ioroute.Letter || acts[0].To != "sc2go-master" || acts[0].Why != ioroute.WhyUrgent {
			t.Fatalf("%s 12,6 с: письмо не мастеру бойца: %+v", unit, acts)
		}
	}
}

// assertOldSeriesAccounting — строка журнала «находки старой серии» с началами отсеянных и учёт: ticket_old_series —
// число отсеянных, ticket_new — случаев в новом тикете.
func assertOldSeriesAccounting(t *testing.T, a *app, log, name, wantLog string, oldN, newN int64) {
	t.Helper()
	line := ""
	for l := range strings.Lines(log) {
		if strings.Contains(l, "находки старой серии") {
			line = l
		}
	}
	if wantLog == "" && line != "" || wantLog != "" && !strings.Contains(line, wantLog) {
		t.Fatalf("%s: строка старой серии %q, ждали %q; журнал:\n%s", name, line, wantLog, log)
	}
	if err := a.act.Flush(time.Now(), activityKeep); err != nil {
		t.Fatal(err)
	}
	got := map[string]int64{}
	_, err := activity.NewStore(filepath.Join(a.home, "activity")).Read(time.Time{}, func(r *activity.Record) { // путь testIOApp
		if r.Watcher == "io" && (r.Kind == "ticket_old_series" || r.Kind == "ticket_new") {
			got[r.Kind] = r.Max
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	if got["ticket_old_series"] != oldN || got["ticket_new"] != newN {
		t.Fatalf("%s: учёт %v, ждали ticket_old_series=%d ticket_new=%d", name, got, oldN, newN)
	}
}

// assertTkCalls — вызовы поддельного tk (fakeTk): want == nil — вызовов нет; иначе все want есть, ни одного not.
func assertTkCalls(t *testing.T, name, calls string, want, not []string) {
	t.Helper()
	b, err := os.ReadFile(calls)
	if want == nil {
		if err == nil {
			t.Fatalf("%s: лишний вызов tk:\n%s", name, b)
		}
		return
	}
	for _, w := range want {
		if !strings.Contains(string(b), w) {
			t.Fatalf("%s: нет %q в\n%s", name, w, b)
		}
	}
	for _, w := range not {
		if strings.Contains(string(b), w) {
			t.Fatalf("%s: лишнее %q в\n%s", name, w, b)
		}
	}
}

// Хозяин по дереву graft: имя сессии — из таблицы имён для основного репозитория; битая таблица и ошибка чтения
// .git дерева не проглатываются.
func TestIOOwnerWorktreeTableAndErrors(t *testing.T) {
	a, _ := testIOApp(t)
	repo := filepath.Join(a.home, "git", "dream")
	worktree := filepath.Join(a.home, ".cache", "worktrees", "dream", "cache")
	looped := filepath.Join(a.home, ".cache", "worktrees", "dream", "looped")
	for _, dir := range []string{repo, worktree, looped, filepath.Join(a.home, ".config", "cl")} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	writeIOFile(t, filepath.Join(worktree, ".git"), "gitdir: "+filepath.Join(repo, ".git", "worktrees", "cache")+"\n")
	if err := os.Symlink(".git", filepath.Join(looped, ".git")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(a.home, ".config", "cl", "names.tsv"), []byte("~/git/dream\tdream-renamed\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := iowatch.Default()
	cfg.Lead = "lead"
	o := a.ioOwners(&cfg)
	route := func(cwd string) (string, error) {
		c := iowatch.Case{Culprits: &iowatch.Culprit{Main: "/user.slice/graft-heavy-1.scope", MainProc: "bash(1)",
			ProcessDetails: map[string]iowatch.ProcessDetails{"bash(1)": {Cmdline: "bash", CWD: cwd}}}}
		rc, err := o.routeCase(&c)
		return rc.Owner, err
	}
	if owner, err := route(worktree); err != nil || owner != "dream-renamed" {
		t.Fatalf("worktree owner %q, err=%v, want dream-renamed from names table", owner, err)
	}
	workRepo := filepath.Join(a.home, "work", "shop")
	workTree := filepath.Join(a.home, ".cache", "worktrees", "shop-accept", "fix")
	for _, dir := range []string{workRepo, workTree} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	writeIOFile(t, filepath.Join(workTree, ".git"), "gitdir: "+filepath.Join(workRepo, ".git", "worktrees", "fix")+"\n")
	if owner, err := route(workTree); err != nil || owner != "shop-master" {
		t.Fatalf("~/work worktree owner %q, err=%v, want shop-master from .git, not folder name", owner, err)
	}
	if _, err := route(looped); err == nil {
		t.Fatal("unreadable worktree .git: error swallowed")
	}
	o.tableErr = errors.New("broken names table")
	if _, err := route(filepath.Join(a.home, "git", "other")); err == nil || !strings.Contains(err.Error(), "broken names table") {
		t.Fatalf("broken names table for plain cwd: err=%v", err)
	}
}

// Чужой инструмент в сессии dream-master — тикет хозяину проекта, где инструмент собран; свой инструмент dream,
// системная утилита, имя в двух проектах и неисполняемый файл — тикет сессии (тикет io-route-tool-owner).
func TestIOToolOwnerByBuildProject(t *testing.T) {
	home := t.TempDir()
	for path, mode := range map[string]os.FileMode{
		"git/graft/bin/graft":              0o755,
		"git/llmark/tool/bin/worker":       0o755,
		"git/dream/bin/adream":             0o755,
		"git/a/bin/dup":                    0o755,
		"git/b/bin/dup":                    0o755,
		"git/akit/bin/notes":               0o644,
		"git/p/.venv/bin/python3":          0o755,
		"git/akit/bin/claude-rules-export": 0o755,
		"work/shop/bin/shoptool":           0o755,
	} {
		full := filepath.Join(home, path)
		if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, nil, mode); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(home, "git", "akit", "bin", "tldir"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(home, "git", "q", "bin"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/usr/bin/rg", filepath.Join(home, "git", "q", "bin", "rg")); err != nil {
		t.Fatal(err)
	}
	main := "/user.slice/user-1000.slice/user@1000.service/agents.slice/agent-dream-master-123.scope"
	for _, tc := range []struct {
		proc, want, letter string
		tools              map[string]string
	}{
		{"graft(1)", "graft-master", "тикет — владельцу инструмента graft-master", nil},
		{"worker(1)", "llmark-master", "тикет — владельцу инструмента llmark-master", nil},
		{"adream(1)", "dream-master", "ему тикет", nil},
		{"du(1)", "", "ему тикет", nil},
		{"dup(1)", "", "ему тикет", nil},
		{"notes(1)", "", "ему тикет", nil},
		{"tldir(1)", "", "ему тикет", nil},
		{"python3(1)", "", "ему тикет", nil},
		{"rg(1)", "", "ему тикет", nil},
		{"claude-rules-ex(1)", "akit-master", "тикет — владельцу инструмента akit-master", nil},
		{"claude-rules(1)", "", "ему тикет", nil},
		{"shoptool(1)", "shop-master", "тикет — владельцу инструмента shop-master", nil},
		{"graft(1)+дети", "", "ему тикет", nil},
		{"tl(1)+дети", "akit-master", "тикет — владельцу инструмента akit-master", map[string]string{"tl": "akit-master"}},
		{"graft(1)", "other-master", "тикет — владельцу инструмента other-master", map[string]string{"graft": "other-master"}},
	} {
		o := &ioOwnerFinder{home: home, table: map[string]string{}, tools: tc.tools}
		rc, err := o.routeCase(&iowatch.Case{Culprits: &iowatch.Culprit{Main: main, MainProc: tc.proc}})
		if err != nil || rc.Owner != "dream-master" || rc.TicketOwner != tc.want {
			t.Fatalf("%s: route %+v, err=%v, want owner=dream-master ticket_owner=%q", tc.proc, rc, err, tc.want)
		}
		if got := ioTicketRecipient(rc); got != tc.letter {
			t.Fatalf("%s: адрес тикета %q, want %q", tc.proc, got, tc.letter)
		}
	}
	broken := &ioOwnerFinder{home: home, tableErr: os.ErrNotExist}
	if got, err := broken.toolOwner("graft(1)"); got != "" || err == nil {
		t.Fatalf("битая таблица имён: владелец %q, err=%v, want пусто и ошибку", got, err)
	}
	if rc, err := broken.routeCase(&iowatch.Case{Culprits: &iowatch.Culprit{Main: main, MainProc: "graft(1)"}}); err == nil || rc.Owner != "dream-master" || rc.TicketOwner != "" {
		t.Fatalf("битая таблица имён в маршруте: %+v, err=%v — want хозяин сессии, без владельца инструмента, с ошибкой", rc, err)
	}
	if got, err := broken.toolOwner("du(1)"); got != "" || err != nil {
		t.Fatalf("системная утилита при битой таблице: %q, %v — want пусто без ошибки", got, err)
	}
}

// Запускатель с детьми в задании бойца и в graft-heavy — тикет хозяину задания и репозитория, а не владельцу
// запускателя: дети — тесты и сборка проекта (ревью io-route-tool-owner, 19.11 14:39:39 и 22.11 12:57:00); I/O самого
// worker — владельцу worker.
func TestIOBuiltToolOwnerKeepsJobAndRepoOwner(t *testing.T) {
	a, _ := testIOApp(t)
	for _, dir := range []string{"git/llmark/tool/bin", "git/graft/bin", "git/store", "git/existing"} {
		if err := os.MkdirAll(filepath.Join(a.home, dir), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, bin := range []string{"git/llmark/tool/bin/worker", "git/graft/bin/graft"} {
		if err := os.WriteFile(filepath.Join(a.home, bin), nil, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeIOFile(t, filepath.Join(a.home, ".config", "cl", "names.tsv"), filepath.Join(a.home, "git", "existing")+"\texisting-master\n")
	writeIOFile(t, filepath.Join(a.home, ".local", "state", "worker", "J", "job.json"), `{"id":"J","master":"existing-master","owner":{"name":"launcher-master"}}`)
	cfg := iowatch.Default()
	cfg.Lead = "lead"
	o := a.ioOwners(&cfg)
	job := "/user.slice/user-1000.slice/user@1000.service/agents.slice/worker-job-J.service"
	heavy := "/user.slice/user-1000.slice/user@1000.service/app.slice/graft-heavy-170987.scope"
	for _, tc := range []struct {
		main, kind, proc, owner, ticketOwner string
	}{
		{job, "", "worker(1)+дети", "existing-master", ""},
		{job, "", "worker(1)", "existing-master", "llmark-master"},
		{heavy, "store:exec:bash", "graft(1)+дети", "store-master", ""},
		{heavy, "store:exec:bash", "graft(1)", "store-master", "graft-master"},
	} {
		c := iowatch.Case{Culprits: &iowatch.Culprit{Main: tc.main, GraftKind: tc.kind, MainProc: tc.proc}}
		rc, err := o.routeCase(&c)
		if err != nil || rc.Owner != tc.owner || rc.TicketOwner != tc.ticketOwner {
			t.Fatalf("%s %s: route %+v, err=%v, want owner=%s ticket_owner=%q", tc.main, tc.proc, rc, err, tc.owner, tc.ticketOwner)
		}
	}
}

// Служба без хозяина с собранным инструментом (graft в graft-gocache-trim.service) — класс по процессу, тикет
// владельцу инструмента; сбой чтения bin живёт toolIndexLife и не обходит папки заново на каждый случай.
func TestIOBuiltToolOwnerForServiceAndCachedFailure(t *testing.T) {
	home := t.TempDir()
	bin := filepath.Join(home, "git", "graft", "bin")
	if err := os.MkdirAll(bin, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "graft"), nil, 0o755); err != nil {
		t.Fatal(err)
	}
	main := "/user.slice/user-1000.slice/user@1000.service/app.slice/graft-gocache-trim.service"
	c := iowatch.Case{Culprits: &iowatch.Culprit{Main: main, MainProc: "graft(1)"}}
	o := &ioOwnerFinder{home: home, table: map[string]string{}}
	rc, err := o.routeCase(&c)
	if err != nil || rc.Owner != "" || rc.TicketOwner != "graft-master" || rc.Class != "graft" || rc.Generic {
		t.Fatalf("служба: route %+v, err=%v, want owner=\"\" ticket_owner=graft-master class=graft generic=false", rc, err)
	}
	if err := os.Rename(filepath.Join(bin, "graft"), filepath.Join(bin, "graft.old")); err != nil {
		t.Fatal(err)
	}
	if got, err := o.toolOwner("graft(1)"); got != "graft-master" || err != nil {
		t.Fatalf("список не сохранён на toolIndexLife: %q, err=%v", got, err)
	}
	if err := os.Rename(filepath.Join(bin, "graft.old"), filepath.Join(bin, "graft")); err != nil {
		t.Fatal(err)
	}

	locked := &ioOwnerFinder{home: home, table: map[string]string{}}
	if err := os.Chmod(bin, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(bin, 0o700) })
	if got, err := locked.toolOwner("graft(1)"); got != "" || err == nil {
		t.Fatalf("нечитаемый bin: %q, err=%v — want пусто и ошибку", got, err)
	}
	if err := os.Chmod(bin, 0o700); err != nil {
		t.Fatal(err)
	}
	if got, err := locked.toolOwner("graft(1)"); got != "" || err == nil {
		t.Fatalf("сбой не сохранён на toolIndexLife: %q, err=%v", got, err)
	}
	locked.toolIndexAt = locked.toolIndexAt.Add(-toolIndexLife)
	if got, err := locked.toolOwner("graft(1)"); got != "graft-master" || err != nil {
		t.Fatalf("после toolIndexLife список не собран заново: %q, err=%v", got, err)
	}
}

// Остаток ревью (io-tool-owner-low): тёзка по системному пути, служба хозяина с чужим инструментом, bin в vendor и
// node_modules, два имени одного проекта с общим началом в 15 знаков, имя сессии по таблице имён.
func TestIOBuiltToolOwnerEdges(t *testing.T) {
	home := t.TempDir()
	for _, path := range []string{
		"git/lex/bin/lex", "git/graft/bin/graft", "git/dream/bin/dreamstats",
		"git/v/vendor/bin/vtool", "git/v/node_modules/bin/ntool",
		"git/akit/bin/claude-rules-export", "git/akit/bin/claude-rules-exporter",
	} {
		full := filepath.Join(home, path)
		if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, nil, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	session := "/user.slice/user-1000.slice/user@1000.service/agents.slice/agent-dream-master-123.scope"
	unit := "/user.slice/user-1000.slice/user@1000.service/app.slice/adream.service"
	table := map[string]string{filepath.Join(home, "git", "graft"): "graft-admin"}
	for _, tc := range []struct {
		name, main, proc, cmdline, ticketOwner, class string
	}{
		{"system namesake", session, "lex(1)", "/usr/bin/lex scan.l", "", "lex"},
		{"own lex", session, "lex(1)", filepath.Join(home, "bin", "lex") + " scan.l", "lex-master", "lex"},
		{"unit with foreign tool", unit, "graft(1)", "graft gate", "graft-admin", "graft"},
		{"unit own tool", unit, "dreamstats(1)", "dreamstats", "", "adream"},
		{"vendor bin", session, "vtool(1)", "vtool", "", "vtool"},
		{"node_modules bin", session, "ntool(1)", "ntool", "", "ntool"},
		{"one project, two names by prefix", session, "claude-rules-ex(1)", "", "akit-master", "claude-rules-ex"},
	} {
		o := &ioOwnerFinder{home: home, table: table, units: map[string]string{"adream.service": "dream-master"}}
		c := iowatch.Case{Culprits: &iowatch.Culprit{Main: tc.main, MainProc: tc.proc,
			ProcessDetails: map[string]iowatch.ProcessDetails{tc.proc: {Cmdline: tc.cmdline}}}}
		rc, err := o.routeCase(&c)
		if err != nil || rc.Owner != "dream-master" || rc.TicketOwner != tc.ticketOwner || rc.Class != tc.class {
			t.Fatalf("%s: route %+v, err=%v, want owner=dream-master ticket_owner=%q class=%s", tc.name, rc, err, tc.ticketOwner, tc.class)
		}
	}
}

// Системный путь — только когда argv0 и есть процесс: /usr/local и ~/go/bin не системные, скрипт с шебангом
// (argv0 — интерпретатор) идёт по месту сборки, путь листа берётся из его же командной строки; в службе системная
// утилита оставляет класс службы, сбой поиска уходит наверх (ревью io-tool-owner-low 17:09).
func TestIOSystemProgramByArgv0(t *testing.T) {
	home := t.TempDir()
	for _, path := range []string{
		"git/lex/bin/lex", "git/aguard/bin/aguard-track-helper", "git/machine/laptop/bin/core-faults",
		"git/b/bin/btool", "git/s/bin/stool", "git/o/bin/otool", "git/graft/bin/graft", "git/x/bin/systemd-tmpfiles",
	} {
		full := filepath.Join(home, path)
		if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, nil, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	session := "/user.slice/user-1000.slice/user@1000.service/agents.slice/agent-dream-master-123.scope"
	unit := "/user.slice/user-1000.slice/user@1000.service/app.slice/adream.service"
	units := map[string]string{"adream.service": "dream-master"}
	for _, tc := range []struct {
		name, main, proc, cmdline, leaf, leafCmdline, ticketOwner, class string
	}{
		{"usr local", session, "aguard-track-he(1)", "/usr/local/bin/aguard-track-helper scan", "", "", "aguard-master", "aguard-track-he"},
		{"shebang script", session, "core-faults(1)", "/bin/bash " + filepath.Join(home, "git/machine/laptop/bin/core-faults"), "", "", "machine-master", "core-faults"},
		{"bin", session, "btool(1)", "/bin/btool", "", "", "", "btool"},
		{"sbin", session, "stool(1)", "/sbin/stool", "", "", "", "stool"},
		{"opt", session, "otool(1)", "/opt/x/bin/otool", "", "", "", "otool"},
		{"go bin", session, "lex(1)", filepath.Join(home, "go/bin/lex"), "", "", "lex-master", "lex"},
		{"build path", session, "lex(1)", filepath.Join(home, "git/lex/bin/lex"), "", "", "lex-master", "lex"},
		{"leaf cmdline", session, "graft(1)", "graft gate", "lex(2)", "/usr/bin/lex scan.l", "", "lex"},
		{"unit system util", unit, "journalctl(1)", "/usr/bin/journalctl -f", "", "", "", "adream"},
		{"long system namesake", session, "systemd-tmpfile(1)", "/usr/bin/systemd-tmpfiles --clean", "", "", "", "systemd-tmpfile"},
	} {
		o := &ioOwnerFinder{home: home, table: map[string]string{}, units: units}
		details := map[string]iowatch.ProcessDetails{tc.proc: {Cmdline: tc.cmdline}}
		if tc.leaf != "" {
			details[tc.leaf] = iowatch.ProcessDetails{Cmdline: tc.leafCmdline}
		}
		c := iowatch.Case{Culprits: &iowatch.Culprit{Main: tc.main, MainProc: tc.proc, MainLeafProc: tc.leaf, ProcessDetails: details}}
		rc, err := o.routeCase(&c)
		if err != nil || rc.Owner != "dream-master" || rc.TicketOwner != tc.ticketOwner || rc.Class != tc.class {
			t.Fatalf("%s: route %+v, err=%v, want owner=dream-master ticket_owner=%q class=%s", tc.name, rc, err, tc.ticketOwner, tc.class)
		}
	}
	broken := &ioOwnerFinder{home: home, tableErr: os.ErrNotExist, units: units}
	c := iowatch.Case{Culprits: &iowatch.Culprit{Main: unit, MainProc: "graft(1)"}}
	if rc, err := broken.routeCase(&c); err == nil || rc.Owner != "dream-master" || rc.TicketOwner != "" {
		t.Fatalf("служба при битой таблице: %+v, err=%v — want хозяин службы, без владельца инструмента, с ошибкой", rc, err)
	}
}

// Ранние случаи сверх ioTicketCases оставляют начало первого и последнего, и оно переживает файл тикета: по ним после
// закрытия прежнего тикета ранние считаются точно или как верхняя граница.
func TestIOTicketKeepsEarlyCaseBounds(t *testing.T) {
	a, _ := testIOApp(t)
	tkr := &ioTicketer{a: a, dir: filepath.Join(t.TempDir(), "tickets"), queue: make(chan ioTicketJob, 1)}
	base := time.Date(2026, 12, 12, 1, 0, 0, 0, time.Local)
	cases := make([]ioroute.Case, ioTicketCases+3)
	for i := range cases {
		at := base.Add(time.Duration(i) * time.Minute)
		cases[i] = ioroute.Case{Start: at, End: at, DurMS: 3000, Class: "rg", Text: "случай"}
	}
	tkr.add(ioTicketJob{class: "rg", cases: cases, tk: "tk", lead: "lead"})
	var job ioTicketJob
	select {
	case job = <-tkr.queue:
	default: // add кладёт в очередь сразу, без горутины
		t.Fatal("add не положил тикет в очередь")
	}
	if job.more != 3 || !job.moreFrom.Equal(base) || !job.moreTo.Equal(base.Add(2*time.Minute)) {
		t.Fatalf("ранние: %d с %v по %v", job.more, job.moreFrom, job.moreTo)
	}
	tkr.save(&job)
	saved := tkr.saved()
	if len(saved) != 1 || saved[0].more != 3 || !saved[0].moreFrom.Equal(base) || !saved[0].moreTo.Equal(base.Add(2*time.Minute)) {
		t.Fatalf("после файла: %+v", saved)
	}
}

// TestUserFreezeLetterSummarisesCulpritNotFreeze: the letter about a user freeze carries the summaries of the machine
// cases it took at routing, not the zero summary of the freeze case itself (letters to lead 10.12 19:26 and 11.12 23:18,
// freeze-letter-empty-part); a longer overlap found after routing does not change it, and a case in both is summarised once.
func TestUserFreezeLetterSummarisesCulpritNotFreeze(t *testing.T) {
	a, _ := testIOApp(t)
	s := testIOService(t, a)
	at := time.Now().Truncate(time.Second)
	machine := iowatch.Case{Start: at.Add(-3 * time.Second), End: at, DurMS: 2600,
		Culprits: &iowatch.Culprit{Main: "/system.slice/unowned.service", MainWrite: 10 << 20}}
	user := iowatch.Case{Start: at, End: at, UserFreeze: &iowatch.UserFreeze{Overlaps: []time.Time{machine.Start}}}
	s.cases = []iowatch.Case{machine, user}
	// routing records the cases the letter takes (routeUserFreezePending)
	overlaps, best := s.freezeOverlaps(&s.cases[1])
	s.cases[1].UserFreeze.RoutedWith = []time.Time{overlaps[best].machine.Start}
	rc := userFreezeCase(&s.cases[1], "", overlaps, best)
	later := iowatch.Case{Start: at.Add(time.Second), End: at.Add(5 * time.Second), DurMS: 4000}
	s.cases = append(s.cases, later)
	s.cases[1].UserFreeze.Overlaps = append(s.cases[1].UserFreeze.Overlaps, later.Start)
	s.cases[1].Start = at.Add(-time.Second) // a late journal record moves the freeze start earlier
	full := s.fullCases([]ioroute.Case{rc})
	if len(full) != 1 || full[0].DurMS != machine.DurMS || full[0].UserFreeze != nil {
		t.Fatalf("letter summary cases = %+v, want the culprit taken at routing", full)
	}
	reseeded, _ := s.freezeOverlaps(&s.cases[1])
	if best := routedCulprit(reseeded, s.cases[1].UserFreeze.RoutedWith); best < 0 || !reseeded[best].machine.Start.Equal(machine.Start) {
		t.Fatalf("reseeded culprit = %d of %d, want the case taken at routing", best, len(reseeded))
	}
	machineRoute := ioroute.Case{Start: machine.Start, End: machine.End, DurMS: machine.DurMS}
	if got := s.fullCases([]ioroute.Case{machineRoute, rc}); len(got) != 1 {
		t.Fatalf("culprit summarised %d times", len(got))
	}
	lone := iowatch.Case{Start: at.Add(time.Minute), End: at.Add(time.Minute), UserFreeze: &iowatch.UserFreeze{}}
	s.cases = append(s.cases, lone)
	alone := userFreezeCase(&s.cases[3], "", nil, -1)
	if got := s.fullCases([]ioroute.Case{alone}); len(got) != 0 {
		t.Fatalf("freeze without culprit got a summary: %+v", got)
	}
}
