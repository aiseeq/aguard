package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aiseeq/aguard/internal/config"
	"github.com/aiseeq/aguard/internal/cpuwatch"
	"github.com/aiseeq/aguard/internal/disk"
	"github.com/aiseeq/aguard/internal/graftowner"
	"github.com/aiseeq/aguard/internal/iowatch"
	"github.com/aiseeq/aguard/internal/policy"
	"github.com/aiseeq/aguard/internal/projectdir"
	"github.com/aiseeq/aguard/internal/resourcedays"
	"github.com/aiseeq/aguard/internal/unitname"
	"github.com/aiseeq/akit/v2/proc"
	"github.com/aiseeq/akit/v2/sessionname"
)

type resourceMonitor struct {
	mu    sync.Mutex // disk and cpu run in separate watcher loops
	store resourcedays.Store

	// Only the CPU loop touches the current round.
	services map[string]string
	pc       *resourcedays.Snapshot
	hints    map[string]resourceHint

	containers map[string]map[string]string // машина → id живого контейнера → имя; пусто — docker его не назвал
}

func (a *app) resourceCPURound(ctx context.Context, c *config.Config) error {
	if m := a.resources; m != nil {
		m.services = c.IO.Owners
		m.pc, m.hints = nil, nil
	}
	return a.cpuRound(ctx, &c.Cpu)
}

func (a *app) resourceRound(cfg *cpuwatch.Config) {
	m := a.resources
	if m == nil {
		return
	}
	snapshots := map[string]resourcedays.Snapshot{}
	if m.pc != nil {
		snapshots["pc"] = *m.pc
	}
	h := a.cpu[""]
	mount := h.cpuUsage.MountRoot
	block := filepath.Join(mount, "../../block")
	journal := a.resourceEnded
	if journal == nil {
		journal = resourceEnded
	}
	local, err := resourcedays.Local(h.root, mount, block, func() string {
		ended, err := journal()
		if err != nil { // без итогов хвосты закрытых областей остаются у родителя, как и были
			a.warn("resources", "итоги закрытых областей", "err", err)
		}
		return ended
	})
	if err != nil {
		a.warn("resources", "снимок ноута", "err", err)
	}
	if local.Boot != "" {
		snapshots["laptop"] = local
		m.nameContainers("laptop", local, a.dockerNames, a.warnResources)
	}
	p := a.resourceProjects()
	p.resolver = a.cpuResolver(cfg)
	p.hints, p.services, p.containers = m.hints, m.services, m.containers
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.store.Tick(a.currentTime().Round(0), snapshots, p.owner); err != nil {
		a.warn("resources", "учёт суток", "err", err)
	}
	if err := errors.Join(p.err, p.resolver.Err()); err != nil {
		a.warn("resources", "часть хозяев не определена", "err", err)
	}
}

func resourceEnded() (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), dockerTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "journalctl", resourcedays.EndedArgs...)
	cmd.WaitDelay = queueExternalKillWait
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("journalctl: %w", err)
	}
	return string(out), nil
}

func (a *app) saveResources() {
	if err := a.resources.store.Save(time.Now()); err != nil {
		a.warn("resources", "сохранение при остановке", "err", err)
	}
}

type resourceProjects struct {
	liveJobs                   func() ([]*cpuwatch.Job, error)
	home                       string
	projects                   *projectdir.Map
	resolver                   *cpuwatch.Resolver
	services, byName, sessions map[string]string
	byFolder                   map[string]string // имя папки проекта строчными -> проект
	hints                      map[string]resourceHint
	containers                 map[string]map[string]string
	err                        error
}

func (p *resourceProjects) failed(err error) {
	if err != nil && p.err == nil {
		p.err = err
	}
}

func (a *app) resourceProjects() *resourceProjects {
	projects, err := projectdir.New(a.home)
	p := &resourceProjects{home: a.home, projects: projects, byName: map[string]string{}, sessions: map[string]string{}, byFolder: map[string]string{}}
	p.failed(err)
	var paths, links []string
	if projects != nil {
		paths, links = projects.Known(), projects.Links()
	}
	table, err := a.namesTable("resources")
	p.failed(err)
	if err == nil {
		for _, dir := range paths {
			key := strings.TrimPrefix(dir, a.home+"/")
			addProject(p.byName, sessionname.For(dir, a.home, table), key)
			addProject(p.byFolder, strings.ToLower(filepath.Base(dir)), key)
		}
		// Ссылка спорит с папкой только за своё имя. Сессию она получает, если та не занята другим проектом; имя сессии
		// — по имени ссылки: For раскрыл бы её до проекта, на который она ведёт.
		for _, link := range links {
			folder, name := strings.ToLower(filepath.Base(link)), sessionname.Folder(filepath.Base(link))
			addProject(p.byFolder, folder, strings.TrimPrefix(link, a.home+"/"))
			if _, taken := p.byName[name]; !taken || p.byFolder[folder] == "" {
				p.byName[name] = p.byFolder[folder]
			}
		}
	}
	alive, err := a.reg.Alive()
	p.failed(err)
	for name := range alive {
		if project := p.folder(alive[name].Cwd); project != "" {
			p.sessions[name] = project
		} else if slices.Contains([]string{a.home, filepath.Join(a.home, "git"), filepath.Join(a.home, "work")}, filepath.Clean(alive[name].Cwd)) {
			if name == "lead" || strings.HasSuffix(name, "-admin") {
				p.sessions[name] = name // лид и админы пространств работают вне репозиториев: проект — сама сессия
			}
		}
	}
	return p
}

// addProject записывает проект под именем; имя двух проектов не называет ни одного.
func addProject(m map[string]string, name, key string) {
	if existing, ok := m[name]; ok && existing != key {
		key = ""
	}
	m[name] = key
}

// folder — ключ проекта папки; непрочитанный список репозиториев уже назван в p.err.
func (p *resourceProjects) folder(dir string) string {
	if p.projects == nil {
		return ""
	}
	place, err := p.projects.Of(dir)
	p.failed(err)
	return place.Key()
}

func (p *resourceProjects) named(name string) string {
	if key := p.sessions[name]; key != "" {
		return key
	}
	return p.byName[name]
}

func (p *resourceProjects) graft(kind string) string {
	repo, _, ok := strings.Cut(kind, ":")
	if !ok || !filepath.IsLocal(repo) || repo == "." || filepath.Base(repo) != repo {
		return ""
	}
	project, _, err := graftowner.Resolve(kind, p.home, func(dir string) (string, error) { return p.folder(dir), nil })
	p.failed(err)
	return project
}

func (p *resourceProjects) testProject(host, path string) string {
	if host == "pc" {
		hint := p.hints[path]
		if key := p.graft(hint.Kind); key != "" {
			return key
		}
		return p.graft(projectdir.Remote(p.home, hint.Cwd, hint.Root) + ":")
	}
	b, err := os.ReadFile(filepath.Join(p.resolver.GraftHeavyDir, filepath.Base(path)))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		p.failed(err)
	}
	if key := p.graft(strings.TrimSpace(string(b))); key != "" {
		return key
	}
	pid, _ := graftowner.ScopePID(path)
	return cmp.Or(p.processProject(path, pid), p.parentProject(path))
}

// parentProject — проект сессии или бойца, запустивших graft: тесты в копии репозитория (/tmp, scratchpad) папка не относит.
func (p *resourceProjects) parentProject(path string) string {
	chain, err := graftowner.ParentChain(p.resolver.ProcRoot, path)
	p.failed(err)
	parent, _, err := graftowner.ResolveParentOwner(chain, func(unit string) (string, string, error) {
		return p.worker("laptop", unit), "", nil
	})
	p.failed(err)
	if parent.Worker {
		return parent.Master
	}
	return p.named(parent.Master)
}

func (p *resourceProjects) processProject(path string, pid int) string {
	dir := filepath.Join(p.resolver.ProcRoot, strconv.Itoa(pid))
	b, err := os.ReadFile(filepath.Join(dir, "cgroup"))
	if err != nil {
		if !proc.Gone(err) {
			p.failed(err)
		}
		return ""
	}
	if proc.ParseCgroup(string(b)) != path {
		return ""
	}
	cwd, err := os.Readlink(filepath.Join(dir, "cwd"))
	if err != nil {
		if !proc.Gone(err) {
			p.failed(err)
		}
		return ""
	}
	return p.folder(cwd)
}

// Without a job ID only an unambiguous checkout among live units is usable.
// LiveJobs reads the jobs named by the units, not the worker history.
func (p *resourceProjects) workerTree(unit string) string {
	if p.liveJobs == nil {
		p.liveJobs = sync.OnceValues(p.resolver.Jobs.LiveJobs)
	}
	jobs, err := p.liveJobs()
	if err != nil {
		p.failed(err)
		return ""
	}
	var key string
	for _, j := range cpuwatch.JobsForScope(unit, jobs) {
		project := p.folder(j.Dir)
		if project == "" || key != "" && project != key {
			return ""
		}
		key = project
	}
	return key
}

func (p *resourceProjects) worker(host, path string) string {
	unit := filepath.Base(path)
	var job *cpuwatch.Job
	var err error
	if host == "pc" {
		description := cmp.Or(p.hints[path].Description, p.hints[unit].Description)
		if tree := cpuwatch.WorkerScopeTree(description); tree != "" {
			return p.folder(tree)
		}
		id, _, ok := cpuwatch.WorkerScopeJob(description)
		if !ok {
			return p.workerTree(unit)
		}
		job, err = p.resolver.Jobs.ByID(id)
	} else if pid := policy.WorkerScopePid(unit); pid > 0 {
		return p.processProject(path, pid)
	} else {
		job, err = p.resolver.Jobs.ByUnit(unit)
	}
	p.failed(err)
	if job == nil {
		return ""
	}
	return p.folder(job.Dir)
}

func (p *resourceProjects) owner(host, path string) resourcedays.Owner {
	unit := filepath.Base(path)
	if id := cpuwatch.ContainerID(unit); id != "" {
		name := p.containers[host][id]
		if o := resourceOwner(p.container(name), partContainers); o.Project != "" || name == "" {
			return o
		}
		return resourcedays.Owner{Part: partContainers}
	}
	if _, ok := graftowner.ScopePID(unit); ok {
		return resourceOwner(p.testProject(host, path), "тесты")
	}
	parsed := proc.ParseUnitName(unit)
	if parsed.Kind == proc.UnitWorker || parsed.Kind == proc.UnitPCWorker || unitname.IsWorkerScope(unit) {
		return resourceOwner(p.worker(host, path), "бойцы")
	}
	o := p.resolver.Owner(&cpuwatch.Task{Cgroup: unit})
	switch o.Kind {
	case cpuwatch.KindSession:
		return resourceOwner(p.named(o.Master), "сессии")
	case cpuwatch.KindFarm:
		return resourceOwner(p.named(o.Master), "бойцы")
	}
	if o := resourceOwner(p.named(iowatch.UnitOwner(p.services, unit)), "служба"); o.Project != "" {
		return o
	}
	return resourcedays.Owner{Part: foreignPart(path)}
}

// Части расхода без проекта: они не долг учёта. Остальное без проекта — остаток слайсов: области закрылись между замерами.
const (
	partSystem     = "система"   // system.slice, init и менеджер пользователя
	partPrograms   = "программы" // рабочий стол и приложения пользователя
	partContainers = "контейнеры"
)

// foreignPart — чья служба или область, если она не агентов; пусто — область агентов, у которой проект не нашёлся.
func foreignPart(path string) string {
	switch {
	case strings.HasPrefix(path, "/system.slice/"), filepath.Base(path) == "init.scope", strings.HasPrefix(filepath.Base(path), "user@"):
		return partSystem
	case strings.Contains(path, "/session.slice/"), strings.Contains(path, "/background.slice/"), strings.Contains(path, "/app.slice/app-") && !strings.Contains(path, "/app-graft.slice/"):
		return partPrograms
	}
	return ""
}

// container — проект контейнера: [io.owners] по имени, иначе имя начинается с имени папки проекта
// (`shop-test-pg` → git/shop) или его мастера.
func (p *resourceProjects) container(name string) string {
	if key := p.named(iowatch.UnitOwner(p.services, name)); key != "" {
		return key
	}
	for prefix := name; prefix != ""; {
		if key := cmp.Or(p.byFolder[prefix], p.byName[sessionname.Folder(prefix)]); key != "" {
			return key
		}
		i := strings.LastIndexByte(prefix, '-')
		if i < 0 {
			break
		}
		prefix = prefix[:i]
	}
	return ""
}

// nameContainers узнаёт имена контейнеров снимка: docker спрашивается, только когда появился новый id.
func (m *resourceMonitor) nameContainers(host string, s resourcedays.Snapshot, ask func() (map[string]string, error), warn func(string, error)) {
	known, next, fresh := m.containers[host], map[string]string{}, false
	for path := range s.Groups {
		id := cpuwatch.ContainerID(filepath.Base(path))
		if id == "" {
			continue
		}
		name, ok := known[id]
		next[id], fresh = name, fresh || !ok
	}
	if fresh {
		names, err := ask()
		if err != nil {
			warn("имена контейнеров "+host, err)
			return // новые id спросим в следующем проходе
		}
		for id := range next {
			if names[id] != "" {
				next[id] = names[id]
			}
		}
	}
	if m.containers == nil {
		m.containers = map[string]map[string]string{}
	}
	m.containers[host] = next
}

func (a *app) warnResources(what string, err error) { a.warn("resources", what, "err", err) }

func resourceOwner(project, part string) resourcedays.Owner {
	if project == "" {
		return resourcedays.Owner{}
	}
	return resourcedays.Owner{Project: project, Part: part}
}

// resourceWalk consumes the same entries as the accepted disk pass. It never
// scans directories or treats the addressee of an escalation as a project.
func (a *app) resourceWalk(owners *disk.Owners, usage map[string]disk.Usage) {
	m := a.resources
	if m == nil {
		return
	}
	p := a.resourceProjects()
	space := map[string]int64{}
	for path, u := range usage {
		if nestedEntry(path, usage) {
			continue
		}
		name, why := owners.Of(path)
		var project string
		switch why {
		case "config", "session", "project", "names", "worktree":
			project = p.named(name)
		}
		if why != "config" && (project == "" || why == "worktree") {
			if key := p.folder(path); key != "" {
				project = key
			}
		}
		space[project] += u.Bytes
	}
	if p.err != nil {
		a.warn("resources", "хозяева папок", "err", p.err)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	// The walk may cross midnight: it belongs to the day on which it ended.
	if err := m.store.Space(a.currentTime().Round(0), space); err != nil {
		a.warn("resources", "место на диске", "err", err)
	}
}

func nestedEntry(path string, usage map[string]disk.Usage) bool {
	for d := filepath.Dir(path); d != filepath.Dir(d); d = filepath.Dir(d) {
		if _, ok := usage[d]; ok {
			return true
		}
	}
	return false
}
