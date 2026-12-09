package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/aiseeq/akit/session"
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

// errTLUnavailable — поиск события по ссылке не ответил: строку не проверить на этом проходе, но это не отказ.
var errTLUnavailable = errors.New("поиск события по ссылке не ответил")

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

// tlUserRef — событие по ссылке через библиотечный поиск akit, как у tl.
func tlUserRef(ctx context.Context, ref string) (userEvent, error) {
	ctx, cancel := context.WithTimeout(ctx, tlRefTimeout)
	defer cancel()
	home, err := os.UserHomeDir()
	if err != nil {
		return userEvent{}, fmt.Errorf("%w: home: %w", errTLUnavailable, err)
	}
	roots := transcript.EventRootsForHome(home)
	roots = codexUserEventRoots(roots)
	client, err := transcriptdb.NewFromEnv()
	if err != nil {
		return findUserEvent(ctx, ref, roots, nil, nil, err)
	}
	files, dbErr := filesForUserRef(ctx, ref, home, client)
	if dbErr != nil {
		return findUserEvent(ctx, ref, roots, nil, nil, dbErr)
	}
	return findUserEvent(ctx, ref, roots, files, client, nil)
}

// filesForUserRef — метаданные файлов-кандидатов; files FINAL выбирает самую новую запись для каждого пути.
func filesForUserRef(ctx context.Context, ref, home string, client *transcriptdb.Client) ([]transcriptdb.File, error) {
	id := ref
	if parsed, _, ok, err := transcript.ParseEventRef(ref); ok {
		if err != nil {
			return nil, fmt.Errorf("разобрать ссылку на событие: %w", err)
		}
		id = parsed
	}
	id = strings.TrimPrefix(id, "id:")
	if strings.HasPrefix(id, "~/") {
		id = filepath.Join(home, id[2:])
	}
	if strings.HasSuffix(id, ".jsonl") || strings.ContainsRune(id, filepath.Separator) {
		if !filepath.IsAbs(id) {
			abs, err := filepath.Abs(id)
			if err != nil {
				return nil, fmt.Errorf("полный путь к транскрипту %q: %w", id, err)
			}
			id = abs
		}
		return client.Files(ctx, "path = {find_path:String}", map[string]string{"find_path": transcriptdb.String(id)})
	}
	if alive, err := session.ForHome(home).Alive(); err != nil && len(alive) == 0 {
		return nil, fmt.Errorf("прочитать имена живых сессий: %w", err)
	} else if in, ok := alive[id]; ok {
		id = in.SessionID
	}
	where := "kind != 'codex-ext' AND (startsWith(session, {find_id:String}) OR position(path, {find_id:String}) > 0)"
	return client.Files(ctx, where, map[string]string{"find_id": transcriptdb.String(id)})
}

func codexUserEventRoots(roots transcript.EventRoots) transcript.EventRoots {
	roots.CompactAmbiguous = true
	roots.DatabaseSemantics = true
	roots.RequireLiveCandidate = true
	return roots
}

// findUserEvent находит событие по ссылке: сначала в кандидатах базы, при ошибке чтения — в файлах, как tl.
func findUserEvent(ctx context.Context, ref string, roots transcript.EventRoots, files []transcriptdb.File, client transcript.EventDBReader, backendErr error) (userEvent, error) {
	if ctx.Err() != nil {
		return userEvent{}, fmt.Errorf("%w: %w", errTLUnavailable, ctx.Err())
	}
	if backendErr != nil {
		return findUserEventInFiles(ref, roots, fmt.Errorf("база транскриптов: %w", backendErr))
	}
	_, _, events, err := transcript.FindEventsInFiles(ctx, ref, roots, files, client, transcript.EventLookupOptions{})
	if err != nil {
		if ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return userEvent{}, fmt.Errorf("%w: ссылка %s: %w", errTLUnavailable, ref, errors.Join(ctx.Err(), err))
		}
		if errors.Is(err, transcript.ErrEventQuery) {
			return findUserEventInFiles(ref, roots, err)
		}
		return userEvent{}, fmt.Errorf("искать событие %s в транскриптах: %w", ref, err)
	}
	return userEventFromEvents(ref, events)
}

func findUserEventInFiles(ref string, roots transcript.EventRoots, cause error) (userEvent, error) {
	roots = codexFilesystemEventRoots(roots)
	_, _, events, err := transcript.FindEvents(ref, roots)
	if err != nil {
		return userEvent{}, fmt.Errorf("%w: ссылка %s: база: %v; файлы: %w", errTLUnavailable, ref, cause, err)
	}
	return userEventFromEvents(ref, events)
}

func codexFilesystemEventRoots(roots transcript.EventRoots) transcript.EventRoots {
	roots.CompactAmbiguous = false
	roots.DatabaseSemantics = false
	roots.RequireLiveCandidate = false
	return roots
}

func userEventFromEvents(ref string, events []transcript.Event) (userEvent, error) {
	if len(events) == 0 {
		return userEvent{}, fmt.Errorf("ссылка %s: событие не найдено", ref)
	}
	for i := range events {
		ev := &events[i]
		if ev.Role == transcript.User || ev.Role == transcript.Ask {
			return userEvent{At: ev.Time, Role: string(ev.Role), Text: ev.Text, Answer: ev.Answer}, nil
		}
	}
	ev := events[0]
	return userEvent{At: ev.Time, Role: string(ev.Role), Text: ev.Text, Answer: ev.Answer}, nil
}
