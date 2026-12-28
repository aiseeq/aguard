package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/selinux"
	"github.com/aiseeq/aguard/internal/testutil"
	"github.com/aiseeq/akit/v2/proc"
)

const (
	playwrightRun   = "docker run --rm --network host --ipc host playwright:v1 node cli.js test"
	playwrightLabel = "system_u:object_r:container_file_t:s0:c1022,c1023" // из записи отказа postgres 28.12.2026 13:40
)

// dockerRig — подставной docker: контейнеры из списка, kill их останавливает. Клиент `docker run` — настоящий процесс с
// именем docker и такой же командной строкой, пострадавшая служба — тоже процесс, но вне cgroup агентов.
type dockerRig struct {
	*selinuxRig
	victims []int
	tag     string // метка образов этого теста вместо v1: /proc общий, и параллельные тесты и прогоны нашли бы docker run друг друга

	mu     sync.Mutex
	all    []selinux.Container
	killed []string
	stuck  bool // kill не помогает
}

var dockerImages atomic.Int64

func newDockerRig(t *testing.T, unit string) *dockerRig {
	t.Helper()
	d := &dockerRig{selinuxRig: newSelinuxRig(t, unit, nil), tag: fmt.Sprintf("v%d-%d", os.Getpid(), dockerImages.Add(1))}
	for range 3 {
		tree := testutil.StartAgentTree(t, "sleep 88; true")
		root, _, pid := selinuxCommand(t, tree.Commands[0])
		t.Cleanup(func() { stopSelinuxTest(d.selinuxRig, tree.Commands[0], root.Start) })
		d.victims = append(d.victims, pid)
	}
	agent := d.w.finder.Cgroup
	d.w.finder.Cgroup = func(pid int) (string, error) {
		if slices.Contains(d.victims, pid) {
			return "/system.slice/postgresql.service", nil
		}
		return agent(pid)
	}
	d.w.finder.Tmpfs = func() ([]string, error) { return []string{"/dev/shm", "/tmp"}, nil } // в песочнице их может не быть
	d.w.finder.Label = func(string) (string, error) { return "system_u:object_r:tmpfs_t:s0", nil }
	d.w.docker.list = func(context.Context) ([]selinux.Container, error) {
		d.mu.Lock()
		defer d.mu.Unlock()
		return slices.Clone(d.all), nil
	}
	d.w.docker.kill = func(_ context.Context, id string) error {
		d.mu.Lock()
		defer d.mu.Unlock()
		d.killed = append(d.killed, id)
		if d.stuck {
			return errors.New("permission denied")
		}
		for i := range d.all {
			d.all[i].Running = d.all[i].Running && d.all[i].ID != id
		}
		return nil
	}
	return d
}

// dockerCommand — команда агента, в которой работает `docker run`: программа docker с командной строкой line.
func dockerCommand(t *testing.T, line string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.Symlink("/bin/bash", filepath.Join(dir, "docker")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "run"), []byte("sleep 89; true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return "cd " + dir + " && PATH=.:$PATH; " + line + "; true" // письмо режет команду до 200 байт, а путь бывает длинным
}

// startDocker запускает команды одного агента и ждёт в каждой её docker run.
func (d *dockerRig) startDocker(t *testing.T, lines ...string) (roots []selinux.Process) {
	t.Helper()
	var commands []string
	for _, l := range lines {
		commands = append(commands, dockerCommand(t, strings.ReplaceAll(l, ":v1", ":"+d.tag)))
	}
	for _, root := range testutil.StartAgentTree(t, commands...).Commands {
		var st proc.Stat
		for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(5 * time.Millisecond) {
			st, _ = proc.ReadStat("/proc", root)
			if st.Sid == root && childNamed(root, "docker") {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("в команде %d нет docker run", root)
			}
		}
		t.Cleanup(func() { stopSelinuxTest(d.selinuxRig, root, st.Start) })
		roots = append(roots, selinux.Process{PID: root, Start: st.Start})
	}
	return roots
}

func childNamed(parent int, comm string) bool {
	entries, _ := os.ReadDir("/proc")
	return slices.ContainsFunc(entries, func(e os.DirEntry) bool {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			return false
		}
		st, err := proc.ReadStat("/proc", pid)
		return err == nil && st.Ppid == parent && st.Comm == comm
	})
}

func (d *dockerRig) playwright(change func(*selinux.Container)) selinux.Container {
	c := selinux.Container{ID: "29831881c1d3", Name: "laughing_chatelet", Image: "playwright:" + d.tag, Cmd: []string{"node", "cli.js", "test"},
		Created: time.Now(), Running: true, Restart: "no", MountLabel: playwrightLabel}
	if change != nil {
		change(&c)
	}
	return c
}

func spoiledShm(path string) (string, error) {
	if path == "/dev/shm" {
		return playwrightLabel, nil
	}
	return "system_u:object_r:tmpfs_t:s0", nil
}

func alive(p selinux.Process) bool { return selinuxRunning(p.PID, p.Start) }

// Случай 28.12.2026 13:40: контейнер команды агента сменил метку /dev/shm, отказы получает системный Postgres. Команда и
// контейнер остановлены, Postgres и соседняя команда живы, хозяину и лиду по одному письму, хотя отказы идут дальше.
func TestSelinuxContainerCulprit(t *testing.T) {
	t.Parallel()
	for _, unit := range []string{selinuxSession, selinuxFighter1} {
		t.Run(unit, func(t *testing.T) {
			d := newDockerRig(t, unit)
			roots := d.startDocker(t, playwrightRun, "docker run --rm other:v1")
			d.all = []selinux.Container{
				d.playwright(nil),
				{ID: "eedbc7d960db", Name: "shop-test-pg", Image: "postgres:18", Created: time.Now().Add(-time.Hour), Running: true, Restart: "unless-stopped",
					MountLabel: "system_u:object_r:container_file_t:s0:c660,c808"},
			}
			d.w.finder.Label = spoiledShm
			d.w.docker.want = func(string) (string, error) { return "system_u:object_r:tmpfs_t:s0", nil }
			d.start()
			for _, pid := range d.victims[:2] {
				d.deny("postgres", pid)
			}
			letters := d.sent(2)
			for range 30 { // метка осталась, и отказы продолжаются
				d.deny("postgres", d.victims[2])
			}
			d.sent(2)
			if letters[0].to != "demo-master" || letters[1].to != "lead" {
				t.Errorf("письма: %s, %s", letters[0].to, letters[1].to)
			}
			has(t, letters[0].msg, "postgres", "laughing_chatelet", "docker run --rm --network host", "Остановлено", "Контейнер laughing_chatelet остановлен", "--ipc host")
			has(t, letters[1].msg, "laughing_chatelet", "demo-master", "/dev/shm", "положена system_u:object_r:tmpfs_t:s0", "`sudo restorecon -vF /dev/shm`")
			if alive(roots[0]) || !alive(roots[1]) {
				t.Error("команда контейнера жива или остановлена соседняя")
			}
			for _, pid := range d.victims {
				if _, err := proc.ReadStat("/proc", pid); err != nil {
					t.Errorf("пострадавшая служба остановлена: %v", err)
				}
			}
			if !slices.Equal(d.killed, []string{"29831881c1d3"}) || len(d.removed) != 0 {
				t.Errorf("остановлены контейнеры %v, бойцы %v", d.killed, d.removed)
			}
		})
	}
}

// Контейнер без команды агента не останавливается: одно письмо лиду с его именем.
func TestSelinuxContainerWithoutCommand(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		run    string
		change func(*selinux.Container)
		why    string
	}{
		"клиента нет":           {"docker run --rm other:v1", nil, "живого docker run"},
		"долгоживущий":          {playwrightRun, func(c *selinux.Container) { c.Restart = "unless-stopped" }, "долгоживущий"},
		"запущен в фоне":        {"docker run -d playwright:v1 node cli.js test", nil, "живого docker run"},
		"другая команда":        {"docker run playwright:v1 node other.js", nil, "живого docker run"},
		"другое имя":            {"docker run --name box playwright:v1 node cli.js test", nil, "живого docker run"},
		"создан раньше клиента": {playwrightRun, func(c *selinux.Container) { c.Created = c.Created.Add(-time.Minute) }, "живого docker run"},
		"завершился":            {playwrightRun, func(c *selinux.Container) { c.Running = false }, "уже не работает"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			d := newDockerRig(t, selinuxSession)
			root := d.startDocker(t, tc.run)[0]
			d.all = []selinux.Container{d.playwright(tc.change)}
			d.start()
			for _, pid := range d.victims {
				d.deny("postgres", pid)
			}
			l := d.sent(1)[0]
			if l.to != "lead" {
				t.Errorf("письмо %s", l.to)
			}
			has(t, l.msg, "laughing_chatelet", "Ничего не остановлено", tc.why)
			if !alive(root) || len(d.killed) != 0 {
				t.Errorf("команда жива: %v, остановлены контейнеры %v", alive(root), d.killed)
			}
		})
	}
}

// Контейнера уже нет или docker не ответил: письмо лиду с испорченным путём, никто не остановлен.
func TestSelinuxContainerNotFound(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		err error
		why string
	}{"исчез": {nil, "s0:c1022,c1023 в docker уже нет"}, "docker не ответил": {errors.New("timeout"), "docker не ответил"}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			d := newDockerRig(t, selinuxSession)
			d.w.docker.list = func(context.Context) ([]selinux.Container, error) { return nil, tc.err }
			d.w.finder.Label = spoiledShm
			root := d.startDocker(t, playwrightRun)[0]
			d.start()
			for _, pid := range d.victims {
				d.deny("postgres", pid)
			}
			l := d.sent(1)[0]
			has(t, l.msg, tc.why, "Хозяин не найден", "sudo restorecon -vF /dev/shm")
			if l.to != "lead" || !alive(root) {
				t.Errorf("письмо %s, команда жива: %v", l.to, alive(root))
			}
		})
	}
}

// Одинаковые docker run двух команд: чей контейнер, неясно, и ни одна не остановлена.
func TestSelinuxContainerAmbiguous(t *testing.T) {
	t.Parallel()
	d := newDockerRig(t, selinuxSession)
	roots := d.startDocker(t, playwrightRun, playwrightRun)
	d.all = []selinux.Container{d.playwright(nil)}
	d.start()
	d.deny("postgres", d.victims[0])
	has(t, d.sent(1)[0].msg, "одинаковых docker run несколько", "laughing_chatelet")
	if !alive(roots[0]) || !alive(roots[1]) || len(d.killed) != 0 {
		t.Error("остановлена команда или контейнер")
	}
}

// Два контейнера одной команды останавливаются вместе: docker run второго умирает с ней, и позже хозяина не найти.
func TestSelinuxContainerSiblings(t *testing.T) {
	t.Parallel()
	d := newDockerRig(t, selinuxSession)
	d.startDocker(t, "docker run --name box side:v1 & "+playwrightRun)
	d.all = []selinux.Container{d.playwright(nil), {ID: "b2", Name: "box", Image: "side:" + d.tag, Created: time.Now(), Running: true}}
	d.start()
	d.deny("postgres", d.victims[0])
	has(t, d.sent(1)[0].msg, "Контейнер laughing_chatelet остановлен", "Контейнер box остановлен")
	if !slices.Equal(d.killed, []string{"29831881c1d3", "b2"}) {
		t.Errorf("остановлены %v", d.killed)
	}
}

// Контейнер пережил остановку: письмо говорит об этом и даёт команду.
func TestSelinuxContainerSurvives(t *testing.T) {
	t.Parallel()
	d := newDockerRig(t, selinuxSession)
	d.startDocker(t, playwrightRun)
	d.all, d.stuck = []selinux.Container{d.playwright(nil)}, true
	d.start()
	d.deny("postgres", d.victims[0])
	l := d.sent(1)[0]
	has(t, l.msg, "НЕ остановлен", "permission denied", "docker kill laughing_chatelet")
	if l.to != "demo-master" || strings.Contains(l.msg, "laughing_chatelet остановлен") {
		t.Errorf("письмо %s: %s", l.to, l.msg)
	}
}

// Живой docker run без имени и команды подходит любому контейнеру своего образа. Позже созданный чужой ему не
// приписывается: ни команда, ни чужой контейнер не остановлены.
func TestSelinuxContainerSameImage(t *testing.T) {
	t.Parallel()
	const foreignLabel = "system_u:object_r:container_file_t:s0:c5,c6"
	for name, tc := range map[string]struct {
		run            string
		cmd            []string
		own, foreign   string
		later          time.Duration
		killed         []string
		commandStopped bool
	}{
		"метка чужого, через час":            {"docker run --rm pg:v1", nil, foreignLabel, playwrightLabel, time.Hour, nil, false},
		"метка чужого, через секунду":        {"docker run --rm pg:v1", nil, foreignLabel, playwrightLabel, time.Second, nil, false},
		"метка чужого, та же команда":        {"docker run --rm pg:v1 sleep 9", []string{"sleep", "9"}, foreignLabel, playwrightLabel, time.Hour, nil, false},
		"метка своего, чужой не сосед":       {"docker run --rm pg:v1", nil, playwrightLabel, foreignLabel, time.Second, []string{"own"}, true},
		"своего ещё нет, чужой через минуту": {"docker run --rm pg:v1", nil, "", playwrightLabel, time.Minute, nil, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			d := newDockerRig(t, selinuxSession)
			root := d.startDocker(t, tc.run)[0]
			now := time.Now()
			if tc.own != "" {
				d.all = append(d.all, selinux.Container{ID: "own", Name: "brave_tesla", Image: "pg:" + d.tag, Cmd: tc.cmd, Created: now, Running: true, MountLabel: tc.own})
			}
			d.all = append(d.all, selinux.Container{ID: "foreign", Name: "shop-pg", Image: "pg:" + d.tag, Cmd: tc.cmd, Created: now.Add(tc.later), Running: true, MountLabel: tc.foreign})
			d.start()
			d.deny("postgres", d.victims[0])
			d.sent(1)
			if alive(root) == tc.commandStopped || !slices.Equal(d.killed, tc.killed) {
				t.Errorf("команда жива: %v, остановлены контейнеры %v", alive(root), d.killed)
			}
		})
	}
}

// Два быстрых контейнера исчезли до разбора: об отказе второго тоже приходит письмо.
func TestSelinuxVanishedContainersBothReported(t *testing.T) {
	t.Parallel()
	r := newSelinuxRig(t, selinuxSession, nil)
	r.start()
	for i, level := range []string{"s0:c1,c2", "s0:c3,c4"} {
		record := r.record("postgres", 1<<30+i, time.Now())
		record = strings.ReplaceAll(record, "system_u:system_r:postgresql_t:s0", "system_u:system_r:container_t:"+level)
		r.write(strings.ReplaceAll(record, playwrightLabel, "unconfined_u:object_r:cache_home_t:s0"))
		has(t, r.sent(i + 1)[i].msg, "меткой "+level+" в docker уже нет", "завершился до обработки")
	}
}

// docker ответил не с первого раза: следующий отказ после паузы ищет виновника снова.
func TestSelinuxContainerFoundLater(t *testing.T) {
	t.Parallel()
	d := newDockerRig(t, selinuxSession)
	root := d.startDocker(t, playwrightRun)[0]
	d.start()
	d.deny("postgres", d.victims[0])
	d.sent(1)
	done := make(chan struct{})
	d.w.results <- func() { // состояние наблюдателя меняет только его горутина
		d.w.pending++
		for _, l := range d.w.cases.labels {
			l.again = time.Time{}
		}
		close(done)
	}
	<-done
	d.mu.Lock()
	d.all = []selinux.Container{d.playwright(nil)}
	d.mu.Unlock()
	d.deny("postgres", d.victims[0])
	has(t, d.sent(2)[1].msg, "Контейнер laughing_chatelet остановлен")
	if alive(root) {
		t.Error("команда жива")
	}
}

// Два одинаковых docker run одной команды: у каждого свой контейнер, останавливаются оба, чья бы метка ни была в отказе.
func TestSelinuxContainerTwinRuns(t *testing.T) {
	t.Parallel()
	const other = "system_u:object_r:container_file_t:s0:c5,c6"
	for name, labels := range map[string][2]string{"метка первого": {playwrightLabel, other}, "метка второго": {other, playwrightLabel}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			d := newDockerRig(t, selinuxSession)
			root := d.startDocker(t, playwrightRun+" & sleep 0.2; "+playwrightRun)[0]
			time.Sleep(400 * time.Millisecond) // запустился и второй
			for i, id := range []string{"one", "two"} {
				d.all = append(d.all, d.playwright(func(c *selinux.Container) {
					c.ID, c.Name, c.MountLabel, c.Created = id, id, labels[i], c.Created.Add(time.Duration(i)*50*time.Millisecond)
				}))
			}
			d.start()
			d.deny("postgres", d.victims[0])
			has(t, d.sent(1)[0].msg, "Контейнер one остановлен", "Контейнер two остановлен")
			if alive(root) {
				t.Error("команда жива")
			}
		})
	}
}

// Команда бойца — весь unit: второй её контейнер останавливается вместе с первым.
func TestSelinuxContainerCommandScope(t *testing.T) {
	t.Parallel()
	d := newDockerRig(t, "worker-job-7-command.scope")
	stopped := make(chan string, 3)
	d.w.stopUnit = func(_ context.Context, unit string) error { stopped <- unit; return nil }
	d.startDocker(t, "docker run --name box side:v1 & "+playwrightRun)
	d.all = []selinux.Container{d.playwright(nil), {ID: "b2", Name: "box", Image: "side:" + d.tag, Created: time.Now(), Running: true}}
	d.start()
	d.deny("postgres", d.victims[0])
	d.sent(1)
	if unit := <-stopped; unit != "worker-job-7-command.scope" || !slices.Equal(d.killed, []string{"29831881c1d3", "b2"}) {
		t.Errorf("остановлены unit %s, контейнеры %v", unit, d.killed)
	}
}

// Работающему контейнеру нужна метка его папки: команду возврата лид получает, только если контейнер остановлен.
func TestSelinuxContainerKeepsItsFolder(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		run    string
		advice bool
	}{"остановлен": {playwrightRun, true}, "не тронут": {"docker run -d playwright:v1 node cli.js test", false}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			d := newDockerRig(t, selinuxSession)
			d.startDocker(t, tc.run)
			d.all = []selinux.Container{d.playwright(func(c *selinux.Container) { c.Mounts = []selinux.Mount{{Type: "bind", Source: "/srv/data"}} })}
			d.w.finder.Label = func(path string) (string, error) {
				if path == "/srv/data" {
					return playwrightLabel, nil
				}
				return "system_u:object_r:tmpfs_t:s0", nil
			}
			d.start()
			d.deny("postgres", d.victims[0])
			n := 1
			if tc.advice {
				n = 2
			}
			l := d.sent(n)[n-1]
			if l.to != "lead" || strings.Contains(l.msg, "sudo restorecon -RvF /srv/data") != tc.advice {
				t.Errorf("письмо %s: %s", l.to, l.msg)
			}
		})
	}
}

// Отказы, ждавшие поиска, записаны каждый на свой процесс: по нему потом узнают, что pid занял другой.
func TestSelinuxContainerHeldKeepProcess(t *testing.T) {
	t.Parallel()
	d := newDockerRig(t, selinuxSession)
	d.startDocker(t, playwrightRun)
	d.all = []selinux.Container{d.playwright(nil)}
	list, release := d.w.docker.list, make(chan struct{})
	d.w.docker.list = func(ctx context.Context) ([]selinux.Container, error) { <-release; return list(ctx) }
	d.start()
	for _, pid := range d.victims {
		d.deny("postgres", pid)
	}
	inRun := func(look func()) { // состояние наблюдателя читает только его горутина
		done := make(chan struct{})
		d.w.results <- func() { d.w.pending++; look(); close(done) }
		<-done
	}
	for held := 0; held < len(d.victims); time.Sleep(5 * time.Millisecond) {
		inRun(func() {
			for _, l := range d.w.cases.labels {
				held = len(l.held)
			}
		})
	}
	close(release)
	d.sent(1)
	inRun(func() {
		for _, pid := range d.victims {
			if st, err := proc.ReadStat("/proc", pid); err != nil || d.w.cases.byPID[pid].process != (selinux.Process{PID: pid, Start: st.Start}) {
				t.Errorf("pid %d записан как %+v, %v", pid, d.w.cases.byPID[pid].process, err)
			}
		}
	})
}

// Команда держит два docker run, другая — такой же третий. Чей контейнер в отказе, не узнать: ни одна не остановлена, и
// чужой контейнер не снимается вместе с виновной командой.
func TestSelinuxContainerRivals(t *testing.T) {
	t.Parallel()
	const other = "system_u:object_r:container_file_t:s0:c5,c6"
	twice := playwrightRun + " & sleep 0.1; " + playwrightRun
	for name, tc := range map[string]struct {
		a, b   string
		box    bool // виновен третий контейнер первой команды, и он бесспорно её
		waited time.Duration
	}{
		"одинаковые":             {a: twice, b: playwrightRun},
		"с именем и без":         {a: "docker run --name one playwright:v1 & sleep 0.1; docker run playwright:v1", b: "docker run playwright:v1"},
		"образ долго качался":    {a: twice, b: playwrightRun, waited: time.Minute},
		"виновен бесспорно свой": {a: "docker run --name box side:v1 & " + twice, b: playwrightRun, box: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			d := newDockerRig(t, selinuxSession)
			roots := d.startDocker(t, tc.a, tc.b)
			time.Sleep(400 * time.Millisecond) // запустился и второй
			now := time.Now().Add(tc.waited)
			blamed := "foreign"
			if tc.box {
				blamed = "box"
				d.all = append(d.all, selinux.Container{ID: "box", Name: "box", Image: "side:" + d.tag, Created: now, Running: true, MountLabel: playwrightLabel})
			}
			for i, id := range []string{"one", "foreign", "two"} {
				d.all = append(d.all, d.playwright(func(c *selinux.Container) {
					c.ID, c.Name, c.MountLabel, c.Created = id, id, other, now.Add(time.Duration(i)*50*time.Millisecond)
					if id == blamed {
						c.MountLabel = playwrightLabel
					}
				}))
			}
			d.start()
			d.deny("postgres", d.victims[0])
			d.sent(1)
			var killed []string
			if tc.box {
				killed = []string{"box"}
			}
			if alive(roots[0]) == tc.box || !alive(roots[1]) || !slices.Equal(d.killed, killed) {
				t.Errorf("команды живы: %v и %v, остановлены контейнеры %v", alive(roots[0]), alive(roots[1]), d.killed)
			}
		})
	}
}

// Команда агента полезла в папку чужого работающего контейнера: метка там его, и вернуть прежнюю лиду не предлагается.
// docker не ответил, чья папка, — в письме просьба сначала проверить.
func TestSelinuxContainerFolderOfOther(t *testing.T) {
	t.Parallel()
	for name, silent := range map[string]bool{"docker ответил": false, "docker молчит": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			d := newDockerRig(t, selinuxSession)
			root := d.startDocker(t, playwrightRun)[0]
			folder := []selinux.Mount{{Type: "bind", Source: "/srv/shop"}}
			d.all = []selinux.Container{
				d.playwright(func(c *selinux.Container) {
					c.MountLabel, c.Mounts = "system_u:object_r:container_file_t:s0:c5,c6", []selinux.Mount{{Type: "bind", Source: "/srv/shop/in"}}
				}),
				{ID: "shop", Name: "shop-pg", Image: "postgres:18", Created: time.Now().Add(-time.Hour), Running: true, Restart: "unless-stopped", MountLabel: playwrightLabel, Mounts: folder},
			}
			d.w.finder.Label = func(path string) (string, error) {
				if strings.HasPrefix(path, "/srv/shop") {
					return playwrightLabel, nil
				}
				return "system_u:object_r:tmpfs_t:s0", nil
			}
			list, confirmed := d.w.docker.list, false
			d.w.docker.list = func(ctx context.Context) ([]selinux.Container, error) {
				all, err := list(ctx)
				if silent && confirmed {
					return nil, errors.New("docker занят")
				}
				confirmed = !selinux.Running(all, "29831881c1d3") // остановку контейнера docker ещё подтверждает
				return all, err
			}
			d.w.docker.want = func(string) (string, error) { return "system_u:object_r:var_t:s0", nil }
			d.start()
			d.write(strings.ReplaceAll(d.record("postgres", d.victims[0], time.Now()), "system_u:system_r:postgresql_t:s0", "system_u:system_r:container_t:s0:c5,c6"))
			if silent {
				for _, l := range d.sent(2) {
					if l.to == "lead" {
						has(t, l.msg, "restorecon -RvF /srv/shop/in", "Сначала проверьте", "docker не ответил")
					}
				}
				return
			}
			for _, l := range d.sent(1) {
				if strings.Contains(l.msg, "restorecon") {
					t.Errorf("совет отнимает папку у shop-pg: %s", l.msg)
				}
			}
			if alive(root) || !slices.Equal(d.killed, []string{"29831881c1d3"}) {
				t.Errorf("команда жива: %v, остановлены %v", alive(root), d.killed)
			}
		})
	}
}

// docker завис: хозяин узнаёт об остановке сразу, а письмо лиду о метке ждёт ответа.
func TestSelinuxContainerOwnerLetterFirst(t *testing.T) {
	t.Parallel()
	d := newDockerRig(t, selinuxSession)
	d.startDocker(t, playwrightRun)
	d.all = []selinux.Container{d.playwright(nil)}
	d.w.finder.Label = func(path string) (string, error) {
		if path == "/dev/shm" {
			return playwrightLabel, nil
		}
		return "system_u:object_r:tmpfs_t:s0", nil
	}
	list, release, confirmed := d.w.docker.list, make(chan struct{}), false
	d.w.docker.list = func(ctx context.Context) ([]selinux.Container, error) {
		if confirmed {
			<-release
		}
		all, err := list(ctx)
		confirmed = !selinux.Running(all, "29831881c1d3")
		return all, err
	}
	d.start()
	d.deny("postgres", d.victims[0])
	if l := d.sent(1)[0]; l.to != "demo-master" {
		t.Errorf("первым письмо ушло %s", l.to)
	}
	close(release)
	if l := d.sent(2)[1]; l.to != "lead" || !strings.Contains(l.msg, "restorecon -vF /dev/shm") {
		t.Errorf("второе письмо %s: %s", l.to, l.msg)
	}
}

// Команда ещё ждёт свой контейнер, а такой же подняли в фоне или через compose. Отказ по его метке: команда ни при чём.
func TestSelinuxContainerBackground(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(*selinux.Container){
		"docker run -d": func(c *selinux.Container) { c.Background = true },
		"compose":       func(c *selinux.Container) { c.ComposeDir = "/srv/shop" },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			d := newDockerRig(t, selinuxSession)
			root := d.startDocker(t, playwrightRun)[0]
			d.all = []selinux.Container{d.playwright(change)}
			d.start()
			d.deny("postgres", d.victims[0])
			l := d.sent(1)[0]
			has(t, l.msg, "laughing_chatelet не тронут", "живого docker run, который его запустил, нет")
			if l.to != "lead" || !alive(root) || len(d.killed) != 0 {
				t.Errorf("письмо %s, команда жива: %v, остановлены %v", l.to, alive(root), d.killed)
			}
		})
	}
}
