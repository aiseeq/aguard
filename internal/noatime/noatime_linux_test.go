package noatime

import (
	"errors"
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
