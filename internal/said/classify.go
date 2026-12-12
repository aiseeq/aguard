package said

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"
	"unicode"

	"github.com/aiseeq/aguard/internal/worktree"
	"github.com/aiseeq/akit/oneshot"
	"github.com/aiseeq/akit/price"
)

// Model — разовый вызов модели: инструкция Prompt, ответ по Schema; в ответе id модели и токены вызова.
type Model func(ctx context.Context, input string) (oneshot.Result, error)

// OneShot — Model через akit/oneshot: модель из списка одобренных, без инструментов; codexHome — учётка OpenAI вызова.
func (c *Config) OneShot(codexHome string) Model {
	return c.OneShotPrompt(codexHome, Prompt)
}

// OneShotPrompt — OneShot с prompt, переданным вызывающим кодом (например, для eval-сравнения).
func (c *Config) OneShotPrompt(codexHome, prompt string) Model {
	return func(ctx context.Context, input string) (oneshot.Result, error) {
		return oneshot.Ask(ctx, oneshot.Request{Model: c.Model, Effort: c.Effort, System: prompt, Schema: Schema,
			Input: input, CodexHome: codexHome})
	}
}

// OnCodex — модель идёт через codex и выбирает учётку OpenAI (в akit/oneshot всё, кроме opus).
func (c *Config) OnCodex() bool { return c.Model != "opus" }

// Item — находка модели.
type Item struct {
	Kind       string `json:"kind"`
	Quote      string `json:"quote"`
	About      string `json:"about,omitempty"`
	Scope      string `json:"scope"`
	Words      string `json:"words"`
	Supersedes string `json:"supersedes"`
}

// Record — строка журнала said: одна реплика, что нашла модель, что записано и во что обошлось.
type Record struct {
	At      time.Time `json:"at"` // время разметки
	Said    time.Time `json:"said"`
	Session string    `json:"session"`
	Name    string    `json:"name"`
	Ref     string    `json:"ref"`
	Chars   int       `json:"chars"` // длина реплики
	Items   []Item    `json:"items,omitempty"`
	// Dropped — находки, чья цитата не нашлась в реплике дословно: в указатель не идут.
	Dropped []Item      `json:"dropped,omitempty"`
	Model   string      `json:"model,omitempty"`   // id модели: по нему price.Cost
	Account string      `json:"account,omitempty"` // учётка OpenAI вызова
	Usage   price.Usage `json:"usage"`
	Ms      int64       `json:"ms"`
	Attempt int         `json:"attempt"`
	Err     string      `json:"err,omitempty"`
	// Down — модель не ответила (лимит, сеть, таймаут): реплика не виновата, попытка не считается.
	Down    bool `json:"down,omitempty"`
	Written bool `json:"written,omitempty"` // записано в said.tsv (режим write)
}

// Ref — ссылка на реплику: <8 знаков id>:<строка jsonl>.
func Ref(session string, line int64) string {
	return fmt.Sprintf("%s:%d", session[:min(8, len(session))], line)
}

// tilde — путь с ~ вместо домашней папки.
func tilde(path, home string) string {
	if path == home {
		return "~"
	}
	if rest, ok := strings.CutPrefix(path, home+"/"); ok {
		return "~/" + rest
	}
	return path
}

// resolveProjectName finds the unique git/work project with this name.
func resolveProjectName(name, home string) string {
	if name == "" || name == "." || name == ".." || filepath.Base(name) != name {
		return home
	}
	var found string
	for _, space := range []string{"git", "work"} {
		dir := filepath.Join(home, space, name)
		info, err := os.Stat(dir)
		if err == nil && info.IsDir() {
			if found != "" {
				return home
			}
			found = dir
		}
	}
	if found == "" {
		return home
	}
	return found
}

// transcriptProjectPath maps Claude's project slug to a local project folder.
func transcriptProjectPath(slug, home string) string {
	homeSlug := projectSlug(home)
	switch slug {
	case homeSlug:
		return home
	case homeSlug + "-work":
		return filepath.Join(home, "work")
	}
	for _, space := range []string{"git", "work"} {
		prefix := homeSlug + "-" + space + "-"
		if name, ok := strings.CutPrefix(slug, prefix); ok && name != "" {
			return resolveProjectName(name, home)
		}
	}
	return home
}

// projectSlug — имя папки транскриптов Claude для пути: каждый знак, кроме латинских букв и цифр, становится «-».
func projectSlug(path string) string {
	return strings.Map(func(r rune) rune {
		if r < 128 && (unicode.IsLetter(r) || unicode.IsDigit(r)) {
			return r
		}
		return '-'
	}, path)
}

// sessionProject resolves a session's real project even when cwd is scratchpad
// or a detached worktree. Its result is an absolute path.
func sessionProject(cwd, transcriptProject, home string) string {
	tmp := filepath.Join(home, ".cache", "claude-tmp")
	if rel, err := filepath.Rel(tmp, cwd); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return transcriptProjectPath(transcriptProject, home)
	}
	worktrees := filepath.Join(home, ".cache", "worktrees")
	if rel, err := filepath.Rel(worktrees, cwd); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		parts := strings.Split(filepath.Clean(rel), string(filepath.Separator))
		if len(parts) > 0 {
			return resolveProjectName(parts[0], home)
		}
	}
	return projectDir(cwd)
}

// normalizeScope keeps only existing, well-formed project folders as model scopes.
func normalizeScope(scope, sessionProject, home string) string {
	if scope == "global" {
		return scope
	}
	if scope != "~" && !strings.HasPrefix(scope, "~/") {
		return tilde(sessionProject, home)
	}
	dir := home
	if scope != "~" {
		dir = filepath.Clean(filepath.Join(home, strings.TrimPrefix(scope, "~/")))
	}
	info, err := os.Stat(dir)
	switch {
	case errors.Is(err, fs.ErrNotExist), errors.Is(err, syscall.ENOTDIR), err == nil && !info.IsDir():
		// По имени уточняется только сам проект с ошибочным корнем (~/<имя>, ~/git/<имя>, ~/work/<имя>), не подпапка:
		// у глубокого пути последнее имя — не имя проекта.
		project := sessionProject
		if rel, err := filepath.Rel(home, dir); err == nil && len(strings.Split(rel, string(filepath.Separator))) <= 2 {
			if found := resolveProjectName(filepath.Base(dir), home); found != home {
				project = found
			}
		}
		return tilde(project, home) // папки нет: уточняем ошибочный корень по имени проекта
	case err != nil:
		return tilde(dir, home) // есть ли папка, не узнать — область модели остаётся как есть
	}
	tmp := filepath.Join(home, ".cache", "claude-tmp")
	if rel, err := filepath.Rel(tmp, dir); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return tilde(sessionProject, home)
	}
	return tilde(projectDir(dir), home)
}

// projectDir resolves a cwd inside a worktree to the repository folder.
func projectDir(cwd string) string {
	for dir := cwd; ; dir = filepath.Dir(dir) {
		repo, err := worktree.Repo(dir)
		if err == nil && repo != "" {
			return repo
		}
		// A malformed .git file marks the worktree root too; retain the event cwd.
		if _, err := os.Lstat(filepath.Join(dir, ".git")); err == nil {
			return cwd
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return cwd
		}
	}
}

// Input — текст для модели: сессия, время, конец сообщения агента, реплика и прежние записи-кандидаты.
func Input(p *Pending, home string, candidates []Entry) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Сессия: %s, папка %s\nВремя: %s\n", p.Event.Name, tilde(sessionProject(p.Event.Cwd, p.Event.Project, home), home),
		p.Event.At.Local().Format("02.01 15:04 MST"))
	fmt.Fprintf(&b, "В ответ на (конец сообщения агента): %s\nРеплика:\n%s\n", strings.TrimSpace(p.InReply+" "), p.Event.Text)
	if len(p.QuestionContext) > 0 {
		b.WriteString("Вопрос агента из предыдущего сообщения (дополнительный контекст для ответа):\n")
		for _, question := range p.QuestionContext {
			b.WriteString(question)
			b.WriteByte('\n')
		}
	}
	if len(candidates) == 0 {
		b.WriteString("Прежние записи: нет\n")
		return b.String()
	}
	b.WriteString("Прежние записи (ref | вид | область | когда | цитата):\n")
	for i := range candidates {
		e := &candidates[i]
		q := []rune(e.Quote)
		fmt.Fprintf(&b, "%s | %s | %s | %s | %s\n", e.Ref, e.Kind, e.Scope, candidateWhen(p, e), string(q[:min(300, len(q))]))
	}
	return b.String()
}

// candidateWhen — когда сказана прежняя запись: у записи той же сессии — сколько назад, иначе модель не отличит
// уточнение своей же прошлой реплики от чужой записи (01baeeab:398 — продолжение :332, сказанной 35 секунд раньше).
func candidateWhen(p *Pending, e *Entry) string {
	if p.Event.Session == "" || e.Session != p.Event.Session || e.Time.After(p.Event.At) { // позже реплики — при отложенном разборе
		return e.Time.Local().Format("02.01")
	}
	ago := p.Event.At.Sub(e.Time).Round(time.Second)
	return "эта же сессия, " + ago.String() + " назад"
}

// shortAnswerWords — сколько своих слов пользователя в цитате ещё считается коротким согласием или выбором («Да, норм,
// вписывай», «ага, действуйте», «1 — делай»): предмет такого ответа назван только в вопросе агента.
const shortAnswerWords = 5

// quotedRe — вставленный в реплику кусок в кавычках: обычно цитата вопроса агента, на который отвечает пользователь.
var quotedRe = regexp.MustCompile(`"[^"]*"|«[^»]*»|“[^”]*”|„[^“”]*[“”]`)

// shortAnswer — цитата — короткий ответ: своих слов пользователя после вставленного вопроса агента (до последнего «?»
// и в кавычках) не больше shortAnswerWords. Длина, а не поиск предмета в цитате: предмет — пересказ модели в других
// словоформах, его совпадение с цитатой по словам не проверить.
func shortAnswer(quote string) bool {
	if i := strings.LastIndex(quote, "?"); i >= 0 {
		quote = quote[i+1:]
	}
	n := 0
	for _, w := range strings.FieldsFunc(strings.ToLower(quotedRe.ReplaceAllString(quote, " ")), notWord) {
		if strings.Trim(w, "-_") != "" {
			n++
		}
	}
	return n <= shortAnswerWords
}

// squash — пробелы схлопнуты: цитата сверяется с репликой без учёта переносов и двойных пробелов.
func squash(s string) string { return strings.Join(strings.Fields(s), " ") }

// Classify — разметить реплику: запись журнала и записи указателя (цитата — дословная подстрока реплики).
func (c *Config) Classify(ctx context.Context, model Model, p *Pending, home string, prior []Entry, now time.Time) (
	Record, []Entry) {
	ev := &p.Event
	ref := Ref(ev.Session, ev.Line)
	rec := Record{At: now, Said: ev.At, Session: ev.Session, Name: ev.Name, Ref: ref, Chars: len([]rune(ev.Text)),
		Attempt: p.Attempts}
	projectPath := sessionProject(ev.Cwd, ev.Project, home)
	project := tilde(projectPath, home)
	candidates := Candidates(prior, project, ev.Text, ev.Session, c.Candidates)
	ctx, cancel := context.WithTimeout(ctx, c.Timeout.D())
	defer cancel()
	start := time.Now()
	out, err := model(ctx, Input(p, home, candidates))
	rec.Ms, rec.Model, rec.Usage = time.Since(start).Milliseconds(), out.ID, out.Usage
	if err != nil {
		rec.Err, rec.Down = err.Error(), true
		return rec, nil
	}
	var res struct {
		Items []Item `json:"items"`
	}
	if err := json.Unmarshal([]byte(out.Text), &res); err != nil {
		rec.Err = fmt.Sprintf("ответ модели не JSON: %v", err)
		return rec, nil
	}
	known := map[string]bool{}
	for i := range candidates {
		known[candidates[i].Ref] = true
	}
	text := squash(ev.Text)
	var entries []Entry
	for _, it := range res.Items {
		if len(entries) > 0 { // вторая запись той же реплики — своя ссылка, чтобы supersedes отменял одну
			ref = fmt.Sprintf("%s#%d", Ref(ev.Session, ev.Line), len(entries)+1)
		}
		if it.Kind != KindRule && it.Kind != KindDecision && it.Kind != KindPromise || squash(it.Quote) == "" ||
			!strings.Contains(text, squash(it.Quote)) {
			rec.Dropped = append(rec.Dropped, it)
			continue
		}
		it.Scope = normalizeScope(it.Scope, projectPath, home)
		if !known[it.Supersedes] {
			it.Supersedes = ""
		}
		if it.Kind != KindDecision || !shortAnswer(it.Quote) {
			it.About = "" // предмет назван словами пользователя: about модели — пересказ, в запись не идёт
		}
		rec.Items = append(rec.Items, it)
		words := strings.TrimSpace(strings.ToLower(squash(it.Words + " " + it.About)))
		entries = append(entries, Entry{Time: ev.At.Local(), Session: ev.Session, Name: ev.Name, Project: project,
			Scope: it.Scope, Kind: it.Kind, Words: words, Quote: strings.TrimSpace(it.Quote),
			Ref: ref, Supersedes: it.Supersedes})
	}
	return rec, entries
}
