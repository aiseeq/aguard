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
	"github.com/aiseeq/akit/v2/ticketref"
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
	links       []string
	git, work   map[string]bool // имена папок в ~/git и ~/work
	scratchpads func() (session.Scratchpads, error)
}

// New читает списки ~/git и ~/work; отсутствие папки — не ошибка. В выборе пространства ссылка на папку — тоже папка,
// как у ticketref.FindProjectIn. Ссылка, цель которой не открылась (её нет, петля, нет доступа), — не проект и не
// ошибка: одна такая ссылка не отнимает карту у остальных проектов.
func New(home string) (*Map, error) {
	m := &Map{home: filepath.Clean(home), git: map[string]bool{}, work: map[string]bool{}}
	for _, space := range []struct {
		name string
		has  map[string]bool
	}{{"git", m.git}, {"work", m.work}} {
		root := filepath.Join(m.home, space.name)
		entries, err := noatime.ReadDir(root)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("список проектов %s: %w", root, err)
		}
		for _, e := range entries {
			path := filepath.Join(root, e.Name())
			if e.IsDir() {
				m.known = append(m.known, path)
			} else if e.Type()&os.ModeSymlink != 0 && isDir(path) {
				m.links = append(m.links, path)
			} else {
				continue
			}
			space.has[e.Name()] = true
		}
	}
	m.scratchpads = sync.OnceValues(func() (session.Scratchpads, error) {
		return session.ReadScratchpads(session.ProjectsDir(m.home))
	})
	return m, nil
}

func isDir(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

// Known — папки репозиториев по порядку, вместе со скрытыми; ссылок среди них нет.
func (m *Map) Known() []string { return m.known }

// Links — ссылки на папки в ~/git и ~/work. Они отдельно от Known: за ссылкой может стоять папка, которая в Known уже
// есть, и вместе они назвали бы один проект дважды.
func (m *Map) Links() []string { return m.links }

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
		if path, ok := session.ProjectPathForFolder(pad.Project, m.known...); ok {
			return m.place(path), nil
		}
	}
	return Place{}, nil
}

// place — inPath с пространством из списков репозиториев, если путь его не назвал.
func (m *Map) place(dir string) Place {
	p := inPath(m.home, dir)
	if p.Space == "" {
		p.Space, _ = ticketref.ProjectSpace(m.git[p.Name], m.work[p.Name])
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
	name, space := session.ProjectInPath(home, dir)
	return Place{Space: space, Name: name}
}
