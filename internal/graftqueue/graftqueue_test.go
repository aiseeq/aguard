package graftqueue

import (
	"fmt"
	"os"
	"path/filepath"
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
