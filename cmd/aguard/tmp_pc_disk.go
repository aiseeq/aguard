package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/aiseeq/aguard/internal/config"
	"github.com/aiseeq/aguard/internal/noatime"
	"github.com/aiseeq/aguard/internal/policy"
	"github.com/aiseeq/aguard/internal/tmpexport"
)

// Диск агентов на PC (tmp.pc_disk, тикет pc-agents-folder-size-1230): свободное место спрашивается вместе с /tmp, в том же
// вызове ssh. Письма два — «мало» и «срочно», каждое один раз, пока место не вернётся выше порога с запасом.

// pcDiskSizesWait — сколько PC считает размеры папок для письма: весь его ответ укладывается в tmpPCTimeout.
const pcDiskSizesWait = 45 * time.Second

// pcDiskRearm — запас над порогом, после которого письмо снова возможно: колебание у порога писем не даёт.
const pcDiskRearm = 5 << 30

// pcDiskRetry — письмо не дошло (адресатов нет, идёт тишина) — повтор через столько: ради каждого PC обходит папки.
const pcDiskRetry = time.Hour

// Ступени письма о месте на диске агентов.
const (
	pcDiskFine = iota
	pcDiskLow
	pcDiskUrgent
)

// pcDiskNext — отметка told после замера free и ступень, о которой пора написать (pcDiskFine — писать не о чем).
func pcDiskNext(c *policy.PCDiskConfig, told int, free int64) (kept, due int) {
	if told == pcDiskUrgent && free >= int64(c.Urgent)+pcDiskRearm {
		told = pcDiskLow
	}
	if told != pcDiskFine && free >= int64(c.Low)+pcDiskRearm {
		told = pcDiskFine
	}
	level := pcDiskFine
	switch {
	case free < int64(c.Urgent):
		level = pcDiskUrgent
	case free < int64(c.Low):
		level = pcDiskLow
	}
	if level > told {
		return told, level
	}
	return told, pcDiskFine
}

// pcDiskSizesBelow — при каком свободном месте понадобится письмо, а с ним и размеры папок; 0 — письма не будет.
func pcDiskSizesBelow(c *policy.PCDiskConfig, told int) int64 {
	switch told {
	case pcDiskFine:
		return int64(c.Low)
	case pcDiskLow:
		return int64(c.Urgent)
	}
	return 0
}

func pcDiskRequest(c *policy.PCDiskConfig, st *tmpPCState, now time.Time) *tmpexport.DiskRequest {
	if c.Path == "" {
		return nil
	}
	req := &tmpexport.DiskRequest{Path: c.Path, Folders: c.Folders}
	if !now.Before(st.DiskRetry) {
		req.SizesBelow = pcDiskSizesBelow(c, st.DiskTold)
	}
	return req
}

// pcDiskProblem — почему о месте ничего не известно; пусто — замер есть. Нет ответа на вопрос — тоже сбой: aguard на PC
// может быть старее ноутбука.
func pcDiskProblem(c *policy.PCDiskConfig, d *tmpexport.Disk) string {
	switch {
	case c.Path == "":
		return ""
	case d == nil:
		return "место на " + c.Path + " неизвестно: aguard на PC на этот вопрос не ответил"
	case d.Err != "":
		return "место на " + c.Path + " неизвестно: " + d.Err
	}
	return ""
}

// tmpPCDisk пишет о месте на диске агентов и сохраняет ступень. Негодный снимок /tmp этому не мешает.
func (a *app) tmpPCDisk(all *config.Config, d *tmpexport.Disk, st *tmpPCState, now time.Time, dry bool) error {
	c := &all.Tmp.PCDisk
	if c.Path == "" || pcDiskProblem(c, d) != "" {
		return nil
	}
	a.log.Info(fmt.Sprintf("aguard tmp-pc: на %s свободно %s из %s", c.Path, policy.HumanBytes(d.Free), policy.HumanBytes(d.Total)))
	told, due := pcDiskNext(c, st.DiskTold, d.Free)
	retry := st.DiskRetry
	if due == pcDiskFine {
		retry = time.Time{}
	} else if !now.Before(retry) {
		msg := pcDiskMessage(c, all.Tmp.PC, d, due)
		if dry {
			if _, err := fmt.Fprintln(a.out, msg); err != nil {
				return fmt.Errorf("вывод: %w", err)
			}
			return nil
		}
		route := all.Disk
		route.FreeTell = []string{c.Tell}
		if a.diskFreeLetter(&route, all.Tmp.Mode == policy.ModeAlert, "pc_free", "tmp.pc_low_free", msg, d.Free) {
			told, retry = due, time.Time{}
		} else {
			retry = now.Add(pcDiskRetry)
		}
	}
	if dry || told == st.DiskTold && retry.Equal(st.DiskRetry) {
		return nil
	}
	st.DiskTold, st.DiskRetry = told, retry
	return a.saveTmpPCState(st)
}

func pcDiskMessage(c *policy.PCDiskConfig, host string, d *tmpexport.Disk, level int) string {
	var b strings.Builder
	limit := c.Low
	if level == pcDiskUrgent {
		limit = c.Urgent
		b.WriteString("Срочно: ")
	}
	fmt.Fprintf(&b, "на диске агентов %s:%s свободно %s из %s, порог %s. Когда место кончится, прогоны на PC встанут.\n",
		host, c.Path, policy.HumanBytes(d.Free), policy.HumanBytes(d.Total), policy.HumanBytes(int64(limit)))
	switch {
	case d.FoldersErr != "":
		fmt.Fprintf(&b, "Размеры папок в %s не прочитаны: %s\n", c.Folders, d.FoldersErr)
	case len(d.Folders) == 0:
		fmt.Fprintf(&b, "В %s ничего нет.\n", c.Folders)
	default:
		fmt.Fprintf(&b, "Что занимает место в %s:\n", c.Folders)
		for _, f := range d.Folders {
			size := policy.HumanBytes(f.Bytes)
			if f.Err != "" {
				size = "не меньше " + size + " (посчитано не всё: " + f.Err + ")"
			}
			fmt.Fprintf(&b, "- %s — %s\n", f.Name, size)
		}
	}
	b.WriteString("Сторож ничего не удаляет: освободите место или увеличьте диск.")
	return b.String()
}

// exportDisk — сторона PC: место на диске, а для письма и размеры папок. Несмонтированный диск — сбой: иначе за него
// сошёл бы диск, на котором лежит пустая точка монтирования.
func (a *app) exportDisk(ctx context.Context, req *tmpexport.DiskRequest) *tmpexport.Disk {
	d := &tmpexport.Disk{}
	mounted := a.isMount
	if mounted == nil {
		mounted = isMountPoint
	}
	ok, err := mounted(req.Path)
	if err != nil {
		d.Err = err.Error()
		return d
	}
	if !ok {
		d.Err = "диск не смонтирован"
		return d
	}
	var fs syscall.Statfs_t
	if err := syscall.Statfs(req.Path, &fs); err != nil {
		d.Err = fmt.Sprintf("statfs %s: %v", req.Path, err)
		return d
	}
	block := int64(fs.Bsize)
	d.Free, d.Total = int64(fs.Bavail)*block, int64(fs.Blocks)*block
	if d.Free < req.SizesBelow {
		folders, err := folderSizes(ctx, req.Folders, pcDiskSizesWait)
		d.Folders = folders
		if err != nil {
			d.FoldersErr = err.Error()
		}
	}
	return d
}

// isMountPoint — у точки монтирования номер устройства не тот, что у папки, где она лежит.
func isMountPoint(path string) (bool, error) {
	var self, parent syscall.Stat_t
	if err := syscall.Stat(path, &self); err != nil {
		return false, fmt.Errorf("stat %s: %w", path, err)
	}
	if err := syscall.Stat(filepath.Dir(path), &parent); err != nil {
		return false, fmt.Errorf("stat %s: %w", filepath.Dir(path), err)
	}
	return self.Dev != parent.Dev, nil
}

// folderSizes — занятое место каждой записи первого уровня, большие первыми. Записи обходятся одновременно: их единицы,
// а при обходе по очереди одна большая съела бы срок остальных. Срок вышел — у записи посчитанное к нему и Err.
func folderSizes(ctx context.Context, root string, limit time.Duration) ([]tmpexport.Folder, error) {
	dirs, err := noatime.ReadDir(root)
	if err != nil {
		return nil, fmt.Errorf("прочитать %s: %w", root, err)
	}
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	out := make([]tmpexport.Folder, len(dirs))
	var wg sync.WaitGroup
	for i, dir := range dirs {
		wg.Go(func() {
			seen := 0
			walk := varTmpWalk{ctx: ctx, path: filepath.Join(root, dir.Name()), seen: &seen}
			err := noatime.WalkDir(walk.path, walk.visit)
			if err == nil {
				err = walk.entryErr
			}
			out[i] = tmpexport.Folder{Name: dir.Name(), Bytes: walk.bytes}
			switch {
			case ctx.Err() != nil && err != nil:
				out[i].Err = "вышел срок " + limit.String()
			case err != nil && !os.IsNotExist(err):
				out[i].Err = err.Error()
			}
		})
	}
	wg.Wait()
	slices.SortFunc(out, func(x, y tmpexport.Folder) int {
		if x.Bytes != y.Bytes {
			if x.Bytes > y.Bytes {
				return -1
			}
			return 1
		}
		return strings.Compare(x.Name, y.Name)
	})
	return out, nil
}
