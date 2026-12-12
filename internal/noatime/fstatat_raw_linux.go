//go:build linux && (amd64 || arm64)

package noatime

import (
	"unsafe"

	"golang.org/x/sys/unix"
)

// fstatatNoAlloc — lstat имени в папке dirfd без выделения памяти: name кончается байтом NUL в том же буфере
// (readDirents его дописывает). Сырой вызов — только на архитектурах, где newfstatat заполняет unix.Stat_t.
func fstatatNoAlloc(dirfd int, name []byte, st *unix.Stat_t) error {
	_, _, errno := unix.Syscall6(unix.SYS_NEWFSTATAT, uintptr(dirfd), uintptr(unsafe.Pointer(&name[0])), uintptr(unsafe.Pointer(st)), uintptr(unix.AT_SYMLINK_NOFOLLOW), 0, 0)
	if errno == unix.EINTR {
		return fstatatNoAlloc(dirfd, name, st)
	}
	if errno != 0 {
		return errno
	}
	return nil
}
