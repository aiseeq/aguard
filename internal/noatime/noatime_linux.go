// Package noatime opens directories without updating their access time.
package noatime

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unsafe"

	"golang.org/x/sys/unix"
)

var openat = unix.Openat

func pathError(op, path string, err error) *os.PathError {
	return &os.PathError{Op: op, Path: path, Err: err}
}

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
		return nil, pathError("readdir", path, err)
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

// WalkDirStat is the allocation-conscious walker used by disk accounting. The
// callback receives the parent directory descriptor, parent path, entry name and type separately: name is relative
// to dirfd (the root — AT_FDCWD and the root path). dirfd, the name bytes and Stat_t are valid only during the
// callback. Stat and directory opens go through the same dirfd, so a directory swapped mid-walk does not mix two trees.
// Directories are visited in name order; errors are reported with a nil stat, as in WalkDir.
func WalkDirStat(root string, fn func(dirfd int, parent string, name []byte, typeID uint8, st *unix.Stat_t, err error) error) error {
	var rootStat unix.Stat_t
	if err := unix.Fstatat(unix.AT_FDCWD, root, &rootStat, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return fn(unix.AT_FDCWD, "", []byte(root), 0, nil, pathError("lstat", root, err))
	}
	rootType := direntType(rootStat.Mode)
	err := walkStat(unix.AT_FDCWD, root, "", []byte(root), rootType, &rootStat, fn)
	if errors.Is(err, filepath.SkipDir) || errors.Is(err, filepath.SkipAll) {
		return nil
	}
	return err
}

type rawDirent struct {
	start  int
	length int
	typeID uint8
}

func direntType(mode uint32) uint8 {
	switch mode & unix.S_IFMT {
	case unix.S_IFREG:
		return unix.DT_REG
	case unix.S_IFDIR:
		return unix.DT_DIR
	case unix.S_IFLNK:
		return unix.DT_LNK
	case unix.S_IFIFO:
		return unix.DT_FIFO
	case unix.S_IFSOCK:
		return unix.DT_SOCK
	case unix.S_IFCHR:
		return unix.DT_CHR
	case unix.S_IFBLK:
		return unix.DT_BLK
	default:
		return unix.DT_UNKNOWN
	}
}

func walkStat(parentFD int, path, parent string, name []byte, typeID uint8, st *unix.Stat_t, fn func(int, string, []byte, uint8, *unix.Stat_t, error) error) error {
	if err := fn(parentFD, parent, name, typeID, st, nil); err != nil {
		return err
	}
	if typeID != unix.DT_DIR {
		return nil
	}
	// Папка открывается от того же дескриптора, что дал её stat: подменённая посреди обхода папка не смешивает деревья.
	fd, err := Openat(parentFD, unsafe.String(unsafe.SliceData(name), len(name)), unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return fn(parentFD, parent, name, 0, nil, pathError("open", path, err))
	}
	defer unix.Close(fd)
	names, entries, readErr := readDirents(fd)
	if readErr != nil {
		return fn(parentFD, parent, name, 0, nil, pathError("readdir", path, readErr))
	}
	slices.SortFunc(entries, func(a, b rawDirent) int {
		return bytes.Compare(names[a.start:a.start+a.length], names[b.start:b.start+b.length])
	})
	var childStat unix.Stat_t
	for _, child := range entries {
		childName := names[child.start : child.start+child.length]
		if err := fstatatNoAlloc(fd, childName, &childStat); err != nil {
			if errors.Is(err, unix.ENOENT) {
				continue // запись удалили после чтения папки: её нет, и это не нечитаемое
			}
			childNameString := unsafe.String(unsafe.SliceData(childName), len(childName))
			childPath := filepath.Join(path, childNameString)
			if err := fn(fd, path, childName, 0, nil, pathError("lstat", childPath, err)); err != nil {
				return err
			}
			continue
		}
		// Тип — из stat, а не из d_type: ФС вправе отдать DT_UNKNOWN, и папка тогда не была бы обойдена.
		child.typeID = direntType(childStat.Mode)
		if child.typeID == unix.DT_DIR {
			childNameString := unsafe.String(unsafe.SliceData(childName), len(childName))
			childPath := filepath.Join(path, childNameString)
			if err := walkStat(fd, childPath, path, childName, child.typeID, &childStat, fn); err != nil {
				if errors.Is(err, filepath.SkipAll) {
					return err
				}
				if errors.Is(err, filepath.SkipDir) {
					continue
				}
				return err
			}
		} else if err := fn(fd, path, childName, child.typeID, &childStat, nil); err != nil {
			if errors.Is(err, filepath.SkipAll) {
				return err
			}
			if errors.Is(err, filepath.SkipDir) {
				continue
			}
			return err
		}
	}
	return nil
}

func readDirents(fd int) ([]byte, []rawDirent, error) {
	const reclenOffset = int(unsafe.Offsetof(unix.Dirent{}.Reclen))
	const typeOffset = int(unsafe.Offsetof(unix.Dirent{}.Type))
	const nameOffset = int(unsafe.Offsetof(unix.Dirent{}.Name))
	var raw [32 * 1024]byte
	var names []byte
	var entries []rawDirent
	for {
		n, err := unix.Getdents(fd, raw[:])
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return nil, nil, fmt.Errorf("get directory entries: %w", err)
		}
		if n == 0 {
			return names, entries, nil
		}
		for off := 0; off < n; {
			reclen := int(binary.NativeEndian.Uint16(raw[off+reclenOffset : off+reclenOffset+2]))
			if reclen < nameOffset+1 || off+reclen > n {
				return nil, nil, unix.EIO
			}
			end := off + nameOffset
			for end < off+reclen && raw[end] != 0 {
				end++
			}
			entryName := raw[off+nameOffset : end]
			if len(entryName) > 0 && !bytes.Equal(entryName, []byte(".")) && !bytes.Equal(entryName, []byte("..")) {
				start := len(names)
				names = append(names, entryName...)
				names = append(names, 0)
				entries = append(entries, rawDirent{start: start, length: len(entryName), typeID: raw[off+typeOffset]})
			}
			off += reclen
		}
	}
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
