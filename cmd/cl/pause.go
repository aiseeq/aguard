package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/aiseeq/aguard/internal/procstatus"
	"github.com/aiseeq/aguard/internal/restart"
)

// Письмо-пауза (restart.pause_mode, pause_names): мастера работают круглосуточно и не молчат 10 минут, поэтому
// перезапуск на новую версию Claude Code их не застаёт. cl через aguard просит сессию поставить работу на паузу, после
// конца хода ждёт минуту вместо десяти, перезапускает и велит продолжать (пользователь 08.12, tl d60373f4:3986,4112).
// Второй повод — память: она растёт от работы, и возвращает её только перезапуск. Консоль занимает больше
// pause_memory_mb — письмо уходит и при свежей версии, не чаще раза в pause_repeat_hours, пока перезапуск не выйдет
// (пользователь 27.12, tl 95557f32:3759,3891).

const (
	// pauseWait — сколько новая версия или расхождение аргументов запуска стоит до письма: обычный перезапуск в простое
	// успевает сам; и срок до повтора недоставленного письма.
	pauseWait = time.Hour
	// pauseGiveUp — сессия кончила ход и столько стоит, а перезапуск всё не разрешён: ей «продолжай».
	pauseGiveUp = 15 * time.Minute
	// pauseHold — дольше пауза не держит, даже если сессия всё ещё «работает»: фоновая задача (тяжёлый прогон в очереди
	// часами) держит статус Claude Code «shell», и срок простоя pauseGiveUp не начинается никогда; так 17.12 мастера
	// стояли на паузе по 2 ч, CRIT не двигался (тикет cl-pause-blocks-busy-1217).
	pauseHold = 20 * time.Minute
	// pauseInput — ввод в терминал не старше этого перезапуск после письма держит: aguard ответил до него.
	pauseInput = 2 * time.Minute

	pauseVersion = "на новую версию Claude Code"
	pauseLetter  = pauseHead + pauseVersion + pauseTail
	pauseHead    = "Поставь работу на паузу ради перезапуска "
	pauseTail    = ": доведи начатое, новых фоновых " +
		"задач не запускай, идущие ожидания (worker wait, wfor) останови через TaskStop — бойцы работают дальше, их итог " +
		"придёт письмом. Пока идёт любая фоновая команда, перезапуска не будет. Следующий шаг запиши в тикет и закончи " +
		"ход. Отвечать на это письмо не нужно: cl сам увидит, что ты стоишь, и после перезапуска напишет «продолжай»."
	pauseFailed = "Перезапуск пока не вышел (%s) — продолжай работу, паузу больше не держи."
)

// pauseNote — письмо-пауза беседе Session; нулевое — письма не было.
type pauseNote struct {
	Session string    `json:"session,omitempty"`
	Version string    `json:"version,omitempty"` // ради чего письмо (restart.Answer.Cause)
	Mode    string    `json:"mode,omitempty"`    // log — «отправил бы»
	At      time.Time `json:"at,omitzero"`
	// Memory — письмо о памяти: чем процесс велик, этот же текст — повод в вопросе aguard (Request.Stale). Version при
	// нём — версия, о которой этой беседе уже сказано: пауза ради неё кончилась (Over) или «отправил бы» записано.
	Memory string `json:"memory,omitempty"`
	// Tried — когда дошло последнее письмо этой консоли, о чём бы оно ни было: /clear меняет беседу, а не процесс.
	Tried time.Time `json:"tried,omitzero"`
	// Waiting — письмо доставлено, сессия на паузе ждёт перезапуска; Over — не дождалась, больше о версии не писать.
	Waiting bool `json:"waiting,omitempty"`
	Over    bool `json:"over,omitempty"`
	// Stale, StaleAt — расхождение аргументов запуска на прошлой проверке и с какой проверки оно стоит.
	Stale   string    `json:"stale,omitempty"`
	StaleAt time.Time `json:"stale_at,omitzero"`
	// idleAt — с какой проверки сессия стоит; failed — о сбое письма «продолжай» уже записано; memoryErr — записанный
	// сбой замера памяти.
	idleAt    time.Time
	failed    bool
	memoryErr string
}

// tried — Tried, а в состоянии от cl без этого поля — время доставленного письма.
func (p *pauseNote) tried() time.Time {
	if p.Tried.IsZero() && (p.Waiting || p.Over) {
		return p.At
	}
	return p.Tried
}

// next — заготовка нового письма беседе session: остаётся то, что относится к процессу, а не к прошлому письму.
func (p *pauseNote) next(session, mode string, now time.Time) pauseNote {
	return pauseNote{Session: session, Mode: mode, At: now, Tried: p.tried(), Stale: p.Stale, StaleAt: p.StaleAt}
}

// waits — беседа session на паузе по письму.
func (p *pauseNote) waits(session string) bool {
	return p != nil && p.Waiting && session != "" && p.Session == session
}

// due — пора писать: причина перезапуска стоит (с since) дольше pauseWait, этой беседе о ней не писали или письмо не
// дошло.
func (p *pauseNote) due(mode string, a restart.Answer, since, now time.Time) bool {
	if a.SessionID == "" || a.Cause() == "" || now.Sub(since) < pauseWait {
		return false
	}
	same := p.Session == a.SessionID && p.Version == a.Cause()
	if same && p.Over { // пауза этой беседы на эту версию кончилась — смена режима её не повторяет (ревью 1218-0019)
		return false
	}
	if !same || p.Mode != mode {
		return true
	}
	return mode == modeAct && !p.Waiting && !p.Over && now.Sub(p.At) >= pauseWait
}

// memoryDue — срок письма о памяти подошёл: с последнего дошедшего письма консоли — pause_repeat_hours, с
// недоставленного — pauseWait.
func (p *pauseNote) memoryDue(mode string, c restartConfig, a restart.Answer, now time.Time) bool {
	if c.PauseMemoryMB == 0 || a.SessionID == "" || a.Running == "" || a.Installed == "" {
		return false
	}
	repeat, wait := time.Duration(c.PauseRepeatHours)*time.Hour, pauseWait
	if mode == modeLog && p.Mode == modeLog && p.Memory != "" { // письма нет, а «отправил бы» — в тот же срок
		wait = repeat
	}
	return now.Sub(p.tried()) >= repeat && now.Sub(p.At) >= wait
}

// ownMemoryMB — память процесса pid без потомков: анонимная в ОЗУ и своп, МБ. RSS и своп всей группы её завышают.
func (l launcher) ownMemoryMB(pid int) (int64, error) {
	if l.registry.ProcRoot == "" {
		return 0, errors.New("корень /proc не задан")
	}
	data, err := os.ReadFile(filepath.Join(l.registry.ProcRoot, strconv.Itoa(pid), "status"))
	if err != nil {
		return 0, fmt.Errorf("status процесса: %w", err)
	}
	anon, err := procstatus.KB(data, "RssAnon")
	if err != nil {
		return 0, err
	}
	swap, err := procstatus.KB(data, "VmSwap")
	if err != nil {
		return 0, err
	}
	return (anon + swap) >> 10, nil
}

// memoryNote — письмо о памяти, если она выше порога и срок подошёл; иначе letter пуст.
func (l launcher) memoryNote(cfg config, mode string, pid int, a restart.Answer, now time.Time) (note pauseNote, letter string, err error) {
	if !l.pause.memoryDue(mode, cfg.Restart, a, now) {
		return note, "", nil
	}
	mb, err := l.ownMemoryMB(pid)
	limit := cfg.Restart.PauseMemoryMB
	if err != nil || mb <= limit {
		return note, "", err
	}
	note = l.pause.next(a.SessionID, mode, now)
	note.Memory = fmt.Sprintf("память %d МБ при пороге %d МБ", mb, limit)
	logged := mode == modeLog && l.pause.Mode == modeLog
	if l.pause.Session == a.SessionID && (l.pause.Over || logged) { // о версии беседе уже сказано: снова не писать
		note.Version, note.Over = l.pause.Version, l.pause.Over
	}
	return note, fmt.Sprintf("%sконсоли, которая заняла %d МБ памяти при пороге %d МБ%s", pauseHead, mb, limit, pauseTail), nil
}

// memoryUnread — сбой замера памяти в журнал: одна строка, пока причина та же; nil — замер снова удался.
func (p *pauseNote) memoryUnread(err error, say func(string)) {
	text := ""
	if err != nil {
		text = err.Error()
	}
	if text != "" && text != p.memoryErr {
		say("память claude не прочитана, письма о ней нет: " + text)
	}
	p.memoryErr = text
}

// memoryCleared — /clear посреди паузы ради памяти: новая беседа о ней не знает, и повод «память» её не перезапускает.
func (l launcher) memoryCleared(a restart.Answer) restart.Answer {
	l.pause.Waiting = false
	if a.ArgsStale && a.Stale == l.pause.Memory {
		a.Restart = false
		a.Against = append(a.Against, restart.Reason{Code: "session", Text: "письмо о памяти получила прежняя беседа"})
	}
	return a
}

// pauseMode — режим письма для сессии name: вне pause_names — off; без перезапусков (restart.mode=log) писать незачем.
func (c config) pauseMode(name string) string {
	switch {
	case !matchAny(c.Restart.PauseNames, name):
		return modeOff
	case c.Restart.PauseMode == modeAct && c.Restart.Mode != modeAct:
		return modeLog
	}
	return c.Restart.PauseMode
}

// pauseTick — письмо-пауза на проверке: написать «пауза» или «продолжай» и снять перезапуск, если человек печатал, пока
// aguard отвечал. Начатую паузу доводит до конца и при выключенном режиме. Сбой письма решения aguard не меняет.
func (l launcher) pauseTick(cfg config, now time.Time, pid int, a restart.Answer) restart.Answer {
	name := firstNonEmpty(a.Name, l.name)
	say := func(line string) { journal(cfg.Restart.Journal, now, fmt.Sprintf("%s pid=%d: %s", name, pid, line)) }
	// Пусто — не только «совпало», но и «настройки сейчас не читаются»: отсчёт сбрасывает лишь новое расхождение.
	if a.Stale != "" && a.Stale != l.pause.Memory && l.pause.Stale != a.Stale {
		l.pause.Stale, l.pause.StaleAt = a.Stale, now
	}
	if l.pause.waits(a.SessionID) {
		return l.pausedTick(cfg, now, pid, name, a, say)
	}
	if l.pause.Waiting && l.pause.Memory != "" && a.SessionID != "" {
		return l.memoryCleared(a)
	}
	mode := cfg.pauseMode(name)
	if mode == modeOff || a.Wave != "" || a.Restart || a.Compact || a.Reset {
		return a
	}
	since, why, letter := l.pause.StaleAt, a.Stale, pauseHead+"с новыми настройками запуска ("+a.Stale+")"+pauseTail
	if a.Running != a.Installed {
		info, err := os.Lstat(l.claude) // ссылка на бинарник версии меняется при установке новой
		if err != nil {
			say(fmt.Sprintf("письмо-пауза: %v", err))
			return a
		}
		since, why, letter = info.ModTime(), a.Running+" → "+a.Installed, pauseLetter
	}
	note := l.pause.next(a.SessionID, mode, now)
	note.Version = a.Cause()
	if !l.pause.due(mode, a, since, now) {
		var err error
		note, letter, err = l.memoryNote(cfg, mode, pid, a, now)
		l.pause.memoryUnread(err, say)
		if letter == "" {
			return a
		}
		why = note.Memory
	}
	*l.pause = note
	if mode == modeLog {
		say("log: отправил бы письмо-паузу: " + why)
		return a
	}
	if err := l.letter(pid, name, letter); err != nil {
		say(fmt.Sprintf("письмо-пауза не ушло (повод: %s): %v", why, err))
		return a
	}
	l.pause.Waiting, l.pause.Tried = true, now
	say("письмо-пауза отправлено: " + why)
	return a
}

// pausedTick — проверка беседы, стоящей на паузе: ждать перезапуска или написать «продолжай».
func (l launcher) pausedTick(cfg config, now time.Time, pid int, name string, a restart.Answer, say func(string)) restart.Answer {
	a.Compact, a.Reset = false, false // сброс потерял бы «продолжай», сжатие перед перезапуском ни к чему
	if a.Wave != "" {
		l.giveUpWavePause(pid, name, a, say)
		return a
	}
	if a.Fresh {
		a.Against = append(a.Against, restart.Reason{Code: "fresh", Text: "расхождения сейчас нет"})
	}
	if a.Restart && l.console != nil && l.console.idle(time.Now()) < pauseInput {
		a.Restart = false
		a.Against = append(a.Against, restart.Reason{Code: "tty", Text: "ввод в терминал после письма-паузы"})
	}
	// Срок паузы ждёт только перезапуск, который cl выполнит сейчас: разрешённый при restart.mode=log или снятый
	// вводом в терминал не выполняется, и без срока такая пауза держала бы сессию бесконечно (ревью 1218-0019).
	switch {
	case restarts(cfg, a):
	case now.Sub(l.pause.At) >= pauseHold:
		l.giveUpPause(pid, name, a, say)
	case working(a.Against):
		l.pause.idleAt = time.Time{}
	case l.pause.idleAt.IsZero():
		l.pause.idleAt = now
	case now.Sub(l.pause.idleAt) >= pauseGiveUp:
		l.giveUpPause(pid, name, a, say)
	}
	return a
}

// giveUpWavePause — волна на версию остановлена: беседа на паузе продолжает сразу, не дожидаясь pauseHold.
func (l launcher) giveUpWavePause(pid int, name string, a restart.Answer, say func(string)) {
	if reason := (restart.Reason{Code: "wave", Text: a.Wave}); !slices.Contains(a.Against, reason) {
		a.Against = append([]restart.Reason{reason}, a.Against...)
	}
	l.giveUpPause(pid, name, a, say)
	if !l.pause.Waiting && l.pause.Memory == "" { // после исправления той же версии письмо-пауза снова возможно: не Over
		*l.pause = pauseNote{Tried: l.pause.tried(), Stale: l.pause.Stale, StaleAt: l.pause.StaleAt}
	}
}

// giveUpPause — перезапуск после письма-паузы не вышел: письмо «продолжай» и конец паузы; сбой письма — повтор на
// следующей проверке.
func (l launcher) giveUpPause(pid int, name string, a restart.Answer, say func(string)) {
	if err := l.letter(pid, name, fmt.Sprintf(pauseFailed, reasons(a.Against))); err != nil {
		if !l.pause.failed {
			say(fmt.Sprintf("письмо «продолжай» не ушло, повторяю на каждой проверке: %v", err))
		}
		l.pause.failed = true
		return
	}
	l.pause.Waiting, l.pause.Over = false, true
	say("после письма-паузы перезапуск не вышел: " + reasons(a.Against) + "; написал «продолжай»")
}

// restarts — cl перезапустит сессию по этому ответу aguard.
func restarts(cfg config, a restart.Answer) bool {
	return a.Restart && cfg.Restart.Mode == modeAct && a.SessionID != ""
}

// working — сессия ещё работает: статус, инструмент без результата, свежая запись в транскрипте.
func working(against []restart.Reason) bool {
	return slices.ContainsFunc(against, func(r restart.Reason) bool {
		return slices.Contains([]string{"status", "pending", "quiet"}, r.Code)
	})
}

func reasons(against []restart.Reason) string {
	var texts []string
	for _, r := range against {
		texts = append(texts, r.Text)
	}
	return strings.Join(texts, "; ")
}

// letter — письмо сессии через aguard; nil — aguard подтвердил доставку.
func (l launcher) letter(pid int, name, text string) error {
	req := restart.NewRequest(pid, name, "")
	req.Letter = text
	a, err := askAguardIn(l.aguard, letterTimeout, req)
	if err == nil && !a.LetterSent {
		err = errors.New("aguard доставку не подтвердил")
	}
	return err
}
