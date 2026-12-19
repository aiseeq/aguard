// Наблюдатель orphans (бывший procguard): раз в интервал находит процессы, у
// которых CLAUDE_PID указывает на мёртвую сессию, измеряет прогресс их деревьев
// за окно min_dead и снимает только деревья без прогресса (режим act).
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/aiseeq/aguard/internal/names"
	"github.com/aiseeq/aguard/internal/orphans"
	"github.com/aiseeq/aguard/internal/policy"
	"github.com/aiseeq/aguard/internal/worktree"
	"github.com/aiseeq/akit/v2/proc"
	"github.com/aiseeq/akit/v2/session"
	"golang.org/x/sys/unix"
)

const (
	stampForm = "2006-01-02 15:04:05 MST"
	shortForm = "02.01 15:04"
	maxArgs   = 160
)

func (a *app) orphansCmd(ctx context.Context, args []string) error {
	cmd, rest := sub(args)
	if cmd != "tick" {
		usage()
	}
	fl := flag.NewFlagSet("orphans tick", flag.ContinueOnError)
	dry := fl.Bool("dry-run", false, "напечатать план, ничего не снимать, не слать и не писать")
	minDead := fl.Duration("min-dead", -1, "порог вместо min_dead из конфига (только с -dry-run)")
	parse(fl, rest)
	cfg, err := a.config()
	if err != nil {
		return err
	}
	if *minDead >= 0 {
		if !*dry {
			return errors.New("-min-dead только вместе с -dry-run")
		}
		cfg.Orphans.MinDead = policy.Duration(*minDead)
	}
	if !*dry {
		if err := os.MkdirAll(a.dir("orphans"), 0o700); err != nil {
			return fmt.Errorf("папка состояния: %w", err)
		}
	}
	return a.orphansRound(ctx, &cfg.Orphans, *dry)
}

func (a *app) orphansState() string   { return filepath.Join(a.dir("orphans"), "state.json") }
func (a *app) orphansJournal() string { return filepath.Join(a.dir("orphans"), "journal.log") }

// round — один проход: снимок, план, журнал, снятие и сводки (в act).
func (a *app) orphansRound(ctx context.Context, cfg *orphans.Config, dry bool) error {
	now := time.Now()
	if a.orphansNow != nil {
		now = a.orphansNow()
	}
	var awake time.Duration
	if a.orphansAwake != nil {
		awake = a.orphansAwake()
	} else {
		var awakeErr error
		awake, awakeErr = monotonicAwake()
		if awakeErr != nil {
			return fmt.Errorf("часы бодрствования: %w", awakeErr)
		}
	}
	root := a.procRoot()
	var snap *proc.Snapshot
	var err error
	if a.orphansSnapshot != nil {
		snap, err = a.orphansSnapshot(root, a.uid, now)
	} else {
		snap, err = proc.ReadSnapshot(root, a.uid, now)
	}
	if snap == nil {
		return err
	}
	if err != nil {
		a.warn("orphans", "часть процессов не прочиталась", "err", err)
	}
	st, err := orphans.LoadState(a.orphansState())
	if err != nil { // битое состояние — начать заново: сроки смерти отсчитаются с этого прохода, то есть позже, не раньше
		a.warn("orphans", "состояние сброшено", "err", err)
	}
	bootID, bootIDErr := a.systemBootID()
	if bootIDErr != nil {
		a.warn("orphans", "не удалось прочитать boot_id", "err", bootIDErr)
	}
	trees := orphans.Plan(snap, cfg, st.Seen)
	graftExecutable, graftErr := a.refreshGraftExecutable()
	warnGraftExecutable(a, graftErr)
	var locks orphans.LockSnapshot
	if len(trees) > 0 {
		var locksErr error
		locks, locksErr = orphans.ReadLocks(root)
		warnOrphanLocks(a, locksErr)
		if graftErr = locks.AddGraftWaitState(root, a.home, graftExecutable); graftErr != nil {
			a.log.Warn("aguard orphans: ожидание очереди graft неизвестно", "err", graftErr)
		}
	}
	measures := orphanMeasurements(trees, snap, root, a.cgroupRoot(), now, a.orphansIO, func(err error) {
		a.log.Warn("aguard orphans: замер прогресса неизвестен", "err", err)
	})
	orphans.ApplyProgress(trees, measures, st, now, awake, cfg.MinDead.D(), bootID)
	locks.Apply(trees, st, measures, now, awake, cfg.MinDead.D(), bootID)
	info := a.describe(trees)
	counts := map[orphans.Verdict]int{}
	for i := range trees {
		counts[trees[i].Verdict]++
	}
	a.log.Info(fmt.Sprintf("aguard orphans %s: деревьев сирот %d: снять %d, ждут %d, работают %d, не трогать %d",
		cfg.Mode, len(trees), counts[orphans.Reap], counts[orphans.Wait], counts[orphans.Busy], counts[orphans.Skip]))
	if dry {
		a.printPlan(trees, info, now)
		return nil
	}
	var alive map[string]session.Info
	if a.orphansAlive != nil {
		alive, err = a.orphansAlive()
	} else {
		alive, err = a.reg.Alive()
	}
	if err != nil { // Alive отдаёт прочитанную часть реестра; неизвестного адресата заменит лид
		a.warn("orphans", "реестр сессий", "err", err)
	}
	if cfg.Mode == orphans.ModeAct {
		a.orphansAct(ctx, cfg, trees, info, alive, st, now)
	} else {
		a.orphansObserve(cfg, trees, info, alive, st, now)
		a.orphansBusyObserve(cfg, trees, info, alive, st, now)
	}
	st.Prune(trees, now)
	return st.Save(a.orphansState())
}

func currentGraftExecutable() (orphans.GraftExecutable, error) {
	path, err := exec.LookPath("graft")
	if err != nil {
		return orphans.GraftExecutable{}, fmt.Errorf("find graft in PATH: %w", err)
	}
	return orphans.IdentifyGraftExecutable(path)
}

func (a *app) refreshGraftExecutable() (orphans.GraftExecutable, error) {
	identify := a.graftExecutable
	if identify == nil {
		identify = currentGraftExecutable
	}
	current, err := identify()
	if err == nil && current.Valid {
		identity := orphans.GraftIdentity{Device: current.Device, Inode: current.Inode}
		if found := slices.Index(a.graftIdentities, identity); found >= 0 {
			a.graftIdentities = slices.Delete(a.graftIdentities, found, found+1)
		}
		a.graftIdentities = append(a.graftIdentities, identity)
		if len(a.graftIdentities) > 16 {
			a.graftIdentities = slices.Clone(a.graftIdentities[len(a.graftIdentities)-16:])
		}
	}
	current.Seen = slices.Clone(a.graftIdentities)
	return current, err
}

func warnOrphanLocks(a *app, err error) {
	if err != nil {
		a.log.Warn("aguard orphans: ожидание замка неизвестно", "err", err)
	}
}

func warnGraftExecutable(a *app, err error) {
	if err != nil {
		a.log.Warn("graft executable identity unavailable", "err", err)
	}
}

func monotonicAwake() (time.Duration, error) {
	var ts unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_MONOTONIC, &ts); err != nil {
		return 0, fmt.Errorf("чтение CLOCK_MONOTONIC: %w", err)
	}
	return time.Duration(ts.Sec)*time.Second + time.Duration(ts.Nsec), nil
}

// observe пишет в журнал «снял бы» — по разу на дерево.
func (a *app) orphansObserve(cfg *orphans.Config, trees []orphans.Tree, info map[string]orphans.SessionInfo,
	alive map[string]session.Info, st *orphans.State, now time.Time) {
	var lines []string
	for i := range trees {
		t := &trees[i]
		if t.Verdict != orphans.Reap || !st.Logged[t.RootKey()].IsZero() {
			continue
		}
		in := info[t.Session.ID]
		to, note := a.recipient(cfg, sessionCwd(t, in), alive, now)
		lines = append(lines, a.journalLine(now, "снял бы", t, in, "сводка: "+recipientText(to, note), planText(t)))
		st.Logged[t.RootKey()] = now
		a.note("orphans", "would_reap", t.Root.Comm, to, int64(len(t.Members)), "procs")
	}
	a.appendJournal(lines)
}

func (a *app) busyDue(st *orphans.State, t *orphans.Tree, now time.Time) bool {
	if st.BusyReason == nil {
		st.BusyReason = make(map[string]string)
	}
	key := t.RootKey()
	last := st.Busy[key]
	return last.IsZero() || now.Sub(last) >= 24*time.Hour
}

func (a *app) orphansBusyObserve(cfg *orphans.Config, trees []orphans.Tree, info map[string]orphans.SessionInfo,
	alive map[string]session.Info, st *orphans.State, now time.Time) {
	var lines []string
	for i := range trees {
		t := &trees[i]
		if t.Verdict != orphans.Busy || !a.busyDue(st, t, now) {
			continue
		}
		in := info[t.Session.ID]
		to, note := a.recipient(cfg, sessionCwd(t, in), alive, now)
		lines = append(lines, a.journalLine(now, "работает, не снял", t, in, "сводка: "+recipientText(to, note), busyAction(t, st.LastWindow[t.RootKey()])))
		st.Busy[t.RootKey()] = now
		st.BusyReason[t.RootKey()] = t.Reason
	}
	a.appendJournal(lines)
}

func (a *app) orphansBusyAct(cfg *orphans.Config, trees []orphans.Tree, info map[string]orphans.SessionInfo,
	alive map[string]session.Info, st *orphans.State, now time.Time) {
	var lines []string
	for i := range trees {
		t := &trees[i]
		if t.Verdict != orphans.Busy || !a.busyDue(st, t, now) {
			continue
		}
		in := info[t.Session.ID]
		to, note := a.recipient(cfg, sessionCwd(t, in), alive, now)
		if to == "" {
			lines = append(lines, a.journalLine(now, "работает, не снял", t, in, "сводка: "+recipientText(to, note), busyAction(t, st.LastWindow[t.RootKey()])))
			st.Busy[t.RootKey()] = now
			st.BusyReason[t.RootKey()] = t.Reason
			continue
		}
		msg := busyMessage(t, now, st.LastWindow[t.RootKey()], a.tilde(sessionCwd(t, in)))
		var err error
		if a.orphansBusySend != nil {
			err = a.orphansBusySend(alive[to], cfg.SendAuth, msg)
		} else {
			err = a.sendSocket(alive[to].Pid, alive[to].Name, alive[to].SocketPath, cfg.SendAuth, "orphans.busy", msg)
		}
		if err != nil {
			if !a.quietFailure("orphans", err) {
				a.log.Warn("aguard orphans: письмо о работающем дереве не доставлено", "to", to, "pid", t.Root.Pid, "err", err)
			}
			continue
		}
		lines = append(lines, a.journalLine(now, "работает, не снял", t, in, "сводка: "+to, busyAction(t, st.LastWindow[t.RootKey()])))
		st.Busy[t.RootKey()] = now
		st.BusyReason[t.RootKey()] = t.Reason
	}
	a.appendJournal(lines)
}

func busyAction(t *orphans.Tree, result orphans.WindowResult) string {
	if t.Reason == orphans.ReasonLockWait {
		return "ждёт замка, снимать — решение мастера"
	}
	if t.Reason == orphans.ReasonLockUnknown || t.Reason == orphans.ReasonGraftUnknown {
		if t.Reason == orphans.ReasonGraftUnknown {
			return "ожидание graft неизвестно, снимать — решение мастера"
		}
		return "ожидание замка неизвестно, снимать — решение мастера"
	}
	return busyDelta(result) + "; " + busyCommandBy(t)
}

func busyDelta(result orphans.WindowResult) string {
	if result.Progress == "unknown" {
		return "прирост CPU и IO за окно неизвестен"
	}
	return fmt.Sprintf("прирост за окно: CPU %.1f с, IO %d Б", result.CPU, result.IO)
}

func busyCommand(t *orphans.Tree) string {
	if t.Container != "" {
		return "podman " + strings.Join(t.Storage, " ") + " stop " + t.Container
	}
	pids := make([]string, 0, len(t.Members))
	for _, p := range t.Members {
		pids = append(pids, fmt.Sprint(p.Pid))
	}
	return "kill -TERM " + strings.Join(pids, " ")
}

func busyMessage(t *orphans.Tree, now time.Time, result orphans.WindowResult, cwd string) string {
	if t.Reason == orphans.ReasonLockWait {
		return fmt.Sprintf("aguard orphans: ждёт замка, снимать — решение мастера.\nПроцесс: %s pid %d (%s), живёт %s.\nСессия %d %s умерла; cwd %s.\nЖдёт освобождения файлового замка.",
			t.Root.Comm, t.Root.Pid, clip(t.Root.Args), policy.HumanAge(now.Sub(t.Root.StartAt)),
			t.Session.Pid, t.Session.ID, cwd)
	}
	if t.Reason == orphans.ReasonLockUnknown || t.Reason == orphans.ReasonGraftUnknown {
		what := "ожидание замка неизвестно"
		if t.Reason == orphans.ReasonGraftUnknown {
			what = "ожидание graft неизвестно"
		}
		return fmt.Sprintf("aguard orphans: %s, снятие не выполнялось.\nПроцесс: %s pid %d (%s), живёт %s.\nСессия %d %s умерла; cwd %s.\nПроверить ожидание вручную перед решением о снятии.", what,
			t.Root.Comm, t.Root.Pid, clip(t.Root.Args), policy.HumanAge(now.Sub(t.Root.StartAt)),
			t.Session.Pid, t.Session.ID, cwd)
	}
	status := "дерево работает"
	if result.Progress == "unknown" {
		status = "прогресс неизвестен"
	}
	return fmt.Sprintf("aguard orphans: %s, снятие не выполнялось.\nПроцесс: %s pid %d (%s), живёт %s; %s.\nСессия %d %s умерла; cwd %s.\n%s",
		status,
		t.Root.Comm, t.Root.Pid, clip(t.Root.Args), policy.HumanAge(now.Sub(t.Root.StartAt)), busyDelta(result),
		t.Session.Pid, t.Session.ID, cwd, busyRemoval(t))
}

// busyCommandBy — команда снятия с исполнителем для журнала и плана: сигнал процессу мёртвой сессии посылает только
// пользователь.
func busyCommandBy(t *orphans.Tree) string {
	if t.Container != "" {
		return busyCommand(t)
	}
	return busyCommand(t) + " (посылает пользователь: агенту сигнал чужому процессу запрещает agent-signal-guard)"
}

// busyRemoval — кто и чем снимает работающее дерево: контейнер останавливает любой агент, а сигнал процессу мёртвой
// сессии агенту не даст agent-signal-guard (12.12: akit-master дважды получил отказ) — его посылает пользователь.
func busyRemoval(t *orphans.Tree) string {
	if t.Container != "" {
		return "Если после разбора нужно снять: " + busyCommand(t) + ". Снимите после разбора."
	}
	return "Если после разбора нужно снять — это делает пользователь в своём терминале: " + busyCommand(t) +
		". Агенту сигнал чужому процессу запрещает agent-signal-guard: передайте команду пользователю, сами не посылайте."
}

// orphansAct снимает деревья, пишет журнал и шлёт сводки.
func (a *app) orphansAct(ctx context.Context, cfg *orphans.Config, trees []orphans.Tree, info map[string]orphans.SessionInfo,
	alive map[string]session.Info, st *orphans.State, now time.Time) {
	a.orphansBusyAct(cfg, trees, info, alive, st, now)
	var reap []*orphans.Tree
	for i := range trees {
		if trees[i].Verdict == orphans.Reap {
			reap = append(reap, &trees[i])
		}
	}
	if len(reap) == 0 {
		return
	}
	var outs []orphans.Outcome
	if a.orphansStop == nil {
		outs = orphans.Stop(ctx, reap, cfg.TermWait.D(), a.procRoot())
	} else {
		outs = a.orphansStop(ctx, reap, cfg.TermWait.D(), a.procRoot())
	}
	byTo := map[string][]string{}
	var lines []string
	for i := range outs {
		o := &outs[i]
		in := info[o.Tree.Session.ID]
		to, note := a.recipient(cfg, sessionCwd(o.Tree, in), alive, now)
		lines = append(lines, a.journalLine(time.Now(), "снял", o.Tree, in, "сводка: "+recipientText(to, note), o.Text()))
		a.note("orphans", "reaped", o.Tree.Root.Comm, to, int64(len(o.Tree.Members)), "procs")
		if to != "" {
			byTo[to] = append(byTo[to], a.summaryLine(o, in, now))
		}
	}
	a.appendJournal(lines)
	for _, to := range slices.Sorted(maps.Keys(byTo)) {
		if err := a.sendSocket(alive[to].Pid, alive[to].Name, alive[to].SocketPath, cfg.SendAuth, "orphans.summary", a.orphansMessage(cfg, byTo[to])); err != nil {
			if a.quietFailure("orphans", err) {
				continue
			}
			a.log.Warn("aguard orphans: сводка не доставлена", "to", to, "err", err)
			a.note("orphans", "send_failed", "", to, int64(len(byTo[to])), "trees")
			continue
		}
		a.log.Info("aguard orphans: сводка", "to", to, "trees", len(byTo[to]))
		a.note("orphans", "sent", "", to, int64(len(byTo[to])), "trees")
	}
}

// recipient — кому сводка по сессии с этим cwd: админ пространства, иначе лид;
// "" с пояснением, если пространство молчит или адресатов нет в живых.
func (a *app) recipient(cfg *orphans.Config, cwd string, alive map[string]session.Info, now time.Time) (string, string) {
	if key, until := orphans.LongestPrefix(cfg.MuteUntil, cwd); key != "" {
		if t, err := orphans.ParseUntil(until); err == nil && now.Before(t) {
			return "", fmt.Sprintf("%s молчит до %s", a.tilde(key), until)
		}
	}
	to := ""
	if cwd != "" {
		if table, err := a.namesTable("orphans"); err == nil {
			to = projectRecipient(cwd, a.home, table)
		}
	}
	if to == "" {
		_, to = orphans.LongestPrefix(cfg.Admins, cwd)
	}
	if to == "" {
		to = cfg.Lead
	}
	if alive[to].SocketPath != "" {
		return to, ""
	}
	if alive[cfg.Lead].SocketPath != "" {
		return cfg.Lead, to + " не в сети"
	}
	if to == cfg.Lead {
		return "", to + " нет в живых"
	}
	return "", fmt.Sprintf("ни %s, ни %s нет в живых", to, cfg.Lead)
}

func projectRecipient(cwd, home string, table map[string]string) string {
	// Resolve worktrees from cwd and each parent, including nested directories.
	for dir := filepath.Clean(cwd); dir != filepath.Dir(dir); dir = filepath.Dir(dir) {
		if repo, err := worktree.Repo(dir); err == nil && repo != "" {
			if to := names.For(repo, home, table); to != "" {
				return to
			}
		}
		if to := names.For(dir, home, table); to != "" {
			return to
		}
	}
	return ""
}

func recipientText(to, note string) string {
	switch {
	case to == "":
		return "нет (" + note + ")"
	case note != "":
		return to + " (" + note + ")"
	default:
		return to
	}
}

func (a *app) orphansMessage(cfg *orphans.Config, lines []string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "aguard orphans: снял процессы умерших сессий Claude Code (полное окно %s без прогресса). Отвечать не нужно.\n",
		policy.HumanAge(cfg.MinDead.D()))
	for _, l := range lines {
		b.WriteString("- " + l + "\n")
	}
	fmt.Fprintf(&b, "Нужный процесс держите юнитом (systemd-run --user, graft start) или исключением в %s. Журнал: %s",
		a.tilde(a.cfgPath), a.tilde(a.orphansJournal()))
	return b.String()
}

func (a *app) summaryLine(o *orphans.Outcome, in orphans.SessionInfo, now time.Time) string {
	t := o.Tree
	return fmt.Sprintf("%s pid %d (%s), процессов %d, жил %s; сессия %d, %s: %s",
		t.Root.Comm, t.Root.Pid, clip(t.Root.Args), len(t.Members), policy.HumanAge(now.Sub(t.Root.StartAt)),
		t.Session.Pid, a.tilde(sessionCwd(t, in)), o.Text())
}

// journalLine — строка журнала: время, что, дерево, сессия, адресат, действие, команда.
func (a *app) journalLine(at time.Time, what string, t *orphans.Tree, in orphans.SessionInfo, to, action string) string {
	sess := fmt.Sprintf("сессия %d %s, cwd %s", t.Session.Pid, t.Session.ID, a.tilde(sessionCwd(t, in)))
	if in.Transcript != "" {
		sess += fmt.Sprintf(", транскрипт %s (последняя запись %s)", a.tilde(in.Transcript), in.LastWrite.Format(shortForm))
	}
	return strings.Join([]string{
		at.Format(stampForm), what,
		fmt.Sprintf("%s pid %d, процессов %d, жил %s; %s", t.Root.Comm, t.Root.Pid, len(t.Members),
			policy.HumanAge(at.Sub(t.Root.StartAt)), t.Reason),
		sess, "cwd процесса " + a.tilde(t.Root.Cwd), to, action, ":: " + clip(t.Root.Args),
	}, "\t")
}

func planText(t *orphans.Tree) string {
	if t.Container != "" {
		return "podman stop " + orphans.ShortID(t.Container)
	}
	return fmt.Sprintf("SIGTERM %d процессам, через срок SIGKILL", len(t.Members))
}

// orphansJournalMax — журнал больше этого уходит в journal.log.1 вместо прежнего: хранится не больше двух таких файлов.
const orphansJournalMax = 1 << 20

// appendJournal дописывает строки под блокировкой: демон и ручной `orphans tick` не переносят журнал вдвоём — второй
// перенос затёр бы journal.log.1 свежим коротким файлом.
func (a *app) appendJournal(lines []string) {
	if len(lines) == 0 {
		return
	}
	if err := os.MkdirAll(a.dir("orphans"), 0o700); err != nil {
		a.log.Error("aguard orphans: журнал", "err", err)
		return
	}
	err := withFileLock(filepath.Join(a.dir("orphans"), ".journal.lock"), func() error {
		a.appendJournalLocked(lines)
		return nil
	})
	if err != nil {
		a.log.Error("aguard orphans: журнал", "err", err)
	}
}

func (a *app) appendJournalLocked(lines []string) {
	if info, err := os.Stat(a.orphansJournal()); err == nil && info.Size() > orphansJournalMax {
		if err := os.Rename(a.orphansJournal(), a.orphansJournal()+".1"); err != nil {
			a.log.Error("aguard orphans: журнал", "err", err)
		}
	}
	f, err := os.OpenFile(a.orphansJournal(), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		a.log.Error("aguard orphans: журнал", "err", err)
		return
	}
	if _, err := f.WriteString(strings.Join(lines, "\n") + "\n"); err != nil {
		a.log.Error("aguard orphans: журнал", "err", err)
	}
	if err := f.Close(); err != nil {
		a.log.Error("aguard orphans: журнал", "err", err)
	}
}

// describe — транскрипты мёртвых сессий по id.
func (a *app) describe(trees []orphans.Tree) map[string]orphans.SessionInfo {
	out := map[string]orphans.SessionInfo{}
	for i := range trees {
		id := trees[i].Session.ID
		if _, ok := out[id]; ok || id == "" {
			continue
		}
		in, err := orphans.Describe(a.projects, id)
		if err != nil {
			a.warn("orphans", "транскрипт не прочитан, в журнале будет cwd процесса", "session", id, "err", err)
			out[id] = orphans.SessionInfo{}
			continue
		}
		out[id] = in
	}
	return out
}

func (a *app) printPlan(trees []orphans.Tree, info map[string]orphans.SessionInfo, now time.Time) {
	if len(trees) == 0 {
		fmt.Fprintln(a.out, "сирот нет")
		return
	}
	for i := range trees {
		t := &trees[i]
		in := info[t.Session.ID]
		action := planText(t)
		if t.Verdict == orphans.Busy {
			action = t.Reason + "; ручное снятие: " + busyCommandBy(t)
		}
		fmt.Fprintf(a.out, "[%s] %s pid %d, процессов %d, жил %s — %s\n    сессия %d %s, cwd %s; cwd процесса %s\n    действие: %s\n    :: %s\n",
			t.Verdict, t.Root.Comm, t.Root.Pid, len(t.Members), policy.HumanAge(now.Sub(t.Root.StartAt)), t.Reason,
			t.Session.Pid, t.Session.ID, a.tilde(sessionCwd(t, in)), a.tilde(t.Root.Cwd), action, clip(t.Root.Args))
	}
}

// sessionCwd — cwd сессии из транскрипта, а нет его — cwd корня дерева.
func sessionCwd(t *orphans.Tree, in orphans.SessionInfo) string {
	if in.Cwd != "" {
		return in.Cwd
	}
	return t.Root.Cwd
}

func (a *app) tilde(p string) string {
	if rest, ok := strings.CutPrefix(p, a.home); ok && (rest == "" || rest[0] == '/') {
		return "~" + rest
	}
	return p
}

func clip(s string) string {
	if r := []rune(s); len(r) > maxArgs {
		return string(r[:maxArgs]) + "…"
	}
	return s
}
