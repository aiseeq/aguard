package disk

import (
	"slices"
	"strings"

	"github.com/aiseeq/aguard/internal/worktree"
	"github.com/aiseeq/akit/v2/session"
)

// Session — живая сессия реестра: имя и папка.
type Session struct {
	Name, ID, Cwd string
}

// Owners — кому сигнал о записи: таблица [disk.owners], иначе сессия той же папки (scratchpad — по папке проекта,
// worktree — по его репозиторию): живая, иначе по имени, которое ей дал бы cl; иначе админ пространства, иначе лид.
type Owners struct {
	Table  map[string]string // папка -> хозяин (пути раскрыты)
	Admins map[string]string // префикс папки -> админ (пути раскрыты)
	Lead   string
	Live   []Session
	// Projects — папка проекта в кодировке Claude Code -> имя сессии по таблице cl (akit/sessionname).
	Projects map[string]string
	// Scratchpads — сессии по номеру папки s/<N>. Зовётся, когда нужен хозяин такой папки: проход без обхода диска папки
	// сессий не читает.
	Scratchpads func() (session.Scratchpads, error)
}

// Of — хозяин записи path и откуда он известен.
func (o *Owners) Of(path string) (owner, why string) {
	if path == "" {
		return o.Lead, "lead"
	}
	best := ""
	for dir := range o.Table {
		if (path == dir || strings.HasPrefix(path, dir+"/")) && (len(dir) > len(best) || len(dir) == len(best) && dir < best) {
			best = dir
		}
	}
	if best != "" {
		return o.Table[best], "config"
	}
	if isScratchpad(path) {
		return o.scratchpad(path)
	}
	repo, err := worktree.Repo(path)
	if err != nil {
		return o.Lead, "lead: " + err.Error()
	}
	if repo != "" {
		return o.worktree(repo)
	}
	return o.Lead, "lead"
}

// scratchpad — хозяин временной папки сессии: живая сессия, иначе хозяин её проекта.
func (o *Owners) scratchpad(path string) (string, string) {
	pad, _ := session.ParseScratchpad(path)
	sessions := []session.Scratchpad{pad}
	if pad.Number != "" { // имя папки — номер, а не id: сессию и проект даёт список с диска
		pads, err := o.Scratchpads()
		if err != nil {
			return o.Lead, "lead: " + err.Error()
		}
		sessions = pads[pad.Number]
		pad, _ = pads.Of(path)
	}
	for _, s := range o.Live {
		if s.ID != "" && slices.ContainsFunc(sessions, func(p session.Scratchpad) bool { return p.ID == s.ID }) {
			return s.Name, "session"
		}
	}
	if pad.Project == "" {
		return o.Lead, "lead"
	}
	// Таблица имён раньше живых сессий той же папки: в ~ живёт и лид, и случайные aisee-c0 — след оставил хозяин проекта.
	if name := o.Projects[pad.Project]; name != "" {
		return name, "names"
	}
	for _, s := range o.Live {
		if session.ProjectFolder(s.Cwd) == pad.Project {
			return s.Name, "project"
		}
	}
	return o.admin(func(prefix string) bool { return strings.HasPrefix(pad.Project, session.ProjectFolder(prefix)) })
}

// worktree — хозяин worktree репозитория repo.
func (o *Owners) worktree(repo string) (string, string) {
	for _, s := range o.Live {
		if s.Cwd == repo {
			return s.Name, "worktree"
		}
	}
	if name := o.Projects[session.ProjectFolder(repo)]; name != "" {
		return name, "names"
	}
	return o.admin(func(prefix string) bool { return strings.HasPrefix(repo, prefix+"/") })
}

// admin — админ по самому длинному подходящему префиксу; нет — лид.
func (o *Owners) admin(match func(prefix string) bool) (string, string) {
	best := ""
	for prefix := range o.Admins {
		if match(prefix) && (len(prefix) > len(best) || len(prefix) == len(best) && prefix < best) {
			best = prefix
		}
	}
	if best == "" {
		return o.Lead, "lead"
	}
	return o.Admins[best], "admin"
}

// AdminOf — через кого сигнал хозяину owner: админ пространства его папки (живая сессия или проект таблицы cl),
// админу — лид, лиду — никто.
func (o *Owners) AdminOf(owner string) string {
	if owner == o.Lead {
		return ""
	}
	for _, a := range o.Admins {
		if a == owner {
			return o.Lead
		}
	}
	for _, s := range o.Live {
		if s.Name == owner {
			admin, _ := o.admin(func(prefix string) bool { return strings.HasPrefix(s.Cwd, prefix+"/") })
			return admin
		}
	}
	for project, name := range o.Projects {
		if name == owner {
			admin, _ := o.admin(func(prefix string) bool { return strings.HasPrefix(project, session.ProjectFolder(prefix)+"-") })
			return admin
		}
	}
	return o.Lead
}
