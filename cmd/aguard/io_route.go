package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/aiseeq/aguard/internal/cpuwatch"
	"github.com/aiseeq/aguard/internal/disk"
	"github.com/aiseeq/aguard/internal/graftowner"
	"github.com/aiseeq/aguard/internal/guide"
	"github.com/aiseeq/aguard/internal/ioroute"
	"github.com/aiseeq/aguard/internal/iowatch"
	"github.com/aiseeq/aguard/internal/names"
	"github.com/aiseeq/aguard/internal/noatime"
	"github.com/aiseeq/aguard/internal/worktree"
	"github.com/aiseeq/akit/proc"
)

// Маршрут случаев фриза (тикет alert-async): хозяин виновника по главной cgroup, класс — что фризило; письма и
// тикеты по ioroute. Тикеты заводит одна горутина: два случая одного класса не заводят два тикета.

// ioOwnerFinder — хозяин главной cgroup случая.
type ioOwnerFinder struct {
	jobs          *cpuwatch.Jobs
	units         map[string]string // служба → сессия ([io] owners)
	tools         map[string]string // процесс → сессия-хозяин инструмента ([io] tools)
	home          string
	table         map[string]string               // таблица имён cl: папка → сессия
	tableErr      error                           // таблица битая и прошлой нет: хозяина по папке не назвать
	sessions      func(id string) (string, error) // живая сессия по SessionID, "" — нет такой
	sessionExists func(who string) bool           // результат той же проверки папки, что и у classTicket
	sessionCache  map[string]bool                 // результат проверки папки на время жизни ioOwnerFinder
	toolIndex     map[string][]string             // собранный инструмент → папки проектов (builtTools)
	toolIndexAt   time.Time
	toolIndexErr  error
	pathOwners    *disk.Owners
	pathOwnersErr error
}

func (a *app) ioOwners(cfg *iowatch.Config) *ioOwnerFinder {
	// Холодный старт с битой таблицей — не пустая таблица, а ошибка в случаях с хозяином по папке: случай идёт как без
	// хозяина (лиду), а не <проект>-master по догадке — мастеру, которого таблица могла переименовать.
	table, err := a.namesTable("io")
	var pathOwners *disk.Owners
	full, configErr := a.config()
	if configErr == nil {
		pathOwners = &disk.Owners{Table: full.Disk.Owners, Admins: full.Admins, Lead: full.Lead}
	}
	return &ioOwnerFinder{units: cfg.Owners, tools: cfg.Tools, home: a.home, table: table, tableErr: err, pathOwners: pathOwners, pathOwnersErr: configErr,
		jobs:          &cpuwatch.Jobs{Dir: filepath.Join(a.home, ".local", "state", "worker"), Units: a.workerUnitDirs()},
		sessionExists: func(who string) bool { _, err := a.sessionDir("io", who, cfg.Lead); return err == nil },
		sessions: func(id string) (string, error) {
			alive, err := a.reg.Alive()
			if err != nil {
				return "", err
			}
			for _, name := range slices.Sorted(maps.Keys(alive)) {
				if alive[name].SessionID == id {
					return name, nil
				}
			}
			return "", nil
		}}
}

// routeCase — случай для маршрута. Хозяина нет, когда главную cgroup не к кому отнести или запись устройства —
// удаление снимков btrfs (главная тут не виновник: 11.11 01:21:33 farm.test прочёл 6 МБ при 2166 МБ фона ядра, а
// хозяину ушёл тикет); чтение главной — подкачка — хозяин есть, но с пометкой Victim; сбой поиска задания бойца или
// сессии по scratchpad — хозяина нет, ошибка наверх.
func (o *ioOwnerFinder) routeCase(c *iowatch.Case) (ioroute.Case, error) {
	rc, err := o.routeAttribution(c)
	if c.DeviceStall && c.Culprits != nil && c.Culprits.DeviceWrite > 0 &&
		c.Culprits.MainWrite < c.Culprits.DeviceWrite/2+c.Culprits.DeviceWrite%2 {
		rc.NoTicket = true
	}
	return rc, err
}

func (o *ioOwnerFinder) routeAttribution(c *iowatch.Case) (ioroute.Case, error) {
	rc := ioRouteBase(c)
	cul := c.Culprits
	if cul.SnapshotDeletion() {
		rc.Class, rc.Generic = "btrfs-snapshot", true
		return rc, nil
	}
	// Фон ядра больше всего I/O главной: главная не виновник, класс и маршрут — как у фона ядра без главной
	// (неделя 01–08.12: 70 из 107 случаев с главной, грязных страниц у cgroup — единицы МБ при гигабайтах фона).
	if cul.KernelBackground() {
		rc.Class, rc.Generic = "kernel", true
		return rc, nil
	}
	if cul == nil || !filepath.IsAbs(cul.Main) {
		rc.Class, rc.Generic = "unknown", true
		return rc, nil
	}
	// Старая сводка может хранить лист от прежней главной. Маршрут работает и со сводками без пересчёта.
	if cul.MainProc == "" && cul.MainLeafProc != "" {
		current := *cul
		current.MainLeafProc = ""
		cul = &current
	}
	rc.Victim = c.PagingVictim()
	unit := proc.ServiceUnit(cul.Main)
	if isGraftHeavy(cul.Main) {
		return o.routeGraftHeavy(cul, rc)
	}
	if rootSessionRE.MatchString(cul.Main) {
		rc.Class, rc.Generic = "root", true
		if c.Sudo != nil {
			rc.Owner = c.Sudo.Owner
		}
		return rc, nil
	}
	if name, _, ok := proc.SessionScope(cul.Main); ok {
		rc.Class, rc.Generic = o.processClass(cul, "session")
		rc.Owner = name
		var err error
		rc.TicketOwner, err = o.toolOwnerOf(cul)
		return rc, err
	}
	if strings.HasPrefix(unit, "worker-") {
		rc.Class, rc.Generic = o.processClass(cul, "worker")
		owner, err := o.workerOwner(unit)
		if err != nil {
			return rc, err
		}
		rc.Owner = owner
		rc.TicketOwner, err = o.toolOwnerOf(cul)
		return rc, err
	}
	if owner, ok := o.units[unit]; ok {
		// Служба хозяина ([io] owners) с чужим инструментом (tl, graft в adream.service) — тикет владельцу инструмента
		// и класс по процессу; свой процесс службы — класс по службе, как раньше (io-tool-owner-low).
		rc.Class, rc.Owner = ioroute.TicketClass(iowatch.CgroupName(cul.Main)), owner
		toolOwner, err := o.toolOwnerOf(cul)
		if toolOwner != "" && toolOwner != owner {
			rc.Class, rc.Generic = o.processClass(cul, rc.Class)
			rc.TicketOwner = toolOwner
		}
		return rc, err
	}
	rc.Class = ioroute.TicketClass(iowatch.CgroupName(cul.Main))
	owner, err := o.byCulpritProcess(cul)
	rc.Owner = owner
	toolOwner, toolErr := o.toolOwnerOf(cul)
	if owner != "" || toolOwner != "" {
		rc.Class, rc.Generic = o.processClass(cul, rc.Class)
		rc.TicketOwner = toolOwner
	}
	return rc, errors.Join(err, toolErr)
}

func (o *ioOwnerFinder) routeGraftHeavy(cul *iowatch.Culprit, rc ioroute.Case) (ioroute.Case, error) {
	owner, err := o.graftHeavyOwner(cul)
	if err != nil {
		return rc, err
	}
	if owner == "" {
		owner, err = o.byCulpritProcess(cul)
	}
	rc.Owner = owner
	rc.Class = ioroute.TicketClass(iowatch.CgroupName(cul.Main))
	toolOwner, toolErr := o.toolOwnerOf(cul)
	if owner != "" || toolOwner != "" {
		rc.Class, rc.Generic = o.processClass(cul, rc.Class)
		rc.TicketOwner = toolOwner
	}
	return rc, errors.Join(err, toolErr)
}

func ioRouteBase(c *iowatch.Case) ioroute.Case {
	return ioroute.Case{Start: c.Start, End: c.End, DurMS: c.DurMS, Text: ioCaseLine(c)}
}

func isGraftHeavy(main string) bool {
	base := filepath.Base(main)
	return strings.HasPrefix(base, "graft-heavy-") && strings.HasSuffix(base, ".scope")
}

func (o *ioOwnerFinder) graftHeavyOwner(cul *iowatch.Culprit) (string, error) {
	owner, _, err := graftowner.Resolve(cul.GraftKind, o.home, o.nameFor)
	if err != nil || owner != "" {
		return owner, err
	}
	chain := make([]graftowner.Process, 0, len(cul.ParentChain))
	for i := range cul.ParentChain {
		parent := &cul.ParentChain[i]
		if filepath.IsAbs(parent.Cgroup) {
			chain = append(chain, graftowner.Process{PID: parent.PID, PPID: parent.PPID, Comm: parent.Comm, Cgroup: parent.Cgroup})
		}
	}
	parentOwner, _, err := graftowner.ResolveParentOwner(chain, func(unit string) (string, string, error) {
		name, err := o.workerOwner(unit)
		return name, "", err
	})
	return parentOwner.Master, err
}

func (o *ioOwnerFinder) selectedProc(c *iowatch.Culprit) string {
	if c.MainLeafProc != "" {
		return c.MainLeafProc
	}
	return c.MainProc
}

func (o *ioOwnerFinder) processClass(c *iowatch.Culprit, generic string) (string, bool) {
	return byProc(o.selectedProc(c), generic)
}

// toolOwner — сессия, которая чинит инструмент process: сначала [io] tools, затем проект, где инструмент собран.
// Чужой инструмент в сессии (tl, graft, sub у dream-master) — тикет его хозяину, а не сессии, у которой он завис
// (пользователь 26.11 13:34, тикет io-route-tool-owner); свой инструмент сессии даёт её же имя — тикет ей. По месту
// сборки — только I/O самого процесса: с пометкой детей у запускателя (worker, graft gate, mut) это тесты и сборка
// проекта, который его звал, — тикет хозяину задания, репозитория или сессии.
func (o *ioOwnerFinder) toolOwner(process string) (string, error) {
	return o.toolOwnerRun(process, "")
}

// toolOwnerRun — toolOwner с командной строкой процесса: тёзку по системному пути (systemProgram) не относит к проекту.
func (o *ioOwnerFinder) toolOwnerRun(process, cmdline string) (string, error) {
	base := iowatch.ProcBase(process)
	if owner, ok := o.tools[base]; ok {
		return owner, nil
	}
	if strings.HasSuffix(process, iowatch.ChildrenMark) || systemProgram(base, cmdline) {
		return "", nil
	}
	return o.builtToolOwner(base)
}

// toolOwnerOf — владелец инструмента выбранного процесса виновника (лист, иначе главный) с его командной строкой.
func (o *ioOwnerFinder) toolOwnerOf(cul *iowatch.Culprit) (string, error) {
	process := o.selectedProc(cul)
	return o.toolOwnerRun(process, cul.ProcessDetails[process].Cmdline)
}

// systemProgram — процесс base запущен по системному пути (/usr/bin/lex — flex, а не ~/git/lex/bin/lex): тёзка
// собранного инструмента, хозяина по месту сборки нет. Путь берётся из argv0, только если его имя — сам процесс (comm
// обрезан до commMax): у скрипта с шебангом argv0 — интерпретатор (/bin/bash …/run.sh), а не он сам. /usr/local и
// ~/go/bin не системные: туда ставятся и наши инструменты (aguard-track-helper, glint).
func systemProgram(base, cmdline string) bool {
	argv0, _, _ := strings.Cut(cmdline, " ")
	name := filepath.Base(argv0)
	if name != base && (len(base) != commMax || !strings.HasPrefix(name, base)) {
		return false
	}
	if strings.HasPrefix(argv0, "/usr/local/") {
		return false
	}
	for _, prefix := range []string{"/usr/", "/bin/", "/sbin/", "/opt/"} {
		if strings.HasPrefix(argv0, prefix) {
			return true
		}
	}
	return false
}

const (
	commMax       = 15               // длина comm в ядре: длинное имя инструмента обрезано до неё
	toolIndexLife = 10 * time.Minute // свежесть списка собранных инструментов
)

// builtToolOwner — хозяин инструмента по месту сборки: ровно один проект ~/git/<p> или ~/work/<p> с исполняемым
// обычным файлом bin/<имя> или <подпапка>/bin/<имя> (llmark/tool/bin/worker); comm длиной commMax сверяется по началу
// имени. Системные утилиты (du, rg, bash) нигде не собраны — хозяина нет, тикет остаётся сессии, чей код их звал. Два
// проекта с одним именем — хозяина нет: не гадаем. Сбой чтения папок или битая таблица имён — ошибка: случай идёт без
// владельца инструмента, а не мастеру по догадке.
func (o *ioOwnerFinder) builtToolOwner(base string) (string, error) {
	if base == "" || o.home == "" {
		return "", nil
	}
	index, err := o.builtTools()
	if err != nil {
		return "", err
	}
	var projects []string
	for _, name := range slices.Sorted(maps.Keys(index)) {
		dirs := index[name]
		if name != base && (len(base) != commMax || !strings.HasPrefix(name, base)) {
			continue
		}
		for _, dir := range dirs {
			if !slices.Contains(projects, dir) {
				projects = append(projects, dir)
			}
		}
	}
	if len(projects) != 1 {
		return "", nil
	}
	return o.nameFor(projects[0])
}

// builtTools — имя собранного инструмента → папки проектов, где он собран; список живёт toolIndexLife.
func (o *ioOwnerFinder) builtTools() (map[string][]string, error) {
	if !o.toolIndexAt.IsZero() && time.Since(o.toolIndexAt) < toolIndexLife {
		return o.toolIndex, o.toolIndexErr // сбой тоже живёт toolIndexLife: один нечитаемый bin не обходит все папки на каждый случай
	}
	index := map[string][]string{}
	for _, root := range []string{filepath.Join(o.home, "git"), filepath.Join(o.home, "work")} {
		projects, err := visibleDirs(root)
		if err != nil {
			return o.keepToolIndex(nil, err)
		}
		for _, project := range projects {
			subs, err := visibleDirs(project)
			if err != nil {
				return o.keepToolIndex(nil, err)
			}
			bins := []string{filepath.Join(project, "bin")}
			for _, sub := range subs {
				bins = append(bins, filepath.Join(sub, "bin"))
			}
			for _, bin := range bins {
				if err := addBuiltTools(index, bin, project); err != nil {
					return o.keepToolIndex(nil, err)
				}
			}
		}
	}
	return o.keepToolIndex(index, nil)
}

func (o *ioOwnerFinder) keepToolIndex(index map[string][]string, err error) (map[string][]string, error) {
	o.toolIndex, o.toolIndexErr, o.toolIndexAt = index, err, time.Now()
	return index, err
}

// visibleDirs — папки внутри dir без скрытых (.venv, .git) и зависимостей (vendor, node_modules): их bin — чужие
// программы, а не инструменты проекта. Нет dir — пусто.
func visibleDirs(dir string) ([]string, error) {
	entries, err := noatime.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("собранные инструменты: %w", err)
	}
	var dirs []string
	for _, e := range entries {
		if e.IsDir() && !strings.HasPrefix(e.Name(), ".") && e.Name() != "vendor" && e.Name() != "node_modules" {
			dirs = append(dirs, filepath.Join(dir, e.Name()))
		}
	}
	return dirs, nil
}

// addBuiltTools — исполняемые обычные файлы bin в index; симлинк (bin/rg -> /usr/bin/rg) — не инструмент проекта.
func addBuiltTools(index map[string][]string, bin, project string) error {
	entries, err := noatime.ReadDir(bin)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("собранные инструменты: %w", err)
	}
	for _, e := range entries {
		if !e.Type().IsRegular() {
			continue
		}
		info, err := e.Info()
		if errors.Is(err, fs.ErrNotExist) {
			continue // файл убрали между ReadDir и Info — там больше не собран
		}
		if err != nil {
			return fmt.Errorf("собранные инструменты: %w", err)
		}
		if info.Mode().Perm()&0o111 != 0 {
			index[e.Name()] = append(index[e.Name()], project)
		}
	}
	return nil
}

func (o *ioOwnerFinder) workerOwner(unit string) (string, error) {
	job, err := o.jobs.ByUnit(unit)
	if err != nil {
		return "", fmt.Errorf("задание бойца %s: %w", unit, err)
	}
	owner := ""
	if job != nil {
		owner = job.Master
		if owner != "" && job.Owner != nil && job.Owner.Name != "" && o.sessionExists != nil && !o.hasSession(owner) {
			owner = job.Owner.Name
		}
	}
	return owner, nil
}

func (o *ioOwnerFinder) hasSession(who string) bool {
	if o.sessionCache == nil {
		o.sessionCache = make(map[string]bool)
	}
	if exists, ok := o.sessionCache[who]; ok {
		return exists
	}
	exists := o.sessionExists != nil && o.sessionExists(who)
	o.sessionCache[who] = exists
	return exists
}

// sessionTmp — scratchpad сессии Claude Code: …/claude-tmp/claude-<uid>/<ключ проекта>/<SessionID>/.
var sessionTmp = regexp.MustCompile(`/claude-tmp/claude-\d+/(-[^/ ]+)/([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})(?:/|$| )`)

// byProcess — хозяин временного scope (systemd-run пробы, песочница) по главному процессу: scratchpad сессии в
// cmdline или cwd — живая сессия с этим SessionID, иначе мастер проекта по ключу; cwd в ~/git|~/work/<проект> — его
// мастер; cwd в дереве graft ~/.cache/worktrees/<репо>/<ветка> — мастер основного репозитория. Ничего — "".
func (o *ioOwnerFinder) byProcess(d iowatch.ProcessDetails) (string, error) {
	for _, s := range []string{d.CWD, d.Cmdline} {
		name, found, err := o.byScratchpad(s)
		if err != nil {
			return "", err
		}
		if found {
			return name, err
		}
	}
	// cwd ровно ~ хозяина не говорит: из него работают Chrome, Telegram и прочие программы рабочего стола, а по таблице
	// имён ~ — лид (находка проверки alert-async 08.11: Chrome — 178 случаев за неделю ушли бы лиду).
	if d.CWD != "" && filepath.Clean(d.CWD) != o.home {
		if name, found, err := o.cwdOwner(d.CWD); found || err != nil {
			return name, err
		}
	}
	// Resolve the executable, or the script argument of an interpreter. Data-file
	// arguments (for example cat /project/large-file) do not identify an owner.
	for _, arg := range commandOwnerPaths(d.Cmdline) {
		if name, found, err := o.commandPathOwner(arg); found || err != nil {
			return name, err
		}
	}
	return "", nil
}

func (o *ioOwnerFinder) byScratchpad(value string) (string, bool, error) {
	m := sessionTmp.FindStringSubmatch(value)
	if m == nil {
		return "", false, nil
	}
	if o.sessions != nil {
		name, err := o.sessions(m[2])
		if err != nil {
			return "", true, fmt.Errorf("сессия %s по scratchpad: %w", m[2], err)
		}
		if name != "" {
			return name, true, nil
		}
	}
	name, err := o.byProjectKey(m[1])
	return name, name != "" || err != nil, err
}

func (o *ioOwnerFinder) cwdOwner(cwd string) (string, bool, error) {
	name, err := o.nameFor(cwd)
	if name != "" || err != nil {
		return name, true, err
	}
	name, err = o.byWorktree(cwd)
	if name != "" || err != nil {
		return name, true, err
	}
	return o.pathOwner(cwd)
}

func (o *ioOwnerFinder) commandPathOwner(arg string) (string, bool, error) {
	arg = strings.Trim(arg, "\"'")
	if !filepath.IsAbs(arg) {
		return "", false, nil
	}
	if name, found, err := o.pathOwner(arg); found || err != nil {
		return name, found, err
	}
	// Домашняя папка и выше хозяина не говорят: по таблице имён ~ — лид, а ~/bin и ~/.local/bin общие.
	for dir := filepath.Dir(arg); dir != o.home && dir != "/"; dir = filepath.Dir(dir) {
		if name, err := o.nameFor(dir); name != "" || err != nil {
			return name, true, err
		}
		repo, err := worktree.Repo(dir)
		if err != nil {
			return "", false, err
		}
		if repo != "" {
			name, err := o.nameFor(repo)
			return name, name != "" || err != nil, err
		}
	}
	return "", false, nil
}

// commandOwnerPaths — путь, по которому судят о хозяине команды: исполняемый файл, а у интерпретатора — скрипт сразу
// за ним. Опции интерпретаторов не разбираем: с ними (bash -c, python3 -W ignore) хозяина нет, случай — лиду.
func commandOwnerPaths(cmdline string) []string {
	argv := strings.Fields(cmdline)
	if len(argv) == 0 {
		return nil
	}
	base := strings.ToLower(filepath.Base(argv[0]))
	switch {
	case base == "sh" || base == "bash" || base == "dash" || base == "zsh" || base == "ksh",
		strings.HasPrefix(base, "python") || base == "node" || base == "ruby" || base == "perl":
		argv = argv[1:]
	case base == "go" && len(argv) > 1 && argv[1] == "run":
		argv = argv[2:]
	}
	if len(argv) == 0 || !filepath.IsAbs(argv[0]) {
		return nil
	}
	return argv[:1]
}

func (o *ioOwnerFinder) pathOwner(path string) (string, bool, error) {
	if o.pathOwnersErr != nil {
		return "", true, fmt.Errorf("загрузить владельцев путей: %w", o.pathOwnersErr)
	}
	if o.pathOwners == nil {
		return "", false, nil
	}
	owner, why := o.pathOwners.Of(path)
	if owner == "" || why == "lead" || strings.HasPrefix(why, "lead:") {
		return "", false, nil
	}
	return owner, true, nil
}

func (o *ioOwnerFinder) byCulpritProcess(c *iowatch.Culprit) (string, error) {
	if c == nil {
		return "", nil
	}
	// ProcessDetails contains top processes across the whole machine window. Only
	// names tied to the selected cgroup may supply its owner.
	mainPathProc := c.CgroupMainProcPath[c.Main]
	seen := map[string]bool{}
	for _, procName := range []string{c.MainProc, c.MainLeafProc, mainPathProc} {
		if procName == "" || seen[procName] {
			continue
		}
		seen[procName] = true
		if d, ok := c.ProcessDetails[procName]; ok {
			if owner, err := o.byProcess(d); owner != "" || err != nil {
				return owner, err
			}
		}
	}
	return "", nil
}

// byWorktree — сессия основного репозитория для cwd в дереве graft ~/.cache/worktrees/<репо>/<ветка>[/…]:
// процесс без вида задачи graft и без сессии или бойца в цепочке родителей (приёмка io-owner-heavy-scope-detached).
func (o *ioOwnerFinder) byWorktree(cwd string) (string, error) {
	rel, ok := strings.CutPrefix(filepath.Clean(cwd), filepath.Join(o.home, ".cache", "worktrees")+"/")
	if !ok {
		return "", nil
	}
	parts := strings.SplitN(rel, "/", 3)
	if len(parts) < 2 {
		return "", nil
	}
	repo, err := worktree.Repo(filepath.Join(o.home, ".cache", "worktrees", parts[0], parts[1]))
	if err != nil || repo == "" {
		return "", err
	}
	return o.nameFor(repo)
}

// byProjectKey — сессия проекта по ключу папки Claude Code (путь, где / заменён на -): ~/git/<проект>, ~/work/<проект>.
func (o *ioOwnerFinder) byProjectKey(key string) (string, error) {
	homeKey := strings.ReplaceAll(o.home, "/", "-")
	for _, space := range []string{"git", "work"} {
		if p, ok := strings.CutPrefix(key, homeKey+"-"+space+"-"); ok && p != "" {
			return o.nameFor(filepath.Join(o.home, space, p))
		}
	}
	return "", nil
}

// nameFor — сессия папки dir по таблице имён; таблицы нет (битая при холодном старте) — ошибка.
func (o *ioOwnerFinder) nameFor(dir string) (string, error) {
	if o.tableErr != nil {
		return "", fmt.Errorf("хозяин %s по таблице имён: %w", dir, o.tableErr)
	}
	return names.For(dir, o.home, o.table), nil
}

func byProc(main, generic string) (string, bool) {
	if c := ioroute.TicketClass(iowatch.ProcBase(main)); c != "" {
		return c, false
	}
	return generic, true
}

// ioTicketJob — тикет хозяину: заметка в открытый io-freeze-<класс>[-N] или новый. tk, lead, log — из конфига на
// момент случая (горутина тикетов конфиг не читает).
type ioTicketJob struct {
	owner, class string
	why          ioroute.Why
	cases        []ioroute.Case
	more         int       // ранние случаи сверх ioTicketCases: в тикете только их число
	moreFrom     time.Time // начало первого и последнего из ранних: по ним — сколько ранних после закрытия прежнего тикета
	moreTo       time.Time
	moreUpTo     bool // число ранних — верхняя граница: закрытие прежнего тикета пришлось между ними
	tk, lead     string
	sendAuth     bool
	log          bool // mode = log: только журнал «завёл бы»
	file         string
}

// ioTicketFile — тикет в файле, пока не заведён: перезапуск демона его не теряет.
type ioTicketFile struct {
	Owner    string         `json:"owner,omitempty"`
	Class    string         `json:"class"`
	Why      ioroute.Why    `json:"why,omitempty"`
	Cases    []ioroute.Case `json:"cases"`
	More     int            `json:"more,omitempty"`
	MoreFrom time.Time      `json:"more_from,omitzero"`
	MoreTo   time.Time      `json:"more_to,omitzero"`
	Tk       string         `json:"tk"`
	Lead     string         `json:"lead"`
	SendAuth bool           `json:"send_auth,omitempty"`
}

// ioTicketCases — столько последних случаев в тикете, ioCaseMax — байт JSON в строке случая, ioLetterMax — в письме лиду:
// файл задания — несколько КиБ.
const (
	ioTicketCases = 10
	ioCaseMax     = 512
	ioLetterMax   = 6 << 10
)

// ioTicketRetryMax — столько незаведённых тикетов ждут повтора; сверх — самый старый теряется явно, в журнал.
const ioTicketRetryMax = 64

// ioTicketer — исполнитель тикетов: одна горутина, очередь с запасом.
type ioTicketer struct {
	a          *app
	dir        string // незаведённые тикеты, по файлу на тикет; пусто — только в памяти
	queue      chan ioTicketJob
	retryAfter time.Duration // тесты могут ускорить ожидание; по умолчанию — disk.TicketRetry
}

type ioTicketRetry struct {
	job ioTicketJob
	at  time.Time
}

func (t *ioTicketer) run(ctx context.Context) {
	var retries []ioTicketRetry
	saved := t.saved()
	for i := range saved {
		retries = append(retries, ioTicketRetry{job: saved[i]})
	}
	retries = t.trim(retries) // до прохода: он долог при сбое tk, и обрыв на нём не должен копить файлы
	ready := make(chan ioTicketJob, cap(t.queue))
	var intake sync.WaitGroup
	intake.Go(func() { t.intake(ctx, ready) })
	defer intake.Wait()
	var timer *time.Timer
	var timerC <-chan time.Time
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	delay := t.retryAfter
	if delay <= 0 {
		delay = disk.TicketRetry
	}
	for {
		now := time.Now()
		for i := 0; i < len(retries); {
			if now.Before(retries[i].at) {
				i++
				continue
			}
			job := retries[i].job
			retries = append(retries[:i], retries[i+1:]...)
			if err := t.apply(ctx, job); err != nil {
				t.failed(job, err)
				retries = append(retries, ioTicketRetry{job: job, at: time.Now().Add(delay)})
			} else {
				t.forget(job)
			}
			if ctx.Err() != nil {
				return
			}
		}
		retries = t.trim(retries)
		if len(retries) == 0 {
			timerC = nil
		} else {
			wait := time.Until(retries[0].at)
			for i := 1; i < len(retries); i++ {
				retry := &retries[i]
				if d := time.Until(retry.at); d < wait {
					wait = d
				}
			}
			if wait < 0 {
				wait = 0
			}
			if timer == nil {
				timer = time.NewTimer(wait)
			} else {
				timer.Stop()
				select {
				case <-timer.C:
				default:
				}
				timer.Reset(wait)
			}
			timerC = timer.C
		}
		select {
		case <-ctx.Done():
			return
		case <-timerC:
		case job := <-ready:
			if err := t.apply(ctx, job); err != nil {
				t.failed(job, err)
				retries = append(retries, ioTicketRetry{job: job, at: time.Now().Add(delay)})
			} else {
				t.forget(job)
			}
		}
	}
}

// drain — очередь в файлы: остановка демона, run уже вышел или выходит.
func (t *ioTicketer) drain() {
	for {
		select {
		case job := <-t.queue:
			t.save(&job)
		default:
			return
		}
	}
}

func (t *ioTicketer) files() ioJobFiles[ioTicketFile] {
	return ioJobFiles[ioTicketFile]{a: t.a, dir: t.dir}
}

func (t *ioTicketer) save(job *ioTicketJob) {
	if t.dir == "" || job.log {
		return
	}
	path, err := t.files().save(ioTicketFile{Owner: job.owner, Class: job.class, Why: job.why, Cases: job.cases, More: job.more, MoreFrom: job.moreFrom, MoreTo: job.moreTo, Tk: job.tk, Lead: job.lead, SendAuth: job.sendAuth})
	if err != nil {
		t.a.warn("io", "тикет о фризе не сохранён, перезапуск его потеряет", "owner", job.owner, "class", job.class, "err", err)
		return
	}
	job.file = path
}

// trim бросает самые старые сверх ioTicketRetryMax вместе с их файлами.
func (t *ioTicketer) trim(retries []ioTicketRetry) []ioTicketRetry {
	for len(retries) > ioTicketRetryMax {
		old := &retries[0].job
		t.a.warn("io", "тикетов в ожидании больше предела, самый старый брошен", "owner", old.owner, "class", old.class, "cases", old.count())
		t.forget(*old)
		retries = retries[1:]
	}
	return retries
}

func (t *ioTicketer) forget(job ioTicketJob) {
	if err := t.files().forget(job.file); err != nil {
		t.a.warn("io", "файл заведённого тикета не убран, после перезапуска уйдёт ещё раз", "path", job.file, "err", err)
	}
}

func (t *ioTicketer) saved() []ioTicketJob {
	saved := t.files().saved(func(f ioTicketFile) error {
		if len(f.Cases) == 0 {
			return errors.New("нет случаев")
		}
		return nil
	})
	out := make([]ioTicketJob, 0, len(saved))
	for i := range saved {
		f := &saved[i].job
		out = append(out, ioTicketJob{owner: f.Owner, class: f.Class, why: f.Why, cases: f.Cases, more: f.More, moreFrom: f.MoreFrom, moreTo: f.MoreTo, tk: f.Tk, lead: f.Lead, sendAuth: f.SendAuth, file: saved[i].path})
	}
	return out
}

// intake — приём из очереди: тикет в файле раньше, чем run освободится от tk предыдущего, — авария его не теряет.
func (t *ioTicketer) intake(ctx context.Context, ready chan<- ioTicketJob) {
	for {
		select {
		case <-ctx.Done():
			return
		case job := <-t.queue:
			t.save(&job)
			select {
			case ready <- job:
			case <-ctx.Done():
				return
			}
		}
	}
}

func (t *ioTicketer) failed(job ioTicketJob, err error) {
	t.a.warn("io", "тикет о фризе", "owner", job.owner, "class", job.class, "err", err)
	t.a.note("io", "ticket_failed", job.class, job.owner, job.count(), "cases")
}

// add — в очередь; полна — потеря явно, в журнал.
func (t *ioTicketer) add(job ioTicketJob) {
	if n := len(job.cases) - ioTicketCases; n > 0 {
		job.moreFrom, job.moreTo = job.cases[0].Start, job.cases[n-1].Start
		job.cases, job.more = job.cases[n:], n
	}
	job.cases = slices.Clone(job.cases) // срез действия общий с письмом
	for i := range job.cases {
		job.cases[i].Text = truncateJSON(job.cases[i].Text, ioCaseMax)
	}
	select {
	case t.queue <- job:
	default:
		t.a.warn("io", "очередь тикетов полна, случаи без тикета", "owner", job.owner, "class", job.class, "cases", job.count())
		t.a.note("io", "ticket_failed", job.class, job.owner, job.count(), "cases")
	}
}

func (t *ioTicketer) apply(ctx context.Context, job ioTicketJob) error {
	return t.a.classTicket(ctx, classTicket{watcher: "io", owner: job.owner, lead: job.lead, tk: job.tk, sendAuth: job.sendAuth, log: job.log,
		base: "io-freeze-" + job.class, title: ioTicketTitle(job), what: job.class, count: job.count(), unit: "cases",
		text: func(prev, redirect string) string { return ioTicketText(job, prev, redirect) }, note: ioTicketNote(job),
		fresh: func(closed time.Time, _ string) (int64, func(prev, redirect string) string, string) {
			after := job
			after.cases = nil
			var old []string
			switch {
			case job.cases[0].Start.Before(closed) || !job.moreTo.IsZero() && job.moreTo.Before(closed):
				after.more = 0 // ранние старше показанных — тоже до закрытия
			case job.moreFrom.IsZero() || job.moreFrom.Before(closed):
				after.moreUpTo = after.more > 0 // часть ранних могла быть до закрытия; файл старой версии — без границ
			}
			for _, c := range job.cases {
				if c.Start.Before(closed) {
					old = append(old, c.Start.Local().Format(time.DateTime))
				} else {
					after.cases = append(after.cases, c)
				}
			}
			return after.count(), func(prev, redirect string) string { return ioTicketText(after, prev, redirect) },
				strings.Join(old, ", ")
		}})
}

// count — случаев в тикете вместе с ранними, от которых осталось число.
func (job ioTicketJob) count() int64 { return int64(len(job.cases) + job.more) }

func ioTicketTitle(job ioTicketJob) string {
	return "Фризы диска от " + job.class + " (aguard io)"
}

func ioTicketText(job ioTicketJob, prev, redirect string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "aguard io: случаи фриза диска (PSI full io), главный виновник — %s", job.class)
	if job.owner == "" {
		b.WriteString(", хозяина не нашлось")
	} else {
		fmt.Fprintf(&b, " у %s", job.owner)
	}
	b.WriteString(". Несрочные: письма нет (тикет alert-async в aguard); новые случаи класса — заметками сюда.\n")
	if redirect != "" {
		fmt.Fprintf(&b, "Папка хозяина не найдена — тикет лиду: %s.\n", redirect)
	}
	if job.why == ioroute.WhyOffline {
		b.WriteString("Был и срочный случай, хозяин не был в сети: лиду ушло письмо.\n")
	}
	if prev != "" {
		fmt.Fprintf(&b, "Прежний тикет класса: %s (закрыт).\n", prev)
	}
	b.WriteString("\nСлучаи:\n")
	writeRouteCases(&b, job.cases)
	if job.more > 0 {
		upTo := ""
		if job.moreUpTo {
			upTo = "до "
		}
		fmt.Fprintf(&b, "- и ещё %s%d раньше\n", upTo, job.more)
	}
	fmt.Fprintf(&b, "\nПодробнее: aguard io report -since %s (виновники, процессы, cwd).\n", ioReportSince(job.cases[0].Start, time.Now()))
	b.WriteString("\n## Приёмка\n" + closeOnFixAcceptance + "\n")
	return b.String()
}

// closeOnFixAcceptance — приёмка тикета io: без недели наблюдения, повтор — новым тикетом.
const closeOnFixAcceptance = "Причина найдена и убрана (или принята с доводом в журнале); " + disk.RepeatOpensNew

func ioTicketNote(job ioTicketJob) string {
	var b strings.Builder
	b.WriteString("aguard io: ещё ")
	b.WriteString(strconv.FormatInt(job.count(), 10))
	b.WriteString(":")
	for _, c := range job.cases {
		b.WriteString(" ")
		b.WriteString(c.Text)
		b.WriteString(";")
	}
	return b.String()
}

func writeRouteCases(b *strings.Builder, cases []ioroute.Case) {
	for _, c := range cases {
		fmt.Fprintf(b, "- %s\n", c.Text)
	}
}

// ioRouteLetter — текст письма по действию маршрута; полная сводка главного случая — из кешированных сводок.
func ioRouteLetter(act ioroute.Action, full []iowatch.Case, alertMin time.Duration, owners []string) string {
	var b strings.Builder
	switch act.Why {
	case ioroute.WhyMachine:
		fmt.Fprintf(&b, "aguard io: общий вред машины — %d случаев от 2 с за окно серии у разных хозяев, ни у кого нет серии.\n", len(act.Cases))
	case ioroute.WhyCross:
		fmt.Fprintf(&b, "aguard io: класс %s фризит у разных хозяев (%s) — общая причина? Хозяевам ушли тикеты io-freeze-%s.\n",
			act.Class, strings.Join(owners, ", "), act.Class)
	case ioroute.WhyOffline:
		fmt.Fprintf(&b, "aguard io: вред сейчас, хозяин %s не в сети — тебе; %s.\n", act.Cases[0].Owner, ioTicketRecipient(act.Cases[0]))
	case ioroute.WhyVictim:
		fmt.Fprintf(&b, "aguard io: вред сейчас; главная cgroup %s в основном читала при подкачке не меньше половины чтения — может быть жертвой вытеснения, %s, письмо тебе.\n",
			act.Cases[0].Owner, ioTicketRecipient(act.Cases[0]))
	case ioroute.WhyNoOwner:
		if len(act.Cases) == 0 || act.Cases[0].TicketOwner == "" {
			b.WriteString("aguard io: вред сейчас, хозяина виновника нет.\n")
		} else {
			fmt.Fprintf(&b, "aguard io: вред сейчас, хозяина виновника нет; %s.\n", ioTicketRecipient(act.Cases[0]))
		}
	case ioroute.WhyAfter:
		fmt.Fprintf(&b, "aguard io: вред идёт и после паузы писем — %d случаев.\n", len(act.Cases))
	}
	if act.Why == ioroute.WhyMachine || act.Why == ioroute.WhyAfter {
		writeRouteCases(&b, act.Cases)
	}
	if len(act.Cases) > 0 && act.Cases[0].UserFreeze && act.Why != ioroute.WhyMachine && act.Why != ioroute.WhyAfter {
		writeRouteCases(&b, act.Cases)
	}
	if len(full) > 0 {
		text, _ := ioAlertText(full, alertMin)
		b.WriteString(text)
	}
	return strings.TrimRight(b.String(), "\n")
}

func ioTicketRecipient(c ioroute.Case) string {
	if c.TicketOwner != "" && c.TicketOwner != c.Owner {
		return "тикет — владельцу инструмента " + c.TicketOwner
	}
	return "ему тикет"
}

// alertable — случай идёт в маршрут: от alert_min, не тихий и не под потолком.
func alertable(c *iowatch.Case, cfg iowatch.Config) bool {
	return c.UserFreeze == nil && c.Dur() >= cfg.AlertMin.D() && !c.Quiet && !c.Capped && !c.Waiting
}

// setRoute — пороги маршрута и поиск хозяев по конфигу цикла; состояние маршрута сохраняется.
func (s *ioService) setRoute(cfg iowatch.Config) {
	s.leadLetters.alert.Store(cfg.Mode == iowatch.ModeAlert)
	if s.route == nil {
		s.route = ioroute.New(cfg.Route())
	} else {
		s.route.SetConfig(cfg.Route())
	}
	s.owners = s.a.ioOwners(&cfg)
}

// seedRoute — маршрут по сохранённым случаям окна cross_window без действий: перезапуск (выкатка) не сбрасывает
// серии, паузы писем и сверку классов.
func (s *ioService) seedRoute(cfg iowatch.Config, now time.Time) {
	s.route = nil
	s.setRoute(cfg)
	stopped := s.stoppedAt(now)
	seedAt := now.Add(-ioLetterKeep)
	if stopped.After(seedAt) {
		seedAt = stopped
	}
	from := seedAt.Add(-max(cfg.CrossWindow.D(), cfg.AlertEvery.D(), cfg.SeriesWindow.D()))
	var seed []ioroute.Case
	for i := range s.cases {
		c := &s.cases[i]
		if c.End.Before(from) {
			continue
		}
		if c.UserFreeze != nil && c.UserFreeze.Routed && !c.UserFreeze.Unsent {
			// Persisted recipient is the decision that was actually routed. Old records without it
			// cannot safely be reinterpreted as a lead route after restart.
			var rc ioroute.Case
			if c.UserFreeze.RouteOwner == "" && c.UserFreeze.RouteTicketOwner == "" && !c.UserFreeze.RouteForceLead {
				overlaps, _ := s.freezeOverlaps(c)
				rc = userFreezeCase(c, "", overlaps, routedCulprit(overlaps, c.UserFreeze.RoutedWith))
			} else {
				rc = ioroute.Case{Start: c.Start, End: c.End, DurMS: c.DurMS, Owner: c.UserFreeze.RouteOwner,
					TicketOwner: c.UserFreeze.RouteTicketOwner, Class: "user-freeze", UserFreeze: true,
					ForceLead: c.UserFreeze.RouteForceLead, ForceUrgent: c.UserFreeze.ChosenEvictor != "", Text: "фриз пользователя " + c.Start.Format(time.RFC3339)}
			}
			rc.Offline = c.OwnerOffline
			seed = append(seed, rc)
		}
		if !c.AlertRouted || !s.dayAlertable(c, cfg) { // неотправленный уйдёт первым проходом маршрута
			continue
		}
		if s.machineCaseHasUserFreeze(c) {
			continue
		}
		rc, err := s.ownerFinder().routeCase(c)
		if err != nil {
			s.a.warn("io", "хозяин случая при засеве маршрута", "err", err)
		}
		rc.Offline = c.OwnerOffline
		seed = append(seed, rc)
	}
	slices.SortFunc(seed, func(x, y ioroute.Case) int { return x.End.Compare(y.End) })
	s.route.Seed(seed, stopped)
	if len(seed) > 0 {
		s.a.log.Info("aguard io: маршрут засеян", "cases", len(seed), "pending", s.route.Pending())
	}
}

// stoppedAt — последний замер прежнего демона по учёту покрытия; учёта нет — now.
func (s *ioService) stoppedAt(now time.Time) time.Time {
	spans := s.cover.Record(now).Spans
	for i := len(spans) - 1; i >= 0; i-- {
		if spans[i].Mode != iowatch.ModeOff {
			return spans[i].To
		}
	}
	return now
}

func (s *ioService) dayAlertable(c *iowatch.Case, cfg iowatch.Config) bool {
	return dayAlertable(c, cfg)
}

func dayAlertable(c *iowatch.Case, cfg iowatch.Config) bool {
	if c == nil || c.UserFreeze != nil || c.Quiet || c.Capped || c.Waiting || c.Dur() < cfg.DayAlertMin.D() {
		return false
	}
	hour := c.Start.In(time.Local).Hour()
	return hour >= cfg.DayStartHour && hour < cfg.DayEndHour
}

func (s *ioService) weeklyCounts(cfg iowatch.Config, now time.Time) (current, previous int) {
	currentFrom, previousFrom := now.Add(-7*24*time.Hour), now.Add(-14*24*time.Hour)
	for i := range s.cases {
		c := &s.cases[i]
		if !alertable(c, cfg) || s.machineCaseHasUserFreeze(c) || c.End.After(now) || c.End.Before(previousFrom) {
			continue
		}
		if !c.End.Before(currentFrom) {
			current++
		} else {
			previous++
		}
	}
	return current, previous
}

func (s *ioService) machineCaseHasUserFreeze(machine *iowatch.Case) bool {
	if machine == nil || machine.UserFreeze != nil {
		return false
	}
	for i := range s.cases {
		uf := &s.cases[i]
		if uf.UserFreeze != nil && freezeNearMachine(uf, machine) {
			return true
		}
	}
	return false
}

func freezeNearMachine(uf, machine *iowatch.Case) bool {
	return !uf.Start.After(machine.End.Add(userFreezeOverlapWindow)) && !uf.End.Before(machine.Start.Add(-userFreezeOverlapWindow))
}

// machineCaseFreezeRoute — что пересекающийся фриз пользователя значит для маршрута машинного случая: wait — фриз
// ещё не в маршруте и может забрать случай; covered — фриз ушёл вместе со случаем. Фриз без письма (давний) или
// ушедший до закрытия случая его не забирает: случай идёт своим маршрутом.
func (s *ioService) machineCaseFreezeRoute(machine *iowatch.Case) (wait, covered bool) {
	for i := range s.cases {
		uf := &s.cases[i]
		if uf.UserFreeze == nil || !freezeNearMachine(uf, machine) {
			continue
		}
		if !uf.UserFreeze.Routed {
			wait = true
		}
		if slices.ContainsFunc(uf.UserFreeze.RoutedWith, machine.Start.Equal) {
			covered = true
		}
	}
	return wait, covered
}

func weeklyGrowth(current, previous int, threshold float64) bool {
	return current > previous && float64(current) >= float64(previous)*(1+threshold)
}

// seedWeeklyGrowth records the current level at startup so old cases cannot trigger a new letter.
func (s *ioService) seedWeeklyGrowth(cfg iowatch.Config, now time.Time) {
	if current, previous := s.weeklyCounts(cfg, now); weeklyGrowth(current, previous, cfg.WeeklyGrowth) {
		s.growthAlertActive = true
	} else {
		s.growthAlertActive = false
	}
	s.persistGrowthEpisode()
}

func (s *ioService) checkWeeklyGrowth(c *iowatch.Case, cfg iowatch.Config, now time.Time) {
	if c != nil && !alertable(c, cfg) {
		return
	}
	current, previous := s.weeklyCounts(cfg, now)
	growing := weeklyGrowth(current, previous, cfg.WeeklyGrowth)
	if !growing {
		if s.growthAlertActive {
			s.growthAlertActive = false
			s.persistGrowthEpisode()
		}
		return
	}
	if s.growthAlertActive {
		return
	}
	s.growthAlertActive = true
	s.persistGrowthEpisode()
	msg := fmt.Sprintf("aguard io: резкий рост машинных фризов от %s: %d случаев за 7 дней против %d за предыдущие 7 дней (порог роста %.0f%%).", ioSeconds(cfg.AlertMin.D().Milliseconds()), current, previous, cfg.WeeklyGrowth*100)
	s.sendLeadLetter(cfg, ioroute.WhyMachine, msg, 0, now)
}

func (s *ioService) persistGrowthEpisode() {
	state := "inactive\n"
	if s.growthAlertActive {
		state = "active\n"
	}
	if err := os.WriteFile(s.growthPath, []byte(state), 0o600); err != nil {
		s.a.warn("io", "сохранить состояние недельного роста", "err", err)
	}
}

// routeOne — закрытый случай в маршрут; c — запись в кеше службы: хозяин не в сети сохраняется с ней для засева.
func (s *ioService) routeOne(c *iowatch.Case) {
	rc, err := s.ownerFinder().routeCase(c)
	if err != nil {
		s.a.warn("io", "сбой поиска хозяина случая, маршрут — по найденному", "owner", rc.Owner, "ticket_owner", rc.TicketOwner, "err", err)
	}
	alive := s.aliveFunc()
	c.OwnerOffline = rc.Owner != "" && !alive(rc.Owner)
	s.act(s.route.Route(rc, alive))
}

func (s *ioService) ownerFinder() *ioOwnerFinder {
	if s.owners != nil {
		return s.owners
	}
	return &ioOwnerFinder{}
}

// routeUserFreeze uses the existing urgent route and credits only a closed machine case in Overlaps.
func (s *ioService) routeUserFreeze(c *iowatch.Case) {
	s.routeUserFreezePending(c, "")
}

// freezeOverlap — машинный случай рядом с фризом пользователя и его маршрут.
type freezeOverlap struct {
	machine *iowatch.Case
	route   ioroute.Case
}

// freezeOverlaps — машинные случаи фриза c; best — самый долгий, виновник (-1 — случаев нет).
func (s *ioService) freezeOverlaps(c *iowatch.Case) (overlaps []freezeOverlap, best int) {
	best = -1
	for i := range s.cases {
		machine := &s.cases[i]
		if machine.UserFreeze != nil || !slices.Contains(c.UserFreeze.Overlaps, machine.Start) {
			continue
		}
		o := freezeOverlap{machine: machine}
		if s.owners != nil {
			attributed, err := s.owners.routeCase(machine)
			if err != nil && s.a != nil {
				s.a.warn("io", "хозяин машинного случая фриза пользователя", "err", err)
			}
			o.route = attributed
		}
		overlaps = append(overlaps, o)
		if best < 0 || machine.DurMS > overlaps[best].machine.DurMS {
			best = len(overlaps) - 1
		}
	}
	return overlaps, best
}

func (s *ioService) routeUserFreezePending(c *iowatch.Case, pendingText string) {
	if c == nil || c.UserFreeze == nil || s.route == nil {
		return
	}
	overlaps, best := s.freezeOverlaps(c)
	var evictorRoute *ioroute.Case
	evictorReason := ""
	if c.UserFreeze.Evidence != nil && swapInPages(c.UserFreeze.Evidence.CgroupSwapIn) >= 256 {
		if len(c.UserFreeze.Evictors) == 0 {
			if c.UserFreeze.EvictorLoadError != "" {
				evictorReason = "сводка вытеснений недоступна: " + c.UserFreeze.EvictorLoadError
			} else {
				evictorReason = "вытесняющий не виден: кандидатов с временем до конца фриза в сохранённом агрегате нет"
			}
		} else if candidate, ok := linkedFreezeEvictor(c.UserFreeze.Evictors, c.UserFreeze.Evidence.CgroupSwapInPaths); !ok {
			evictorReason = "связь вытесняющего с жертвами swap-in фриза установить нельзя"
		} else if !candidate.Session {
			evictorReason = "кандидат, связанный с жертвами, не является сессией агента: " + candidate.Cgroup
		} else {
			synthetic := &iowatch.Case{Start: c.Start, End: c.End, DurMS: c.DurMS,
				Culprits: &iowatch.Culprit{Main: candidate.Cgroup, MainProc: candidate.Process}}
			route, err := s.ownerFinder().routeCase(synthetic)
			if err != nil {
				evictorReason = "ошибка поиска хозяина вытесняющего: " + err.Error()
				if s.a != nil {
					s.a.warn("io", "хозяин вытесняющего фриза пользователя", "err", err)
				}
			} else if route.Owner != "" || route.TicketOwner != "" {
				route.Class, route.UserFreeze, route.ForceUrgent = "user-freeze", true, true
				route.Text = "фриз пользователя " + c.Start.Format(time.RFC3339) + pendingText + "; вытесняющий: " + candidate.Process + " в " + candidate.Cgroup
				evictorRoute = &route
				c.UserFreeze.ChosenEvictor = candidate.Cgroup
			} else {
				evictorReason = "связанный вытесняющий не имеет владельца агента: " + candidate.Process + " в " + candidate.Cgroup
			}
		}
	}
	c.UserFreeze.EvictorReason = evictorReason
	rc := userFreezeCase(c, pendingText, overlaps, best)
	if evictorRoute != nil {
		rc = *evictorRoute
	} else if evictorReason != "" {
		rc.Owner, rc.TicketOwner, rc.ForceLead = "", "", true
		rc.Text += "; " + evictorReason
	}
	// Coverage is computed only after the final recipient is known.
	c.UserFreeze.RoutedWith = nil
	to := rc.TicketTo()
	for i := range overlaps {
		who := overlaps[i].route.TicketTo()
		if who == "" || who == to || (evictorRoute == nil && i == best) {
			c.UserFreeze.RoutedWith = append(c.UserFreeze.RoutedWith, overlaps[i].machine.Start)
		}
	}
	c.UserFreeze.RouteOwner, c.UserFreeze.RouteTicketOwner, c.UserFreeze.RouteForceLead = rc.Owner, rc.TicketOwner, rc.ForceLead
	alive := func(string) bool { return true }
	if s.a != nil {
		alive = s.aliveFunc()
	}
	c.OwnerOffline = rc.Owner != "" && !alive(rc.Owner)
	s.act(s.route.Route(rc, alive))
}

func swapInPages(rows []iowatch.Ranked) int64 {
	var n int64
	for _, r := range rows {
		n += r.Value
	}
	return n
}

func linkedFreezeEvictor(rows []iowatch.UserFreezeEvictor, victims []iowatch.Ranked) (iowatch.UserFreezeEvictor, bool) {
	var best iowatch.UserFreezeEvictor
	var bestMatched int64
	for _, row := range rows {
		isVictim := false
		for _, victim := range victims {
			if row.Cgroup == victim.Name {
				isVictim = true
				break
			}
		}
		if isVictim {
			continue
		}
		var matched int64
		for _, v := range row.Victims {
			for _, freezeVictim := range victims {
				if v.Cgroup == freezeVictim.Name {
					if freezeVictim.Value > 0 {
						matched += v.Matched
					}
				}
			}
		}
		if matched > bestMatched {
			best, bestMatched = row, matched
		}
	}
	return best, bestMatched > 0
}

// routedCulprit — виновник из случаев, забранных письмом при маршруте (RoutedWith): самый долгий из них, как при
// маршруте; позже закрывшийся случай, которого в письме не было, виновником не становится. -1 — таких нет.
func routedCulprit(overlaps []freezeOverlap, routedWith []time.Time) int {
	best := -1
	for i := range overlaps {
		if slices.ContainsFunc(routedWith, overlaps[i].machine.Start.Equal) && (best < 0 || overlaps[i].machine.DurMS > overlaps[best].machine.DurMS) {
			best = i
		}
	}
	return best
}

// userFreezeCase — фриз пользователя для маршрута: хозяин — у виновника, без него — лид.
func userFreezeCase(c *iowatch.Case, pendingText string, overlaps []freezeOverlap, best int) ioroute.Case {
	rc := ioroute.Case{Start: c.Start, End: c.End, DurMS: c.DurMS, Class: "user-freeze", Text: "фриз пользователя " + c.Start.Format(time.RFC3339) + pendingText, Generic: true, UserFreeze: true}
	if best >= 0 {
		bestRoute := overlaps[best].route
		rc.Owner, rc.TicketOwner, rc.Class = bestRoute.Owner, bestRoute.TicketOwner, "user-freeze"
		rc.Victim = bestRoute.Victim
		rc.Text += "; виновник: " + ioCaseLine(overlaps[best].machine)
		// NoTicket transfers this user-freeze alert to the lead below; the forced lead route emits no project ticket.
		if bestRoute.NoTicket || rc.Owner == "" && rc.TicketOwner == "" {
			rc.Owner, rc.TicketOwner, rc.ForceLead = "", "", true
		}
	} else {
		rc.ForceLead = true
	}
	return rc
}

// aliveFunc — жива ли сессия по реестру сейчас; реестр не читается — в сети (письмо покажет).
func (s *ioService) aliveFunc() func(string) bool {
	live, regErr := s.a.reg.Alive()
	if regErr != nil {
		s.a.warn("io", "реестр сессий: хозяин считается в сети, письмо покажет", "err", regErr)
	}
	return func(name string) bool {
		_, ok := live[name]
		return ok || regErr != nil
	}
}

// act — действия маршрута: тикеты — в очередь, письма — своей горутиной каждое.
func (s *ioService) act(acts []ioroute.Action) {
	cfg := s.cfg
	for _, act := range acts {
		if act.Kind == ioroute.Summary {
			continue // только в сводку
		}
		if act.Kind == ioroute.Ticket {
			s.tickets.add(ioTicketJob{owner: act.Owner, class: act.Class, why: act.Why, cases: act.Cases,
				tk: cfg.Tk, lead: cfg.Lead, sendAuth: cfg.SendAuth, log: cfg.Mode == iowatch.ModeLog})
			continue
		}
		var owners []string
		if act.Why == ioroute.WhyCross {
			owners = s.route.Owners(act.Class)
		}
		msg := ioRouteLetter(act, s.fullCases(act.Cases), cfg.AlertMin.D(), owners)
		var dur int64
		var at time.Time
		for _, c := range act.Cases {
			dur = max(dur, c.DurMS)
			if c.End.After(at) {
				at = c.End
			}
		}
		kind := ioGuideKind(act.Why)
		s.a.warnOtherGuideInput(kind, string(act.Why))
		if act.To == cfg.Lead {
			if cut := truncateJSON(msg, ioLetterMax); cut != msg {
				msg = cut + "\nписьмо сокращено, всё — aguard io report"
			}
			s.sendLeadLetter(cfg, act.Why, msg, dur, at)
			continue
		}
		s.letters.Go(func() {
			defer s.a.recoverIOLetter()
			if s.a.ioSend(cfg, act.To, kind, string(act.Why), msg, dur) {
				return
			}
			// Письмо хозяину не ушло (сессия кончилась после проверки, тишина) — случаи в его тикет: иначе не дойдут никуда.
			for _, t := range ioroute.Tickets(act.Cases) {
				if t.Kind == ioroute.Ticket {
					s.tickets.add(ioTicketJob{owner: t.Owner, class: t.Class, why: act.Why, cases: t.Cases,
						tk: cfg.Tk, lead: cfg.Lead, sendAuth: cfg.SendAuth, log: cfg.Mode == iowatch.ModeLog})
				}
			}
		})
	}
}

func (s *ioService) sendLeadLetter(cfg iowatch.Config, why ioroute.Why, msg string, dur int64, at time.Time) {
	if cfg.Mode == iowatch.ModeLog {
		s.letters.Go(func() {
			defer s.a.recoverIOLetter()
			s.a.ioLogLetter(cfg.Lead, string(why), msg, dur)
		})
		return
	}
	s.leadLetters.start(s.ctx, &s.letters, ioLetterJob{To: cfg.Lead, Why: why, Message: msg, At: at.Round(0), DurMS: dur, SendAuth: cfg.SendAuth}, "")
}

// fullCases — машинные сводки случаев действия из кеша службы (по началу), каждая один раз. У фриза пользователя своей
// машинной сводки нет: в письмо идут сводки машинных случаев, забранных им при маршруте (RoutedWith; самый долгий из
// них — виновник), а без них — ничего.
func (s *ioService) fullCases(cases []ioroute.Case) []iowatch.Case {
	out := make([]iowatch.Case, 0, len(cases))
	for i := range cases {
		if !cases[i].UserFreeze {
			s.appendMachineCase(&out, cases[i].Start)
			continue
		}
		for j := len(s.cases) - 1; j >= 0; j-- {
			// запоздавшая запись журнала сдвигает начало фриза только раньше, конец — только позже
			if uf := s.cases[j].UserFreeze; uf != nil && !cases[i].Start.Before(s.cases[j].Start) && !cases[i].Start.After(s.cases[j].End) {
				for _, start := range uf.RoutedWith {
					s.appendMachineCase(&out, start)
				}
				break
			}
		}
	}
	return out
}

// appendMachineCase дописывает машинный случай с началом start из кеша, если его ещё нет в out: виновник фриза
// пользователя бывает и среди случаев действия.
func (s *ioService) appendMachineCase(out *[]iowatch.Case, start time.Time) {
	for i := range *out {
		if (*out)[i].Start.Equal(start) {
			return
		}
	}
	for j := len(s.cases) - 1; j >= 0; j-- {
		if s.cases[j].UserFreeze == nil && s.cases[j].Start.Equal(start) {
			*out = append(*out, s.cases[j])
			return
		}
	}
}

func (a *app) ioLogLetter(to, why, msg string, dur int64) {
	a.log.Info("aguard io: написал бы", "to", to, "why", why, "message", msg)
	a.note("io", "написал бы", why, to, dur, "ms")
}

// ioSend — письмо о фризе сессии to; mode = log — строка журнала «написал бы». Сбой и тишина — в журнал и учёт,
// false: письмо не дошло.
func (a *app) ioSend(cfg iowatch.Config, to string, guideKind guide.Kind, why, msg string, dur int64) bool {
	if cfg.Mode == iowatch.ModeLog {
		a.ioLogLetter(to, why, msg, dur)
		return true
	}
	alive, err := a.reg.Alive()
	if err == nil {
		err = a.sendAlive(alive, to, cfg.SendAuth, guideKind, msg)
	}
	if err != nil {
		if a.quietFailure("io", err) {
			return false
		}
		a.warn("io", "письмо о фризе не ушло", "to", to, "err", err)
		a.note("io", "alert_failed", why, to, dur, "ms")
		return false
	}
	a.note("io", "alert_sent", why, to, dur, "ms")
	return true
}

// ioRouteReplay — маршрут по сохранённым случаям с since: сколько писем кому и почему, тикетов и заметок; рядом —
// сколько писем дала прежняя рассылка (лиду и копия виновнику, пачкой не чаще 15 мин). Хозяева считаются в сети,
// тикет класса — открытым всю глубину (вторая и дальше пачки — заметки). verbose — каждое письмо строкой.
func (a *app) ioRouteReplay(path string, live bool, since time.Time, verbose bool) error {
	cfg, err := a.ioConfig()
	if err != nil {
		return err
	}
	got, err := a.ioLoadCases(&cfg, path, live, false, since)
	if err != nil {
		return err
	}
	all := got.cases
	owners := a.ioOwners(&cfg)
	var cases []ioroute.Case
	var ownerErr error
	for i := range all {
		c := &all[i]
		if c.End.Before(since) || !dayAlertable(c, cfg) {
			continue
		}
		rc, err := owners.routeCase(c)
		if err != nil && ownerErr == nil {
			ownerErr = err
		}
		cases = append(cases, rc)
	}
	slices.SortFunc(cases, func(x, y ioroute.Case) int { return x.End.Compare(y.End) })
	r := ioroute.New(cfg.Route())
	letters := map[string]int{}
	whys := map[ioroute.Why]int{}
	tickets := map[[2]string]int{}
	notes, summary := 0, 0
	var lines []string
	apply := func(acts []ioroute.Action, at time.Time) {
		for _, act := range acts {
			if act.Kind == ioroute.Summary {
				summary += len(act.Cases)
				continue
			}
			if act.Kind == ioroute.Ticket {
				k := [2]string{act.Owner, act.Class}
				if tickets[k] > 0 {
					notes++
				}
				tickets[k]++
				continue
			}
			letters[act.To]++
			whys[act.Why]++
			lines = append(lines, fmt.Sprintf("  %s → %s (%s): %s", at.Format("02.01 15:04"), act.To, act.Why, act.Cases[len(act.Cases)-1].Text))
		}
	}
	all1 := func(string) bool { return true }
	for _, c := range cases {
		apply(r.Tick(c.End), c.End)
		apply(r.Route(c, all1), c.End)
	}
	end := time.Now()
	apply(r.Tick(end.Add(cfg.AlertEvery.D()+cfg.SeriesWindow.D())), end)
	oldLead := ioroute.BatchLetters(cases, 15*time.Minute)
	total := 0
	for _, n := range letters {
		total += n
	}
	fmt.Fprintf(a.out, "aguard io route: дневных машинных случаев от %s с %s — %d\n", ioSeconds(cfg.DayAlertMin.D().Milliseconds()), since.Format("02.01 15:04"), len(cases))
	fmt.Fprintf(a.out, "было (лиду и копия виновнику, пачкой не чаще 15 мин): писем лиду %d\n", oldLead)
	fmt.Fprintf(a.out, "стало: писем %d, из них лиду %d; тикетов %d, заметок в них %d; без хозяина только в сводку — случаев %d\n",
		total, letters[cfg.Lead], len(tickets), notes, summary)
	fmt.Fprintf(a.out, "пороги: срочно от %s или %d-й случай хозяина за %s; письмо адресату не чаще %s; общий вред — %d случаев от %d хозяев\n",
		ioSeconds(cfg.UrgentMin.D().Milliseconds()), cfg.SeriesN, cfg.SeriesWindow.D(), cfg.AlertEvery.D(), cfg.MachineN, cfg.MachineOwners)
	fmt.Fprintln(a.out, "письма по адресатам:")
	for _, to := range slices.Sorted(maps.Keys(letters)) {
		fmt.Fprintf(a.out, "  %s: %d\n", to, letters[to])
	}
	fmt.Fprintln(a.out, "письма по причинам:")
	for _, why := range slices.Sorted(maps.Keys(whys)) {
		fmt.Fprintf(a.out, "  %s: %d\n", why, whys[why])
	}
	fmt.Fprintln(a.out, "тикеты (хозяин, класс: случаев):")
	keys := slices.SortedFunc(maps.Keys(tickets), func(x, y [2]string) int { return strings.Compare(x[0]+"/"+x[1], y[0]+"/"+y[1]) })
	for _, k := range keys {
		fmt.Fprintf(a.out, "  %s, io-freeze-%s: %d\n", k[0], k[1], tickets[k])
	}
	if verbose {
		fmt.Fprintln(a.out, "письма:")
		for _, l := range lines {
			fmt.Fprintln(a.out, l)
		}
	}
	if ownerErr != nil {
		return fmt.Errorf("хозяева не всех случаев найдены (такие — без хозяина): %w", ownerErr)
	}
	return nil
}
