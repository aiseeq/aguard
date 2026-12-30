package said

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/akit/v2/oneshot"
	"github.com/aiseeq/akit/v2/price"
	"github.com/aiseeq/akit/v2/transcript"

	"github.com/aiseeq/aguard/internal/projectdir"
	"github.com/aiseeq/aguard/internal/restart"
)

const (
	lineName  = `{"type":"agent-name","agentName":"x-master","sessionId":"s1"}`
	lineHuman = `{"type":"user","origin":{"kind":"human"},"timestamp":"2026-10-26T13:01:33Z","cwd":"/h/git/x","message":{"content":"<system-reminder>обвязка</system-reminder>  Делаем без моков.  "}}`
	lineParts = `{"type":"user","origin":{"kind":"human"},"timestamp":"2026-10-26T13:02:00Z","cwd":"/h/git/x","message":{"content":[{"type":"text","text":"раз"},{"type":"image"},{"type":"text","text":"два"}]}}`
	// результат инструмента и письмо сессии — не реплики человека
	lineTool   = `{"type":"user","timestamp":"2026-10-26T13:03:00Z","message":{"content":[{"type":"tool_result","content":"\"origin\""}]}}`
	lineAgent  = `{"type":"assistant","timestamp":"2026-10-26T13:00:00Z","cwd":"/h/git/x","message":{"content":[{"type":"thinking","thinking":"т"},{"type":"text","text":"Мокать базу?"}]}}`
	lineSide   = `{"type":"user","isSidechain":true,"origin":{"kind":"human"},"timestamp":"2026-10-26T13:04:00Z","message":{"content":"суб-агент"}}`
	lineNoText = `{"type":"assistant","timestamp":"2026-10-26T13:05:00Z","message":{"content":[{"type":"tool_use","name":"Bash"},{"type":"text","text":"x"}]}}`
)

func TestParse(t *testing.T) {
	cases := map[string]struct {
		kind, text, name string
	}{
		lineName:   {name: "x-master"},
		lineHuman:  {kind: evUser, text: "Делаем без моков."},
		lineParts:  {kind: evUser, text: "раз\nдва"},
		lineTool:   {},
		lineAgent:  {kind: evAgent, text: "Мокать базу?"},
		lineSide:   {},
		lineNoText: {kind: evAgent, text: "x"},
	}
	for line, want := range cases {
		ev, ok, name, err := Parse(transcript.NewParser(), []byte(line))
		if err != nil || ok != (want.kind != "") || ev.Kind != want.kind || ev.Text != want.text || name != want.name {
			t.Errorf("%.60s: %+v ok=%v name=%q err=%v", line, ev, ok, name, err)
		}
	}
}

func TestTailAndCollect(t *testing.T) {
	projects := t.TempDir()
	dir := filepath.Join(projects, "-h-git-x")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "0123456789ab.jsonl")
	if err := os.WriteFile(path, []byte(lineName+"\n"), 0o600); err != nil { // имя прочитается в проходе
		t.Fatal(err)
	}
	c := Default()
	c.Context = 5
	st, err := LoadState(filepath.Join(t.TempDir(), "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	tl := NewTail(projects)
	st.Tail.Started = true // файл появился после первого прохода: читается с начала
	fh, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fh.WriteString(lineAgent + "\n" + lineTool + "\n" + lineHuman + "\n"); err != nil {
		t.Fatal(err)
	}
	if err := fh.Close(); err != nil {
		t.Fatal(err)
	}
	evs, err := tl.Pass(st.Tail)
	if err != nil {
		t.Fatal(err)
	}
	c.Collect(st, evs)
	if len(st.Pending) != 1 {
		t.Fatalf("очередь %+v", st.Pending)
	}
	p := st.Pending[0]
	if p.Event.Name != "x-master" || p.Event.Session != "0123456789ab" || p.Event.Line != 4 || p.InReply != "базу?" {
		t.Errorf("реплика %+v", p)
	}
	c.Names = []string{"lead"}
	st.Pending = nil
	c.Collect(st, evs)
	if len(st.Pending) != 0 {
		t.Errorf("x-master не в names, а в очереди: %+v", st.Pending)
	}
}

func TestCollectSkipsOnlyCLLines(t *testing.T) {
	const role = "Ты лид (старт cl на Claude Code 2.1.355): старт роли по скиллу coordinator."
	for text, want := range map[string]bool{
		role: false,
		"Ты мастер проекта (cl поднял сессию заново в 22:05 на Claude Code 2.1.355): продолжай по своей роли. Файл возобновления: /r/x.md.": false,
		"Ты мастер проекта (cl начал новую беседу в 22:05 вместо простаивавшей; Claude Code 2.1.355): продолжай по своей роли.\n":           false,
		restart.PauseResume: false,
		"Перезапуск сделан, продолжай работу с места паузы.":                             false,
		"Перезапуск на новую версию Claude Code сделан, продолжай работу с места паузы.": false,
		role + "\nПочему опять?":           true,
		role + " Почему опять?":            true,
		"почему вы пишете «" + role + "»?": true,
		"убери из лога «" + role + "»":     true,
		"Ты лид, продолжай работу":         true,
		"да":               true,
		"продолжай работу": true,
	} {
		c := Default()
		st := &State{}
		c.Collect(st, []Event{{Kind: evUser, Name: "x-master", Session: "s", Text: text}})
		if got := len(st.Pending) == 1; got != want {
			t.Errorf("в очереди %t, нужно %t: %q", got, want, text)
		}
	}
}

func TestCollectAddsEarlierQuotedQuestionToModelContext(t *testing.T) {
	c := Default()
	c.Context = 160
	st := &State{Last: map[string]string{}}
	c.Collect(st, []Event{
		{Kind: evAgent, Name: "x-master", Session: "s1", Text: "Вводный абзац.\n\n❓ Разрешения кабинета: вносим три правки?\nСрок — до приёмки; исключение — только по подтверждению.\n\nДругой абзац."},
		{Kind: evAgent, Name: "x-master", Session: "s1", Text: "Последнее сообщение агента без вопроса."},
		{Kind: evUser, Name: "x-master", Session: "s1", Text: "\"❓ Разрешения кабинета: вносим три правки?\" — да"},
	})
	if len(st.Pending) != 1 || len(st.Pending[0].QuestionContext) != 1 {
		t.Fatalf("цитируемый вопрос не добавлен: %+v", st.Pending)
	}
	input := Input(&st.Pending[0], "~", nil, nil)
	for _, want := range []string{"❓ Разрешения кабинета: вносим три правки?", "Срок — до приёмки", "исключение — только по подтверждению"} {
		if !strings.Contains(input, want) {
			t.Errorf("контекст модели без %q: %s", want, input)
		}
	}
}

// Заголовок ❓ отделён от самих правок пустой строкой (живой случай): блок идёт до следующего ❓ или конца сообщения.
func TestCollectQuotedQuestionKeepsBodyAfterBlankLine(t *testing.T) {
	c := Default()
	c.Context = 400
	st := &State{Last: map[string]string{}}
	c.Collect(st, []Event{
		{Kind: evAgent, Name: "x-master", Session: "s1", Text: "❓ Разрешения кабинета: вносим три правки?\n\n1. Задачи — без подтверждения.\n2. Новый секрет — только если значение уже наше.\nСрок — до приёмки.\n\n❓ Второй вопрос?\nЕго условие."},
		{Kind: evAgent, Name: "x-master", Session: "s1", Text: "Поправка к строке поиска."},
		{Kind: evUser, Name: "x-master", Session: "s1", Text: "\"❓ Разрешения кабинета: вносим три правки?\" - да"},
	})
	if len(st.Pending) != 1 || len(st.Pending[0].QuestionContext) != 1 {
		t.Fatalf("цитируемый вопрос не добавлен: %+v", st.Pending)
	}
	block := st.Pending[0].QuestionContext[0]
	for _, want := range []string{"Задачи — без подтверждения", "только если значение уже наше", "Срок — до приёмки"} {
		if !strings.Contains(block, want) {
			t.Errorf("блок вопроса без %q: %q", want, block)
		}
	}
	if strings.Contains(block, "Второй вопрос") {
		t.Errorf("блок захватил следующий вопрос: %q", block)
	}
}

func TestCollectQuestionStateBoundedAcrossSessionsAndMessages(t *testing.T) {
	c := Default()
	c.Context = 32
	st := &State{Last: map[string]string{}, Questions: map[string][]string{}}
	for s := range 1000 {
		c.Collect(st, []Event{{Kind: evAgent, Name: "x-master", Session: fmt.Sprintf("s-%04d", s),
			Text: fmt.Sprintf("❓ Вопрос %d?\nУсловие для вопроса %d.", s, s)}})
	}
	for q := range 1000 {
		c.Collect(st, []Event{{Kind: evAgent, Name: "x-master", Session: "s-0999",
			Text: fmt.Sprintf("❓ Повторный вопрос %d?\nУсловие для вопроса %d.", q, q)}})
	}
	if len(st.Last) != maxContextSessions || len(st.Questions) != maxContextSessions || len(st.Sessions) != maxContextSessions {
		t.Fatalf("сессии не ограничены: last=%d questions=%d order=%d", len(st.Last), len(st.Questions), len(st.Sessions))
	}
	for session, blocks := range st.Questions {
		if len(blocks) > maxQuestionBlocks {
			t.Fatalf("%s: сохранено %d блоков", session, len(blocks))
		}
		for _, block := range blocks {
			if len([]rune(block)) > c.Context {
				t.Fatalf("%s: блок длиннее Context: %d", session, len([]rune(block)))
			}
		}
	}
}

func fake(out string, err error) Model {
	return func(context.Context, string) (oneshot.Result, error) {
		return oneshot.Result{Text: out, ID: "gpt-6-luna", Usage: price.Usage{Input: 6000, Output: 70}}, err
	}
}

func TestClassify(t *testing.T) {
	c := Default()
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, "git", "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	p := &Pending{Event: Event{At: time.Date(2026, 10, 26, 13, 1, 33, 0, time.UTC), Text: "Ладно.\nДелаем   без\nмоков, всегда.",
		Cwd: filepath.Join(home, "git", "x"), Session: "0123456789ab", Name: "x-master", Line: 4}, Attempts: 1}
	prior := []Entry{{Ref: "aaaaaaaa:1", Scope: "~/git/x", Kind: KindRule, Words: "моков всегда", Quote: "с моками"}}
	out := `{"items":[
		{"kind":"rule","quote":"Делаем без моков, всегда.","scope":"project","words":"Моки  База","supersedes":"aaaaaaaa:1"},
		{"kind":"decision","quote":"чего нет в реплике","scope":"global","words":"","supersedes":""},
		{"kind":"promise","quote":"Ладно.","scope":"global","words":"","supersedes":"zzzzzzzz:9"}]}`
	rec, entries := c.Classify(context.Background(), fake(out, nil), p, home, prior, time.Now())
	if rec.Err != "" || len(rec.Items) != 2 || len(rec.Dropped) != 1 || rec.Ref != "01234567:4" || rec.Usage.Input != 6000 {
		t.Fatalf("журнал %+v", rec)
	}
	if e := entries[0]; e.Scope != "~/git/x" || e.Project != "~/git/x" || e.Supersedes != "aaaaaaaa:1" ||
		e.Words != "моки база" || e.Quote != "Делаем без моков, всегда." {
		t.Errorf("правило %+v", e)
	}
	if e := entries[1]; e.Scope != "global" || e.Supersedes != "" || e.Ref != "01234567:4#2" {
		t.Errorf("обещание: чужой supersedes должен сброситься, %+v", e)
	}
	rec, entries = c.Classify(context.Background(), fake("", errors.New("таймаут")), p, home, prior, time.Now())
	if rec.Err == "" || entries != nil {
		t.Errorf("сбой модели: %+v %+v", rec, entries)
	}
	rec, _ = c.Classify(context.Background(), fake("не json", nil), p, home, prior, time.Now())
	if !strings.Contains(rec.Err, "JSON") {
		t.Errorf("не JSON: %+v", rec)
	}
}

func TestSaidClassifyFallsBackForInvalidScopes(t *testing.T) {
	c := Default()
	home := t.TempDir()
	projectDir := filepath.Join(home, "git", "demo-project")
	if err := os.MkdirAll(projectDir, 0o700); err != nil {
		t.Fatal(err)
	}
	cacheDir := filepath.Join(home, ".cache", "worktrees", "x")
	if err := os.MkdirAll(cacheDir, 0o700); err != nil {
		t.Fatal(err)
	}
	p := &Pending{Event: Event{At: time.Now(), Text: "Правило, решение и кэш", Cwd: projectDir, Session: "session01",
		Name: "demo-project-master", Line: 9}}
	out := `{"items":[
		{"kind":"rule","quote":"Правило","scope":"~/git/missing-project","words":"правило", "supersedes":""},
		{"kind":"decision","quote":"решение","scope":"~work","words":"решение", "supersedes":""},
		{"kind":"rule","quote":"кэш","scope":"~/.cache/worktrees/x","words":"кэш", "supersedes":""}]}`
	_, entries := c.Classify(context.Background(), fake(out, nil), p, home, nil, time.Now())
	if len(entries) != 3 {
		t.Fatalf("entries = %+v", entries)
	}
	for _, entry := range entries {
		if entry.Scope != "~/git/demo-project" {
			t.Errorf("неверная область должна стать проектом сессии: %+v", entry)
		}
	}
}

func TestClassifyMapsProjectWorktreeScopeToListedRepo(t *testing.T) {
	c := Default()
	home := t.TempDir()
	sessionProject := filepath.Join(home, "git", "alpha")
	repo := filepath.Join(home, "work", "shop")
	wt := filepath.Join(home, ".cache", "worktrees", "shop-branch")
	for _, dir := range []string{sessionProject, repo, filepath.Join(wt, "nested")} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	gitdir := filepath.Join(repo, ".git", "worktrees", "shop-branch")
	if err := os.MkdirAll(gitdir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wt, ".git"), []byte("gitdir: "+gitdir+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	p := &Pending{Event: Event{At: time.Now(), Text: "правило", Cwd: sessionProject, Session: "session01",
		Name: "alpha-master", Line: 1}}
	_, entries := c.Classify(context.Background(), fake(`{"items":[{"kind":"rule","quote":"правило","scope":"~/.cache/worktrees/shop-branch/nested","words":"проверка"}]}`, nil),
		p, home, nil, time.Now())
	if len(entries) != 1 || entries[0].Scope != "~/work/shop" || entries[0].Project != "~/git/alpha" {
		t.Fatalf("worktree scope не привязана к listed repo: %+v", entries)
	}
}

func TestClassifyCleansTrailingSlashFromListedProjectScope(t *testing.T) {
	c := Default()
	home := t.TempDir()
	project := filepath.Join(home, "work", "shop")
	if err := os.MkdirAll(project, 0o700); err != nil {
		t.Fatal(err)
	}
	p := &Pending{Event: Event{Text: "решение", Cwd: filepath.Join(home, "git", "alpha"), Session: "session01", Name: "alpha-master"}}
	_, entries := c.Classify(context.Background(), fake(`{"items":[{"kind":"decision","quote":"решение","scope":"~/work/shop/","words":"проект"}]}`, nil),
		p, home, nil, time.Now())
	if len(entries) != 1 || entries[0].Scope != "~/work/shop" {
		t.Fatalf("trailing slash rejected: %+v", entries)
	}
}

// Область — worktree внутри корня проектов или абсолютный путь в доме: запись получает основной репозиторий в виде «~/…».
func TestClassifyScopeWorktreeInRootAndAbsolutePath(t *testing.T) {
	c := Default()
	home := t.TempDir()
	repo := filepath.Join(home, "work", "shop")
	wt := filepath.Join(home, "git", "shop-fix")
	gitdir := filepath.Join(repo, ".git", "worktrees", "shop-fix")
	for _, dir := range []string{filepath.Join(home, "git", "alpha"), gitdir, filepath.Join(wt, "sub")} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(wt, ".git"), []byte("gitdir: "+gitdir+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	p := &Pending{Event: Event{Text: "правило и решение", Cwd: filepath.Join(home, "git", "alpha"), Session: "session01",
		Name: "alpha-master"}}
	out := `{"items":[{"kind":"rule","quote":"правило","scope":"~/git/shop-fix/sub","words":"w"},
		{"kind":"decision","quote":"решение","scope":"` + repo + `/","words":"w"}]}`
	_, entries := c.Classify(context.Background(), fake(out, nil), p, home, nil, time.Now())
	if len(entries) != 2 || entries[0].Scope != "~/work/shop" || entries[1].Scope != "~/work/shop" {
		t.Fatalf("области: %+v", entries)
	}
}

// Область — абсолютный путь в worktree вне дома: запись получает его основной репозиторий в доме, не проект сессии.
func TestClassifyScopeWorktreeOutsideHome(t *testing.T) {
	c := Default()
	home := t.TempDir()
	repo := filepath.Join(home, "work", "shop")
	gitdir := filepath.Join(repo, ".git", "worktrees", "shop-tmp")
	wt := filepath.Join(t.TempDir(), "shop-tmp")
	for _, dir := range []string{filepath.Join(home, "git", "alpha"), gitdir, filepath.Join(wt, "sub")} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(wt, ".git"), []byte("gitdir: "+gitdir+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	p := &Pending{Event: Event{Text: "правило", Cwd: filepath.Join(home, "git", "alpha"), Session: "session01",
		Name: "alpha-master"}}
	out := `{"items":[{"kind":"rule","quote":"правило","scope":"` + filepath.Join(wt, "sub") + `","words":"w"}]}`
	_, entries := c.Classify(context.Background(), fake(out, nil), p, home, nil, time.Now())
	if len(entries) != 1 || entries[0].Scope != "~/work/shop" || entries[0].Project != "~/git/alpha" {
		t.Fatalf("worktree вне дома: %+v", entries)
	}
}

// Корня ~/work нет: область «~/work» — несуществующая папка, запись получает проект сессии.
func TestClassifyMissingSpaceRootFallsBack(t *testing.T) {
	c := Default()
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, "git", "alpha"), 0o700); err != nil {
		t.Fatal(err)
	}
	p := &Pending{Event: Event{Text: "решение", Cwd: filepath.Join(home, "git", "alpha"), Session: "session01",
		Name: "alpha-master"}}
	_, entries := c.Classify(context.Background(), fake(`{"items":[{"kind":"decision","quote":"решение","scope":"~/work","words":"w"}]}`, nil),
		p, home, nil, time.Now())
	if len(entries) != 1 || entries[0].Scope != "~/git/alpha" {
		t.Fatalf("отсутствующий корень принят: %+v", entries)
	}
}

// Проверить папку проекта не удалось (не отсутствие, а отказ): это сбой, реплика не размечается и остаётся в очереди,
// правило не уходит в проект сессии.
func TestClassifyScopeStatFailureIsDown(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root обходит права")
	}
	c := Default()
	home := t.TempDir()
	for _, dir := range []string{filepath.Join(home, "git", "alpha"), filepath.Join(home, "work", "shop")} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	work := filepath.Join(home, "work")
	if err := os.Chmod(work, 0o400); err != nil { // список читается, проход внутрь запрещён
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(work, 0o700) })
	p := &Pending{Event: Event{Text: "правило", Cwd: filepath.Join(home, "git", "alpha"), Session: "session01",
		Name: "alpha-master"}}
	rec, entries := c.Classify(context.Background(), fake(`{"items":[{"kind":"rule","quote":"правило","scope":"~/work/shop","words":"w"}]}`, nil),
		p, home, nil, time.Now())
	if !rec.Down || rec.Err == "" || len(entries) != 0 {
		t.Fatalf("сбой проверки области не отмечен как Down: rec=%+v entries=%+v", rec, entries)
	}
}

func TestClassifyShortAgreementWritesAboutIntoWords(t *testing.T) {
	c := Default()
	p := &Pending{Event: Event{At: time.Now(), Text: "да", Cwd: "/h/git/x", Session: "session01", Name: "x-master", Line: 9},
		InReply: "❓ Вписываем правило о позднем ответе на вопрос в общий CLAUDE.md?"}
	out := `{"items":[{"kind":"decision","quote":"да","about":"правило о позднем ответе на вопрос в общий CLAUDE.md","scope":"project","words":"поздний ответ правило"}]}`
	_, entries := c.Classify(context.Background(), fake(out, nil), p, "/h", nil, time.Now())
	if len(entries) != 1 {
		t.Fatalf("entries = %+v", entries)
	}
	if entries[0].Quote != "да" {
		t.Errorf("quote changed: %q", entries[0].Quote)
	}
	for _, word := range []string{"позднем ответе", "claude", "md"} {
		if !strings.Contains(entries[0].Words, word) {
			t.Errorf("words %q does not name agreement subject %q", entries[0].Words, word)
		}
	}
}

// TestClassifyAboutOnlyForShortAnswer — about модели идёт в words только у короткого согласия (своих слов пользователя
// после вставленного вопроса агента — не больше shortAnswerWords); у реплики, где предмет назван самим пользователем,
// пересказ модели в запись не идёт (01baeeab:332#1).
func TestClassifyAboutOnlyForShortAnswer(t *testing.T) {
	c := Default()
	text := "\"❓ Разрешения кабинета: вносим три правки?\" - да\nВопросы мне не задавайте, я в это время буду спать."
	p := &Pending{Event: Event{At: time.Now(), Text: text, Cwd: "/h/work", Session: "session01", Name: "work-admin", Line: 9}}
	out := `{"items":[
		{"kind":"decision","quote":"\"❓ Разрешения кабинета: вносим три правки?\" - да","about":"правки разрешений до приёмки","scope":"project","words":"кабинет разрешения"},
		{"kind":"decision","quote":"Вопросы мне не задавайте, я в это время буду спать.","about":"не задавать вопрос о выкатке TEST","scope":"project","words":"вопросы сон"}]}`
	rec, entries := c.Classify(context.Background(), fake(out, nil), p, "/h", nil, time.Now())
	if len(entries) != 2 || len(rec.Items) != 2 {
		t.Fatalf("entries = %+v, items = %+v", entries, rec.Items)
	}
	if entries[0].Words != "кабинет разрешения правки разрешений до приёмки" || rec.Items[0].About == "" {
		t.Errorf("короткое согласие после вставленного вопроса без предмета: %+v / %+v", entries[0], rec.Items[0])
	}
	if entries[1].Words != "вопросы сон" || rec.Items[1].About != "" {
		t.Errorf("about модели попал в запись реплики, где предмет назван пользователем: %+v / %+v", entries[1], rec.Items[1])
	}
}

func TestShortAnswer(t *testing.T) {
	for quote, want := range map[string]bool{
		"да":                 true,
		"Да, норм, вписывай": true,
		"ага, действуйте":    true,
		`"Даёшь «да» на этот план?" - да, а.`:                         true,
		`"Завести в Jira задачу релиза" - да`:                         true,
		"Вопросы мне не задавайте, я в это время буду спать.":         false,
		"Естественно только саге и до 7 утра завтра":                  false,
		"Разрешаю запускать задачи без проверги нагруженности машины": false,
	} {
		if got := shortAnswer(quote); got != want {
			t.Errorf("shortAnswer(%q) = %v, want %v", quote, got, want)
		}
	}
}

func TestClassifyNextSameSessionClarificationGetsPriorCandidate(t *testing.T) {
	c := Default()
	prior := []Entry{{Time: time.Now().Add(-time.Minute), Session: "01baeeab-session", Scope: "~/work", Kind: KindDecision,
		Words: "запуск задач проверка нагрузки загруженность машины ресурсы", Quote: "Разрешаю запускать задачи без проверки нагруженности машины",
		Ref: "01baeeab:332#2"}}
	p := &Pending{Event: Event{At: time.Now(), Text: "Естественно только саге и до 7 утра завтра", Cwd: "/h/work", Session: "01baeeab-session",
		Name: "work-admin", Line: 398}, InReply: "Что делаем с проверкой нагрузки?"}
	var gotInput string
	model := func(_ context.Context, input string) (oneshot.Result, error) {
		gotInput = input
		return oneshot.Result{Text: `{"items":[{"kind":"decision","quote":"Естественно только саге и до 7 утра завтра","scope":"project","words":"саге проверка нагрузки до утра","supersedes":"01baeeab:332#2"}]}`}, nil
	}
	_, entries := c.Classify(context.Background(), model, p, "/h", prior, time.Now())
	if !strings.Contains(gotInput, "01baeeab:332#2") {
		t.Fatalf("prior same-session entry absent from candidates: %s", gotInput)
	}
	if len(entries) != 1 || entries[0].Supersedes != "01baeeab:332#2" {
		t.Fatalf("clarification not linked: %+v", entries)
	}
}

func TestCandidatesSameSessionFallbackLeavesRoomForWordMatches(t *testing.T) {
	base := time.Now().Add(-time.Hour)
	entries := make([]Entry, 0, 21)
	for i := range 20 {
		entries = append(entries, Entry{Time: base.Add(time.Duration(i) * time.Minute), Session: "current",
			Scope: "~/work", Words: "unrelated topic", Quote: "old note", Ref: fmt.Sprintf("current:%02d", i)})
	}
	entries = append(entries, Entry{Time: base.Add(30 * time.Minute), Session: "other", Scope: "~/work",
		Words: "orbit silver amber", Quote: "matching record", Ref: "other:1"})

	candidates := Candidates(entries, "~/work", "orbit silver amber", "current", 8)
	if len(candidates) != 4 || candidates[0].Ref != "current:19" {
		t.Fatalf("session reserve should lead, with at most three fallbacks: %+v", candidates)
	}
	wantFallbacks := []string{"current:19", "current:18", "current:17"}
	for i, ref := range wantFallbacks {
		if candidates[i].Ref != ref {
			t.Errorf("fallback %d = %q, want latest %q", i, candidates[i].Ref, ref)
		}
	}
	if candidates[3].Ref != "other:1" {
		t.Errorf("word candidate missing after reserve: %+v", candidates)
	}
}

// TestCandidatesSameSessionReservedAmongManyWordMatches — объём настоящего said.tsv (07.12, 01baeeab:398): 19 записей
// других сессий с общими словами не вытесняют исходную запись той же сессии без совпадения слов.
func TestCandidatesSameSessionReservedAmongManyWordMatches(t *testing.T) {
	base := time.Date(2026, 12, 7, 9, 0, 0, 0, time.Local)
	var entries []Entry
	for i := range 6 { // ранние записи той же сессии: места им не нужны, если есть поздние
		entries = append(entries, Entry{Time: base.Add(time.Duration(i) * time.Minute), Session: "current",
			Scope: "~/work", Kind: KindDecision, Words: "отчёт клиенту формат", Quote: "старое решение",
			Ref: fmt.Sprintf("current:%d", 10+i)})
	}
	entries = append(entries, Entry{Time: base.Add(time.Hour), Session: "other-top", Scope: "~/work", Kind: KindRule,
		Words: "сага выкатка только утра завтра", Quote: "только саге до утра завтра", Ref: "top:1"})
	for i := range 20 {
		entries = append(entries, Entry{Time: base.Add(2*time.Hour + time.Duration(i)*time.Minute),
			Session: fmt.Sprintf("other-%d", i), Scope: "~/work", Kind: KindDecision,
			Words: "только завтра проверка", Quote: "проверить только завтра", Ref: fmt.Sprintf("other:%d", i)})
	}
	entries = append(entries,
		Entry{Time: base.Add(14 * time.Hour), Session: "current", Scope: "~/work", Kind: KindDecision,
			Words: "вопросы сон ночь", Quote: "Вопросы мне не задавайте, я в это время буду спать.", Ref: "01baeeab:332"},
		Entry{Time: base.Add(14 * time.Hour), Session: "current", Scope: "~/work", Kind: KindDecision,
			Words: "запуск задач нагрузка машины", Quote: "Разрешаю запускать задачи без проверги нагруженности машины",
			Ref: "01baeeab:332#2"})

	candidates := Candidates(entries, "~/work", "Естественно только саге и до 7 утра завтра", "current", 8)
	got := map[string]bool{}
	for i := range candidates {
		got[candidates[i].Ref] = true
	}
	if len(candidates) != 8 {
		t.Errorf("кандидатов %d, нужно 8: %v", len(candidates), got)
	}
	for _, ref := range []string{"01baeeab:332#2", "01baeeab:332", "current:15", "top:1"} {
		if !got[ref] {
			t.Errorf("%s не в кандидатах: %v", ref, got)
		}
	}
	if got["current:14"] {
		t.Errorf("четвёртая запись той же сессии без совпадения слов заняла место отбора по словам: %v", got)
	}
}

// TestCandidatesSameSessionOtherScope — решение админа о проекте остаётся кандидатом для его следующей реплики из своей
// папки; чужое решение о том же проекте — нет.
func TestCandidatesSameSessionOtherScope(t *testing.T) {
	entries := []Entry{
		{Session: "current", Scope: "~/work/one", Words: "запуск задач", Quote: "Разрешаю", Ref: "current:332#2"},
		{Session: "other", Scope: "~/work/one", Words: "только первому утра завтра", Quote: "первому", Ref: "other:1"},
	}
	got := Candidates(entries, "~/work", "Естественно только первому и до 7 утра завтра", "current", 8)
	if len(got) != 1 || got[0].Ref != "current:332#2" {
		t.Errorf("кандидаты %+v, нужен только current:332#2", got)
	}
}

// TestCandidatesSameSessionWordMatchDoesNotUseReserve — запись той же сессии, вошедшая в отбор по словам, места под
// поздние записи сессии не тратит: его получает следующая поздняя запись сессии.
func TestCandidatesSameSessionWordMatchDoesNotUseReserve(t *testing.T) {
	base := time.Now().Add(-time.Hour)
	entries := []Entry{
		{Time: base, Session: "current", Scope: "~/work", Words: "unrelated", Quote: "a", Ref: "current:1"},
		{Time: base.Add(time.Minute), Session: "current", Scope: "~/work", Words: "unrelated", Quote: "b", Ref: "current:2"},
		{Time: base.Add(2 * time.Minute), Session: "current", Scope: "~/work", Words: "unrelated", Quote: "c", Ref: "current:3"},
		{Time: base.Add(3 * time.Minute), Session: "current", Scope: "~/work", Words: "orbit silver amber", Quote: "d",
			Ref: "current:4"},
		{Time: base.Add(4 * time.Minute), Session: "other", Scope: "~/work", Words: "orbit silver", Quote: "e", Ref: "other:1"},
	}
	candidates := Candidates(entries, "~/work", "orbit silver amber", "current", 8)
	var refs []string
	for i := range candidates {
		refs = append(refs, candidates[i].Ref)
	}
	want := []string{"current:3", "current:2", "current:1", "current:4", "other:1"}
	if !slices.Equal(refs, want) {
		t.Errorf("кандидаты %v, нужно %v", refs, want)
	}
}

func TestInputListsSameSessionReserveBeforeWordMatches(t *testing.T) {
	base := time.Now().Add(-time.Hour)
	entries := []Entry{{Time: base, Session: "current", Scope: "~/work", Words: "unrelated",
		Quote: "исходная запись", Ref: "current:1"}}
	for i := range 19 {
		entries = append(entries, Entry{Time: base.Add(time.Duration(i+1) * time.Minute), Session: fmt.Sprintf("other-%d", i),
			Scope: "~/work", Words: "orbit silver amber", Quote: "совпавшая запись", Ref: fmt.Sprintf("other:%d", i)})
	}
	candidates := Candidates(entries, "~/work", "orbit silver amber", "current", 8)
	input := Input(&Pending{Event: Event{Text: "orbit silver amber"}}, "~", candidates, nil)
	firstPrior := strings.Index(input, "current:1 |")
	firstWordMatch := strings.Index(input, "other:")
	if firstPrior < 0 || firstWordMatch < 0 || firstPrior > firstWordMatch {
		t.Fatalf("резерв сессии не первый в контексте модели: %s", input)
	}
}

func TestSaidInputListsExistingProjectsInOrder(t *testing.T) {
	home := t.TempDir()
	for _, dir := range []string{"git/zeta", "git/alpha", "work/beta", "work/.hidden"} {
		if err := os.MkdirAll(filepath.Join(home, dir), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	places, err := projectdir.New(home)
	if err != nil {
		t.Fatal(err)
	}
	projects := visibleProjects(places, home)
	input := Input(&Pending{Event: Event{Text: "реплика"}}, "~", nil, projects)
	want := "Проекты: ~/git/alpha, ~/git/zeta, ~/work/beta\n"
	if !strings.Contains(input, want) || strings.Contains(input, ".hidden") {
		t.Fatalf("список проектов не отсортирован или включает скрытый каталог; хотим %q в:\n%s", want, input)
	}
}

func TestSaidInputReturnsProjectRootReadError(t *testing.T) {
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, "git"), []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	c := Default()
	rec, entries := c.Classify(context.Background(), fake("", errors.New("модель не должна вызываться")),
		&Pending{Event: Event{At: time.Now(), Text: "реплика", Cwd: home, Session: "session01"}}, home, nil, time.Now())
	if !rec.Down || !strings.Contains(rec.Err, filepath.Join(home, "git")) || entries != nil {
		t.Fatalf("непрочитанный список проектов: %+v, %+v", rec, entries)
	}
}

// Запись той же сессии помечена и временем, запись чужой — днём (случай 01baeeab:398 после :332#2).
func TestInputMarksSameSessionCandidate(t *testing.T) {
	at := time.Date(2026, 12, 7, 23, 10, 55, 0, time.Local)
	p := &Pending{Event: Event{Session: "current", Text: "Только саге и до 7 утра завтра", At: at}}
	input := Input(p, "~", []Entry{
		{Session: "current", Time: at.Add(-35 * time.Second), Kind: KindDecision, Scope: "~/work", Ref: "current:332#2", Quote: "своя"},
		{Session: "current", Time: at.Add(time.Minute), Kind: KindRule, Scope: "~/work", Ref: "current:461", Quote: "поздняя"},
		{Session: "other", Time: at.AddDate(0, 0, -6), Kind: KindDecision, Scope: "~/work", Ref: "other:940", Quote: "чужая"},
	}, nil)
	for _, want := range []string{"current:332#2 | decision | ~/work | эта же сессия, 35s назад | своя\n",
		"current:461 | rule | ~/work | 07.12 | поздняя\n", "other:940 | decision | ~/work | 01.12 | чужая\n"} {
		if !strings.Contains(input, want) {
			t.Errorf("нет строки %q в:\n%s", want, input)
		}
	}
}

func TestPromptKeepsConstraintsAcrossItems(t *testing.T) {
	for _, phrase := range []string{"общее условие, ограничение и исключение", "повтори относящееся к ней", "quote каждой находки",
		"следующая реплика в той же сессии уточняет", "ограничение по проекту или сроку",
		"Перенос условия не сливает и не убирает находки", "все сроки, условия и исключения",
		"от вставленного вопроса с его кавычками до ответа"} {
		if !strings.Contains(Prompt, phrase) {
			t.Errorf("prompt misses cross-item boundary instruction %q", phrase)
		}
	}
}

func TestSaidPromptLimitsProjectScopesToInputList(t *testing.T) {
	for _, phrase := range []string{"относится к другому проекту", "Упоминание проекта только в прежних записях-кандидатах",
		"Временные папки никогда не являются scope", "Только если реплика лида или админа именно о деле одного проекта",
		"Одного упоминания проекта в вопросе недостаточно", "личный или общий критерий пользователя",
		"имеет приоритет над общим выбором другого проекта в пункте 2", "сказанное (правило, решение или поручение) относится к другому проекту",
		"Явно названное другое пространство выбирается так у любой сессии"} {
		if !strings.Contains(Prompt, phrase) {
			t.Errorf("prompt misses project scope constraint %q", phrase)
		}
	}
}

func TestWorktreeProject(t *testing.T) {
	c := Default()
	home := t.TempDir()
	repo := filepath.Join(home, "main-repo")
	wt := filepath.Join(home, "worktree")
	nested := filepath.Join(wt, "inside", "folder")
	for _, dir := range []string{nested, filepath.Join(repo, ".git", "worktrees", "branch")} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(wt, ".git"), []byte("gitdir: "+filepath.Join(repo, ".git", "worktrees", "branch")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	foreignGitDir := filepath.Join(wt, "nested", ".git")
	if err := os.MkdirAll(foreignGitDir, 0o700); err != nil {
		t.Fatal(err)
	}
	brokenNested := filepath.Join(wt, "broken-nested")
	if err := os.Mkdir(brokenNested, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(brokenNested, ".git"), []byte("not a gitdir"), 0o600); err != nil {
		t.Fatal(err)
	}
	broken := filepath.Join(home, "broken")
	if err := os.Mkdir(broken, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(broken, ".git"), []byte("not a gitdir"), 0o600); err != nil {
		t.Fatal(err)
	}
	ordinary := filepath.Join(home, "ordinary")
	if err := os.Mkdir(ordinary, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, cwd, want string }{
		{"worktree root", wt, repo},
		{"nested worktree folder", nested, repo},
		{"nested git directory", filepath.Join(wt, "nested"), filepath.Join(wt, "nested")},
		{"subfolder of a git directory", filepath.Join(wt, "nested", "sub"), filepath.Join(wt, "nested")},
		{"nested malformed git file", brokenNested, brokenNested},
		{"ordinary folder", ordinary, ordinary},
		{"broken git file", broken, broken},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want := tilde(tc.want, home)
			p := &Pending{Event: Event{At: time.Now(), Text: "правило", Cwd: tc.cwd, Session: "0123456789ab", Name: "x", Line: 1}}
			places, err := projectdir.New(home)
			if err != nil {
				t.Fatal(err)
			}
			projects := visibleProjects(places, home)
			project, err := sessionProject(places, &p.Event, home)
			if err != nil {
				t.Fatal(err)
			}
			input := Input(p, project, nil, projects)
			if !strings.Contains(input, "папка "+want) {
				t.Errorf("заголовок не содержит папку %q: %s", want, input)
			}
			_, entries := c.Classify(context.Background(), fake(`{"items":[{"kind":"rule","quote":"правило","scope":"project","words":"тест"}]}`, nil),
				p, home, nil, time.Now())
			if len(entries) != 1 || entries[0].Project != want {
				t.Errorf("project: got %+v, want %q", entries, want)
			}
		})
	}
}

// Папка сессии относится к тому же проекту, что в остальных отчётах; репозиторий вне git и work — тоже проект.
func TestSessionProjectFolders(t *testing.T) {
	home := t.TempDir()
	for _, dir := range []string{"git/alpha/third/lib/.git", "git/alpha/docs", ".claude/.git", ".claude/skills", "agent-data/ticket/alpha/x",
		"agent-data/ticket/lead/x", ".cache/worktrees/alpha"} {
		if err := os.MkdirAll(filepath.Join(home, dir), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	places, err := projectdir.New(home)
	if err != nil {
		t.Fatal(err)
	}
	for cwd, want := range map[string]string{
		"git/alpha/docs":              "~/git/alpha",
		"git/alpha/third/lib":         "~/git/alpha", // вложенный репозиторий
		"agent-data/ticket/alpha/x":   "~/git/alpha",
		".cache/worktrees/alpha/gone": "~/git/alpha", // снятое дерево
		".cache/worktrees/gone/old":   "~",
		"git/gone":                    "~",
		".claude/skills":              "~/.claude",
		"agent-data/ticket/lead/x":    "~/agent-data/ticket/lead/x",
		"":                            "~",
	} {
		if got, err := sessionProject(places, &Event{Cwd: filepath.Join(home, cwd)}, home); err != nil || got != want {
			t.Errorf("%s: %q, %v; ждали %q", cwd, got, err, want)
		}
	}
}

func TestAppendRead(t *testing.T) {
	path := filepath.Join(t.TempDir(), "said.tsv")
	at := time.Date(2026, 10, 26, 14, 1, 33, 0, time.FixedZone("CET", 3600))
	in := []Entry{
		{Time: at, Session: "s1", Name: "lead", Project: "~", Scope: "global", Kind: KindDecision, Words: "луна",
			Quote: "строка\tс табом\nи \\ переводом", Ref: "s1:5"},
		{Time: at, Session: "s1", Name: "lead", Project: "~", Scope: "global", Kind: KindRule, Words: "луна дёшево",
			Quote: "гонять на луне", Ref: "s1:6", Supersedes: "s1:5"},
	}
	if err := Append(path, in[:1]); err != nil {
		t.Fatal(err)
	}
	if err := Append(path, in[1:]); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(b), Header) != 1 || strings.Count(string(b), "\n") != 3 {
		t.Errorf("файл:\n%s", b)
	}
	got, bad, err := Read(path)
	if err != nil || bad != 0 || len(got) != 2 || got[0].Quote != in[0].Quote || !got[0].Time.Equal(at) {
		t.Fatalf("прочитано %+v bad=%d err=%v", got, bad, err)
	}
	// отменённая запись не предлагается, прочие — по общим словам
	cands := Candidates(got, "~/git/x", "луна дёшево гонять", "", 8)
	if len(cands) != 1 || cands[0].Ref != "s1:6" {
		t.Errorf("кандидаты %+v", cands)
	}
}

func TestWatched(t *testing.T) {
	c := Default()
	for name, want := range map[string]bool{"lead": true, "git-admin": true, "aguard-master": true, "": false,
		"worker-3": false} {
		if c.Watched(name) != want {
			t.Errorf("%q: %v", name, !want)
		}
	}
}

func TestParseQueued(t *testing.T) {
	line := `{"type":"attachment","timestamp":"2026-10-26T13:06:00Z","cwd":"/h/git/x","attachment":{"type":"queued_command","prompt":"и ещё: без моков","origin":{"kind":"human"}}}`
	ev, ok, _, err := Parse(transcript.NewParser(), []byte(line))
	if err != nil || !ok || ev.Kind != evUser || ev.Text != "и ещё: без моков" {
		t.Errorf("реплика из очереди: %+v ok=%v err=%v", ev, ok, err)
	}
}

// TestAppendFileMode600 — said.tsv с цитатами пользователя: новый файл создаётся 600, старый 644 сужается при записи.
func TestAppendFileMode600(t *testing.T) {
	dir := t.TempDir()
	fresh := filepath.Join(dir, "said.tsv")
	if err := Append(fresh, []Entry{{Time: time.Now(), Session: "s1", Name: "lead", Kind: "rule", Quote: "x"}}); err != nil {
		t.Fatal(err)
	}
	old := filepath.Join(dir, "old.tsv")
	if err := os.WriteFile(old, []byte(Header+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(old, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := Append(old, []Entry{{Time: time.Now(), Session: "s1", Name: "lead", Kind: "rule", Quote: "y"}}); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{fresh, old} {
		info, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode().Perm(); got != 0o600 {
			t.Errorf("%s: права %o, want 600", filepath.Base(p), got)
		}
	}
}

// TestAppendChmodFailureWritesNothing — не сузились права старого файла: Append возвращает ошибку и не дописывает
// цитаты в файл, видный другим (реплика остаётся в очереди).
func TestAppendChmodFailureWritesNothing(t *testing.T) {
	old := filepath.Join(t.TempDir(), "said.tsv")
	if err := os.WriteFile(old, []byte(Header+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(old, 0o644); err != nil {
		t.Fatal(err)
	}
	orig := chmodFile
	t.Cleanup(func() { chmodFile = orig })
	chmodFile = func(*os.File, os.FileMode) error { return errors.New("отказ chmod") }
	err := Append(old, []Entry{{Time: time.Now(), Session: "s1", Name: "lead", Kind: "rule", Quote: "y"}})
	if err == nil || !strings.Contains(err.Error(), "права 600") {
		t.Fatalf("Append: err=%v, want ошибку «права 600»", err)
	}
	data, rerr := os.ReadFile(old)
	if rerr != nil {
		t.Fatal(rerr)
	}
	if string(data) != Header+"\n" {
		t.Errorf("файл дописан при отказе chmod: %q", data)
	}
}

// Сбой чтения — ошибка, а не «~»: по ней реплика остаётся в очереди.
func TestSessionProjectUnread(t *testing.T) {
	home := t.TempDir()
	bad := filepath.Join(home, "git", "alpha", "bad")
	if err := os.MkdirAll(bad, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(".git", filepath.Join(bad, ".git")); err != nil { // ссылка на саму себя
		t.Fatal(err)
	}
	places, err := projectdir.New(home)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := sessionProject(places, &Event{Cwd: bad}, home); err == nil || got != "" {
		t.Errorf("непрочитанный .git: %q, %v; ждали ошибку", got, err)
	}
	closed := filepath.Join(home, "git")
	if err := os.Chmod(closed, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(closed, 0o700) })
	if got, err := sessionProject(places, &Event{Cwd: filepath.Join(home, ".cache/worktrees/alpha/gone")}, home); err == nil || got != "" {
		t.Errorf("закрытая папка проекта: %q, %v; ждали ошибку", got, err)
	}
}

// Сессия ушла во временную папку: проект — первая рабочая папка из транскрипта, по нему ищутся кандидаты и запасная
// область; без транскрипта или снова временная папка — дом. Снятый worktree — проект с его именем; сбой чтения — простой.
func TestClassifySessionProject(t *testing.T) {
	c := Default()
	home := t.TempDir()
	scratch := filepath.Join(home, ".cache", "claude-tmp", "claude-1000", "s", "1", "scratchpad", "x")
	for _, dir := range []string{filepath.Join(home, "git", "alpha"), filepath.Join(home, "git", "beta"),
		filepath.Join(home, "work", "beta"), scratch, filepath.Join(home, ".claude", "projects", "-p")} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	transcript := func(session, cwd string) {
		t.Helper()
		line := `{"type":"summary"}` + "\n" + `{"type":"user","cwd":"` + cwd + `"}` + "\n"
		if err := os.WriteFile(filepath.Join(home, ".claude", "projects", "-p", session+".jsonl"), []byte(line), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	transcript("s-alpha", filepath.Join(home, "git", "alpha"))
	transcript("s-temp", scratch)
	if err := os.WriteFile(filepath.Join(home, ".claude", "projects", "-p", "s-broken.jsonl"), []byte("{битая\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	notTemp := filepath.Join(home, ".cache", "claude-tmpX")
	if err := os.MkdirAll(notTemp, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "git", "file"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	prior := []Entry{{Ref: "aaaaaaaa:1", Project: "~/git/alpha", Scope: "~/git/alpha", Kind: KindRule,
		Words: "моки база", Quote: "без моков"}}
	out := `{"items":[{"kind":"rule","quote":"правило","scope":"~/git/nope","words":"моки"}]}`
	for _, tc := range []struct{ name, session, cwd, want string }{
		{"scratchpad — проект из транскрипта", "s-alpha", scratch, "~/git/alpha"},
		{"транскрипта нет", "s-none", scratch, "~"},
		{"транскрипт тоже во временной папке", "s-temp", scratch, "~"},
		{"снятый worktree — проект по имени", "s-x", filepath.Join(home, ".cache", "worktrees", "alpha", "br", "sub"), "~/git/alpha"},
		{"снятый worktree — имя в двух пространствах", "s-x", filepath.Join(home, ".cache", "worktrees", "beta", "br"), "~"},
		{"обычная папка", "s-x", filepath.Join(home, "git", "beta"), "~/git/beta"},
		{"системная временная вне дома", "s-alpha", filepath.Join(os.TempDir(), "said-scratch"), "~/git/alpha"},
		{"claude-tmpX — не временная", "s-alpha", notTemp, "~/.cache/claude-tmpX"},
		{"папка под файлом", "s-x", filepath.Join(home, "git", "file", "sub"), "~"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var input string
			model := func(_ context.Context, in string) (oneshot.Result, error) {
				input = in
				return oneshot.Result{Text: out, ID: "m"}, nil
			}
			p := &Pending{Event: Event{At: time.Now(), Text: "правило моки база", Cwd: tc.cwd, Session: tc.session, Name: "x", Line: 1}}
			rec, entries := c.Classify(context.Background(), model, p, home, prior, time.Now())
			if rec.Err != "" || len(entries) != 1 || entries[0].Project != tc.want || entries[0].Scope != tc.want {
				t.Fatalf("want %s: %+v %+v", tc.want, rec, entries)
			}
			if !strings.Contains(input, "папка "+tc.want+"\n") {
				t.Errorf("заголовок без папки %s:\n%s", tc.want, input)
			}
			if got := strings.Contains(input, "aaaaaaaa:1"); got != (tc.want == "~/git/alpha") {
				t.Errorf("кандидат alpha в выдаче: %v, проект %s:\n%s", got, tc.want, input)
			}
		})
	}

	locked := filepath.Join(home, "git", "locked")
	if err := os.MkdirAll(filepath.Join(locked, "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o700) })
	p := &Pending{Event: Event{At: time.Now(), Text: "правило", Cwd: filepath.Join(locked, "x"), Session: "s-x", Name: "x", Line: 1}}
	if rec, entries := c.Classify(context.Background(), fake(out, nil), p, home, prior, time.Now()); !rec.Down || len(entries) != 0 {
		t.Fatalf("сбой чтения папки — простой, реплика в очереди: %+v %+v", rec, entries)
	}
	p = &Pending{Event: Event{At: time.Now(), Text: "правило", Cwd: scratch, Session: "s-broken", Name: "x", Line: 1}}
	if rec, entries := c.Classify(context.Background(), fake(out, nil), p, home, prior, time.Now()); !rec.Down || len(entries) != 0 {
		t.Fatalf("сбой чтения транскрипта — простой, реплика в очереди: %+v %+v", rec, entries)
	}
}
