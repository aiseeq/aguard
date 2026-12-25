package main

// Claude под своим pty cl (задание git-admin 26.10 по слову пользователя 17:50:26 CET в транскрипте 6eca916e: «Тут
// доработка cl чтобы он мог своим потомкам слать текст выглядит вариантом получше»): ввод человека идёт через cl в
// master pty, вывод claude — в терминал cl, и cl может набрать /compact или /clear в живой сессии без перезапуска
// (фоновые задачи Claude Code при этом сохраняются — пользователь проверил с chooks).

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/aiseeq/aguard/internal/cllog"
	"github.com/aiseeq/akit/v2/proc"
	"github.com/creack/pty"
	"golang.org/x/sys/unix"
	"golang.org/x/term"
)

// pauses — сроки набора и окон запуска; свои задают только тесты.
type pauses struct {
	selectWait  time.Duration // подтверждение выбора «Yes»
	focusWait   time.Duration
	enterWait   time.Duration
	settle      time.Duration
	retryPause  time.Duration // перед повторным Down после явной подсказки Claude Code
	beforeEnter time.Duration // между текстом и Enter: пачку байт с \r на конце TUI мог бы принять за вставку (проба в tmux 26.10: «/clear», 0,4 с, «\r» — команда)
}

var defaultPauses = pauses{
	selectWait: 10 * time.Second, focusWait: 3 * time.Second, enterWait: time.Second,
	settle: 500 * time.Millisecond, retryPause: time.Second, beforeEnter: 400 * time.Millisecond,
}

const (
	// drainTimeout — сколько ждать остаток вывода claude после его выхода: последний кадр экрана.
	drainTimeout = time.Second
)

// errNoSession — claude сейчас не запущен: набирать некуда.
var errNoSession = errors.New("claude не запущен")

// console — терминал cl для claude под своим pty. Один поток читает ввод человека всё время жизни cl и пишет его
// в pty текущего claude (между запусками ввод теряется); сырой режим терминала — только пока claude запущен:
// сообщения cl между запусками идут в обычный терминал.
type console struct {
	in, out *os.File
	mu      sync.Mutex // master и запись в него: набор cl не перемешивается с вводом человека
	master  *os.File
	raw     *term.State
	typed   atomic.Int64 // последний ввод человека, unix nano
	// drafted — в поле может быть текст человека (draft.go); чисто — после запуска claude, отправки или набора cl.
	// До первого запуска и от прежнего cl без этого знания — может быть.
	drafted atomic.Bool

	winch chan os.Signal
	// note — строка в журнал cl: сбой консоли (claude вышел, а ввод ещё шёл; окно или терминал не вернулись) и
	// сделанное за человека (окно доверия, trust.go).
	note func(string)
	// noted — при этом claude консоль писала в журнал (journalVerdict); ставится до записи: строка решения после неё
	// не должна пойти по короткому правилу.
	noted atomic.Bool
	// trustProcessed — test synchronization after trustWatch has examined output from the PTY.
	trustProcessed func()
	// pauses — сроки этой консоли; nil — defaultPauses.
	pauses *pauses
}

func (c *console) pace() pauses {
	if c.pauses == nil {
		return defaultPauses
	}
	return *c.pauses
}

// openConsole — консоль на терминале cl; ввод не терминал (cl из скрипта) — nil: claude получает терминал напрямую.
func openConsole(in, out *os.File, note func(string)) *console {
	if !term.IsTerminal(int(in.Fd())) || !term.IsTerminal(int(out.Fd())) {
		return nil
	}
	c := &console{in: in, out: out, winch: make(chan os.Signal, 1), note: note}
	c.drafted.Store(true)
	signal.Notify(c.winch, syscall.SIGWINCH)
	go c.pump()
	go c.resize()
	return c
}

// pump — ввод человека в pty текущего claude. Читает до конца ввода cl; на выходе cl его не ждут.
func (c *console) pump() {
	buf := make([]byte, 4096)
	for {
		n, err := c.in.Read(buf)
		if n > 0 {
			c.typed.Store(time.Now().UnixNano())
			c.drafted.Store(draftAfter(c.drafted.Load(), buf[:n]))

			c.mu.Lock()
			if c.master != nil {
				if _, werr := c.master.Write(buf[:n]); werr != nil { // claude вышел — ввод некуда девать
					c.report("ввод человека не дошёл до claude", werr)
				}
			}
			c.mu.Unlock()
		}
		if err != nil {
			if !gone(err) { // вкладку закрыли — терминала нет, дальше cl выйдет по SIGHUP
				c.report("ввод cl кончился", err)
			}
			return
		}
	}
}

// report — сбой консоли в журнал.
func (c *console) report(what string, err error) {
	c.say(fmt.Sprintf("pty: %s: %v", what, err))
}

// say — строка в журнал; журнала нет (тест) — молча: консоль от этого не ломается.
func (c *console) say(s string) {
	if c.note != nil {
		c.noted.Store(true)
		c.note(s)
	}
}

// resize — размер окна cl в pty claude.
func (c *console) resize() {
	for range c.winch {
		c.mu.Lock()
		if c.master != nil {
			if err := pty.InheritSize(c.in, c.master); err != nil { // claude останется в прежнем размере
				c.report("размер окна", err)
			}
		}
		c.mu.Unlock()
	}
}

// start запускает cmd под новым pty и переводит терминал cl в сырой режим. Вернувшаяся функция ждёт остаток вывода,
// закрывает pty и возвращает терминал — звать после выхода claude. home — домашняя папка для окна workspace; addDirs
// — только собственные --add-dir cl. Один watcher распознаёт оба вида окон на первом экране (trust.go).
func (c *console) start(cmd *exec.Cmd, home string, blockAddDir bool, addDirs ...string) (func(), error) {
	size, err := pty.GetsizeFull(c.in)
	if err != nil {
		return nil, fmt.Errorf("размер окна: %w", err)
	}
	master, err := pty.StartWithSize(cmd, size)
	if err != nil {
		return nil, fmt.Errorf("pty: %w", err)
	}
	c.drafted.Store(false) // новый claude — поле пусто
	c.noted.Store(false)
	c.noteUserAddDir(blockAddDir)
	finish, err := c.attachTrust(master, home, blockAddDir, addDirs)
	if err != nil { // без сырого режима ввод шёл бы строками с эхом — claude не запускать
		return nil, errors.Join(err, stopChild(cmd), master.Close())
	}
	return finish, nil
}

// attachTrust — attach с просмотром окон доверия на первом экране.
func (c *console) attachTrust(master *os.File, home string, blockAddDir bool, addDirs []string) (func(), error) {
	var trust *trustWatch
	trust = newTrustWatchWithCallbacks(home, addDirs, func(win trustWindow) { c.handleTrustWindow(win, trust) }, trustWatchCallbacks{
		pathError:   func(dir string, err error) { c.say(cllog.TrustPathResolveFailed(dir, err)) },
		scanLimit:   func(limit int) { c.say(cllog.TrustScanLimit(limit)) },
		processed:   c.trustProcessed,
		blockAddDir: blockAddDir,
	})
	finish, err := c.attach(master, trust)
	if err != nil {
		trust.close()
		return nil, err
	}
	return func() { finish(); trust.close() }, nil
}

func (c *console) noteUserAddDir(block bool) {
	if block {
		c.say(cllog.TrustUserAddDir())
	}
}

func (c *console) handleTrustWindow(win trustWindow, w *trustWatch) {
	if win.account {
		c.confirmAccountDialog(w)
		return
	}
	if win.blocked {
		return
	}
	if win.ambiguous {
		if win.wrapped {
			c.say(cllog.TrustWrappedDir(win.dir))
			return
		}
		c.say(cllog.TrustAmbiguousDir(win.dir))
		return
	}
	if win.key == "foreign" {
		c.say(cllog.TrustForeignDir(win.dir))
		return
	}
	c.confirmTrust(win, w)
}

// parseAccountDialog extracts ordered choices from one fresh screen frame. Claude moves words
// with CSI G, so parse the positioned screen text rather than the raw escape stream.
func parseAccountDialog(raw []byte) ([]string, bool) {
	text := bytes.ReplaceAll(trustScreenText(raw), []byte{0}, nil)
	lines := bytes.Split(text, []byte{'\n'})
	title := accountDialogTitle(lines)
	if title < 0 || !accountDialogIdentity(lines[title+1:]) {
		return nil, false
	}
	items, selected, continueIndex := accountDialogChoices(lines[title+1:])
	return items, selected == 0 && continueIndex == len(items)-1 && continueIndex > 0
}

func accountDialogTitle(lines [][]byte) int {
	for i, line := range lines {
		line = bytes.TrimSpace(bytes.TrimSuffix(line, []byte{'\r'}))
		line = bytes.TrimSpace(bytes.TrimPrefix(line, []byte("❯")))
		if bytes.Contains(compactText(line), []byte("Thissessionbelongstoanotheraccount")) {
			return i
		}
	}
	return -1
}

func accountMenuTextRedraw(raw []byte) bool {
	if !bytes.Contains(raw, []byte("\x1b[1B")) {
		return false
	}
	compact := compactText(escSeq.ReplaceAll(raw, nil))
	for _, choice := range [][]byte{
		[]byte("ExitClaudeCode"), []byte("Changelogin"), []byte("Copyto"),
		[]byte("Continue,anddon'taskagain"), []byte("Continuethissessionas"),
	} {
		if bytes.Contains(compact, choice) {
			return true
		}
	}
	return false
}

func accountDialogCanConfirm(lineSelected bool, items []string, selected int) bool {
	return lineSelected && accountDialogMenuHasContinue(items, selected)
}

func accountDialogIdentity(lines [][]byte) bool {
	started, loggedIn := false, false
	for _, rawLine := range lines {
		compact := compactText(bytes.TrimSpace(rawLine))
		if bytes.HasPrefix(compact, []byte("Startedas")) {
			started = true
		} else if bytes.HasPrefix(compact, []byte("Loggedinas")) && started {
			loggedIn = true
		}
		if accountDialogMenuPrefix(compact) {
			break
		}
	}
	// The ordered metadata pair rejects prose quoting only the dialog.
	return started && loggedIn
}

func accountDialogMenuPrefix(compact []byte) bool {
	return bytes.HasPrefix(compact, []byte("ExitClaudeCode")) || bytes.HasPrefix(compact, []byte("Changelogin")) ||
		bytes.HasPrefix(compact, []byte("❯ExitClaudeCode"))
}

func accountDialogChoices(lines [][]byte) ([]string, int, int) {
	var items []string
	selected := -1
	continueIndex := -1
	for _, rawLine := range lines {
		line := strings.TrimSpace(string(rawLine))
		compact := string(compactText([]byte(line)))
		if strings.HasPrefix(line, "❯") {
			selected = len(items)
			line = strings.TrimSpace(strings.TrimPrefix(line, "❯"))
			compact = string(compactText([]byte(line)))
		}
		if strings.HasPrefix(compact, "Entertoconfirm") {
			break
		}
		if line == "" {
			continue
		}
		isContinue := strings.HasPrefix(compact, "Continue,anddon'taskagain") || strings.HasPrefix(compact, "Continuethissessionas")
		if accountDialogChoice(compact) {
			items = append(items, line)
			if isContinue {
				continueIndex = len(items) - 1
			}
			continue
		}
		// Dialog metadata (Started as / Logged in as) is allowed before the options; unrelated lines after them end the frame.
		if len(items) > 0 {
			break
		}
	}
	return items, selected, continueIndex
}

func accountDialogChoice(compact string) bool {
	return compact == "ExitClaudeCode" || compact == "Changelogin" ||
		strings.HasPrefix(compact, "Copyto") && strings.Contains(compact, "andcontinue") ||
		strings.HasPrefix(compact, "Continue,anddon'taskagain") || strings.HasPrefix(compact, "Continuethissessionas")
}

func accountDialogScreenText(raw []byte) bool {
	_, ok := parseAccountDialog(raw)
	return ok
}

// confirmAccountDialog walks the visible options and confirms only the persistent Continue choice.
func (c *console) confirmAccountDialog(w *trustWatch) {
	deadline := time.NewTimer(c.pace().selectWait)
	defer deadline.Stop()
	w.selectMu.Lock()
	items, frameOK := parseAccountDialog(w.accountBuf)
	w.selectMu.Unlock()
	if !frameOK {
		c.failAccountDialog(w, c.pace().selectWait)
		return
	}
	w.selectMu.Lock()
	w.accountSelecting = true
	w.selectMu.Unlock()
	selected, err := c.walkAccountDialogChoices(w, items, deadline)
	if err != nil {
		c.say(cllog.AccountDialogWriteFailed(err))
		w.finishAccountDialog()
		return
	}
	if !selected {
		return
	}
	entered := c.armTrustSelection(w, nil, false, true, nil)
	if err := c.write("\r"); err != nil {
		w.stopSelecting(entered)
		c.say(cllog.AccountDialogWriteFailed(err))
		w.finishAccountDialog()
		return
	}
	timer := time.NewTimer(c.pace().enterWait)
	defer timer.Stop()
	select {
	case result := <-entered:
		w.stopSelecting(entered)
		if result != trustSelectionGone {
			c.failAccountDialog(w, c.pace().enterWait)
			return
		}
	case <-timer.C:
		w.stopSelecting(entered)
		c.failAccountDialog(w, c.pace().enterWait)
		return
	case <-w.stop:
		w.stopSelecting(entered)
		w.finishAccountDialog()
		return
	}
	w.finishAccountDialog()
	c.say(cllog.AccountDialogContinued())
}

func (c *console) failAccountDialog(w *trustWatch, wait time.Duration) {
	c.say(cllog.AccountDialogNotSelected(wait))
	w.finishAccountDialog()
}

func (c *console) walkAccountDialogChoices(w *trustWatch, items []string, deadline *time.Timer) (bool, error) {
	const maxAccountDialogSteps = 8
	selectedRow := 0 // экранный снимок начинается с Exit выделенного
	for steps := 0; selectedRow < len(items)-1 && steps < maxAccountDialogSteps; steps++ {
		if steps > 0 {
			time.Sleep(c.pace().settle)
		}
		event := c.armTrustSelection(w, nil, false, false, nil)
		if err := c.write(keyDown); err != nil {
			w.stopSelecting(event)
			return false, err
		}
		select {
		case result := <-event:
			w.selectMu.Lock()
			redraw := append([]byte(nil), w.selectBuf...)
			w.selectMu.Unlock()
			w.stopSelecting(event)
			if result != trustSelectionRedrawn {
				c.failAccountDialog(w, c.pace().selectWait)
				return false, nil
			}
			nextRow := selectedRow + 1
			lineSelected := accountDialogSelectedLine(trustScreenText(redraw), items[nextRow])
			if !lineSelected {
				c.failAccountDialog(w, c.pace().selectWait)
				return false, nil
			}
			selectedRow = nextRow // строка выбранного пункта видна прямо в перерисовке
			if selectedRow == len(items)-1 {
				if !accountDialogCanConfirm(lineSelected, items, selectedRow) {
					c.failAccountDialog(w, c.pace().selectWait)
					return false, nil
				}
				return true, nil
			}
		case <-deadline.C:
			w.stopSelecting(event)
			c.failAccountDialog(w, c.pace().selectWait)
			return false, nil
		case <-w.stop:
			w.stopSelecting(event)
			w.finishAccountDialog()
			return false, nil
		}
	}
	c.failAccountDialog(w, c.pace().selectWait)
	return false, nil
}

func accountDialogMenuHasContinue(items []string, selected int) bool {
	return selected >= 0 && selected < len(items) && strings.HasPrefix(string(compactText([]byte(items[selected]))), "Continue,anddon'taskagain") ||
		selected >= 0 && selected < len(items) && strings.HasPrefix(string(compactText([]byte(items[selected]))), "Continuethissessionas")
}

func accountDialogSelectedLine(screen []byte, item string) bool {
	needle := compactText([]byte("❯" + item))
	screen = bytes.ReplaceAll(screen, []byte{0}, nil)
	screen = bytes.ReplaceAll(screen, []byte{trustCursorGap}, nil)
	for _, line := range bytes.FieldsFunc(screen, func(r rune) bool { return r == '\r' || r == '\n' }) {
		if bytes.HasPrefix(compactText(bytes.TrimSpace(line)), needle) {
			return true
		}
	}
	return false
}

// attach — терминал cl в сыром режиме, ввод человека — в master, вывод claude из него — в терминал cl: для только что
// запущенного claude и для живого, которого передал прежний cl (upgrade.go). watch не nil — ему копия вывода.
// finish — как у start.
func (c *console) attach(master *os.File, watch io.Writer) (func(), error) {
	raw, err := term.MakeRaw(int(c.in.Fd()))
	if err != nil {
		return nil, fmt.Errorf("сырой режим терминала: %w", err)
	}
	c.mu.Lock()
	c.master, c.raw = master, raw
	c.mu.Unlock()
	drained := make(chan struct{})
	go func() {
		// конец — EIO: claude вышел и закрыл свою сторону; иное — сбой вывода
		out := io.Writer(c.out)
		if watch != nil {
			out = io.MultiWriter(c.out, watch)
		}
		if _, err := io.Copy(out, master); err != nil && !gone(err) {
			c.report("вывод claude", err)
		}
		close(drained)
	}()
	return func() {
		select {
		case <-drained:
		case <-time.After(drainTimeout):
		}
		c.mu.Lock()
		c.master = nil
		c.mu.Unlock()
		if err := master.Close(); err != nil {
			c.report("закрыть pty", err)
		}
		c.restore()
	}, nil
}

// handOver готовит master живого claude к exec нового cl: снимает close-on-exec и возвращает терминал в обычный режим
// (новый cl сам переведёт его в сырой и запомнит обычный — иначе на выходе вернул бы сырой). Держит mu до exec: набор
// cl и запись ввода не начнутся; ввод, который поток уже прочёл, но не записал, пропадёт — поэтому cl зовёт exec, когда
// человек молчит humanQuiet. typed — последний ввод человека, новый cl считает тишину от него. back — exec не вышел:
// вернуть как было.
func (c *console) handOver() (fd int, typed int64, back func(), err error) {
	c.mu.Lock()
	if c.master == nil {
		c.mu.Unlock()
		return 0, 0, nil, errNoSession
	}
	raw := c.raw
	cloexec := func(flag int) error {
		conn, err := c.master.SyscallConn()
		if err != nil {
			return err
		}
		var ferr error
		if err := conn.Control(func(f uintptr) { fd = int(f); _, ferr = unix.FcntlInt(f, unix.F_SETFD, flag) }); err != nil {
			return err
		}
		return ferr
	}
	if err := cloexec(0); err != nil {
		c.mu.Unlock()
		return 0, 0, nil, fmt.Errorf("pty claude для нового cl: %w", err)
	}
	if raw != nil {
		if err := term.Restore(int(c.in.Fd()), raw); err != nil {
			c.mu.Unlock()
			return 0, 0, nil, errors.Join(fmt.Errorf("вернуть режим терминала: %w", err), cloexec(unix.FD_CLOEXEC))
		}
	}
	return fd, c.typed.Load(), func() {
		defer c.mu.Unlock()
		if err := cloexec(unix.FD_CLOEXEC); err != nil {
			c.report("pty claude: close-on-exec", err)
		}
		if raw != nil {
			if _, err := term.MakeRaw(int(c.in.Fd())); err != nil {
				c.report("сырой режим терминала", err)
			}
		}
	}, nil
}

// stopChild — убить запущенный claude и дождаться его: без Wait он остался бы зомби.
func stopChild(cmd *exec.Cmd) error {
	if _, err := proc.StopChild(cmd.Process.Pid, 0, func() error { return cmd.Process.Kill() }); err != nil {
		return fmt.Errorf("остановить claude: %w", err)
	}
	if err := cmd.Wait(); err != nil {
		var exit *exec.ExitError
		if !errors.As(err, &exit) { // убитый процесс выходит с ошибкой — это и ждали
			return fmt.Errorf("дождаться claude: %w", err)
		}
	}
	return nil
}

// restore возвращает терминал cl в обычный режим; звать и на панике, и на выходе по сигналу.
func (c *console) restore() {
	c.mu.Lock()
	raw := c.raw
	c.raw = nil
	c.mu.Unlock()
	if raw != nil {
		if err := term.Restore(int(c.in.Fd()), raw); err != nil && !gone(err) { // вкладку закрыли — возвращать некуда
			c.report("вернуть режим терминала", err)
		}
	}
}

// gone — терминала больше нет: вкладку закрыли (EIO на pty без master) или ввод кончился. Обычный конец, не сбой
// (пилот 26.10: закрытие панели tmux давало обе строки в журнал).
func gone(err error) bool {
	return errors.Is(err, syscall.EIO) || errors.Is(err, io.EOF)
}

// idle — сколько человек ничего не вводил; не вводил с запуска cl — с нуля unix-времени (очень долго).
func (c *console) idle(now time.Time) time.Duration {
	return now.Sub(time.Unix(0, c.typed.Load()))
}

// typeLine набирает text в поле ввода claude и отдельно — Enter.
func (c *console) typeLine(text string) error {
	if err := c.write(text); err != nil {
		return err
	}
	time.Sleep(c.pace().beforeEnter)
	if err := c.write("\r"); err != nil {
		return err
	}
	c.drafted.Store(false)
	return nil
}

// emptySeen — aguard видел поле пустым после asked: чисто, если человек с тех пор ничего не вводил.
func (c *console) emptySeen(asked time.Time) {
	if c.typed.Load() < asked.UnixNano() {
		c.drafted.Store(false)
	}
}

// clean — человек текста в поле не набирал: всё, что там видно, — подсказка Claude Code.
func (c *console) clean() bool {
	return !c.drafted.Load()
}

func (c *console) write(s string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.master == nil {
		return errNoSession
	}
	if _, err := io.WriteString(c.master, s); err != nil {
		return fmt.Errorf("ввод в pty: %w", err)
	}
	return nil
}
