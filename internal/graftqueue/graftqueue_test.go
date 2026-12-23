package graftqueue

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestReadLiveGraftTicketsCountsOnlyLockedTicketInodes(t *testing.T) {
	procRoot, cache := t.TempDir(), t.TempDir()
	name := "load.lock.queue.00000000000000000001.ab12cd34.lticket"
	path := filepath.Join(cache, name)
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	inode := info.Sys().(*syscall.Stat_t).Ino
	locks := fmt.Sprintf("1: FLOCK ADVISORY WRITE -1 00:00:%d 0 EOF\n", inode)
	if err := os.WriteFile(filepath.Join(procRoot, "locks"), []byte(locks), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cache, "load.lock.queue.00000000000000000002.deadbeef.lticket"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := ReadLiveGraftTickets(procRoot, cache); err != nil || got != 1 {
		t.Fatalf("live tickets = %d, err %v; want 1", got, err)
	}
}

func TestCountLiveGraftTicketManifest(t *testing.T) {
	inode := uint64(4242)
	locks := fmt.Appendf(nil, "1: FLOCK ADVISORY WRITE -1 00:00:%d 0 EOF\n", inode)
	manifest := fmt.Appendf(nil, "%d\tload.lock.queue.00000000000000000001.ab12cd34.lticket\n", inode)
	if got, err := CountLiveGraftTicketManifest(locks, manifest); err != nil || got != 1 {
		t.Fatalf("remote live tickets = %d, err %v; want 1", got, err)
	}
	manifest = fmt.Appendf(nil, "%d\tload.settle.lock.queue.00000000000000000001.ab12cd34.lticket\n", inode)
	if got, err := CountLiveGraftTicketManifest(locks, manifest); err != nil || got != 0 {
		t.Fatalf("settle tickets = %d, err %v; want 0", got, err)
	}
}

type failedTicket struct {
	os.DirEntry
	err error
}

func (f failedTicket) Info() (os.FileInfo, error) { return nil, f.err }

func TestLocalTicketStat(t *testing.T) {
	cache := t.TempDir()
	for i := range 2 {
		if err := os.WriteFile(filepath.Join(cache, fmt.Sprintf("load.lock.queue.%020d.id.lticket", i)), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	entries, err := os.ReadDir(cache)
	if err != nil {
		t.Fatal(err)
	}
	info, err := entries[1].Info()
	if err != nil {
		t.Fatal(err)
	}
	locks := map[uint64]struct{}{info.Sys().(*syscall.Stat_t).Ino: {}}
	first := entries[0]
	entries[0] = failedTicket{first, &os.PathError{Op: "lstat", Path: first.Name(), Err: syscall.ENOENT}} // Info бывает закэширован
	if n, err := countLiveTickets(locks, entries); err != nil || n != 1 {
		t.Fatalf("талон исчез после ReadDir: n=%d err=%v", n, err)
	}
	entries[0] = failedTicket{first, os.ErrPermission}
	if _, err := countLiveTickets(locks, entries); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("отказ stat: %v", err)
	}
}

func TestParseFlockInodesRejectsBrokenInode(t *testing.T) {
	for _, line := range []string{"1: FLOCK ADVISORY WRITE 7 00:00:x 0 EOF", "1: FLOCK ADVISORY WRITE 7 broken 0 EOF"} {
		if _, err := parseFlockInodes(strings.NewReader(line)); err == nil {
			t.Errorf("битая строка пропущена молча: %q", line)
		}
	}
	got, err := parseFlockInodes(strings.NewReader("1: FLOCK ADVISORY WRITE 7 <none>:0 0 EOF\n1: -> FLOCK ADVISORY WRITE 8 00:00:5 0 EOF\n2: POSIX ADVISORY READ 9 00:00:6 0 EOF\n"))
	if _, waiter := got[5]; err != nil || waiter || len(got) != 1 {
		t.Errorf("чужие строки: %v %v", got, err)
	}
}
