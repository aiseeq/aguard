package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/aiseeq/akit/transcript"
	"github.com/aiseeq/akit/transcriptdb"
)

// Одобрение досрочного сброса держится на реплике пользователя: строка файла одобрений несёт ссылку tl на неё
// (`tl <сессия>:<строка>`), и ссылка ведёт к реплике с ролью user внутри окна, которое одобрено. Слово 23.11 14:01
// «Не спеши, сбросы только с моего одобрения» (tl 330519de:3189); тикет codex-approve-user-ref.

// codexWindow — длина окна лимита Codex: окно со сбросом resetsAt началось за неделю до него.
const codexWindow = 7 * 24 * time.Hour

// codexRefPattern — ссылка tl в тексте одобрения: «tl ff4b27b6:298» или старое «e7192203:278» в начале строки.
var codexRefPattern = regexp.MustCompile(`(?:^|\btl )([0-9a-f]{8}[0-9a-f-]{0,28}:[0-9]+)\b`)

// codexQuotePattern — цитата «…» в тексте одобрения.
var codexQuotePattern = regexp.MustCompile(`«([^»]+)»`)

// userEvent — событие транскрипта по ссылке tl.
type userEvent struct {
	At     time.Time
	Role   string
	Text   string
	Answer string
}

// userRefResolver — событие по ссылке tl; подменяется в тестах.
type userRefResolver func(ctx context.Context, ref string) (userEvent, error)

// codexSourceRefs — ссылки tl из текста одобрения по порядку.
func codexSourceRefs(source string) []string {
	var refs []string
	for _, m := range codexRefPattern.FindAllStringSubmatch(source, -1) {
		refs = append(refs, m[1])
	}
	return refs
}

// codexQuoteMin — короче цитата не привязывает одобрение к реплике: «да» или «ok» есть почти в любом ответе.
const codexQuoteMin = 8

// userRole — роль слова пользователя: реплика или ответ в окне вопроса.
func userRole(role string) bool { return role == "user" || role == "ask" }

// userWords — слова самого пользователя в событии: у ask это отдельное поле Answer akit.
func userWords(ev userEvent) string {
	if ev.Role != "ask" {
		return ev.Text
	}
	return ev.Answer
}

// errApprovalRejected — строка одобрения на окно есть, но не держится на реплике пользователя.
var errApprovalRejected = errors.New("одобрение не принято")

// errTLUnavailable — tl не ответил или дал сбой чтения транскрипта: строку не проверить на этом проходе, но это не
// отказ — следующий проход проверит её заново, и лиду переписывать нечего.
var errTLUnavailable = errors.New("tl не ответил")

// checkCodexApproval — текст одобрения держится на реплике пользователя в одобряемом окне: есть цитата «…» не короче
// codexQuoteMin знаков и ссылка tl на реплику (user или ask), сказанную после начала окна (resetsAt − неделя) и не
// позже now, и каждая цитата — из неё. Ссылок несколько (письмо лида и слово пользователя) — годится любая.
func checkCodexApproval(ctx context.Context, resolve userRefResolver, source string, resetsAt, now time.Time) error {
	norm := func(s string) string { return strings.Join(strings.Fields(strings.ToLower(s)), " ") }
	quotes := codexQuotePattern.FindAllStringSubmatch(source, -1)
	if len(quotes) == 0 {
		return errors.New("нет цитаты «…» реплики пользователя")
	}
	for _, q := range quotes {
		if len([]rune(norm(q[1]))) < codexQuoteMin {
			return fmt.Errorf("цитата «%s» короче %d знаков — не привязывает к реплике", q[1], codexQuoteMin)
		}
	}
	refs := codexSourceRefs(source)
	if len(refs) == 0 {
		return errors.New("нет ссылки tl на реплику пользователя (tl <сессия>:<строка>)")
	}
	start := resetsAt.Add(-codexWindow)
	var why []string
	var unavailable error
	for _, ref := range refs {
		ev, err := resolve(ctx, ref)
		switch {
		case errors.Is(err, errTLUnavailable):
			unavailable = fmt.Errorf("ссылка tl %s: %w", ref, err)
			continue
		case err != nil:
			why = append(why, fmt.Sprintf("ссылка tl %s: %v", ref, err))
			continue
		case !userRole(ev.Role):
			why = append(why, fmt.Sprintf("tl %s — реплика %q, а не пользователя", ref, ev.Role))
			continue
		case ev.At.Before(start) || ev.At.After(now):
			why = append(why, fmt.Sprintf("tl %s сказана %s — вне окна %s … %s", ref, ev.At.Format(time.RFC3339),
				start.Format(time.RFC3339), resetsAt.Format(time.RFC3339)))
			continue
		}
		said := norm(userWords(ev))
		missing := ""
		for _, q := range quotes {
			if !strings.Contains(said, norm(q[1])) {
				missing = q[1]
				break
			}
		}
		if missing == "" {
			return nil
		}
		why = append(why, fmt.Sprintf("цитаты «%s» нет в реплике tl %s", missing, ref))
	}
	if unavailable != nil { // непроверенная ссылка могла бы держать строку: отказа нет, повтор на следующем проходе
		return unavailable
	}
	return errors.New(strings.Join(why, "; "))
}

// approvalCache — принятые проверки (файл, источник, окно): tl зовётся раз на строку, а не на каждом проходе.
type approvalCache struct {
	mu sync.Mutex
	ok map[string]bool
}

// defaultCodexApprovals — взвод демона: строка файла одобрений, проверенная по реплике через tl, с памятью принятых.
func defaultCodexApprovals() codexApprovals { return (&approvalCache{}).checker(tlUserRef) }

// checker — codexApprovals поверх approvedCodexChecked с этой памятью.
func (c *approvalCache) checker(resolve userRefResolver) codexApprovals {
	return func(ctx context.Context, path string, resetsAt time.Time) (string, error) {
		return approvedCodexChecked(ctx, c, resolve, path, resetsAt)
	}
}

// approvedCodexChecked — «да» на окно из файла одобрений, если оно держится на реплике пользователя; иначе пусто и
// ошибка: errApprovalRejected — строка есть, но не принята (причина — в письме лиду), иначе — файл не прочитан.
func approvedCodexChecked(ctx context.Context, cache *approvalCache, resolve userRefResolver, path string, resetsAt time.Time) (string, error) {
	src, err := approvedCodex(path, resetsAt)
	if err != nil || src == "" {
		return "", err
	}
	key := path + "\x00" + src + "\x00" + resetsAt.UTC().Format(time.RFC3339)
	cache.mu.Lock()
	hit := cache.ok[key]
	cache.mu.Unlock()
	if hit {
		return src, nil
	}
	if err := checkCodexApproval(ctx, resolve, src, resetsAt, time.Now()); err != nil {
		if errors.Is(err, errTLUnavailable) {
			return "", fmt.Errorf("окно %s: %w", resetsAt.Format(time.RFC3339), err)
		}
		return "", fmt.Errorf("%w: окно %s: %w", errApprovalRejected, resetsAt.Format(time.RFC3339), err)
	}
	cache.mu.Lock()
	if cache.ok == nil {
		cache.ok = map[string]bool{}
	}
	cache.ok[key] = true
	cache.mu.Unlock()
	return src, nil
}

// tlRefTimeout — сколько ждать базу при поиске события по ссылке.
const tlRefTimeout = time.Minute

// tlUserRef — событие по ссылке через akit, с кандидатами БД и файловым fallback tl.
func tlUserRef(ctx context.Context, ref string) (userEvent, error) {
	ctx, cancel := context.WithTimeout(ctx, tlRefTimeout)
	defer cancel()
	home, err := os.UserHomeDir()
	if err != nil {
		return userEvent{}, fmt.Errorf("%w: home: %w", errTLUnavailable, err)
	}
	roots := transcript.EventRootsForHome(home)
	client, err := transcriptdb.NewFromEnv()
	if err != nil {
		return findUserEvent(ref, roots, nil, err)
	}
	files, dbErr := client.Files(ctx, "1", nil)
	if dbErr != nil {
		return findUserEvent(ref, roots, nil, dbErr)
	}
	current, rotated := make([]transcript.Source, 0, len(files)), make([]transcript.Source, 0)
	paths := make([]transcript.Source, 0, len(files))
	for i := range files {
		f := &files[i]
		src := transcript.Source{Path: f.Path, ID: f.Session, ParentID: f.Parent}
		paths = append(paths, src)
		// tl's database backend excludes Codex ext sessions from ID lookup; path lookup includes them.
		if f.Kind == transcriptdb.KindCodexExt {
			continue
		}
		if _, err := os.Stat(f.Path); errors.Is(err, os.ErrNotExist) {
			rotated = append(rotated, src)
		} else {
			current = append(current, src)
		}
	}
	roots.CompactAmbiguous = true
	roots.DatabaseSemantics = true
	roots.RequireLiveCandidate = true
	candidates := [][]transcript.Source{current, rotated}
	if strings.HasSuffix(ref, ".jsonl") || strings.Contains(ref, "/") {
		candidates = [][]transcript.Source{paths}
	}
	return findUserEvent(ref, roots, candidates, nil)
}

func findUserEvent(ref string, roots transcript.EventRoots, candidates [][]transcript.Source, backendErr error) (userEvent, error) {
	find := func(candidates ...[]transcript.Source) (userEvent, error) {
		_, _, events, err := transcript.FindEvents(ref, roots, candidates...)
		if err != nil {
			return userEvent{}, err
		}
		if len(events) == 0 {
			return userEvent{}, fmt.Errorf("ссылка %s: событие не найдено", ref)
		}
		ev := events[0]
		for i := range events {
			candidate := &events[i]
			if candidate.Role == transcript.User || candidate.Role == transcript.Ask {
				ev = *candidate
				break
			}
		}
		return userEvent{At: ev.Time, Role: string(ev.Role), Text: ev.Text, Answer: ev.Answer}, nil
	}
	if candidates != nil {
		ev, err := find(candidates...)
		if err == nil {
			return ev, nil
		}
		fileCandidates, fileErr := userRefFileCandidates(roots)
		if fileErr != nil {
			return userEvent{}, fmt.Errorf("ссылка %s: %w", ref, fileErr)
		}
		fileEvent, fileErr := find(fileCandidates...)
		if fileErr == nil {
			return fileEvent, nil
		}
		return userEvent{}, fmt.Errorf("ссылка %s: %w", ref, fileErr)
	}
	ev, err := find()
	if err != nil && backendErr != nil {
		return userEvent{}, fmt.Errorf("%w: %w", errTLUnavailable, fmt.Errorf("database: %w; files: %w", backendErr, err))
	}
	return ev, err
}

// userRefFileCandidates lists the same Claude and worker transcript paths as tl's files backend.
func userRefFileCandidates(roots transcript.EventRoots) ([][]transcript.Source, error) {
	patterns := []string{
		filepath.Join(roots.Claude, "*", "*.jsonl"),
		filepath.Join(roots.Claude, "*", "*", "subagents", "agent-*.jsonl"),
		filepath.Join(roots.Worker, "*", "*", "rollout-*.jsonl"),
	}
	var paths []string
	for _, pattern := range patterns {
		matches, err := filepath.Glob(pattern)
		if err != nil {
			return nil, fmt.Errorf("glob transcript names: %w", err)
		}
		paths = append(paths, matches...)
	}
	sort.Strings(paths)
	sources := make([]transcript.Source, 0, len(paths))
	for _, path := range paths {
		sources = append(sources, transcript.NewSource(path))
	}
	return [][]transcript.Source{sources}, nil
}
