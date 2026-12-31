package selinux

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/aiseeq/aguard/internal/policy"
	"github.com/aiseeq/aguard/internal/track"
	"github.com/aiseeq/aguard/internal/unitname"
	"github.com/aiseeq/akit/v2/proc"
	"golang.org/x/sys/unix"
)

const (
	clockTicks = 100                   // USER_HZ: в этих тиках /proc/<pid>/stat отдаёт время старта
	bornSlack  = 50 * time.Millisecond // тик старта, миллисекунды аудита и подстройка часов
	maxChain   = 128
	inspectTry = 10 * time.Millisecond // пауза перед повтором, если предки сменились при чтении
)

// clients — программы агента, под которыми идут его команды.
var clients = map[string]bool{"claude": true, "codex": true}

// protected — их не останавливаем и внутри дерева команды: есть такой процесс — остаётся письмо.
var protected = map[string]bool{"claude": true, "codex": true, "codex-code-mode": true, "cl": true, "worker": true, "systemd": true}

// Process — процесс с временем старта (поле 22 /proc/<pid>/stat): пара отличает его от нового с тем же pid.
type Process struct {
	PID   int
	Start string
}

// Origin — откуда отказ.
type Origin struct {
	Process Process // виновник; Start пуст — процесс уже исчез
	Born    time.Time
	Unit    string   // unit агента или бойца; пусто — процесс не из них
	Chain   []int    // виновник и предки до клиента агента включительно
	Place   string   // cgroup процесса не из агентов
	Command *Process // корень команды; nil — останавливать нельзя, причина в Why
	Line    string   // командная строка корня
	Scope   bool     // команда — весь Unit (worker-*-command.scope)
	Ended   *Ended   // команда агента, которая уже завершилась
	Unknown bool     // чей это процесс, выяснить не удалось
	Why     string

	Container  *Container  // контейнер, чья метка названа в отказе; Unit и Command — команды, которая его запустила
	Containers []Container // остановить вместе с командой: все контейнеры, запущенные ею
}

// Ended — корень завершившейся команды; Born — время его старта.
type Ended struct {
	PID int
	At  time.Time
}

// Gone — процесс исчез до обработки отказа.
func (o Origin) Gone() bool { return o.Process.Start == "" }

// Finder ищет команду по живому /proc, а вышедшие процессы — в слежении.
type Finder struct {
	Root   string                                 // корень /proc
	UID    int                                    // чьи процессы можно останавливать
	Boot   func() time.Time                       // время загрузки; nil — по часам ядра
	Cgroup func(pid int) (string, error)          // nil — из Root
	Past   func(pid int) (track.Past, bool)       // слежение за процессами; nil — нет
	Freeze time.Duration                          // предел заморозки дерева перед SIGKILL; 0 — 500 мс
	Label  func(path string) (string, error)      // метка SELinux пути; nil — с диска
	Tmpfs  func() ([]string, error)               // точки монтирования tmpfs; nil — из Root
	Log    *slog.Logger                           // сбои, которые остановке не мешают; nil — не пишутся
	signal func(p Process, sig unix.Signal) error // nil — pidfd; подменяется в тестах
}

func (f *Finder) warn(msg string, err error) {
	if f.Log != nil {
		f.Log.Warn("aguard selinux: "+msg, "err", err)
	}
}

// refusal — почему команду не остановить; текст идёт в письмо.
type refusal struct {
	why     string
	err     error // сбой чтения; nil — чтение удалось
	retry   bool  // процессы читаются не разом: цепочка сменилась или ещё не вся, есть смысл прочитать заново
	unknown bool  // хозяин не установлен
}

func (r *refusal) Error() string {
	if r.err != nil {
		return r.why + ": " + r.err.Error()
	}
	return r.why
}

func (r *refusal) Unwrap() error { return r.err }

// unread — /proc не прочитан, поэтому хозяин неизвестен.
func unread(why string, err error) error {
	return &refusal{why: why, err: err, retry: true, unknown: true}
}

func refuse(format string, args ...any) error { return &refusal{why: fmt.Sprintf(format, args...)} }

func (f *Finder) cgroup(pid int) (string, error) {
	if f.Cgroup != nil {
		return f.Cgroup(pid)
	}
	b, err := os.ReadFile(filepath.Join(f.Root, strconv.Itoa(pid), "cgroup"))
	if err != nil {
		return "", fmt.Errorf("cgroup pid %d: %w", pid, err)
	}
	return proc.ParseCgroup(string(b)), nil
}

// bootTime — начало отсчёта времени старта процессов.
func (f *Finder) bootTime() (time.Time, error) {
	if f.Boot != nil {
		return f.Boot(), nil
	}
	return BootTime(time.Now())
}

// BootTime — когда загрузилась машина, если сейчас now. btime из /proc/stat округлён до секунды, для сверки с отказом
// этого мало.
func BootTime(now time.Time) (time.Time, error) {
	var ts unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_BOOTTIME, &ts); err != nil {
		return time.Time{}, fmt.Errorf("время загрузки: %w", err)
	}
	return now.Add(-time.Duration(ts.Nano())), nil
}

func (f *Finder) born(start string) (time.Time, error) {
	ticks, err := strconv.ParseInt(start, 10, 64)
	if err != nil {
		return time.Time{}, fmt.Errorf("время старта %q: %w", start, err)
	}
	boot, err := f.bootTime()
	if err != nil {
		return time.Time{}, err
	}
	return boot.Add(time.Duration(ticks) * (time.Second / clockTicks)), nil
}

// At — процесс, занимавший pid в момент at; ok = false — его уже нет или pid занял процесс моложе отказа.
func (f *Finder) At(pid int, at time.Time) (p Process, ok bool, err error) {
	st, ok, err := f.statAt(pid, at)
	if err != nil || !ok {
		return Process{}, false, err
	}
	return Process{PID: pid, Start: st.Start}, true, nil
}

func (f *Finder) statAt(pid int, at time.Time) (st proc.Stat, ok bool, err error) {
	st, err = proc.ReadStat(f.Root, pid)
	if proc.Gone(err) {
		return proc.Stat{}, false, nil
	}
	if err != nil {
		return proc.Stat{}, false, fmt.Errorf("stat pid %d: %w", pid, err)
	}
	if st.Ended() {
		return proc.Stat{}, false, nil
	}
	born, err := f.born(st.Start)
	if err != nil {
		return proc.Stat{}, false, fmt.Errorf("pid %d: %w", pid, err)
	}
	return st, !born.After(at.Add(bornSlack)), nil
}

// Inspect находит unit и команду виновника. Команда — процесс, который клиент агента (claude, codex) запустил одним
// вызовом своего Bash: прямой потомок клиента, лидер своего сеанса и с приметой вызова (isCommand). Хуки, statusline
// и MCP-серверы идут под тем же клиентом, но приметы не имеют.
func (f *Finder) Inspect(d Denial) Origin {
	for try := 0; ; try++ {
		var o Origin
		err := f.inspect(&o, d)
		if err == nil {
			return o
		}
		var r *refusal
		known := errors.As(err, &r)
		if !known || !r.retry || try == 2 {
			o.Command, o.Scope, o.Why = nil, false, err.Error()
			o.Unknown = known && r.unknown
			return o
		}
		time.Sleep(inspectTry)
	}
}

func (f *Finder) inspect(o *Origin, d Denial) error {
	st, ok, err := f.statAt(d.PID, d.At)
	if err != nil {
		return unread("процесс не прочитан", err)
	}
	if !ok {
		return f.past(o, d)
	}
	o.Process = Process{PID: d.PID, Start: st.Start}
	err = f.live(o, o.Process)
	if protected[d.Comm] && d.Comm != st.Comm { // отказ — внутри exec: до него работала защищённая программа
		return bar(o, err, "отказ получил "+d.Comm+", запускавший "+st.Comm+", а не сама команда агента")
	}
	return err
}

// bar оставляет хозяина, но запрещает остановку.
func bar(o *Origin, err error, why string) error {
	var r *refusal
	if errors.As(err, &r) && r.unknown {
		return err
	}
	o.Ended = nil
	return &refusal{why: why, retry: r != nil && r.retry}
}

// past поднимается от вышедшего виновника по записям слежения до первого живого предка.
func (f *Finder) past(o *Origin, d Denial) error {
	barred := "" // защищённая программа среди вышедших: хозяина ищем, но не останавливаем
	if protected[d.Comm] {
		barred = d.Comm
	}
	pid, until := d.PID, d.At
	for range maxChain {
		if pid != d.PID { // виновник ещё не сверен, а этот — родитель сверенного
			o.Chain = append(o.Chain, pid)
		}
		p, err := f.exited(d, pid, until)
		if err != nil {
			return err
		}
		if pid == d.PID {
			o.Chain = append(o.Chain, pid)
		}
		if protected[p.Comm] {
			barred = p.Comm
		}
		parent, ok, err := f.survivor(p.Ppid, p.Born)
		if err != nil {
			return err
		}
		if !ok {
			pid, until = p.Ppid, p.Exited
			continue
		}
		client, err := f.isClient(p.Ppid, parent.Comm)
		if err != nil {
			return err
		}
		if client {
			err = f.ended(o, pid, p, Process{PID: p.Ppid, Start: parent.Start}, parent.Comm)
		} else {
			err = f.live(o, Process{PID: p.Ppid, Start: parent.Start})
		}
		if barred == "" {
			return err
		}
		return bar(o, err, "процесс завершился до обработки отказа; это "+barred+" или его потомок, а не сама команда агента")
	}
	return lost(false, "; слишком длинная цепочка предков")
}

// lost — хозяин вышедшего процесса не установлен.
func lost(retry bool, format string, args ...any) error {
	return &refusal{why: "процесс завершился до обработки отказа" + fmt.Sprintf(format, args...), retry: retry, unknown: true}
}

// exited — запись о вышедшем процессе: виновнике или его предке. Он должен быть жив в момент отказа и дожить до
// until — выхода своего потомка: иначе его pid успел занять другой процесс.
func (f *Finder) exited(d Denial, pid int, until time.Time) (track.Past, error) {
	if f.Past == nil {
		return track.Past{}, lost(false, ", слежения за процессами нет")
	}
	p, ok := f.Past(pid)
	switch {
	case !ok:
		return track.Past{}, lost(false, ", в слежении нет записи о pid %d", pid)
	case p.Exited.IsZero(): // событие выхода ещё в пути или потеряно
		return track.Past{}, lost(true, ", время выхода pid %d неизвестно", pid)
	case p.Born.IsZero() || p.Born.After(d.At.Add(bornSlack)) || p.Exited.Before(until.Add(-bornSlack)):
		return track.Past{}, lost(false, ", а по слежению pid %d в момент отказа мог занимать другой процесс", pid)
	}
	// Имя с отказом не сверяется: переход метки запрещают внутри exec, и отказ назван прежней программой (bash), а в
	// слежении уже новая (docker). Повтор pid за bornSlack невозможен: номеров четыре миллиона (pid_max).
	return p, nil
}

// survivor — родитель вышедшего процесса, если он жив; born — старт потомка: кто моложе, тот не родитель, а занял его pid.
func (f *Finder) survivor(pid int, born time.Time) (st proc.Stat, ok bool, err error) {
	if pid <= 1 {
		return proc.Stat{}, false, lost(false, "; он был оторван от клиента агента")
	}
	st, ok, err = f.statAt(pid, born)
	if err != nil {
		return proc.Stat{}, false, unread("процесс завершился до обработки отказа, его предок не прочитан", err)
	}
	if ok && st.Comm == "systemd" {
		return proc.Stat{}, false, lost(false, "; он был оторван от клиента агента")
	}
	return st, ok, nil
}

// ended — вышел сам корень команды pid: останавливать нечего, но хозяин известен.
func (f *Finder) ended(o *Origin, pid int, p track.Past, client Process, comm string) error {
	o.Chain = append(o.Chain, client.PID)
	if err := f.client(o, client, comm); err != nil {
		return err
	}
	o.Born, o.Ended = p.Born, &Ended{PID: pid, At: p.Exited}
	// Слежение хранит начало строки, и сама команда в него попадает не всегда: преамбулу claude за неё не выдаём.
	if comm == "claude" && strings.Contains(p.Args, "&& eval ") {
		o.Line, _ = bashLine(p.Args)
	}
	return refuse("команда завершилась до обработки отказа")
}

// live ищет команду от живого процесса p — виновника или его первого живого предка.
func (f *Finder) live(o *Origin, p Process) error {
	cg, err := f.cgroup(p.PID)
	if err != nil {
		return &refusal{why: "cgroup процесса не прочитана", err: err, retry: proc.Gone(err), unknown: true}
	}
	unit, kind := agentUnit(cg)
	if kind == unitOther {
		o.Place = filepath.Base(cg)
		return refuse("процесс не из cgroup агентов и бойцов (%s)", o.Place)
	}
	if kind != unitHeavy {
		o.Unit = unit
	}
	if kind != unitCommand {
		return f.chain(o, p)
	}
	if err := f.own(p.PID); err != nil {
		return err
	}
	line, err := f.line(p.PID)
	if err != nil { // для письма, остановке не мешает
		f.warn("командная строка", err)
	}
	return f.found(o, p, line, true)
}

// found записывает найденную команду.
func (f *Finder) found(o *Origin, root Process, line string, scope bool) error {
	born, err := f.born(root.Start)
	if err != nil {
		return err
	}
	o.Command, o.Born, o.Line, o.Scope = &root, born, line, scope
	return nil
}

// same читает процесс p заново; pid занят другим или освободился — отказ с причиной gone.
func (f *Finder) same(p Process, gone string) (proc.Stat, error) {
	st, err := proc.ReadStat(f.Root, p.PID)
	if proc.Gone(err) || err == nil && st.Start != p.Start {
		return proc.Stat{}, &refusal{why: gone, retry: true}
	}
	if err != nil {
		return proc.Stat{}, &refusal{why: fmt.Sprintf("stat pid %d", p.PID), err: err, retry: true}
	}
	return st, nil
}

const (
	whyChanged  = "предки процесса сменились при чтении"
	whyOrphaned = "процесс оторван от клиента агента: родитель завершился"
	whyStray    = "клиент %s не в cgroup агента или бойца, а выше него клиента агента нет"
)

// chain поднимается от from к клиенту агента.
func (f *Finder) chain(o *Origin, from Process) error {
	st, err := f.same(from, "процесс завершился до остановки")
	if err != nil {
		return err
	}
	client, err := f.isClient(from.PID, st.Comm)
	if err != nil {
		return err
	}
	stray := "" // клиент вне cgroup сессий и бойцов: настоящий выше, а этот — его потомок или подделка в песочнице
	if clients[st.Comm] && !client {
		stray = f.stray(o, from.PID, st.Comm)
	}
	if protected[st.Comm] && stray == "" {
		o.Chain = append(o.Chain, from.PID)
		if o.Gone() {
			return refuse("между процессом и клиентом агента работает %s", st.Comm)
		}
		return refuse("отказ получил сам %s, а не команда агента", st.Comm)
	}
	seen := []Process{from}
	child, childStat := from, st
	for range maxChain {
		o.Chain = append(o.Chain, child.PID)
		parentPID := childStat.Ppid
		if parentPID <= 1 {
			return orphaned(stray)
		}
		parent, err := proc.ReadStat(f.Root, parentPID)
		if proc.Gone(err) {
			return &refusal{why: whyChanged, retry: true}
		}
		if err != nil {
			return &refusal{why: fmt.Sprintf("stat pid %d", parentPID), err: err, retry: true}
		}
		client, err := f.isClient(parentPID, parent.Comm)
		if err != nil {
			return err
		}
		if client {
			o.Chain = append(o.Chain, parentPID)
			if err := f.unchanged(seen); err != nil {
				return err
			}
			return f.command(o, child, childStat, Process{PID: parentPID, Start: parent.Start}, parent)
		}
		if parent.Comm == "systemd" {
			return orphaned(stray)
		}
		switch {
		case clients[parent.Comm]:
			stray = f.stray(o, parentPID, parent.Comm)
		case protected[parent.Comm] && stray != "":
			return refuse(whyStray, stray)
		case protected[parent.Comm]:
			return refuse("между процессом и клиентом агента работает %s", parent.Comm)
		}
		child, childStat = Process{PID: parentPID, Start: parent.Start}, parent
		seen = append(seen, child)
	}
	return refuse("слишком длинная цепочка предков")
}

// unchanged — каждый процесс пройденной цепочки жив и тот же.
func (f *Finder) unchanged(seen []Process) error {
	for _, p := range seen {
		if _, err := f.same(p, whyChanged); err != nil {
			return err
		}
	}
	return nil
}

// orphaned — предки кончились; stray — клиент, который встретился по пути вне cgroup агентов.
func orphaned(stray string) error {
	if stray != "" {
		return refuse(whyStray, stray)
	}
	return refuse(whyOrphaned)
}

// stray запоминает, где работает клиент вне cgroup агентов: письму и серии это место заменит unit хозяина.
func (f *Finder) stray(o *Origin, pid int, comm string) string {
	if cg, err := f.cgroup(pid); err == nil {
		o.Place = filepath.Base(cg)
	}
	return comm
}

// isClient — процесс с именем клиента работает в unit сессии или бойца. Одного имени мало: песочницы запускают
// подставной claude внутри graft-heavy (отказ 23.12.2026 14:29).
func (f *Finder) isClient(pid int, comm string) (bool, error) {
	if !clients[comm] {
		return false, nil
	}
	_, kind, err := f.clientUnit(pid)
	return kind == unitSession || kind == unitFighter, err
}

func (f *Finder) clientUnit(pid int) (string, unitKind, error) {
	cg, err := f.cgroup(pid)
	if err != nil {
		return "", unitOther, &refusal{why: "cgroup клиента агента не прочитана", err: err, retry: proc.Gone(err)}
	}
	unit, kind := agentUnit(cg)
	return unit, kind, nil
}

// client записывает unit клиента агента, найденного isClient.
func (f *Finder) client(o *Origin, client Process, comm string) error {
	unit, kind, err := f.clientUnit(client.PID)
	if err != nil {
		return err
	}
	if kind != unitSession && kind != unitFighter {
		return &refusal{why: fmt.Sprintf(whyStray, comm), retry: true}
	}
	o.Unit, o.Place = unit, ""
	return nil
}

// command проверяет, что root — команда агента, и записывает её в o.
func (f *Finder) command(o *Origin, root Process, st proc.Stat, client Process, clientStat proc.Stat) error {
	if err := f.client(o, client, clientStat.Comm); err != nil {
		return err
	}
	if st.Sid != root.PID || clientStat.Sid == root.PID {
		return refuse("под %s это не отдельная команда, а его служебный процесс", clientStat.Comm)
	}
	line, ok, err := f.isCommand(root.PID, clientStat.Comm)
	if err != nil {
		return &refusal{why: "примета вызова Bash не прочитана", err: err}
	}
	if !ok {
		return refuse("под %s это не вызов Bash, а хук, MCP-сервер или другой служебный процесс", clientStat.Comm)
	}
	return f.found(o, root, line, false)
}

// isCommand — примета вызова Bash. У claude — командная строка: снимок оболочки подключается только в ней, у хуков,
// statusline и MCP его нет. У codex — CODEX_TOOL_CALL_ID в окружении: оно переживает exec последней команды, а хукам
// codex его не даёт. Проверено 22.12.2026 на живых claude 2.1.355 и codex 0.177.1.
func (f *Finder) isCommand(pid int, client string) (line string, ok bool, err error) {
	line, err = f.line(pid)
	if err != nil {
		return "", false, err
	}
	if client == "claude" {
		line, ok = bashLine(line)
		return line, ok, nil
	}
	env, err := os.ReadFile(filepath.Join(f.Root, strconv.Itoa(pid), "environ"))
	if err != nil {
		return "", false, fmt.Errorf("окружение pid %d: %w", pid, err)
	}
	for kv := range strings.SplitSeq(string(env), "\x00") {
		if strings.HasPrefix(kv, "CODEX_TOOL_CALL_ID=") {
			return line, true, nil
		}
	}
	return "", false, nil
}

// bashLine — текст команды из командной строки вызова Bash у claude: bash -c "source <снимок оболочки> … eval '…'".
// Обрезанная строка из слежения отдаётся без конца.
func bashLine(args string) (string, bool) {
	_, script, ok := strings.Cut(args, " -c source ")
	if !ok || strings.Contains(args[:len(args)-len(script)-len(" -c source ")], " ") {
		return "", false
	}
	snapshot, _, _ := strings.Cut(script, " ")
	if !strings.Contains(snapshot, "/.claude/shell-snapshots/snapshot-") {
		return "", false
	}
	_, body, ok := strings.Cut(script, "&& eval ")
	if !ok {
		return "source " + script, true
	}
	if i := strings.LastIndex(body, "< /dev/null"); i >= 0 {
		body = body[:i]
	}
	body = strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(body), "'"), "'")
	return strings.ReplaceAll(body, `'"'"'`, "'"), true
}

// line — командная строка через пробел.
func (f *Finder) line(pid int) (string, error) {
	raw, err := os.ReadFile(filepath.Join(f.Root, strconv.Itoa(pid), "cmdline"))
	if err != nil {
		return "", fmt.Errorf("командная строка pid %d: %w", pid, err)
	}
	return strings.ReplaceAll(strings.TrimRight(string(raw), "\x00"), "\x00", " "), nil
}

// own — процесс того же пользователя.
func (f *Finder) own(pid int) error {
	fi, err := os.Stat(filepath.Join(f.Root, strconv.Itoa(pid)))
	if err != nil {
		return fmt.Errorf("pid %d: %w", pid, err)
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); !ok || int(st.Uid) != f.UID {
		return fmt.Errorf("pid %d — процесс другого пользователя", pid)
	}
	return nil
}

type unitKind int

const (
	unitOther   unitKind = iota
	unitSession          // agent-<имя>-<pid>.scope
	unitFighter          // worker-job-*, worker-round-*, worker-io-<pid>.scope
	unitCommand          // worker-*-command.scope: весь unit — одна команда
	unitHeavy            // agents-graft.slice/graft-heavy-*.scope: тяжёлая часть команды агента
)

// agentUnit — unit агента в пути cgroup. Считается только лист под agents.slice.
func agentUnit(cgroup string) (string, unitKind) {
	parts := strings.Split(strings.Trim(cgroup, "/"), "/")
	i := slices.Index(parts, "agents.slice")
	if i < 0 || i+1 >= len(parts) {
		return "", unitOther
	}
	for _, unit := range parts[i+1:] {
		switch {
		case strings.HasSuffix(unit, ".slice"):
			continue
		case unitname.IsCommandScope(unit):
			return unit, unitCommand
		case Fighter(unit):
			return unit, unitFighter
		case proc.ParseUnitName(unit).Kind == proc.UnitGraftHeavy:
			return unit, unitHeavy
		}
		if proc.ParseUnitName(unit).Kind == proc.UnitAgentSession {
			return unit, unitSession
		}
		return "", unitOther
	}
	return "", unitOther
}

// Fighter — место работы бойца: его служба или scope задания, которое идёт в процессе worker (Ask).
func Fighter(unit string) bool { return len(unitname.FighterIDs(unit)) > 0 || Ask(unit) }

// Ask — worker-io-<pid>.scope: worker ask, run --fg или continue --fg. id задания в имени нет, его находят по pid.
func Ask(unit string) bool { return policy.WorkerScopePid(unit) > 0 }

var errRefused = errors.New("команда не остановлена")
