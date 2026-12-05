package main

import (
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
	"github.com/aiseeq/akit/session"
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
		if kind != "forkguard.stopped" || !strings.Contains(msg, "worker-") || !strings.Contains(msg, "hard threshold") {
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
	if err := appendForkguardEvents(dir, numberedLogEvents(1, 30000)); err != nil {
		t.Fatal(err)
	}
	old, err := os.Stat(filepath.Join(dir, "decisions.jsonl.1"))
	if err != nil || old.Size() > forkguardDecisionLogLimit {
		t.Fatalf("old rotation stat=%v err=%v", old, err)
	}
	if err := appendForkguardEvents(dir, numberedLogEvents(30001, 31000)); err != nil {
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
	if batch.Current != 31000 || len(batch.Events) != int(31000-firstOld.Number+1) || batch.Events[0].Number != firstOld.Number || batch.Events[len(batch.Events)-1].Number != 31000 {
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
	if err := appendForkguardEvents(dir, numberedLogEvents(1, 30000)); err != nil {
		t.Fatal(err)
	}
	if err := appendForkguardEvents(dir, numberedLogEvents(30001, 60000)); err != nil {
		t.Fatal(err)
	}
	if err := appendForkguardEvents(dir, numberedLogEvents(60001, 61000)); err != nil {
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
	pending := a.forkguardAppendPending(nil, forkguard.Result{Lines: []string{"queued decision"}})
	if len(pending) != 1 {
		t.Fatalf("first write did not remain pending: %v", pending)
	}
	pending = a.forkguardAppendPending(pending, forkguard.Result{})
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

func TestForkguardPCWorkerIDExtensionPointIsNotFound(t *testing.T) {
	if id, ok := forkguardPCWorkerTaskID("worker-proj.0123456789abcdef.scope", "Description=worker job id=abc"); ok || id != "" {
		t.Fatalf("unexpected task id %q, found=%v", id, ok)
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
	a.forkguardRemoteDecisions = func(context.Context, *cpuHost, uint64) (forkguardDecisionBatch, error) {
		firstPoll.Do(func() {
			close(started)
			<-release
		})
		return forkguardDecisionBatch{}, nil
	}
	cfg := &config.ForkguardConfig{PC: "pc", Interval: policy.Duration(time.Millisecond)}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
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
	// Курсор пишется в stateDir: дождаться выхода forkguardRun (он ждёт опрос PC) до очистки TempDir.
	t.Cleanup(func() {
		releasePoll()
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
