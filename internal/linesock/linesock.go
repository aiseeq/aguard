// Package linesock — локальный сокет «строка JSON вопроса → строка JSON ответа»: сокет restart для cl
// и сокет моментального состояния диска (io). Сервер, клиент и срок соединения — здесь, один раз.
package linesock

import (
	"bufio"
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
	"sync"
	"syscall"
	"time"
)

// Timeout — срок на соединение: чтение вопроса, ответ и его запись. Медленный клиент не держит сервер. С запасом на
// большой ответ (сводки io за месяц — 14 МБ JSON) после 1,5 с ожидания цикла наблюдателя под нагрузкой.
const Timeout = 5 * time.Second

// maxConns — сколько вопросов разбирается сразу; остальные ждут в очереди accept.
const maxConns = 8

// Listen открывает сокет: папка только для владельца, старый сокет от прошлого запуска удаляется, сам
// сокет — 0600.
func Listen(socket string) (net.Listener, error) {
	if err := os.MkdirAll(filepath.Dir(socket), 0o700); err != nil {
		return nil, fmt.Errorf("папка сокета: %w", err)
	}
	if err := os.Remove(socket); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("старый сокет: %w", err)
	}
	ln, err := net.Listen("unix", socket)
	if err != nil {
		return nil, fmt.Errorf("сокет %s: %w", socket, err)
	}
	if err := os.Chmod(socket, 0o600); err != nil {
		return nil, errors.Join(fmt.Errorf("права сокета %s: %w", socket, err), ln.Close())
	}
	return ln, nil
}

// Serve отвечает до отмены ctx: answer получает строку вопроса (без перевода строки) и отдаёт ответ
// для json.Marshal. Ошибки соединений — в журнал с пометкой who.
func Serve(ctx context.Context, ln net.Listener, answer func(line []byte) any, lg *slog.Logger, who string) error {
	stop := context.AfterFunc(ctx, func() {
		if err := ln.Close(); err != nil {
			lg.Warn(who+": закрытие сокета", "err", err)
		}
	})
	defer stop()
	slots := make(chan struct{}, maxConns)
	var wg sync.WaitGroup
	defer wg.Wait()
	for {
		conn, err := ln.Accept()
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			return fmt.Errorf("приём вопроса: %w", err)
		}
		accepted := time.Now()
		slots <- struct{}{}
		slot := time.Since(accepted)
		wg.Go(func() { // не больше maxConns сразу: слот берётся до запуска
			defer func() { <-slots }()
			if took, err := handle(conn, answer); err != nil {
				lg.Warn(who+": вопрос", "err", err, "slot", slot, "read", took.read, "answer", took.answer, "write", took.write)
			}
		})
	}
}

// phases — сколько заняли чтение вопроса, answer и запись ответа вместе с его сборкой в JSON; фаза, до которой не
// дошло, — 0. «i/o timeout» — вышел Timeout, и его съела самая долгая фаза. «broken pipe» — клиент ушёл раньше по своему
// сроку; если при этом и фазы, и ожидание слота малы, вопрос ждал в очереди accept: стоял сам процесс или заняты слоты.
type phases struct{ read, answer, write time.Duration }

// handle — один вопрос и один ответ строкой JSON.
func handle(conn net.Conn, answer func([]byte) any) (took phases, err error) {
	defer func() { err = errors.Join(err, conn.Close()) }()
	start := time.Now()
	if err := conn.SetDeadline(start.Add(Timeout)); err != nil {
		return took, fmt.Errorf("срок соединения: %w", err)
	}
	line, err := bufio.NewReader(conn).ReadBytes('\n')
	read := time.Now()
	took.read = read.Sub(start)
	if err != nil {
		return took, fmt.Errorf("чтение вопроса: %w", err)
	}
	ans := answer(bytes.TrimSuffix(line, []byte("\n")))
	answered := time.Now()
	took.answer = answered.Sub(read)
	err = write(conn, ans)
	took.write = time.Since(answered)
	return took, err
}

func write(conn io.Writer, ans any) error {
	w := bufio.NewWriterSize(conn, 64<<10)
	if s, ok := ans.(Streamer); ok {
		if err := s.StreamJSON(w); err != nil {
			return fmt.Errorf("ответ: %w", err)
		}
	} else {
		b, err := json.Marshal(ans)
		if err != nil {
			return fmt.Errorf("ответ: %w", err)
		}
		if _, err := w.Write(b); err != nil {
			return fmt.Errorf("запись ответа: %w", err)
		}
	}
	if err := w.WriteByte('\n'); err != nil {
		return fmt.Errorf("запись ответа: %w", err)
	}
	if err := w.Flush(); err != nil {
		return fmt.Errorf("запись ответа: %w", err)
	}
	return nil
}

// Streamer — ответ, который пишет свой JSON сам, частями (без перевода строки): большой ответ не собирается
// одним буфером json.Marshal.
type Streamer interface {
	StreamJSON(w io.Writer) error
}

// ErrNoServer — сокета нет или его никто не слушает: сервер не запущен.
var ErrNoServer = errors.New("сервер не слушает сокет")

// Ask — вопрос req строкой JSON и ответ в answer; весь обмен — за timeout. Сокета нет или отказ в
// соединении — ошибка с ErrNoServer.
func Ask(socket string, timeout time.Duration, req, answer any) error {
	conn, err := net.DialTimeout("unix", socket, timeout)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ECONNREFUSED) {
		return fmt.Errorf("%w: %w", ErrNoServer, err)
	}
	if err != nil {
		return fmt.Errorf("сокет %s: %w", socket, err)
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(timeout)); err != nil {
		return fmt.Errorf("срок: %w", err)
	}
	line, err := json.Marshal(req)
	if err != nil {
		return fmt.Errorf("вопрос: %w", err)
	}
	if _, err := conn.Write(append(line, '\n')); err != nil {
		return fmt.Errorf("запись: %w", err)
	}
	b, err := bufio.NewReader(conn).ReadBytes('\n')
	if err != nil {
		return fmt.Errorf("ответ: %w", err)
	}
	if err := json.Unmarshal(b, answer); err != nil {
		return fmt.Errorf("ответ не JSON: %w", err)
	}
	return nil
}
