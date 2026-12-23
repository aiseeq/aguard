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

	"github.com/aiseeq/aguard/internal/restart"
	"github.com/aiseeq/akit/v2/proc"
	"github.com/creack/pty"
)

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
	// The sentinel is configured alongside the user's hooks; disableAllHooks must prevent it from running too.
	settings, err := json.Marshal(map[string]any{
		"disableAllHooks": true,
		"env":             map[string]string{"TMPDIR": dir, "CLAUDE_CODE_TMPDIR": dir},
		"hooks":           map[string]any{"SessionStart": []any{map[string]any{"hooks": []any{map[string]string{"type": "command", "command": `touch "$CLAUDE_CONFIG_DIR/dry-hook-fired"`}}}}},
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
	c := &console{master: master}
	var watch *trustWatch
	watch = newTrustWatch(home, addDirsFromFlags(flags, home), func(win trustWindow) { c.handleTrustWindow(win, watch) })
	done := make(chan string, 1)
	var mu sync.Mutex
	var last []byte
	go func() {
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
				_, _ = watch.Write(buf[:n])
				if watch.repl.Load() {
					done <- ""
					return
				}
			}
			if err != nil {
				done <- "claude завершился: " + string(last)
				return
			}
		}
	}()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	var screen string
	select {
	case screen = <-done:
	case <-timer.C:
		mu.Lock()
		screen = "тайм-аут: " + string(last)
		mu.Unlock()
	case sig := <-signals:
		screen = "остановлена: " + sig.String()
	}
	watch.close()
	_, stopErr := proc.StopChild(cmd.Process.Pid, 500*time.Millisecond, func() error { return cmd.Process.Signal(syscall.SIGTERM) })
	_ = cmd.Wait()
	_ = master.Close()
	if stopErr != nil {
		fmt.Fprintln(out, "dry stop:", stopErr)
		return restart.DryStartUnavailable
	}
	if _, err := os.Stat(filepath.Join(dir, "dry-hook-fired")); err == nil {
		fmt.Fprintln(out, "dry: проверочный хук сработал")
		return restart.DryStartFailed
	} else if !os.IsNotExist(err) {
		fmt.Fprintln(out, "dry: проверка хуков:", err)
		return restart.DryStartUnavailable
	}
	if screen == "" {
		fmt.Fprintln(out, "dry: баннер беседы; проверочный хук не сработал")
		return restart.DryStartSuccess
	}
	clean := strings.TrimSpace(string(bytes.ReplaceAll(trustScreenText([]byte(screen)), []byte{0}, nil)))
	if len(clean) > 1000 {
		clean = clean[len(clean)-1000:]
	}
	fmt.Fprintln(out, "dry: поле ввода не найдено:", clean)
	return restart.DryStartFailed
}
