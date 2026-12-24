package mounts

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

// laptop — ноут 22.12.2026: система на btrfs, папки агентов — bind с диска XFS.
const laptop = `47 1 0:38 /root / rw,noatime shared:1 - btrfs /dev/mapper/luks-dbd63637 rw,seclabel,subvol=/root
65 47 0:38 /home /home rw,noatime shared:127 - btrfs /dev/mapper/luks-dbd63637 rw,seclabel,subvol=/home
73 47 259:7 / /boot rw,relatime shared:131 - ext4 /dev/nvme1n1p5 rw,seclabel
425 47 252:1 / /mnt/agents rw,noatime shared:1009 - xfs /dev/mapper/agents rw,seclabel
1369 65 252:1 /home/u/.claude/projects /home/u/.claude/projects rw,noatime shared:1009 - xfs /dev/mapper/agents rw
1418 65 252:1 /home/u/.local/state/aguard /home/u/.local/state/aguard rw,noatime - xfs /dev/mapper/agents rw
`

func table(t *testing.T, text string) []Mount {
	t.Helper()
	path := filepath.Join(t.TempDir(), "mountinfo")
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	list, err := Read(path)
	if err != nil {
		t.Fatal(err)
	}
	return list
}

func TestParse(t *testing.T) {
	got, err := Parse(`36 35 98:2 /a\040b /mnt/x\134y rw,noatime master:1 propagate_from:2 - ext3 /dev/root\040disk rw`)
	if want := (Mount{ID: 36, Parent: 35, Dev: unix.Mkdev(98, 2), Root: "/a b", Point: `/mnt/x\y`, Source: "/dev/root disk"}); err != nil || got != want {
		t.Fatalf("%+v %v", got, err)
	}
	// Неразрывный пробел и \r ядро не экранирует: поля делит только обычный пробел.
	if got, err := Parse("36 35 98:2 /nb\u00a0sp/c\rr /m rw - xfs d rw"); err != nil || got.Root != "/nb\u00a0sp/c\rr" || got.Point != "/m" {
		t.Fatalf("%+v %v", got, err)
	}
	for _, bad := range []string{"", "not-a-mountinfo-line", "x 0 1:2 / / rw", "1 x 1:2 / / rw", "1 0 1 / / rw", "1 0 1:x / / rw", "1 0 1:2 /"} {
		if _, err := Parse(bad); err == nil {
			t.Errorf("%q разобрана", bad)
		}
	}
}

func TestHolding(t *testing.T) {
	list := table(t, laptop+"1500 65 0:99 / /home/u/over rw - tmpfs one rw\n1501 1500 0:98 / /home/u/over rw - tmpfs two rw\n")
	for path, want := range map[string]string{"/home/u": "/dev/mapper/luks-dbd63637", "/boot/x": "/dev/nvme1n1p5", "/bootless": "/dev/mapper/luks-dbd63637",
		"/home/u/.claude/projects/p/s.jsonl": "/dev/mapper/agents", "/home/u/over/x": "two"} {
		if m, ok := Holding(list, path); !ok || m.Source != want {
			t.Errorf("%s на %+v", path, m)
		}
	}
	// Смонтированное поверх родителя скрывает и то, что стояло глубже него.
	hidden := table(t, laptop+"1700 65 0:97 / /home/u/.claude rw - tmpfs over rw\n")
	if m, ok := Holding(hidden, "/home/u/.claude/projects/p"); !ok || m.Source != "over" {
		t.Errorf("скрытое монтирование: %+v", m)
	}
	if m, ok := Holding(nil, "/x"); ok {
		t.Fatalf("%+v", m)
	}
}

func TestCommon(t *testing.T) {
	const a, b = "/home/u/.claude/projects/p/s.jsonl", "/home/u/.local/state/aguard/trash/s.jsonl"
	viaA, viaB, ok := Common(table(t, laptop), a, b)
	if !ok || viaA != "/mnt/agents"+a || viaB != "/mnt/agents"+b {
		t.Fatalf("%q %q %v", viaA, viaB, ok)
	}
	if viaA, viaB, ok := Common(table(t, laptop), a, "/home/u/s.jsonl"); ok {
		t.Fatalf("разные файловые системы: %q %q", viaA, viaB)
	}
	covered := laptop + "1600 425 0:77 / /mnt/agents/home rw - tmpfs tmpfs rw\n"
	if viaA, viaB, ok := Common(table(t, covered), a, b); ok {
		t.Fatalf("общее монтирование накрыто: %q %q", viaA, viaB)
	}
}
