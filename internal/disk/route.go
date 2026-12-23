package disk

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/aiseeq/aguard/internal/policy"
	"github.com/aiseeq/aguard/internal/record"
)

// Маршрут находок (тикет disk-alert-forecast, решение agent-mail-async 08.11): срочное — fast, место тает сейчас —
// письмом хозяину; несрочное — grew, stale, следы от trace_min — тикетом класса в его репо, как у io.

// FastTold — последнее письмо о паре (хозяин, запись): когда, размер записи и свободное место в нём; Grown и Drop —
// рост записи и убыль свободного за эпизод (с первого письма паузы fast_every) к этому письму.
type FastTold struct {
	At    time.Time `json:"at"`
	Bytes int64     `json:"bytes,omitempty"`
	Free  int64     `json:"free"`
	Grown int64     `json:"grown,omitempty"`
	Drop  int64     `json:"drop"`
}

// FastLetter — письмо о быстрой убыли за проход: все записи хозяина одним письмом (сценарий 8 противника 10.11).
type FastLetter struct {
	To, Owner string
	Disk      string
	Offline   bool // хозяин не в сети: письмо лиду
	Recs      []Record
	Free      int64
}

// fastDue — пора ли письмо о паре: письма не было, пауза fast_every прошла или рост эпизода удвоился с прошлого письма —
// рост записи с него не меньше Grown или убыль свободного не меньше Drop (сценарий 2: +5 ГБ, через 10 мин ещё
// +100 ГБ). Удвоение, а не «ещё fast»: обход по тревоге сам требует убыли fast, и ровный рост писал бы на каждый обход
// (проверка 10.11 12:09: 31 письмо за час при 2,5 ГБ/мин).
func (c *Config) fastDue(prev FastTold, ok bool, r *Record, now time.Time) bool {
	if !ok || now.Sub(prev.At) >= c.FastEvery.D() {
		return true
	}
	// У убыли без записи Bytes 0, а Grown — её Delta: удвоение роста не срабатывает, только убыли.
	if r.Bytes-prev.Bytes >= prev.Grown {
		return true
	}
	return prev.Free-r.Free >= prev.Drop
}

// told — отметка письма о паре (FastLetters уже снял отметки старше fast_every): первое письмо эпизода начинает рост
// с находки, а убыль — с порога fast (Delta убыли без виновника — за окно, с ростом виновника внутри, сценарий 2),
// ранний повтор копит только прирост (очистка между письмами не уводит их в минус — перепроверка 10.11 12:20: письмо
// на каждом обходе); убыль поэтому не меньше fast. У письма без виновника Bytes 0: удвоение роста не сработает.
func (c *Config) told(prev FastTold, ok bool, r *Record, now time.Time) FastTold {
	t := FastTold{At: now, Bytes: r.Bytes, Free: r.Free}
	if !ok {
		t.Grown, t.Drop = r.Delta, int64(c.Fast)
		return t
	}
	t.Grown = prev.Grown + max(0, r.Bytes-prev.Bytes)
	t.Drop = prev.Drop + max(0, prev.Free-r.Free)
	return t
}

// letterKey — пара письма о fast-находке: хозяин (нет — лид) и запись.
func (c *Config) letterKey(r *Record) string {
	owner := r.Owner
	if owner == "" {
		owner = c.Lead
	}
	if r.Disk == "" || r.Disk == "/home" {
		return owner + " " + r.Path
	}
	return r.Disk + " " + owner + " " + r.Path
}

// fastLetterDue — пора ли письмо о fast-находке r с уже определённым хозяином (Pass: предел журнала не держит её).
func (s *State) fastLetterDue(c *Config, now time.Time, r *Record) bool {
	prev, ok := s.Letters[c.letterKey(r)]
	return c.fastDue(prev, ok, r, now)
}

// FastLetters — письма о fast-находках прохода: одно на хозяина; пара в паузе — только журнал. Хозяин не в сети или
// его нет — письмо лиду. Отметки — сразу: находка прохода повтора не получит.
func (s *State) FastLetters(c *Config, now time.Time, recs []Record, alive func(string) bool) []FastLetter {
	if s.Letters == nil {
		s.Letters = map[string]FastTold{}
	}
	maps.DeleteFunc(s.Letters, func(_ string, t FastTold) bool { return now.Sub(t.At) >= c.FastEvery.D() })
	byOwner := map[string]*FastLetter{}
	var order []string
	for i := range recs {
		r := &recs[i]
		if r.Kind != KindFast {
			continue
		}
		owner := r.Owner
		if owner == "" {
			owner = c.Lead
		}
		key := c.letterKey(r)
		prev, ok := s.Letters[key]
		if !c.fastDue(prev, ok, r, now) {
			continue
		}
		s.Letters[key] = c.told(prev, ok, r, now)
		letterKey := r.Disk + " " + owner
		l := byOwner[letterKey]
		if l == nil {
			l = &FastLetter{Owner: owner, To: owner, Disk: r.Disk}
			if owner != c.Lead && !alive(owner) {
				l.To, l.Offline = c.Lead, true
			}
			byOwner[letterKey] = l
			order = append(order, letterKey)
		}
		l.Recs = append(l.Recs, *r)
		l.Free = r.Free
	}
	out := make([]FastLetter, 0, len(order))
	for _, o := range order {
		out = append(out, *byOwner[o])
	}
	return out
}

// Text — письмо: свободное место сейчас, записи с ростом и сумма; убыль без виновной записи — без выдуманной записи.
func (l *FastLetter) Text(c *Config, home string) string {
	diskName := l.Disk
	if diskName == "" {
		diskName = "/home"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "aguard disk: место на %s тает быстро — свободно %s (free_min %s).", diskName, policy.HumanBytes(l.Free),
		policy.HumanBytes(int64(c.FreeMin)))
	if l.Offline {
		fmt.Fprintf(&b, " Хозяин %s не в сети — пишу лиду.", l.Owner)
	}
	var sum int64
	var grown []*Record
	for i := range l.Recs {
		r := &l.Recs[i]
		if r.Path == "" {
			fmt.Fprintf(&b, "\nСвободное место убыло на %s с %s, виновника обход не нашёл: ни одна запись так не выросла.",
				policy.HumanBytes(r.Delta), r.Since.Local().Format("15:04"))
			continue
		}
		sum += r.Delta
		grown = append(grown, r)
	}
	if len(grown) > 0 {
		var encoded int64
		for _, r := range grown {
			encoded += r.EncodedBytes
		}
		fmt.Fprintf(&b, "\nЗаписи %s выросли с прошлого обхода на %s (%d):", l.Owner, FormatBytes(sum, encoded), len(grown))
		for _, r := range grown {
			fmt.Fprintf(&b, "\n- %s: +%s с %s, теперь %s", short(r.Path, home), FormatBytes(r.Delta, r.EncodedBytes),
				r.Since.Local().Format("15:04"), FormatBytes(r.Bytes, r.EncodedBytes))
		}
	}
	fmt.Fprintf(&b, "\nО той же записи — не чаще %s, раньше — если её рост удвоится или место убудет ещё на %s.",
		policy.HumanAge(c.FastEvery.D()), policy.HumanBytes(int64(c.Fast)))
	return b.String()
}

// Классы тикетов несрочных находок: slug — disk-<вид>, номер — как у io.
const (
	TicketGrew       = "disk-grew"
	TicketStale      = "disk-stale"
	TicketTrace      = "disk-trace"
	TicketTraceAlert = "disk-trace-alert"
)

// TicketClass — класс тикета находки; "" — не в тикет (fast — письмом, малый нетикетный след — журнал).
func (c *Config) TicketClass(r *Record) string {
	switch r.Kind {
	case KindGrew:
		return TicketGrew
	case KindStale:
		return TicketStale
	case KindTrace:
		if (r.Trace != nil && worktreeTicket(r.Trace)) || r.Bytes >= int64(c.TraceMin) {
			return TicketTrace
		}
	}
	return ""
}

// TicketRetry — тикет не завёлся (tk упал) — находки ждут и повтор через столько.
const TicketRetry = time.Hour

// TicketState — tickets.json: находки, ждущие тикета, и когда класс хозяина можно снова. Свой файл, сохраняется сразу
// после тикетов: обход бывает брошен остановкой демона, а заметка уже записана.
type TicketState struct {
	Next            map[string]time.Time `json:"next"`                        // класс и хозяин -> не раньше
	Pending         map[string][]Record  `json:"pending,omitempty"`           // класс и хозяин -> находки до тикета
	TraceTickets    map[string]bool      `json:"trace_tickets,omitempty"`     // путь -> тикет уже записан за эту жизнь следа
	TraceTicketBorn map[string]time.Time `json:"trace_ticket_born,omitempty"` // Born следа при отправке; отсутствует у старых отметок
	TraceLogNext    map[string]time.Time `json:"trace_log_next,omitempty"`    // хозяин -> следующий log «завёл бы»
}

// TicketBatch — находки одного класса и хозяина: в один тикет или одну заметку.
type TicketBatch struct {
	Class, Owner string
	Recs         []Record
	// Settled — stale без изменений, разобранные в закрытом прежнем тикете (Fresh): в новом тикете отдельным списком,
	// чтобы следующий повтор нашёл их и в нём, а не только в самом первом тикете класса.
	Settled []Record
}

func ticketKey(class, owner string) string { return class + " " + owner }

// LoadTickets — состояние тикетов; файла нет — пусто.
func LoadTickets(path string) (*TicketState, error) {
	t := &TicketState{}
	b, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("тикеты disk: %w", err)
	}
	if err == nil {
		if err := json.Unmarshal(b, t); err != nil {
			return nil, fmt.Errorf("тикеты disk %s: %w", path, err)
		}
	}
	if t.Next == nil {
		t.Next = map[string]time.Time{}
	}
	if t.Pending == nil {
		t.Pending = map[string][]Record{}
	}
	if t.TraceTickets == nil {
		t.TraceTickets = map[string]bool{}
	}
	if t.TraceTicketBorn == nil {
		t.TraceTicketBorn = map[string]time.Time{}
	}
	if t.TraceLogNext == nil {
		t.TraceLogNext = map[string]time.Time{}
	}
	// Свести прежнюю alert-очередь к общему ключу disk-trace и сохранить более поздний due.
	for _, key := range slices.Sorted(maps.Keys(t.Pending)) {
		recs := t.Pending[key]
		class, owner, _ := strings.Cut(key, " ")
		if class != TicketTraceAlert {
			continue
		}
		newKey := ticketKey(TicketTrace, owner)
		t.Pending[newKey] = append(t.Pending[newKey], recs...)
		delete(t.Pending, key)
	}
	for _, key := range slices.Sorted(maps.Keys(t.Next)) {
		class, owner, _ := strings.Cut(key, " ")
		if class != TicketTraceAlert {
			continue
		}
		newKey := ticketKey(TicketTrace, owner)
		if next := t.Next[key]; next.After(t.Next[newKey]) {
			t.Next[newKey] = next
		}
		delete(t.Next, key)
	}
	return t, nil
}

// Save пишет состояние атомарно.
func (t *TicketState) Save(path string) error {
	b, err := json.Marshal(t)
	if err != nil {
		return fmt.Errorf("тикеты disk: %w", err)
	}
	if err := record.WriteFileAtomic(path, b, 0o600); err != nil {
		return fmt.Errorf("тикеты disk: %w", err)
	}
	return nil
}

// Add — находки прохода в ожидание по классу и хозяину; та же находка о том же пути заменяет прежнюю. true — что-то
// добавилось.
func (t *TicketState) Add(c *Config, recs []Record) bool {
	if t.Pending == nil {
		t.Pending = map[string][]Record{}
	}
	if t.TraceTickets == nil {
		t.TraceTickets = map[string]bool{}
	}
	added := false
	for i := range recs {
		r := recs[i]
		class := c.TicketClass(&r)
		if class == "" {
			continue
		}
		if r.Kind == KindTrace && r.Trace != nil && worktreeTicket(r.Trace) && t.TraceTicketSent(r.Path, r.Trace.Born) {
			continue
		}
		class = canonicalTicketClass(class)
		owner := r.Owner
		if owner == "" {
			owner = c.Lead
		}
		key := ticketKey(class, owner)
		pending := t.Pending[key][:0]
		for j := range t.Pending[key] {
			if p := &t.Pending[key][j]; p.Kind != r.Kind || p.Path != r.Path {
				pending = append(pending, *p)
			}
		}
		t.Pending[key] = append(pending, r)
		added = true
	}
	return added
}

// TraceTicketSent treats a mark without a stored birth time as sent for every birth at that path.
func (t *TicketState) TraceTicketSent(path string, born time.Time) bool {
	if !t.TraceTickets[path] {
		return false
	}
	markedBorn, ok := t.TraceTicketBorn[path]
	return !ok || markedBorn.Equal(born)
}

// TraceWalk — что полный обход этого прохода знает о следах; только по нему сверяются отметки и очередь тикетных
// worktree (Reconcile). Строится после Account из замеров и вердиктов того же прохода и нигде не хранится: холодный
// старт, проход без обхода и неполный список записей дают nil — неизвестное не считается исчезнувшим.
type TraceWalk struct {
	Current map[string]Trace // следы после Account: ровно следы этого обхода
	Unknown map[string]bool  // записи без достоверного замера или вердикта: не прочиталось, graft не ответил или промолчал
}

// KnownTraces — что знает обход: current — следы после Account, usage — замеры, f — вердикты graft. Не узнали, какие
// записи — worktree, — nil: любой worktree мог выпасть из следов.
func KnownTraces(current map[string]Trace, usage map[string]Usage, f *Facts) *TraceWalk {
	if f == nil || f.Partial {
		return nil
	}
	return &TraceWalk{Current: maps.Clone(current), Unknown: unknownPaths(usage, f)}
}

// UnknownTo — каких записей обход не знает: список записей неполон (listed = false) или не узнали, какие записи —
// worktree, — никаких; иначе — записи без достоверного замера или вердикта. Их следы не исчезают (Account) и не
// сверяются (Reconcile).
func UnknownTo(listed bool, usage map[string]Usage, f *Facts) func(path string) bool {
	if !listed || f == nil || f.Partial {
		return func(string) bool { return true }
	}
	unknown := unknownPaths(usage, f)
	return func(path string) bool { return unknown[path] }
}

// unknownPaths — записи без достоверного замера или вердикта: не прочиталось, graft не ответил или ответил без строки
// об этом worktree; хозяева s/<N> не прочитаны — и все они.
func unknownPaths(usage map[string]Usage, f *Facts) map[string]bool {
	unknown := map[string]bool{}
	for path, u := range usage {
		if u.Unread > 0 || u.Err != nil || f.Owned == nil && isNumbered(path) {
			unknown[path] = true
		}
	}
	for path, v := range f.Verdicts {
		if v.Word == NoVerdict {
			unknown[path] = true
		}
	}
	for path := range f.Unjudged {
		unknown[path] = true
	}
	return unknown
}

// Reconcile — сверка тикетных worktree с обходом w; nil — обхода нет, ничего не трогается. Отметка «тикет ушёл»
// снимается, когда след исчез (его нет среди следов обхода), — тогда возврат пути станет новой находкой; смена
// причины на нетикетную отметку не снимает. Ждущая тикетная находка снимается, когда след исчез или перестал быть
// тикетным: в тикет не уходит устаревшее. Записи о путях из Unknown, прочие находки очереди и паузы Next не
// трогаются. true — что-то снято.
func (t *TicketState) Reconcile(w *TraceWalk) bool {
	if w == nil {
		return false
	}
	changed := false
	for path := range t.TraceTickets {
		if _, ok := w.Current[path]; !ok && !w.Unknown[path] {
			delete(t.TraceTickets, path)
			delete(t.TraceTicketBorn, path)
			changed = true
		}
	}
	for key, pending := range t.Pending {
		kept := make([]Record, 0, len(pending))
		for i := range pending {
			if !w.outdated(&pending[i]) {
				kept = append(kept, pending[i])
			}
		}
		switch {
		case len(kept) == len(pending):
			continue
		case len(kept) == 0:
			delete(t.Pending, key)
		default:
			t.Pending[key] = kept
		}
		changed = true
	}
	return changed
}

// outdated — ждущая тикетная находка, чей след обход видел и он исчез или перестал быть тикетным.
func (w *TraceWalk) outdated(r *Record) bool {
	if r.Kind != KindTrace || r.Trace == nil || !worktreeTicket(r.Trace) || w.Unknown[r.Path] {
		return false
	}
	cur, ok := w.Current[r.Path]
	return !ok || !worktreeTicket(&cur)
}

func canonicalTicketClass(class string) string {
	if class == TicketTraceAlert {
		return TicketTrace
	}
	return class
}

// Due — классы хозяев, кому пора тикет или заметка: есть ждущие находки и прошли сутки с прошлого (сценарий 4: все
// находки — одной заметкой). Порядок — по ключу.
func (t *TicketState) Due(now time.Time) []TicketBatch {
	var out []TicketBatch
	for _, key := range slices.Sorted(maps.Keys(t.Pending)) {
		recs := t.Pending[key]
		if len(recs) == 0 || now.Before(t.Next[key]) {
			continue
		}
		class, owner, _ := strings.Cut(key, " ")
		out = append(out, TicketBatch{Class: class, Owner: owner, Recs: slices.Clone(recs)})
	}
	return out
}

// Done — тикет класса хозяина заведён (ok): ждущие сняты, следующий — через сутки; не заведён — повтор через ticketRetry.
func (t *TicketState) Done(b *TicketBatch, now time.Time, ok bool) {
	key := ticketKey(canonicalTicketClass(b.Class), b.Owner)
	if !ok {
		t.Next[key] = now.Add(TicketRetry)
		return
	}
	remaining := remainingRecords(t.Pending[key], b.Recs)
	if len(remaining) == 0 {
		delete(t.Pending, key)
	} else {
		t.Pending[key] = remaining
	}
	t.Next[key] = now.Add(repeatDaily)
	maps.DeleteFunc(t.Next, func(k string, next time.Time) bool { return now.After(next) && len(t.Pending[k]) == 0 })
}

// Forget removes log-only findings without advancing the shared ticket pause.
func (t *TicketState) Forget(b *TicketBatch) {
	key := ticketKey(canonicalTicketClass(b.Class), b.Owner)
	remaining := remainingRecords(t.Pending[key], b.Recs)
	if len(remaining) == 0 {
		delete(t.Pending, key)
	} else {
		t.Pending[key] = remaining
	}
}

func remainingRecords(pending, sent []Record) []Record {
	remaining := pending[:0]
	for i := range pending {
		remove := false
		for j := range sent {
			if pending[i].Kind == sent[j].Kind && pending[i].Path == sent[j].Path {
				remove = true
				break
			}
		}
		if !remove {
			remaining = append(remaining, pending[i])
		}
	}
	return remaining
}

// ticketWhat — находки класса словами.
var ticketWhat = map[string]string{
	TicketGrew:  "записи на диске выросли за сутки на grow и больше",
	TicketStale: "большие записи лежат без изменений дольше stale — остатки временного?",
	TicketTrace: "следы работы: что работа оставила на диске после себя",
}

// Title — заголовок нового тикета.
func (b *TicketBatch) Title() string {
	switch canonicalTicketClass(b.Class) {
	case TicketGrew:
		return "Рост записей на диске (aguard disk)"
	case TicketStale:
		return "Остатки временного на диске (aguard disk)"
	}
	return "Следы работы на диске (aguard disk)"
}

// RepeatOpensNew — конец приёмки тикетов наблюдателей: тикет закрывается сразу после проверенной правки, без окна
// наблюдения; повтор класса после закрытия даёт новый тикет со ссылкой на закрытый (пользователь 18.11, tl 17c958f7:893).
const RepeatOpensNew = "правка проверена замером — тикет закрывается сразу. Повтор класса после закрытия aguard заводит новый тикет со ссылкой на этот."

// Text — текст нового тикета: что за класс, все находки (путь, размер, с какого времени), приёмка.
func (b *TicketBatch) Text(home, prev, redirect string) string {
	var s strings.Builder
	fmt.Fprintf(&s, "aguard disk: %s, хозяин — %s. Несрочное: письма нет (тикет disk-alert-forecast в aguard); новые находки класса — заметками сюда, не чаще раза в сутки.\n",
		ticketWhat[canonicalTicketClass(b.Class)], b.Owner)
	if redirect != "" {
		fmt.Fprintf(&s, "Папка хозяина не найдена — тикет лиду: %s.\n", redirect)
	}
	if prev != "" {
		fmt.Fprintf(&s, "Прежний тикет класса: %s (закрыт).\n", prev)
	}
	fmt.Fprintf(&s, "\nНаходки (%d):\n", len(b.Recs))
	for i := range b.Recs {
		fmt.Fprintf(&s, "- %s\n", b.Recs[i].What(home))
	}
	if len(b.Settled) > 0 {
		fmt.Fprintf(&s, "\nБез изменений с закрытия %s — разобраны там, не находки (%d):\n", prev, len(b.Settled))
		for i := range b.Settled {
			fmt.Fprintf(&s, "- %s\n", b.Settled[i].What(home))
		}
	}
	s.WriteString("\nПодробнее: aguard disk report -since 168h.\n")
	if canonicalTicketClass(b.Class) == TicketTrace {
		s.WriteString("\nМастеру решить: закоммитить, снять (dev-process, git.md) или graft worktree archive.\n")
	}
	s.WriteString("\n## Приёмка\nКаждая находка разобрана: убрана, нужна (с доводом в журнале) или уборка хозяина исправлена; " + RepeatOpensNew + "\n")
	return s.String()
}

// Note — заметка в открытый тикет: все находки прохода одной строкой.
func (b *TicketBatch) Note(home string) string {
	var s strings.Builder
	fmt.Fprintf(&s, "aguard disk: ещё %d:", len(b.Recs))
	for i := range b.Recs {
		s.WriteString(" ")
		s.WriteString(b.Recs[i].What(home))
		s.WriteString(";")
	}
	return s.String()
}

// Fresh — находки, ещё не разобранные в закрытом прежнем тикете класса (closed — время его закрытия, body — текст до
// строки закрытия): stale, названная в нём и не менявшаяся после закрытия (Since — последнее изменение — раньше
// closed) и названная в нём с тем же временем изменения (staleNamed), разобрана — у stale это «оставляем» с доводом,
// и сутки спустя она не даёт нового тикета; она уходит в
// Settled. Другая запись и изменение после закрытия — новые. grew и trace не отсеиваются: их Since — начало окна роста
// и рождение следа, рост после закрытия по нему не отличить. dropped — пути отсеянных.
func (b *TicketBatch) Fresh(home string, closed time.Time, body string) (TicketBatch, []string) {
	out := TicketBatch{Class: b.Class, Owner: b.Owner}
	var dropped []string
	for i := range b.Recs {
		r := &b.Recs[i]
		path := short(r.Path, home)
		if r.Kind == KindStale && path != "" && r.Since.Before(closed) && staleNamed(body, path, r.Since) {
			dropped = append(dropped, path)
			out.Settled = append(out.Settled, *r)
			continue
		}
		out.Recs = append(out.Recs, *r)
	}
	return out, dropped
}

// staleNamed — stale названа в тексте тикета с тем же временем изменения: « путь (размер) не менялась с <since> …»
// (Record.What), до конца строки или «;» заметки. Время изменения то же — запись не менялась и с разбора, даже если тот
// был раньше закрытия (изменилась, пока тикет был открыт, — время другое, находка новая). Размер не сверяется: его мера
// менялась без изменения записи (07.11 — байты у 10 записей, 18.11 — пометка «без учёта сжатия» у 6) и дала бы дубль.
// Пробел впереди — не суффикс чужого пути.
func staleNamed(body, path string, since time.Time) bool {
	head, changed := " "+path+" (", "не менялась с "+since.Local().Format("02.01 15:04")
	for rest := body; ; {
		i := strings.Index(rest, head)
		if i < 0 {
			return false
		}
		rest = rest[i+len(head):]
		seg := rest
		if j := strings.IndexAny(seg, ";\n"); j >= 0 {
			seg = seg[:j]
		}
		if strings.Contains(seg, changed) {
			return true
		}
	}
}
