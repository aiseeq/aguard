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
func TestFastWithoutCulpritIsIndependentPerDisk(t *testing.T) {
	c := Default()
	c.Lead = "lead"
	now := time.Now()
	drop := func(top int64) []Point { return []Point{{At: now.Add(-7 * time.Minute), Bytes: top}} }
	s := &State{LastWalk: now.Add(-time.Hour), Free: drop(300 * gb), DiskFree: map[string]FreeState{"/mnt/agents": {Series: drop(900 * gb)}}}
	recs, _, err := s.Pass(&c, now, map[string]int64{"/home": 200 * gb, "/mnt/agents": 700 * gb}, nil,
		func() ([]string, error) { return []string{"/x"}, nil }, func([]string) map[string]Usage { return map[string]Usage{"/x": {}} },
		func(string) (string, string) { return "lead", "lead" })
	if err != nil {
		t.Fatal(err)
	}
	if len(recs) != 2 || recs[0].Disk == recs[1].Disk {
		t.Fatalf("записи %+v, want по одной на диск", recs)
	}
	for i := range recs {
		if !recs[i].Since.Equal(now.Add(-7 * time.Minute)) {
			t.Errorf("%s: убыль с %s, want начало ряда", recs[i].Disk, recs[i].Since)
		}
	}
	if len(s.Told) != 2 {
		t.Errorf("отметки журнала %v, want по одной на диск", s.Told)
	}
	if letters := s.FastLetters(&c, now, recs, func(string) bool { return true }); len(letters) != 2 || letters[0].Disk == letters[1].Disk {
		t.Errorf("письма %+v, want по одному на диск", letters)
	}
	if len(s.Letters) != 2 {
		t.Errorf("паузы писем %v, want по одной на диск", s.Letters)
	}
}

func TestDefaultDisksIncludeAgentsDisk(t *testing.T) {
	if c := Default(); len(c.Disks) != 1 || c.Disks[0] != "/mnt/agents" {
		t.Fatalf("disks по умолчанию %v", c.Disks)
	}
}

// Ряд второго диска переживает перезапуск между обходами.
func TestLoadRoundKeepsDiskFree(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	s := &State{LastWalk: time.Now(), DiskFree: map[string]FreeState{"/mnt/agents": {Series: []Point{{At: time.Now(), Bytes: 5}}, LastWalkFree: 7}}}
	if err := s.Save(path); err != nil {
		t.Fatal(err)
	}
	got, _, err := LoadRound(path)
	if err != nil || len(got.DiskFree["/mnt/agents"].Series) != 1 || got.DiskFree["/mnt/agents"].LastWalkFree != 7 {
		t.Fatalf("ряд второго диска потерян: %+v, %v", got, err)
	}
}
