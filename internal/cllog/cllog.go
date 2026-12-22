// Package cllog — строки журнала cl (~/.local/state/cl/restart.log) о том, что cl сделал с беседой: сжал
// перезапуском, сбросил, набрал /compact или /clear в живой сессии. cl пишет эти строки отсюда, aguard compact report
// разбирает их здесь же: формат один на обоих.
package cllog

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// TimeFormat — время в начале строки журнала, местное с поясом.
const TimeFormat = "2006-01-02T15:04:05-07:00"

// Path — журнал cl по умолчанию.
func Path(home string) string {
	return filepath.Join(home, ".local", "state", "cl", "restart.log")
}

// Line — строка журнала: время и текст.
func Line(at time.Time, text string) string {
	return at.Format(TimeFormat) + " " + text + "\n"
}

// Тела строк о сделанном. Начало строки — «<имя> pid=<N> act: » у Compact, Reset и Typing, «<имя> pid=<N>: » у
// Typed, HumanTyping, TypeFailed и Cancelled; CompactResult — строка целиком.

// Compact — сжатие перезапуском: SIGTERM, `claude -p --resume <беседа> /compact`, подъём с --resume.
func Compact(tokens int64, sessionID string) string {
	return fmt.Sprintf("сжимаю: контекст %d тыс.; SIGTERM, /compact, поднимаю --resume %s", tokens/1000, sessionID)
}

// NoReset — хвост строки о сжатии: почему не сброс (сброс там, где можно, — вместо сжатия; пользователь 27.10 10:48
// CET «Компакт это компромисс»), доводы aguard против сброса; доводов нет — пусто.
func NoReset(against []string) string {
	if len(against) == 0 {
		return ""
	}
	return "; сброс нельзя: " + strings.Join(against, "; ")
}

// Reset — сброс: SIGTERM и новая беседа.
func Reset(tokens int64, sessionID string) string {
	return fmt.Sprintf("сбрасываю: контекст %d тыс.; SIGTERM, поднимаю новую беседу вместо %s", tokens/1000, sessionID)
}

// Typing — набор typed (/compact или /clear) в живой сессии под pty; итог — строкой Typed, HumanTyping или TypeFailed.
func Typing(tokens int64, typed string) string {
	verb := "сжимаю"
	if typed == TypedClear {
		verb = "сбрасываю"
	}
	return fmt.Sprintf("%s: контекст %d тыс.; набираю %s в живой сессии", verb, tokens/1000, typed)
}

// Что cl набирает в живой сессии.
const (
	TypedCompact = "/compact"
	TypedClear   = "/clear"
)

// Typed — набрал.
func Typed(typed, sessionID string) string {
	return fmt.Sprintf("набрал %s в беседе %s", typed, sessionID)
}

// LostCron — таймер, унаследованный через /clear, перезапуск не вернёт: --resume поднимает только таймеры своей
// беседы. withRole — подъём получил строку роли (свои таймеры роль ставит по ней); нет — у роли строки при старте нет
// (on_start) или она не собралась. prompt — начало, одной строкой.
func LostCron(id, cron, prompt string, withRole bool) string {
	prompt = strings.Join(strings.Fields(prompt), " ")
	if r := []rune(prompt); len(r) > lostPrompt {
		prompt = string(r[:lostPrompt]) + "…"
	}
	tail := "поднимаю со строкой роли"
	if !withRole {
		tail = "строки роли у подъёма нет"
	}
	return fmt.Sprintf("таймер прошлой беседы %s (%s, %q) после подъёма не вернётся — %s", id, cron, prompt, tail)
}

// lostPrompt — сколько знаков prompt таймера в строке журнала: узнать таймер, а не переписать его.
const lostPrompt = 80

// HumanTyping — не набрал: человек вводил quiet назад.
func HumanTyping(quiet time.Duration) string {
	return fmt.Sprintf("человек вводил %v назад — не набираю", quiet.Round(time.Second))
}

// TypeFailed — набор не удался.
func TypeFailed(typed string, err error) string {
	return fmt.Sprintf("набор %s: %v", typed, err)
}

// Начала строк cl об окне доверия: по ним их находит TrustEvents. trustLeft — окно осталось (TrustWriteFailed; до
// 28.10 10:30 CET — и «человек у терминала … — не подтверждаю / Enter не нажимаю»), trustDone — cl его подтвердил.
const (
	trustLeft = "окно доверия к "
	trustDone = "подтвердил доверие к "
)

// TrustWriteFailed — ввод в pty окна доверия не удался.
func TrustWriteFailed(dir string, err error) string {
	return fmt.Sprintf(trustLeft+"%s: %v", dir, err)
}

// TrustConfirmed — cl подтвердил доверие к домашней папке.
func TrustConfirmed(dir string) string {
	return fmt.Sprintf(trustDone+"%s: Claude Code не сохраняет доверие к домашней папке", dir)
}

// AccountDialogContinued records that cl chose the persistent continue option.
func AccountDialogContinued() string {
	return "сам выбрал «Continue, and don't ask again» в окне учётки"
}

// AccountDialogNotSelected records that cl did not confirm the requested account dialog choice.
func AccountDialogNotSelected(wait time.Duration) string {
	return fmt.Sprintf("застой в окне учётки: не подтвердил выбор «Continue, and don't ask again» за %s", wait.Round(time.Second))
}

// AccountDialogWriteFailed records an input failure in the account dialog without classifying it as a trust window.
func AccountDialogWriteFailed(err error) string {
	return fmt.Sprintf("застой в окне учётки: ввод в pty: %v", err)
}

// TrustAddedDir — cl подтвердил папку, которую сам передал через --add-dir.
func TrustAddedDir(dir string) string {
	return fmt.Sprintf(trustDone+"%s: папка передана cl через --add-dir", dir)
}

// TrustForeignDir — окно добавления папки, которой нет среди аргументов --add-dir cl.
func TrustForeignDir(dir string) string {
	return fmt.Sprintf(trustLeft+"%s: папки нет среди --add-dir cl, оставляю окно пользователю", dir)
}

// TrustUserAddDir — аргумент пользователя отключает автоматическое подтверждение окон добавления каталогов.
func TrustUserAddDir() string {
	return "в аргументах есть пользовательский --add-dir, окна добавления папок оставляю пользователю"
}

// TrustAmbiguousDir — путь в окне нельзя однозначно восстановить, поэтому cl оставляет его пользователю.
func TrustAmbiguousDir(dir string) string {
	return fmt.Sprintf(trustLeft+"%s: путь неоднозначен, оставляю окно пользователю", dir)
}

// TrustWrappedDir — путь перенесён на несколько строк, поэтому cl оставляет окно пользователю.
func TrustWrappedDir(dir string) string {
	return fmt.Sprintf(trustLeft+"%s: путь перенесён на строки, оставляю окно пользователю", dir)
}

// TrustPathResolveFailed — путь окна не удалось проверить на симлинки.
func TrustPathResolveFailed(dir string, err error) string {
	return fmt.Sprintf(trustLeft+"%s: не удалось разрешить симлинки: %v", dir, err)
}

// TrustScanLimit — ограниченный просмотр вывода закончился до баннера REPL.
func TrustScanLimit(bytes int) string {
	return fmt.Sprintf("окно доверия: поиск остановлен после %d КБ вывода Claude Code до REPL", bytes>>10)
}

// TrustNotSelected — после стрелки вниз вывод не подтвердил выбор «Yes», поэтому Enter не нажат.
func TrustNotSelected(dir string, wait time.Duration) string {
	return fmt.Sprintf(trustLeft+"%s: выбор не встал на «Yes» за %v, Enter не нажат", dir, wait)
}

// TrustLeftToHuman — между стрелкой cl и его Enter человек нажал клавишу сам: Enter не нажат, окно за человеком.
func TrustLeftToHuman(dir string) string {
	return fmt.Sprintf(trustLeft+"%s: человек нажимает сам, Enter не нажат", dir)
}

// TrustSelectionRetry — Claude Code показал подсказку после Down; cl повторяет его после паузы.
func TrustSelectionRetry(dir string, attempt int) string {
	return fmt.Sprintf(trustLeft+"%s: повтор Down %d/3 по подсказке Claude Code", dir, attempt)
}

// TrustEvent — окно доверия при подъёме сессии (подтверждённое cl или оставшееся) и более поздний подъём той же
// сессии: подтверждение тоже может не дойти, проверяется итог.
type TrustEvent struct {
	At            time.Time
	Name          string
	Dir           string
	Confirmed     bool
	Recovered     time.Time
	PID           int // pid cl; 0 — строка без него (до 28.10 11:30 CET)
	AccountDialog bool
}

// accountDir — вместо папки у окна учётки.
const accountDir = "account dialog"

// reUp — строка решения cl о живой сессии с прочитанными версиями («lead pid=2077626 2.1.312→2.1.312 act: …»): cl
// пишет её, только когда claude прошёл окно и записался в реестр (28.10: lead стоял на окне с 00:38:38, такая строка —
// в 09:34:38). «нет записи→нет записи» — реестр не прочитан, подъёмом не считается; строки «pid=N: …» (SIGTERM, переход
// в новый бинарник) пишет cl, а не поднявшийся claude.
var reUp = regexp.MustCompile(`^(.+?) pid=\d+ ([0-9—][^ ]*)→`)
var reRestart = regexp.MustCompile(`^(.+?) pid=\d+: SIGTERM, поднимаю `)

// trustLine — строка журнала cl; trust и trustDir заданы, если строка — окно доверия.
type trustLine struct {
	at       time.Time
	text     string
	trust    string
	trustDir string
	trustPID int
}

// TrustState разбирает дописываемый restart.log. Незаконченная строка остаётся в tail;
// для событий хранятся только ещё не разрешённые связи с последующими строками.
type TrustState struct {
	tail    []byte
	events  []TrustEvent
	pending []int
	bad     int
	lifts   []Lift
	open    map[string]int // имя сессии → её последний перезапуск в lifts, который ещё не кончился
}

// Append добавляет очередной непрерывный фрагмент журнала.
func (s *TrustState) Append(data []byte) error {
	// Без остатка фрагмент разбирается на месте: журнал целиком при старте (21 МБ на 13.12)
	// не копируется в tail, и tail не держит его ёмкость до конца работы демона.
	buf := data
	if len(s.tail) > 0 {
		s.tail = append(s.tail, data...)
		buf = s.tail
	}
	// Строки снимаются со смещения start, остаток сдвигается один раз в конце:
	// сдвиг после каждой строки делал разбор квадратичным по длине фрагмента.
	start := 0
	for {
		i := bytes.IndexByte(buf[start:], '\n')
		if i < 0 {
			break
		}
		if i > 1024*1024 {
			// Разобранные строки срезаются: повторный Append без Reset не добавит их событий снова.
			s.keep(buf[start:])
			return errors.New("журнал cl: строка превышает 1 МБ")
		}
		s.addLine(string(buf[start : start+i]))
		start += i + 1
	}
	s.keep(buf[start:])
	if len(s.tail) > 1024*1024 {
		return errors.New("журнал cl: строка превышает 1 МБ")
	}
	return nil
}

// tailKeep — наибольшая ёмкость tail, которую остаток переиспользует; больший буфер
// (после длинной недописанной строки) заменяется копией остатка.
const tailKeep = 64 << 10

// keep оставляет в tail недописанный остаток rest; rest может лежать внутри tail.
func (s *TrustState) keep(rest []byte) {
	if len(rest) <= cap(s.tail) && cap(s.tail) <= tailKeep {
		s.tail = s.tail[:copy(s.tail[:cap(s.tail)], rest)]
		return
	}
	s.tail = append([]byte(nil), rest...)
}

func (s *TrustState) addLine(text string) {
	text = strings.TrimSuffix(text, "\r")
	stamp, body, ok := strings.Cut(text, " ")
	when, err := time.Parse(TimeFormat, stamp)
	if !ok || err != nil {
		s.bad++
		return
	}
	lineEvent, isWindow, parseErr := parseTrustWindow(body)
	if parseErr != nil { //nolint:fallback-return,silent-error-handling // считаем bad, но сохраняем смысл reUp/SIGTERM из текста, как в TrustEvents
		s.bad++
	}
	// Имена из строки считаются один раз, а не на каждое ждущее окно, и только когда окна ждут.
	var up, restart string
	accountRecovered := strings.Contains(body, "сам выбрал «Continue, and don't ask again» в окне учётки")
	accountName, accountPID, identityErr := parseLogIdentity(body)
	accountIdentity := identityErr == nil && accountName != ""
	if len(s.pending) > 0 {
		up = submatchName(reUp, body)
		restart = submatchName(reRestart, body)
	}
	s.trackLift(when, body, lineEvent, parseErr == nil && isWindow, accountName, accountRecovered)
	remaining := s.pending[:0]
	for _, index := range s.pending {
		if s.keepPending(index, when, accountRecovered, accountName, accountPID, accountIdentity, up, restart, lineEvent, isWindow) {
			remaining = append(remaining, index)
		}
	}
	s.pending = remaining
	if parseErr == nil && isWindow {
		lineEvent.At = when
		s.events = append(s.events, lineEvent)
		s.pending = append(s.pending, len(s.events)-1)
	}
}

func (s *TrustState) keepPending(index int, when time.Time, accountRecovered bool, accountName string, accountPID int, accountIdentity bool, up, restart string, lineEvent TrustEvent, isWindow bool) bool {
	ev := s.events[index]
	if accountDialogRecoveryMatches(ev, accountRecovered, accountName, accountPID, accountIdentity) ||
		accountRecoveryMatches(ev, up == ev.Name, accountName, accountPID, accountIdentity) {
		s.events[index].Recovered = when
		return false
	}
	if restart == ev.Name || trustWindowRestartsEvent(isWindow, lineEvent, ev) {
		return false
	}
	return true
}

func accountDialogRecoveryMatches(ev TrustEvent, signal bool, name string, pid int, validIdentity bool) bool {
	return ev.AccountDialog && signal && validIdentity && ev.Name == name && ev.PID == pid
}

func accountRecoveryMatches(ev TrustEvent, signal bool, name string, pid int, validIdentity bool) bool {
	if !signal || ev.AccountDialog && (!validIdentity || ev.Name != name || ev.PID != pid) {
		return false
	}
	return true
}

func trustWindowRestartsEvent(isWindow bool, lineEvent, ev TrustEvent) bool {
	return isWindow && lineEvent.Name == ev.Name && lineEvent.Dir == ev.Dir && (!ev.AccountDialog || lineEvent.PID == ev.PID)
}

// submatchName — первая группа совпадения re или "", если строка не подошла (группа у reUp и reRestart непустая).
func submatchName(re *regexp.Regexp, text string) string {
	if m := re.FindStringSubmatch(text); m != nil {
		return m[1]
	}
	return ""
}

func parseLogIdentity(text string) (string, int, error) {
	name, _, ok := strings.Cut(text, ": ")
	if !ok || name == "" {
		return "", 0, nil
	}
	if n, rawPID, found := strings.Cut(name, " pid="); found {
		pid, err := strconv.Atoi(rawPID)
		if err != nil {
			return "", 0, fmt.Errorf("cl log identity pid %q: %w", rawPID, err)
		}
		return n, pid, nil
	}
	return name, 0, nil
}

// Snapshot возвращает результат, эквивалентный TrustEvents для прочитанных байтов,
// включая текущую строку без завершающего перевода строки.
func (s *TrustState) Snapshot() ([]TrustEvent, int, error) {
	copyState := TrustState{tail: append([]byte(nil), s.tail...), events: append([]TrustEvent(nil), s.events...), pending: append([]int(nil), s.pending...), bad: s.bad}
	if len(copyState.tail) > 0 {
		copyState.addLine(string(copyState.tail))
	}
	return copyState.events, copyState.bad, nil
}

// Reset забывает состояние перед чтением заменённого или усечённого файла.
func (s *TrustState) Reset() { *s = TrustState{} }

// parseTrustWindow разбирает текст строки как окно доверия: ok — окно; ошибка — строка окна с битым pid.
// Строка «повтор Down» — не окно: за ней идёт итог той же папки.
func parseTrustWindow(text string) (TrustEvent, bool, error) {
	var ev TrustEvent
	name, body, found := strings.Cut(text, ": ")
	if found && strings.HasPrefix(body, "застой в окне учётки:") {
		if n, rawPID, cut := strings.Cut(name, " pid="); cut {
			pid, err := strconv.Atoi(rawPID)
			if err != nil {
				return ev, false, fmt.Errorf("застой окна учётки %q: pid: %w", text, err)
			}
			name = n
			return TrustEvent{Name: name, PID: pid, Dir: accountDir, AccountDialog: true}, true, nil
		}
		return TrustEvent{Name: name, Dir: accountDir, AccountDialog: true}, true, nil
	}
	rest, left := strings.CutPrefix(body, trustLeft)
	done, confirmed := strings.CutPrefix(body, trustDone)
	if !found || !left && !confirmed {
		return ev, false, nil
	}
	if confirmed {
		rest = done
	}
	dir, detail, _ := strings.Cut(rest, ": ")
	if dir == "" || left && strings.HasPrefix(detail, "повтор Down ") {
		return ev, false, nil
	}
	pid := 0
	if n, p, cut := strings.Cut(name, " pid="); cut {
		var err error
		if pid, err = strconv.Atoi(p); err != nil {
			return ev, false, fmt.Errorf("окно доверия %q: pid: %w", text, err)
		}
		name = n
	}
	return TrustEvent{Name: name, Dir: dir, Confirmed: confirmed, PID: pid}, true, nil
}

// trustRecovered — время строки решения о той же сессии после окна, или ноль. Окна разных папок одной сессии
// относятся к одному подъёму. Повтор окна той же папки начинает новый подъём (28.10 проба: окно 10:04:35 без
// подъёма, затем окно 10:36:10 и решение 10:37:08). SIGTERM тоже начинает новый подъём и оставляет предыдущее
// окно неподнятым.
func trustRecovered(after []trustLine, ev TrustEvent) time.Time {
	for _, line := range after {
		if recovered, terminal := trustRecoveryLine(line, ev); terminal {
			return recovered
		}
	}
	return time.Time{}
}

func trustRecoveryLine(line trustLine, ev TrustEvent) (time.Time, bool) {
	if accountDialogContinued(line, ev) {
		return line.at, true
	}
	if trustWindowMatches(line, ev) || trustRestartMatches(line, ev) {
		return time.Time{}, true
	}
	if trustUpMatches(line, ev) {
		return line.at, true
	}
	return time.Time{}, false
}

func accountDialogContinued(line trustLine, ev TrustEvent) bool {
	if !ev.AccountDialog || !strings.Contains(line.text, "сам выбрал «Continue, and don't ask again» в окне учётки") {
		return false
	}
	name, pid, err := parseLogIdentity(line.text)
	return err == nil && name == ev.Name && pid == ev.PID
}

func trustWindowMatches(line trustLine, ev TrustEvent) bool {
	return line.trust == ev.Name && line.trustDir == ev.Dir && (!ev.AccountDialog || line.trustPID == ev.PID)
}

func trustRestartMatches(line trustLine, ev TrustEvent) bool {
	if submatchName(reRestart, line.text) != ev.Name {
		return false
	}
	return trustLogIdentityMatches(line.text, ev)
}

func trustUpMatches(line trustLine, ev TrustEvent) bool {
	if submatchName(reUp, line.text) != ev.Name {
		return false
	}
	return trustLogIdentityMatches(line.text, ev)
}

func trustLogIdentityMatches(text string, ev TrustEvent) bool {
	if !ev.AccountDialog {
		return true
	}
	name, pid, err := parseLogIdentity(text)
	return err == nil && name == ev.Name && pid == ev.PID
}

// TrustEvents находит окна доверия; более поздняя строка решения о той же сессии (reUp) — она поднялась.
func TrustEvents(r io.Reader) ([]TrustEvent, int, error) {
	var lines []trustLine
	var events []TrustEvent
	var at []int // строка каждого события в lines
	bad := 0
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	for sc.Scan() {
		stamp, text, ok := strings.Cut(sc.Text(), " ")
		when, err := time.Parse(TimeFormat, stamp)
		if !ok || err != nil {
			bad++
			continue
		}
		lines = append(lines, trustLine{at: when, text: text})
		ev, isWindow, err := parseTrustWindow(text)
		if err != nil {
			bad++
			continue
		}
		if !isWindow {
			continue
		}
		ev.At = when
		lines[len(lines)-1].trust = ev.Name
		lines[len(lines)-1].trustDir = ev.Dir
		lines[len(lines)-1].trustPID = ev.PID
		at = append(at, len(lines)-1)
		events = append(events, ev)
	}
	if err := sc.Err(); err != nil {
		return nil, bad, fmt.Errorf("журнал cl: %w", err)
	}
	for i := range events {
		events[i].Recovered = trustRecovered(lines[at[i]+1:], events[i])
	}
	return events, bad, nil
}

// Cancelled — SIGTERM не дошёл, перезапуск (и сжатие или сброс с ним) не состоялся.
func Cancelled(err error) string {
	return err.Error() + cancelledSuffix
}

const cancelledSuffix = " — перезапуск отменён"

// CompactResult — итог `claude -p --resume … /compact`: остановлен сигналом stop (не пусто), сжал (err == nil) или не
// сжалось — с хвостом вывода claude, последние 300 байт одной строкой.
func CompactResult(name, sessionID string, took time.Duration, err error, stop, output string) string {
	head := fmt.Sprintf("%s: /compact --resume %s за %v: ", name, sessionID, took.Round(time.Second))
	switch {
	case stop != "":
		return head + fmt.Sprintf("остановлено сигналом %s, выхожу", stop)
	case err == nil:
		return head + "сжал, поднимаю"
	}
	tail := strings.Join(strings.Fields(output), " ")
	if len(tail) > 300 {
		tail = "…" + tail[len(tail)-300:]
	}
	return head + fmt.Sprintf("не сжалось (%v: %s) — поднимаю без сжатия", err, tail)
}

// Виды сделанного.
const (
	KindCompact     = "compact"      // сжатие перезапуском
	KindReset       = "reset"        // сброс перезапуском
	KindTypeCompact = "type_compact" // набор /compact в живой сессии
	KindTypeClear   = "type_clear"   // набор /clear в живой сессии
)

// Итоги сделанного.
const (
	ResultDone    = "done"    // сжал, поднял новую беседу, набрал
	ResultFailed  = "failed"  // не сжалось (поднял без сжатия), набор не удался, SIGTERM не дошёл
	ResultSkipped = "skipped" // не набрал: человек вводил
	ResultStopped = "stopped" // сжатие остановлено сигналом, cl вышел
	ResultNone    = "none"    // итога в журнале нет: cl умер посреди
)

// Action — что cl сделал с беседой. Tokens — контекст из строки журнала (там в тысячах, с точностью до тысячи).
type Action struct {
	At        time.Time `json:"at"`
	Name      string    `json:"name"`
	SessionID string    `json:"session_id"`
	Kind      string    `json:"kind"`
	Tokens    int64     `json:"tokens"`
	Result    string    `json:"result"`
}

var (
	reStart     = regexp.MustCompile(`^(.+?) pid=(\d+) act: (?:сжимаю|сбрасываю): контекст (\d+) тыс\.; (.*)$`)
	reCompact   = regexp.MustCompile(`^SIGTERM, /compact, поднимаю --resume ([^\s;]+)`)
	reReset     = regexp.MustCompile(`^SIGTERM, поднимаю новую беседу вместо (\S+)`)
	reTyping    = regexp.MustCompile(`^набираю (\S+) в живой сессии(?:;|$)`)
	rePid       = regexp.MustCompile(`^(.+?) pid=(\d+): (.*)$`)
	reTyped     = regexp.MustCompile(`^набрал \S+ в беседе (\S+)$`)
	reHuman     = regexp.MustCompile(`^человек вводил .* — не набираю$`)
	reTypeFail  = regexp.MustCompile(`^набор \S+: `)
	reCancelled = regexp.MustCompile(` — перезапуск отменён$`)
	reResult    = regexp.MustCompile(`^(.+?): /compact --resume (\S+) за \S+: (сжал, поднимаю|не сжалось|остановлено сигналом)`)
)

// Parse — сделанное из журнала по порядку строк; итог ищется в последующих строках той же сессии. Чужие строки
// (решения, «сжал бы») пропускаются, строки без времени считаются в bad.
func Parse(r io.Reader) ([]Action, int, error) {
	p := parser{open: map[string]int{}, keys: map[int][]string{}}
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	for n := 1; sc.Scan(); n++ {
		stamp, text, ok := strings.Cut(sc.Text(), " ")
		at, err := time.Parse(TimeFormat, stamp)
		if !ok || err != nil {
			p.bad++
			continue
		}
		started, err := p.start(at, text)
		if err != nil {
			return p.out, p.bad, fmt.Errorf("журнал cl, строка %d: %w", n, err)
		}
		if !started && !p.result(text) {
			p.pidLine(text)
		}
	}
	if err := sc.Err(); err != nil {
		return p.out, p.bad, fmt.Errorf("журнал cl: %w", err)
	}
	return p.out, p.bad, nil
}

// parser — разбор журнала: сделанное и то, что ещё ждёт итога.
type parser struct {
	out  []Action
	bad  int
	open map[string]int   // «имя pid» и у сжатия «имя беседа» → индекс в out без итога
	keys map[int][]string // индекс → его ключи в open
}

// settle — итог сделанного i; дальше его итог не ищется.
func (p *parser) settle(i int, result string) {
	p.out[i].Result = result
	for _, k := range p.keys[i] {
		delete(p.open, k)
	}
	delete(p.keys, i)
}

// start — строка «сжимаю» или «сбрасываю»: начало сделанного. Ложь — строка не такая; ошибка — контекст в ней не
// читается.
func (p *parser) start(at time.Time, text string) (bool, error) {
	m := reStart.FindStringSubmatch(text)
	if m == nil {
		return false, nil
	}
	k, err := strconv.ParseInt(m[3], 10, 64)
	if err != nil {
		return false, fmt.Errorf("контекст %q: %w", m[3], err)
	}
	a := Action{At: at, Name: m[1], Tokens: k * 1000, Result: ResultNone}
	ks := []string{m[1] + " " + m[2]}
	switch tail := m[4]; {
	case reCompact.MatchString(tail):
		a.Kind, a.SessionID = KindCompact, reCompact.FindStringSubmatch(tail)[1]
		ks = append(ks, a.Name+" "+a.SessionID)
	case reReset.MatchString(tail):
		a.Kind, a.SessionID, a.Result = KindReset, reReset.FindStringSubmatch(tail)[1], ResultDone
	case reTyping.MatchString(tail):
		a.Kind = KindTypeCompact
		if reTyping.FindStringSubmatch(tail)[1] == TypedClear {
			a.Kind = KindTypeClear
		}
	default:
		return true, nil
	}
	for _, k := range ks {
		p.open[k] = len(p.out)
	}
	p.keys[len(p.out)] = ks
	p.out = append(p.out, a)
	return true, nil
}

// result — итог сжатия перезапуском. Ложь — строка не такая.
func (p *parser) result(text string) bool {
	m := reResult.FindStringSubmatch(text)
	if m == nil {
		return false
	}
	result := ResultFailed
	switch {
	case strings.HasPrefix(m[3], "сжал"):
		result = ResultDone
	case strings.HasPrefix(m[3], "остановлено"):
		result = ResultStopped
	}
	if i, ok := p.open[m[1]+" "+m[2]]; ok {
		p.settle(i, result)
	}
	return true
}

// pidLine — строка «<имя> pid=<N>: …»: итог набора или отменённый перезапуск.
func (p *parser) pidLine(text string) {
	m := rePid.FindStringSubmatch(text)
	if m == nil {
		return
	}
	i, ok := p.open[m[1]+" "+m[2]]
	if !ok {
		return
	}
	typed := p.out[i].Kind == KindTypeCompact || p.out[i].Kind == KindTypeClear
	switch body := m[3]; {
	case reCancelled.MatchString(body):
		p.settle(i, ResultFailed)
	case typed && reTyped.MatchString(body):
		p.out[i].SessionID = reTyped.FindStringSubmatch(body)[1]
		p.settle(i, ResultDone)
	case typed && reHuman.MatchString(body):
		p.settle(i, ResultSkipped)
	case typed && reTypeFail.MatchString(body):
		p.settle(i, ResultFailed)
	}
}

// Read — сделанное из журнала file с моментом в [from, to); журнала нет — ничего.
func Read(file string, from, to time.Time) ([]Action, int, error) {
	f, err := os.Open(file)
	if errors.Is(err, os.ErrNotExist) {
		return nil, 0, nil
	}
	if err != nil {
		return nil, 0, fmt.Errorf("журнал cl: %w", err)
	}
	defer f.Close()
	all, bad, err := Parse(f)
	var out []Action
	for _, a := range all {
		if !a.At.Before(from) && a.At.Before(to) {
			out = append(out, a)
		}
	}
	return out, bad, err
}
