package main

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/cpuwatch"
	"github.com/aiseeq/aguard/internal/testutil"
)

// fakeQueue — тело graft, который отвечает на `queue --json` очередью сценария.
func fakeQueue(scenario string) string {
	const live = `{"kind":"ticket","pid":4001,"alive":true,"holder":"demo test, pid 4001"}`
	const dead = `{"kind":"ticket","pid":4002,"alive":false,"holder":"demo exec, pid 4002"}`
	const rush = `{"kind":"rush","pid":4003,"alive":true,"project":"demo"}`
	waits := live
	switch strings.TrimPrefix(scenario, "over_") {
	case "empty":
		waits = ""
	case "dead":
		waits = dead
	case "rush-only":
		waits = rush
	case "mixed":
		waits = strings.Join([]string{live, live, dead, rush}, ",")
	case "ssh_only":
		waits = queueTickets(4005, 4006)
	case "sent":
		waits = queueTickets(4004, 4005, 4006, 4007) + "," + dead
	case "sent_hour_ago": // сутки ждёт прямой ssh — его ожидание в счёт не идёт
		queued := func(pid int, ago time.Duration) string {
			return fmt.Sprintf(`{"kind":"ticket","pid":%d,"alive":true,"queued":%q}`, pid, time.Now().Add(-ago).Format(time.RFC3339Nano))
		}
		waits = strings.Join([]string{queued(4004, time.Hour), queued(4005, 24*time.Hour), queued(4007, time.Minute)}, ",")
	case "graft_fails":
		return "echo '{\"waits\":[" + live + "]}'; echo 'очередь занята' >&2; exit 1"
	case "graft_hangs": // без срока ответ пришёл бы, хоть и поздно
		return "sleep 4; echo '{\"waits\":[" + live + "]}'"
	case "graft_child": // ответ готов, но вывод держит потомок
		return "echo '{\"waits\":[" + live + "]}'; sleep 30 & exit 0"
	case "graft_garbage":
		return "echo '{}'"
	}
	return `[ "$*" = "queue --json" ] && echo '{"waits":[` + waits + `]}'`
}

func queueTickets(pids ...int) string {
	var tickets []string
	for _, pid := range pids {
		tickets = append(tickets, fmt.Sprintf(`{"kind":"ticket","pid":%d,"alive":true,"holder":"graft exec, pid %[1]d"}`, pid))
	}
	return strings.Join(tickets, ",")
}

// pcScopes — scope ждущих graft на PC: две отправки с ноутбука, прямой ssh бойца, сессия ssh и умерший ждущий.
var pcScopes = map[int][2]string{
	4002: {"worker-dead.1.scope", "worker pc tree=/home/u/git/dead"},
	4004: {"worker-demo.1.scope", "worker pc tree=/home/u/git/50%% demo"},
	4005: {"worker-ssh-1.scope", "worker job 1228-1832-demo ssh"},
	4006: {"session-7.scope", ""},
	4007: {"worker-demo.2.scope", "worker job 1228-1833-demo"},
}

func writePCScopes(t *testing.T, root string) {
	t.Helper()
	for pid, scope := range pcScopes {
		cpuWrite(t, filepath.Join(root, "proc", fmt.Sprint(pid), "cgroup"), "0::/user.slice/agents.slice/"+scope[0]+"\n")
		if scope[1] != "" {
			cpuWrite(t, filepath.Join(root, "run/systemd/transient", scope[0]), "[Unit]\nDescription="+scope[1]+"\n\n[Scope]\n")
		}
	}
}

// Один настоящий запуск RemoteScript на искусственных /proc и HOME.
// Ответ воспроизводим в каждом тике, включая повторный запрос задач при Over.
func pcSnapshot(t *testing.T, scenario string, la int) string {
	t.Helper()
	root := t.TempDir()
	var stat strings.Builder
	for i := range 32 {
		fmt.Fprintf(&stat, "cpu%d 1 0 0 1\n", i)
	}
	cpuWrite(t, filepath.Join(root, "proc/stat"), stat.String()+"procs_running 1\n")
	cpuWrite(t, filepath.Join(root, "proc/loadavg"), fmt.Sprintf("%d.00 0 0 1/2 1\n", la))
	writePCScopes(t, root)
	path := testutil.FakeCommand(t, "graft", fakeQueue(scenario))
	if scenario == "graft_absent" {
		path = "/usr/bin:/bin"
	}

	quiet := filepath.Join(root, "state/akit/quiet-until")
	half := filepath.Join(root, "state/akit/half-until")
	const future = "2027-01-01T00:00:00Z"
	const expired = "2026-01-01T00:00:00Z"
	switch scenario {
	case "quiet_read_failure", "over_quiet_dir":
		if err := os.MkdirAll(quiet, 0o700); err != nil {
			t.Fatal(err)
		}
	case "over_marker":
		cpuWrite(t, quiet, expired+"\n##tasks\n")
	case "quiet", "no_access_quiet_dir":
		cpuWrite(t, quiet, future)
	case "half":
		cpuWrite(t, half, future)
	case "expired":
		cpuWrite(t, quiet, expired)
		cpuWrite(t, half, expired)
	case "empty_quiet", "over_quiet":
		cpuWrite(t, quiet, "")
	case "empty_half":
		cpuWrite(t, half, "")
	}
	if scenario == "no_access_quiet_dir" {
		blocked := filepath.Dir(quiet)
		if err := os.Chmod(blocked, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := os.Chmod(blocked, 0o700); err != nil {
				t.Error(err)
			}
		})
	}
	cmd := exec.Command("sh", "-s", "load")
	cmd.Dir = root
	cmd.Env = append(os.Environ(), "HOME="+root, "XDG_STATE_HOME="+root+"/state", "XDG_RUNTIME_DIR="+root+"/run", "PATH="+path)
	if strings.HasSuffix(scenario, "python_dies") {
		// Python упал посреди первой записи, не закончив строку.
		cmd.Env = append(cmd.Env, "PATH="+testutil.FakeCommand(t, "python3", "printf 'queue\\tOK\\tMCw'\nexit 1"))
	}
	script := strings.ReplaceAll(cpuwatch.RemoteScript, "/proc/", "./proc/")
	cmd.Stdin = strings.NewReader(script)
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

// Почему очередь PC не прочиталась, видно в ошибке: graft упал, его нет, он не ответил в срок.
func TestCPURemoteQueueReason(t *testing.T) {
	for scenario, want := range map[string]string{
		"graft_fails": "очередь занята", "graft_absent": "No such file or directory: 'graft'", "graft_hangs": "timed out",
	} {
		s, err := cpuwatch.ParseRemote([]byte(pcSnapshot(t, scenario, 49)), time.Now())
		if err != nil || !s.Over() {
			t.Fatalf("%s: %+v, %v", scenario, s, err)
		}
		if s.UnderloadErr == nil || !strings.Contains(s.UnderloadErr.Error(), want) {
			t.Errorf("%s: ошибка %v, ждали %q", scenario, s.UnderloadErr, want)
		}
	}
}

func TestCPUUnderloadReview(t *testing.T) {
	for _, tc := range []struct {
		name            string
		la, under, over int
	}{
		{"positive", 7, 1, 0}, {"rush-only", 7, 0, 0}, {"mixed", 7, 1, 0},
		{"empty", 7, 0, 0}, {"dead", 7, 0, 0}, {"quiet", 7, 0, 0}, {"half", 7, 0, 0},
		{"expired", 7, 1, 0}, {"quiet_read_failure", 7, 0, 0}, {"empty_quiet", 7, 0, 0},
		{"empty_half", 7, 0, 0}, {"missing_sections", 7, 0, 0}, {"missing_middle", 7, 0, 0},
		{"ssh_error", 7, 0, 0}, {"restore", 7, 1, 0}, {"python_dies", 7, 0, 0},
		{"below_cores_only", 15, 0, 0}, {"off", 7, 0, 0}, {"equality", 8, 0, 0}, {"over", 49, 0, 1},
		{"over_quiet_dir", 49, 0, 1}, {"over_quiet", 49, 0, 1}, {"over_missing", 49, 0, 1},
		{"over_middle", 49, 0, 1}, {"interrupted", 7, 0, 0},
		{"over_python_dies", 49, 0, 1}, {"no_access_quiet_dir", 7, 0, 0},
		{"over_store_error", 49, 0, 1}, {"over_marker", 49, 0, 1},
		{"graft_fails", 7, 0, 0}, {"graft_garbage", 7, 0, 0}, {"over_graft_hangs", 49, 0, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logs strings.Builder
			a := cpuApp(t, &logs)
			cfg := cpuwatch.Default(a.home)
			cfg.Mode, cfg.Lead = cpuwatch.ModeLog, "lead"
			cfg.Underload = tc.name != "off"
			h := a.cpuHosts(&cfg)[1]
			if tc.name == "over_store_error" {
				if err := os.MkdirAll(filepath.Join(a.dir("cpu"), "proc-pc", "underload"), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(filepath.Join(a.dir("cpu"), "proc-pc", "underload"), 0o500); err != nil {
					t.Fatal(err)
				}
			}
			raw := pcSnapshot(t, tc.name, tc.la)
			now := time.Date(2026, 12, 17, 15, 0, 0, 0, time.UTC)
			a.cpuRoundNow = func() time.Time { return now }
			var sshErr error
			a.cpuRemoteRead = func(context.Context, *cpuHost, bool) ([]byte, error) {
				return []byte(raw), sshErr
			}
			for minute := range 12 {
				if minute == 5 {
					switch tc.name {
					case "restore":
						a.cpu = nil
						h = a.cpuHosts(&cfg)[1]
					case "ssh_error":
						sshErr = errors.New("ssh failed")
					case "missing_sections", "over_missing":
						base, _, _ := strings.Cut(raw, "##underload/v3\n")
						raw = base + "##tasks\n##end\n"
					case "missing_middle", "over_middle":
						before, tickets, _ := strings.Cut(raw, "quiet-until\t")
						_, after, _ := strings.Cut(tickets, "\n")
						raw = before + after
					case "interrupted":
						raw = strings.Replace(raw, "queue\tOK", "queue\tERROR", 1)
					}
				}
				a.cpuRoundHost(t.Context(), &cfg, &cpuwatch.Resolver{}, h)
				sshErr = nil
				if tc.name == "interrupted" {
					raw = strings.Replace(raw, "queue\tERROR", "queue\tOK", 1)
				}
				now = now.Add(time.Minute)
			}
			log := logs.String()
			under := strings.Count(log, "низкая загрузка")
			over := strings.Count(log, "pc перегружен")
			lead := strings.Count(log, "session=lead")
			t.Logf("would_send under=%d over=%d lead=%d", under, over, lead)
			if under != tc.under || over != tc.over || lead != tc.under+tc.over || h.win.Down {
				t.Fatalf("want under=%d over=%d, down=%v\n%s", tc.under, tc.over, h.win.Down, log)
			}
			failed, recovered := 0, 0
			switch tc.name {
			case "quiet_read_failure", "empty_quiet", "empty_half", "python_dies", "no_access_quiet_dir", "missing_sections",
				"missing_middle", "over_quiet_dir", "over_quiet", "over_missing", "over_middle", "over_python_dies", "over_marker",
				"graft_fails", "graft_garbage", "over_graft_hangs":
				failed = 1
			case "interrupted":
				failed, recovered = 1, 1
			}
			if strings.Count(log, "замер недогрузки pc не удался") != failed || strings.Count(log, "замер недогрузки снова идёт") != recovered {
				t.Fatalf("want %d failure and %d recovery lines\n%s", failed, recovered, log)
			}
			if tc.name == "mixed" && !strings.Contains(log, "живых талонов 2") {
				t.Fatalf("remote queue differs from local\n%s", log)
			}
		})
	}
}

// Очередь ноутбука — живые билеты из ответа graft. Нет ответа — ошибка только недогрузки: перегрузка видна и без него.
func TestCPULocalQueue(t *testing.T) {
	for scenario, want := range map[string]int{
		"positive": 1, "empty": 0, "dead": 0, "rush-only": 0, "mixed": 2, "graft_fails": -1, "graft_garbage": -1, "graft_hangs": -1, "graft_child": -1,
	} {
		t.Run(scenario, func(t *testing.T) {
			var logs strings.Builder
			a := cpuApp(t, &logs)
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			cfg := cpuwatch.Default(a.home)
			local := a.cpuHosts(&cfg)[0]
			local.root = t.TempDir()
			cpuWrite(t, filepath.Join(local.root, "stat"), "cpu0 1\nprocs_running 1\n")
			cpuWrite(t, filepath.Join(local.root, "loadavg"), "49.00 0 0 1/1 1\n")
			t.Setenv("PATH", testutil.FakeCommand(t, "graft", fakeQueue(scenario)))
			start := time.Now()
			s, err := a.cpuSample(t.Context(), local, start, false, &cfg)
			if spent := time.Since(start); spent > 10*time.Second {
				t.Errorf("замер держался %s", spent)
			}
			if err != nil || !s.Over() || s.Load.Avg1 != 49 {
				t.Fatalf("%+v, %v", s, err)
			}
			if want < 0 {
				if s.UnderloadErr == nil || !strings.Contains(s.UnderloadErr.Error(), "graft queue") {
					t.Fatalf("ошибка graft не названа: %+v, %v", s.Underload, s.UnderloadErr)
				}
			} else if s.UnderloadErr != nil || s.Underload.Queued != want {
				t.Fatalf("очередь %+v, %v; ждали %d", s.Underload, s.UnderloadErr, want)
			}
		})
	}
}

// Порог берётся из настройки и один на ноут и PC.
func TestCPUUnderloadBelowAppliesToEveryHost(t *testing.T) {
	var logs strings.Builder
	a := cpuApp(t, &logs)
	cfg := cpuwatch.Default(a.home)
	cfg.Mode = cpuwatch.ModeLog
	at := time.Date(2026, 12, 18, 17, 0, 0, 0, time.UTC)
	for _, h := range a.cpuHosts(&cfg) {
		for _, tc := range []struct {
			below, la float64
			want      bool
		}{{12, 13, false}, {10, 11, false}, {12, 11, true}} {
			logs.Reset()
			cfg.UnderloadBelow = tc.below
			s := &cpuwatch.Sample{OverloadRatio: cpuwatch.DefaultOverloadRatio, Underload: cpuwatch.UnderloadSample{At: at, Avg1: tc.la, Queued: 1}}
			a.cpuRoundUnderload(&cfg, h, s, at)
			if got := strings.Contains(logs.String(), "below=12"); got != tc.want {
				t.Errorf("%s: порог %g, LA %g: недогрузка=%v, хотим %v\n%s", h.win.Name, tc.below, tc.la, got, tc.want, logs.String())
			}
		}
	}
}

// Underload diagnostics use the first PC reply, independently of the overload snapshot call.
func TestCPUUnderloadDryUsesFirstPCReply(t *testing.T) {
	var logs, out strings.Builder
	a := cpuApp(t, &logs)
	a.out = &out
	cfg := cpuwatch.Default(a.home)
	local := a.cpuHosts(&cfg)[0]
	local.root = t.TempDir()
	cpuWrite(t, filepath.Join(local.root, "stat"), "cpu0 1\nprocs_running 1\n")
	cpuWrite(t, filepath.Join(local.root, "loadavg"), "0.00 0 0 1/1 1\n")

	good := pcSnapshot(t, "positive", 7)
	first := strings.Replace(good, "7.00", "49.00", 1)
	second := good
	a.cpuRemoteRead = func(_ context.Context, _ *cpuHost, tasks bool) ([]byte, error) {
		if tasks {
			return []byte(second), nil
		}
		return []byte(first), nil
	}
	if err := a.cpuUnderloadDry(t.Context(), &cfg); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "pc: LA1 49.00, порог 8, живых талонов 1, quiet/half=false, underload=false") {
		t.Fatalf("diagnostics: %s", out.String())
	}
	out.Reset()
	second = strings.Replace(good, "queue\tOK", "queue\tERROR", 1)
	if err := a.cpuUnderloadDry(t.Context(), &cfg); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "pc: LA1 49.00, порог 8, живых талонов 1, quiet/half=false, underload=false") {
		t.Fatalf("diagnostics after error: %s", out.String())
	}
	if _, err := os.Stat(filepath.Join(a.dir("cpu"), "proc-pc")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unexpected PC sample on disk: %v", err)
	}
}

// Ноутбук свободен, его очередь пуста, а отправленная с него задача ждёт PC не меньше срока: лид получает одно письмо с
// нагрузкой обеих машин. Прямые запуски по ssh, занятый ноутбук, сбой замера PC и поток недолго ждущих задач письма не дают.
func TestCPUUnderloadTasksWaitOnPC(t *testing.T) {
	const letter = "ноут: низкая загрузка, а отправленные с него тяжёлые задачи ждут на другой машине. " +
		"LA1 2.60 меньше порога 8, своя очередь graft пуста; pc LA1 22.00, там ждёт таких задач: 2, самая старая — 10 мин; подряд 10 мин."
	stale := func(wait map[int]int) func(int, int) int {
		return func(minute, pid int) int { return minute + wait[pid] }
	}
	for _, tc := range []struct {
		name string
		underloadCase
		letter string // пусто — письма быть не должно
	}{
		{"отправлены с ноутбука", underloadCase{}, letter},
		{"одна стоит, другая только что встала", underloadCase{waited: func(minute, pid int) int {
			if pid == 4007 {
				return 0
			}
			return minute
		}}, letter},
		{"до срока", underloadCase{rounds: 10}, ""},
		{"поток: каждая ждёт 1–5 минут", underloadCase{rounds: 30, waited: func(minute, pid int) int { return (minute+pid)%5 + 1 }}, ""},
		{"нагрузка упала только что", underloadCase{rounds: 30, busyUntil: 21}, ""},
		{"дольше срока ждёт только прямой ssh", underloadCase{rounds: 30, waited: func(minute, pid int) int {
			if pid == 4005 || pid == 4006 {
				return minute + 60
			}
			return 1
		}}, ""},
		{"только прямой ssh", underloadCase{pc: "ssh_only", waited: stale(map[int]int{4005: 60, 4006: 60})}, ""},
		{"ноутбук занят", underloadCase{busyUntil: 11}, ""},
		{"PC не ответил", underloadCase{
			breakPC: func(string) (string, error) { return "", errors.New("ssh failed") }}, ""},
		{"очередь PC не прочитана", underloadCase{
			breakPC: func(raw string) (string, error) { return strings.Replace(raw, "queue\tOK", "queue\tERROR", 1), nil }}, ""},
		{"своя очередь не прочитана", underloadCase{own: "graft_garbage"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			log := underloadRounds(t, tc.underloadCase)
			want := 0
			if tc.letter != "" {
				want = 1
			}
			if got := strings.Count(log, "низкая загрузка"); got != want {
				t.Fatalf("писем %d, ждали %d\n%s", got, want, log)
			}
			if want > 0 && (!strings.Contains(log, tc.letter) || strings.Count(log, "session=lead") != 1) {
				t.Fatalf("письмо не то\n%s", log)
			}
		})
	}
}

// Своя очередь непуста весь срок — письмо прежнее: оно зовёт смотреть очередь ноутбука. Своя задача, вставшая посреди
// долгой серии из-за очереди PC, срок этой серии не наследует.
func TestCPUUnderloadOwnQueueKeepsItsLetter(t *testing.T) {
	flow := func(int, int) int { return 1 }
	const letter = "ноут: низкая загрузка при непустой очереди graft. LA1 2.60 меньше порога 8, живых талонов 1; подряд 10 мин."
	for _, tc := range []struct {
		name string
		underloadCase
		letters int
	}{
		{"весь срок", underloadCase{own: "positive"}, 1},
		{"встала только что", underloadCase{own: "positive", ownFrom: 20, rounds: 25, waited: flow}, 0},
		{"встала и стоит срок", underloadCase{own: "positive", ownFrom: 20, rounds: 31, waited: flow}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			log := underloadRounds(t, tc.underloadCase)
			if strings.Count(log, "низкая загрузка") != tc.letters || strings.Count(log, letter) != tc.letters {
				t.Fatalf("писем ждали %d\n%s", tc.letters, log)
			}
		})
	}
}

// Своя задача, вставшая позже, не задерживает письмо о заторе на PC: оно уходит на том же проходе, что и без неё.
func TestCPUUnderloadOwnTaskDoesNotDelayPCLetter(t *testing.T) {
	const letter = "ноут: низкая загрузка, а отправленные с него тяжёлые задачи ждут на другой машине. LA1 2.60 меньше порога 8, " +
		"в своей очереди graft живых талонов 1; pc LA1 22.00, там ждёт таких задач: 2, самая старая — 10 мин; подряд 10 мин."
	for _, ownFrom := range []int{1, 9, 10} {
		log := underloadRounds(t, underloadCase{own: "positive", ownFrom: ownFrom})
		if strings.Count(log, "низкая загрузка") != 1 || !strings.Contains(log, letter) {
			t.Errorf("своя задача с прохода %d: письмо не то\n%s", ownFrom, log)
		}
	}
}

// underloadCase — проходы демона по минуте. Пустые поля: 11 проходов (письмо о серии с первого — на последнем), на PC
// стоят две отправленные с ноутбука задачи с первого прохода, LA1 ноутбука 2.60, его очередь пуста.
type underloadCase struct {
	pc, own   string
	rounds    int
	busyUntil int                          // до этого прохода LA1 ноутбука 8.00
	ownFrom   int                          // с этого прохода очередь ноутбука own, раньше — пуста
	waited    func(minute, pid int) int    // сколько минут ждёт билет PC
	breakPC   func(string) (string, error) // портит ответ PC с четвёртого прохода: прежний замер не должен заменить сбойный
}

// underloadRounds — журнал проходов. Часы PC на час впереди ноутбука: на ожидание расхождение не влияет.
func underloadRounds(t *testing.T, tc underloadCase) string {
	t.Helper()
	var logs strings.Builder
	a := cpuApp(t, &logs)
	snapshot := pcSnapshot(t, cmp.Or(tc.pc, "sent"), 22)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	idle, own := testutil.FakeCommand(t, "graft", fakeQueue("empty")), testutil.FakeCommand(t, "graft", fakeQueue(cmp.Or(tc.own, "empty")))
	cfg := cpuwatch.Default(a.home)
	cfg.Mode, cfg.Lead = cpuwatch.ModeLog, "lead"
	cfg.Workers = filepath.Join(a.home, "workers")
	hosts := a.cpuHosts(&cfg)
	for _, h := range hosts {
		h.cgroup, h.strayAt = "", time.Now()
	}
	local := hosts[0]
	local.root = t.TempDir()
	var stat strings.Builder
	for i := range 16 {
		fmt.Fprintf(&stat, "cpu%d 1\n", i)
	}
	cpuWrite(t, filepath.Join(local.root, "stat"), stat.String()+"procs_running 1\n")
	now := time.Date(2026, 12, 28, 15, 0, 0, 0, time.UTC)
	a.cpuRoundNow = func() time.Time { return now }
	a.cpuDayOps = dayOps(nil, func(string, time.Time, time.Time) (pastLoadResult, error) {
		return pastLoadResult{}, nil
	}, func(string, string) error { return nil }, func(h *cpuHost) error { return saveCPUStateWithDay(h.state, &h.win, h.day) })
	var raw string
	var sshErr error
	a.cpuRemoteRead = func(context.Context, *cpuHost, bool) ([]byte, error) { return []byte(raw), sshErr }
	waited := tc.waited
	if waited == nil {
		waited = func(minute, _ int) int { return minute }
	}
	for minute := range cmp.Or(tc.rounds, 11) {
		raw = agePCQueue(t, snapshot, now.Add(time.Hour), func(pid int) int { return waited(minute, pid) })
		if minute >= 3 && tc.breakPC != nil {
			raw, sshErr = tc.breakPC(raw)
		}
		la, path := "2.60", own
		if minute < tc.busyUntil {
			la = "8.00"
		}
		if minute < tc.ownFrom {
			path = idle
		}
		cpuWrite(t, filepath.Join(local.root, "loadavg"), la+" 0 0 1/1 1\n")
		t.Setenv("PATH", path)
		if err := a.cpuRound(t.Context(), &cfg); err != nil {
			t.Fatal(err)
		}
		now = now.Add(time.Minute)
	}
	return logs.String()
}

// agePCQueue ставит в ответ PC его часы now и время постановки каждого билета: waited — сколько минут он ждёт.
func agePCQueue(t *testing.T, raw string, now time.Time, waited func(pid int) int) string {
	t.Helper()
	before, rest, ok := strings.Cut(raw, "queue\tOK\t")
	encoded, after, ok2 := strings.Cut(rest, "\n")
	if !ok || !ok2 {
		t.Fatalf("нет очереди в ответе PC: %q", raw)
	}
	answer, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		t.Fatal(err)
	}
	var queue struct {
		Now   time.Time        `json:"now"`
		Waits []map[string]any `json:"waits"`
	}
	if err := json.Unmarshal(answer, &queue); err != nil {
		t.Fatal(err)
	}
	queue.Now = now
	for _, wait := range queue.Waits {
		wait["queued"] = now.Add(-time.Duration(waited(int(wait["pid"].(float64)))) * time.Minute)
	}
	if answer, err = json.Marshal(queue); err != nil {
		t.Fatal(err)
	}
	return before + "queue\tOK\t" + base64.StdEncoding.EncodeToString(answer) + "\n" + after
}

// Ожидание считается от queued билета до часов, которые RemoteScript берёт на PC сам; билет без queued его не даёт.
func TestCPURemoteQueueWaitUsesPCClock(t *testing.T) {
	for scenario, want := range map[string]time.Duration{"sent": 0, "sent_hour_ago": time.Hour} {
		s, err := cpuwatch.ParseRemote([]byte(pcSnapshot(t, scenario, 22)), time.Now().Add(-5*time.Hour))
		if err != nil || s.UnderloadErr != nil {
			t.Fatalf("%s: %v, %v", scenario, err, s.UnderloadErr)
		}
		if got := s.Underload.SentWait; s.Underload.Sent != 2 || got < want || got > want+time.Minute {
			t.Errorf("%s: отправлено %d, ждёт %s; ждали 2 и %s", scenario, s.Underload.Sent, got, want)
		}
	}
}

// Проба за один проход видит чужую очередь: PC замеряется раньше ноутбука.
func TestCPUUnderloadDryCountsTasksOnPC(t *testing.T) {
	var logs, out strings.Builder
	a := cpuApp(t, &logs)
	a.out = &out
	raw := agePCQueue(t, pcSnapshot(t, "sent", 22), time.Now(), func(pid int) int { return pid - 4000 })
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	cfg := cpuwatch.Default(a.home)
	local := a.cpuHosts(&cfg)[0]
	local.root = t.TempDir()
	cpuWrite(t, filepath.Join(local.root, "stat"), "cpu0 1\nprocs_running 1\n")
	cpuWrite(t, filepath.Join(local.root, "loadavg"), "0.50 0 0 1/1 1\n")
	a.cpuRemoteRead = func(context.Context, *cpuHost, bool) ([]byte, error) { return []byte(raw), nil }
	if err := a.cpuUnderloadDry(t.Context(), &cfg); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"ноут: LA1 0.50, порог 8, живых талонов 0, quiet/half=false, underload=true",
		"ноут: отправленных отсюда задач ждёт на другой машине: 2 (pc LA1 22.00), самая старая — 7 мин",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("в пробе нет %q:\n%s", want, out.String())
		}
	}
}
