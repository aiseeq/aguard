// Package pidfd открывает чужой процесс так, чтобы сигнал не достался новому процессу с тем же pid.
package pidfd

import (
	"errors"
	"fmt"

	"golang.org/x/sys/unix"

	"github.com/aiseeq/akit/v2/proc"
)

// ErrGone — процесса уже нет или pid занят другим процессом.
var ErrGone = errors.New("процесса уже нет")

// Open открывает pidfd процесса pid со временем старта start (поле 22 stat). pidfd держит именно этот процесс;
// сверка после открытия исключает гонку с переиспользованием.
func Open(procRoot string, pid int, start string) (int, error) {
	fd, err := unix.PidfdOpen(pid, 0)
	if errors.Is(err, unix.ESRCH) {
		return -1, ErrGone
	}
	if err != nil {
		return -1, fmt.Errorf("pidfd pid %d: %w", pid, err)
	}
	st, err := proc.ReadStat(procRoot, pid)
	switch {
	case err != nil && proc.Gone(err):
		err = ErrGone
	case err != nil:
		err = fmt.Errorf("stat pid %d: %w", pid, err)
	case st.Start != start:
		err = ErrGone
	default:
		return fd, nil
	}
	if cerr := unix.Close(fd); cerr != nil {
		err = errors.Join(err, fmt.Errorf("pidfd pid %d: %w", pid, cerr))
	}
	return -1, err
}
