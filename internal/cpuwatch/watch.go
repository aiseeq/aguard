package cpuwatch

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/aiseeq/aguard/internal/bgtask"
	"github.com/aiseeq/aguard/internal/policy"
)

// Режимы — те же, что у bgtask: ModeOff — выключено, ModeLog — только журнал «написал бы», ModeAlert — письма
// мастерам и лиду.
const (
	ModeOff              = bgtask.ModeOff
	ModeLog              = bgtask.ModeLog
	ModeAlert            = bgtask.ModeAlert
	DefaultOverloadRatio = 1.5
)

// Config — раздел [cpu] конфига aguard.
type Config struct {
	Mode          string  `toml:"mode"`
	OverloadRatio float64 `toml:"overload_ratio"` // порог LA1 относительно числа потоков
	Underload     bool    `toml:"underload"`      // включить тревогу о низкой загрузке при непустой очереди
	// UnderloadBelow — недогрузка, когда load average за минуту ниже этого числа; одно на все машины.
	UnderloadBelow  float64           `toml:"underload_below"`
	Interval        policy.Duration   `toml:"interval"`         // как часто читать load average и, в перегрузку, снимать готовые потоки
	After           policy.Duration   `toml:"after"`            // задержка письма после начала перегрузки
	Repeat          policy.Duration   `toml:"repeat"`           // нижняя граница между письмами адресату в разных эпизодах
	UnderloadAfter  policy.Duration   `toml:"underload_after"`  // задержка письма о недогрузке
	UnderloadRepeat policy.Duration   `toml:"underload_repeat"` // повтор письма о недогрузке
	Notify          float64           `toml:"notify"`           // мастеру — если его готовых задач в снимке не меньше этой доли потоков машины
	Hosts           []string          `toml:"hosts"`            // машины по ssh сверх своей
	Workers         string            `toml:"workers"`          // папка заданий worker
	Strays          StrayConfig       `toml:"strays"`           // процессы без родителя (stray.go)
	SpinnerAfter    policy.Duration   `toml:"spinner_after"`    // минимальный возраст долгого процесса
	SpinnerCPU      float64           `toml:"spinner_cpu"`      // доля одного ядра между проходами
	SpinnerIO       int64             `toml:"spinner_io"`       // максимум rchar+wchar
	Containers      map[string]string `toml:"-"`                // [io.owners]: контейнер по имени → мастер
	Lead            string            `toml:"-"`
	SendAuth        bool              `toml:"-"`
}

// Default — замер раз в минуту, сигнал с первого замера и один раз за эпизод каждому адресату; Repeat в 10 минут
// сдерживает дребезг у порога, но даёт отдельный сигнал следующей волне через 12 минут. Недогрузка сохраняет прежние
// интервалы: UnderloadAfter 10 минут и UnderloadRepeat 30 минут.
// Мастеру — от четверти потоков машины (ноут — 6 задач из 22), PC по ssh.
func Default(home string) Config {
	return Config{
		Mode: ModeAlert, Interval: policy.Duration(time.Minute), After: policy.Duration(0),
		OverloadRatio: DefaultOverloadRatio, Underload: true, UnderloadBelow: 8, UnderloadAfter: policy.Duration(10 * time.Minute), UnderloadRepeat: policy.Duration(30 * time.Minute),
		Repeat: policy.Duration(10 * time.Minute), Notify: 0.25, Hosts: DefaultHosts(), Workers: home + "/.local/state/worker",
		Strays: DefaultStrays(), SpinnerAfter: policy.Duration(10 * time.Minute), SpinnerCPU: 0.8, SpinnerIO: 1 << 20,
	}
}

// DefaultHosts is the shared default for remote CPU and forkguard observers.
func DefaultHosts() []string { return []string{"pc"} }

func positiveFinite(x float64) bool { return x > 0 && !math.IsInf(x, 0) }

// Validate проверяет раздел.
func (c *Config) Validate(home string) error {
	if c.Mode != ModeOff && c.Mode != ModeLog && c.Mode != ModeAlert {
		return fmt.Errorf("cpu.mode = %q: off, log или alert", c.Mode)
	}
	// repeat меньше interval допустим: письмо и так одно на эпизод; прежний запрет при умолчании repeat 10 мин отвергал
	// весь конфиг с interval дольше 10 мин (повторная приёмка 1221-2231).
	if c.Interval.D() < 10*time.Second || c.Repeat.D() <= 0 || c.After.D() < 0 || c.UnderloadAfter.D() < 0 || c.UnderloadRepeat.D() <= 0 {
		return errors.New("cpu.interval >= 10s, cpu.repeat и cpu.underload_repeat > 0, cpu.after и cpu.underload_after >= 0")
	}
	if !positiveFinite(c.UnderloadBelow) {
		return errors.New("cpu.underload_below должен быть положительным конечным числом; выключить тревогу — cpu.underload = false")
	}
	if !positiveFinite(c.OverloadRatio) {
		return errors.New("cpu.overload_ratio должен быть положительным конечным числом")
	}
	if c.Notify <= 0 || c.Notify > 1 {
		return errors.New("cpu.notify в (0, 1]")
	}
	if c.SpinnerAfter.D() <= 0 || c.SpinnerCPU <= 0 || c.SpinnerCPU > 1 || c.SpinnerIO <= 0 {
		return errors.New("cpu.spinner_after и cpu.spinner_io должны быть положительными, cpu.spinner_cpu — в (0, 1]")
	}
	c.Workers = policy.ExpandHome(c.Workers, home)
	return c.Strays.Validate()
}

// Host — серия высокого минутного load average одной машины и кому уже писали.
type Host struct {
	Name  string               // как машину называть в письмах: «ноут», «pc»
	since time.Time            // начало перегрузки: первый из замеров подряд с перегрузкой; нуль — не перегружена
	sent  map[string]time.Time // кому и когда писали о машине: переживает конец перегрузки, иначе перегрузка у порога
	// (кончилась — снова началась) сбрасывала бы repeat и слала письма каждый замер (ревью 5572a22, 27.10)
	told        map[string]bool // кому писали в эту перегрузку
	last        time.Time       // прошлый удачный замер
	broken      bool            // после него замер не удался
	Every       time.Duration   // интервал замеров: пропуск дольше двух — серия прервана
	Down        bool            // прошлый замер не удался: о сбое пишется раз, а не каждый проход
	underSince  time.Time
	underOwn    time.Time // с какого замера этой серии своя очередь непуста; нуль — пуста
	underLast   time.Time
	underSent   time.Time
	underBroken bool
}

// State — сохраняемая часть окна перегрузки.
type State struct {
	Since       time.Time            `json:"since,omitzero"`
	Last        time.Time            `json:"last,omitzero"`
	Sent        map[string]time.Time `json:"sent,omitempty"`
	Told        map[string]bool      `json:"told,omitempty"`
	Broken      bool                 `json:"broken,omitempty"`
	UnderSince  time.Time            `json:"under_since,omitzero"`
	UnderOwn    time.Time            `json:"under_own,omitzero"`
	UnderLast   time.Time            `json:"under_last,omitzero"`
	UnderSent   time.Time            `json:"under_sent,omitzero"`
	UnderBroken bool                 `json:"under_broken,omitempty"`
}

// State возвращает копию состояния окна для сохранения.
func (h *Host) State() State {
	return State{Since: h.since, Last: h.last, Sent: maps.Clone(h.sent), Told: maps.Clone(h.told), Broken: h.broken,
		UnderSince: h.underSince, UnderOwn: h.underOwn, UnderLast: h.underLast, UnderSent: h.underSent, UnderBroken: h.underBroken}
}

// Restore восстанавливает окно из ранее сохранённого состояния.
func (h *Host) Restore(s State) {
	h.since, h.last, h.sent, h.told, h.broken = s.Since, s.Last, maps.Clone(s.Sent), maps.Clone(s.Told), s.Broken
	h.underSince, h.underOwn, h.underLast, h.underSent, h.underBroken = s.UnderSince, s.UnderOwn, s.UnderLast, s.UnderSent, s.UnderBroken
}

// UnderloadSample contains the observations that define underload.
type UnderloadSample struct {
	At         time.Time
	Avg1       float64
	Queued     int
	Sent       int           // на PC: сколько из Queued отправлено с ноутбука
	SentWait   time.Duration // сколько ждёт самая старая из Sent, по часам PC
	Away       int           // на ноутбуке: сколько отправленных с него задач ждёт в очередях других машин
	AwayWait   time.Duration // сколько ждёт самая старая из Away
	AwayLoad   string        // нагрузка этих машин для письма: «pc LA1 22.88»
	Suppressed bool
}

// Waiting — ждущие задачи, из-за которых машина считается недогруженной: своя очередь, а при пустой — чужая.
func (s UnderloadSample) Waiting() int {
	if s.Queued > 0 {
		return s.Queued
	}
	return s.Away
}

// AddAway дополняет замер ноутбука замером машины host. Её тихий режим держит очередь намеренно и в счёт не идёт.
func (s *UnderloadSample) AddAway(host string, o UnderloadSample) {
	if o.Sent == 0 || o.Suppressed {
		return
	}
	s.Away += o.Sent
	s.AwayWait = max(s.AwayWait, o.SentWait)
	if s.AwayLoad != "" {
		s.AwayLoad += ", "
	}
	s.AwayLoad += fmt.Sprintf("%s LA1 %.2f", host, o.Avg1)
}

// IsUnderload is the shared underload predicate used by the tracker and diagnostics.
func (s UnderloadSample) IsUnderload(below float64) bool {
	return !s.Suppressed && s.Waiting() > 0 && s.Avg1 < below
}

type UnderloadVerdict struct {
	Under   bool
	Started bool
	Ended   time.Time
	Lasted  time.Duration
	Since   time.Time // начало серии
	Own     time.Time // с какого замера серии своя очередь непуста; нуль — пуста
	Sample  UnderloadSample
}

// OwnLong — пора писать о своей очереди: при низкой нагрузке она непуста весь срок.
func (v UnderloadVerdict) OwnLong(now time.Time, after time.Duration) bool {
	return v.Under && !v.Own.IsZero() && now.Sub(v.Own) >= after
}

// AwayLong — пора писать об отправленных задачах. На другой машине они сменяются и при исправной работе, поэтому кроме
// срока серии нужна задача, которая сама ждёт столько же.
func (v UnderloadVerdict) AwayLong(now time.Time, after time.Duration) bool {
	return v.Under && v.Sample.Away > 0 && now.Sub(v.Since) >= after && v.Sample.AwayWait >= after
}

// JudgeUnderload tracks consecutive samples where LA1 is below the configured threshold,
// the graft queue is nonempty or tasks sent from here wait on another machine, and akit quiet/half modes are inactive.
func (h *Host) JudgeUnderload(s UnderloadSample, below float64) UnderloadVerdict {
	v := UnderloadVerdict{Under: s.IsUnderload(below), Sample: s}
	if !h.underSince.IsZero() && (h.underBroken || h.Every > 0 && s.At.Sub(h.underLast) > 2*h.Every) {
		v.Ended, v.Lasted, h.underSince = h.underSince, h.underLast.Sub(h.underSince), time.Time{}
	}
	h.underBroken, h.underLast = false, s.At
	switch {
	case v.Under && h.underSince.IsZero():
		h.underSince, v.Started = s.At, true
	case !v.Under && !h.underSince.IsZero():
		v.Ended, v.Lasted, h.underSince = h.underSince, s.At.Sub(h.underSince), time.Time{}
	}
	switch {
	case !v.Under || s.Queued == 0:
		h.underOwn = time.Time{}
	case v.Started || h.underOwn.IsZero():
		h.underOwn = s.At
	}
	if v.Under {
		v.Since, v.Own = h.underSince, h.underOwn
	}
	return v
}

// BreakUnderload terminates a consecutive underload series after a failed sample.
func (h *Host) BreakUnderload() { h.underBroken = true }

func (h *Host) UnderloadDue(now time.Time, repeat time.Duration) bool {
	return h.underSent.IsZero() || now.Sub(h.underSent) >= repeat
}

func (h *Host) UnderloadSent(now time.Time) { h.underSent = now }

// Break — замер не удался: перегрузка «подряд» прервана, следующая считается с нуля (иначе после получаса без ssh
// письмо говорило бы «перегружен 31 мин подряд» по двум замерам; проверка тикета cpu-loadavg 28.10).
func (h *Host) Break() { h.broken = true }

// Load — готовые потоки владельца в снимке.
type Load struct {
	Owner Owner
	N     int
	CPU   float64 // ядра, занятые в среднем за интервал
	Comms []Comm
}

// Comm — процесс владельца и его готовые потоки.
type Comm struct {
	Name  string
	N     int
	Procs int
}

// Spinner — процесс владельца, долго занятый CPU при малом rchar+wchar.
type Spinner struct {
	Pid          int
	Owner        Owner
	Cmd          string
	Age          time.Duration
	StartedAt    time.Time
	Rchar, Wchar int64
}

// SpinnerQualifies — общий порог для локальных и удалённых процессов.
func SpinnerQualifies(age time.Duration, cpuRate float64, ioKnown bool, rchar, wchar int64, cfg *Config) bool {
	return age >= cfg.SpinnerAfter.D() && cpuRate >= cfg.SpinnerCPU && ioKnown && rchar+wchar < cfg.SpinnerIO
}

// Verdict — перегрузка машины на момент замера по минутному load average; runnable — снимок для разбора владельцев.
type Verdict struct {
	Over        bool          // перегружена в этот замер
	Started     bool          // перегрузка началась в этот замер
	Ended       time.Time     // перегрузка кончилась в этот замер: когда началась
	Lasted      time.Duration // и сколько длилась: до этого замера, а при пропуске — до последнего перед ним
	Since       time.Time     // начало перегрузки: первый замер из подряд идущих
	Avg1        float64       // load average за минуту
	Runnable    int           // готовых к работе задач в момент снимка
	Threads     int
	Threshold   float64 // LA1, выше которого замер считается перегрузкой
	Loads       []Load  // снимок по владельцам, больше — раньше
	UseCPU      bool    // локальная машина: доля адресата считается по CPU, снимок остаётся пояснением
	CPUInterval float64
	CPUBusy     float64 // занятые ядра машины за интервал; 0 — неизвестно
	Spinners    []Spinner
	SnapshotErr string
}

// Long — перегрузка держится подряд не меньше after: о ней пора писать.
func (v *Verdict) Long(now time.Time, after time.Duration) bool {
	return v.Over && now.Sub(v.Since) >= after
}

// Judge — серия перегрузки по минутному load average замера s; владельцы берутся из текущего снимка s.Tasks. Кончилась — забывается,
// кому писали в эту перегрузку; когда писали — помнится (repeat).
func (h *Host) Judge(s *Sample, owner func(*Task) Owner) Verdict {
	v := Verdict{Over: s.Over(), Avg1: s.Load.Avg1, Runnable: s.Runnable, Threads: s.Threads, Threshold: s.OverloadThreshold(), CPUInterval: s.CPUInterval, SnapshotErr: s.SnapshotErr}
	if !h.since.IsZero() && (h.broken || h.Every > 0 && s.At.Sub(h.last) > 2*h.Every) { // пропуск замеров — не подряд
		v.Ended, v.Lasted, h.since, h.told = h.since, h.last.Sub(h.since), time.Time{}, nil
	}
	h.broken, h.last = false, s.At
	switch {
	case v.Over && h.since.IsZero():
		h.since, h.told, v.Started = s.At, map[string]bool{}, true
	case !v.Over && !h.since.IsZero():
		v.Ended, v.Lasted, h.since, h.told = h.since, s.At.Sub(h.since), time.Time{}, nil
	}
	if !v.Over {
		return v
	}
	v.Since, v.Loads = h.since, Owners(s.Tasks, owner)
	if s.CPUTracking {
		v.UseCPU = true
		v.Loads, v.CPUBusy = mergeCPULoads(v.Loads, s.CPULoads), s.CPUBusy
	}
	return v
}

func mergeCPULoads(snapshot, cpu []Load) []Load {
	out := append([]Load(nil), snapshot...)
	for _, c := range cpu {
		found := false
		for i := range out {
			if out[i].Owner == c.Owner {
				out[i].CPU += c.CPU
				found = true
				break
			}
		}
		if !found {
			out = append(out, c)
		}
	}
	slices.SortFunc(out, func(a, b Load) int { return cmp.Or(cmp.Compare(b.CPU, a.CPU), ownerCmp(a.Owner, b.Owner)) })
	return out
}

// Owners — готовые потоки снимка по владельцам, больше — раньше.
func Owners(tasks []Task, owner func(*Task) Owner) []Load {
	by := map[Owner]int{}
	comms := map[Owner]map[string]Comm{}
	for i := range tasks {
		t := &tasks[i]
		o := owner(t)
		by[o] += t.N
		if comms[o] == nil {
			comms[o] = map[string]Comm{}
		}
		c := comms[o][t.Comm]
		c.Name = t.Comm
		c.N += t.N
		c.Procs++
		comms[o][t.Comm] = c
	}
	var out []Load
	for o, n := range by {
		l := Load{Owner: o, N: n}
		for _, c := range comms[o] {
			l.Comms = append(l.Comms, c)
		}
		slices.SortFunc(l.Comms, func(a, b Comm) int { return cmp.Or(cmp.Compare(b.N, a.N), cmp.Compare(a.Name, b.Name)) })
		out = append(out, l)
	}
	slices.SortFunc(out, func(a, b Load) int { return cmp.Or(cmp.Compare(b.N, a.N), ownerCmp(a.Owner, b.Owner)) })
	return out
}

func ownerCmp(a, b Owner) int {
	return cmp.Or(cmp.Compare(a.Master, b.Master), cmp.Compare(a.Kind, b.Kind), cmp.Compare(a.Label, b.Label))
}

// Master — готовые потоки одного мастера в снимке: его сессия, бойцы, ферма.
type Master struct {
	Name  string
	N     int
	CPU   float64
	Parts []Load
}

// Masters — готовые потоки снимка по мастерам (больше — раньше) и всего по процессам.
func (v *Verdict) Masters() (ms []Master, total int) {
	idx := map[string]int{}
	for _, l := range v.Loads {
		total += l.N
		if l.Owner.Master == "" {
			continue
		}
		i, ok := idx[l.Owner.Master]
		if !ok {
			i = len(ms)
			idx[l.Owner.Master] = i
			ms = append(ms, Master{Name: l.Owner.Master})
		}
		ms[i].N += l.N
		ms[i].CPU += l.CPU
		ms[i].Parts = append(ms[i].Parts, l)
	}
	if v.UseCPU {
		slices.SortStableFunc(ms, func(a, b Master) int { return cmp.Or(cmp.Compare(b.CPU, a.CPU), cmp.Compare(a.Name, b.Name)) })
	} else {
		slices.SortStableFunc(ms, func(a, b Master) int { return cmp.Or(cmp.Compare(b.N, a.N), cmp.Compare(a.Name, b.Name)) })
	}
	return ms, total
}

// Recipients — кому писать по доле CPU за фактический интервал замера.
func (v *Verdict) Recipients(notify float64) []Master {
	ms, _ := v.Masters()
	var out []Master
	for _, m := range ms {
		share := float64(m.N)
		if v.UseCPU {
			share = m.CPU
		}
		if share >= notify*float64(v.Threads) {
			out = append(out, m)
		}
	}
	return out
}

// Told — сессии, которым писали в эту перегрузку: без служебных ключей «вид:адресат» (сводка лиду, строка журнала).
func (h *Host) Told() []string {
	var out []string
	for to := range h.told {
		if !strings.Contains(to, ":") {
			out = append(out, to)
		}
	}
	slices.Sort(out)
	return out
}

// Due — письмо адресату to сейчас: машина перегружена, в этой серии ему ещё не писали и с прошлого эпизода прошло
// не меньше repeat. Внутри эпизода repeat не приводит к повтору. Ключ to — адресат и вид письма: сводка лиду и письмо
// ему же как мастеру считаются порознь.
// Отметка — Sent, после отправки: не дошедшее письмо repeat не откладывает.
func (h *Host) Due(to string, now time.Time, repeat time.Duration) bool {
	if h.since.IsZero() {
		return false
	}
	if h.told[to] {
		return false
	}
	last, ok := h.sent[to]
	return !ok || now.Sub(last) >= repeat
}

// First — адресату to в эту перегрузку ещё не писали.
func (h *Host) First(to string) bool { return !h.told[to] }

// Sent отмечает письмо адресату to.
func (h *Host) Sent(to string, now time.Time) {
	if h.sent == nil {
		h.sent = map[string]time.Time{}
	}
	if h.told == nil {
		h.told = map[string]bool{}
	}
	h.sent[to], h.told[to] = now, true
}

// MasterMessage — письмо мастеру m о перегрузке машины host.
func MasterMessage(host string, v *Verdict, m *Master, now time.Time, first bool) string {
	var b strings.Builder
	state := "перегружен"
	duration := ""
	if !first {
		state = "всё ещё перегружен"
	}
	if !v.Started {
		duration = " " + policy.HumanAge(now.Sub(v.Since)) + " подряд"
	}
	if v.UseCPU {
		fmt.Fprintf(&b, "aguard: %s %s%s — load average за минуту %s при пороге %s, сейчас готовых к работе задач %d при %d потоках. Твоих по CPU за интервал замера %.2f ядра; готовых сейчас %d: %s.",
			host, state, duration, dec(v.Avg1), dec(v.Threshold), v.Runnable, v.Threads, m.CPU, m.N, parts(m.Parts))
	} else {
		fmt.Fprintf(&b, "aguard: %s %s%s — load average за минуту %s при пороге %s, сейчас готовых к работе задач %d при %d потоках. Твоих сейчас %d: %s.",
			host, state, duration, dec(v.Avg1), dec(v.Threshold), v.Runnable, v.Threads, m.N, parts(m.Parts))
	}
	b.WriteString(" Это подсказка: aguard ничего не останавливает и не понижает нагрузку; посмотри, почему твои задачи дают столько, и не добавляй новых")
	if host == HostLocal {
		b.WriteString("; тяжёлое — на PC (`worker run --pc`, `worker pc --`)")
	}
	b.WriteString(".")
	labels := graftTaskLabels(v.Loads, m.Name)
	if len(labels) > 0 {
		fmt.Fprintf(&b, "\nЗадачи graft: %s.", strings.Join(labels, ", "))
	}
	if v.SnapshotErr != "" {
		fmt.Fprintf(&b, "\nСнимок готовых задач недоступен: %s.", v.SnapshotErr)
	}
	var spinners []Spinner
	for _, s := range v.Spinners {
		if s.Owner.Master == m.Name {
			spinners = append(spinners, s)
		}
	}
	slices.SortFunc(spinners, func(a, b Spinner) int { return cmp.Or(cmp.Compare(b.Age, a.Age), cmp.Compare(a.Pid, b.Pid)) })
	for i, s := range spinners {
		if i == strayShown {
			n := len(spinners) - strayShown
			fmt.Fprintf(&b, "\n… ещё %d %s", n, russianCount(n, "долгий процесс", "долгих процесса", "долгих процессов"))
			break
		}
		machine := ""
		if host != HostLocal {
			machine = " на " + host
		}
		fmt.Fprintf(&b, "\nДолгий процесс без заметного ввода-вывода%s: pid %d, работает %d мин (с %s), команда `%s`, rchar %s, wchar %s.", machine, s.Pid, int(s.Age.Minutes()), s.StartedAt.Format("15:04"), CleanCmd(s.Cmd), policy.HumanBytes(s.Rchar), policy.HumanBytes(s.Wchar))
	}
	return b.String()
}

// LeadMessage — сводка лиду: чьи готовые задачи и кому за перегрузку написано.
func LeadMessage(host string, v *Verdict, told []string, now time.Time) string {
	ms, total := v.Masters()
	var who []string
	for _, m := range ms {
		if v.UseCPU {
			continue
		} else {
			who = append(who, m.Name+" "+fmt.Sprint(m.N))
		}
	}
	if v.UseCPU {
		who = []string{cpuLeadSummary(v, ms)}
	} else {
		byKind := map[string]int{}
		var containers []Load
		for _, l := range v.Loads {
			if l.Owner.Master == "" {
				if l.Owner.Kind == KindDocker {
					containers = append(containers, l)
				} else {
					byKind[l.Owner.Kind] += l.N
				}
			}
		}
		who = append(who, leadContainers(containers)...)
		for _, k := range slices.Sorted(maps.Keys(byKind)) {
			who = append(who, k+" "+fmt.Sprint(byKind[k]))
		}
	}
	if len(who) == 0 { // готовые кончились между чтением числа и обходом потоков
		who = []string{"в снимке готовых потоков нет"}
	}
	sent := "никому"
	if len(told) > 0 {
		sent = strings.Join(told, ", ")
	}
	duration := ""
	if !v.Started {
		duration = " " + policy.HumanAge(now.Sub(v.Since)) + " подряд"
	}
	message := fmt.Sprintf("aguard: %s перегружен%s — load average за минуту %s при пороге %s, сейчас готовых к работе задач %d при %d потоках (по процессам %d). Чьи: %s. Написал за перегрузку: %s.",
		host, duration, dec(v.Avg1), dec(v.Threshold), v.Runnable, v.Threads, total, strings.Join(who, ", "), sent)
	if labels := graftTaskLabels(v.Loads, ""); len(labels) > 0 {
		message += " Задачи graft: " + strings.Join(labels, ", ") + "."
	}
	if v.SnapshotErr != "" {
		message += " Снимок готовых задач недоступен: " + v.SnapshotErr + "."
	}
	return message
}

// leadContainers — контейнеры без мастера в сводке лиду: больше готовых — раньше, сверх leadContainersShown — числом.
func leadContainers(ls []Load) []string {
	slices.SortFunc(ls, func(a, b Load) int { return cmp.Or(cmp.Compare(b.N, a.N), cmp.Compare(a.Owner.Label, b.Owner.Label)) })
	var out []string
	shown := min(leadContainersShown, len(ls))
	for _, l := range ls[:shown] {
		out = append(out, l.Owner.Kind+" "+l.Owner.Label+" "+fmt.Sprint(l.N))
	}
	if rest := ls[shown:]; len(rest) > 0 {
		n := 0
		for _, l := range rest {
			n += l.N
		}
		out = append(out, fmt.Sprintf("ещё %d %s с %d готовыми", len(rest), russianCount(len(rest), "контейнер", "контейнера", "контейнеров"), n))
	}
	return out
}

const leadContainersShown = 5

func graftTaskLabels(loads []Load, master string) []string {
	seen := map[string]bool{}
	var labels []string
	for _, load := range loads {
		if (master != "" && load.Owner.Master != master) || !load.Owner.GraftHeavy || load.Owner.Label == "" || !strings.Contains(load.Owner.Label, ":") {
			continue
		}
		if !seen[load.Owner.Label] {
			labels = append(labels, load.Owner.Label)
			seen[load.Owner.Label] = true
		}
	}
	slices.Sort(labels)
	return labels
}

func cpuLeadSummary(v *Verdict, masters []Master) string {
	type item struct {
		label  string
		cpu    float64
		master bool
	}
	items := make([]item, 0, len(masters)+len(v.Loads))
	var total float64
	for _, m := range masters {
		if m.CPU > 0 {
			items = append(items, item{label: m.Name, cpu: m.CPU, master: true})
			total += m.CPU
		}
	}
	for _, l := range v.Loads {
		if l.Owner.Master == "" && l.CPU > 0 {
			label := l.Owner.Kind
			if l.Owner.Label != "" {
				label += " " + l.Owner.Label
			}
			items = append(items, item{label: label, cpu: l.CPU})
			total += l.CPU
		}
	}
	slices.SortFunc(items, func(a, b item) int {
		if a.cpu != b.cpu {
			return cmp.Compare(b.cpu, a.cpu)
		}
		if a.master != b.master {
			if a.master {
				return -1
			}
			return 1
		}
		return cmp.Compare(a.label, b.label)
	})
	shown := min(len(items), 8)
	parts := make([]string, 0, shown+1)
	var listed float64
	for _, it := range items[:shown] {
		parts = append(parts, fmt.Sprintf("%s %.2f ядра", it.label, it.cpu))
		listed += it.cpu
	}
	if remainder := total - listed; remainder > 0 {
		parts = append(parts, fmt.Sprintf("остальные %.2f ядра", remainder))
	}
	if missing := unattributed(v.CPUBusy, total); missing > 0 {
		parts = append(parts, fmt.Sprintf("не приписано %.2f ядра", missing))
	}
	if len(parts) == 0 {
		return "долей CPU нет"
	}
	return strings.Join(parts, ", ")
}

// unattributed — занятые ядра машины сверх суммы долей; меньше одного ядра — расхождение счёта, не потребитель.
func unattributed(busy, total float64) float64 {
	if busy-total < 1 {
		return 0
	}
	return busy - total
}

// CPUShareSummary formats the largest eight CPU owners and combines the rest.
func CPUShareSummary(loads []Load, busy float64) string {
	ordered := append([]Load(nil), loads...)
	slices.SortFunc(ordered, func(a, b Load) int { return cmp.Or(cmp.Compare(b.CPU, a.CPU), ownerCmp(a.Owner, b.Owner)) })
	shown := min(len(ordered), 8)
	parts := make([]string, 0, shown+1)
	var named, total float64
	for _, l := range ordered {
		total += l.CPU
	}
	for _, l := range ordered[:shown] {
		label := l.Owner.Master
		if l.Owner.Label != "" {
			if label != "" {
				label += "/"
			}
			label += l.Owner.Label
		}
		if label == "" {
			label = l.Owner.Kind
		}
		parts = append(parts, fmt.Sprintf("%s=%.2f", label, l.CPU))
		named += l.CPU
	}
	if total > named {
		parts = append(parts, fmt.Sprintf("прочие=%.2f", total-named))
	}
	if missing := unattributed(busy, total); missing > 0 {
		parts = append(parts, fmt.Sprintf("не приписано=%.2f", missing))
	}
	return strings.Join(parts, ",")
}

// HostLocal — своя машина в письмах.
const HostLocal = "ноут"

// parts — «боец r-t14 — 18 (compile 18); сессия — 6 (go 4, claude 2)».
func parts(ls []Load) string {
	var out []string
	for _, l := range ls {
		name := l.Owner.Kind
		if l.Owner.Label != "" {
			name += " " + l.Owner.Label
		}
		var cs []string
		for _, c := range l.Comms {
			if len(cs) < 3 {
				cs = append(cs, c.Name+" "+fmt.Sprint(c.N))
			}
		}
		if len(l.Comms) > 3 {
			extra := 0
			for _, c := range l.Comms[3:] {
				extra += c.Procs
			}
			cs = append(cs, fmt.Sprintf("ещё %d %s", extra, russianCount(extra, "процесс", "процесса", "процессов")))
		}
		if l.N == 0 && len(cs) == 0 && l.CPU > 0 {
			out = append(out, fmt.Sprintf("%s — %.2f ядра CPU", name, l.CPU))
		} else if len(cs) == 0 {
			out = append(out, name+" — "+fmt.Sprint(l.N))
		} else {
			out = append(out, name+" — "+fmt.Sprint(l.N)+" ("+strings.Join(cs, ", ")+")")
		}
	}
	return strings.Join(out, "; ")
}

func russianCount(n int, one, few, many string) string {
	n = n % 100
	if n >= 11 && n <= 14 {
		return many
	}
	switch n % 10 {
	case 1:
		return one
	case 2, 3, 4:
		return few
	default:
		return many
	}
}

// dec — load average с точностью до сотых, чтобы показывать небольшое превышение порога.
func dec(x float64) string { return fmt.Sprintf("%.2f", math.Round(x*100)/100) }
