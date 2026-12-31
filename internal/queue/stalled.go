package queue

import (
	"cmp"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/aiseeq/akit/v2/taskstate"
)

const (
	StatusWorking = "в работе"
	// stallHour — с этого часа раз в день считаются стоящие дела: утром уже видно, чем мастер занялся сегодня.
	stallHour = 10
	// stallDays — столько разных дней работы над другим после последнего шага делают дело стоящим.
	stallDays = 2
	// stallShown — столько дел называет письмо, остальные — числом.
	stallShown = 3
	// stallLetters — столько писем подряд об одном деле без ответа, и о нём узнаёт админ пространства.
	stallLetters = 2
	// stallRetry — через столько повторяется расчёт, если письма ещё не было: стоящих дел нет, письмо не ушло или
	// журналы не прочитались. Чаще незачем: расчёт читает все тикеты проекта.
	stallRetry = time.Hour
)

// Launch — запуск бойца по строке «worker <id>: боец …» в журнале тикета; Ended — первая строка об исходе.
type Launch struct {
	ID        string
	At, Ended time.Time
}

// WorkFile — тикет и всё, что его журналы говорят о ходе работы. Шаг — запись мастера, исход бойца или запись graft
// (коммит, влитие, установка); запуск бойца, записи tk, aguard и чужих сессий — не шаги.
type WorkFile struct {
	Ticket   Ticket
	Steps    []time.Time
	Launches []Launch
	statuses []statusChange
}

type statusChange struct {
	at             time.Time
	status, author string
}

// Work — начатое дело мастера. Since — день, с которого оно стоит; нуль — не стоит.
type Work struct {
	Ticket *Ticket
	Step   time.Time
	Since  time.Time
	Busy   bool // по нему работает боец
}

// WorkCopy — тикет, каким он лежит в одном рабочем дереве: Body — его текст, Journal — текст отдельного журнала, на
// который тикет ссылается, или "".
type WorkCopy struct{ Body, Journal string }

// ReadWork разбирает журналы тикета. main — его вид в основном дереве, branches — в невлитых ветках записей: журнал
// только дописывают, поэтому действует всё, что есть хоть в одном дереве, а статус — из самой поздней записи.
func ReadWork(t Ticket, now time.Time, main WorkCopy, branches ...WorkCopy) WorkFile {
	w := WorkFile{Ticket: t, Steps: headingSteps(main.Journal, now)}
	for _, c := range branches {
		w.Steps = append(w.Steps, headingSteps(c.Journal, now)...)
	}
	records, unmerged := workRecords(main, branches)
	lastUnmerged := false // последний статус поставлен в ветке: tk ls читает основное дерево и его не видел
	for _, r := range records {
		at, err := time.ParseInLocation("2006-01-02 15:04", r.Stamp, now.Location())
		if err != nil || at.After(now) {
			continue
		}
		author, session, text := recordAuthor(r)
		if taskstate.ValidStatus(r.Status) {
			w.statuses = append(w.statuses, statusChange{at: at, status: r.Status, author: author})
			lastUnmerged = unmerged[r.Line]
		}
		if author == "worker" {
			if w.workerRecord(text, at) {
				w.Steps = append(w.Steps, at)
			}
			continue
		}
		if r.Status == "разблокирован" { // tk пишет сам, когда закрылся другой тикет
			continue
		}
		if author == t.Master || session == t.Master || author == "graft" || workerWrote(t, author) {
			w.Steps = append(w.Steps, at)
		}
	}
	if lastUnmerged {
		last := w.statuses[len(w.statuses)-1]
		w.Ticket.Status, w.Ticket.Executor = last.status, last.author
	}
	slices.SortFunc(w.Steps, time.Time.Compare)
	return w
}

// workRecords — записи журнала из всех деревьев по времени; unmerged — строки, которых в основном дереве ещё нет. Без
// них порядок записей остаётся таким, как в тикете.
func workRecords(main WorkCopy, branches []WorkCopy) (records []taskstate.JournalRecord, unmerged map[string]bool) {
	records = taskstate.JournalRecords(main.Body)
	known := map[string]bool{}
	for _, r := range records {
		known[r.Line] = true
	}
	unmerged = map[string]bool{}
	for _, c := range branches {
		for _, r := range taskstate.JournalRecords(c.Body) {
			if !known[r.Line] {
				known[r.Line], unmerged[r.Line] = true, true
				records = append(records, r)
			}
		}
	}
	if len(unmerged) > 0 {
		slices.SortStableFunc(records, func(a, b taskstate.JournalRecord) int { return cmp.Compare(a.Stamp, b.Stamp) })
	}
	return records, unmerged
}

// recordAuthor делит «- <время> <статус> — <автор> (session <сессия>): <текст>».
func recordAuthor(r taskstate.JournalRecord) (author, session, text string) {
	_, rest, ok := strings.Cut(r.Line, " — ")
	if !ok {
		return "", "", ""
	}
	end := len(rest)
	for _, sep := range []string{":", " "} {
		if i := strings.Index(rest, sep); i >= 0 {
			end = min(end, i)
		}
	}
	author, rest = rest[:end], rest[end:]
	if after, ok := strings.CutPrefix(rest, " (session "); ok {
		session, rest, _ = strings.Cut(after, ")")
	}
	return author, session, strings.TrimSpace(strings.TrimPrefix(rest, ":"))
}

var workerRecordForm = regexp.MustCompile(`^worker (\d{4}-\d{4}-\S+): (.*)$`)

// workerRecord учитывает строку worker о бойце; true — это исход, то есть шаг.
func (w *WorkFile) workerRecord(text string, at time.Time) bool {
	m := workerRecordForm.FindStringSubmatch(text)
	if m == nil {
		return false
	}
	if strings.HasPrefix(m[2], "боец ") || strings.HasPrefix(m[2], "продолжение, раунд") {
		w.Launches = append(w.Launches, Launch{ID: m[1], At: at})
		return false
	}
	for i := range w.Launches {
		if l := &w.Launches[i]; l.ID == m[1] && l.Ended.IsZero() {
			l.Ended = at
		}
	}
	return true
}

// headingTime — время в конце заголовка записи отдельного журнала: «### Правила: исходы (27.12 13:51)».
var headingTime = regexp.MustCompile(`(\d{1,2})\.(\d{2})(?:\.\d{2,4})?,? (\d{1,2}):(\d{2})(?: CES?T)?\)*\s*$`)

func headingSteps(journal string, now time.Time) []time.Time {
	var out []time.Time
	for line, code := range taskstate.Lines(journal) {
		if code || !strings.HasPrefix(line, "#") {
			continue
		}
		m := headingTime.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		var n [4]int
		for i := range n {
			for _, digit := range m[i+1] {
				n[i] = n[i]*10 + int(digit-'0')
			}
		}
		at := time.Date(now.Year(), time.Month(n[1]), n[0], n[2], n[3], 0, 0, now.Location())
		if at.After(now.AddDate(0, 0, 1)) { // года в заголовке нет: декабрьская запись в январе — прошлогодняя
			at = time.Date(now.Year()-1, time.Month(n[1]), n[0], n[2], n[3], 0, 0, now.Location())
		}
		if !at.After(now) {
			out = append(out, at)
		}
	}
	return out
}

// Until — тот же тикет, каким его журналы были к моменту at.
func (w *WorkFile) Until(at time.Time) WorkFile {
	out := WorkFile{Ticket: w.Ticket}
	out.Ticket.Status, out.Ticket.Executor = "", ""
	for _, s := range w.statuses {
		if !s.at.After(at) {
			out.statuses = append(out.statuses, s)
			out.Ticket.Status, out.Ticket.Executor = s.status, s.author
		}
	}
	for _, step := range w.Steps {
		if !step.After(at) {
			out.Steps = append(out.Steps, step)
		}
	}
	for _, l := range w.Launches {
		if l.At.After(at) {
			continue
		}
		if l.Ended.After(at) {
			l.Ended = time.Time{}
		}
		out.Launches = append(out.Launches, l)
	}
	return out
}

// Running — по журналу боец запущен и исхода ещё нет.
func (w *WorkFile) Running() bool {
	return slices.ContainsFunc(w.Launches, func(l Launch) bool { return l.Ended.IsZero() })
}

// LiveIn — по тикету работает один из живых бойцов мастера.
func (w *WorkFile) LiveIn(jobs []WorkerJob) bool {
	return slices.ContainsFunc(jobs, func(j WorkerJob) bool {
		return j.Master == w.Ticket.Master && workerTaskOf(w.Ticket, j.Task) ||
			slices.ContainsFunc(w.Launches, func(l Launch) bool { return l.ID == j.ID })
	})
}

// started — дело в работе, и ведёт его мастер проекта.
func started(t Ticket) bool {
	return t.Status == StatusWorking && t.Master != "" && t.Executor == t.Master && !t.External
}

// Works — начатые дела одного проекта; files — все его тикеты: шаги по другим показывают, что мастер работал.
func Works(files []WorkFile, busy func(*WorkFile) bool) []Work {
	const several = "\x00"
	days := map[time.Time]string{} // день → тикет, по которому были шаги; несколько тикетов — several
	for i := range files {
		for _, step := range files[i].Steps {
			day, key := dayOf(step), files[i].Ticket.Key
			if was, ok := days[day]; ok && was != key {
				key = several
			}
			days[day] = key
		}
	}
	order := slices.SortedFunc(maps.Keys(days), time.Time.Compare)
	var out []Work
	for i := range files {
		f := &files[i]
		if !started(f.Ticket) {
			continue
		}
		w := Work{Ticket: &f.Ticket, Step: f.Ticket.Created, Busy: busy(f)}
		if n := len(f.Steps); n > 0 {
			w.Step = f.Steps[n-1]
		}
		w.Since = stalledSince(order, days, f.Ticket.Key, w.Step)
		out = append(out, w)
	}
	return out
}

func dayOf(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, t.Location())
}

// stalledSince — stallDays-й день работы над другими тикетами после дня последнего шага; нуль — столько не набралось.
// Дни без шагов по проекту (выходные, пауза, сброс лимита) в order не попадают и счёт не двигают.
func stalledSince(order []time.Time, days map[time.Time]string, key string, step time.Time) time.Time {
	n, last := 0, dayOf(step)
	for _, day := range order {
		if !day.After(last) || days[day] == key {
			continue
		}
		if n++; n == stallDays {
			return day
		}
	}
	return time.Time{}
}

// stallMark — письма об одном деле: Letters — сколько подряд его назвали, Step — его последний шаг тогда.
type stallMark struct {
	Letters int       `json:"letters"`
	Step    time.Time `json:"step"`
	Admin   time.Time `json:"admin,omitzero"` // строка админу ушла
}

// stallState — письма мастеру о стоящих делах: Day — день последнего письма, оно в день одно.
type stallState struct {
	Day   string               `json:"day,omitempty"`
	Tried time.Time            `json:"tried,omitzero"` // последний расчёт: пока письма не было, следующий — через stallRetry
	Named map[string]stallMark `json:"named,omitempty"`
}

// stallNotices — письмо раз в день: какие начатые дела стоят, пока мастер занят другим (long-work-letter-1229).
// Заморозка проекта письму не мешает: она запрещает работу без мастера, а письмо идёт только живому.
func (s *State) stallNotices(ts []Ticket, v View) []Notice {
	if v.Works == nil || v.Passes == nil || v.Now.Hour() < stallHour {
		return nil
	}
	today := v.Now.Format(time.DateOnly)
	byMaster := map[string][]Ticket{}
	for i := range ts {
		if t := ts[i]; started(t) && s.Stalls[t.Master].Day != today && v.Passes(t) {
			byMaster[t.Master] = append(byMaster[t.Master], t)
		}
	}
	var out []Notice
	for _, master := range slices.Sorted(maps.Keys(byMaster)) {
		st := s.Stalls[master]
		if !alive(v, master) || pausedMaster(v, master) || v.masterRestarting(master) || v.Now.Sub(st.Tried) < stallRetry {
			continue
		}
		st.Tried = v.Now
		s.Stalls[master] = st
		works, ok := v.Works(master, byMaster[master])
		if !ok {
			continue
		}
		s.dropAnswered(master, ts, works)
		out = append(out, s.masterStalls(master, works, v)...)
	}
	return out
}

// dropAnswered забывает названные дела, по которым мастер ответил: шаг, wait, release или закрытие.
func (s *State) dropAnswered(master string, ts []Ticket, works []Work) {
	named := s.Stalls[master].Named
	open := map[string]bool{}
	for i := range ts {
		open[ts[i].Key] = started(ts[i])
	}
	for key, m := range named {
		moved := slices.ContainsFunc(works, func(w Work) bool { return w.Ticket.Key == key && w.Step.After(m.Step) })
		if !open[key] || moved {
			delete(named, key)
		}
	}
}

func (s *State) masterStalls(master string, works []Work, v View) []Notice {
	named := s.Stalls[master].Named
	var out []Notice
	all := stalledInOrder(works, named)
	for _, w := range all {
		if m := named[w.Ticket.Key]; m.Letters >= stallLetters && m.Admin.IsZero() {
			out = append(out, stallAdminNotice(w, v)...)
		}
	}
	if len(all) == 0 {
		return out
	}
	shown := all[:min(len(all), stallShown)]
	n := notice(*shown[0].Ticket, v, KindStalled, master, stallLine(shown, len(all)-len(shown)))
	n.Master, n.Stalled = master, shown
	return append(out, n)
}

// stalledInOrder — порядок письма. Названное stallLetters раз уступает место остальным того же приоритета: о нём знает админ.
func stalledInOrder(works []Work, named map[string]stallMark) []Work {
	var out []Work
	for _, w := range works {
		if !w.Since.IsZero() && !w.Busy {
			out = append(out, w)
		}
	}
	arch := func(w Work) int {
		if w.Ticket.Diff == "ARCH" {
			return 0
		}
		return 1
	}
	told := func(w Work) int {
		if named[w.Ticket.Key].Letters >= stallLetters {
			return 1
		}
		return 0
	}
	slices.SortFunc(out, func(a, b Work) int {
		return cmp.Or(
			cmp.Compare(prioRank(a.Ticket.Prio), prioRank(b.Ticket.Prio)),
			cmp.Compare(told(a), told(b)),
			cmp.Compare(arch(a), arch(b)),
			b.Since.Compare(a.Since),
			b.Step.Compare(a.Step),
			cmp.Compare(a.Ticket.Key, b.Ticket.Key),
		)
	})
	return out
}

func prioRank(prio string) int {
	order := []string{"CRIT", "HIGH", "MED", "LOW"}
	if i := slices.Index(order, NormPrio(prio)); i >= 0 {
		return i
	}
	return len(order)
}

func stallLine(shown []Work, rest int) string {
	var b strings.Builder
	b.WriteString("aguard: начатые дела стоят, пока вы заняты другим. По каждому — одно из трёх: сделать шаг; ждёт внешнего — tk wait <тикет> --until '<срок>: <чего>'; никто не ведёт — tk release <тикет>, он вернётся в очередь.")
	for i, w := range shown {
		t := w.Ticket
		fmt.Fprintf(&b, "\n%d. %s/%s (%s %s) — %s; последний шаг %s", i+1, t.Project, t.Slug, t.Prio, t.Diff, t.Title, w.Step.Format("02.01 15:04"))
		if t.Journal {
			b.WriteString("; журнальный: вместо release — tk wait со сроком, иначе его не покажет и tk next")
		}
	}
	if rest > 0 {
		fmt.Fprintf(&b, "\nСтоят ещё: %d.", rest)
	}
	return b.String()
}

func stallAdminNotice(w Work, v View) []Notice {
	t := w.Ticket
	to := liveRecipient(v, t.Admin, v.Lead, t.Master)
	if to == "" {
		return nil
	}
	line := fmt.Sprintf("aguard: начатое дело %s/%s стоит, последний шаг %s; %s не ответил на %d письма подряд: ни шага, ни tk wait, ни tk release",
		t.Project, t.Slug, w.Step.Format("02.01 15:04"), t.Master, stallLetters)
	n := notice(*t, v, KindStalledAdmin, to, line)
	n.Master = t.Master
	return []Notice{n}
}

// confirmStalled отмечает письмо. Недоставленное (режим log) занимает день, но ответа на него не ждут.
func (s *State) confirmStalled(n Notice, v View, sent bool) {
	switch n.Kind {
	case KindStalled:
		st := s.Stalls[n.Master]
		st.Day = v.Now.Format(time.DateOnly)
		if !sent {
			s.Stalls[n.Master] = st
			return
		}
		named := map[string]stallMark{}
		for key, m := range st.Named {
			if m.Letters >= stallLetters { // админу строка уже положена, второй не будет
				named[key] = m
			}
		}
		for _, w := range n.Stalled {
			m := st.Named[w.Ticket.Key]
			named[w.Ticket.Key] = stallMark{Letters: m.Letters + 1, Step: w.Step, Admin: m.Admin}
		}
		st.Named = named
		s.Stalls[n.Master] = st
	case KindStalledAdmin:
		if m, ok := s.Stalls[n.Master].Named[n.Key]; ok && sent {
			m.Admin = v.Now
			s.Stalls[n.Master].Named[n.Key] = m
		}
	}
}
