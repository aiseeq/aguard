package iowatch

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// Занятость второго диска видна шагом; сам системный диск, разделы и dm в неё не входят; отключённый диск не мешает замеру.
func TestFastReaderOtherDisk(t *testing.T) {
	proc, block := t.TempDir(), t.TempDir()
	for name, dev := range map[string]string{"nvme0n1": "259:0", "nvme1n1": "259:5", "sda": "8:0", "dm-0": "252:0"} {
		writeFile(t, filepath.Join(block, name, "dev"), dev+"\n")
		if name != "dm-0" {
			if err := os.MkdirAll(filepath.Join(block, name, "device"), 0o700); err != nil {
				t.Fatal(err)
			}
		}
	}
	write := func(system, other int, attached bool) {
		for _, f := range []string{"io", "memory", "cpu"} {
			writeFile(t, filepath.Join(proc, "pressure", f), "some avg10=0 total=1\nfull avg10=0 total=1\n")
		}
		writeFile(t, filepath.Join(proc, "loadavg"), "1 1 1 1/2 1\n")
		writeFile(t, filepath.Join(proc, "vmstat"), "pswpin 0\npswpout 0\npgmajfault 0\n")
		stats := fmt.Sprintf("259 0 nvme0n1 0 0 0 0 0 0 0 0 0 %d 0\n252 0 dm-0 0 0 0 0 0 0 0 0 0 %d 0\n8 0 sda 0 0 0 0 0 0 0 0 0 %d 0\n", system, system*50, system)
		if attached {
			stats += fmt.Sprintf("259 5 nvme1n1 0 0 0 0 0 0 0 0 0 %d 0\n", other)
		}
		writeFile(t, filepath.Join(proc, "diskstats"), stats)
	}
	write(100, 1000, true)
	r, err := NewFastReaderWithCgroup(proc, block, "nvme0n1", "")
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	read := func() Step {
		t.Helper()
		s, err := r.Read(time.Now())
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	read()
	write(103, 1090, true)
	if s := read(); s.IOTicks != 3 || s.OtherTicks != 90 {
		t.Errorf("занятость дисков: %d и %d, ждали 3 и 90", s.IOTicks, s.OtherTicks)
	}
	write(104, 5, true)
	if s := read(); s.IOTicks != 1 || s.OtherTicks != 1 {
		t.Errorf("счётчик второго диска начался заново: %d и %d, ждали 1 и 1", s.IOTicks, s.OtherTicks)
	}
	write(110, 0, false)
	defer func() {
		writeFile(t, filepath.Join(proc, "diskstats"), "259 0 nvme0n1 0 0 0 0 0 0 0 0 0 120 0\n259 5 nvme1n1 0 0 0 0 0 0 0 0 0 мусор 0\n")
		if _, err := r.Read(time.Now()); err == nil {
			t.Error("неразобранная строка другого диска прошла молча")
		}
	}()
	if s := read(); s.IOTicks != 6 || s.OtherTicks != 6 {
		t.Errorf("второй диск отключён: %d и %d, ждали 6 и 6", s.IOTicks, s.OtherTicks)
	}
}

func TestOtherDiskCaseIsNotFreeze(t *testing.T) {
	start := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name                string
		system, other, swap int // мс на шаг в 100 мс
		want                bool
	}{
		{"занят второй", 2, 90, 0, true},
		{"занят системный", 90, 0, 0, false},
		{"заняты оба", 60, 90, 0, false},
		{"оба простаивают", 0, 10, 0, false},
		{"стоит память", 2, 90, 80, false},
	} {
		r := NewRecorder(Default())
		var got []Case
		for i := range 60 {
			step := Step{At: start.Add(time.Duration(i) * 100 * time.Millisecond)}
			if i%10 == 0 {
				r.Detail(Step{At: step.At})
			}
			if i >= 10 && i < 40 {
				step.IOFullUS, step.MemFullUS, step.WriteBytes = 90_000, int64(tc.swap)*1000, 1<<20
				step.IOTicks, step.OtherTicks = int64(tc.system), int64(tc.other)
			}
			got = append(got, r.Step(step)...)
		}
		if len(got) != 1 {
			t.Fatalf("%s: случаев %d", tc.name, len(got))
		}
		c := got[0]
		if c.OtherDisk != tc.want || c.NotFreeze() != tc.want {
			t.Errorf("%s: другой диск %v, не фриз %v, ждали %v: %+v", tc.name, c.OtherDisk, c.NotFreeze(), tc.want, c)
		}
		s := Summarize([]Case{c}, time.Time{}, start.Add(time.Hour), 0)
		if tc.want != (s.OtherDisk == 1 && s.OtherDiskIdleMS == c.IdleMS && s.Total == 0) || !tc.want && s.Total != 1 {
			t.Errorf("%s: сводка %+v", tc.name, s)
		}
	}
}

// Пороги пометки: доля и предел занятости системного диска, доля другого, память.
func TestOtherDiskCaseBounds(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		dur, busy, other, swap int64
		want                   bool
	}{
		{"с запасом", 1000, 0, 1000, 0, true},
		{"системный чуть меньше десятой", 1000, 99, 1000, 0, true},
		{"системный ровно десятая", 1000, 100, 1000, 0, false},
		{"фриз в длинном случае", 60_000, 500, 60_000, 0, false},
		{"длинный случай без фриза", 60_000, 499, 60_000, 0, true},
		{"другой ровно половина", 1000, 0, 500, 0, true},
		{"другой меньше половины", 1000, 0, 499, 0, false},
		{"память чуть меньше четверти", 1000, 0, 1000, 249, true},
		{"память ровно четверть", 1000, 0, 1000, 250, false},
	} {
		if got := otherDiskCase(&Case{DurMS: tc.dur, BusyMS: tc.busy, OtherBusyMS: tc.other, MemFullMS: tc.swap}); got != tc.want {
			t.Errorf("%s: %v", tc.name, got)
		}
	}
}

// Занятость другого диска в паузе внутри случая входит в его сумму, как и занятость системного.
func TestOtherDiskBusyInsidePause(t *testing.T) {
	r := NewRecorder(Default())
	start := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	var got []Case
	for i := range 60 {
		step := Step{At: start.Add(time.Duration(i) * 100 * time.Millisecond)}
		if i%10 == 0 {
			r.Detail(Step{At: step.At})
		}
		if i >= 10 && i < 32 {
			step.IOTicks, step.OtherTicks = 3, 90
			if i < 20 || i >= 22 { // 200 мс без простоя короче gap
				step.IOFullUS = 90_000
			}
		}
		got = append(got, r.Step(step)...)
	}
	if len(got) != 1 || got[0].BusyMS != 22*3 || got[0].OtherBusyMS != 22*90 {
		t.Fatalf("случаи %+v", got)
	}
}

// Тихий случай от другого диска в сводке — «на другом диске»: по нему видно, сколько простоев дал второй диск.
func TestSummaryNamesOtherDiskBeforeQuiet(t *testing.T) {
	at := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	s := Summarize([]Case{{Start: at, End: at, IdleMS: 7, Quiet: true, OtherDisk: true}}, time.Time{}, at.Add(time.Hour), 0)
	if s.OtherDisk != 1 || s.OtherDiskIdleMS != 7 || s.Quiet != 0 || s.Total != 0 {
		t.Fatalf("сводка %+v", s)
	}
}
