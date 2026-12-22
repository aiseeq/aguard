package prune

import (
	"errors"
	"fmt"
	"io/fs"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// openedDirs — закрытые для владельца каталоги (рабочие каталоги overlayfs, 000), которые preflight открыл в одной
// записи. До этого запись меряется без их содержимого; после — вместе с ним, и отказ до первого удаления возвращает
// права. Дескриптор держится, поэтому права возвращаются тому же каталогу, что бы ни стояло под его именем.
type openedDirs struct{ dirs []openedDir }

type openedDir struct {
	fd    int
	name  string
	mode  uint32
	id    inodeKey
	ctime time.Time // после нашего chmod: другой ctime — чужое изменение
}

// open открывает каталог name, если он закрыт для владельца; чужой и за границей монтирования — отказ до chmod.
func (o *openedDirs) open(parentFD int, name string, rootDev, rootMountID uint64) error {
	var stat unix.Stat_t
	if err := unix.Fstatat(parentFD, name, &stat, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return fmt.Errorf("stat for mount preflight %s: %w", name, err)
	}
	if stat.Mode&unix.S_IFMT != unix.S_IFDIR || !closedToOwner(stat.Mode) {
		return nil
	}
	if err := requireOwnEntry(&stat, name); err != nil {
		return err
	}
	fd, err := openOwnClosedDirFD(parentFD, name, stat, rootDev, rootMountID, unix.Openat)
	if err != nil {
		return err
	}
	dir := openedDir{fd: fd, name: name, mode: stat.Mode & 0o7777, id: inodeKey{Dev: stat.Dev, Ino: stat.Ino}}
	var after unix.Stat_t
	err = unix.Fstat(fd, &after)
	dir.ctime = time.Unix(after.Ctim.Unix())
	o.dirs = append(o.dirs, dir)
	if err != nil {
		return fmt.Errorf("stat opened directory %s: %w", name, err)
	}
	return nil
}

// changedByUs — ctime каталога остался от нашего chmod.
func (o *openedDirs) changedByUs(info fs.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	if o == nil || !ok {
		return false
	}
	for _, dir := range o.dirs {
		if dir.id == (inodeKey{Dev: st.Dev, Ino: st.Ino}) {
			return dir.ctime.Equal(statChangeTime(info))
		}
	}
	return false
}

// restore возвращает права, вложенные каталоги — раньше внешних; keep — удаление начинается, возвращать нечего.
func (o *openedDirs) restore() error { return o.release(true) }
func (o *openedDirs) keep() error    { return o.release(false) }

func (o *openedDirs) release(restore bool) error {
	var errs []error
	for i := len(o.dirs) - 1; i >= 0; i-- {
		dir := o.dirs[i]
		if restore {
			if err := unix.Fchmodat(dir.fd, "", dir.mode, unix.AT_EMPTY_PATH); err != nil {
				errs = append(errs, fmt.Errorf("restore access of directory %s: %w", dir.name, err))
			}
		}
		errs = append(errs, unix.Close(dir.fd))
	}
	o.dirs = nil
	return errors.Join(errs...)
}

// skipClosed: в закрытый каталог обход не заходит, он меряется как файл — по своим временам.
func skipClosed(info fs.FileInfo) error {
	if info.IsDir() && closedToOwner(uint32(info.Mode().Perm())) {
		return fs.SkipDir
	}
	return nil
}
