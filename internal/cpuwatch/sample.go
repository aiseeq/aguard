// Package cpuwatch — перегрузка процессора и чья она (задание лида 27.10 по словам пользователя в транскрипте лида
// 2dc3ff44: «"Почему aguard молчал. Нагрузку на процессор он не отслеживает." - ну здрасьте. А кто кроме него
// отслеживать то её будет?»). Мера — две системные цифры, своя выборка не строится (пользователь 27.10 23:43:07 CET,
// 2dc3ff44:3077: «Зачем делать свою копию LA, когда в системе уже есть LA?»; 28.10 00:02:45 CET, 2dc3ff44:3539:
// «я всегда использовал только эти 2 цифры: моментальный и минутный»; ~/.claude/decisions.md load-measure):
// перегружена — load average за минуту не меньше потоков машины, длительность — сколько замеров подряд это держится;
// готовые к работе задачи в момент замера дают снимок, чья она, и серию не начинают и не рвут.
//
// Раз в интервал — load average и готовые задачи. В перегрузку — ещё и снимок готовых потоков (состояние R) с
// процессом, cgroup и окружением. Владелец потока — мастер: сессия по scope cl или CLAUDE_PID, боец worker по своему
// unit и job.json, ферма llmark по scope farm-*, на PC — ещё и по SSH_CONNECTION до ssh на ноуте. Перегрузка подряд
// дольше after — письмо мастерам, чьих задач больше всего, и сводка лиду; пока длится — не чаще раза в repeat. Ничего
// не снимает и не понижает (пользователь 22.10 про ферму: «зря ты дал задание ослабить задачи. Надо было разобраться
// почему такие задачи вызывают тормоза»).
package cpuwatch

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/aiseeq/akit/pressure"
	"github.com/aiseeq/akit/proc"
)

// Task — готовые к работе потоки одного процесса в замере.
type Task struct {
	Pid        int
	N          int    // потоков в состоянии R
	Comm       string // имя процесса
	Cgroup     string // путь cgroup v2
	Cwd        string // рабочий каталог процесса; в удалённом снимке PC
	GraftKind  string // вид задачи из $XDG_RUNTIME_DIR/graft/heavy/<scope> на PC
	RemoteRepo string // имя репозитория, найденного по cwd процесса на PC
	Claude     int    // CLAUDE_PID из окружения: сессия Claude Code, под которой он запущен
	SSH        string // SSH_CONNECTION из окружения: «адрес порт адрес порт» клиента и сервера
	Remote     *RemoteStats
}

// RemoteStats — лёгкие метрики процесса PC, добавляемые только к уже попавшим в снимок задачам.
type RemoteStats struct {
	Start        int64
	CPU          float64
	Age          time.Duration
	Rchar, Wchar int64
	IOKnown      bool
	Cmdline      string
}

// RemoteProcesses converts parsed PC task rows to the same process shape used by the local spinner search.
func RemoteProcesses(tasks []Task, now time.Time) []Process {
	ps := make([]Process, 0, len(tasks))
	for i := range tasks {
		t := &tasks[i]
		if t.Remote == nil {
			continue
		}
		r := t.Remote
		ps = append(ps, Process{Task: *t, Start: r.Start, CPU: r.CPU, Age: r.Age, StartedAt: now.Add(-r.Age),
			Rchar: r.Rchar, Wchar: r.Wchar, IOKnown: r.IOKnown, Cmdline: r.Cmdline})
	}
	return ps
}

// Process — лёгкий снимок живого процесса для поиска долгих занятых процессов.
type Process struct {
	Task
	Start        int64
	StartedAt    time.Time
	Age          time.Duration
	CPU          float64
	ChildCPU     float64
	Rchar, Wchar int64
	IOKnown      bool
	Cmdline      string
}

var (
	errProcessGone = errors.New("процесс завершился во время чтения")
	errPIDReused   = errors.New("pid переиспользован")
)

// IsTransientProcessError определяет обычные гонки /proc и запрет доступа.
func IsTransientProcessError(err error) bool {
	return proc.Gone(err) || errors.Is(err, fs.ErrPermission) || errors.Is(err, errProcessGone) || errors.Is(err, errPIDReused)
}

func skipUnreadableStat(err error) bool { return proc.Gone(err) || errors.Is(err, fs.ErrPermission) }

// ReadProcessStats читает только stat: по одному файлу на PID; время загрузки читает один раз.
func ReadProcessStats(procRoot string, now time.Time) ([]Process, error) {
	boot, err := proc.BootTime(procRoot)
	if err != nil {
		return nil, fmt.Errorf("время загрузки: %w", err)
	}
	ents, err := os.ReadDir(procRoot)
	if err != nil {
		return nil, fmt.Errorf("процессы: %w", err)
	}
	var out []Process
	var errs []error
	for _, e := range ents {
		if !isPid(e.Name()) {
			continue
		}
		q, ok, err := readProcessStat(filepath.Join(procRoot, e.Name()), boot, now)
		if err != nil {
			errs = append(errs, fmt.Errorf("процесс %s: %w", e.Name(), err))
			continue
		}
		if ok {
			out = append(out, q)
		}
	}
	return out, errors.Join(errs...)
}

func readProcessStat(dir string, boot, now time.Time) (Process, bool, error) {
	stat, err := os.ReadFile(filepath.Join(dir, "stat"))
	if err != nil {
		if skipUnreadableStat(err) {
			return Process{}, false, nil
		}
		return Process{}, false, fmt.Errorf("чтение stat: %w", err)
	}
	parsed, err := proc.ParseStat(string(stat))
	if err != nil {
		return Process{}, false, fmt.Errorf("разбор stat: %w", err)
	}
	i := strings.LastIndexByte(string(stat), ')')
	f := strings.Fields(string(stat[i+1:]))
	// akit уже разобрал общие поля; CPU поля читаем из stat: utime/stime — 14/15,
	// cutime/cstime — 16/17.
	ut, e1 := strconv.ParseFloat(f[11], 64)
	st, e2 := strconv.ParseFloat(f[12], 64)
	cut, e3 := strconv.ParseFloat(f[13], 64)
	cst, e4 := strconv.ParseFloat(f[14], 64)
	start, e5 := strconv.ParseInt(parsed.Start, 10, 64)
	pid, e6 := strconv.Atoi(filepath.Base(dir))
	if e1 != nil || e2 != nil || e3 != nil || e4 != nil || e5 != nil || e6 != nil {
		return Process{}, false, errors.New("неверные поля stat")
	}
	started := boot.Add(time.Duration(start) * time.Second / 100)
	p := Process{Task: Task{Pid: pid, Comm: parsed.Comm}, Start: start, StartedAt: started, Age: now.Sub(started), CPU: (ut + st) / 100, ChildCPU: (cut + cst) / 100}
	return p, true, nil
}

// ReadProcessIO сверяет время старта и читает IO до командной строки и владельца.
func ReadProcessIO(procRoot string, p *Process) error {
	dir := filepath.Join(procRoot, strconv.Itoa(p.Pid))
	stat, err := os.ReadFile(filepath.Join(dir, "stat"))
	if err != nil {
		return fmt.Errorf("проверка времени старта: %w", err)
	}
	start, err := parseProcessStart(stat)
	if err != nil {
		return err
	}
	if start != p.Start {
		return fmt.Errorf("%w: %d", errPIDReused, p.Pid)
	}
	b, err := os.ReadFile(filepath.Join(dir, "io"))
	if err != nil {
		return fmt.Errorf("чтение io: %w", err)
	}
	if p.Rchar, p.Wchar, err = parseProcIO(b); err != nil {
		return err
	}
	p.IOKnown = true
	return nil
}

// ReadProcessOwner читает команду и владельца только после прохождения порогов возраста, CPU и IO.
func ReadProcessOwner(procRoot string, p *Process) error {
	dir := filepath.Join(procRoot, strconv.Itoa(p.Pid))
	if b, e := candidateProcFile(filepath.Join(dir, "cgroup")); e != nil {
		return fmt.Errorf("cgroup: %w", e)
	} else if b != nil {
		p.Cgroup = proc.ParseCgroup(string(b))
	}
	if b, e := candidateProcFile(filepath.Join(dir, "environ")); e != nil {
		return fmt.Errorf("environ: %w", e)
	} else if b != nil {
		claude, ssh, err := parseEnviron(b)
		if err != nil {
			return err
		}
		p.Claude, p.SSH = claude, ssh
	}
	if b, e := candidateProcFile(filepath.Join(dir, "cmdline")); e != nil {
		return fmt.Errorf("cmdline: %w", e)
	} else if b != nil {
		p.Cmdline = strings.TrimSpace(strings.ReplaceAll(strings.ReplaceAll(string(b), "\x00", " "), "\n", " "))
	}
	return nil
}

func candidateProcFile(path string) ([]byte, error) {
	b, err := os.ReadFile(path)
	if proc.Gone(err) {
		return nil, fmt.Errorf("%w до чтения %s", errProcessGone, filepath.Base(path))
	}
	if errors.Is(err, fs.ErrPermission) {
		return nil, nil
	}
	return b, err
}

func parseProcessStart(stat []byte) (int64, error) {
	parsed, err := proc.ParseStat(string(stat))
	if err != nil {
		return 0, fmt.Errorf("разбор времени старта из stat: %w", err)
	}
	start, err := strconv.ParseInt(parsed.Start, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("starttime: %w", err)
	}
	return start, nil
}

func parseProcIO(b []byte) (int64, int64, error) {
	var read, written int64
	hasRead, hasWritten := false, false
	for line := range strings.SplitSeq(string(b), "\n") {
		key, value, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		n, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
		if err != nil {
			return 0, 0, fmt.Errorf("счётчик %s: %w", key, err)
		}
		switch key {
		case "rchar":
			read, hasRead = n, true
		case "wchar":
			written, hasWritten = n, true
		}
	}
	if !hasRead || !hasWritten {
		return 0, 0, errors.New("нет rchar или wchar")
	}
	return read, written, nil
}

// Sample — замер машины: load average, готовые к работе задачи в момент замера (procs_running без себя), потоки машины
// и, при высоком load average за минуту, готовые потоки по процессам.
type Sample struct {
	At          time.Time
	Load        pressure.LoadAvg
	Runnable    int
	Threads     int
	Tasks       []Task
	Processes   []Process
	CPULoads    []Load // доли владельцев по usage_usec за предыдущий фактический интервал
	CPUTracking bool
	CPUInterval float64
}

// Over — машина перегружена для наблюдения серии: load average за минуту не меньше числа потоков. Мгновенное число
// готовых задач сохраняется для снимка владельцев и письма, но не начинает и не прерывает серию.
func (s *Sample) Over() bool {
	return s.Threads > 0 && s.Load.Avg1 >= float64(s.Threads)
}

// ReadLoad — load average, готовые задачи и потоки машины procRoot (/proc или папка снятых по ssh файлов).
func (s *Sample) ReadLoad(procRoot string) error {
	la, err := pressure.ReadLoadAvg(procRoot)
	if err != nil {
		return fmt.Errorf("load average: %w", err)
	}
	stat, err := os.ReadFile(filepath.Join(procRoot, "stat"))
	if err != nil {
		return fmt.Errorf("готовые задачи и потоки машины: %w", err)
	}
	runnable, threads, err := pressure.ParseStat(string(stat))
	if err != nil {
		return fmt.Errorf("готовые задачи и потоки машины: %w", err)
	}
	s.Load, s.Runnable, s.Threads = la, runnable, threads
	return nil
}

// ReadTasks — готовые к работе потоки всех процессов procRoot. Процесс, ушедший во время чтения, пропускается;
// окружение и cgroup чужих процессов не читаются — у них остаётся то, что прочиталось.
func ReadTasks(procRoot string) ([]Task, error) {
	ents, err := os.ReadDir(procRoot)
	if err != nil {
		return nil, fmt.Errorf("процессы: %w", err)
	}
	var out []Task
	var errs []error
	for _, e := range ents {
		if !isPid(e.Name()) {
			continue
		}
		t, err := readTask(filepath.Join(procRoot, e.Name()))
		if err != nil {
			errs = append(errs, err)
		}
		if t != nil {
			out = append(out, *t)
		}
	}
	return out, errors.Join(errs...)
}

// readTask — готовые потоки процесса dir; нет готовых или процесс ушёл — nil.
func readTask(dir string) (*Task, error) {
	n, err := runnable(filepath.Join(dir, "task"))
	if err != nil || n == 0 {
		return nil, err
	}
	comm, err := readProc(filepath.Join(dir, "comm"))
	if err != nil || comm == nil {
		return nil, err
	}
	pid, err := strconv.Atoi(filepath.Base(dir))
	if err != nil {
		return nil, fmt.Errorf("pid %s: %w", dir, err)
	}
	t := &Task{Pid: pid, N: n, Comm: strings.TrimSpace(string(comm))}
	cg, err := readProc(filepath.Join(dir, "cgroup"))
	if err != nil {
		return t, err
	}
	t.Cgroup = proc.ParseCgroup(string(cg))
	env, err := readProc(filepath.Join(dir, "environ"))
	if err != nil {
		return t, err
	}
	t.Claude, t.SSH, err = parseEnviron(env)
	return t, err
}

// readProc — файл процесса. Процесс ушёл или он чужой (окружение чужого uid не читается) — nil без ошибки: в замере
// у него остаётся прочитанное.
func readProc(path string) ([]byte, error) {
	b, err := os.ReadFile(path)
	if proc.Gone(err) || errors.Is(err, fs.ErrPermission) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("процесс: %w", err)
	}
	return b, nil
}

func isPid(name string) bool {
	if name == "" || name[0] == '0' {
		return false
	}
	for i := range len(name) {
		if name[i] < '0' || name[i] > '9' {
			return false
		}
	}
	return true
}

// runnable — сколько потоков процесса в состоянии R (поле после последней «)» в task/<tid>/stat). Процесс или поток
// ушёл во время чтения — их потоки не считаются.
func runnable(taskDir string) (int, error) {
	ents, err := os.ReadDir(taskDir)
	if proc.Gone(err) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("потоки: %w", err)
	}
	n := 0
	for _, e := range ents {
		b, err := readProc(filepath.Join(taskDir, e.Name(), "stat"))
		if err != nil {
			return n, err
		}
		if i := bytes.LastIndexByte(b, ')'); i >= 0 && i+2 < len(b) && b[i+2] == 'R' {
			n++
		}
	}
	return n, nil
}

// parseEnviron — CLAUDE_PID и SSH_CONNECTION из окружения процесса.
func parseEnviron(b []byte) (claude int, ssh string, err error) {
	for kv := range bytes.SplitSeq(b, []byte{0}) {
		if v, ok := bytes.CutPrefix(kv, []byte("CLAUDE_PID=")); ok {
			if claude, err = claudePid(string(v)); err != nil {
				return 0, "", err
			}
		}
		if v, ok := bytes.CutPrefix(kv, []byte("SSH_CONNECTION=")); ok {
			ssh = string(v)
		}
	}
	return claude, ssh, nil
}

// claudePid — значение CLAUDE_PID; пусто — 0.
func claudePid(s string) (int, error) {
	if s == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		return 0, fmt.Errorf("CLAUDE_PID %q: %w", s, err)
	}
	return n, nil
}

// remoteFiles — файлы /proc, которые читает ReadLoad: их RemoteScript отдаёт как есть.
var remoteFiles = []string{"stat", "loadavg"}

var remoteUnderloadFiles = []string{"underload/core_cpus_list", "underload/locks", "underload/tickets", "underload/pressure.yaml", "underload/quiet-until", "underload/half-until"}

// RemoteScript — замер чужой машины одним вызовом ssh: файлы ReadLoad разделами «##<файл>», а с аргументом tasks
// (`sh -s tasks`) — ещё и готовые потоки и метрики процесса построчно. Аргументы ограничены 300 байтами.
// Разбирает ParseRemote.
const RemoteScript = `for f in stat loadavg; do echo "##$f"; cat /proc/$f; done
echo '##underload/v2'
python3 - <<'PY'
import base64, glob, os

def emit(name, status, data=b''):
    print(name + '\t' + status + '\t' + base64.b64encode(data).decode('ascii'))

def read(name, path, optional=False):
    try:
        with open(path, 'rb') as f:
            data = f.read()
    except FileNotFoundError:
        emit(name, 'ABSENT' if optional else 'ERROR')
    except OSError:
        emit(name, 'ERROR')
    else:
        emit(name, 'OK', data)

cores = []
try:
    for path in sorted(glob.glob('/sys/devices/system/cpu/cpu[0-9]*/topology/core_cpus_list')):
        with open(path, 'rb') as f:
            cores.append(f.read())
except OSError:
    cores = None
emit('core_cpus_list', 'OK' if cores else 'ERROR', b''.join(cores or []))
read('locks', '/proc/locks')
try:
    qdir = os.path.join(os.environ['HOME'], '.cache', 'graft')
    names = sorted(n for n in os.listdir(qdir) if n.startswith('load.lock.queue.') and n.endswith('.lticket'))
    tickets = []
    for name in names:
        st = os.stat(os.path.join(qdir, name))
        tickets.append(str(st.st_ino) + '\t' + name + '\n')
    emit('tickets', 'OK', ''.join(tickets).encode())
except OSError:
    emit('tickets', 'ERROR')
config = os.environ.get('XDG_CONFIG_HOME') or os.path.join(os.environ['HOME'], '.config')
state = os.environ.get('XDG_STATE_HOME') or os.path.join(os.environ['HOME'], '.local', 'state')
read('pressure.yaml', os.path.join(config, 'akit', 'pressure.yaml'), True)
read('quiet-until', os.path.join(state, 'akit', 'quiet-until'), True)
read('half-until', os.path.join(state, 'akit', 'half-until'), True)
PY
echo '##tasks'
[ "$1" = tasks ] && hz=$(getconf CLK_TCK 2>/dev/null) && [ -n "$hz" ] || hz=100
[ "$1" = tasks ] && up=$(cut -d' ' -f1 /proc/uptime 2>/dev/null)
[ "$1" = tasks ] && grep -l ') R ' /proc/[0-9]*/task/[0-9]*/stat 2>/dev/null | cut -d/ -f3 | sort | uniq -c | while read -r n p; do
	c=$(tr '\t\n' '  ' </proc/$p/comm 2>/dev/null) || continue
	c=${c% }
	g=$(sed -n 's/^0:://p' /proc/$p/cgroup 2>/dev/null)
	e=$(tr '\0' '\n' </proc/$p/environ 2>/dev/null)
	cl=$(printf '%s\n' "$e" | sed -n 's/^CLAUDE_PID=//p')
	ss=$(printf '%s\n' "$e" | sed -n 's/^SSH_CONNECTION=//p')
	st=$(cat /proc/$p/stat 2>/dev/null) || continue
	x=${st##*) }
	set -- $x
	ut=${12}; sy=${13}; start=${20}
	age=$(awk -v u="$up" -v s="$start" -v h="$hz" 'BEGIN {printf "%.3f", u-s/h}')
	cpu=$(awk -v u="$ut" -v s="$sy" -v h="$hz" 'BEGIN {printf "%.3f", (u+s)/h}')
	r=; w=; io=$(cat /proc/$p/io 2>/dev/null) && { r=$(printf '%s\n' "$io" | sed -n 's/^rchar:[[:space:]]*//p'); w=$(printf '%s\n' "$io" | sed -n 's/^wchar:[[:space:]]*//p'); }
	cmd=$(head -c 300 /proc/$p/cmdline 2>/dev/null | tr '\000\t\n' '   ')
	cwd=; cwdout=; kind=; repo=; repoout=; scope=
	rest=${g#/}
	while [ -n "$rest" ]; do
		part=${rest%%/*}
		case "$part" in graft-heavy-*.scope) id=${part#graft-heavy-}; id=${id%.scope}; case "$id" in ''|*[!0-9]*) ;; *[1-9]*) scope=$part; break ;; esac ;; esac
		[ "$rest" = "$part" ] && break
		rest=${rest#*/}
	done
	if [ -n "$scope" ]; then
		cwd=$(readlink -n /proc/$p/cwd 2>/dev/null)
		if [ -n "$XDG_RUNTIME_DIR" ] && [ -n "$scope" ]; then kind=$(cat "$XDG_RUNTIME_DIR/graft/heavy/$scope" 2>/dev/null | tr '\t\n' '  '); fi
		if [ -n "$cwd" ]; then
			case "$cwd" in "$HOME"/.cache/worktrees/*) rest=${cwd#"$HOME"/.cache/worktrees/}; repo=${rest%%/*} ;; *) d=$cwd; while [ "$d" != / ] && [ ! -e "$d/.git" ]; do d=${d%/*}; [ -n "$d" ] || d=/; done; [ -e "$d/.git" ] && repo=${d##*/} ;;
			esac
		fi
		cwdout=$(printf '%s' "$cwd" | tr '\t\n' '  ')
		repoout=$(printf '%s' "$repo" | tr '\t\n' '  ')
	fi
	printf '%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n' "$n" "$p" "$c" "$g" "$cl" "$ss" "$start" "$cpu" "$age" "$r" "$w" "$cmd" "$cwdout" "$kind" "$repoout"
done
echo '##end'
`

var remoteUnderloadV2Names = []string{"core_cpus_list", "locks", "tickets", "pressure.yaml", "quiet-until", "half-until"}

// ParseRemote разбирает вывод RemoteScript: файлы кладёт в root (по нему читает ReadLoad), готовые потоки
// возвращает. Нет отдельной строки ##end — вывод оборван: ошибка.
func ParseRemote(raw []byte, root string) ([]Task, error) {
	return ParseRemoteWithWarning(raw, root, nil)
}

// ParseRemoteWithWarning reports failures to persist the optional underload error state.
func ParseRemoteWithWarning(raw []byte, root string, warn func(string, ...any)) ([]Task, error) {
	files, rest, ok := bytes.Cut(raw, []byte("##tasks\n"))
	if !ok {
		return nil, errors.New("замер: нет раздела ##tasks")
	}
	marker := []byte("\n##end\n")
	end := -1
	if bytes.Equal(rest, []byte("##end\n")) {
		end = 0
	} else if bytes.HasSuffix(rest, marker) {
		end = len(rest) - len(marker) + 1
	}
	if end < 0 {
		return nil, errors.New("замер оборван: нет ##end")
	}
	tasks := rest[:end]
	remaining, err := parseRemoteBaseFiles(files, root)
	if err != nil {
		return nil, err
	}
	parsedTasks, err := parseRemoteTasks(tasks)
	if err != nil {
		return nil, err
	}
	// Недогрузка факультативна для Over: ошибки её разделов сохраняем отдельно.
	if err := parseRemoteUnderloadFiles(remaining, root); err != nil {
		if writeErr := os.WriteFile(filepath.Join(root, ".underload-sample-error"), []byte(err.Error()+"\n"), 0o600); writeErr != nil {
			if warn != nil {
				warn("не удалось сохранить ошибку замера недогрузки", "err", writeErr)
			}
		}
	} else {
		if removeErr := os.Remove(filepath.Join(root, ".underload-sample-error")); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
			if warn != nil {
				warn("не удалось удалить старую ошибку замера недогрузки", "err", removeErr)
			}
		}
	}
	return parsedTasks, nil
}

func parseRemoteBaseFiles(files []byte, root string) ([]byte, error) {
	for i, name := range remoteFiles {
		head := []byte("##" + name + "\n")
		if !bytes.HasPrefix(files, head) {
			return nil, fmt.Errorf("замер: нет раздела ##%s", name)
		}
		body := files[len(head):]
		end := len(body)
		if i+1 < len(remoteFiles) {
			if end = bytes.Index(body, []byte("##"+remoteFiles[i+1]+"\n")); end < 0 {
				return nil, fmt.Errorf("замер: нет раздела ##%s", remoteFiles[i+1])
			}
		} else if end = bytes.Index(body, []byte("##underload/v2\n")); end < 0 {
			if old := bytes.Index(body, []byte("##"+remoteUnderloadFiles[0]+"\n")); old >= 0 {
				end = old
			} else {
				// A sample without optional underload sections ends its file list after loadavg.
				end = len(body)
			}
		}
		p := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			return nil, fmt.Errorf("замер: %w", err)
		}
		if err := os.WriteFile(p, body[:end], 0o600); err != nil {
			return nil, fmt.Errorf("замер: %w", err)
		}
		files = body[end:]
	}
	return files, nil
}

func parseRemoteUnderloadFiles(files []byte, root string) error {
	if bytes.HasPrefix(files, []byte("##underload/v2\n")) {
		return parseRemoteUnderloadV2(files, root)
	}
	for _, name := range append(slices.Clone(remoteUnderloadFiles), "underload/sample_error") {
		if err := os.Remove(filepath.Join(root, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("clear old underload section %s: %w", name, err)
		}
	}
	setError := func(reason string) error {
		return errors.New(reason)
	}
	for i, name := range remoteUnderloadFiles {
		head := []byte("##" + name + "\n")
		if !bytes.HasPrefix(files, head) {
			return setError("missing section " + name)
		}
		body := files[len(head):]
		var end int
		if i+1 < len(remoteUnderloadFiles) {
			if end = bytes.Index(body, []byte("##"+remoteUnderloadFiles[i+1]+"\n")); end < 0 {
				return setError("missing section " + remoteUnderloadFiles[i+1])
			}
		} else {
			end = len(body) // tasks was split out before parsing the file sections
		}
		path := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return fmt.Errorf("замер: %w", err)
		}
		content := body[:end]
		for line := range strings.SplitSeq(string(content), "\n") {
			if strings.HasPrefix(line, "##ERROR") {
				return setError(name + ": " + line)
			}
		}
		if bytes.Equal(content, []byte("##ABSENT\n")) && (name == "underload/quiet-until" || name == "underload/half-until" || name == "underload/pressure.yaml") {
			if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("замер: удалить отсутствующий раздел %s: %w", name, err)
			}
		} else if err := os.WriteFile(path, content, 0o600); err != nil {
			return fmt.Errorf("замер: %w", err)
		}
		files = body[end:]
	}
	return nil
}

func parseRemoteUnderloadV2(files []byte, root string) error {
	const header = "##underload/v2\n"
	body := files[len(header):]
	if err := os.Remove(filepath.Join(root, "underload", "sample_error")); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("clear legacy underload status: %w", err)
	}
	if end := bytes.Index(body, []byte("##tasks\n")); end >= 0 {
		body = body[:end]
	}
	records, err := parseRemoteUnderloadV2Records(body)
	if err != nil {
		return err
	}
	for _, name := range remoteUnderloadV2Names {
		path := filepath.Join(root, "underload", name)
		record := records[name]
		switch record.status {
		case "OK":
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				return fmt.Errorf("store underload section %s: %w", name, err)
			}
			if err := os.WriteFile(path, record.data, 0o600); err != nil {
				return fmt.Errorf("store underload section %s: %w", name, err)
			}
		case "ABSENT":
			if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("clear absent underload section %s: %w", name, err)
			}
		}
	}
	return nil
}

type remoteUnderloadV2Record struct {
	status string
	data   []byte
}

func parseRemoteUnderloadV2Records(body []byte) (map[string]remoteUnderloadV2Record, error) {
	records := make(map[string]remoteUnderloadV2Record, len(remoteUnderloadV2Names))
	for line := range strings.SplitSeq(strings.TrimSuffix(string(body), "\n"), "\n") {
		if line == "" {
			continue
		}
		fields := strings.Split(line, "\t")
		if len(fields) != 3 {
			return nil, fmt.Errorf("invalid underload record %q", line)
		}
		name := fields[0]
		if !slices.Contains(remoteUnderloadV2Names, name) {
			return nil, fmt.Errorf("unknown underload section %q", name)
		}
		if _, exists := records[name]; exists {
			return nil, fmt.Errorf("duplicate underload section %q", name)
		}
		record := remoteUnderloadV2Record{status: fields[1]}
		switch fields[1] {
		case "OK":
			data, err := base64.StdEncoding.DecodeString(fields[2])
			if err != nil {
				return nil, fmt.Errorf("decode underload section %s: %w", name, err)
			}
			record.data = data
		case "ABSENT":
			if name != "pressure.yaml" && name != "quiet-until" && name != "half-until" {
				return nil, fmt.Errorf("required underload section %s absent", name)
			}
		case "ERROR":
			return nil, fmt.Errorf("remote underload section %s read failed", name)
		default:
			return nil, fmt.Errorf("invalid underload status %q", fields[1])
		}
		records[name] = record
	}
	for _, name := range remoteUnderloadV2Names {
		if _, ok := records[name]; !ok {
			return nil, fmt.Errorf("missing underload section %s", name)
		}
	}
	return records, nil
}

func parseRemoteTasks(tasks []byte) ([]Task, error) {
	var out []Task
	for l := range strings.SplitSeq(strings.TrimSuffix(string(tasks), "\n"), "\n") {
		if l == "" {
			continue
		}
		t, err := parseRemoteTask(l)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	slices.SortFunc(out, func(a, b Task) int { return a.Pid - b.Pid })
	return out, nil
}

func parseRemoteTask(line string) (Task, error) {
	f := strings.Split(line, "\t")
	if len(f) != 15 {
		return Task{}, fmt.Errorf("замер: строка %q", line)
	}
	var t Task
	var err error
	if t.N, err = strconv.Atoi(f[0]); err != nil {
		return Task{}, fmt.Errorf("замер: %q: %w", line, err)
	}
	if t.Pid, err = strconv.Atoi(f[1]); err != nil {
		return Task{}, fmt.Errorf("замер: %q: %w", line, err)
	}
	t.Comm, t.Cgroup, t.SSH = f[2], f[3], f[5]
	t.Cwd, t.GraftKind, t.RemoteRepo = f[12], strings.TrimSpace(f[13]), strings.TrimSpace(f[14])
	if t.Claude, err = claudePid(f[4]); err != nil {
		return Task{}, fmt.Errorf("замер: %q: %w", line, err)
	}
	var start int64
	var cpu, age float64
	if start, err = strconv.ParseInt(f[6], 10, 64); err != nil {
		return Task{}, fmt.Errorf("замер: %q: %w", line, err)
	}
	if cpu, err = strconv.ParseFloat(f[7], 64); err != nil {
		return Task{}, fmt.Errorf("замер: %q: %w", line, err)
	}
	if age, err = strconv.ParseFloat(f[8], 64); err != nil {
		return Task{}, fmt.Errorf("замер: %q: %w", line, err)
	}
	r := &RemoteStats{Start: start, CPU: cpu, Age: time.Duration(age * float64(time.Second)), Cmdline: f[11]}
	if f[9] != "" && f[10] != "" {
		if r.Rchar, err = strconv.ParseInt(f[9], 10, 64); err != nil {
			return Task{}, fmt.Errorf("замер: %q: %w", line, err)
		}
		if r.Wchar, err = strconv.ParseInt(f[10], 10, 64); err != nil {
			return Task{}, fmt.Errorf("замер: %q: %w", line, err)
		}
		r.IOKnown = true
	}
	t.Remote = r
	return t, nil
}
