package codexwatch

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

type pick struct {
	Rule     string
	Accounts []struct{ Name, Reason, Status string }
}

func (p pick) why() string {
	var parts []string
	// После двоеточия идут меняющиеся темп, остаток и дата сброса.
	rule, _, _ := strings.Cut(p.Rule, "; ")
	rule, _, _ = strings.Cut(rule, ":")
	if rule != "" {
		parts = append(parts, rule)
	}
	for _, a := range p.Accounts {
		// Причина выбора часто записана у отклонённой учётки.
		if a.Reason != "" {
			reason := a.Reason
			if strings.HasPrefix(reason, shortKey) {
				reason = shortKey
			}
			parts = append(parts, a.Name+" — "+reason)
		} else if a.Status != "" && a.Status != "годна" {
			parts = append(parts, a.Name+" — "+a.Status)
		}
	}
	return strings.Join(parts, ", ")
}

func validAccount(name string) bool { return name == "work" || name == "personal" }

type job struct {
	Created time.Time
	Account string
	Pick    pick   `json:"account_pick"`
	Parent  string `json:"escalated_from"`
}

func readJob(dir, name string) (job, error) {
	var j job
	b, err := os.ReadFile(filepath.Join(dir, name, "job.json"))
	if err != nil {
		return j, err
	}
	if err = json.Unmarshal(b, &j); err != nil {
		return j, err
	}
	if j.Account == "" {
		j.Account = "work" // так worker записывает рабочую учётку в старых задачах
	}
	if j.Created.IsZero() || !validAccount(j.Account) {
		return j, errors.New("нет времени или учётки worker")
	}
	return j, nil
}

// workerLaunch — выбор учётки задачи и закончена ли она.
func workerLaunch(dir, name string) (Launch, bool, error) {
	j, err := readJob(dir, name)
	if err != nil {
		return Launch{}, false, err
	}
	if j.Parent != "" && j.Pick.why() == "" && filepath.IsLocal(j.Parent) && filepath.Base(j.Parent) == j.Parent {
		if parent, err := readJob(dir, j.Parent); err == nil {
			j.Pick = parent.Pick
		}
	}
	x := Launch{At: j.Created, Account: j.Account, Tool: "worker", Why: j.Pick.why(), KeyFailure: j.Pick.keyFailure(j.Account)}
	var status struct{ Ended time.Time }
	// Нет статуса или он бит — задача считается незаконченной.
	if b, err := os.ReadFile(filepath.Join(dir, name, "status.json")); err == nil && json.Unmarshal(b, &status) == nil && !status.Ended.IsZero() {
		x.End = status.Ended
		return x, true, nil
	}
	// Умершая задача навсегда остаётся без ended, а ждущая очереди не тратит:
	// расход объясняет только свежая запись в журнале попытки.
	x.End = j.Created
	paths, _ := filepath.Glob(filepath.Join(dir, name, "att*.jsonl"))
	for _, path := range paths {
		if fi, err := os.Stat(path); err == nil && fi.ModTime().After(x.End) {
			x.End = fi.ModTime()
		}
	}
	return x, false, nil
}

// quiet — в каталоге давно ничего не менялось: битая запись не сообщает о нынешнем окне.
func quiet(path string, now time.Time) bool {
	fi, err := os.Stat(path)
	return err == nil && fi.ModTime().Before(now.Add(-explainWindow))
}

// Один inotify на сам каталог worker. Устанавливаем до первого списка,
// чтобы не пропустить mkdir между чтением списка и началом наблюдения.
type workers struct {
	fd    int
	live  map[string]bool
	known map[string]Launch
}

func (w *workers) close() {
	if w.live != nil {
		unix.Close(w.fd)
		*w = workers{}
	}
}

func (w *workers) start(dir string, now time.Time) error {
	fd, err := unix.InotifyInit1(unix.IN_NONBLOCK | unix.IN_CLOEXEC)
	if err != nil {
		return err
	}
	w.fd, w.live = fd, make(map[string]bool)
	if _, err := unix.InotifyAddWatch(fd, dir, unix.IN_CREATE|unix.IN_MOVED_TO|unix.IN_MOVE_SELF|unix.IN_DELETE_SELF); err != nil {
		return err
	}
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer f.Close()
	names, err := f.Readdirnames(-1)
	if err != nil {
		return err
	}
	w.known = make(map[string]Launch)
	for _, name := range names {
		w.add(name, now)
	}
	return nil
}

func (w *workers) add(name string, now time.Time) {
	if len(name) < 6 || name[4] != '-' {
		return
	}
	from := now.Add(-72 * time.Hour)
	for day := now; ; day = day.AddDate(0, 0, -1) {
		oldest := day.YearDay() == from.YearDay()
		if name[:4] == day.Format("0102") {
			if !oldest || len(name) < 9 || name[5:9] >= from.Format("1504") {
				w.live[name] = true
			}
			return
		}
		if oldest {
			return
		}
	}
}

func (w *workers) changes(now time.Time) error {
	var buf [32768]byte
	for {
		n, err := unix.Read(w.fd, buf[:])
		if err == unix.EAGAIN {
			return nil
		}
		if err == unix.EINTR {
			continue
		}
		if err != nil {
			return err
		}
		for data := buf[:n]; len(data) >= unix.SizeofInotifyEvent; {
			mask := binary.NativeEndian.Uint32(data[4:])
			size := unix.SizeofInotifyEvent + int(binary.NativeEndian.Uint32(data[12:]))
			if mask&(unix.IN_Q_OVERFLOW|unix.IN_IGNORED|unix.IN_MOVE_SELF|unix.IN_DELETE_SELF) != 0 {
				return errors.New("потеряны события каталога worker")
			}
			if mask&unix.IN_ISDIR != 0 {
				w.add(string(bytes.TrimRight(data[unix.SizeofInotifyEvent:size], "\x00")), now)
			}
			data = data[size:]
		}
	}
}

func (w *workers) read(dir string, now time.Time) ([]Launch, error) {
	var err error
	if w.live == nil {
		err = w.start(dir, now)
	} else {
		err = w.changes(now)
	}
	if err != nil {
		w.close()
		return nil, err
	}
	for name := range w.live {
		x, ended, e := workerLaunch(dir, name)
		if e != nil {
			// До job.json worker может отказаться от запуска и удалить каталог.
			// Не держим такую запись в очереди чтения до перезапуска демона.
			if errors.Is(e, os.ErrNotExist) {
				if _, statErr := os.Stat(filepath.Join(dir, name)); errors.Is(statErr, os.ErrNotExist) {
					delete(w.live, name)
					if last, ok := w.known[name]; ok {
						last.End = now
						w.known[name] = last
					}
				}
			}
			// mkdir виден раньше job.json. Повторим на следующем шаге.
			if err == nil && !quiet(filepath.Join(dir, name), now) {
				err = fmt.Errorf("worker %s: %w", name, e)
			}
			continue
		}
		if ended {
			delete(w.live, name)
		}
		w.known[name] = x
	}
	var out []Launch
	for name, x := range w.known {
		if x.End.Before(now.Add(-explainWindow)) {
			delete(w.known, name)
			continue
		}
		out = append(out, x)
	}
	return out, err
}
