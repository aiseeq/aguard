package said

import (
	"bufio"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/aiseeq/akit/v2/filelock"
)

// Header — шапка said.tsv (формат согласован с akit-master для prior и chooks-master для question-check 26.10).
const Header = "time\tsession\tname\tproject\tscope\tkind\twords\tquote\tref\tsupersedes"

// Виды записей.
const (
	KindRule     = "rule"
	KindDecision = "decision"
	KindPromise  = "promise"
)

// Entry — строка said.tsv.
type Entry struct {
	Time       time.Time
	Session    string // полный id
	Name       string // имя сессии
	Project    string // папка проекта по cwd (для worktree — репозиторий), ~ вместо домашней папки
	Scope      string // global или папка проекта (~/git/x)
	Kind       string
	Words      string // слова для поиска через пробел, строчными
	Quote      string // дословный кусок реплики
	Ref        string // <8 знаков id>:<строка jsonl>
	Supersedes string // ref прежней записи, которую эта отменяет или меняет
}

func escape(s string) string {
	return strings.NewReplacer(`\`, `\\`, "\t", `\t`, "\n", `\n`, "\r", "").Replace(s)
}

func unescape(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] != '\\' || i+1 == len(s) {
			b.WriteByte(s[i])
			continue
		}
		i++
		switch s[i] {
		case 't':
			b.WriteByte('\t')
		case 'n':
			b.WriteByte('\n')
		default:
			b.WriteByte(s[i])
		}
	}
	return b.String()
}

// Line — запись строкой said.tsv с переводом строки.
func (e *Entry) Line() string {
	f := []string{e.Time.Format(time.RFC3339), e.Session, e.Name, e.Project, e.Scope, e.Kind, e.Words, e.Quote, e.Ref,
		e.Supersedes}
	for i := range f {
		f[i] = escape(f[i])
	}
	return strings.Join(f, "\t") + "\n"
}

// parseEntry — строка said.tsv; другое число полей — ошибка.
func parseEntry(line string) (Entry, error) {
	f := strings.Split(line, "\t")
	if len(f) != strings.Count(Header, "\t")+1 {
		return Entry{}, fmt.Errorf("полей %d", len(f))
	}
	for i := range f {
		f[i] = unescape(f[i])
	}
	t, err := time.Parse(time.RFC3339, f[0])
	if err != nil {
		return Entry{}, fmt.Errorf("время: %w", err)
	}
	return Entry{Time: t, Session: f[1], Name: f[2], Project: f[3], Scope: f[4], Kind: f[5], Words: f[6], Quote: f[7],
		Ref: f[8], Supersedes: f[9]}, nil
}

// Read — записи said.tsv; нет файла — пусто. Испорченные строки пропускаются и считаются.
func Read(path string) ([]Entry, int, error) {
	f, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, 0, nil
	}
	if err != nil {
		return nil, 0, fmt.Errorf("указатель сказанного: %w", err)
	}
	defer f.Close()
	var out []Entry
	bad := 0
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 1<<16), 1<<22)
	for sc.Scan() {
		if sc.Text() == Header || sc.Text() == "" {
			continue
		}
		if e, err := parseEntry(sc.Text()); err == nil {
			out = append(out, e)
		} else {
			bad++ // испорченная строка: счёт уходит вызывающему
		}
	}
	if err := sc.Err(); err != nil {
		return out, bad, fmt.Errorf("указатель сказанного %s: %w", path, err)
	}
	return out, bad, nil
}

// chmodFile — подменяется в тесте, чтобы проверить отказ сужения прав.
var chmodFile = (*os.File).Chmod

// Append дописывает записи: один write с O_APPEND под flock, шапка — если файл пуст. Читателям блокировка не нужна:
// строка не бывает видна наполовину.
func Append(path string, entries []Entry) error {
	if len(entries) == 0 {
		return nil
	}
	// 600: в файле цитаты пользователя (решение лида 12.11, тикет said-tsv-perms-600); старый файл 644 сужается при записи.
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("указатель сказанного: %w", err)
	}
	if err := filelock.LockFile(context.Background(), f, filelock.Exclusive); err != nil { //nolint:context-first,context-background // запись состояния доводится до конца и при остановке демона
		return errors.Join(fmt.Errorf("указатель сказанного: блокировка: %w", err), f.Close())
	}
	info, err := f.Stat()
	if err != nil {
		return errors.Join(fmt.Errorf("указатель сказанного: %w", err), f.Close())
	}
	if info.Mode().Perm() != 0o600 {
		if err := chmodFile(f, 0o600); err != nil {
			return errors.Join(fmt.Errorf("указатель сказанного: права 600: %w", err), f.Close())
		}
	}
	var b strings.Builder
	if info.Size() == 0 {
		b.WriteString(Header + "\n")
	}
	for i := range entries {
		b.WriteString(entries[i].Line())
	}
	_, werr := f.WriteString(b.String())
	if err := errors.Join(werr, f.Close()); err != nil { // close снимает блокировку
		return fmt.Errorf("указатель сказанного %s: %w", path, err)
	}
	return nil
}

// Supersede помечает ошибочную запись, не меняя историю. Поиск и запись под той же блокировкой, что Append.
// Служебная запись ссылается на исходную реплику, но не выдаётся модели как высказывание пользователя.
func Supersede(path, ref, why string) (entry Entry, err error) {
	if strings.TrimSpace(ref) == "" {
		return Entry{}, errors.New("нужен ref")
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_APPEND, 0)
	if err != nil {
		return Entry{}, fmt.Errorf("указатель сказанного: %w", err)
	}
	defer func() {
		if closeErr := f.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("указатель сказанного: закрытие: %w", closeErr))
		}
	}()
	if err := filelock.LockFile(context.Background(), f, filelock.Exclusive); err != nil { //nolint:context-first,context-background // запись состояния доводится до конца и при остановке демона
		return Entry{}, fmt.Errorf("указатель сказанного: блокировка: %w", err)
	}
	entries, bad, err := Read(path)
	if err != nil {
		return Entry{}, err
	}
	if bad != 0 {
		return Entry{}, fmt.Errorf("указатель сказанного: повреждённых строк: %d", bad)
	}
	original, next, err := supersedeTarget(entries, ref)
	if err != nil {
		return Entry{}, err
	}
	marker := Entry{Time: time.Now(), Session: original.Session, Name: "said-supersede", Project: original.Project,
		Scope: original.Scope, Kind: KindDecision, Words: "said-supersede служебная пометка",
		Quote: "Служебная пометка: запись " + ref + " ошибочна. " + cmp.Or(strings.TrimSpace(why), "Причина не указана."), Ref: next, Supersedes: ref}
	info, err := f.Stat()
	if err != nil {
		return Entry{}, fmt.Errorf("указатель сказанного: состояние: %w", err)
	}
	if info.Mode().Perm() != 0o600 {
		if err := chmodFile(f, 0o600); err != nil {
			return Entry{}, fmt.Errorf("указатель сказанного: права 600: %w", err)
		}
	}
	line := marker.Line()
	if info.Size() > 0 {
		var last [1]byte
		if _, err := f.ReadAt(last[:], info.Size()-1); err != nil {
			return Entry{}, fmt.Errorf("указатель сказанного: %w", err)
		}
		if last[0] != '\n' {
			line = "\n" + line
		}
	}
	if _, err := f.WriteString(line); err != nil {
		return Entry{}, fmt.Errorf("указатель сказанного: %w", err)
	}
	return marker, nil
}

// supersedeTarget выбирает отдельное пространство имён для служебных ссылок под общей блокировкой.
func supersedeTarget(entries []Entry, ref string) (Entry, string, error) {
	var original Entry
	found, used := false, map[string]bool{}
	for i := range entries {
		e := &entries[i]
		used[e.Ref] = true
		if e.Ref == ref {
			if found {
				return Entry{}, "", fmt.Errorf("ref %s неоднозначен", ref)
			}
			original, found = *e, true
		}
		if e.Supersedes == ref {
			return Entry{}, "", fmt.Errorf("ref %s уже заменён записью %s", ref, e.Ref)
		}
	}
	if !found {
		return Entry{}, "", fmt.Errorf("ref %s не найден", ref)
	}
	base, _, _ := strings.Cut(ref, "#")
	for n := 1; ; n++ {
		next := base + "#s" + strconv.Itoa(n)
		if !used[next] {
			return original, next, nil
		}
	}
}

// sessionReserve — сколько мест кандидатов всегда оставлено под самые поздние записи той же сессии: уточнение
// следующей репликой («только саге и до 7 утра») часто не имеет общих слов с исходной записью.
const sessionReserve = 3

// Candidates — прежние записи той же области (или global), у которых больше всего общих слов с текстом: кандидаты
// на supersedes. Отменённые уже (есть более поздняя запись с supersedes на них) не предлагаются. До sessionReserve
// мест — самым поздним записям той же сессии, не вошедшим в отбор по словам: на настоящем said.tsv (07.12) записей
// других сессий с общими словами больше предела, и исходная запись уточнения иначе не попадает в кандидаты.
func Candidates(entries []Entry, scope, text, session string, limit int) []Entry {
	matched, sameSession := scoreCandidates(entries, scope, text, session)
	reserve := min(sessionReserve, max(0, limit))
	byWords := map[int]bool{} // отбор по словам на местах, не оставленных сессии
	for _, s := range matched[:min(limit-reserve, len(matched))] {
		byWords[s.i] = true
	}
	var recent []int
	pick := map[int]bool{}
	for _, i := range sameSession {
		if len(recent) == reserve {
			break
		}
		if !byWords[i] {
			recent = append(recent, i)
			pick[i] = true
		}
	}
	out := make([]Entry, 0, min(limit, len(matched)+len(recent)))
	for _, i := range recent {
		out = append(out, entries[i])
	}
	for _, s := range matched { // свободные места сессии — следующим по словам
		if len(out) == limit {
			break
		}
		if !pick[s.i] {
			out = append(out, entries[s.i])
		}
	}
	return out
}

// scored — индекс записи и число её общих слов с текстом.
type scored struct{ i, n int }

// scoreCandidates — записи области и той же сессии (админ решает о разных проектах), ещё не отменённые: с двумя и больше общими словами (по убыванию счёта, затем
// времени) и индексы записей той же сессии (от поздних к ранним).
func scoreCandidates(entries []Entry, scope, text, session string) (matched []scored, sameSession []int) {
	words := map[string]bool{}
	for _, w := range strings.FieldsFunc(strings.ToLower(text), notWord) {
		if len([]rune(w)) >= 4 {
			words[w] = true
		}
	}
	gone := map[string]bool{}
	for i := range entries {
		if entries[i].Supersedes != "" {
			gone[entries[i].Supersedes] = true
		}
	}
	for i := range entries {
		e := &entries[i]
		same := session != "" && e.Session == session
		if e.Name == "said-supersede" || gone[e.Ref] || (e.Scope != scope && e.Scope != "global" && scope != "global" && !same) {
			continue
		}
		if n := commonWords(words, e.Words+" "+e.Quote); n >= 2 {
			matched = append(matched, scored{i: i, n: n})
		}
		if same {
			sameSession = append(sameSession, i)
		}
	}
	slices.SortStableFunc(matched, func(a, b scored) int {
		if a.n != b.n {
			return b.n - a.n
		}
		return entries[b.i].Time.Compare(entries[a.i].Time)
	})
	slices.SortStableFunc(sameSession, func(a, b int) int { return entries[b].Time.Compare(entries[a].Time) })
	return matched, sameSession
}

// commonWords — сколько слов s (с повторами) есть среди words.
func commonWords(words map[string]bool, s string) int {
	n := 0
	for _, w := range strings.FieldsFunc(strings.ToLower(s), notWord) {
		if words[w] {
			n++
		}
	}
	return n
}

func notWord(r rune) bool {
	return !(r == '-' || r == '_' || r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'а' && r <= 'я' || r == 'ё')
}
