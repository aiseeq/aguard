package disk

import (
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/aiseeq/aguard/internal/worktree"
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
	// Projects — папка проекта в кодировке Claude Code -> имя сессии по таблице cl (internal/names).
	Projects map[string]string
	// Scratchpads — «claude-1000/s/<N>» -> id сессии -> папка её проекта (prune.ScratchpadOwners). Зовётся, когда
	// нужен хозяин такой папки: проход без обхода диска папки сессий не читает.
	Scratchpads func() (map[string]map[string]string, error)
}

// ProjectKey — папка проекта cwd в кодировке Claude Code: так названы папки scratchpad и ~/.claude/projects.
func ProjectKey(cwd string) string { return projectDir(cwd) }

// projectChars — что Claude Code заменяет на «-» в имени папки проекта (~/.claude/projects, claude-tmp).
var projectChars = regexp.MustCompile(`[^A-Za-z0-9]`)

func projectDir(cwd string) string { return projectChars.ReplaceAllString(cwd, "-") }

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
	if isNumbered(path) {
		return o.numbered(path)
	}
	if isScratchpad(path) {
		return o.scratchpad(filepath.Base(path), filepath.Base(filepath.Dir(path)))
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

// numbered — хозяин scratchpad s/<N>: живая сессия этого номера, иначе хозяин проекта сессии.
func (o *Owners) numbered(path string) (string, string) {
	pads, err := o.Scratchpads()
	if err != nil {
		return o.Lead, "lead: " + err.Error()
	}
	user := filepath.Dir(filepath.Dir(path))
	sessions := pads[filepath.Join(filepath.Base(user), "s", filepath.Base(path))]
	for _, s := range o.Live {
		if sessions[s.ID] != "" {
			return s.Name, "session"
		}
	}
	ids := slices.Sorted(maps.Keys(sessions))
	if len(ids) == 0 {
		return o.Lead, "lead"
	}
	return o.scratchpad(ids[0], sessions[ids[0]])
}

// scratchpad — хозяин scratchpad сессии id в папке проекта project.
func (o *Owners) scratchpad(id, project string) (string, string) {
	for _, s := range o.Live {
		if s.ID == id {
			return s.Name, "session"
		}
	}
	// Таблица имён раньше живых сессий той же папки: в ~ живёт и лид, и случайные aisee-c0 — след оставил хозяин проекта.
	if name := o.Projects[project]; name != "" {
		return name, "names"
	}
	for _, s := range o.Live {
		if projectDir(s.Cwd) == project {
			return s.Name, "project"
		}
	}
	return o.admin(func(prefix string) bool { return strings.HasPrefix(project, projectDir(prefix)) })
}

// worktree — хозяин worktree репозитория repo.
func (o *Owners) worktree(repo string) (string, string) {
	for _, s := range o.Live {
		if s.Cwd == repo {
			return s.Name, "worktree"
		}
	}
	if name := o.Projects[projectDir(repo)]; name != "" {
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
			admin, _ := o.admin(func(prefix string) bool { return strings.HasPrefix(project, projectDir(prefix)+"-") })
			return admin
		}
	}
	return o.Lead
}
