package restart

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func waitDry(t *testing.T, w *Wave) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for {
		w.mu.Lock()
		running := w.dryRunning != nil
		w.mu.Unlock()
		if !running {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("dry probe did not finish")
		}
		time.Sleep(time.Millisecond)
	}
}

func TestWaveDryProbe(t *testing.T) {
	for _, broken := range []bool{false, true} {
		t.Run(map[bool]string{false: "passes", true: "fails"}[broken], func(t *testing.T) {
			w := newWaveWorld(t)
			result := make(chan struct{})
			w.wave.SetDryProbe(func() (string, error, bool) {
				<-result
				if broken {
					return "unknown window", errors.New("bad"), false
				}
				return "", nil, false
			})
			wantAnswer(t, "waiting", w.ask("a", waveStart), false, waveProbeCode)
			wantAnswer(t, "still waiting", w.ask("b", waveStart), false, waveProbeCode)
			close(result)
			waitDry(t, w.wave)
			stored, err := ReadWave(w.state())
			if err != nil || (stored.Broken != nil) != broken || stored.DryPassed == broken {
				t.Fatalf("background result not stored: %+v, %v", stored, err)
			}
			a := w.ask("a", waveStart.Add(time.Second))
			if broken {
				wantAnswer(t, "broken", a, false, waveCode)
				if !strings.Contains(a.Wave, "unknown window") {
					t.Fatal(a.Wave)
				}
			} else {
				wantAnswer(t, "passed", a, true, "")
			}
			w.restart()
			if broken {
				wantAnswer(t, "after restart", w.ask("b", waveStart.Add(2*time.Second)), false, waveCode)
			} else {
				if !w.wave.state.DryPassed {
					t.Fatal("dry success was not persisted")
				}
				unexpected := make(chan struct{}, 1)
				w.wave.SetDryProbe(func() (string, error, bool) { unexpected <- struct{}{}; return "", nil, false })
				wantAnswer(t, "after restart", w.ask("a", waveStart.Add(3*time.Second)), true, "")
				select {
				case <-unexpected:
					t.Fatal("probe repeated after restart")
				default:
				}
				if err := w.wave.clear("repeat", waveStart.Add(3*time.Second)); err != nil {
					t.Fatal(err)
				}
				called := make(chan struct{}, 1)
				w.wave.SetDryProbe(func() (string, error, bool) { called <- struct{}{}; return "", nil, false })
				wantAnswer(t, "after clear", w.ask("b", waveStart.Add(4*time.Second)), false, waveProbeCode)
				select {
				case <-called:
				case <-time.After(time.Second):
					t.Fatal("probe was not repeated")
				}
				waitDry(t, w.wave)
			}
		})
	}
}

func TestWaveDryInfrastructureFailure(t *testing.T) {
	w := newWaveWorld(t)
	finished := make(chan struct{})
	w.wave.SetDryProbe(func() (string, error, bool) { defer close(finished); return "", errors.New("no pty"), true })
	wantAnswer(t, "waiting", w.ask("a", waveStart), false, waveProbeCode)
	<-finished
	waitDry(t, w.wave)
	wantAnswer(t, "fallback", w.ask("a", waveStart.Add(time.Second)), true, "")
	if w.wave.state.DryPassed || w.wave.state.Broken != nil {
		t.Fatalf("state=%+v", w.wave.state)
	}
}

func TestWaveDryAfterClear(t *testing.T) {
	w := newWaveWorld(t)
	finished := make(chan struct{}, 2)
	w.wave.SetDryProbe(func() (string, error, bool) { finished <- struct{}{}; return "unknown", errors.New("bad"), false })
	wantAnswer(t, "first", w.ask("a", waveStart), false, waveProbeCode)
	<-finished
	waitDry(t, w.wave)
	wantAnswer(t, "broken", w.ask("a", waveStart.Add(time.Second)), false, waveCode)
	if err := w.wave.clear("fixed", waveStart.Add(2*time.Second)); err != nil {
		t.Fatal(err)
	}
	wantAnswer(t, "again", w.ask("a", waveStart.Add(3*time.Second)), false, waveProbeCode)
	select {
	case <-finished:
	case <-time.After(time.Second):
		t.Fatal("second probe not started")
	}
	waitDry(t, w.wave)
}

func TestDryProbePanicFallsBack(t *testing.T) {
	w := newWaveWorld(t)
	w.wave.SetDryProbe(func() (string, error, bool) { panic("probe panic") })
	wantAnswer(t, "wait", w.ask("a", waveStart), false, waveProbeCode)
	waitDry(t, w.wave)
	wantAnswer(t, "fallback", w.ask("a", waveStart.Add(time.Second)), true, "")
	if w.wave.state.Broken != nil || !strings.Contains(w.log.String(), "probe panic") {
		t.Fatalf("state=%+v log=%s", w.wave.state, w.log.String())
	}
}

func TestDryResultWriteRetriedWithoutRelaunch(t *testing.T) {
	for _, broken := range []bool{false, true} {
		t.Run(map[bool]string{false: "success", true: "failure"}[broken], func(t *testing.T) {
			w := newWaveWorld(t)
			release := make(chan struct{})
			var starts atomic.Int32
			w.wave.SetDryProbe(func() (string, error, bool) {
				starts.Add(1)
				<-release
				if broken {
					return "unknown window", errors.New("bad"), false
				}
				return "", nil, false
			})
			wantAnswer(t, "wait", w.ask("a", waveStart), false, waveProbeCode)
			blocker := filepath.Join(w.dir, "not-a-directory")
			if err := os.WriteFile(blocker, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			w.wave.mu.Lock()
			w.wave.path = filepath.Join(blocker, "wave.json")
			w.wave.mu.Unlock()
			close(release)
			waitDry(t, w.wave)
			for range 3 {
				a := w.ask("a", waveStart.Add(time.Second))
				if a.Restart {
					t.Fatal("restart permitted without saving")
				}
			}
			if got := starts.Load(); got != 1 {
				t.Fatalf("probe started %d times", got)
			}
			w.wave.mu.Lock()
			w.wave.path = w.state()
			w.wave.mu.Unlock()
			a := w.ask("a", waveStart.Add(2*time.Second))
			if broken {
				wantAnswer(t, "saved failure", a, false, waveCode)
			} else {
				wantAnswer(t, "saved success", a, true, "")
			}
			state, err := ReadWave(w.state())
			if err != nil || (state.Broken != nil) != broken || state.DryPassed == broken {
				t.Fatalf("state=%+v err=%v", state, err)
			}
		})
	}
}

func TestDryStateWriteFailureDoesNotStartProbe(t *testing.T) {
	w := newWaveWorld(t)
	blocker := filepath.Join(w.dir, "not-a-directory")
	if err := os.WriteFile(blocker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	w.wave.path = filepath.Join(blocker, "wave.json")
	var starts atomic.Int32
	w.wave.SetDryProbe(func() (string, error, bool) { starts.Add(1); return "", nil, false })
	for range 3 {
		wantAnswer(t, "write failed", w.ask("a", waveStart), false, waveProbeCode)
	}
	if starts.Load() != 0 {
		t.Fatal("probe started without a durable wave state")
	}
}
