package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/config"
	"github.com/aiseeq/aguard/internal/cpuwatch"
	"github.com/aiseeq/aguard/internal/disk"
	"github.com/aiseeq/aguard/internal/resourcedays"
)

func resourceApp(t *testing.T) *app {
	t.Helper()
	a := cpuApp(t, new(strings.Builder))
	a.resources = &resourceMonitor{}
	a.resourceEnded = func() (string, error) { return "", nil }
	a.resources.store.Dir = a.dir("resources")
	return a
}

func resourceRows(t *testing.T, a *app, host string) map[string]resourcedays.Row {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(a.dir("resources"), "today.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]resourcedays.Row{}
	for line := range bytes.Lines(b) {
		var r resourcedays.Row
		if err := json.Unmarshal(line, &r); err != nil {
			t.Fatal(err)
		}
		if r.Host == host && r.Part == "" {
			out[r.Project] = r
		}
	}
	return out
}

// pcSection — ответ сценария PC над деревом root; journalctl отвечает файлом bin/ended (нет файла — пусто).
func pcSection(t *testing.T, a *app, root, bin string) []byte {
	t.Helper()
	journal := "#!/bin/sh\n[ \"$*\" = '" + strings.Join(resourcedays.EndedArgs, " ") + "' ] || exit 2\n[ ! -e '" + bin + "/ended' ] || cat '" + bin + "/ended'\n"
	if err := os.WriteFile(filepath.Join(bin, "journalctl"), []byte(journal), 0o700); err != nil {
		t.Fatal(err)
	}
	script := strings.TrimPrefix(a.cpuScript("pc", false), cpuwatch.RemoteScript)
	cmd := exec.Command("sh", "-s")
	cmd.Dir = root
	cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"))
	cmd.Stdin = strings.NewReader(strings.NewReplacer("/sys/fs/", "./sys/fs/", "/sys/block", "./sys/block", "/proc/", "./proc/").Replace(script))
	section, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	return section
}

// Итоги закрытых областей доходят из журнала PC до снимка; сбой журнала виден предупреждением и снимок не роняет.
func TestRemoteScriptReadsEndedScopes(t *testing.T) {
	a := resourceApp(t)
	root, bin := t.TempDir(), t.TempDir()
	cpuWrite(t, filepath.Join(root, "proc/sys/kernel/random/boot_id"), "boot")
	cpuWrite(t, filepath.Join(root, "proc/stat"), "cpu 10 0 0 99 3 0 0 0\n")
	cpuStatWrite(t, filepath.Join(root, "sys/fs/cgroup"), "", 2e6)
	if err := os.MkdirAll(filepath.Join(root, "sys/block"), 0o700); err != nil {
		t.Fatal(err)
	}
	cpuWrite(t, filepath.Join(bin, "ended"), `{"MESSAGE_ID":"ae8f7b866b0347b9af31fe1c80b127c0","USER_UNIT":"a.scope","CPU_USAGE_NSEC":"3000000000","MESSAGE":"a.scope: Consumed 3s CPU time."}`+"\n")
	round := func() (warned []string) {
		t.Helper()
		if err := a.resources.parsePC(bytes.TrimPrefix(pcSection(t, a, root, bin), []byte("\n")), func(key string, err error) {
			if err != nil {
				warned = append(warned, fmt.Sprintf("%s: %v", key, err))
			}
		}); err != nil {
			t.Fatal(err)
		}
		return warned
	}
	if warned := round(); len(warned) != 0 || a.resources.pc.Ended["a.scope"].CPU != 3e6 {
		t.Fatalf("итоги %+v, предупреждения %q", a.resources.pc.Ended, warned)
	}
	if err := os.Remove(filepath.Join(bin, "ended")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(bin, "ended"), 0o700); err != nil { // cat папки — ошибка
		t.Fatal(err)
	}
	if warned := round(); len(warned) != 1 || len(a.resources.pc.Ended) != 0 || len(a.resources.pc.Groups) == 0 {
		t.Fatalf("сбой журнала: итоги %+v, предупреждения %q", a.resources.pc.Ended, warned)
	}
}

// Итог закрытой области доходит из журнала до строки проекта на обеих машинах: у виденной — хвост, у прожившей меньше
// шага — весь расход по подписи. Без журнала проход идёт дальше. Контейнер узнаётся по имени от docker своей машины.
func TestEndedScopeReachesProjectDay(t *testing.T) {
	a := resourceApp(t)
	var logs strings.Builder
	a.log = slog.New(slog.NewTextHandler(&logs, nil))
	cfg := config.Default(a.home)
	cfg.Cpu.Mode = cpuwatch.ModeLog
	cfg.IO.Owners = map[string]string{"one.service": "demo-master"}
	tree := filepath.Join(a.home, ".cache/worktrees/demo/run%1")
	cpuWrite(t, filepath.Join(a.home, "git/demo/README"), "")
	cpuWrite(t, filepath.Join(tree, ".git"), "gitdir: "+a.home+"/git/demo/.git/worktrees/run\n")
	base, root, bin := pcSnapshot(t, "empty", 1), t.TempDir(), t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", filepath.Join(root, "runtime"))
	groups := filepath.Join(root, "sys/fs/cgroup")
	cpuWrite(t, filepath.Join(root, "proc/sys/kernel/random/boot_id"), "boot")
	cpuWrite(t, filepath.Join(root, "proc/stat"), "cpu 10 0 0 99 3 0 0 0\n")
	if err := os.MkdirAll(filepath.Join(root, "sys/block"), 0o700); err != nil {
		t.Fatal(err)
	}
	cpuWrite(t, filepath.Join(root, "runtime/systemd/transient/worker-live.scope"), "[Unit]\nDescription=worker pc tree="+strings.ReplaceAll(tree, "%", "%%")+" go\n")
	a.cgroupDir = groups
	a.cpuHosts(&cfg.Cpu)[0].root = filepath.Join(root, "proc")
	now := time.Date(2026, 12, 22, 10, 0, 0, 0, time.Local)
	a.now = func() time.Time { return now }
	a.cpuRoundNow = a.now
	a.strayRead = func(context.Context, *cpuHost) ([]byte, error) { return []byte("##procs\n##strays\n##end\n"), nil }
	laptopID, pcID := strings.Repeat("a", 64), strings.Repeat("b", 64)
	cpuWrite(t, filepath.Join(a.home, "git/shelf/README"), "")
	a.dockerPS = func() ([]byte, error) { return []byte(laptopID + " shelf-pg\n"), nil }
	docker := "#!/bin/sh\n[ \"$*\" = 'ps --no-trunc --format {{.ID}} {{.Names}}' ] || exit 2\necho " + pcID + " shelf-cache\n"
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte(docker), 0o700); err != nil {
		t.Fatal(err)
	}
	journal, broken := "", error(nil)
	a.resourceEnded = func() (string, error) { return journal, broken }
	a.cpuRemoteRead = func(context.Context, *cpuHost, bool) ([]byte, error) {
		return append([]byte(base), pcSection(t, a, root, bin)...), nil
	}
	round := func() {
		t.Helper()
		cpuWrite(t, filepath.Join(bin, "ended"), journal)
		if err := a.resourceCPURound(t.Context(), &cfg); err != nil {
			t.Fatal(err)
		}
		now = now.Add(time.Minute)
	}
	started := func(unit, what string) string {
		return `{"MESSAGE_ID":"39f53479d3a045ac8e11786248231fbf","USER_UNIT":"` + unit + `","MESSAGE":"Started ` + unit + ` - ` + what + `."}` + "\n"
	}
	consumed := func(unit string, seconds int) string {
		return fmt.Sprintf(`{"MESSAGE_ID":"ae8f7b866b0347b9af31fe1c80b127c0","USER_UNIT":%q,"CPU_USAGE_NSEC":"%d000000000"}`+"\n", unit, seconds)
	}
	journal = started("other.service", "x")
	cpuStatWrite(t, groups, "", 100e6)
	cpuStatWrite(t, groups, "agents.slice", 50e6)
	cpuStatWrite(t, groups, "agents.slice/worker-live.scope", 1e6)
	cpuStatWrite(t, groups, "one.service", 8e6)
	cpuStatWrite(t, groups, "docker-"+laptopID+".scope", 1e6)
	cpuStatWrite(t, groups, "docker-"+pcID+".scope", 1e6)
	round()
	if got, want := a.resources.hints["/agents.slice/worker-live.scope"].Description, "worker pc tree="+tree+" go"; got != want {
		t.Fatalf("описание живой области %q, ждали %q", got, want)
	}
	if err := os.RemoveAll(filepath.Join(groups, "one.service")); err != nil {
		t.Fatal(err)
	}
	cpuStatWrite(t, groups, "", 140e6)
	cpuStatWrite(t, groups, "agents.slice", 70e6)
	cpuStatWrite(t, groups, "agents.slice/worker-live.scope", 3e6)
	cpuStatWrite(t, groups, "docker-"+laptopID+".scope", 6e6)
	cpuStatWrite(t, groups, "docker-"+pcID+".scope", 4e6)
	journal += consumed("one.service", 15) + started("worker-short.scope", "worker pc tree="+tree+" go") + consumed("worker-short.scope", 4)
	round()
	a.saveResources()
	// хвост службы 7 с и короткая область 4 с; на PC ещё 2 с живой области, которую называет её описание
	for host, want := range map[string]float64{"laptop": 7, "pc": 13} {
		if r := resourceRows(t, a, host)["git/demo"]; r.CPU == nil || math.Abs(*r.CPU-want/3600) > 1e-9 {
			t.Errorf("%s: %+v, want %g с\n%s", host, r, want, logs.String())
		}
	}
	for host, want := range map[string]float64{"laptop": 5, "pc": 3} {
		if r := resourceRows(t, a, host)["git/shelf"]; r.CPU == nil || math.Abs(*r.CPU-want/3600) > 1e-9 {
			t.Errorf("контейнеры %s: %+v, want %g с\n%s", host, r, want, logs.String())
		}
	}
	broken = errors.New("журнал недоступен")
	cpuStatWrite(t, groups, "", 150e6)
	round()
	a.saveResources()
	if r := resourceRows(t, a, "laptop")["*"]; r.CPU == nil || math.Abs(*r.CPU-50./3600) > 1e-9 || !strings.Contains(logs.String(), "итоги закрытых областей") {
		t.Errorf("проход без журнала: %+v\n%s", r, logs.String())
	}
}

func TestRemoteSnapshotCounted(t *testing.T) {
	a := resourceApp(t)
	var logs strings.Builder
	a.log = slog.New(slog.NewTextHandler(&logs, nil))
	m := a.resources
	cfg := config.Default(a.home)
	cfg.Cpu.Mode = cpuwatch.ModeLog
	now := time.Date(2026, 12, 22, 10, 0, 0, 0, time.Local)
	base := pcSnapshot(t, "empty", 1)
	if a.cpuScript("pc", true) != cpuwatch.RemoteScript {
		t.Fatal("second SSH call must not sample again")
	}
	root := t.TempDir()
	cpuWrite(t, filepath.Join(root, "proc/sys/kernel/random/boot_id"), "boot")
	cpuWrite(t, filepath.Join(root, "proc/stat"), "cpu 10 0 0 99 3 0 0 0\n")
	cpuWrite(t, filepath.Join(root, "sys/fs/cgroup/one.service/memory.current"), "2500000000")
	cpuWrite(t, filepath.Join(root, "sys/block/sda/dev"), "8:0")
	cpuWrite(t, filepath.Join(root, "sys/block/sda/device/id"), "1")
	if err := os.MkdirAll(filepath.Join(root, "sys/block/sda/holders"), 0700); err != nil {
		t.Fatal(err)
	}
	cpuWrite(t, filepath.Join(a.home, "git/demo/README"), "")
	cfg.IO.Owners = map[string]string{"one.service": "demo-master"}
	a.cgroupDir = filepath.Join(root, "sys/fs/cgroup")
	a.cpuHosts(&cfg.Cpu)[0].root = filepath.Join(root, "proc")
	a.now = func() time.Time { return now }
	a.cpuRoundNow = a.now
	a.strayRead = func(context.Context, *cpuHost) ([]byte, error) { return []byte("##procs\n##strays\n##end\n"), nil }
	a.cpuRoundSample = func(ctx context.Context, h *cpuHost, at time.Time, all bool, cfg *cpuwatch.Config) (*cpuwatch.Sample, error) {
		s, err := a.cpuSample(ctx, h, at, all, cfg)
		if h.ssh == "pc" && (err != nil || s.UnderloadErr != nil || s.Load.Avg1 != 1 || s.Threads != 32) {
			t.Fatalf("regular sample: %+v %v", s, err)
		}
		return s, err
	}
	bin := t.TempDir()
	for i := range 3 {
		cpuStatWrite(t, filepath.Join(root, "sys/fs/cgroup"), "", int64(i+1)*10e6)
		cpuStatWrite(t, filepath.Join(root, "sys/fs/cgroup"), "one.service", int64(i+1)*8e6)
		cpuWrite(t, filepath.Join(root, "sys/fs/cgroup/io.stat"), fmt.Sprintf("8:0 rbytes=%d wbytes=0", int64(i+1)*1e9))
		section := pcSection(t, a, root, bin)
		if i == 1 {
			section = bytes.TrimSuffix(section, []byte("##resources/end\n"))
		}
		a.cpuRemoteRead = func(context.Context, *cpuHost, bool) ([]byte, error) { return append([]byte(base), section...), nil }
		if err := a.resourceCPURound(t.Context(), &cfg); err != nil {
			t.Fatal(err)
		}
		if (m.pc == nil) != (i == 1) {
			t.Fatalf("round %d: missing or accepted broken snapshot: %s", i, section)
		}
		now = now.Add(time.Minute)
	}
	a.saveResources()
	if r := resourceRows(t, a, "laptop")["git/demo"]; r.CPU == nil || *r.CPU != 16./3600 {
		t.Fatalf("local project: %+v %v %s", r, resourceRows(t, a, "laptop"), logs.String())
	}
	if r := resourceRows(t, a, "laptop")["*"]; r.Read == nil || *r.Read != 2 {
		t.Fatalf("local disk: %+v", r)
	}
	got := resourceRows(t, a, "pc")
	if r := got["git/demo"]; r.CPU == nil || *r.CPU != 16./3600 || r.Peak == nil || *r.Peak != 2.5 || r.Hours != 2./60 {
		t.Fatalf("PC project: %+v", r)
	}
	if r := got["*"]; r.CPU == nil || *r.CPU != 20./3600 || r.Read == nil || *r.Read != 2 {
		t.Fatalf("PC total: %+v", r)
	}
}

func TestProjectOfTestWorkerSession(t *testing.T) {
	a := resourceApp(t)
	cfg := cpuwatch.Default(a.home)
	cfg.Workers = filepath.Join(a.home, "jobs")
	a.workerUnitsDir = t.TempDir() // на PC папок бойцов ноутбука нет
	const id = "1221-2359-try"
	tree := filepath.Join(a.home, ".cache/worktrees/alias/run")
	cpuWrite(t, filepath.Join(tree, ".git"), "gitdir: "+a.home+"/work/A/.git/worktrees/run\n")
	cpuWrite(t, filepath.Join(cfg.Workers, id, "job.json"), fmt.Sprintf(`{"id":%q,"dir":%q,"master":"misleading-master"}`, id, tree))
	cpuWrite(t, filepath.Join(a.home, "git/B/README"), "")
	cpuWrite(t, filepath.Join(a.home, "git/service/README"), "")
	cpuWrite(t, filepath.Join(a.home, ".config/cl/names.tsv"), "~/git/service\tcustom\n~/work/other\tshop-master\n~/git/renamed\tstorage-master\n")
	cpuWrite(t, filepath.Join(a.home, "git/renamed/README"), "")
	cpuWrite(t, filepath.Join(a.home, "work/shop/README"), "")
	cpuWrite(t, filepath.Join(a.home, "work/other/README"), "")
	cpuWrite(t, filepath.Join(a.reg.Dir, "22.json"), fmt.Sprintf(`{"pid":22,"procStart":"123","name":"operator","cwd":%q}`, filepath.Join(a.home, "work/C/src")))
	cpuWrite(t, filepath.Join(a.reg.ProcRoot, "22/stat"), "22 (claude) S "+strings.Repeat("0 ", 18)+"123 0 0\n")
	cpuWrite(t, filepath.Join(a.reg.Dir, "23.json"), fmt.Sprintf(`{"pid":23,"procStart":"123","name":"git-admin","cwd":%q}`, filepath.Join(a.home, "git")))
	cpuWrite(t, filepath.Join(a.reg.ProcRoot, "23/stat"), "23 (claude) S "+strings.Repeat("0 ", 18)+"123 0 0\n")
	for pid, name := range map[string]string{"24": "B-master", "25": "cwd-57"} { // мастер и случайная сессия в домашней папке
		cpuWrite(t, filepath.Join(a.reg.Dir, pid+".json"), fmt.Sprintf(`{"pid":%s,"procStart":"123","name":%q,"cwd":%q}`, pid, strings.ToLower(name), a.home))
		cpuWrite(t, filepath.Join(a.reg.ProcRoot, pid, "stat"), pid+" (claude) S "+strings.Repeat("0 ", 18)+"123 0 0\n")
	}
	p := a.resourceProjects()
	p.services = map[string]string{"daemon.service": "custom", "match-*": "A-master", "match-b-*": "custom", "lane-*.service": "custom"}
	id64 := func(c string) string { return strings.Repeat(c, 64) }
	p.containers = map[string]map[string]string{
		"laptop": {id64("a"): "b-test-pg", id64("b"): "match-b-1", id64("c"): "wolf", id64("d"): "", id64("e"): "shop-test-pg", id64("f"): "storage-pg"},
		"pc":     {id64("a"): "b", id64("e"): "shop-test-pg-port"},
	}
	p.resolver = a.cpuResolver(&cfg)
	p.resolver.GraftHeavyDir = t.TempDir()
	cpuWrite(t, filepath.Join(p.resolver.GraftHeavyDir, "graft-heavy-99.scope"), "B:test\n")
	const worker = "/agent-operator-1.scope/worker-job-" + id + ".service"
	p.hints = map[string]resourceHint{
		"/worker-other.scope":   {Description: "worker job " + id + " command"},
		"/worker-tree.scope":    {Description: "worker pc tree=" + tree + " command"},
		"/worker-bare.scope":    {Description: "worker pc command"},
		"worker-short.scope":    {Description: "worker pc tree=" + tree},
		"/graft-heavy-88.scope": {Kind: "B:test", Root: filepath.Join(a.home, "git", "A")},
		"/graft-heavy-87.scope": {Kind: "me:exec:env", Cwd: filepath.Join(a.home, ".cache/worktrees/B/fix/x")},
		"/graft-heavy-86.scope": {Kind: "me:exec:env", Cwd: "/slot-2/service/bot", Root: "/slot-2/service"},
	}
	// Тесты в копии репозитория: папка проекта не даёт, решает запустивший — сессия, боец или (терминал) никто.
	clone := t.TempDir()
	p.resolver.ProcRoot = t.TempDir()
	for i, launcher := range []string{"/agents.slice/agent-operator-1.scope", "/agents.slice/worker-job-" + id + ".service", "/app.slice/konsole.scope"} {
		pid, parent := strconv.Itoa(70+i), strconv.Itoa(80+i)
		procDir := filepath.Join(p.resolver.ProcRoot, pid)
		cpuWrite(t, filepath.Join(procDir, "stat"), pid+" (graft) S "+parent+" "+strings.Repeat("0 ", 17)+"123 0 0\n")
		cpuWrite(t, filepath.Join(procDir, "cgroup"), "0::/graft-heavy-"+pid+".scope\n")
		if err := os.Symlink(clone, filepath.Join(procDir, "cwd")); err != nil {
			t.Fatal(err)
		}
		cpuWrite(t, filepath.Join(p.resolver.ProcRoot, parent, "stat"), parent+" (bash) S 1 "+strings.Repeat("0 ", 17)+"123 0 0\n")
		cpuWrite(t, filepath.Join(p.resolver.ProcRoot, parent, "cgroup"), "0::"+launcher+"\n")
	}
	for _, tc := range []struct{ host, path, project, part string }{
		{"laptop", "/graft-heavy-70.scope", "work/C", "тесты"},
		{"laptop", "/graft-heavy-71.scope", "work/A", "тесты"},
		{"laptop", "/graft-heavy-72.scope", "", ""},
		{"laptop", worker + "/graft-heavy-99.scope", "git/B", "тесты"},
		{"laptop", worker, "work/A", "бойцы"},
		{"laptop", "/agent-operator-1.scope", "work/C", "сессии"},
		{"laptop", "/daemon.service", "git/service", "служба"},
		{"laptop", "/unknown.service", "", ""},
		{"laptop", "/agents.slice/agent-git-admin-1.scope", "git-admin", "сессии"},
		{"laptop", "/app.slice/lane-night.service", "git/service", "служба"},
		{"laptop", "/system.slice/docker-" + id64("a") + ".scope", "git/B", "контейнеры"},
		{"pc", "/system.slice/docker-" + id64("a") + ".scope", "git/B", "контейнеры"},
		{"laptop", "/system.slice/docker-" + id64("b") + ".scope", "git/service", "контейнеры"},
		{"laptop", "/system.slice/docker-" + id64("c") + ".scope", "", "контейнеры"},
		{"laptop", "/system.slice/docker-" + id64("e") + ".scope", "work/shop", "контейнеры"},
		{"pc", "/system.slice/docker-" + id64("e") + ".scope", "work/shop", "контейнеры"},
		{"laptop", "/system.slice/docker-" + id64("f") + ".scope", "git/renamed", "контейнеры"}, // по имени мастера
		{"laptop", "/agents.slice/agent-b-master-1.scope", "git/B", "сессии"},
		{"laptop", "/agents.slice/agent-cwd-57-1.scope", "", ""},
		{"laptop", "/system.slice/docker-" + id64("d") + ".scope", "", ""},
		{"laptop", "/system.slice/sshd.service", "", "система"},
		{"laptop", "/user.slice/user@1000.service/init.scope", "", "система"},
		{"laptop", "/user.slice/user@1000.service/session.slice/plasma.service", "", "программы"},
		{"laptop", "/user.slice/user@1000.service/app.slice/app-chrome-1.scope", "", "программы"},
		{"pc", "/user.slice/user@1000.service/app.slice/app-graft.slice/x.scope", "", ""},
		{"pc", "/worker-other.scope", "work/A", "бойцы"},
		{"pc", "/worker-tree.scope", "work/A", "бойцы"},
		{"pc", "/worker-bare.scope", "", ""},
		{"pc", "/agents.slice/worker-short.scope", "work/A", "бойцы"},
		{"pc", "/graft-heavy-88.scope", "git/B", "тесты"},
		{"pc", "/graft-heavy-87.scope", "git/B", "тесты"},
		{"pc", "/graft-heavy-86.scope", "git/service", "тесты"},
	} {
		got := p.owner(tc.host, tc.path)
		if got.Project != tc.project || got.Part != tc.part {
			t.Errorf("%s: got %+v, want %s %s", tc.path, got, tc.project, tc.part)
		}
	}
	if p.err != nil {
		t.Fatal(p.err)
	}
	bad := filepath.Join(a.home, "git/B/bad")
	if err := os.MkdirAll(bad, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(".git", filepath.Join(bad, ".git")); err != nil {
		t.Fatal(err)
	}
	if got := p.folder(bad); got != "git/B" || p.err == nil {
		t.Errorf("папка с непрочитанным .git: %q, ошибка %v; ждали git/B и ошибку", got, p.err)
	}
}

func TestDiskSpaceFromWalk(t *testing.T) {
	a := resourceApp(t)
	cpuWrite(t, filepath.Join(a.home, "git/demo/README"), "")
	tree := filepath.Join(a.home, ".cache/worktrees/demo/run")
	cpuWrite(t, filepath.Join(tree, ".git"), "gitdir: "+a.home+"/git/demo/.git/worktrees/run\n")
	owners := &disk.Owners{Table: map[string]string{"/cache/x": "demo-master"}, Lead: "demo-master"}
	a.resourceWalk(owners, map[string]disk.Usage{
		tree: {Bytes: 1e9}, "/cache/x": {Bytes: 25e8, Blocks: 99}, "/cache/x/nested": {Bytes: 1e9}, "/other": {Bytes: 2e9},
	})
	got := resourceRows(t, a, "laptop")
	for key, want := range map[string]float64{"git/demo": 3.5, "": 2, "*": 5.5} {
		if r := got[key]; r.Disk == nil || *r.Disk != want {
			t.Errorf("disk %q: %+v, want %g", key, r, want)
		}
	}
	if resourceRows(t, a, "pc")["*"].Disk != nil {
		t.Fatal("PC did not have a walk")
	}
}

// Обход диска начался до полуночи, а кончился после неё: место записывается в новые сутки, а не пропадает.
func TestDiskSpaceAfterMidnight(t *testing.T) {
	a := resourceApp(t)
	now := time.Date(2026, 12, 23, 23, 59, 0, 0, time.Local)
	a.now = func() time.Time { return now }
	for range 2 {
		snap := map[string]resourcedays.Snapshot{"laptop": {Boot: "boot", Groups: map[string]resourcedays.Group{"/": {Inode: 1}}}}
		if err := a.resources.store.Tick(now, snap, func(string, string) resourcedays.Owner { return resourcedays.Owner{} }); err != nil {
			t.Fatal(err)
		}
		now = now.Add(2 * time.Minute)
	}
	a.resourceWalk(&disk.Owners{}, map[string]disk.Usage{"/other": {Bytes: 2e9}})
	if r := resourceRows(t, a, "laptop")["*"]; r.Day != "2026-12-24" || r.Disk == nil || *r.Disk != 2 {
		t.Fatalf("место после полуночи: %+v", r)
	}
}

// Номер процесса на ноутбуке занял другой: его cgroup не та, папка чужого проекта не берётся.
func TestLocalReusedPIDGivesNoProject(t *testing.T) {
	a := resourceApp(t)
	repo := filepath.Join(a.home, "git/demo")
	cpuWrite(t, filepath.Join(repo, ".git/HEAD"), "")
	cfg := cpuwatch.Default(a.home)
	p := a.resourceProjects()
	p.resolver = a.cpuResolver(&cfg)
	p.resolver.ProcRoot = t.TempDir()
	const scope = "/agents.slice/graft-heavy-98.scope"
	dir := filepath.Join(p.resolver.ProcRoot, "98")
	cpuWrite(t, filepath.Join(dir, "cgroup"), "0::"+scope+"\n")
	if err := os.Symlink(repo, filepath.Join(dir, "cwd")); err != nil {
		t.Fatal(err)
	}
	if got := p.processProject(scope, 98); got != "git/demo" {
		t.Fatalf("свой процесс: %q", got)
	}
	if got := p.processProject("/agents.slice/graft-heavy-99.scope", 98); got != "" {
		t.Fatalf("чужой процесс дал проект %q", got)
	}
}

// Ссылка в ~/work не отбирает сессию у проекта, на который ведёт, даже когда в таблице имён записана сама ссылка;
// имя, которое есть и в ~/git, и в ~/work, не называет ни одного проекта.
func TestResourceLinkedProject(t *testing.T) {
	for _, tc := range []struct {
		name, table, link string
		extra             string // ещё одна папка в доме
		sessions, folders map[string]string
	}{
		{"ссылка на проект из таблицы", "~/git/service", "x", "",
			map[string]string{"custom": "git/service", "x-master": "work/x"}, map[string]string{"service": "git/service", "x": "work/x"}},
		{"в таблице сама ссылка", "~/work/x", "x", "",
			map[string]string{"custom": "git/service", "x-master": "work/x"}, map[string]string{"service": "git/service", "x": "work/x"}},
		{"имя ссылки есть в git", "~/git/service", "x", "git/x",
			map[string]string{"custom": "git/service", "x-master": ""}, map[string]string{"service": "git/service", "x": ""}},
		{"ссылка названа как проект", "~/git/service", "service", "",
			map[string]string{"custom": "git/service", "service-master": ""}, map[string]string{"service": ""}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := resourceApp(t)
			for _, dir := range []string{"git/service", "git/demo", "work/other", tc.extra} {
				if err := os.MkdirAll(filepath.Join(a.home, dir), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			cpuWrite(t, filepath.Join(a.home, ".config/cl/names.tsv"), tc.table+"\tcustom\n")
			if err := os.Symlink(filepath.Join(a.home, "git/service"), filepath.Join(a.home, "work", tc.link)); err != nil {
				t.Fatal(err)
			}
			p := a.resourceProjects()
			if p.err != nil {
				t.Fatal(p.err)
			}
			tc.sessions["demo-master"], tc.sessions["other-master"] = "git/demo", "work/other"
			for name, key := range tc.sessions {
				if got := p.named(name); got != key {
					t.Errorf("сессия %s: проект %q, ждали %q", name, got, key)
				}
			}
			for name, key := range tc.folders {
				if got := p.byFolder[name]; got != key {
					t.Errorf("папка %s: проект %q, ждали %q", name, got, key)
				}
			}
		})
	}
}

// Ссылка названа так же, как сессия другого проекта: сессия остаётся у него.
func TestResourceLinkNamedAsSession(t *testing.T) {
	a := resourceApp(t)
	for _, dir := range []string{"git/service", "work"} {
		if err := os.MkdirAll(filepath.Join(a.home, dir), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	cpuWrite(t, filepath.Join(a.home, ".config/cl/names.tsv"), "~/git/service\tx-master\n")
	if err := os.Symlink(filepath.Join(a.home, "git/service"), filepath.Join(a.home, "work/x")); err != nil {
		t.Fatal(err)
	}
	p := a.resourceProjects()
	if p.err != nil {
		t.Fatal(p.err)
	}
	if got := p.named("x-master"); got != "git/service" {
		t.Errorf("сессия x-master: проект %q, ждали git/service", got)
	}
	if got := p.byFolder["x"]; got != "work/x" {
		t.Errorf("папка x: проект %q, ждали work/x", got)
	}
}

func TestResourceWorkerTreeNeedsOneCheckout(t *testing.T) {
	a := resourceApp(t)
	cfg := cpuwatch.Default(a.home)
	cfg.Workers = t.TempDir()
	a.workerUnitsDir = t.TempDir()
	const scope = "/agents.slice/worker-run.0123456789abcdef-command.scope"
	for i, key := range []string{"git/A", "work/B"} {
		id := fmt.Sprintf("1222-012%d-worker", i)
		unit := "worker-job-" + id
		cpuWrite(t, filepath.Join(a.workerUnitsDir, unit+".service", "cpu.stat"), "")
		cpuWrite(t, filepath.Join(cfg.Workers, id, "job.json"), fmt.Sprintf(`{"id":%q,"dir":%q,"master":"same","unit":%q}`, id, filepath.Join(a.home, key, "run"), unit))
		p := a.resourceProjects()
		p.resolver = a.cpuResolver(&cfg)
		want := "git/A"
		if i > 0 {
			want = ""
		}
		if got := p.owner("pc", scope); got.Project != want {
			t.Fatalf("%d: got %+v, want %s", i, got, want)
		}
	}
}

// Обрыв ssh на секции ресурсов: готовый замер CPU цел, пропущены только ресурсы.
func TestRemoteBrokenResourcesKeepCPU(t *testing.T) {
	a := resourceApp(t)
	bin := t.TempDir()
	reply := filepath.Join(bin, "reply")
	cpuWrite(t, reply, pcSnapshot(t, "empty", 1)+"##resources/v1\n{\"Boot\":")
	cpuWrite(t, filepath.Join(bin, "ssh"), "#!/bin/sh\ncat '"+reply+"'\nexit 255\n")
	if err := os.Chmod(filepath.Join(bin, "ssh"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	s, err := a.cpuRemote(t.Context(), &cpuHost{ssh: "pc"}, time.Now(), false)
	if err != nil || s.Load.Avg1 != 1 || s.Threads != 32 || a.resources.pc != nil {
		t.Fatalf("замер %+v, ресурсы %v, ошибка %v", s, a.resources.pc, err)
	}
	cpuWrite(t, reply, "##load\n")
	if s, err := a.cpuRemote(t.Context(), &cpuHost{ssh: "pc"}, time.Now(), false); err == nil {
		t.Fatalf("обрыв до конца замера CPU принят: %+v", s)
	}
}

// Номер процесса из имени scope занят другим процессом: его папка о проекте теста не говорит.
func TestRemoteReusedPIDGivesNoRepo(t *testing.T) {
	a := resourceApp(t)
	root := t.TempDir()
	repo := filepath.Join(root, "git/demo")
	cwd := filepath.Join(repo, "bot/lines") // репозиторий ищется вверх от рабочей папки
	if err := os.MkdirAll(cwd, 0o700); err != nil {
		t.Fatal(err)
	}
	// .git в папке выше — чужой мусор (22.12 песочница оставила /tmp/.git): имя даёт ближайший репозиторий.
	for _, dir := range []string{repo, root} {
		if err := os.MkdirAll(filepath.Join(dir, ".git"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	cpuWrite(t, filepath.Join(root, "proc/sys/kernel/random/boot_id"), "boot")
	cpuWrite(t, filepath.Join(root, "proc/stat"), "cpu 10 0 0 99 3 0 0 0\n")
	cpuStatWrite(t, filepath.Join(root, "sys/fs/cgroup"), "", 1)
	// Рядом с 0:: бывают строки cgroup v1, в любом порядке.
	for pid, lines := range map[string]string{
		"97": "0::/graft-heavy-97.scope\n2:cpu:/batch\n", "98": "2:cpu:/batch\n0::/graft-heavy-98.scope\n", "99": "0::/other.scope\n",
	} {
		cpuStatWrite(t, filepath.Join(root, "sys/fs/cgroup"), "graft-heavy-"+pid+".scope", 1)
		cpuWrite(t, filepath.Join(root, "proc", pid, "cgroup"), lines)
		if err := os.Symlink(cwd, filepath.Join(root, "proc", pid, "cwd")); err != nil {
			t.Fatal(err)
		}
	}
	section := pcSection(t, a, root, t.TempDir())
	if err := a.resources.parsePC(bytes.TrimPrefix(section, []byte("\n")), a.warnResources); err != nil {
		t.Fatal(err)
	}
	own := resourceHint{Cwd: cwd, Root: repo}
	if h := a.resources.hints; h["/graft-heavy-97.scope"] != own || h["/graft-heavy-98.scope"] != own || h["/graft-heavy-99.scope"] != (resourceHint{}) {
		t.Fatalf("папки тестов: %+v", h)
	}
}

// docker спрашивается только о новом id; сбой не запоминается, исчезнувший контейнер забывается.
func TestContainerNamesAskedOncePerContainer(t *testing.T) {
	m := &resourceMonitor{}
	snap := func(ids ...string) resourcedays.Snapshot {
		s := resourcedays.Snapshot{Groups: map[string]resourcedays.Group{"/": {}, "/system.slice/sshd.service": {}}}
		for _, id := range ids {
			s.Groups["/system.slice/docker-"+strings.Repeat(id, 64)+".scope"] = resourcedays.Group{}
		}
		return s
	}
	asked, warned := 0, 0
	var fail error
	round := func(s resourcedays.Snapshot) {
		m.nameContainers("pc", s, func() (map[string]string, error) {
			asked++
			return map[string]string{strings.Repeat("a", 64): "shop"}, fail
		}, func(string, error) { warned++ })
	}
	want := func(step string, calls, warns int, names map[string]string) {
		t.Helper()
		if asked != calls || warned != warns || !maps.Equal(m.containers["pc"], names) {
			t.Fatalf("%s: запросов %d, предупреждений %d, имена %v", step, asked, warned, m.containers["pc"])
		}
	}
	a, b := strings.Repeat("a", 64), strings.Repeat("b", 64)
	round(snap())
	want("без контейнеров", 0, 0, nil)
	fail = errors.New("нет демона")
	round(snap("a"))
	want("сбой", 1, 1, nil)
	fail = nil
	round(snap("a", "b"))
	want("новые", 2, 1, map[string]string{a: "shop", b: ""})
	round(snap("a", "b"))
	want("те же", 2, 1, map[string]string{a: "shop", b: ""})
	round(snap("b"))
	want("ушёл", 2, 1, map[string]string{b: ""})
}

// Скрипт PC зовёт docker, только когда в снимке есть id, которого aguard ещё не знает.
func TestRemoteScriptAsksDockerForNewContainers(t *testing.T) {
	a := resourceApp(t)
	root, bin, id := t.TempDir(), t.TempDir(), strings.Repeat("a", 64)
	cpuWrite(t, filepath.Join(root, "proc/sys/kernel/random/boot_id"), "boot")
	cpuWrite(t, filepath.Join(root, "proc/stat"), "cpu 10 0 0 99 3 0 0 0\n")
	cpuStatWrite(t, filepath.Join(root, "sys/fs/cgroup"), "", 2e6)
	cpuStatWrite(t, filepath.Join(root, "sys/fs/cgroup"), "docker-"+id+".scope", 1e6)
	if err := os.MkdirAll(filepath.Join(root, "sys/block"), 0700); err != nil {
		t.Fatal(err)
	}
	calls := filepath.Join(bin, "calls")
	docker := func(body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(bin, "docker"), []byte("#!/bin/sh\necho x >> "+calls+"\n"+body+"\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	round := func(wantName string, wantKnown bool, wantCalls int) {
		t.Helper()
		section := pcSection(t, a, root, bin)
		if err := a.resources.parsePC(bytes.TrimPrefix(section, []byte("\n")), func(string, error) {}); err != nil {
			t.Fatalf("%v: %s", err, section)
		}
		name, known := a.resources.containers["pc"][id]
		b, err := os.ReadFile(calls)
		if err != nil {
			t.Fatal(err)
		}
		if n := bytes.Count(b, []byte("x")); name != wantName || known != wantKnown || n != wantCalls {
			t.Fatalf("имя %q (известен %v), вызовов docker %d", name, known, n)
		}
	}
	docker("exit 1")
	round("", false, 1) // сбой docker не роняет снимок и не запоминается
	docker("echo " + id + " shop-test-pg")
	round("shop-test-pg", true, 2)
	round("shop-test-pg", true, 2)
}
