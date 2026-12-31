package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/aiseeq/aguard/internal/activity"
	"github.com/aiseeq/aguard/internal/cpuwatch"
	"github.com/aiseeq/aguard/internal/forkguard"
	"github.com/aiseeq/aguard/internal/policy"
	"github.com/aiseeq/aguard/internal/selinux"
	"github.com/aiseeq/aguard/internal/sigguard"
	"github.com/aiseeq/aguard/internal/track"
	"github.com/aiseeq/aguard/internal/unitname"
	"github.com/aiseeq/akit/v2/proc"
	"github.com/aiseeq/akit/v2/secretmask"
	"github.com/aiseeq/akit/v2/session"
)

const (
	selinuxPassEvery    = 10 * time.Minute
	selinuxStoppedGap   = time.Minute // серия остановленной команды закрывается быстро: её процессов больше нет
	selinuxLetterRetry  = 30 * time.Second
	selinuxLetterTries  = 20
	selinuxFighterLimit = time.Minute     // на одну попытку worker stop
	selinuxAskLimit     = 4 * time.Minute // то же для задания в worker-io-<pid>.scope: 90 с worker и столько же остановка scope
	selinuxDrainLimit   = 10 * time.Second
	selinuxStopTries    = 3 // попыток остановить одну команду, если отказы идут и после остановки
	selinuxBornSlack    = 100 * time.Millisecond
	// selinuxRunGap — отказы, между которыми прошло больше, в одну серию бойца не складываются. За 08–22.12.2026
	// паузы внутри лавины k.test доходили до 8,9 с, а между отдельными случаями одной программы — от 35 часов.
	selinuxRunGap = time.Minute
	// selinuxLabelRetry — столько не спрашивать docker о метке, контейнер которой не нашёлся: отказы бывают лавиной.
	selinuxLabelRetry = 10 * time.Second
)

// selinuxSource — поток журнала: после курсора, а без него — с момента since.
type selinuxSource func(ctx context.Context, cursor string, since time.Time) (io.ReadCloser, error)

// selinuxJournal читает отказы из журнала; его состояние меняет только горутина чтения.
type selinuxJournal struct {
	a      *app
	config func() (selinux.Config, error)
	source selinuxSource
	since  time.Time // записи старше не берутся: старт демона или конец режима off
	cursor string
	seqID  string
	seq    uint64
	out    chan selinux.Denial
}

// selinuxWatch — наблюдатель отказов SELinux. Одна горутина читает журнал, вторая (run) держит всё состояние; остановки
// и письма идут своими горутинами и возвращают итог в run функцией через results.
type selinuxWatch struct {
	a           *app
	config      func() (selinux.Config, error)
	journal     *selinuxJournal
	finder      *selinux.Finder
	stop        func(note string, root selinux.Process, known ...selinux.Process) selinux.Report
	stopUnit    func(context.Context, string) error                        // worker-*-command.scope целиком
	stopFighter func(ctx context.Context, unit string, at time.Time) error // at — время отказа
	docker      selinuxDocker
	alive       func() (map[string]session.Info, error)
	send        func(alive map[string]session.Info, to string, auth bool, msg string) error

	results chan func()
	pending int

	cfg      selinux.Config // последний прочитанный конфиг
	cases    *selinuxCases
	held     []selinux.Denial // ждут конца идущей остановки: её процессы исчезают, и хозяин по ним не находится
	fighters map[string]*selinuxFighter
}

// selinuxCases — начатые серии и процессы, отнесённые к ним.
type selinuxCases struct {
	a      *app
	finder *selinux.Finder
	series map[string]*selinuxSeries
	byPID  map[int]selinuxCulprit
	labels map[string]*selinuxLabel // метка контейнера в отказе → чья она
}

// selinuxLabel — метка контейнера. Виновник ищется в своей горутине, и отказы ждут его в held; найден контейнер — все они
// в series; не найден — причина в why, и до again docker о метке не спрашивается.
type selinuxLabel struct {
	series    *selinuxSeries
	searching bool
	held      []selinuxHeld
	why       string
	again     time.Time
}

type selinuxHeld struct {
	denial selinux.Denial
	origin selinux.Origin
}

// selinuxCulprit — разобранный процесс; Start пуст — к разбору он уже вышел.
type selinuxCulprit struct {
	series  *selinuxSeries
	process selinux.Process
	before  int // отказов в серии до него
}

// selinuxSeries — отказы одной команды; где команды нет — одной программы.
type selinuxSeries struct {
	key      string
	first    selinux.Denial
	last     time.Time // время последнего отказа
	seen     time.Time // когда он обработан
	count    int
	run      int // отказов подряд, без пауз длиннее selinuxRunGap
	origin   selinux.Origin
	job      string
	ask      *cpuwatch.Job // задание из worker-io-<pid>.scope; nil — не оно или не найдено
	fighter  string        // что сделано с бойцом
	report   *selinux.Report
	stopping bool
	stopEnd  time.Time
	stops    int    // попыток остановки
	gaveUp   bool   // попытки кончились, письмо об этом назначено
	label    string // метка контейнера, которую начала команда; отказы по ней идут и после остановки
	act      bool   // режим act на момент начала
	alert    bool   // письма включены

	letterAt time.Time // когда письмо должно уйти; ноль — письма не ждут
	sending  bool
	tries    int
	owned    bool // хозяину письмо ушло, осталось лиду

	// для программы без хозяина: первый ещё не описанный письмом процесс, отказов до него, время и пауза писем
	fresh     *selinux.Denial
	freshBase int
	freshWhy  string
	base      int // отказов в прежних письмах
	sentAt    time.Time
	pause     time.Duration
}

// selinuxFighter — память о бойце между сериями.
type selinuxFighter struct {
	stopEnd  time.Time // когда остановлена его последняя команда с отказом
	removing bool
	removed  time.Time // когда снят
}

func (a *app) newSelinuxWatch() *selinuxWatch {
	w := &selinuxWatch{
		a: a,
		journal: &selinuxJournal{a: a, since: time.Now(), out: make(chan selinux.Denial, 256),
			source: func(ctx context.Context, cursor string, since time.Time) (io.ReadCloser, error) {
				return startJournal(ctx, selinuxJournalArgs(cursor, since)...)
			}},
		config: func() (selinux.Config, error) {
			c, err := a.config()
			return c.Selinux, err
		},
		finder: &selinux.Finder{Root: procRoot, UID: a.uid, Log: a.log, Past: func(pid int) (track.Past, bool) {
			if a.trackShared == nil {
				return track.Past{}, false
			}
			return a.trackShared.Past(pid)
		}},
		stopUnit: func(ctx context.Context, unit string) error {
			return a.forkguardExecCommand(ctx, "systemctl", "--user", "kill", "--signal=SIGKILL", unit)
		},
		alive:    a.sigguardAlive,
		results:  make(chan func()),
		fighters: map[string]*selinuxFighter{},
	}
	w.stopFighter = func(ctx context.Context, unit string, at time.Time) error {
		if !selinux.Ask(unit) {
			return a.forkguardRunCommand(ctx, unit)
		}
		return w.finder.StopAsk(ctx, selinux.AskScope{Unit: unit, Procs: func() ([]int, error) { return a.agentScopeProcs(unit) },
			Stop: func(ctx context.Context) error {
				return a.forkguardExecCommand(ctx, "systemctl", "--user", "stop", unit)
			}}, at)
	}
	w.cases = &selinuxCases{a: a, finder: w.finder, series: map[string]*selinuxSeries{}, byPID: map[int]selinuxCulprit{}, labels: map[string]*selinuxLabel{}}
	w.docker = selinuxDocker{list: a.selinuxContainers, kill: func(ctx context.Context, id string) error {
		return a.forkguardExecCommand(ctx, "docker", "kill", id)
	}, want: selinuxWantLabel}
	w.journal.config = func() (selinux.Config, error) { return w.config() }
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
		w.a.followJournal(ctx, "selinux", func(onRead func()) error { return w.journal.read(ctx, onRead) })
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
		case d := <-w.journal.out:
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
func (j *selinuxJournal) read(ctx context.Context, onRead func()) error {
	cfg, err := j.config()
	if err != nil {
		j.a.warn("selinux", "конфиг", "err", err)
		return nil
	}
	if cfg.Mode == selinux.ModeOff { // включат снова — только с этого момента
		j.since, j.cursor = time.Now(), ""
		return nil
	}
	r, err := j.source(ctx, j.cursor, j.since)
	if err != nil {
		return err
	}
	lines, scanErr := scanJournal(r)
	line := func(text string) bool {
		onRead()
		d, ok := j.parse(text)
		if !ok {
			return true
		}
		select {
		case j.out <- d:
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
				j.cursor = ""
			}
			return err
		}
	}
}

// parse — отказ из строки журнала. Курсор на удалённую запись journalctl не считает ошибкой и отдаёт журнал с
// ближайшего места, поэтому прочитанное отсеивается по номеру записи, а то, что старше старта, — по времени.
func (j *selinuxJournal) parse(text string) (selinux.Denial, bool) {
	var rec struct {
		sigguardRecord
		Source string `json:"_SOURCE_REALTIME_TIMESTAMP"`
		Seq    string `json:"__SEQNUM"`
		SeqID  string `json:"__SEQNUM_ID"`
	}
	if err := json.Unmarshal([]byte(text), &rec); err != nil {
		j.a.warn("selinux", "строка журнала", "err", err)
		return selinux.Denial{}, false
	}
	if seq, err := strconv.ParseUint(rec.Seq, 10, 64); err == nil {
		if rec.SeqID == j.seqID && seq <= j.seq {
			return selinux.Denial{}, false
		}
		j.seqID, j.seq = rec.SeqID, seq
	}
	if rec.Cursor != "" {
		j.cursor = rec.Cursor
	}
	logged, err := journalTimestamp(rec.Realtime)
	if err != nil {
		j.a.warn("selinux", "время записи журнала", "err", err)
		return selinux.Denial{}, false
	}
	if logged.Before(j.since) {
		return selinux.Denial{}, false
	}
	d, ok, err := selinux.Parse(rec.message())
	if err != nil {
		j.a.warn("selinux", "запись журнала", "err", err)
		return selinux.Denial{}, false
	}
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
	label := strings.Join(d.Levels(), " ")
	s := w.cases.known(d)
	if s != nil && s.label != label && (s.label != "" || s.origin.Command == nil) { // тот же пострадавший, но метка другая
		s = nil
	}
	if s == nil {
		o := w.finder.Inspect(d)
		if label != "" && o.Command == nil && o.Unit == "" {
			w.blame(ctx, label, selinuxHeld{d, o})
			return
		}
		if o.Command == nil && w.cases.stopping() {
			w.held = append(w.held, d)
			return
		}
		if s = w.place(ctx, d, o, "", now); s == nil {
			return
		}
	}
	w.count(ctx, s, d, now)
}

// place относит отказ к начатой серии или начинает новую; nil — отказ не разбирается.
func (w *selinuxWatch) place(ctx context.Context, d selinux.Denial, o selinux.Origin, label string, now time.Time) *selinuxSeries {
	s := w.cases.find(d, o)
	if s == nil {
		if s = w.open(ctx, d, o, label, now); s == nil {
			return nil
		}
	} else if s.origin.Unknown && s.fresh == nil && (s.sending || s.letterAt.IsZero()) { // в назначенное письмо он и так войдёт
		s.fresh, s.freshBase, s.freshWhy = &d, s.count, o.Why
	}
	w.cases.byPID[d.PID] = selinuxCulprit{series: s, process: o.Process, before: s.count}
	return s
}

func (w *selinuxWatch) count(ctx context.Context, s *selinuxSeries, d selinux.Denial, now time.Time) {
	if d.At.Sub(s.last) > selinuxRunGap {
		s.run = 0
	}
	s.count++
	s.run++
	s.seen = now
	if d.At.After(s.last) {
		s.last = d.At
	}
	w.stopAgain(ctx, s, d)
	w.fighterSeries(ctx, s)
	w.follow(s)
}

// blame — отказ не команде агента, но с меткой контейнера: виновник ищется по ней. docker может ответить не сразу, поэтому
// поиск идёт в своей горутине, а отказы с той же меткой ждут его.
func (w *selinuxWatch) blame(ctx context.Context, label string, h selinuxHeld) {
	l := w.cases.labels[label]
	if l == nil {
		l = &selinuxLabel{}
		w.cases.labels[label] = l
	}
	switch {
	case l.series != nil:
		w.cases.byPID[h.denial.PID] = selinuxCulprit{series: l.series, process: h.origin.Process, before: l.series.count}
		w.count(ctx, l.series, h.denial, time.Now())
	case l.searching:
		l.held = append(l.held, h)
	case time.Now().Before(l.again):
		w.unblamed(ctx, h, l.why)
	default:
		l.searching, l.held = true, []selinuxHeld{h}
		w.async(func() func() {
			o := h.origin
			if all, err := w.docker.containers(context.WithoutCancel(ctx)); err == nil {
				o = w.finder.Blame(o, h.denial, all)
			} else {
				o.Why = "в отказе метка контейнера, но docker не ответил, чья она: " + err.Error()
			}
			return func() { w.blamed(ctx, label, l, o) }
		})
	}
}

// blamed разбирает отказы, дождавшиеся поиска виновника o.
func (w *selinuxWatch) blamed(ctx context.Context, label string, l *selinuxLabel, o selinux.Origin) {
	held := l.held
	l.searching, l.held = false, nil
	if o.Container == nil {
		l.why, l.again = o.Why, time.Now().Add(selinuxLabelRetry)
		for i := range held {
			w.unblamed(ctx, held[i], l.why)
		}
		return
	}
	for i := range held {
		now := time.Now()
		o.Process = held[i].origin.Process
		if s := w.place(ctx, held[i].denial, o, label, now); s != nil {
			l.series = s
			w.count(ctx, s, held[i].denial, now)
		}
	}
}

// unblamed — контейнер по метке не найден: отказ разбирается, как любой другой не из команд агента.
func (w *selinuxWatch) unblamed(ctx context.Context, h selinuxHeld, why string) {
	now := time.Now()
	h.origin.Why = why + "; " + h.origin.Why
	if s := w.place(ctx, h.denial, h.origin, "", now); s != nil {
		w.count(ctx, s, h.denial, now)
	}
}

func (c *selinuxCases) stopping() bool {
	for _, s := range c.series {
		if s.stopping {
			return true
		}
	}
	return false
}

// known — серия, к которой относится отказ pid, если его процесс уже разобран.
func (c *selinuxCases) known(d selinux.Denial) *selinuxSeries {
	was, ok := c.byPID[d.PID]
	if !ok {
		return nil
	}
	p, alive, err := c.finder.At(d.PID, d.At)
	if err != nil { // сверить не вышло: отказ остаётся в серии этого pid
		c.a.warn("selinux", "процесс отказа не прочитан", "err", err)
	}
	if alive && p != was.process {
		return nil // pid занял новый для нас процесс
	}
	return was.series
}

// find — начатая серия, к которой относится отказ из o.
func (c *selinuxCases) find(d selinux.Denial, o selinux.Origin) *selinuxSeries {
	if o.Container != nil {
		return c.series[selinuxKey(d, o)]
	}
	if o.Command == nil { // вышедшая программа остановленной команды: её родителя держали до самой остановки
		for _, pid := range o.Chain {
			if was, ok := c.byPID[pid]; ok && was.process.Start != "" && was.series.report != nil && !d.At.After(was.series.stopEnd) {
				return was.series
			}
		}
	}
	if o.Ended != nil {
		for _, key := range slices.Sorted(maps.Keys(c.series)) {
			s := c.series[key]
			if root := s.origin.Command; root != nil && root.PID == o.Ended.PID && s.origin.Born.Sub(o.Born).Abs() <= selinuxBornSlack {
				return s
			}
		}
	}
	return c.series[selinuxKey(d, o)]
}

// culprits — процессы серии, которых в прежних её письмах не было.
func (c *selinuxCases) culprits(s *selinuxSeries) []int {
	var out []int
	for pid, p := range c.byPID {
		if p.series == s && p.before >= s.base {
			out = append(out, pid)
		}
	}
	slices.Sort(out)
	return out
}

func (c *selinuxCases) forget(s *selinuxSeries) {
	delete(c.series, s.key)
	maps.DeleteFunc(c.labels, func(_ string, l *selinuxLabel) bool { return l.series == s })
	maps.DeleteFunc(c.byPID, func(_ int, p selinuxCulprit) bool { return p.series == s })
}

// selinuxKey — что считать одной серией: команду, а без неё — программу в одном unit.
func selinuxKey(d selinux.Denial, o selinux.Origin) string {
	switch {
	case o.Container != nil:
		return "контейнер " + o.Container.ID
	case o.Scope:
		return "unit " + o.Unit
	case o.Command != nil:
		return fmt.Sprintf("команда %d/%s", o.Command.PID, o.Command.Start)
	case o.Unknown:
		pad := scratchOwner(d)
		return strings.TrimSpace("без хозяина " + d.Comm + " " + cmp.Or(pad.Number, pad.ID)) // у каждой сессии своё письмо
	}
	return "программа " + d.Comm + " " + cmp.Or(o.Unit, o.Place)
}

// open начинает серию; команда, если её можно остановить, останавливается сразу.
func (w *selinuxWatch) open(ctx context.Context, d selinux.Denial, o selinux.Origin, label string, now time.Time) *selinuxSeries {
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
	s := &selinuxSeries{key: selinuxKey(d, o), first: d, last: d.At, seen: now, origin: o, label: label, pause: w.cfg.Window.D(),
		act: w.cfg.Mode == selinux.ModeAct, alert: w.cfg.Mode != selinux.ModeLog}
	if selinux.Fighter(o.Unit) {
		s.job = cmp.Or(slices.Concat(unitname.JobIDs(o.Unit), []string{""})[0], o.Unit)
	}
	if s.alert {
		s.letterAt = now.Add(w.cfg.Window.D())
	}
	w.cases.series[s.key] = s
	w.a.log.Warn("aguard selinux: отказ", "mode", w.cfg.Mode, "comm", d.Comm, "pid", d.PID, "action", d.Action, "target", d.Target,
		"class", d.Class, "scontext", d.SContext, "tcontext", d.TContext, "unit", o.Unit, "key", s.key, "stop", s.act && o.Command != nil, "why", o.Why)
	w.a.note("selinux", "denied", d.Comm, o.Unit, 1, "denials")
	if s.act && o.Command != nil {
		w.stopCommand(ctx, s)
	}
	if selinux.Ask(o.Unit) { // после остановки: поиск читает папки заданий, а отказы идут
		if job := w.a.jobInScope(o.Unit, d.At); job != nil {
			s.job, s.ask = job.ID, job
		}
	}
	if s.act && o.Command != nil {
		w.fighterRepeat(ctx, s, o.Born)
	}
	return s
}

// jobInScope — задание, идущее в worker-io-<pid>.scope, по pid из имени и времени отказа: сам pid переиспользуется.
func (a *app) jobInScope(unit string, at time.Time) *cpuwatch.Job {
	job, err := a.letterJobs().ByPidBorn(policy.WorkerScopePid(unit), at)
	if err != nil {
		a.warn("selinux", "задание по scope", "unit", unit, "err", err)
	}
	return job
}

// follow назначает письмо о процессах без хозяина, которых в прежнем письме не было: они могут быть другой сессии, и
// общая серия не должна их глушить. Пауза между такими письмами каждый раз вдвое длиннее.
func (w *selinuxWatch) follow(s *selinuxSeries) {
	if s.fresh == nil || s.sending || !s.letterAt.IsZero() || s.sentAt.IsZero() {
		return
	}
	s.first, s.base, s.origin.Why, s.fresh = *s.fresh, s.freshBase, s.freshWhy, nil
	w.mail(s, time.Until(s.sentAt.Add(s.pause)))
	s.pause *= 2
}

// stopAgain — отказ после остановки: команда пережила её, ещё попытка, но не больше selinuxStopTries.
func (w *selinuxWatch) stopAgain(ctx context.Context, s *selinuxSeries, d selinux.Denial) {
	if !s.act || s.origin.Command == nil || s.stopping || s.report == nil || s.report.Refused() || !d.At.After(s.stopEnd) {
		return
	}
	if s.label != "" && s.report.Done() { // метка осталась и без контейнера: останавливать больше нечего
		return
	}
	if s.stops < selinuxStopTries {
		w.stopCommand(ctx, s)
		return
	}
	if !s.report.Done() && !s.gaveUp {
		s.gaveUp = true
		w.mail(s, 0)
	}
}

func (w *selinuxWatch) stopCommand(ctx context.Context, s *selinuxSeries) {
	s.stopping = true
	s.stops++
	command, unit, scope, containers := *s.origin.Command, s.origin.Unit, s.origin.Scope, s.origin.Containers
	note, known := selinux.Note(s.first, s.origin.Container), []selinux.Process(nil)
	if s.report != nil {
		note, known = "", s.report.Tree
	}
	w.async(func() func() {
		var r selinux.Report
		if scope {
			r = selinux.Report{Stopped: 1}
			if err := w.stopUnit(context.WithoutCancel(ctx), unit); err != nil {
				r = selinux.Report{Left: []selinux.Process{command}, Err: err}
			}
		} else {
			r = w.stop(note, command, known...)
		}
		if !r.Refused() {
			for i := range containers { // после SIGKILL клиенту docker run контейнер продолжает работать
				c := &containers[i]
				r.Containers = append(r.Containers, selinux.ContainerStop{Name: c.Name, Err: w.docker.stop(context.WithoutCancel(ctx), c.ID)})
			}
		}
		end := time.Now()
		return func() {
			w.a.log.Warn("aguard selinux: остановка команды", "key", s.key, "unit", unit, "try", s.stops, "stopped", r.Stopped, "left", len(r.Left), "containers", r.Containers, "err", r.Err)
			if r.TellErr != nil {
				w.a.log.Warn("aguard selinux: причина не дописана в вывод команды", "key", s.key, "err", r.TellErr)
			}
			w.a.note("selinux", "stopped", s.first.Comm, unit, int64(r.Stopped), "procs")
			if s.report != nil {
				r = r.After(*s.report)
			}
			s.stopping, s.stopEnd, s.report = false, end, &r
			for _, p := range r.Tree { // их отказы, ещё не прочитанные из журнала, — хвост этой серии
				w.cases.byPID[p.PID] = selinuxCulprit{series: s, process: p}
			}
			if s.job != "" && r.Stopped > 0 { // завершилась сама — не остановка: причины боец не видел
				w.fighter(s.job).stopEnd = end
			}
			held := w.held
			w.held = nil
			for i := range held {
				w.handle(ctx, held[i])
			}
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

// fighterSeries снимает бойца, когда отказов подряд набралось на лавину.
func (w *selinuxWatch) fighterSeries(ctx context.Context, s *selinuxSeries) {
	if s.label != "" { // отказы получает другая программа, и после остановки они идут, пока метку не вернут
		return
	}
	if s.job != "" && s.act && s.run >= w.cfg.FighterDenials {
		w.removeFighter(ctx, s, fmt.Sprintf("серия, отказов подряд %d", s.run))
	}
}

// fighterRepeat снимает бойца за повтор: команда начата в born, после остановки прежней. Команды, запущенные разом, —
// один случай: боец ещё не мог увидеть, что первую остановили.
func (w *selinuxWatch) fighterRepeat(ctx context.Context, s *selinuxSeries, born time.Time) {
	if s.job == "" {
		return
	}
	prev := w.fighter(s.job).stopEnd
	if !prev.IsZero() && born.After(prev) && born.Sub(prev) <= w.cfg.FighterRepeat.D() {
		w.removeFighter(ctx, s, fmt.Sprintf("повтор после остановки прежней команды в %s", prev.Local().Format("15:04:05")))
	}
}

func (w *selinuxWatch) removeFighter(ctx context.Context, s *selinuxSeries, why string) {
	f := w.fighter(s.job)
	if s.fighter != "" || f.removing || time.Since(f.removed) < selinuxStoppedGap { // хвост отказов снятого бойца
		return
	}
	f.removing = true
	unit := s.origin.Unit
	at, limit, command := s.first.At, selinuxFighterLimit, forkguard.Would(unit)
	if selinux.Ask(unit) {
		limit, command = selinuxAskLimit, "systemctl --user stop "+unit
	}
	s.fighter = fmt.Sprintf("снимается целиком (%s), `%s`", why, command)
	w.mail(s, 0)
	w.a.log.Warn("aguard selinux: снимаю бойца", "job", s.job, "unit", unit, "why", why, "command", command)
	w.async(func() func() {
		var err error
		for range 2 {
			attempt, cancel := context.WithTimeout(context.WithoutCancel(ctx), limit)
			err = w.stopFighter(attempt, unit, at)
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
	for _, s := range w.cases.series {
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
	if s.report != nil && len(s.report.Left) == 0 && !s.report.Refused() && s.label == "" {
		gap = min(gap, selinuxStoppedGap)
	}
	return s.seen.Add(gap)
}

func (w *selinuxWatch) tick(now time.Time) {
	for _, s := range w.cases.series {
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
	maps.DeleteFunc(w.cases.labels, func(_ string, l *selinuxLabel) bool { return l.series == nil && !l.searching && now.After(l.again) })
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
	w.cases.forget(s)
}

func (w *selinuxWatch) sendLetter(s *selinuxSeries) {
	s.sending = true
	fighter, gaveUp := s.fighter, s.gaveUp
	letter, ask, count, cfg, owned := w.letter(s), s.ask, s.count, w.cfg, s.owned
	w.async(func() func() {
		to, err := w.deliver(letter, ask, cfg, &owned)
		return func() {
			s.sending, s.owned = false, owned && err != nil
			if err == nil {
				w.a.note("selinux", "sent", s.first.Comm, to, int64(count), "denials")
				s.letterAt, s.sentAt = time.Time{}, time.Now()
				if s.fighter != fighter || s.gaveUp && !gaveUp { // пока письмо шло, что-то сделано
					w.mail(s, 0)
				}
				w.follow(s)
				return
			}
			s.tries++
			s.letterAt = time.Now().Add(selinuxLetterRetry)
			w.a.warn("selinux", "письмо", "to", to, "try", s.tries, "err", err)
			if s.tries >= selinuxLetterTries {
				w.a.log.Error("aguard selinux: письмо не доставлено", "to", to, "msg", selinux.Message(letter))
				w.a.note("selinux", "send_failed", s.first.Comm, to, int64(count), "denials")
				s.letterAt, s.owned = time.Time{}, false
			}
		}
	})
}

func (w *selinuxWatch) letter(s *selinuxSeries) selinux.Letter {
	command := secretmask.MaskCommand(s.origin.Line)
	var culprits []int
	if s.origin.Unknown {
		culprits = w.cases.culprits(s)
	}
	return selinux.Letter{First: s.first, Count: s.count - s.base, Tries: s.stops, PIDs: culprits, Last: s.last, Origin: s.origin, Command: command,
		Report: s.report, Job: s.job, Fighter: s.fighter, NoStop: !s.act}
}

// deliver шлёт письмо хозяину, не вышло — лиду. О метке, испорченной на хосте, лид узнаёт в любом случае: вернуть её может
// только он. owned — письмо хозяину уже ушло прежней попыткой.
func (w *selinuxWatch) deliver(l selinux.Letter, ask *cpuwatch.Job, cfg selinux.Config, owned *bool) (string, error) {
	alive, err := w.alive()
	if err != nil {
		w.a.warn("selinux", "реестр сессий прочитан не полностью", "err", err)
	}
	to := w.recipient(&l, ask, cfg.Lead, alive)
	l.Hint = w.hint(l.First.Target, alive)
	if to != cfg.Lead && !*owned {
		msg := selinux.Message(l)
		if err = w.send(alive, to, cfg.SendAuth, msg); err != nil {
			w.a.warn("selinux", "письмо хозяину", "to", to, "err", err)
			l.Spoiled = w.spoiled(&l)
			return cfg.Lead, w.send(alive, cfg.Lead, cfg.SendAuth, fmt.Sprintf("%s Хозяину %s не доставлено: %v.", selinux.Message(l), to, err))
		}
		*owned = true
	}
	l.Spoiled = w.spoiled(&l) // после письма хозяину: docker может долго не отвечать
	switch {
	case to == cfg.Lead:
		return to, w.send(alive, to, cfg.SendAuth, selinux.Message(l))
	case len(l.Spoiled) == 0:
		return to, nil
	}
	return to, w.send(alive, cfg.Lead, cfg.SendAuth, selinux.SpoiledMessage(l, to))
}

// spoiled — пути хоста, на которых осталась метка контейнера из отказа.
func (w *selinuxWatch) spoiled(l *selinux.Letter) []selinux.Path {
	var out []selinux.Path
	c := l.Origin.Container
	names := w.finder.Spoiled(l.First, c)
	if len(names) == 0 {
		return nil
	}
	all, unsure := w.docker.containers(context.Background()) // заново: команду и её контейнеры уже остановили
	if unsure != nil {
		w.a.warn("selinux", "чьи папки испорчены", "err", unsure)
	}
	for _, name := range names {
		if selinux.Needed(all, l.First, name) {
			continue
		}
		p := selinux.Path{Name: name, Have: l.First.TContext, Deep: c.Binds(name), Unsure: unsure != nil}
		want, err := w.docker.want(name)
		if err != nil {
			w.a.warn("selinux", "положенная метка", "path", name, "err", err)
		}
		p.Want = want
		out = append(out, p)
	}
	return out
}

// recipient — кому письмо; заодно называет хозяина в l. ask — задание, найденное по scope.
func (w *selinuxWatch) recipient(l *selinux.Letter, ask *cpuwatch.Job, lead string, alive map[string]session.Info) string {
	unit := l.Origin.Unit
	switch {
	case l.Origin.Scope:
		_, to, ok := w.a.forkguardCommandRecipient(forkguard.Decision{Unit: forkguard.Unit{Name: unit}}, lead)
		l.Owner = "команда бойца " + unit
		if _, live := alive[to]; ok && live {
			return to
		}
		return lead
	case ask != nil:
		l.Owner = "боец " + ask.ID + ", мастер " + ask.Master
		return jobRecipient(ask, lead, alive)
	case l.Job != "":
		to, _ := sigguardRoute(sigguard.Deny{Unit: unit}, lead, alive, w.a.letterJobs())
		l.Owner = "боец " + l.Job
		return to
	case unit == "":
		if name := scratchSession(scratchOwner(l.First), alive); l.Origin.Unknown && name != "" {
			l.Session = true
			return name
		}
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

// scratchpad — временная папка сессии, в которой лежит target.
func scratchpad(target string) session.Scratchpad {
	// Ядро дописывает к удалённому файлу « (deleted)».
	pad, _ := session.ParseScratchpad(strings.TrimSuffix(target, " (deleted)"))
	return pad
}

// scratchOwner — временная папка сессии в цели отказа, если его дала программа пользователя: вместо хозяина, который не
// нашёлся. Системная служба (dbus-broker) сама пишет в файлы сессий, и сессия её не остановит.
func scratchOwner(d selinux.Denial) session.Scratchpad {
	if !strings.HasPrefix(d.SContext, "unconfined_u:unconfined_r:") {
		return session.Scratchpad{}
	}
	return scratchpad(d.Target)
}

// scratchSession — живая сессия с временной папкой pad; пусто — такой нет.
func scratchSession(pad session.Scratchpad, alive map[string]session.Info) string {
	for _, name := range slices.Sorted(maps.Keys(alive)) {
		if s := alive[name].SessionID; s != "" && pad.Of(s) {
			return name
		}
	}
	return ""
}

// hint — чей файл назван в отказе: сессия по её временной папке или задание бойца.
func (w *selinuxWatch) hint(target string, alive map[string]session.Info) string {
	pad := scratchpad(target)
	if name := scratchSession(pad, alive); name != "" {
		return "файл сессии " + name
	}
	if pad.ID != "" {
		return "файл сессии " + pad.ID + " проекта " + pad.Project + ", среди живых её нет"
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
		for _, s := range w.cases.series {
			if !s.letterAt.IsZero() {
				w.sendLetter(s)
			}
		}
	}
	for _, s := range w.cases.series {
		w.close(s)
	}
}

// agentScopeProcs — процессы scope в agents.slice; пусто — scope уже нет.
func (a *app) agentScopeProcs(unit string) ([]int, error) {
	slice := fmt.Sprintf("/user.slice/user-%d.slice/user@%d.service/agents.slice", a.uid, a.uid)
	procs, err := proc.ReadCgroupProcs(a.ceilingCgroupRoot(), filepath.Join(slice, unit))
	if errors.Is(err, fs.ErrNotExist) {
		if _, err := os.Stat(filepath.Join(a.ceilingCgroupRoot(), slice)); err != nil {
			return nil, fmt.Errorf("процессы %s: %w", unit, err)
		}
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("процессы %s: %w", unit, err)
	}
	return procs, nil
}
