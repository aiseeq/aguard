package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/aiseeq/akit/v2/atomicfile"

	"github.com/aiseeq/aguard/internal/policy"
)

type varTmpPersistentState struct {
	LastScan time.Time   `json:"last_scan"`
	Seeded   []varTmpKey `json:"seeded,omitempty"`
	Reported []varTmpKey `json:"reported,omitempty"`
}

// varTmpLedger — что уже известно об одном /var/tmp: у ноутбука и у PC свои. Первый обход находки только засевает,
// названное второй раз не называется.
type varTmpLedger struct {
	varTmpLastScan     time.Time // последний редкий обход
	varTmpStateLoaded  bool
	varTmpStateMissing bool
	varTmpState        varTmpPersistentState
	varTmpPending      *varTmpPersistentState
	varTmpPendingKeys  []varTmpKey
}

func (a *app) varTmpStatePath() string { return filepath.Join(a.dir("tmp"), "var-tmp-state.json") }

func (l *varTmpLedger) loadVarTmp(path string) error {
	if l.varTmpStateLoaded {
		return nil
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		l.varTmpStateLoaded = true
		l.varTmpStateMissing = true
		return nil
	}
	if err != nil {
		return fmt.Errorf("прочитать состояние %s: %w", path, err)
	}
	var state varTmpPersistentState
	if err := json.Unmarshal(data, &state); err != nil {
		return fmt.Errorf("разобрать состояние %s: %w", path, err)
	}
	l.varTmpState, l.varTmpLastScan, l.varTmpStateLoaded = state, state.LastScan, true
	return nil
}

// takeVarTmp принимает обход: первый засевает eligible, следующие оставляют в groups только ещё не названное. seeded — это
// был засев. Итог лежит в varTmpPending до finishVarTmp: недоставленное назовёт следующий проход.
func (l *varTmpLedger) takeVarTmp(now time.Time, present []string, current map[string]varTmpKey, eligible []varTmpKey, groups []policy.Group) (fresh []policy.Group, seeded bool) {
	l.varTmpPendingKeys = nil
	state := pruneVarTmpState(l.varTmpState, present, current)
	if l.varTmpStateMissing {
		state.Seeded = appendUniqueVarTmpKeys(state.Seeded, eligible...)
		seeded = true
	} else {
		known := make(map[varTmpKey]bool, len(state.Seeded)+len(state.Reported))
		for _, k := range state.Seeded {
			known[k] = true
		}
		for _, k := range state.Reported {
			known[k] = true
		}
		fresh = filterVarTmpGroups(groups, known, current, now)
		for _, g := range fresh {
			for i := range g.Items {
				if k, ok := current[g.Items[i].Entry.Path]; ok {
					l.varTmpPendingKeys = append(l.varTmpPendingKeys, k)
				}
			}
		}
	}
	state.LastScan = now
	l.varTmpPending = &state
	return fresh, seeded
}

// reportVarTmp отмечает названное в доставленной сводке.
func (l *varTmpLedger) reportVarTmp(sum *policy.Summary, maxListed int) {
	l.varTmpPending.Reported = appendUniqueVarTmpKeys(l.varTmpPending.Reported,
		varTmpSummaryKeys(sum, l.varTmpPendingKeys, maxListed)...)
}

func (l *varTmpLedger) finishVarTmp(path string, now time.Time, scanned, undelivered, dry bool) error {
	if !scanned || undelivered || dry || l.varTmpPending == nil {
		return nil
	}
	state := *l.varTmpPending
	data, err := json.Marshal(state)
	if err != nil {
		return fmt.Errorf("кодировать состояние /var/tmp: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("создать каталог состояния /var/tmp: %w", err)
	}
	if err := atomicfile.Write(path, data, 0o600); err != nil {
		return fmt.Errorf("записать состояние /var/tmp %s: %w", path, err)
	}
	l.varTmpState, l.varTmpLastScan, l.varTmpStateMissing = state, now, false
	l.varTmpPending = nil
	l.varTmpPendingKeys = nil
	return nil
}

func (a *app) finishVarTmpScan(now time.Time, scanned, undelivered, dry bool) error {
	return a.finishVarTmp(a.varTmpStatePath(), now, scanned, undelivered, dry)
}

func varTmpSummaryKeys(sum *policy.Summary, candidates []varTmpKey, maxListed int) []varTmpKey {
	if maxListed < 1 {
		return nil
	}
	byPath := make(map[string]varTmpKey, len(candidates))
	for _, key := range candidates {
		byPath[key.Path] = key
	}
	var reported []varTmpKey
	for i := 0; i < len(sum.Lines) && i < maxListed; i++ {
		if key, ok := byPath[sum.Lines[i].Item.Entry.Path]; ok {
			reported = append(reported, key)
		}
	}
	return reported
}

func (a *app) varTmpScanAllowed(cfg *policy.Config, now time.Time) bool {
	if !cfg.VarTmp {
		return false
	}
	if err := a.loadVarTmp(a.varTmpStatePath()); err != nil {
		a.warn("tmp", "состояние обхода /var/tmp не прочитано", "err", err)
		return false
	}
	return varTmpScanDue(cfg, a.varTmpLastScan, now)
}

func appendUniqueVarTmpKeys(base []varTmpKey, add ...varTmpKey) []varTmpKey {
	set := make(map[varTmpKey]bool, len(base)+len(add))
	for _, k := range base {
		set[k] = true
	}
	for _, k := range add {
		if !set[k] {
			base = append(base, k)
			set[k] = true
		}
	}
	sort.Slice(base, func(i, j int) bool {
		if base[i].Path != base[j].Path {
			return base[i].Path < base[j].Path
		}
		if base[i].Dev != base[j].Dev {
			return base[i].Dev < base[j].Dev
		}
		return base[i].Ino < base[j].Ino
	})
	return base
}

func pruneVarTmpState(state varTmpPersistentState, present []string, current map[string]varTmpKey) varTmpPersistentState {
	paths := make(map[string]bool, len(present))
	for _, p := range present {
		paths[p] = true
	}
	prune := func(keys []varTmpKey) []varTmpKey {
		out := keys[:0]
		for _, k := range keys {
			if !paths[k.Path] {
				continue
			}
			if now, ok := current[k.Path]; ok && now != k {
				continue
			}
			out = append(out, k)
		}
		return out
	}
	state.Seeded, state.Reported = prune(state.Seeded), prune(state.Reported)
	return state
}

func filterVarTmpGroups(groups []policy.Group, known map[varTmpKey]bool, keys map[string]varTmpKey, now time.Time) []policy.Group {
	out := make([]policy.Group, 0, len(groups))
	for _, group := range groups {
		kept := group.Items[:0]
		group.Bytes, group.GBMin = 0, 0
		for i := range group.Items {
			item := group.Items[i]
			key, ok := keys[item.Entry.Path]
			if ok && known[key] {
				continue
			}
			kept = append(kept, item)
			group.Bytes += item.Entry.Bytes
			group.GBMin += item.GBMin(now)
		}
		group.Items = kept
		if len(kept) > 0 {
			out = append(out, group)
		}
	}
	return out
}

func varTmpScanDue(cfg *policy.Config, lastScan, now time.Time) bool {
	return cfg.VarTmp && (lastScan.IsZero() || now.Sub(lastScan) >= cfg.VarTmpInterval.D())
}
