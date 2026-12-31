package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/policy"
	"github.com/aiseeq/aguard/internal/tmpexport"
)

const testGB = int64(1) << 30

func newPCDiskBench(t *testing.T) *pcBench {
	b := newPCBench(t)
	b.cfg.Tmp.PCDisk = policy.PCDiskConfig{Path: "/mnt/agents", Folders: []string{"/mnt/agents/home/u"},
		Low: policy.Size(100 * testGB), Urgent: policy.Size(40 * testGB), Tell: "alpha-master"}
	return b
}

// free — проход с таким свободным местом; в ответе — что он дописал в журнал.
func (b *pcBench) free(gb int64) string {
	b.t.Helper()
	b.reply.Disk = &tmpexport.Disk{Free: gb * testGB, Used: 7 * testGB, Folders: []tmpexport.Folder{
		{Path: "/a/sc2", Bytes: 7 * testGB, Err: "вышел срок 45s"}, {Path: "/a/run", Bytes: 300 * testGB}}}
	b.log.Reset()
	b.round()
	return b.log.String()
}

func TestTmpPCDiskLettersOncePerStep(t *testing.T) {
	b := newPCDiskBench(t)
	const letter = "написал бы"
	for i, s := range []struct {
		free   int64
		letter bool
		urgent bool
	}{
		{300, false, false}, {99, true, false}, {98, false, false},
		{102, false, false}, {99, false, false}, // колебание у порога
		{39, true, true}, {38, false, false}, {60, false, false}, {39, true, true}, // место вернулось выше срочного порога
		{200, false, false}, {99, true, false}, {300, false, false}, {10, true, true}, // сразу срочно — одно письмо
	} {
		got := b.free(s.free)
		if strings.Contains(got, letter) != s.letter || strings.Contains(got, "Срочно") != s.urgent {
			t.Fatalf("шаг %d, свободно %d ГБ: письмо ждали %v (срочно %v), журнал:\n%s", i, s.free, s.letter, s.urgent, got)
		}
		if s.letter && (!strings.Contains(got, "alpha-master") || !strings.Contains(got, "/a/run — 300 ГБ") || !strings.Contains(got, "/a/sc2 — посчитана не вся (вышел срок 45s), успели 7")) {
			t.Fatalf("письмо шага %d:\n%s", i, got)
		}
	}
}

// Размеры папок PC считает только ради письма.
func TestTmpPCDiskAsksSizesOnlyForLetter(t *testing.T) {
	b := newPCDiskBench(t)
	b.free(300)
	b.free(99)
	b.free(39)
	b.free(38)
	var got []int64
	for _, r := range b.asked {
		got = append(got, r.Disk.SizesBelow/testGB)
	}
	// до первого письма — порог 100, после него — 40, после срочного размеры не нужны
	if len(got) != 4 || got[0] != 100 || got[1] != 100 || got[2] != 40 || got[3] != 0 {
		t.Fatalf("пороги размеров = %v", got)
	}
}

func TestTmpPCDiskFailureIsVisibleAndNotALetter(t *testing.T) {
	b := newPCDiskBench(t)
	for _, c := range []struct {
		disk *tmpexport.Disk
		want string
	}{{nil, "не ответил"}, {&tmpexport.Disk{Err: "диск не смонтирован"}, "не смонтирован"}} {
		b.reply.Disk = c.disk
		b.log.Reset()
		b.round()
		if got := b.log.String(); !strings.Contains(got, "WARN") || !strings.Contains(got, c.want) || strings.Contains(got, "написал бы") {
			t.Fatalf("сбой %q: %s", c.want, got)
		}
	}
	if got := b.free(300); !strings.Contains(got, "восстановилось") {
		t.Fatalf("восстановление не видно: %s", got)
	}
}

// Негодный снимок /tmp не прячет нехватку места; без настройки о диске не спрашивают.
func TestTmpPCDiskIndependentOfSnapshotAndOffByDefault(t *testing.T) {
	b := newPCDiskBench(t)
	b.reply.Snapshot.UnmarkedRoots = []string{"/tmp"}
	if got := b.free(50); !strings.Contains(got, "написал бы") {
		t.Fatalf("письма нет: %s", got)
	}
	off := newPCBench(t)
	if got := off.free(1); strings.Contains(got, "написал бы") || off.asked[0].Disk != nil {
		t.Fatalf("без настройки: %s", got)
	}
}

// Сокеты сессий в тесте ненастоящие: письмо не доходит, и повтор ждёт час, а PC не обходит папки каждый проход.
func TestTmpPCDiskUndeliveredRetriesInAnHour(t *testing.T) {
	b := newPCDiskBench(t)
	b.cfg.Tmp.Mode = policy.ModeAlert
	clock := b.now
	b.a.now = func() time.Time { return clock }
	next := func(d time.Duration) (string, int64) {
		clock = clock.Add(d)
		b.reply.At, b.reply.Snapshot.Updated = clock, clock
		got := b.free(50)
		return got, b.asked[len(b.asked)-1].Disk.SizesBelow
	}
	if got, sizes := next(0); !strings.Contains(got, "не доставлено") || !strings.Contains(got, "пробую лида") || sizes == 0 {
		t.Fatalf("первая попытка: sizes=%d %s", sizes, got)
	}
	if got, sizes := next(5 * time.Minute); strings.Contains(got, "не доставлено") || sizes >= 50*testGB {
		t.Fatalf("повтор раньше часа: sizes=%d %s", sizes, got)
	}
	if got, sizes := next(time.Hour); !strings.Contains(got, "не доставлено") || sizes == 0 {
		t.Fatalf("через час повтора нет: sizes=%d %s", sizes, got)
	}
}

func TestExportDisk(t *testing.T) {
	root := t.TempDir()
	for name, size := range map[string]int{"small": 10, "big/deep": 1 << 20, "nest/inner": 1 << 16} {
		path := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, make([]byte, size), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	a := &app{}
	ask := func(path, folders string, below int64) *tmpexport.Disk {
		return a.exportDisk(context.Background(), &tmpexport.DiskRequest{Path: path, Folders: []string{folders, filepath.Join(folders, "nest")}, SizesBelow: below})
	}
	if got := ask(root, root, 0); !strings.Contains(got.Err, "не смонтирован") || got.Free != 0 {
		t.Fatalf("обычная папка сошла за диск: %+v", got)
	}
	if got := ask(filepath.Join(root, "none"), root, 0); got.Err == "" {
		t.Fatalf("пропавшая точка: %+v", got)
	}
	if got := ask("/proc", root, 0); got.Err != "" || got.Folders != nil {
		t.Fatalf("точка монтирования: %+v", got)
	}
	a.isMount = func(string) (bool, error) { return true, nil }
	got := ask(root, root, 1<<62)
	if got.Err != "" || got.Free <= 0 || got.Used <= 0 || got.FoldersErr != "" || len(got.Folders) != 3 ||
		got.Folders[0].Path != filepath.Join(root, "big") || got.Folders[0].Bytes < 1<<20 || got.Folders[1].Path != filepath.Join(root, "nest", "inner") {
		t.Fatalf("место и папки: %+v", got)
	}
	if got := ask(root, filepath.Join(root, "none"), 1<<62); got.FoldersErr == "" || got.Err != "" || got.Free <= 0 {
		t.Fatalf("без папок место всё равно известно: %+v", got)
	}
	late, err := folderSizes(context.Background(), []string{root}, 0)
	if err != nil || len(late) != 3 || !strings.Contains(late[0].Err, "вышел срок") {
		t.Fatalf("срок: %+v %v", late, err)
	}
}

// Недоставленное «мало» не задерживает «срочно» (ревью pc-agents-folder-size-1230).
func TestTmpPCDiskUrgentDoesNotWaitForFailedLow(t *testing.T) {
	b := newPCDiskBench(t)
	b.cfg.Tmp.Mode = policy.ModeAlert
	if got := b.free(99); !strings.Contains(got, "не доставлено") {
		t.Fatalf("первая попытка: %s", got)
	}
	if got := b.free(98); strings.Contains(got, "не доставлено") {
		t.Fatalf("та же ступень раньше часа: %s", got)
	}
	if got := b.free(39); !strings.Contains(got, "не доставлено") || b.asked[2].Disk.SizesBelow != 40*testGB {
		t.Fatalf("срочное ждёт: sizes=%d %s", b.asked[2].Disk.SizesBelow, got)
	}
	if b.free(38); b.asked[3].Disk.SizesBelow != 0 {
		t.Fatalf("размеры для отложенного письма: %d", b.asked[3].Disk.SizesBelow)
	}
}

// PC молчал и до вопроса о размерах: неполадка та же, но «спрашивай без размеров» всё равно запоминается.
func TestTmpPCDiskNoSizesKeptWhenAlreadySilent(t *testing.T) {
	b := newPCDiskBench(t)
	b.err = errors.New("signal: killed")
	disk := b.cfg.Tmp.PCDisk
	b.cfg.Tmp.PCDisk = policy.PCDiskConfig{}
	b.round()
	b.cfg.Tmp.PCDisk = disk
	b.round()
	b.round()
	if first, second := b.asked[1].Disk.SizesBelow, b.asked[2].Disk.SizesBelow; first != 100*testGB || second != 0 {
		t.Fatalf("пороги размеров = %d, %d", first, second)
	}
}

// PC не ответил на вопрос с размерами — следующий вопрос без них, и письмо о месте всё равно уходит.
func TestTmpPCDiskLetterWithoutSizesAfterNoAnswer(t *testing.T) {
	b := newPCDiskBench(t)
	b.err = errors.New("signal: killed")
	for range 2 {
		b.log.Reset()
		b.round()
		if got := b.log.String(); strings.Contains(got, "написал бы") {
			t.Fatalf("письмо без замера: %s", got)
		}
	}
	b.err = nil
	b.reply.Disk = &tmpexport.Disk{Free: 50 * testGB, Used: testGB}
	b.log.Reset()
	b.round()
	if got := b.log.String(); !strings.Contains(got, "написал бы") || !strings.Contains(got, "Размеры папок не посчитаны") {
		t.Fatalf("письмо без размеров: %s", got)
	}
	b.free(300)
	b.free(300)
	var got []int64
	for _, r := range b.asked {
		got = append(got, r.Disk.SizesBelow/testGB)
	}
	if want := []int64{100, 0, 0, 40, 100}; !slices.Equal(got, want) {
		t.Fatalf("пороги размеров = %v, ждали %v", got, want)
	}
}

// Папки Docker открыты только root: их размер даёт sudo du, а посчитанное обходом остаётся: du -x не зашёл бы в подтома
// btrfs рядом с закрытой папкой (pc-disk-docker-folders-1231).
func TestFolderSizesAsksRootWhereDenied(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root прочитает любую папку")
	}
	const own = 1 << 20
	root, bin := t.TempDir(), t.TempDir()
	mixed, docker := filepath.Join(root, "cache"), filepath.Join(root, "docker")
	closed := filepath.Join(mixed, "closed")
	if err := os.MkdirAll(mixed, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(os.Mkdir(closed, 0), os.Mkdir(docker, 0), os.WriteFile(filepath.Join(mixed, "own"), make([]byte, own), 0o600)); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	const total = `printf '20000000\t%s/sub\00030000000\t%s\000' "$8" "$8"`
	for _, c := range []struct {
		name, script string
		bytes        int64
		err          string
	}{
		{"посчитал", `case "$1 $2 $4 $5 $6 $7 $8" in "-n timeout du -0xS -B1 -- ` + closed + `"|"-n timeout du -0xS -B1 -- ` + docker + `") ` + total + `;; *) exit 9;; esac`, 50000000, ""},
		{"файл исчез", total + `; echo "du: cannot access 'x': No such file or directory" >&2; exit 1`, 50000000, ""},
		{"исчезло всё", `echo "du: cannot access 'x': No such file or directory" >&2; exit 1`, 0, ""},
		{"пустая папка", `printf '0\t%s\000' "$8"`, 0, ""},
		{"прочитал не всё", total + `; echo "du: cannot read directory 'x': Input/output error" >&2; exit 1`, 50000000, "Input/output error"},
		{"оборвали", total + `; printf 777; exit 124`, 50000000, "exit status 124"},
		{"sudo отказал", `echo "sudo: a password is required" >&2; exit 1`, 0, "a password is required"},
		{"молча упал", `exit 1`, 0, "sudo du"},
		{"пустой ответ", `exit 0`, 0, "пустой ответ"},
		{"чужой ответ", `printf 'чужое\tx\000'`, 0, "чужое"},
	} {
		t.Run(c.name, func(t *testing.T) {
			if err := os.WriteFile(filepath.Join(bin, "sudo"), []byte("#!/bin/sh\n"+c.script+"\n"), 0o700); err != nil {
				t.Fatal(err)
			}
			got, err := folderSizes(context.Background(), []string{root}, time.Minute)
			if err != nil || len(got) != 2 {
				t.Fatalf("папки: %+v %v", got, err)
			}
			for _, f := range got {
				want := c.bytes
				if f.Path == mixed {
					want += own
				}
				if f.Bytes < want || f.Bytes > want+own/2 {
					t.Errorf("%s: %d байт, ждали около %d", f.Path, f.Bytes, want)
				}
				if (f.Err == "") != (c.err == "") || !strings.Contains(f.Err, c.err) || c.err != "" && !strings.Contains(f.Err, "permission denied") {
					t.Errorf("%s: ошибка %q, ждали %q", f.Path, f.Err, c.err)
				}
			}
		})
	}
}

func TestPCDiskMessageFoldsSmallFolders(t *testing.T) {
	c := &policy.PCDiskConfig{Path: "/mnt/agents", Low: policy.Size(100 * testGB), Urgent: policy.Size(40 * testGB)}
	d := &tmpexport.Disk{Free: 50 * testGB, Used: 900 * testGB}
	for i := range pcDiskListed + 3 {
		d.Folders = append(d.Folders, tmpexport.Folder{Path: fmt.Sprintf("/a/%02d", i), Bytes: 2 * testGB})
	}
	msg := pcDiskMessage(c, "pc", d, pcDiskLow)
	if !strings.Contains(msg, "/a/19 — ") || strings.Contains(msg, "/a/20") || !strings.Contains(msg, "- остальные записи (3) — 6.0 ГБ\n") {
		t.Errorf("свёртка: %s", msg)
	}
	d.Folders[pcDiskListed].Err = "вышел срок 45s"
	if msg = pcDiskMessage(c, "pc", d, pcDiskLow); !strings.Contains(msg, "6.0 ГБ, из них посчитаны не целиком: 1\n") {
		t.Errorf("недосчитанные в свёртке не видны: %s", msg)
	}
	d.Folders = d.Folders[:pcDiskListed]
	if msg = pcDiskMessage(c, "pc", d, pcDiskLow); strings.Contains(msg, "остальные") {
		t.Errorf("лишняя строка: %s", msg)
	}
}
