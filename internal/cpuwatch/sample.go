// Package cpuwatch — перегрузка процессора и чья она (задание лида 27.10 по словам пользователя в транскрипте лида
// 2dc3ff44: «"Почему aguard молчал. Нагрузку на процессор он не отслеживает." - ну здрасьте. А кто кроме него
// отслеживать то её будет?»). Мера — две системные цифры, своя выборка не строится (пользователь 27.10 23:43:07 CET,
// 2dc3ff44:3077: «Зачем делать свою копию LA, когда в системе уже есть LA?»; 28.10 00:02:45 CET, 2dc3ff44:3539:
// «я всегда использовал только эти 2 цифры: моментальный и минутный»; ~/.claude/decisions.md load-measure):
// перегружена — load average за минуту выше числа потоков, умноженного на настроенный коэффициент;
// длительность — сколько замеров подряд это держится;
// готовые к работе задачи в момент замера дают снимок, чья она, и серию не начинают и не рвут.
//
// Раз в интервал — load average и готовые задачи. В перегрузку — ещё и снимок готовых потоков (состояние R) с
// процессом, cgroup и окружением. Владелец потока — мастер: сессия по scope cl или CLAUDE_PID, боец worker по своему
// unit и job.json, ферма llmark по scope farm-*, на PC — ещё и по SSH_CONNECTION до ssh на ноуте. Перегрузка выше
// настроенного порога — сигнал с первого замера, мастерам по доле и всегда сводка лиду; каждому
// адресату один раз за эпизод.
// Repeat сдерживает дребезг между эпизодами. Ничего
// не снимает и не понижает (пользователь 22.10 про ферму: «зря ты дал задание ослабить задачи. Надо было разобраться
// почему такие задачи вызывают тормоза»).
package cpuwatch

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/aiseeq/aguard/internal/unitname"
	"github.com/aiseeq/akit/v2/pressure"
	"github.com/aiseeq/akit/v2/proc"
)

// Task — готовые к работе потоки одного процесса в замере.
type Task struct {
	Pid         int
	N           int    // потоков в состоянии R
	Comm        string // имя процесса
	Cgroup      string // путь cgroup v2
	Cwd         string // рабочий каталог процесса; в удалённом снимке PC
	GraftKind   string // вид задачи из $XDG_RUNTIME_DIR/graft/heavy/<scope> на PC
	RemoteRoot  string // корень ближайшего репозитория на PC
	RemoteJobID string // id задания worker из Description его scope на PC
	RemoteTree  string // дерево на ноутбуке из Description разового `worker pc`
	Claude      int    // CLAUDE_PID из окружения: сессия Claude Code, под которой он запущен
	SSH         string // SSH_CONNECTION из окружения: «адрес порт адрес порт» клиента и сервера
	Remote      *RemoteStats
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
	parsed, err := proc.ParseStatBytes(stat)
	if err != nil {
		return Process{}, false, fmt.Errorf("разбор stat: %w", err)
	}
	start, e1 := strconv.ParseInt(parsed.Start, 10, 64)
	pid, e2 := strconv.Atoi(filepath.Base(dir))
	if e1 != nil || e2 != nil {
		return Process{}, false, errors.New("неверные поля stat")
	}
	started := boot.Add(time.Duration(start) * time.Second / 100)
	p := Process{Task: Task{Pid: pid, Comm: parsed.Comm}, Start: start, StartedAt: started, Age: now.Sub(started),
		CPU: float64(parsed.UTime+parsed.STime) / 100}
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
	At            time.Time
	Load          pressure.LoadAvg
	Runnable      int
	Threads       int
	Tasks         []Task
	Underload     UnderloadSample
	UnderloadErr  error
	Processes     []Process
	Docker        Docker  // контейнеры и их клиенты; пусто, если контейнера в замере нет
	CPULoads      []Load  // доли владельцев по usage_usec за предыдущий фактический интервал
	OverloadRatio float64 // множитель порога из настройки cpu
	CPUTracking   bool
	CPUInterval   float64
	CPUBusy       float64 // занятые ядра машины за тот же интервал; 0 — неизвестно
	SnapshotErr   string  // ошибка дополнительного снимка; первый load average остаётся решающим
}

// Over — машина перегружена для наблюдения серии: load average за минуту выше числа потоков,
// умноженного на порог. Мгновенное число готовых задач сохраняется для снимка владельцев и письма,
// но не начинает и не прерывает серию.
func (s *Sample) Over() bool {
	return s.Threads > 0 && s.Load.Avg1 > s.OverloadThreshold()
}

// OverloadThreshold — LA1, выше которого этот замер считается перегрузкой.
func (s *Sample) OverloadThreshold() float64 {
	return float64(s.Threads) * s.OverloadRatio
}

// ReadLoad — load average, готовые задачи и потоки машины procRoot (/proc или тестовый образец).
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

// runnable — сколько потоков процесса в состоянии R по task/<tid>/stat. Процесс или поток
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
		if len(b) == 0 { // поток ушёл или прав на чтение нет
			continue
		}
		if err := proc.ScanStat(b, func(st proc.StatRecord) {
			if st.State == 'R' {
				n++
			}
		}); err != nil {
			return n, fmt.Errorf("поток %s: %w", e.Name(), err)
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

// dockerPSSeconds — срок docker ps на PC; весь замер PC ограничен вызовом ssh.
const dockerPSSeconds = "2"

// CgroupPython — функция cgroup_of(pid) для удалённых сценариев: путь cgroup v2 по тому же правилу, что у proc.ParseCgroup.
// Процесса нет — пустая строка.
const CgroupPython = `
def cgroup_of(pid):
    try:
        with open('/proc/%s/cgroup' % pid, errors='surrogateescape') as f:
            for line in f:
                if line.startswith('0::'):
                    return line[len('0::'):].rstrip('\n')
    except OSError:
        pass
    return ''
`

// RemoteScript — замер чужой машины одним вызовом ssh: файлы ReadLoad разделами «##<файл>», а с аргументом tasks
// (`sh -s tasks`) — ещё и готовые потоки и метрики процесса построчно. Аргументы ограничены 300 байтами.
// Когда среди готовых потоков есть контейнер, раздел ##docker отдаёт имена контейнеров и живых клиентов docker.
// Разбирает ParseRemote.
const RemoteScript = `for f in stat loadavg; do echo "##$f"; cat /proc/$f; done
echo '##underload/v3'
python3 - <<'PY'
import base64, json, os, subprocess
from datetime import datetime, timezone
` + CgroupPython + `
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

def scope(pid):
    try:
        unit = os.path.basename(cgroup_of(pid))
        runtime = os.environ.get('XDG_RUNTIME_DIR') or '/run/user/%d' % os.getuid()
        with open(os.path.join(runtime, 'systemd/transient', unit), errors='replace') as f:
            for line in f:
                if line.startswith('Description='):
                    return line.rstrip('\n').split('=', 1)[1]
    except OSError: # ждущий вышел или стоит не в scope
        pass
    return ''

def scoped(raw): # негодный ответ уходит как есть: ошибку назовёт ParseRemote
    try:
        queue = json.loads(raw)
        for wait in queue['waits']:
            wait['scope'] = scope(wait['pid'])
        queue['now'] = datetime.now(timezone.utc).isoformat() # ожидание билета — по часам этой машины
    except (ValueError, KeyError, TypeError):
        return raw
    return json.dumps(queue).encode()

try:
    emit('queue', 'OK', scoped(subprocess.run(['graft', 'queue', '--json'], capture_output=True, timeout=2, check=True).stdout))
except subprocess.CalledProcessError as e:
    emit('queue', 'ERROR', str(e).encode() + b': ' + e.stderr)
except (OSError, subprocess.TimeoutExpired) as e:
    emit('queue', 'ERROR', str(e).encode())
state = os.environ.get('XDG_STATE_HOME') or os.path.join(os.environ['HOME'], '.local', 'state')
read('quiet-until', os.path.join(state, 'akit', 'quiet-until'), True)
read('half-until', os.path.join(state, 'akit', 'half-until'), True)
PY
printf '\n##tasks\n'
[ "$1" = tasks ] && hz=$(getconf CLK_TCK 2>/dev/null) && [ -n "$hz" ] || hz=100
[ "$1" = tasks ] && up=$(cut -d' ' -f1 /proc/uptime 2>/dev/null)
gitroot() {
	case "$1" in /*) d=$1 ;; *) return ;; esac
	while [ "$d" != / ] && [ ! -e "$d/.git" ]; do d=${d%/*}; [ -n "$d" ] || d=/; done; [ -e "$d/.git" ] && printf '%s' "$d"
}
row() {
	n=$1; p=$2
	c=$(tr '\t\n' '  ' </proc/$p/comm 2>/dev/null) || return
	c=${c% }
	g=$(sed -n 's/^0:://p' /proc/$p/cgroup 2>/dev/null)
	e=$(tr '\0' '\n' </proc/$p/environ 2>/dev/null)
	cl=$(printf '%s\n' "$e" | sed -n 's/^CLAUDE_PID=//p')
	ss=$(printf '%s\n' "$e" | sed -n 's/^SSH_CONNECTION=//p')
	st=$(cat /proc/$p/stat 2>/dev/null) || return
	x=${st##*) }
	set -- $x
	ut=${12}; sy=${13}; start=${20}
	age=$(awk -v u="$up" -v s="$start" -v h="$hz" 'BEGIN {printf "%.3f", u-s/h}')
	cpu=$(awk -v u="$ut" -v s="$sy" -v h="$hz" 'BEGIN {printf "%.3f", (u+s)/h}')
	r=; w=; io=$(cat /proc/$p/io 2>/dev/null) && { r=$(printf '%s\n' "$io" | sed -n 's/^rchar:[[:space:]]*//p'); w=$(printf '%s\n' "$io" | sed -n 's/^wchar:[[:space:]]*//p'); }
	cmd=$(head -c 300 /proc/$p/cmdline 2>/dev/null | tr '\000\t\n' '   ')
	cwd=; cwdout=; kind=; root=; rootout=; scope=; worker_scope=; worker_desc=
	rest=${g#/}
	while [ -n "$rest" ]; do
		part=${rest%%/*}
		case "$part" in graft-heavy-*.scope) id=${part#graft-heavy-}; id=${id%.scope}; case "$id" in ''|*[!0-9]*) ;; *[1-9]*) scope=$part; break ;; esac ;; worker-*.scope) worker_scope=$part ;; esac
		[ "$rest" = "$part" ] && break
		rest=${rest#*/}
	done
	if [ -n "$scope" ]; then
		cwd=$(readlink -n /proc/$p/cwd 2>/dev/null)
		if [ -n "$XDG_RUNTIME_DIR" ] && [ -n "$scope" ]; then kind=$(cat "$XDG_RUNTIME_DIR/graft/heavy/$scope" 2>/dev/null | tr '\t\n' '  '); fi
		if [ -n "$cwd" ]; then
			root=$(gitroot "$cwd")
		fi
		cwdout=$(printf '%s' "$cwd" | tr '\t\n' '  ')
		rootout=$(printf '%s' "$root" | tr '\t\n' '  ')
	fi
	if [ -n "$worker_scope" ]; then
		` + workerDescLookup + `
	fi
	printf '%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n' "$n" "$p" "$c" "$g" "$cl" "$ss" "$start" "$cpu" "$age" "$r" "$w" "$cmd" "$cwdout" "$kind" "$rootout" "$worker_desc"
}
rows=
[ "$1" = tasks ] && rows=$(grep -l ') R ' /proc/[0-9]*/task/[0-9]*/stat 2>/dev/null | cut -d/ -f3 | sort | uniq -c | while read -r n p; do row "$n" "$p"; done)
[ -z "$rows" ] || printf '%s\n' "$rows"
case "$rows" in */docker-*.scope*)
	echo '##docker'
	ps=$(timeout -k 1 ` + dockerPSSeconds + ` docker ps --no-trunc --format '` + DockerPSFormat + `' 2>/dev/null </dev/null) || printf 'error\t%s\n' "$?"
	printf '%s\n' "$ps" | while IFS= read -r line; do
		[ -n "$line" ] || continue
		printf 'container\t%s\t%s\n' "$(gitroot "${line#* * * * * * }" | tr '\t' ' ')" "$line"
	done
	grep -lx docker /proc/[0-9]*/comm 2>/dev/null | cut -d/ -f3 | while read -r p; do
		argv=$(head -c 65536 /proc/$p/cmdline 2>/dev/null | tr '\000\037\t\n' '\037   ')
		case "$argv" in *run*) ;; *) continue ;; esac
		line=$(row 0 "$p")
		[ -z "$line" ] || printf 'client\t%s\t%s\n' "$argv" "$line"
	done
esac
echo '##end'
`

// ParseRemote возвращает один снимок PC. Ошибка дополнительных данных
// недогрузки относится только к этому снимку и не мешает оценить Over.
func ParseRemote(raw []byte, now time.Time) (*Sample, error) {
	body, ok := bytes.CutPrefix(raw, []byte("##stat\n"))
	if !ok {
		return nil, errors.New("замер: нет раздела ##stat")
	}
	stat, body, ok := bytes.Cut(body, []byte("\n##loadavg\n"))
	if !ok {
		return nil, errors.New("замер: нет раздела ##loadavg")
	}
	if !bytes.HasSuffix(body, []byte("\n##end\n")) {
		return nil, errors.New("замер оборван: нет ##end")
	}
	body = bytes.TrimSuffix(body, []byte("##end\n"))
	const marker = "\n##tasks\n"
	i := bytes.LastIndex(body, []byte(marker))
	if i < 0 {
		return nil, errors.New("замер: нет раздела ##tasks")
	}
	load, extra, _ := bytes.Cut(body[:i], []byte("\n"))
	s := &Sample{At: now}
	var err error
	if s.Load, err = pressure.ParseLoadAvg(string(load)); err != nil {
		return nil, fmt.Errorf("load average: %w", err)
	}
	if s.Runnable, s.Threads, err = pressure.ParseStat(string(stat)); err != nil {
		return nil, fmt.Errorf("готовые задачи и потоки машины: %w", err)
	}
	tasks, docker, _ := strings.Cut(string(body[i+len(marker):]), "\n##docker\n")
	if s.Tasks, err = parseRemoteTasks(tasks); err != nil {
		return nil, err
	}
	s.Docker = parseRemoteDocker(docker, string(stat))
	s.Underload, s.UnderloadErr = s.remoteUnderload(string(extra))
	return s, nil
}

func parseRemoteTasks(tasks string) ([]Task, error) {
	var out []Task
	for l := range strings.SplitSeq(strings.TrimSuffix(tasks, "\n"), "\n") {
		if l == "" {
			continue
		}
		t, err := parseRemoteTask(l)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Pid < out[j].Pid })
	return out, nil
}

func parseRemoteTask(line string) (Task, error) {
	f := strings.Split(line, "\t")
	if len(f) != 16 {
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
	t.Cwd, t.GraftKind, t.RemoteRoot = f[12], strings.TrimSpace(f[13]), strings.TrimSpace(f[14])
	description := unitname.Description(strings.TrimSpace(f[15]))
	t.RemoteJobID, _, _ = WorkerScopeJob(description)
	t.RemoteTree = WorkerScopeTree(description)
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
