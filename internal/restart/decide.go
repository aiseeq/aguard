package restart

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/aiseeq/aguard/internal/screen"
)

// Reason — довод против перезапуска: Code — для сравнения проверок между собой (без чисел), Text — для журнала.
type Reason struct {
	Code string `json:"code"`
	Text string `json:"text"`
}

// Texts — тексты доводов по порядку.
func Texts(rs []Reason) []string {
	texts := make([]string, len(rs))
	for i, r := range rs {
		texts[i] = Text(r)
	}
	return texts
}

// Text — текст довода; пустой Text сохраняет Code, чтобы информация не терялась.
func Text(r Reason) string {
	if r.Text != "" {
		return r.Text
	}
	return r.Code
}

// Header — начало строки с именем сессии, pid, версиями и режимом cl.
func Header(mode, name string, pid int, a Answer) string {
	head := fmt.Sprintf("%s pid=%d %s→%s %s: ", name, pid, OrDash(a.Running), OrDash(a.Installed), mode)
	if a.Stale != "" && !a.Fresh {
		head = fmt.Sprintf("%s pid=%d %s→%s, %s %s: ", name, pid, OrDash(a.Running), OrDash(a.Installed), a.Stale, mode)
	}
	return head
}

// Verdict — решение о перезапуске сессии и его доводы.
type Verdict struct {
	Restart bool `json:"restart"`
	// Lost — таймеры, унаследованные через /clear: --resume их не вернёт. Перезапуск они не держат: cl поднимает
	// сессию со строкой роли (роль ставит свои таймеры сама) и пишет каждый в журнал (тикет 20261108-2117,
	// пользователь 08.11: «вся эта инструкция либо вредна, либо бесполезна. Перезапуск cl сам бы выдал роль»).
	Lost []LostCron `json:"lost,omitempty"`
	// Fresh — версия процесса последняя и аргументы не устарели: перезапускать незачем, остальное не проверялось.
	Fresh bool `json:"fresh"`
	// ArgsStale — версия свежая, решалось ради Request.Stale: устаревших аргументов запуска или памяти.
	ArgsStale bool     `json:"args_stale,omitempty"`
	Against   []Reason `json:"against"`
}

// Key — решение без чисел: журнал пишет строку, только когда оно меняется.
func (v Verdict) Key() string {
	codes := make([]string, 0, len(v.Against)+1)
	codes = append(codes, fmt.Sprint(v.Restart, v.Fresh))
	if v.ArgsStale {
		codes = append(codes, "stale")
	}
	for _, r := range v.Against {
		codes = append(codes, r.Code)
	}
	return strings.Join(codes, ",")
}

// ttyGranularity — шаг, с которым ядро обновляет atime и mtime терминала (tty_update_time).
const ttyGranularity = 8 * time.Second

// pausedQuiet, pausedInput — тишина сессии и ввода человека, которых ждёт перезапуск после паузы по письму cl.
const (
	pausedQuiet = time.Minute
	pausedInput = 2 * time.Minute
)

// allowance — что сессии позволено и что cl сказал о ней, кроме общих правил: порог простоя, аргументы запуска.
type allowance struct {
	idle time.Duration
	// argsProblem — почему перезапуск потерял бы аргументы запуска; пусто — аргументы восстановимы.
	argsProblem string
	// paused — сессия сама встала на паузу по письму cl: вместо порога простоя — pausedQuiet и pausedInput.
	paused bool
	// typed — cl может набирать команды в живой сессии под pty.
	typed bool
	// stale — зачем перезапуск, кроме версии (Request.Stale); не пусто — перезапуск и при свежей версии.
	stale string
}

// action — что делают с живым claude: от этого зависит, что пропадёт.
type action int

const (
	// restart — SIGTERM и подъём (новая версия, сжатие и сброс без pty): умрёт всё запущенное.
	restart action = iota
	// typedCompact — /compact набором под pty: процесс тот же, фоновые задачи, суб-агенты и дети живут дальше.
	typedCompact
	// typedClear — /clear набором под pty: живые фоновые задачи, таймеры и суб-агенты держат сброс. Правило
	// rec-cl-idle-reset-compact-restart — вариант 1 «с прежними запретами (работа идёт, есть таймеры)» (пользователь
	// 26.10, tl 8d06de04:6251); суб-агенты — «я бы такое разрешил только компактить» (26.10 16:33 CET в chooks-master).
	// Прежде фон под pty сброс не держал (уведомление о конце задачи 26.10 пришло в новую беседу); расхождение с
	// правилом — cl-clear-timers-rule-diverge.
	typedClear
)

// decide — можно ли перезапускать сессию сейчас. Перезапуск — только когда ни один довод против не сработал:
// версия процесса старее установленной (или аргументы запуска устарели — p.stale), ход закончен и сессия простояла idle, нет ввода в терминал (и после конца хода), детей-процессов,
// идущих инструментов, фоновых задач, суб-агентов, будильников и аргументов, которые пропали бы. Таймеры,
// унаследованные через /clear, не держат: уходят в Verdict.Lost. Любое непрочитанное — против.
func decide(f facts, p allowance) Verdict {
	var v Verdict
	against := func(code, format string, args ...any) {
		v.Against = append(v.Against, Reason{Code: code, Text: fmt.Sprintf(format, args...)})
	}
	for _, e := range f.Errors {
		against("error", "не прочитал: %s", e)
	}
	if len(f.Errors) > 0 {
		return v
	}
	old, err := older(f.Running, f.Installed)
	if err != nil {
		against("version", "%v", err)
		return v
	}
	if !old && p.stale == "" {
		v.Fresh = true
		return v
	}
	v.ArgsStale = !old
	sessionChecks(f, restart, against)
	quiet, input := p.idle, p.idle
	if p.paused {
		quiet, input = min(quiet, pausedQuiet), min(input, pausedInput)
	}
	if f.Quiet < quiet {
		against("quiet", "тихо %s из %s", minutes(f.Quiet), minutes(quiet))
	}
	if f.TTYQuiet < input {
		against("tty", "ввод в терминал %s назад", minutes(f.TTYQuiet))
	}
	inputChecks(f, against)
	workChecks(f, restart, against)
	lossChecks(f, p, against)
	v.Lost = lostCrons(f.Transcript.Crons)
	v.Restart = len(v.Against) == 0
	return v
}

// LostCron — таймер CronCreate, который перезапуск не вернёт (Verdict.Lost) или покажет в списке сессий.
type LostCron struct {
	ID        string `json:"id"`
	Cron      string `json:"cron"`
	Prompt    string `json:"prompt"`
	Recurring bool   `json:"recurring"`
}

// lostCrons — таймеры прошлой беседы, которые подъём через --resume не вернёт.
func lostCrons(crons []cronJob) []LostCron {
	var lost []LostCron
	for _, job := range inherited(crons) {
		lost = append(lost, LostCron{ID: job.ID, Cron: job.Cron, Prompt: job.Prompt, Recurring: job.Recurring})
	}
	return lost
}

// lossChecks — новый процесс поднимется со всем, что было: будильники, аргументы запуска. Таймеры CronCreate --resume
// возвращает только свои — созданные в этой беседе и `tasks` записи session_cron_carry; унаследованные через /clear
// (`otherArmed`) теряет: лид 30.10 02:09 CET, 2.1.312→2.1.314, CronList после подъёма пуст; проба aguard-master
// 30.10 на 2.1.314 — свой таймер после --resume на месте. Их перезапуск не держит: они уходят в Verdict.Lost, и cl
// поднимает сессию со строкой роли — роль ставит свои таймеры заново сама.
func lossChecks(f facts, p allowance, against againstFunc) {
	if len(f.Transcript.Wakeups) > 0 {
		against("wakeup", "%s", strings.Join(f.Transcript.Wakeups, ", "))
	}
	if p.argsProblem != "" {
		against("args", "%s", p.argsProblem)
	}
}

// inherited — таймеры прошлой беседы: --resume их не вернёт.
// Унаследованный с двойником среди своих (тот же cron, prompt и recurring) уже поставлен заново: набор прошёл, а
// CronDelete старого — нет. Он не потеря, иначе набор повторялся бы и копил копии (проверка git-admin 30.10).
func inherited(crons []cronJob) []cronJob {
	own := map[cronKey]bool{}
	for _, job := range crons {
		if job.Own {
			own[cronTwin(job)] = true
		}
	}
	var jobs []cronJob
	for _, job := range crons {
		if !job.Own && !own[cronTwin(job)] {
			jobs = append(jobs, job)
		}
	}
	return jobs
}

type cronKey struct {
	cron, prompt string
	recurring    bool
}

func cronTwin(job cronJob) cronKey {
	return cronKey{job.Cron, strings.Join(strings.Fields(job.Prompt), " "), job.Recurring}
}

// againstFunc — записать довод против.
type againstFunc func(code, format string, args ...any)

// sessionChecks — интерактивная сессия закончила ход; a — что с ней сделают.
func sessionChecks(f facts, a action, against againstFunc) {
	if f.Kind != "interactive" {
		against("kind", "сессия не интерактивная: %q", f.Kind)
	}
	if f.Status != "idle" {
		var text string
		switch f.Status {
		case "busy", "working", "waiting":
			text = "сессия занята: Claude Code — " + f.Status
		case "":
			text = "статус Claude Code неизвестен"
		case "error":
			text = "Claude Code: ошибка"
		default:
			text = "статус Claude Code: " + f.Status
		}
		against("status", "%s", text)
	}
	hookChecks(f, a, against)
}

// inputChecks — в поле ввода нет набранного текста: то, что aguard или cl пошлют в сессию, его затёрло бы.
func inputChecks(f facts, against againstFunc) {
	// Ввод после последней записи хода — в поле может лежать набранный, но не отправленный текст: перезапуск его
	// потеряет, и порог простоя тут ни при чём. Ядро обновляет atime pts раз в 8 с, поэтому ввод в пределах 8 с до
	// конца хода тоже считается: лишний раз не перезапустить дешевле, чем потерять черновик. Экран прочитан и поле
	// пусто — черновика нет, а ввод — байты фокуса: Claude Code включает отчёт о фокусе (ESC[?1004h), и Konsole при
	// переключении на вкладку шлёт его в терминал (решение пользователя 26.10 20:54 CET, вариант 2).
	if !f.Clean && f.TTYQuiet <= f.TurnQuiet+ttyGranularity && (f.PromptErr != "" || f.Prompt != screen.Empty) {
		against("draft", "ввод в терминал после конца хода (%s назад): может быть набранный текст", minutes(f.TTYQuiet))
	}
	// Текст, набранный во время хода, старше конца хода, и проверка выше его не видит: поле ввода — по экрану.
	switch {
	case f.AccountDialog:
		against("screen", "на экране открыто окно выбора Claude Code")
	case f.PromptErr != "":
		against("screen", "экран терминала: %s", f.PromptErr)
	case f.Prompt == screen.Draft && f.Suggestion:
		// подсказка Claude Code: набранного нет, /compact и /clear её заменяют
	case f.Prompt == screen.Draft:
		against("screen", "в поле ввода набранный текст")
	case f.Prompt != screen.Empty:
		against("screen", "поля ввода на экране не видно")
	}
}

func accountDialogScreen(lines []string) bool {
	hasTitle, hasExit := false, false
	for _, line := range lines {
		if strings.Contains(line, "This session belongs to another account") {
			hasTitle = true
		}
		if strings.Contains(line, "Exit Claude Code") {
			hasExit = true
		}
	}
	return hasTitle && hasExit
}

// workChecks — ничего не идёт, что действие a убило бы: дети процесса, инструменты, фоновые задачи и суб-агенты.
// Набор под pty процесс не трогает: дети живут, но сброс всё равно держат фоновые задачи и суб-агенты.
func workChecks(f facts, a action, against againstFunc) {
	if len(f.Children) > 0 && a == restart {
		against("children", "процессы-потомки: %s", childNames(f.Children))
	}
	if len(f.Transcript.Pending) > 0 {
		against("pending", "инструмент без результата: %s", strings.Join(f.Transcript.Pending, ", "))
	}
	if len(f.Transcript.Tasks) > 0 && (a == restart || a == typedClear) {
		against("tasks", "фоновые задачи и суб-агенты: %s", strings.Join(f.Transcript.Tasks, ", "))
	}
	if len(f.Transcript.Agents) > 0 && a == typedClear {
		against("agents", "суб-агенты работают: %s", strings.Join(f.Transcript.Agents, ", "))
	}
}

// hookChecks — состояние от chooks (матрица пользователя 26.10 16:33–16:35 CET в транскрипте chooks-master: пауза —
// сжимать и сбрасывать можно, работают суб-агенты — только сжимать, ждёт ответа — «сброс должен быть запрещён»).
// done и idle — ход закончен без фоновых задач и таймеров (по списку Claude Code на Stop), idle — человек после
// этого открыл вкладку. waiting — вопрос человеку (минутное напоминание с chooks ae7ceb3 его не ставит): против,
// как working и error. paused — Stop при фоновых задачах или таймерах: годится, только если задач в .tasks нет
// (монитор артефакта не в счёт — см. HookTasks), а пауза объяснена таймерами (по транскрипту или по .tasks) или
// монитором артефакта; живые фоновые команды, мониторы и суб-агенты перезапуск cl (сжатие и сброс без pty — тоже
// перезапуск) убил бы. Набор под pty (a) их не трогает, кроме суб-агентов у /clear. Записи нет, а запросов в беседе
// не было (после /clear хода не было — и Stop тоже): ждать нечего, простой видно по статусу реестра.
func hookChecks(f facts, a action, against againstFunc) {
	// Последний снимок chooks может содержать долгоживущую команду даже после done/idle. /clear сбросит связь
	// транскрипта с ней, поэтому для typedClear этот сигнал действует независимо от HookState. Перезапуск сохраняет
	// прежнюю проверку только для paused.
	if f.HookTasks && a == typedClear {
		against("hook-tasks", "chooks: в .tasks есть фоновые задачи")
	}
	switch f.HookState {
	case "done", "idle":
	case "":
		if !f.Transcript.Context.Request.IsZero() {
			against("hook", "chooks: нет записи")
		}
	case "paused":
		if f.HookTasks && a == restart {
			against("hook-tasks", "chooks: на последнем Stop были фоновые задачи")
		}
		if f.HookAgents && a == typedClear {
			against("hook-agents", "chooks: на последнем Stop работали суб-агенты")
		}
		if !f.HookTasks && !f.HookWaits && !f.HookTimers && len(f.Transcript.Crons) == 0 {
			against("hook-paused", "chooks: paused, а таймеров в транскрипте нет — непонятно, чего ждёт")
		}
	default:
		switch f.HookState {
		case "busy", "working", "waiting":
			against("hook", "сессия занята: chooks — %s", f.HookState)
		case "error":
			against("hook", "chooks: ошибка")
		default:
			against("hook", "chooks: %s", f.HookState)
		}
	}
}

// childNames — имена процессов-потомков без pid и служебных оболочек; одинаковые имена сворачиваются в счётчик.
func childNames(children []string) string {
	counts := map[string]int{}
	for _, child := range children {
		_, name, ok := strings.Cut(child, " ")
		if !ok {
			name = child
		}
		name = strings.TrimSpace(name)
		switch name {
		case "bash", "sh", "tail", "cut", "wfor", "timeout":
			continue
		}
		if name != "" {
			counts[name]++
		}
	}
	if len(counts) == 0 {
		return "только служебные"
	}
	names := slices.Sorted(maps.Keys(counts))
	for i, name := range names {
		if counts[name] > 1 {
			names[i] = fmt.Sprintf("%s ×%d", name, counts[name])
		}
	}
	return strings.Join(names, ", ")
}

// cronList — таймеры для довода: id и начало текста.
func cronList(crons []cronJob) string {
	list := make([]string, len(crons))
	for i, c := range crons {
		list[i] = c.ID + " «" + short(c.Prompt) + "»"
	}
	return strings.Join(list, ", ")
}

func minutes(d time.Duration) string {
	return fmt.Sprintf("%d мин", int(d.Minutes()))
}

// OrDash — пустое значение в строке журнала: «-».
func OrDash(s string) string {
	if s == "" {
		return "нет записи"
	}
	return s
}
