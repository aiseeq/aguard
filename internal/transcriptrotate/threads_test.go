package transcriptrotate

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

	"github.com/aiseeq/akit/v2/transcriptdb"
)

const (
	threadA = "aaaaaaaa-0000-7000-8000-000000000001"
	threadB = "aaaaaaaa-0000-7000-8000-000000000002"
	threadC = "aaaaaaaa-0000-7000-8000-000000000003"
)

// codexWorld — actWorld с двумя учётками Codex и их базами. Удаление, как настоящее, уносит сессии суб-агентов и файлы.
type codexWorld struct {
	*actWorld
	work, personal string // CODEX_HOME
	bases          map[string]Threads
	refuse         error    // чем отказывает удаление
	calls          []string // «учётка id» каждого вызова
}

func newCodexWorld(t *testing.T) *codexWorld {
	t.Helper()
	w := &codexWorld{actWorld: newActWorld(t), bases: map[string]Threads{}}
	w.work, w.personal = filepath.Join(w.home, ".codex"), filepath.Join(w.home, ".codex-personal")
	w.hooks.CodexDirs = []string{filepath.Join(w.work, "sessions"), filepath.Join(w.personal, "sessions")}
	for _, dir := range w.hooks.CodexDirs { // свежая сессия: папка на смонтированном диске не пуста
		w.write(filepath.Join(dir, "2026", "12", "01", "rollout-fresh.jsonl"), "fresh")
		w.bases[accountHome(dir)] = Threads{Children: map[string][]string{}}
	}
	w.hooks.Act.Threads = func(_ context.Context, home string) (Threads, error) { return w.bases[home], nil }
	w.hooks.Act.DeleteThread = func(_ context.Context, home, id string) error {
		w.calls = append(w.calls, filepath.Base(home)+" "+id)
		if w.refuse != nil {
			return w.refuse
		}
		w.drop(home, id)
		return nil
	}
	return w
}

func (w *codexWorld) drop(home, id string) {
	base := w.bases[home]
	base.List = slices.DeleteFunc(slices.Clone(base.List), func(t Thread) bool { return t.ID == id })
	w.bases[home] = base
	_ = os.Remove(w.rollout(home, id))
	for _, child := range base.Children[id] {
		w.drop(home, child)
	}
	delete(base.Children, id)
}

func (w *codexWorld) rollout(home, id string) string {
	return filepath.Join(home, "sessions", "2026", "11", "20", "rollout-2026-11-20T10-00-00-"+id+".jsonl")
}

// thread заводит старую сессию: файл, запись в ClickHouse и в базе учётки.
func (w *codexWorld) thread(home, id string, children ...string) string {
	w.t.Helper()
	path, base := w.rollout(home, id), w.bases[home]
	w.transcript(path, transcriptdb.KindCodexExt, "-home-x", id+"\n")
	base.List = append(base.List, Thread{ID: id, Rollout: path, Updated: w.start.Add(-200 * time.Hour)})
	base.Children[id] = children
	w.bases[home] = base
	return path
}

// orphan — та же сессия, но файла на диске уже нет.
func (w *codexWorld) orphan(home, id string, children ...string) string {
	w.t.Helper()
	path := w.thread(home, id, children...)
	w.ok(os.Remove(path))
	return path
}

func (w *codexWorld) called(want ...string) {
	w.t.Helper()
	if !slices.Equal(w.calls, want) {
		w.t.Fatalf("вызовы codex delete %q, ждали %q", w.calls, want)
	}
	w.calls = nil
}

// Сессия уходит из баз своей учётки в том же проходе, что файл в корзину; при отказе проход доходит до конца и следующий
// пробует снова.
func TestForgetThreadAfterMove(t *testing.T) {
	w := newCodexWorld(t)
	path := w.thread(w.personal, threadA)
	w.mustPass(0)
	w.called()
	w.backup(w.start.Add(time.Hour))
	w.refuse = errors.New("database is locked")
	res := w.mustPass(3 * time.Hour)
	if _, err := os.Lstat(path); err == nil || res.Act.Moved != 2 || res.Act.Forgotten != 0 || res.Act.Stays[threadError] != 1 ||
		!strings.Contains(strings.Join(res.Errors, "\n"), "database is locked") {
		t.Fatalf("%v %s %v", err, res.Act, res.Errors)
	}
	w.called(".codex-personal " + threadA)
	w.refuse = nil
	if res = w.mustPass(4 * time.Hour); res.Act.Forgotten != 1 || len(res.Errors) != 0 {
		t.Fatalf("%s %v", res.Act, res.Errors)
	}
	w.called(".codex-personal " + threadA)
	w.mustPass(5 * time.Hour)
	w.called()
}

// Файл вернулся на место после отказа: из баз ничего не удаляется, файл цел.
func TestForgetThreadFileIsBack(t *testing.T) {
	w := newCodexWorld(t)
	path := w.thread(w.work, threadA)
	w.mustPass(0)
	w.backup(w.start.Add(time.Hour))
	w.refuse = errors.New("отказ")
	w.mustPass(3 * time.Hour)
	w.refuse, w.calls = nil, nil
	if _, err := w.hooks.Act.Restore(t.Context(), threadA); err != nil {
		t.Fatal(err)
	}
	w.mustPass(4 * time.Hour)
	w.called()
	if string(diskBytes(t, path)) != threadA+"\n" {
		t.Fatal("файл сессии изменён")
	}
}

// Каждая причина оставить сессию без файла в базах; вызова codex delete нет.
func TestForgetThreadRefusals(t *testing.T) {
	for _, tc := range []struct {
		name, reason string
		change       func(w *codexWorld, path string)
	}{
		{"изменена недавно", threadYoung, func(w *codexWorld, _ string) { w.bases[w.work].List[0].Updated = w.start }},
		{"держит процесс", threadOpen, func(w *codexWorld, _ string) {
			lock := filepath.Join(w.work, "thread-writer-locks", threadA+".lock")
			w.write(lock, "")
			w.fakeOpen(lock)
		}},
		{"нет в ClickHouse", threadList, func(w *codexWorld, _ string) { // и сессия Claude тоже: её сбой обрывает переносы, а не уборку баз
			w.list = func(string) ([]Stored, error) { return nil, ErrUnlisted }
		}},
		{"в списке другой файл", threadList, func(w *codexWorld, _ string) {
			w.list = func(string) ([]Stored, error) { return []Stored{sumOf("/other.jsonl", "x")}, nil }
		}},
		{"файл в другой учётке", "", func(w *codexWorld, path string) {
			w.write(filepath.Join(w.personal, "sessions", "2026", "11", "21", filepath.Base(path)), "x")
		}},
		{"файл в архиве", "", func(w *codexWorld, path string) {
			w.write(filepath.Join(w.work, "archived_sessions", filepath.Base(path)), "x")
		}},
		{"файл появился после сверки", "", func(w *codexWorld, path string) {
			w.list = func(asked string) ([]Stored, error) {
				if asked == path {
					w.write(path, "back")
				}
				return w.stored(asked)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newCodexWorld(t)
			w.config.Age = w.config.Age / 7
			path := w.orphan(w.work, threadA)
			tc.change(w, path)
			res, _ := w.pass(0)
			w.called()
			if tc.reason != "" && res.Act.Stays[tc.reason] != 1 {
				t.Fatalf("причина %s не названа: %s %v", tc.reason, res.Act, res.Errors)
			}
			if tc.reason == "" && res.Act.Stays[threadError] != 0 {
				t.Fatalf("%s %v", res.Act, res.Errors)
			}
		})
	}
}

// Сессию, которой нет в ClickHouse, спрашивают раз в сутки: список базы дорог, а предупреждение повторялось бы ежечасно.
func TestForgetThreadUnlistedWaits(t *testing.T) {
	w := newCodexWorld(t)
	path := w.orphan(w.work, threadA)
	asked := 0
	w.list = func(p string) ([]Stored, error) {
		if p == path {
			asked++
			return nil, ErrUnlisted
		}
		return w.stored(p)
	}
	for _, step := range []struct {
		at   time.Duration
		want int
	}{{0, 1}, {time.Hour, 1}, {25 * time.Hour, 2}} {
		if res, _ := w.pass(step.at); asked != step.want || res.Act.Stays[threadList] != 1 {
			t.Fatalf("через %s спросили %d раз, ждали %d: %s", step.at, asked, step.want, res.Act)
		}
	}
	w.called()
}

// codex delete уносит и сессии суб-агентов с файлами: пока файл ребёнка на месте, родитель ждёт, а потом первым уходит ребёнок.
func TestForgetThreadChildFirst(t *testing.T) {
	w := newCodexWorld(t)
	w.orphan(w.work, threadA, threadB)
	child := w.thread(w.work, threadB)
	if res := w.mustPass(0); res.Act.Stays[threadChild] != 1 {
		t.Fatalf("%s %v", res.Act, res.Errors)
	}
	w.called()
	if string(diskBytes(t, child)) != threadB+"\n" {
		t.Fatal("файл ребёнка изменён")
	}
	w.ok(os.Remove(child))
	w.mustPass(time.Hour)
	w.called(".codex "+threadB, ".codex "+threadA)
}

// Строки ребёнка в базах нет, но связи ведут через него к внуку, чей файл на месте: удаление деда унесло бы этот файл.
func TestForgetThreadGrandchildOnDisk(t *testing.T) {
	w := newCodexWorld(t)
	w.orphan(w.work, threadA, threadB)
	w.bases[w.work].Children[threadB] = []string{threadC}
	w.write(w.rollout(w.work, threadC), "grandchild")
	if res := w.mustPass(0); res.Act.Stays[threadChild] != 1 {
		t.Fatalf("%s %v", res.Act, res.Errors)
	}
	w.called()
}

// Пробный проход называет сессию и ничего не удаляет; недоступная база одной учётки другой не мешает.
func TestForgetThreadDryRunAndBrokenBase(t *testing.T) {
	w := newCodexWorld(t)
	w.orphan(w.personal, threadA)
	threads := w.hooks.Act.Threads
	w.hooks.Act.Threads = func(ctx context.Context, home string) (Threads, error) {
		if home == w.work {
			return Threads{}, errors.New("database disk image is malformed")
		}
		return threads(ctx, home)
	}
	w.hooks.Act.DryRun = true
	res := w.mustPass(0)
	w.called()
	if res.Act.Forgotten != 1 || !strings.Contains(strings.Join(res.Moves, "\n"), "forget home=") || len(res.Errors) != 1 {
		t.Fatalf("%s %v %v", res.Act, res.Moves, res.Errors)
	}
	w.hooks.Act.DryRun = false
	w.mustPass(0)
	w.called(".codex-personal " + threadA)
}

// Папка сессий любой учётки пуста, пропала или не читается: её диск, похоже, не смонтирован. Целые файлы только кажутся
// удалёнными, поэтому базы обеих учёток не трогаем.
func TestForgetThreadSessionsNotMounted(t *testing.T) {
	for name, breaks := range map[string]func(w *codexWorld, dir string){
		"пуста":        func(w *codexWorld, dir string) { w.ok(os.Mkdir(dir, 0o700)) },
		"пропала":      func(*codexWorld, string) {},
		"битая ссылка": func(w *codexWorld, dir string) { w.ok(os.Symlink(dir+"-none", dir)) },
		"новая сессия в точке монтирования": func(w *codexWorld, dir string) {
			other, err := os.MkdirTemp("/dev/shm", "aguard-sessions-")
			w.ok(err)
			w.t.Cleanup(func() { _ = os.RemoveAll(other) })
			if same, err := sameDevice(other, w.home); err != nil || same {
				w.t.Skipf("другого диска для пробы нет: %v", err)
			}
			w.write(filepath.Join(other, "2026", "12", "31", "rollout-new.jsonl"), "new")
			w.ok(os.Symlink(other, dir))
		},
		"ссылка вместо папки": func(w *codexWorld, dir string) {
			w.ok(os.Mkdir(dir, 0o700))
			w.ok(os.Symlink(dir+"-away/2026", filepath.Join(dir, "2026")))
		},
		"закрытая папка": func(w *codexWorld, dir string) {
			w.ok(os.MkdirAll(filepath.Join(dir, "2026"), 0o700))
			w.ok(os.Chmod(filepath.Join(dir, "2026"), 0))
		},
	} {
		t.Run(name, func(t *testing.T) {
			w := newCodexWorld(t)
			w.orphan(w.work, threadA)
			w.orphan(w.personal, threadB)
			dir := filepath.Join(w.personal, "sessions")
			w.ok(os.Rename(dir, dir+"-away"))
			breaks(w, dir)
			t.Cleanup(func() { _ = os.Chmod(filepath.Join(dir, "2026"), 0o700) })
			res := w.mustPass(0)
			w.called()
			if res.Act.Forgotten != 0 || !strings.Contains(strings.Join(res.Errors, "\n"), "базы Codex не тронуты") {
				t.Fatalf("%s %v", res.Act, res.Errors)
			}
		})
	}
}

// tl не ответил — это не «сессии нет»: следующий проход спрашивает снова. После трёх сбоев подряд проход больше не пробует,
// а в следующем начинает с тех, до кого не дошёл.
func TestForgetThreadToolFails(t *testing.T) {
	ids := []string{threadA, threadB, threadC, "aaaaaaaa-0000-7000-8000-000000000004", "aaaaaaaa-0000-7000-8000-000000000005"}
	for name, fail := range map[string]func(w *codexWorld, err error){
		"tl":    func(w *codexWorld, err error) { w.list = failFor(w, err) },
		"codex": func(w *codexWorld, err error) { w.refuse = err },
	} {
		t.Run(name, func(t *testing.T) {
			w := newCodexWorld(t)
			for _, id := range ids {
				w.orphan(w.work, id)
			}
			fail(w, errors.New("не отвечает"))
			if res := w.mustPass(0); res.Act.Stays[threadError] != maxThreadFailures || res.Act.Stays[threadList] != 0 {
				t.Fatalf("%s %v", res.Act, res.Errors)
			}
			w.calls = nil
			fail(w, nil)
			if res := w.mustPass(time.Hour); res.Act.Forgotten != len(ids) {
				t.Fatalf("%s %v", res.Act, res.Errors)
			}
			w.called(".codex "+ids[3], ".codex "+ids[4], ".codex "+ids[0], ".codex "+ids[1], ".codex "+ids[2])
		})
	}
}

// failFor — tl, который отказывает только о сессиях Codex; nil — исправный.
func failFor(w *codexWorld, err error) func(string) ([]Stored, error) {
	return func(path string) ([]Stored, error) {
		if err != nil && strings.Contains(path, "/.codex") {
			return nil, err
		}
		return w.stored(path)
	}
}

// Ребёнка нет в ClickHouse: удаление родителя унесло бы единственную копию.
func TestForgetThreadChildUnlisted(t *testing.T) {
	w := newCodexWorld(t)
	w.orphan(w.work, threadA, threadB)
	child := w.orphan(w.work, threadB)
	w.list = func(path string) ([]Stored, error) {
		if path == child {
			return nil, ErrUnlisted
		}
		return w.stored(path)
	}
	if res := w.mustPass(0); res.Act.Stays[threadList] != 1 || res.Act.Stays[threadChild] != 1 {
		t.Fatalf("%s %v", res.Act, res.Errors)
	}
	w.called()
}

// Удаление идёт под замком корзины: иначе `-restore` мог бы вернуть файл между проверкой и вызовом.
func TestForgetThreadHoldsTrashLock(t *testing.T) {
	w := newCodexWorld(t)
	w.orphan(w.work, threadA)
	remove := w.hooks.Act.DeleteThread
	w.hooks.Act.DeleteThread = func(ctx context.Context, home, id string) error {
		short, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
		defer cancel()
		if unlock, err := w.hooks.Act.lockTrash(short); err == nil {
			unlock()
			t.Error("замок корзины свободен")
		}
		return remove(ctx, home, id)
	}
	w.mustPass(0)
	w.called(".codex " + threadA)
}

// Файл вернулся, пока tl отвечал: под замком папки читаются заново, и для самой сессии, и для её суб-агентов.
func TestForgetThreadFileReturnsBeforeLock(t *testing.T) {
	for name, tc := range map[string]struct {
		back   func(w *codexWorld) string
		reason string
	}{
		"на прежнее место":     {func(w *codexWorld) string { return w.rollout(w.work, threadA) }, ""},
		"в архив другой":       {func(w *codexWorld) string { return filepath.Join(w.personal, "archived_sessions", threadA+".jsonl") }, ""},
		"файл суб-агента":      {func(w *codexWorld) string { return w.rollout(w.work, threadB) }, threadChild},
		"файл в корень сессий": {func(w *codexWorld) string { return filepath.Join(w.work, "sessions", "rollout-"+threadA+".jsonl") }, ""},
	} {
		t.Run(name, func(t *testing.T) {
			w := newCodexWorld(t)
			parent := w.orphan(w.work, threadA)
			w.bases[w.work].Children[threadA] = []string{threadB}
			w.list = func(path string) ([]Stored, error) {
				if path == parent {
					w.write(tc.back(w), "back")
				}
				return w.stored(path)
			}
			res := w.mustPass(0)
			w.called()
			want := 0
			if tc.reason != "" {
				want = 1
			}
			if res.Act.Stays[threadChild] != want || res.Act.Stays[threadError] != 0 || res.Act.Stays[threadOnDisk] != 0 {
				t.Fatalf("%s %v", res.Act, res.Errors)
			}
		})
	}
}

// Предел считает сбои подряд: удача между ними его сбрасывает. Учётка без папки никому не мешает.
func TestForgetThreadFailuresInARow(t *testing.T) {
	for _, tool := range []string{"tl", "codex"} {
		t.Run(tool, func(t *testing.T) {
			w := newCodexWorld(t)
			w.ok(os.RemoveAll(w.personal))
			bad := map[string]bool{}
			for i := range 8 {
				id := fmt.Sprintf("aaaaaaaa-0000-7000-8000-00000000001%d", i)
				bad[w.orphan(w.work, id)], bad[id] = i%4 < 2, i%4 < 2 // два сбоя, две удачи
			}
			w.hooks.Act.Threads = func(_ context.Context, home string) (Threads, error) {
				if home == w.personal {
					t.Error("спросили базу учётки, папки которой нет")
				}
				return w.bases[home], nil
			}
			remove := w.hooks.Act.DeleteThread
			w.list = func(path string) ([]Stored, error) {
				if tool == "tl" && bad[path] {
					return nil, errors.New("не отвечает")
				}
				return w.stored(path)
			}
			w.hooks.Act.DeleteThread = func(ctx context.Context, home, id string) error {
				if tool == "codex" && bad[id] {
					return errors.New("отказ")
				}
				return remove(ctx, home, id)
			}
			if res := w.mustPass(0); res.Act.Forgotten != 4 || res.Act.Stays[threadError] != 4 {
				t.Fatalf("%s %v", res.Act, res.Errors)
			}
		})
	}
}
