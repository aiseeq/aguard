package cpuwatch

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestRemoteSnapshotFailureHasNoFallback(t *testing.T) {
	for _, previous := range []bool{true, false} {
		t.Run(fmt.Sprintf("previous=%v", previous), func(t *testing.T) {
			raw := reviewRemoteSnapshotV2()
			if previous {
				pc, err := ParseRemote([]byte(raw), time.Now())
				if err != nil || pc.UnderloadErr != nil || pc.Underload.Queued != 1 {
					t.Fatalf("first snapshot: %+v %v", pc, err)
				}
			}
			bad := replaceSection(raw, "quiet-until", "ERROR", "")
			pc, err := ParseRemote([]byte(bad), time.Now())
			if err == nil {
				pc.OverloadRatio = DefaultOverloadRatio
			}
			if err != nil || !pc.Over() {
				t.Fatalf("lost Over: %+v %v", pc, err)
			}
			facts, err := pc.Underload, pc.UnderloadErr
			if err == nil || !strings.Contains(err.Error(), "quiet-until") {
				t.Fatalf("want current PC quiet-until error, got facts=%+v err=%v", facts, err)
			}
		})
	}
}

func TestRemoteTicketStat(t *testing.T) {
	for _, gone := range []bool{true, false} {
		t.Run(fmt.Sprintf("gone=%v", gone), func(t *testing.T) {
			root := t.TempDir()
			cache := filepath.Join(root, ".cache", "graft")
			const first = "load.lock.queue.00000000000000000001.a.lticket"
			const second = "load.lock.queue.00000000000000000002.b.lticket"
			write(t, filepath.Join(cache, second), "")
			info, err := os.Stat(filepath.Join(cache, second))
			if err != nil {
				t.Fatal(err)
			}
			// listdir sees both names. stat returns ENOENT for a dangling link, ELOOP for a loop.
			target := first
			if gone {
				target = "missing"
			}
			if err := os.Symlink(target, filepath.Join(cache, first)); err != nil {
				t.Fatal(err)
			}
			write(t, filepath.Join(root, "p", "stat"), "cpu0 1 0 0 1 0 0 0 0 0 0\nprocs_running 1\nprocs_blocked 0\n")
			write(t, filepath.Join(root, "p", "loadavg"), "0.50 0 0 1/2 1\n")
			write(t, filepath.Join(root, "p", "locks"), fmt.Sprintf("1: FLOCK ADVISORY WRITE -1 00:00:%d 0 EOF\n", info.Sys().(*syscall.Stat_t).Ino))
			raw := runScriptEnv(t, root, "load", []string{"HOME=" + root, "XDG_CONFIG_HOME=" + root, "XDG_STATE_HOME=" + root})
			pc, err := ParseRemote(raw, time.Now())
			if err != nil {
				t.Fatal(err)
			}
			facts, err := pc.Underload, pc.UnderloadErr
			if gone && (err != nil || facts.Queued != 1) || !gone && (err == nil || !strings.Contains(err.Error(), "tickets")) {
				t.Fatalf("ticket stat: facts=%+v err=%v", facts, err)
			}
		})
	}
}
