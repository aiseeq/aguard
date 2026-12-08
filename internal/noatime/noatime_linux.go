// Package noatime opens directories without updating their access time.
package noatime

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/sys/unix"
)

var openat = unix.Openat

// Openat opens a file or directory with O_NOATIME, retrying without it only
// when the caller lacks permission to use O_NOATIME.
func Openat(dirfd int, path string, flags int, perm uint32) (int, error) {
	fd, err := openat(dirfd, path, flags|unix.O_NOATIME, perm)
	if errors.Is(err, unix.EPERM) {
		return openat(dirfd, path, flags, perm)
	}
	return fd, err
}

// Open is Openat relative to the current working directory.
func Open(path string, flags int, perm uint32) (int, error) {
	return Openat(unix.AT_FDCWD, path, flags, perm)
}

// ReadDir reads a directory through an O_NOATIME descriptor, sorted by name like os.ReadDir.
func ReadDir(path string) ([]os.DirEntry, error) {
	fd, err := Open(path, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, &os.PathError{Op: "readdir", Path: path, Err: err}
	}
	f := os.NewFile(uintptr(fd), path)
	defer f.Close()
	entries, err := f.ReadDir(-1)
	sortByName(entries)
	return entries, err
}

// sortByName даёт порядок os.ReadDir и filepath.WalkDir: getdents отдаёт имена в порядке ФС.
func sortByName(entries []os.DirEntry) {
	slices.SortFunc(entries, func(a, b os.DirEntry) int { return strings.Compare(a.Name(), b.Name()) })
}

// WalkDir walks a tree in lexical order, opening each directory through
// Openat. Its callback and skip behavior match filepath.WalkDir.
func WalkDir(root string, fn fs.WalkDirFunc) error {
	info, err := os.Lstat(root)
	if err != nil {
		return fn(root, nil, err)
	}
	err = walk(root, fs.FileInfoToDirEntry(info), fn)
	if errors.Is(err, filepath.SkipDir) || errors.Is(err, filepath.SkipAll) {
		return nil
	}
	return err
}

func walk(path string, entry fs.DirEntry, fn fs.WalkDirFunc) error {
	err := fn(path, entry, nil)
	if err != nil {
		return err
	}
	if !entry.IsDir() {
		return nil
	}
	fd, err := Open(path, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return fn(path, entry, err)
	}
	dir := os.NewFile(uintptr(fd), path)
	entries, readErr := dir.ReadDir(-1)
	_ = dir.Close()
	if readErr != nil {
		return fn(path, entry, readErr)
	}
	sortByName(entries)
	for _, child := range entries {
		err := walk(filepath.Join(path, child.Name()), child, fn)
		if errors.Is(err, filepath.SkipAll) {
			return err
		}
		if errors.Is(err, filepath.SkipDir) {
			continue
		}
		if err != nil {
			return err
		}
	}
	return nil
}
