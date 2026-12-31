package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/akit/v2/proc"
	"github.com/creack/pty"
	"golang.org/x/sys/unix"
	"golang.org/x/term"
)

func TestTakeUpgrade(t *testing.T) {
	t.Setenv(upgradeEnv, `{"v":1,"name":"x-master","n":2,"args":["--resume","s1"]}`)
	u, ok, err := takeUpgrade()
	if err != nil || !ok || u.Name != "x-master" || u.N != 2 || !slices.Equal(u.Args, []string{"--resume", "s1"}) {
		t.Fatalf("%+v %v", u, err)
	}
	if _, ok := os.LookupEnv(upgradeEnv); ok {
		t.Error("переменная осталась бы claude")
	}
	if u, ok, err := takeUpgrade(); u != nil || ok || err != nil {
		t.Errorf("без переменной: %+v %v", u, err)
	}
	t.Setenv(upgradeEnv, `{"v":2,"name":"x-master","args":["a"]}`)
	if u, ok, err := takeUpgrade(); u != nil || !ok || err == nil {
		t.Errorf("чужая версия: %+v %v", u, err)
	}
}

func TestReplaced(t *testing.T) {
	d := t.TempDir()
	gone, live := filepath.Join(d, "gone"), filepath.Join(d, "live")
	symlink(t, "/home/u/bin/cl (deleted)", gone)
	symlink(t, "/home/u/bin/cl", live)
	if path, ok, err := replaced(gone); !ok || err != nil || path != "/home/u/bin/cl" {
		t.Errorf("заменён: %q %v %v", path, ok, err)
	}
	for _, link := range []string{live, ""} {
		if _, ok, err := replaced(link); ok || err != nil {
			t.Errorf("%q — не заменён: %v", link, err)
		}
	}
	if _, ok, err := replaced(filepath.Join(d, "нет")); ok || err == nil {
		t.Error("ссылка не читается — ошибка")
	}
}

// Новый cl после exec продолжает с аргументами и номером запуска прежнего, не спрашивая имени и строки роли.
func TestSuperviseUpgraded(t *testing.T) {
	w := newWorld(t)
	d := w.dir
	run := fakeTool(t, filepath.Join(d, "bin"), "systemd-run", `printf '%s\n' "$@" > '`+filepath.Join(d, "run")+`'`)
	l := launcher{systemdRun: run, claude: w.claude, home: d, configFile: filepath.Join(d, "нет.json"), name: "x-master",
		upgraded: &upgrade{V: upgradeV, Name: "x-master", N: 3, Args: []string{"-n", "x-master", "--resume", "s1"}}}
	if code := l.supervise(nil, nil); code != 0 {
		t.Errorf("код %d", code)
	}
	scope := []string{"--user", "--scope", "--quiet", "--collect", "--slice=agents.slice", "--property=IOAccounting=yes", "--property=TasksMax=4096"}
	want := append(append(scope, "--unit=agent-x-master-"+strconv.Itoa(os.Getpid())+"-r3", "--", w.claude), "-n", "x-master", "--resume", "s1")
	if got := readLines(t, filepath.Join(d, "run")); !slices.Equal(got, want) {
		t.Errorf("\n got %q\nwant %q", got, want)
	}
}

// claudeUnderPty — «claude» под своим pty в консоли c: отвечает на каждую строку ввода.
func claudeUnderPty(t *testing.T, c *console) (*exec.Cmd, func()) {
	t.Helper()
	cmd := exec.Command("sh", "-c", `while read -r x; do echo "got:$x"; done`)
	finish, err := c.start(cmd, "", false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = proc.StopChild(cmd.Process.Pid, 0, func() error { return cmd.Process.Kill() })
		_ = cmd.Wait()
	})
	return cmd, finish
}

func fdFlags(t *testing.T, f *os.File) int {
	t.Helper()
	var flags int
	var ferr error
	conn, err := f.SyscallConn()
	if err == nil {
		err = conn.Control(func(fd uintptr) { flags, ferr = unix.FcntlInt(fd, unix.F_GETFD, 0) })
	}
	if err = errors.Join(err, ferr); err != nil {
		t.Fatal(err)
	}
	return flags
}

// Бинарник заменён, человек молчит: exec нового cl с pid живого claude и master его pty без close-on-exec, терминал
// в обычном режиме. exec не вышел — всё как было: ввод снова доходит до claude, терминал сырой, строка в журнал.
func TestLiveUpgrade(t *testing.T) {
	human, tty, shown := outerTerminal(t)
	before, err := term.GetState(int(tty.Fd()))
	if err != nil {
		t.Fatal(err)
	}
	c := openConsole(tty, tty, nil)
	cmd, _ := claudeUnderPty(t, c)
	d := t.TempDir()
	gone := filepath.Join(d, "exe")
	symlink(t, "/home/u/bin/cl (deleted)", gone)
	cfg := defaultConfig(d)
	cfg.Restart.Journal = filepath.Join(d, "restart.log")
	now := time.Now()
	c.typed.Store(now.Add(-2 * humanQuiet).UnixNano())
	var got upgrade
	execs := 0
	l := launcher{name: "x-master", console: c, selfExe: gone, exec: func(path string, _, env []string) error {
		execs++
		for _, kv := range env {
			if s, ok := strings.CutPrefix(kv, upgradeEnv+"="); ok {
				if err := json.Unmarshal([]byte(s), &got); err != nil {
					t.Error(err)
				}
			}
		}
		if fdFlags(t, c.master)&unix.FD_CLOEXEC != 0 {
			t.Error("master закрылся бы на exec")
		}
		if st, err := term.GetState(int(tty.Fd())); err != nil || !reflect.DeepEqual(st, before) {
			t.Errorf("новый cl получил бы терминал сырым: %v", err)
		}
		return errors.New("exec не вышел")
	}}
	if l.liveUpgrade(cfg, now, cmd.Process.Pid, 3, []string{"--resume", "s1"}) {
		t.Error("имени нет в live_upgrade_names — не пробовать")
	}
	cfg.Restart.LiveUpgradeNames = []string{"x-*"}
	if l.liveUpgrade(cfg, now.Add(-humanQuiet-time.Minute), cmd.Process.Pid, 3, nil) || execs != 0 {
		t.Error("человек вводил меньше минуты назад — не пробовать")
	}
	l.pause = &pauseNote{Session: "s1", At: now.UTC(), Waiting: true}
	if !l.liveUpgrade(cfg, now, cmd.Process.Pid, 3, []string{"--resume", "s1"}) || execs != 1 {
		t.Fatalf("exec: %d", execs)
	}
	// Clean: claude поднят под этой консолью, человек ничего не набирал — новый cl знает, что поле чисто (c794bfa).
	if got.Pid != cmd.Process.Pid || got.Master == 0 || got.N != 3 || got.Typed != c.typed.Load() || got.Name != "x-master" || !got.Clean || !got.Pause.waits("s1") {
		t.Errorf("состояние: %+v", got)
	}
	if fdFlags(t, c.master)&unix.FD_CLOEXEC == 0 {
		t.Error("exec не вышел — close-on-exec вернуть")
	}
	if st, err := term.GetState(int(tty.Fd())); err != nil || reflect.DeepEqual(st, before) {
		t.Errorf("exec не вышел — терминал снова сырой: %v", err)
	}
	if _, err := human.WriteString("after\r"); err != nil {
		t.Fatal(err)
	}
	shown.wait(t, "got:after")
	if data, err := os.ReadFile(cfg.Restart.Journal); err != nil || !strings.Contains(string(data), "exec не вышел — дальше прежний cl") {
		t.Errorf("журнал: %q %v", data, err)
	}
}

// handedPty — cmd под pty, как от прежнего cl: у нового только переданный дескриптор мастера.
func handedPty(t *testing.T, cmd *exec.Cmd, tty *os.File) (fd int) {
	t.Helper()
	size, err := pty.GetsizeFull(tty)
	if err != nil {
		t.Fatal(err)
	}
	master, err := pty.StartWithSize(cmd, size)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = proc.StopChild(cmd.Process.Pid, 0, func() error { return cmd.Process.Kill() })
		_ = cmd.Wait()
	})
	conn, err := master.SyscallConn()
	if err == nil {
		err = conn.Control(func(f uintptr) { fd, err = unix.Dup(int(f)) })
	}
	if err = errors.Join(err, master.Close()); err != nil {
		t.Fatal(err)
	}
	return fd
}

// Прежний cl не узнал окно доверия, claude на нём стоит: новый cl после подхвата просит кадр заново и подтверждает.
// Беседа уже поднялась (запись о сессии есть) — тот же текст на экране не окно, клавиш нет.
func TestAdoptConfirmsTrustWindow(t *testing.T) {
	pace := trustPauses(10*time.Second, 20*time.Millisecond)
	selected, err := filepath.Abs("testdata/trust-home-down-2.1.355.raw")
	if err != nil {
		t.Fatal(err)
	}
	window := readTrust(t, "testdata/trust-home-2.1.355.raw")
	for name, running := range map[string]bool{"окно запуска": false, "беседа идёт": true} {
		t.Run(name, func(t *testing.T) {
			home := t.TempDir()
			t.Chdir(home)
			frame := filepath.Join(home, "frame.raw")
			if err := os.WriteFile(frame, bytes.ReplaceAll(window, []byte("/home/alice"), []byte(home)), 0o600); err != nil {
				t.Fatal(err)
			}
			_, tty, shown := outerTerminal(t)
			size, err := pty.GetsizeFull(tty)
			if err != nil {
				t.Fatal(err)
			}
			redrawn, wait := fmt.Sprintf("%d %d", size.Rows, size.Cols), "3" // кадр — только после смены размера и возврата
			if running {
				redrawn, wait = "", "1"
			}
			cmd := exec.Command("sh", "-c", "stty raw -echo; "+readKey+
				`until_size() { i=0; while [ $i -lt 100 ]; do [ "$(stty size)" $1 "$2" ] && return; i=$((i+1)); sleep 0.02; done; echo "DONE-NO-RESIZE-"; exit; }; `+
				`[ -z "$2" ] || { until_size != "$2"; until_size = "$2"; }; cat "$0"; `+
				`k=$(key 3 "$3"); [ "$k" = 1b5b42 ] || { echo "DONE-KEYS-$k-"; exit 0; }; cat "$1"; echo "DONE-ENTER-$(key 1 3)-"`, frame, selected, redrawn, wait)
			u := upgrade{Master: handedPty(t, cmd, tty), Clean: true}
			u.Pid = cmd.Process.Pid
			if running {
				dir := filepath.Join(home, ".claude", "sessions")
				if err := os.MkdirAll(dir, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, strconv.Itoa(u.Pid)+".json"), []byte("{}"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			c := openConsole(tty, tty, nil)
			c.pauses = pace
			_, finish, err := launcher{home: home, console: c}.adopt(u, false)
			if err != nil {
				t.Fatal(err)
			}
			want := "DONE-ENTER-0d-"
			if running {
				want = "DONE-KEYS--"
			}
			shown.wait(t, want)
			finish()
		})
	}
}

// Новый cl принимает живой claude от прежнего: ввод человека — в его pty, выход claude — как у своего, на finish
// терминал в прежнем режиме.
func TestAdopt(t *testing.T) {
	human, tty, shown := outerTerminal(t)
	before, err := term.GetState(int(tty.Fd()))
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("sh", "-c", `while read -r x; do echo "got:$x"; done; echo bye`)
	fd := handedPty(t, cmd, tty)
	l := launcher{console: openConsole(tty, tty, nil)}
	if l.console.clean() {
		t.Error("консоль без claude ничего не знает о поле — может быть текст")
	}
	typed := time.Now().Add(-time.Hour).UnixNano()
	early := time.AfterFunc(redrawPause/5, func() { // пока cl просит кадр заново, ввод человека не теряется
		if _, err := human.WriteString("early\r"); err != nil {
			t.Error(err)
		}
	})
	defer early.Stop()
	proc, finish, err := l.adopt(upgrade{Pid: cmd.Process.Pid, Master: fd, Typed: typed, Clean: true}, false)
	if err != nil {
		t.Fatal(err)
	}
	if l.console.typed.Load() == typed || !l.console.clean() {
		t.Error("ввод человека за время подхвата не учтён, или поле не чисто после его Enter")
	}
	shown.wait(t, "got:early")
	if _, err := human.WriteString("hello\r"); err != nil {
		t.Fatal(err)
	}
	shown.wait(t, "got:hello")
	if _, err := human.WriteString("\x04"); err != nil {
		t.Fatal(err)
	}
	if err := wait(proc); err != nil {
		t.Fatalf("claude: %v", err)
	}
	finish()
	shown.wait(t, "bye")
	if after, err := term.GetState(int(tty.Fd())); err != nil || !reflect.DeepEqual(after, before) {
		t.Errorf("терминал не вернулся в прежний режим: %v", err)
	}
}

// Сбой подхвата в новом бинаре виден в журнале перезапусков, а не только в stderr консоли.
func TestUpgradeFailJournaled(t *testing.T) {
	d := t.TempDir()
	l := launcher{name: "x-master", home: d, configFile: filepath.Join(d, "нет.json")}
	l.journalUpgradeFail(errors.New("состояние прежнего cl: версия 0 (нужна 1)"), "новая беседа")
	data, err := os.ReadFile(defaultConfig(d).Restart.Journal)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "x-master pid=") || !strings.Contains(string(data), "подхват не удался: состояние прежнего cl: версия 0 (нужна 1) — новая беседа") {
		t.Fatalf("журнал: %q", data)
	}
}
