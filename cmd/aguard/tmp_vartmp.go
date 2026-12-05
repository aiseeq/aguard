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

	"github.com/aiseeq/aguard/internal/policy"
	"github.com/aiseeq/aguard/internal/track"
)

const varTmpRoot = "/var/tmp"

// varTmpGroups selects tracked /var/tmp entries by their newest regular file
// and excludes entries in use by a process cwd or fd. It intentionally ignores
// memory pressure: /var/tmp is disk-backed.
func varTmpGroups(ctx context.Context, root string, items []policy.Item, now time.Time, maxAge time.Duration, minBytes int64, uid int, procRoot string,
	yield func(context.Context) (bool, error)) ([]policy.Group, []error, error) {
	var candidates []policy.Item
	entryIDs := make(map[string]map[tmpFileID]struct{})
	var entryErrors []error
	var seen int
	for i := range items {
		if err := ctx.Err(); err != nil {
			return nil, entryErrors, err
		}
		item := items[i]
		if !inTmpEntry(item.Entry.Path, []string{root}) {
			continue
		}
		info, err := os.Stat(item.Entry.Path)
		if err != nil {
			entryErrors = append(entryErrors, fmt.Errorf("stat записи %s: %w", item.Entry.Path, err))
			continue
		}
		stat, ok := info.Sys().(*syscall.Stat_t)
		if !ok {
			entryErrors = append(entryErrors, fmt.Errorf("stat записи %s: нет uid", item.Entry.Path))
			continue
		}
		if int(stat.Uid) != uid {
			continue
		}
		inspection, err := inspectVarTmpEntryDetails(ctx, item.Entry.Path, now.Add(-maxAge), &seen, yield)
		if err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return nil, entryErrors, err
			}
			entryErrors = append(entryErrors, fmt.Errorf("самый свежий файл %s: %w", item.Entry.Path, err))
			continue
		}
		if inspection.fresh || inspection.newest.IsZero() || inspection.bytes < minBytes {
			continue
		}
		item.Entry.Bytes = inspection.bytes
		item.DiskBacked = true
		item.DiskLastModified = inspection.newest
		item.IgnoreCreatorLive = true
		candidates = append(candidates, item)
		entryIDs[item.Entry.Path] = inspection.ids
	}
	if len(candidates) == 0 {
		return nil, entryErrors, nil
	}
	holders, unknownHolders, hardlinkHolders, err := findTmpHoldersDetailed(procRoot, candidates, root)
	if err != nil {
		return nil, entryErrors, err
	}
	byOwner := make(map[string]*policy.Group)
	for i := range candidates {
		item := candidates[i]
		if holder, live := holders[item.Entry.Path]; live {
			item.Busy, item.BusyCommand, item.BusyPid = true, holder.command, holder.pid
			continue
		}
		if holder, live := matchingTmpHardlink(entryIDs[item.Entry.Path], hardlinkHolders); live {
			item.Busy, item.BusyCommand, item.BusyPid = true, holder.command, holder.pid
			continue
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
	return groups, entryErrors, nil
}

var errVarTmpFresh = errors.New("var tmp entry is fresh")

type varTmpInspection struct {
	newest time.Time
	bytes  int64
	fresh  bool
	ids    map[tmpFileID]struct{}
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
	err := filepath.WalkDir(path, walk.visit)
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
	return varTmpInspection{newest: walk.newest, bytes: walk.bytes, fresh: walk.fresh, ids: walk.ids}, nil
}

func matchingTmpHardlink(ids map[tmpFileID]struct{}, holders map[tmpFileID]tmpHolder) (tmpHolder, bool) {
	for id := range ids {
		if holder, ok := holders[id]; ok {
			return holder, true
		}
	}
	return tmpHolder{}, false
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
	ids          map[tmpFileID]struct{}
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
		if stat, ok := info.Sys().(*syscall.Stat_t); ok {
			if walk.ids == nil {
				walk.ids = make(map[tmpFileID]struct{})
			}
			walk.ids[tmpFileID{device: uint64(stat.Dev), inode: stat.Ino}] = struct{}{}
		}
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
	keepGoing, err := walk.yield(walk.ctx)
	if err != nil {
		return err
	}
	if !keepGoing {
		if err := walk.ctx.Err(); err != nil {
			return err
		}
		return context.Canceled
	}
	return walk.ctx.Err()
}
