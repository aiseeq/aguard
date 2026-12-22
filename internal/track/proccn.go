package track

import (
	"cmp"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"runtime/debug"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"
)

// Netlink proc connector (CONFIG_PROC_EVENTS): fork/exec/exit всех процессов.
// Держим «надгробия» — ppid, comm, argv, uid — ещё минуту-две после
// выхода, чтобы создатель-однодневка (mktemp, sh -c), умерший до разбора его
// события fanotify, всё равно получил цепочку предков.

type tomb struct {
	ppid       int
	comm, args string
	uid        int
	exited     time.Time
	seen       time.Time // когда завели запись: без события выхода её снимает проверка /proc
	// bornNS, exitNS — время событий fork и exit по CLOCK_MONOTONIC ядра; ноль — события не было
	bornNS, exitNS uint64
	unread         bool // exec был, но /proc прочитать не успели: comm и args — от прежней программы
}

// Tombs — таблица процессов из proc connector.
type Tombs struct {
	mu           sync.Mutex
	m            map[int]*tomb
	keep         time.Duration
	overrun      atomic.Int64
	connFailures atomic.Int64
	// lastFailWarn — последний WARN об ошибке проверки /proc: постоянная ошибка — строка раз в час, не каждые 30 с
	lastFailWarn time.Time
	log          *slog.Logger
	// gone — процесса нет в /proc; запись без события выхода старше keep без процесса получает выход сейчас
	gone func(pid int) (bool, error)
}

func newTombs(keep time.Duration, lg *slog.Logger) *Tombs {
	return &Tombs{m: map[int]*tomb{}, keep: keep, log: lg, gone: procGone}
}

// procGone — нет ли процесса в /proc; ошибка, кроме «нет такого», — не ответ.
func procGone(pid int) (bool, error) {
	_, err := os.Stat("/proc/" + strconv.Itoa(pid))
	if err == nil {
		return false, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return true, nil
	}
	return false, err
}

// size — записей всего и без события выхода (для часовой сводки).
func (t *Tombs) size() (total, open int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, x := range t.m {
		if x.exited.IsZero() {
			open++
		}
	}
	return len(t.m), open
}

func (t *Tombs) lookup(pid int) (tomb, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	x, ok := t.m[pid]
	if !ok {
		return tomb{}, false
	}
	return *x, true
}

const (
	procEvNone = 0
	procEvFork = 0x1
	procEvExec = 0x2
	procEvExit = 0x80000000

	// expireEvery — как часто чистить надгробия старше keep.
	expireEvery = 30 * time.Second
)

// Offsets in a connector datagram: nlmsghdr (16 bytes), cn_msg (20), then proc_event with its data 16 bytes further.
const (
	offWhat      = 16 + 20
	offPID       = offWhat + 16
	offTGID      = offPID + 4
	offChildPID  = offPID + 8
	offChildTGID = offPID + 12
)

// Проверяется первое сообщение: cn_netlink_send шлёт каждое событие отдельной датаграммой (замер: 10 783 из 10 783).
// connectorFilterProgram builds a cBPF filter for process-level events.
func connectorFilterProgram() []unix.SockFilter {
	nativeWord := func(v uint32) uint32 {
		return binary.BigEndian.Uint32(binary.NativeEndian.AppendUint32(nil, v))
	}
	return []unix.SockFilter{
		{Code: unix.BPF_LD | unix.BPF_W | unix.BPF_ABS, K: offWhat},
		{Code: unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K, Jt: 12, K: nativeWord(procEvNone)},
		{Code: unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K, Jt: 11, K: nativeWord(procEvExec)},
		{Code: unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K, Jf: 4, K: nativeWord(procEvFork)},
		{Code: unix.BPF_LD | unix.BPF_W | unix.BPF_ABS, K: offChildPID},
		{Code: unix.BPF_MISC | unix.BPF_TAX},
		{Code: unix.BPF_LD | unix.BPF_W | unix.BPF_ABS, K: offChildTGID},
		{Code: unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_X, Jt: 6},
		{Code: unix.BPF_LD | unix.BPF_W | unix.BPF_ABS, K: offWhat},
		{Code: unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K, Jf: 5, K: nativeWord(procEvExit)},
		{Code: unix.BPF_LD | unix.BPF_W | unix.BPF_ABS, K: offPID},
		{Code: unix.BPF_MISC | unix.BPF_TAX},
		{Code: unix.BPF_LD | unix.BPF_W | unix.BPF_ABS, K: offTGID},
		{Code: unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_X, Jf: 1},
		{Code: unix.BPF_RET | unix.BPF_K, K: 0xffffffff},
		{Code: unix.BPF_RET | unix.BPF_K, K: 0},
	}
}

// FilterConnector attaches a filter that keeps only events Tombs.handle can use.
func FilterConnector(fd int, lg *slog.Logger) {
	filters := connectorFilterProgram()
	prog := unix.SockFprog{Len: uint16(len(filters)), Filter: &filters[0]}
	if err := unix.SetsockoptSockFprog(fd, unix.SOL_SOCKET, unix.SO_ATTACH_FILTER, &prog); err != nil {
		lg.Warn("aguard слежение: proc connector, SO_ATTACH_FILTER не установлен; работа без фильтра", "err", err)
	}
}

// listen разбирает события уже подписанного сокета (его открывает помощник), пока файл не закрыт.
func (t *Tombs) listen(conn *os.File, done <-chan struct{}) {
	go t.expire(done)
	go t.recvLoop(conn)
}

func (t *Tombs) recvLoop(conn *os.File) {
	buf := make([]byte, 64<<10)
	for {
		if !t.recvOnce(conn, buf) {
			return
		}
	}
}

// readConnector returns on a broken socket so the shared supervisor can reopen it.
func (t *Tombs) readConnector(conn io.Reader) (received bool, err error) {
	buf := make([]byte, 64<<10)
	for {
		n, err := conn.Read(buf)
		if errors.Is(err, unix.ENOBUFS) {
			t.overrun.Add(1)
			continue
		}
		if err != nil {
			return received, fmt.Errorf("чтение proc connector: %w", err)
		}
		received = true
		t.sharedMessages(buf[:n])
	}
}

func (t *Tombs) sharedMessages(data []byte) {
	defer recovered(t.log, "разбор proc connector")
	t.messages(data)
}

// recvOnce читает и разбирает одну датаграмму; паника в разборе пишется в
// лог, и цикл чтения продолжается.
func (t *Tombs) recvOnce(conn *os.File, buf []byte) (more bool) {
	more = true
	defer recovered(t.log, "разбор proc connector")
	n, err := conn.Read(buf)
	switch {
	case err == nil:
	case errors.Is(err, os.ErrClosed):
		return false
	case errors.Is(err, unix.ENOBUFS):
		t.overrun.Add(1) // события потеряны: число идёт в часовую сводку
		return true
	default:
		t.log.Warn("aguard слежение: proc connector, чтение", "err", err)
		return true
	}
	t.messages(buf[:n])
	return true
}

func (t *Tombs) expire(done <-chan struct{}) {
	tick := time.NewTicker(expireEvery)
	defer tick.Stop()
	for {
		select {
		case <-done:
			return
		case <-tick.C:
			t.expireOnce()
		}
	}
}

// expireOnce снимает записи, вышедшие раньше keep. Запись без события выхода
// (процесс в чужом пространстве имён, событие потеряно) старше keep, чьего
// процесса нет в /proc, получает выход сейчас и живёт ещё keep, как
// обычная: запоздалое событие fanotify ещё найдёт создателя. /proc
// проверяется без мьютекса — connector и lookup не ждут обхода.
func (t *Tombs) expireOnce() {
	defer recovered(t.log, "чистка надгробий")
	now := time.Now()
	t.mu.Lock()
	open := map[int]time.Time{}
	for pid, x := range t.m {
		if !x.exited.IsZero() && now.Sub(x.exited) > t.keep {
			delete(t.m, pid)
			continue
		}
		if x.exited.IsZero() && now.Sub(x.seen) > t.keep {
			open[pid] = x.seen
		}
	}
	t.mu.Unlock()
	var gone []int
	var failed int
	var firstErr error
	for pid := range open {
		g, err := t.gone(pid)
		if err != nil {
			failed++
			firstErr = cmp.Or(firstErr, err)
			continue
		}
		if g {
			gone = append(gone, pid)
		}
	}
	if failed > 0 && time.Since(t.lastFailWarn) >= time.Hour {
		t.lastFailWarn = time.Now()
		t.log.Warn("aguard слежение: проверка процесса надгробия не удалась, запись оставлена", "записей", failed, "err", firstErr)
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	marked := time.Now() // keep — от пометки, не от начала обхода
	for _, pid := range gone {
		// та же запись: за время проверки pid мог уйти новому процессу (fork — новая запись, exec — новый seen)
		if x := t.m[pid]; x != nil && x.exited.IsZero() && x.seen.Equal(open[pid]) {
			x.exited = marked
		}
	}
}

// recovered — отложенный recover фоновой горутины: паника пишется в лог со
// стеком, а не роняет сторож.
func recovered(lg *slog.Logger, what string) {
	if r := recover(); r != nil {
		lg.Error("aguard слежение: паника: "+what, "panic", r, "stack", string(debug.Stack()))
	}
}

// handle разбирает cn_msg(20) + proc_event{what u32, cpu u32, ts u64, data}.
func (t *Tombs) handle(cn []byte) {
	if len(cn) < 20+16+24 {
		return
	}
	ev := cn[20:]
	what := binary.LittleEndian.Uint32(ev[0:])
	at := binary.LittleEndian.Uint64(ev[8:])
	d := ev[16:]
	u := func(i int) int { return int(binary.LittleEndian.Uint32(d[i*4:])) }
	switch what {
	case procEvFork: // parent_pid, parent_tgid, child_pid, child_tgid
		if u(2) != u(3) { // поток, не процесс
			return
		}
		x := &tomb{ppid: u(1), uid: -1, seen: time.Now(), bornNS: at}
		t.mu.Lock()
		if p := t.m[u(1)]; p != nil { // без exec ребёнок остаётся копией родителя
			x.comm, x.args, x.uid, x.unread = p.comm, p.args, p.uid, p.unread
		}
		t.m[u(3)] = x
		t.mu.Unlock()
	case procEvExec: // process_pid, process_tgid
		pid := u(1)
		d, err := readProcForTomb(pid)
		if err != nil { //nolint:silent-error-handling // процесс вышел раньше, чем прочитали /proc: обычно для однодневок, остаётся унаследованное при fork
			t.mu.Lock()
			if x := t.m[pid]; x != nil {
				x.unread = true
			}
			t.mu.Unlock()
			return
		}
		t.mu.Lock()
		x := t.m[pid]
		if x == nil {
			x = &tomb{uid: -1, seen: time.Now()}
			t.m[pid] = x
		}
		x.comm, x.args, x.uid, x.unread = d.comm, d.args, d.uid, false
		x.seen = time.Now() // exec — процесс жив сейчас: обход, начатый раньше, эту запись не пометит
		t.mu.Unlock()
	case procEvExit: // process_pid, process_tgid, exit_code, exit_signal, parent_pid, parent_tgid
		if u(0) != u(1) {
			return
		}
		t.mu.Lock()
		x := t.m[u(1)]
		if x == nil {
			x = &tomb{uid: -1, seen: time.Now()}
			t.m[u(1)] = x
		}
		if ppid := u(5); ppid != 0 { // ноль — родитель уже забрал процесс; тогда верен родитель из fork
			x.ppid = ppid
		}
		x.exited = time.Now()
		x.exitNS = at
		t.mu.Unlock()
	}
}
