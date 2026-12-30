package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/codexwatch"
	"github.com/aiseeq/aguard/internal/config"
	"github.com/aiseeq/aguard/internal/said"
	"github.com/aiseeq/akit/v2/oneshot"
)

// saidBench — said на подставном codex: настоящий akit/oneshot с CODEX_HOME на вызов. Учётка отвечает по файлу
// <home>/answer: текст отказа — turn.failed и код 1, как настоящий codex; файла нет — ответ модели.
type saidBench struct {
	a    *app
	c    *config.Config
	st   *said.State
	logs *bytes.Buffer
	dir  string
	seen string // файл: CODEX_HOME вызовов по порядку
}

const fakeCodex = `#!/bin/sh
cat >/dev/null
echo "$CODEX_HOME" >>"$FAKE_SEEN"
if [ -f "$CODEX_HOME/answer" ]; then
  printf '{"type":"turn.failed","error":{"message":"%s"}}\n' "$(cat "$CODEX_HOME/answer")"
  exit 1
fi
printf '%s\n' '{"type":"item.completed","item":{"type":"agent_message","text":"{\"items\":[]}"}}'
printf '%s\n' '{"type":"turn.completed","usage":{"input_tokens":10,"cached_input_tokens":0,"output_tokens":1}}'
`

func newSaidBench(t *testing.T) *saidBench {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	if err := os.MkdirAll(bin, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "codex"), []byte(fakeCodex), 0o700); err != nil {
		t.Fatal(err)
	}
	approved := filepath.Join(dir, ".config", "models", "approved")
	if err := os.MkdirAll(filepath.Dir(approved), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(approved, []byte("luna gpt-6-luna\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	seen := filepath.Join(dir, "seen")
	t.Setenv("HOME", dir)
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	t.Setenv("FAKE_SEEN", seen)
	var logs bytes.Buffer
	a := &app{home: dir, stateDir: filepath.Join(dir, "state"), log: slog.New(slog.NewTextHandler(&logs, nil))}
	if err := os.MkdirAll(a.dir("codex"), 0o700); err != nil {
		t.Fatal(err)
	}
	c := &config.Config{Said: said.Default(), Codex: codexwatch.Default(dir)}
	c.Said.File = filepath.Join(dir, "said.tsv")
	c.Codex.Mode, c.Codex.Lead = codexwatch.ModeLog, "lead"
	for _, acc := range c.Codex.Accounts {
		if err := os.MkdirAll(acc.Home, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	a.saidWorker = filepath.Join(dir, "worker-not-stubbed") // a test without b.worker never reaches the real worker
	return &saidBench{a: a, c: c, logs: &logs, dir: dir, seen: seen, st: &said.State{Pending: []said.Pending{
		{Event: said.Event{Session: "s1", Line: 1, Text: "реплика один"}},
		{Event: said.Event{Session: "s1", Line: 2, Text: "реплика два"}},
	}}}
}

// roundDirs — папки для целого saidRound: реестр, транскрипты, состояние.
func (b *saidBench) roundDirs(t *testing.T) {
	t.Helper()
	b.a.reg.Dir, b.a.projects = filepath.Join(b.dir, "sessions"), filepath.Join(b.dir, "projects")
	for _, d := range []string{b.a.projects, b.a.dir("said")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
}

// refuse — учётка отказывает этим текстом.
func (b *saidBench) refuse(t *testing.T, account, text string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(b.home(account), "answer"), []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

func (b *saidBench) home(account string) string {
	for _, acc := range b.c.Codex.Accounts {
		if acc.Name == account {
			return acc.Home
		}
	}
	panic("нет учётки " + account)
}

// measure — файл замера codexwatch у учётки.
func (b *saidBench) measure(t *testing.T, account string, at time.Time, used float64, denied bool) {
	t.Helper()
	st := codexwatch.State{ResetsAt: time.Now().Add(72 * time.Hour), Samples: []codexwatch.Sample{{At: at, Used: used}},
		Denied: denied}
	data, err := json.Marshal(st)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(b.a.dir("codex"), account+".json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// calls — вызовы codex с прошлого calls: имена учёток по порядку.
func (b *saidBench) calls(t *testing.T) []string {
	t.Helper()
	data, err := os.ReadFile(b.seen)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(b.seen); err != nil {
		t.Fatal(err)
	}
	var out []string
	for line := range strings.Lines(string(data)) {
		for _, acc := range b.c.Codex.Accounts {
			if strings.TrimSpace(line) == acc.Home {
				out = append(out, acc.Name)
			}
		}
	}
	return out
}

func (b *saidBench) classify(t *testing.T) []said.Record {
	t.Helper()
	recs, err := b.a.saidClassify(context.Background(), b.c, b.st)
	if err != nil {
		t.Fatal(err)
	}
	return recs
}

// fakeWorker records each invocation and serves a numbered response: JSON on stdout, with the configured exit code.
func (b *saidBench) worker(t *testing.T, responses ...struct {
	json string
	code int
}) string {
	t.Helper()
	dir := filepath.Join(b.dir, "worker")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for i, response := range responses {
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("response-%d", i+1)), []byte(response.json), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("status-%d", i+1)), []byte(strconv.Itoa(response.code)), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	path := filepath.Join(dir, "worker")
	script := `#!/bin/sh
n=0
[ ! -f "$WORKER_COUNT" ] || n=$(cat "$WORKER_COUNT")
n=$((n + 1))
echo "$n $*" >>"$WORKER_ARGS"
echo "$n" >"$WORKER_COUNT"
if [ -f "$WORKER_DIR/stderr-$n" ]; then cat "$WORKER_DIR/stderr-$n" >&2; fi
if [ -f "$WORKER_DIR/sleep-$n" ]; then exec sleep "$(cat "$WORKER_DIR/sleep-$n")"; fi
cat "$WORKER_DIR/response-$n"
exit "$(cat "$WORKER_DIR/status-$n")"
`
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("WORKER_DIR", dir)
	t.Setenv("WORKER_COUNT", filepath.Join(dir, "count"))
	t.Setenv("WORKER_ARGS", filepath.Join(dir, "args"))
	b.a.saidWorker = path
	return filepath.Join(dir, "args")
}

func TestSaidWorkerRepeatedReplacementKeepsReplyQueued(t *testing.T) {
	b := newSaidBench(t)
	work := b.home("work")
	b.refuse(t, "work", "Your workspace is out of credits.")
	b.worker(t,
		struct {
			json string
			code int
		}{fmt.Sprintf(`{"account":"work","codex_home":%q,"accounts":[]}`, work), 0},
		struct {
			json string
			code int
		}{fmt.Sprintf(`{"account":"work","codex_home":%q,"accounts":[],"marked":true}`, work), 0},
		// worker keeps offering the refused account on every later pick too
		struct {
			json string
			code int
		}{fmt.Sprintf(`{"account":"work","codex_home":%q,"accounts":[]}`, work), 0},
		struct {
			json string
			code int
		}{fmt.Sprintf(`{"account":"work","codex_home":%q,"accounts":[],"marked":false}`, work), 0},
	)
	b.st.Pending = b.st.Pending[:1]
	recs := b.classify(t)
	if got := b.calls(t); strings.Join(got, ",") != "work" {
		t.Fatalf("модель вызвана по уже отказавшей учётке: %v", got)
	}
	for _, rec := range recs {
		if rec.At.IsZero() || rec.Ref == "" {
			t.Fatalf("в журнал ушла запись без вызова модели: %+v", rec)
		}
	}
	if !strings.Contains(b.logs.String(), "уже отказавшую") {
		t.Fatalf("причина ожидания не в журнале демона: %s", b.logs.String())
	}
	if len(b.st.Pending) != 1 || b.st.Pending[0].Attempts != 0 || b.st.Pause.IsZero() || !strings.Contains(b.st.Skip, "work") {
		t.Fatalf("отказавшая учётка должна оставить реплику в очереди с причиной: %+v", b.st)
	}
}

func TestSaidLocalQuotaErrorDoesNotAskWorkerOut(t *testing.T) {
	b := newSaidBench(t)
	work := b.home("work")
	quotaHome := filepath.Join(b.dir, "quota-home")
	if err := os.MkdirAll(quotaHome, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(quotaHome, "git"), []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	b.a.home = quotaHome
	args := b.worker(t, struct {
		json string
		code int
	}{fmt.Sprintf(`{"account":"work","codex_home":%q,"accounts":[]}`, work), 0},
		struct {
			json string
			code int
		}{fmt.Sprintf(`{"account":"personal","codex_home":%q,"accounts":[]}`, b.home("personal")), 0})
	b.st.Pending = b.st.Pending[:1]
	b.classify(t)
	data, err := os.ReadFile(args)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "--out") {
		t.Fatalf("локальная ошибка с quota была передана worker как отказ модели: %s", data)
	}
	if got := b.calls(t); len(got) != 0 {
		t.Fatalf("модель вызвана при локальной ошибке: %v", got)
	}
	if len(b.st.Pending) != 1 {
		t.Fatalf("очередь потеряна: %+v", b.st)
	}
}

func TestSaidWorkerReplacementIncludesTimeoutAndStderr(t *testing.T) {
	b := newSaidBench(t)
	work, personal := b.home("work"), b.home("personal")
	b.refuse(t, "work", "Your workspace is out of credits.")
	args := b.worker(t,
		struct {
			json string
			code int
		}{fmt.Sprintf(`{"account":"work","codex_home":%q,"accounts":[]}`, work), 0},
		struct {
			json string
			code int
		}{fmt.Sprintf(`{"account":"personal","codex_home":%q,"accounts":[]}`, personal), 0},
	)
	b.st.Pending = b.st.Pending[:1]
	b.classify(t)
	data, err := os.ReadFile(args)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != 2 || !strings.Contains(lines[1], "--out work --why ") || !strings.Contains(lines[1], "--for "+b.c.Said.Timeout.D().String()) {
		t.Fatalf("аргументы выбора замены: %q", data)
	}
}

func TestSaidWorkerExitTwoIncludesStderr(t *testing.T) {
	b := newSaidBench(t)
	args := b.worker(t, struct {
		json string
		code int
	}{"", 2})
	if err := os.WriteFile(filepath.Join(b.dir, "worker", "stderr-1"), []byte("worker diagnostic"), 0o600); err != nil {
		t.Fatal(err)
	}
	b.st.Pending = b.st.Pending[:1]
	b.classify(t)
	if len(b.st.Pending) != 1 || !strings.Contains(b.st.Skip, "worker diagnostic") || !strings.Contains(b.logs.String(), "worker diagnostic") {
		t.Fatalf("stderr worker отсутствует в ожидании или журнале: state=%+v logs=%s", b.st, b.logs.String())
	}
	if data, err := os.ReadFile(args); err != nil || !strings.Contains(string(data), "account pick --json") {
		t.Fatalf("args=%q err=%v", data, err)
	}
}

func TestSaidWorkerTimeoutKeepsQueueAndSkipsModel(t *testing.T) {
	b := newSaidBench(t)
	old := codexReadTimeout
	codexReadTimeout = 100 * time.Millisecond
	defer func() { codexReadTimeout = old }()
	b.worker(t, struct {
		json string
		code int
	}{fmt.Sprintf(`{"account":"work","codex_home":%q}`, b.home("work")), 0})
	if err := os.WriteFile(filepath.Join(b.dir, "worker", "sleep-1"), []byte("2"), 0o600); err != nil {
		t.Fatal(err)
	}
	b.st.Pending = b.st.Pending[:1]
	b.classify(t)
	if got := b.calls(t); len(got) != 0 {
		t.Fatalf("модель вызвана после timeout worker: %v", got)
	}
	if len(b.st.Pending) != 1 || b.st.Pending[0].Attempts != 0 || b.st.Pause.IsZero() || !strings.Contains(b.st.Skip, "нет ответа") {
		t.Fatalf("очередь/попытка/причина таймаута: %+v", b.st)
	}
}

func TestSaidWorkerContextCancelKeepsQueueAndSkipsModel(t *testing.T) {
	b := newSaidBench(t)
	b.worker(t, struct {
		json string
		code int
	}{fmt.Sprintf(`{"account":"work","codex_home":%q}`, b.home("work")), 0})
	if err := os.WriteFile(filepath.Join(b.dir, "worker", "sleep-1"), []byte("5"), 0o600); err != nil {
		t.Fatal(err)
	}
	b.st.Pending = b.st.Pending[:1]
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { _, err := b.a.saidClassify(ctx, b.c, b.st); done <- err }()
	deadline := time.After(3 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(b.dir, "worker", "count")); err == nil {
			break
		}
		select {
		case <-deadline:
			t.Fatal("worker не был вызван")
		default:
			time.Sleep(5 * time.Millisecond)
		}
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if got := b.calls(t); len(got) != 0 {
		t.Fatalf("модель вызвана после отмены worker: %v", got)
	}
	if len(b.st.Pending) != 1 || b.st.Pending[0].Attempts != 0 || !b.st.Pause.IsZero() {
		t.Fatalf("очередь/попытка: %+v", b.st)
	}
}

func TestSaidProjectRootReadFailureKeepsPendingAndMarksDown(t *testing.T) {
	b := newSaidBench(t)
	b.worker(t, struct {
		json string
		code int
	}{fmt.Sprintf(`{"account":"work","codex_home":%q}`, b.home("work")), 0})
	if err := os.WriteFile(filepath.Join(b.dir, "git"), []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	b.st.Pending = b.st.Pending[:1]
	recs := b.classify(t)
	if len(recs) != 1 || !recs[0].Down || recs[0].Err == "" {
		t.Fatalf("ошибка чтения корня не отмечена как Down: %+v", recs)
	}
	if len(b.st.Pending) != 1 || b.st.Pending[0].Attempts != 0 || b.st.Pause.IsZero() || b.st.DownSince.IsZero() {
		t.Fatalf("реплика выбыла или попытка списана: pending=%+v pause=%v down=%v", b.st.Pending, b.st.Pause, b.st.DownSince)
	}
	if got := b.calls(t); len(got) != 0 {
		t.Fatalf("модель вызвана при ошибке списка проектов: %v", got)
	}
}

func TestSaidWorkerPickUsesReturnedCodexHome(t *testing.T) {
	b := newSaidBench(t)
	home := filepath.Join(b.dir, "worker-home")
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	args := b.worker(t, struct {
		json string
		code int
	}{fmt.Sprintf(`{"account":"picked","codex_home":%q,"accounts":[],"marked":false}`, home), 0})
	b.a.saidModel = func(gotHome, _ string) said.Model {
		if gotHome != home {
			t.Errorf("CODEX_HOME модели %q, worker вернул %q", gotHome, home)
		}
		return func(context.Context, string) (oneshot.Result, error) {
			return oneshot.Result{Text: `{"items":[]}`, ID: "gpt-6-luna"}, nil
		}
	}
	b.st.Pending = b.st.Pending[:1]
	recs := b.classify(t)
	if len(recs) != 1 || recs[0].Account != "picked" {
		t.Fatalf("запись %+v", recs)
	}
	if got := b.calls(t); strings.Join(got, ",") != "" {
		t.Fatalf("вызывалась модель из списка aguard: %v", got)
	}
	if data, err := os.ReadFile(args); err != nil || !strings.Contains(string(data), "--json --for") {
		t.Fatalf("аргументы worker %q, err=%v", data, err)
	}
}

func TestSaidWorkerOutSelectsReplacement(t *testing.T) {
	b := newSaidBench(t)
	work, personal := b.home("work"), b.home("personal")
	b.refuse(t, "work", "Your workspace is out of credits.")
	args := b.worker(t,
		struct {
			json string
			code int
		}{fmt.Sprintf(`{"account":"work","codex_home":%q,"accounts":[],"marked":false}`, work), 0},
		struct {
			json string
			code int
		}{fmt.Sprintf(`{"account":"personal","codex_home":%q,"accounts":[],"marked":true}`, personal), 0},
		struct {
			json string
			code int
		}{fmt.Sprintf(`{"account":"personal","codex_home":%q,"accounts":[],"marked":false}`, personal), 0},
	)
	b.st.Pending = b.st.Pending[:1]
	b.classify(t)
	wantCalls(t, b.calls(t), "work", "personal")
	data, err := os.ReadFile(args)
	if err != nil || !strings.Contains(string(data), "--out work --why oneshot: codex: exit status 1: Your workspace is out of credits.") {
		t.Fatalf("worker не получил отказ: %q, err=%v", data, err)
	}
}

func TestSaidWorkerReplacementUnavailableRecordsDown(t *testing.T) {
	b := newSaidBench(t)
	work := b.home("work")
	b.refuse(t, "work", "Your workspace is out of credits.")
	b.worker(t,
		struct {
			json string
			code int
		}{fmt.Sprintf(`{"account":"work","codex_home":%q,"accounts":[],"marked":false}`, work), 0},
		struct {
			json string
			code int
		}{`{"accounts":[{"name":"personal","reason":"used_percent 100"}],"marked":true}`, 1})
	b.st.Pending = b.st.Pending[:1]
	recs := b.classify(t)
	// only the refusal is a model call; the wait for a replacement is state, not a journal record
	if len(recs) != 1 || !recs[0].Down || recs[0].At.IsZero() || len(b.st.Pending) != 1 || !strings.Contains(b.st.Skip, "used_percent 100") {
		t.Fatalf("отказы/ожидание: records=%+v state=%+v", recs, b.st)
	}
}

// Отказ ли это по кредитам, решает worker: aguard слов отказа не читает и без marked учётку не меняет.
func TestSaidWorkerDecidesCreditRefusal(t *testing.T) {
	type answer = struct {
		json string
		code int
	}
	for _, tc := range []struct {
		name, refusal string
		answer        func(personal string) answer
		calls         string
		down          string
	}{
		{"незнакомый текст, marked", "billing hard stop", func(home string) answer {
			return answer{fmt.Sprintf(`{"account":"personal","codex_home":%q,"accounts":[],"marked":true}`, home), 0}
		}, "work,personal", ""},
		{"слова о квоте, но не marked", "quota exceeded", func(home string) answer {
			return answer{fmt.Sprintf(`{"account":"personal","codex_home":%q,"accounts":[],"marked":false}`, home), 0}
		}, "work", "quota exceeded"},
		{"код 1 без marked", "connection reset", func(string) answer {
			return answer{`{"accounts":[{"name":"personal","reason":"used_percent 100"}],"marked":false}`, 1}
		}, "work", "connection reset"},
		{"worker не ответил", "quota exceeded", func(string) answer {
			return answer{`worker unavailable`, 2}
		}, "work", "quota exceeded"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newSaidBench(t)
			b.refuse(t, "work", tc.refusal)
			args := b.worker(t,
				answer{fmt.Sprintf(`{"account":"work","codex_home":%q,"accounts":[],"marked":false}`, b.home("work")), 0},
				tc.answer(b.home("personal")))
			b.st.Pending = b.st.Pending[:1]
			recs := b.classify(t)
			wantCalls(t, b.calls(t), strings.Split(tc.calls, ",")...)
			if data, err := os.ReadFile(args); err != nil || !strings.Contains(string(data), "--out work --why") || !strings.Contains(string(data), tc.refusal) {
				t.Fatalf("worker не получил отказ: %q, err=%v", data, err)
			}
			if tc.down == "" {
				return
			}
			if len(recs) != 1 || !recs[0].Down || recs[0].Account != "work" || !strings.Contains(b.st.DownErr, tc.down) || b.st.Skip != "" {
				t.Fatalf("отказ не записан как сбой модели: records=%+v state=%+v", recs, b.st)
			}
			if len(b.st.Pending) != 1 || b.st.Pending[0].Attempts != 0 || b.st.Pause.IsZero() {
				t.Fatalf("реплика не осталась в очереди: %+v", b.st)
			}
		})
	}
}

func TestSaidWorkerNoAccountsWaitsAndKeepsQueue(t *testing.T) {
	b := newSaidBench(t)
	b.worker(t, struct {
		json string
		code int
	}{`{"accounts":[{"name":"personal","status":"отсечена","reason":"used_percent 100"}]}`, 1})
	b.st.Pending = b.st.Pending[:1]
	b.classify(t)
	if len(b.st.Pending) != 1 || b.st.Pause.IsZero() || !strings.Contains(b.st.Skip, "used_percent 100") {
		t.Fatalf("ожидание/очередь: pending=%d pause=%v skip=%q", len(b.st.Pending), b.st.Pause, b.st.Skip)
	}
	if !strings.Contains(b.logs.String(), "used_percent 100") {
		t.Fatalf("причина ожидания не в журнале демона: %s", b.logs.String())
	}
}

func TestSaidWorkerErrorsWaitAndKeepQueue(t *testing.T) {
	for _, response := range []struct {
		name, json string
		code       int
	}{
		{"exit-2", `worker unavailable`, 2}, {"bad-json", `{broken`, 0},
	} {
		t.Run(response.name, func(t *testing.T) {
			b := newSaidBench(t)
			b.worker(t, struct {
				json string
				code int
			}{response.json, response.code})
			b.st.Pending = b.st.Pending[:1]
			b.classify(t)
			if len(b.st.Pending) != 1 || b.st.Pause.IsZero() || b.st.DownSince.IsZero() {
				t.Fatalf("очередь потеряна: %+v", b.st)
			}
		})
	}
}

func TestSaidWorkerCeilingBlocksPickedAccount(t *testing.T) {
	b := newSaidBench(t)
	work := b.home("work")
	b.measure(t, "work", time.Now(), b.c.Said.Ceiling, false)
	b.worker(t, struct {
		json string
		code int
	}{fmt.Sprintf(`{"account":"work","codex_home":%q,"accounts":[],"marked":false}`, work), 0})
	b.st.Pending = b.st.Pending[:1]
	b.classify(t)
	if _, err := os.Stat(b.seen); !os.IsNotExist(err) {
		t.Fatalf("модель вызвана у потолка: %v", err)
	}
	if len(b.st.Pending) != 1 || !strings.Contains(b.st.Skip, "потолок said") {
		t.Fatalf("очередь/причина: %+v", b.st)
	}
}

func TestSaidNonCodexDoesNotCallWorker(t *testing.T) {
	b := newSaidBench(t)
	b.c.Said.Model = "opus"
	b.a.saidWorker = filepath.Join(b.dir, "missing-worker")
	b.st.Pending = b.st.Pending[:1]
	recs := b.classify(t)
	if len(recs) != 1 || recs[0].Account != "" {
		t.Fatalf("запись %+v", recs)
	}
}

func wantCalls(t *testing.T, got []string, want ...string) {
	t.Helper()
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("вызовы %v, надо %v", got, want)
	}
}

// Остановка демона посреди вызова: без паузы, метки и простоя, попытка цела.
func TestSaidStopMidCall(t *testing.T) {
	b := newSaidBench(t)
	b.worker(t, struct {
		json string
		code int
	}{fmt.Sprintf(`{"account":"work","codex_home":%q,"accounts":[],"marked":false}`, b.home("work")), 0})
	slow := "#!/bin/sh\ncat >/dev/null\necho \"$CODEX_HOME\" >>\"$FAKE_SEEN\"\nexec sleep 5\n"
	if err := os.WriteFile(filepath.Join(b.dir, "bin", "codex"), []byte(slow), 0o700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(300*time.Millisecond, cancel)
	recs, err := b.a.saidClassify(ctx, b.c, b.st)
	if err != nil {
		t.Fatal(err)
	}
	if len(recs) != 0 || len(b.st.Pending) != 2 || b.st.Pending[0].Attempts != 0 || !b.st.Pause.IsZero() ||
		!b.st.DownSince.IsZero() {
		t.Fatalf("записи %+v, состояние %+v", recs, b.st)
	}
	wantCalls(t, b.calls(t), "work")
}

// Остановка демона, пока worker выбирает учётку или разбирает отказ: это не сбой worker, предупреждений нет, реплика цела.
func TestSaidStopMidWorkerPick(t *testing.T) {
	for _, stage := range []struct{ name, sleep string }{{"выбор учётки", "sleep-1"}, {"разбор отказа", "sleep-2"}} {
		t.Run(stage.name, func(t *testing.T) {
			b := newSaidBench(t)
			b.refuse(t, "work", "stream disconnected")
			type answer = struct {
				json string
				code int
			}
			pick := answer{fmt.Sprintf(`{"account":"work","codex_home":%q,"accounts":[],"marked":false}`, b.home("work")), 0}
			args := b.worker(t, pick, pick)
			if err := os.WriteFile(filepath.Join(b.dir, "worker", stage.sleep), []byte("600"), 0o600); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			go func() { // отмена — когда worker начал именно этот вызов
				for ctx.Err() == nil {
					if data, err := os.ReadFile(args); err == nil && strings.Count(string(data), "\n") == int(stage.sleep[len(stage.sleep)-1]-'0') {
						cancel()
					}
					time.Sleep(5 * time.Millisecond)
				}
			}()
			if _, err := b.a.saidClassify(ctx, b.c, b.st); err != nil {
				t.Fatal(err)
			}
			if len(b.st.Pending) != 2 || b.st.Pending[0].Attempts != 0 || !b.st.Pause.IsZero() || !b.st.DownSince.IsZero() {
				t.Fatalf("остановка задела очередь: %+v", b.st)
			}
			if logs := b.logs.String(); strings.Contains(logs, "worker не") {
				t.Fatalf("остановка записана как сбой worker: %s", logs)
			}
		})
	}
}

// Сквозь saidRound: простой от Stall даёт письмо с причиной один раз, пауза второго не даёт, ответ модели обнуляет простой.
func TestSaidRoundStall(t *testing.T) {
	b := newSaidBench(t)
	b.roundDirs(t)
	path := filepath.Join(b.a.dir("said"), "state.json")
	// первый проход — выбор и разбор отказа; второй и третий вызовы модели — по выбору на реплику
	args := b.worker(t, struct {
		json string
		code int
	}{fmt.Sprintf(`{"account":"work","codex_home":%q,"accounts":[],"marked":false}`, b.home("work")), 0}, struct {
		json string
		code int
	}{fmt.Sprintf(`{"account":"work","codex_home":%q,"accounts":[],"marked":false}`, b.home("work")), 0}, struct {
		json string
		code int
	}{fmt.Sprintf(`{"account":"work","codex_home":%q,"accounts":[],"marked":false}`, b.home("work")), 0}, struct {
		json string
		code int
	}{fmt.Sprintf(`{"account":"work","codex_home":%q,"accounts":[],"marked":false}`, b.home("work")), 0})
	b.refuse(t, "work", "stream disconnected")
	b.st.DownSince, b.st.DownErr = time.Now().Add(-7*time.Hour), "старое"
	if err := b.st.Save(path); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	round := func() *said.State {
		t.Helper()
		if err := b.a.saidRound(ctx, b.c, false); err != nil {
			t.Fatal(err)
		}
		st, err := said.LoadState(path)
		if err != nil {
			t.Fatal(err)
		}
		return st
	}
	letters := func() int { return strings.Count(b.logs.String(), "написал бы") }
	st := round()
	if letters() != 1 || !strings.Contains(letterLine(b.logs.String()), "stream disconnected") {
		t.Fatalf("письма с причиной нет:\n%s", b.logs.String())
	}
	if st.Signal.IsZero() || st.Pause.IsZero() || len(st.Pending) != 2 || st.Pending[0].Attempts != 0 {
		t.Fatalf("состояние %+v", st)
	}
	if data, err := os.ReadFile(args); err != nil || strings.Count(string(data), "--out work --why") != 1 {
		t.Fatalf("сетевой отказ не передан worker: %q, err=%v", data, err)
	}
	if round(); letters() != 1 {
		t.Fatalf("письмо на паузе: %d", letters())
	}
	st.Pause = time.Time{}
	if err := st.Save(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(b.home("work"), "answer")); err != nil {
		t.Fatal(err)
	}
	st = round()
	if !st.DownSince.IsZero() || !st.Signal.IsZero() || st.DownErr != "" || len(st.Pending) != 0 {
		t.Fatalf("после ответа %+v", st)
	}
}

// Свежий простой письма не даёт, даже если модель молчит: счёт идёт с первого сбоя, а не обнуляется на каждом проходе.
func TestSaidRoundFreshDownNoLetter(t *testing.T) {
	b := newSaidBench(t)
	b.roundDirs(t)
	b.worker(t, struct {
		json string
		code int
	}{fmt.Sprintf(`{"account":"work","codex_home":%q,"accounts":[],"marked":false}`, b.home("work")), 0})
	b.refuse(t, "work", "stream disconnected")
	path := filepath.Join(b.a.dir("said"), "state.json")
	if err := b.st.Save(path); err != nil {
		t.Fatal(err)
	}
	if err := b.a.saidRound(context.Background(), b.c, false); err != nil {
		t.Fatal(err)
	}
	st, err := said.LoadState(path)
	if err != nil {
		t.Fatal(err)
	}
	if st.DownSince.IsZero() || strings.Contains(b.logs.String(), "написал бы") {
		t.Fatalf("простой %v, журнал:\n%s", st.DownSince, b.logs.String())
	}
}

// Проход said сам ведёт дни вызовов: прежние берёт из журнала, свой добавляет. По ним сторож двух учёток отличает день без
// вызовов от пропавшего журнала.
func TestSaidRoundKeepsCallDays(t *testing.T) {
	b := newSaidBench(t)
	b.roundDirs(t)
	pick := struct {
		json string
		code int
	}{fmt.Sprintf(`{"account":"work","codex_home":%q,"accounts":[],"marked":false}`, b.home("work")), 0}
	b.worker(t, pick, pick)
	b.refuse(t, "work", "stream disconnected") // отказ модели — тоже вызов, он есть в журнале
	yesterday := time.Now().AddDate(0, 0, -1)
	if err := said.NewStore(b.a.dir("said")).Append([]said.Record{{At: yesterday}}); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(b.a.dir("said"), "state.json")
	if err := b.st.Save(path); err != nil {
		t.Fatal(err)
	}
	if err := b.a.saidRound(context.Background(), b.c, false); err != nil {
		t.Fatal(err)
	}
	st, err := said.LoadState(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(st.CallDays) != 2 || st.CallDays[0] != yesterday.Format(time.DateOnly) {
		t.Fatalf("дни вызовов %v", st.CallDays)
	}
}

// letterLine — строка журнала с письмом о простое («написал бы»): причину искать в ней, а не во всём журнале, где та же
// ошибка есть из warn.
func letterLine(logs string) string {
	for line := range strings.Lines(logs) {
		if strings.Contains(line, "написал бы") {
			return line
		}
	}
	return ""
}

// Настоящая отправка через сокет живой сессии лида: письмо дошло с причиной, Signal сохранён, второго письма нет.
func TestSaidRoundLetterDelivered(t *testing.T) {
	b := newSaidBench(t)
	b.roundDirs(t)
	got := liveLead(t, b.a)
	b.c.Lead = "lead"
	b.c.Said.Mode = said.ModeWrite
	b.worker(t, struct {
		json string
		code int
	}{fmt.Sprintf(`{"account":"work","codex_home":%q,"accounts":[],"marked":false}`, b.home("work")), 0}, struct {
		json string
		code int
	}{fmt.Sprintf(`{"account":"work","codex_home":%q,"accounts":[],"marked":false}`, b.home("work")), 0})
	b.refuse(t, "work", "stream disconnected")
	path := filepath.Join(b.a.dir("said"), "state.json")
	b.st.DownSince = time.Now().Add(-7 * time.Hour)
	if err := b.st.Save(path); err != nil {
		t.Fatal(err)
	}
	if err := b.a.saidRound(context.Background(), b.c, false); err != nil {
		t.Fatal(err)
	}
	select {
	case letter := <-got:
		if !strings.Contains(letter, "stream disconnected") || !strings.Contains(letter, "aguard said") {
			t.Fatalf("письмо %q", letter)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("письмо не дошло:\n%s", b.logs.String())
	}
	st, err := said.LoadState(path)
	if err != nil {
		t.Fatal(err)
	}
	if st.Signal.IsZero() {
		t.Fatal("Signal не сохранён: письмо уйдёт снова")
	}
	st.Pause = time.Time{} // проход идёт дальше паузы: снова сбой и снова проверка письма
	if err := st.Save(path); err != nil {
		t.Fatal(err)
	}
	if err := b.a.saidRound(context.Background(), b.c, false); err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(b.logs.String(), "aguard said: написал"); n != 1 {
		t.Fatalf("писем %d:\n%s", n, b.logs.String())
	}
}

// Остановка демона посреди первого вызова после простоя: письма нет (вызов отменён, а причина ещё прошлая), Signal пуст —
// настоящее письмо придёт, причина цела.
func TestSaidRoundStopNoLetter(t *testing.T) {
	b := newSaidBench(t)
	b.roundDirs(t)
	b.worker(t, struct {
		json string
		code int
	}{fmt.Sprintf(`{"account":"work","codex_home":%q,"accounts":[],"marked":false}`, b.home("work")), 0})
	slow := "#!/bin/sh\ncat >/dev/null\nexec sleep 5\n"
	if err := os.WriteFile(filepath.Join(b.dir, "bin", "codex"), []byte(slow), 0o700); err != nil {
		t.Fatal(err)
	}
	b.st.Waiting(time.Now().Add(-7*time.Hour), "нет учётки")
	path := filepath.Join(b.a.dir("said"), "state.json")
	if err := b.st.Save(path); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(300*time.Millisecond, cancel)
	if err := b.a.saidRound(ctx, b.c, false); err != nil {
		t.Fatal(err)
	}
	if line := letterLine(b.logs.String()); line != "" {
		t.Fatalf("письмо при остановке: %s", line)
	}
	st, err := said.LoadState(path)
	if err != nil {
		t.Fatal(err)
	}
	if !st.Signal.IsZero() || !strings.Contains(st.Skip, "нет учётки") || len(st.Pending) != 2 {
		t.Fatalf("состояние %+v", st)
	}
}

// Остановка после первого ответа: размеченное сохранено до выхода, иначе реплика размечалась бы заново, а в write — дубль
// в указателе. Отмена — когда второй вызов уже начался, а не по времени.
func TestSaidRoundStopKeepsAnswered(t *testing.T) {
	b := newSaidBench(t)
	b.roundDirs(t)
	script := "#!/bin/sh\ncat >/dev/null\nif [ -f \"$FAKE_SEEN\" ]; then echo second >>\"$FAKE_SEEN\"; exec sleep 5; fi\n" +
		"echo first >>\"$FAKE_SEEN\"\n" +
		`printf '%s\n' '{"type":"item.completed","item":{"type":"agent_message","text":"{\"items\":[]}"}}'` + "\n" +
		`printf '%s\n' '{"type":"turn.completed","usage":{"input_tokens":10,"cached_input_tokens":0,"output_tokens":1}}'` + "\n"
	if err := os.WriteFile(filepath.Join(b.dir, "bin", "codex"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	b.worker(t, struct {
		json string
		code int
	}{fmt.Sprintf(`{"account":"work","codex_home":%q,"accounts":[],"marked":false}`, b.home("work")), 0},
		struct {
			json string
			code int
		}{fmt.Sprintf(`{"account":"work","codex_home":%q,"accounts":[],"marked":false}`, b.home("work")), 0})
	path := filepath.Join(b.a.dir("said"), "state.json")
	if err := b.st.Save(path); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		defer cancel()
		for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
			if data, err := os.ReadFile(b.seen); err == nil && strings.Contains(string(data), "second") {
				return
			}
		}
		t.Error("второй вызов не начался за 30 с")
	}()
	if err := b.a.saidRound(ctx, b.c, false); err != nil {
		t.Fatal(err)
	}
	st, err := said.LoadState(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Pending) != 1 || st.Pending[0].Event.Line != 2 || st.Pending[0].Attempts != 0 {
		t.Fatalf("очередь на диске %+v", st.Pending)
	}
}

// Журнал не записан: прохода как бы не было, состояние не сохранено — письма нет, иначе оно уходит каждый проход.
func TestSaidRoundJournalFailNoLetter(t *testing.T) {
	b := newSaidBench(t)
	b.roundDirs(t)
	b.worker(t, struct {
		json string
		code int
	}{fmt.Sprintf(`{"account":"work","codex_home":%q,"accounts":[],"marked":false}`, b.home("work")), 0})
	b.refuse(t, "work", "stream disconnected")
	b.st.DownSince = time.Now().Add(-7 * time.Hour)
	path := filepath.Join(b.a.dir("said"), "state.json")
	if err := b.st.Save(path); err != nil {
		t.Fatal(err)
	}
	for _, at := range []time.Time{time.Now(), time.Now().Add(time.Hour)} { // на переходе суток — оба дня
		day := filepath.Join(b.a.dir("said"), at.Format(time.DateOnly)+".jsonl")
		if err := os.Mkdir(day, 0o700); err != nil && !os.IsExist(err) {
			t.Fatal(err)
		}
	}
	if err := b.a.saidRound(context.Background(), b.c, false); err == nil {
		t.Fatal("сбой журнала не дошёл до прохода")
	}
	if line := letterLine(b.logs.String()); line != "" {
		t.Fatalf("письмо при сбое журнала: %s", line)
	}
}

// Состояние не сохранить: письма нет, иначе Signal теряется и письмо уходит каждый проход.
func TestSaidRoundStateFailNoLetter(t *testing.T) {
	b := newSaidBench(t)
	b.roundDirs(t)
	b.measure(t, "work", time.Now(), b.c.Said.Ceiling, false) // выбранная учётка не вызывается, падает только сохранение
	b.worker(t, struct {
		json string
		code int
	}{fmt.Sprintf(`{"account":"work","codex_home":%q,"accounts":[],"marked":false}`, b.home("work")), 0})
	b.st.DownSince = time.Now().Add(-7 * time.Hour)
	path := filepath.Join(b.a.dir("said"), "state.json")
	if err := b.st.Save(path); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path+".journal", nil, 0o400); err != nil { // Save открывает журнал на запись, Load — на чтение
		t.Fatal(err)
	}
	if err := b.a.saidRound(context.Background(), b.c, false); err == nil {
		t.Fatal("сбой сохранения не дошёл до прохода")
	}
	if line := letterLine(b.logs.String()); line != "" {
		t.Fatalf("письмо при несохранённом состоянии: %s", line)
	}
}

// Настоящее письмо — только в write: режим said решает сам, режим codex ни при чём; не ушло — Signal пуст, будет повтор.
func TestSaidStallFollowsSaidMode(t *testing.T) {
	b := newSaidBench(t)
	b.a.reg.Dir = filepath.Join(b.dir, "sessions")
	b.c.Lead = "lead"
	b.c.Codex.Mode = codexwatch.ModeAlert
	now := time.Now()
	b.st.Down(now.Add(-7*time.Hour), "сбой")
	b.a.saidStall(b.c, b.st, now)
	if !strings.Contains(b.logs.String(), "написал бы") || strings.Contains(b.logs.String(), "не отправлено") {
		t.Fatalf("режим log ушёл наружу:\n%s", b.logs.String())
	}
	b.st.Signal = time.Time{}
	b.logs.Reset()
	b.c.Said.Mode = said.ModeWrite
	b.c.Codex.Mode = codexwatch.ModeLog
	b.a.saidStall(b.c, b.st, now)
	if strings.Contains(b.logs.String(), "написал бы") || !strings.Contains(b.logs.String(), "письмо о простое не отправлено") {
		t.Fatalf("режим write не пытался отправить:\n%s", b.logs.String())
	}
	if !b.st.Signal.IsZero() {
		t.Fatal("Signal стоит, хотя письмо не ушло: повтора не будет")
	}
}

// Простой дольше Stall — письмо лиду один раз в сутки; короче — молчание; ответ модели обнуляет счёт.
func TestSaidStallSignal(t *testing.T) {
	b := newSaidBench(t)
	now := time.Now()
	count := func() int { return strings.Count(b.logs.String(), "написал бы") }
	b.st.Down(now.Add(-5*time.Hour), "out of credits")
	b.a.saidStall(b.c, b.st, now)
	if count() != 0 {
		t.Fatal("письмо раньше срока")
	}
	b.a.saidStall(b.c, b.st, now.Add(time.Hour))
	b.a.saidStall(b.c, b.st, now.Add(2*time.Hour))
	if count() != 1 {
		t.Fatalf("писем %d, журнал:\n%s", count(), b.logs.String())
	}
	b.a.saidStall(b.c, b.st, now.Add(26*time.Hour))
	if count() != 2 {
		t.Fatalf("письмо не повторилось через сутки: %d", count())
	}
	b.st.Answered()
	b.a.saidStall(b.c, b.st, now.Add(60*time.Hour))
	if count() != 2 {
		t.Fatal("письмо после ответа модели")
	}
}

// Модель не на codex: вызов без учётки, worker не вызывается.
func TestSaidNonCodexModelHasNoAccount(t *testing.T) {
	b := newSaidBench(t)
	b.c.Said.Model = "opus"
	b.a.saidModel = func(gotHome, _ string) said.Model {
		if gotHome != "" {
			t.Errorf("CODEX_HOME для non-codex модели %q", gotHome)
		}
		return func(context.Context, string) (oneshot.Result, error) {
			return oneshot.Result{Text: `{"items":[]}`, ID: "claude-opus-5-5"}, nil
		}
	}
	b.a.saidWorker = filepath.Join(b.dir, "missing-worker")
	b.st.Pending = b.st.Pending[:1]
	recs := b.classify(t)
	if len(recs) != 1 || recs[0].Account != "" || recs[0].Down {
		t.Fatalf("запись %+v", recs)
	}
}
