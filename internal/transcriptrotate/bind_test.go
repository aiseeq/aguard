package transcriptrotate

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

const bindHomeEnv = "AGUARD_ROTATE_BIND_HOME"

// Папки транскриптов и состояния aguard — bind-монтирования одного диска (ноут с 22.12.2026): прямой rename между ними
// даёт EXDEV, перенос идёт через монтирование, которое видит обе.
func TestRenameBetweenBindMountsOfOneDisk(t *testing.T) {
	if base := os.Getenv(bindHomeEnv); base != "" {
		renameBetweenBinds(t, base)
		return
	}
	unshare, err := exec.LookPath("unshare")
	if err != nil {
		t.Skipf("нет unshare: %v", err)
	}
	if out, err := exec.Command(unshare, "-rm", "true").CombinedOutput(); err != nil {
		t.Skipf("нет своего пространства монтирований: %v %s", err, out)
	}
	cmd := exec.Command(unshare, "-rm", "--", os.Args[0], "-test.run=^TestRenameBetweenBindMountsOfOneDisk$", "-test.v")
	cmd.Env = append(os.Environ(), bindHomeEnv+"="+t.TempDir())
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "--- PASS") {
		t.Fatalf("%v\n%s", err, out)
	}
}

func renameBetweenBinds(t *testing.T, base string) {
	ok := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	disk, home := filepath.Join(base, "disk"), filepath.Join(base, "home")
	for _, dir := range []string{"projects/p", "state"} {
		ok(os.MkdirAll(filepath.Join(disk, dir), 0o700))
	}
	for _, name := range []string{"projects", "state"} {
		ok(os.MkdirAll(filepath.Join(home, name), 0o700))
		ok(unix.Mount(filepath.Join(disk, name), filepath.Join(home, name), "", unix.MS_BIND, ""))
	}
	from, to := filepath.Join(home, "projects", "p", "s.jsonl"), filepath.Join(home, "state", "trash", "p", "s.jsonl")
	ok(os.WriteFile(from, []byte("session\n"), 0o600))
	ok(os.MkdirAll(filepath.Dir(to), 0o700))
	if err := renameNew(from, to); err != unix.EXDEV {
		t.Fatalf("прямой rename: %v, тест ничего не проверяет", err)
	}
	was, err := os.Stat(from)
	ok(err)
	ok(rename(from, to))
	got, err := os.Stat(to)
	ok(err)
	if !os.SameFile(was, got) {
		t.Fatal("в корзине другой файл")
	}
	ok(os.WriteFile(from, []byte("new\n"), 0o600))
	if err := rename(to, from); err == nil || !strings.Contains(err.Error(), errTaken.Error()) {
		t.Fatalf("занятый путь: %v", err)
	}
	ok(os.Remove(from))
	ok(rename(to, from)) // возврат
	if b, err := os.ReadFile(from); err != nil || string(b) != "session\n" {
		t.Fatalf("%q %v", b, err)
	}
}
