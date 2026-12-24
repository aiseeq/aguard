package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/cllog"
	"github.com/aiseeq/aguard/internal/config"
	"github.com/aiseeq/aguard/internal/restart"
	"github.com/aiseeq/akit/v2/proc"
	"golang.org/x/sys/unix"
)

func TestDryWaveLetters(t *testing.T) {
	a, _ := testIOApp(t)
	a.home = t.TempDir()
	if err := os.MkdirAll(filepath.Dir(cllog.Path(a.home)), 0700); err != nil {
		t.Fatal(err)
	}
	channels := liveNamed(t, a, "lead", waveMaster)
	w := a.newWave(false)
	release := make(chan struct{})
	w.SetDryProbe(context.Background(), func() (string, error, bool) { <-release; return "unknown window", errors.New("unknown"), false })
	now := time.Now()
	ask := func() restart.Answer {
		ans := restart.Answer{Verdict: restart.Verdict{Restart: true}, Name: "x", SessionID: "id", Installed: "2.1.999"}
		w.Apply(&ans, now, false)
		return ans
	}
	if a := ask(); a.Restart || len(a.Against) == 0 || a.Against[len(a.Against)-1].Code != "wave_probe" {
		t.Fatalf("before probe: %+v", a)
	}
	close(release)
	deadline := time.Now().Add(time.Second)
	for {
		ans := ask()
		if ans.Wave != "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("probe did not finish")
		}
		time.Sleep(time.Millisecond)
	}
	cfg := &config.Config{Lead: "lead"}
	if err := a.waveLetter(cfg, now); err != nil {
		t.Fatal(err)
	}
	a.waveSent = nil
	if err := a.waveLetter(cfg, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	for _, who := range []string{"lead", waveMaster} {
		select {
		case msg := <-channels[who]:
			if !strings.Contains(msg, "пустой запуск версии 2.1.999 не дошёл до беседы") || !strings.Contains(msg, "unknown window") || strings.Contains(msg, "сессия пустая проба") {
				t.Fatal(msg)
			}
		case <-time.After(time.Second):
			t.Fatalf("no letter to %s", who)
		}
		select {
		case msg := <-channels[who]:
			t.Fatalf("duplicate to %s: %s", who, msg)
		default:
		}
	}
	w = a.newWave(false)
	if ans := ask(); ans.Restart || !strings.Contains(ans.Wave, "unknown window") {
		t.Fatalf("after restart: %+v", ans)
	}
}

func TestDryWaveProbeInfrastructure(t *testing.T) {
	a, _ := testIOApp(t)
	a.home = t.TempDir()
	if _, err, infra := a.dryWaveProbe(context.Background()); err == nil || !infra {
		t.Fatalf("missing cl: %v %v", err, infra)
	}
	if err := os.MkdirAll(filepath.Join(a.home, "bin"), 0700); err != nil {
		t.Fatal(err)
	}
	cl := filepath.Join(a.home, "bin", "cl")
	if err := os.WriteFile(cl, []byte("#!/bin/sh\nprintf 'old cl help\\n'\n"), 0700); err != nil {
		t.Fatal(err)
	}
	if _, err, infra := a.dryWaveProbe(context.Background()); err == nil || !infra {
		t.Fatalf("old cl: %v %v", err, infra)
	}
	if err := os.WriteFile(cl, []byte("#!/bin/sh\nif [ \"$1\" = --cl-help ]; then echo --cl-dry-start; else echo unknown-window; exit 10; fi\n"), 0700); err != nil {
		t.Fatal(err)
	}
	if text, err, infra := a.dryWaveProbe(context.Background()); err == nil || infra || !strings.Contains(text, "unknown-window") {
		t.Fatalf("broken: %q %v %v", text, err, infra)
	}
}

func TestDryWaveProbeTimeoutIsInfrastructure(t *testing.T) {
	if dryWaveTimeout != restart.WaveWait+15*time.Second {
		t.Fatalf("service timeout: %s", dryWaveTimeout)
	}
	a, _ := testIOApp(t)
	a.home = t.TempDir()
	if err := os.MkdirAll(filepath.Join(a.home, "bin"), 0o700); err != nil {
		t.Fatal(err)
	}
	cl := filepath.Join(a.home, "bin", "cl")
	script := "#!/bin/sh\nif [ \"$1\" = --cl-help ]; then echo --cl-dry-start; else exec /bin/sleep 10; fi\n"
	if err := os.WriteFile(cl, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	old := dryWaveTimeout
	dryWaveTimeout = 50 * time.Millisecond
	defer func() { dryWaveTimeout = old }()
	if _, err, infra := a.dryWaveProbe(context.Background()); err == nil || !infra {
		t.Fatalf("timeout: %v infra=%v", err, infra)
	}
}

func TestDryWaveServiceWiring(t *testing.T) {
	a, _ := testIOApp(t)
	a.home = t.TempDir()
	if err := os.MkdirAll(filepath.Join(a.home, "bin"), 0700); err != nil {
		t.Fatal(err)
	}
	cl := filepath.Join(a.home, "bin", "cl")
	script := "#!/bin/sh\nif [ \"$1\" = --cl-help ]; then echo --cl-dry-start; else echo unknown-window; exit 10; fi\n"
	if err := os.WriteFile(cl, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	j := a.restartJudge(ctx)
	ans := restart.Answer{Verdict: restart.Verdict{Restart: true}, Name: "a", SessionID: "id-a", Installed: "2.1.999"}
	j.Wave.Apply(&ans, time.Now(), false)
	if ans.Restart || len(ans.Against) == 0 || ans.Against[len(ans.Against)-1].Code != "wave_probe" {
		t.Fatalf("service did not start probe: %+v", ans)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		s, _ := restart.ReadWave(a.wavePath())
		if s.Broken != nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("service probe did not finish")
		}
		time.Sleep(time.Millisecond)
	}
}

func TestDryWaveProbeCodes(t *testing.T) {
	a, _ := testIOApp(t)
	a.home = t.TempDir()
	if err := os.MkdirAll(filepath.Join(a.home, "bin"), 0700); err != nil {
		t.Fatal(err)
	}
	cl := filepath.Join(a.home, "bin", "cl")
	for _, tc := range []struct {
		code  int
		infra bool
	}{{1, true}, {2, true}, {10, false}, {137, true}} {
		script := fmt.Sprintf("#!/bin/sh\nif [ \"$1\" = --cl-help ]; then echo --cl-dry-start; else exit %d; fi\n", tc.code)
		if err := os.WriteFile(cl, []byte(script), 0700); err != nil {
			t.Fatal(err)
		}
		_, err, infra := a.dryWaveProbe(context.Background())
		if err == nil || infra != tc.infra {
			t.Fatalf("code %d: err=%v infra=%v", tc.code, err, infra)
		}
	}

}

func TestDryWaveStatusOutput(t *testing.T) {
	a, _ := testIOApp(t)
	var out strings.Builder
	a.out = &out
	for _, tc := range []struct{ status, want string }{{"running", "пустая проба идёт"}, {"passed", "пустая проба прошла"}, {"unavailable", "пустая проба недоступна"}} {
		out.Reset()
		printWave(a, restart.WaveState{Version: "2.1.999", DryStatus: tc.status}, time.Now())
		if !strings.Contains(out.String(), tc.want) {
			t.Fatalf("%s: %s", tc.status, out.String())
		}
	}
	out.Reset()
	broken := &restart.WaveBroken{Name: "master", Session: "s1", Line: "окно"}
	printWave(a, restart.WaveState{Version: "2.1.999", DryStatus: "running", Broken: broken}, time.Now())
	if strings.Contains(out.String(), "пустая проба идёт") {
		t.Fatalf("сломанная волна: %s", out.String())
	}
}

func TestDryWaveProbeCanceled(t *testing.T) {
	a, _ := testIOApp(t)
	a.home = t.TempDir()
	if err := os.MkdirAll(filepath.Join(a.home, "bin"), 0700); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\nif [ \"$1\" = --cl-help ]; then echo --cl-dry-start; else exec /bin/sleep 10; fi\n"
	if err := os.WriteFile(filepath.Join(a.home, "bin", "cl"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err, infra := a.dryWaveProbe(ctx); err == nil || !infra {
		t.Fatalf("cancel: %v infra=%v", err, infra)
	}
}

func TestDryWaveProbeKilledClIsUnavailable(t *testing.T) {
	a, _ := testIOApp(t)
	a.home = t.TempDir()
	if err := os.MkdirAll(filepath.Join(a.home, "bin"), 0700); err != nil {
		t.Fatal(err)
	}
	fifo := filepath.Join(a.home, "pid")
	if err := unix.Mkfifo(fifo, 0600); err != nil {
		t.Fatal(err)
	}
	pipe, err := os.OpenFile(fifo, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer pipe.Close()
	t.Setenv("DRY_SIGNAL_FIFO", fifo)
	script := "#!/bin/sh\nif [ \"$1\" = --cl-help ]; then echo --cl-dry-start; else printf '%s\\n' \"$$\" > \"$DRY_SIGNAL_FIFO\"; exec /bin/sleep 10; fi\n"
	if err := os.WriteFile(filepath.Join(a.home, "bin", "cl"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	done := make(chan bool, 1)
	go func() { _, err, infra := a.dryWaveProbe(ctx); done <- err != nil && infra }()
	pidLine := make(chan string, 1)
	go func() { line, _ := bufio.NewReader(pipe).ReadString('\n'); pidLine <- line }()
	var line string
	select {
	case line = <-pidLine:
	case <-time.After(2 * time.Second):
		t.Fatal("fake cl did not start")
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
	case ok := <-done:
		if !ok {
			t.Fatal("signal not classified as infrastructure")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("probe did not stop")
	}
}
