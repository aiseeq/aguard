package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/config"
	"github.com/aiseeq/aguard/internal/forkguard"
	"github.com/aiseeq/aguard/internal/guide"
	"github.com/aiseeq/aguard/internal/policy"
	"github.com/aiseeq/akit/v2/session"
)

func TestForkguardPCSeedSkipsOldDecisions(t *testing.T) {
	a, source := forkguardDeliveryFixture(t)
	*source = forkguardDecisionBatch{Epoch: "pc-epoch", Current: 4}
	var sent, actions int
	a.forkguardAlive = func() (map[string]session.Info, error) { return map[string]session.Info{}, nil }
	a.forkguardSend = func(map[string]session.Info, string, bool, guide.Kind, string) error { sent++; return nil }
	a.forkguardExec = func(context.Context, string, ...string) error { actions++; return nil }
	a.forkguardConsumePC(context.Background(), &config.ForkguardConfig{PC: "pc", Mode: "act", Lead: "lead"})
	if sent != 0 || actions != 0 || readForkguardCursor(t, a) != (forkguardCursor{Epoch: "pc-epoch", Last: 4, Seeded: true}) {
		t.Fatalf("seed side effects sent=%d actions=%d cursor=%+v", sent, actions, readForkguardCursor(t, a))
	}
}

// решение с id задачи, записанное на PC до первого контакта ноута, может быть часовой давности: письмо лиду без
// worker stop; после засева такое же новое решение останавливает задачу (forkguard-pc-seed-stale)
func TestForkguardPCFirstContactDecisionNotifiesWithoutStop(t *testing.T) {
	a, source := forkguardDeliveryFixture(t)
	a.workerJobsDir = t.TempDir()
	event := func(n uint64) forkguardEvent {
		return forkguardEvent{Number: n, Decision: pcWorkerDecision("worker-proj.0123456789abcdef.scope"), TaskID: "1206-0828-fix-bug"}
	}
	*source = forkguardDecisionBatch{Epoch: "pc-epoch", Current: 2, Events: []forkguardEvent{event(1), event(2)}}
	var calls []string
	var recipients, messages []string
	a.forkguardAlive = func() (map[string]session.Info, error) { return map[string]session.Info{"lead": {Name: "lead"}}, nil }
	failNext := true // лид недоступен на первом опросе: письмо о событии 1 падает, курсор уже засеян
	a.forkguardSend = func(_ map[string]session.Info, to string, _ bool, _ guide.Kind, msg string) error {
		if failNext {
			failNext = false
			return errors.New("lead is not running")
		}
		recipients, messages = append(recipients, to), append(messages, msg)
		return nil
	}
	a.forkguardExec = func(_ context.Context, name string, args ...string) error {
		calls = append(calls, strings.Join(append([]string{name}, args...), " "))
		return nil
	}
	cfg := &config.ForkguardConfig{PC: "pc", Mode: "act", Lead: "lead"}
	a.forkguardConsumePC(context.Background(), cfg)
	a.forkguardConsumePC(context.Background(), cfg) // повтор после сбоя — события те же, всё ещё старые
	if len(calls) != 0 || len(recipients) != 2 || recipients[0] != "lead" || readForkguardCursor(t, a).Last != 2 {
		t.Fatalf("first contact calls=%v recipients=%v cursor=%+v", calls, recipients, readForkguardCursor(t, a))
	}
	for _, msg := range messages {
		if !strings.Contains(msg, "1206-0828-fix-bug") || !strings.Contains(msg, "действие не выполнено") {
			t.Fatalf("stale letter must name the task and say no action: %q", msg)
		}
	}
	*source = forkguardDecisionBatch{Epoch: "pc-epoch", Current: 3, Events: []forkguardEvent{event(1), event(2), event(3)}}
	a.forkguardConsumePC(context.Background(), cfg)
	if len(calls) != 1 || calls[0] != "worker stop 1206-0828-fix-bug --other-master" {
		t.Fatalf("after seed calls=%v", calls)
	}
	// новая эпоха на PC (пропал decision-state.json): нумерация заново, её событие 1 — свежее, со stop
	*source = forkguardDecisionBatch{Epoch: "pc-epoch-2", Current: 0}
	a.forkguardConsumePC(context.Background(), cfg)
	*source = forkguardDecisionBatch{Epoch: "pc-epoch-2", Current: 1, Events: []forkguardEvent{event(1)}}
	a.forkguardConsumePC(context.Background(), cfg)
	if len(calls) != 2 {
		t.Fatalf("new epoch event must act: calls=%v cursor=%+v", calls, readForkguardCursor(t, a))
	}
}

func TestForkguardPCUnseededGapIsDeliveredInsteadOfSeeded(t *testing.T) {
	t.Run("gap is reported", func(t *testing.T) {
		a, source := forkguardDeliveryFixture(t)
		*source = forkguardDecisionBatch{Epoch: "pc-epoch", Current: 1, MissingFrom: 1, MissingTo: 1}
		var letters []string
		a.forkguardAlive = func() (map[string]session.Info, error) { return nil, nil }
		a.forkguardSend = func(_ map[string]session.Info, to string, _ bool, _ guide.Kind, msg string) error {
			if to != "lead" {
				t.Errorf("gap recipient=%q", to)
			}
			letters = append(letters, msg)
			return nil
		}
		a.forkguardConsumePC(context.Background(), &config.ForkguardConfig{PC: "pc", Mode: "act", Lead: "lead"})
		if len(letters) != 1 || !strings.Contains(letters[0], "с 1 по 1") || readForkguardCursor(t, a).Last != 1 {
			t.Fatalf("gap letters=%v cursor=%+v", letters, readForkguardCursor(t, a))
		}
	})

	t.Run("no gap seeds silently", func(t *testing.T) {
		a, source := forkguardDeliveryFixture(t)
		*source = forkguardDecisionBatch{Epoch: "pc-epoch", Current: 1}
		var letters int
		a.forkguardAlive = func() (map[string]session.Info, error) { return nil, nil }
		a.forkguardSend = func(map[string]session.Info, string, bool, guide.Kind, string) error {
			letters++
			return nil
		}
		a.forkguardConsumePC(context.Background(), &config.ForkguardConfig{PC: "pc", Mode: "act", Lead: "lead"})
		if letters != 0 || readForkguardCursor(t, a) != (forkguardCursor{Epoch: "pc-epoch", Last: 1, Seeded: true}) {
			t.Fatalf("no-gap seed letters=%d cursor=%+v", letters, readForkguardCursor(t, a))
		}
	})
}

func TestForkguardPCFirstSuccessAfterUnsupportedPCDeliversFromBeginning(t *testing.T) {
	a, source := forkguardDeliveryFixture(t)
	reads := 0
	a.forkguardRemoteDecisions = func(_ context.Context, _ *cpuHost, after uint64) (forkguardDecisionBatch, error) {
		reads++
		if reads == 1 {
			return forkguardDecisionBatch{}, errForkguardPCUnsupported
		}
		return batchAfter(*source, after), nil
	}
	*source = forkguardDecisionBatch{Epoch: "pc-epoch", Current: 1, Events: []forkguardEvent{{Number: 1, Decision: pcWorkerDecision("worker-proj.0123456789abcdef.scope")}}}
	var recipients []string
	a.forkguardAlive = func() (map[string]session.Info, error) { return nil, nil }
	a.forkguardSend = func(_ map[string]session.Info, to string, _ bool, _ guide.Kind, _ string) error {
		recipients = append(recipients, to)
		return nil
	}
	cfg := &config.ForkguardConfig{PC: "pc", Mode: "act", Lead: "lead"}
	a.forkguardConsumePC(context.Background(), cfg)
	if readForkguardCursor(t, a).Seeded {
		t.Fatalf("unsupported PC seeded cursor: %+v", readForkguardCursor(t, a))
	}
	a.forkguardConsumePC(context.Background(), cfg)
	if got := readForkguardCursor(t, a); got.Epoch != "pc-epoch" || got.Last != 1 || len(recipients) != 1 || recipients[0] != "lead" {
		t.Fatalf("first successful delivery cursor=%+v recipients=%v", got, recipients)
	}
}

func TestForkguardPCWorkerDecisionNotifiesLeadWithoutAction(t *testing.T) {
	a, source := forkguardDeliveryFixture(t)
	*source = forkguardDecisionBatch{Epoch: "pc-epoch"}
	var recipients []string
	var calls [][]string
	a.forkguardAlive = func() (map[string]session.Info, error) { return map[string]session.Info{"lead": {Name: "lead"}}, nil }
	a.forkguardSend = func(_ map[string]session.Info, to string, _ bool, kind guide.Kind, msg string) error {
		if kind != "forkguard.warned" || !strings.Contains(msg, "worker-") || !strings.Contains(msg, "hard threshold") {
			t.Errorf("unexpected notification kind=%q msg=%q", kind, msg)
		}
		recipients = append(recipients, to)
		return nil
	}
	a.forkguardExec = func(_ context.Context, name string, args ...string) error {
		calls = append(calls, append([]string{name}, args...))
		return nil
	}
	cfg := &config.ForkguardConfig{PC: "pc", Mode: "act", Hard: 3500, Lead: "configured-lead"}
	a.forkguardConsumePC(context.Background(), cfg) // first contact seeds
	*source = forkguardDecisionBatch{Epoch: "pc-epoch", Current: 2, Events: []forkguardEvent{
		{Number: 1, Decision: pcWorkerDecision("worker-proj.0123456789abcdef.scope")},
		{Number: 2, Decision: pcWorkerDecision("worker-42-command.scope")},
	}}
	a.forkguardConsumePC(context.Background(), cfg)
	if len(recipients) != 2 || recipients[0] != "configured-lead" || recipients[1] != "configured-lead" || len(calls) != 0 {
		t.Fatalf("recipients=%v worker actions=%v", recipients, calls)
	}
}

func TestForkguardPCDisconnectResumesByNumberWithoutSkipping(t *testing.T) {
	a, source := forkguardDeliveryFixture(t)
	*source = forkguardDecisionBatch{Epoch: "pc-epoch", Current: 2}
	if err := saveForkguardCursor(a.dir("forkguard/pc-number.json"), forkguardCursor{Epoch: "pc-epoch", Last: 2, Seeded: true}); err != nil {
		t.Fatal(err)
	}
	cfg := &config.ForkguardConfig{PC: "pc", Mode: "act", Lead: "lead"}
	disconnected := true
	a.forkguardRemoteDecisions = func(ctx context.Context, _ *cpuHost, after uint64) (forkguardDecisionBatch, error) {
		if disconnected {
			disconnected = false
			return forkguardDecisionBatch{}, errors.New("injected ssh disconnect")
		}
		return batchAfter(*source, after), nil
	}
	*source = forkguardDecisionBatch{Epoch: "pc-epoch", Current: 4, Events: numberedLogEvents(1, 4)}
	var sent int
	var logged strings.Builder
	a.log = slog.New(slog.NewTextHandler(&logged, nil))
	a.forkguardAlive = func() (map[string]session.Info, error) { return map[string]session.Info{}, nil }
	a.forkguardSend = func(map[string]session.Info, string, bool, guide.Kind, string) error { sent++; return nil }
	// The interrupted query must not advance N; recovery receives all N > 2.
	a.forkguardConsumePC(context.Background(), cfg)
	if got := readForkguardCursor(t, a).Last; got != 2 {
		t.Fatalf("cursor advanced on disconnect: %d", got)
	}
	a.forkguardConsumePC(context.Background(), cfg)
	if got := readForkguardCursor(t, a).Last; got != 4 || sent != 0 || strings.Count(logged.String(), "test decision") != 2 {
		t.Fatalf("recovered cursor=%d letters=%d log=%q", got, sent, logged.String())
	}
	a.forkguardConsumePC(context.Background(), cfg)
	if strings.Count(logged.String(), "test decision") != 2 {
		t.Fatalf("repeated poll redelivered decisions: %q", logged.String())
	}
}

func TestForkguardPCEventsAndGapAreDeliveredInNumberOrder(t *testing.T) {
	t.Run("event, gap, event", func(t *testing.T) {
		a, source := forkguardDeliveryFixture(t)
		*source = forkguardDecisionBatch{Epoch: "pc-epoch"}
		cfg := &config.ForkguardConfig{PC: "pc", Mode: "act", Lead: "lead"}
		a.forkguardAlive = func() (map[string]session.Info, error) { return nil, nil }
		type delivery struct{ to, message string }
		var got []delivery
		a.forkguardSend = func(_ map[string]session.Info, to string, _ bool, _ guide.Kind, msg string) error {
			got = append(got, delivery{to: to, message: msg})
			return nil
		}
		a.forkguardConsumePC(context.Background(), cfg) // initial empty history seeds at zero
		first := pcWorkerDecision("worker-first.0123456789abcdef.scope")
		third := pcWorkerDecision("worker-third.0123456789abcdef.scope")
		*source = forkguardDecisionBatch{Epoch: "pc-epoch", Current: 3, MissingFrom: 2, MissingTo: 2, Events: []forkguardEvent{
			{Number: 1, Decision: first}, {Number: 3, Decision: third},
		}}
		a.forkguardConsumePC(context.Background(), cfg)
		if len(got) != 3 || !strings.Contains(got[0].message, first.Unit.Name) || !strings.Contains(got[1].message, "с 2 по 2") || !strings.Contains(got[2].message, third.Unit.Name) || readForkguardCursor(t, a).Last != 3 {
			t.Fatalf("ordered deliveries=%+v cursor=%+v", got, readForkguardCursor(t, a))
		}
	})

	t.Run("failed first event leaves gap pending", func(t *testing.T) {
		a, source := forkguardDeliveryFixture(t)
		*source = forkguardDecisionBatch{Epoch: "pc-epoch"}
		cfg := &config.ForkguardConfig{PC: "pc", Mode: "act", Lead: "lead"}
		a.forkguardAlive = func() (map[string]session.Info, error) { return nil, nil }
		sendErr := errors.New("injected first event delivery failure")
		var messages []string
		a.forkguardSend = func(_ map[string]session.Info, _ string, _ bool, _ guide.Kind, msg string) error {
			messages = append(messages, msg)
			if len(messages) == 1 {
				return sendErr
			}
			return nil
		}
		a.forkguardConsumePC(context.Background(), cfg)
		*source = forkguardDecisionBatch{Epoch: "pc-epoch", Current: 3, MissingFrom: 2, MissingTo: 2, Events: []forkguardEvent{
			{Number: 1, Decision: pcWorkerDecision("worker-first.0123456789abcdef.scope")},
			{Number: 3, Decision: pcWorkerDecision("worker-third.0123456789abcdef.scope")},
		}}
		a.forkguardConsumePC(context.Background(), cfg)
		if len(messages) != 1 || strings.Contains(messages[0], "Потеряны") || readForkguardCursor(t, a).Last != 0 {
			t.Fatalf("messages=%v cursor=%+v", messages, readForkguardCursor(t, a))
		}
	})
}

func TestForkguardPCRotationRetainsUnreadEvents(t *testing.T) {
	dir := t.TempDir()
	if err := appendForkguardEvents(dir, numberedLogEvents(1, 5000)); err != nil {
		t.Fatal(err)
	}
	old, err := os.Stat(filepath.Join(dir, "decisions.jsonl.1"))
	if err != nil || old.Size() > forkguardDecisionLogLimit {
		t.Fatalf("old rotation stat=%v err=%v", old, err)
	}
	if err := appendForkguardEvents(dir, numberedLogEvents(5001, 5500)); err != nil {
		t.Fatal(err)
	}
	oldFile, err := os.Open(filepath.Join(dir, "decisions.jsonl.1"))
	if err != nil {
		t.Fatal(err)
	}
	var firstOld forkguardEvent
	if err := json.NewDecoder(oldFile).Decode(&firstOld); err != nil {
		oldFile.Close()
		t.Fatal(err)
	}
	oldFile.Close()
	batch, err := readForkguardDecisionFiles(dir, firstOld.Number-1)
	if err != nil {
		t.Fatal(err)
	}
	if batch.Current != 5500 || firstOld.Number != 1 || len(batch.Events) != int(5500-firstOld.Number+1) || batch.Events[0].Number != firstOld.Number || batch.Events[len(batch.Events)-1].Number != 5500 {
		t.Fatalf("rotation lost rows: current=%d count=%d first/last=%d/%d", batch.Current, len(batch.Events), batch.Events[0].Number, batch.Events[len(batch.Events)-1].Number)
	}
}

func TestForkguardPCNumberResetReseedsAndLogs(t *testing.T) {
	a, source := forkguardDeliveryFixture(t)
	if err := saveForkguardCursor(a.dir("forkguard/pc-number.json"), forkguardCursor{Epoch: "old-epoch", Last: 5, Seeded: true}); err != nil {
		t.Fatal(err)
	}
	var logged strings.Builder
	a.log = slog.New(slog.NewTextHandler(&logged, nil))
	*source = forkguardDecisionBatch{Epoch: "new-epoch", Current: 5, Events: numberedLogEvents(1, 5)}
	var sent int
	a.forkguardSend = func(map[string]session.Info, string, bool, guide.Kind, string) error { sent++; return nil }
	a.forkguardConsumePC(context.Background(), &config.ForkguardConfig{PC: "pc", Mode: "act", Lead: "lead"})
	if got := readForkguardCursor(t, a); got != (forkguardCursor{Epoch: "new-epoch", Last: 5, Seeded: true}) || sent != 0 || !strings.Contains(logged.String(), "epoch changed") {
		t.Fatalf("reset cursor=%+v sent=%d log=%q", got, sent, logged.String())
	}
}

func TestForkguardPCGapNotifiesAndDeliversAfterTwoRotations(t *testing.T) {
	a, source := forkguardDeliveryFixture(t)
	*source = forkguardDecisionBatch{Epoch: "pc-epoch", Current: 5}
	cfg := &config.ForkguardConfig{PC: "pc", Mode: "act", Lead: "lead"}
	a.forkguardConsumePC(context.Background(), cfg)
	*source = forkguardDecisionBatch{Epoch: "pc-epoch", Current: 12, MissingFrom: 6, MissingTo: 9, Events: numberedLogEvents(10, 12)}
	var letters []string
	a.forkguardAlive = func() (map[string]session.Info, error) { return nil, nil }
	a.forkguardSend = func(_ map[string]session.Info, to string, _ bool, _ guide.Kind, msg string) error {
		if to != "lead" {
			t.Errorf("gap recipient=%q", to)
		}
		letters = append(letters, msg)
		return nil
	}
	a.forkguardConsumePC(context.Background(), cfg)
	if len(letters) != 1 || !strings.Contains(letters[0], "с 6 по 9") || readForkguardCursor(t, a).Last != 12 {
		t.Fatalf("letters=%v cursor=%+v", letters, readForkguardCursor(t, a))
	}
}

func TestForkguardPCUnsupportedCommandWarnsHourlyAndKeepsCursor(t *testing.T) {
	a, _ := forkguardDeliveryFixture(t)
	a.forkguardRemoteDecisions = func(context.Context, *cpuHost, uint64) (forkguardDecisionBatch, error) {
		return forkguardDecisionBatch{}, errForkguardPCUnsupported
	}
	var logged strings.Builder
	a.log = slog.New(slog.NewTextHandler(&logged, nil))
	now := time.Unix(1000, 0)
	a.forkguardNow = func() time.Time { return now }
	cfg := &config.ForkguardConfig{PC: "pc"}
	for range 3 {
		a.forkguardConsumePC(context.Background(), cfg)
	}
	if got := strings.Count(logged.String(), "forkguard PC read"); got != 1 {
		t.Fatalf("initial warning count=%d log=%s", got, logged.String())
	}
	now = now.Add(time.Hour)
	a.forkguardConsumePC(context.Background(), cfg)
	if got := strings.Count(logged.String(), "forkguard PC read"); got != 2 || readForkguardCursor(t, a).Seeded {
		t.Fatalf("hourly warning count=%d cursor=%+v log=%s", got, readForkguardCursor(t, a), logged.String())
	}
	a.forkguardRemoteDecisions = func(_ context.Context, _ *cpuHost, after uint64) (forkguardDecisionBatch, error) {
		return forkguardDecisionBatch{Epoch: "new", Current: 1, Events: numberedLogEvents(after+1, 1)}, nil
	}
	// A number-only cursor is upgraded by adopting the PC epoch while retaining its position.
	if err := saveForkguardCursor(a.dir("forkguard/pc-number.json"), forkguardCursor{Last: 0, Seeded: true}); err != nil {
		t.Fatal(err)
	}
	a.forkguardConsumePC(context.Background(), cfg)
	if cursor := readForkguardCursor(t, a); !cursor.Seeded || cursor.Epoch != "new" {
		t.Fatalf("post-upgrade cursor=%+v", cursor)
	}
}

func TestForkguardPCUpgradeDeliversAfterUnsupportedOldPC(t *testing.T) {
	a, source := forkguardDeliveryFixture(t)
	reads := 0
	path := a.dir("forkguard/pc-number.json")
	legacy := forkguardCursor{Last: 4, Seeded: true}
	if err := saveForkguardCursor(path, legacy); err != nil {
		t.Fatal(err)
	}
	a.forkguardRemoteDecisions = func(_ context.Context, _ *cpuHost, after uint64) (forkguardDecisionBatch, error) {
		reads++
		if reads == 1 {
			return forkguardDecisionBatch{}, errForkguardPCUnsupported
		}
		return batchAfter(*source, after), nil
	}
	cfg := &config.ForkguardConfig{PC: "pc", Lead: "lead"}
	a.forkguardConsumePC(context.Background(), cfg)
	if got := readForkguardCursor(t, a); got != legacy {
		t.Fatalf("old PC changed cursor: %+v", got)
	}
	*source = forkguardDecisionBatch{Epoch: "pc-epoch", Current: 6, Events: numberedLogEvents(5, 6)}
	var logged strings.Builder
	a.log = slog.New(slog.NewTextHandler(&logged, nil))
	a.forkguardConsumePC(context.Background(), cfg)
	if got := readForkguardCursor(t, a); got.Epoch != "pc-epoch" || got.Last != 6 || strings.Count(logged.String(), "test decision") != 2 {
		t.Fatalf("updated PC delivery cursor=%+v log=%q", got, logged.String())
	}
}

func TestForkguardPCGapReadAcrossRotations(t *testing.T) {
	dir := t.TempDir()
	if err := appendForkguardEvents(dir, bulkLogEvents(1, 1500)); err != nil {
		t.Fatal(err)
	}
	if err := appendForkguardEvents(dir, bulkLogEvents(1501, 3000)); err != nil {
		t.Fatal(err)
	}
	if err := appendForkguardEvents(dir, bulkLogEvents(3001, 3050)); err != nil {
		t.Fatal(err)
	}
	batch, err := readForkguardDecisionFiles(dir, 1)
	if err != nil {
		t.Fatal(err)
	}
	if batch.MissingFrom == 0 || batch.MissingTo < batch.MissingFrom || len(batch.Events) == 0 || batch.Events[0].Number != batch.MissingTo+1 {
		t.Fatalf("rotation gap batch=%+v", batch)
	}
}

func TestForkguardAppendRetriesFailedDecisionWrite(t *testing.T) {
	a := &app{stateDir: t.TempDir(), log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	fail := true
	a.forkguardAppendForTest = func(events []forkguardEvent) error {
		if fail {
			fail = false
			return errors.New("injected write failure")
		}
		return appendForkguardEvents(a.dir("forkguard"), events)
	}
	pending := a.forkguardAppendPending(context.Background(), nil, forkguard.Result{Lines: []string{"queued decision"}})
	if len(pending) != 1 {
		t.Fatalf("first write did not remain pending: %v", pending)
	}
	pending = a.forkguardAppendPending(context.Background(), pending, forkguard.Result{})
	if len(pending) != 0 {
		t.Fatalf("successful retry remains pending: %v", pending)
	}
	batch, err := readForkguardDecisionFiles(a.dir("forkguard"), 0)
	if err != nil || batch.Current != 1 || len(batch.Events) != 1 || batch.Events[0].Number != 1 || batch.Events[0].Line != "queued decision" {
		t.Fatalf("persisted=%+v err=%v", batch, err)
	}
}

func TestForkguardAppendRepairsPartialTrailingDecision(t *testing.T) {
	for _, test := range []struct {
		name    string
		partial []byte
	}{
		{name: "unterminated", partial: []byte(`{"number":2`)},
		{name: "malformed", partial: []byte("not-json\n")},
	} {
		t.Run(test.name, func(t *testing.T) {
			a := &app{stateDir: t.TempDir(), out: &strings.Builder{}}
			dir := a.dir("forkguard")
			if err := appendForkguardEvents(dir, numberedLogEvents(1, 1)); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dir, "decisions.jsonl")
			f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := f.Write(test.partial); err != nil {
				f.Close()
				t.Fatal(err)
			}
			if err := f.Close(); err != nil {
				t.Fatal(err)
			}
			if err := appendForkguardEvents(dir, numberedLogEvents(2, 2)); err != nil {
				t.Fatal(err)
			}
			var output strings.Builder
			a.out = &output
			if err := a.forkguardDecisionsCmd([]string{"--after", "0"}); err != nil {
				t.Fatal(err)
			}
			var batch forkguardDecisionBatch
			if err := json.Unmarshal([]byte(output.String()), &batch); err != nil || batch.Current != 2 || len(batch.Events) != 2 || batch.Events[0].Number != 1 || batch.Events[1].Number != 2 {
				t.Fatalf("repaired batch=%+v err=%v output=%s", batch, err, output.String())
			}
		})
	}
}

func TestForkguardDecisionHoleAfterPartialTailIsReportedAndDelivered(t *testing.T) {
	a, source := forkguardDeliveryFixture(t)
	dir := a.dir("forkguard")
	if err := appendForkguardEvents(dir, numberedLogEvents(1, 1)); err != nil {
		t.Fatal(err)
	}
	statePath := filepath.Join(dir, "decision-state.json")
	state, err := readForkguardDecisionState(statePath)
	if err != nil {
		t.Fatal(err)
	}
	state.Current = 2
	if err := writeForkguardDecisionState(statePath, state); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "decisions.jsonl")
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write([]byte(`{"number":2`)); err != nil {
		f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	decision := pcWorkerDecision("worker-proj.0123456789abcdef.scope")
	if err := appendForkguardEvents(dir, []forkguardEvent{{Decision: decision}}); err != nil {
		t.Fatal(err)
	}

	batch, err := readForkguardDecisionFiles(dir, 0)
	if err != nil || batch.Current != 3 || batch.MissingFrom != 2 || batch.MissingTo != 2 || len(batch.Events) != 2 || batch.Events[0].Number != 1 || batch.Events[1].Number != 3 {
		t.Fatalf("numbered journal=%+v err=%v", batch, err)
	}
	var output strings.Builder
	a.out = &output
	if err := a.forkguardDecisionsCmd([]string{"--after", "0"}); err != nil {
		t.Fatal(err)
	}
	var commandBatch forkguardDecisionBatch
	if err := json.Unmarshal([]byte(output.String()), &commandBatch); err != nil || commandBatch.Current != 3 || commandBatch.MissingFrom != 2 || commandBatch.MissingTo != 2 || len(commandBatch.Events) != 2 || commandBatch.Events[0].Number != 1 || commandBatch.Events[1].Number != 3 {
		t.Fatalf("decisions response=%+v err=%v output=%s", commandBatch, err, output.String())
	}

	*source = commandBatch
	var letters []string
	a.forkguardAlive = func() (map[string]session.Info, error) { return nil, nil }
	a.forkguardSend = func(_ map[string]session.Info, to string, _ bool, _ guide.Kind, msg string) error {
		if to != "lead" {
			t.Errorf("recipient=%q", to)
		}
		letters = append(letters, msg)
		return nil
	}
	a.forkguardConsumePC(context.Background(), &config.ForkguardConfig{PC: "pc", Mode: "act", Lead: "lead"})
	if len(letters) != 2 || !strings.Contains(letters[0], "с 2 по 2") || !strings.Contains(letters[1], decision.Unit.Name) || readForkguardCursor(t, a).Last != 3 {
		t.Fatalf("letters=%v cursor=%+v", letters, readForkguardCursor(t, a))
	}
}

func TestForkguardPCGraftHeavyOnlyLogs(t *testing.T) {
	a, source := forkguardDeliveryFixture(t)
	*source = forkguardDecisionBatch{Epoch: "pc-epoch"}
	a.forkguardConsumePC(context.Background(), &config.ForkguardConfig{PC: "pc", Mode: "act", Lead: "lead"})
	var logged strings.Builder
	a.log = slog.New(slog.NewTextHandler(&logged, nil))
	rapid := pcWorkerDecision("worker-proj.0123456789abcdef.scope")
	rapid.Reason = "rapid growth"
	*source = forkguardDecisionBatch{Epoch: "pc-epoch", Current: 2, Events: []forkguardEvent{
		{Number: 1, Decision: pcWorkerDecision("graft-heavy-123.scope")},
		{Number: 2, Decision: rapid},
	}}
	var sent, actions int
	a.forkguardSend = func(map[string]session.Info, string, bool, guide.Kind, string) error { sent++; return nil }
	a.forkguardExec = func(context.Context, string, ...string) error { actions++; return nil }
	a.forkguardConsumePC(context.Background(), &config.ForkguardConfig{PC: "pc", Mode: "act", Lead: "lead"})
	if sent != 0 || actions != 0 || !strings.Contains(logged.String(), "graft-heavy-123.scope") {
		t.Fatalf("sent=%d actions=%d log=%q", sent, actions, logged.String())
	}
}

func TestForkguardPCEmailRepeatsIfCursorSaveFails(t *testing.T) {
	a, source := forkguardDeliveryFixture(t)
	*source = forkguardDecisionBatch{Epoch: "pc-epoch"}
	cfg := &config.ForkguardConfig{PC: "pc", Mode: "act", Lead: "lead"}
	a.forkguardConsumePC(context.Background(), cfg)
	*source = forkguardDecisionBatch{Epoch: "pc-epoch", Current: 1, Events: []forkguardEvent{{Number: 1, Decision: pcWorkerDecision("worker-proj.0123456789abcdef.scope")}}}
	a.forkguardAlive = func() (map[string]session.Info, error) { return map[string]session.Info{}, nil }
	sends := 0
	a.forkguardSend = func(map[string]session.Info, string, bool, guide.Kind, string) error { sends++; return nil }
	failSave := true
	a.forkguardSaveCursorForTest = func(path string, c forkguardCursor) error {
		if failSave {
			failSave = false
			return errors.New("injected crash before cursor save")
		}
		return saveForkguardCursor(path, c)
	}
	a.forkguardConsumePC(context.Background(), cfg)
	if sends != 1 || readForkguardCursor(t, a).Last != 0 {
		t.Fatalf("first delivery sends=%d cursor=%+v", sends, readForkguardCursor(t, a))
	}
	a.forkguardConsumePC(context.Background(), cfg)
	if sends != 2 || readForkguardCursor(t, a).Last != 1 {
		t.Fatalf("replay sends=%d cursor=%+v", sends, readForkguardCursor(t, a))
	}
}

func TestForkguardPCWorkerTaskIDFromDescription(t *testing.T) {
	unit := "worker-proj.0123456789abcdef.scope"
	for description, want := range map[string]string{
		"worker job 1205-1827-fix-bug":             "1205-1827-fix-bug",
		"worker job 1205-1827-fix-bug command":     "1205-1827-fix-bug",
		"Description=worker job 1205-1827-fix-bug": "",
		"worker job ../worker/1205-1827-fix-bug":   "",
		"worker job 1205-1827-../../x":             "",
		"worker job 1205-1827-a/b":                 "",
		"worker job 42":                            "",
		"worker job 1205-18x7-fix-bug":             "",
		"worker job 1205_1827-fix-bug":             "",
		"worker job 1205-1827-задача.v2_x":         "1205-1827-задача.v2_x",
		"worker job 1205-1827-Ⅻ²":                  "1205-1827-Ⅻ²",
		"worker job 1205-1827-":                    "1205-1827-",
		"worker job 1205-1827":                     "",
		"worker job 1205-1827-fix-bug\tcommand":    "",
		"worker job 1205-1827-fix-bug  command":    "",
		" worker job 1205-1827-fix-bug":            "",
		"worker pc-serve":                          "",
		"worker job ":                              "",
		"worker job settle":                        "",
		"junk worker job 1205-1827-fix-bug":        "",
		"worker job 1205-1827-fix-bug\nextra":      "",
		"worker job 1205-1827-fix-bug unrelated":   "",
		"worker job 1205-1827-fix-bug ssh":         "",
		"worker job 1205-1827-fix-bug\ncommand":    "",
		"worker job 1205-1827-fix-bug command x":   "",
	} {
		got, ok := forkguardPCWorkerTaskID(unit, description)
		if (want != "" && (!ok || got != want)) || (want == "" && (ok || got != "")) {
			t.Errorf("forkguardPCWorkerTaskID(%q)=(%q,%v), want %q", description, got, ok, want)
		}
	}
	if id, ok := forkguardPCWorkerTaskID("worker-not-a-pc-scope.service", "worker job 42"); ok || id != "" {
		t.Fatalf("accepted non-PC scope id=%q found=%v", id, ok)
	}
}

func TestForkguardPCEventJSONCompatibility(t *testing.T) {
	type oldForkguardEvent struct {
		Number      uint64             `json:"number"`
		Decision    forkguard.Decision `json:"decision"`
		Disappeared bool               `json:"disappeared,omitempty"`
		Line        string             `json:"line,omitempty"`
	}
	oldJSON := []byte(`{"number":1,"decision":{"unit":{"name":"worker-proj.0123456789abcdef.scope"}}}`)
	var newLaptop forkguardEvent
	if err := json.Unmarshal(oldJSON, &newLaptop); err != nil || newLaptop.TaskID != "" {
		t.Fatalf("old PC event on new laptop: event=%+v err=%v", newLaptop, err)
	}
	encoded, err := json.Marshal(forkguardEvent{Number: 2, Decision: newLaptop.Decision, TaskID: "1206-0828-fix-bug"})
	if err != nil {
		t.Fatal(err)
	}
	var oldLaptop oldForkguardEvent
	if err := json.Unmarshal(encoded, &oldLaptop); err != nil || oldLaptop.Number != 2 || oldLaptop.Decision.Unit.Name == "" {
		t.Fatalf("new PC event on old laptop: event=%+v err=%v", oldLaptop, err)
	}
	withoutID, err := json.Marshal(forkguardEvent{Number: 3, Decision: newLaptop.Decision})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(withoutID), "task_id") {
		t.Fatalf("empty task id was serialized: %s", withoutID)
	}
}

func TestForkguardPCDescriptionReadOncePerDecisionAndFailureIsLogged(t *testing.T) {
	for _, fail := range []bool{false, true} {
		var logOutput bytes.Buffer
		a := &app{log: slog.New(slog.NewTextHandler(&logOutput, nil))}
		calls := 0
		a.forkguardDescForTest = func(ctx context.Context, unit string) (string, error) {
			calls++
			if _, ok := ctx.Deadline(); !ok || unit != "worker-proj.0123456789abcdef.scope" {
				t.Errorf("description request deadline/unit missing: %v %q", ctx, unit)
			}
			if fail {
				return "", errors.New("injected systemctl failure")
			}
			return "worker job 1206-0828-fix-bug command", nil
		}
		var saved []forkguardEvent
		a.forkguardAppendForTest = func(events []forkguardEvent) error { saved = append(saved, events...); return nil }
		r := forkguard.Result{Decisions: []forkguard.Decision{{Unit: forkguard.Unit{Name: "worker-proj.0123456789abcdef.scope"}, Reason: "hard threshold"}}}
		a.forkguardAppendPending(context.Background(), nil, r)
		wantID := "1206-0828-fix-bug"
		if fail {
			wantID = ""
		}
		if calls != 1 || len(saved) != 1 || saved[0].TaskID != wantID {
			t.Fatalf("failure=%v calls=%d events=%+v", fail, calls, saved)
		}
		if fail && !strings.Contains(logOutput.String(), "forkguard PC worker description") {
			t.Fatalf("description failure was not logged: %s", logOutput.String())
		}
	}
}

func TestForkguardPCDescriptionsShareOneDeadline(t *testing.T) {
	for name, late := range map[string]func() (string, error){
		// настоящий exec по сроку отвечает «signal: killed», а не ошибкой контекста (ревью 2)
		"killed": func() (string, error) { return "", errors.New("systemctl --user show Description: signal: killed") },
		// ответ без ошибки, пришедший уже после срока, тоже не берётся (ревью 3)
		"late success": func() (string, error) { return "worker job 1205-1827-fix-bug", nil },
	} {
		t.Run(name, func(t *testing.T) { testForkguardPCDescriptionsShareOneDeadline(t, late) })
	}
}

// Срок прошёл по часам, а таймер контекста ещё не отменил чтение: успешный ответ тоже не даёт id (ревью 4).
func TestForkguardPCDescriptionLateByClockHasNoTaskID(t *testing.T) {
	var logOutput bytes.Buffer
	a := &app{log: slog.New(slog.NewTextHandler(&logOutput, nil)), forkguardDescBudget: time.Minute}
	a.forkguardDescForTest = func(ctx context.Context, _ string) (string, error) {
		if ctx.Err() != nil {
			t.Fatal("context already done; the test must model a timer that has not fired yet")
		}
		a.now = func() time.Time { return time.Now().Add(time.Hour) }
		return "worker job 1205-1827-fix-bug", nil
	}
	var saved []forkguardEvent
	a.forkguardAppendForTest = func(events []forkguardEvent) error {
		saved = append(saved, events...)
		return nil
	}
	a.forkguardAppendPending(context.Background(), nil, forkguard.Result{Decisions: []forkguard.Decision{
		{Unit: forkguard.Unit{Name: "worker-a.0123456789abcdef.scope"}, Reason: "hard threshold"},
	}})
	if len(saved) != 1 || saved[0].TaskID != "" {
		t.Fatalf("late-by-clock description stored a task id: %+v", saved)
	}
	if !strings.Contains(logOutput.String(), "forkguard PC worker descriptions skipped at deadline") || !strings.Contains(logOutput.String(), "count=1") {
		t.Fatalf("late-by-clock read missing from the skipped count: %s", logOutput.String())
	}
}

func testForkguardPCDescriptionsShareOneDeadline(t *testing.T, late func() (string, error)) {
	const budget = 150 * time.Millisecond
	var logOutput bytes.Buffer
	a := &app{log: slog.New(slog.NewTextHandler(&logOutput, nil)), forkguardDescBudget: budget}
	calls := 0
	a.forkguardDescForTest = func(ctx context.Context, _ string) (string, error) {
		calls++
		<-ctx.Done()
		return late()
	}
	var saved []forkguardEvent
	a.forkguardAppendForTest = func(events []forkguardEvent) error {
		saved = append(saved, events...)
		return nil
	}
	result := forkguard.Result{Decisions: []forkguard.Decision{
		{Unit: forkguard.Unit{Name: "worker-a.0123456789abcdef.scope"}, Reason: "hard threshold"},
		{Unit: forkguard.Unit{Name: "worker-b.0123456789abcdef.scope"}, Reason: "hard threshold"},
		{Unit: forkguard.Unit{Name: "worker-c.0123456789abcdef.scope"}, Reason: "hard threshold"},
	}}
	started := time.Now()
	a.forkguardAppendPending(context.Background(), nil, result)
	elapsed := time.Since(started)
	if elapsed > budget+30*time.Millisecond {
		t.Fatalf("append exceeded shared description budget: elapsed=%s budget=%s", elapsed, budget)
	}
	if calls != 3 || len(saved) != 3 {
		t.Fatalf("calls=%d saved=%d", calls, len(saved))
	}
	for _, event := range saved {
		if event.TaskID != "" {
			t.Errorf("timed out description stored task id %q", event.TaskID)
		}
	}
	if strings.Count(logOutput.String(), "forkguard PC worker descriptions skipped at deadline") != 1 || !strings.Contains(logOutput.String(), "count=3") ||
		strings.Contains(logOutput.String(), `msg="forkguard PC worker description"`) {
		t.Fatalf("timeout summary missing or not aggregated: %s", logOutput.String())
	}
}

func TestForkguardPCWorkerActionRequiresActAndTaskID(t *testing.T) {
	for _, tc := range []struct {
		name, mode, id string
		wantStop       bool
	}{
		{name: "act with id", mode: "act", id: "1206-0828-fix-bug", wantStop: true},
		{name: "log with id", mode: "log", id: "1206-0828-fix-bug"},
		{name: "act without id", mode: "act"},
		{name: "act invalid id", mode: "act", id: "settle"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, _ := forkguardDeliveryFixture(t)
			a.workerJobsDir = t.TempDir()
			if err := os.MkdirAll(filepath.Join(a.workerJobsDir, "1206-0828-fix-bug"), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(a.workerJobsDir, "1206-0828-fix-bug", "job.json"), []byte(`{"id":"1206-0828-fix-bug","master":"owner"}`), 0600); err != nil {
				t.Fatal(err)
			}
			a.forkguardAlive = func() (map[string]session.Info, error) {
				return map[string]session.Info{"owner": {Name: "owner"}, "lead": {Name: "lead"}}, nil
			}
			var calls [][]string
			a.forkguardExec = func(_ context.Context, name string, args ...string) error {
				calls = append(calls, append([]string{name}, args...))
				if len(calls) == 1 {
					return errors.New("first attempt fails")
				}
				return nil
			}
			var recipients []string
			a.forkguardSend = func(_ map[string]session.Info, to string, _ bool, _ guide.Kind, _ string) error {
				recipients = append(recipients, to)
				return nil
			}
			event := forkguardEvent{Decision: pcWorkerDecision("worker-proj.0123456789abcdef.scope"), TaskID: tc.id}
			if err := a.forkguardHandlePCEvent(&config.ForkguardConfig{Mode: tc.mode, Lead: "lead"}, event, false); err != nil {
				t.Fatal(err)
			}
			if tc.wantStop {
				if len(calls) != 2 || strings.Join(calls[0], " ") != "worker stop 1206-0828-fix-bug --other-master" || strings.Join(calls[1], " ") != "worker stop 1206-0828-fix-bug --other-master" || len(recipients) != 1 || recipients[0] != "owner" {
					t.Fatalf("calls=%v recipients=%v", calls, recipients)
				}
			} else if len(calls) != 0 || len(recipients) != 1 || recipients[0] != "lead" {
				t.Fatalf("unexpected calls=%v recipients=%v", calls, recipients)
			}
		})
	}
}

func TestForkguardPCWorkerFallsBackToLeadWithoutOwner(t *testing.T) {
	for _, tc := range []struct {
		name  string
		write bool
	}{
		{name: "missing job file"},
		{name: "missing owner", write: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, source := forkguardDeliveryFixture(t)
			jobs := t.TempDir()
			a.workerJobsDir = jobs
			if tc.write {
				if err := os.MkdirAll(filepath.Join(jobs, "1206-0828-fix-bug"), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(jobs, "1206-0828-fix-bug", "job.json"), []byte(`{"id":"1206-0828-fix-bug"}`), 0600); err != nil {
					t.Fatal(err)
				}
			}
			a.forkguardConsumePC(context.Background(), &config.ForkguardConfig{PC: "pc", Mode: "act", Lead: "lead"}) // first contact seeds
			*source = forkguardDecisionBatch{Epoch: "pc-epoch", Current: 1, Events: []forkguardEvent{{Number: 1, Decision: pcWorkerDecision("worker-proj.0123456789abcdef.scope"), TaskID: "1206-0828-fix-bug"}}}
			var logOutput bytes.Buffer
			a.log = slog.New(slog.NewTextHandler(&logOutput, nil))
			a.forkguardAlive = func() (map[string]session.Info, error) {
				return map[string]session.Info{"lead": {Name: "lead"}}, nil
			}
			a.forkguardExec = func(context.Context, string, ...string) error { return nil }
			var recipients, messages []string
			a.forkguardSend = func(_ map[string]session.Info, to string, _ bool, _ guide.Kind, msg string) error {
				recipients = append(recipients, to)
				messages = append(messages, msg)
				return errors.New("injected send failure after attempt")
			}
			a.forkguardConsumePC(context.Background(), &config.ForkguardConfig{PC: "pc", Mode: "act", Lead: "lead"})
			if len(recipients) != 1 || recipients[0] != "lead" || len(messages) != 1 || !strings.Contains(messages[0], "действие выполнено: worker stop 1206-0828-fix-bug --other-master") {
				t.Fatalf("fallback recipients=%v messages=%v", recipients, messages)
			}
			if got := readForkguardCursor(t, a); got.Last != 1 {
				t.Fatalf("cursor=%+v; want advance after attempted lead letter", got)
			}
			if !strings.Contains(logOutput.String(), "forkguard PC worker owner unavailable; falling back to lead") || !strings.Contains(logOutput.String(), "forkguard letter failed") {
				t.Fatalf("fallback/attempt logs missing: %s", logOutput.String())
			}
		})
	}
}

func TestForkguardPCWorkerFallsBackToLeadWhenOwnerLetterFails(t *testing.T) {
	for _, tc := range []struct {
		name       string
		ownerError bool
	}{
		{name: "owner letter fails", ownerError: true},
		{name: "owner letter succeeds"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, _ := forkguardDeliveryFixture(t)
			jobs := t.TempDir()
			a.workerJobsDir = jobs
			if err := os.MkdirAll(filepath.Join(jobs, "1206-0828-fix-bug"), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(jobs, "1206-0828-fix-bug", "job.json"), []byte(`{"id":"1206-0828-fix-bug","master":"owner"}`), 0600); err != nil {
				t.Fatal(err)
			}
			a.forkguardAlive = func() (map[string]session.Info, error) {
				return map[string]session.Info{"owner": {Name: "owner"}, "lead": {Name: "lead"}}, nil
			}
			var recipients, messages []string
			a.forkguardSend = func(_ map[string]session.Info, to string, _ bool, _ guide.Kind, msg string) error {
				recipients = append(recipients, to)
				messages = append(messages, msg)
				if tc.ownerError && to == "owner" {
					return errors.New("owner session unavailable")
				}
				return nil
			}

			a.forkguardPCWorkerLetter(pcWorkerDecision("worker-proj.0123456789abcdef.scope"), "1206-0828-fix-bug", "действие выполнено", "lead")

			if tc.ownerError {
				if len(recipients) != 2 || recipients[0] != "owner" || recipients[1] != "lead" {
					t.Fatalf("recipients=%v; want owner then lead", recipients)
				}
				if !strings.HasPrefix(messages[1], messages[0]) || !strings.Contains(messages[1], "хозяину owner не доставлено: owner session unavailable") {
					t.Fatalf("fallback message=%q; original=%q", messages[1], messages[0])
				}
			} else if len(recipients) != 1 || recipients[0] != "owner" {
				t.Fatalf("recipients=%v; want only owner", recipients)
			}
		})
	}
}

func TestForkguardPCPollDoesNotBlockLocalSample(t *testing.T) {
	a := &app{log: slog.New(slog.NewTextHandler(io.Discard, nil)), cpu: map[string]*cpuHost{"pc": {ssh: "pc"}}, stateDir: t.TempDir()}
	a.forkguardHostname = func() (string, error) { return "laptop", nil }
	a.forkguardInterfaceAddrs = func() ([]net.Addr, error) { return nil, nil }
	a.forkguardResolveSSHHost = func(context.Context, string) (string, error) { return "pc.example", nil }
	started, release := make(chan struct{}), make(chan struct{})
	var firstPoll, releaseOnce sync.Once
	releasePoll := func() { releaseOnce.Do(func() { close(release) }) }
	cursorSaveStarted, releaseCursorSave, cursorSaveFinished := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var cursorSaveOnce sync.Once
	releaseCursorWrite := func() { cursorSaveOnce.Do(func() { close(releaseCursorSave) }) }
	var cursorSaveStartedOnce sync.Once
	a.forkguardSaveCursorForTest = func(path string, cursor forkguardCursor) error {
		cursorSaveStartedOnce.Do(func() { close(cursorSaveStarted) })
		<-releaseCursorSave
		err := saveForkguardCursor(path, cursor)
		close(cursorSaveFinished)
		return err
	}
	a.forkguardRemoteDecisions = func(context.Context, *cpuHost, uint64) (forkguardDecisionBatch, error) {
		firstPoll.Do(func() {
			close(started)
			<-release
		})
		return forkguardDecisionBatch{}, nil
	}
	cfg := &config.ForkguardConfig{PC: "pc", Interval: policy.Duration(time.Millisecond)}
	ctx, cancel := context.WithCancel(context.Background())
	localSample := make(chan struct{}, 1)
	a.forkguardSampled = func(forkguard.Sample) { localSample <- struct{}{} }
	sampled := make(chan struct{}, 3)
	a.forkguardSampleSource = func(config.ForkguardConfig) (forkguard.Sample, error) {
		sampled <- struct{}{}
		return forkguard.Sample{At: time.Now()}, nil
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		a.forkguardRun(ctx, cfg)
	}()
	// Курсор пишется в stateDir. Разблокировать все I/O перед TempDir cleanup, в том числе при падении теста.
	t.Cleanup(func() {
		releasePoll()
		releaseCursorWrite()
		cancel()
		<-done
	})
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("remote poll did not start")
	}
	select {
	case <-localSample:
	case <-time.After(100 * time.Millisecond):
		t.Fatal("local sample waited for remote ssh")
	}
	releasePoll()
	select {
	case <-cursorSaveStarted:
	case <-time.After(time.Second):
		t.Fatal("PC poll did not start saving its cursor")
	}
	cancel()
	select {
	case <-done:
		t.Fatal("forkguardRun returned while the PC cursor write was still blocked")
	default:
	}
	releaseCursorWrite()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("forkguardRun did not wait for the PC cursor write")
	}
	select {
	case <-cursorSaveFinished:
	default:
		t.Fatal("forkguardRun returned before the PC cursor write finished")
	}
}

func TestForkguardPCPollDoesNotStartOnPC(t *testing.T) {
	interfaceIP := "192.0.2.17"
	addresses := []net.Addr{&net.IPNet{IP: net.ParseIP(interfaceIP), Mask: net.CIDRMask(24, 32)}}
	tests := []struct {
		name        string
		local       string
		remote      string
		resolveErr  error
		wantPolling bool
	}{
		{name: "localhost", local: "Fedora-PC", remote: "localhost"},
		{name: "loopback", local: "Fedora-PC", remote: "127.0.0.1"},
		{name: "interface address", local: "Fedora-PC", remote: interfaceIP},
		{name: "local hostname with local suffix", local: "Fedora-PC", remote: "Fedora-PC.local"},
		{name: "different host", local: "fedora", remote: "fedora-pc.local", wantPolling: true},
		{name: "unresolved host", local: "Fedora-PC", resolveErr: errors.New("unresolved"), wantPolling: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			a := &app{log: slog.New(slog.NewTextHandler(io.Discard, nil)), cpu: map[string]*cpuHost{"pc": {ssh: "pc"}}, stateDir: t.TempDir()}
			a.forkguardInterfaceAddrs = func() ([]net.Addr, error) { return addresses, nil }
			a.forkguardHostname = func() (string, error) { return tc.local, nil }
			a.forkguardResolveSSHHost = func(ctx context.Context, alias string) (string, error) {
				if alias != "pc" {
					t.Errorf("resolved alias=%q, want pc", alias)
				}
				if _, ok := ctx.Deadline(); !ok {
					t.Error("SSH host resolution has no deadline")
				}
				return tc.remote, tc.resolveErr
			}
			pollStarted := make(chan struct{}, 1)
			a.forkguardRemoteDecisions = func(context.Context, *cpuHost, uint64) (forkguardDecisionBatch, error) {
				select {
				case pollStarted <- struct{}{}:
				default:
				}
				return forkguardDecisionBatch{}, nil
			}
			sampled := make(chan struct{}, 3)
			a.forkguardSampleSource = func(config.ForkguardConfig) (forkguard.Sample, error) {
				sampled <- struct{}{}
				return forkguard.Sample{At: time.Now()}, nil
			}
			cfg := &config.ForkguardConfig{PC: "pc", Interval: policy.Duration(5 * time.Millisecond)}
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan struct{})
			go func() {
				_ = a.forkguardRun(ctx, cfg)
				close(done)
			}()
			if tc.wantPolling {
				select {
				case <-pollStarted:
				case <-time.After(time.Second):
					cancel()
					t.Fatal("PC poll did not start for a different host")
				}
			} else {
				for range 3 {
					select {
					case <-pollStarted:
						cancel()
						t.Fatal("PC poll started on the PC host")
					case <-sampled:
					case <-time.After(time.Second):
						cancel()
						t.Fatal("forkguard did not sample repeatedly")
					}
				}
			}
			cancel()
			select {
			case <-done:
			case <-time.After(time.Second):
				t.Fatal("forkguard run did not stop")
			}
		})
	}
}

func TestForkguardPCDecisionsCommandReadsNumberedRows(t *testing.T) {
	a, _ := forkguardDeliveryFixture(t)
	if err := appendForkguardEvents(a.dir("forkguard"), numberedLogEvents(1, 2)); err != nil {
		t.Fatal(err)
	}
	var output strings.Builder
	a.out = &output
	if err := a.forkguardDecisionsCmd([]string{"--after", "1"}); err != nil {
		t.Fatal(err)
	}
	var got forkguardDecisionBatch
	if err := json.Unmarshal([]byte(output.String()), &got); err != nil || got.Epoch == "" || got.Current != 2 || len(got.Events) != 1 || got.Events[0].Number != 2 {
		t.Fatalf("batch=%+v err=%v output=%s", got, err, output.String())
	}
}

func forkguardDeliveryFixture(t *testing.T) (*app, *forkguardDecisionBatch) {
	t.Helper()
	a := &app{stateDir: t.TempDir(), log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	batch := &forkguardDecisionBatch{Epoch: "pc-epoch"}
	a.forkguardRemoteDecisions = func(ctx context.Context, _ *cpuHost, after uint64) (forkguardDecisionBatch, error) {
		select {
		case <-ctx.Done():
			return forkguardDecisionBatch{}, ctx.Err()
		default:
		}
		return batchAfter(*batch, after), nil
	}
	a.cpu = map[string]*cpuHost{"pc": {ssh: "pc"}}
	return a, batch
}

func batchAfter(batch forkguardDecisionBatch, after uint64) forkguardDecisionBatch {
	result := forkguardDecisionBatch{Epoch: batch.Epoch, Current: batch.Current, MissingFrom: batch.MissingFrom, MissingTo: batch.MissingTo}
	for _, event := range batch.Events {
		if event.Number > after {
			result.Events = append(result.Events, event)
		}
	}
	return result
}

func numberedLogEvents(first, last uint64) []forkguardEvent {
	events := make([]forkguardEvent, 0, last-first+1)
	for number := first; number <= last; number++ {
		events = append(events, forkguardEvent{Number: number, Line: "test decision"})
	}
	return events
}

// bulkLogEvents — события со строкой около 1 КиБ: ротация журнала (forkguardDecisionLogLimit) наступает через тысячу
// строк, а не через десятки тысяч, и каждая строка — своё открытие файла.
func bulkLogEvents(first, last uint64) []forkguardEvent {
	events := numberedLogEvents(first, last)
	for i := range events {
		events[i].Line = strings.Repeat("d", 900)
	}
	return events
}

func pcWorkerDecision(unit string) forkguard.Decision {
	return forkguard.Decision{Unit: forkguard.Unit{Name: unit, Current: 3500, Max: 4096}, Reason: "hard threshold", Stopping: true}
}

func readForkguardCursor(t *testing.T, a *app) forkguardCursor {
	t.Helper()
	cursor, err := loadForkguardCursor(a.dir("forkguard/pc-number.json"))
	if err != nil {
		t.Fatal(err)
	}
	return cursor
}
