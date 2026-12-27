package linesock

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// Сокет 0600, ответ строкой; нет сокета и сокет без сервера (остался от прошлого запуска) — ErrNoServer.
func TestServeAskAndNoServer(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "s", "test.sock")
	var out struct{ N int }
	if err := Ask(socket, time.Second, map[string]int{"n": 1}, &out); !errors.Is(err, ErrNoServer) {
		t.Fatalf("нет сокета: %v", err)
	}
	ln, err := Listen(socket)
	if err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(socket); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("права сокета: %v %v", info, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- Serve(ctx, ln, func(line []byte) any { return map[string]int{"N": len(line)} }, slog.New(slog.DiscardHandler), "test")
	}()
	if err := Ask(socket, time.Second, map[string]int{"n": 1}, &out); err != nil || out.N != len(`{"n":1}`) {
		t.Fatalf("ответ %+v: %v", out, err)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if err := Ask(socket, time.Second, 1, &out); !errors.Is(err, ErrNoServer) {
		t.Fatalf("сокет без сервера: %v", err)
	}
}

// Сервер принял вопрос и молчит — Ask возвращает ошибку к сроку, а не висит (тик cl на мёртвом aguard).
func TestAskSilentServerDeadline(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "silent.sock")
	ln, err := Listen(socket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	accepted := make(chan net.Conn, 1)
	go func() {
		if conn, err := ln.Accept(); err == nil {
			accepted <- conn
		}
	}()
	const timeout = 100 * time.Millisecond
	start := time.Now()
	var out struct{ N int }
	if err := Ask(socket, timeout, 1, &out); err == nil || errors.Is(err, ErrNoServer) {
		t.Fatalf("молчит: %v", err)
	}
	if d := time.Since(start); d > timeout+time.Second {
		t.Errorf("ждал %v, срок %v", d, timeout)
	}
	if conn := <-accepted; conn != nil {
		_ = conn.Close()
	}
}

// streamed — ответ со своим StreamJSON; json.Marshal на нём падает, так что ответ дойдёт, только если сервер
// пишет поток (rss-growth-1118: большой ответ io не собирается одним буфером).
type streamed struct{ n int }

func (s streamed) StreamJSON(w io.Writer) error {
	_, err := fmt.Fprintf(w, `{"N":%d}`, s.n)
	return err
}

func (streamed) MarshalJSON() ([]byte, error) {
	return nil, errors.New("ответ-поток не должен идти через Marshal")
}

func TestServeStreamsStreamer(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "s", "test.sock")
	ln, err := Listen(socket)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- Serve(ctx, ln, func(line []byte) any { return streamed{len(line)} }, slog.New(slog.DiscardHandler), "test")
	}()
	var out struct{ N int }
	if err := Ask(socket, time.Second, map[string]int{"n": 1}, &out); err != nil || out.N != len(`{"n":1}`) {
		t.Fatalf("ответ %+v: %v", out, err)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// Ответ не дошёл — предупреждение говорит, на что ушло время: здесь на answer, а не на чтение и запись.
func TestServeWarnsWhereTimeWent(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "s", "test.sock")
	ln, err := Listen(socket)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	const slow = 100 * time.Millisecond
	var logs bytes.Buffer
	asked, gone, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		done <- Serve(ctx, ln, func([]byte) any { close(asked); <-gone; time.Sleep(slow); return 1 }, slog.New(slog.NewJSONHandler(&logs, nil)), "test")
	}()
	conn, err := net.Dial("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Write([]byte("1\n")); err != nil {
		t.Fatal(err)
	}
	<-asked
	if err := conn.Close(); err != nil { // клиент не дождался
		t.Fatal(err)
	}
	close(gone)
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	var got struct {
		Msg                       string
		Slot, Read, Answer, Write *time.Duration
	}
	if err := json.Unmarshal(logs.Bytes(), &got); err != nil {
		t.Fatalf("%q: %v", logs.String(), err)
	}
	if got.Msg != "test: вопрос" || got.Slot == nil || got.Read == nil || got.Write == nil || got.Answer == nil || *got.Answer < slow || *got.Slot >= slow || *got.Read >= slow || *got.Write >= slow {
		t.Errorf("предупреждение: %s", logs.String())
	}
}

// Все слоты заняты — предупреждение о вопросе, который ждал слота, называет это ожидание.
func TestServeWarnsSlotWait(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "s", "test.sock")
	ln, err := Listen(socket)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	const slow = 100 * time.Millisecond
	var logs bytes.Buffer
	free, done := make(chan struct{}), make(chan error, 1)
	asked := make(chan struct{}, maxConns+1)
	go func() {
		done <- Serve(ctx, ln, func([]byte) any { asked <- struct{}{}; <-free; return 1 }, slog.New(slog.NewJSONHandler(&logs, nil)), "test")
	}()
	ask := func() net.Conn {
		conn, err := net.Dial("unix", socket)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := conn.Write([]byte("1\n")); err != nil {
			t.Fatal(err)
		}
		return conn
	}
	for range maxConns {
		conn := ask()
		t.Cleanup(func() { _ = conn.Close() })
		<-asked
	}
	if err := ask().Close(); err != nil { // девятый клиент не дождался
		t.Fatal(err)
	}
	time.Sleep(2 * slow)
	close(free)
	<-asked
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	var got struct{ Slot, Answer time.Duration }
	if err := json.Unmarshal(logs.Bytes(), &got); err != nil {
		t.Fatalf("%q: %v", logs.String(), err)
	}
	if got.Slot < slow || got.Answer >= slow {
		t.Errorf("предупреждение: %s", logs.String())
	}
}
