package transcriptrotate

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"syscall"

	"golang.org/x/sys/unix"
)

// errHeld: the file is open in some process, or the kernel cannot tell.
var errHeld = errors.New("open in another process")

// lease holds a file that nobody else has open. The kernel grants a write lease only while no other descriptor of the
// inode exists in any process, so it also answers for the processes whose /proc/<pid>/fd is not readable. An opener
// that comes later waits until the lease is let go (at most /proc/sys/fs/lease-break-time).
type lease struct {
	file *os.File
	path string
	id   identity
	key  string
}

func takeLease(path string) (*lease, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, fmt.Errorf("open: %w", err)
	}
	st, err := f.Stat()
	if err == nil && !st.Mode().IsRegular() {
		err = errors.New("not a regular file")
	}
	if err == nil {
		if _, lerr := unix.FcntlInt(f.Fd(), unix.F_SETLEASE, unix.F_WRLCK); lerr != nil {
			err = fmt.Errorf("%w: %w", errHeld, lerr)
		}
	}
	if err != nil {
		return nil, errors.Join(err, f.Close())
	}
	return &lease{file: f, path: path, id: fileIdentity(st), key: fileInodeKey(st)}, nil
}

// changeTimes asks for the last changes of the held files, nil when one is unknown. While each is the same, every byte is
// the same: no program can set the time back, and the kernel gives a changed file another time than the one that has
// been asked for. The newest of them would not do: a file may get the time of its neighbour. The leases must be there
// already: what is written before a lease is taken changes the time that is asked here.
func changeTimes(leases []*lease) []int64 {
	times := make([]int64, 0, len(leases))
	for _, l := range leases {
		st, err := l.file.Stat()
		if err != nil { //nolint:silent-error-handling // время неизвестно: файлы перечитываются целиком
			return nil
		}
		times = append(times, changeTime(st))
	}
	return times
}

// changeTime is the time of the last change of the inode, 0 when unknown.
func changeTime(st os.FileInfo) int64 {
	if s, ok := st.Sys().(*syscall.Stat_t); ok {
		return s.Ctim.Nano()
	}
	return 0
}

func sameTimes(a, b []int64) bool { return len(a) > 0 && !slices.Contains(b, 0) && slices.Equal(a, b) }

// whole reports whether nobody has tried to open the file since the lease was taken.
func (l *lease) whole() bool {
	kind, err := unix.FcntlInt(l.file.Fd(), unix.F_GETLEASE, 0)
	return err == nil && kind == unix.F_WRLCK
}

// at reports whether path is the very file of the lease, unchanged.
func (l *lease) at(path string) bool {
	st, err := os.Lstat(path)
	return err == nil && fileInodeKey(st) == l.key && fileIdentity(st) == l.id
}

// held reports whether the file may be renamed or deleted: nobody waits for it and the path still names it.
func (l *lease) held() bool { return l.whole() && l.at(l.path) }

// sumPart — read between two looks at the leases: an opener waits no longer than this takes.
const sumPart = 1 << 20

// sum reads the file. ready is asked after each part; its error ends the reading.
func (l *lease) sum(ready func() error) (string, error) {
	h := sha256.New()
	var n int64
	for end := false; !end; {
		part, err := io.CopyN(h, l.file, sumPart)
		n += part
		if end = errors.Is(err, io.EOF); err != nil && !end {
			return "", fmt.Errorf("read: %w", err)
		}
		if err := ready(); err != nil {
			return "", err
		}
	}
	if n != l.id.Size {
		return "", fmt.Errorf("read %d bytes of %d", n, l.id.Size)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func (l *lease) release() error {
	if err := l.file.Close(); err != nil { // closing the descriptor drops the lease
		return fmt.Errorf("release %s: %w", l.path, err)
	}
	return nil
}
