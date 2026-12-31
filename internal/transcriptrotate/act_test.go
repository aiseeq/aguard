package transcriptrotate

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/policy"
	"github.com/aiseeq/akit/v2/session"
	"github.com/aiseeq/akit/v2/transcriptdb"
)

const actSession = "11111111-1111-4111-8111-111111111111"

// actWorld — домашняя папка с одной закрытой сессией Claude, подставные база, реестр, tl, часы и /proc.
// Часы: start — сверка, start+1h — снимок бэкапа, start+2h — его конец, start+3h — перенос.
type actWorld struct {
	t          *testing.T
	home       string
	main, sub  string
	meta, tool string
	others     []string // файлы папки сессии, которых в базе нет
	db         *fakeDB
	registry   fakeRegistry
	reg        Registry // вместо registry, если задан
	now, start time.Time
	loader     string // состояние загрузчика; пусто — исправный
	list       func(string) ([]Stored, error)
	hooks      Hooks
	config     Config
	timeout    time.Duration // предел прохода; 0 — без него
}

func newActWorld(t *testing.T) *actWorld {
	t.Helper()
	home := t.TempDir()
	dir := filepath.Join(home, ".claude", "projects", "-p", actSession)
	start := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	w := &actWorld{t: t, home: home, main: dir + ".jsonl", sub: filepath.Join(dir, "subagents", "agent-a1.jsonl"),
		meta: filepath.Join(dir, "subagents", "agent-a1.meta.json"), tool: filepath.Join(dir, "tool-results", "big.txt"),
		others: []string{filepath.Join(dir, "custom-title.json"), filepath.Join(dir, "subagents", "model-calls", "calls.jsonl.record"),
			filepath.Join(dir, "session-memory", "summary.md"), filepath.Join(dir, "precompact.json")},
		db: &fakeDB{raw: map[uint64]string{}, blobs: map[string]string{}}, registry: fakeRegistry{alive: map[int]bool{}}, start: start, now: start, config: Default()}
	w.config.Mode, w.config.Age, w.config.TrashAge = modeAct, policy.Duration(168*time.Hour), policy.Duration(7*time.Hour)
	w.transcript(w.main, "claude", "-p", "main\n")
	w.transcript(w.sub, "sub", "-p", "sub\n")
	w.blob(w.meta, `{"agent":1}`)
	w.blob(w.tool, "tool output")
	for _, path := range w.others {
		w.write(path, "other "+filepath.Base(path))
	}
	state := filepath.Join(home, ".local", "state")
	w.list = w.stored
	w.hooks = Hooks{Database: w.db, Now: func() time.Time { return w.now }, ProcRoot: t.TempDir(), WorkerState: filepath.Join(state, "worker"),
		StatePath: filepath.Join(state, "aguard", "transcript-rotate", "state.json"),
		Act: Act{Home: home, Dir: filepath.Join(state, "aguard", "transcript-rotate"), LoaderState: filepath.Join(state, "tlfeed.json"),
			BackupStart:  filepath.Join(state, "last-ok-start"),
			List:         func(_ context.Context, path string) ([]Stored, error) { return w.list(path) },
			Threads:      func(context.Context, string) (Threads, error) { return Threads{}, nil },
			DeleteThread: func(context.Context, string, string) error { return errors.New("удалять нечего") }}}
	w.ok(os.MkdirAll(w.hooks.Act.Dir, 0o700))
	w.backup(start.Add(-2 * time.Hour))
	return w
}

func (w *actWorld) ok(err error) {
	w.t.Helper()
	if err != nil {
		w.t.Fatal(err)
	}
}

// write кладёт старый файл.
func (w *actWorld) write(path, body string) {
	w.t.Helper()
	w.ok(os.MkdirAll(filepath.Dir(path), 0o700))
	w.ok(os.WriteFile(path, []byte(body), 0o600))
	old := w.start.Add(-200 * time.Hour)
	w.ok(os.Chtimes(path, old, old))
}

func (w *actWorld) transcript(path, kind, project, body string) {
	w.t.Helper()
	w.write(path, body)
	id := uint64(len(w.db.files) + 1)
	w.db.files = append(w.db.files, transcriptdb.File{ID: id, Path: path, Kind: kind, Project: project, Size: uint64(len(body)), Ingested: uint64(len(body))})
	w.db.raw[id] = body
}

func (w *actWorld) blob(path, body string) {
	w.t.Helper()
	w.write(path, body)
	w.db.blobs[path] = body
}

// stored — список, какой дал бы tl: сначала сам транскрипт.
func (w *actWorld) stored(path string) ([]Stored, error) {
	var out []Stored
	beside := strings.TrimSuffix(path, ".jsonl") + "/"
	for _, f := range w.db.files {
		if f.Path == path {
			out = append([]Stored{sumOf(f.Path, w.db.raw[f.ID])}, out...)
		} else if strings.HasPrefix(f.Path, beside) {
			out = append(out, sumOf(f.Path, w.db.raw[f.ID]))
		}
	}
	for _, p := range slices.Sorted(maps.Keys(w.db.blobs)) {
		if strings.HasPrefix(p, beside) {
			out = append(out, sumOf(p, w.db.blobs[p]))
		}
	}
	return out, nil
}

func sumOf(path, body string) Stored {
	return Stored{Path: path, Size: int64(len(body)), SHA256: sha256Hex(body)}
}

func (w *actWorld) backup(began time.Time) {
	w.t.Helper()
	w.ok(os.WriteFile(w.hooks.Act.BackupStart, fmt.Appendln(nil, began.Unix()), 0o600))
}

func (w *actWorld) pass(after time.Duration) (Result, error) {
	w.t.Helper()
	w.now = w.start.Add(after)
	loader := w.loader
	if loader == "" {
		loader = fmt.Sprintf(`{"heartbeat":%q,"lag_bytes":0,"error":"","blobs_left":0,"blob_error":"","unread":[]}`, w.now.Format(time.RFC3339Nano))
	}
	w.ok(os.WriteFile(w.hooks.Act.LoaderState, []byte(loader), 0o600))
	h := w.hooks
	h.Registry = w.reg
	if w.reg == nil {
		h.Registry = w.registry
	}
	ctx := w.t.Context()
	if w.timeout > 0 {
		c, cancel := context.WithTimeout(ctx, w.timeout)
		defer cancel()
		ctx = c
	}
	return Run(ctx, w.config, h)
}

func (w *actWorld) mustPass(after time.Duration) Result {
	w.t.Helper()
	res, err := w.pass(after)
	if err != nil {
		w.t.Fatalf("%v: %s", err, res.Act)
	}
	return res
}

// verified — сессия сверена, и после этого снят бэкап.
func (w *actWorld) verified() {
	w.t.Helper()
	if res := w.mustPass(0); res.Act.Verified != 1 || res.Act.Moved != 0 || res.Act.Stays[stayBackup] != 1 {
		w.t.Fatalf("первый проход: %s %v", res.Act, res.Errors)
	}
	w.backup(w.start.Add(time.Hour))
}

func (w *actWorld) moved() {
	w.t.Helper()
	w.verified()
	if res := w.mustPass(3 * time.Hour); res.Act.Moved != 1 {
		w.t.Fatalf("сессия не перенесена: %s %v", res.Act, res.Errors)
	}
}

func (w *actWorld) files() []string { return []string{w.main, w.sub, w.meta, w.tool} }

func (w *actWorld) inPlace() (n int) {
	for _, path := range w.files() {
		if _, err := os.Lstat(path); err == nil {
			n++
		}
	}
	return n
}

// trashed — файлы корзины, кроме манифестов: прежний путь → путь в корзине.
func (w *actWorld) trashed() map[string]string {
	w.t.Helper()
	out := map[string]string{}
	root := w.hooks.Act.trashDir()
	err := filepath.WalkDir(root, func(path string, e fs.DirEntry, err error) error {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil || e.IsDir() || strings.HasSuffix(path, "manifest.json") || strings.HasSuffix(path, manifestTmp) {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		_, rel, _ = strings.Cut(rel, "/")
		out[filepath.Join(w.home, rel)] = path
		return nil
	})
	w.ok(err)
	return out
}

// tree — содержимое и время всех файлов домашней папки.
func (w *actWorld) tree() map[string]string {
	w.t.Helper()
	out := map[string]string{}
	w.ok(filepath.WalkDir(w.home, func(path string, e fs.DirEntry, err error) error {
		if err != nil || e.IsDir() || path == w.hooks.Act.LoaderState {
			return err
		}
		st, err := e.Info()
		if err != nil {
			return err
		}
		body, err := os.ReadFile(path)
		out[path] = fmt.Sprint(st.ModTime().UnixNano(), " ", string(body))
		return err
	}))
	return out
}

func (w *actWorld) stays(res Result, reason string) {
	w.t.Helper()
	if res.Act.Moved != 0 || w.inPlace() != 4 || len(w.trashed()) != 0 {
		w.t.Fatalf("сессия тронута: на месте %d, в корзине %v, %s", w.inPlace(), w.trashed(), res.Act)
	}
	if reason != "" && res.Act.Stays[reason] != 1 {
		w.t.Fatalf("причина %s не названа: %s %v", reason, res.Act, res.Errors)
	}
}

func appendTo(t *testing.T, path, text string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.WriteString(text)
	if err := errors.Join(err, f.Close()); err != nil {
		t.Fatal(err)
	}
}

func TestActMovesThenDeletes(t *testing.T) {
	w := newActWorld(t)
	w.moved()
	if w.inPlace() != 0 || len(w.trashed()) != 4 {
		t.Fatalf("на месте %d, в корзине %v", w.inPlace(), w.trashed())
	}
	for _, path := range w.others {
		if string(diskBytes(t, path)) != "other "+filepath.Base(path) {
			t.Errorf("%s тронут", path)
		}
	}
	if res := w.mustPass(10*time.Hour - time.Second); res.Act.Deleted != 0 || len(w.trashed()) != 4 || res.Act.Trash != 1 || res.Act.TrashBytes != 31 {
		t.Fatalf("удалено до срока: %s", res.Act)
	}
	res := w.mustPass(10 * time.Hour)
	if res.Act.Deleted != 4 || res.Act.DeletedBytes != 31 || res.Act.Returned != 0 || len(w.trashed()) != 0 || w.inPlace() != 0 {
		t.Fatalf("срок корзины: %s %v", res.Act, res.Errors)
	}
	if left, err := os.ReadDir(w.hooks.Act.trashDir()); err != nil || len(left) != 0 {
		t.Fatalf("в корзине осталось %v %v", left, err)
	}
	for _, path := range w.others {
		if string(diskBytes(t, path)) != "other "+filepath.Base(path) {
			t.Errorf("%s тронут", path)
		}
	}
	if state := string(diskBytes(t, w.hooks.StatePath)); strings.Contains(state, actSession) {
		w.mustPass(11 * time.Hour)
		if state = string(diskBytes(t, w.hooks.StatePath)); strings.Contains(state, actSession) {
			t.Fatalf("записи убранной сессии остались: %s", state)
		}
	}
}

// registryLater отвечает как registry до второго вызова: сессия ожила, пока её файлы читали.
type registryLater struct {
	fakeRegistry
	later fakeRegistry
	calls *int
}

func (r registryLater) List() ([]session.Info, error) {
	if *r.calls++; *r.calls > 1 {
		return r.later.List()
	}
	return r.fakeRegistry.List()
}
func (r registryLater) IsAlive(pid int, start string) bool { return r.later.IsAlive(pid, start) }

func liveRegistry() fakeRegistry {
	return fakeRegistry{infos: []session.Info{{Pid: 5, SessionID: actSession}}, alive: map[int]bool{5: true}}
}

func (w *actWorld) fakeOpen(path string) {
	w.t.Helper()
	dir := filepath.Join(w.hooks.ProcRoot, "77", "fd")
	w.ok(os.MkdirAll(dir, 0o700))
	w.ok(os.Symlink(path, filepath.Join(dir, "3")))
}

// Каждый отказ из пунктов 2–4 и 10: сессия сверена, бэкап есть, но что-то одно не так — файлы на месте.
func TestActRefusals(t *testing.T) {
	listWithout := func(w *actWorld, drop string) func(string) ([]Stored, error) {
		return func(path string) ([]Stored, error) {
			list, err := w.stored(path)
			return slices.DeleteFunc(list, func(s Stored) bool { return s.Path == drop }), err
		}
	}
	for _, tc := range []struct {
		name, reason string
		fails        bool // проход кончается ошибкой
		change       func(w *actWorld)
	}{
		{"субагент моложе срока", stayYoung, false, func(w *actWorld) {
			w.ok(os.Chtimes(w.sub, w.start, w.start))
		}},
		{"вывод инструмента моложе срока", stayYoung, false, func(w *actWorld) {
			w.ok(os.Chtimes(w.tool, w.start, w.start))
		}},
		{"субагент не совпал с базой", stayUnchecked, false, func(w *actWorld) {
			w.write(w.sub, "SUB\n")
			old := w.start.Add(-201 * time.Hour)
			w.ok(os.Chtimes(w.sub, old, old))
		}},
		{"субагента нет в базе", stayUnchecked, false, func(w *actWorld) {
			w.write(filepath.Join(filepath.Dir(w.sub), "agent-b2.jsonl"), "new\n")
		}},
		{"сессия жива", stayLive, false, func(w *actWorld) { w.registry = liveRegistry() }},
		{"сессия ожила во время сверки", stayLive, false, func(w *actWorld) {
			w.reg = registryLater{w.registry, liveRegistry(), new(int)}
		}},
		{"файл открыт", stayOpen, false, func(w *actWorld) { w.fakeOpen(w.tool) }},
		{"файл открыли, пока tl читал базу", stayOpen, false, func(w *actWorld) {
			w.list = func(path string) ([]Stored, error) {
				f, err := os.Open(w.meta)
				w.ok(err)
				w.t.Cleanup(func() { _ = f.Close() })
				return w.stored(path)
			}
		}},
		{"файл открыт процессом, чьих дескрипторов не видно", stayOpen, false, func(w *actWorld) {
			f, err := os.Open(w.sub) // в подставном /proc его нет
			w.ok(err)
			w.t.Cleanup(func() { _ = f.Close() })
		}},
		{"транскрипта нет в списке", stayList, false, func(w *actWorld) { w.list = listWithout(w, w.main) }},
		{"субагента нет в списке", stayList, false, func(w *actWorld) { w.list = listWithout(w, w.sub) }},
		{"вывода инструмента нет в списке", stayList, false, func(w *actWorld) { w.list = listWithout(w, w.tool) }},
		{"новый вывод инструмента, базе неизвестный", stayList, false, func(w *actWorld) {
			w.write(filepath.Join(filepath.Dir(w.tool), "new.txt"), "new")
		}},
		{"вывод инструмента с другой суммой", stayList, false, func(w *actWorld) { w.write(w.tool, "TOOL OUTPUT") }},
		{"файл сменили во время сверки", stayChanged, false, func(w *actWorld) {
			w.list = func(path string) ([]Stored, error) {
				list, err := w.stored(path)
				w.write(filepath.Join(filepath.Dir(w.tool), "late.txt"), "late")
				return list, err
			}
		}},
		{"ссылка среди выводов", stayStrange, false, func(w *actWorld) {
			w.ok(os.Symlink(w.main, filepath.Join(filepath.Dir(w.tool), "link")))
		}},
		{"папка субагентов — ссылка", stayStrange, false, func(w *actWorld) {
			dir := filepath.Dir(w.sub)
			w.ok(os.Rename(dir, filepath.Join(w.home, "moved")))
			w.ok(os.Symlink(filepath.Join(w.home, "moved"), dir))
		}},
		{"файл дописан, пока tl читал базу", stayChanged, false, func(w *actWorld) {
			w.list = func(path string) ([]Stored, error) {
				appendTo(w.t, w.tool, "more")
				return w.stored(path)
			}
		}},
		{"бэкап снят до сверки", stayBackup, false, func(w *actWorld) {
			w.backup(w.start.Add(-time.Minute))
		}},
		{"бэкапа нет", stayBackup, false, func(w *actWorld) { w.ok(os.Remove(w.hooks.Act.BackupStart)) }},
		{"ошибка tl", "", true, func(w *actWorld) {
			w.list = func(string) ([]Stored, error) { return nil, errors.New("exit status 4") }
		}},
		{"пустой список", "", true, func(w *actWorld) {
			w.list = func(string) ([]Stored, error) { return nil, nil }
		}},
		{"ошибка реестра", "", true, func(w *actWorld) { w.registry.err = errors.New("broken") }},
		{"ошибка реестра во время сверки", "", true, func(w *actWorld) {
			w.reg = registryLater{w.registry, fakeRegistry{err: errors.New("broken")}, new(int)}
		}},
		{"база не отвечает", "", true, func(w *actWorld) { w.db.filesErr = transcriptdb.ErrUnavailable }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newActWorld(t)
			w.verified()
			tc.change(w)
			res, err := w.pass(3 * time.Hour)
			if (err != nil) != tc.fails {
				t.Fatalf("ошибка прохода: %v", err)
			}
			w.stays(res, tc.reason)
		})
	}
}

// Запись о сверке годится только тому содержимому, которое сверяли: другое ждёт следующего бэкапа.
func TestChangedSessionWaitsForNextBackup(t *testing.T) {
	w := newActWorld(t)
	w.verified()
	w.blob(w.tool, "tool output 2")
	res := w.mustPass(3 * time.Hour)
	w.stays(res, stayBackup)
	w.backup(w.start.Add(4 * time.Hour))
	if res := w.mustPass(6 * time.Hour); res.Act.Moved != 1 {
		t.Fatalf("после нового бэкапа: %s", res.Act)
	}
}

type registryHook struct {
	fakeRegistry
	do func()
}

func (r registryHook) List() ([]session.Info, error) {
	r.do()
	return r.fakeRegistry.List()
}

// Предел чтения кончился раньше, чем сверка дошла до изменённого субагента: прежнее «совпало» к нему не относится.
func TestStaleMatchIsNotTrusted(t *testing.T) {
	w := newActWorld(t)
	w.verified()
	old := w.start.Add(-201 * time.Hour)
	w.ok(os.Chtimes(w.main, old, old))
	w.reg = registryHook{w.registry, func() { w.ok(os.Chtimes(w.sub, old, old)) }} // после чтения состояния, до сверки
	// Один байт сверке: первый файл его исчерпает.
	w.hooks.Budget = 2
	res := w.mustPass(3 * time.Hour)
	if res.Summary.Checked != 1 || res.Summary.Budget != 1 {
		t.Fatalf("сверка: %s", res.Summary)
	}
	w.stays(res, stayUnchecked)
}

func TestLoaderNotReadyStopsRemoval(t *testing.T) {
	good := func(heartbeat time.Time, rest string) string {
		return fmt.Sprintf(`{"heartbeat":%q,%s}`, heartbeat.Format(time.RFC3339), `"unread":[],`+rest)
	}
	at := newActWorld(t).start.Add(3 * time.Hour)
	for name, state := range map[string]string{
		"blobs_left null":     good(at, `"lag_bytes":0,"error":"","blob_error":"","blobs_left":null`),
		"blobs_left 1":        good(at, `"lag_bytes":0,"error":"","blob_error":"","blobs_left":1`),
		"lag_bytes":           good(at, `"lag_bytes":7,"error":"","blob_error":"","blobs_left":0`),
		"lag_bytes нет":       good(at, `"error":"","blob_error":"","blobs_left":0`),
		"error":               good(at, `"lag_bytes":0,"error":"x","blob_error":"","blobs_left":0`),
		"blob_error":          good(at, `"lag_bytes":0,"error":"","blob_error":"x","blobs_left":0`),
		"heartbeat устарел":   good(at.Add(-11*time.Minute), `"lag_bytes":0,"error":"","blob_error":"","blobs_left":0`),
		"heartbeat в будущем": good(at.Add(time.Hour), `"lag_bytes":0,"error":"","blob_error":"","blobs_left":0`),
		"unread null":         fmt.Sprintf(`{"heartbeat":%q,"unread":null,"lag_bytes":0,"error":"","blob_error":"","blobs_left":0}`, at.Format(time.RFC3339)),
		"unread не пуст":      fmt.Sprintf(`{"heartbeat":%q,"unread":[{"path":"/x.jsonl","error":"denied"}],"lag_bytes":0,"error":"","blob_error":"","blobs_left":0}`, at.Format(time.RFC3339)),
		"не JSON":             "{",
	} {
		t.Run(name, func(t *testing.T) {
			w := newActWorld(t)
			w.verified()
			w.loader = state
			res := w.mustPass(3 * time.Hour)
			w.stays(res, "")
			if res.Act.Stop == "" {
				t.Fatalf("причина остановки не названа: %s", res.Act)
			}
			if name == "unread null" && !strings.Contains(res.Act.Stop, "has not told the unread") ||
				name == "unread не пуст" && !strings.Contains(res.Act.Stop, "cannot read 1 transcripts") {
				t.Fatalf("не та причина остановки: %s", res.Act.Stop)
			}
		})
	}
}

func TestSessionWithoutTranscriptStays(t *testing.T) {
	w := newActWorld(t)
	w.verified()
	w.ok(os.Remove(w.main))
	res := w.mustPass(3 * time.Hour)
	if res.Act.Stays[stayGone] != 1 || res.Act.Moved != 0 || w.inPlace() != 3 {
		t.Fatalf("%s", res.Act)
	}
}

// Журнал codex уходит, только если задание закончено и ужато (метка pruned) и лежит в своей папке задания.
func TestCodexRollout(t *testing.T) {
	const task, name = "1201-1000-x", "rollout-2026-11-20T10-00-00-22222222-2222-4222-8222-222222222222.jsonl"
	for _, tc := range []struct {
		name, reason    string
		ended, pruned   bool
		project, folder string
	}{
		{"закончено и ужато", "", true, true, "worker:" + task, task},
		{"не закончено", stayWorker, false, true, "worker:" + task, task},
		{"нет метки pruned", stayUnpruned, true, false, "worker:" + task, task},
		{"вне папки задания", stayForeign, true, true, "worker:" + task, "other"},
		{"проект не задание", stayForeign, true, true, "elsewhere", task},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newActWorld(t)
			w.db.files, w.db.raw = nil, map[uint64]string{}
			for _, path := range append(w.files(), w.others...) {
				w.ok(os.Remove(path))
			}
			path := filepath.Join(w.hooks.WorkerState, tc.folder, "codex", "sessions", name)
			w.transcript(path, "codex", tc.project, "rollout\n")
			dir := filepath.Join(w.hooks.WorkerState, task)
			w.write(filepath.Join(dir, "job.json"), `{"id":"`+task+`","master":"m"}`)
			w.write(filepath.Join(dir, "status.json"), `{"ended":"2026-11-20T11:00:00Z"}`)
			w.write(filepath.Join(dir, "pruned"), "2026-11-25\n")
			w.mustPass(0)
			w.backup(w.start.Add(time.Hour))
			if !tc.ended {
				w.write(filepath.Join(dir, "status.json"), `{}`)
			}
			if !tc.pruned {
				w.ok(os.Remove(filepath.Join(dir, "pruned")))
			}
			res := w.mustPass(3 * time.Hour)
			_, err := os.Lstat(path)
			if tc.reason == "" {
				if res.Act.Moved != 1 || !errors.Is(err, fs.ErrNotExist) {
					t.Fatalf("не перенесён: %s %v", res.Act, res.Errors)
				}
				act := w.hooks.Act
				if paths, err := act.Restore(t.Context(), "22222222-2222-4222-8222-222222222222"); err != nil || len(paths) != 1 || paths[0] != path {
					t.Fatalf("возврат по id: %v %v", paths, err)
				}
				return
			}
			if err != nil || res.Act.Stays[tc.reason] != 1 {
				t.Fatalf("причина %s: %s, файл %v", tc.reason, res.Act, err)
			}
		})
	}
}

// Сессия прямого запуска Codex: только из папок CodexDirs, без задания worker; журналы бенча того же вида не трогаются.
func TestCodexDirectSession(t *testing.T) {
	const id = "33333333-3333-4333-8333-333333333333"
	for _, tc := range []struct {
		name, dir, reason string
		open              bool
	}{
		{"рабочая учётка", ".codex/sessions/2026/11/20", "", false},
		{"личная учётка", ".codex-personal/sessions/2026/11/20", "", false},
		{"открыта", ".codex/sessions/2026/11/20", stayOpen, true},
		{"журнал бенча", "bench/runs/1/codex-home/sessions/2026/11/20", "чужая", false},
		{"папка с похожим именем", ".codex/sessions-old", "чужая", false},
		{"папка выше", ".codex", "чужая", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newActWorld(t)
			w.hooks.CodexDirs = []string{filepath.Join(w.home, ".codex", "sessions"), filepath.Join(w.home, ".codex-personal", "sessions")}
			w.db.files, w.db.raw = nil, map[uint64]string{}
			for _, path := range append(w.files(), w.others...) {
				w.ok(os.Remove(path))
			}
			path := filepath.Join(w.home, tc.dir, "rollout-2026-11-20T10-00-00-"+id+".jsonl")
			w.transcript(path, transcriptdb.KindCodexExt, "-home-x", "direct\n")
			first := w.mustPass(0)
			w.backup(w.start.Add(time.Hour))
			if tc.open {
				w.fakeOpen(path)
			}
			res := w.mustPass(3 * time.Hour)
			_, err := os.Lstat(path)
			switch tc.reason {
			case "":
				if res.Act.Moved != 1 || !errors.Is(err, fs.ErrNotExist) {
					t.Fatalf("не перенесена: %s %v", res.Act, res.Errors)
				}
				act := w.hooks.Act
				if paths, err := act.Restore(t.Context(), id); err != nil || len(paths) != 1 || paths[0] != path {
					t.Fatalf("возврат по id: %v %v", paths, err)
				}
			case "чужая":
				if err != nil || first.Summary.Candidates != 0 || res.Act.Units != 0 {
					t.Fatalf("чужой журнал в уборке: %s %s, файл %v", first.Summary, res.Act, err)
				}
			default:
				if err != nil || res.Act.Stays[tc.reason] != 1 {
					t.Fatalf("причина %s: %s, файл %v", tc.reason, res.Act, err)
				}
			}
		})
	}
}

// Сбой одной сессии не держит остальные: в следующем проходе она идёт последней.
func TestFailingSessionGoesLast(t *testing.T) {
	w := newActWorld(t)
	second := filepath.Join(filepath.Dir(w.main), "22222222-2222-4222-8222-222222222222.jsonl")
	w.transcript(second, "claude", "-p", "second\n")
	w.mustPass(0)
	w.backup(w.start.Add(time.Hour))
	w.list = func(path string) ([]Stored, error) {
		if path == w.main {
			return nil, errors.New("exit status 4")
		}
		return w.stored(path)
	}
	if res, err := w.pass(3 * time.Hour); err == nil || res.Act.Moved != 0 || res.Act.Stop == "" {
		t.Fatalf("проход после ошибки tl: %v %s", err, res.Act)
	}
	if res, err := w.pass(4 * time.Hour); err == nil || res.Act.Moved != 1 || w.trashed()[second] == "" || w.inPlace() != 4 {
		t.Fatalf("вторая сессия не ушла: %v %s", err, res.Act)
	}
}

// Запись корзины, которую не проверить или не прочитать, названа в отчёте и не держит ни остальные записи, ни перенос.
func TestFailingTrashEntryDoesNotStopPass(t *testing.T) {
	setup := func(t *testing.T) (w *actWorld, broken, second, third string) {
		w = newActWorld(t)
		second = filepath.Join(filepath.Dir(w.main), "22222222-2222-4222-8222-222222222222.jsonl")
		third = filepath.Join(filepath.Dir(w.main), "33333333-3333-4333-8333-333333333333.jsonl")
		w.transcript(second, "claude", "-p", "second\n")
		w.transcript(third, "claude", "-p", "third\n")
		w.ok(os.Chtimes(third, w.start, w.start)) // третья сессия пока молода
		w.mustPass(0)
		w.backup(w.start.Add(time.Hour))
		w.config.TrashAge = policy.Duration(2 * time.Hour)
		if res := w.mustPass(3 * time.Hour); res.Act.Moved != 2 {
			t.Fatal(res.Act)
		}
		old := w.start.Add(-200 * time.Hour)
		w.ok(os.Chtimes(third, old, old))
		w.mustPass(4 * time.Hour) // сверка третьей
		w.backup(w.start.Add(5 * time.Hour))
		dirs, err := w.hooks.Act.entries()
		w.ok(err)
		return w, dirs[0], second, third
	}
	check := func(w *actWorld, broken, second, third string) {
		t := w.t
		t.Helper()
		res, err := w.pass(6 * time.Hour)
		if err != nil || res.Act.Stop != "" {
			t.Fatalf("проход остановлен: %v %s", err, res.Act)
		}
		if !slices.ContainsFunc(res.Errors, func(e string) bool { return strings.Contains(e, broken) }) {
			t.Fatalf("сбой не назван: %v", res.Errors)
		}
		trash := w.trashed()
		if res.Act.Deleted != 1 || trash[second] != "" || res.Act.Moved != 1 || trash[third] == "" {
			t.Fatalf("остальные не обработаны: %s %v", res.Act, trash)
		}
	}
	t.Run("ошибка tl", func(t *testing.T) {
		w, broken, second, third := setup(t)
		w.list = func(path string) ([]Stored, error) {
			if path == w.main {
				return nil, errors.New("exit status 4")
			}
			return w.stored(path)
		}
		if check(w, broken, second, third); w.trashed()[w.main] == "" {
			t.Fatal("непроверенная запись пропала")
		}
	})
	spoil := func(w *actWorld, broken string) { // вместо папки с файлами — файл: запись не читается
		w.ok(os.Rename(filepath.Join(broken, ".claude"), filepath.Join(w.t.TempDir(), "aside")))
		w.ok(os.WriteFile(filepath.Join(broken, ".claude"), nil, 0o600))
	}
	t.Run("файлы записи не читаются", func(t *testing.T) {
		w, broken, second, third := setup(t)
		spoil(w, broken)
		check(w, broken, second, third)
	})
	t.Run("прерванный перенос не доводится", func(t *testing.T) {
		w, broken, second, third := setup(t)
		spoil(w, broken)
		path := filepath.Join(broken, manifestName)
		w.ok(os.WriteFile(path, []byte(strings.Replace(string(diskBytes(t, path)), `"done": true`, `"done": false`, 1)), 0o600))
		check(w, broken, second, third)
	})
}

// Предел maxUnits — только на переносы, сверку держит бюджет чтения.
func TestPassLimitAndBudget(t *testing.T) {
	if got := (&Act{}).moveLimit(); got != maxUnits {
		t.Errorf("рабочий предел переносов %d, want %d", got, maxUnits)
	}
	w := newActWorld(t)
	for i := range maxUnits {
		w.transcript(filepath.Join(filepath.Dir(w.main), fmt.Sprintf("33333333-3333-4333-8333-%012d.jsonl", i)), "claude", "-p", "x\n")
	}
	if res := w.mustPass(0); res.Act.Units != maxUnits+1 || res.Act.Verified != maxUnits+1 {
		t.Fatalf("%s", res.Act)
	}
	w.backup(w.start.Add(time.Hour))
	const limit = 20 // перенос в разы дороже сверки
	w.hooks.Act.maxMoves = limit
	if res := w.mustPass(3 * time.Hour); res.Act.Moved != limit || res.Act.Stays[stayLimit] != maxUnits+1-limit {
		t.Fatalf("%s", res.Act)
	}
	b := newActWorld(t)
	b.transcript(filepath.Join(filepath.Dir(b.main), "ffffffff-ffff-4fff-8fff-ffffffffffff.jsonl"), "claude", "-p", "ready\n")
	b.hooks.Budget = 30 // 15 байт сверки трёх файлов, 15 — сессиям: первая идёт всегда, на вторую предела уже нет
	if res := b.mustPass(0); res.Summary.Match != 3 || res.Act.Verified != 1 || res.Act.Stays[stayBudget] != 1 {
		t.Fatalf("%+v %s", res.Summary, res.Act)
	}
}

// Запись крупнее остатка предела идёт в сверку, перенос и удаление, хотя мелкая перед ней уже прочитана.
func TestLargeSessionGoesAfterSmall(t *testing.T) {
	w := newActWorld(t)
	w.transcript(filepath.Join(filepath.Dir(w.main), "ffffffff-ffff-4fff-8fff-ffffffffffff.jsonl"), "claude", "-p", strings.Repeat("x", 200))
	w.hooks.Budget = 300 // по 150 байт сверке и сессиям: 9 читает мелкая, крупной нужно 200
	if res := w.mustPass(0); res.Summary.Match != 3 || res.Act.Verified != 2 {
		t.Fatalf("%+v %s", res.Summary, res.Act)
	}
	w.backup(w.start.Add(time.Hour))
	if res := w.mustPass(3 * time.Hour); res.Act.Moved != 2 {
		t.Fatalf("%+v %s", res.Summary, res.Act)
	}
	w.hooks.Budget = 205 // корзине достаётся весь предел: 9 читает мелкая, крупной нужно 200
	if res := w.mustPass(11 * time.Hour); res.Act.Deleted != len(w.files())+1 {
		t.Fatalf("%+v %s", res.Summary, res.Act)
	}
}

// forgetChanges убирает из состояния и манифестов время изменения файлов сессий: так их писала прежняя версия.
func (w *actWorld) forgetChanges(units ...string) {
	w.t.Helper()
	done := map[string]bool{}
	forget := func(path string, record func(doc map[string]any, unit string) map[string]any) {
		var doc map[string]any
		d := json.NewDecoder(bytes.NewReader(diskBytes(w.t, path)))
		d.UseNumber() // наносекунды в float64 не помещаются
		w.ok(d.Decode(&doc))
		for _, unit := range units {
			if r := record(doc, unit); r["changed_ns"] != nil {
				delete(r, "changed_ns")
				done[unit] = true
			}
		}
		b, err := json.Marshal(doc)
		w.ok(err)
		w.ok(os.WriteFile(path, b, 0o600))
	}
	forget(w.hooks.StatePath, func(doc map[string]any, unit string) map[string]any {
		all, _ := doc["units"].(map[string]any)
		r, _ := all[unit].(map[string]any)
		return r
	})
	manifests, err := filepath.Glob(filepath.Join(w.hooks.Act.trashDir(), "*", manifestName))
	w.ok(err)
	for _, path := range manifests {
		forget(path, func(doc map[string]any, unit string) map[string]any {
			if doc["unit"] != unit {
				return nil
			}
			return doc
		})
	}
	if len(done) != len(units) {
		w.t.Fatalf("время изменения убрано у %d из %d сессий", len(done), len(units))
	}
}

// Сверенная сессия читается заново, только если её файл или сумма в базе с тех пор изменились.
func TestUnchangedSessionIsNotReadAgain(t *testing.T) {
	// swap меняет содержимое, сохраняя размер, mtime и inode.
	swap := func(w *actWorld, path string) {
		st, err := os.Stat(path)
		w.ok(err)
		w.ok(os.WriteFile(path, []byte(strings.Repeat("#", int(st.Size()))), 0o600))
		w.ok(os.Chtimes(path, st.ModTime(), st.ModTime()))
	}
	reading := func(w *actWorld) *int {
		reads := new(int)
		w.hooks.Act.step = func(step string) {
			if step == "read" {
				*reads++
			}
		}
		return reads
	}
	// two — две сверенные сессии: первая по порядку с записью прежней версии, она читается и тратит весь предел.
	two := func(t *testing.T) (w *actWorld, first string) {
		w = newActWorld(t)
		first = filepath.Join(filepath.Dir(w.main), "00000000-3333-4333-8333-000000000000.jsonl")
		w.transcript(first, "claude", "-p", "first\n")
		if res := w.mustPass(0); res.Act.Verified != 2 {
			t.Fatalf("%s", res.Act)
		}
		w.backup(w.start.Add(time.Hour))
		w.forgetChanges(first)
		w.hooks.Budget = 1
		return w, first
	}
	t.Run("ничего не менялось", func(t *testing.T) {
		w, first := two(t)
		reads := reading(w)
		if res := w.mustPass(3 * time.Hour); res.Act.Moved != 2 || *reads != 1 {
			t.Fatalf("чтений %d: %s", *reads, res.Act)
		}
		w.forgetChanges(first)
		if res := w.mustPass(10 * time.Hour); res.Act.Deleted != 5 || *reads != 2 {
			t.Fatalf("чтений %d: %s", *reads, res.Act)
		}
	})
	t.Run("запись прежней версии ждёт предела", func(t *testing.T) {
		w, _ := two(t)
		w.forgetChanges(w.main)
		if res := w.mustPass(3 * time.Hour); res.Act.Moved != 1 || res.Act.Stays[stayBudget] != 1 {
			t.Fatalf("%s", res.Act)
		}
	})
	t.Run("подмена до переноса", func(t *testing.T) {
		w := newActWorld(t)
		w.verified()
		reads := reading(w)
		swap(w, w.tool)
		w.stays(w.mustPass(3*time.Hour), stayList)
		if *reads == 0 {
			t.Fatal("изменённый файл не прочитан")
		}
	})
	t.Run("подмена в корзине", func(t *testing.T) {
		w := newActWorld(t)
		w.moved()
		swap(w, w.trashed()[w.sub])
		if res := w.mustPass(10 * time.Hour); res.Act.Deleted != 0 || res.Act.Returned != 4 || w.inPlace() != 4 {
			t.Fatalf("%s %v", res.Act, res.Errors)
		}
	})
	t.Run("другая сумма в базе", func(t *testing.T) {
		w := newActWorld(t)
		w.verified()
		reads := reading(w)
		w.db.blobs[w.tool] = "TOOL OUTPUT"
		w.stays(w.mustPass(3*time.Hour), stayList)
		if *reads == 0 {
			t.Fatal("сессия с другой суммой в базе не прочитана")
		}
	})
	t.Run("сменились только права", func(t *testing.T) {
		w := newActWorld(t)
		w.verified()
		reads := reading(w)
		w.ok(os.Chmod(w.main, 0o400))
		if res := w.mustPass(3 * time.Hour); res.Act.Moved != 1 || *reads == 0 {
			t.Fatalf("чтений %d: %s", *reads, res.Act)
		}
	})
	// У всех файлов сменилось ctime (переезд папки, chmod): предел держит их, как любые непрочитанные.
	t.Run("изменённые ждут предела", func(t *testing.T) {
		w, _ := two(t)
		reads := reading(w)
		chmod := func(paths ...string) {
			for _, path := range paths {
				w.ok(os.Chmod(path, 0o400))
			}
		}
		chmod(w.files()...)
		if res := w.mustPass(3 * time.Hour); res.Act.Moved != 1 || res.Act.Stays[stayBudget] != 1 || *reads != 1 {
			t.Fatalf("чтений %d: %s", *reads, res.Act)
		}
		*reads = 0
		if res := w.mustPass(3 * time.Hour); res.Act.Moved != 1 || *reads != 4 {
			t.Fatalf("чтений %d: %s", *reads, res.Act)
		}
		chmod(slices.Collect(maps.Values(w.trashed()))...)
		*reads = 0
		if res := w.mustPass(10 * time.Hour); res.Act.Deleted != 1 || len(res.Errors) != 0 || *reads != 1 {
			t.Fatalf("чтений %d: %s %v", *reads, res.Act, res.Errors)
		}
	})
	// После остановки процесса аренды нет: завершённый разбором перенос содержимого не подтверждает.
	t.Run("подмена после прерванного переноса", func(t *testing.T) {
		w := newActWorld(t)
		w.verified()
		if !w.killAt(6, func() { w.mustPass(3 * time.Hour) }) || len(w.trashed()) != 4 { // mkdir, manifest, 4 rename
			t.Fatal("перенос не прерван после последнего rename")
		}
		swap(w, w.trashed()[w.sub])
		w.mustPass(3 * time.Hour)
		if res := w.mustPass(10 * time.Hour); res.Act.Deleted != 0 || res.Act.Returned != 4 {
			t.Fatalf("%s %v", res.Act, res.Errors)
		}
	})
	t.Run("подмена в корзине, путь занят", func(t *testing.T) {
		w := newActWorld(t)
		w.moved()
		swap(w, w.trashed()[w.sub])
		for _, path := range w.files() {
			w.write(path, "другой файл")
		}
		for range 2 {
			if res := w.mustPass(10 * time.Hour); res.Act.Deleted != 0 || len(w.trashed()) != 4 {
				t.Fatalf("%s %v", res.Act, res.Errors)
			}
		}
	})
	t.Run("удаление прервано", func(t *testing.T) {
		w := newActWorld(t)
		w.moved()
		w.ok(os.Remove(w.trashed()[w.tool]))
		reads := reading(w)
		if res := w.mustPass(10 * time.Hour); res.Act.Deleted != 3 || *reads == 0 {
			t.Fatalf("чтений %d: %s", *reads, res.Act)
		}
	})
}

// Прочитанное в корзине идёт в счёт предела: на вторую сессию его не осталось, она ждёт следующего прохода.
func TestTrashReadsCountAgainstBudget(t *testing.T) {
	w := newActWorld(t)
	last := filepath.Join(filepath.Dir(w.main), "ffffffff-ffff-4fff-8fff-ffffffffffff.jsonl")
	w.transcript(last, "claude", "-p", "last\n")
	w.mustPass(0)
	w.backup(w.start.Add(time.Hour))
	if res := w.mustPass(3 * time.Hour); res.Act.Moved != 2 {
		t.Fatalf("%s", res.Act)
	}
	w.forgetChanges(w.main, last) // запись прежней версии: файлы читаются
	w.hooks.Budget = 9            // ровно файлы первой сессии
	for _, at := range []struct {
		pass    time.Duration
		deleted int
	}{{11 * time.Hour, len(w.files())}, {12 * time.Hour, 1}} {
		if res := w.mustPass(at.pass); res.Act.Deleted != at.deleted {
			t.Fatalf("%v: %s", at.pass, res.Act)
		}
	}
}

// Хвост непроверенных файлов длиннее предела чтения: готовая сессия переносится, срок корзины действует, сверка идёт дальше.
func TestUncheckedTailDoesNotStopRemoval(t *testing.T) {
	w := newActWorld(t)
	w.verified()
	for i := range 100 {
		w.transcript(filepath.Join(filepath.Dir(w.main), fmt.Sprintf("00000000-3333-4333-8333-%012d.jsonl", i)), "claude", "-p", "x\n")
	}
	w.hooks.Budget = 40
	res := w.mustPass(3 * time.Hour)
	if res.Act.Moved != 1 || w.trashed()[w.main] == "" || res.Summary.Checked != 10 || res.Summary.Budget != 90 {
		t.Fatalf("%+v %s", res.Summary, res.Act)
	}
	if res = w.mustPass(11 * time.Hour); res.Act.Deleted != len(w.files()) || res.Summary.Checked != 10 {
		t.Fatalf("%+v %s", res.Summary, res.Act)
	}
}

// Готовая к переносу сессия идёт раньше сверки новых, даже если её имя последнее, а бюджета на всех не хватает.
func TestReadySessionGoesFirst(t *testing.T) {
	w := newActWorld(t)
	ready := filepath.Join(filepath.Dir(w.main), "ffffffff-ffff-4fff-8fff-ffffffffffff.jsonl")
	w.transcript(ready, "claude", "-p", "ready\n")
	w.mustPass(0)
	w.backup(w.start.Add(time.Hour))
	w.ok(os.Chtimes(w.main, w.start, w.start))
	for i := range maxUnits {
		w.transcript(filepath.Join(filepath.Dir(w.main), fmt.Sprintf("33333333-3333-4333-8333-%012d.jsonl", i)), "claude", "-p", "x\n")
	}
	w.forgetChanges(ready)        // запись прежней версии: готовая сессия читается
	w.hooks.Budget = 4 * maxUnits // половина — сверке новых файлов, вторая — 6 байт готовой сессии и новые, кроме трёх
	res := w.mustPass(3 * time.Hour)
	if w.trashed()[ready] == "" || res.Act.Moved != 1 || res.Act.Verified != maxUnits-3 {
		t.Fatalf("%s", res.Act)
	}
}

// Сессия, которую база не знает или знает другой, сутки не перечитывается.
func TestUnlistedSessionWaitsADay(t *testing.T) {
	w := newActWorld(t)
	calls := 0
	w.list = func(path string) ([]Stored, error) {
		calls++
		list, err := w.stored(path)
		return slices.DeleteFunc(list, func(s Stored) bool { return s.Path == w.tool }), err
	}
	for _, tc := range []struct {
		at    time.Duration
		calls int
	}{{0, 1}, {time.Hour, 1}, {24*time.Hour - time.Second, 1}, {24 * time.Hour, 2}, {25 * time.Hour, 2}} {
		w.stays(w.mustPass(tc.at), stayList)
		if calls != tc.calls {
			t.Fatalf("через %v список спрошен %d раз вместо %d", tc.at, calls, tc.calls)
		}
	}
	w.list = w.stored
	if res := w.mustPass(48 * time.Hour); res.Act.Verified != 1 {
		t.Fatalf("после починки базы: %s", res.Act)
	}
}

func TestOtherFileSystemIsRefused(t *testing.T) {
	w := newActWorld(t)
	if _, err := os.Stat("/dev/shm"); errors.Is(err, fs.ErrNotExist) {
		t.Skip("нет /dev/shm")
	}
	shm, err := os.MkdirTemp("/dev/shm", "aguard-trash-")
	w.ok(err)
	t.Cleanup(func() { _ = os.RemoveAll(shm) })
	a, errA := os.Stat(shm)
	b, errB := os.Stat(w.home)
	w.ok(errors.Join(errA, errB))
	if strings.Split(fileInodeKey(a), ":")[0] == strings.Split(fileInodeKey(b), ":")[0] {
		t.Skip("временная папка на той же файловой системе, что /dev/shm")
	}
	w.verified()
	w.hooks.Act.Dir = shm
	w.stays(w.mustPass(3*time.Hour), stayCrossDev)
	if left, err := w.hooks.Act.entries(); err != nil || len(left) != 0 {
		t.Fatalf("в корзине осталась папка %v %v", left, err)
	}
}

func TestDryRunOfActChangesNothing(t *testing.T) {
	w := newActWorld(t)
	w.verified()
	w.hooks.Act.DryRun = true
	before := w.tree()
	res := w.mustPass(3 * time.Hour)
	if res.Act.Moved != 1 || len(res.Moves) != 1 || !strings.Contains(res.Moves[0], w.main) {
		t.Fatalf("план переноса: %s %v", res.Act, res.Moves)
	}
	if !maps.Equal(before, w.tree()) {
		t.Fatal("пробный проход что-то изменил")
	}
	w.registry = liveRegistry()
	if res := w.mustPass(3 * time.Hour); len(res.Stays) != 1 || !strings.Contains(res.Stays[0], stayLive) {
		t.Fatalf("причина не показана: %v", res.Stays)
	}
	w.registry, w.hooks.Act.DryRun = fakeRegistry{}, false
	if res := w.mustPass(4 * time.Hour); res.Act.Moved != 1 {
		t.Fatal(res.Act)
	}
	w.hooks.Act.DryRun = true
	before = w.tree()
	if res := w.mustPass(12 * time.Hour); res.Act.Deleted != 4 || !maps.Equal(before, w.tree()) {
		t.Fatalf("пробный проход по корзине: %s", res.Act)
	}
}

// В режиме log ни корзины, ни записей о сессиях, строка сводки прежняя.
func TestLogModeIsUnchanged(t *testing.T) {
	w := newActWorld(t)
	w.config.Mode = "log"
	w.hooks.Act = Act{Home: w.home, Dir: w.hooks.Act.Dir, LoaderState: w.hooks.Act.LoaderState, List: func(context.Context, string) ([]Stored, error) {
		t.Error("log спросил список базы")
		return nil, nil
	}}
	res := w.mustPass(0)
	const want = "candidates=2 checked=2 match=2 diff=0 gone=0 live=0 open=0 worker=0 rollouts=0 budget=0 changed=0 cached=0 errors=0 hidden=0 bytes=9"
	if res.Summary.String() != want || len(res.Moves)+len(res.Stays) != 0 || w.inPlace() != 4 {
		t.Fatalf("%s", res.Summary)
	}
	if state := string(diskBytes(t, w.hooks.StatePath)); strings.Contains(state, "units") {
		t.Fatalf("состояние: %s", state)
	}
	if entries, err := os.ReadDir(filepath.Dir(w.hooks.StatePath)); err != nil || slices.ContainsFunc(entries, func(e fs.DirEntry) bool { return strings.HasPrefix(e.Name(), "trash") }) {
		t.Fatalf("%v %v", entries, err)
	}
}

func TestBackupMoment(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	path := filepath.Join(t.TempDir(), "last-ok-start")
	if at, err := backupMoment(path, now); err == nil || !at.IsZero() {
		t.Errorf("файла нет: %v %v", at, err)
	}
	for body, good := range map[string]bool{"1799990000\n": true, "": false, "abc\n": false, "0\n": false, "-5\n": false, "1800000100\n": false} {
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		at, err := backupMoment(path, now)
		if (err == nil) != good || good != at.Equal(time.Unix(1_799_990_000, 0)) || !good && !at.IsZero() {
			t.Errorf("%q: %v %v", body, at, err)
		}
	}
}

func TestParseStored(t *testing.T) {
	sum := sha256Hex("x")
	list, err := ParseStored("/a\\tb\t1\t" + sum + "\n/c\t0\t" + sum + "\n")
	if err != nil || len(list) != 2 || list[0] != (Stored{"/a\tb", 1, sum}) {
		t.Fatalf("%v %v", list, err)
	}
	for name, out := range map[string]string{
		"пусто": "", "оборвано": "/a\t1\t" + sum, "два поля": "/a\t1\n", "относительный путь": "a\t1\t" + sum + "\n",
		"размер": "/a\t-1\t" + sum + "\n", "сумма": "/a\t1\tabc\n", "два содержимых": "/a\t1\t" + sum + "\n/a\t2\t" + sum + "\n",
	} {
		if list, err := ParseStored(out); err == nil {
			t.Errorf("%s: принято %v", name, list)
		}
	}
}

// Время спрашивают у файла под арендой, а не до неё, и сравнивают у каждого.
func TestChangeTimes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "f")
	if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	l, err := takeLease(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := l.release(); err != nil {
			t.Error(err)
		}
	})
	before := changeTimes([]*lease{l})
	if err := os.Chmod(path, 0o400); err != nil {
		t.Fatal(err)
	}
	if now := changeTimes([]*lease{l}); !sameTimes(before, before) || sameTimes(before, now) {
		t.Fatalf("было %v, стало %v", before, now)
	}
	for _, other := range [][]int64{nil, {1}, {2, 5}, {1, 5, 5}, {5, 1}} {
		if sameTimes([]int64{1, 5}, other) {
			t.Errorf("%v принято за прежнее", other)
		}
	}
	if sameTimes(nil, nil) || sameTimes([]int64{0}, []int64{0}) {
		t.Error("неизвестное время принято за прежнее")
	}
}
