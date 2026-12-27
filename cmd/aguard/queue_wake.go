package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/aiseeq/aguard/internal/cpuwatch"
	"github.com/aiseeq/aguard/internal/queue"
	"github.com/aiseeq/aguard/internal/unitname"
	"github.com/aiseeq/akit/v2/proc"
)

type queueNextResult struct {
	at     time.Time
	dir    string
	ticket queue.Ticket
	found  bool
	err    error
}

type queueWakeCandidateJSON struct {
	Slug      string   `json:"slug"`
	Path      string   `json:"path"`
	Status    string   `json:"status"`
	Executor  string   `json:"executor"`
	Prio      string   `json:"prio"`
	Waits     string   `json:"waits"`
	BlockedBy []string `json:"blocked_by"`
	CanTake   bool     `json:"can_take"`
	NextRank  *int     `json:"next_rank"`
}

// nextForWake спрашивает tk за мастера. Ответ, полученный до его хода, устарел:
// взятый за эти минуты тикет иначе выглядел бы как «первым остался тот же».
func (a *app) nextForWake(ctx context.Context, tk, master, dir string, now time.Time, turned func(time.Time) bool) (queue.Ticket, bool, error) {
	if cached, ok := a.queueNext[master]; ok && turned(cached.at) {
		delete(a.queueNext, master)
	}
	return a.nextForQueue(ctx, tk, master, dir, master, now)
}

func (a *app) nextForAdmin(ctx context.Context, tk, admin, dir string, now time.Time) (queue.Ticket, bool, error) {
	return a.nextForQueue(ctx, tk, admin, dir, "admin\x00"+admin+"\x00"+dir, now)
}
func (a *app) nextForQueue(ctx context.Context, tk, master, dir, cacheKey string, now time.Time) (queue.Ticket, bool, error) {
	if a.queueNext == nil {
		a.queueNext = map[string]queueNextResult{}
	}
	cached, ok := a.queueNext[cacheKey]
	if ok && cached.dir == dir && now.Sub(cached.at) < 5*time.Minute {
		return cached.ticket, cached.found, cached.err
	}
	res := queueNextResult{at: now, dir: dir}
	defer func() { a.queueNext[cacheKey] = res }()
	cmdCtx, cancel := context.WithTimeout(ctx, queueExternalTimeout)
	defer cancel()
	cmd := exec.CommandContext(cmdCtx, tk, "next", "--json", "--by", master)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "PATH="+filepath.Dir(tk)+string(os.PathListSeparator)+os.Getenv("PATH"))
	cmd.WaitDelay = queueExternalKillWait
	b, err := cmd.Output()
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) && ee.ExitCode() == 1 && cmdCtx.Err() == nil {
			a.log.Debug("tk next: работы нет", "project", dir)
			return queue.Ticket{}, false, nil
		}
		res.err = fmt.Errorf("tk next %s: %w", dir, err)
		a.warn("queue", "tk next", "err", res.err)
		return queue.Ticket{}, false, res.err
	}
	var raw struct {
		Source    string   `json:"source"`
		Key       string   `json:"key"`
		Path      string   `json:"path"`
		Slug      string   `json:"slug"`
		Status    string   `json:"status"`
		Executor  string   `json:"executor"`
		Prio      string   `json:"prio"`
		Waits     string   `json:"waits"`
		BlockedBy []string `json:"blocked_by"`
		Also      *struct {
			Source string `json:"source"`
			Key    string `json:"key"`
			Title  string `json:"title"`
			Status string `json:"status"`
			Prio   string `json:"prio"`
			URL    string `json:"url"`
		} `json:"also"`
	}
	if err = json.Unmarshal(b, &raw); err != nil {
		res.err = fmt.Errorf("tk next %s: %w", dir, err)
		a.warn("queue", "tk next", "err", res.err)
		return queue.Ticket{}, false, res.err
	}
	project := filepath.Base(dir)
	key := queueKey(project, raw.Slug, raw.Path)
	if raw.Source == "external" && raw.Key != "" {
		key = project + "/" + raw.Key
	}
	if key == "" {
		res.err = fmt.Errorf("tk next %s: нет ключа", dir)
		a.warn("queue", "tk next", "err", res.err)
		return queue.Ticket{}, false, res.err
	}
	key = queueWaitKey(key, raw.Status, raw.Waits)
	res.ticket = queue.WakeTicket(project, dir, key)
	res.ticket.Status, res.ticket.Executor, res.ticket.Prio, res.ticket.Slug, res.ticket.BlockedBy = raw.Status, raw.Executor, raw.Prio, raw.Slug, raw.BlockedBy
	if raw.Also != nil && raw.Also.Source == "external" && raw.Also.Key != "" {
		// closed у tk — закрытые ворота очереди проекта, общие для первого и also; первый будит и при закрытых
		// воротах, also — так же.
		also := queue.WakeTicket(project, dir, project+"/"+raw.Also.Key)
		also.Slug, also.Title, also.Status, also.Prio, also.External = raw.Also.Key, raw.Also.Title, raw.Also.Status, raw.Also.Prio, true
		also.CanTake = true
		res.ticket.WakeAlso = &also
	}
	res.found = true
	return res.ticket, true, nil
}

// queueWaitKey добавляет к ключу строку ожидания: срок «30m: …» меняется, а причина — постоянна.
func queueWaitKey(key, status, waits string) string {
	if status == "ждёт" && waits != "" {
		key += fmt.Sprintf("@wait-%08x", crc32.ChecksumIEEE([]byte(waits)))
	}
	return key
}

// wakeCandidates запрашивает очередь целиком только когда первый тикет заблокирован.
func (a *app) wakeCandidates(ctx context.Context, tk, master, dir string) ([]queue.Ticket, error) {
	cmdCtx, cancel := context.WithTimeout(ctx, queueExternalTimeout)
	defer cancel()
	cmd := exec.CommandContext(cmdCtx, tk, "ls", "--json", "--by", master)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "PATH="+filepath.Dir(tk)+string(os.PathListSeparator)+os.Getenv("PATH"))
	cmd.WaitDelay = queueExternalKillWait
	b, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("tk ls %s: %w", dir, err)
	}
	var raw []*queueWakeCandidateJSON
	if err := json.Unmarshal(b, &raw); err != nil {
		return nil, fmt.Errorf("tk ls %s: %w", dir, err)
	}
	raw = slices.DeleteFunc(raw, func(c *queueWakeCandidateJSON) bool { return c == nil })
	slices.SortFunc(raw, func(a, b *queueWakeCandidateJSON) int {
		if a.NextRank == nil {
			if b.NextRank == nil {
				return 0
			}
			return 1
		}
		if b.NextRank == nil {
			return -1
		}
		return *a.NextRank - *b.NextRank
	})
	project := filepath.Base(dir)
	candidates := make([]queue.Ticket, 0, len(raw))
	for _, item := range raw {
		if !item.CanTake || item.NextRank == nil {
			continue
		}
		key := queueWaitKey(queueKey(project, item.Slug, item.Path), item.Status, item.Waits)
		if key == "" {
			continue
		}
		ticket := queue.WakeTicket(project, dir, key)
		ticket.Slug, ticket.Status, ticket.Executor, ticket.Prio = item.Slug, item.Status, item.Executor, item.Prio
		ticket.BlockedBy, ticket.CanTake = item.BlockedBy, item.CanTake
		candidates = append(candidates, ticket)
	}
	return candidates, nil
}

func (a *app) workerOwners(ctx context.Context) (map[string]bool, error) {
	list := a.queueWorkers
	if list == nil {
		list = func() ([]string, error) {
			cmdCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			cmd := exec.CommandContext(cmdCtx, "systemctl", "--user", "list-units", "--type=service", "--state=active", "--plain", "--no-legend", "--no-pager", "worker-*.service")
			cmd.WaitDelay = queueExternalKillWait
			out, err := cmd.Output()
			if err != nil {
				return nil, err
			}
			var units []string
			for line := range strings.SplitSeq(string(out), "\n") {
				fields := strings.Fields(line)
				if len(fields) > 0 {
					units = append(units, fields[0])
				}
			}
			return units, nil
		}
	}
	units, err := list()
	if err != nil {
		return nil, err
	}
	jobs := &cpuwatch.Jobs{Dir: filepath.Join(a.home, ".local/state/worker")}
	owners := map[string]bool{}
	for _, unit := range units {
		if unitname.JobIDs(unit) == nil { // не боец: worker-settle и т. п.
			continue
		}
		job, err := jobs.ByUnit(unit)
		if err != nil {
			return nil, fmt.Errorf("задание бойца %s: %w", unit, err)
		}
		if job == nil || !jobUnitMatches(job.Unit, unit) { // молча мимо — и будильник будит мастеров с живыми бойцами
			found := ""
			if job != nil {
				found = job.Unit
			}
			a.warn("queue", "unit бойца без своего задания", "unit", unit, "job_unit", found)
			continue
		}
		if job.Owner != nil && job.Owner.Name != "" {
			owners[job.Owner.Name] = true
		}
	}
	return owners, nil
}

// jobUnitMatches — unit из job.json тот же, что живой: целиком или прежний повтор <unit>-<n>; пустое поле
// (задание старше поля) не опровергает.
func jobUnitMatches(jobUnit, unit string) bool {
	name := strings.TrimSuffix(proc.UnescapeUnit(unit), ".service")
	if jobUnit == "" || jobUnit == name {
		return true
	}
	rest, ok := strings.CutPrefix(name, jobUnit+"-")
	return ok && rest != "" && strings.Trim(rest, "0123456789") == ""
}
