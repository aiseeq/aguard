// Package waits — отказы и ожидания агентов по их транскриптам (~/.claude/projects): хуки, снятые по таймауту,
// ошибки API (лимит, 5xx), сжатия контекста. По ним видно, где агент простаивает или машина его душит
// (docs/design.md, «Ресурсы, нехватку которых пользователь не заметит»).
package waits

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"time"
)

// Виды событий.
const (
	KindHookTimeout    = "hook_timeout" // Claude Code снял хук по таймауту: признак, что машина душит процессы
	KindAPIError       = "api_error"    // ответ API — ошибка: лимит учётки, 5xx, перегрузка
	KindCompact        = "compact"      // сжатие контекста: детали беседы теряются
	KindAccountDialog  = "account_dialog"
	KindAssistantReply = "assistant_reply"
	KindSessionOwner   = "session_owner"
)

// Event — одно событие из транскрипта.
type Event struct {
	At      time.Time `json:"at"`
	Kind    string    `json:"kind"`
	Session string    `json:"session"`         // id сессии: имя файла транскрипта
	Agent   string    `json:"agent,omitempty"` // суб-агент: id из subagents/agent-<id>.jsonl
	Project string    `json:"project"`         // папка проекта в ~/.claude/projects
	Name    string    `json:"name,omitempty"`  // имя сессии по последней записи agent-name до события
	// Detail — что именно: событие хука (Stop, PostToolBatch), вид ошибки API и код (rate_limit 429), повод сжатия.
	Detail      string `json:"detail"`
	Ms          int64  `json:"ms,omitempty"`       // длительность хука или сжатия
	LimitMs     int64  `json:"limit_ms,omitempty"` // таймаут хука
	Tokens      int64  `json:"tokens,omitempty"`   // токенов контекста до сжатия
	AccountUUID string `json:"account_uuid,omitempty"`
}

// markers — подстроки нужных записей: строку без них не разбираем (транскрипты — гигабайты в неделю).
var markers = [][]byte{
	[]byte(`"hook_cancelled"`), []byte(`"isApiErrorMessage":true`), []byte(`"compact_boundary"`), []byte(`"agent-name"`),
}

var accountMarkers = [][]byte{[]byte(`This session belongs to another account`), []byte(`"session-owner"`), []byte(`"type":"assistant"`)}

// AccountDialogError recognizes the account-selection API refusal in a transcript line.
// It deliberately requires an assistant API error and the dialog's exact identifying phrase.
func AccountDialogError(b []byte) bool {
	var header struct {
		Type       string `json:"type"`
		IsAPIError bool   `json:"isApiErrorMessage"`
		APIError   string `json:"apiError"`
	}
	if json.Unmarshal(b, &header) != nil || header.Type != "assistant" || !header.IsAPIError {
		return false
	}
	if header.APIError == "stored_login_refused" {
		return true
	}
	return accountDialogErrorText(b)
}

func accountDialogError(b []byte, isAPIError bool) bool {
	if !isAPIError {
		return false
	}
	var header struct {
		APIError string `json:"apiError"`
	}
	if json.Unmarshal(b, &header) != nil {
		return false
	}
	if header.APIError == "stored_login_refused" {
		return true
	}
	return accountDialogErrorText(b)
}

func accountDialogErrorText(b []byte) bool {
	var v any
	if json.Unmarshal(b, &v) != nil {
		return false
	}
	raw, ok := v.(map[string]any)
	if !ok {
		return false
	}
	return hasAccountDialogText(raw)
}

func hasAccountDialogText(v any) bool {
	switch x := v.(type) {
	case string:
		return bytes.Contains([]byte(x), []byte("This session belongs to another account"))
	case []any:
		if slices.ContainsFunc(x, hasAccountDialogText) {
			return true
		}
	case map[string]any:
		for _, item := range x {
			if hasAccountDialogText(item) {
				return true
			}
		}
	}
	return false
}

func interesting(line []byte) bool {
	for _, m := range markers {
		if bytes.Contains(line, m) {
			return true
		}
	}
	return false
}

func interestingAccount(line []byte) bool {
	if interesting(line) {
		return true
	}
	for _, m := range accountMarkers {
		if bytes.Contains(line, m) {
			return true
		}
	}
	return false
}

// line — нужные поля строки транскрипта.
type line struct {
	Type        string    `json:"type"`
	Subtype     string    `json:"subtype"`
	Timestamp   time.Time `json:"timestamp"`
	AgentName   string    `json:"agentName"`
	AccountUUID string    `json:"accountUuid"`
	// ответ API с ошибкой
	IsAPIError bool   `json:"isApiErrorMessage"`
	Error      string `json:"error"`
	Status     int    `json:"apiErrorStatus"`
	Attachment struct {
		Type      string `json:"type"`
		HookEvent string `json:"hookEvent"`
		TimedOut  bool   `json:"timedOut"`
		Duration  int64  `json:"durationMs"`
		Timeout   int64  `json:"timeoutMs"`
	} `json:"attachment"`
	Compact struct {
		Trigger   string `json:"trigger"`
		PreTokens int64  `json:"preTokens"`
		Duration  int64  `json:"durationMs"`
	} `json:"compactMetadata"`
}

// parse разбирает строку: событие (ok) и/или новое имя сессии. Строка без маркеров — пусто без ошибки.
func parse(b []byte) (ev Event, ok bool, name string, err error) {
	return parseEvent(b, false)
}

func parseAccount(b []byte) (ev Event, ok bool, name string, err error) {
	return parseEvent(b, true)
}

func parseEvent(b []byte, accountEvents bool) (ev Event, ok bool, name string, err error) {
	if accountEvents && !interestingAccount(b) || !accountEvents && !interesting(b) {
		return Event{}, false, "", nil
	}
	var r line
	if err := json.Unmarshal(b, &r); err != nil {
		return Event{}, false, "", fmt.Errorf("строка транскрипта: %w", err)
	}
	if accountEvents {
		if event, ok := parseAccountEvent(b, r); ok {
			return event, true, "", nil
		}
	}
	ev = Event{At: r.Timestamp}
	switch {
	case accountDialogError(b, r.Type == "assistant" && r.IsAPIError):
		ev.Kind, ev.Detail = KindAPIError, r.Error
		return ev, true, "", nil
	case r.Type == "agent-name":
		return Event{}, false, r.AgentName, nil
	case r.Type == "attachment" && r.Attachment.Type == "hook_cancelled" && r.Attachment.TimedOut:
		ev.Kind, ev.Detail = KindHookTimeout, r.Attachment.HookEvent
		ev.Ms, ev.LimitMs = r.Attachment.Duration, r.Attachment.Timeout
	case r.IsAPIError:
		ev.Kind, ev.Detail = KindAPIError, r.Error
		if r.Status != 0 {
			ev.Detail += " " + strconv.Itoa(r.Status)
		}
	case r.Type == "system" && r.Subtype == "compact_boundary":
		ev.Kind, ev.Detail = KindCompact, r.Compact.Trigger
		ev.Ms, ev.Tokens = r.Compact.Duration, r.Compact.PreTokens
	default:
		return Event{}, false, "", nil // маркер попался внутри текста, а не в поле
	}
	return ev, true, "", nil
}

func parseAccountEvent(b []byte, r line) (Event, bool) {
	switch {
	case r.Type == "session-owner":
		return Event{At: r.Timestamp, Kind: KindSessionOwner, AccountUUID: r.AccountUUID}, true
	case accountDialogError(b, r.Type == "assistant" && r.IsAPIError):
		return Event{At: r.Timestamp, Kind: KindAccountDialog}, true
	case r.Type == "assistant" && !r.IsAPIError:
		return Event{At: r.Timestamp, Kind: KindAssistantReply}, true
	default:
		return Event{}, false
	}
}
