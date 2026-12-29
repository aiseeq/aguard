package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/codexwatch"
	"github.com/aiseeq/akit/v2/codexlimit"
	"github.com/aiseeq/akit/v2/transcript"
	"github.com/aiseeq/akit/v2/transcriptdb"
)

// Одобрение держится на реплике пользователя в одобряемом окне: ссылка tl есть, роль user, время в окне, цитата из неё.
func TestCheckCodexApproval(t *testing.T) {
	now := time.Date(2026, 11, 22, 15, 0, 0, 0, time.UTC)
	resetsAt := time.Date(2026, 11, 24, 11, 55, 27, 0, time.UTC)
	said := time.Date(2026, 11, 22, 13, 50, 4, 0, time.UTC)
	ev := userEvent{At: said, Role: "user", Text: "Триггерни сброс личной учётки openai когда она кончится"}
	resolve := func(ev userEvent, err error) userRefResolver {
		return func(_ context.Context, ref string) (userEvent, error) {
			switch ref {
			case "ff4b27b6:298":
				return ev, err
			case "0badbad0:1":
				return userEvent{}, errors.New("no event at 0badbad0:1")
			case "0123abcd:4":
				return userEvent{At: ev.At, Role: "peer", Text: "письмо лида"}, nil
			}
			t.Fatalf("ссылка %q", ref)
			return ev, err
		}
	}
	good := "«Триггерни сброс личной учётки openai когда она кончится» (22.11 14:50:04 CET, tl ff4b27b6:298)"
	with := func(f func(*userEvent)) userEvent { e := ev; f(&e); return e }
	cases := []struct {
		name   string
		source string
		ev     userEvent
		err    error
		want   string // пусто — принято
	}{
		{"реплика пользователя", good, ev, nil, ""},
		{"старая запись: ссылка в начале", "ff4b27b6:298 22.11 14:50 «Триггерни сброс»", ev, nil, ""},
		{"без цитаты", "22.11 14:50, tl ff4b27b6:298", ev, nil, "нет цитаты"},
		{"короткая цитата", "«да, ок» (tl ff4b27b6:298)", ev, nil, "короче"},
		{"ответ в окне вопроса", "«сбрось при 100%» (tl ff4b27b6:298)", with(func(e *userEvent) {
			e.Role, e.Text, e.Answer = "ask", "Сбросить лимит codex?\nКогда?", "Да, сбрось при 100%\nпозже"
		}), nil, ""},
		{"цитата из вопроса агента в ask", "«Сбросить лимит codex при 100%» (tl ff4b27b6:298)", with(func(e *userEvent) {
			e.Role, e.Text, e.Answer = "ask", "Сбросить лимит codex при 100%?", "Нет"
		}), nil, "нет в реплике"},
		{"цитата из продолжения вопроса в ask", "«при 100% сразу» (tl ff4b27b6:298)", with(func(e *userEvent) {
			e.Role, e.Text, e.Answer = "ask", "Сбросить лимит codex\nпри 100% сразу?", "Нет"
		}), nil, "нет в реплике"},
		{"опасная цитата из вопроса с разделителем", "«цитата пользователя» (tl ff4b27b6:298)", with(func(e *userEvent) {
			e.Role, e.Text, e.Answer = "ask", "цитата пользователя ← Вопрос агента", "другой ответ"
		}), nil, "нет в реплике"},
		{"цитата из ответа ask при опасном тексте вопроса", "«ответ пользователя с цитатой» (tl ff4b27b6:298)", with(func(e *userEvent) {
			e.Role, e.Text, e.Answer = "ask", "цитата пользователя ← Вопрос агента", "ответ пользователя с цитатой"
		}), nil, ""},
		{"цитата 8 знаков", "«триггерн» (tl ff4b27b6:298)", ev, nil, ""},
		{"цитата 7 знаков", "«триггер» (tl ff4b27b6:298)", ev, nil, "короче"},
		{"первая ссылка не находится, вторая — реплика", "«Триггерни сброс личной» (tl 0badbad0:1, tl ff4b27b6:298)", ev, nil, ""},
		{"сначала письмо лида, потом реплика", "лид (tl 0123abcd:4): «Триггерни сброс личной» (tl ff4b27b6:298)", ev, nil, ""},
		{"нет ссылки", "«Триггерни сброс личной учётки» (22.11 14:50)", ev, nil, "нет ссылки tl"},
		{"ссылка не находится", good, ev, errors.New("no event"), "no event"},
		{"реплика агента", good, with(func(e *userEvent) { e.Role = "agent" }), nil, "а не пользователя"},
		{"письмо сессии", good, with(func(e *userEvent) { e.Role = "peer" }), nil, "а не пользователя"},
		{"до начала окна", good, with(func(e *userEvent) { e.At = resetsAt.Add(-codexWindow - time.Second) }), nil, "вне окна"},
		{"ровно начало окна", good, with(func(e *userEvent) { e.At = resetsAt.Add(-codexWindow) }), nil, ""},
		{"позже now", good, with(func(e *userEvent) { e.At = now.Add(time.Second) }), nil, "вне окна"},
		{"чужая цитата", "«сбрось обе учётки» (tl ff4b27b6:298)", ev, nil, "нет в реплике"},
		{"цитата в другом регистре и пробелах", "«триггерни  сброс личной» (tl ff4b27b6:298)", ev, nil, ""},
	}
	for _, c := range cases {
		err := checkCodexApproval(context.Background(), resolve(c.ev, c.err), c.source, resetsAt, now)
		switch {
		case c.want == "" && err != nil:
			t.Errorf("%s: отклонено: %v", c.name, err)
		case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)):
			t.Errorf("%s: %v, ждали %q", c.name, err, c.want)
		}
	}
}

// Взвод на проходе: строка окна без реплики пользователя не взводит (errApprovalRejected), с ней — взводит, и tl
// зовётся раз на строку; другого окна нет — пусто без tl; битый файл — ошибка чтения, не отказ строки.
func TestApprovedCodexChecked(t *testing.T) {
	resetsAt := time.Now().Add(48 * time.Hour).Truncate(time.Second)
	path := filepath.Join(t.TempDir(), "approved.tsv")
	calls := 0
	user := func(_ context.Context, _ string) (userEvent, error) {
		calls++
		return userEvent{At: time.Now().Add(-time.Hour), Role: "user", Text: "сбрось при 100%"}, nil
	}
	write := func(source string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(resetsAt.Format(time.RFC3339)+"\t"+source+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	check := (&approvalCache{}).checker(user)
	ctx := context.Background()
	write("«сбрось при 100%» (tl abcdef12:7)")
	for range 3 {
		if src, err := check(ctx, path, resetsAt); err != nil || !strings.Contains(src, "abcdef12:7") {
			t.Fatalf("с ссылкой: %q %v", src, err)
		}
	}
	if calls != 1 {
		t.Fatalf("tl вызван %d раз на одну строку, ждали 1", calls)
	}
	if src, err := check(ctx, path, resetsAt.Add(time.Hour)); err != nil || src != "" || calls != 1 {
		t.Fatalf("другое окно: %q %v, tl %d", src, err, calls)
	}
	write("«сбрось при 100%» (tl abcdef12:8)")
	if _, err := check(ctx, path, resetsAt); err != nil || calls != 2 {
		t.Fatalf("новая строка не проверена заново: %v, tl %d", err, calls)
	}
	write("лид: пользователь согласен")
	src, err := check(ctx, path, resetsAt)
	if src != "" || !errors.Is(err, errApprovalRejected) || !strings.Contains(err.Error(), "нет цитаты") {
		t.Fatalf("без реплики взвёл: %q %v", src, err)
	}
	if err := os.WriteFile(path, []byte("битая строка\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if src, err := check(ctx, path, resetsAt); err == nil || src != "" || errors.Is(err, errApprovalRejected) {
		t.Fatalf("битый файл: %q %v", src, err)
	}
	// взвод демона: строка без реплики отклоняется до вызова tl
	write("лид: пользователь согласен")
	if src, err := defaultCodexApprovals()(ctx, path, resetsAt); src != "" || !errors.Is(err, errApprovalRejected) {
		t.Fatalf("взвод демона принял строку без реплики: %q %v", src, err)
	}
}

// approve без ссылки на реплику пользователя и с репликой агента — находка в выводе, строка записана (walls-indirect-1214).
func TestCodexApproveWarnsWithoutUserRef(t *testing.T) {
	now := time.Date(2026, 11, 16, 12, 0, 0, 0, time.UTC)
	for name, c := range map[string]struct {
		said string
		role string
	}{
		"без ссылки":     {"«сбрось при 100%» (16.11 11:00)", "user"},
		"реплика агента": {codexApproveSaid, "agent"},
	} {
		a, cfg, path := approveFixture(t, now, now.Add(48*time.Hour))
		a.codexUserRef = func(ctx context.Context, ref string) (userEvent, error) {
			ev, err := fakeUserRef(ctx, ref)
			ev.Role = c.role
			return ev, err
		}
		if err := a.codexApprove(context.Background(), cfg, []string{"--account", "work", "--said", c.said}); err != nil {
			t.Fatalf("%s: код %v, ждали успех с предупреждением", name, err)
		}
		if got := a.out.(*bytes.Buffer).String(); !strings.Contains(got, "aguard codex approve: предупреждение: ") {
			t.Fatalf("%s: нет предупреждения в выводе: %s", name, got)
		}
		approvals, err := codexlimit.ReadApproved(path)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if source, ok := approvals.For(now.Add(48 * time.Hour)); !ok || source != c.said {
			t.Fatalf("%s: строка одобрения = %q, %v", name, source, ok)
		}
	}
}

// Событие akit по ссылке даёт ask.Answer раздельно от текста вопроса.
func TestFindUserEventUsesAkitAskAnswer(t *testing.T) {
	path := filepath.Join(t.TempDir(), "session.jsonl")
	data := `{"type":"assistant","timestamp":"2026-11-22T13:50:04Z","message":{"content":[{"type":"tool_use","id":"ask-1","name":"AskUserQuestion","input":{"questions":[{"question":"цитата пользователя ← Вопрос агента"}]}}]}}` + "\n" +
		`{"type":"user","timestamp":"2026-11-22T13:50:05Z","toolUseResult":{"answers":{"цитата пользователя ← Вопрос агента":"другой ответ"}},"message":{"content":[{"type":"tool_result","tool_use_id":"ask-1","content":"answered"}]}}` + "\n"
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	ev, err := findUserEvent(context.Background(), path+":2", transcript.EventRoots{}, nil, nil, nil)
	if err != nil || ev.Role != "ask" || ev.Text == "" || ev.Answer != "другой ответ" {
		t.Fatalf("событие ask: %+v, %v", ev, err)
	}
}

func TestFindUserEventFallsBackToTranscriptPath(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, ".local", "state", "worker", "worker-1", "codex", "sessions", "project", "session", "rollout-e7192203-1111-4111-8111-111111111111.jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	data := `{"type":"user","origin":{"kind":"human"},"timestamp":"2026-11-22T13:50:05Z","message":{"content":"Триггерни сброс личной учётки openai когда она кончится"}}` + "\n"
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	roots := codexUserEventRoots(transcript.EventRootsForHome(home))
	ev, err := findUserEvent(context.Background(), path+":1", roots, nil, nil, errors.New("database unavailable"))
	if err != nil || ev.Role != "user" || ev.Text != "Триггерни сброс личной учётки openai когда она кончится" {
		t.Fatalf("событие из файлового корня: %+v, %v", ev, err)
	}
}

type failedEventDB struct{ err error }

func (db failedEventDB) EachTSV(_ context.Context, _ transcriptdb.Query, _ func([]string) error) error {
	return db.err
}

type eventDBFunc func(context.Context, transcriptdb.Query, func([]string) error) error

func (f eventDBFunc) EachTSV(ctx context.Context, q transcriptdb.Query, row func([]string) error) error {
	return f(ctx, q, row)
}

func TestFindUserEventEventQueryFallsBackToFiles(t *testing.T) {
	path := filepath.Join(t.TempDir(), "session.jsonl")
	if err := os.WriteFile(path, []byte(`{"type":"user","origin":{"kind":"human"},"timestamp":"2026-11-22T13:50:04Z","message":{"role":"user","content":"сбрось лимит при 100%"}}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	roots := transcript.EventRoots{Home: t.TempDir(), DatabaseSemantics: true, RequireLiveCandidate: true, CompactAmbiguous: true}
	f := transcriptdb.File{ID: 42, Path: path, Lines: 1, EvLines: 1}
	ev, err := findUserEvent(context.Background(), path+":1", roots, []transcriptdb.File{f}, failedEventDB{errors.New("raw недоступен")}, nil)
	if err != nil || ev.Role != "user" || ev.Text != "сбрось лимит при 100%" {
		t.Fatalf("файловый fallback: %+v, %v", ev, err)
	}
}

func TestFindUserEventEventQueryDeadlineFallsBackToFiles(t *testing.T) {
	path := filepath.Join(t.TempDir(), "session.jsonl")
	if err := os.WriteFile(path, []byte(`{"type":"user","origin":{"kind":"human"},"timestamp":"2026-11-22T13:50:04Z","message":{"role":"user","content":"сбрось лимит при 100%"}}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	client := failedEventDB{context.DeadlineExceeded}
	file := transcriptdb.File{ID: 42, Path: path, Lines: 1, EvLines: 1}
	ev, err := findUserEvent(context.Background(), path+":1", transcript.EventRoots{}, []transcriptdb.File{file}, client, nil)
	if err != nil || ev.Role != "user" || ev.Text != "сбрось лимит при 100%" {
		t.Fatalf("ErrEventQuery с deadline клиента должен искать по файлам: %+v, %v", ev, err)
	}
}

func TestFindUserEventUsesPartialRefFiles(t *testing.T) {
	path := filepath.Join(t.TempDir(), "session.jsonl")
	if err := os.WriteFile(path, []byte(`{"type":"user","origin":{"kind":"human"},"timestamp":"2026-11-22T13:50:04Z","message":{"role":"user","content":"сбрось лимит при 100%"}}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	calls := 0
	client := eventDBFunc(func(context.Context, transcriptdb.Query, func([]string) error) error {
		calls++
		return nil
	})
	file := transcriptdb.File{ID: 42, Path: path, Lines: 1, EvLines: 1}
	_, _ = findUserEventFromRefFiles(context.Background(), path+":1", transcript.EventRoots{}, []transcriptdb.File{file}, client, errors.New("live session registry unavailable"))
	if calls == 0 {
		t.Fatal("частичные кандидаты RefFiles отброшены, выполнен файловый fallback")
	}
}

func TestFindUserEventFallbackWarningIsOnce(t *testing.T) {
	path := filepath.Join(t.TempDir(), "session.jsonl")
	if err := os.WriteFile(path, []byte(`{"type":"user","origin":{"kind":"human"},"timestamp":"2026-11-22T13:50:04Z","message":{"role":"user","content":"сбрось лимит при 100%"}}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	root := transcript.EventRoots{Home: t.TempDir()}
	warnings := 0
	ctx := codexUserRefFallbackWarningContext(context.Background(), func(ref string, cause error) {
		warnings++
		if ref != path+":1" || cause == nil {
			t.Errorf("параметры предупреждения ref=%q cause=%v", ref, cause)
		}
	})
	for range 2 {
		ev, err := findUserEvent(ctx, path+":1", root, nil, nil, errors.New("database unavailable"))
		if err != nil || ev.Role != "user" {
			t.Fatalf("fallback: %+v, %v", ev, err)
		}
	}
	if warnings != 1 {
		t.Fatalf("предупреждений=%d, нужно одно за проход", warnings)
	}
}

func TestCodexReadAllConnectsFallbackWarning(t *testing.T) {
	path := filepath.Join(t.TempDir(), "session.jsonl")
	if err := os.WriteFile(path, []byte(`{"type":"user","origin":{"kind":"human"},"timestamp":"2026-11-22T13:50:04Z","message":{"role":"user","content":"сбрось лимит при 100%"}}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	a, logs, cfg := armedApp(t)
	a.codexRead = func(_ context.Context, _, _ string, at time.Time) (codexwatch.Reading, error) {
		return codexwatch.Reading{At: at, ResetsAt: time.Now().Add(time.Hour)}, nil
	}
	a.codexApproved = func(ctx context.Context, _ string, _ time.Time) (string, error) {
		_, err := findUserEvent(ctx, path+":1", transcript.EventRoots{Home: t.TempDir()}, nil, nil, errors.New("database unavailable"))
		return "", err
	}
	a.codexReadAll(context.Background(), &cfg)
	if !strings.Contains(logs.String(), "событие найдено по файлам после ошибки базы транскриптов") {
		t.Fatalf("codexReadAll не подключил предупреждение fallback:\n%s", logs.String())
	}
}

func TestFindUserEventCanceledDuringSearchIsUnavailable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "session.jsonl")
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	type result struct {
		ev  userEvent
		err error
	}
	resultCh := make(chan result, 1)
	go func() {
		ev, err := findUserEvent(ctx, path+":1", transcript.EventRoots{Home: t.TempDir()}, []transcriptdb.File{{Path: path}}, nil, nil)
		resultCh <- result{ev: ev, err: err}
	}()
	writeNow := make(chan struct{})
	writerReady := make(chan error, 1)
	writerDone := make(chan error, 1)
	go func() {
		f, err := os.OpenFile(path, os.O_WRONLY, 0)
		if err != nil {
			writerReady <- err
			return
		}
		writerReady <- nil
		<-writeNow
		_, writeErr := f.Write([]byte(`{"type":"user","origin":{"kind":"human"},"timestamp":"2026-11-22T13:50:04Z","message":{"role":"user","content":"сбрось лимит при 100%"}}` + "\n"))
		writerDone <- errors.Join(writeErr, f.Close())
	}()
	if err := <-writerReady; err != nil {
		t.Fatal(err)
	}
	cancel()
	close(writeNow)
	if err := <-writerDone; err != nil {
		t.Fatal(err)
	}
	got := <-resultCh
	if !errors.Is(got.err, errTLUnavailable) || errors.Is(got.err, errApprovalRejected) {
		t.Fatalf("отмена внутри успешного поиска должна быть недоступностью: %+v, %v", got.ev, got.err)
	}
}

func TestFindUserEventReadFailureAndCanceledContextAreUnavailable(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing.jsonl")
	roots := transcript.EventRoots{Home: t.TempDir(), DatabaseSemantics: true, RequireLiveCandidate: true, CompactAmbiguous: true}
	f := transcriptdb.File{ID: 42, Path: missing, Lines: 1, EvLines: 1}
	_, err := findUserEvent(context.Background(), missing+":1", roots, []transcriptdb.File{f}, failedEventDB{errors.New("raw недоступен")}, nil)
	if !errors.Is(err, errTLUnavailable) || errors.Is(err, errApprovalRejected) {
		t.Fatalf("сбой чтения должен быть недоступностью: %v", err)
	}
	for _, tc := range []struct {
		name string
		ctx  func() (context.Context, context.CancelFunc)
	}{
		{"отмена", func() (context.Context, context.CancelFunc) {
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			return ctx, cancel
		}},
		{"таймаут", func() (context.Context, context.CancelFunc) {
			return context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := tc.ctx()
			defer cancel()
			_, err := findUserEvent(ctx, missing+":1", roots, []transcriptdb.File{f}, failedEventDB{errors.New("raw недоступен")}, nil)
			if !errors.Is(err, errTLUnavailable) || errors.Is(err, errApprovalRejected) {
				t.Fatalf("ctx должен быть недоступностью: %v", err)
			}
		})
	}
	available := filepath.Join(t.TempDir(), "available.jsonl")
	if err := os.WriteFile(available, []byte(`{"type":"user","origin":{"kind":"human"},"timestamp":"2026-11-22T13:50:04Z","message":{"role":"user","content":"сбрось лимит при 100%"}}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, makeCtx := range []func() (context.Context, context.CancelFunc){
		func() (context.Context, context.CancelFunc) {
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			return ctx, cancel
		},
		func() (context.Context, context.CancelFunc) {
			return context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		},
	} {
		ctx, cancel := makeCtx()
		_, err := findUserEvent(ctx, available+":1", roots, []transcriptdb.File{{ID: 51, Path: available, Lines: 1, EvLines: 1}}, failedEventDB{errors.New("raw недоступен")}, nil)
		cancel()
		if !errors.Is(err, errTLUnavailable) || errors.Is(err, errApprovalRejected) {
			t.Fatalf("ctx с доступным файловым fallback должен быть недоступностью: %v", err)
		}
		ctx, cancel = makeCtx()
		_, err = findUserEvent(ctx, available+":1", transcript.EventRoots{}, nil, nil, errors.New("база недоступна"))
		cancel()
		if !errors.Is(err, errTLUnavailable) || errors.Is(err, errApprovalRejected) {
			t.Fatalf("ctx при сбое базы должен быть недоступностью: %v", err)
		}
	}
}

func TestFindUserEventCanceledContextSkipsDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "session.jsonl")
	if err := os.WriteFile(path, []byte(`{"type":"user","origin":{"kind":"human"},"timestamp":"2026-11-22T13:50:04Z","message":{"role":"user","content":"сбрось лимит при 100%"}}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	calls := 0
	client := eventDBFunc(func(context.Context, transcriptdb.Query, func([]string) error) error {
		calls++
		return nil
	})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := findUserEvent(ctx, path+":1", transcript.EventRoots{}, []transcriptdb.File{{ID: 7, Path: path, Lines: 1, EvLines: 1}}, client, nil)
	if !errors.Is(err, errTLUnavailable) || calls != 0 {
		t.Fatalf("запросы базы при отменённом ctx=%d, err=%v", calls, err)
	}
}

func TestFindUserEventClientDeadlineWithoutCanceledContextFallsBackToFiles(t *testing.T) {
	path := filepath.Join(t.TempDir(), "session.jsonl")
	if err := os.WriteFile(path, []byte(`{"type":"user","origin":{"kind":"human"},"timestamp":"2026-11-22T13:50:04Z","message":{"role":"user","content":"сбрось лимит при 100%"}}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	client := failedEventDB{context.DeadlineExceeded}
	ev, err := findUserEvent(context.Background(), path+":1", transcript.EventRoots{}, []transcriptdb.File{{ID: 51, Path: path, Lines: 1, EvLines: 1}}, client, nil)
	if err != nil || ev.Role != "user" || ev.Text != "сбрось лимит при 100%" {
		t.Fatalf("client DeadlineExceeded при живом ctx должен искать по файлам: %+v, %v", ev, err)
	}
}

func TestUserEventFromEventsPrefersUserAndRejectsEmpty(t *testing.T) {
	at := time.Date(2026, 11, 22, 13, 50, 4, 0, time.UTC)
	ev, err := userEventFromEvents("mix:1", []transcript.Event{
		{Role: transcript.Think, Time: at, Text: "вопрос агента"},
		{Role: transcript.User, Time: at, Text: "ответ пользователя", Images: 2},
	})
	if err != nil || ev.Role != string(transcript.User) || ev.Text != "ответ пользователя" || ev.Images != 2 {
		t.Fatalf("среди событий выбрано не пользовательское: %+v, %v", ev, err)
	}
	if ev, err := userEventFromEvents("пусто:1", nil); err == nil || ev.Role != "" {
		t.Fatalf("пустой результат поиска принят: %+v, %v", ev, err)
	}
}

func TestFindUserEventRejectsNonUserEventRoles(t *testing.T) {
	lines := map[string]string{
		"think": `{"type":"assistant","timestamp":"2026-11-22T13:50:04Z","message":{"id":"m","content":[{"type":"thinking","thinking":"сбрось лимит при 100%"}]}}`,
		"cmd":   `{"type":"assistant","timestamp":"2026-11-22T13:50:04Z","message":{"id":"m","content":[{"type":"tool_use","id":"c","name":"Bash","input":{"command":"сбрось лимит при 100%"}}]}}`,
		"out":   `{"type":"user","timestamp":"2026-11-22T13:50:05Z","toolUseResult":{"stdout":"сбрось лимит при 100%"},"message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"c","content":"сбрось лимит при 100%"}]}}`,
	}
	want := map[string]string{"think": "think", "cmd": "cmd", "out": "out"}
	for name, line := range lines {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "session.jsonl")
			if err := os.WriteFile(path, []byte(line+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			ev, err := findUserEvent(context.Background(), path+":1", transcript.EventRoots{}, nil, nil, nil)
			if err != nil || ev.Role != want[name] {
				t.Fatalf("событие %s: %+v, %v", want[name], ev, err)
			}
			when := time.Now().Add(24 * time.Hour)
			err = checkCodexApproval(context.Background(), func(context.Context, string) (userEvent, error) { return ev, nil }, "«сбрось лимит при 100%» (tl abcdef12:1)", when, time.Now())
			if err == nil || errors.Is(err, errTLUnavailable) {
				t.Fatalf("роль %s не привела к отказу: %v", ev.Role, err)
			}
		})
	}
}

func TestCodexUserEventRootsKeepDatabaseConstraints(t *testing.T) {
	home := t.TempDir()
	roots := codexUserEventRoots(transcript.EventRootsForHome(home))
	if !roots.DatabaseSemantics || !roots.RequireLiveCandidate || !roots.CompactAmbiguous {
		t.Fatalf("ограничения кандидатов отключены: %+v", roots)
	}
	diskRoots := codexFilesystemEventRoots(roots)
	if diskRoots.DatabaseSemantics || diskRoots.RequireLiveCandidate || diskRoots.CompactAmbiguous {
		t.Fatalf("ограничения базы остались при файловом поиске: %+v", diskRoots)
	}
	path := filepath.Join(home, "session.jsonl")
	if err := os.WriteFile(path, []byte(`{"type":"user","timestamp":"2026-11-22T13:50:04Z","message":{"role":"user","content":"сбрось лимит при 100%"}}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := findUserEvent(context.Background(), path+":1", roots, nil, nil, nil); err == nil {
		t.Fatal("DatabaseSemantics принял файл, которого нет среди кандидатов базы")
	}
}

// Сбой поиска (таймаут, база недоступна) — не отказ строке: письма лиду «перепишите строку» нет, следующий проход проверит
// её заново; отказ по другой ссылке при непроверенной тоже не отказ — непроверенная могла бы строку держать.
func TestApprovedCodexTLUnavailableNotRejected(t *testing.T) {
	resetsAt := time.Now().Add(48 * time.Hour).Truncate(time.Second)
	path := filepath.Join(t.TempDir(), "approved.tsv")
	if err := os.WriteFile(path, []byte(resetsAt.Format(time.RFC3339)+"\t«сбрось при 100%» (tl 0badbad0:1, tl abcdef12:7)\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	down := true
	resolve := func(_ context.Context, ref string) (userEvent, error) {
		switch {
		case ref == "0badbad0:1":
			return userEvent{}, errors.New("событие не найдено")
		case down:
			return userEvent{}, fmt.Errorf("%w: %w", errTLUnavailable, context.DeadlineExceeded)
		}
		return userEvent{At: time.Now().Add(-time.Hour), Role: "user", Text: "сбрось при 100%"}, nil
	}
	check := (&approvalCache{}).checker(resolve)
	src, err := check(context.Background(), path, resetsAt)
	if src != "" || err == nil || errors.Is(err, errApprovalRejected) || !errors.Is(err, errTLUnavailable) {
		t.Fatalf("сбой tl: %q %v, ждали errTLUnavailable без отказа", src, err)
	}
	down = false
	if src, err := check(context.Background(), path, resetsAt); err != nil || src == "" {
		t.Fatalf("после сбоя tl строка не взвела: %q %v", src, err)
	}
}

// Файл сессии удалён, реплика осталась в базе: чья сессия, не проверить — не слово пользователя и не «недоступно».
func TestUserEventFromSourceRejectsGoneFile(t *testing.T) {
	gone := filepath.Join(t.TempDir(), "gone.jsonl")
	_, err := userEventFromSource("abcd1234:5", transcript.Source{Path: gone},
		[]transcript.Event{{Role: transcript.User, Text: "сбрось при 100%", Time: time.Now()}})
	if !errors.Is(err, errSessionFileGone) || errors.Is(err, errTLUnavailable) {
		t.Fatalf("удалённый файл: %v", err)
	}
	// Файл по тому же пути уже с другими записями: найденной в нём нет — тоже не слово пользователя.
	other := filepath.Join(t.TempDir(), "other.jsonl")
	line := `{"type":"user","entrypoint":"cli","uuid":"другая","origin":{"kind":"human"},"timestamp":"2026-11-22T13:50:05Z","message":{"role":"user","content":"x"}}` + "\n"
	if err := os.WriteFile(other, []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = userEventFromSource("abcd1234:5", transcript.Source{Path: other},
		[]transcript.Event{{Role: transcript.User, Text: "сбрось при 100%", Time: time.Now(), UUID: "та-самая"}})
	if !errors.Is(err, errSessionFileGone) {
		t.Fatalf("запись не из файла: %v", err)
	}
}

// Роль user у брифа бойца и суб-агента — не слово пользователя.
func TestFindUserEventRejectsProgramSessions(t *testing.T) {
	const said = "Триггерни сброс личной учётки openai когда она кончится"
	claude := func(entry, extra string) string {
		return `{"type":"user","entrypoint":"` + entry + `",` + extra + `"origin":{"kind":"human"},"timestamp":"2026-11-22T13:50:05Z","message":{"role":"user","content":"` + said + `"}}` + "\n"
	}
	codex := func(originator string) string {
		return `{"timestamp":"2026-11-22T13:50:00Z","type":"session_meta","payload":{"id":"e7192203-1111-4111-8111-111111111111","originator":"` + originator + `"}}` + "\n" +
			`{"timestamp":"2026-11-22T13:50:05Z","type":"event_msg","payload":{"type":"user_message","message":"` + said + `"}}` + "\n"
	}
	for _, tc := range []struct {
		name, dir, data, ref, why string
	}{
		{name: "мастер", data: claude("cli", ""), ref: ":1"},
		{name: "codex в терминале", data: codex("codex-tui"), ref: ":2"},
		{name: "боец codex", data: codex("codex_exec"), ref: ":2", why: "codex_exec"},
		{name: "codex с чужой первой строкой", data: "{}\n" + codex("codex_exec"), ref: ":3", why: "codex_exec"},
		{name: "codex без originator", data: codex(""), ref: ":2", why: "originator отсутствует"},
		{name: "codex без originator с чужой первой строкой", data: "{}\n" + codex(""), ref: ":3", why: "originator отсутствует"},
		{name: "цитата session_meta в реплике", data: claude("cli", `"note":{"type":"session_meta"},`), ref: ":1"},
		{name: "claude -p", data: claude("sdk-cli", ""), ref: ":1", why: "запущена программой"},
		{name: "сжатие cl в беседе пользователя", data: claude("cli", `"uuid":"u1",`) + claude("sdk-cli", `"uuid":"u2",`), ref: ":1"},
		{name: "claude -p в беседе пользователя", data: claude("cli", `"uuid":"u1",`) + claude("sdk-cli", `"uuid":"u2",`), ref: ":2", why: "запущена программой"},
		{name: "боковая ветка", data: claude("cli", `"isSidechain":true,`), ref: ":1", why: "суб-агент"},
		{name: "файл суб-агента", dir: "e7192203-1111-4111-8111-111111111111/subagents", data: claude("cli", ""), ref: ":1", why: "суб-агент"},
		{name: "строка роли от cl", data: strings.ReplaceAll(claude("cli", ""), said, "Ты лид (cl поднял сессию заново в 22:36 на Claude Code 2.1.341): старт роли по скиллу coordinator."), ref: ":1", why: "реплика от cl"},
		{name: "цитата метки в реплике", data: claude("cli", `"note":"\"entrypoint\":\"sdk-cli\"",`), ref: ":1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			name := "rollout-e7192203-1111-4111-8111-111111111111.jsonl"
			if tc.dir != "" {
				name = "agent-a1b2c3.jsonl"
			}
			path := filepath.Join(home, ".claude", "projects", "p", tc.dir, name)
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(tc.data), 0o600); err != nil {
				t.Fatal(err)
			}
			ev, err := findUserEvent(t.Context(), path+tc.ref, codexUserEventRoots(transcript.EventRootsForHome(home)), nil, nil, errors.New("база недоступна"))
			switch {
			case tc.why == "" && (err != nil || ev.Text != said):
				t.Fatalf("реплика пользователя: %+v, %v", ev, err)
			case tc.why != "" && (err == nil || !strings.Contains(err.Error(), tc.why) || errors.Is(err, errTLUnavailable)):
				t.Fatalf("want отказ %q: %+v, %v", tc.why, ev, err)
			}
		})
	}
}

// Живая сверка с tl запускается явно, поскольку читает пользовательскую базу транскриптов.
func TestLiveUserRefMatchesTL(t *testing.T) {
	if os.Getenv("AGUARD_LIVE_USERREF") != "1" {
		t.Skip("set AGUARD_LIVE_USERREF=1 to compare with tl")
	}
	refs := strings.Fields(os.Getenv("AGUARD_LIVE_USERREF_REFS"))
	if len(refs) == 0 {
		t.Fatal("AGUARD_LIVE_USERREF_REFS must contain references separated by spaces")
	}
	for _, ref := range refs {
		t.Run(ref, func(t *testing.T) {
			got, gotErr := tlUserRef(t.Context(), ref)
			cmd := exec.CommandContext(t.Context(), "tl", ref)
			out, cmdErr := cmd.Output()
			lines := strings.SplitN(string(out), "\n", 2)
			if errors.Is(gotErr, errSessionFileGone) && cmdErr == nil {
				t.Logf("%s: файл сессии удалён, tl нашёл реплику в базе — отказ по замыслу: %s", ref, strings.TrimSpace(lines[0]))
				return
			}
			if gotErr != nil || cmdErr != nil {
				if gotErr == nil || cmdErr == nil {
					t.Fatalf("отказ разошёлся: tlUserRef=(%+v, %v), tl=(%q, %v)", got, gotErr, out, cmdErr)
				}
				t.Logf("%s: отказ с обеих сторон (tlUserRef: %v; tl: %s)", ref, gotErr, strings.TrimSpace(string(out)))
				return
			}
			fields := strings.Fields(lines[0])
			if len(fields) < 6 || fields[0] != "---" {
				t.Fatalf("не удалось разобрать вывод tl как есть: %q", out)
			}
			when := strings.Join(fields[1:4], " ")
			role := fields[5]
			text := ""
			if len(lines) == 2 {
				text = strings.TrimSuffix(lines[1], "\n")
			}
			shown := transcript.Event{Text: got.Text, Images: got.Images}.Shown()
			if role != got.Role || when != got.At.Local().Format("02.01.2006 15:04:05 MST") || text != shown {
				t.Fatalf("tl и aguard разошлись: tl=(%s, %s, %q), aguard=(%s, %s, %q); raw=%q",
					role, when, text, got.Role, got.At.Local().Format("02.01.2006 15:04:05 MST"), shown, out)
			}
			t.Logf("%s: совпало, %s %s %q", ref, role, when, text)
		})
	}
}
