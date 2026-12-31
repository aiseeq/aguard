package selinux

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/aiseeq/akit/v2/proc"
	"golang.org/x/sys/unix"

	"github.com/aiseeq/aguard/internal/pidfd"
	"github.com/aiseeq/aguard/internal/policy"
)

const (
	// askGrace — сколько ждать выхода worker после SIGTERM. Столько же он сам отводит на остановку (unitStopGrace в llmark):
	// за это время он завершает codex и убирает задание на PC, а остановка scope раньше срока убила бы и ssh этой уборки.
	askGrace = 90 * time.Second
	askPoll  = 50 * time.Millisecond
)

// AskScope — scope worker-io-<pid>, в котором идёт задание worker ask, run --fg или continue --fg.
type AskScope struct {
	Unit  string
	Procs func() ([]int, error)       // процессы scope; его уже нет — пусто
	Stop  func(context.Context) error // остановка scope целиком
	Grace time.Duration               // 0 — askGrace
}

// StopAsk снимает задание целиком; nil — в scope не осталось процессов. `worker stop` такие задания не берёт: своего unit
// у них нет. Сначала SIGTERM процессу worker, чтобы он сам закончил задание. Одного сигнала мало: при --fg worker
// выходит, не завершая codex, поэтому оставшееся останавливает systemd вместе со scope. at — время отказа: worker моложе
// его начал уже другое задание с тем же pid, а прежнего нет.
func (f *Finder) StopAsk(ctx context.Context, s AskScope, at time.Time) error {
	procs, err := s.Procs()
	if err != nil || len(procs) == 0 {
		return err
	}
	if pid := policy.WorkerScopePid(s.Unit); slices.Contains(procs, pid) {
		if other, err := f.endWorker(ctx, pid, at, s.Grace); err != nil || other {
			return err
		}
		if procs, err = s.Procs(); err != nil || len(procs) == 0 {
			return err
		}
	}
	stopErr := s.Stop(ctx)
	procs, err = s.Procs()
	if err != nil {
		return errors.Join(stopErr, err)
	}
	if len(procs) > 0 {
		return errors.Join(stopErr, fmt.Errorf("в %s остались процессы: pid %v", s.Unit, procs))
	}
	return nil // не вышла команда, но останавливать уже нечего
}

// endWorker просит worker закончить задание и ждёт его выхода. Не вышел к сроку — дальше дело scope.
// other — под этим pid идёт уже другое задание, его не трогаем.
func (f *Finder) endWorker(ctx context.Context, pid int, at time.Time, grace time.Duration) (other bool, err error) {
	st, err := proc.ReadStat(f.Root, pid)
	if proc.Gone(err) || err == nil && (st.Ended() || st.Comm != "worker") { // worker вышел, pid в scope занял другой
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("stat pid %d: %w", pid, err)
	}
	born, err := f.born(st.Start)
	if err != nil {
		return false, err
	}
	if born.After(at.Add(bornSlack)) {
		return true, nil
	}
	p := Process{PID: pid, Start: st.Start}
	fd, err := f.pin(p)
	if errors.Is(err, pidfd.ErrGone) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer func() { _ = unix.Close(fd) }()
	if err := f.send(p, fd, unix.SIGTERM); err != nil {
		return false, err
	}
	if grace <= 0 {
		grace = askGrace
	}
	for deadline := time.Now().Add(grace); time.Now().Before(deadline); {
		if alive, err := f.alive(p); err != nil || !alive {
			return false, err
		}
		select {
		case <-ctx.Done():
			return false, fmt.Errorf("ожидание выхода worker (pid %d): %w", pid, ctx.Err())
		case <-time.After(askPoll):
		}
	}
	return false, nil
}
