package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/restart"
)

// fakeAguard — сокет, который на каждый вопрос отвечает строкой reply. Молчащий сервер — linesock.TestAskSilentServerDeadline.
func fakeAguard(t *testing.T, reply string) string {
	t.Helper()
	return fakeAguardFunc(t, func(restart.Request) string { return reply })
}

// fakeAguardAfterFile lets the first fake systemd-run finish recording its arguments before
// replying. This keeps the shorter supervise polling interval independent of shell startup.
func fakeAguardAfterFile(t *testing.T, reply, path string) string {
	t.Helper()
	return fakeAguardFunc(t, func(restart.Request) string {
		deadline := time.Now().Add(5 * time.Second)
		for {
			if data, err := os.ReadFile(path); err == nil && len(data) > 0 {
				return reply
			}
			if time.Now().After(deadline) {
				t.Errorf("fake systemd-run did not create %s before aguard reply", path)
				return reply
			}
			time.Sleep(time.Millisecond)
		}
	})
}

// fakeAguardFunc — aguard, чей ответ зависит от вопроса.
func fakeAguardFunc(t *testing.T, answer func(restart.Request) string) string {
	t.Helper()
	socket := fmt.Sprintf("@aguard-cl-test-%d-%d", os.Getpid(), time.Now().UnixNano())
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			if line, err := bufio.NewReader(conn).ReadBytes('\n'); err == nil {
				var req restart.Request
				if err := json.Unmarshal(line, &req); err != nil {
					t.Errorf("вопрос не JSON: %v", err)
				}
				_, _ = conn.Write([]byte(answer(req) + "\n"))
			}
			_ = conn.Close()
		}
	}()
	return socket
}

func TestAskAguard(t *testing.T) {
	socket := fakeAguard(t, `{"v":1,"restart":true,"fresh":false,"key":"true false","mode":"log","name":"x-master"}`)
	a, err := askAguard(socket, restart.NewRequest(7, "x-master", ""))
	if err != nil || !a.Restart || a.Key != "true false" {
		t.Fatalf("ответ %+v, %v", a, err)
	}
	if note := compactNote(a); note != "; сжатие: нет; сброс: нет" {
		t.Errorf("сжатие: %q", note)
	}
}

func TestCompactStatusContext(t *testing.T) {
	if got, want := compactStatus(restart.Answer{Compact: true, Tokens: 123_456}), "; сжатие: да, контекст 123 тыс.; сброс: нет"; got != want {
		t.Fatalf("compactStatus = %q, want %q", got, want)
	}
}

func TestCheckDetailsPairsSameCodeWithDifferentText(t *testing.T) {
	a := restart.Answer{
		CompactAgainst: []restart.Reason{{Code: "early", Text: "запрос 10 мин назад, окно с 53 мин"}},
		ResetAgainst:   []restart.Reason{{Code: "early", Text: "запрос 10 мин назад, сброс с 53 мин"}},
	}
	if got, want := checkDetails(a), []string{"запрос 10 мин назад; сжатие с 53 мин, сброс с 53 мин"}; !slices.Equal(got, want) {
		t.Fatalf("checkDetails = %q, want %q", got, want)
	}
	if got, want := compactNote(a), "; сжатие: нет — запрос 10 мин назад, окно с 53 мин; сброс: нет — запрос 10 мин назад, сброс с 53 мин"; got != want {
		t.Fatalf("compactNote = %q, want %q", got, want)
	}
}

func TestCheckDetailsEmptyTextUsesCode(t *testing.T) {
	a := restart.Answer{CompactAgainst: []restart.Reason{{Code: "unknown", Text: ""}}}
	if got, want := checkDetails(a), []string{"сжатие: unknown"}; !slices.Equal(got, want) {
		t.Fatalf("checkDetails = %q, want %q", got, want)
	}
}

func TestAskAguardNoAnswer(t *testing.T) {
	for name, socket := range map[string]string{
		"нет сокета":   filepath.Join(t.TempDir(), "нет.sock"),
		"чужая версия": fakeAguard(t, `{"v":2,"restart":true}`),
		"ошибка":       fakeAguard(t, `{"v":1,"error":"конфиг aguard: битый"}`),
	} {
		start := time.Now()
		if a, err := askAguard(socket, restart.NewRequest(7, "", "")); err == nil || a.Restart {
			t.Errorf("%s: ждали «нет ответа», получили %+v", name, a)
		}
		if d := time.Since(start); d > aguardTimeout+time.Second {
			t.Errorf("%s: ждал %v, срок %v", name, d, aguardTimeout)
		}
	}
}

// cl говорит aguard, чисто ли поле (Request.Clean), а «поле пусто» в ответе чистит его, если человек с вопроса ничего
// не вводил (c794bfa).
func TestAskClean(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "aguard.sock")
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	reqs := make(chan restart.Request, 4)
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			var req restart.Request
			if b, err := bufio.NewReader(conn).ReadBytes('\n'); err == nil && json.Unmarshal(b, &req) == nil {
				reqs <- req
				_, _ = conn.Write([]byte(`{"v":1,"field_empty":true}` + "\n"))
			}
			_ = conn.Close()
		}
	}()
	c := &console{}
	l := launcher{aguard: socket, name: "x-master", console: c}
	if _, err := l.ask(7, "", "", true); err != nil {
		t.Fatal(err)
	}
	if req := <-reqs; !req.Clean || !req.Typed {
		t.Errorf("поле чисто — clean в вопросе: %+v", req)
	}
	c.drafted.Store(true)
	c.typed.Store(time.Now().Add(-time.Minute).UnixNano())
	if _, err := l.ask(7, "", "", true); err != nil {
		t.Fatal(err)
	}
	if req := <-reqs; req.Clean {
		t.Errorf("в поле мог быть текст — clean нет: %+v", req)
	}
	if !c.clean() {
		t.Error("aguard видел поле пустым, человек с вопроса не вводил — чисто")
	}
}
