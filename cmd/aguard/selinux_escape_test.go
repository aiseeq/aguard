package main

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/aiseeq/aguard/internal/selinux"
	"github.com/aiseeq/aguard/internal/testutil"
	"github.com/aiseeq/aguard/internal/track"
	"github.com/aiseeq/akit/v2/proc"
)

// Случаи, где виновник уходил от остановки (приёмка 22.12.2026).

// initPidNS — inode исходного пространства pid (PROC_PID_INIT_INO ядра).
const initPidNS = "pid:[4026531836]"

// tracked включает настоящее слежение за процессами. В чужом пространстве pid (тесты на PC идут в bwrap) подписка
// проходит, но событий нет: там записи о программах цикла берутся из их журнала log.
func (r *selinuxRig) tracked(log string) {
	r.t.Helper()
	ns, err := os.Readlink("/proc/self/ns/pid")
	if err != nil {
		r.t.Fatal(err)
	}
	if ns != initPidNS {
		r.t.Logf("%s: событий процессов нет, записи — из журнала программ", ns)
		r.w.finder.Past = func(pid int) (track.Past, bool) {
			for _, d := range readShort(r.t, log) {
				if d.pid == pid {
					return track.Past{Ppid: d.ppid, Comm: "rg", Born: d.at.Add(-5 * time.Millisecond), Exited: d.at.Add(5 * time.Millisecond)}, true
				}
			}
			for _, d := range readShort(r.t, commandLog(log)) {
				if d.pid == pid {
					return track.Past{Ppid: d.ppid, Comm: "bash", Born: d.at.Add(-5 * time.Millisecond), Exited: d.at.Add(time.Second)}, true
				}
			}
			return track.Past{}, false
		}
		return
	}
	r.a.trackShared = track.NewSharedTombs(2*time.Minute, slog.New(slog.DiscardHandler), testutil.ProcConnector)
	if _, err := r.a.trackShared.Acquire(2 * time.Minute); err != nil {
		r.t.Fatal(err)
	}
	r.t.Cleanup(r.a.trackShared.Release)
}

// commandLog — журнал самих команд рядом с журналом их программ: команда, которая завершится, пишет туда свой запуск.
func commandLog(log string) string { return log + ".commands" }

func stopSelinuxTest(r *selinuxRig, pid int, start string) {
	r.w.finder.Stop("", selinux.Process{PID: pid, Start: start})
}

// shortLived — цикл программ rg, каждая живёт миллисекунды и пишет в файл свой pid, родителя и время.
func shortLived(t *testing.T) (command, log string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.Symlink("/bin/bash", filepath.Join(dir, "rg")); err != nil {
		t.Fatal(err)
	}
	log = filepath.Join(dir, "log")
	return fmt.Sprintf(`export LC_ALL=C; n=0; while [ $n -lt 3000 ]; do %s/rg -c 'echo "$$ $PPID $EPOCHREALTIME" >> %s'; sleep 0.02; n=$((n+1)); done; true`, dir, log), log
}

type shortDenial struct {
	pid, ppid int
	at        time.Time
}

// readShort — программы из журнала; недописанная строка не берётся. Может идти не в горутине теста.
func readShort(t *testing.T, log string) (out []shortDenial) {
	b, _ := os.ReadFile(log)
	for line := range strings.Lines(string(b)) {
		var d shortDenial
		var stamp string
		if !strings.HasSuffix(line, "\n") {
			break
		}
		_, err := fmt.Sscan(line, &d.pid, &d.ppid, &stamp)
		if err == nil {
			d.at, err = journalTimestamp(strings.Replace(stamp, ".", "", 1))
		}
		if err != nil {
			t.Errorf("строка %q: %v", line, err)
		}
		out = append(out, d)
	}
	return out
}

// shortDenials ждёт n вышедших программ.
func shortDenials(t *testing.T, log string, n int) []shortDenial {
	t.Helper()
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		out := readShort(t, log)
		if len(out) < n {
			continue
		}
		out = out[:n]
		time.Sleep(331 * time.Millisecond) // медиана отставания журнала по замеру приёмки
		for _, d := range out {
			if st, err := proc.ReadStat("/proc", d.pid); err == nil && st.State != "Z" {
				t.Fatalf("программа %d ещё жива", d.pid)
			}
		}
		return out
	}
	t.Fatalf("не набралось %d программ", n)
	return nil
}

// П. 1: каждая программа цикла вышла раньше записи журнала. Команда остановлена, боец и соседняя команда живы, на
// двадцати отказах боец снят; отказ чужой rg в общую серию не попадает.
func TestSelinuxShortLivedCulprit(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ denials, removed int }{{1, 0}, {19, 0}, {60, 1}} {
		t.Run(strconv.Itoa(tc.denials), func(t *testing.T) {
			t.Parallel()
			r := newSelinuxRig(t, selinuxFighter1, nil)
			r.w.journal.since = time.Now()
			command, log := shortLived(t)
			r.tracked(log)
			tree := testutil.StartAgentTree(t, command, "sleep 84; true")
			next, _, _ := selinuxCommand(t, tree.Commands[1])
			client, err := proc.ReadStat("/proc", tree.Client)
			if err != nil {
				t.Fatal(err)
			}
			ds := shortDenials(t, log, tc.denials)
			root, err := proc.ReadStat("/proc", tree.Commands[0])
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				stopSelinuxTest(r, tree.Commands[1], next.Start)
				stopSelinuxTest(r, tree.Commands[0], root.Start)
			})
			r.start()
			for _, d := range ds {
				r.write(r.record("rg", d.pid, d.at))
			}
			letters := r.sentSeries(tc.removed > 0)
			for _, l := range letters {
				if l.to != "demo-master" {
					t.Errorf("письмо ушло %s", l.to)
				}
				has(t, l.msg, "боец job-7", "Остановлено")
			}
			if selinuxRunning(tree.Commands[0], root.Start) {
				t.Error("команда жива")
			}
			if !selinuxRunning(tree.Commands[1], next.Start) || !selinuxRunning(tree.Client, client.Start) {
				t.Error("остановлена соседняя команда или боец")
			}
			if len(r.removed) != tc.removed {
				t.Errorf("отказов %d, снятий %v", tc.denials, r.removed)
			}
			r.deny("rg", 1<<30+5) // чужая, о ней слежение не знает
			other := r.sent(len(letters) + 1)[len(letters)]
			if other.to != "lead" {
				t.Errorf("письмо о чужой программе ушло %s", other.to)
			}
			has(t, other.msg, "Хозяин не найден", "1073741829", "/proc/")
		})
	}
}

// seriesDenials — отказов в самой длинной серии по учёту сторожа.
func seriesDenials(t *testing.T, r *selinuxRig) (total int64) {
	t.Helper()
	for _, rec := range flushSigguardActivity(t, r.a) {
		if rec.Watcher == "selinux" && rec.Kind == "series" {
			total = max(total, rec.Max)
		}
	}
	return total
}

// Команды бойца завершились сами раньше записи журнала: причины он не видел, поэтому вторая — не повтор. Одно письмо на серию.
func TestSelinuxEndedCommandsKeepFighter(t *testing.T) {
	t.Parallel()
	r := newSelinuxRig(t, selinuxFighter1, nil)
	r.w.journal.since = time.Now()
	dir := t.TempDir()
	if err := os.Symlink("/bin/bash", filepath.Join(dir, "rg")); err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(dir, "log")
	r.tracked(log)
	stop := r.start()
	command := fmt.Sprintf(`export LC_ALL=C; echo "$$ $PPID $EPOCHREALTIME" >> %s; %s/rg -c 'echo "$$ $PPID $EPOCHREALTIME" >> %s'; true`, commandLog(log), dir, log)
	for i := 1; i <= 2; i++ {
		tree := testutil.StartAgentTree(t, command)
		d := shortDenials(t, log, i)[i-1]
		r.wait("конец команды", func() bool { _, err := proc.ReadStat("/proc", tree.Commands[0]); return proc.Gone(err) })
		r.write(r.record("rg", d.pid, d.at))
	}
	l := r.sent(1)[0]
	if l.to != "demo-master" {
		t.Errorf("письмо ушло %s", l.to)
	}
	has(t, l.msg, "боец job-7", "Ничего не остановлено", "команда завершилась до обработки отказа")
	stop()
	if n := seriesDenials(t, r); n != 2 {
		t.Errorf("в серии отказов %d, нужно 2", n)
	}
	if len(r.removed) != 0 {
		t.Fatalf("боец снят, хотя причины не видел: %v", r.removed)
	}
}

// П. 1 и 4: слежение включилось позже запуска команды и её корня не знает. После остановки отказы вышедших программ всё
// равно остаются в её серии.
func TestSelinuxShortLivedTrackedLate(t *testing.T) {
	t.Parallel()
	r := newSelinuxRig(t, selinuxSession, nil)
	r.w.journal.since = time.Now()
	command, log := shortLived(t)
	tree := testutil.StartAgentTree(t, command)
	shortDenials(t, log, 1)
	r.tracked(log)
	early := len(readShort(t, log)) + 1 // и та, что идёт сейчас: её запуска слежение могло не видеть
	ds := shortDenials(t, log, early+13)[early:]
	root, err := proc.ReadStat("/proc", tree.Commands[0])
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { stopSelinuxTest(r, tree.Commands[0], root.Start) })
	stop := r.start()
	r.write(r.record("rg", ds[0].pid, ds[0].at))
	r.wait("остановка", func() bool { return !selinuxRunning(tree.Commands[0], root.Start) })
	for _, d := range ds[1:] {
		r.write(r.record("rg", d.pid, d.at))
	}
	has(t, r.sent(1)[0].msg, "Остановлено")
	stop()
	total := seriesDenials(t, r)
	if total != 13 || len(r.letters) != 1 {
		t.Errorf("в серии команды отказов %d, писем %d", total, len(r.letters))
	}
}

// Команда пережила остановку: попыток не больше трёх, потом письмо, что не вышло. Причина пишется один раз.
func TestSelinuxStopRetriesLimited(t *testing.T) {
	t.Parallel()
	r := newSelinuxRig(t, selinuxSession, nil)
	tree := testutil.StartAgentTree(t, "sleep 89; true")
	root, _, pid := selinuxCommand(t, tree.Commands[0])
	left := selinux.Process{PID: tree.Commands[0], Start: root.Start}
	var notes []string
	r.w.stop = func(note string, p selinux.Process, _ ...selinux.Process) selinux.Report {
		r.mu.Lock()
		defer r.mu.Unlock()
		notes = append(notes, note)
		return selinux.Report{Tree: []selinux.Process{p}, Left: []selinux.Process{left}, Told: note != ""}
	}
	r.start()
	r.deny("k.test", pid)
	r.sent(1)
	letters := func() int { r.mu.Lock(); defer r.mu.Unlock(); return len(r.letters) }
	for deadline := time.Now().Add(20 * time.Second); letters() < 2 && time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		r.deny("k.test", pid) // отказы идут, пока попытки не кончатся
	}
	l := r.sent(2)[1]
	has(t, l.msg, "остановлена не полностью", "попыток остановки 3", strconv.Itoa(left.PID))
	if len(notes) != 3 || notes[0] == "" || notes[1] != "" || notes[2] != "" {
		t.Errorf("попытки: %q", notes)
	}
	stopSelinuxTest(r, left.PID, left.Start)
}

// П. 1: без слежения отказы вышедших программ разных сессий не глушат друг друга.
func TestSelinuxUnknownCulpritsNotSilenced(t *testing.T) {
	t.Parallel()
	r := newSelinuxRig(t, selinuxSession, nil)
	r.start()
	r.deny("rg", 1<<30)
	r.sent(1)
	r.deny("rg", 1<<30)
	r.sent(1)
	r.deny("rg", 1<<30+1)
	has(t, r.sent(2)[1].msg, "pid 1073741825")
}

// orphanedSession — команда, внутри которой жив процесс (sleep, срок вместо SECONDS) из сеанса с вышедшим лидером: его усыновил
// subreaper той же команды, как это делает graft reap.
const orphanedSession = `python3 -c '
import ctypes, subprocess, time
ctypes.CDLL(None).prctl(36, 1)
subprocess.Popen(["setsid", "/bin/bash", "-c", "sleep SECONDS & sleep 0.1"]).wait()
time.sleep(60)
'; true`

func findSleep(t *testing.T, seconds string) (int, string) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		files, err := filepath.Glob("/proc/[0-9]*/cmdline")
		if err != nil {
			t.Fatal(err)
		}
		for _, file := range files {
			args, err := os.ReadFile(file)
			if err != nil && !proc.Gone(err) {
				t.Fatal(err)
			}
			if string(args) != "sleep\x00"+seconds+"\x00" {
				continue
			}
			pid, err := strconv.Atoi(filepath.Base(filepath.Dir(file)))
			if err != nil {
				t.Fatal(err)
			}
			st, err := proc.ReadStat("/proc", pid)
			if err != nil {
				t.Fatal(err)
			}
			_, err = proc.ReadStat("/proc", st.Sid)
			if proc.Gone(err) {
				return pid, st.Start
			}
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	t.Fatal("нет процесса в сеансе без лидера")
	return 0, ""
}

// П. 2: процесс из сеанса с вышедшим лидером тоже остановлен.
func TestSelinuxStopsOrphanedSession(t *testing.T) {
	t.Parallel()
	seconds := fmt.Sprintf("87.%d", os.Getpid()) // срок свой у каждого прогона: процесс ищется по всей машине
	testutil.StartAgentTree(t, strings.Replace(orphanedSession, "SECONDS", seconds, 1))
	pid, start := findSleep(t, seconds)
	r := newSelinuxRig(t, selinuxSession, nil)
	r.start()
	r.deny("k.test", pid)
	l := r.sent(1)[0]
	if selinuxRunning(pid, start) {
		t.Errorf("виновник жив, письмо: %s", l.msg)
	}
}

// П. 3: причина остановки видна в выводе команды — и в трубе, и в файле.
func TestSelinuxTellsCommand(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, redirect string
		pipe           bool
	}{{"файл", ">%s 2>&1", false}, {"труба", ">%s 2>&1", true}, {"труба, stderr в /dev/null", ">%s 2>/dev/null", true}} {
		t.Run(tc.name, func(t *testing.T) {
			out := filepath.Join(t.TempDir(), "out")
			read := func() ([]byte, error) { return os.ReadFile(out) }
			if tc.pipe {
				if err := unix.Mkfifo(out, 0o600); err != nil {
					t.Fatal(err)
				}
				type result struct {
					b   []byte
					err error
				}
				got := make(chan result, 1)
				go func() { b, err := os.ReadFile(out); got <- result{b, err} }()
				read = func() ([]byte, error) { r := <-got; return r.b, r.err }
			}
			tree := testutil.StartAgentTreeOutput(t, fmt.Sprintf(tc.redirect, out), "echo начало; sleep 85; true")
			_, _, pid := selinuxCommand(t, tree.Commands[0])
			r := newSelinuxRig(t, selinuxFighter1, nil)
			r.start()
			r.deny("k.test", pid)
			l := r.sent(1)[0]
			b, err := read()
			if err != nil {
				t.Fatal(err)
			}
			has(t, string(b), "начало\n", "aguard", "остановлена", "k.test", "write", "task", "Не повторяйте")
			has(t, l.msg, "причина дописана в вывод команды")
		})
	}
}

// П. 4: отказ другой программы той же команды, разобранный после остановки, — хвост её серии.
func TestSelinuxTailOfStoppedCommand(t *testing.T) {
	t.Parallel()
	r := newSelinuxRig(t, selinuxSession, nil)
	tree := testutil.StartAgentTree(t, "sleep 86; true")
	root, _, pid := selinuxCommand(t, tree.Commands[0])
	r.start()
	at := time.Now()
	r.deny("k.test", pid)
	r.wait("остановка", func() bool { return !selinuxRunning(tree.Commands[0], root.Start) })
	r.write(r.record("rg", tree.Commands[0], at))
	r.sent(1)
}

// П. 5: двадцать отказов, идущих реже раза в минуту, — не серия.
func TestSelinuxSparseDenialsKeepFighter(t *testing.T) {
	t.Parallel()
	r := newSelinuxRig(t, selinuxFighter1, nil)
	tree := testutil.StartAgentTree(t, "sleep 88; true")
	_, _, pid := selinuxCommand(t, tree.Commands[0])
	r.start()
	for i := range 40 {
		r.write(r.record("k.test", pid, time.Now().Add(time.Duration(i)*2*time.Minute)))
	}
	r.sent(1)
	if len(r.removed) != 0 {
		t.Errorf("боец снят за редкие отказы: %v", r.removed)
	}
}
