package transcriptrotate

import (
	"context"
	"errors"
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
)

// codexWorld — actWorld с двумя учётками Codex и их базами. Удаление, как настоящее, уносит сессии суб-агентов и файлы.
type codexWorld struct {
	*actWorld
	work, personal string // CODEX_HOME
	bases          map[string][]Thread
	refuse         error    // чем отказывает удаление
	calls          []string // «учётка id» каждого вызова
}

func newCodexWorld(t *testing.T) *codexWorld {
	t.Helper()
	w := &codexWorld{actWorld: newActWorld(t), bases: map[string][]Thread{}}
	w.work, w.personal = filepath.Join(w.home, ".codex"), filepath.Join(w.home, ".codex-personal")
	w.hooks.CodexDirs = []string{filepath.Join(w.work, "sessions"), filepath.Join(w.personal, "sessions")}
	w.hooks.Act.Threads = func(_ context.Context, home string) ([]Thread, error) { return slices.Clone(w.bases[home]), nil }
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
	i := slices.IndexFunc(w.bases[home], func(t Thread) bool { return t.ID == id })
	if i < 0 {
		return
	}
	t := w.bases[home][i]
	w.bases[home] = slices.Delete(slices.Clone(w.bases[home]), i, i+1)
	_ = os.Remove(t.Rollout)
	for _, child := range t.Children {
		w.drop(home, child)
	}
}

// thread заводит старую сессию: файл, запись в ClickHouse и в базе учётки.
func (w *codexWorld) thread(home, id string, children ...string) string {
	w.t.Helper()
	path := filepath.Join(home, "sessions", "2026", "11", "20", "rollout-2026-11-20T10-00-00-"+id+".jsonl")
	w.transcript(path, transcriptdb.KindCodexExt, "-home-x", id+"\n")
	w.bases[home] = append(w.bases[home], Thread{ID: id, Rollout: path, Updated: w.start.Add(-200 * time.Hour), Children: children})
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
		{"изменена недавно", threadYoung, func(w *codexWorld, _ string) { w.bases[w.work][0].Updated = w.start }},
		{"держит процесс", threadOpen, func(w *codexWorld, _ string) {
			lock := filepath.Join(w.work, "thread-writer-locks", threadA+".lock")
			w.write(lock, "")
			w.fakeOpen(lock)
		}},
		{"нет в ClickHouse", threadList, func(w *codexWorld, _ string) { // и сессия Claude тоже: её сбой обрывает переносы, а не уборку баз
			w.list = func(string) ([]Stored, error) { return nil, errors.New("no transcript with this id") }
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
		{"файл появился после сверки", threadChild, func(w *codexWorld, path string) {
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
			path := w.thread(w.work, threadA)
			w.ok(os.Remove(path))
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
	path := w.thread(w.work, threadA)
	w.ok(os.Remove(path))
	asked := 0
	w.list = func(p string) ([]Stored, error) {
		if p == path {
			asked++
			return nil, errors.New("no transcript with this id")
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
	parent := w.thread(w.work, threadA, threadB)
	child := w.thread(w.work, threadB)
	w.ok(os.Remove(parent))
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

// Ребёнка в базах уже нет, а файл его вернулся: связь осталась, и удаление родителя унесло бы файл.
func TestForgetThreadUnknownChildOnDisk(t *testing.T) {
	w := newCodexWorld(t)
	parent := w.thread(w.work, threadA, threadB)
	w.ok(os.Remove(parent))
	w.write(strings.ReplaceAll(parent, threadA, threadB), "child")
	if res := w.mustPass(0); res.Act.Stays[threadChild] != 1 {
		t.Fatalf("%s %v", res.Act, res.Errors)
	}
	w.called()
}

// Пробный проход называет сессию и ничего не удаляет; недоступная база одной учётки другой не мешает.
func TestForgetThreadDryRunAndBrokenBase(t *testing.T) {
	w := newCodexWorld(t)
	w.ok(os.Remove(w.thread(w.personal, threadA)))
	threads := w.hooks.Act.Threads
	w.hooks.Act.Threads = func(ctx context.Context, home string) ([]Thread, error) {
		if home == w.work {
			return nil, errors.New("database disk image is malformed")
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
