package main

import (
	"context"
	"fmt"
	"time"

	"github.com/aiseeq/aguard/internal/policy"
	"github.com/aiseeq/aguard/internal/pressuredelete"
	"github.com/aiseeq/aguard/internal/tmpexport"
)

func (a *app) exportTmpHolders(reply *tmpexport.Reply, cfg *policy.Config, items []policy.Item, minEntry int64) {
	var candidates []policy.Item
	for i := range items {
		if items[i].Entry.Bytes >= minEntry {
			candidates = append(candidates, items[i])
		}
	}
	if len(candidates) == 0 {
		return
	}
	holders, unknown, err := findTmpHolders(a.procRoot(), candidates, "")
	if err != nil {
		reply.Problems = append(reply.Problems, fmt.Sprintf("занятость не проверена: %v", err))
		holders = make(map[string]tmpHolder)
	}
	if unknown {
		reply.Problems = append(reply.Problems, "занятость проверена не у всех процессов")
	}
	unverified := addGraftMergeHolders(a.procRoot(), candidates, holders)
	for path, err := range unverified {
		if reply.Unverified == nil {
			reply.Unverified = make(map[string]string)
		}
		reply.Unverified[path] = err.Error()
	}
	groups := []policy.Group{{Items: candidates}}
	markTmpHolders(groups, holders, unverified)
	cfg.MarkLiveCreators(groups, &liveSessions{reg: a.reg, log: a.log, jobs: a.workerJobs()})
	for i := range groups[0].Items {
		it := &groups[0].Items[i]
		if !it.Busy {
			continue
		}
		if reply.Holders == nil {
			reply.Holders = make(map[string]tmpexport.Holder)
		}
		reply.Holders[it.Entry.Path] = tmpexport.Holder{Pid: it.BusyPid, Command: it.BusyCommand}
	}
}

func (a *app) exportTmpClean(ctx context.Context, reply *tmpexport.Reply, items []policy.Item, req tmpexport.Request, now time.Time) {
	pacer := pressuredelete.New(pressuredelete.Defaults())
	defer pacer.Flush()
	for i := range items {
		it := &items[i]
		if it.Class != policy.ClassCache || it.Entry.UID != a.uid || it.Entry.Bytes <= req.CacheMax {
			continue
		}
		c := cleanOldWithPacer(ctx, it.Entry.Path, now.Add(-req.CleanOlder), a.uid, pacer)
		first := ""
		if c.first != nil {
			first = c.first.Error()
		}
		reply.Cleaned = append(reply.Cleaned, tmpexport.Cleaned{Path: it.Entry.Path, Size: it.Entry.Bytes, Files: c.files, Bytes: c.freed, Failed: c.failed, First: first})
	}
}
