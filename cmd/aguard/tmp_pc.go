package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/aiseeq/akit/v2/atomicfile"

	"github.com/aiseeq/aguard/internal/config"
	"github.com/aiseeq/aguard/internal/cpuwatch"
	"github.com/aiseeq/aguard/internal/policy"
	"github.com/aiseeq/aguard/internal/record"
	"github.com/aiseeq/aguard/internal/tmpexport"
)

// tmpPCWatcher — /tmp и /var/tmp на PC: пороги, ступени и письма те же, что у «tmp», но состояние и строка отчёта свои,
// и отказ PC не задевает проход ноутбука.
const tmpPCWatcher = "tmp-pc"

// tmpPCTimeout — ответ PC вместе с поиском держателей и чисткой кешей: она ждёт спокойного диска до 30 с.
const tmpPCTimeout = 2 * time.Minute

// tmpPCState — ступени записей PC и последняя неполадка: о ней пишется раз при появлении и раз при уходе.
type tmpPCState struct {
	policy.UserState
	Problem     string    `json:"problem,omitempty"`
	DiskTold    int       `json:"disk_told,omitempty"`  // о какой ступени места на диске агентов уже написано
	DiskTried   int       `json:"disk_tried,omitempty"` // письмо этой ступени не дошло: до DiskRetry её не повторять
	DiskRetry   time.Time `json:"disk_retry,omitzero"`
	DiskNoSizes bool      `json:"disk_no_sizes,omitempty"` // на вопрос с размерами папок PC не ответил: следующий — без них
}

func (a *app) tmpPCStatePath() string    { return filepath.Join(a.dir("tmp"), "pc-state.json") }
func (a *app) varTmpPCStatePath() string { return filepath.Join(a.dir("tmp"), "pc-var-tmp-state.json") }

func (a *app) loadTmpPCState() (*tmpPCState, error) {
	st := &tmpPCState{}
	b, err := os.ReadFile(a.tmpPCStatePath())
	if errors.Is(err, os.ErrNotExist) {
		return st, nil
	}
	if err != nil {
		return nil, fmt.Errorf("состояние tmp-pc: %w", err)
	}
	if err := json.Unmarshal(b, st); err != nil {
		a.warn(tmpPCWatcher, "состояние сброшено", "err", err)
		return &tmpPCState{}, nil
	}
	return st, nil
}

func (a *app) saveTmpPCState(st *tmpPCState) error {
	b, err := json.MarshalIndent(st, "", " ")
	if err != nil {
		return fmt.Errorf("состояние tmp-pc: %w", err)
	}
	return atomicfile.Write(a.tmpPCStatePath(), b, 0o600)
}

func (a *app) askTmpPC(ctx context.Context, host string, req *tmpexport.Request) (*tmpexport.Reply, error) {
	if a.tmpPCAsk != nil {
		return a.tmpPCAsk(ctx, host, req)
	}
	in, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("запрос к %s: %w", host, err)
	}
	out, err := a.hostSSH(ctx, &cpuHost{ssh: host}, tmpPCTimeout, []string{"aguard", "tmp", "export"}, in)
	if err != nil {
		return nil, err
	}
	reply := &tmpexport.Reply{}
	if err := json.Unmarshal(out, reply); err != nil {
		return nil, fmt.Errorf("ответ %s: %w", host, err)
	}
	return reply, nil
}

func tmpPCRequest(cfg *policy.Config, diskReq *tmpexport.DiskRequest, clean, varTmp bool) *tmpexport.Request {
	return &tmpexport.Request{
		Ignore: cfg.Ignore, Fighters: cfg.Fighters, MinEntry: int64(cfg.Policy.MinEntry),
		CachePaths: cfg.Cache.Paths, CacheMax: int64(cfg.Cache.Max), CleanOlder: cfg.Cache.CleanOlder.D(), Clean: clean,
		VarTmp: varTmp, VarTmpAge: cfg.VarTmpAge.D(), StaleAfter: 3 * cfg.Interval.D(),
		Disk: diskReq,
	}
}

// tmpPCRound — один проход по PC. Нет ответа или снимок старый — ступени остаются как были, писем нет: по старому снимку
// сторож назвал бы уже убранное.
func (a *app) tmpPCRound(ctx context.Context, all *config.Config, dry bool) error {
	cfg := &all.Tmp
	if cfg.PC == "" {
		return nil
	}
	now := a.currentTime()
	st, err := a.loadTmpPCState()
	if err != nil {
		return err
	}
	if st.Mode != cfg.Mode {
		st.UserState = policy.UserState{Mode: cfg.Mode}
		st.DiskTold, st.DiskTried, st.DiskRetry = pcDiskFine, pcDiskFine, time.Time{}
	}
	varDue := false
	if cfg.VarTmp {
		if err := a.varTmpPC.loadVarTmp(a.varTmpPCStatePath()); err != nil {
			a.warn(tmpPCWatcher, "состояние обхода /var/tmp не прочитано", "err", err)
		} else {
			varDue = varTmpScanDue(cfg, a.varTmpPC.varTmpLastScan, now)
		}
	}
	clean := !dry && cfg.Mode == policy.ModeAlert && cfg.Cache.Clean
	req := tmpPCRequest(cfg, pcDiskRequest(&cfg.PCDisk, st, now), clean, varDue)
	reply, err := a.askTmpPC(ctx, cfg.PC, req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err() // остановка демона, а не отказ PC
		}
		if !dry && req.Disk != nil && req.Disk.SizesBelow > 0 {
			st.DiskNoSizes = true
			if err := a.saveTmpPCState(st); err != nil { // прежняя неполадка состояние не пишет
				return err
			}
		}
		return a.tmpPCProblem(st, cfg.PC+" не ответил", err.Error(), dry)
	}
	unusable := tmpPCUnusable(cfg, reply)
	problems := tmpPCProblems(cfg, reply, unusable)
	if err := a.tmpPCProblem(st, strings.Join(problems, "; "), "", dry); err != nil {
		return err
	}
	if err := a.tmpPCDisk(all, reply.Disk, st, now, dry); err != nil {
		return err
	}
	a.tmpPCCaches(cfg, reply.Cleaned, clean)
	if unusable != "" {
		return nil
	}
	return a.tmpPCPlan(all, reply, st, now, varDue, dry)
}

// tmpPCProblems — неполадки слежения из ответа PC и его снимка; unusable — ответ tmpPCUnusable.
func tmpPCProblems(cfg *policy.Config, reply *tmpexport.Reply, unusable string) []string {
	problems := slices.Clone(reply.Problems)
	if unusable != "" {
		problems = append(problems, unusable)
	}
	if skipped := reply.Snapshot.NoBorn; len(skipped) > 0 {
		problems = append(problems, "возраст неизвестен: "+strings.Join(skipped, ", "))
	}
	if reply.VarTmp != nil && reply.VarTmp.Err != "" {
		problems = append(problems, "/var/tmp: "+reply.VarTmp.Err)
	}
	if p := pcDiskProblem(&cfg.PCDisk, reply.Disk); p != "" {
		problems = append(problems, p)
	}
	return problems
}

// tmpPCUnusable — почему по снимку нельзя ни писать, ни двигать ступени: в неполном нет части записей, и их ступени
// забылись бы, а в старом и в снимке корня без метки остаются уже убранные. Пусто — снимок годен. Проверяет сам
// ноутбук: ответ без жалоб PC (в том числе пустой) ещё не значит, что слежение исправно.
func tmpPCUnusable(cfg *policy.Config, reply *tmpexport.Reply) string {
	s := &reply.Snapshot
	switch {
	case reply.At.IsZero() || s.Updated.IsZero():
		return "в ответе нет снимка"
	case reply.At.Sub(s.Updated) > 3*cfg.Interval.D():
		return "снимок старый"
	case len(s.UnmarkedRoots) > 0:
		return "без слежения: " + strings.Join(s.UnmarkedRoots, ", ")
	case s.LastFull.IsZero():
		return "полного замера ещё не было"
	}
	return ""
}

// tmpPCProblem пишет неполадку в журнал и учёт раз при появлении и раз при уходе. what сравнивается с прошлым без цифр
// (возраст снимка и pid меняются каждый проход), detail не сравнивается: в тексте ошибки ssh меняются мелочи.
func (a *app) tmpPCProblem(st *tmpPCState, what, detail string, dry bool) error {
	if withoutDigits(what) == withoutDigits(st.Problem) {
		return nil
	}
	if what == "" {
		a.log.Info("aguard tmp-pc: слежение за PC восстановилось", "was", st.Problem)
		if !dry {
			a.note(tmpPCWatcher, "recovered", st.Problem, "", 0, "")
		}
	} else {
		a.warn(tmpPCWatcher, "слежение за временными папками PC неполно: "+what, "err", detail)
	}
	st.Problem = what
	if dry {
		return nil
	}
	return a.saveTmpPCState(st)
}

func withoutDigits(s string) string {
	return strings.Map(func(r rune) rune {
		if r >= '0' && r <= '9' {
			return -1
		}
		return r
	}, s)
}

func (a *app) tmpPCCaches(cfg *policy.Config, cleaned []tmpexport.Cleaned, clean bool) {
	for i := range cleaned {
		c := &cleaned[i]
		if !clean {
			a.log.Info("aguard tmp-pc: кеш больше предела — почистил бы", "path", c.Path, "size", policy.HumanBytes(c.Size), "older", cfg.Cache.CleanOlder.D())
			continue
		}
		a.log.Info("aguard tmp-pc: кеш почищен", "path", c.Path, "files", c.Files, "bytes", policy.HumanBytes(c.Bytes))
		a.note(tmpPCWatcher, "cleaned", c.Path, "", c.Bytes, "bytes")
		if c.Failed > 0 {
			a.warn(tmpPCWatcher, "часть кеша не почищена", "path", c.Path, "failed", c.Failed, "first", c.First)
		}
	}
}

func (a *app) tmpPCPlan(all *config.Config, reply *tmpexport.Reply, st *tmpPCState, now time.Time, varDue, dry bool) error {
	cfg := &all.Tmp
	local, err := a.live()
	if err != nil {
		return err
	}
	live := pcLive{local}
	resolver := a.cpuResolver(&all.Cpu)
	items := cfg.Items(reply.Snapshot.Entries, a.uid)
	owners := &tmpPCOwners{live: local, resolver: resolver, projects: a.projects, cwds: map[string]string{}}
	for i := range items {
		it := &items[i]
		it.Host = cfg.PC
		if it.Class == policy.ClassCache || it.Entry.Bytes < int64(cfg.Policy.MinEntry) {
			continue
		}
		owners.resolve(it)
		if h, ok := reply.Holders[it.Entry.Path]; ok {
			it.Busy, it.BusyCommand, it.BusyPid = true, h.Command, h.Pid
		}
		if why, ok := reply.Unverified[it.Entry.Path]; ok {
			it.OwnerUnverified = errors.New(why)
		}
	}
	if err := errors.Join(append(owners.errs, resolver.Err())...); err != nil {
		a.warn(tmpPCWatcher, "часть хозяев не определена", "err", err)
	}
	factor := cfg.Factor(reply.Pressure)
	groups := cfg.Over(now, items, factor)
	prev := copyAlerts(st.Alerts)
	sums, deferred := planTmp(cfg, now, groups, live, &st.UserState, factor, items)
	varGroups, varScanned := a.varTmpPCGroups(cfg, reply.VarTmp, now, varDue)
	shown := append(append([]policy.Group(nil), groups...), varGroups...)
	a.log.Info(fmt.Sprintf("aguard tmp-pc %s: %s, сводок %d (записей %d), отложено записей %d",
		cfg.Mode, policy.OverText(items, shown, factor), len(sums), policy.Count(sums), policy.Count(deferred)))
	if dry {
		a.printDry(cfg, shown, sums, deferred, now)
		return nil
	}
	texts := a.deliverTmp(tmpPCWatcher, cfg, sums, &st.UserState, prev, now)
	undelivered := false
	if len(varGroups) > 0 {
		target, ok := live.ByName(cfg.Lead)
		if ok {
			sum := varTmpSummary(target, varGroups, now, factor)
			texts = fmt.Appendf(texts, "=== %s %s, записей %d\n%s\n\n", now.Format(time.RFC3339), target.Key(), len(sum.Lines), cfg.Message(sum, now, false))
			undelivered = a.sendVarTmp(tmpPCWatcher, &a.varTmpPC, cfg, sum, now, a.tmpSend)
		} else {
			undelivered = true
			a.log.Warn("aguard tmp-pc: живая сессия лида для /var/tmp не найдена", "lead", cfg.Lead)
		}
	}
	if err := a.varTmpPC.finishVarTmp(a.varTmpPCStatePath(), now, varScanned, undelivered, false); err != nil {
		a.warn(tmpPCWatcher, "состояние обхода /var/tmp не сохранено", "err", err)
	}
	if len(texts) > 0 {
		if err := os.WriteFile(filepath.Join(a.dir("tmp"), "pc-last-summaries.txt"), texts, 0o600); err != nil {
			a.warn(tmpPCWatcher, "последние сводки", "err", err)
		}
	}
	return a.saveTmpPCState(st)
}

// varTmpPCGroups — ещё не названные старые записи /var/tmp на PC; scanned — обход состоялся.
func (a *app) varTmpPCGroups(cfg *policy.Config, v *tmpexport.VarTmp, now time.Time, due bool) (fresh []policy.Group, scanned bool) {
	if !due || v == nil || v.Err != "" {
		return nil, false
	}
	present := make([]string, 0, len(v.Present))
	current := make(map[string]varTmpKey, len(v.Present))
	for _, k := range v.Present {
		present = append(present, k.Path)
		current[k.Path] = k
	}
	entries := make([]record.Entry, 0, len(v.Entries))
	facts := make(map[string]*tmpexport.VarEntry, len(v.Entries))
	for i := range v.Entries {
		entries = append(entries, v.Entries[i].Entry)
		facts[v.Entries[i].Entry.Path] = &v.Entries[i]
	}
	var groups []policy.Group
	items := cfg.Items(entries, a.uid)
	for i := range items {
		it := &items[i]
		f := facts[it.Entry.Path]
		it.Host, it.DiskBacked, it.DiskLastModified, it.UnknownHolders = cfg.PC, true, f.LastModified, f.UnknownHolders
		groups = append(groups, policy.Group{Key: it.OwnerKey, Class: it.Class, Items: []policy.Item{*it}, Bytes: it.Entry.Bytes, GBMin: it.GBMin(now)})
	}
	fresh, seeded := a.varTmpPC.takeVarTmp(now, present, current, v.Eligible, groups)
	if seeded {
		a.log.Info(fmt.Sprintf("aguard tmp-pc: засев /var/tmp: %d записей", len(v.Eligible)))
	}
	return fresh, true
}

// pcLive — живые сессии ноутбука для записей PC: адресаты те же, а PID чужой машины с /proc ноутбука не сверяются.
// Кто на PC ещё жив, говорит сам PC (Reply.Holders).
type pcLive struct{ policy.Live }

func (pcLive) ByPid(int, string) (policy.Target, bool) { return policy.Target{}, false }
func (pcLive) ProcAlive(int, string) bool              { return false }

// tmpPCOwners находит, чья сессия или чьё задание на ноутбуке оставило запись на PC.
type tmpPCOwners struct {
	live     *liveSessions
	resolver *cpuwatch.Resolver
	projects string            // ~/.claude/projects: папка завершённой сессии — из её транскрипта
	cwds     map[string]string // номер сессии → папка, на проход
	errs     []error
}

func (o *tmpPCOwners) fail(err error) {
	if err != nil {
		o.errs = append(o.errs, err)
	}
}

// resolve ставит записи хозяина — от точного признака к общему: задание worker, область задачи на PC, сессия и
// проект папки. Соединение ssh хозяина не доказывает: оно одно на все сессии ноутбука. Ни один признак не сработал —
// хозяина нет, и запись идёт лиду: чужому мастеру её не приписываем.
func (o *tmpPCOwners) resolve(it *policy.Item) {
	owner := it.Entry.Owner
	if owner == nil {
		return
	}
	facts := owner.Remote
	if facts == nil {
		facts = &record.Remote{}
	}
	id := facts.Job
	if id == "" {
		id, _, _ = cpuwatch.WorkerScopeJob(facts.Scope)
	}
	if id != "" {
		job, err := o.live.jobs.ByID(id)
		o.fail(err)
		if job != nil && job.Master != "" {
			o.set(it, job.Master, "")
			it.WorkerJobID = job.ID
			if live, err := o.live.jobs.UnitLive(job.Unit); err != nil {
				o.fail(err)
			} else if live {
				it.Busy, it.BusyCommand = true, "задание worker "+job.ID
			}
		}
		return // задание названо точно: не нашлось — по папке не гадаем, в том же дереве работали и другие
	}
	task := &cpuwatch.Task{Pid: owner.Proc.Pid, Comm: owner.Proc.Comm, Cgroup: owner.Proc.Cgroup, Cwd: owner.Proc.Cwd,
		GraftKind: facts.GraftKind, RemoteRoot: facts.Root, RemoteTree: cpuwatch.WorkerScopeTree(facts.Scope)}
	if m := o.resolver.RemoteOwner(task).Master; m != "" {
		o.set(it, m, "")
		return
	}
	if m, cwd := o.session(facts.SessionID); m != "" {
		o.set(it, m, cwd)
		return
	}
	stray := &cpuwatch.Detail{Pid: task.Pid, Cgroup: task.Cgroup, Cwd: task.Cwd, WorkerDesc: facts.Scope}
	if m := o.resolver.StrayOwner(true, stray, task.Comm).Master; m != "" {
		o.set(it, m, "")
	}
}

func (o *tmpPCOwners) set(it *policy.Item, master, cwd string) {
	if in, ok := o.live.byName[master]; ok {
		cwd = in.Cwd
	}
	it.WorkerMaster, it.WorkerCwd, it.OwnerKey = master, cwd, "w:"+master
}

// session — имя и папка сессии ноутбука по её номеру; завершённая отвечает мастером своей папки.
func (o *tmpPCOwners) session(id string) (master, cwd string) {
	if id == "" {
		return "", ""
	}
	for _, name := range slices.Sorted(maps.Keys(o.live.byName)) {
		if o.live.byName[name].SessionID == id {
			return name, o.live.byName[name].Cwd
		}
	}
	cwd, ok := o.cwds[id]
	if !ok {
		var err error
		cwd, err = transcriptCwd(o.projects, id)
		o.fail(err)
		o.cwds[id] = cwd
	}
	if cwd == "" {
		return "", ""
	}
	master, err := o.resolver.MasterForRepo(cwd)
	o.fail(err)
	return master, cwd
}

// transcriptCwd — папка сессии из первых строк её транскрипта; транскрипта нет — пусто.
func transcriptCwd(projects, id string) (string, error) {
	if projects == "" || strings.ContainsAny(id, `/*?[\`) {
		return "", nil
	}
	found, err := filepath.Glob(filepath.Join(projects, "*", id+".jsonl"))
	if err != nil || len(found) == 0 {
		return "", err
	}
	f, err := os.Open(found[0])
	if err != nil {
		return "", fmt.Errorf("транскрипт сессии: %w", err)
	}
	defer f.Close()
	r := bufio.NewReader(f)
	for range 50 {
		line, err := r.ReadBytes('\n')
		var rec struct {
			Cwd string `json:"cwd"`
		}
		if json.Unmarshal(line, &rec) == nil && rec.Cwd != "" {
			return rec.Cwd, nil
		}
		if errors.Is(err, io.EOF) {
			return "", nil // папки в файле нет
		}
		if err != nil {
			return "", fmt.Errorf("транскрипт сессии: %w", err)
		}
	}
	return "", nil
}
