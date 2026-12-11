package main

import (
	"context"
	"errors"
	"fmt"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"

	"github.com/aiseeq/aguard/internal/disk"
	"github.com/aiseeq/aguard/internal/ioroute"
	"github.com/aiseeq/aguard/internal/iowatch"
)

const ioLetterKeep = 24 * time.Hour

type ioLetterJob struct {
	To       string      `json:"to"`
	Why      ioroute.Why `json:"why"`
	Message  string      `json:"message"`
	At       time.Time   `json:"at"` // конец самого свежего случая в письме
	DurMS    int64       `json:"dur_ms,omitempty"`
	SendAuth bool        `json:"send_auth,omitempty"`
}

func (job ioLetterJob) validate() error {
	if job.To == "" || job.Why == "" || job.Message == "" || job.At.IsZero() {
		return errors.New("неполное письмо")
	}
	return nil
}

// ioLetterer ограничивает число писем, включая первую отправку, и ждёт их при остановке.
type ioLetterer struct {
	files      ioJobFiles[ioLetterJob]
	slots      chan struct{}
	pending    sync.WaitGroup
	alert      atomic.Bool
	retryAfter time.Duration // по умолчанию disk.TicketRetry
}

func (l *ioLetterer) start(ctx context.Context, first *sync.WaitGroup, job ioLetterJob, path string) {
	select {
	case l.slots <- struct{}{}:
	default:
		l.files.a.warn("io", "писем в ожидании больше предела, письмо отброшено", "to", job.To, "why", job.Why, "at", job.At)
		l.remove(path)
		return
	}
	first.Add(1)
	l.pending.Go(func() {
		defer func() { <-l.slots }()
		attempted := sync.OnceFunc(first.Done)
		defer attempted()
		defer l.files.a.recoverIOLetter()
		l.run(ctx, job, path, attempted)
	})
}

func (l *ioLetterer) run(ctx context.Context, job ioLetterJob, path string, attempted func()) {
	until := job.At.Add(ioLetterKeep)
	canSend := path == "" || l.alert.Load()
	delay := l.retryAfter
	if delay <= 0 {
		delay = disk.TicketRetry
	}
	for {
		if l.expire(job, path) {
			return
		}
		if path == "" {
			var err error
			path, err = l.files.save(job)
			if err != nil {
				l.files.a.warn("io", "письмо о фризе не сохранено", "to", job.To, "why", job.Why, "err", err)
			}
		}
		if ctx.Err() != nil || l.expire(job, path) {
			return
		}
		if canSend { // файл не записался (диск полон) — письмо всё равно уходит, без защиты от перезапуска
			cfg := iowatch.Config{Mode: iowatch.ModeAlert, SendAuth: job.SendAuth}
			if l.files.a.ioSend(cfg, job.To, ioGuideKind(job.Why), string(job.Why), job.Message, job.DurMS) {
				l.remove(path)
				return
			}
		}
		attempted()
		wait := delay
		if !canSend {
			wait = ioReloadEvery
		}
		timer := time.NewTimer(min(wait, time.Until(until)))
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
			canSend = l.alert.Load()
		}
	}
}

func (l *ioLetterer) expire(job ioLetterJob, path string) bool {
	if time.Since(job.At) < ioLetterKeep {
		return false
	}
	l.files.a.log.Info("aguard io: письмо о давнем фризе отброшено", "to", job.To, "why", job.Why, "at", job.At)
	l.remove(path)
	return true
}

func (l *ioLetterer) remove(path string) {
	if err := l.files.forget(path); err != nil {
		l.files.a.warn("io", "файл письма о фризе не убран", "path", path, "err", err)
	}
}

func (a *app) recoverIOLetter() {
	if v := recover(); v != nil {
		a.warn("io", "паника письма", "err", fmt.Sprint(v), "stack", string(debug.Stack()))
	}
}
