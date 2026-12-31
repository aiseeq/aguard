package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/transcriptrotate"
	"github.com/aiseeq/akit/v2/session"
)

func rotateApp(t *testing.T) (*app, *bytes.Buffer) {
	t.Helper()
	home := t.TempDir()
	out := &bytes.Buffer{}
	return &app{home: home, cfgPath: filepath.Join(home, "config.toml"), stateDir: filepath.Join(home, ".local", "state", "aguard"), out: out}, out
}

func stubTl(t *testing.T, home, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(home, "bin"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "bin", "tl"), []byte("#!/bin/sh\n"+body), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", filepath.Join(home, "bin")+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// Список базы берётся у tl по пути транскрипта; коды 2 и 4, пустой и битый ответ — ошибка, а не пустой список.
func TestStoredTranscript(t *testing.T) {
	sum := strings.Repeat("ab", 32)
	for _, tc := range []struct{ name, body, fails string }{
		{"список", `[ "$*" = "restore /p/a.jsonl --list" ] || exit 9; printf '/p/a.jsonl\t5\t` + sum + `\n'`, ""},
		{"код 4", "echo partly loaded >&2; exit 4", "partly loaded"},
		{"код 2", "echo no such session >&2; exit 2", "exit status 2"},
		{"список и код 4", `printf '/p/a.jsonl\t5\t` + sum + `\n'; exit 4`, "exit status 4"},
		{"пусто", "exit 0", "empty"},
		{"не список", "echo hello", "bad line"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, _ := rotateApp(t)
			stubTl(t, a.home, tc.body)
			list, err := a.storedTranscript(t.Context(), "/p/a.jsonl")
			if missing := errors.Is(err, transcriptrotate.ErrUnlisted); missing != (tc.name == "код 2") {
				t.Fatalf("«сессии нет» = %v: %v", missing, err)
			}
			if tc.fails != "" {
				if err == nil || !strings.Contains(err.Error(), tc.fails) || list != nil {
					t.Fatalf("%v %v", list, err)
				}
				return
			}
			if err != nil || len(list) != 1 || list[0] != (transcriptrotate.Stored{Path: "/p/a.jsonl", Size: 5, SHA256: sum}) {
				t.Fatalf("%v %v", list, err)
			}
		})
	}
}

func TestTranscriptRestoreCommand(t *testing.T) {
	const id = "11111111-1111-4111-8111-111111111111"
	a, out := rotateApp(t)
	path := filepath.Join(a.home, ".claude", "projects", "-p", id+".jsonl")
	entry := filepath.Join(a.stateDir, "transcript-rotate", "trash", "20261201T120000.000000000Z")
	place := filepath.Join(entry, ".claude", "projects", "-p", id+".jsonl")
	if err := os.MkdirAll(filepath.Dir(place), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte("main\n"))
	manifest := `{"version":1,"unit":"` + path + `","session":"` + id + `","moved":"2026-12-01T12:00:00Z","way":"trash","done":true,"files":[{"path":"` + path + `","size":5,"sha256":"` + hex.EncodeToString(sum[:]) + `"}]}`
	for file, body := range map[string]string{place: "main\n", filepath.Join(entry, "manifest.json"): manifest, path: "new\n"} {
		if err := os.WriteFile(file, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := a.transcriptRotateCmd(t.Context(), []string{"-restore", id}); err == nil || !strings.Contains(err.Error(), "путь занят") {
		t.Fatalf("занятый путь: %v", err)
	}
	if b, err := os.ReadFile(path); err != nil || string(b) != "new\n" {
		t.Fatalf("файл перезаписан: %q %v", b, err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := a.transcriptRotateCmd(t.Context(), []string{"-restore", id}); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(path); err != nil || string(b) != "main\n" || !strings.Contains(out.String(), path) {
		t.Fatalf("возврат: %q %v, вывод %q", b, err, out)
	}
	for _, args := range [][]string{{}, {"-act"}, {"-restore", id, "-act"}, {"-restore", id, "-dry-run"}, {"-restore", id, "x"}} {
		if err := a.transcriptRotateCmd(t.Context(), args); err == nil {
			t.Errorf("принято: %v", args)
		}
	}
}

// -act показывает план act при любом mode, конфиг и папка состояния остаются как были.
func TestDryRunActUnderAnyMode(t *testing.T) {
	db := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})) // база без единого файла
	defer db.Close()
	t.Setenv("TL_CLICKHOUSE_URL", db.URL)
	for _, mode := range []string{"off", "log"} {
		a, out := rotateApp(t)
		a.reg, a.procDir = session.Registry{Dir: t.TempDir()}, t.TempDir()
		cfg := "[transcript_rotate]\nmode = \"" + mode + "\"\n"
		if err := os.WriteFile(a.cfgPath, []byte(cfg), 0o600); err != nil {
			t.Fatal(err)
		}
		for _, args := range [][]string{{"-dry-run"}, {"-dry-run", "-act"}} {
			out.Reset()
			if err := a.transcriptRotateCmd(t.Context(), args); err != nil {
				t.Fatalf("%s %v: %v", mode, args, err)
			}
			if plan := strings.Contains(out.String(), "transcript-rotate act units=0"); plan != (len(args) == 2) {
				t.Errorf("%s %v: %s", mode, args, out)
			}
		}
		if b, err := os.ReadFile(a.cfgPath); err != nil || string(b) != cfg {
			t.Errorf("конфиг изменён: %q %v", b, err)
		}
		if _, err := os.Lstat(a.stateDir); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("появилась папка состояния: %v", err)
		}
	}
}

// В log строка о корзине есть, только если корзина не пуста.
func TestRotateTrashLine(t *testing.T) {
	var res transcriptrotate.Result
	if line := rotateTrashLine("log", &res); line != "" {
		t.Errorf("пустая корзина: %q", line)
	}
	res.Act.Trash, res.Act.TrashBytes = 2, 31
	if line := rotateTrashLine("log", &res); line != "trash entries=2 bytes=31 damaged=0" {
		t.Error(line)
	}
}

// Сквозь команду: прямая сессия Codex каждой учётки — кандидат, прочее из CODEX_HOME и журнал бенча — нет.
func TestRotateSeesDirectCodexSessions(t *testing.T) {
	a, out := rotateApp(t)
	a.reg, a.procDir = session.Registry{Dir: t.TempDir()}, t.TempDir()
	if err := os.WriteFile(a.cfgPath, []byte("[transcript_rotate]\nmode = \"log\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var rows bytes.Buffer
	for i, dir := range []string{".codex/sessions/2026/11/20", ".codex-personal/sessions/2026/11/20", ".codex/other", "bench/codex-home/sessions"} {
		path := filepath.Join(a.home, dir, "rollout.jsonl")
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("x\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		old := time.Now().Add(-30 * 24 * time.Hour)
		if err := os.Chtimes(path, old, old); err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(&rows, `{"file_id":%d,"path":%q,"kind":"codex-ext","size":2,"ingested":2}`+"\n", i+1, path)
	}
	db := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(rows.Bytes()) }))
	defer db.Close()
	t.Setenv("TL_CLICKHOUSE_URL", db.URL)
	// Байтов файлов подставная база не отдаёт: проход кончается ошибкой, важен лишь счёт кандидатов.
	err := a.transcriptRotateCmd(t.Context(), []string{"-dry-run"})
	if !strings.Contains(out.String(), "candidates=2 ") {
		t.Fatalf("%v\n%s", err, out)
	}
}

// Сессии читаются настоящим sqlite3 из базы с наибольшим номером, в том числе по ссылке и при незакрытом журнале WAL.
func TestCodexThreads(t *testing.T) {
	if _, err := exec.LookPath("sqlite3"); err != nil {
		t.Skip("sqlite3 не установлен")
	}
	const parent, child, lost = "aaaaaaaa-0000-7000-8000-000000000001", "aaaaaaaa-0000-7000-8000-000000000002", "aaaaaaaa-0000-7000-8000-000000000003"
	home, disk := t.TempDir(), t.TempDir()
	if _, err := codexThreads(t.Context(), home); err == nil || !strings.Contains(err.Error(), "нет базы") {
		t.Fatalf("баз нет: %v", err)
	}
	schema := "PRAGMA journal_mode=WAL; CREATE TABLE threads (id TEXT PRIMARY KEY, rollout_path TEXT NOT NULL, updated_at INTEGER NOT NULL);" +
		"CREATE TABLE thread_spawn_edges (parent_thread_id TEXT NOT NULL, child_thread_id TEXT NOT NULL PRIMARY KEY, status TEXT NOT NULL);"
	fill := func(base, sql string) {
		t.Helper()
		if out, err := exec.CommandContext(t.Context(), "sqlite3", base, schema+sql).CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
	}
	fill(filepath.Join(home, "state_9.sqlite"), "INSERT INTO threads VALUES ('"+child+"', '/old.jsonl', 1);")
	fill(filepath.Join(disk, "state_10.sqlite"), "")
	if err := os.Symlink(filepath.Join(disk, "state_10.sqlite"), filepath.Join(home, "state_10.sqlite")); err != nil {
		t.Fatal(err)
	}
	if threads, err := codexThreads(t.Context(), home); err != nil || len(threads.List) != 0 {
		t.Fatalf("пустая база: %v %v", threads, err)
	}
	fill(filepath.Join(disk, "state_11.sqlite"), "INSERT INTO threads VALUES ('"+parent+"', '/s/a.jsonl', 100), ('"+child+"', '/s/b.jsonl', 200);"+
		"INSERT INTO thread_spawn_edges VALUES ('"+parent+"', '"+child+"', 'open'), ('"+child+"', '"+lost+"', 'closed');")
	if err := os.Symlink(filepath.Join(disk, "state_11.sqlite"), filepath.Join(home, "state_11.sqlite")); err != nil {
		t.Fatal(err)
	}
	threads, err := codexThreads(t.Context(), home)
	want := transcriptrotate.Threads{Children: map[string][]string{parent: {child}, child: {lost}},
		List: []transcriptrotate.Thread{{ID: parent, Rollout: "/s/a.jsonl", Updated: time.Unix(100, 0)}, {ID: child, Rollout: "/s/b.jsonl", Updated: time.Unix(200, 0)}}}
	if err != nil || !reflect.DeepEqual(threads, want) {
		t.Fatalf("%+v %v", threads, err)
	}
	fill(filepath.Join(home, "state_12.sqlite"), "INSERT INTO threads VALUES ('не id', '/s/c.jsonl', 300);")
	if _, err := codexThreads(t.Context(), home); err == nil || !strings.Contains(err.Error(), "state_12.sqlite") {
		t.Fatalf("чужой формат принят: %v", err)
	}
}

func TestDeleteCodexThread(t *testing.T) {
	const id = "aaaaaaaa-0000-7000-8000-000000000001"
	home := t.TempDir()
	codex, seen := filepath.Join(home, "codex"), filepath.Join(home, "seen")
	for _, tc := range []struct{ tail, fails string }{{"", ""}, {"echo database is locked >&2; exit 1\n", "database is locked"}} {
		script := "#!/bin/sh\necho \"$CODEX_HOME $*\" > " + seen + "\n" + tc.tail
		if err := os.WriteFile(codex, []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
		err := deleteCodexThread(t.Context(), codex, "/h/.codex-personal", id)
		if (err != nil) != (tc.fails != "") || err != nil && !strings.Contains(err.Error(), tc.fails) {
			t.Fatalf("%v, ждали %q", err, tc.fails)
		}
		if b, err := os.ReadFile(seen); err != nil || string(b) != "/h/.codex-personal delete --force "+id+"\n" {
			t.Fatalf("%q %v", b, err)
		}
	}
}
