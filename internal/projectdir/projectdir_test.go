package projectdir

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/aiseeq/akit/v2/session"
)

func mkdir(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(path, 0o700); err != nil {
		t.Fatal(err)
	}
}

func write(t *testing.T, path, text string) {
	t.Helper()
	mkdir(t, filepath.Dir(path))
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

const (
	liveID = "11111111-2222-3333-4444-555555555555"
	deadID = "99999999-2222-3333-4444-555555555555"
)

func TestOf(t *testing.T) {
	home := t.TempDir()
	at := func(parts ...string) string { return filepath.Join(append([]string{home}, parts...)...) }
	for _, dir := range []string{"git/alpha/.git", "git/alpha/internal/x", "work/beta/.git", "git/twin", "work/twin", "git/.hidden"} {
		mkdir(t, at(dir))
	}
	pointer := func(tree, repo string) { write(t, filepath.Join(tree, ".git"), "gitdir: "+repo+"/.git/worktrees/w\n") }
	pointer(at(".cache/worktrees/alpha/fix"), at("git/alpha"))
	mkdir(t, at(".cache/worktrees/alpha/fix/internal/x"))
	pointer(at("elsewhere/tree"), at("work/beta"))
	pointer(at(".cache/worktrees/renamed/fix"), at("git/alpha")) // папка кэша названа иначе: верим репозиторию
	pointer(at(".cache/worktrees/slot/fix"), at("elsewhere/slot"))
	pointer(home, at("git/alpha")) // дом под git: подъём до него не доходит
	write(t, at("git/notes"), "")  // файл — не репозиторий
	folder := session.ProjectFolder(at("git/alpha"))
	write(t, at(".claude/projects", folder, liveID+".jsonl"), "{}\n")
	tmp := at(".cache/claude-tmp/claude-1000")
	pointer(filepath.Join(tmp, "s", session.ScratchpadNumber(liveID), "scratchpad/tree"), at("work/beta"))

	m, err := New(home)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name, dir string
		want      Place
	}{
		{"репозиторий в git", at("git/alpha"), Place{"git", "alpha"}},
		{"репозиторий в work", at("work/beta"), Place{"work", "beta"}},
		{"папка внутри репозитория", at("git/alpha/internal/x"), Place{"git", "alpha"}},
		{"репозитория уже нет", at("git/gone/x"), Place{"git", "gone"}},
		{"рабочее дерево", at(".cache/worktrees/alpha/fix"), Place{"git", "alpha"}},
		{"папка в рабочем дереве", at(".cache/worktrees/alpha/fix/internal/x"), Place{"git", "alpha"}},
		{"рабочее дерево вне кэша", at("elsewhere/tree/x"), Place{"work", "beta"}},
		{"папка кэша названа иначе", at(".cache/worktrees/renamed/fix"), Place{"git", "alpha"}},
		{"дерево снято, репозиторий есть", at(".cache/worktrees/beta/old"), Place{"work", "beta"}},
		{"репозиторий дерева удалён", at(".cache/worktrees/gone/old"), Place{"", "gone"}},
		{"дерево репозитория вне git и work", at(".cache/worktrees/slot/fix"), Place{"", "slot"}},
		{"имя в двух пространствах", at(".cache/worktrees/twin/old"), Place{"", "twin"}},
		{"имя в двух пространствах, путь прямой", at("git/twin/x"), Place{"git", "twin"}},
		{"такое имя есть в другом пространстве", at("work/alpha/x"), Place{"work", "alpha"}},
		{"материалы тикета", at("agent-data/ticket/alpha/x"), Place{"git", "alpha"}},
		{"разовое", at("agent-data/month/beta"), Place{"work", "beta"}},
		{"материалы лида", at("agent-data/ticket/lead/x"), Place{"", "lead"}},
		{"данные инструкций", at(".claude/data/alpha/x"), Place{"git", "alpha"}},
		{"копия дерева для прогона", at("run/r1/alpha/x"), Place{"git", "alpha"}},
		{"папка прогона", at("run/r1"), Place{}},
		{"дерево бойца в прогоне", at("run/worker-a.0123456789abcdef/tree/x"), Place{}},
		{"зависимость дерева бойца", at("run/worker-a.0123456789abcdef/use-1/x"), Place{}},
		{"scratchpad, новая раскладка", filepath.Join(tmp, "s", session.ScratchpadNumber(liveID), "scratchpad/x"), Place{"git", "alpha"}},
		{"рабочее дерево в scratchpad чужого проекта", filepath.Join(tmp, "s", session.ScratchpadNumber(liveID), "scratchpad/tree/x"), Place{"work", "beta"}},
		{"файл в ~/git", at(".cache/worktrees/notes/x"), Place{"", "notes"}},
		{"scratchpad, прежняя раскладка", filepath.Join(tmp, folder, deadID, "scratchpad"), Place{"git", "alpha"}},
		{"scratchpad без сессии", filepath.Join(tmp, "s", session.ScratchpadNumber(deadID)), Place{}},
		{"scratchpad сессии из дома", filepath.Join(tmp, session.ProjectFolder(home), deadID), Place{}},
		{"дом", home, Place{}},
		{"корень пространства", at("git"), Place{}},
		{"корень рабочих деревьев", at(".cache/worktrees"), Place{}},
		{"agent-data без проекта", at("agent-data/ticket"), Place{}},
		{"папка с похожим началом", at("git-old/alpha"), Place{}},
		{"чужая папка", "/usr/share/alpha", Place{}},
		{"точки в пути", at("git/alpha/../../work/beta"), Place{"work", "beta"}},
		{"пусто", "", Place{}},
	} {
		if got, err := m.Of(c.dir); err != nil || got != c.want {
			t.Errorf("%s: Of(%s) = %+v, %v; ждали %+v", c.name, c.dir, got, err, c.want)
		}
	}
}

// Ссылка на папку — проект, как у ticketref.FindProjectIn; ссылка на файл, без цели, на саму себя и в закрытую
// папку — не проект и не ошибка. В Known ссылок нет.
func TestLinkedProjects(t *testing.T) {
	home := t.TempDir()
	at := func(parts ...string) string { return filepath.Join(append([]string{home}, parts...)...) }
	mkdir(t, at("git/alpha"))
	mkdir(t, at("work/zeta"))
	mkdir(t, at("src/x"))
	write(t, at("src/file"), "")
	for name, target := range map[string]string{
		"x": at("src/x"), "file": at("src/file"), "gone": at("src/gone"), "below-file": at("src/file/x"), "loop": "loop",
	} {
		if err := os.Symlink(target, at("work", name)); err != nil {
			t.Fatal(err)
		}
	}
	closed := at("src/closed")
	mkdir(t, filepath.Join(closed, "x"))
	if err := os.Symlink(filepath.Join(closed, "x"), at("work/closed")); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(closed, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chmod(closed, 0o700); err != nil {
			t.Error(err)
		}
	})
	check := func(wantSpace string, wantKnown ...string) {
		t.Helper()
		m, err := New(home)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(m.Known(), wantKnown) {
			t.Errorf("Known() = %q, ждали %q", m.Known(), wantKnown)
		}
		if want := []string{at("work/x")}; !slices.Equal(m.Links(), want) {
			t.Errorf("Links() = %q, ждали %q", m.Links(), want)
		}
		if got, err := m.Of(at(".cache/worktrees/x/old")); err != nil || got != (Place{wantSpace, "x"}) {
			t.Errorf("x: %+v, %v; ждали пространство %q", got, err, wantSpace)
		}
		for _, name := range []string{"file", "gone", "below-file", "loop", "closed"} {
			if got, err := m.Of(at(".cache/worktrees", name, "old")); err != nil || got != (Place{"", name}) {
				t.Errorf("%s: %+v, %v; ждали пустое пространство", name, got, err)
			}
		}
	}
	check("work", at("git/alpha"), at("work/zeta"))
	mkdir(t, at("git/x"))
	check("", at("git/alpha"), at("git/x"), at("work/zeta"))
}

func TestPlaceKey(t *testing.T) {
	for want, p := range map[string]Place{"git/alpha": {"git", "alpha"}, "": {"", "gone"}} {
		if got := p.Key(); got != want {
			t.Errorf("%+v.Key() = %q, ждали %q", p, got, want)
		}
	}
}

// Непрочитанные папки сессий — ошибка только для scratchpad: остальные пути называются и без них.
func TestOfUnreadSessions(t *testing.T) {
	home := t.TempDir()
	mkdir(t, filepath.Join(home, "git/alpha"))
	m, err := New(home) // ~/.claude/projects нет
	if err != nil {
		t.Fatal(err)
	}
	if got, err := m.Of(filepath.Join(home, "git/alpha")); err != nil || got != (Place{"git", "alpha"}) {
		t.Errorf("репозиторий: %+v, %v", got, err)
	}
	if got, err := m.Of(filepath.Join(home, ".cache/claude-tmp/claude-1000/s/000000000001")); err == nil || got != (Place{}) {
		t.Errorf("scratchpad без прочитанных сессий: %+v, %v; ждали ошибку", got, err)
	}
}

// .git не прочитался: ошибка вместе с проектом, который назван в пути.
func TestOfUnreadGit(t *testing.T) {
	home := t.TempDir()
	bad := filepath.Join(home, "git/alpha/bad")
	mkdir(t, bad)
	if err := os.Symlink(".git", filepath.Join(bad, ".git")); err != nil { // ссылка на саму себя
		t.Fatal(err)
	}
	m, err := New(home)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := m.Of(filepath.Join(bad, "x")); err == nil || got != (Place{"git", "alpha"}) {
		t.Errorf("%+v, %v; ждали git/alpha и ошибку", got, err)
	}
}

// Пути PC ноутбук по своему диску не проверяет: имя берётся из текста пути и из корня репозитория, найденного на PC.
func TestRemote(t *testing.T) {
	const home = "/home/u"
	for _, c := range []struct{ name, cwd, root, want string }{
		{"репозиторий", "/home/u/git/alpha/x", "/home/u/git/alpha", "alpha"},
		{"рабочее дерево", "/home/u/.cache/worktrees/alpha/fix/x", "/home/u/.cache/worktrees/alpha/fix", "alpha"},
		{"вложенный репозиторий", "/home/u/git/alpha/third/lib", "/home/u/git/alpha/third/lib", "alpha"},
		{"репозиторий вне git и work", "/home/u/slot-2/sc2go/bot/lines", "/home/u/slot-2/sc2go", "sc2go"},
		{"копия дерева для прогона", "/home/u/run/r1/alpha/x", "", "alpha"},
		{"данные инструкций", "/home/u/.claude/data/alpha/x", "", "alpha"},
		{"папка прогона", "/home/u/run/r1", "", ""},
		{"дерево бойца в прогоне", "/home/u/run/worker-a.0123456789abcdef/tree/x", "", ""},
		{"зависимость дерева бойца", "/home/u/run/worker-a.0123456789abcdef/use-1/x", "", ""},
		{"репозитория нет", "/home/u/git/alpha", "", "alpha"},
		{"чужая папка", "/usr/share", "", ""},
		{"ничего", "", "", ""},
	} {
		if got := Remote(home, c.cwd, c.root); got != c.want {
			t.Errorf("%s: Remote(%q, %q) = %q, ждали %q", c.name, c.cwd, c.root, got, c.want)
		}
	}
}
