package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"time"

	"github.com/aiseeq/aguard/internal/policy"

	"github.com/aiseeq/aguard/internal/record"
	"github.com/aiseeq/aguard/internal/tmpexport"
	"github.com/aiseeq/akit/v2/pressure"
)

func (a *app) tmpExport(ctx context.Context, args []string) error {
	if len(args) != 0 {
		return fmt.Errorf("использование: aguard tmp export")
	}
	var req tmpexport.Request
	if err := json.NewDecoder(os.Stdin).Decode(&req); err != nil {
		return fmt.Errorf("запрос export: %w", err)
	}
	return json.NewEncoder(a.out).Encode(a.exportTmp(ctx, req))
}

func (a *app) exportTmp(ctx context.Context, req tmpexport.Request) tmpexport.Reply {
	now := time.Now()
	reply := tmpexport.Reply{At: now}
	problem := func(err error) {
		if err != nil {
			reply.Problems = append(reply.Problems, err.Error())
		}
	}
	cfg := policy.Default(a.home)
	cfg.TrackDir, cfg.RunDir = record.TrackStateDir(a.home, "track"), record.TrackRunDir("track")
	cfg.Ignore, cfg.Fighters, cfg.Cache.Paths = req.Ignore, req.Fighters, req.CachePaths
	state, err := a.snapshot(&cfg)
	if err != nil {
		problem(err)
	} else {
		reply.Snapshot = *state
		if req.StaleAfter > 0 && now.Sub(state.Updated) > req.StaleAfter {
			problem(fmt.Errorf("снимок устарел: %s", state.Updated))
		}
		if len(state.UnmarkedRoots) > 0 {
			problem(fmt.Errorf("корни не помечены: %v", state.UnmarkedRoots))
		}
		items := cfg.Items(state.Entries, a.uid)
		a.exportTmpHolders(&reply, &cfg, items, req.MinEntry)
		if req.Clean {
			a.exportTmpClean(ctx, &reply, items, req, now)
		}
	}
	reply.Pressure, err = pressure.ReadMemory(a.procRoot())
	if err != nil {
		problem(fmt.Errorf("давление памяти: %w", err))
	}
	if req.Disk != nil {
		reply.Disk = a.exportDisk(ctx, req.Disk)
	}
	if req.VarTmp {
		a.exportVarTmp(ctx, &reply, &cfg, req, now)
	}
	return reply
}

func (a *app) exportVarTmp(ctx context.Context, reply *tmpexport.Reply, cfg *policy.Config, req tmpexport.Request, now time.Time) {
	out := &tmpexport.VarTmp{}
	reply.VarTmp = out
	root := a.varTmpRootDir
	if root == "" {
		root = varTmpRoot
	}
	stat := a.varTmpStat
	if stat == nil {
		stat = os.Stat
	}
	entries, keys, _, rootErrs, err := readVarTmpRootWith(root, a.uid, stat)
	fail := func(err error) {
		if err != nil {
			reply.Problems = append(reply.Problems, err.Error())
			if out.Err == "" {
				out.Err = err.Error()
			}
		}
	}
	if err != nil {
		fail(err)
		return
	}
	for _, e := range rootErrs {
		fail(e)
	}
	byPath := make(map[string]varTmpKey, len(keys))
	for _, k := range keys {
		byPath[k.Path] = k
		out.Present = append(out.Present, k)
	}
	groups, errs, seeds, err := varTmpGroupsWithKeys(ctx, root, cfg.Items(entries, a.uid), byPath, now, req.VarTmpAge, req.MinEntry, a.uid, a.procRoot(), nil)
	for _, e := range errs {
		fail(e)
	}
	if err != nil {
		fail(err)
		return
	}
	out.Eligible = seeds
	for gi := range groups {
		for ii := range groups[gi].Items {
			it := &groups[gi].Items[ii]
			out.Entries = append(out.Entries, tmpexport.VarEntry{Entry: it.Entry, LastModified: it.DiskLastModified, UnknownHolders: it.UnknownHolders})
		}
	}
}
