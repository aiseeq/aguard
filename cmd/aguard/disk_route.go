package main

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/aiseeq/aguard/internal/disk"
	"github.com/aiseeq/aguard/internal/guide"
)

// diskFreeRecipient — общий выбор единственного адресата для сигнала о месте и прогноза.
// При ошибке чтения реестра, как у fast-маршрута, адресаты считаются живыми.
func (a *app) diskFreeRecipient(cfg *disk.Config) (string, string) {
	alive, err := a.reg.Alive()
	if err != nil {
		a.warn("disk", "реестр сессий: получатель свободного места считается в сети", "err", err)
		if len(cfg.FreeTell) > 0 {
			return cfg.FreeTell[0], ""
		}
		return cfg.Lead, ""
	}
	for _, to := range cfg.FreeTell {
		if _, ok := alive[to]; ok {
			return to, ""
		}
	}
	if len(cfg.FreeTell) > 0 {
		if cfg.FreeTell[0] == cfg.Lead {
			return cfg.Lead, ""
		}
		return cfg.Lead, cfg.FreeTell[0]
	}
	return cfg.Lead, ""
}

// diskFreeLetter отправляет один сигнал выбранному адресу и при ошибке пробует лида в том же проходе.
func (a *app) diskFreeLetter(cfg *disk.Config, alert bool, kind string, guideKind guide.Kind, msg string, free int64) bool {
	send := func(to string) error { return a.diskSend(cfg, alert, to, kind, guideKind, msg, free, false) }
	to, _ := a.diskFreeRecipient(cfg)
	err := send(to)
	if err == nil || a.quietFailure("disk", err) {
		return err == nil
	}
	if to != cfg.Lead {
		a.warn("disk", "письмо disk не дошло выбранному адресу, пробую лида", "session", to, "err", err)
		err = send(cfg.Lead)
		if err == nil || a.quietFailure("disk", err) {
			return err == nil
		}
	}
	a.warn("disk", "письмо disk не доставлено", "session", cfg.Lead, "err", err)
	return false
}

// Маршрут находок disk (тикет disk-alert-forecast): fast — письмом хозяину, не в сети — лиду; grew, stale, следы от
// trace_min — тикетом класса в репо хозяина (общий исполнитель classTicket, как у io); mode = log — «написал бы /
// завёл бы» в журнал.

// diskRoute — письма о fast-находках прохода и тикеты несрочных. walk — знание полного обхода этого прохода для
// сверки тикетных следов, nil — обхода не было или он неполон. Ошибки писем и тикетов — в журнал, проход идёт.
func (a *app) diskRoute(ctx context.Context, cfg *disk.Config, st *disk.State, recs []disk.Record, now time.Time,
	walk *disk.TraceWalk) error {
	for i := range recs {
		if recs[i].Kind == disk.KindFast {
			a.diskFastLetters(cfg, st, recs, now)
			break
		}
	}
	return a.diskTickets(ctx, cfg, walk, recs, now)
}

// diskFastLetters — письма о fast-находках прохода: одно на хозяина, пара в паузе — без письма.
func (a *app) diskFastLetters(cfg *disk.Config, st *disk.State, recs []disk.Record, now time.Time) {
	alive, regErr := a.reg.Alive()
	if regErr != nil {
		a.warn("disk", "реестр сессий: хозяин считается в сети, письмо покажет", "err", regErr)
	}
	isAlive := func(name string) bool {
		_, ok := alive[name]
		return ok || regErr != nil
	}
	for _, l := range st.FastLetters(cfg, now, recs, isAlive) {
		alert := cfg.Mode == disk.ModeAlert
		err := a.diskSend(cfg, alert, l.To, "fast", "disk.fast", l.Text(cfg, a.home), l.Free, true)
		if err == nil || a.quietFailure("disk", err) {
			continue
		}
		if l.To != cfg.Lead { // хозяин кончился после проверки — лиду: срочное не должно потеряться
			l.To, l.Offline = cfg.Lead, true
			if err = a.diskSend(cfg, alert, l.To, "fast", "disk.fast", l.Text(cfg, a.home), l.Free, true); err == nil || a.quietFailure("disk", err) {
				continue
			}
		}
		a.warn("disk", "письмо о быстрой убыли", "owner", l.Owner, "to", l.To, "err", err)
	}
}

// diskTickets — несрочные находки в ожидание и тикеты тем классам хозяев, кому пора; состояние — сразу в tickets.json:
// очередь, паузы и отметки отправленных следов меняются и пишутся одним файлом.
func (a *app) diskTickets(ctx context.Context, cfg *disk.Config, walk *disk.TraceWalk, recs []disk.Record, now time.Time) error {
	path := filepath.Join(a.dir("disk"), "tickets.json")
	ts, err := disk.LoadTickets(path)
	if err != nil {
		return err
	}
	changed := ts.Reconcile(walk)
	changed = ts.Add(cfg, recs) || changed
	for _, b := range ts.Due(now) {
		if !a.processDiskTicketBatch(ctx, cfg, ts, &b, now) {
			continue
		}
		// Каждый пакет — сразу на диск: перезапуск после вызова tk повторит не больше этого пакета.
		if err := ts.Save(path); err != nil {
			return err
		}
		changed = false
	}
	if !changed {
		return nil
	}
	return ts.Save(path)
}

func (a *app) processDiskTicketBatch(ctx context.Context, cfg *disk.Config, ts *disk.TicketState, b *disk.TicketBatch,
	now time.Time) bool {
	alert, ordinary, deferred := splitDiskTicketRecords(b, cfg.TraceMode)
	changed := a.logDeferredDiskTraces(ts, b.Owner, deferred, now)
	alerting := b.Class == disk.TicketTrace && cfg.TraceMode == disk.ModeAlert && len(alert) > 0
	if b.Class == disk.TicketTrace && cfg.Mode != disk.ModeAlert && alerting {
		changed = a.logOrdinaryDiskTraces(ctx, cfg, ts, b, ordinary) || changed
		b.Recs = alert
	} else if b.Class == disk.TicketTrace && cfg.TraceMode != disk.ModeAlert {
		b.Recs = ordinary
	}
	if len(b.Recs) == 0 {
		return changed
	}
	logOnly := cfg.Mode != disk.ModeAlert && !alerting
	err := a.sendDiskTicketBatch(ctx, cfg, b, logOnly)
	if logOnly {
		if len(deferred) > 0 {
			ts.Forget(b)
		} else {
			ts.Done(b, now, true)
		}
		return true
	}
	ts.Done(b, now, err == nil)
	if err == nil {
		markSentDiskTraces(ts, b.Recs)
	}
	return true
}

func splitDiskTicketRecords(b *disk.TicketBatch, traceMode string) (alert, ordinary, deferred []disk.Record) {
	if b.Class != disk.TicketTrace {
		return nil, b.Recs, nil
	}
	for i := range b.Recs {
		r := &b.Recs[i]
		ticketable := r.Kind == disk.KindTrace && r.Trace != nil && disk.IsWorktreeTicketTrace(r.Trace)
		switch {
		case ticketable && traceMode != disk.ModeAlert:
			deferred = append(deferred, *r)
		case ticketable:
			alert = append(alert, *r)
		default:
			ordinary = append(ordinary, *r)
		}
	}
	return alert, ordinary, deferred
}

func (a *app) logDeferredDiskTraces(ts *disk.TicketState, owner string, recs []disk.Record, now time.Time) bool {
	if len(recs) == 0 || now.Before(ts.TraceLogNext[owner]) {
		return false
	}
	a.log.Info(fmt.Sprintf("aguard disk: завёл бы тикет disk-trace хозяину %s: %d следов", owner, len(recs)))
	ts.TraceLogNext[owner] = now.Add(24 * time.Hour)
	return true
}

func (a *app) logOrdinaryDiskTraces(ctx context.Context, cfg *disk.Config, ts *disk.TicketState,
	b *disk.TicketBatch, recs []disk.Record) bool {
	if len(recs) == 0 {
		return false
	}
	logBatch := *b
	logBatch.Recs = recs
	if err := a.sendDiskTicketBatch(ctx, cfg, &logBatch, true); err != nil {
		a.warn("disk", "журнал находок", "owner", b.Owner, "err", err)
	}
	ts.Forget(&logBatch)
	return true
}

func (a *app) sendDiskTicketBatch(ctx context.Context, cfg *disk.Config, b *disk.TicketBatch, logOnly bool) error {
	err := a.classTicket(ctx, classTicket{watcher: "disk", owner: b.Owner, lead: cfg.Lead, tk: cfg.Tk,
		sendAuth: cfg.SendAuth,
		log:      logOnly, base: b.Class, title: b.Title(), what: b.Class, count: int64(len(b.Recs)), unit: "records",
		text: func(prev, redirect string) string { return b.Text(a.home, prev, redirect) }, note: b.Note(a.home),
		fresh: func(closed time.Time, body string) (int64, func(prev, redirect string) string, string) {
			f, dropped := b.Fresh(a.home, closed, body)
			return int64(len(f.Recs)), func(prev, redirect string) string { return f.Text(a.home, prev, redirect) }, strings.Join(dropped, ", ")
		}})
	if err != nil {
		a.warn("disk", "тикет находок", "owner", b.Owner, "class", b.Class, "err", err)
		a.note("disk", "ticket_failed", b.Class, b.Owner, int64(len(b.Recs)), "records")
	}
	return err
}

// markSentDiskTraces — отметка «тикет ушёл» тикетным следам отправленного пакета: по самим записям пакета, не по
// следам в памяти (после холодного старта их нет, а пакет уже ушёл).
func markSentDiskTraces(ts *disk.TicketState, recs []disk.Record) {
	if ts.TraceTickets == nil {
		ts.TraceTickets = map[string]bool{}
	}
	if ts.TraceTicketBorn == nil {
		ts.TraceTicketBorn = map[string]time.Time{}
	}
	for i := range recs {
		if r := &recs[i]; r.Kind == disk.KindTrace && r.Trace != nil && disk.IsWorktreeTicketTrace(r.Trace) {
			ts.TraceTickets[r.Path] = true
			ts.TraceTicketBorn[r.Path] = r.Trace.Born
		}
	}
}

// diskForecast — точка ряда свободного места и прогноз запаса: строка журнала — при смене вывода, письмо одному
// выбранному адресату раз в сутки, пока до free_min меньше forecast_within.
func (a *app) diskForecast(cfg *disk.Config, now time.Time, free int64, diskName, stateName string, entries []string) error {
	path := filepath.Join(a.dir("disk"), stateName)
	fst, err := disk.LoadForecast(path)
	if err != nil {
		return err
	}
	changed := fst.Add(cfg, now, free)
	fc, ok := cfg.Predict(fst.Series, now, free)
	if key := disk.ForecastKey(fc, ok); key != fst.Last {
		fst.Last, changed = key, true
		r := disk.Record{At: now, Kind: disk.KindForecast, Owner: cfg.Lead, Why: "lead", Free: free, Text: cfg.ForecastLine(fc, ok)}
		a.log.Info("aguard disk: " + r.Line(a.home))
		if err := disk.NewStore(a.dir("disk")).Append([]disk.Record{r}); err != nil {
			return err
		}
	}
	if cfg.Warn(fc, ok) {
		if fst.Told.Pending(now) {
			var grew []disk.Record
			entrySet := make(map[string]bool, len(entries))
			for _, entry := range entries {
				entrySet[filepath.Clean(entry)] = true
			}
			if _, err := disk.NewStore(a.dir("disk")).Read(now.Add(-disk.ForecastGrew), func(r *disk.Record) {
				if r.Kind == disk.KindGrew && (len(entrySet) == 0 || entrySet[filepath.Clean(r.Path)]) {
					grew = append(grew, *r)
				}
			}); err != nil {
				a.warn("disk", "журнал для письма прогноза", "err", err)
			}
			msg := cfg.ForecastMessage(fc, grew, a.home, diskName)
			fst.Told.Mark(now, a.diskFreeLetter(cfg, cfg.Mode == disk.ModeAlert, "forecast", "disk.forecast", msg, free))
			changed = true
		}
	}
	if !changed {
		return nil
	}
	return fst.Save(path)
}
