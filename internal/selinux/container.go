package selinux

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/aiseeq/aguard/internal/cpuwatch"
	"github.com/aiseeq/akit/v2/proc"
)

// Container — контейнер docker.
type Container struct {
	ID           string    `json:"id"`
	Name         string    `json:"name"`
	Image        string    `json:"image"` // как его назвал создатель
	Cmd          []string  `json:"cmd"`
	Created      time.Time `json:"created"`
	Running      bool      `json:"running"`
	Restart      string    `json:"restart"` // политика перезапуска
	MountLabel   string    `json:"mount_label"`
	ProcessLabel string    `json:"process_label"` // пусто при --ipc host и --privileged
	Mounts       []Mount   `json:"mounts"`
	Background   bool      `json:"background"`  // запущен через -d: клиент к нему не подключён
	ComposeDir   string    `json:"compose_dir"` // папка проекта compose; пусто — поднят не через compose
}

// Mount — подключённая папка или том.
type Mount struct{ Type, Source string }

// DockerInspectFormat — строка docker inspect, которую разбирает ParseContainers. Окружение контейнера не читается: в нём
// бывают секреты.
const DockerInspectFormat = `{"id":{{json .Id}},"name":{{json .Name}},"image":{{json .Config.Image}},"cmd":{{json .Config.Cmd}},` +
	`"created":{{json .Created}},"running":{{json .State.Running}},"restart":{{json .HostConfig.RestartPolicy.Name}},` +
	`"mount_label":{{json .MountLabel}},"process_label":{{json .ProcessLabel}},"mounts":{{json .Mounts}},` +
	`"background":{{not (or .Config.AttachStdin .Config.AttachStdout .Config.AttachStderr)}},` +
	`"compose_dir":{{json (index .Config.Labels "` + cpuwatch.ComposeDirLabel + `")}}}`

// ParseContainers — ответ docker inspect.
func ParseContainers(out string) ([]Container, error) {
	var cs []Container
	for line := range strings.Lines(out) {
		var c Container
		if err := json.Unmarshal([]byte(line), &c); err != nil {
			return nil, fmt.Errorf("docker inspect: %w", err)
		}
		if c.ID == "" {
			return nil, errors.New("docker inspect: контейнер без id")
		}
		c.Name = strings.TrimPrefix(c.Name, "/")
		cs = append(cs, c)
	}
	return cs, nil
}

// Running — среди all есть работающий контейнер id.
func Running(all []Container, id string) bool {
	for i := range all {
		if all[i].ID == id {
			return all[i].Running
		}
	}
	return false
}

const (
	// runCreate — дольше от старта docker run до создания контейнера проходит, только если скачивался образ.
	runCreate = 10 * time.Second
	// createSlack — насколько часы docker и время старта процесса расходятся, если системные часы подводили.
	createSlack = time.Second
)

// Категории docker даёт каждому контейнеру свои, поэтому пара называет один контейнер. Диапазон s0-s0:c0.c1023 — обычный
// процесс пользователя.
var containerLevel = regexp.MustCompile(`:container_\w+:(s0:c\d+,c\d+)$`)

func levelOf(label string) string {
	if m := containerLevel.FindStringSubmatch(label); m != nil {
		return m[1]
	}
	return ""
}

// Levels — уровни контейнеров в метках цели и процесса. Программа пользователя ищется сама, без контейнера.
func (d *Denial) Levels() []string {
	if strings.HasPrefix(d.SContext, "unconfined_u:unconfined_r:") {
		return nil
	}
	var out []string
	for i, label := range []string{d.TContext, d.SContext} {
		if i == 0 && !strings.Contains(label, ":object_r:") { // цель — сам процесс контейнера: метку он не портил
			continue
		}
		if l := levelOf(label); l != "" && !slices.Contains(out, l) {
			out = append(out, l)
		}
	}
	return out
}

func (c *Container) labelled(levels []string) bool {
	return slices.Contains(levels, levelOf(c.MountLabel)) || slices.Contains(levels, levelOf(c.ProcessLabel))
}

// Binds — path подключён в контейнер папкой хоста.
func (c *Container) Binds(path string) bool {
	return c != nil && slices.ContainsFunc(c.Mounts, func(m Mount) bool { return m.Type == "bind" && m.Source == path })
}

// dockerRun — живой `docker run`.
type dockerRun struct {
	process Process
	born    time.Time
	run     cpuwatch.DockerRun
}

// creates — вызов мог создать контейнер c. Контейнер старше клиента создал кто-то другой, а фоновый и поднятый compose
// живого docker run не имеют: иначе они достались бы команде, которая ещё ждёт свой.
func (r *dockerRun) creates(c *Container) bool {
	return !r.run.Detach && !c.Background && c.ComposeDir == "" && r.run.Image == c.Image &&
		(r.run.Name == "" || r.run.Name == c.Name) &&
		(len(r.run.Cmd) == 0 || slices.Equal(r.run.Cmd, c.Cmd)) &&
		!r.born.After(c.Created.Add(createSlack)) &&
		(r.run.Name != "" || len(r.run.Cmd) > 0 || c.Created.Sub(r.born) <= runCreate) // одного образа без близкого времени мало
}

// holds — path лежит в папке хоста, подключённой в контейнер.
func (c *Container) holds(path string) bool {
	return slices.ContainsFunc(c.Mounts, func(m Mount) bool {
		return m.Type == "bind" && (m.Source == path || strings.HasPrefix(path, strings.TrimSuffix(m.Source, "/")+"/"))
	})
}

// Needed — метка из отказа d на пути path нужна работающему контейнеру: это его папка, и с прежней меткой он потерял бы
// свои файлы.
func Needed(all []Container, d Denial, path string) bool {
	level := levelOf(d.TContext)
	for i := range all {
		if c := &all[i]; level != "" && c.Running && c.labelled([]string{level}) && c.holds(path) {
			return true
		}
	}
	return false
}

// claim — вызов docker run и команда агента, которой он принадлежит.
type claim struct {
	run    dockerRun
	origin Origin
}

// sameCommand — обе команды найдены, и это одна и та же. Команда бойца — весь unit, и корнем там назван сам процесс.
func sameCommand(a, b *Origin) bool {
	if a.Command == nil || b.Command == nil {
		return false
	}
	return *a.Command == *b.Command || a.Scope && b.Scope && a.Unit == b.Unit
}

// exact — насколько точно вызов называет свой контейнер.
func (r *dockerRun) exact() int {
	switch {
	case r.run.Name != "":
		return 2
	case len(r.run.Cmd) > 0:
		return 1
	}
	return 0
}

// inOrder — вызовы в порядке, в котором они берут контейнеры: сначала точнее назвавшие свой, из равных — ранние.
func inOrder(runs []dockerRun) []dockerRun {
	runs = slices.Clone(runs)
	slices.SortStableFunc(runs, func(a, b dockerRun) int { return cmp.Or(b.exact()-a.exact(), a.born.Compare(b.born)) })
	return runs
}

// claims — вызовы docker run по id контейнера. Вызов создаёт один контейнер, и это самый ранний из подходящих: позже
// такой же мог поднять кто угодно. Одинаковые вызовы одной команды берут по своему контейнеру, а на вызовы разных команд
// может прийтись один: тогда чей он, неизвестно, и остальные подходящие им тоже спорные.
func (f *Finder) claims(runs []dockerRun, all []Container) map[string][]*claim {
	runs = inOrder(runs)
	out := map[string][]*claim{}
	for i := range runs {
		c := &claim{run: runs[i], origin: f.Inspect(Denial{PID: runs[i].process.PID, Comm: "docker", At: time.Now()})}
		var first *Container
		for j := range all {
			taken := slices.ContainsFunc(out[all[j].ID], func(other *claim) bool { return sameCommand(&other.origin, &c.origin) })
			if !taken && c.run.creates(&all[j]) && (first == nil || all[j].Created.Before(first.Created)) {
				first = &all[j]
			}
		}
		if first != nil {
			out[first.ID] = append(out[first.ID], c)
		}
	}
	for again := true; again; { // спор передаётся дальше, пока есть куда
		again = false
		for i := range all {
			if rivals := out[all[i].ID]; disputed(rivals) {
				again = spread(out, rivals, all) || again
			}
		}
	}
	return out
}

// spread записывает спорящих и на остальные подходящие им контейнеры; false — они уже везде.
func spread(out map[string][]*claim, rivals []*claim, all []Container) (added bool) {
	for i := range all {
		c := &all[i]
		for _, r := range rivals {
			if r.run.creates(c) && !slices.Contains(out[c.ID], r) {
				out[c.ID], added = append(out[c.ID], r), true
			}
		}
	}
	return added
}

// disputed — на контейнер претендуют разные команды.
func disputed(claims []*claim) bool {
	return len(claims) > 1 && slices.ContainsFunc(claims, func(c *claim) bool { return !sameCommand(&claims[0].origin, &c.origin) })
}

// dockerRuns — живые `docker run` машины.
func (f *Finder) dockerRuns() ([]dockerRun, error) {
	entries, err := os.ReadDir(f.Root)
	if err != nil {
		return nil, fmt.Errorf("список процессов: %w", err)
	}
	var out []dockerRun
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		st, err := proc.ReadStat(f.Root, pid)
		if err != nil || st.Comm != "docker" || st.Ended() {
			if err != nil && !proc.Gone(err) {
				return nil, fmt.Errorf("stat pid %d: %w", pid, err)
			}
			continue
		}
		raw, err := os.ReadFile(filepath.Join(f.Root, e.Name(), "cmdline"))
		if err != nil {
			if proc.Gone(err) {
				continue
			}
			return nil, fmt.Errorf("командная строка pid %d: %w", pid, err)
		}
		run, ok := cpuwatch.ParseDockerRun(strings.Split(strings.TrimSuffix(string(raw), "\x00"), "\x00"))
		if !ok {
			continue
		}
		born, err := f.born(st.Start)
		if err != nil {
			return nil, err
		}
		out = append(out, dockerRun{process: Process{PID: pid, Start: st.Start}, born: born, run: run})
	}
	return out, nil
}

// starter — команда агента, чей живой `docker run` создал контейнер c; fit — подходящие вызовы. Command пуст —
// останавливать нельзя, причина в Why; Unit при этом может быть известен.
func (c *Container) starter(fit []*claim) Origin {
	switch {
	case !c.Running:
		return Origin{Why: "он уже не работает"}
	case c.Restart != "" && c.Restart != "no":
		return Origin{Why: "он долгоживущий, docker сам его перезапускает (" + c.Restart + ")"}
	}
	if len(fit) == 0 {
		return Origin{Why: "живого docker run, который его запустил, нет: он работает в фоне или поднят иначе"}
	}
	for i := range fit {
		if fit[i].origin.Process != fit[i].run.process {
			return Origin{Why: "docker run, который его запустил, уже завершился"}
		}
	}
	if disputed(fit) {
		return Origin{Why: "его могли запустить разные команды: одинаковых docker run несколько"}
	}
	return fit[0].origin
}

// Blame ищет виновника отказа d по метке: контейнер, чьи категории в ней стоят, и команду агента, запустившую его. o —
// что дал поиск по самому процессу; он здесь пострадавший, и его не останавливают. Подходят два контейнера — виноват
// созданный позже: сменил метку или пришёл к чужим файлам он.
//
// Контейнер не нашёлся — o остаётся как есть, только с причиной.
func (f *Finder) Blame(o Origin, d Denial, all []Container) Origin {
	var c *Container
	levels := d.Levels()
	for i := range all {
		if all[i].labelled(levels) && (c == nil || all[i].Created.After(c.Created)) {
			c = &all[i]
		}
	}
	if c == nil {
		o.Why = "контейнера с меткой " + strings.Join(levels, " и ") + " в docker уже нет"
		return o
	}
	victim := o.Process
	runs, err := f.dockerRuns()
	if err != nil {
		o.Container, o.Unknown, o.Ended, o.Why = c, false, nil, fmt.Sprintf("кто запустил контейнер %s, не выяснено: %v", c.Name, err)
		return o
	}
	claims := f.claims(runs, all)
	o = c.starter(claims[c.ID])
	o.Process, o.Container, o.Unknown = victim, c, false
	if o.Command == nil {
		o.Ended = nil
		o.Why = fmt.Sprintf("контейнер %s не тронут: %s", c.Name, o.Why)
		return o
	}
	o.Containers = []Container{*c}
	for i := range all { // docker run остальных умрёт вместе с командой, и хозяина у них будет не найти
		if all[i].ID == c.ID {
			continue
		}
		if s := all[i].starter(claims[all[i].ID]); sameCommand(&s, &o) {
			o.Containers = append(o.Containers, all[i])
		}
	}
	return o
}

func (f *Finder) label(path string) (string, error) {
	if f.Label != nil {
		return f.Label(path)
	}
	buf := make([]byte, 256)
	n, err := unix.Getxattr(path, "security.selinux", buf)
	if err != nil {
		return "", fmt.Errorf("метка %s: %w", path, err)
	}
	return strings.TrimRight(string(buf[:n]), "\x00"), nil
}

// Spoiled — пути хоста, на которых сейчас стоит метка контейнера из отказа d. Полного пути в отказе часто нет, поэтому
// метка сверяется там, где docker её меняет: у подключённых папок контейнера и у общей памяти.
func (f *Finder) Spoiled(d Denial, c *Container) []string {
	if levelOf(d.TContext) == "" {
		return nil
	}
	paths := []string{d.Target}
	if c != nil {
		for _, m := range c.Mounts {
			if m.Type == "bind" {
				paths = append(paths, m.Source)
			}
		}
	}
	if d.Dev == "tmpfs" {
		tmpfs, err := f.tmpfs()
		if err != nil {
			f.warn("точки монтирования", err)
		}
		paths = append(paths, tmpfs...)
	}
	slices.Sort(paths) // папка раньше своего содержимого
	var out []string
	for _, p := range slices.Compact(paths) {
		inside := slices.ContainsFunc(out, func(dir string) bool { return strings.HasPrefix(p, dir+"/") })
		if !filepath.IsAbs(p) || inside {
			continue
		}
		have, err := f.label(p)
		if err != nil {
			if !errors.Is(err, unix.ENOENT) && !errors.Is(err, unix.EACCES) { // путь внутри контейнера и чужая папка
				f.warn("испорченный путь не проверен", err)
			}
			continue
		}
		if have == d.TContext {
			out = append(out, p)
		}
	}
	return out
}

var mountEscapes = strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`)

// tmpfs — точки монтирования tmpfs.
func (f *Finder) tmpfs() ([]string, error) {
	if f.Tmpfs != nil {
		return f.Tmpfs()
	}
	raw, err := os.ReadFile(filepath.Join(f.Root, "self", "mountinfo"))
	if err != nil {
		return nil, fmt.Errorf("mountinfo: %w", err)
	}
	var out []string
	for line := range strings.Lines(string(raw)) {
		left, right, _ := strings.Cut(line, " - ")
		if fields := strings.Fields(left); len(fields) > 4 && strings.HasPrefix(right, "tmpfs ") {
			out = append(out, mountEscapes.Replace(fields[4]))
		}
	}
	return out, nil
}
