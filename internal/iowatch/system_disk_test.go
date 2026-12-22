package iowatch

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// Два NVMe, как на ноуте 22.12.2026: /home на btrfs в LUKS на system, папки агентов — на втором диске.
func twoDisks(t *testing.T, system, agents string) Roots {
	t.Helper()
	root := t.TempDir()
	r := Roots{Proc: filepath.Join(root, "proc"), Block: filepath.Join(root, "block")}
	writeFile(t, filepath.Join(r.Proc, "self", "mountinfo"), `47 1 0:38 /root / rw - btrfs /dev/mapper/luks-dbd63637 rw,subvol=/root
65 47 0:38 /home /home rw - btrfs /dev/mapper/luks-dbd63637 rw,subvol=/home
73 47 259:7 / /boot rw - ext4 /dev/`+system+`p5 rw
425 47 252:1 / /mnt/agents rw - xfs /dev/mapper/agents rw
1369 65 252:1 /home/u/.claude/projects /home/u/.claude/projects rw - xfs /dev/mapper/agents rw
66 47 0:56 / /tmp rw - tmpfs tmpfs rw
`)
	for dm, on := range map[string][2]string{"dm-0": {"luks-dbd63637", system + "p6"}, "dm-1": {"agents", agents + "p1"}} {
		writeFile(t, filepath.Join(r.Block, dm, "dm", "name"), on[0]+"\n")
		writeFile(t, filepath.Join(r.Block, dm, "slaves", on[1]), "")
	}
	writeFile(t, filepath.Join(r.Block, system, system+"p5", "partition"), "5\n")
	writeFile(t, filepath.Join(r.Block, system, system+"p6", "partition"), "6\n")
	writeFile(t, filepath.Join(r.Block, agents, agents+"p1", "partition"), "1\n")
	for _, disk := range []string{system, agents} {
		if err := os.MkdirAll(filepath.Join(r.Block, disk, "slaves"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	return r
}

func TestSystemDiskIsUnderHomeWhateverItsName(t *testing.T) {
	for _, names := range [][2]string{{"nvme1n1", "nvme0n1"}, {"nvme0n1", "nvme1n1"}} {
		roots := twoDisks(t, names[0], names[1])
		cfg := Default()
		cfg.Home = "/home/u"
		if got, err := cfg.Disk(roots); err != nil || got != names[0] {
			t.Errorf("системный %s: %q %v", names[0], got, err)
		}
		cfg.Home = "/home/u/.claude/projects"
		if got, err := cfg.Disk(roots); err != nil || got != names[1] {
			t.Errorf("папка на диске агентов: %q %v", got, err)
		}
		cfg.Home = "/boot" // раздел без dm
		if got, err := cfg.Disk(roots); err != nil || got != names[0] {
			t.Errorf("раздел: %q %v", got, err)
		}
		cfg.Device = names[1]
		if got, err := cfg.Disk(roots); err != nil || got != names[1] {
			t.Errorf("device из настройки: %q %v", got, err)
		}
	}
}

func TestSystemDiskUnknown(t *testing.T) {
	roots := twoDisks(t, "nvme1n1", "nvme0n1")
	cfg := Default()
	cfg.Home = "/tmp/x"
	if got, err := cfg.Disk(roots); !errors.Is(err, ErrNoDevice) {
		t.Fatalf("tmpfs: %q %v", got, err)
	}
	cfg.Home = "/home/u"
	writeFile(t, filepath.Join(roots.Block, "dm-0", "slaves", "sda1"), "")
	if got, err := cfg.Disk(roots); !errors.Is(err, ErrNoDevice) {
		t.Fatalf("два диска под одним томом: %q %v", got, err)
	}
	if err := os.RemoveAll(filepath.Join(roots.Block, "dm-0")); err != nil {
		t.Fatal(err)
	}
	if got, err := cfg.Disk(roots); !errors.Is(err, ErrNoDevice) {
		t.Fatalf("нет dm: %q %v", got, err)
	}
}
