package selinux

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/aiseeq/akit/v2/proc"
	"golang.org/x/sys/unix"
)

const (
	clockTicks = 100                   // USER_HZ: в этих тиках /proc/<pid>/stat отдаёт время старта
	bornSlack  = 50 * time.Millisecond // тик старта, миллисекунды аудита и подстройка часов
	maxChain   = 128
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
	Command *Process // корень команды; nil — останавливать нельзя, причина в Why
	Line    string   // командная строка корня
	Scope   bool     // команда — весь Unit (worker-*-command.scope)
	Why     string
}

// Gone — процесс исчез до обработки отказа.
func (o Origin) Gone() bool { return o.Process.Start == "" }

// Finder ищет команду по живому /proc.
type Finder struct {
	Root   string                             // корень /proc
	UID    int                                // чьи процессы можно останавливать
	Boot   func() time.Time                   // время загрузки; nil — по часам ядра
	Cgroup func(pid int) (string, error)      // nil — из Root
	Freeze time.Duration                      // сколько держать дерево замороженным, добирая новых потомков; 0 — 200 мс
	stop   func(Process, time.Duration) error // nil — akit; подменяется в тестах
}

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

// bootTime — начало отсчёта времени старта процессов. btime из /proc/stat округлён до секунды, для сверки с
// отказом этого мало.
func (f *Finder) bootTime() time.Time {
	if f.Boot != nil {
		return f.Boot()
	}
	var ts unix.Timespec
	now := time.Now()
	if err := unix.ClockGettime(unix.CLOCK_BOOTTIME, &ts); err != nil {
		return now // все процессы окажутся моложе отказа: только письма
	}
	return now.Add(-time.Duration(ts.Nano()))
}

func (f *Finder) born(start string) (time.Time, error) {
	ticks, err := strconv.ParseInt(start, 10, 64)
	if err != nil {
		return time.Time{}, fmt.Errorf("время старта %q: %w", start, err)
	}
	return f.bootTime().Add(time.Duration(ticks) * (time.Second / clockTicks)), nil
}

// At — процесс, занимавший pid в момент at; ok = false — его уже нет или pid занял процесс моложе отказа.
func (f *Finder) At(pid int, at time.Time) (p Process, born time.Time, ok bool) {
	st, err := proc.ReadStat(f.Root, pid)
	if err != nil || dead(st) {
		return Process{}, time.Time{}, false
	}
	born, err = f.born(st.Start)
	if err != nil || born.After(at.Add(bornSlack)) {
		return Process{}, time.Time{}, false
	}
	return Process{PID: pid, Start: st.Start}, born, true
}

func dead(st proc.Stat) bool { return st.State == "Z" || st.State == "X" }

// Inspect находит unit и команду виновника. Команда — процесс, который клиент агента (claude, codex) запустил одним
// вызовом своего Bash: прямой потомок клиента, лидер своего сеанса и с приметой вызова (isCommand). Хуки, statusline
// и MCP-серверы идут под тем же клиентом, но приметы не имеют.
func (f *Finder) Inspect(d Denial) Origin {
	p, _, ok := f.At(d.PID, d.At)
	if !ok {
		return Origin{Why: "процесс завершился до обработки отказа"}
	}
	o := Origin{Process: p}
	cg, err := f.cgroup(d.PID)
	if err != nil {
		if proc.Gone(err) {
			return Origin{Why: "процесс завершился до обработки отказа"}
		}
		o.Why = "cgroup процесса не прочитана: " + err.Error()
		return o
	}
	unit, kind := agentUnit(cg)
	if kind == unitOther {
		o.Why = "процесс не из cgroup агентов и бойцов (" + filepath.Base(cg) + ")"
		return o
	}
	if kind != unitHeavy {
		o.Unit = unit
	}
	if kind == unitCommand {
		if err := f.own(d.PID); err != nil {
			o.Why = err.Error()
			return o
		}
		o.Scope, o.Command, o.Line = true, &Process{PID: p.PID, Start: p.Start}, f.line(p.PID)
		return o
	}
	for range 3 { // цепочка читается не разом: сменилась — ещё раз
		if f.chain(&o) {
			break
		}
	}
	if o.Command != nil {
		if o.Born, err = f.born(o.Command.Start); err != nil {
			o.Command, o.Why = nil, err.Error()
		}
	}
	return o
}

// chain поднимается от виновника к клиенту агента. false — цепочка менялась при чтении.
func (f *Finder) chain(o *Origin) bool {
	o.Command, o.Chain, o.Why = nil, nil, ""
	st, err := proc.ReadStat(f.Root, o.Process.PID)
	if err != nil || st.Start != o.Process.Start {
		o.Why = "процесс завершился до остановки"
		return true
	}
	if protected[st.Comm] {
		o.Chain, o.Why = []int{o.Process.PID}, "отказ получил сам "+st.Comm+", а не команда агента"
		return true
	}
	seen := []Process{o.Process}
	child, childStat := o.Process, st
	for range maxChain {
		o.Chain = append(o.Chain, child.PID)
		parentPID := childStat.Ppid
		if parentPID <= 1 {
			o.Why = "процесс оторван от клиента агента: родитель завершился"
			return true
		}
		parent, err := proc.ReadStat(f.Root, parentPID)
		if err != nil {
			o.Why = "предки процесса сменились при чтении"
			return false
		}
		if clients[parent.Comm] {
			o.Chain = append(o.Chain, parentPID)
			for _, p := range seen {
				if again, err := proc.ReadStat(f.Root, p.PID); err != nil || again.Start != p.Start {
					o.Why = "предки процесса сменились при чтении"
					return false
				}
			}
			f.command(o, child, childStat, Process{PID: parentPID, Start: parent.Start}, parent)
			return true
		}
		if parent.Comm == "systemd" {
			o.Why = "процесс оторван от клиента агента: родитель завершился"
			return true
		}
		if protected[parent.Comm] {
			o.Why = "между процессом и клиентом агента работает " + parent.Comm
			return true
		}
		child, childStat = Process{PID: parentPID, Start: parent.Start}, parent
		seen = append(seen, child)
	}
	o.Why = "слишком длинная цепочка предков"
	return true
}

// command проверяет, что root — команда агента, и записывает её в o.
func (f *Finder) command(o *Origin, root Process, st proc.Stat, client Process, clientStat proc.Stat) {
	cg, err := f.cgroup(client.PID)
	if err != nil {
		o.Why = "cgroup клиента агента не прочитана: " + err.Error()
		return
	}
	unit, kind := agentUnit(cg)
	if kind != unitSession && kind != unitFighter {
		o.Why = "клиент " + clientStat.Comm + " не в cgroup агента или бойца"
		return
	}
	o.Unit = unit
	if st.Sid != root.PID || clientStat.Sid == root.PID {
		o.Why = "под " + clientStat.Comm + " это не отдельная команда, а его служебный процесс"
		return
	}
	line, ok := f.isCommand(root.PID, clientStat.Comm)
	if !ok {
		o.Why = "под " + clientStat.Comm + " это не вызов Bash, а хук, MCP-сервер или другой служебный процесс"
		return
	}
	o.Command, o.Line = &root, line
}

// isCommand — примета вызова Bash. У claude — командная строка: снимок оболочки подключается только в ней, у хуков,
// statusline и MCP его нет. У codex — CODEX_TOOL_CALL_ID в окружении: оно переживает exec последней команды, а хукам
// codex его не даёт. Проверено 22.12.2026 на живых claude 2.1.355 и codex 0.177.1.
func (f *Finder) isCommand(pid int, client string) (string, bool) {
	raw, err := os.ReadFile(filepath.Join(f.Root, strconv.Itoa(pid), "cmdline"))
	if err != nil {
		return "", false
	}
	args := strings.Split(strings.TrimRight(string(raw), "\x00"), "\x00")
	if client == "claude" {
		if len(args) < 3 || args[1] != "-c" {
			return "", false
		}
		first, _, _ := strings.Cut(strings.TrimPrefix(args[2], "source "), " ")
		if !strings.HasPrefix(args[2], "source ") || !strings.Contains(first, "/.claude/shell-snapshots/snapshot-") {
			return "", false
		}
		if _, body, ok := strings.Cut(args[2], "&& eval "); ok {
			if i := strings.LastIndex(body, "< /dev/null"); i >= 0 {
				body = body[:i]
			}
			body = strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(body), "'"), "'")
			return strings.ReplaceAll(body, `'"'"'`, "'"), true
		}
		return args[2], true
	}
	env, err := os.ReadFile(filepath.Join(f.Root, strconv.Itoa(pid), "environ"))
	if err != nil {
		return "", false
	}
	for kv := range strings.SplitSeq(string(env), "\x00") {
		if strings.HasPrefix(kv, "CODEX_TOOL_CALL_ID=") {
			return strings.Join(args, " "), true
		}
	}
	return "", false
}

func (f *Finder) line(pid int) string {
	raw, err := os.ReadFile(filepath.Join(f.Root, strconv.Itoa(pid), "cmdline"))
	if err != nil {
		return ""
	}
	return strings.Join(strings.Split(strings.TrimRight(string(raw), "\x00"), "\x00"), " ")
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
	unitFighter          // worker-job-*, worker-round-*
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
		case strings.HasPrefix(unit, "worker-") && strings.HasSuffix(unit, "-command.scope"):
			return unit, unitCommand
		case strings.HasSuffix(unit, ".service") && (strings.HasPrefix(unit, "worker-job-") || strings.HasPrefix(unit, "worker-round-")):
			return unit, unitFighter
		case strings.HasPrefix(unit, "graft-heavy-") && strings.HasSuffix(unit, ".scope"):
			return unit, unitHeavy
		}
		if _, _, ok := proc.ScopeName(unit); ok {
			return unit, unitSession
		}
		return "", unitOther
	}
	return "", unitOther
}

// Fighter — unit бойца.
func Fighter(unit string) bool {
	return strings.HasSuffix(unit, ".service") && (strings.HasPrefix(unit, "worker-job-") || strings.HasPrefix(unit, "worker-round-"))
}

var errRefused = errors.New("команда не остановлена")
