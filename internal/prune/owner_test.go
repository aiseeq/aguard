package prune

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/policy"
)

func TestScratchpadNumberKnownPair(t *testing.T) {
	if got := ScratchpadNumber("00000000-0000-4000-8000-000000000001"); got != "646178507792" {
		t.Fatalf("ScratchpadNumber() = %s", got)
	}
}

// Проект сессии — папка её транскрипта; без транскрипта — первая папка, где осталась папка сессии.
func TestScratchpadOwnersProject(t *testing.T) {
	projects := t.TempDir()
	for _, dir := range []string{
		"-only/" + oldID,
		"-a/" + thirdID, "-m", "-z/" + thirdID,
		"-b/" + fourthID, "-c/" + fourthID,
	} {
		if err := os.MkdirAll(filepath.Join(projects, dir), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(projects, "-m", thirdID+".jsonl"), []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	owners, err := ScratchpadOwners(projects)
	if err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]string{oldID: "-only", thirdID: "-m", fourthID: "-b"} {
		if got := owners["claude-1000/s/"+ScratchpadNumber(id)]; len(got) != 1 || got[id] != want {
			t.Errorf("%s: %v, want папку %s", id, got, want)
		}
	}
}

func TestKeepReasonConditions(t *testing.T) {
	now := time.Now()
	age := 8 * 24 * time.Hour
	base := func() scanPass {
		return scanPass{now: now, cfg: Config{Age: policy.Duration(7 * 24 * time.Hour), Projects: t.TempDir()}, links: map[string]bool{}, liveKeys: map[string]bool{}}
	}
	item := Candidate{ID: "claude-1000/s/123456789012"}
	oldTree := outsideTree{Modified: now.Add(-age)}
	tests := []struct {
		name  string
		setup func(*scanPass, *outsideTree)
		want  string
	}{
		{"live session", func(p *scanPass, _ *outsideTree) { p.liveKeys[item.ID] = true }, "живая сессия"},
		{"fresh owner transcript", func(p *scanPass, _ *outsideTree) {
			p.cfg.Projects = t.TempDir()
			project := filepath.Join(p.cfg.Projects, "-fixture")
			_ = os.Mkdir(project, 0700)
			_ = os.WriteFile(filepath.Join(project, "owner.jsonl"), []byte("{}"), 0600)
			p.owners = map[string]map[string]string{item.ID: {"owner": "-fixture"}}
		}, "свежий транскрипт хозяина"},
		{"busy process", func(_ *scanPass, tree *outsideTree) { tree.Busy = true }, "открытый файл, cwd или подключение живого процесса"},
		{"open ticket", func(p *scanPass, _ *outsideTree) { p.links["outside:"+item.ID] = true }, "ссылка из открытого тикета"},
		{"young record", func(_ *scanPass, tree *outsideTree) { tree.Modified = now.Add(-time.Hour) }, "свежее порога"},
		{"old mtime despite recent ctime", func(_ *scanPass, tree *outsideTree) {
			tree.Changed = now.Add(-time.Hour)
			tree.Modified = now.Add(-age)
		}, ""},
		{"unreadable proc", func(p *scanPass, _ *outsideTree) { p.procErr = os.ErrPermission }, "сомнение: ошибка чтения /proc: permission denied"},
		{"unreadable projects", func(p *scanPass, _ *outsideTree) { p.cfg.Projects += "/none" }, "сомнение: read projects "},
		{"deletable", func(_ *scanPass, _ *outsideTree) {}, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p, tree := base(), oldTree
			tc.setup(&p, &tree)
			got := p.keepReason(&item, outsideSlot{session: true}, tree)
			if got != tc.want && (!strings.HasSuffix(tc.want, " ") || !strings.HasPrefix(got, tc.want)) {
				t.Fatalf("keepReason() = %q, want %q", got, tc.want)
			}
		})
	}
	p, tree := base(), oldTree
	p.links[oldID] = true
	if got := p.keepReason(&Candidate{ID: strings.ToUpper(oldID)}, outsideSlot{session: true}, tree); got != "ссылка из открытого тикета" {
		t.Errorf("session named by an open ticket: %q", got)
	}
	tree.Changed = now.Add(-time.Hour)
	if got := p.keepReason(&Candidate{ID: "rev"}, outsideSlot{}, tree); got != "свежее порога" {
		t.Errorf("an entry of no session ages by ctime too: %q", got)
	}
}

func TestLiveScratchpadKeysReadOwnerOfLiveFork(t *testing.T) {
	projects := t.TempDir()
	project := filepath.Join(projects, "-fixture")
	id := "00000000-0000-4000-8000-000000000002"
	subs := filepath.Join(project, id, "subagents")
	if err := os.MkdirAll(subs, 0700); err != nil {
		t.Fatal(err)
	}
	const parent = "00000000-0000-4000-8000-0000000000AB"
	body := `{"scratchpadDirectory":"/cache/claude-1000/s/123456789012/scratchpad"}` + "\n" +
		`{"scratchpadDirectory":"/cache/claude-1000/-home-u/` + parent + `/scratchpad"}`
	if err := os.WriteFile(filepath.Join(subs, "agent.jsonl"), []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	keys, err := new(ownerTranscripts).liveKeys(projects, map[string]bool{id: true}, func() error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	if !keys["claude-1000/s/123456789012"] {
		t.Fatal("live fork's recorded parent scratchpad was not protected")
	}
	if !keys[strings.ToLower(parent)] {
		t.Fatal("live fork's parent folder of the project layout was not protected")
	}
	if !keys["claude-1000/s/"+ScratchpadNumber(id)] {
		t.Fatal("live fork's derived scratchpad was not protected")
	}
}

// Перепроверка читает только прирост: запись, дописанная после первого чтения, на стыке чтений и после замены файла короче.
func TestLiveKeysReadsTranscriptGrowth(t *testing.T) {
	projects := t.TempDir()
	id := "00000000-0000-4000-8000-000000000002"
	path := filepath.Join(projects, "-fixture", id+".jsonl")
	if err := os.Mkdir(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	record := func(n string) string {
		return `{"scratchpadDirectory":"/cache/claude-1000/s/` + n + `/scratchpad"}` + "\n"
	}
	var seen ownerTranscripts
	check := func(body string, want ...string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		keys, err := seen.liveKeys(projects, map[string]bool{id: true, oldID: false}, func() error { return nil })
		if err != nil {
			t.Fatal(err)
		}
		if len(keys) != len(want)+2 {
			t.Fatalf("keys %v, want the session, its own folder and %v", keys, want)
		}
		for _, n := range want {
			if !keys["claude-1000/s/"+n] {
				t.Errorf("no %s in %v", n, keys)
			}
		}
	}
	first := record("111111111111") + strings.Repeat("x", 1<<20-90)
	check(first, "111111111111")
	split := first + record("222222222222")
	check(split[:len(split)-20], "111111111111")
	check(split, "111111111111", "222222222222")
	check(strings.Repeat("x", 1<<20-30)+record("333333333333")+strings.Repeat("y", 200), "111111111111", "222222222222", "333333333333")
	check(record("444444444444"), "444444444444")
	seen = nil
	check(strings.Repeat("x", 1<<20-30)+record("333333333333"), "333333333333")
	if os.Geteuid() == 0 {
		return
	}
	if err := os.Chmod(path, 0); err != nil {
		t.Fatal(err)
	}
	if keys, err := seen.liveKeys(projects, map[string]bool{id: true}, func() error { return nil }); err == nil {
		t.Errorf("an unreadable live transcript gave %v instead of an error", keys)
	}
}

// Папка с id сессии прямо в claude-tmp — тоже папка сессии: пока сессия жива, она остаётся.
func TestTopLevelFolderOfLiveSessionStays(t *testing.T) {
	c, now := world(t)
	c.OutsideMode = ModeAct
	live, dead := makeOutside(t, c, thirdID, now.Add(-10*24*time.Hour)), makeOutside(t, c, fourthID, now.Add(-10*24*time.Hour))
	h := outsideHooks(baseHooks(t, now), now)
	h.ProcRoot = emptyProcRoot(t)
	h.Live = func(context.Context) (map[string]bool, error) { return map[string]bool{thirdID: true}, nil }
	r := Run(context.Background(), c, h)
	if r.Err != nil || !exists(t, live) || exists(t, dead) {
		t.Fatalf("live kept %v, dead kept %v, report %+v", exists(t, live), exists(t, dead), r)
	}
}

func TestMeasureOutsideFutureMtimeUsesCtime(t *testing.T) {
	path := filepath.Join(t.TempDir(), "future")
	if err := os.WriteFile(path, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	future := time.Date(2100, 1, 1, 0, 0, 0, 0, time.Local)
	if err := os.Chtimes(path, future, future); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	modified := info.ModTime()
	ctime := statChangeTime(info)
	if got := normalizeOutsideMtime(modified, ctime, time.Now()); !got.Equal(ctime) {
		t.Fatalf("future mtime normalized to %v, want ctime %v", got, ctime)
	}
}
