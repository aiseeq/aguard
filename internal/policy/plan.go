package policy

import (
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Target — сессия-адресат сводки.
type Target struct {
	Name   string
	Pid    int
	Socket string
	Cwd    string // папка проекта сессии
}

// Key — имя сессии или pid безымянной.
func (t Target) Key() string {
	if t.Name != "" {
		return t.Name
	}
	return "pid " + strconv.Itoa(t.Pid)
}

// WorkerJob — сведения о задании worker, связанные с unit создателя записи.
type WorkerJob struct {
	ID, Master, Cwd string
	Live            bool
}

// Live — что user-часть знает о живых сессиях и заданиях worker.
type Live interface {
	// ByPid — живая сессия с этим pid и временем старта.
	ByPid(pid int, procStart string) (Target, bool)
	// ByName — живая сессия с этим именем.
	ByName(name string) (Target, bool)
	// WorkerByUnit — заказчик и состояние задания по unit создателя записи.
	WorkerByUnit(unit string) (WorkerJob, bool, error)
	// WorkerByPid — отдельный путь для worker-io scope: там нет id задания, и выбор зависит от pid и Born.
	WorkerByPid(pid int, born time.Time) (WorkerJob, bool, error)
	ProcAlive(pid int, procStart string) bool
}

// AlertState — сколько сводок уже ушло о записи и кому последняя.
type AlertState struct {
	Sent          int       `json:"sent"`
	LastTarget    string    `json:"last_target"`
	LastSent      time.Time `json:"last_sent"`
	LastBytes     int64     `json:"last_bytes,omitempty"`
	HeldAtCreator bool      `json:"held_at_creator,omitempty"`
	Successor     int       `json:"successor,omitempty"` // pid преемника создателя, для которого идёт этот счёт
}

// LiveWorkerGrowth — размер должен вырасти в разы, чтобы повтор был полезен.
const LiveWorkerGrowth int64 = 4

// liveWorkerRepeatMin — не будим заказчика чаще раза в час (приёмка тикета).
const liveWorkerRepeatMin = time.Hour

// UserState — состояние эскалации, хранится в ~/.local/state/aguard/tmp/state.json.
type UserState struct {
	Mode   string                 `json:"mode"`
	Alerts map[string]*AlertState `json:"alerts"`
}

// EntryKey — запись определяется путём и временем рождения.
func EntryKey(it *Item) string {
	return it.Entry.Path + "|" + strconv.FormatInt(it.Entry.Born.Unix(), 10)
}

// Relation — почему запись попала именно этому адресату.
type Relation int

// Отношения адресата к записи.
const (
	RelOwn        Relation = iota // создала сама сессия-адресат
	RelFighter                    // создал боец этой сессии
	RelDeadOwner                  // сессия-создатель завершилась без преемника, адресат — ступень выше
	RelIgnored                    // создатель жив, но не убрал за несколько сводок
	RelNonAgent                   // создатель вне сессий Claude
	RelOtherUID                   // другая учётка
	RelNoCreator                  // запись старше сторожа
	RelWorkerLive                 // папку живого задания уберёт worker
)

// DeferredReason — почему строка живого задания не попала в отправляемое письмо.
type DeferredReason int

const (
	DeferredWorkerNoAction DeferredReason = iota + 1
	DeferredWorkerNoRoom
	DeferredWorkerRepeat
)

// Line — строка сводки.
type Line struct {
	Item           Item
	Rel            Relation
	CreatorName    string // имя сессии-создателя (для эскалации)
	WorkerJobID    string // задание worker, пока unit жив
	Sent           int    // сколько сводок о записи уже было
	PreviousBytes  int64  // размер живой папки на прошлом письме
	DeferredReason DeferredReason
}

// Summary — одна сводка одному адресату.
type Summary struct {
	Target         Target
	Lines          []Line
	Unlisted       int
	UnlistedVarTmp int
	Pressure       bool
	Factor         float64
	// NextAt — для отложенной сводки: когда верхней ступени можно повторить
	// (самый ранний срок среди её строк).
	NextAt time.Time
}

type step struct {
	t         Target
	creator   bool
	successor bool // создателя перезапустили: прежних сводок эта беседа не видела
}

type busyNotice struct {
	target Target
	line   Line
	state  *AlertState
}

// ladder — живые ступени для записи: сессия-создатель или её преемник после
// перезапуска, админ её пространства, лид. Не агенты и прочие — сразу лид.
func (c *Config) ladder(it *Item, live Live) (steps []step, creatorName string, creatorAlive bool) {
	seen := map[string]bool{}
	add := func(t Target, creator bool) {
		if seen[t.Key()] {
			return
		}
		seen[t.Key()] = true
		steps = append(steps, step{t: t, creator: creator})
	}
	if it.WorkerMaster != "" {
		creatorName = it.WorkerMaster
		if t, ok := live.ByName(it.WorkerMaster); ok {
			creatorAlive = true
			add(t, true)
		}
		if admin := c.adminFor(it.WorkerCwd); admin != "" {
			if t, ok := live.ByName(admin); ok {
				add(t, false)
			}
		}
		if t, ok := live.ByName(c.Lead); ok {
			add(t, false)
		}
		return steps, creatorName, creatorAlive
	}
	if it.Class == ClassSession || it.Class == ClassFighter {
		s := it.Entry.Owner.Session
		creatorName = s.Name
		successor := false
		t, ok := live.ByPid(s.Pid, s.ProcStart)
		if !ok && s.Name != "" && s.Cwd != "" {
			// беседу перезапустили: хозяин записи — живая сессия с тем же именем и той же папкой проекта
			t, ok = live.ByName(s.Name)
			ok = ok && t.Cwd == s.Cwd
			successor = ok
		}
		if ok {
			creatorAlive = true
			add(t, true)
			steps[0].successor = successor
		}
		if admin := c.adminFor(s.Cwd); admin != "" {
			if t, ok := live.ByName(admin); ok {
				add(t, false)
			}
		}
	}
	if t, ok := live.ByName(c.Lead); ok {
		add(t, false)
	}
	return steps, creatorName, creatorAlive
}

// adminFor — админ пространства по самому длинному подходящему префиксу cwd.
func (c *Config) adminFor(cwd string) string {
	best, name := -1, ""
	for prefix, n := range c.Escalation.Admins {
		if (cwd == prefix || strings.HasPrefix(cwd, prefix+"/")) && len(prefix) > best {
			best, name = len(prefix), n
		}
	}
	return name
}

// Plan раскладывает записи владельцев сверх порога по адресатам с учётом
// эскалации и обновляет счётчики в st. Вызывающий сохраняет st после
// успешной доставки (в observe — сразу: имитация). Убранные записи забывает
// Forget, не Plan: запись ниже порога (давление памяти спало) не убрана.
//
// send — сводки этого прохода. deferred — строки, уже полученные или пока
// не требующие отдельной отправки; счётчики отложенных строк не меняются.
// Строка живой папки, ещё не названная, откладывается с пустым NextAt: без
// действия она отдельным письмом не шлётся. Названная — с NextAt = прошлое
// письмо + час: раньше повтора не будет, а позже — только при росте в 4 раза
// или давлении.
func (c *Config) Plan(now time.Time, groups []Group, live Live, st *UserState, factor float64) (send, deferred []Summary) {
	if st.Alerts == nil {
		st.Alerts = map[string]*AlertState{}
	}
	sendB, deferB := newSummaries(factor), newSummaries(factor)
	var busy []busyNotice
	var items []*Item
	for _, g := range groups {
		for i := range g.Items {
			it := &g.Items[i]
			if it.WorkerLive && !it.IgnoreCreatorLive {
				continue
			}
			items = append(items, it)
		}
	}
	// Unnamed rows get room before repeats so a full summary cannot starve
	// the tail of the candidate list on every pass.
	sort.SliceStable(items, func(i, j int) bool {
		left, right := st.Alerts[EntryKey(items[i])], st.Alerts[EntryKey(items[j])]
		leftSent, rightSent := 0, 0
		if left != nil {
			leftSent = left.Sent
		}
		if right != nil {
			rightSent = right.Sent
		}
		return leftSent < rightSent
	})
	for _, it := range items {
		if notice := c.planItem(now, it, live, st, sendB, deferB); notice != nil {
			busy = append(busy, *notice)
		}
	}
	for i := range busy {
		notice := &busy[i]
		if (notice.line.Item.Busy && hasActionLine(sendB.by[notice.target.Key()])) || notice.state.LastTarget != notice.target.Key() ||
			notice.state.LastSent.IsZero() || now.Sub(notice.state.LastSent) >= c.Escalation.TopRepeat.D() {
			if dst := sendB.by[notice.target.Key()]; dst != nil && len(dst.Lines) >= c.Policy.MaxListed {
				dst.noteUnlisted(notice.line)
				deferB.add(notice.target, notice.line, time.Time{})
				continue
			}
			sendB.add(notice.target, notice.line, time.Time{})
			notice.state.LastTarget, notice.state.LastSent = notice.target.Key(), now
			continue
		}
		deferB.add(notice.target, notice.line, notice.state.LastSent.Add(c.Escalation.TopRepeat.D()))
	}
	c.planWorkerLive(now, groups, live, st, factor, sendB, deferB)
	return sendB.list(now), deferB.list(now)
}

func (c *Config) planItem(now time.Time, it *Item, live Live, st *UserState, sendB, deferB *summaries) *busyNotice {
	key := EntryKey(it)
	steps, cname, calive := c.ladder(it, live)
	if len(steps) == 0 {
		return nil // некому писать: ни создателя, ни лида
	}
	as := st.Alerts[key]
	if as == nil {
		as = &AlertState{}
		st.Alerts[key] = as
	}
	if first := steps[0]; first.successor && as.Successor != first.t.Pid {
		*as = AlertState{Successor: first.t.Pid} // иначе сводки прежней беседе подняли бы запись мимо живого хозяина
	}
	idx := min(as.Sent/c.Escalation.After, len(steps)-1)
	_, _, creatorProcAlive := c.liveHolder(it, live)
	thresholdBlocked := it.ThresholdKnown && !it.HoldsThreshold
	if it.Busy || creatorProcAlive || thresholdBlocked {
		return c.planHeldItem(it, as, steps, cname, calive, creatorProcAlive, thresholdBlocked)
	}
	return c.planUnheldItem(now, it, as, steps, cname, calive, idx, sendB, deferB)
}

// MarkLiveCreators — запись, чей создатель ещё работает, занята им: graft merge в очереди или go test внутри папки
// могут ничего не держать открытым, и поиск держателей по cwd и fd их не видит. Сессию и бойцов отсекает liveHolder.
func (c *Config) MarkLiveCreators(groups []Group, live Live) {
	for gi := range groups {
		for ii := range groups[gi].Items {
			it := &groups[gi].Items[ii]
			if it.Busy {
				continue
			}
			comm, pid, alive := c.liveHolder(it, live)
			if !alive {
				continue
			}
			it.Busy, it.BusyCommand, it.BusyPid = true, comm, pid
		}
	}
}

// liveHolder — живой процесс, которому нужна запись: её создатель или вызвавший его скрипт, если создатель — утилита,
// которая делает папку для вызвавшего. У прочих создателей родитель не в счёт: остаток умершего go под долгим скриптом — утечка.
// Сессия и боец (claude, codex, opencode) не держат: они живут всю работу, и их жизнь о записи ничего не говорит —
// ни в сводке («занята»), ни при подъёме к следующей ступени.
func (c *Config) liveHolder(it *Item, live Live) (comm string, pid int, alive bool) {
	o := it.Entry.Owner
	if it.IgnoreCreatorLive || o == nil {
		return "", 0, false
	}
	holds := func(pid int, comm, start string) bool {
		return (o.Session == nil || pid != o.Session.Pid) && !slices.Contains(c.Fighters, comm) && live.ProcAlive(pid, start)
	}
	if holds(o.Proc.Pid, o.Proc.Comm, o.Proc.Start) {
		return o.Proc.Comm, o.Proc.Pid, true
	}
	if (o.Proc.Comm == "mktemp" || o.Proc.Comm == "mkdir") && len(o.Chain) > 0 {
		if caller := o.Chain[0]; holds(caller.Pid, caller.Comm, caller.Start) {
			return caller.Comm, caller.Pid, true
		}
	}
	return "", 0, false
}

func (c *Config) planHeldItem(it *Item, as *AlertState, steps []step, cname string,
	calive bool, creatorProcAlive, thresholdBlocked bool) *busyNotice {
	if (creatorProcAlive || thresholdBlocked) && steps[0].creator {
		as.HeldAtCreator = true
	}
	s := steps[0] // занятая запись остаётся у создателя или первой ступени после него
	line := Line{Item: *it, Rel: relation(it, s, calive), CreatorName: cname, Sent: as.Sent}
	return &busyNotice{target: s.t, line: line, state: as}
}

func (c *Config) planUnheldItem(now time.Time, it *Item, as *AlertState, steps []step, cname string,
	calive bool, idx int, sendB, deferB *summaries) *busyNotice {
	s := steps[idx]
	// Запись, которую раньше удерживали у создателя, начинает эскалацию
	// со следующей ступени после того, как блокировка снята.
	if as.HeldAtCreator && as.Sent == 0 && as.LastTarget == steps[0].t.Key() && len(steps) > 1 {
		idx = 1
		as.Sent = c.Escalation.After
		s = steps[idx]
	}
	as.HeldAtCreator = false
	line := Line{Item: *it, Rel: relation(it, s, calive), CreatorName: cname, Sent: as.Sent}
	if idx == len(steps)-1 && as.Sent >= c.Escalation.After && as.LastTarget == s.t.Key() &&
		now.Sub(as.LastSent) < c.Escalation.TopRepeat.D() {
		deferB.add(s.t, line, as.LastSent.Add(c.Escalation.TopRepeat.D())) // верхняя ступень уже знает
		return nil
	}
	if dst := sendB.by[s.t.Key()]; dst != nil && len(dst.Lines) >= c.Policy.MaxListed {
		dst.noteUnlisted(line)
		deferB.add(s.t, line, time.Time{})
		return nil
	}
	sendB.add(s.t, line, time.Time{})
	as.Sent++
	as.LastTarget = s.t.Key()
	as.LastSent = now
	return nil
}

// planWorkerLive — второй цикл видит уже собранные сводки со строками-действиями.
func (c *Config) planWorkerLive(now time.Time, groups []Group, live Live, st *UserState, factor float64,
	sendB, deferB *summaries) {
	for _, g := range groups {
		for i := range g.Items {
			it := &g.Items[i]
			if !it.WorkerLive || it.IgnoreCreatorLive {
				continue
			}
			key := EntryKey(it)
			as := st.Alerts[key]
			if as == nil {
				as = &AlertState{}
				st.Alerts[key] = as
			}
			reason := DeferredWorkerRepeat
			if as.LastSent.IsZero() {
				reason = DeferredWorkerNoAction
			}
			line := Line{Item: *it, Rel: RelWorkerLive, CreatorName: it.WorkerMaster,
				WorkerJobID: it.WorkerJobID, Sent: as.Sent, DeferredReason: reason}
			if !as.LastSent.IsZero() {
				line.PreviousBytes = as.LastBytes
			}
			t, ok := live.ByName(it.WorkerMaster)
			if !ok {
				continue
			}
			dst := sendB.by[t.Key()]
			if dst != nil && len(dst.Lines) >= c.Policy.MaxListed {
				dst.noteUnlisted(line)
				line.DeferredReason = DeferredWorkerNoRoom
				deferB.add(t, line, liveWorkerNextAt(as))
				continue
			}
			if !as.LastSent.IsZero() && as.LastBytes == 0 {
				as.LastBytes = it.Entry.Bytes
				deferB.add(t, line, liveWorkerNextAt(as))
				continue
			}
			if as.LastSent.IsZero() {
				if factor < 1 || hasActionLine(dst) {
					sendB.add(t, line, time.Time{})
					as.LastTarget, as.LastSent, as.LastBytes = t.Key(), now, it.Entry.Bytes
				} else {
					deferB.add(t, line, time.Time{})
				}
				continue
			}
			if now.Sub(as.LastSent) < liveWorkerRepeatMin ||
				(factor >= 1 && it.Entry.Bytes < as.LastBytes*LiveWorkerGrowth) {
				deferB.add(t, line, liveWorkerNextAt(as)) // срок — нижняя граница, не расписание
				continue
			}
			line.PreviousBytes = as.LastBytes
			sendB.add(t, line, time.Time{})
			as.LastTarget, as.LastSent, as.LastBytes = t.Key(), now, it.Entry.Bytes
		}
	}
}

func liveWorkerNextAt(as *AlertState) time.Time {
	if as.LastSent.IsZero() {
		return time.Time{}
	}
	return as.LastSent.Add(liveWorkerRepeatMin)
}

func hasActionLine(s *Summary) bool {
	if s == nil {
		return false
	}
	for i := range s.Lines {
		if s.Lines[i].Rel != RelWorkerLive && !s.Lines[i].Item.Busy {
			return true
		}
	}
	return false
}

// Forget забывает эскалацию записей, которых больше нет в /tmp (items — все
// живые записи прохода, не только сверх порога). Раньше забывалась и запись,
// просто не прошедшая порог: 27.10 02:41–02:56 давление памяти то включало
// множитель ×0.5, то снимало, и те же 4 записи уходили лиду и git-admin
// каждым проходом под давлением как новые, мимо top_repeat.
func (st *UserState) Forget(items []Item) {
	keep := make(map[string]bool, len(items))
	for i := range items {
		keep[EntryKey(&items[i])] = true
	}
	for k := range st.Alerts {
		if !keep[k] {
			delete(st.Alerts, k)
		}
	}
}

// summaries — сводки по адресатам в порядке появления.
type summaries struct {
	factor float64
	by     map[string]*Summary
	order  []string
}

func newSummaries(factor float64) *summaries {
	return &summaries{factor: factor, by: map[string]*Summary{}}
}

func (b *summaries) add(t Target, l Line, next time.Time) {
	s := b.by[t.Key()]
	if s == nil {
		s = &Summary{Target: t, Pressure: b.factor < 1, Factor: b.factor}
		b.by[t.Key()] = s
		b.order = append(b.order, t.Key())
	}
	s.Lines = append(s.Lines, l)
	if !next.IsZero() && (s.NextAt.IsZero() || next.Before(s.NextAt)) {
		s.NextAt = next
	}
}

func (s *Summary) noteUnlisted(line Line) {
	s.Unlisted++
	if line.Item.DiskBacked {
		s.UnlistedVarTmp++
	}
}

func (b *summaries) list(now time.Time) []Summary {
	out := make([]Summary, 0, len(b.order))
	for _, k := range b.order {
		s := b.by[k]
		sort.SliceStable(s.Lines, func(i, j int) bool {
			if s.Lines[i].Rel != s.Lines[j].Rel {
				return s.Lines[i].Rel < s.Lines[j].Rel
			}
			return s.Lines[i].Item.GBMin(now) > s.Lines[j].Item.GBMin(now)
		})
		out = append(out, *s)
	}
	return out
}

// Count — число записей в сводках.
func Count(sums []Summary) int {
	n := 0
	for i := range sums {
		n += len(sums[i].Lines)
	}
	return n
}

func relation(it *Item, s step, creatorAlive bool) Relation {
	worker := it.Class == ClassNonAgent && it.WorkerMaster != "" // боец worker: процесс вне сессий Claude, хозяин — мастер
	switch {
	case it.Class == ClassSession, it.Class == ClassFighter, worker:
		switch {
		case s.creator && it.Class != ClassSession:
			return RelFighter
		case s.creator:
			return RelOwn
		case !creatorAlive:
			return RelDeadOwner
		}
		return RelIgnored
	case it.Class == ClassNonAgent:
		return RelNonAgent
	case it.Class == ClassOtherUID:
		return RelOtherUID
	}
	return RelNoCreator
}
