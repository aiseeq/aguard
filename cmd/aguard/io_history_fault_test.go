package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/iowatch"
)

// Без coverage.json принятие только первых 64 КиБ даёт ложную паузу
// в пять минут и лишнее письмо. У FIFO чтение префикса успешно, но
// перемотка после подсчёта строк невозможна. У каталога падает само чтение.
func TestIOFault(t *testing.T) {
	for _, mode := range []string{"clean", "fifo", "dir"} {
		t.Run(mode, func(t *testing.T) {
			a, _ := testIOApp(t)
			s := testIOService(t, a)
			now := time.Now().UTC().Truncate(time.Second)
			var prefix bytes.Buffer
			for i := 1024; i > 0; i-- {
				at := now.Add(-5*time.Minute - time.Duration(i)*time.Second)
				fmt.Fprintf(&prefix, "{\"at\":%q,\"wr_b\":12345678,\"rd_b\":12345}     \n", at.Format(time.RFC3339))
			}
			if prefix.Len() != 64<<10 {
				t.Fatal(prefix.Len())
			}
			var cases []iowatch.Case
			for _, ago := range []time.Duration{61 * time.Minute, 6 * time.Minute} {
				end := now.Add(-ago)
				cases = append(cases, iowatch.Case{Start: end.Add(-3 * time.Second), End: end, DurMS: 3000, UserFreeze: &iowatch.UserFreeze{Routed: true}})
			}
			if err := iowatch.SaveCases(s.path, cases); err != nil {
				t.Fatal(err)
			}
			written := make(chan error, 1)
			switch mode {
			case "fifo":
				if err := syscall.Mkfifo(s.seriesPath, 0600); err != nil {
					t.Fatal(err)
				}
				go func() { written <- os.WriteFile(s.seriesPath, prefix.Bytes(), 0600) }()
			case "dir":
				if err := os.Mkdir(s.seriesPath, 0700); err != nil {
					t.Fatal(err)
				}
			default:
				writeIOFile(t, s.seriesPath, prefix.String()+fmt.Sprintf("{\"at\":%q}\n", now.Add(-time.Second).Format(time.RFC3339)))
			}
			s.load()
			if mode == "fifo" {
				if err := <-written; err != nil {
					t.Fatal(err)
				}
			}
			want := 0
			if mode == "clean" {
				want = 1025
			}
			pending := s.route.Pending()
			actions := s.route.Tick(now)
			if s.series.Len() != want || !s.stoppedAt(now).Equal(now) || pending != 0 || len(actions) != 0 {
				t.Errorf("rows=%d stopped=%s pending=%d actions=%v", s.series.Len(), s.stoppedAt(now), pending, actions)
			}
			s.saveStop(now)
			if mode != "clean" {
				if _, err := os.Stat(s.seriesPath + ".broken"); err != nil {
					t.Error(err)
				}
			}
			if info, err := os.Stat(s.seriesPath); err != nil || !info.Mode().IsRegular() || want == 0 && info.Size() != 0 {
				t.Errorf("series after stop: %v %v", info, err)
			}
		})
	}
}

// Оставляем один дескриптор для .part. Второй для .profiles-* уже
// недоступен. Ограничение действует только во время часовой записи.
func lastFreeCopyHour(t *testing.T, s *ioService, now time.Time) {
	t.Helper()
	var limit syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_NOFILE, &limit); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	one := limit
	one.Cur = uint64(f.Fd()) + 1
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Setrlimit(syscall.RLIMIT_NOFILE, &one); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := syscall.Setrlimit(syscall.RLIMIT_NOFILE, &limit); err != nil {
			t.Fatal(err)
		}
	}()
	profileTestHour(t, s, now)
}

func TestLastFreeCopy(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	s := profileTestService(t, []iowatch.Profile{{Name: "A", End: now.Add(-time.Hour)}, {Name: "B", End: now.Add(-30 * time.Minute)}})
	finishTestProfile(s, now)
	lastFreeCopyHour(t, s, now)
	checkProfileFile(t, s.profilesPath, "A", "B", "new.service")
	// Имитируем аварийный перезапуск без saveStop.
	restart := testIOService(t, s.a)
	restart.load()
	checkProfileNames(t, historyAnswer(t, profileTestRequest(t, restart)).Profiles, "A", "B", "new.service")

	// Текущая служба должна пережить даже порчу опубликованной копии.
	damageProfiles(t, s, "short")
	checkProfileNames(t, historyAnswer(t, profileTestRequest(t, s)).Profiles, "A", "B", "new.service")
	profileTestHour(t, s, now.Add(time.Hour))
	checkProfileFile(t, s.profilesPath, "A", "B", "new.service")
	if files, err := filepath.Glob(s.profilesPath + ".*.part"); err != nil || len(files) != 0 {
		t.Fatalf("leftovers %v %v", files, err)
	}
}
