package prune

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/policy"
)

func TestScratchpadNumberKnownPair(t *testing.T) {
	if got := ScratchpadNumber("00000000-0000-4000-8000-000000000001"); got != "646178507792" {
		t.Fatalf("ScratchpadNumber() = %s", got)
	}
}

func TestNextReasonConditions(t *testing.T) {
	now := time.Now()
	age := 8 * 24 * time.Hour
	base := func() scanPass {
		return scanPass{now: now, cfg: Config{Age: policy.Duration(7 * 24 * time.Hour), Projects: t.TempDir()}, links: map[string]bool{}, ownerKeys: map[string]bool{}}
	}
	item := Candidate{ID: "claude-1000/s/123456789012", Age: age}
	oldTree := outsideTree{Changed: now.Add(-age)}
	tests := []struct {
		name  string
		setup func(*scanPass, *outsideTree)
		want  string
	}{
		{"live session", func(p *scanPass, _ *outsideTree) { p.ownerKeys[item.ID] = true }, "живая сессия"},
		{"fresh owner transcript", func(p *scanPass, _ *outsideTree) {
			p.cfg.Projects = t.TempDir()
			project := filepath.Join(p.cfg.Projects, "-fixture")
			_ = os.Mkdir(project, 0700)
			_ = os.WriteFile(filepath.Join(project, "owner.jsonl"), []byte("{}"), 0600)
			p.owners = map[string]map[string]bool{item.ID: {"owner": true}}
		}, "свежий транскрипт хозяина"},
		{"busy process", func(_ *scanPass, tree *outsideTree) { tree.Busy = true }, "открытый файл или cwd живого процесса"},
		{"open ticket", func(p *scanPass, _ *outsideTree) { p.links["outside:"+item.ID] = true }, "ссылка из открытого тикета"},
		{"young record", func(_ *scanPass, tree *outsideTree) { tree.Changed = now.Add(-time.Hour) }, "свежее порога"},
		{"unrelated transcript mention", func(p *scanPass, _ *outsideTree) {
			p.transcripts = map[string]bool{item.ID: true}
		}, "удалил бы"},
		{"deletable", func(_ *scanPass, _ *outsideTree) {}, "удалил бы"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p, tree := base(), oldTree
			tc.setup(&p, &tree)
			if got := p.nextReason(item, tree); got != tc.want {
				t.Fatalf("nextReason() = %q, want %q", got, tc.want)
			}
		})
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
	body := `{"scratchpadDirectory":"/cache/claude-1000/s/123456789012/scratchpad"}`
	if err := os.WriteFile(filepath.Join(subs, "agent.jsonl"), []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	keys, err := liveScratchpadKeys(projects, map[string]bool{id: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !keys["claude-1000/s/123456789012"] {
		t.Fatal("live fork's recorded parent scratchpad was not protected")
	}
	if !keys["claude-1000/s/"+ScratchpadNumber(id)] {
		t.Fatal("live fork's derived scratchpad was not protected")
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
