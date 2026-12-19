package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/cllog"
	"github.com/aiseeq/aguard/internal/config"
	"github.com/aiseeq/aguard/internal/restart"
)

// breakWave — состояние «подъём на 2.1.349 сломан» через настоящую волну и журнал cl в домашней папке теста.
func breakWave(t *testing.T, a *app, name string, at time.Time) *restart.Wave {
	t.Helper()
	journal := cllog.Path(a.home)
	if err := os.MkdirAll(filepath.Dir(journal), 0o700); err != nil {
		t.Fatal(err)
	}
	w := a.newWave(false)
	ans := restart.Answer{Verdict: restart.Verdict{Restart: true}, Name: name, SessionID: "s-1", Installed: "2.1.349"}
	if w.Apply(&ans, at, false); !ans.Restart {
		t.Fatalf("проба: %+v", ans.Against)
	}
	f, err := os.OpenFile(journal, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(cllog.Line(at, name+" pid=7: "+cllog.Restart("s-1", "2.1.349")) +
		cllog.Line(at.Add(time.Second), name+" pid=8: "+cllog.TrustForeignDir("/x"))); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if w.Apply(&ans, at.Add(time.Minute), false); ans.Wave == "" {
		t.Fatalf("не сломана: %+v", ans)
	}
	return w
}

// Одно письмо на поломку лиду и мастеру aguard; недошедшее — в следующий проход; новая поломка после снятия — новое.
func TestWaveLetter(t *testing.T) {
	a, _ := testIOApp(t)
	a.home = t.TempDir()
	cfg := &config.Config{Lead: "lead"}
	now := time.Now()
	pass := func(at time.Time) {
		t.Helper()
		if err := a.waveLetter(cfg, at); err != nil {
			t.Fatal(err)
		}
	}
	pass(now) // волны не было: писем нет
	got := liveNamed(t, a, "lead")
	w := breakWave(t, a, "x-master", now)
	pass(now)
	master := liveNamed(t, a, "lead", waveMaster)
	pass(now.Add(time.Minute))
	a.waveSent = nil // демон перезапущен: отправленное — из файла
	pass(now.Add(2 * time.Minute))
	one := func(ch <-chan string, who string) string {
		t.Helper()
		select {
		case msg := <-ch:
			return msg
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: письма нет", who)
			return ""
		}
	}
	empty := func() {
		t.Helper()
		for _, ch := range []<-chan string{got["lead"], master["lead"], master[waveMaster]} {
			select {
			case msg := <-ch:
				t.Errorf("лишнее письмо %q", msg)
			default:
			}
		}
	}
	for _, msg := range []string{one(got["lead"], "лид"), one(master[waveMaster], "мастер")} {
		for _, want := range []string{"2.1.349", "x-master", "s-1", cllog.TrustForeignDir("/x"), "исправить, установить, затем aguard restart wave -clear"} {
			if !strings.Contains(msg, want) {
				t.Errorf("в письме нет %q: %s", want, msg)
			}
		}
	}
	empty()
	j := restart.NewJudge(a.home)
	j.Wave = w
	if err := j.ClearWave("исправлено", now.Add(3*time.Minute)); err != nil {
		t.Fatal(err)
	}
	pass(now.Add(4 * time.Minute))
	empty()
	breakWave(t, a, "y-master", now.Add(5*time.Minute))
	pass(now.Add(6 * time.Minute))
	one(master["lead"], "лид, вторая поломка")
	one(master[waveMaster], "мастер, вторая поломка")
}

// -clear идёт через демон и требует причину; вывод говорит, чем снимать и кто снял.
func TestWaveCommand(t *testing.T) {
	a, _ := testIOApp(t)
	a.home = t.TempDir()
	var out strings.Builder
	a.out = &out
	socket := filepath.Join(t.TempDir(), "s", "aguard.sock")
	a.cfgPath = filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(a.cfgPath, []byte("[restart]\nsocket = \""+socket+"\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	j := restart.NewJudge(a.home)
	j.Wave = breakWave(t, a, "x-master", now)
	show := func(args ...string) string {
		t.Helper()
		out.Reset()
		if err := a.waveCmd(args, now); err != nil {
			t.Fatal(err)
		}
		return out.String()
	}
	if s := show(); !strings.Contains(s, "подъём на 2.1.349 сломан: x-master, окно") || !strings.Contains(s, restart.WaveClearHint) {
		t.Errorf("состояние %q", s)
	}
	if err := a.waveCmd([]string{"-clear"}, now); err == nil {
		t.Error("снято без причины")
	}
	if err := a.waveCmd([]string{"-clear", "-why", "x"}, now); err == nil || !strings.Contains(err.Error(), "не запущена") {
		t.Errorf("демона нет: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { a.restartServe(ctx, j); close(done) }()
	defer func() { cancel(); <-done }()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(time.Millisecond) {
		if _, err := os.Stat(socket); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("сокет не открылся")
		}
	}
	if s := show("-clear", "-why", "cl жмёт окно"); !strings.Contains(s, "cl жмёт окно") || !strings.Contains(s, "первой перезапустится одна сессия") {
		t.Errorf("после снятия %q", s)
	}
}
