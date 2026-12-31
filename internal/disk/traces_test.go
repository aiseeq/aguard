package disk

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/policy"
	"github.com/aiseeq/akit/v2/session"
)

func traceConfig(t *testing.T, home string) *Config {
	t.Helper()
	c := testConfig(t, home)
	c.Traces = []TraceClass{{Dir: "~/.cache/scene", Kind: "неудача", What: "сверки", Owner: "sc2go-master",
		Cleanup: "удаляет старше 2 суток", Lifetime: policy.Duration(48 * time.Hour)}}
	if err := c.Validate(home); err != nil {
		t.Fatal(err)
	}
	return c
}

func TestReferenceTraceClassIsNotWalkedOrReported(t *testing.T) {
	home := t.TempDir()
	cache := filepath.Join(home, ".cache")
	refDir, deepRefDir := filepath.Join(cache, "x"), filepath.Join(cache, "a", "b")
	rootAncestor := filepath.Join(cache, "a")
	normalDir := filepath.Join(cache, "normal")
	refChild, deepRefChild := filepath.Join(refDir, "large-cache"), filepath.Join(deepRefDir, "child")
	normalChild := filepath.Join(normalDir, "large-trace")
	for _, dir := range []string{refChild, deepRefChild, normalChild} {
		mkdir(t, dir)
	}
	c := Default()
	c.Roots = []string{"~/.cache"}
	c.Containers = nil
	c.Traces = []TraceClass{
		{Dir: "~/.cache/x", Kind: "кэш", What: "крупный кэш", Owner: "cache-owner", Cleanup: "очистка", Lifetime: policy.Duration(24 * time.Hour), Reference: true},
		{Dir: "~/.cache/a/b", Kind: "кэш", What: "вложенный кэш", Owner: "cache-owner", Cleanup: "очистка", Lifetime: policy.Duration(24 * time.Hour), Reference: true},
		{Dir: "~/.cache/normal", Kind: "прогон", What: "обычный след", Owner: "trace-owner", Cleanup: "удаление", Lifetime: policy.Duration(24 * time.Hour)},
	}
	if err := c.Validate(home); err != nil {
		t.Fatal(err)
	}
	if slices.Contains(c.Containers, refDir) || !slices.Contains(c.Containers, normalDir) {
		t.Fatalf("контейнеры после Validate: %v", c.Containers)
	}
	entries, err := c.Entries()
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(entries, refDir) || !slices.Contains(entries, rootAncestor) {
		t.Fatalf("справочная папка или её предок пропали из обычных записей корня: %v", entries)
	}
	if slices.Contains(entries, refChild) || slices.Contains(entries, deepRefChild) {
		t.Fatalf("дети справочных папок попали в записи: %v", entries)
	}
	if !slices.Contains(entries, normalChild) {
		t.Fatalf("обычная строка не раскрыта как прежде: %v", entries)
	}
	for _, child := range []string{refChild, deepRefChild} {
		if err := os.WriteFile(filepath.Join(child, "payload"), []byte("reference"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now()
	usage := map[string]Usage{
		refChild: {Bytes: 2 * gb}, deepRefChild: {Bytes: 2 * gb},
		normalChild: {Bytes: 2 * gb, Changed: now.Add(-48 * time.Hour)},
	}
	owner := func(string) (string, string) { return "owner", "test" }
	traces := c.FindTraces(now, entries, usage, &Facts{}, owner)
	if len(traces) != 1 || traces[0].Path != normalChild {
		t.Fatalf("следы: %+v", traces)
	}
	findings := c.Findings(now, traces)
	if len(findings) != 1 || findings[0].Class != normalDir {
		t.Fatalf("находки, включая просрочку: %+v", findings)
	}
	records := (&State{Told: map[string]time.Time{}}).AccountWithTickets(&c, now, traces, 0, home, func(string) bool { return true },
		func(string) string { return "admin" }, nil, nil)
	for _, record := range records {
		if record.Path == refDir || record.Path == refChild || record.Path == deepRefDir || record.Path == deepRefChild {
			t.Fatalf("справочная запись или тикет создан: %+v", record)
		}
	}
	var regularTicket bool
	for i := range records {
		regularTicket = regularTicket || c.TicketClass(&records[i]) == TicketTrace
	}
	if !regularTicket {
		t.Fatalf("обычная крупная строка утратила disk-trace: %+v", records)
	}
}

// Справочная строка с папкой, совпадающей с корнем обхода: дети корня — обычные записи, но следами этой строки не становятся.
func TestReferenceTraceOnWalkRootGivesNoTraces(t *testing.T) {
	home := t.TempDir()
	child := filepath.Join(home, ".cache", "big")
	mkdir(t, child)
	c := Default()
	c.Roots = []string{"~/.cache"}
	c.Containers = nil
	c.Traces = []TraceClass{{Dir: "~/.cache", Kind: "кэш", What: "весь кэш", Owner: "cache-owner", Lifetime: policy.Duration(time.Hour), Reference: true}}
	if err := c.Validate(home); err != nil {
		t.Fatal(err)
	}
	entries, err := c.Entries()
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(entries, child) {
		t.Fatalf("ребёнок корня пропал из записей: %v", entries)
	}
	now := time.Now()
	usage := map[string]Usage{child: {Bytes: 2 * gb, Changed: now.Add(-48 * time.Hour)}}
	traces := c.FindTraces(now, entries, usage, &Facts{}, func(string) (string, string) { return "owner", "test" })
	if len(traces) != 0 {
		t.Fatalf("справочная строка на корне дала следы: %+v", traces)
	}
	if f := c.Findings(now, traces); len(f) != 0 {
		t.Fatalf("находки по справочной строке: %+v", f)
	}
	if line := c.Traces[0].ReferenceLine(home); !strings.HasPrefix(line, "~/.cache → cache-owner (справочная") {
		t.Fatalf("строка справочного места: %q", line)
	}
}

func TestFindTraces(t *testing.T) {
	home := "/home/u"
	c := traceConfig(t, home)
	c.ScratchLife = 96 * time.Hour
	now := time.Date(2026, 10, 26, 12, 0, 0, 0, time.UTC)
	pads := home + "/.cache/claude-tmp/claude-1000/-home-u-git-x/"
	live, dead, small, copies := pads+"live", pads+"dead", pads+"small", pads+"copies"
	merged, diverged, busy, idle := home+"/.cache/worktrees/x/a", home+"/.cache/worktrees/x/b",
		home+"/.cache/worktrees/x/c", home+"/.cache/worktrees/x/d"
	fresh, old, other := home+"/.cache/scene/s-1", home+"/.cache/scene/s-2", home+"/.cache/elsewhere"
	usage := map[string]Usage{
		live: {Bytes: 5 * gb, Changed: now}, dead: {Bytes: 3 * gb, Changed: now.Add(-9 * 24 * time.Hour)},
		small: {Bytes: gb / 2}, copies: {Bytes: 4 * gb, Copies: 2 * gb, Changed: now.Add(-9 * 24 * time.Hour)},
		merged: {Bytes: gb, Changed: now}, diverged: {Bytes: gb, Changed: now}, busy: {Bytes: gb, Changed: now},
		idle:  {Bytes: gb, Changed: now.Add(-72 * time.Hour)},
		fresh: {Bytes: 85 << 20, Changed: now.Add(-time.Hour)}, old: {Bytes: 85 << 20, Changed: now.Add(-80 * time.Hour)},
		other: {Bytes: 10 * gb},
	}
	f := &Facts{
		Live:    map[string]bool{"live": true, "copies": true},
		Names:   map[string]string{"dead": "x-master"},
		Created: map[string]Creator{fresh: {Session: "боец w/x", Command: "mv /tmp/s-1 /home/u/.cache/scene/", Born: now.Add(-2 * time.Hour)}},
		Verdicts: map[string]Verdict{merged: {"w/a", "would remove", "merged"}, diverged: {"w/b", "check", "conflicts"},
			busy: {"w/c", "in work", "fresh"}, idle: {"", NoVerdict, "no remote"}},
	}
	owner := func(string) (string, string) { return "x-master", "names" }
	list := []string{live, dead, small, copies, merged, diverged, busy, idle, fresh, old, other}
	got := map[string]Trace{}
	for _, tr := range c.FindTraces(now, list, usage, f, owner) {
		got[tr.Path] = tr
	}
	want := map[string]string{dead: TraceLeft, copies: TraceCopy, merged: TraceMerged, diverged: TraceDiverged,
		idle: TraceIdle, fresh: "неудача", old: "неудача"}
	if len(got) != len(want) {
		t.Errorf("следов %d, want %d: %v", len(got), len(want), got)
	}
	for path, kind := range want {
		if got[path].Kind != kind {
			t.Errorf("%s: род %q, want %q", path, got[path].Kind, kind)
		}
	}
	if tr := got[dead]; tr.Producer != "x-master" || !tr.Outlived || tr.Owner != "x-master" {
		t.Errorf("scratchpad умершей сессии: %+v", tr)
	} else if tr.Lifetime != 96*time.Hour {
		t.Errorf("срок scratchpad = %s, want ScratchLife", tr.Lifetime)
	}
	if tr := got[fresh]; tr.Producer != "боец w/x" || tr.Command == "" || tr.Owner != "sc2go-master" || tr.Why != "config" || tr.Outlived {
		t.Errorf("свежая неудача: %+v", tr)
	}
	if got[copies].Outlived {
		t.Error("копии живой сессии названы пережившими срок")
	}
	if !got[old].Outlived {
		t.Error("неудача старше срока не просрочена")
	}
	if tr := got[merged]; tr.Producer != "w/a" || !strings.HasPrefix(tr.Note, "would remove") {
		t.Errorf("worktree влитой ветки: %+v", tr)
	}
}

func TestWorktreeBranchSurvivesTrackedProducerInTicketText(t *testing.T) {
	c := traceConfig(t, "/home/u")
	path := "/home/u/.cache/worktrees/repo/topic"
	now := time.Now()
	traces := c.FindTraces(now, []string{path}, map[string]Usage{path: {Bytes: 1 << 20}},
		&Facts{Created: map[string]Creator{path: {Session: "creator-master"}},
			Verdicts: map[string]Verdict{path: {Branch: "topic/important", Word: "check", Reason: "conflict"}}},
		func(string) (string, string) { return "owner", "names" })
	if len(traces) != 1 {
		t.Fatalf("следы: %+v", traces)
	}
	trace := traces[0]
	if trace.Producer != "creator-master" {
		t.Fatalf("снимок создателя должен остаться Producer: %+v", trace)
	}
	r := Record{Kind: KindTrace, Path: path, Trace: &trace}
	if text := r.What("/home/u"); !strings.Contains(text, "topic/important") {
		t.Fatalf("ветка из вердикта потерялась в тексте тикета: %s", text)
	}
}

func TestFindings(t *testing.T) {
	c := traceConfig(t, "/home/u")
	now := time.Date(2026, 10, 26, 12, 0, 0, 0, time.UTC)
	dir := "/home/u/.cache/scene"
	var traces []Trace
	for i := range 20 { // 20 сверок по 85 МБ за 10 часов: 1.7 ГБ
		traces = append(traces, Trace{Path: dir + "/s", Class: dir, Kind: "неудача", Owner: "sc2go-master", Why: "config",
			Cleanup: "удаляет", Bytes: 85 << 20, Born: now.Add(-time.Duration(i) * 30 * time.Minute), Producer: []string{"w/a", "w/b"}[i%3/2]})
	}
	traces = append(traces, Trace{Path: "/p", Class: ClassScratchpad, Kind: TraceLeft, Owner: "x", Bytes: gb / 4})
	got := c.Findings(now, traces)
	if len(got) != 1 {
		t.Fatalf("находки: %+v", got)
	}
	g := got[0]
	if g.Count != 20 || g.New != 20 || g.Producers[0] != (Count{"w/a", 14}) || g.Producers[1] != (Count{"w/b", 6}) {
		t.Errorf("находка: %+v", g)
	}
	text := g.Text("/home/u")
	for _, s := range []string{"~/.cache/scene (неудача): 20", "за сутки новых 20", "w/a 14", "уборка: удаляет"} {
		if !strings.Contains(text, s) {
			t.Errorf("в %q нет %q", text, s)
		}
	}
	// одна мелкая, но просроченная — находка
	traces[20].Outlived, traces[20].Cleanup = true, scratchCleanup
	if got := c.Findings(now, traces); len(got) != 2 || !strings.Contains(got[1].Text("/home/u"), "не сработала") {
		t.Errorf("просроченная: %+v", got)
	}
}

func TestFindingAndTraceEncodedBytes(t *testing.T) {
	for _, tc := range []struct {
		encoded int64
		marked  bool
	}{{0, false}, {1, true}} {
		g := Finding{Class: "/cache", Kind: "неудача", Count: 1, Bytes: 2 << 30, EncodedBytes: tc.encoded,
			Producers: []Count{{Name: "worker", N: 1}}}
		if got := g.Text("/home/u"); strings.Contains(got, "без учёта сжатия") != tc.marked {
			t.Errorf("Finding.Text(encoded=%d) = %q", tc.encoded, got)
		}
		tr := &Trace{Path: "/cache/x", Kind: "неудача", Bytes: 2 << 30, EncodedBytes: tc.encoded}
		r := Record{Kind: KindTrace, Path: tr.Path, Bytes: tr.Bytes, EncodedBytes: tr.EncodedBytes, Trace: tr}
		if got := r.What("/home/u"); strings.Contains(got, "без учёта сжатия") != tc.marked {
			t.Errorf("trace What(encoded=%d) = %q", tc.encoded, got)
		}
	}
}

func TestAccount(t *testing.T) {
	c := traceConfig(t, "/home/u")
	now := time.Date(2026, 10, 26, 12, 0, 0, 0, time.UTC)
	s := &State{Sizes: map[string][]Point{}, Told: map[string]time.Time{}}
	a := Trace{Path: "/a", Class: "/c", Kind: "неудача", Owner: "o", Bytes: 2 * gb}
	b := Trace{Path: "/b", Class: "/c", Kind: "неудача", Owner: "o", Bytes: gb}
	onDisk := map[string]bool{"/a": true, "/b": true}
	exists := func(p string) bool { return onDisk[p] }
	admin := func(string) string { return "git-admin" }
	kinds := func(recs []Record) string {
		var out []string
		for _, r := range recs {
			out = append(out, r.Kind+" "+r.Path)
		}
		return strings.Join(out, ", ")
	}
	if got := kinds(s.Account(c, now, []Trace{a, b}, 0, "/home/u", exists, admin)); got != "trace /a, trace /b, finding /c" {
		t.Errorf("первый проход: %s", got)
	}
	// через час: следы известны, находка — раз в сутки
	if got := s.Account(c, now.Add(time.Hour), []Trace{a, b}, 0, "/home/u", exists, admin); len(got) != 0 {
		t.Errorf("повтор: %s", kinds(got))
	}
	// /b убран, /a больше не след, но лежит: исчезновение — только /b
	delete(onDisk, "/b")
	got := s.Account(c, now.Add(2*time.Hour), nil, 0, "/home/u", exists, admin)
	if kinds(got) != "trace_gone /b" || got[0].Admin != "git-admin" || got[0].Trace.Bytes != gb {
		t.Errorf("уборка: %s", kinds(got))
	}
}

func TestWorktreeTicketTraceRules(t *testing.T) {
	c := traceConfig(t, "/home/u")
	c.TraceMin = policy.Size(1 << 30)
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	paths := map[string]string{
		"check":        "/w/check",
		"check-clean":  "/w/check-clean",
		"check-ignore": "/w/check-ignore",
		"check-holds":  "/w/check-holds",
		"check-prune":  "/w/check-prune",
		"remove":       "/w/remove",
		"remove-dirty": "/w/remove-dirty",
		"fresh":        "/w/fresh",
		"old":          "/w/old",
		"old-one":      "/w/old-one",
		"locked":       "/w/locked",
		"process":      "/w/process",
		"recent":       "/w/recent",
		"unmerged":     "/w/unmerged",
	}
	usage := make(map[string]Usage, len(paths))
	for _, path := range paths {
		usage[path] = Usage{Bytes: 1 << 20, Changed: now}
	}
	for _, name := range []string{"old", "old-one", "locked", "process", "recent", "unmerged"} {
		usage[paths[name]] = Usage{Bytes: 1 << 20, Changed: now.Add(-49 * time.Hour)}
	}
	verdicts := map[string]Verdict{
		paths["check"]:        {Branch: "topic/check", Word: "check", Reason: "its commits are all in origin/main by subject, but it conflicts with main"},
		paths["check-clean"]:  {Branch: "topic/check-clean", Word: "check", Reason: "clean, in main, but ignored data would go with it: 1 file, 1 MiB"},
		paths["check-ignore"]: {Branch: "topic/check-ignore", Word: "check", Reason: "holds ignored data"},
		paths["check-holds"]:  {Branch: "topic/check-holds", Word: "check", Reason: "holds the worktree /w/nested"},
		paths["check-prune"]:  {Branch: "topic/check-prune", Word: "check", Reason: "its directory is gone, but git worktree prune would also drop /w/other"},
		paths["remove"]:       {Branch: "topic/remove", Word: "would remove", Reason: "merged"},
		paths["remove-dirty"]: {Branch: "topic/remove-dirty", Word: "would remove", Reason: "1 uncommitted change"},
		paths["fresh"]:        {Branch: "topic/fresh", Word: "in work", Reason: "used 5m ago; uncommitted changes"},
		paths["old"]:          {Branch: "topic/old", Word: "in work", Reason: "2 uncommitted changes, HEAD at no commit"},
		paths["old-one"]:      {Branch: "topic/old-one", Word: "in work", Reason: "1 uncommitted change, HEAD at no commit"},
		paths["locked"]:       {Branch: "topic/locked", Word: "in work", Reason: "locked: worker 17"},
		paths["process"]:      {Branch: "topic/process", Word: "in work", Reason: "a process works in it (go, pid 17)"},
		paths["recent"]:       {Branch: "topic/recent", Word: "in work", Reason: "used less than 1h ago"},
		paths["unmerged"]:     {Branch: "topic/unmerged", Word: "unmerged", Reason: "uncommitted changes"},
	}
	traces := c.FindTraces(now, []string{paths["check"], paths["check-clean"], paths["check-ignore"], paths["check-holds"], paths["check-prune"], paths["remove"], paths["remove-dirty"], paths["fresh"], paths["old"], paths["old-one"], paths["locked"], paths["process"], paths["recent"], paths["unmerged"]},
		usage, &Facts{Verdicts: verdicts}, func(string) (string, string) { return "owner", "names" })
	got := make(map[string]Trace, len(traces))
	for _, trace := range traces {
		got[trace.Path] = trace
	}
	if _, ok := got[paths["fresh"]]; ok {
		t.Fatal("свежий in work попал в следы раньше stale")
	}
	for _, name := range []string{"check", "check-clean", "check-ignore", "check-holds", "check-prune", "remove", "remove-dirty", "old", "old-one", "locked", "process", "recent", "unmerged"} {
		if _, ok := got[paths[name]]; !ok {
			t.Errorf("след %s пропал", name)
		}
	}
	for name, want := range map[string]bool{"check": true, "check-clean": true, "check-ignore": true, "check-holds": true, "check-prune": true, "remove": false, "remove-dirty": false, "old": true, "old-one": true, "locked": false, "process": false, "recent": false, "unmerged": false} {
		trace := got[paths[name]]
		r := Record{Kind: KindTrace, Bytes: trace.Bytes, Trace: &trace}
		if class := c.TicketClass(&r); (class == TicketTrace) != want {
			t.Errorf("TicketClass(%s) = %q, want ticket=%v", name, class, want)
		}
	}
	check := got[paths["check"]]
	if check.Word != "check" || check.Producer != "topic/check" || !strings.Contains(check.Note, "conflicts with main") {
		t.Errorf("след check потерял вердикт/ветку/причину: %+v", check)
	}
	w, err := json.Marshal(check)
	if err != nil || !strings.Contains(string(w), `"word":"check"`) {
		t.Errorf("Word не сериализован: %s, %v", w, err)
	}
}

func TestTraceModeOnlySelectsWorktreeTraces(t *testing.T) {
	c := Default()
	c.TraceMode = ModeAlert
	c.Mode = ModeLog
	c.TraceMin = 1 << 30
	r := Record{Kind: KindTrace, Bytes: 1 << 20}
	if got := c.TicketClass(&r); got != "" {
		t.Fatalf("trace_mode изменил обычный малый след: %q", got)
	}
	for _, tc := range []struct {
		name string
		word string
		note string
		want bool
	}{
		{"check", "check", "conflicts with main", true},
		{"dirty in work", "in work", "1 uncommitted change", true},
		{"clean in work", "in work", "used less than an hour ago", false},
		{"locked in work", "in work", "locked: worker 123", false},
		{"would remove", "would remove", "uncommitted change", false},
		{"unmerged", "unmerged", "uncommitted change", false},
	} {
		trace := Trace{Class: ClassWorktree, Word: tc.word, Note: tc.word + ": " + tc.note}
		r.Trace = &trace
		class := c.TicketClass(&r)
		if (class == TicketTrace) != tc.want {
			t.Errorf("%s: class=%q", tc.name, class)
		}
	}
	for _, kind := range []string{ClassScratchpad, "transcript-copy", "worker-run"} {
		trace := Trace{Class: kind, Word: "check", Note: "uncommitted change"}
		r.Trace = &trace
		if got := c.TicketClass(&r); got != "" {
			t.Errorf("trace_mode changed %s: %q", kind, got)
		}
	}
}

func TestAccountWorktreeTicketTransition(t *testing.T) {
	c := traceConfig(t, "/home/u")
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	for _, previousWord := range []string{"", "would remove"} {
		path := "/w/" + strings.ReplaceAll(previousWord, " ", "-")
		old := Trace{Path: path, Class: ClassWorktree, Word: previousWord, Note: previousWord + ": merged", Owner: "owner", Bytes: 1 << 20}
		if previousWord == "" {
			old.Note = ""
		}
		s := &State{Traces: map[string]Trace{path: old}}
		current := Trace{Path: path, Class: ClassWorktree, Word: "check", Note: "check: has uncommitted changes",
			Producer: "topic/x", Owner: "owner", Bytes: 1 << 20}
		exists := func(string) bool { return true }
		admin := func(string) string { return "admin" }
		got := s.Account(c, now, []Trace{current}, 0, "/home/u", exists, admin)
		if len(got) != 1 || got[0].Kind != KindTrace || got[0].Trace.Word != "check" {
			t.Fatalf("переход %q → check не записан один раз: %+v", previousWord, got)
		}
		sent := map[string]bool{path: true} // имитация отметки в tickets.json
		b, err := json.Marshal(s)
		if err != nil {
			t.Fatal(err)
		}
		var restarted State
		if err := json.Unmarshal(b, &restarted); err != nil {
			t.Fatal(err)
		}
		if got := restarted.AccountWithTickets(c, now.Add(time.Hour), []Trace{current}, 0, "/home/u", exists, admin,
			func(p string, _ time.Time) bool { return sent[p] }, nil); len(got) != 0 {
			t.Errorf("повтор после перезапуска для %q: %+v", previousWord, got)
		}
	}
}

func TestAccountWorktreeTicketOscillationAndReturn(t *testing.T) {
	c := traceConfig(t, "/home/u")
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	path := "/w/oscillating"
	trace := Trace{Path: path, Class: ClassWorktree, Word: "check", Note: "check: conflict", Owner: "owner", Bytes: 1 << 20}
	s := &State{}
	exists := func(string) bool { return true }
	admin := func(string) string { return "admin" }
	if got := s.Account(c, now, []Trace{trace}, 0, "/home/u", exists, admin); len(got) != 1 {
		t.Fatalf("первая находка: %+v", got)
	}
	sent := map[string]bool{path: true} // отметку ставит маршрут после успешного tk
	trace.Word, trace.Note = "would remove", "would remove: merged"
	if got := s.Account(c, now.Add(time.Minute), []Trace{trace}, 0, "/home/u", exists, admin); len(got) != 0 {
		t.Fatalf("нетикетная причина: %+v", got)
	}
	trace.Word, trace.Note = "check", "check: holds the worktree /w/nested"
	if got := s.AccountWithTickets(c, now.Add(2*time.Minute), []Trace{trace}, 0, "/home/u", exists, admin,
		func(p string, _ time.Time) bool { return sent[p] }, nil); len(got) != 0 {
		t.Fatalf("колебание причин повторно записало тикет: %+v", got)
	}
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	var restarted State
	if err := json.Unmarshal(b, &restarted); err != nil {
		t.Fatal(err)
	}
	if got := restarted.AccountWithTickets(c, now.Add(3*time.Minute), []Trace{trace}, 0, "/home/u", exists, admin,
		func(p string, _ time.Time) bool { return sent[p] }, nil); len(got) != 0 {
		t.Fatalf("колебание после рестарта повторило тикет: %+v", got)
	}
	if got := restarted.Account(c, now.Add(4*time.Minute), nil, 0, "/home/u", exists, admin); len(got) != 0 {
		t.Fatalf("исчезновение пути, который ещё существует: %+v", got)
	}
	if got := restarted.AccountWithTickets(c, now.Add(5*time.Minute), []Trace{trace}, 0, "/home/u", exists, admin,
		func(p string, _ time.Time) bool { return sent[p] }, nil); len(got) != 1 {
		t.Fatalf("возврат следа не стал новой находкой: %+v", got)
	}
}

func TestParseVerdicts(t *testing.T) {
	out := []byte("graft: check     /w/a (w/a): its commits are all in origin/main by subject, but (it) conflicts\n" +
		"graft: would remove /w/b (w/b): merged\nшум\ngraft: in work   /w/c (w/c): used 5m ago\n")
	got := map[string]Verdict{}
	ParseVerdicts(out, got)
	if len(got) != 3 || got["/w/a"].Word != "check" || got["/w/b"] != (Verdict{"w/b", "would remove", "merged"}) ||
		!strings.HasSuffix(got["/w/a"].Reason, "(it) conflicts") {
		t.Errorf("ParseVerdicts = %+v", got)
	}
}

func TestAdminOf(t *testing.T) {
	o := &Owners{
		Admins:   map[string]string{"/home/u/git": "git-admin", "/home/u/work": "work-admin"},
		Lead:     "lead",
		Live:     []Session{{Name: "aguard-master", Cwd: "/home/u/git/aguard"}},
		Projects: map[string]string{session.ProjectFolder("/home/u/work/ledger"): "ledger-master"},
	}
	for owner, want := range map[string]string{"aguard-master": "git-admin", "ledger-master": "work-admin",
		"git-admin": "lead", "lead": "", "chto-to": "lead"} {
		if got := o.AdminOf(owner); got != want {
			t.Errorf("AdminOf(%s) = %q, want %q", owner, got, want)
		}
	}
}

// Папку s/<N> транскрипты связывают с сессией: у живой она не «старше срока», а имя производителя — имя сессии.
func TestScratchpadOfLiveSessionIsNotOutlived(t *testing.T) {
	home := t.TempDir()
	c := traceConfig(t, home)
	c.ScratchLife = 14 * 24 * time.Hour
	now := time.Now()
	live, dead := filepath.Join(home, "claude-tmp/claude-1000/s/111111111111"), filepath.Join(home, "claude-tmp/claude-1000/s/222222222222")
	old := Usage{Bytes: 2 * gb, Changed: now.Add(-16 * 24 * time.Hour)}
	f := &Facts{Live: map[string]bool{"id-live": true}, Names: map[string]string{"id-live": "alpha", "id-dead": "beta"}}
	f.AddScratchpads(session.Scratchpads{"111111111111": {{ID: "id-dead"}, {ID: "id-live"}}, "222222222222": {{ID: "id-dead"}}})
	owner := func(string) (string, string) { return "owner", "test" }
	traces := c.FindTraces(now, []string{live, dead}, map[string]Usage{live: old, dead: old}, f, owner)
	if len(traces) != 1 || traces[0].Path != dead || !traces[0].Outlived || traces[0].Producer != "beta" {
		t.Fatalf("следы %+v, want только папка умершей сессии", traces)
	}
	if f.Names["111111111111"] != "alpha" {
		t.Fatalf("имя папки живой сессии %q, want alpha", f.Names["111111111111"])
	}
}

// Просрочка scratchpad — старше ScratchLife и суточного запаса. Папка s/<N> без хозяина может быть у живой
// сессии: до срока она не след, а если папки сессий не прочитаны — никогда.
func TestScratchpadOutlivesConfiguredLife(t *testing.T) {
	const day = 24 * time.Hour
	owned := session.Scratchpads{"333333333333": {{ID: "id-dead"}}}
	for _, c := range []struct {
		name            string
		dir             string
		age             time.Duration
		owners          session.Scratchpads // nil — папки сессий не прочитаны
		trace, outlived bool
	}{
		{"старше 7 суток, срок не вышел", "s/333333333333", 10 * day, owned, true, false},
		{"внутри запаса", "s/333333333333", 14*day + 12*time.Hour, owned, true, false},
		{"срок и запас вышли", "s/333333333333", 15*day + time.Hour, owned, true, true},
		{"хозяин не назван, срок не вышел", "s/444444444444", 10 * day, owned, false, false},
		{"хозяин не назван, срок вышел", "s/444444444444", 16 * day, owned, true, true},
		{"папки сессий не прочитаны", "s/444444444444", 16 * day, nil, false, false},
		{"имя папки — id сессии, папки сессий не прочитаны", "-home-x/55555555-5555-4555-8555-555555555555", 16 * day, nil, true, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			home := t.TempDir()
			cfg := traceConfig(t, home)
			cfg.ScratchLife = 14 * day
			now := time.Now()
			path := filepath.Join(home, "claude-tmp/claude-1000", c.dir)
			f := &Facts{Live: map[string]bool{}, Names: map[string]string{}}
			if c.owners != nil {
				f.AddScratchpads(c.owners)
			}
			traces := cfg.FindTraces(now, []string{path}, map[string]Usage{path: {Bytes: 2 * gb, Changed: now.Add(-c.age)}}, f,
				func(string) (string, string) { return "owner", "test" })
			if (len(traces) == 1) != c.trace {
				t.Fatalf("следы %+v, want след: %v", traces, c.trace)
			}
			if c.trace && traces[0].Outlived != c.outlived {
				t.Fatalf("пережил срок: %v, want %v", traces[0].Outlived, c.outlived)
			}
			if c.outlived {
				if text := cfg.Findings(now, traces)[0].Text(home); !strings.Contains(text, "старше срока (14") {
					t.Errorf("в находке нет срока: %s", text)
				}
			}
		})
	}
}

// Строка следа уходит в тикет и заметку: команда создателя — без значений секретов.
func TestTraceLineHidesSecrets(t *testing.T) {
	const value = "vydumano1"
	for _, c := range []struct{ command, want string }{
		{"sshpass -p " + value + " ssh host", "(sshpass -p [скрыто:password] ssh host)"},
		{"curl -u bot:" + value + " https://x", "(curl -u bot:[скрыто:password] https://x)"},
		{"tool bearer " + value + " x", "(tool bearer [скрыто:token] x)"},
		{"mv /tmp/s-1 /home/u/.cache/scene/", "(mv /tmp/s-1 /home/u/.cache/scene/)"},
	} {
		r := Record{Kind: KindTrace, Path: "/home/u/x", Trace: &Trace{Kind: "след", Command: c.command}}
		if got := r.Line("/home/u"); !strings.Contains(got, c.want) || strings.Contains(got, value) {
			t.Errorf("строка следа %q, ждали %q", got, c.want)
		}
	}
}

func TestIsCopy(t *testing.T) {
	for name, want := range map[string]bool{
		"aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa.jsonl": true,
		"AAAAAAAA-AAAA-AAAA-AAAA-AAAAAAAAAAAA.jsonl": true,
		"agent-a1b2.jsonl":                           true,
		"agent-.jsonl":                               false,
		"agent-xyz.jsonl":                            false,
		"aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa.json":  false,
		"aaaaaaaa.jsonl":                             false,
	} {
		if got := isCopy([]byte(name)); got != want {
			t.Errorf("%s: %v, ждали %v", name, got, want)
		}
	}
}
