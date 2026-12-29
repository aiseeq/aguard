package transcriptrotate

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/policy"
	"github.com/aiseeq/akit/v2/transcriptdb"
)

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

type killed struct{}

// killAt обрывает проход на n-м шаге, как остановка процесса; false — до шага n проход не дошёл.
func (w *actWorld) killAt(n int, run func()) (hit bool) {
	w.t.Helper()
	count := 0
	w.hooks.Act.step = func(step string) {
		if step == "read" { // чтение ничего не меняет
			return
		}
		if count++; count == n {
			panic(killed{})
		}
	}
	defer func() {
		w.hooks.Act.step = nil
		if r := recover(); r != nil {
			if _, ok := r.(killed); !ok {
				panic(r)
			}
			hit = true
		}
	}()
	run()
	return false
}

// whole — сессия целиком в одном из двух мест, содержимое прежнее.
func (w *actWorld) whole(when string) {
	w.t.Helper()
	want := map[string]string{w.main: "main\n", w.sub: "sub\n", w.meta: `{"agent":1}`, w.tool: "tool output"}
	trash := w.trashed()
	if n := w.inPlace(); n+len(trash) != 4 || n != 0 && n != 4 {
		w.t.Fatalf("%s: на месте %d, в корзине %d", when, n, len(trash))
	}
	for path, body := range want {
		if p, ok := trash[path]; ok {
			path = p
		}
		if string(diskBytes(w.t, path)) != body {
			w.t.Fatalf("%s: %s изменён", when, path)
		}
	}
	dirs, err := w.hooks.Act.entries()
	w.ok(err)
	if len(dirs) != len(trash)/4 {
		w.t.Fatalf("%s: папок корзины %d при %d файлах", when, len(dirs), len(trash))
	}
	for _, dir := range dirs {
		if m, err := w.hooks.Act.readManifest(dir); err != nil || !m.Done {
			w.t.Fatalf("%s: манифест не закрыт: %+v %v", when, m, err)
		}
	}
}

// Остановка после каждого шага переноса, а затем после каждого шага разбора: сессия целиком в корзине или на месте.
func TestKillDuringMove(t *testing.T) {
	const busy = `{"heartbeat":"2026-12-01T15:00:00Z","unread":[],"lag_bytes":1,"error":"","blobs_left":0,"blob_error":""}` // сам разбор, без нового переноса
	steps := 0
	for n := 1; ; n++ {
		w := newActWorld(t)
		w.verified()
		if !w.killAt(n, func() { w.mustPass(3 * time.Hour) }) {
			break
		}
		steps++
		for k := 1; ; k++ {
			w.loader = busy
			if !w.killAt(k, func() { w.mustPass(3 * time.Hour) }) {
				break
			}
		}
		w.whole(fmt.Sprintf("шаг %d", n))
		w.loader = ""
		w.mustPass(3 * time.Hour)
		if w.whole("следующий проход"); len(w.trashed()) != 4 {
			t.Fatalf("шаг %d: следующий проход не перенёс сессию", n)
		}
	}
	if steps != 8 { // mkdir, manifest, 4 rename, done, state
		t.Fatalf("шагов %d", steps)
	}
}

func TestKillDuringSweep(t *testing.T) {
	for n := 1; ; n++ {
		w := newActWorld(t)
		w.moved()
		hit := w.killAt(n, func() { w.mustPass(10 * time.Hour) })
		w.mustPass(10 * time.Hour)
		if dirs, err := w.hooks.Act.entries(); err != nil || len(dirs) != 0 || w.inPlace() != 0 {
			t.Fatalf("шаг %d: корзина не разобрана: %v %v", n, dirs, err)
		}
		if !hit {
			break
		}
	}
}

// Процесс открывает файл посреди переноса: перенос откатывается, открывший ждал и получил целый файл на месте.
func TestOpenDuringMoveGoesBack(t *testing.T) {
	w := newActWorld(t)
	w.verified()
	opened := make(chan error, 1)
	first := true
	w.hooks.Act.step = func(step string) {
		if step != "rename" || !first {
			return
		}
		first = false
		go func() {
			f, err := os.OpenFile(w.main, os.O_WRONLY|os.O_APPEND, 0) // main уходит последним и ещё на месте
			if err == nil {
				_, err = f.WriteString("late\n")
				err = errors.Join(err, f.Close())
			}
			opened <- err
		}()
		w.waitBroken(w.main)
	}
	res := w.mustPass(3 * time.Hour)
	if first {
		t.Fatalf("до переноса не дошло: %s", res.Act)
	}
	w.ok(<-opened)
	w.stays(res, stayOpen)
	if string(diskBytes(t, w.main)) != "main\nlate\n" {
		t.Fatalf("дозапись потеряна: %q", diskBytes(t, w.main))
	}
}

// waitBroken ждёт, пока ядро отметит чужую попытку открыть файл: /proc/locks показывает разрыв аренды.
func (w *actWorld) waitBroken(path string) {
	w.t.Helper()
	st, err := os.Stat(path)
	w.ok(err)
	_, inode, _ := strings.Cut(fileInodeKey(st), ":")
	for range 500 {
		locks, err := os.ReadFile("/proc/locks")
		w.ok(err)
		for line := range strings.Lines(string(locks)) {
			if strings.Contains(line, "BREAKING") && strings.Contains(line, ":"+inode+" ") {
				return
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	w.t.Error("аренду никто не разрывает")
}

// openBeforeRelease открывает файл на дозапись до конца переноса: открытие ждёт, а дескриптор смотрит уже в корзину.
func (w *actWorld) openBeforeRelease(path string) *os.File {
	w.t.Helper()
	w.verified()
	got := make(chan *os.File, 1)
	w.hooks.Act.step = func(step string) {
		if step != "done" {
			return
		}
		place := w.trashed()[path]
		go func() {
			f, err := os.OpenFile(place, os.O_WRONLY|os.O_APPEND, 0)
			if err != nil {
				w.t.Error(err)
			}
			got <- f
		}()
		w.waitBroken(place)
	}
	if res := w.mustPass(3 * time.Hour); res.Act.Moved != 1 {
		w.t.Fatal(res.Act)
	}
	w.hooks.Act.step = nil
	return <-got
}

// Дозапись через дескриптор, полученный до конца переноса: пока он открыт, вся запись ждёт; затем вся сессия
// возвращается с дописанным. Отдельно от неё не удаляется ни один файл.
func TestAppendThroughOldDescriptorReturnsSession(t *testing.T) {
	w := newActWorld(t)
	f := w.openBeforeRelease(w.main)
	_, err := f.WriteString("appended\n")
	w.ok(err)
	if res := w.mustPass(10 * time.Hour); res.Act.Kept != 4 || res.Act.Deleted != 0 || len(w.trashed()) != 4 {
		t.Fatalf("открытый файл корзины: %s", res.Act)
	}
	w.ok(f.Close())
	res := w.mustPass(11 * time.Hour)
	if res.Act.Returned != 4 || res.Act.Deleted != 0 || w.inPlace() != 4 || string(diskBytes(t, w.main)) != "main\nappended\n" || len(w.trashed()) != 0 {
		t.Fatalf("сессия не вернулась: %s %v", res.Act, res.Errors)
	}
}

// Пока старый файл в корзине, на его месте появился новый: ни один не перезаписан.
func TestNewFileAtOldPath(t *testing.T) {
	t.Run("старый дописан", func(t *testing.T) {
		w := newActWorld(t)
		f := w.openBeforeRelease(w.main)
		_, err := f.WriteString("appended\n")
		w.ok(errors.Join(err, f.Close()))
		w.write(w.main, "new session\n")
		res := w.mustPass(10 * time.Hour)
		if place := w.trashed()[w.main]; place == "" || string(diskBytes(t, place)) != "main\nappended\n" {
			t.Fatalf("старый файл пропал: %s", res.Act)
		}
		if string(diskBytes(t, w.main)) != "new session\n" || res.Act.Kept != 1 || len(res.Errors) == 0 {
			t.Fatalf("новый файл %q, %s %v", diskBytes(t, w.main), res.Act, res.Errors)
		}
	})
	t.Run("старый совпал", func(t *testing.T) {
		w := newActWorld(t)
		w.moved()
		w.write(w.main, "new session\n")
		if res := w.mustPass(10 * time.Hour); res.Act.Deleted != 4 || string(diskBytes(t, w.main)) != "new session\n" {
			t.Fatalf("новый файл %q, %s", diskBytes(t, w.main), res.Act)
		}
	})
	t.Run("откат прерванного переноса", func(t *testing.T) {
		w := newActWorld(t)
		w.verified()
		if !w.killAt(3, func() { w.mustPass(3 * time.Hour) }) { // mkdir, manifest, первый rename
			t.Fatal("шага нет")
		}
		var first string
		for path := range w.trashed() {
			first = path
		}
		w.write(first, "new file\n")
		w.loader = "{"
		res := w.mustPass(3 * time.Hour)
		if string(diskBytes(t, first)) != "new file\n" || len(w.trashed()) != 1 || len(res.Errors) == 0 {
			t.Fatalf("%v %v", w.trashed(), res.Errors)
		}
		// Откат закончен: оставшийся файл ждёт срока, как любой другой в корзине, и удаляется после сверки.
		w.loader = ""
		if res := w.mustPass(10 * time.Hour); res.Act.Deleted != 1 || len(w.trashed()) != 0 || string(diskBytes(t, first)) != "new file\n" {
			t.Fatalf("%s %v %v", res.Act, w.trashed(), res.Errors)
		}
	})
}

// Возврат, который не удался, не считается законченным: его доводит следующий проход, срок корзины к нему не относится.
func TestFailedReturnIsTriedAgain(t *testing.T) {
	w := newActWorld(t)
	w.moved()
	w.write(w.trashed()[w.main], "MAIN\n") // отличие от базы: запись возвращается
	session := strings.TrimSuffix(w.main, ".jsonl")
	aside := filepath.Join(t.TempDir(), "aside")
	w.ok(os.Rename(session, aside))
	w.ok(os.Symlink(aside+"-none", session)) // вместо папки сессии — ссылка в никуда: subagents и tool-results не вернуть
	if res := w.mustPass(10 * time.Hour); res.Act.Returned != 1 || res.Act.Kept != 3 || res.Act.Deleted != 0 || len(w.trashed()) != 3 {
		t.Fatalf("%s %v", res.Act, res.Errors)
	}
	w.ok(os.Remove(session))
	if res := w.mustPass(11 * time.Hour); res.Act.Deleted != 0 || w.inPlace() != 4 || len(w.trashed()) != 0 {
		t.Fatalf("возврат не доведён: %s %v", res.Act, res.Errors)
	}
}

// Перед удалением: хоть один файл отличается от базы — возвращается вся сессия; база не ответила — вся запись ждёт.
func TestSweepComparesAgain(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(w *actWorld)
		fails  bool
		back   bool
	}{
		{"tl называет другую сумму", func(w *actWorld) {
			w.list = func(path string) ([]Stored, error) {
				list, err := w.stored(path)
				list[0].SHA256 = sha256Hex("other")
				return list, err
			}
		}, false, true},
		{"tl файла не называет", func(w *actWorld) {
			w.list = func(path string) ([]Stored, error) {
				list, err := w.stored(path)
				return list[1:], err
			}
		}, false, true},
		{"файл корзины изменён", func(w *actWorld) { w.write(w.trashed()[w.sub], "SUB\n") }, false, true},
		{"ошибка tl", func(w *actWorld) {
			w.list = func(string) ([]Stored, error) { return nil, errors.New("exit status 2") }
		}, false, false},
		{"пустой список", func(w *actWorld) {
			w.list = func(string) ([]Stored, error) { return nil, nil }
		}, false, false},
		{"база не отвечает", func(w *actWorld) { w.db.filesErr = transcriptdb.ErrUnavailable }, true, false},
		{"реестр не читается", func(w *actWorld) { w.registry.err = errors.New("broken") }, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newActWorld(t)
			w.moved()
			tc.change(w)
			res, err := w.pass(10 * time.Hour)
			inPlace, returned := 0, 0
			if tc.back {
				inPlace, returned = 4, 4
			}
			if (err != nil) != tc.fails || res.Act.Deleted != 0 || w.inPlace() != inPlace || res.Act.Returned != returned || len(w.trashed()) != 4-inPlace {
				t.Fatalf("err=%v, на месте %d, в корзине %d, %s %v", err, w.inPlace(), len(w.trashed()), res.Act, res.Errors)
			}
		})
	}
}

// Файл корзины открыли или заменили после сверки: до первого удаления — не удаляется ничего, между удалениями —
// остаётся он сам.
func TestTrashFileTakenAfterCheck(t *testing.T) {
	for _, step := range []string{"checked", "sweep"} {
		left := map[string]int{"checked": 4, "sweep": 1}[step]
		t.Run("открыт "+step, func(t *testing.T) {
			w := newActWorld(t)
			w.moved()
			place, opened, hit := w.trashed()[w.main], make(chan error, 1), false
			w.hooks.Act.step = func(s string) {
				if s != step || hit {
					return
				}
				hit = true
				go func() {
					f, err := os.OpenFile(place, os.O_WRONLY|os.O_APPEND, 0)
					if err == nil {
						_, err = f.WriteString("late\n")
						err = errors.Join(err, f.Close())
					}
					opened <- err
				}()
				w.waitBroken(place)
			}
			res := w.mustPass(10 * time.Hour)
			if !hit {
				t.Fatalf("до удаления не дошло: %s", res.Act)
			}
			w.ok(<-opened)
			if len(w.trashed()) != left || res.Act.Deleted != 4-left || res.Act.Kept != left || string(diskBytes(t, place)) != "main\nlate\n" {
				t.Fatalf("в корзине %v, %s", w.trashed(), res.Act)
			}
		})
		t.Run("заменён "+step, func(t *testing.T) {
			w := newActWorld(t)
			w.moved()
			place, hit := w.trashed()[w.main], false
			w.hooks.Act.step = func(s string) {
				if s == step && !hit {
					hit = true
					fresh := filepath.Join(w.home, "fresh")
					w.write(fresh, "another")
					w.ok(os.Rename(fresh, place))
				}
			}
			res := w.mustPass(10 * time.Hour)
			if len(w.trashed()) != left || res.Act.Kept != left || string(diskBytes(t, place)) != "another" {
				t.Fatalf("в корзине %v, %s", w.trashed(), res.Act)
			}
		})
	}
}

// Файл открывают, пока его или соседний читают под арендой: чтение бросают сразу, сессия остаётся.
func TestReadingLetsOpenerIn(t *testing.T) {
	for _, name := range []string{"main", "tool"} {
		t.Run(name, func(t *testing.T) {
			w := newActWorld(t)
			w.blob(w.tool, strings.Repeat("x", 5*sumPart)) // читается раньше main
			path := map[string]string{"main": w.main, "tool": w.tool}[name]
			opened, reads := make(chan error, 1), 0
			w.hooks.Act.step = func(step string) {
				if step != "read" {
					return
				}
				if reads++; reads > 3 { // два малых файла subagents и первая часть большого
					t.Error("чтение продолжается, хотя файл ждут")
				}
				if reads < 3 {
					return
				}
				go func() {
					f, err := os.Open(path)
					if err == nil {
						err = f.Close()
					}
					opened <- err
				}()
				w.waitBroken(path)
			}
			w.stays(w.mustPass(0), stayOpen)
			if reads < 3 {
				t.Fatalf("чтений %d", reads)
			}
			w.ok(<-opened)
		})
	}
}

// Прерванный откат переноса доводится до возврата, хотя все файлы ещё в корзине.
func TestKillBeforeRollback(t *testing.T) {
	w := newActWorld(t)
	w.verified()
	opened, renames := make(chan error, 1), 0
	w.hooks.Act.step = func(step string) {
		switch step {
		case "rename":
			if renames++; renames == 4 {
				place := w.trashed()[w.main]
				go func() {
					f, err := os.OpenFile(place, os.O_WRONLY|os.O_APPEND, 0)
					if err == nil {
						_, err = f.WriteString("late\n")
						err = errors.Join(err, f.Close())
					}
					opened <- err
				}()
				w.waitBroken(place)
			}
		case "way":
			panic(killed{})
		}
	}
	func() {
		defer func() {
			if r := recover(); r != (killed{}) {
				t.Fatalf("откат не начат: %v", r)
			}
		}()
		w.mustPass(3 * time.Hour)
	}()
	w.ok(<-opened)
	w.hooks.Act.step, w.loader = nil, "{"
	if len(w.trashed()) != 4 {
		t.Fatalf("в корзине %v", w.trashed())
	}
	w.mustPass(3 * time.Hour)
	if w.inPlace() != 4 || len(w.trashed()) != 0 || string(diskBytes(t, w.main)) != "main\nlate\n" {
		t.Fatalf("откат не доведён: на месте %d, в корзине %v", w.inPlace(), w.trashed())
	}
}

// Режим log доводит прерванное и называет непустую корзину, но не разбирает её; off не делает ничего.
func TestLogFinishesWhatWasCut(t *testing.T) {
	w := newActWorld(t)
	w.verified()
	if !w.killAt(4, func() { w.mustPass(3 * time.Hour) }) || len(w.trashed()) != 2 {
		t.Fatalf("перенос не прерван: %v", w.trashed())
	}
	before := w.tree()
	w.config.Mode = "off"
	if w.mustPass(3 * time.Hour); !maps.Equal(before, w.tree()) {
		t.Fatal("off что-то изменил")
	}
	w.config.Mode = "log"
	if res := w.mustPass(3 * time.Hour); res.Act.Trash != 0 || len(res.Moves) != 1 {
		t.Fatalf("%s %v", res.Act, res.Moves)
	}
	if w.whole("после log"); w.inPlace() != 4 {
		t.Fatal("перенос не откачен")
	}
	w.config.Mode = modeAct
	if res := w.mustPass(4 * time.Hour); res.Act.Moved != 1 {
		t.Fatal(res.Act)
	}
	w.config.Mode = "log"
	if res := w.mustPass(100 * time.Hour); res.Act.Trash != 1 || res.Act.TrashBytes != 31 || res.Act.Deleted != 0 || len(w.trashed()) != 4 {
		t.Fatalf("%s", res.Act)
	}
}

// База не отвечает — корзина в отчёте всё равно посчитана.
func TestTrashCountedWithoutDatabase(t *testing.T) {
	w := newActWorld(t)
	w.moved()
	w.db.filesErr = transcriptdb.ErrUnavailable
	for _, mode := range []string{"log", modeAct} {
		w.config.Mode = mode
		if res, err := w.pass(4 * time.Hour); err == nil || res.Act.Trash != 1 || res.Act.TrashBytes != 31 {
			t.Errorf("%s: %s %v", mode, res.Act, err)
		}
	}
}

func TestDamagedManifestAndForeignFiles(t *testing.T) {
	edit := func(old, text string) func(string) string {
		return func(body string) string { return strings.Replace(body, old, text, 1) }
	}
	for name, change := range map[string]func(string) string{
		"оборван":        func(body string) string { return body[:len(body)/2] },
		"пуст":           func(string) string { return "" },
		"не та версия":   edit(`"version": 1`, `"version": 2`),
		"путь вне папки": edit(`/.claude/projects/-p/`, `/../../`),
		"путь не приведён": func(body string) string {
			return strings.ReplaceAll(body, "/.claude/projects/", "/.claude/./projects/")
		},
		"неизвестный путь возврата": edit(`"way": "trash"`, `"way": "away"`),
		"сумма не sha256":           edit(sha256Hex("main\n"), "abc"),
		"нет транскрипта":           edit(`"unit": "`, `"unit": "/x`),
		"нет файла":                 nil,
	} {
		t.Run(name, func(t *testing.T) {
			w := newActWorld(t)
			w.moved()
			dirs, err := w.hooks.Act.entries()
			w.ok(err)
			path := filepath.Join(dirs[0], manifestName)
			if change == nil {
				w.ok(os.Remove(path))
			} else {
				w.ok(os.WriteFile(path, []byte(change(string(diskBytes(t, path)))), 0o600))
			}
			res := w.mustPass(10 * time.Hour)
			if res.Act.Deleted != 0 || len(w.trashed()) != 4 || len(res.Errors) == 0 || res.Act.Damaged != 1 {
				t.Fatalf("в корзине %d, %s %v", len(w.trashed()), res.Act, res.Errors)
			}
		})
	}
	t.Run("чужие файлы", func(t *testing.T) {
		w := newActWorld(t)
		w.moved()
		dirs, err := w.hooks.Act.entries()
		w.ok(err)
		trash := w.hooks.Act.trashDir()
		foreign := []string{filepath.Join(dirs[0], "mine.txt"), filepath.Join(filepath.Dir(w.trashed()[w.tool]), "mine.txt"), filepath.Join(trash, "mine.txt"),
			filepath.Join(trash, "mine", "deep.txt"), filepath.Join(trash, "20260101T000000.000000000Z", "mine.txt")}
		for _, path := range foreign {
			w.write(path, "mine")
		}
		if res := w.mustPass(10 * time.Hour); res.Act.Deleted != 4 || res.Act.Damaged != 1 { // папка с временем в имени, но без манифеста
			t.Fatal(res.Act)
		}
		w.mustPass(20 * time.Hour)
		for _, path := range foreign {
			if string(diskBytes(t, path)) != "mine" {
				t.Errorf("%s тронут", path)
			}
		}
	})
}

// Файл заменили между проверкой и rename: новый возвращается на своё место вместе со всей сессией.
func TestReplacedDuringMoveGoesBack(t *testing.T) {
	w := newActWorld(t)
	w.verified()
	w.hooks.Act.step = func(step string) {
		if step == "manifest" {
			fresh := w.tool + ".new"
			w.write(fresh, "replaced")
			w.ok(os.Rename(fresh, w.tool))
		}
	}
	w.stays(w.mustPass(3*time.Hour), stayChanged)
	if string(diskBytes(t, w.tool)) != "replaced" {
		t.Fatalf("новый файл: %q", diskBytes(t, w.tool))
	}
}

// Замок корзины занят другим процессом: ни перенос, ни удаление, ни возврат ничего не трогают.
func TestTrashLockIsHonoured(t *testing.T) {
	hold := func(w *actWorld) {
		unlock, err := w.hooks.Act.lockTrash(t.Context())
		w.ok(err)
		w.t.Cleanup(unlock)
		w.timeout = 300 * time.Millisecond
	}
	t.Run("перенос", func(t *testing.T) {
		w := newActWorld(t)
		w.verified()
		hold(w)
		res, err := w.pass(3 * time.Hour)
		if w.stays(res, ""); err == nil && len(res.Errors) == 0 {
			t.Fatal("занятый замок не назван в отчёте")
		}
	})
	t.Run("корзина", func(t *testing.T) {
		w := newActWorld(t)
		w.moved()
		hold(w)
		if _, err := w.pass(10 * time.Hour); !errors.Is(err, context.DeadlineExceeded) || len(w.trashed()) != 4 {
			t.Fatalf("%v %v", err, w.trashed())
		}
		ctx, cancel := context.WithTimeout(t.Context(), w.timeout)
		defer cancel()
		if paths, err := w.hooks.Act.Restore(ctx, actSession); !errors.Is(err, context.DeadlineExceeded) || len(paths) != 0 || w.inPlace() != 0 {
			t.Fatalf("%v %v", paths, err)
		}
	})
}

func TestRestoreFromTrash(t *testing.T) {
	t.Run("сессия в корзине дважды", func(t *testing.T) {
		w := newActWorld(t)
		w.moved()
		w.write(w.main, "main\n")
		w.config.TrashAge = policy.Duration(1000 * time.Hour)
		w.mustPass(4 * time.Hour)
		w.backup(w.start.Add(5 * time.Hour))
		w.mustPass(7 * time.Hour)
		dirs, err := w.hooks.Act.entries()
		w.ok(err)
		if len(dirs) != 2 {
			t.Fatalf("записей %d", len(dirs))
		}
		if paths, err := w.hooks.Act.Restore(t.Context(), actSession); err == nil || len(paths) != 0 || !strings.Contains(err.Error(), dirs[1]) {
			t.Fatalf("%v %v", paths, err)
		}
		if paths, err := w.hooks.Act.Restore(t.Context(), dirs[1]); err != nil || len(paths) != 1 || paths[0] != w.main {
			t.Fatalf("%v %v", paths, err)
		}
	})
	t.Run("по id, пути и папке", func(t *testing.T) {
		for _, which := range []func(w *actWorld, dir string) string{
			func(*actWorld, string) string { return actSession },
			func(w *actWorld, _ string) string { return w.main },
			func(w *actWorld, _ string) string { return w.tool },
			func(_ *actWorld, dir string) string { return dir },
		} {
			w := newActWorld(t)
			w.moved()
			dirs, err := w.hooks.Act.entries()
			w.ok(err)
			began := time.Now().Add(-time.Minute)
			paths, err := w.hooks.Act.Restore(t.Context(), which(w, dirs[0]))
			if err != nil || len(paths) != 4 {
				t.Fatalf("%v %v", paths, err)
			}
			w.whole("возврат")
			if st, err := os.Stat(w.main); err != nil || st.ModTime().Before(began) {
				t.Fatalf("время файла прежнее: следующий проход унёс бы его снова: %v %v", st.ModTime(), err)
			}
		}
	})
	t.Run("путь занят", func(t *testing.T) {
		w := newActWorld(t)
		w.moved()
		w.write(w.main, "new session\n")
		before := w.tree()
		delete(before, filepath.Join(w.hooks.Act.Dir, "trash.lock"))
		if paths, err := w.hooks.Act.Restore(t.Context(), actSession); !errors.Is(err, errTaken) || len(paths) != 0 {
			t.Fatalf("%v %v", paths, err)
		}
		after := w.tree()
		for path, body := range before {
			if after[path] != body {
				t.Errorf("%s изменён", path)
			}
		}
	})
	t.Run("нет такой", func(t *testing.T) {
		w := newActWorld(t)
		w.moved()
		if _, err := w.hooks.Act.Restore(t.Context(), "22222222-2222-4222-8222-222222222222"); err == nil || w.inPlace() != 0 {
			t.Fatal("возвращено чужое")
		}
	})
	// Возврат, оборванный на любом шаге, доводится и после срока корзины; затем сессия не уходит снова.
	t.Run("прерван", func(t *testing.T) {
		steps := 0
		for n := 1; ; n++ {
			w := newActWorld(t)
			w.moved()
			if !w.killAt(n, func() {
				if _, err := w.hooks.Act.Restore(t.Context(), actSession); err != nil {
					t.Error(err)
				}
			}) {
				break
			}
			steps++
			w.mustPass(20 * time.Hour)
			if w.whole(fmt.Sprintf("шаг %d", n)); w.inPlace() != 4 {
				t.Fatalf("шаг %d: возврат не доведён", n)
			}
		}
		if steps != 5 { // манифест, 4 rename
			t.Fatalf("шагов %d", steps)
		}
	})
	t.Run("часть уже удалена", func(t *testing.T) {
		cut := func(t *testing.T) *actWorld {
			w := newActWorld(t)
			w.moved()
			if !w.killAt(3, func() { w.mustPass(10 * time.Hour) }) || len(w.trashed()) != 2 { // checked, два удаления
				t.Fatalf("удаление не прервано: %v", w.trashed())
			}
			return w
		}
		w := cut(t)
		left := w.trashed()
		paths, err := w.hooks.Act.Restore(t.Context(), actSession)
		if err == nil || len(paths) != 2 || w.inPlace() != 2 || len(w.trashed()) != 0 {
			t.Fatalf("%v %v", paths, err)
		}
		for _, path := range w.files() {
			if _, was := left[path]; was == (strings.Contains(err.Error(), path+",") || strings.Contains(err.Error(), path+";")) || was != slices.Contains(paths, path) {
				t.Errorf("%s: %v, возвращены %v", path, err, paths)
			}
		}
		if !strings.Contains(err.Error(), "tl restore "+w.main+" --to") {
			t.Errorf("нет подсказки: %v", err)
		}
		// На месте удалённого файла новый: в корзине прежнего всё равно нет, он тоже назван.
		w = cut(t)
		for _, path := range w.files() {
			if w.trashed()[path] == "" {
				w.write(path, "new\n")
			}
		}
		if _, err := w.hooks.Act.Restore(t.Context(), actSession); err == nil || !strings.Contains(err.Error(), "tl restore "+w.main+" --to") {
			t.Errorf("удалённые не названы: %v", err)
		}
		// Остаток записи, отличающийся от базы, возвращает и проход — с тем же предупреждением.
		w = cut(t)
		w.write(w.trashed()[w.main], "MAIN\n")
		if res := w.mustPass(11 * time.Hour); res.Act.Returned != 2 || res.Act.Deleted != 0 || !strings.Contains(strings.Join(res.Errors, "\n"), "tl restore "+w.main+" --to") {
			t.Fatalf("%s %v", res.Act, res.Errors)
		}
	}) // Пока проход ждёт список базы, возврат той же записи начат и оборван: удалять её остаток нельзя.
	t.Run("прерван, пока проход ждёт список", func(t *testing.T) {
		for n := 1; n <= 5; n++ {
			w := newActWorld(t)
			w.moved()
			cut := false
			w.list = func(path string) ([]Stored, error) {
				if !cut {
					cut = true
					if !w.killAt(n, func() { _, _ = w.hooks.Act.Restore(t.Context(), actSession) }) {
						t.Errorf("шаг %d: возврат не оборван", n)
					}
				}
				return w.stored(path)
			}
			if res := w.mustPass(10 * time.Hour); !cut || res.Act.Deleted != 0 {
				t.Errorf("шаг %d: %s", n, res.Act)
			}
			w.mustPass(11 * time.Hour)
			if w.whole(fmt.Sprintf("шаг %d", n)); w.inPlace() != 4 {
				t.Errorf("шаг %d: возврат не доведён", n)
			}
		}
	})
	t.Run("часть удалена и возврат прерван", func(t *testing.T) {
		w := newActWorld(t)
		w.moved()
		if !w.killAt(3, func() { w.mustPass(10 * time.Hour) }) || !w.killAt(2, func() { _, _ = w.hooks.Act.Restore(t.Context(), actSession) }) {
			t.Fatal("не прервано")
		}
		if res := w.mustPass(11 * time.Hour); w.inPlace() != 2 || len(w.trashed()) != 0 || !strings.Contains(strings.Join(res.Errors, "\n"), "tl restore "+w.main+" --to") {
			t.Fatalf("на месте %d: %v", w.inPlace(), res.Errors)
		}
	})
}
