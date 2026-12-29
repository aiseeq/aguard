// Наблюдатель bgtask: забытые фоновые задачи Bash. Обычная команда, которую Claude Code увёл в фон по таймауту, идёт
// дольше age, и вывод не меняется дольше quiet — письмо сессии-владельцу одной строкой, по разу на задачу; нарочно
// фоновое ожидание идёт дольше age и ждёт сейчас — письмо о сроке, тоже по разу. Снимать задачу решает владелец (TaskStop), aguard
// её не трогает.
package main

import (
	"flag"
	"fmt"
	"path/filepath"
	"time"

	"github.com/aiseeq/aguard/internal/bgtask"
	"github.com/aiseeq/aguard/internal/policy"
	"github.com/aiseeq/akit/v2/proc"
	"github.com/aiseeq/akit/v2/session"
)

func (a *app) bgtaskCmd(args []string) error {
	cmd, rest := sub(args)
	cfg, err := a.config()
	if err != nil {
		return err
	}
	if cmd == "tick" {
		fl := flag.NewFlagSet("bgtask tick", flag.ContinueOnError)
		dry := fl.Bool("dry-run", false, "напечатать живые фоновые задачи и решение по ним, ничего не слать и не писать")
		parse(fl, rest)
		return a.bgtaskRound(&cfg.Bgtask, *dry)
	}
	usage()
	return nil
}

// bgtaskRound — один проход: живые задачи, по застывшим — происхождение по транскрипту и письмо.
func (a *app) bgtaskRound(cfg *bgtask.Config, dry bool) error {
	if cfg.Mode == bgtask.ModeOff {
		return nil
	}
	now := time.Now()
	root := a.procDir
	if root == "" {
		root = procRoot
	}
	var snap *proc.Snapshot
	var err error
	if a.bgtaskSnapshot != nil {
		snap, err = a.bgtaskSnapshot(root, a.uid, now)
	} else {
		snap, err = proc.ReadSnapshot(root, a.uid, now)
	}
	if snap == nil {
		return fmt.Errorf("процессы: %w", err)
	}
	if err != nil {
		a.warn("bgtask", "процессы прочитаны не все", "err", err)
	}
	tasks, err := bgtask.Find(snap, root, a.uid)
	a.bgtaskOriginCache.RetainTasks(tasks)
	if err != nil {
		a.warn("bgtask", "задачи", "err", err)
	}
	statePath := filepath.Join(a.dir("bgtask"), "state.json")
	st, err := bgtask.LoadState(statePath)
	if err != nil {
		return err
	}
	a.bgtaskNext = bgtask.WriteMarks{}
	for i := range tasks {
		t := &tasks[i]
		old := now.Sub(t.Start) >= cfg.Age.D()
		stale := t.Stale(now, cfg.Age.D(), cfg.Quiet.D())
		if dry {
			fmt.Fprintf(a.out, "%s pids=%v сессия=%d идёт %s, вывод молчит %s, застыла=%v %s\n", t.ID, t.Pids, t.Holder,
				policy.HumanAge(now.Sub(t.Start)), policy.HumanAge(now.Sub(t.Written)), stale, t.Output)
		}
		if !a.bgtaskShouldSearch(st, t, old, dry) {
			continue
		}
		a.bgtaskHandleOrigin(cfg, st, snap, root, t, stale, dry, now)
	}
	a.bgtaskWrites = a.bgtaskNext
	if dry {
		return nil
	}
	return st.Save(statePath, tasks)
}

func (a *app) bgtaskShouldSearch(st bgtask.State, t *bgtask.Task, old, dry bool) bool {
	seen, ok := st[t.ID]
	return old && (!ok || dry || seen.Missing)
}

func (a *app) bgtaskHandleOrigin(cfg *bgtask.Config, st bgtask.State, snap *proc.Snapshot, root string, t *bgtask.Task,
	stale, dry bool, now time.Time) {
	o, err := bgtask.FindOrigin(session.ProjectsDir(a.home), t, &a.bgtaskOriginCache)
	if err != nil {
		a.warn("bgtask", "транскрипт задачи "+t.ID, "err", err)
		return
	}
	wait := ""
	if o.Found && !o.Auto {
		if wait, err = bgtask.WaitHow(o.Command, a.home); err != nil {
			a.warn("bgtask", "команда задачи "+t.ID, "err", err)
			return
		}
	}
	waiting := wait != "" && bgtask.WaitingNow(snap, t, o.Command)
	queued, writes, first := false, "", false
	if o.Auto && stale {
		queued, writes, first = a.bgtaskBusy(snap, root, t, o.Command)
	}
	if dry {
		fmt.Fprintf(a.out, "  вызов найден=%v по таймауту=%v ожидание=%q ждёт сейчас=%v в очереди graft=%v пишет в=%q суб-агент=%q «%s»\n",
			o.Found, o.Auto, wait, waiting, queued, writes, o.Agent, o.Description)
		return
	}
	if queued || writes != "" || first {
		// молчит, потому что ждёт очереди graft или пишет не в вывод, — не застыла; новый дескриптор на запись сравнит
		// следующий проход
		return
	}
	if !o.Found {
		a.bgtaskMissingOrigin(st, t, stale, o.Paths, now)
		return
	}
	if wait == "" && !stale || wait != "" && !waiting {
		return // ожидание сейчас не ждёт: идёт прогон после него или миг между двумя sleep — решит следующий проход
	}
	st[t.ID] = bgtask.Seen{At: now, Auto: o.Auto, Wait: wait}
	a.bgtaskNotify(cfg, t, &o, wait, now)
}

// bgtaskBusy — почему уведённая по таймауту застывшая задача всё же не застыла: её graft ждёт очереди или замка, или
// процесс из дерева пишет в свой файл (writes; first — задача смотрится впервые, решит следующий проход).
func (a *app) bgtaskBusy(snap *proc.Snapshot, root string, t *bgtask.Task, command string) (queued bool, writes string, first bool) {
	queued, err := bgtask.InGraftQueue(snap, t, root)
	if err != nil {
		a.warn("bgtask", "очередь graft задачи "+t.ID, "err", err)
	}
	if a.bgtaskNext == nil {
		a.bgtaskNext = bgtask.WriteMarks{}
	}
	// Цикл опроса со sleep, пишущий в свой лог, — ожидание, а не ход: запись его не оправдывает. Боец worker ждёт
	// внутри себя, и WaitingNow в него не заходит.
	if !bgtask.WaitingNow(snap, t, command) {
		if writes, first, err = bgtask.Writing(snap, t, root, a.bgtaskWrites, a.bgtaskNext); err != nil {
			a.warn("bgtask", "запись задачи "+t.ID, "err", err)
		}
	}
	return queued, writes, first
}

// bgtaskMissingOrigin отмечает в общем состоянии задачу, о которой уже написано, чтобы следующий проход молчал.
func (a *app) bgtaskMissingOrigin(st bgtask.State, t *bgtask.Task, stale bool, paths []string, now time.Time) {
	if !stale || st[t.ID].Missing {
		return
	}
	a.log.Warn("aguard bgtask: вызов задачи не найден в транскриптах", "task", t.ID, "paths", paths)
	st[t.ID] = bgtask.Seen{At: now, Missing: true}
}

// bgtaskNotify — письмо владельцу уведённой по таймауту задачи или нарочно фонового ожидания (в log — только
// журнал); нарочно фоновый прогон — запись. В учёте значение — минуты молчания вывода, у ожидания — минуты хода.
func (a *app) bgtaskNotify(cfg *bgtask.Config, t *bgtask.Task, o *bgtask.Origin, wait string, now time.Time) {
	value, prefix, msg := int64(now.Sub(t.Written).Minutes()), "", ""
	switch {
	case o.Auto:
		msg = bgtask.Message(t, o, now)
	case wait != "":
		value, prefix, msg = int64(now.Sub(t.Start).Minutes()), "wait_", bgtask.WaitMessage(t, o, now, *cfg)
	default:
		a.log.Info("aguard bgtask: застывшая задача — нарочно фоновый прогон, не пишу", "task", t.ID,
			"description", o.Description, "age", policy.HumanAge(now.Sub(t.Start)), "quiet", policy.HumanAge(now.Sub(t.Written)))
		a.note("bgtask", "intended", t.ID, "", value, "min")
		return
	}
	in, err := a.reg.Get(t.Holder)
	switch {
	case err != nil || in == nil || in.SocketPath == "":
		a.warn("bgtask", "некому написать о задаче "+t.ID, "holder", t.Holder, "err", err)
		return
	case cfg.Mode != bgtask.ModeAlert:
		a.log.Info("aguard bgtask: написал бы", "session", in.Name, "msg", msg)
		a.note("bgtask", prefix+"would_send", t.ID, in.Name, value, "min")
		return
	}
	kind := bgtaskGuideKind(o.Auto, wait)
	a.warnOtherGuideInput(kind, fmt.Sprintf("auto=%t wait=%q", o.Auto, wait))
	if err := a.sendSocket(*in, in.Name, cfg.SendAuth, kind, msg); err != nil {
		if a.quietFailure("bgtask", err) {
			return
		}
		a.warn("bgtask", "письмо о задаче "+t.ID, "session", in.Name, "err", err)
		a.note("bgtask", prefix+"send_failed", t.ID, in.Name, value, "min")
		return
	}
	a.log.Info("aguard bgtask: написал", "session", in.Name, "msg", msg)
	a.note("bgtask", prefix+"sent", t.ID, in.Name, value, "min")
}
