package cpuwatch

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Docker — ответ docker ps и живые клиенты `docker run` машины; читается, только когда в замере есть контейнер.
type Docker struct {
	Containers []Container
	Clients    []DockerClient
	Err        error // docker не ответил или ответил не всё: контейнер без имени остаётся с коротким id
}

// Container — работающий контейнер.
type Container struct {
	ID, Name    string
	Created     time.Time
	ComposeDir  string // рабочая папка проекта compose; пусто — поднят не через compose
	ComposeRoot string // корень ближайшего к ней репозитория на PC
}

// DockerClient — живой `docker run`, называющий контейнер по имени.
type DockerClient struct {
	Task      Task
	Container string // --name
	Started   time.Time
}

// ComposeDirLabel — метка, которую compose ставит контейнеру, но не собранному образу. Унаследовать её можно только от образа,
// снятого с контейнера compose (`docker commit`).
const ComposeDirLabel = "com.docker.compose.project.working_dir"

// DockerPSFormat — строка docker ps, которую разбирает ParseContainer.
const DockerPSFormat = `{{.ID}} {{.Names}} {{.CreatedAt}} {{.Label "` + ComposeDirLabel + `"}}`

// Клиент просит создать контейнер сразу после своего старта, а docker записывает время до всякой тяжёлой работы. Контейнер
// старше клиента или заметно моложе создал кто-то другой: имя освободилось и занято заново. Допуск назад — на точность
// времени docker ps и btime, по секунде у каждого. Клиент, перед созданием скачавший образ, хозяина не даёт.
const (
	clientBeforeCreate = 10 * time.Second
	clientClockError   = 2 * time.Second
)

// ParseContainer — строка DockerPSFormat; время и папка compose могут отсутствовать.
func ParseContainer(line string) (Container, bool) {
	f := strings.SplitN(line, " ", 7) // id, имя, дата, время, пояс, название пояса, папка compose
	if len(f) < 2 || ContainerID("docker-"+f[0]+".scope") == "" || f[1] == "" {
		return Container{}, false
	}
	c := Container{ID: f[0], Name: f[1]}
	for name := range strings.SplitSeq(f[1], ",") {
		if !strings.Contains(name, "/") { // имя с «/» дано ссылкой другого контейнера
			c.Name = name
			break
		}
	}
	if len(f) >= 5 {
		if at, err := time.Parse("2006-01-02 15:04:05 -0700", strings.Join(f[2:5], " ")); err == nil {
			c.Created = at
		}
	}
	if len(f) == 7 {
		c.ComposeDir = strings.TrimSpace(f[6])
	}
	return c, true
}

// ParseContainers — весь ответ docker ps своей машины.
func ParseContainers(out string) ([]Container, error) {
	var cs []Container
	var errs []error
	for line := range strings.Lines(out) {
		c, ok := ParseContainer(strings.TrimRight(line, "\n"))
		if !ok {
			errs = append(errs, fmt.Errorf("docker ps: строка %q", line))
			continue
		}
		cs = append(cs, c)
	}
	return cs, errors.Join(errs...)
}

// runSwitches — ключи docker run без значения (docker run --help, 29.10); остальным принадлежит и следующий аргумент.
var runSwitches = map[string]bool{
	"detach": true, "disable-content-trust": true, "help": true, "init": true, "interactive": true, "no-healthcheck": true,
	"oom-kill-disable": true, "privileged": true, "publish-all": true, "quiet": true, "read-only": true, "rm": true,
	"sig-proxy": true, "tty": true, "use-api-socket": true,
}

const runShortSwitches = "ditPq"

// DockerRun — разобранный вызов `docker run`.
type DockerRun struct {
	Name   string // --name; пусто — имя выбрал docker
	Detach bool   // контейнер остаётся работать без клиента
	Image  string
	Cmd    []string // команда после образа; пусто — из самого образа
}

// ParseDockerRun разбирает аргументы клиента docker; ok = false — это не `docker run`. Остальные команды (logs, wait,
// exec, start) хозяина не доказывают: смотреть чужой контейнер может кто угодно. Ключ до run — другой docker (-H,
// --context), его контейнер не на этой машине.
func ParseDockerRun(args []string) (r DockerRun, ok bool) {
	if len(args) > 2 && args[1] == "container" {
		args = args[1:]
	}
	if len(args) < 2 || args[1] != "run" {
		return DockerRun{}, false
	}
	i := 2
	for ; i < len(args); i++ {
		key, long := strings.CutPrefix(args[i], "--")
		if !long {
			if len(args[i]) < 2 || args[i][0] != '-' { // образ: дальше — команда внутри контейнера
				break
			}
			// Ключи слитно: -it, -itv /a:/b, -v/a:/b.
			rest := strings.TrimLeft(args[i][1:], runShortSwitches)
			r.Detach = r.Detach || strings.Contains(strings.TrimSuffix(args[i], rest), "d")
			if len(rest) == 1 {
				i++
			}
			continue
		}
		if key == "" {
			i++
			break
		}
		key, value, joined := strings.Cut(key, "=")
		if !joined && !runSwitches[key] {
			if i++; i < len(args) {
				value = args[i]
			}
		}
		switch key {
		case "name":
			r.Name = value
		case "detach":
			r.Detach = !joined || value != "false"
		}
	}
	if i < len(args) {
		r.Image, r.Cmd = args[i], args[i+1:]
	}
	return r, true
}

// runContainerName — имя контейнера, который создаёт клиент docker с аргументами args; пусто — это не `docker run` или
// имя не задано.
func runContainerName(args []string) string {
	r, _ := ParseDockerRun(args)
	return r.Name
}

// ReadDockerClients — `docker run` среди процессов ps своей машины; ушедшие во время чтения пропускаются.
func ReadDockerClients(procRoot string, ps []Process) ([]DockerClient, error) {
	var out []DockerClient
	var errs []error
	for i := range ps {
		if ps[i].Comm != "docker" {
			continue
		}
		p := ps[i]
		cmdline, err := candidateProcFile(filepath.Join(procRoot, strconv.Itoa(p.Pid), "cmdline"))
		name := runContainerName(strings.Split(string(cmdline), "\x00"))
		if err == nil && name != "" {
			err = ReadProcessOwner(procRoot, &p)
		}
		if err != nil {
			if !IsTransientProcessError(err) {
				errs = append(errs, fmt.Errorf("клиент docker %d: %w", p.Pid, err))
			}
			continue
		}
		if name != "" {
			out = append(out, DockerClient{Task: p.Task, Container: name, Started: p.StartedAt})
		}
	}
	return out, errors.Join(errs...)
}

// TaskContainerID находит полный id контейнера в cgroup процесса.
func TaskContainerID(t *Task) string {
	for part := range strings.SplitSeq(t.Cgroup, "/") {
		if id := ContainerID(part); id != "" {
			return id
		}
	}
	return ""
}

// HasContainers — владельцам замера нужны имена и хозяева контейнеров: контейнер есть среди готовых задач, а в перегрузку
// — и среди долей CPU.
func (s *Sample) HasContainers() bool {
	for i := range s.Tasks {
		if TaskContainerID(&s.Tasks[i]) != "" {
			return true
		}
	}
	return s.Over() && slices.ContainsFunc(s.CPULoads, func(l Load) bool { return l.Owner.Kind == KindDocker })
}

// ContainerOwners — владелец контейнера по полному id: имя из docker ps и мастер, если он известен. Источников три, по
// порядку: единственный живой `docker run`, создавший этот контейнер, — его хозяин ищется как у обычного процесса; рабочая
// папка compose — мастер её проекта; настройка [io.owners]. Нет ни одного — контейнер виден только в сводке лиду.
func (r *Resolver) ContainerOwners(s *Sample, remote bool) func(id string) Owner {
	process := r.Owner
	if remote {
		process = r.remoteClientOwner(s)
	}
	known := map[string]Owner{}
	return func(id string) Owner {
		o, ok := known[id]
		if !ok {
			o = r.containerOwner(id, &s.Docker, process, remote)
			known[id] = o
		}
		return o
	}
}

func (r *Resolver) containerOwner(id string, d *Docker, process func(*Task) Owner, remote bool) Owner {
	i := slices.IndexFunc(d.Containers, func(c Container) bool { return c.ID == id })
	if i < 0 {
		return Owner{Kind: KindDocker, Label: id[:min(12, len(id))]}
	}
	c := &d.Containers[i]
	o := Owner{Kind: KindDocker, Label: c.Name}
	if client := c.runClient(d.Clients); client != nil {
		o.Master = process(client).Master
	}
	if o.Master == "" && c.ComposeDir != "" {
		project, _, err := r.remoteGraftRepoOwner(r.folderRepo(remote, c.ComposeDir, c.ComposeRoot), c.Name)
		r.fail(err)
		o.Master = project.Master
	}
	if o.Master == "" && r.ContainerMaster != nil {
		o.Master = r.ContainerMaster(c.Name)
	}
	return o
}

// runClient — процесс `docker run`, создавший контейнер; клиентов с этим именем несколько или время не сходится — nil.
func (c *Container) runClient(clients []DockerClient) *Task {
	var found *DockerClient
	for i := range clients {
		if clients[i].Container != c.Name {
			continue
		}
		if found != nil {
			return nil
		}
		found = &clients[i]
	}
	if found == nil || c.Created.IsZero() || found.Started.IsZero() {
		return nil
	}
	if wait := c.Created.Sub(found.Started); wait < -clientClockError || wait > clientBeforeCreate {
		return nil
	}
	return &found.Task
}

// remoteClientOwner — владельцы клиентов docker PC. Клиент в scope graft-heavy без своего хозяина берёт хозяина соседей
// из снимка, как обычный процесс; на владельцев самого снимка клиенты не влияют.
func (r *Resolver) remoteClientOwner(s *Sample) func(*Task) Owner {
	var tasks []Task
	scopes := map[string]bool{}
	for i := range s.Docker.Clients {
		t := s.Docker.Clients[i].Task
		tasks = append(tasks, t)
		scopes[graftHeavyComponent(t.Cgroup)] = true
	}
	for i := range s.Tasks {
		if scope := graftHeavyComponent(s.Tasks[i].Cgroup); scope != "" && scopes[scope] {
			tasks = append(tasks, s.Tasks[i])
		}
	}
	return r.RemoteOwnerFor(tasks)
}

// WithContainers — owner, у которого задача контейнера принадлежит контейнеру, а не системе.
func WithContainers(owner func(*Task) Owner, container func(id string) Owner) func(*Task) Owner {
	return func(t *Task) Owner {
		if id := TaskContainerID(t); id != "" {
			return container(id)
		}
		return owner(t)
	}
}

// NameContainers заменяет в долях CPU id контейнеров их владельцами.
func NameContainers(loads []Load, container func(id string) Owner) {
	for i := range loads {
		if o := &loads[i].Owner; o.Kind == KindDocker {
			*o = container(o.Label)
		}
	}
}

// parseRemoteDocker — раздел ##docker снимка PC. Непонятная строка — ошибка раздела: остальные строки и снимок целы.
func parseRemoteDocker(section, stat string) Docker {
	var d Docker
	var errs []error
	boot, bootErr := bootTime(stat)
	for line := range strings.Lines(section) {
		line = strings.TrimSuffix(line, "\n")
		kind, rest, _ := strings.Cut(line, "\t")
		switch kind {
		case "error":
			errs = append(errs, fmt.Errorf("docker ps: код %s", rest))
		case "container":
			root, ps, _ := strings.Cut(rest, "\t")
			c, ok := ParseContainer(ps)
			if !ok {
				errs = append(errs, fmt.Errorf("docker ps: строка %q", ps))
				continue
			}
			c.ComposeRoot = root
			d.Containers = append(d.Containers, c)
		case "client":
			argv, row, _ := strings.Cut(rest, "\t")
			args := strings.Split(argv, "\x1f")
			name := runContainerName(args[:len(args)-1]) // после последнего разделителя пусто или обрезанный аргумент
			if name == "" {
				continue
			}
			t, err := parseRemoteTask(row)
			if err = errors.Join(err, bootErr); err != nil {
				errs = append(errs, fmt.Errorf("клиент docker: %w", err))
				continue
			}
			started := boot.Add(time.Duration(t.Remote.Start) * time.Second / 100)
			d.Clients = append(d.Clients, DockerClient{Task: t, Container: name, Started: started})
		default:
			errs = append(errs, fmt.Errorf("раздел docker: строка %q", line))
		}
	}
	d.Err = errors.Join(errs...)
	return d
}

func bootTime(stat string) (time.Time, error) {
	for line := range strings.Lines(stat) {
		if v, ok := strings.CutPrefix(line, "btime "); ok {
			sec, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
			if err != nil {
				return time.Time{}, fmt.Errorf("btime: %w", err)
			}
			return time.Unix(sec, 0), nil
		}
	}
	return time.Time{}, errors.New("в /proc/stat нет btime")
}
