package disk

import (
	"reflect"
	"strings"
	"testing"

	"github.com/aiseeq/aguard/internal/mounts"
)

func TestFilesystemsUsesHoldingMountForEachEntry(t *testing.T) {
	list := []mounts.Mount{
		{ID: 1, Dev: 1, Point: "/", Source: "/dev/root-old"},
		{ID: 2, Parent: 1, Dev: 2, Point: "/mnt/agents", Source: "/dev/nvme1n1p1"},
	}
	got := Filesystems(list, []string{"/home/u/.cache", "/mnt/agents/worktrees/x", "/mnt/agents/cache"})
	if len(got) != 2 {
		t.Fatalf("файловых систем = %d, ждал 2: %+v", len(got), got)
	}
	if got[0].Mount.Point != "/" || !reflect.DeepEqual(got[0].Entries, []string{"/home/u/.cache"}) {
		t.Fatalf("системная ФС: %+v", got[0])
	}
	if got[1].Mount.Point != "/mnt/agents" || !reflect.DeepEqual(got[1].Entries, []string{"/mnt/agents/cache", "/mnt/agents/worktrees/x"}) {
		t.Fatalf("ФС агентов: %+v", got[1])
	}
}

func TestFilesystemsMergesBindMountsByFilesystem(t *testing.T) {
	list := []mounts.Mount{
		{ID: 1, Dev: 7, Point: "/", Source: "/dev/root-a"},
		{ID: 2, Parent: 1, Dev: 7, Point: "/home", Source: "/dev/root-b"},
		{ID: 3, Parent: 1, Dev: 8, Point: "/mnt/agents", Source: "/dev/nvme1n1p1"},
		{ID: 4, Parent: 2, Dev: 8, Root: "/subtree", Point: "/home/u/.cache/akit", Source: "/dev/nvme1n1p1"},
		{ID: 5, Parent: 2, Dev: 8, Root: "/other", Point: "/home/u/.cache/claude-tmp", Source: "/dev/nvme1n1p1"},
	}
	got := Filesystems(list, []string{"/home/u/.cache/akit", "/home/u/.cache/claude-tmp"})
	if len(got) != 1 || len(got[0].Entries) != 2 {
		t.Fatalf("системные монтирования одной ФС не сведены: %+v", got)
	}
	if got[0].Mount.Point != "/mnt/agents" {
		t.Fatalf("bind mount изменил имя ФС: %+v", got[0])
	}
}

func TestLowFreeMessageNamesFilesystem(t *testing.T) {
	c := Default()
	msg := (&State{}).LowFreeMessage(&c, 10<<30, "/home/u", "/mnt/agents")
	if !strings.Contains(msg, "на /mnt/agents свободно") || strings.Contains(msg, "на /home свободно") {
		t.Fatalf("письмо не назвало файловую систему: %s", msg)
	}
}
