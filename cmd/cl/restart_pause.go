package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"
)

const restartPauseThreshold = time.Hour

type pauseStamp struct {
	First time.Time `json:"first"`
	Sent  time.Time `json:"sent"`
}

type pauseState map[string]pauseStamp

type pauseRequestPlan struct {
	notify, drain, dryLog, suppressRestart bool
}

func planPauseRequest(mode string, due, drain bool) pauseRequestPlan {
	if mode == modeAct && (due || drain) {
		return pauseRequestPlan{notify: due, drain: drain}
	}
	if mode == modeLog && (due || drain) {
		return pauseRequestPlan{drain: true, dryLog: due, suppressRestart: true}
	}
	return pauseRequestPlan{}
}

func pauseKey(name, installed string) string { return name + "\x00" + installed }

// pauseDue keeps both the first stale observation and the last successful notice across cl and daemon restarts.
func pauseDue(home, name, running, installed string, now time.Time) (due, drain bool, err error) {
	if running == "" || installed == "" || running == installed {
		return false, false, nil
	}
	path := filepath.Join(home, ".local", "state", "cl", "restart-pause.json")
	state := pauseState{}
	data, readErr := os.ReadFile(path)
	if readErr == nil {
		if err := json.Unmarshal(data, &state); err != nil {
			return false, false, err
		}
	} else if !errors.Is(readErr, os.ErrNotExist) {
		return false, false, readErr
	}
	if state == nil {
		state = pauseState{}
	}
	key := pauseKey(name, installed)
	stamp := state[key]
	if stamp.First.IsZero() {
		stamp.First = now
		state[key] = stamp
		if err := savePauseState(path, state); err != nil {
			return false, false, err
		}
		return false, false, nil
	}
	drain = !stamp.Sent.IsZero()
	due = now.Sub(stamp.First) >= restartPauseThreshold && (stamp.Sent.IsZero() || now.Sub(stamp.Sent) >= restartPauseThreshold)
	return due, drain, nil
}

func markPauseSent(home, name, installed string, now time.Time) error {
	path := filepath.Join(home, ".local", "state", "cl", "restart-pause.json")
	state := pauseState{}
	if data, err := os.ReadFile(path); err == nil {
		if err := json.Unmarshal(data, &state); err != nil {
			return err
		} else if state == nil {
			state = pauseState{}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	key := pauseKey(name, installed)
	stamp := state[key]
	if stamp.First.IsZero() {
		stamp.First = now
	}
	stamp.Sent = now
	state[key] = stamp
	return savePauseState(path, state)
}

func savePauseState(path string, state pauseState) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	b, err := json.Marshal(state)
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
