package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/aiseeq/aguard/internal/config"
	"github.com/aiseeq/aguard/internal/disk"
	"github.com/aiseeq/aguard/internal/noatime"
	"github.com/aiseeq/aguard/internal/policy"
	"github.com/aiseeq/aguard/internal/tmpexport"
)

// Диск агентов на PC (tmp.pc_disk, тикет pc-agents-folder-size-1230): свободное место спрашивается вместе с /tmp, в том же
// вызове ssh. Письма два — «мало» и «срочно», каждое один раз, пока место не вернётся выше порога с запасом.

// pcDiskSizesWait — сколько PC считает размеры папок для письма: весь его ответ укладывается в tmpPCTimeout.
const pcDiskSizesWait = 45 * time.Second

// pcDiskWalks — сколько папок PC обходит сразу.
const pcDiskWalks = 8

// pcDiskListed — сколько папок письмо называет поимённо: в одной ~/.cache их больше сотни. Остальные — одной строкой.
const pcDiskListed = 20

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

// diskHeld — письмо этой ступени недавно не дошло. Более высокой отсрочка не касается: «срочно» не ждёт за «мало».
func (st *tmpPCState) diskHeld(level int, now time.Time) bool {
	return level <= st.DiskTried && now.Before(st.DiskRetry)
}

// pcDiskSizesBelow — при каком свободном месте сейчас уйдёт письмо, а с ним понадобятся размеры папок; 0 — не нужны.
func pcDiskSizesBelow(c *policy.PCDiskConfig, st *tmpPCState, now time.Time) int64 {
	switch {
	case st.DiskNoSizes:
		return 0
	case st.DiskTold < pcDiskLow && !st.diskHeld(pcDiskLow, now):
		return int64(c.Low)
	case st.DiskTold < pcDiskUrgent && !st.diskHeld(pcDiskUrgent, now):
		return int64(c.Urgent)
	}
	return 0
}

func pcDiskRequest(c *policy.PCDiskConfig, st *tmpPCState, now time.Time) *tmpexport.DiskRequest {
	if c.Path == "" {
		return nil
	}
	return &tmpexport.DiskRequest{Path: c.Path, Folders: c.Folders, SizesBelow: pcDiskSizesBelow(c, st, now)}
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
	a.log.Info(fmt.Sprintf("aguard tmp-pc: на %s свободно %s, занято %s", c.Path, policy.HumanBytes(d.Free), policy.HumanBytes(d.Used)))
	prev := *st
	told, due := pcDiskNext(c, st.DiskTold, d.Free)
	st.DiskTold = told
	if due == pcDiskFine {
		st.DiskTried, st.DiskRetry, st.DiskNoSizes = pcDiskFine, time.Time{}, false
	} else if !st.diskHeld(due, now) {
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
			st.DiskTold, st.DiskTried, st.DiskRetry, st.DiskNoSizes = due, pcDiskFine, time.Time{}, false
		} else {
			st.DiskTried, st.DiskRetry = due, now.Add(pcDiskRetry)
		}
	}
	if dry || prev.DiskTold == st.DiskTold && prev.DiskTried == st.DiskTried && prev.DiskNoSizes == st.DiskNoSizes && prev.DiskRetry.Equal(st.DiskRetry) {
		return nil
	}
	return a.saveTmpPCState(st)
}

func pcDiskMessage(c *policy.PCDiskConfig, host string, d *tmpexport.Disk, level int) string {
	var b strings.Builder
	limit := c.Low
	if level == pcDiskUrgent {
		limit = c.Urgent
		b.WriteString("Срочно: ")
	}
	fmt.Fprintf(&b, "на диске агентов %s:%s свободно %s, занято %s, порог %s. Когда место кончится, прогоны на PC встанут.\n",
		host, c.Path, policy.HumanBytes(d.Free), policy.HumanBytes(d.Used), policy.HumanBytes(int64(limit)))
	if d.FoldersErr != "" {
		fmt.Fprintf(&b, "Не прочитано: %s\n", d.FoldersErr)
	}
	if len(d.Folders) == 0 {
		b.WriteString("Размеры папок не посчитаны.\n")
	} else {
		b.WriteString("Объём файлов в папках (на диске они занимают меньше: сжатие и общие блоки не вычтены):\n")
		listed := d.Folders[:min(len(d.Folders), pcDiskListed)]
		for _, f := range listed {
			fmt.Fprintf(&b, "- %s — ", f.Path)
			if f.Err != "" {
				fmt.Fprintf(&b, "посчитана не вся (%s), успели ", f.Err)
			}
			b.WriteString(policy.HumanBytes(f.Bytes) + "\n")
		}
		if rest := d.Folders[len(listed):]; len(rest) > 0 {
			var sum int64
			partial := 0
			for _, f := range rest {
				sum += f.Bytes
				if f.Err != "" {
					partial++
				}
			}
			fmt.Fprintf(&b, "- остальные записи (%d) — %s", len(rest), policy.HumanBytes(sum))
			if partial > 0 {
				fmt.Fprintf(&b, ", из них посчитаны не целиком: %d", partial)
			}
			b.WriteString("\n")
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
	if d.Free, err = disk.Free(req.Path); err == nil {
		d.Used, err = disk.Used(req.Path)
	}
	if err != nil {
		d.Err = err.Error()
		return d
	}
	if d.Free < req.SizesBelow {
		d.Folders, err = folderSizes(ctx, req.Folders, pcDiskSizesWait)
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

// folderSizes — объём каждой записи первого уровня в roots; запись, которая сама есть в roots, показана своими детьми.
// Записи обходятся одновременно, но не больше pcDiskWalks: при обходе по очереди одна большая съела бы срок остальных. Недосчитанные
// стоят первыми: срока не хватает как раз самым большим. Ошибка — часть roots не прочитана, остальное посчитано.
func folderSizes(ctx context.Context, roots []string, limit time.Duration) ([]tmpexport.Folder, error) {
	var out []tmpexport.Folder
	var errs []error
	for _, root := range roots {
		dirs, err := noatime.ReadDir(root)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		for _, dir := range dirs {
			if path := filepath.Join(root, dir.Name()); !slices.Contains(roots, path) {
				out = append(out, tmpexport.Folder{Path: path})
			}
		}
	}
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	var wg sync.WaitGroup
	slots := make(chan struct{}, pcDiskWalks)
	for i := range out {
		slots <- struct{}{}
		wg.Go(func() {
			defer func() { <-slots }()
			measureFolder(ctx, &out[i], limit)
		})
	}
	wg.Wait()
	slices.SortFunc(out, func(x, y tmpexport.Folder) int {
		if (x.Err != "") != (y.Err != "") {
			if x.Err != "" {
				return -1
			}
			return 1
		}
		return cmp.Or(cmp.Compare(y.Bytes, x.Bytes), strings.Compare(x.Path, y.Path))
	})
	return out, errors.Join(errs...)
}

// measureFolder складывает блоки файлов f. Исчезнувшее за время обхода — не ошибка: на диске идут прогоны. Куда
// пользователя не пускают права (Docker, containerd, чужое в /var/tmp), те места досчитывает root.
func measureFolder(ctx context.Context, f *tmpexport.Folder, limit time.Duration) {
	var failed, refused error
	var denied []string
	keep := func(path string, err error) {
		switch {
		case errors.Is(err, fs.ErrPermission):
			denied, refused = append(denied, path), cmp.Or(refused, err)
		case failed == nil && !errors.Is(err, fs.ErrNotExist):
			failed = err
		}
	}
	err := noatime.WalkDir(f.Path, func(path string, entry fs.DirEntry, err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			keep(path, err)
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			keep(path, err)
			return nil
		}
		if stat, ok := info.Sys().(*syscall.Stat_t); ok {
			f.Bytes += stat.Blocks * 512
		}
		return nil
	})
	if err != nil {
		keep(f.Path, err)
	}
	if len(denied) > 0 && ctx.Err() == nil {
		size, err := rootSize(ctx, denied)
		f.Bytes += size
		if err != nil {
			err = fmt.Errorf("%w; %w", refused, err)
			if failed != nil {
				err = fmt.Errorf("%w; %w", failed, err)
			}
			failed = err
		}
	}
	switch {
	case errors.Is(err, context.DeadlineExceeded), errors.Is(failed, context.DeadlineExceeded):
		f.Err = "вышел срок " + limit.String()
	case failed != nil:
		f.Err = failed.Error()
	}
}

// rootSize — объём закрытых для пользователя мест через sudo du; с ошибкой — сколько успели. -x: в Docker смонтированы
// слои контейнеров, их файлы уже посчитаны там, где лежат. -S: каждая папка без вложенных, поэтому сумма строк верна и
// при обрыве. Срок держит timeout от root: снять процесс root сам aguard не может.
func rootSize(ctx context.Context, paths []string) (int64, error) {
	args := []string{"-n"}
	if deadline, ok := ctx.Deadline(); ok {
		left := time.Until(deadline)
		if left <= 0 {
			return 0, context.DeadlineExceeded
		}
		args = append(args, "timeout", strconv.FormatFloat(left.Seconds(), 'f', 3, 64))
	}
	args = append(args, "du", "-0xS", "-B1", "--")
	cmd := exec.CommandContext(ctx, "sudo", append(args, paths...)...)
	cmd.Env = append(cmd.Environ(), "LC_ALL=C")
	cmd.WaitDelay = time.Second
	var stdout, stderr strings.Builder
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	var sum int64
	for line := range strings.SplitSeq(stdout.String(), "\x00") {
		field, _, whole := strings.Cut(line, "\t")
		if !whole {
			continue // конец вывода или строка, на которой du оборвали
		}
		size, parseErr := strconv.ParseInt(field, 10, 64)
		if parseErr != nil {
			return sum, fmt.Errorf("sudo du: строка %q: %w", line, parseErr)
		}
		sum += size
	}
	switch {
	case ctx.Err() != nil:
		return sum, ctx.Err()
	case err != nil && !onlyVanished(stderr.String()):
		return sum, fmt.Errorf("sudo du: %w: %s", err, strings.TrimSpace(stderr.String()))
	case err == nil && stdout.Len() == 0: // пустая папка — это строка с нулём
		return 0, errors.New("sudo du: пустой ответ")
	}
	return sum, nil
}

// onlyVanished — du жаловался только на файлы, исчезнувшие за время обхода: итог он всё равно напечатал.
func onlyVanished(stderr string) bool {
	lines := strings.Split(strings.TrimSpace(stderr), "\n")
	return !slices.ContainsFunc(lines, func(line string) bool { return !strings.HasSuffix(line, ": No such file or directory") })
}
