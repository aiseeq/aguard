package disk

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"syscall"
	"testing"

	"github.com/aiseeq/aguard/internal/noatime"
	"golang.org/x/sys/unix"
)

type walkRecord struct {
	path     string
	size     int64
	dev      uint64
	ino      uint64
	typeMode fs.FileMode
}

func TestWalkEntryMatchesLegacyOrderAndUnread(t *testing.T) {
	root := filepath.Join(t.TempDir(), "tree")
	for _, dir := range []string{"a/nested", "b", "unread"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for name, contents := range map[string]string{
		"a/first":        "one",
		"a/nested/inner": "inside",
		"b/last":         "three",
		"unread/hidden":  "hidden",
	} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("../b/last", filepath.Join(root, "a", "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(root, "unread"), 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(root, "unread"), 0o700) })

	var old []walkRecord
	oldUnread := 0
	err := noatime.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			oldUnread++
			return nil
		}
		info, err := d.Info()
		if err != nil {
			oldUnread++
			return nil
		}
		st := info.Sys().(*syscall.Stat_t)
		old = append(old, walkRecord{path: path, size: info.Size(), dev: uint64(st.Dev), ino: st.Ino, typeMode: info.Mode().Type()})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	var got []walkRecord
	newUnread, err := walkEntry(context.Background(), root, func(_ int, parent string, name []byte, typeID uint8, st *unix.Stat_t) error {
		got = append(got, walkRecord{path: entryPath(parent, name), size: st.Size, dev: uint64(st.Dev), ino: st.Ino, typeMode: unixDirentType(typeID)})
		return nil
	})
	if newUnread == 0 && err != nil {
		t.Fatal(err)
	}
	if newUnread != 0 && !errors.Is(err, os.ErrPermission) {
		t.Fatalf("unread error = %v, want permission error", err)
	}
	if !reflect.DeepEqual(got, old) {
		t.Fatalf("walk sequence differs\nnew: %#v\nold: %#v", got, old)
	}
	if newUnread != oldUnread {
		t.Fatalf("unread = %d, legacy unread = %d", newUnread, oldUnread)
	}
	if os.Geteuid() != 0 && newUnread == 0 {
		t.Fatal("mode 000 directory was not counted unread")
	}
}

func unixDirentType(typeID uint8) fs.FileMode {
	switch typeID {
	case unix.DT_DIR:
		return fs.ModeDir
	case unix.DT_LNK:
		return fs.ModeSymlink
	case unix.DT_FIFO:
		return fs.ModeNamedPipe
	case unix.DT_SOCK:
		return fs.ModeSocket
	case unix.DT_CHR:
		return fs.ModeDevice | fs.ModeCharDevice
	case unix.DT_BLK:
		return fs.ModeDevice
	default:
		return 0
	}
}

// TestMeasureRootFileCountsCopy: a transcript copy given as the walk root itself still counts as a copy.
func TestMeasureRootFileCountsCopy(t *testing.T) {
	path := filepath.Join(t.TempDir(), "agent-abc123.jsonl")
	if err := os.WriteFile(path, bytes.Repeat([]byte("x"), 8192), 0o600); err != nil {
		t.Fatal(err)
	}
	u := measure(context.Background(), path, map[inode]bool{}, new(fiemapBuf), false, 0, nil)
	if u.Copies == 0 || u.Copies != u.Blocks {
		t.Fatalf("root copy not counted: %+v", u)
	}
}

// TestWalkDirSwappedMidWalkKeepsOneTree: a directory renamed away after its names were read and replaced by another
// one with fewer files — stat and FIEMAP open both come from the directory that was read (acceptance rss-growth-1118).
func TestWalkDirSwappedMidWalkKeepsOneTree(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "d")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"a", "big"} {
		if err := os.WriteFile(filepath.Join(dir, name), make([]byte, 64<<10), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	space := fileSpace{exact: true, buf: new(fiemapBuf)}
	var bigSeen bool
	_, err := walkEntry(context.Background(), root, func(dirfd int, parent string, name []byte, typeID uint8, st *unix.Stat_t) error {
		switch string(name) {
		case "a": // names of d are read: swap d for a directory without "big"
			if err := os.Rename(dir, filepath.Join(root, "old")); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(dir, 0o700); err != nil {
				t.Fatal(err)
			}
		case "big":
			bigSeen = true
			if _, err := space.add(dirfd, name, entryPath(parent, name), true, st); err != nil {
				t.Errorf("FIEMAP opened the swapped-in tree: %v", err)
			}
		}
		return nil
	})
	if err != nil || !bigSeen {
		t.Fatalf("walk err=%v bigSeen=%t", err, bigSeen)
	}
}
