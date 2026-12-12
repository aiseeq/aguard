//go:build linux && !(amd64 || arm64)

package noatime

import (
	"unsafe"

	"golang.org/x/sys/unix"
)

// fstatatNoAlloc — переносимый путь через unix.Fstatat (одно выделение на имя).
func fstatatNoAlloc(dirfd int, name []byte, st *unix.Stat_t) error {
	return unix.Fstatat(dirfd, unsafe.String(unsafe.SliceData(name), len(name)), st, unix.AT_SYMLINK_NOFOLLOW)
}
