package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"slices"
	"time"

	"github.com/aiseeq/aguard/internal/queue"
	"github.com/aiseeq/akit/v2/queuegate"
	"github.com/aiseeq/akit/v2/taskstate"
)

// queueStalledView добавляет к проходу то, что нужно письму о стоящих делах: планку tk next и чтение журналов.
func (a *app) queueStalledView(ctx context.Context, view *queue.View, gatePath string, tickets []queue.Ticket) {
	view.Passes = a.queuePasses(gatePath, view.Now)
	view.Works = func(master string, begun []queue.Ticket) ([]queue.Work, bool) {
		jobs, err := a.workerJobs().LiveJobs()
		if err != nil { // без списка бойцов письмо назвало бы дело, по которому боец работает
			a.warn("queue", "стоящие дела: живые задания worker", "master", master, "err", err)
			return nil, false
		}
		live := make([]queue.WorkerJob, 0, len(jobs))
		for _, job := range jobs {
			live = append(live, queue.WorkerJob{ID: job.ID, Task: job.Task, Master: job.Master})
		}
		works, err := queueWorks(ctx, begun, tickets, func(w *queue.WorkFile) bool { return w.LiveIn(live) }, view.Now)
		if err != nil {
			a.warn("queue", "стоящие дела", "master", master, "err", err)
			return nil, false
		}
		return works, true
	}
}

func (a *app) queuePasses(gatePath string, now time.Time) func(queue.Ticket) bool {
	gate := queuegate.Read(gatePath, now)
	return func(t queue.Ticket) bool {
		scope, err := gate.For(t.Dir)
		if err != nil {
			a.warn("queue", "планка проекта", "project", t.Dir, "err", err)
			return false
		}
		return scope.PassesTicket(t.Slug, t.Prio, t.Diff)
	}
}

// queueWorks — начатые дела begun: шаги считаются по всем тикетам их проектов.
func queueWorks(ctx context.Context, begun, all []queue.Ticket, busy func(*queue.WorkFile) bool, now time.Time) ([]queue.Work, error) {
	var dirs []string
	wanted := map[string]bool{}
	for i := range begun {
		wanted[begun[i].Key] = true
		if !slices.Contains(dirs, begun[i].Dir) {
			dirs = append(dirs, begun[i].Dir)
		}
	}
	var out []queue.Work
	for _, dir := range dirs {
		files, err := readWorkFiles(ctx, dir, all, now)
		if err != nil {
			return nil, err
		}
		for _, w := range queue.Works(files, busy) {
			if wanted[w.Ticket.Key] {
				out = append(out, w)
			}
		}
	}
	return out, nil
}

// readWorkFiles читает журналы всех тикетов проекта dir: из основного дерева и из невлитых веток записей.
// Исчезнувший между tk ls и чтением файл пропускается.
func readWorkFiles(ctx context.Context, dir string, all []queue.Ticket, now time.Time) ([]queue.WorkFile, error) {
	trees, err := recordTrees(ctx, dir)
	if err != nil {
		return nil, err
	}
	var files []queue.WorkFile
	for i := range all {
		t := &all[i]
		if t.Dir != dir || t.External || t.Transfer != "" {
			continue
		}
		main, err := readWorkCopy(dir, filepath.Join(dir, t.Path), t.Slug)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		var branches []queue.WorkCopy
		for _, tree := range trees {
			branch, err := readBranchCopy(tree, t)
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				return nil, err
			}
			branches = append(branches, branch)
		}
		files = append(files, queue.ReadWork(*t, now, main, branches...))
	}
	return files, nil
}

// readBranchCopy — тикет t, каким он лежит в дереве ветки: там его могли переименовать или закрыть, и путь другой.
func readBranchCopy(tree string, t *queue.Ticket) (queue.WorkCopy, error) {
	c, err := readWorkCopy(tree, filepath.Join(tree, t.Path), t.Slug)
	if !errors.Is(err, os.ErrNotExist) {
		return c, err
	}
	stamp, _, nameErr := taskstate.ParseFilename(filepath.Base(t.Path))
	if nameErr != nil {
		return queue.WorkCopy{}, err
	}
	moved, err := taskstate.FindByCreationStamp(tree, stamp, t.Slug)
	if err != nil {
		return queue.WorkCopy{}, fmt.Errorf("тикет в ветке записей: %w", err)
	}
	return readWorkCopy(tree, moved.Path, t.Slug)
}

func readWorkCopy(dir, path, slug string) (queue.WorkCopy, error) {
	body, err := os.ReadFile(path)
	if err != nil {
		return queue.WorkCopy{}, fmt.Errorf("тикет: %w", err)
	}
	journal, err := separateJournal(dir, slug, string(body))
	return queue.WorkCopy{Body: string(body), Journal: journal}, err
}

var journalLink = regexp.MustCompile(`[\w./-]*\bjournals/([\w.-]+)\.md`)

// separateJournal — текст отдельного журнала тикета, если тикет на него ссылается: sc2go ведёт записи мастера в
// docs/tasks-archive/journals/<slug>.md, в самом тикете их нет.
func separateJournal(dir, slug, body string) (string, error) {
	if !strings.Contains(body, "journals/"+slug+".md") { // выражение по всем тикетам sc2go занимало 1,5 с из 1,7
		return "", nil
	}
	for _, m := range journalLink.FindAllStringSubmatch(body, -1) {
		if m[1] != slug {
			continue
		}
		path := m[0]
		if !filepath.IsAbs(path) {
			path = filepath.Join(dir, path)
		}
		text, err := os.ReadFile(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return "", fmt.Errorf("журнал тикета: %w", err)
		}
		return string(text), nil
	}
	return "", nil
}
