package prune

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// Ночной проход не трогает дерево, в котором есть папка другого пользователя, даже если права родителя
// позволили бы ядру удалить её содержимое (чужая 0777 и пустая 0755). Чужой владелец подменён по inode:
// создать запись другого uid без root тест не может.
func TestRunKeepsTreeWithForeignDirectory(t *testing.T) {
	c, now := world(t)
	session := filepath.Join(c.Root, "-project", oldID)
	outer := filepath.Join(filepath.Dir(c.Root), "tree-foreign", "outer")
	foreign := map[[2]uint64]bool{}
	var keep []string
	for _, top := range []string{session, outer} {
		for _, dir := range []struct {
			name string
			mode os.FileMode
			file bool
		}{{"open", 0o777, true}, {"empty", 0o755, false}} {
			p := filepath.Join(top, dir.name)
			if err := os.MkdirAll(p, 0o700); err != nil {
				t.Fatal(err)
			}
			keep = append(keep, p)
			if dir.file {
				f := filepath.Join(p, "b")
				if err := os.WriteFile(f, []byte("x"), 0o600); err != nil {
					t.Fatal(err)
				}
				keep = append(keep, f)
			}
			if err := os.Chmod(p, dir.mode); err != nil {
				t.Fatal(err)
			}
			var st unix.Stat_t
			if err := unix.Stat(p, &st); err != nil {
				t.Fatal(err)
			}
			foreign[[2]uint64{st.Dev, st.Ino}] = true
		}
		own := filepath.Join(top, "a")
		if err := os.WriteFile(own, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		keep = append(keep, own)
	}
	prev := entryOwner
	entryOwner = func(st *unix.Stat_t) uint32 {
		if foreign[[2]uint64{st.Dev, st.Ino}] {
			return uint32(os.Getuid() + 1)
		}
		return st.Uid
	}
	t.Cleanup(func() { entryOwner = prev })

	future := now.Add(20 * 24 * time.Hour)
	c.Mode, c.OutsideMode, c.Window = ModeAct, ModeAct, windowAround(future)
	r := Run(context.Background(), c, baseHooks(t, future))
	if r.Err != nil {
		t.Fatal(r.Err)
	}
	for _, p := range keep {
		if !exists(t, p) {
			t.Errorf("%s removed: tree with a foreign directory must stay whole", strings.TrimPrefix(p, c.Home))
		}
	}
	reasons := map[string]string{}
	for _, item := range append(append([]Candidate(nil), r.Items...), r.Outside...) {
		if item.Removed && (item.ID == oldID || strings.Contains(item.Path, "tree-foreign")) {
			t.Errorf("candidate %s reported removed", item.Path)
		}
		if item.ID == oldID {
			reasons["session"] = item.Reason
		}
		if strings.Contains(item.Path, "tree-foreign") {
			reasons["outside"] = item.Reason
		}
	}
	for _, kind := range []string{"session", "outside"} {
		if !strings.HasPrefix(reasons[kind], "чужой владелец: ") {
			t.Errorf("%s reason = %q, want «чужой владелец»", kind, reasons[kind])
		}
	}
	if exists(t, filepath.Join(c.Root, "-project", otherID)) {
		t.Errorf("own old session beside the foreign tree was not removed")
	}
}

// markForeign подменяет владельца записи p (по паре dev/ino) на чужого, пока foreign() верно.
func markForeign(t *testing.T, p string, foreign func() bool) {
	t.Helper()
	var s unix.Stat_t
	if err := unix.Lstat(p, &s); err != nil {
		t.Fatal(err)
	}
	orig := entryOwner
	t.Cleanup(func() { entryOwner = orig })
	entryOwner = func(st *unix.Stat_t) uint32 {
		if st.Dev == s.Dev && st.Ino == s.Ino && foreign() {
			return uint32(os.Getuid() + 1)
		}
		return orig(st)
	}
}

// reportFor — запись отчёта прохода о кандидате p.
func reportFor(t *testing.T, c Config, h Hooks, p string) Candidate {
	t.Helper()
	r := Run(context.Background(), c, h)
	if r.Err != nil {
		t.Fatal(r.Err)
	}
	for _, it := range append(r.Items, r.Outside...) {
		if it.Path == p {
			return it
		}
	}
	t.Fatalf("нет записи о %s в отчёте", p)
	return Candidate{}
}

// Каждое место сверки владельца — отдельным сценарием (ревью 1217-1054: в общем тесте обход останавливается на
// первой чужой записи, и пять проверок из шести переживали мутанта): чужой сам кандидат, чужая открытая 0777 и пустая
// 0755 папка внутри, чужой файл внутри, чужой отдельный файл; в сессии, scratchpad, вне корня и в glint-probes. Свой
// сосед удаляется — проход не останавливается целиком.
func TestRunKeepsEachForeignEntryKind(t *testing.T) {
	for _, slot := range []string{"session", "scratch", "outside", "glint"} {
		for _, kind := range []string{"top", "full0777", "empty0755", "childFile", "looseFile"} {
			if kind == "looseFile" && (slot == "session" || slot == "scratch") {
				continue
			}
			t.Run(slot+"/"+kind, func(t *testing.T) {
				c, now := world(t)
				future := now.Add(20 * 24 * time.Hour)
				c.Mode, c.OutsideMode, c.Window = ModeAct, ModeAct, windowAround(future)
				base := filepath.Dir(c.Root)
				top, own := filepath.Join(base, "foreign"), filepath.Join(base, "mine")
				switch slot {
				case "session":
					top, own = filepath.Join(c.Root, "-project", oldID), filepath.Join(c.Root, "-project", otherID)
				case "scratch":
					const x, y = "100000000001", "100000000002"
					top, own = filepath.Join(c.Root, "s", x), filepath.Join(c.Root, "s", y)
					ownScratchpads(t, c, deadSession, now, x, y)
				case "glint":
					top, own = filepath.Join(base, "glint-probes", "foreign"), filepath.Join(base, "glint-probes", "mine")
				}
				file := func(p string) {
					if err := os.WriteFile(p, []byte("hello"), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				dir := func(p string, m os.FileMode) {
					if err := os.MkdirAll(p, 0o700); err != nil {
						t.Fatal(err)
					}
					if err := os.Chmod(p, m); err != nil {
						t.Fatal(err)
					}
				}
				target, keep := top, []string{top}
				if kind == "looseFile" {
					dir(filepath.Dir(top), 0o700)
					file(top)
					file(own)
				} else {
					dir(top, 0o700)
					dir(own, 0o700)
					file(filepath.Join(own, "data"))
					a := filepath.Join(top, "a")
					file(a)
					keep = append(keep, a)
					if kind != "top" {
						target = filepath.Join(top, "foreign")
						keep = append(keep, target)
					}
					switch kind {
					case "full0777":
						dir(target, 0o777)
						b := filepath.Join(target, "b")
						file(b)
						keep = append(keep, b)
					case "empty0755":
						dir(target, 0o755)
					case "childFile":
						file(target)
						if err := os.Chmod(top, 0o555); err != nil {
							t.Fatal(err)
						}
						t.Cleanup(func() { _ = os.Chmod(top, 0o700) })
					}
				}
				markForeign(t, target, func() bool { return true })
				it := reportFor(t, c, baseHooks(t, future), top)
				if it.Removed || !strings.HasPrefix(it.Reason, "чужой владелец: ") {
					t.Errorf("removed=%v reason=%q", it.Removed, it.Reason)
				}
				for _, p := range keep {
					if !exists(t, p) {
						t.Errorf("пропала запись %s", filepath.Base(p))
					}
				}
				if kind == "childFile" {
					if st, err := os.Stat(top); err != nil || st.Mode().Perm() != 0o555 {
						t.Error("права родителя изменены до того, как найден чужой файл")
					}
				}
				if _, err := os.Lstat(own); !os.IsNotExist(err) {
					t.Errorf("свой сосед не удалён: %v", err)
				}
			})
		}
	}
}

// Владелец сменился после предпроверки, до удаления: сверка при удалении (открытой папки и каждой записи) держит дерево.
func TestRunRechecksOwnerAfterPreflight(t *testing.T) {
	for _, kind := range []string{"top", "childFile"} {
		t.Run(kind, func(t *testing.T) {
			c, now := world(t)
			future := now.Add(20 * 24 * time.Hour)
			c.Mode, c.Window = ModeAct, windowAround(future)
			h := baseHooks(t, future)
			top := filepath.Join(c.Root, "-project", oldID)
			child := filepath.Join(top, "scratch.txt")
			p := top
			if kind == "childFile" {
				p = child
			}
			seen, foreign := false, false
			markForeign(t, p, func() bool { seen = true; return foreign })
			// Live спрашивается между предпроверкой и удалением: тут владелец и меняется.
			h.Live = func(context.Context) (map[string]bool, error) {
				if seen {
					foreign = true
				}
				return map[string]bool{}, nil
			}
			it := reportFor(t, c, h, top)
			if !foreign {
				t.Fatal("смена владельца не случилась: хук не вызван после предпроверки")
			}
			if it.Removed || !exists(t, child) || !strings.HasPrefix(it.Reason, "чужой владелец: ") {
				t.Errorf("removed=%v child=%v reason=%q", it.Removed, exists(t, child), it.Reason)
			}
		})
	}
}
