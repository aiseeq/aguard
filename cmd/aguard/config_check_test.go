package main

import (
	"bytes"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/config"
)

func TestConfigCheck(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, "config.toml")
	var out bytes.Buffer
	a := &app{home: home, cfgPath: path, uid: os.Getuid(), out: &out}
	if err := os.WriteFile(path, []byte("[removed_section]\nvalue = 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	err := a.configCmd([]string{"check", "-file", path})
	if err == nil || !strings.Contains(err.Error(), "removed_section") {
		t.Fatalf("unknown section error = %v", err)
	}
	if err := os.WriteFile(path, []byte("lead = \"lead\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := a.configCmd([]string{"check", "-file", path}); err != nil {
		t.Fatal(err)
	}
	if got := out.String(); got != path+"\n" {
		t.Fatalf("output = %q", got)
	}
	out.Reset()
	if err := a.configCmd([]string{"check", "-file", filepath.Join(home, "missing")}); err != nil {
		t.Fatal(err)
	}
}

func TestInstallChecksConfigBeforeReplacingBinaryAndRestart(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", ".graft.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	check := strings.Index(s, "bin/aguard config check")
	install := strings.Index(s, "{install: bin/aguard")
	restart := strings.Index(s, "systemctl --user daemon-reload && systemctl --user enable aguard.service && systemctl --user restart aguard.service")
	if check < 0 || install < 0 || restart < 0 || !(check < install && install < restart) {
		t.Fatalf("install order check=%d install=%d restart=%d", check, install, restart)
	}
}

func TestConfigKeepsLastGoodAndNotifiesOncePerError(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, "config.toml")
	if err := os.WriteFile(path, []byte("lead = \"first\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	var notices []string
	a := &app{home: home, cfgPath: path, uid: os.Getuid(), out: &out, configKept: &configKept{}, log: slog.New(slog.NewTextHandler(&out, nil)), configNoticeSend: func(lead, message string) error { notices = append(notices, lead+":"+message); return nil }}
	good, err := a.config()
	if err != nil || good.Lead != "first" {
		t.Fatalf("initial config=%+v err=%v", good, err)
	}
	if err := os.WriteFile(path, []byte("[bad]\nx = 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got, err := a.config()
			if err != nil || got.Lead != "first" {
				t.Errorf("fallback config=%+v err=%v", got, err)
			}
		}()
	}
	wg.Wait()
	if len(notices) != 1 {
		t.Fatalf("notices after repeated error=%v", notices)
	}
	if err := os.WriteFile(path, []byte("[worse]\nx = 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := a.config(); err != nil {
		t.Fatal(err)
	}
	if len(notices) != 2 {
		t.Fatalf("notices after new error=%v", notices)
	}
	if err := os.WriteFile(path, []byte("lead = \"fixed\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := a.config()
	if err != nil || got.Lead != "fixed" {
		t.Fatalf("recovered config=%+v err=%v", got, err)
	}
	if err := os.WriteFile(path, []byte("[worse]\nx = 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := a.config(); err != nil || len(notices) != 3 {
		t.Fatalf("та же ошибка после починки: писем %d, ошибка %v", len(notices), err)
	}
}

// Письмо не дошло (мастера нет, тишина): повтор через configNoticeRetry, а не на каждом чтении и не никогда.
func TestConfigNoticeRetriesUndelivered(t *testing.T) {
	now := time.Now()
	home := t.TempDir()
	path := filepath.Join(home, "config.toml")
	sends, fail := 0, true
	a, _ := quietObservedApp(t)
	a.configKept = &configKept{}
	a.home, a.cfgPath, a.uid, a.now = home, path, os.Getuid(), func() time.Time { return now }
	a.configNoticeSend = func(string, string) error {
		sends++
		if fail {
			return errQuiet
		}
		return nil
	}
	if _, err := a.config(); err != nil { // файла нет — умолчания
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("[bad]\nx = 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct {
		after time.Duration
		fail  bool
		sends int
	}{{0, true, 1}, {time.Minute, true, 1}, {configNoticeRetry, false, 2}, {5 * configNoticeRetry, false, 2}} {
		fail = step.fail
		at := now
		now = at.Add(step.after)
		if _, err := a.config(); err != nil || sends != step.sends {
			t.Fatalf("через %v: отправок %d, ждали %d, ошибка %v", step.after, sends, step.sends, err)
		}
		now = at
	}
}

func TestConfigFirstInvalidStillErrors(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, "config.toml")
	if err := os.WriteFile(path, []byte("[bad]\nx = 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	a := &app{home: home, cfgPath: path, uid: os.Getuid(), configKept: &configKept{}, log: slog.New(slog.NewTextHandler(io.Discard, nil)), configNoticeSend: func(string, string) error { return nil }}
	if _, err := a.config(); err == nil {
		t.Fatal("first invalid config accepted")
	}
}

// Команда командной строки прежней настройки не держит: после порчи файла она выходит с ошибкой.
func TestConfigCommandHasNoFallback(t *testing.T) {
	a, _ := quietObservedApp(t)
	a.cfgPath, a.uid = filepath.Join(t.TempDir(), "config.toml"), os.Getuid()
	if _, err := a.config(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(a.cfgPath, []byte("[bad]\nx = 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := a.config(); err == nil {
		t.Fatal("команда приняла негодную настройку")
	}
}

// Два негодных значения называются в случайном порядке: писем не больше, чем разных текстов.
func TestConfigTwoErrorsNotifyOncePerText(t *testing.T) {
	a, _ := quietObservedApp(t)
	a.configKept, a.uid = &configKept{}, os.Getuid()
	a.cfgPath = filepath.Join(t.TempDir(), "config.toml")
	texts := map[string]int{}
	a.configNoticeSend = func(_, message string) error { texts[message]++; return nil }
	if _, err := a.config(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(a.cfgPath, []byte("[queue]\nspaces = {\"~/a\" = \"MEDIUM\", \"~/b\" = \"MEDIUM\"}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for range 200 {
		if _, err := a.config(); err != nil {
			t.Fatal(err)
		}
	}
	if len(texts) != 2 {
		t.Fatalf("разных писем %d, ждали 2: %v", len(texts), texts)
	}
	for text, n := range texts {
		if n != 1 {
			t.Errorf("писем %d с текстом %q", n, text)
		}
	}
}

// Письмо получает мастер aguard, а без его сессии — лид.
func TestConfigNoticeAddressee(t *testing.T) {
	for _, tc := range []struct {
		alive []string
		to    string
	}{{[]string{waveMaster, "lead"}, waveMaster}, {[]string{"lead"}, "lead"}} {
		a, _ := diskRouteApp(t)
		got := liveNamed(t, a, tc.alive...)
		if err := a.sendConfigNotice(&config.Config{Lead: "lead"}, errors.New("неизвестные ключи: gui")); err != nil {
			t.Fatal(err)
		}
		select {
		case msg := <-got[tc.to]:
			if !strings.Contains(msg, "неизвестные ключи: gui") {
				t.Errorf("%v: в письме нет ошибки: %s", tc.alive, msg)
			}
		case <-time.After(5 * time.Second):
			t.Errorf("%v: %s письма не получил", tc.alive, tc.to)
		}
	}
}
