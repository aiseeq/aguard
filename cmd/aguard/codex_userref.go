package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/aiseeq/aguard/internal/restart"
	"github.com/aiseeq/akit/v2/transcript"
	"github.com/aiseeq/akit/v2/transcriptdb"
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

type codexUserRefFallbackWarningKey struct{}

func codexUserRefFallbackWarningContext(ctx context.Context, warn func(string, error)) context.Context {
	var once sync.Once
	return context.WithValue(ctx, codexUserRefFallbackWarningKey{}, func(ref string, cause error) {
		once.Do(func() { warn(ref, cause) })
	})
}

// userEvent — событие транскрипта по ссылке tl.
type userEvent struct {
	At     time.Time
	Role   string
	Text   string
	Answer string
	Images int // image blocks of the event: tl shows them after the words, a quote never contains them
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
	files, filesErr := transcript.RefFiles(ctx, client, home, ref)
	return findUserEventFromRefFiles(ctx, ref, roots, files, client, filesErr)
}

// findUserEventFromRefFiles keeps partial candidates from RefFiles; only an error without candidates goes straight to disk.
func findUserEventFromRefFiles(ctx context.Context, ref string, roots transcript.EventRoots, files []transcriptdb.File, client transcript.EventDBReader, filesErr error) (userEvent, error) {
	if filesErr != nil && len(files) == 0 {
		return findUserEvent(ctx, ref, roots, nil, nil, filesErr)
	}
	return findUserEvent(ctx, ref, roots, files, client, nil)
}

// codexUserEventRoots включает правила кандидатов, соответствующие поиску ссылок tl через базу.
func codexUserEventRoots(roots transcript.EventRoots) transcript.EventRoots {
	roots.CompactAmbiguous = true
	roots.DatabaseSemantics = true
	roots.RequireLiveCandidate = true
	return roots
}

// findUserEvent находит событие по ссылке: сначала в кандидатах базы, при ошибке чтения — в файлах, как tl.
func findUserEvent(ctx context.Context, ref string, roots transcript.EventRoots, files []transcriptdb.File, client transcript.EventDBReader, backendErr error) (userEvent, error) {
	if ctx.Err() != nil {
		// Не обращаемся к базе по уже отменённой ссылке: иначе отмена может выглядеть как обычный отказ.
		return userEvent{}, fmt.Errorf("%w: %w", errTLUnavailable, ctx.Err())
	}
	if backendErr != nil && len(files) == 0 {
		return findUserEventInFiles(ctx, ref, roots, fmt.Errorf("база транскриптов: %w", backendErr))
	}
	source, _, events, err := transcript.FindEventsInFiles(ctx, ref, roots, files, client, transcript.EventLookupOptions{})
	if ctx.Err() != nil {
		return userEvent{}, fmt.Errorf("%w: ссылка %s: %w", errTLUnavailable, ref, errors.Join(ctx.Err(), err))
	}
	if err != nil {
		if errors.Is(err, transcript.ErrEventQuery) {
			return findUserEventInFiles(ctx, ref, roots, err)
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return userEvent{}, fmt.Errorf("%w: ссылка %s: %w", errTLUnavailable, ref, errors.Join(ctx.Err(), err))
		}
		return userEvent{}, fmt.Errorf("искать событие %s в транскриптах: %w", ref, err)
	}
	return userEventFromSource(ref, source, events)
}

// findUserEventInFiles ищет ссылку в транскриптах на диске после ошибки базы.
func findUserEventInFiles(ctx context.Context, ref string, roots transcript.EventRoots, cause error) (userEvent, error) {
	roots = codexFilesystemEventRoots(roots)
	source, _, events, err := transcript.FindEvents(ref, roots)
	if ctx.Err() != nil {
		return userEvent{}, fmt.Errorf("%w: ссылка %s: %w", errTLUnavailable, ref, errors.Join(ctx.Err(), err))
	}
	if err != nil {
		return userEvent{}, fmt.Errorf("%w: ссылка %s: база: %v; файлы: %w", errTLUnavailable, ref, cause, err)
	}
	ev, err := userEventFromSource(ref, source, events)
	if err != nil {
		return userEvent{}, err
	}
	if warn, ok := ctx.Value(codexUserRefFallbackWarningKey{}).(func(string, error)); ok {
		warn(ref, cause)
	}
	return ev, nil
}

// codexFilesystemEventRoots снимает ограничения базы перед поиском по файлам.
func codexFilesystemEventRoots(roots transcript.EventRoots) transcript.EventRoots {
	roots.CompactAmbiguous = false
	roots.DatabaseSemantics = false
	roots.RequireLiveCandidate = false
	return roots
}

// sdkEntrypoint — запись Claude Code, запущенного программой (claude -p): у сессии в терминале здесь "cli".
var sdkEntrypoint = []byte(`"entrypoint":"sdk-`)

// userEventFromSource — событие строки, если транскрипт ведёт человек: в сессии бойца и суб-агента роль user у брифа,
// и бриф с цитатой прошёл бы за слово пользователя.
func userEventFromSource(ref string, source transcript.Source, events []transcript.Event) (userEvent, error) {
	ev, err := userEventFromEvents(ref, events)
	if err != nil || !userRole(ev.Role) {
		return ev, err
	}
	if restart.IsCLLine(userWords(ev)) {
		return userEvent{}, fmt.Errorf("ссылка %s: реплика от cl, а не слово пользователя", ref)
	}
	why, err := recordOrigin(ref, source, events)
	if err != nil {
		return userEvent{}, err
	}
	if why != "" {
		return userEvent{}, fmt.Errorf("ссылка %s: сессия не пользователя (%s)", ref, why)
	}
	return ev, nil
}

// recordOrigin — чья реплика по файлу сессии: "" — пользователя, иначе причина (суб-агент, запущена программой,
// originator codex). Файла или самой записи в нём нет — errSessionFileGone: признак sdk есть только в файле.
func recordOrigin(ref string, source transcript.Source, events []transcript.Event) (string, error) {
	why := ""
	if source.ParentID != "" {
		why = "суб-агент"
	}
	// Запись с UUID должна найтись в файле: иначе файл по этому пути уже другой, и признак sdk не той записи.
	needUUID, noUUID, seen := false, false, false
	for i := range events {
		if events[i].Sidechain {
			why = "суб-агент"
		}
		needUUID = needUUID || events[i].UUID != ""
		noUUID = noUUID || events[i].UUID == ""
	}
	isCodex := false
	meta, err := transcript.Read(source.Path, func(raw []byte) bool {
		isMeta := bytes.Contains(raw, []byte(`"session_meta"`))
		if isMeta && !isCodex { // запись session_meta бывает только у codex; у Claude Code это слово — цитата
			record, err := transcript.ParseObject(raw)
			isCodex = err != nil || record.String("type") == "session_meta" // нечитаемую запись словом пользователя не считаем
		}
		// Метка — у самой записи: cl сжимает беседу пользователя через claude -p --resume, и чужие записи sdk в ней бывают.
		mine := hasEventUUID(raw, events)
		seen = seen || mine
		if bytes.Contains(raw, sdkEntrypoint) && (mine || noUUID) {
			why = "запущена программой"
		}
		return isMeta
	}, func(transcript.Event) {})
	// Файла нет — признак sdk не прочитать, а в базе его нет: такая реплика не засчитывается за слово пользователя.
	if errors.Is(err, fs.ErrNotExist) {
		return "", fmt.Errorf("ссылка %s: %s: %w", ref, source.Path, errSessionFileGone)
	}
	if err != nil {
		return "", fmt.Errorf("%w: ссылка %s: чья сессия: %w", errTLUnavailable, ref, err)
	}
	if needUUID && !seen {
		return "", fmt.Errorf("ссылка %s: записи нет в %s: %w", ref, source.Path, errSessionFileGone)
	}
	if (isCodex || meta.Originator != "") && !transcript.CodexOriginatorIsUser(meta.Originator) {
		why = meta.Originator
		if why == "" {
			why = "originator отсутствует"
		}
	}
	return why, nil
}

// hasEventUUID — строка файла — одна из записей реплики (по UUID).
func hasEventUUID(raw []byte, events []transcript.Event) bool {
	for i := range events {
		if id := events[i].UUID; id != "" && bytes.Contains(raw, []byte(`"uuid":"`+id+`"`)) {
			return true
		}
	}
	return false
}

// errSessionFileGone — файла сессии или записи в нём нет: реплика есть в базе, но признак «запущена программой» есть
// только в файле.
// В окне одобрения (codexWindow, 7 суток) файла это не касается: Claude Code хранит транскрипт 14 суток от последней
// записи (cleanupPeriodDays), поэтому отказ задевает лишь старые окна.
var errSessionFileGone = errors.New("файла сессии нет — чья она, не проверить")

// userEventFromEvents предпочитает реплику пользователя среди событий строки; пустой список означает отказ поиска.
func userEventFromEvents(ref string, events []transcript.Event) (userEvent, error) {
	if len(events) == 0 {
		return userEvent{}, fmt.Errorf("ссылка %s: событие не найдено", ref)
	}
	for i := range events {
		ev := &events[i]
		if ev.Role == transcript.User || ev.Role == transcript.Ask {
			return userEvent{At: ev.Time, Role: string(ev.Role), Text: ev.Text, Answer: ev.Answer, Images: ev.Images}, nil
		}
	}
	ev := events[0]
	return userEvent{At: ev.Time, Role: string(ev.Role), Text: ev.Text, Answer: ev.Answer, Images: ev.Images}, nil
}
