package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/aiseeq/aguard/internal/restart"
	"github.com/aiseeq/akit/v2/proc"
	"github.com/creack/pty"
)

var dryObserve = (*trustWatch).Write

// dryStart uses isolated settings and non-secret account metadata, leaving the live registry untouched.
func dryStart(claude, home string, timeout time.Duration, out io.Writer) int {
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
	defer signal.Stop(signals)
	dir, err := os.MkdirTemp(os.Getenv("XDG_RUNTIME_DIR"), "cl-dry-")
	if err != nil {
		fmt.Fprintln(out, "dry setup:", err)
		return restart.DryStartUnavailable
	}
	defer os.RemoveAll(dir)
	for _, pair := range [][2]string{{filepath.Join(home, ".claude.json"), ".claude.json"}, {filepath.Join(home, ".claude", "settings.json"), "settings.json"}} {
		b, err := os.ReadFile(pair[0])
		if os.IsNotExist(err) {
			continue
		}
		if err == nil {
			err = os.WriteFile(filepath.Join(dir, pair[1]), b, 0600)
		}
		if err != nil {
			fmt.Fprintln(out, "dry setup:", err)
			return restart.DryStartUnavailable
		}
	}
	if err := dryCredentials(home, dir); err != nil {
		fmt.Fprintln(out, "dry setup:", err)
		return restart.DryStartUnavailable
	}
	select {
	case sig := <-signals:
		fmt.Fprintln(out, "dry setup: остановлена:", sig)
		return restart.DryStartUnavailable
	default:
	}
	flags := sessionFlags(home)
	settings, err := json.Marshal(map[string]any{
		"disableAllHooks": true,
		"env":             map[string]string{"TMPDIR": dir, "CLAUDE_CODE_TMPDIR": dir},
	})
	if err != nil {
		fmt.Fprintln(out, "dry setup:", err)
		return restart.DryStartUnavailable
	}
	args := append(flags, "--settings", string(settings), "--strict-mcp-config", "--no-chrome", "--prompt-suggestions", "false")
	cmd := exec.Command(claude, args...)
	cmd.Dir = home
	env := os.Environ()
	for _, key := range []string{"CLAUDE_CONFIG_DIR=", "CLAUDE_CODE_CHILD_SESSION=", "CLAUDE_CODE_SKIP_PROMPT_HISTORY=", "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=", "CLAUDE_CODE_SESSION_ID=", "CLAUDE_CODE_ENTRYPOINT=", "CLAUDE_CODE_TMPDIR=", "CLAUDE_PID=", "CLAUDECODE=", "TMPDIR=", "TERM=", "XDG_CONFIG_HOME=", "XDG_CACHE_HOME=", "XDG_STATE_HOME=", "XDG_RUNTIME_DIR="} {
		filtered := env[:0]
		for _, e := range env {
			if !strings.HasPrefix(e, key) {
				filtered = append(filtered, e)
			}
		}
		env = filtered
	}
	cmd.Env = append(env, "CLAUDE_CONFIG_DIR="+dir, "CLAUDE_CODE_CHILD_SESSION=1", "CLAUDE_CODE_SKIP_PROMPT_HISTORY=1", "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1", "TMPDIR="+dir, "CLAUDE_CODE_TMPDIR="+dir, "TERM=xterm-256color", "XDG_CONFIG_HOME="+filepath.Join(dir, "xdg-config"), "XDG_CACHE_HOME="+filepath.Join(dir, "xdg-cache"), "XDG_STATE_HOME="+filepath.Join(dir, "xdg-state"), "XDG_RUNTIME_DIR="+dir)
	master, err := pty.StartWithSize(cmd, &pty.Winsize{Rows: 40, Cols: 120})
	if err != nil {
		fmt.Fprintln(out, "dry pty:", err)
		return restart.DryStartUnavailable
	}
	type result struct {
		screen     string
		eof        bool
		panicValue any
	}
	done := make(chan result, 1)
	send := func(r result) {
		select {
		case done <- r:
		default:
		}
	}
	var windows []string
	c := &console{master: master, note: func(s string) { fmt.Fprintln(out, "dry:", s) }}
	var watch *trustWatch
	watch = newTrustWatchWithCallbacks(home, addDirsFromFlags(flags, home), func(win trustWindow) {
		defer func() {
			if r := recover(); r != nil {
				send(result{panicValue: r})
			}
		}()
		c.handleTrustWindow(win, watch)
	}, trustWatchCallbacks{observed: func(win trustWindow) { windows = append(windows, fmt.Sprintf("%s %s", win.key, win.dir)) }})
	cleaned := false
	defer func() {
		if !cleaned {
			watch.close()
			_, _ = proc.StopChild(cmd.Process.Pid, 0, func() error { return cmd.Process.Kill() })
			_ = cmd.Wait()
			_ = master.Close()
		}
	}()
	var mu sync.Mutex
	var last []byte
	go func() {
		defer func() {
			if r := recover(); r != nil {
				send(result{panicValue: r})
			}
		}()
		buf := make([]byte, 4096)
		for {
			n, err := master.Read(buf)
			if n > 0 {
				mu.Lock()
				last = append(last, buf[:n]...)
				if len(last) > 4096 {
					last = append([]byte(nil), last[len(last)-4096:]...)
				}
				mu.Unlock()
				_, _ = dryObserve(watch, buf[:n])
				if watch.repl.Load() {
					send(result{})
					return
				}
			}
			if err != nil {
				send(result{screen: "claude завершился: " + string(last), eof: true})
				return
			}
		}
	}()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	var got result
	interrupted := false
	select {
	case got = <-done:
	case <-timer.C:
		mu.Lock()
		got.screen = "тайм-аут: " + string(last)
		mu.Unlock()
	case sig := <-signals:
		interrupted = true
		got.screen = "остановлена: " + sig.String()
	}
	watch.close()
	stopped, stopErr := proc.StopChild(cmd.Process.Pid, 500*time.Millisecond, func() error { return cmd.Process.Signal(syscall.SIGTERM) })
	waitErr := cmd.Wait()
	_ = master.Close()
	cleaned = true
	select {
	case <-signals:
		interrupted = true
	default:
	}
	if stopErr != nil {
		fmt.Fprintln(out, "dry stop:", stopErr)
		return restart.DryStartUnavailable
	}
	if interrupted {
		fmt.Fprintln(out, "dry: запуск остановлен")
		return restart.DryStartUnavailable
	}
	if got.panicValue != nil {
		fmt.Fprintln(out, "dry: ошибка разбора окна:", got.panicValue)
		return restart.DryStartFailed
	}
	if exit, ok := waitErr.(*exec.ExitError); ok {
		if status, ok := exit.Sys().(syscall.WaitStatus); ok && status.Signaled() && (got.eof || stopped.AlreadyExited || status.Signal() == syscall.SIGKILL) {
			fmt.Fprintln(out, "dry: claude завершён сигналом", status.Signal())
			return restart.DryStartUnavailable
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
	for len(clean) > 1000 {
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
