package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/aiseeq/aguard/internal/guide"
	"github.com/aiseeq/aguard/internal/record"
)

// forkguardHeldEvery — как часто смотреть, кончилась ли тишина.
const forkguardHeldEvery = 5 * time.Second

// forkguardHeldLetter — письмо forkguard, отложенное тишиной.
type forkguardHeldLetter struct {
	Kind    guide.Kind `json:"kind"`
	To      string     `json:"to"`
	Message string     `json:"message"`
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

func (a *app) forkguardHold(kind guide.Kind, to, msg string) {
	held := a.forkguardHeldQueue()
	held.mu.Lock()
	defer held.mu.Unlock()
	if len(held.letters) >= forkguardLetterQueueLimit {
		a.log.Warn("forkguard letters dropped in quiet mode", "to", to, "limit", forkguardLetterQueueLimit)
		return
	}
	held.letters = append(held.letters, forkguardHeldLetter{Kind: kind, To: to, Message: msg})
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
	for i := range saved {
		if saved[i].Kind == "" { // файл прежней версии: вида нет, а без него доставка письмо не примет
			saved[i].Kind = forkguardStopped
		}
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

// next — первое письмо, которое можно отправить, и его место; в ночном окне (night) предупреждения ждут его конца.
func (h *forkguardHeldLetters) next(night bool) (forkguardHeldLetter, int, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	at := slices.IndexFunc(h.letters, func(l forkguardHeldLetter) bool { return !night || l.Kind != forkguardWarned })
	if at < 0 {
		return forkguardHeldLetter{}, 0, false
	}
	return h.letters[at], at, true
}

// forkguardFlushHeld — отложенные письма, если тишина кончилась. Не дошедшее до хозяина идёт лиду; не дошедшее и ему
// не повторяется, как и обычное письмо forkguard.
func (a *app) forkguardFlushHeld(lead string) {
	night := a.overloadQuiet(a.currentTime())
	held := a.forkguardHeldQueue()
	for {
		letter, at, ok := held.next(night)
		if !ok {
			return
		}
		if _, active, err := a.readQuiet(); err != nil || active {
			return
		}
		alive, err := a.forkguardSessions()
		if err != nil {
			a.log.Warn("forkguard session registry", "err", err)
			return
		}
		err = a.forkguardDeliver(alive, letter.Kind, letter.To, letter.Message)
		if err != nil && !errors.Is(err, errQuiet) && lead != "" && letter.To != lead {
			a.log.Warn("forkguard letter failed", "to", letter.To, "err", err)
			err = a.forkguardDeliver(alive, letter.Kind, lead, fmt.Sprintf("%s Хозяину %s не доставлено: %v.", letter.Message, letter.To, err))
		}
		if errors.Is(err, errQuiet) {
			return
		}
		if err != nil {
			a.log.Warn("forkguard letter failed", "to", letter.To, "err", err)
		}
		held.mu.Lock()
		held.letters = slices.Delete(held.letters, at, at+1)
		a.forkguardSaveHeld(held.letters)
		held.mu.Unlock()
	}
}
