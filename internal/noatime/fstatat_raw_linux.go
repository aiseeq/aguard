//go:build linux && (amd64 || arm64)

package noatime

import (
	"unsafe"

	"golang.org/x/sys/unix"
)

// fstatatNoAlloc — lstat имени в папке dirfd без выделения памяти: name кончается байтом NUL в том же буфере
// (readDirents его дописывает). Сырой вызов — только на архитектурах, где newfstatat заполняет unix.Stat_t.
func fstatatNoAlloc(dirfd int, name []byte, st *unix.Stat_t) error {
	for {
		_, _, errno := unix.Syscall6(unix.SYS_NEWFSTATAT, uintptr(dirfd), uintptr(unsafe.Pointer(&name[0])), uintptr(unsafe.Pointer(st)), uintptr(unix.AT_SYMLINK_NOFOLLOW), 0, 0)
		switch errno {
		case 0:
			return nil
		case unix.EINTR:
			continue
		default:
			return errno
		}
	}
}
