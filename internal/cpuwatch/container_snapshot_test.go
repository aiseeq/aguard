package cpuwatch

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/testutil"
	"github.com/aiseeq/akit/v2/pressure"
	"github.com/aiseeq/akit/v2/proc"
)

var (
	boxID  = strings.Repeat("a1", 32)
	nextID = strings.Repeat("b2", 32)
)

// Хозяина называет только `docker run` этой машины: имя — из его ключей, а не из команды внутри контейнера.
func TestDockerRunContainerName(t *testing.T) {
	for line, want := range map[string]string{
		"docker run --rm --name box image":                                  "box",
		"docker run --name=box image":                                       "box",
		"docker container run --name box image":                             "box",
		"docker run -it -v /a:/b -e K=V --network net --name box image arg": "box",
		"docker run -itv /a:/b --init --read-only --name box image":         "box",
		"docker run -v/a:/b -d --name box image":                            "box",
		"docker run --name old --name box image":                            "box",
		"docker run image --name box":                                       "",
		"docker run --rm image run --name box":                              "",
		"docker run -e --name box image":                                    "",
		"docker run --label --name box image":                               "",
		"docker run -- image --name box":                                    "",
		"docker run image":                                                  "",
		"docker run --name":                                                 "",
		"docker logs -f box":                                                "",
		"docker wait box":                                                   "",
		"docker exec --name box run":                                        "",
		"docker start -a box":                                               "",
		"docker container logs run --name box":                              "",
		"docker compose run --name box service":                             "",
		"docker -H ssh://pc run --name box image":                           "",
		"docker --context pc run --name box image":                          "",
		"/bin/sh /usr/bin/docker run --name box image":                      "",
		"docker": "",
		"docker run --rm --log-driver none -v /w:/work:z --name box --entrypoint /work/play img -name other": "box",
	} {
		if got := runContainerName(strings.Fields(line)); got != want {
			t.Errorf("%s: %q, ждали %q", line, got, want)
		}
	}
}

// Образ и команда контейнера без --name — вызов из случая 28.12.2026 13:40.
func TestParseDockerRun(t *testing.T) {
	for line, want := range map[string]proc.DockerRun{
		"docker run --rm --network host --ipc host --user 1000:1000 -e HOME=/tmp -v /w:/w:ro -w /s img:v1 node cli.js test -g x": {Image: "img:v1", Cmd: []string{"node", "cli.js", "test", "-g", "x"}},
		"docker run -d img":              {Image: "img", Detach: true},
		"docker run -itd -p 1:1 img":     {Image: "img", Detach: true},
		"docker run --detach img":        {Image: "img", Detach: true},
		"docker run --detach=false img":  {Image: "img"},
		"docker run -d=false img":        {Image: "img"},
		"docker run -edebug=1 img -d":    {Image: "img", Cmd: []string{"-d"}},
		"docker run --name box -- img c": {Name: "box", Image: "img", Cmd: []string{"c"}},
		"docker run --rm":                {},
	} {
		got, ok := ParseDockerRun(strings.Fields(line))
		if !ok || got.Name != want.Name || got.Detach != want.Detach || got.Image != want.Image || !slices.Equal(got.Cmd, want.Cmd) {
			t.Errorf("%s: %+v, ждали %+v", line, got, want)
		}
	}
}

func TestContainerLine(t *testing.T) {
	at := time.Date(2026, 12, 27, 18, 9, 4, 0, time.FixedZone("CET", 3600))
	for line, want := range map[string]Container{
		boxID + " box": {ID: boxID, Name: "box"},
		boxID + " web/link,box 2026-12-27 18:09:04 +0100 CET ":         {ID: boxID, Name: "box", Created: at},
		boxID + " box 2026-12-27 18:09:04 +0100 CET /srv/my shop/base": {ID: boxID, Name: "box", Created: at, ComposeDir: "/srv/my shop/base"},
		boxID + " box когда-то":                                        {ID: boxID, Name: "box"},
		"##tasks":                                                      {},
		boxID[:12] + " box":                                            {},
	} {
		got, ok := ParseContainer(line)
		if ok != (want.ID != "") || !got.Created.Equal(want.Created) {
			t.Errorf("%q: %+v, %v", line, got, ok)
		}
		if got.Created = want.Created; got != want {
			t.Errorf("%q: %+v, ждали %+v", line, got, want)
		}
	}
}

const (
	boxBoot  = 1_700_000_000
	boxStart = 500_000 // такты: клиент начался через 5000 с после загрузки
)

func boxCreated(after time.Duration) string {
	return time.Unix(boxBoot+boxStart/100, 0).Add(after).Format("2006-01-02 15:04:05 -0700 MST")
}

type boxClient struct {
	pid                int
	argv, cgroup, kind string
	cwd, ssh           string
}

// boxPC — снимок PC через RemoteScript: в контейнере box 8 готовых из 32 потоков; docker — тело команды docker, clients — живые процессы docker.
func boxPC(t *testing.T, docker string, clients ...boxClient) *Sample {
	t.Helper()
	root := t.TempDir()
	boxProc(t, root, "/system.slice/docker-"+boxID+".scope", clients)
	return boxRead(t, root, docker)
}

func boxRead(t *testing.T, root, docker string) *Sample {
	t.Helper()
	bin, _, _ := strings.Cut(testutil.FakeCommand(t, "docker", docker), string(os.PathListSeparator))
	path := bin + string(os.PathListSeparator) + testutil.FakeCommand(t, "graft", `echo '{"waits":[]}'`)
	s, err := ParseRemote(runScriptEnv(t, root, "tasks", []string{"PATH=" + path}), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	s.OverloadRatio = DefaultOverloadRatio
	return s
}

func boxProc(t *testing.T, root, cgroup string, clients []boxClient) {
	t.Helper()
	p := filepath.Join(root, "p")
	stat := &strings.Builder{}
	stat.WriteString("cpu 1 2 3\n")
	for i := range 32 {
		fmt.Fprintf(stat, "cpu%d 1 2 3\n", i)
	}
	fmt.Fprintf(stat, "btime %d\nprocs_running 9\n", boxBoot)
	write(t, filepath.Join(p, "stat"), stat.String())
	write(t, filepath.Join(p, "loadavg"), "49.50 1 1 9/32 1\n")
	write(t, filepath.Join(p, "uptime"), "7200.00 100.00\n")
	process := func(pid, threads int, comm, cgroup, argv string) string {
		dir := filepath.Join(p, fmt.Sprint(pid))
		state := "S"
		if threads > 0 {
			state = "R"
		}
		for tid := pid; tid < pid+max(threads, 1); tid++ {
			write(t, filepath.Join(dir, "task", fmt.Sprint(tid), "stat"), fmt.Sprintf("%d (%s) %s 1 2 3 4 5 6 7 8 9 10 11 12 13 14 15 16 17 18 19\n", tid, comm, state))
		}
		write(t, filepath.Join(dir, "comm"), comm+"\n")
		write(t, filepath.Join(dir, "cgroup"), "0::"+cgroup+"\n")
		write(t, filepath.Join(dir, "stat"), fmt.Sprintf("%d (%s) %s 1 2 3 4 5 6 7 8 9 10 1200 300 15 16 17 18 19 20 %d\n", pid, comm, state, boxStart))
		write(t, filepath.Join(dir, "cmdline"), argv)
		return dir
	}
	process(7001, 8, "game", cgroup, "game\x00")
	for _, c := range clients {
		// Настоящие клиенты длиннее предела команды в строке снимка: имя контейнера стоит за ним.
		argv := strings.Replace(c.argv, "docker run", "docker run -v /srv/"+strings.Repeat("x", 400)+":/w", 1)
		dir := process(c.pid, 0, "docker", c.cgroup, strings.ReplaceAll(argv, " ", "\x00")+"\x00")
		write(t, filepath.Join(dir, "environ"), "SSH_CONNECTION="+c.ssh+"\x00")
		if c.cwd != "" {
			if err := os.Symlink(c.cwd, filepath.Join(dir, "cwd")); err != nil {
				t.Fatal(err)
			}
		}
		if c.kind != "" {
			write(t, filepath.Join(root, "runtime", "graft", "heavy", filepath.Base(c.cgroup)), c.kind+"\n")
		}
	}
}

// boxResolver — проекты shop и forge ноутбука, по папке на каждый.
func boxResolver(t *testing.T) *Resolver {
	t.Helper()
	home := t.TempDir()
	for _, repo := range []string{"shop", "forge"} {
		if err := os.MkdirAll(filepath.Join(home, "git", repo), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	return &Resolver{Home: home, MasterForRepo: func(dir string) (string, error) { return filepath.Base(dir) + "-master", nil }}
}

func boxLine(id, name string, after time.Duration, compose string) string {
	return "echo '" + id + " " + name + " " + boxCreated(after) + " " + compose + "'\n"
}

// Мастер контейнера на PC — только доказанный: единственный живой `docker run`, создавший контейнер, или папка compose.
// Кто смотрит чужой контейнер (logs, wait), письма за него не получает.
func TestRemoteContainerMaster(t *testing.T) {
	r := boxResolver(t)
	shop, forge := filepath.Join(r.Home, "git", "shop"), filepath.Join(r.Home, "git", "forge")
	client := func(pid int, argv, cwd string) boxClient {
		return boxClient{pid: pid, argv: argv, cwd: cwd, cgroup: fmt.Sprintf("/app-graft.slice/graft-heavy-%d.scope", pid)}
	}
	const run = "docker run --rm --name box image play"
	fresh := boxLine(boxID, "box", time.Second, "")
	for name, c := range map[string]struct {
		docker  string
		clients []boxClient
		want    string
	}{
		"docker run":             {fresh, []boxClient{client(7100, run, shop)}, "shop-master"},
		"чужой logs -f":          {fresh, []boxClient{client(7100, "docker logs -f box", forge)}, ""},
		"чужой wait":             {fresh, []boxClient{client(7100, "docker wait box", forge)}, ""},
		"run и чужие logs, wait": {fresh, []boxClient{client(7100, run, shop), client(7101, "docker logs -f box", forge), client(7102, "docker wait box", forge)}, "shop-master"},
		"два клиента одного имени":        {fresh, []boxClient{client(7100, run, shop), client(7101, run, forge)}, ""},
		"два клиента одного хозяина":      {fresh, []boxClient{client(7100, run, shop), client(7101, run, shop)}, ""},
		"клиент другого контейнера":       {fresh, []boxClient{client(7100, "docker run --name crate image", forge)}, ""},
		"имя заняли заново":               {boxLine(boxID, "box", 5*time.Minute, ""), []boxClient{client(7100, run, forge)}, ""},
		"контейнер старше клиента":        {boxLine(boxID, "box", -time.Minute, ""), []boxClient{client(7100, run, forge)}, ""},
		"время контейнера неизвестно":     {"echo " + boxID + " box\n", []boxClient{client(7100, run, forge)}, ""},
		"хозяин клиента неизвестен":       {fresh, []boxClient{client(7100, run, t.TempDir())}, ""},
		"клиента нет":                     {fresh, nil, ""},
		"compose":                         {boxLine(boxID, "box", 0, shop), nil, "shop-master"},
		"compose во вложенной папке":      {boxLine(boxID, "box", 0, shop+"/deploy/my base"), nil, "shop-master"},
		"compose и чужой logs -f":         {boxLine(boxID, "box", 0, shop), []boxClient{client(7100, "docker logs -f box", forge)}, "shop-master"},
		"compose вне проектов":            {boxLine(boxID, "box", 0, "/srv/media"), nil, ""},
		"docker run раньше папки compose": {boxLine(boxID, "box", 0, forge), []boxClient{client(7100, run, shop)}, "shop-master"},
	} {
		t.Run(name, func(t *testing.T) {
			s := boxPC(t, c.docker, c.clients...)
			if s.Docker.Err != nil || !s.HasContainers() {
				t.Fatalf("раздел docker: %+v", s.Docker)
			}
			owner := WithContainers(r.RemoteOwnerFor(s.Tasks), r.ContainerOwners(s, true))
			v := (&Host{Name: "pc"}).Judge(s, owner)
			if want := (Owner{Master: c.want, Kind: KindDocker, Label: "box"}); len(v.Loads) != 1 || v.Loads[0].Owner != want || v.Loads[0].N != 8 {
				t.Fatalf("задачи контейнера: %+v, ждали %+v", v.Loads, want)
			}
			if err := r.Err(); err != nil {
				t.Error(err)
			}
		})
	}
}

// Хозяин контейнера из настройки — последний источник: он называет мастера, когда клиент и compose его не дали.
func TestRemoteContainerConfiguredMaster(t *testing.T) {
	r := boxResolver(t)
	r.ContainerMaster = func(name string) string { return map[string]string{"box": "games-master"}[name] }
	outside := boxClient{pid: 7100, argv: "docker run --name box image", cwd: t.TempDir(), cgroup: "/app-graft.slice/graft-heavy-42.scope"}
	inside := outside
	inside.cwd = filepath.Join(r.Home, "git", "shop")
	for name, c := range map[string]struct {
		docker  string
		clients []boxClient
		want    string
	}{
		"папка клиента вне проектов": {boxLine(boxID, "box", 0, ""), []boxClient{outside}, "games-master"},
		"клиента нет":                {boxLine(boxID, "box", 0, ""), nil, "games-master"},
		"клиент важнее":              {boxLine(boxID, "box", 0, ""), []boxClient{inside}, "shop-master"},
		"compose важнее":             {boxLine(boxID, "box", 0, inside.cwd), nil, "shop-master"},
		"другое имя":                 {boxLine(boxID, "crate", 0, ""), nil, ""},
	} {
		t.Run(name, func(t *testing.T) {
			if got := r.ContainerOwners(boxPC(t, c.docker, c.clients...), true)(boxID); got.Master != c.want {
				t.Fatalf("владелец %+v, ждали %q", got, c.want)
			}
		})
	}
}

// Доля CPU контейнера требует имён только в перегрузку: иначе docker спрашивали бы на каждом проходе.
func TestHasContainersByCPUShare(t *testing.T) {
	for load, want := range map[float64]bool{1: false, 100: true} {
		s := &Sample{Load: pressure.LoadAvg{Avg1: load}, Threads: 4, OverloadRatio: 1.5, CPULoads: []Load{{Owner: Owner{Kind: KindDocker, Label: boxID}}}}
		if got := s.HasContainers(); got != want {
			t.Errorf("load average %v: %v, ждали %v", load, got, want)
		}
	}
}

// Папка compose вне известных проектов, но в репозитории PC, — проект этого репозитория.
func TestRemoteContainerComposeRepository(t *testing.T) {
	r := boxResolver(t)
	repo := filepath.Join(t.TempDir(), "shop")
	write(t, filepath.Join(repo, ".git"), "")
	s := boxPC(t, boxLine(boxID, "box", 0, repo+"/deploy"))
	if got := r.ContainerOwners(s, true)(boxID); got.Master != "shop-master" {
		t.Fatalf("%+v из %+v", got, s.Docker)
	}
}

// Клиент без своей папки берёт хозяина соседей по scope graft-heavy, а владельцев самого снимка не меняет.
func TestRemoteContainerClientInheritsScope(t *testing.T) {
	r := boxResolver(t)
	const scope = "/app-graft.slice/graft-heavy-42.scope"
	s := boxPC(t, boxLine(boxID, "box", 0, ""), boxClient{pid: 7100, argv: "docker run --name box image", cgroup: scope, cwd: t.TempDir()})
	s.Tasks = append(s.Tasks, Task{Pid: 7200, N: 1, Comm: "bash", Cgroup: scope, Cwd: filepath.Join(r.Home, "git", "shop")})
	if got := r.ContainerOwners(s, true)(boxID); got.Master != "shop-master" {
		t.Fatalf("%+v", got)
	}
}

// docker PC молчит, висит или пишет непонятное — снимок цел, контейнер остаётся с коротким id, причина названа.
func TestRemoteContainerDockerFails(t *testing.T) {
	r := boxResolver(t)
	for name, c := range map[string]struct{ docker, label string }{
		"ошибка":            {"exit 1", boxID[:12]},
		"висит":             {"sleep 30", boxID[:12]},
		"непонятная строка": {"echo '##end'\n" + boxLine(boxID, "box", 0, ""), "box"},
	} {
		t.Run(name, func(t *testing.T) {
			start := time.Now()
			s := boxPC(t, c.docker)
			if took := time.Since(start); took > 8*time.Second {
				t.Errorf("docker держал снимок %v", took)
			}
			if s.Docker.Err == nil || len(s.Tasks) != 1 || s.Tasks[0].N != 8 {
				t.Fatalf("снимок: %+v, docker %v", s.Tasks, s.Docker.Err)
			}
			if got := r.ContainerOwners(s, true)(boxID); got != (Owner{Kind: KindDocker, Label: c.label}) {
				t.Errorf("владелец %+v", got)
			}
		})
	}
}

// Без контейнера среди готовых задач docker PC не спрашивают.
func TestRemoteDockerAskedOnlyForContainer(t *testing.T) {
	for cgroup, want := range map[string]bool{"/system.slice/docker-" + boxID + ".scope": true, "/system.slice/docker.service": false} {
		root := t.TempDir()
		boxProc(t, root, cgroup, nil)
		calls := filepath.Join(root, "calls")
		s := boxRead(t, root, "echo x >> "+calls+"\n"+boxLine(boxID, "box", 0, ""))
		if _, err := os.Stat(calls); (err == nil) != want || (len(s.Docker.Containers) == 1) != want {
			t.Errorf("%s: docker спрошен %v, контейнеры %+v", cgroup, err == nil, s.Docker.Containers)
		}
	}
}

// Свой docker run на ноутбуке узнаётся по /proc: имя контейнера — за пределом любой обрезки, чужой logs не в счёт.
func TestLocalDockerClients(t *testing.T) {
	root := t.TempDir()
	for pid, argv := range map[string]string{
		"100": "docker\x00run\x00-v\x00/srv/" + strings.Repeat("x", 5000) + "\x00--name\x00box\x00image\x00",
		"101": "docker\x00logs\x00-f\x00box\x00",
	} {
		write(t, filepath.Join(root, pid, "cmdline"), argv)
		write(t, filepath.Join(root, pid, "cgroup"), "0::"+userSlice+"/agents.slice/agent-lead-666971.scope\n")
		write(t, filepath.Join(root, pid, "environ"), "")
	}
	at := time.Unix(boxBoot, 0)
	ps := []Process{{Task: Task{Pid: 100, Comm: "docker"}, StartedAt: at}, {Task: Task{Pid: 101, Comm: "docker"}, StartedAt: at},
		{Task: Task{Pid: 102, Comm: "docker"}}, {Task: Task{Pid: 103, Comm: "game"}}} // 102 завершился до чтения
	got, err := ReadDockerClients(root, ps)
	if err != nil || len(got) != 1 || got[0].Task.Pid != 100 || got[0].Container != "box" || !got[0].Started.Equal(at) {
		t.Fatalf("%+v, %v", got, err)
	}
	if o := (&Resolver{}).Owner(&got[0].Task); o.Master != "lead" {
		t.Errorf("хозяин клиента %+v", o)
	}
}

// В сводке лиду контейнеры без мастера названы по убыванию, первые пять, остальные — числом; соседние виды остались.
func TestLeadMessageContainers(t *testing.T) {
	load := func(kind, label string, n int) Load { return Load{Owner: Owner{Kind: kind, Label: label}, N: n} }
	v := &Verdict{Over: true, Runnable: 40, Threads: 32, Loads: []Load{load(KindSystem, "", 2), load(KindDocker, "beta", 4), load(KindDocker, "alpha", 4),
		load(KindDocker, "gamma", 9), load(KindDocker, "delta", 3), load(KindDocker, "zeta", 1), load(KindDocker, "eta", 2), load(KindDocker, "theta", 1)}}
	got := LeadMessage("pc", v, nil, time.Now())
	if want := "контейнер gamma 9, контейнер alpha 4, контейнер beta 4, контейнер delta 3, контейнер eta 2, ещё 2 контейнера с 2 готовыми, система 2"; !strings.Contains(got, want) {
		t.Errorf("нет %q в\n%s", want, got)
	}
	v.Loads = v.Loads[:6]
	if got := LeadMessage("pc", v, nil, time.Now()); strings.Contains(got, "ещё") {
		t.Errorf("пять контейнеров названы все:\n%s", got)
	}
}
