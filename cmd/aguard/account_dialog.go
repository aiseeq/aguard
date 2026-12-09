package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/aiseeq/aguard/internal/guide"
	"github.com/aiseeq/aguard/internal/statefile"
	"github.com/aiseeq/aguard/internal/tail"
	"github.com/aiseeq/aguard/internal/waits"
	"github.com/aiseeq/akit/session"
)

type accountDialogEntry struct {
	AccountUUID   string `json:"account_uuid,omitempty"`
	Name          string `json:"name,omitempty"`
	Stalled       bool   `json:"stalled,omitempty"`
	Sent          bool   `json:"sent,omitempty"`
	FailureLogged bool   `json:"failure_logged,omitempty"`
}

type accountDialogState struct {
	Started bool                          `json:"started"`
	Files   map[string]*tail.File         `json:"files"`
	Entries map[string]accountDialogEntry `json:"entries"`
}

const accountDialogStateDirMode = 0700

func loadAccountDialogState(path string) (*accountDialogState, error) {
	s := &accountDialogState{Files: map[string]*tail.File{}, Entries: map[string]accountDialogEntry{}}
	b, err := statefile.Load(path)
	if err != nil {
		return nil, err
	}
	if len(b) == 0 {
		return s, nil
	}
	if err := json.Unmarshal(b, s); err != nil {
		return nil, fmt.Errorf("состояние окна учётки: %w", err)
	}
	if s.Files == nil {
		s.Files = map[string]*tail.File{}
	}
	if s.Entries == nil {
		s.Entries = map[string]accountDialogEntry{}
	}
	return s, nil
}

func (s *accountDialogState) save(path string) error {
	b, err := json.Marshal(s)
	if err != nil {
		return fmt.Errorf("сериализация состояния окна учётки: %w", err)
	}
	return statefile.Save(path, b)
}

func accountLookupFile(path, uuid string) (string, error) {
	if uuid == "" {
		return "неизвестна", nil
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("чтение аккаунтов из %s: %w", path, err)
	}
	var cfg struct {
		Known map[string]struct {
			Email string `json:"emailAddress"`
		} `json:"knownAccounts"`
	}
	if err := json.Unmarshal(b, &cfg); err != nil {
		return "", fmt.Errorf("разбор аккаунтов из %s: %w", path, err)
	}
	if cfg.Known[uuid].Email != "" {
		return cfg.Known[uuid].Email, nil
	}
	if len(uuid) > 8 {
		return uuid[:8], nil
	}
	return uuid, nil
}

func accountOwner(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("чтение владельца сессии из %s: %w", path, err)
	}
	defer f.Close()
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64<<10), 64<<20)
	owner := ""
	for scanner.Scan() {
		line := scanner.Bytes()
		if !strings.Contains(string(line), `"session-owner"`) {
			continue
		}
		var rec struct {
			Type        string `json:"type"`
			AccountUUID string `json:"accountUuid"`
		}
		if json.Unmarshal(line, &rec) == nil && rec.Type == "session-owner" {
			owner = rec.AccountUUID
		}
	}
	if err := scanner.Err(); err != nil {
		return "", fmt.Errorf("чтение владельца сессии из %s: %w", path, err)
	}
	return owner, nil
}

func (a *app) accountDialogRound(lead string) error {
	dir := a.dir("account-dialog")
	if err := os.MkdirAll(dir, accountDialogStateDirMode); err != nil {
		return fmt.Errorf("создание состояния окна учётки %s: %w", dir, err)
	}
	statePath := filepath.Join(dir, "state.json")
	s, err := loadAccountDialogState(statePath)
	if err != nil {
		return err
	}
	projects := a.accountDialogProjects
	if projects == "" {
		projects = session.ProjectsDir(a.home)
	}
	configPath := a.accountDialogConfig
	if configPath == "" {
		configPath = filepath.Join(a.home, ".claude.json")
	}
	t := waits.NewAccountTail(projects)
	st := &waits.State{Started: s.Started, Files: s.Files}
	events, err := t.Pass(st, accountDialogNow())
	s.Started, s.Files = st.Started, st.Files
	for i := range events {
		if err := applyAccountDialogEvent(s.Entries, projects, &events[i]); err != nil {
			a.log.Warn("aguard account-dialog: событие транскрипта не обработано", "session", events[i].Session, "err", err)
		}
	}
	if err != nil {
		// Pass returns events from readable files alongside errors for unreadable ones.
		a.log.Warn("aguard account-dialog: часть транскриптов не прочиталась", "err", err)
	}
	for key := range s.Entries {
		if s.Files[key+".jsonl"] == nil {
			delete(s.Entries, key)
		}
	}
	if err := s.save(statePath); err != nil {
		return err
	}
	changed, err := a.sendAccountDialogAlerts(s.Entries, configPath, lead)
	if err != nil {
		a.log.Error("aguard account-dialog: отправка письма", "err", err)
	}
	if changed {
		return s.save(statePath)
	}
	return nil
}

func applyAccountDialogEvent(entries map[string]accountDialogEntry, projects string, ev *waits.Event) error {
	key := filepath.Join(ev.Project, ev.Session)
	entry := entries[key]
	if ev.Name != "" {
		entry.Name = ev.Name
	}
	switch ev.Kind {
	case waits.KindSessionOwner:
		if entry.Stalled {
			entry.AccountUUID = ev.AccountUUID
			entries[key] = entry
		}
	case waits.KindAccountDialog:
		if entry.AccountUUID == "" {
			owner, err := accountOwner(filepath.Join(projects, ev.Project, ev.Session+".jsonl"))
			if err != nil {
				return err
			}
			entry.AccountUUID = owner
		}
		if !entry.Stalled {
			entry.Stalled, entry.Sent, entry.FailureLogged = true, false, false
		}
		entries[key] = entry
	case waits.KindAssistantReply:
		delete(entries, key)
	}
	return nil
}

func (a *app) sendAccountDialogAlerts(entries map[string]accountDialogEntry, configPath, lead string) (bool, error) {
	changed := false
	var errs []error
	keys := slices.Sorted(maps.Keys(entries))
	for _, key := range keys {
		entry := entries[key]
		if !entry.Stalled || entry.Sent {
			continue
		}
		alive, err := a.accountDialogAliveNow()
		if err != nil {
			errs = append(errs, fmt.Errorf("живые сессии для %s: %w", key, err))
			continue
		}
		name := entry.Name
		if name == "" {
			name = filepath.Base(key)
		}
		startedAs, err := accountLookupFile(configPath, entry.AccountUUID)
		if err != nil {
			errs = append(errs, fmt.Errorf("аккаунт сессии %s: %w", key, err))
			continue
		}
		current, err := currentAccountLookupFile(configPath)
		if err != nil {
			errs = append(errs, fmt.Errorf("текущий аккаунт для сессии %s: %w", key, err))
			continue
		}
		msg := fmt.Sprintf("сессия %s стоит в окне учётки: начата под %s, вход сейчас %s; пункт выбирает пользователь",
			name, startedAs, current)
		if err := a.accountDialogSendNow(alive, lead, false, guide.Kind("account-dialog.stalled"), msg); err != nil {
			if !entry.FailureLogged {
				errs = append(errs, fmt.Errorf("сессия %s: %w", key, err))
				entry.FailureLogged = true
				entries[key] = entry
				changed = true
			}
			continue
		}
		entry.Sent, entry.FailureLogged = true, false
		entries[key] = entry
		changed = true
	}
	return changed, errors.Join(errs...)
}

func (a *app) accountDialogAliveNow() (map[string]session.Info, error) {
	if a.accountDialogAlive != nil {
		return a.accountDialogAlive()
	}
	return a.reg.Alive()
}

func (a *app) accountDialogSendNow(alive map[string]session.Info, lead string, auth bool, kind guide.Kind, msg string) error {
	if a.accountDialogSend != nil {
		return a.accountDialogSend(alive, lead, auth, kind, msg)
	}
	return a.sendAlive(alive, lead, auth, kind, msg)
}

var accountDialogNow = func() time.Time { return time.Now() }

func currentAccountLookupFile(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("чтение текущего аккаунта из %s: %w", path, err)
	}
	var cfg struct {
		OAuth struct {
			UUID string `json:"accountUuid"`
		} `json:"oauthAccount"`
	}
	if err := json.Unmarshal(b, &cfg); err != nil {
		return "", fmt.Errorf("разбор текущего аккаунта из %s: %w", path, err)
	}
	return accountLookupFile(path, cfg.OAuth.UUID)
}
