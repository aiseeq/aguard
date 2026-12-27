package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/aiseeq/aguard/internal/cllog"
	"github.com/aiseeq/aguard/internal/restart"
	"github.com/aiseeq/akit/v2/proc"
	"golang.org/x/sys/unix"
)

func TestDryStart(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	for _, tc := range []struct {
		name, script, want string
		code               int
		timeout            time.Duration
	}{
		{"banner", "printf 'Claude Code v2.1.0\\n'; sleep 10", "баннер", 0, 10 * time.Second},
		{"unknown", "printf 'unknown dialog\\n'; sleep 10", "unknown dialog", restart.DryStartFailed, 100 * time.Millisecond},
		{"unknown ignores SIGTERM", "trap '' TERM; printf 'unknown dialog\\n'; exec sleep 10", "unknown dialog", restart.DryStartFailed, 100 * time.Millisecond},
		{"banner ignores SIGTERM", "trap '' TERM; printf 'Claude Code v2.1.0\\n'; exec sleep 10", "баннер", 0, 10 * time.Second},
		// USR1, а не SEGV: сигнал без дампа памяти не будит systemd-coredump и окно сбоев KDE.
		{"crash", "kill -USR1 $$", "сигналом user defined signal 1", restart.DryStartFailed, 10 * time.Second},
		{"stopped from outside", "kill -TERM $$", "сигналом terminated", restart.DryStartUnavailable, 10 * time.Second},
		{"early exit", "exit 1", "claude завершился", restart.DryStartFailed, 10 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			home := t.TempDir()
			bin := filepath.Join(home, "fake")
			if err := os.WriteFile(bin, []byte("#!/bin/sh\n"+tc.script+"\n"), 0700); err != nil {
				t.Fatal(err)
			}
			var out bytes.Buffer
			if got := dryStart(bin, home, tc.timeout, &out); got != tc.code || !strings.Contains(out.String(), tc.want) {
				t.Fatalf("code=%d output=%q", got, out.String())
			}
		})
	}
}

func TestDryStartIsolation(t *testing.T) {
	runtimeDir := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", runtimeDir)
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, ".claude"), 0700); err != nil {
		t.Fatal(err)
	}
	for path, contents := range map[string]string{".claude.json": "{}", ".claude/settings.json": "{}", ".claude/.credentials.json": "{}"} {
		if err := os.WriteFile(filepath.Join(home, path), []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
	}
	log := filepath.Join(home, "observed")
	t.Setenv("DRY_TEST_LOG", log)
	bin := filepath.Join(home, "fake")
	script := "#!/bin/sh\nprintf '%s\\n' \"$PWD\" \"$CLAUDE_CONFIG_DIR\" \"$CLAUDE_CODE_CHILD_SESSION\" \"$CLAUDE_CODE_SKIP_PROMPT_HISTORY\" \"$CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC\" \"$@\" > \"$DRY_TEST_LOG\"\nprintf 'Claude Code v2.1.0\\n'\nsleep 10\n"
	if err := os.WriteFile(bin, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if got := dryStart(bin, home, time.Second, &out); got != 0 {
		t.Fatalf("code=%d %s", got, out.String())
	}
	data, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(string(data), "\n")
	if len(lines) < 6 || lines[0] != home || filepath.Dir(lines[1]) != runtimeDir || lines[2] != "1" || lines[3] != "1" || lines[4] != "1" {
		t.Fatalf("environment: %q", data)
	}
	if !strings.Contains(string(data), "--strict-mcp-config") {
		t.Fatalf("MCP isolation missing: %q", data)
	}
	if !strings.Contains(string(data), `"disableAllHooks":true`) {
		t.Fatalf("settings: %q", data)
	}
	if _, err := os.Stat(lines[1]); !os.IsNotExist(err) {
		t.Fatalf("temporary config was not removed: %v", err)
	}
}

func TestDryStartStopsChild(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	home := t.TempDir()
	pidFile := filepath.Join(home, "child.pid")
	t.Setenv("DRY_TEST_PID", pidFile)
	bin := filepath.Join(home, "fake")
	script := "#!/bin/sh\nsleep 10 &\nprintf '%s' \"$!\" > \"$DRY_TEST_PID\"\nprintf 'unknown window\\n'\nwait\n"
	if err := os.WriteFile(bin, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if got := dryStart(bin, home, 150*time.Millisecond, &out); got != restart.DryStartFailed {
		t.Fatalf("code=%d %s", got, out.String())
	}
	pid, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	stat, err := os.ReadFile(filepath.Join("/proc", string(pid), "stat"))
	if err == nil && !strings.Contains(string(stat), ") Z ") {
		t.Fatalf("child still running: %s", stat)
	}
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
}

func TestDryClaudeStopsWave(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	home := t.TempDir()
	bin := filepath.Join(home, "claude")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nprintf 'unknown window\\n'\nexit 1\n"), 0700); err != nil {
		t.Fatal(err)
	}
	state := filepath.Join(home, "wave.json")
	journal := filepath.Join(home, "cl.log")
	w := restart.NewWave(state, journal, &cllog.Log{}, slog.New(slog.NewTextHandler(io.Discard, nil)), false)
	w.SetDryProbe(context.Background(), func() (string, error, bool) {
		var output bytes.Buffer
		if code := dryStart(bin, home, time.Second, &output); code != 0 {
			return output.String(), errors.New("dry failed"), code != restart.DryStartFailed
		}
		return output.String(), nil, false
	})
	now := time.Now()
	ask := func() restart.Answer {
		a := restart.Answer{Verdict: restart.Verdict{Restart: true}, Name: "live", SessionID: "session", Installed: "new"}
		w.Apply(&a, now, false)
		return a
	}
	if a := ask(); a.Restart || len(a.Against) == 0 || a.Against[len(a.Against)-1].Code != "wave_probe" {
		t.Fatalf("first: %+v", a)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		a := ask()
		if a.Wave != "" {
			if a.Restart || !strings.Contains(a.Wave, "unknown window") {
				t.Fatalf("broken: %+v", a)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("probe not finished")
		}
		time.Sleep(time.Millisecond)
	}
	w = restart.NewWave(state, journal, &cllog.Log{}, slog.New(slog.NewTextHandler(io.Discard, nil)), false)
	if a := ask(); a.Restart || a.Wave == "" {
		t.Fatalf("lost after service restart: %+v", a)
	}
}

func TestDryMissingClaudeIsInfrastructureFailure(t *testing.T) {
	cmd := exec.Command(os.Args[0], "--cl-dry-start")
	cmd.Env = []string{"CL_TEST_RUN_MAIN=1", "HOME=" + t.TempDir(), "PATH=" + t.TempDir()}
	output, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 2 || !strings.Contains(string(output), "dry setup") {
		t.Fatalf("exit=%v output=%s", err, output)
	}
}

func TestDryCredentialsContainNoRealTokens(t *testing.T) {
	home, dir := t.TempDir(), t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, ".claude"), 0o700); err != nil {
		t.Fatal(err)
	}
	credentials := `{"claudeAiOauth":{"accessToken":"real-access-secret","refreshToken":"real-refresh-secret","refreshTokenExpiresAt":123,"expiresAt":42,"scopes":["user:profile"],"subscriptionType":"max","rateLimitTier":"tier"},"extraSecret":"other-secret"}`
	if err := os.WriteFile(filepath.Join(home, ".claude", ".credentials.json"), []byte(credentials), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := dryCredentials(home, dir); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(dir, ".credentials.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"real-access-secret", "real-refresh-secret", "refreshToken", "other-secret"} {
		if bytes.Contains(b, []byte(secret)) {
			t.Fatalf("copied forbidden %q", secret)
		}
	}
	var got struct {
		OAuth struct {
			AccessToken      string   `json:"accessToken"`
			ExpiresAt        int64    `json:"expiresAt"`
			Scopes           []string `json:"scopes"`
			SubscriptionType string   `json:"subscriptionType"`
			RateLimitTier    string   `json:"rateLimitTier"`
		} `json:"claudeAiOauth"`
	}
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	if got.OAuth.AccessToken != "cl-dry-fake-access-token" || got.OAuth.ExpiresAt <= time.Now().Add(365*24*time.Hour).UnixMilli() || len(got.OAuth.Scopes) != 1 || got.OAuth.Scopes[0] != "user:profile" || got.OAuth.SubscriptionType != "max" || got.OAuth.RateLimitTier != "tier" {
		t.Fatalf("metadata: %+v", got.OAuth)
	}
}

func TestDryCredentialsSeenByClaude(t *testing.T) {
	runtimeDir, home := t.TempDir(), t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", runtimeDir)
	if err := os.MkdirAll(filepath.Join(home, ".claude"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".claude", ".credentials.json"), []byte(`{"claudeAiOauth":{"accessToken":"real-access","refreshToken":"real-refresh","scopes":["user:profile"]}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	observed := filepath.Join(home, "observed-credentials")
	t.Setenv("DRY_TEST_LOG", observed)
	bin := filepath.Join(home, "fake")
	script := "#!/bin/sh\n/bin/cat \"$CLAUDE_CONFIG_DIR/.credentials.json\" > \"$DRY_TEST_LOG\"\nprintf 'Claude Code v2.1.0\\n'\n"
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if got := dryStart(bin, home, time.Second, &out); got != restart.DryStartSuccess {
		t.Fatalf("code=%d %s", got, out.String())
	}
	b, err := os.ReadFile(observed)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(b, []byte("real-access")) || bytes.Contains(b, []byte("real-refresh")) || bytes.Contains(b, []byte("refreshToken")) || !bytes.Contains(b, []byte("cl-dry-fake-access-token")) {
		t.Fatalf("unexpected credentials: %s", b)
	}
}

func TestDryRuntimeCleanedOnSIGTERM(t *testing.T) {
	runtimeDir, home := t.TempDir(), t.TempDir()
	fifo := filepath.Join(home, "ready")
	if err := unix.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	pipe, err := os.OpenFile(fifo, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer pipe.Close()
	claude := filepath.Join(home, "claude")
	script := "#!/bin/sh\nprintf '%s\\n' \"$CLAUDE_CONFIG_DIR\" > \"$DRY_TEST_READY\"\nexec /bin/sleep 10\n"
	if err := os.WriteFile(claude, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], "--cl-dry-start")
	cmd.Env = []string{"CL_TEST_RUN_MAIN=1", "HOME=" + home, "PATH=" + home, "XDG_RUNTIME_DIR=" + runtimeDir, "DRY_TEST_READY=" + fifo}
	reader, stderr, err := os.Pipe() // служба вышла раньше cl: читать его вывод уже некому
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = stderr
	if err := errors.Join(cmd.Start(), stderr.Close(), reader.Close()); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if cmd.ProcessState == nil {
			_, _ = proc.StopChild(cmd.Process.Pid, 0, func() error { return cmd.Process.Kill() })
			_ = cmd.Wait()
		}
	}()
	ready := make(chan string, 1)
	go func() { line, _ := bufio.NewReader(pipe).ReadString('\n'); ready <- strings.TrimSpace(line) }()
	var dir string
	select {
	case dir = <-ready:
	case <-time.After(2 * time.Second):
		_, _ = proc.StopChild(cmd.Process.Pid, 0, func() error { return cmd.Process.Kill() })
		_ = cmd.Wait()
		t.Fatal("fake claude did not start")
	}
	if filepath.Dir(dir) != runtimeDir {
		t.Fatalf("runtime directory: %s", dir)
	}
	if _, err := proc.StopChild(cmd.Process.Pid, 3*time.Second, func() error { return cmd.Process.Signal(syscall.SIGTERM) }); err != nil {
		t.Fatal(err)
	}
	waitErr := cmd.Wait()
	var exit *exec.ExitError
	if !errors.As(waitErr, &exit) || exit.ExitCode() != restart.DryStartUnavailable {
		t.Fatalf("exit on SIGTERM: %v", waitErr)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("probe directory remains: %v", err)
	}
}

func TestDryRuntimeCleanedOnSetupError(t *testing.T) {
	runtimeDir, home := t.TempDir(), t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", runtimeDir)
	if err := os.MkdirAll(filepath.Join(home, ".claude"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".claude", ".credentials.json"), []byte("not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if got := dryStart("unused", home, time.Second, &out); got != restart.DryStartUnavailable {
		t.Fatalf("code=%d output=%s", got, out.String())
	}
	entries, err := os.ReadDir(runtimeDir)
	if err != nil || len(entries) != 0 {
		t.Fatalf("temporary directory remains: %v, %v", entries, err)
	}
}

func TestDryWindowParserPanicIsBroken(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	home := t.TempDir()
	bin := filepath.Join(home, "fake")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nprintf 'window\\n'\nsleep 10\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	old := dryObserve
	dryObserve = func(*trustWatch, []byte) (int, error) { panic("window parser") }
	defer func() { dryObserve = old }()
	var out bytes.Buffer
	if code := dryStart(bin, home, time.Second, &out); code != restart.DryStartFailed || !strings.Contains(out.String(), "window parser") {
		t.Fatalf("code=%d output=%q", code, out.String())
	}
}

func TestDryScreenSanitizesControls(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	home := t.TempDir()
	bin := filepath.Join(home, "fake")
	script := "#!/bin/sh\nprintf '%s\\001\\033[4Cя' '" + strings.Repeat("я", 600) + "'\nexit 1\n"
	if err := os.WriteFile(bin, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if code := dryStart(bin, home, time.Second, &out); code != restart.DryStartFailed {
		t.Fatalf("code=%d output=%q", code, out.String())
	}
	if strings.ContainsRune(out.String(), '\x01') || !utf8.ValidString(out.String()) {
		t.Fatalf("invalid output %q", out.String())
	}
}

func TestDryReportsPassedTrustWindow(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	home := t.TempDir()
	own := filepath.Join(home, ".cache", "worktrees")
	if err := os.MkdirAll(own, 0700); err != nil {
		t.Fatal(err)
	}
	raw := replaceAddDir(t, firstScreen(readTrust(t, "testdata/trust-dialog-2.1.326.raw")), own)
	fixture := filepath.Join(home, "dialog")
	if err := os.WriteFile(fixture, raw, 0600); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(home, "fake")
	script := "#!/bin/sh\n/bin/cat " + shellQuote(fixture) + "\nprintf 'Claude Code v2.1.0\\n'\nsleep 10\n"
	if err := os.WriteFile(bin, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if code := dryStart(bin, home, time.Second, &out); code != restart.DryStartSuccess || !strings.Contains(out.String(), "пройдено окно add-dir "+own) {
		t.Fatalf("code=%d output=%q", code, out.String())
	}
}

func TestDryClaudeKilledBySignalIsUnavailable(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	home := t.TempDir()
	fifo := filepath.Join(home, "pid")
	if err := unix.Mkfifo(fifo, 0600); err != nil {
		t.Fatal(err)
	}
	pipe, err := os.OpenFile(fifo, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer pipe.Close()
	t.Setenv("DRY_SIGNAL_FIFO", fifo)
	bin := filepath.Join(home, "fake")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nprintf '%s\\n' \"$$\" > \"$DRY_SIGNAL_FIFO\"\nexec /bin/sleep 10\n"), 0700); err != nil {
		t.Fatal(err)
	}
	type outcome struct {
		code int
		text string
	}
	done := make(chan outcome, 1)
	go func() {
		var out bytes.Buffer
		code := dryStart(bin, home, time.Second, &out)
		done <- outcome{code, out.String()}
	}()
	pidLine := make(chan string, 1)
	go func() { line, _ := bufio.NewReader(pipe).ReadString('\n'); pidLine <- line }()
	var line string
	select {
	case line = <-pidLine:
	case <-time.After(2 * time.Second):
		t.Fatal("fake claude did not start")
	}
	pid, err := strconv.Atoi(strings.TrimSpace(line))
	if err != nil {
		t.Fatal(err)
	}
	p, err := os.FindProcess(pid)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := proc.StopChild(pid, 0, func() error { return p.Kill() }); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-done:
		if got.code != restart.DryStartUnavailable || !strings.Contains(got.text, "сигналом") {
			t.Fatalf("code=%d text=%q", got.code, got.text)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("dry probe did not stop")
	}
}

// Проба не наследует следов сессии-родителя; остальные переменные на месте.
func TestDryEnvWithoutParentSession(t *testing.T) {
	marks := []string{"CLAUDE_CODE_SESSION_NAME", "CLAUDE_PID", "CLAUDE_CODE_SESSION_ID", "CLAUDECODE", "CLAUDE_CODE_ENTRYPOINT"}
	for _, name := range append([]string{"CL_TEST_KEPT"}, marks...) {
		t.Setenv(name, "parent")
	}
	env := dryEnv(t.TempDir())
	for _, name := range marks {
		if i := slices.IndexFunc(env, func(e string) bool { return strings.HasPrefix(e, name+"=") }); i >= 0 {
			t.Errorf("в окружении пробы осталось %s", env[i])
		}
	}
	if !slices.Contains(env, "CL_TEST_KEPT=parent") {
		t.Error("чужая переменная пропала")
	}
}
