package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/aiseeq/aguard/internal/activity"
	"github.com/aiseeq/aguard/internal/cpuwatch"
	"github.com/aiseeq/aguard/internal/forkguard"
	"github.com/aiseeq/aguard/internal/selinux"
	"github.com/aiseeq/aguard/internal/sigguard"
	"github.com/aiseeq/akit/v2/proc"
	"github.com/aiseeq/akit/v2/secretmask"
	"github.com/aiseeq/akit/v2/session"
)

const (
	selinuxPassEvery    = 10 * time.Minute
	selinuxStoppedGap   = time.Minute // серия остановленной команды закрывается быстро: её процессов больше нет
	selinuxLetterRetry  = 30 * time.Second
	selinuxLetterTries  = 20
	selinuxFighterLimit = time.Minute // на одну попытку worker stop
	selinuxDrainLimit   = 10 * time.Second
	selinuxStopSlack    = 100 * time.Millisecond
)

// selinuxSource — поток журнала: после курсора, а без него — с момента since.
type selinuxSource func(ctx context.Context, cursor string, since time.Time) (io.ReadCloser, error)

// selinuxWatch — наблюдатель отказов SELinux. Одна горутина читает журнал, вторая (run) держит всё состояние; остановки
// и письма идут своими горутинами и возвращают итог в run функцией через results.
type selinuxWatch struct {
	a           *app
	config      func() (selinux.Config, error)
	source      selinuxSource
	finder      *selinux.Finder
	stop        func(selinux.Process) selinux.Report
	stopUnit    func(context.Context, string) error // worker-*-command.scope целиком
	stopFighter func(context.Context, string) error
	alive       func() (map[string]session.Info, error)
	send        func(alive map[string]session.Info, to string, auth bool, msg string) error

	// чтение журнала
	since  time.Time // записи старше не берутся: старт демона или конец режима off
	cursor string
	seqID  string
	seq    uint64

	denials chan selinux.Denial
	results chan func()
	pending int

	cfg      selinux.Config // последний прочитанный конфиг
	series   map[string]*selinuxSeries
	byPID    map[int]*selinuxSeries
	fighters map[string]*selinuxFighter
}

// selinuxSeries — отказы одной команды; где команды нет — одной программы.
type selinuxSeries struct {
	key      string
	first    selinux.Denial
	last     time.Time // время последнего отказа
	seen     time.Time // когда он обработан
	count    int
	origin   selinux.Origin
	job      string
	fighter  string // что сделано с бойцом
	report   *selinux.Report
	stopping bool
	stopEnd  time.Time
	act      bool // режим act на момент начала
	alert    bool // письма включены

	letterAt time.Time // когда письмо должно уйти; ноль — письма не ждут
	sending  bool
	tries    int
}

// selinuxFighter — память о бойце между сериями.
type selinuxFighter struct {
	stopEnd  time.Time // конец его последней команды с отказом
	removing bool
	removed  time.Time // когда снят
}

func (a *app) newSelinuxWatch() *selinuxWatch {
	w := &selinuxWatch{
		a: a,
		config: func() (selinux.Config, error) {
			c, err := a.config()
			return c.Selinux, err
		},
		source: func(ctx context.Context, cursor string, since time.Time) (io.ReadCloser, error) {
			return startJournal(ctx, selinuxJournalArgs(cursor, since)...)
		},
		finder: &selinux.Finder{Root: procRoot, UID: a.uid},
		stopUnit: func(ctx context.Context, unit string) error {
			return a.forkguardExecCommand(ctx, "systemctl", "--user", "kill", "--signal=SIGKILL", unit)
		},
		stopFighter: a.forkguardRunCommand,
		alive:       a.sigguardAlive,
		since:       time.Now(),
		denials:     make(chan selinux.Denial, 256),
		results:     make(chan func()),
		series:      map[string]*selinuxSeries{},
		byPID:       map[int]*selinuxSeries{},
		fighters:    map[string]*selinuxFighter{},
	}
	w.stop = w.finder.Stop
	w.send = func(alive map[string]session.Info, to string, auth bool, msg string) error {
		// Сквозь тишину: команда уже остановлена, без письма агент не знает почему и повторит её.
		return a.sendUrgent(alive, to, auth, "selinux.denied", msg)
	}
	return w
}

// selinuxJournalArgs — отказы ядра (тип аудита 1400). _TRANSPORT ставит journald: подделать такую запись из
// пользовательского процесса нельзя, иначе ею можно было бы останавливать чужие команды.
func selinuxJournalArgs(cursor string, since time.Time) []string {
	args := []string{"_TRANSPORT=audit", "_AUDIT_TYPE=1400", "-f", "-n", "all", "-o", "json", "--output-fields=MESSAGE,_SOURCE_REALTIME_TIMESTAMP"}
	if cursor != "" {
		return append(args, "--after-cursor", cursor)
	}
	return append(args, "--since", "@"+strconv.FormatInt(since.Unix(), 10))
}

func (a *app) selinuxLoop(ctx context.Context) { a.newSelinuxWatch().run(ctx) }

func (w *selinuxWatch) run(ctx context.Context) {
	if cfg, err := w.config(); err == nil {
		w.cfg = cfg
	} else {
		w.cfg = selinux.Config{Mode: selinux.ModeOff} // правила неизвестны: до чтения конфига ничего не делаем
	}
	reading := make(chan struct{})
	go func() {
		defer close(reading)
		w.a.followJournal(ctx, "selinux", func(onRead func()) error { return w.read(ctx, onRead) })
	}()
	w.a.note("selinux", activity.KindPass, "", "", 0, "")
	passAt := time.Now().Add(selinuxPassEvery)
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		timer.Reset(max(0, time.Until(w.next(passAt))))
		select {
		case <-ctx.Done():
			<-reading
			w.finish()
			return
		case d := <-w.denials:
			w.handle(ctx, d)
		case f := <-w.results:
			w.pending--
			f()
		case <-timer.C:
			now := time.Now()
			if !now.Before(passAt) {
				w.a.note("selinux", activity.KindPass, "", "", 0, "")
				passAt = now.Add(selinuxPassEvery)
			}
			w.tick(now)
		}
	}
}

// async выполняет work в своей горутине; возвращённую им функцию исполняет run.
func (w *selinuxWatch) async(work func() func()) {
	w.pending++
	go func() { w.results <- work() }()
}

// read читает один запуск journalctl.
func (w *selinuxWatch) read(ctx context.Context, onRead func()) error {
	cfg, err := w.config()
	if err != nil {
		w.a.warn("selinux", "конфиг", "err", err)
		return nil
	}
	if cfg.Mode == selinux.ModeOff { // включат снова — только с этого момента
		w.since, w.cursor = time.Now(), ""
		return nil
	}
	r, err := w.source(ctx, w.cursor, w.since)
	if err != nil {
		return err
	}
	lines, scanErr := scanJournal(r)
	line := func(text string) bool {
		onRead()
		d, ok := w.parse(text)
		if !ok {
			return true
		}
		select {
		case w.denials <- d:
			return true
		case <-ctx.Done():
			return false
		}
	}
	for {
		select {
		case <-ctx.Done():
			closeErr := r.Close()
			for { // дочитать, чтобы горутина чтения не повисла; при остановке демона отказы не разбираются
				select {
				case <-lines:
				case <-scanErr:
					return closeErr
				}
			}
		case text := <-lines:
			line(text)
		case err := <-scanErr:
			for _, text := range drainSigguardLines(lines) {
				if !line(text) {
					break
				}
			}
			err = errors.Join(cmp.Or(err, io.ErrUnexpectedEOF), r.Close())
			if errors.Is(err, errSigguardCursorSeek) { // курсор не принят: заново с since, прочитанное отсеет parse
				w.cursor = ""
			}
			return err
		}
	}
}

// parse — отказ из строки журнала. Курсор на удалённую запись journalctl не считает ошибкой и отдаёт журнал с
// ближайшего места, поэтому прочитанное отсеивается по номеру записи, а то, что старше старта, — по времени.
func (w *selinuxWatch) parse(text string) (selinux.Denial, bool) {
	var rec struct {
		sigguardRecord
		Source string `json:"_SOURCE_REALTIME_TIMESTAMP"`
		Seq    string `json:"__SEQNUM"`
		SeqID  string `json:"__SEQNUM_ID"`
	}
	if err := json.Unmarshal([]byte(text), &rec); err != nil {
		w.a.warn("selinux", "строка журнала", "err", err)
		return selinux.Denial{}, false
	}
	if seq, err := strconv.ParseUint(rec.Seq, 10, 64); err == nil {
		if rec.SeqID == w.seqID && seq <= w.seq {
			return selinux.Denial{}, false
		}
		w.seqID, w.seq = rec.SeqID, seq
	}
	if rec.Cursor != "" {
		w.cursor = rec.Cursor
	}
	logged, err := journalTimestamp(rec.Realtime)
	if err != nil || logged.Before(w.since) {
		return selinux.Denial{}, false
	}
	d, ok := selinux.Parse(rec.message())
	if !ok {
		return selinux.Denial{}, false
	}
	d.At = logged
	if at, err := journalTimestamp(rec.Source); err == nil {
		d.At = at
	}
	return d, true
}

func (w *selinuxWatch) handle(ctx context.Context, d selinux.Denial) {
	now := time.Now()
	s := w.known(d)
	if s == nil {
		if s = w.open(ctx, d, now); s == nil {
			return
		}
	}
	w.byPID[d.PID] = s
	s.count++
	s.last, s.seen = d.At, now
	w.fighterSeries(ctx, s)
}

// known — серия, к которой относится отказ pid, если его процесс уже разобран.
func (w *selinuxWatch) known(d selinux.Denial) *selinuxSeries {
	s := w.byPID[d.PID]
	p, _, ok := w.finder.At(d.PID, d.At)
	if ok {
		if s != nil && s.origin.Process == p {
			return s
		}
		return nil // новый для нас процесс, в том числе занявший прежний pid
	}
	if s != nil {
		return s
	}
	// Процесса уже нет: отказ, сделанный до конца остановки той же программы, — хвост её серии.
	for _, s := range w.series {
		if s.first.Comm == d.Comm && s.origin.Command != nil && !d.At.Before(s.first.At) &&
			(s.stopping || !s.stopEnd.IsZero() && !d.At.After(s.stopEnd.Add(selinuxStopSlack))) {
			return s
		}
	}
	return nil
}

// open находит или начинает серию отказа, чей процесс ещё не разобран; начатая серия сразу останавливает команду.
func (w *selinuxWatch) open(ctx context.Context, d selinux.Denial, now time.Time) *selinuxSeries {
	o := w.finder.Inspect(d)
	key := ""
	switch {
	case o.Scope:
		key = "unit " + o.Unit
	case o.Command != nil:
		key = fmt.Sprintf("команда %d/%s", o.Command.PID, o.Command.Start)
	default:
		key = "программа " + d.Comm + " " + o.Unit
	}
	if s := w.series[key]; s != nil {
		return s
	}
	if cfg, err := w.config(); err == nil {
		w.cfg = cfg
	} else {
		w.a.warn("selinux", "конфиг не прочитан, действует прежний", "err", err)
	}
	if w.cfg.Mode == selinux.ModeOff {
		return nil
	}
	if now.Sub(d.At) > w.cfg.Stale.D() {
		w.a.note("selinux", "stale", d.Comm, o.Unit, 1, "denials")
		return nil
	}
	s := &selinuxSeries{key: key, first: d, last: d.At, seen: now, origin: o,
		act: w.cfg.Mode == selinux.ModeAct, alert: w.cfg.Mode != selinux.ModeLog}
	if selinux.Fighter(o.Unit) {
		s.job = cmp.Or(slices.Concat(cpuwatch.JobIDs(o.Unit), []string{""})[0], o.Unit)
	}
	if s.alert {
		s.letterAt = now.Add(w.cfg.Window.D())
	}
	w.series[key] = s
	w.a.log.Warn("aguard selinux: отказ", "mode", w.cfg.Mode, "comm", d.Comm, "pid", d.PID, "action", d.Action, "target", d.Target,
		"class", d.Class, "scontext", d.SContext, "tcontext", d.TContext, "unit", o.Unit, "key", key, "stop", s.act && o.Command != nil, "why", o.Why)
	w.a.note("selinux", "denied", d.Comm, o.Unit, 1, "denials")
	if s.act && o.Command != nil {
		w.stopCommand(ctx, s)
		w.fighterRepeat(ctx, s)
	}
	return s
}

func (w *selinuxWatch) stopCommand(ctx context.Context, s *selinuxSeries) {
	s.stopping = true
	command, unit, scope := *s.origin.Command, s.origin.Unit, s.origin.Scope
	w.async(func() func() {
		var r selinux.Report
		if scope {
			r = selinux.Report{Stopped: 1}
			if err := w.stopUnit(context.WithoutCancel(ctx), unit); err != nil {
				r = selinux.Report{Left: []selinux.Process{command}, Err: err}
			}
		} else {
			r = w.stop(command)
		}
		end := time.Now()
		return func() {
			s.stopping, s.stopEnd, s.report = false, end, &r
			if s.job != "" && !r.Refused() { // и та, что завершилась сама: следующая с отказом — повтор
				w.fighter(s.job).stopEnd = end
			}
			w.a.log.Warn("aguard selinux: остановка команды", "key", s.key, "unit", unit, "stopped", r.Stopped, "left", len(r.Left), "err", r.Err)
			w.a.note("selinux", "stopped", s.first.Comm, unit, int64(r.Stopped), "procs")
		}
	})
}

func (w *selinuxWatch) fighter(job string) *selinuxFighter {
	f := w.fighters[job]
	if f == nil {
		f = &selinuxFighter{}
		w.fighters[job] = f
	}
	return f
}

// fighterSeries снимает бойца, когда отказов в одной серии набралось на лавину.
func (w *selinuxWatch) fighterSeries(ctx context.Context, s *selinuxSeries) {
	if s.job != "" && s.act && s.count >= w.cfg.FighterDenials {
		w.removeFighter(ctx, s, fmt.Sprintf("серия, отказов %d", s.count))
	}
}

// fighterRepeat снимает бойца за повтор: команда начата после остановки прежней. Команды, запущенные разом, — один
// случай: боец ещё не мог увидеть, что первую остановили.
func (w *selinuxWatch) fighterRepeat(ctx context.Context, s *selinuxSeries) {
	if s.job == "" {
		return
	}
	prev := w.fighter(s.job).stopEnd
	if !prev.IsZero() && s.origin.Born.After(prev) && s.origin.Born.Sub(prev) <= w.cfg.FighterRepeat.D() {
		w.removeFighter(ctx, s, "повтор после остановки прежней команды в "+prev.Local().Format("15:04:05"))
	}
}

func (w *selinuxWatch) removeFighter(ctx context.Context, s *selinuxSeries, why string) {
	f := w.fighter(s.job)
	if s.fighter != "" || f.removing || time.Since(f.removed) < selinuxStoppedGap { // хвост отказов снятого бойца
		return
	}
	f.removing = true
	unit := s.origin.Unit
	command := forkguard.Would(unit)
	s.fighter = fmt.Sprintf("снимается целиком (%s), `%s`", why, command)
	w.mail(s, 0)
	w.a.log.Warn("aguard selinux: снимаю бойца", "job", s.job, "unit", unit, "why", why, "command", command)
	w.async(func() func() {
		var err error
		for range 2 {
			attempt, cancel := context.WithTimeout(context.WithoutCancel(ctx), selinuxFighterLimit)
			err = w.stopFighter(attempt, unit)
			cancel()
			if err == nil {
				break
			}
		}
		return func() {
			f.removing = false
			if err != nil {
				w.a.log.Error("aguard selinux: боец не снят", "job", s.job, "unit", unit, "err", err)
				s.fighter = fmt.Sprintf("НЕ снят после двух попыток (%s): %v; снимите сами: `%s`", why, err, command)
				w.mail(s, 0)
				return
			}
			f.removed = time.Now()
			w.a.log.Warn("aguard selinux: боец снят", "job", s.job, "unit", unit)
			w.a.note("selinux", "fighter_stopped", s.job, unit, 1, "")
		}
	})
}

// mail назначает письмо о новом действии, если прежнее уже ушло.
func (w *selinuxWatch) mail(s *selinuxSeries, delay time.Duration) {
	if s.alert && s.letterAt.IsZero() {
		s.letterAt, s.tries = time.Now().Add(delay), 0
	}
}

// next — ближайший срок: письмо, конец серии или отметка прохода.
func (w *selinuxWatch) next(passAt time.Time) time.Time {
	for _, s := range w.series {
		if s.stopping || s.sending { // дальше — по итогу из results
			continue
		}
		at := w.closeAt(s)
		if !s.letterAt.IsZero() {
			at = s.letterAt
		}
		if at.Before(passAt) {
			passAt = at
		}
	}
	return passAt
}

func (w *selinuxWatch) closeAt(s *selinuxSeries) time.Time {
	gap := w.cfg.Gap.D()
	if s.report != nil && len(s.report.Left) == 0 && !s.report.Refused() {
		gap = min(gap, selinuxStoppedGap)
	}
	return s.seen.Add(gap)
}

func (w *selinuxWatch) tick(now time.Time) {
	for _, s := range w.series {
		if s.stopping || s.sending {
			continue
		}
		if !s.letterAt.IsZero() {
			if !now.Before(s.letterAt) {
				w.sendLetter(s)
			}
			continue
		}
		if !now.Before(w.closeAt(s)) {
			w.close(s)
		}
	}
	for job, f := range w.fighters {
		if !f.removing && now.Sub(f.stopEnd) > w.cfg.FighterRepeat.D() && now.Sub(f.removed) > selinuxStoppedGap {
			delete(w.fighters, job)
		}
	}
}

// close пишет итог серии в журнал и забывает её.
func (w *selinuxWatch) close(s *selinuxSeries) {
	w.a.log.Warn("aguard selinux: серия закрыта", "key", s.key, "comm", s.first.Comm, "unit", s.origin.Unit, "denials", s.count,
		"first", s.first.At.Format(time.RFC3339), "last", s.last.Format(time.RFC3339))
	w.a.note("selinux", "series", s.first.Comm, s.origin.Unit, int64(s.count), "denials")
	delete(w.series, s.key)
	maps.DeleteFunc(w.byPID, func(_ int, v *selinuxSeries) bool { return v == s })
}

func (w *selinuxWatch) sendLetter(s *selinuxSeries) {
	s.sending = true
	fighter := s.fighter
	letter, count, cfg := w.letter(s), s.count, w.cfg
	w.async(func() func() {
		to, err := w.deliver(letter, cfg)
		return func() {
			s.sending = false
			if err == nil {
				w.a.note("selinux", "sent", s.first.Comm, to, int64(count), "denials")
				s.letterAt = time.Time{}
				if s.fighter != fighter { // пока письмо шло, с бойцом что-то сделано
					w.mail(s, 0)
				}
				return
			}
			s.tries++
			s.letterAt = time.Now().Add(selinuxLetterRetry)
			w.a.warn("selinux", "письмо", "to", to, "try", s.tries, "err", err)
			if s.tries >= selinuxLetterTries {
				w.a.log.Error("aguard selinux: письмо не доставлено", "to", to, "msg", selinux.Message(letter))
				w.a.note("selinux", "send_failed", s.first.Comm, to, int64(count), "denials")
				s.letterAt = time.Time{}
			}
		}
	})
}

func (w *selinuxWatch) letter(s *selinuxSeries) selinux.Letter {
	command, _ := secretmask.Mask(s.origin.Line)
	return selinux.Letter{First: s.first, Count: s.count, Last: s.last, Origin: s.origin, Command: command,
		Report: s.report, Job: s.job, Fighter: s.fighter, NoStop: !s.act}
}

// deliver шлёт письмо хозяину, не вышло — лиду.
func (w *selinuxWatch) deliver(l selinux.Letter, cfg selinux.Config) (string, error) {
	alive, err := w.alive()
	if err != nil {
		w.a.warn("selinux", "реестр сессий прочитан не полностью", "err", err)
	}
	to := w.recipient(&l, cfg.Lead, alive)
	l.Hint = w.hint(l.First.Target, alive)
	msg := selinux.Message(l)
	if err = w.send(alive, to, cfg.SendAuth, msg); err == nil || to == cfg.Lead {
		return to, err
	}
	w.a.warn("selinux", "письмо хозяину", "to", to, "err", err)
	return cfg.Lead, w.send(alive, cfg.Lead, cfg.SendAuth, fmt.Sprintf("%s Хозяину %s не доставлено: %v.", msg, to, err))
}

// recipient — кому письмо; заодно называет хозяина в l.
func (w *selinuxWatch) recipient(l *selinux.Letter, lead string, alive map[string]session.Info) string {
	unit := l.Origin.Unit
	switch {
	case l.Origin.Scope:
		_, to, ok := w.a.forkguardCommandRecipient(forkguard.Decision{Unit: forkguard.Unit{Name: unit}}, lead)
		l.Owner = "команда бойца " + unit
		if _, live := alive[to]; ok && live {
			return to
		}
		return lead
	case l.Job != "":
		jobs := w.a.sigJobs
		if jobs == nil {
			jobs = w.a.workerJobs()
		}
		to, _ := sigguardRoute(sigguard.Deny{Unit: unit}, lead, alive, jobs)
		l.Owner = "боец " + l.Job
		return to
	case unit == "":
		return lead
	}
	name, _, _ := proc.ScopeName(unit)
	for _, n := range slices.Sorted(maps.Keys(alive)) { // сессию могли переименовать, pid клиента надёжнее имени scope
		if slices.Contains(l.Origin.Chain, alive[n].Pid) {
			name = n
			break
		}
	}
	l.Owner = "сессия " + name + " (" + unit + ")"
	if _, live := alive[name]; !live {
		return lead
	}
	l.Session = true
	return name
}

// hint — чей файл назван в отказе: сессия по её временной папке или задание бойца.
func (w *selinuxWatch) hint(target string, alive map[string]session.Info) string {
	if m := sessionTmp.FindStringSubmatch(target); m != nil {
		for _, name := range slices.Sorted(maps.Keys(alive)) {
			if alive[name].SessionID == m[2] {
				return "файл сессии " + name
			}
		}
		return "файл сессии " + m[2] + " проекта " + m[1] + ", среди живых её нет"
	}
	jobs := w.a.workerJobs()
	if rest, ok := strings.CutPrefix(target, filepath.Clean(jobs.Dir)+"/"); ok {
		id, _, _ := strings.Cut(rest, "/")
		if job, err := jobs.ByID(id); err == nil && job != nil {
			return "файл задания бойца " + id + ", мастер " + job.Master
		}
	}
	return ""
}

// finish при остановке демона дожидается начатых остановок, досылает письма и пишет итоги.
func (w *selinuxWatch) finish() {
	limit := time.NewTimer(selinuxDrainLimit)
	defer limit.Stop()
	sent := false
	for {
		for w.pending > 0 {
			select {
			case f := <-w.results:
				w.pending--
				f()
			case <-limit.C:
				w.a.log.Error("aguard selinux: демон остановлен, не дождавшись действий", "count", w.pending)
				return
			}
		}
		if sent {
			break
		}
		sent = true
		for _, s := range w.series {
			if !s.letterAt.IsZero() {
				w.sendLetter(s)
			}
		}
	}
	for _, s := range w.series {
		w.close(s)
	}
}
