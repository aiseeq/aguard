package track

import (
	"time"

	"golang.org/x/sys/unix"
)

// Past — процесс из таблицы proc connector: после выхода его нет в /proc, а запись живёт ещё две минуты.
type Past struct {
	Ppid       int    // после выхода — родитель на момент выхода
	Comm, Args string // пусто — неизвестны
	Born       time.Time
	Exited     time.Time // ноль — события выхода ещё не было
}

// Past — запись о pid. Нет слежения или записи — false. Времена — часы ядра, а не время чтения события: по ним
// видно, тот ли процесс занимал pid в нужный момент. Born ноль — запуска слежение не видело.
func (s *SharedTombs) Past(pid int) (Past, bool) {
	s.mu.Lock()
	table := s.table
	s.mu.Unlock()
	if table == nil {
		return Past{}, false
	}
	x, ok := table.lookup(pid)
	if !ok {
		return Past{}, false
	}
	p := Past{Ppid: x.ppid, Born: kernelTime(x.bornNS), Exited: kernelTime(x.exitNS)}
	if !x.unread {
		p.Comm, p.Args = x.comm, x.args
	}
	return p, true
}

// kernelTime переводит время события (CLOCK_MONOTONIC) в обычное. Сон машины между событием и вызовом делает ответ
// позже настоящего.
func kernelTime(ns uint64) time.Time {
	var ts unix.Timespec
	now := time.Now()
	if ns == 0 || unix.ClockGettime(unix.CLOCK_MONOTONIC, &ts) != nil {
		return time.Time{}
	}
	return now.Add(-time.Duration(ts.Nano() - int64(ns)))
}
