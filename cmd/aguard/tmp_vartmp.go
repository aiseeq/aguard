package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"syscall"
	"time"

	"github.com/aiseeq/aguard/internal/noatime"
	"github.com/aiseeq/aguard/internal/policy"
	"github.com/aiseeq/aguard/internal/record"
	"github.com/aiseeq/aguard/internal/track"
)

const varTmpRoot = "/var/tmp"

type varTmpKey struct {
	Path string `json:"path"`
	Dev  uint64 `json:"dev"`
	Ino  uint64 `json:"ino"`
}

type varTmpSeed = varTmpKey

type varTmpRootError struct {
	Path string
	Err  error
}

func (e varTmpRootError) Error() string {
	return fmt.Sprintf("stat записи %s: %v", e.Path, e.Err)
}
func (e varTmpRootError) Unwrap() error { return e.Err }

func readVarTmpRootWith(root string, uid int, statPath func(string) (os.FileInfo, error)) ([]record.Entry, []varTmpKey, []string, []varTmpRootError, error) {
	dirs, err := noatime.ReadDir(root)
	if err != nil {
		return nil, nil, nil, nil, fmt.Errorf("прочитать корень %s: %w", root, err)
	}
	entries := make([]record.Entry, 0, len(dirs))
	keys := make([]varTmpKey, 0, len(dirs))
	present := make([]string, 0, len(dirs))
	var entryErrors []varTmpRootError
	for _, dir := range dirs {
		path := filepath.Join(root, dir.Name())
		present = append(present, path)
		info, err := statPath(path)
		if err != nil {
			entryErrors = append(entryErrors, varTmpRootError{Path: path, Err: err})
			continue
		}
		stat, ok := info.Sys().(*syscall.Stat_t)
		if !ok {
			entryErrors = append(entryErrors, varTmpRootError{Path: path, Err: errors.New("нет uid/inode")})
			continue
		}
		if int(stat.Uid) != uid {
			continue
		}
		entries = append(entries, record.NewEntry(path, info.IsDir(), int(stat.Uid), stat.Ino, info.ModTime()))
		keys = append(keys, varTmpKey{Path: path, Dev: uint64(stat.Dev), Ino: stat.Ino})
	}
	return entries, keys, present, entryErrors, nil
}

// varTmpGroups selects tracked /var/tmp entries by their newest regular file
// and excludes entries in use by a process cwd or fd. It intentionally ignores
// memory pressure: /var/tmp is disk-backed.
func varTmpGroups(ctx context.Context, root string, items []policy.Item, now time.Time, maxAge time.Duration, minBytes int64, uid int, procRoot string,
	yield func(context.Context) (bool, error)) ([]policy.Group, []error, error) {
	keys := make(map[string]varTmpKey, len(items))
	for i := range items {
		info, err := os.Stat(items[i].Entry.Path)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				items[i].Entry.UID = uid
				continue
			}
			return nil, nil, fmt.Errorf("stat записи %s: %w", items[i].Entry.Path, err)
		}
		stat, ok := info.Sys().(*syscall.Stat_t)
		if ok {
			keys[items[i].Entry.Path] = varTmpKey{Path: items[i].Entry.Path, Dev: uint64(stat.Dev), Ino: stat.Ino}
			items[i].Entry.UID = int(stat.Uid)
		}
	}
	groups, errs, _, err := varTmpGroupsWithKeys(ctx, root, items, keys, now, maxAge, minBytes, uid, procRoot, yield)
	return groups, errs, err
}

func varTmpGroupsWithKeys(ctx context.Context, root string, items []policy.Item, keys map[string]varTmpKey, now time.Time, maxAge time.Duration, minBytes int64, uid int, procRoot string,
	yield func(context.Context) (bool, error)) ([]policy.Group, []error, []varTmpKey, error) {
	var candidates []policy.Item
	var seeds []varTmpSeed
	var entryErrors []error
	var seen int
	for i := range items {
		check, err := inspectVarTmpItem(ctx, root, items[i], keys[items[i].Entry.Path], now.Add(-maxAge), minBytes, uid, &seen, yield)
		if err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return nil, entryErrors, nil, err
			}
			entryErrors = append(entryErrors, varTmpRootError{Path: items[i].Entry.Path, Err: err})
			continue
		}
		if check.seed != nil {
			seeds = append(seeds, *check.seed)
		}
		if check.item == nil {
			continue
		}
		candidates = append(candidates, *check.item)
	}
	if len(candidates) == 0 {
		return nil, entryErrors, seeds, nil
	}
	holders, unknownHolders, hardlinkHolders, _, err := findTmpHoldersDetailed(procRoot, candidates, root)
	if err != nil {
		return nil, entryErrors, nil, err
	}
	byOwner := make(map[string]*policy.Group)
	for i := range candidates {
		item := candidates[i]
		if holder, live := holders[item.Entry.Path]; live {
			item.Busy, item.BusyCommand, item.BusyPid = true, holder.command, holder.pid
			continue
		}
		if len(hardlinkHolders) > 0 {
			holder, live, err := findVarTmpHardlinkHolder(ctx, item.Entry.Path, hardlinkHolders, &seen, yield)
			if err != nil {
				if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
					return nil, entryErrors, nil, err
				}
				// запись не перечиталась (исчезла, нет доступа) — как ошибка первого обхода: только эта запись
				// выпадает из сводки, проход идёт дальше (ревью 1 var-tmp-pass-memory)
				entryErrors = append(entryErrors, varTmpRootError{Path: item.Entry.Path, Err: err})
				continue
			}
			if live {
				item.Busy, item.BusyCommand, item.BusyPid = true, holder.command, holder.pid
				continue
			}
		}
		item.UnknownHolders = unknownHolders
		g := byOwner[item.OwnerKey]
		if g == nil {
			g = &policy.Group{Key: item.OwnerKey, Class: item.Class}
			byOwner[item.OwnerKey] = g
		}
		g.Items = append(g.Items, item)
		g.Bytes += item.Entry.Bytes
		g.GBMin += item.GBMin(now)
	}
	groups := make([]policy.Group, 0, len(byOwner))
	for _, group := range byOwner {
		sort.Slice(group.Items, func(i, j int) bool { return group.Items[i].Entry.Bytes > group.Items[j].Entry.Bytes })
		groups = append(groups, *group)
	}
	sort.Slice(groups, func(i, j int) bool { return groups[i].Key < groups[j].Key })
	return groups, entryErrors, seeds, nil
}

type varTmpItemCheck struct {
	item *policy.Item
	seed *varTmpSeed
}

func inspectVarTmpItem(ctx context.Context, root string, item policy.Item, key varTmpKey, freshAfter time.Time, minBytes int64, uid int,
	seen *int, yield func(context.Context) (bool, error)) (varTmpItemCheck, error) {
	if err := ctx.Err(); err != nil {
		return varTmpItemCheck{}, err
	}
	if !inTmpEntry(item.Entry.Path, []string{root}) {
		return varTmpItemCheck{}, nil
	}
	if item.Entry.UID != uid {
		return varTmpItemCheck{}, nil
	}
	if key.Path == "" {
		return varTmpItemCheck{}, fmt.Errorf("stat записи %s: ключ не получен при чтении корня", item.Entry.Path)
	}
	inspection, err := inspectVarTmpEntryDetails(ctx, item.Entry.Path, freshAfter, seen, yield)
	if err != nil {
		return varTmpItemCheck{}, fmt.Errorf("самый свежий файл %s: %w", item.Entry.Path, err)
	}
	if inspection.fresh || inspection.newest.IsZero() {
		return varTmpItemCheck{}, nil
	}
	seed := key
	if inspection.bytes < minBytes {
		return varTmpItemCheck{seed: &seed}, nil
	}
	item.Entry.Bytes = inspection.bytes
	item.DiskBacked = true
	item.DiskLastModified = inspection.newest
	item.IgnoreCreatorLive = true
	return varTmpItemCheck{item: &item, seed: &seed}, nil
}

var errVarTmpFresh = errors.New("var tmp entry is fresh")

type varTmpInspection struct {
	newest time.Time
	bytes  int64
	fresh  bool
}

func newestRegularFile(ctx context.Context, path string, seen *int, yield func(context.Context) (bool, error)) (time.Time, error) {
	newest, _, _, err := inspectVarTmpEntry(ctx, path, time.Time{}, seen, yield)
	return newest, err
}

func inspectVarTmpEntry(ctx context.Context, path string, freshAfter time.Time, seen *int, yield func(context.Context) (bool, error)) (time.Time, int64, bool, error) {
	inspection, err := inspectVarTmpEntryDetails(ctx, path, freshAfter, seen, yield)
	return inspection.newest, inspection.bytes, inspection.fresh, err
}

func inspectVarTmpEntryDetails(ctx context.Context, path string, freshAfter time.Time, seen *int, yield func(context.Context) (bool, error)) (varTmpInspection, error) {
	walk := varTmpWalk{ctx: ctx, path: path, freshAfter: freshAfter, seen: seen, yield: yield}
	err := noatime.WalkDir(path, walk.visit)
	if errors.Is(err, errVarTmpFresh) {
		return varTmpInspection{newest: walk.newest, fresh: true}, nil
	}
	if err != nil {
		return varTmpInspection{}, fmt.Errorf("обойти запись %s: %w", path, err)
	}
	if walk.entryErr != nil {
		return varTmpInspection{}, walk.entryErr
	}
	if walk.newest.IsZero() {
		walk.newest = walk.rootModified
	}
	if !freshAfter.IsZero() && walk.newest.After(freshAfter) {
		return varTmpInspection{newest: walk.newest, fresh: true}, nil
	}
	return varTmpInspection{newest: walk.newest, bytes: walk.bytes, fresh: walk.fresh}, nil
}

// findVarTmpHardlinkHolder — держатель записи по inode: процесс держит файл записи по другой (жёсткой) ссылке.
// Совпадение ищется сразу по карте держателей, без множества inode всей записи и без отбора по Nlink: внешнюю
// ссылку могли удалить после поиска держателей, а открытый fd остался (ревью 1 var-tmp-pass-memory).
func findVarTmpHardlinkHolder(ctx context.Context, path string, holders map[tmpFileID]tmpHolder, seen *int,
	yield func(context.Context) (bool, error)) (tmpHolder, bool, error) {
	walk := varTmpWalk{ctx: ctx, path: path, seen: seen, yield: yield}
	var found tmpHolder
	matched := false
	err := noatime.WalkDir(path, func(name string, entry fs.DirEntry, walkErr error) error {
		if err := walk.yieldIfNeeded(); err != nil {
			return err
		}
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		if stat, ok := info.Sys().(*syscall.Stat_t); ok {
			if holder, live := holders[tmpFileID{device: uint64(stat.Dev), inode: stat.Ino}]; live {
				found, matched = holder, true
				return filepath.SkipAll
			}
		}
		return nil
	})
	if err != nil {
		return tmpHolder{}, false, err
	}
	return found, matched, nil
}

type varTmpWalk struct {
	ctx          context.Context
	path         string
	freshAfter   time.Time
	seen         *int
	yield        func(context.Context) (bool, error)
	newest       time.Time
	rootModified time.Time
	bytes        int64
	fresh        bool
	entryErr     error
}

func (walk *varTmpWalk) visit(name string, entry fs.DirEntry, walkErr error) error {
	if err := walk.yieldIfNeeded(); err != nil {
		return err
	}
	if walkErr != nil {
		if walk.entryErr == nil {
			walk.entryErr = walkErr
		}
		return nil
	}
	info, err := entry.Info()
	if err != nil {
		if walk.entryErr == nil {
			walk.entryErr = err
		}
		return nil
	}
	if name == walk.path {
		walk.rootModified = info.ModTime()
	}
	if !entry.IsDir() && info.Mode().IsRegular() {
		if info.ModTime().After(walk.newest) {
			walk.newest = info.ModTime()
		}
		if !walk.freshAfter.IsZero() && info.ModTime().After(walk.freshAfter) {
			walk.fresh = true
			return errVarTmpFresh
		}
	}
	if stat, ok := info.Sys().(*syscall.Stat_t); ok {
		walk.bytes += stat.Blocks * 512
	} else {
		walk.bytes += info.Size()
	}
	return nil
}

func (walk *varTmpWalk) yieldIfNeeded() error {
	if err := walk.ctx.Err(); err != nil {
		return err
	}
	*walk.seen++
	if *walk.seen%track.YieldEvery != 0 || walk.yield == nil {
		return nil
	}
	// yield.Yielder.Wait возвращает «была пауза», а не «продолжать»: без паузы обход идёт дальше;
	// остановка — только отменой ctx.
	if _, err := walk.yield(walk.ctx); err != nil {
		return err
	}
	return walk.ctx.Err()
}
