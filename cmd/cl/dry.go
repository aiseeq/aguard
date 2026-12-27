package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/aiseeq/aguard/internal/restart"
	"github.com/aiseeq/akit/v2/oneshot"
	"github.com/aiseeq/akit/v2/proc"
	"github.com/creack/pty"
)

var dryObserve = (*trustWatch).Write

const (
	dryStopWait  = 500 * time.Millisecond // claude на баннере выходит по SIGTERM быстрее
	dryTailBytes = 4096                   // сколько конца вывода claude хранится для строки о поломке
	dryTextBytes = 1000                   // сколько из него попадает в эту строку
)

// dryMain is `cl --cl-dry-start`: whatever keeps claude from starting says nothing about its version.
func dryMain(out io.Writer) int {
	home, homeErr := os.UserHomeDir()
	claude, lookErr := lookClaude()
	if err := errors.Join(homeErr, lookErr); err != nil {
		fmt.Fprintln(out, "dry setup:", err)
		return restart.DryStartUnavailable
	}
	return dryStart(claude, home, restart.WaveWait, out)
}

// dryStart uses isolated settings and non-secret account metadata, leaving the live registry untouched.
func dryStart(claude, home string, timeout time.Duration, out io.Writer) int {
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
	defer signal.Stop(signals)
	// The service may exit first and close our output: a handled SIGPIPE makes the write fail instead of killing cl
	// before the cleanup. Ignore would not do: claude would inherit it.
	pipes := make(chan os.Signal, 1)
	signal.Notify(pipes, syscall.SIGPIPE)
	defer signal.Stop(pipes)
	dir, err := os.MkdirTemp(os.Getenv("XDG_RUNTIME_DIR"), "cl-dry-")
	if err != nil {
		fmt.Fprintln(out, "dry setup:", err)
		return restart.DryStartUnavailable
	}
	defer os.RemoveAll(dir)
	flags := sessionFlags(home)
	cmd, err := dryCommand(claude, home, dir, flags)
	if err != nil {
		fmt.Fprintln(out, "dry setup:", err)
		return restart.DryStartUnavailable
	}
	select {
	case sig := <-signals:
		fmt.Fprintln(out, "dry setup: остановлена:", sig)
		return restart.DryStartUnavailable
	default:
	}
	r, err := startDryRun(cmd, home, flags, out)
	if err != nil {
		fmt.Fprintln(out, "dry pty:", err)
		return restart.DryStartUnavailable
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	var got dryResult
	interrupted := false
	select {
	case got = <-r.done:
	case <-timer.C:
		got.screen = "тайм-аут: " + r.tail()
	case <-signals:
		interrupted = true
	}
	waitErr, stopErr := r.stop()
	select {
	case <-signals:
		interrupted = true
	default:
	}
	switch {
	case stopErr != nil:
		fmt.Fprintln(out, "dry stop:", stopErr)
		return restart.DryStartUnavailable
	case interrupted:
		fmt.Fprintln(out, "dry: запуск остановлен")
		return restart.DryStartUnavailable
	}
	return dryVerdict(&got, waitErr, r.windows, out)
}

// dryCommand fills the private folder dir and builds the claude command that sees only it.
func dryCommand(claude, home, dir string, flags []string) (*exec.Cmd, error) {
	for from, to := range map[string]string{filepath.Join(home, ".claude.json"): ".claude.json", filepath.Join(home, ".claude", "settings.json"): "settings.json"} {
		b, err := os.ReadFile(from)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err == nil {
			err = os.WriteFile(filepath.Join(dir, to), b, 0o600)
		}
		if err != nil {
			return nil, fmt.Errorf("копия настроек: %w", err)
		}
	}
	if err := dryCredentials(home, dir); err != nil {
		return nil, err
	}
	settings, err := json.Marshal(map[string]any{
		"disableAllHooks": true,
		"env":             map[string]string{"TMPDIR": dir, "CLAUDE_CODE_TMPDIR": dir},
	})
	if err != nil {
		return nil, fmt.Errorf("настройки пробы: %w", err)
	}
	cmd := exec.Command(claude, append(slices.Clone(flags), "--settings", string(settings), "--strict-mcp-config", "--no-chrome", "--prompt-suggestions", "false")...)
	cmd.Dir = home
	cmd.Env = dryEnv(dir)
	return cmd, nil
}

// dryEnv is the environment of cl without the traces of its own session and with every state folder in dir.
func dryEnv(dir string) []string {
	set := map[string]string{
		"CLAUDE_CONFIG_DIR": dir, "CLAUDE_CODE_TMPDIR": dir, "TMPDIR": dir, "XDG_RUNTIME_DIR": dir,
		"XDG_CONFIG_HOME": filepath.Join(dir, "xdg-config"), "XDG_CACHE_HOME": filepath.Join(dir, "xdg-cache"), "XDG_STATE_HOME": filepath.Join(dir, "xdg-state"),
		"CLAUDE_CODE_CHILD_SESSION": "1", "CLAUDE_CODE_SKIP_PROMPT_HISTORY": "1", "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC": "1",
		"TERM": "xterm-256color",
	}
	env := slices.DeleteFunc(oneshot.CleanEnv(os.Environ()), func(e string) bool {
		key, _, _ := strings.Cut(e, "=")
		return set[key] != "" || key == "CLAUDE_CODE_ENTRYPOINT" // откуда запущен родитель; проба повторяет чистый старт cl
	})
	for _, key := range slices.Sorted(maps.Keys(set)) {
		env = append(env, key+"="+set[key])
	}
	return env
}

// dryRun is claude under a pty with the same window watch as in a live console.
type dryRun struct {
	cmd     *exec.Cmd
	master  *os.File
	watch   *trustWatch
	windows []string // written by read, valid after done
	done    chan dryResult
	mu      sync.Mutex
	last    []byte
}

// dryResult: an empty screen without a panic is the banner of a conversation.
type dryResult struct {
	screen     string
	eof        bool
	panicValue any
}

const dryRows, dryCols = 40, 120 // экран пробы: окна Claude Code помещаются целиком

func startDryRun(cmd *exec.Cmd, home string, flags []string, out io.Writer) (*dryRun, error) {
	master, err := pty.StartWithSize(cmd, &pty.Winsize{Rows: dryRows, Cols: dryCols})
	if err != nil {
		return nil, fmt.Errorf("запуск claude: %w", err)
	}
	r := &dryRun{cmd: cmd, master: master, done: make(chan dryResult, 1)}
	c := &console{master: master, note: func(s string) { fmt.Fprintln(out, "dry:", s) }} //nolint:never-assigned-field // окна доверия cl закрывает записью в master, терминала человека у пробы нет
	r.watch = newTrustWatchWithCallbacks(home, addDirsFromFlags(flags, home), func(win trustWindow) {
		defer r.recovered()
		c.handleTrustWindow(win, r.watch)
	}, trustWatchCallbacks{observed: func(win trustWindow) { r.windows = append(r.windows, win.key+" "+win.dir) }})
	go r.read()
	return r, nil
}

func (r *dryRun) send(got dryResult) {
	select {
	case r.done <- got:
	default:
	}
}

func (r *dryRun) recovered() {
	if v := recover(); v != nil {
		r.send(dryResult{panicValue: v})
	}
}

// read passes the output to the window watch until the banner or the end of claude.
func (r *dryRun) read() {
	defer r.recovered()
	buf := make([]byte, dryTailBytes)
	for {
		n, err := r.master.Read(buf)
		if n > 0 {
			r.mu.Lock()
			r.last = append(r.last, buf[:n]...)
			r.last = slices.Clone(r.last[max(0, len(r.last)-dryTailBytes):])
			r.mu.Unlock()
			if _, err := dryObserve(r.watch, buf[:n]); err != nil { //nolint:silent-error-handling // ошибку печатает dryVerdict
				r.send(dryResult{panicValue: err})
				return
			}
			if r.watch.repl.Load() {
				r.send(dryResult{})
				return
			}
		}
		if err != nil { //nolint:silent-error-handling // конец вывода pty — это EIO: claude вышел, исход решает dryVerdict
			r.send(dryResult{screen: "claude завершился: " + r.tail(), eof: true})
			return
		}
	}
}

func (r *dryRun) tail() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return string(r.last)
}

func (r *dryRun) stop() (waitErr, stopErr error) {
	r.watch.close()
	_, stopErr = proc.StopChild(r.cmd.Process.Pid, dryStopWait, func() error { return r.cmd.Process.Signal(syscall.SIGTERM) })
	waitErr = r.cmd.Wait()
	return waitErr, errors.Join(stopErr, r.master.Close())
}

// dryVerdict turns the outcome into the exit code. A signal counts only when claude ended by itself: a claude that
// outlives SIGTERM is killed by StopChild, and that says nothing about the version.
func dryVerdict(got *dryResult, waitErr error, windows []string, out io.Writer) int {
	if got.panicValue != nil {
		fmt.Fprintln(out, "dry: ошибка разбора окна:", got.panicValue)
		return restart.DryStartFailed
	}
	var exit *exec.ExitError
	if got.eof && errors.As(waitErr, &exit) {
		if status, ok := exit.Sys().(syscall.WaitStatus); ok && status.Signaled() {
			fmt.Fprintln(out, "dry: claude завершён сигналом", status.Signal())
			switch status.Signal() {
			case syscall.SIGKILL, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGINT:
				return restart.DryStartUnavailable
			}
			return restart.DryStartFailed // SIGSEGV, SIGABRT, SIGILL и подобное — упала сама версия
		}
	}
	if got.screen == "" {
		for _, win := range windows {
			fmt.Fprintln(out, "dry: пройдено окно", win)
		}
		fmt.Fprintln(out, "dry: баннер беседы")
		return restart.DryStartSuccess
	}
	clean, parseErr := dryScreen(got.screen)
	if parseErr != nil {
		fmt.Fprintln(out, "dry: ошибка разбора окна:", parseErr)
		return restart.DryStartFailed
	}
	for len(clean) > dryTextBytes {
		_, n := utf8.DecodeRuneInString(clean)
		clean = clean[n:]
	}
	fmt.Fprintln(out, "dry: поле ввода не найдено:", clean)
	return restart.DryStartFailed
}

func dryScreen(raw string) (clean string, parseErr any) {
	defer func() { parseErr = recover() }()
	clean = strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && r != '\n' {
			return -1
		}
		return r
	}, string(bytes.ReplaceAll(trustScreenText([]byte(raw)), []byte{0}, nil))))
	return clean, nil
}
