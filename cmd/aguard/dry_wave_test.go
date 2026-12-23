package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/cllog"
	"github.com/aiseeq/aguard/internal/config"
	"github.com/aiseeq/aguard/internal/restart"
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
	w.SetDryProbe(func() (string, error, bool) { <-release; return "unknown window", errors.New("unknown"), false })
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
			if !strings.Contains(msg, "unknown window") {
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
	if _, err, infra := a.dryWaveProbe(); err == nil || !infra {
		t.Fatalf("missing cl: %v %v", err, infra)
	}
	if err := os.MkdirAll(filepath.Join(a.home, "bin"), 0700); err != nil {
		t.Fatal(err)
	}
	cl := filepath.Join(a.home, "bin", "cl")
	if err := os.WriteFile(cl, []byte("#!/bin/sh\nprintf 'old cl help\\n'\n"), 0700); err != nil {
		t.Fatal(err)
	}
	if _, err, infra := a.dryWaveProbe(); err == nil || !infra {
		t.Fatalf("old cl: %v %v", err, infra)
	}
	if err := os.WriteFile(cl, []byte("#!/bin/sh\nif [ \"$1\" = --cl-help ]; then echo --cl-dry-start; else echo unknown-window; exit 1; fi\n"), 0700); err != nil {
		t.Fatal(err)
	}
	if text, err, infra := a.dryWaveProbe(); err == nil || infra || !strings.Contains(text, "unknown-window") {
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
	if _, err, infra := a.dryWaveProbe(); err == nil || !infra {
		t.Fatalf("timeout: %v infra=%v", err, infra)
	}
}
