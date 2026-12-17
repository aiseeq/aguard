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
