// Package codexwatch — сторож недельного лимита Codex по каждой учётке отдельно (Account): запись прогноза за ~2 ч до 100%, когда 100% наступит раньше
// планового сброса с простоем больше суток и есть досрочный сброс, и запись при 100%. Без «да» на окно сброс не
// делает: исполнитель досрочного сброса — aguard при 100%, если в файле одобрений есть строка «да»;
// правило лида — skills/coordinator/SKILL.md, раздел «Лимиты и темп».
//
// Замер — чтение account/rateLimits/read у codex app-server раз в шаг; темп — больший из наклонов за 30 мин и
// за 2 ч: раннее письмо дешевле позднего (противник замысла 02.11: разгон с 2 до 10 %/ч и разгон сразу после
// сброса окна по одному двухчасовому наклону видны поздно).
package codexwatch

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/aiseeq/aguard/internal/bgtask"
	"github.com/aiseeq/aguard/internal/policy"
	"github.com/aiseeq/akit/v2/atomicfile"
	"github.com/aiseeq/akit/v2/deliver"
)

const (
	ModeOff   = bgtask.ModeOff
	ModeLog   = bgtask.ModeLog
	ModeAlert = bgtask.ModeAlert
)

// Окна темпа: наклон берётся по самому старому замеру окна, если он старше половины окна. usedPercent — целое,
// разница двух замеров врёт до 1 п.п.; на коротком окне это ±30 % темпа (4,5 %/ч за 30 мин — 2 или 3 п.п.), поэтому
// в нём берётся только несомненный рост: разница минус 1 п.п.
var rateWindows = []struct {
	span  time.Duration
	slack float64
}{{30 * time.Minute, 1}, {2 * time.Hour, 0}}

// keep — для сравнения учёток нужна точка до начала двухчасового окна.
const keep = 3 * time.Hour

// windowDrop — падение расхода между замерами, после которого окно считается новым: больше погрешности целого процента.
const windowDrop = 5

// Account — учётка OpenAI на хосте: свои CODEX_HOME, лимит и окно, состояние и файл «да». Список — как hostAccounts в
// worker (llmark tool/cmd/worker/codexaccounts.go; лид 03.11 по слову пользователя о второй подписке, decisions.md
// openai-luna-only). Файл «да» у каждой свой: строка на окно одной учётки не взводит другую, даже если их resetsAt
// сошлись ближе допуска минуты, а кредит тратится всерьёз.
type Account struct {
	Name      string // имя в письмах и файле состояния; как в job.json worker
	Home      string // CODEX_HOME app-server: чтение и consume
	Approvals string // «да» пользователя на окно: строка `<resetsAt RFC3339><TAB><источник>` (формат Сна, dream 0a3b072)
}

// Config — раздел [codex] конфига aguard.
type Config struct {
	Mode     string          `toml:"mode"`
	BothMode string          `toml:"both_mode"`
	Interval policy.Duration `toml:"interval"` // шаг замера
	Fast     policy.Duration `toml:"fast"`     // шаг у самых 100%: прогноз ближе Near или used ≥ 99
	Near     policy.Duration `toml:"near"`     // прогноз 100% ближе этого — шаг Fast
	Warn     policy.Duration `toml:"warn"`     // запись прогноза, если до 100% ближе этого
	MinIdle  policy.Duration `toml:"min_idle"` // простой до планового сброса, с которого сброс стоит предлагать
	Codex    string          `toml:"codex"`    // путь к codex (app-server)
	// Accounts — не из файла: BurntSushi кладёт массив поверх умолчания, и незаданный approvals достался бы от другой учётки.
	Accounts   []Account `toml:"-"`
	Tk         string    `toml:"tk"`          // путь к tk: исход взвода — строкой в тикет
	TicketRoot string    `toml:"ticket_root"` // папка, где tk ищет тикет
	Ticket     string    `toml:"ticket"`      // тикет исходов взвода
	Lead       string    `toml:"-"`
	SendAuth   bool      `toml:"-"`
}

// Default — шаг 10 мин: одно чтение ~1,5 с CPU и 230 МБ RSS на 8 с (замер 02.11), 144 в сутки; при темпе 02.11
// (~4,5 %/ч) за шаг уходит меньше 1 %, прогноз появляется за 2 ч с точностью ±10 мин. У самых 100% — шаг 2 мин:
// запись о 100% появляется не позже 2 мин после него.
func Default(home string) Config {
	return Config{Mode: ModeAlert, BothMode: ModeAlert, Interval: policy.Duration(10 * time.Minute), Fast: policy.Duration(2 * time.Minute),
		Near: policy.Duration(30 * time.Minute), Warn: policy.Duration(2 * time.Hour), MinIdle: policy.Duration(24 * time.Hour),
		Codex: home + "/.local/bin/codex", // релизный бинарь, не npm-пакет (тикет codex-path-from-binary)
		// codexlimit.Accounts зависит от необязательного файла корней и может исключить personal;
		// обе учётки должны проверяться даже без этого файла.
		Accounts: []Account{
			{Name: "work", Home: home + "/.codex", Approvals: home + "/.claude/improve/state/codex-reset-approved.tsv"},
			{Name: "personal", Home: home + "/.codex-personal", Approvals: home + "/.claude/improve/state/codex-reset-approved-personal.tsv"},
		},
		Tk: home + "/bin/tk", TicketRoot: home + "/git", Ticket: "codex-limit-reset"}
}

// Validate проверяет режим и шаги и раскрывает путь codex.
func (c *Config) Validate(home string) error {
	if c.Mode != ModeOff && c.Mode != ModeLog && c.Mode != ModeAlert {
		return fmt.Errorf("codex.mode = %q: off, log или alert", c.Mode)
	}
	if c.BothMode != ModeOff && c.BothMode != ModeLog && c.BothMode != ModeAlert {
		return fmt.Errorf("codex.both_mode = %q: off, log или alert", c.BothMode)
	}
	if c.Fast.D() < 30*time.Second || c.Interval.D() < c.Fast.D() {
		return errors.New("codex.fast >= 30s, codex.interval >= codex.fast")
	}
	if c.Near.D() <= 0 || c.Warn.D() < c.Near.D() || c.MinIdle.D() <= 0 {
		return errors.New("codex.near > 0, codex.warn >= codex.near, codex.min_idle > 0")
	}
	for _, p := range []*string{&c.Codex, &c.Tk, &c.TicketRoot} {
		*p = policy.ExpandHome(*p, home)
	}
	if c.Codex == "" || c.Tk == "" || c.TicketRoot == "" || c.Ticket == "" {
		return errors.New("codex.codex, codex.tk, codex.ticket_root и codex.ticket не пусты")
	}
	return nil
}

// EarlyResetDeadline — latest time at which an early reset can be consumed.
// decide requires the current time to be strictly before this deadline.
func (c *Config) EarlyResetDeadline(resetsAt time.Time) time.Time {
	return resetsAt.Add(-c.MinIdle.D())
}

// Reading — один замер лимита.
type Reading struct {
	Account   Account
	Others    string // запас других учёток для писем: " Другие учётки: …" (Others); пусто — других нет
	At        time.Time
	Used      float64   // usedPercent недельного окна
	ResetsAt  time.Time // плановый сброс окна
	Allowed   bool      // ordinaryUsageAllowed
	Available int       // доступных досрочных сбросов
	Armed     string    // «да» пользователя на это окно (источник из файла одобрений); пусто — не взведено
	// ArmRejected — строка «да» на окно в файле есть, но не держится на реплике пользователя: причина отказа.
	ArmRejected string
	// ArmUnavailable — ссылка tl не проверена из-за сбоя tl; наличие строки неизвестно.
	ArmUnavailable string
}

// Sample — замер в истории окна.
type Sample struct {
	At   time.Time `json:"at"`
	Used float64   `json:"used"`
}

// State — окно лимита и отправленное в нём; на диске между проходами.
type State struct {
	ResetsAt time.Time `json:"resets_at"`
	Samples  []Sample  `json:"samples"`
	Warned   bool      `json:"warned"`           // прогноз записан в журнал
	Full     bool      `json:"full"`             // 100% записано в журнал
	Blocked  bool      `json:"blocked"`          // запрет обычной работы записан в журнал
	NoCredit bool      `json:"no_credit"`        // строка «сброса нет» записана
	Rejected bool      `json:"rejected"`         // письмо об отклонённой строке «да» отправлено
	Denied   bool      `json:"denied,omitempty"` // последний замер: обычная работа запрещена (said не берёт учётку)
	Reset    Reset     `json:"reset"`            // взвод: ключ consume и исход в этом окне
	// Pending — исходы взвода, ещё не записанные в тикет; переживают смену окна.
	Pending []Delivery `json:"pending,omitempty"`
}

func LoadState(path string) (State, error) { return load[State](path) }

func (s *State) Save(path string) error { return save(path, s) }

// load — JSON из path; файла нет — нулевое значение.
func load[T any](path string) (T, error) {
	var v T
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return v, nil
	}
	if err != nil {
		return v, fmt.Errorf("состояние codex: %w", err)
	}
	if err := json.Unmarshal(b, &v); err != nil {
		return v, fmt.Errorf("состояние codex %s: %w", path, err)
	}
	return v, nil
}

func save(path string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("сериализация состояния codex: %w", err)
	}
	if err := atomicfile.Write(path, b, 0o600); err != nil {
		return fmt.Errorf("состояние codex: %w", err)
	}
	return nil
}

// Kind — вид решения прохода.
type Kind string

const (
	KindWarn     Kind = "warn"      // строка журнала: прогноз 100% близко
	KindFull     Kind = "full"      // строка журнала: 100%
	KindBlocked  Kind = "blocked"   // строка журнала: обычная работа запрещена, хотя не 100%
	KindNoCredit Kind = "no_credit" // строка журнала: досрочно кончится, но сброса нет
	KindRejected Kind = "rejected"  // письмо: строка «да» отклонена
)

// Notice — запись в журнал; KindRejected дополнительно требует письма лиду.
type Notice struct {
	Kind    Kind
	Message string
}

// UnsentRejected снимает флаг письма rejected, которое не ушло: следующий проход отправит его снова.
func (s *State) UnsentRejected() { s.Rejected = false }

// Forecast — темп и прогноз 100% по истории окна.
type Forecast struct {
	Rate float64   // %/ч; 0 — темпа нет (мало истории или расхода)
	At   time.Time // когда будет 100%; нулевое — прогноза нет
}

// Apply добавляет замер в историю и решает, что написать. Смена resetsAt (сброс окна по плану или consume) —
// история и флаги окна заново.
//
// Взвод: при used ≥ 100, простое больше MinIdle и «да» на окно (r.Armed) — Consume в ответе вместо письма «пора»;
// ключ идемпотентности окна создаётся здесь, до вызова. Вызов и его исход — Called и Done.
func (s *State) Apply(r Reading, c *Config) (Forecast, []Notice, bool) {
	s.record(r)
	f := s.forecast(r)
	out, consume := s.decide(r, f, c)
	for i := range out { // решение о сбросе — с запасом других учёток: простой этой не значит простой бойцов
		out[i] = Notice{out[i].Kind, out[i].Message + r.Others}
	}
	if r.ArmRejected != "" && !s.Rejected { // письмо лиду — только о строке, без сведений о лимитах
		s.Rejected = true
		out = append([]Notice{{KindRejected, rejectedText(r)}}, out...)
	}
	return f, out, consume
}

// record — замер в историю; новое окно — история и флаги заново, неотправленные исходы взвода — с собой.
func (s *State) record(r Reading) {
	// новое окно: другой плановый сброс или расход упал — недельное окно фиксировано, расход в нём только растёт
	// (consume 02.11 сменил resetsAt, но падение расхода при том же resetsAt не должно оставлять флаги прошлого окна)
	sameReset := SameWindow(r.ResetsAt, s.ResetsAt)
	last := r.Used
	if len(s.Samples) > 0 {
		last = s.Samples[len(s.Samples)-1].Used
	}
	if !sameReset || r.Used < last-windowDrop {
		pending := s.Pending
		if s.Reset.Key != "" && s.Reset.Called && s.Reset.Outcome == "" {
			pending = append(pending, Delivery{Message: lostText(r.Account, s.ResetsAt, r.ResetsAt, last, r.Used, s.Reset.Key), At: r.At,
				Note: "aguard: consume учётки " + r.Account.Name + " вызывался без ответа, затем окно сменилось — сброс, видимо, прошёл; idempotencyKey " +
					s.Reset.Key})
		}
		var keep Reset
		if sameReset { // «да» — на resetsAt: тот же resetsAt — тот же взвод и ключ, иначе второй consume потратит второй кредит
			keep = s.Reset
			keep.Spent = true // расход упал — окно сброшено (нами или другим): «да» на окно — один сброс
		}
		*s = State{ResetsAt: r.ResetsAt, Pending: pending, Reset: keep}
	}
	s.Samples = append(s.Samples, Sample{At: r.At, Used: r.Used})
	s.Denied = !r.Allowed
	cut := 0
	for cut < len(s.Samples) && r.At.Sub(s.Samples[cut].At) > keep {
		cut++
	}
	s.Samples = s.Samples[cut:]
}

// decide — уведомления прохода и нужен ли consume.
func (s *State) decide(r Reading, f Forecast, c *Config) ([]Notice, bool) {
	idle := r.ResetsAt.Sub(r.At)
	var out []Notice
	switch {
	// без действующего «да» consume не зовётся и после вызова без ответа: кредит тратится только со сбросом, а сброс
	// сдвигает resetsAt на дни — в том же окне прошлый вызов кредит не потратил, и повтор с тем же ключом второго не
	// потратит (проверка 3 взвода 02.11: удержание взвода нарушало «только с «да»»).
	case r.Used >= 100 && r.Armed != "" && r.At.Before(c.EarlyResetDeadline(r.ResetsAt)):
		return s.armed(r, idle)
	case r.Used >= 100:
		if !s.Full && idle > c.MinIdle.D() && (r.Available > 0 || s.Warned) {
			s.Full = true
			msg := fullText(r, idle)
			if s.Reset.Called && s.Reset.Outcome == "" { // «да» не совпало после вызова без ответа: один ключ на оба исполнителя
				msg += fmt.Sprintf(" aguard уже вызывал consume в этом окне без ответа; при новой строке «да» aguard повторит вызов "+
					"с тем же idempotencyKey %s — второго кредита он не потратит.", s.Reset.Key)
			}
			out = append(out, Notice{KindFull, msg})
		}
	case !r.Allowed:
		if !s.Blocked {
			s.Blocked = true
			out = append(out, Notice{KindBlocked, blockedText(r)})
		}
	case !f.At.IsZero() && f.At.Sub(r.At) <= c.Warn.D() && r.ResetsAt.Sub(f.At) > c.MinIdle.D():
		if r.Available == 0 {
			if !s.NoCredit && !s.Warned { // после письма 1 о пропаже кредита скажет письмо «100%»
				s.NoCredit = true
				out = append(out, Notice{KindNoCredit, noCreditText(r, f)})
			}
		} else if !s.Warned {
			s.Warned = true
			out = append(out, Notice{KindWarn, warnText(r, f)})
		}
	}
	return out, false
}

// armed — 100% во взведённом окне: consume тем же ключом до исхода; кредит пропал до вызова — письмо «100%».
func (s *State) armed(r Reading, idle time.Duration) ([]Notice, bool) {
	switch {
	case s.Reset.Spent:
		// после вызова (с исходом или без ответа) расход упал и снова 100% в том же resetsAt: взвод израсходован — письмо,
		// как без взвода, consume нет
		if s.Full || (r.Available == 0 && !s.Warned) {
			return nil, false
		}
		s.Full = true
		un := r
		un.Armed = ""
		return []Notice{{KindFull, fullFacts(un, idle) + " " + spentText(s.Reset)}}, false
	case s.Reset.Outcome != "":
		return nil, false
	case r.Available == 0 && !s.Reset.Called: // consume ничего не даст
		if s.Full {
			return nil, false
		}
		s.Full = true
		return []Notice{{KindFull, fullText(r, idle)}}, false
	}
	if s.Reset.Key == "" {
		s.Reset.Key = deliver.NewUUID() // UUID v4: его советует схема app-server для idempotencyKey
	}
	return nil, true
}

// forecast — больший из наклонов окон rateWindows; окно без замера старше его половины не считается.
func (s *State) forecast(r Reading) Forecast {
	var rate float64
	for _, w := range rateWindows {
		for _, p := range s.Samples {
			age := r.At.Sub(p.At)
			if age > w.span {
				continue
			}
			if age >= w.span/2 {
				rate = max(rate, (r.Used-p.Used-w.slack)/age.Hours())
			}
			break
		}
	}
	if rate <= 0 || r.Used >= 100 {
		return Forecast{Rate: rate}
	}
	return Forecast{Rate: rate, At: r.At.Add(time.Duration((100 - r.Used) / rate * float64(time.Hour)))}
}

// Step — шаг до следующего замера: Fast, когда прогноз 100% ближе Near и при 100% что-то будет (письмо «100%» или
// consume), иначе Interval. Порога по проценту нет: на паузе у 99% темп падает до нуля, и шаг — Interval (проверка
// 02.11: при «used ≥ 99» пауза на 99% давала 355 чтений по 2 мин за 12 ч, то же — без кредита и при простое меньше
// суток, когда при 100% писать нечего).
func (s *State) Step(r Reading, f Forecast, c *Config) time.Duration {
	if r.Used >= 100 || f.At.IsZero() || f.At.Sub(r.At) > c.Near.D() {
		return c.Interval.D()
	}
	if r.ResetsAt.Sub(f.At) <= c.MinIdle.D() {
		return c.Interval.D()
	}
	armed := r.Armed != "" && s.Reset.Outcome == "" && !s.Reset.Spent
	if armed || (!s.Full && (r.Available > 0 || s.Warned)) {
		return c.Fast.D()
	}
	return c.Interval.D()
}

func local(t time.Time) string { return t.Local().Format("02.01 15:04 MST") }

func days(d time.Duration) string { return fmt.Sprintf("%.1f сут", d.Hours()/24) }

// who — учётка и её CODEX_HOME.
func who(a Account) string {
	return fmt.Sprintf("aguard codex: учётка %s (CODEX_HOME=%s):", a.Name, a.Home)
}

func warnText(r Reading, f Forecast) string {
	head := fmt.Sprintf("%s недельный лимит Codex — %.0f%%, при темпе %.1f %%/ч 100%% около %s; плановый сброс %s, "+
		"простой %s; досрочных сбросов доступно: %d.", who(r.Account), r.Used, f.Rate, local(f.At), local(r.ResetsAt),
		days(r.ResetsAt.Sub(f.At)), r.Available)
	if r.Armed != "" {
		return head + fmt.Sprintf(" Сброс взведён («да» на окно: %s).", r.Armed)
	}
	return head + approvalTail(r)
}

func fullFacts(r Reading, idle time.Duration) string {
	return fmt.Sprintf("%s недельный лимит Codex — %.0f%%; плановый сброс %s, простой %s; досрочных сбросов доступно: %d.",
		who(r.Account), r.Used, local(r.ResetsAt), days(idle), r.Available)
}

func approvalTail(r Reading) string {
	if r.ArmRejected != "" {
		return fmt.Sprintf(" Строка «да» на это окно (плановый сброс %s) в файле одобрений %s есть, но aguard её не "+
			"принял: %s. Удалите эту строку из файла и запишите заново через `aguard codex approve` по реплике пользователя (coordinator, «Лимиты и темп»): пока она есть, approve на это окно отвечает «уже есть».",
			r.ResetsAt.Local().Format("02.01 15:04"), r.Account.Approvals, r.ArmRejected)
	}
	return fmt.Sprintf(" Строки «да» на это окно (плановый сброс %s) в файле одобрений %s нет.",
		r.ResetsAt.Local().Format("02.01 15:04"), r.Account.Approvals)
}

// rejectedText — письмо лиду: строку «да» учётки aguard не принял, её надо переписать.
func rejectedText(r Reading) string {
	return fmt.Sprintf("aguard codex: учётка %s:%s", r.Account.Name, approvalTail(r))
}

func fullText(r Reading, idle time.Duration) string {
	facts := fullFacts(r, idle)
	if r.Available == 0 && r.Armed != "" {
		return facts + fmt.Sprintf(" Сброс взведён («да»: %s).", r.Armed)
	}
	if r.Available == 0 {
		return facts + " Свободных досрочных сбросов нет."
	}
	if r.ArmUnavailable != "" {
		return facts + " Проверка строки «да» недоступна: " + r.ArmUnavailable + "."
	}
	return facts + approvalTail(r)
}

func blockedText(r Reading) string {
	return fmt.Sprintf("%s обычная работа Codex запрещена (ordinaryUsageAllowed=false), хотя недельный лимит — "+
		"%.0f%%, не 100%%; плановый сброс %s. Это не случай досрочного сброса: consume по решению — только при 100%%.",
		who(r.Account), r.Used, local(r.ResetsAt))
}

func noCreditText(r Reading, f Forecast) string {
	return fmt.Sprintf("учётка %s: недельный лимит Codex кончится около %s (%.0f%%, %.1f %%/ч), раньше планового сброса %s, но досрочных "+
		"сбросов нет", r.Account.Name, local(f.At), r.Used, f.Rate, local(r.ResetsAt))
}
