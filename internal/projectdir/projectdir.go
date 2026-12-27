// Package projectdir — единственная в aguard карта «рабочая папка → проект». Ею пользуются допуски и учёт ресурсов,
// владельцы процессов, замер PC и реплики пользователя: одна и та же папка во всех отчётах относится к одному проекту.
package projectdir

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/aiseeq/aguard/internal/noatime"
	"github.com/aiseeq/aguard/internal/worktree"
	"github.com/aiseeq/akit/v2/session"
)

// spaces — пространства репозиториев в доме. named — папки, где проект называет следующая часть пути, а пространство
// из пути не видно.
var (
	spaces = []string{"git", "work"}
	named  = []string{".cache/worktrees", "agent-data/ticket", "agent-data/month"}
)

// Place — проект папки. Space пусто, если имя названо путём, а такого репозитория на диске нет или он есть в обоих
// пространствах.
type Place struct{ Space, Name string }

// Key — «git/aguard»; без пространства — пусто.
func (p Place) Key() string {
	if p.Space == "" {
		return ""
	}
	return p.Space + "/" + p.Name
}

// Map — карта папок ноутбука. Список репозиториев читается один раз, в New.
type Map struct {
	home        string
	known       []string
	space       map[string]string // имя репозитория -> пространство; пусто — имя есть в обоих
	scratchpads func() (session.Scratchpads, error)
}

// New читает списки ~/git и ~/work; отсутствие папки — не ошибка.
func New(home string) (*Map, error) {
	m := &Map{home: filepath.Clean(home), space: map[string]string{}}
	for _, space := range spaces {
		root := filepath.Join(m.home, space)
		entries, err := noatime.ReadDir(root)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("список проектов %s: %w", root, err)
		}
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			m.known = append(m.known, filepath.Join(root, e.Name()))
			if _, twin := m.space[e.Name()]; twin {
				m.space[e.Name()] = ""
			} else {
				m.space[e.Name()] = space
			}
		}
	}
	m.scratchpads = sync.OnceValues(func() (session.Scratchpads, error) {
		return session.ReadScratchpads(session.ProjectsDir(m.home))
	})
	return m, nil
}

// Known — папки репозиториев по порядку, вместе со скрытыми.
func (m *Map) Known() []string { return m.known }

// Of — проект папки ноутбука. По порядку: репозиторий, на который указывает .git рабочего дерева у самой папки или
// выше; имя в самом пути; проект сессии, чья это временная папка. Ничего не подошло — пустой Place без ошибки. .git не
// прочитался — проект, названный в пути, вместе с ошибкой.
func (m *Map) Of(dir string) (Place, error) {
	if dir == "" {
		return Place{}, nil
	}
	dir = filepath.Clean(dir)
	for d := dir; d != m.home && d != filepath.Dir(d); d = filepath.Dir(d) {
		repo, err := worktree.Repo(d)
		if err != nil {
			return m.place(dir), err
		}
		if repo == "" {
			continue
		}
		if p := m.place(repo); p.Name != "" {
			return p, nil
		}
		break // репозиторий вне git и work: остаётся имя в пути
	}
	if p := m.place(dir); p.Name != "" {
		return p, nil
	}
	if !strings.HasPrefix(dir, filepath.Join(m.home, ".cache", "claude-tmp")+"/") {
		return Place{}, nil
	}
	pads, err := m.scratchpads()
	if err != nil {
		return Place{}, fmt.Errorf("папки сессий: %w", err)
	}
	if pad, ok := pads.Of(dir); ok {
		for _, path := range m.known {
			if session.ProjectFolder(path) == pad.Project {
				return m.place(path), nil
			}
		}
	}
	return Place{}, nil
}

// place — inPath с пространством из списка репозиториев, если путь его не назвал.
func (m *Map) place(dir string) Place {
	p := inPath(m.home, dir)
	if p.Space == "" {
		p.Space = m.space[p.Name]
	}
	return p
}

// Remote — имя проекта процесса PC: из пути его рабочей папки, иначе имя папки root — корня репозитория, найденного на
// PC. Диск ноутбука не читается, дом на PC такой же.
func Remote(home, cwd, root string) string {
	if p := inPath(home, cwd); p.Name != "" {
		return p.Name
	}
	if root == "" {
		return ""
	}
	return filepath.Base(root)
}

// inPath — проект, названный в тексте пути; диск не читается.
func inPath(home, dir string) Place {
	rel, ok := strings.CutPrefix(filepath.Clean(dir), filepath.Clean(home)+"/")
	if !ok {
		return Place{}
	}
	for _, space := range spaces {
		if rest, ok := strings.CutPrefix(rel, space+"/"); ok {
			name, _, _ := strings.Cut(rest, "/")
			return Place{Space: space, Name: name}
		}
	}
	for _, root := range named {
		if rest, ok := strings.CutPrefix(rel, root+"/"); ok {
			name, _, _ := strings.Cut(rest, "/")
			return Place{Name: name}
		}
	}
	return Place{}
}
