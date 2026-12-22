package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/aiseeq/aguard/internal/record"
)

// forkguardHeldEvery — как часто смотреть, кончилась ли тишина.
const forkguardHeldEvery = 5 * time.Second

// forkguardHeldLetter — письмо forkguard, отложенное тишиной.
type forkguardHeldLetter struct {
	To      string `json:"to"`
	Message string `json:"message"`
}

// forkguardHeldLetters — отложенные письма; файл — их копия на случай перезапуска демона.
type forkguardHeldLetters struct {
	mu      sync.Mutex
	letters []forkguardHeldLetter
}

func (a *app) forkguardHeldPath() string {
	return filepath.Join(a.dir("forkguard"), "held-letters.json")
}

// forkguardHeldQueue — отложенные письма при очереди писем.
func (a *app) forkguardHeldQueue() *forkguardHeldLetters {
	if a.forkguardLetters == nil {
		a.forkguardLetters = &forkguardLetterQueue{}
	}
	return &a.forkguardLetters.held
}

func (a *app) forkguardHold(to, msg string) {
	held := a.forkguardHeldQueue()
	held.mu.Lock()
	defer held.mu.Unlock()
	if len(held.letters) >= forkguardLetterQueueLimit {
		a.log.Warn("forkguard letters dropped in quiet mode", "to", to, "limit", forkguardLetterQueueLimit)
		return
	}
	held.letters = append(held.letters, forkguardHeldLetter{To: to, Message: msg})
	a.forkguardSaveHeld(held.letters)
}

func (a *app) forkguardSaveHeld(letters []forkguardHeldLetter) {
	path := a.forkguardHeldPath()
	b, err := json.Marshal(letters)
	if err == nil {
		err = os.MkdirAll(filepath.Dir(path), forkguardStateDirMode)
	}
	if err == nil {
		err = record.WriteFileAtomic(path, b, 0o600)
	}
	if err != nil {
		a.log.Error("forkguard held letters save", "err", err)
	}
}

func (a *app) forkguardLoadHeld() {
	b, err := os.ReadFile(a.forkguardHeldPath())
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	var saved []forkguardHeldLetter
	if err == nil {
		err = json.Unmarshal(b, &saved)
	}
	if err != nil {
		a.log.Error("forkguard held letters load", "err", err)
		return
	}
	held := a.forkguardHeldQueue()
	held.mu.Lock()
	defer held.mu.Unlock()
	held.letters = saved
}

func (a *app) forkguardHeldLoop(ctx context.Context, lead string) {
	ticker := time.NewTicker(forkguardHeldEvery)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			a.forkguardFlushHeld(lead)
		}
	}
}

// forkguardFlushHeld — отложенные письма, если тишина кончилась. Не дошедшее до хозяина идёт лиду; не дошедшее и ему
// не повторяется, как и обычное письмо forkguard.
func (a *app) forkguardFlushHeld(lead string) {
	if a.overloadQuiet(a.currentTime()) {
		return
	}
	held := a.forkguardHeldQueue()
	for {
		held.mu.Lock()
		if len(held.letters) == 0 {
			held.mu.Unlock()
			return
		}
		letter := held.letters[0]
		held.mu.Unlock()
		if _, active, err := a.readQuiet(); err != nil || active {
			return
		}
		alive, err := a.forkguardSessions()
		if err != nil {
			a.log.Warn("forkguard session registry", "err", err)
			return
		}
		err = a.forkguardDeliver(alive, letter.To, letter.Message)
		if err != nil && !errors.Is(err, errQuiet) && lead != "" && letter.To != lead {
			a.log.Warn("forkguard letter failed", "to", letter.To, "err", err)
			err = a.forkguardDeliver(alive, lead, fmt.Sprintf("%s Хозяину %s не доставлено: %v.", letter.Message, letter.To, err))
		}
		if errors.Is(err, errQuiet) {
			return
		}
		if err != nil {
			a.log.Warn("forkguard letter failed", "to", letter.To, "err", err)
		}
		held.mu.Lock()
		held.letters = held.letters[1:]
		a.forkguardSaveHeld(held.letters)
		held.mu.Unlock()
	}
}
