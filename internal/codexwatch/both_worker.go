package codexwatch

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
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

// workerLaunch — выбор учётки задачи и время записи status.json, если она закончена.
func workerLaunch(dir, name string) (x Launch, done time.Time, err error) {
	j, err := readJob(dir, name)
	if err != nil {
		return x, done, err
	}
	if j.Parent != "" && j.Pick.why() == "" && filepath.IsLocal(j.Parent) && filepath.Base(j.Parent) == j.Parent {
		if parent, err := readJob(dir, j.Parent); err == nil {
			j.Pick = parent.Pick
		}
	}
	x = Launch{At: j.Created, Account: j.Account, Tool: "worker", Why: j.Pick.why(), KeyFailure: j.Pick.keyFailure(j.Account)}
	var status struct{ Ended time.Time }
	// Время берём до чтения: запись посреди него даст ещё одно чтение, а не пропуск.
	written, err := statusTime(dir, name)
	if err != nil {
		return x, done, err
	}
	// Нет статуса или он бит — задача считается незаконченной.
	if b, err := os.ReadFile(filepath.Join(dir, name, "status.json")); err == nil && json.Unmarshal(b, &status) == nil && !status.Ended.IsZero() {
		x.End = status.Ended
		return x, written, nil
	}
	// Умершая задача навсегда остаётся без ended, а ждущая очереди не тратит:
	// расход объясняет только свежая запись в журнале попытки.
	x.End = j.Created
	paths, err := filepath.Glob(filepath.Join(dir, name, "att*.jsonl"))
	if err != nil {
		return x, done, err
	}
	for _, path := range paths {
		if fi, err := os.Stat(path); err == nil && fi.ModTime().After(x.End) {
			x.End = fi.ModTime()
		}
	}
	return x, done, nil
}

// statusTime — время записи status.json; файла нет — ноль.
func statusTime(dir, name string) (time.Time, error) {
	fi, err := os.Stat(filepath.Join(dir, name, "status.json"))
	if errors.Is(err, os.ErrNotExist) {
		return time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, fmt.Errorf("время status.json: %w", err)
	}
	return fi.ModTime(), nil
}

// quiet — в каталоге давно ничего не менялось: битая запись не сообщает о нынешнем окне.
func quiet(path string, now time.Time) bool {
	fi, err := os.Stat(path)
	return err == nil && fi.ModTime().Before(now.Add(-explainWindow))
}

// Один inotify на сам каталог worker. Устанавливаем до первого списка,
// чтобы не пропустить mkdir между чтением списка и началом наблюдения.
type workers struct {
	fd      int
	started bool
	// live — задачи последних трёх суток. У законченной — время её status.json: worker continue
	// перепишет его, и задачу прочтём снова. Ноль — читать на каждом шаге.
	live  map[string]time.Time
	known map[string]Launch
}

func (w *workers) close() {
	if w.started {
		unix.Close(w.fd)
		*w = workers{}
	}
}

func (w *workers) start(dir string, now time.Time) error {
	fd, err := unix.InotifyInit1(unix.IN_NONBLOCK | unix.IN_CLOEXEC)
	if err != nil {
		return err
	}
	w.fd, w.started, w.live = fd, true, make(map[string]time.Time)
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
	if recentJob(name, now) {
		w.live[name] = time.Time{}
	}
}

// recentJob — папка MMDD-HHMM-… создана за последние трое суток.
func recentJob(name string, now time.Time) bool {
	if len(name) < 6 || name[4] != '-' {
		return false
	}
	from := now.Add(-72 * time.Hour)
	for day := now; ; day = day.AddDate(0, 0, -1) {
		oldest := day.YearDay() == from.YearDay()
		if name[:4] == day.Format("0102") {
			return !oldest || len(name) < 9 || name[5:9] >= from.Format("1504")
		}
		if oldest {
			return false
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
	if !w.started {
		err = w.start(dir, now)
	} else {
		err = w.changes(now)
	}
	if err != nil {
		w.close()
		return nil, err
	}
	for name := range w.live {
		if e := w.refresh(dir, name, now); e != nil && err == nil {
			err = fmt.Errorf("worker %s: %w", name, e)
		}
	}
	for name, x := range w.known {
		if x.End.Before(now.Add(-explainWindow)) && x.At.Before(now.Add(-slowWindow)) {
			delete(w.known, name)
		}
	}
	for name := range w.live {
		if _, ok := w.known[name]; !ok && !recentJob(name, now) {
			delete(w.live, name)
		}
	}
	return slices.SortedFunc(maps.Values(w.known), func(a, b Launch) int { return a.At.Compare(b.At) }), err
}

// refresh перечитывает задачу, если она не закончена или её status.json изменился.
func (w *workers) refresh(dir, name string, now time.Time) error {
	before := w.live[name]
	if !before.IsZero() {
		if at, err := statusTime(dir, name); err != nil || at.Equal(before) {
			return err
		}
	}
	x, done, err := workerLaunch(dir, name)
	if err == nil {
		w.live[name], w.known[name] = done, x
		return nil
	}
	// До job.json worker может отказаться от запуска и удалить каталог.
	// Не держим такую запись в очереди чтения до перезапуска демона.
	path := filepath.Join(dir, name)
	if _, statErr := os.Stat(path); errors.Is(statErr, os.ErrNotExist) {
		delete(w.live, name)
		if !before.IsZero() {
			return nil // законченную убрал сам worker
		}
		if last, ok := w.known[name]; ok {
			last.End = now
			w.known[name] = last
		}
	}
	// mkdir виден раньше job.json. Повторим на следующем шаге.
	if quiet(path, now) {
		return nil
	}
	return err
}
