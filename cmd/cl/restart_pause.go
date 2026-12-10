package main

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

const restartPauseThreshold = time.Hour
const pauseInputQuiet = 2 * time.Minute

func pauseInputSafe(quiet time.Duration) bool { return quiet >= pauseInputQuiet }

type pauseRequestPlan struct{ notify, drain, dryLog bool }

func planPauseRequest(mode, restartMode string, due, drain bool) pauseRequestPlan {
	if mode == modeOff || restartMode == modeLog && mode == modeAct {
		return pauseRequestPlan{}
	}
	if mode == modeAct && (due || drain) {
		return pauseRequestPlan{notify: due, drain: drain}
	}
	if mode == modeLog && (due || drain) {
		return pauseRequestPlan{drain: true, dryLog: true}
	}
	return pauseRequestPlan{}
}

func pauseDir(home string) string {
	return filepath.Join(home, ".local", "state", "cl", "restart-pause")
}
func pauseHash(s string) string { h := sha256.Sum256([]byte(s)); return hex.EncodeToString(h[:]) }
func firstPausePath(home, name, running, installed string) string {
	return filepath.Join(pauseDir(home), "first-"+pauseHash(name+"\x00"+running+"\x00"+installed))
}
func sentPausePath(home, sid, installed string) string {
	return filepath.Join(pauseDir(home), "sent-"+pauseHash(sid+"\x00"+installed))
}

// pauseDue records first observation with O_EXCL and scopes the sent stamp to the Claude conversation and version.
func pauseDue(home, name, sid, running, installed string, now time.Time) (due, drain bool, sentAt time.Time, err error) {
	if running == "" || installed == "" || running == installed {
		return false, false, time.Time{}, nil
	}
	path := firstPausePath(home, name, running, installed)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return false, false, time.Time{}, fmt.Errorf("каталог отметок письма-паузы: %w", err)
	}
	first, err := readOrCreateStamp(path, now)
	if err != nil {
		return false, false, time.Time{}, err
	}
	if sid != "" {
		if b, readErr := os.ReadFile(sentPausePath(home, sid, installed)); readErr == nil {
			var parseErr error
			sentAt, parseErr = time.Parse(time.RFC3339Nano, string(b))
			if parseErr != nil {
				return false, false, time.Time{}, fmt.Errorf("время отметки письма-паузы: %w", parseErr)
			}
			drain = true
		} else if !errors.Is(readErr, os.ErrNotExist) {
			return false, false, time.Time{}, fmt.Errorf("чтение отметки письма-паузы: %w", readErr)
		}
	}
	due = now.Sub(first) >= restartPauseThreshold && !drain
	return due, drain, sentAt, nil
}

// claimPauseSent is the single cl writer: O_EXCL claims once before delivery, so timeout retries cannot duplicate mail.
func claimPauseSent(home, sid, installed string, at time.Time) (claimed bool, err error) {
	if sid == "" {
		return false, errors.New("пустой sid письма-паузы")
	}
	path := sentPausePath(home, sid, installed)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return false, fmt.Errorf("каталог отметок письма-паузы: %w", err)
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, os.ErrExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("создание отметки письма-паузы: %w", err)
	}
	defer f.Close()
	if _, err := fmt.Fprint(f, at.UTC().Format(time.RFC3339Nano)); err != nil {
		return false, fmt.Errorf("запись отметки письма-паузы: %w", err)
	}
	if err := f.Sync(); err != nil {
		return false, fmt.Errorf("синхронизация отметки письма-паузы: %w", err)
	}
	return true, nil
}

func readOrCreateStamp(path string, now time.Time) (time.Time, error) {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err == nil {
		stamp := now.UTC().Format(time.RFC3339Nano)
		_, writeErr := fmt.Fprint(f, stamp)
		closeErr := f.Close()
		if writeErr != nil {
			return time.Time{}, fmt.Errorf("запись времени первого наблюдения: %w", writeErr)
		}
		if closeErr != nil {
			return time.Time{}, fmt.Errorf("закрытие времени первого наблюдения: %w", closeErr)
		}
		return now, nil
	}
	if !errors.Is(err, os.ErrExist) {
		return time.Time{}, fmt.Errorf("создание времени первого наблюдения: %w", err)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return time.Time{}, fmt.Errorf("чтение времени первого наблюдения: %w", err)
	}
	t, err := time.Parse(time.RFC3339Nano, string(b))
	if err != nil {
		return time.Time{}, fmt.Errorf("разбор времени первого наблюдения: %w", err)
	}
	return t, nil
}
