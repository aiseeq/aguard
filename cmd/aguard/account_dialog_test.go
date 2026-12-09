package main

import (
	"bytes"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aiseeq/aguard/internal/guide"
	"github.com/aiseeq/akit/session"
)

func accountDialogFixture(t *testing.T) (*app, string, *[]string) {
	t.Helper()
	dir := t.TempDir()
	projects := filepath.Join(dir, "projects")
	transcript := filepath.Join(projects, "p", "s1.jsonl")
	if err := os.MkdirAll(filepath.Dir(transcript), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(transcript, nil, 0600); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(dir, "claude.json")
	config := `{"oauthAccount":{"accountUuid":"acct-b-5678"},"knownAccounts":{"acct-a-1234":{"emailAddress":"a@example.com"},"acct-b-5678":{"emailAddress":"b@example.com"}}}`
	if err := os.WriteFile(configPath, []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	var messages []string
	a := &app{
		home: dir, stateDir: filepath.Join(dir, "state"), accountDialogProjects: projects,
		accountDialogConfig: configPath,
		accountDialogAlive:  func() (map[string]session.Info, error) { return map[string]session.Info{}, nil },
		accountDialogSend: func(_ map[string]session.Info, to string, auth bool, kind guide.Kind, msg string) error {
			if to != "lead@example.com" || auth || kind != "account-dialog.stalled" {
				t.Errorf("параметры письма: to=%q auth=%v kind=%q", to, auth, kind)
			}
			messages = append(messages, msg)
			return nil
		},
	}
	return a, transcript, &messages
}

func appendAccountDialog(t *testing.T, path string, lines ...string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range lines {
		if _, err := fmt.Fprintln(f, line); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

const accountOwnerRecord = `{"type":"session-owner","accountUuid":"acct-a-1234"}`
const accountNameRecord = `{"type":"agent-name","agentName":"session-a"}`
const accountDialogRecord = `{"type":"assistant","isApiErrorMessage":true,"error":"invalid_request","message":"This session belongs to another account, so nothing was sent. Send a message to choose which account to use."}`
const assistantReplyRecord = `{"type":"assistant","message":"reply"}`

func TestAccountDialogMailOncePerEpisode(t *testing.T) {
	a, transcript, messages := accountDialogFixture(t)
	// Первый проход засевает существующий транскрипт с конца.
	if err := a.accountDialogRound("lead@example.com"); err != nil {
		t.Fatal(err)
	}
	appendAccountDialog(t, transcript, accountNameRecord, accountOwnerRecord, accountDialogRecord)
	if err := a.accountDialogRound("lead@example.com"); err != nil {
		t.Fatal(err)
	}
	if len(*messages) != 1 {
		t.Fatalf("первый застой: писем %d, want 1", len(*messages))
	}
	appendAccountDialog(t, transcript, accountDialogRecord)
	if err := a.accountDialogRound("lead@example.com"); err != nil {
		t.Fatal(err)
	}
	if len(*messages) != 1 {
		t.Fatalf("повторная запись окна отправила второе письмо: %v", *messages)
	}
	msg := (*messages)[0]
	for _, part := range []string{"сессия session-a стоит в окне учётки", "начата под a@example.com", "вход сейчас b@example.com", "пункт выбирает пользователь"} {
		if !strings.Contains(msg, part) {
			t.Errorf("письмо не содержит %q: %s", part, msg)
		}
	}
	if err := a.accountDialogRound("lead@example.com"); err != nil {
		t.Fatal(err)
	}
	if len(*messages) != 1 {
		t.Fatalf("повторный проход отправил второе письмо: %v", *messages)
	}
	appendAccountDialog(t, transcript, assistantReplyRecord, accountDialogRecord)
	if err := a.accountDialogRound("lead@example.com"); err != nil {
		t.Fatal(err)
	}
	if len(*messages) != 2 {
		t.Fatalf("новый застой после ответа: писем %d, want 2", len(*messages))
	}
}

func TestAccountDialogLogsSendFailureOncePerEpisode(t *testing.T) {
	a, transcript, _ := accountDialogFixture(t)
	if err := a.accountDialogRound("lead@example.com"); err != nil {
		t.Fatal(err)
	}
	appendAccountDialog(t, transcript, accountNameRecord, accountOwnerRecord, accountDialogRecord)
	var logs bytes.Buffer
	a.log = slog.New(slog.NewTextHandler(&logs, nil))
	a.accountDialogSend = func(_ map[string]session.Info, _ string, _ bool, _ guide.Kind, _ string) error {
		return fmt.Errorf("lead is not alive")
	}
	for range 3 {
		if err := a.accountDialogRound("lead@example.com"); err != nil {
			t.Fatal(err)
		}
	}
	if got := strings.Count(logs.String(), "lead is not alive"); got != 1 {
		t.Fatalf("ошибка отправки залогирована %d раз за эпизод, want 1: %s", got, logs.String())
	}
}

func TestAccountDialogRegisteredLetterUsesRealGuideValidation(t *testing.T) {
	a, _, _ := accountDialogFixture(t)
	a.accountDialogSend = nil
	// sendAlive reaches deliverSocket's real guide.Lookup before attempting the local test socket.
	err := a.sendAlive(map[string]session.Info{"lead@example.com": {SocketPath: filepath.Join(t.TempDir(), "missing.sock")}},
		"lead@example.com", false, guide.Kind("account-dialog.stalled"), "test")
	if err == nil || strings.Contains(err.Error(), "неизвестный вид письма") {
		t.Fatalf("guide не разрешил зарегистрированный вид письма: %v", err)
	}
}

func TestAccountDialogPassErrorStillSavesState(t *testing.T) {
	a, transcript, _ := accountDialogFixture(t)
	if err := a.accountDialogRound("lead@example.com"); err != nil {
		t.Fatal(err)
	}
	appendAccountDialog(t, transcript, `{"type":"assistant","isApiErrorMessage":true, broken`)
	var logs bytes.Buffer
	a.log = slog.New(slog.NewTextHandler(&logs, nil))
	if err := a.accountDialogRound("lead@example.com"); err != nil {
		t.Fatalf("ошибка Pass оборвала проход: %v", err)
	}
	state, err := loadAccountDialogState(filepath.Join(a.dir("account-dialog"), "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	if got := state.Files[filepath.Join("p", "s1.jsonl")]; got == nil || got.Offset == 0 {
		t.Fatalf("смещение после ошибки Pass не сохранено: %+v", state.Files)
	}
	if !strings.Contains(logs.String(), "часть транскриптов не прочиталась") {
		t.Fatalf("ошибка Pass не записана в журнал: %s", logs.String())
	}
}

func TestAccountDialogRemovesEntryWhenTranscriptDisappears(t *testing.T) {
	a, transcript, _ := accountDialogFixture(t)
	if err := a.accountDialogRound("lead@example.com"); err != nil {
		t.Fatal(err)
	}
	appendAccountDialog(t, transcript, accountOwnerRecord, accountDialogRecord)
	if err := a.accountDialogRound("lead@example.com"); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(transcript); err != nil {
		t.Fatal(err)
	}
	if err := a.accountDialogRound("lead@example.com"); err != nil {
		t.Fatal(err)
	}
	state, err := loadAccountDialogState(filepath.Join(a.dir("account-dialog"), "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	if len(state.Entries) != 0 || len(state.Files) != 0 {
		t.Fatalf("удалённая сессия осталась в состоянии: Entries=%+v Files=%+v", state.Entries, state.Files)
	}
}

func TestAccountDialogAPIErrorMarkerAndTextFallback(t *testing.T) {
	tests := []struct {
		name, record string
		wantMail     bool
	}{
		{"api marker", `{"type":"assistant","isApiErrorMessage":true,"apiError":"stored_login_refused","error":"invalid_request"}`, true},
		{"second text", `{"type":"assistant","isApiErrorMessage":true,"error":"invalid_request","message":"This session belongs to another account. Send a message to see your options."}`, true},
		{"text without api marker", `{"type":"assistant","message":"This session belongs to another account. Send a message to see your options."}`, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a, transcript, messages := accountDialogFixture(t)
			if err := a.accountDialogRound("lead@example.com"); err != nil {
				t.Fatal(err)
			}
			appendAccountDialog(t, transcript, accountOwnerRecord, tt.record)
			if err := a.accountDialogRound("lead@example.com"); err != nil {
				t.Fatal(err)
			}
			got := len(*messages) == 1
			if got != tt.wantMail {
				t.Fatalf("mail=%v, want %v: %v", got, tt.wantMail, *messages)
			}
		})
	}
}

func TestAccountDialogSeedDoesNotMailResolvedEpisode(t *testing.T) {
	a, transcript, messages := accountDialogFixture(t)
	appendAccountDialog(t, transcript, accountNameRecord, accountOwnerRecord, accountDialogRecord, assistantReplyRecord)
	if err := a.accountDialogRound("lead@example.com"); err != nil {
		t.Fatal(err)
	}
	if len(*messages) != 0 {
		t.Fatalf("посев застойного, уже завершившегося эпизода отправил письмо: %v", *messages)
	}
}

func TestAccountDialogIgnoresOtherAPIError(t *testing.T) {
	a, transcript, messages := accountDialogFixture(t)
	if err := a.accountDialogRound("lead@example.com"); err != nil {
		t.Fatal(err)
	}
	appendAccountDialog(t, transcript, `{"type":"assistant","isApiErrorMessage":true,"error":"server_error","message":"5xx temporary failure"}`)
	if err := a.accountDialogRound("lead@example.com"); err != nil {
		t.Fatal(err)
	}
	if len(*messages) != 0 {
		t.Fatalf("обычная ошибка API отправила письмо: %v", *messages)
	}
}

func TestAccountDialogPersistsCursorAndRetriesFailedMail(t *testing.T) {
	a, transcript, _ := accountDialogFixture(t)
	if err := a.accountDialogRound("lead@example.com"); err != nil {
		t.Fatal(err)
	}
	appendAccountDialog(t, transcript, accountNameRecord, accountOwnerRecord, accountDialogRecord)
	var logs bytes.Buffer
	a.log = slog.New(slog.NewTextHandler(&logs, nil))
	attempts := 0
	var messages []string
	a.accountDialogSend = func(_ map[string]session.Info, _ string, _ bool, _ guide.Kind, msg string) error {
		attempts++
		if attempts == 1 {
			return fmt.Errorf("lead is not alive")
		}
		messages = append(messages, msg)
		return nil
	}
	if err := a.accountDialogRound("lead@example.com"); err != nil {
		t.Fatalf("ошибка доставки оборвала проход: %v", err)
	}
	statePath := filepath.Join(a.dir("account-dialog"), "state.json")
	state, err := loadAccountDialogState(statePath)
	if err != nil {
		t.Fatal(err)
	}
	entry := state.Entries[filepath.Join("p", "s1")]
	if !entry.Stalled || entry.Sent {
		t.Fatalf("после ошибки отправки состояние эпизода = %+v, want stalled и unsent", entry)
	}
	if state.Files[filepath.Join("p", "s1.jsonl")].Offset == 0 {
		t.Fatalf("смещение хвоста не сохранено: %+v", state.Files)
	}
	if len(messages) != 0 || !strings.Contains(logs.String(), "lead is not alive") {
		t.Fatalf("сообщения=%v, лог=%q", messages, logs.String())
	}
	if err := a.accountDialogRound("lead@example.com"); err != nil {
		t.Fatal(err)
	}
	if len(messages) != 1 {
		t.Fatalf("повторная попытка: писем %d, want 1", len(messages))
	}
	if err := a.accountDialogRound("lead@example.com"); err != nil {
		t.Fatal(err)
	}
	if len(messages) != 1 {
		t.Fatalf("третий проход отправил повторное письмо: %d", len(messages))
	}
}

func TestAccountDialogEntriesOnlyContainActiveStalls(t *testing.T) {
	a, transcript, _ := accountDialogFixture(t)
	if err := a.accountDialogRound("lead@example.com"); err != nil {
		t.Fatal(err)
	}
	for i := range 1000 {
		path := filepath.Join(a.accountDialogProjects, "p", fmt.Sprintf("owner-%04d.jsonl", i))
		if err := os.WriteFile(path, []byte(accountOwnerRecord+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := a.accountDialogRound("lead@example.com"); err != nil {
		t.Fatal(err)
	}
	statePath := filepath.Join(a.dir("account-dialog"), "state.json")
	state, err := loadAccountDialogState(statePath)
	if err != nil {
		t.Fatal(err)
	}
	if len(state.Entries) != 0 {
		t.Fatalf("session-owner создали записи без застоя: %d", len(state.Entries))
	}
	appendAccountDialog(t, transcript, accountOwnerRecord, accountDialogRecord)
	if err := a.accountDialogRound("lead@example.com"); err != nil {
		t.Fatal(err)
	}
	state, err = loadAccountDialogState(statePath)
	if err != nil {
		t.Fatal(err)
	}
	key := filepath.Join("p", "s1")
	if entry := state.Entries[key]; !entry.Stalled {
		t.Fatalf("застой не записан: %+v", entry)
	}
	appendAccountDialog(t, transcript, assistantReplyRecord)
	if err := a.accountDialogRound("lead@example.com"); err != nil {
		t.Fatal(err)
	}
	state, err = loadAccountDialogState(statePath)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := state.Entries[key]; ok {
		t.Fatalf("ответ модели не удалил запись: %+v", state.Entries[key])
	}
}
