package disk

import (
	"context"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// Устройство корня записи связывает её с диском.
func TestMeasureAllFillsDevice(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a")
	if err := os.MkdirAll(path, 0o700); err != nil {
		t.Fatal(err)
	}
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	c := Default()
	if got, want := c.MeasureAll(context.Background(), []string{path}, nil)[path].Dev, info.Sys().(*syscall.Stat_t).Dev; got != want || got == 0 {
		t.Fatalf("Usage.Dev = %d, want %d", got, want)
	}
}

// Убыль двух дисков без виновника: у каждого своё письмо, своя пауза письма и своя отметка журнала.

func TestDefaultDisksIncludeAgentsDisk(t *testing.T) {
	if c := Default(); len(c.Disks) != 1 || c.Disks[0] != "/mnt/agents" {
		t.Fatalf("disks по умолчанию %v", c.Disks)
	}
}

// Ряд второго диска переживает перезапуск между обходами.
func TestLoadRoundKeepsDiskFree(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	s := &State{LastWalk: time.Now(), DiskFree: map[string]FreeState{"/mnt/agents": {LastWalkFree: 7}}}
	if err := s.Save(path); err != nil {
		t.Fatal(err)
	}
	got, _, err := LoadRound(path)
	if err != nil || got.DiskFree["/mnt/agents"].LastWalkFree != 7 {
		t.Fatalf("ряд второго диска потерян: %+v, %v", got, err)
	}
}
