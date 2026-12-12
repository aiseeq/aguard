package noatime

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

func TestOpenatRetriesWithoutNoatimeOnEPERM(t *testing.T) {
	oldOpenat := openat
	t.Cleanup(func() { openat = oldOpenat })
	calls := 0
	openat = func(_ int, _ string, flags int, _ uint32) (int, error) {
		calls++
		if flags&unix.O_NOATIME != 0 {
			return -1, unix.EPERM
		}
		return 42, nil
	}
	fd, err := Openat(unix.AT_FDCWD, "/some/dir", unix.O_RDONLY|unix.O_DIRECTORY, 0)
	if err != nil || fd != 42 || calls != 2 {
		t.Fatalf("Openat fallback = (%d, %v), calls=%d; want (42, nil), 2 calls", fd, err, calls)
	}
}

func TestOpenatDoesNotRetryOtherErrors(t *testing.T) {
	oldOpenat := openat
	t.Cleanup(func() { openat = oldOpenat })
	want := unix.EACCES
	calls := 0
	openat = func(_ int, _ string, _ int, _ uint32) (int, error) {
		calls++
		return -1, want
	}
	_, err := Openat(unix.AT_FDCWD, "/some/dir", unix.O_RDONLY, 0)
	if !errors.Is(err, want) || calls != 1 {
		t.Fatalf("Openat error = %v, calls=%d; want %v, 1 call", err, calls, want)
	}
}

// TestWalkDirStatSkipsEntryRemovedAfterRead: an entry gone between getdents and fstatat is skipped, not reported as an error.
func TestWalkDirStatSkipsEntryRemovedAfterRead(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"a", "b", "c"} {
		if err := os.WriteFile(filepath.Join(root, name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var seen []string
	var errs []error
	err := WalkDirStat(root, func(_ int, parent string, name []byte, _ uint8, _ *unix.Stat_t, err error) error {
		if err != nil {
			errs = append(errs, err)
			return nil
		}
		seen = append(seen, string(name))
		if string(name) == "a" {
			if err := os.Remove(filepath.Join(root, "b")); err != nil {
				t.Fatal(err)
			}
		}
		return nil
	})
	if err != nil || len(errs) != 0 || len(seen) != 3 || seen[1] != "a" || seen[2] != "c" {
		t.Fatalf("seen=%q errs=%v err=%v", seen, errs, err)
	}
}
