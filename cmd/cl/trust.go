package main

// Claude Code не сохраняет доверие к домашней папке («for security home-directory trust is never saved»), поэтому
// cl распознаёт её окно вместе с окнами своих --add-dir. Окно смены учётки наблюдается на всём протяжении сессии.

import (
	"bytes"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/aiseeq/aguard/internal/cllog"
)

// trustSelectWait — сколько ждать подтверждения выбора «Yes»; переменная, чтобы тесты могли задать короткий срок.
var trustSelectWait = 10 * time.Second
var trustFocusWait = 3 * time.Second
var trustEnterWait = time.Second
var trustSettle = 500 * time.Millisecond

// trustRetryPause — задержка перед повторным Down после явной подсказки Claude Code.
var trustRetryPause = time.Second

const (
	trustScanMax        = 64 << 10 // Широкие терминалы могут вывести несколько окон до баннера REPL.
	keyDown             = "\x1b[B" // По умолчанию выбран отрицательный пункт («No, exit», «No, start without it»).
	trustCursorGap byte = 1        // курсорный отступ может быть пробелом или переносом строки
)

var (
	readerEcho = regexp.MustCompile(`\x1b\[[0-9]+G ?y[\x1b\r\n]`)
	escSeq     = regexp.MustCompile("\x1b\\[[0-?]*[ -/]*[@-~]|\x1b\\][^\x07\x1b]*(?:\x07|\x1b\\\\)|\x1b[^\\[\\]]")
)

type trustWindow struct {
	dir       string
	yes       string
	key       string // home, add-dir или foreign
	reader    bool
	ambiguous bool
	wrapped   bool
	addDir    bool
	blocked   bool
	account   bool
}

type trustPathError func(string, error)

type trustWatchCallbacks struct {
	pathError   trustPathError
	scanLimit   func(int)
	processed   func()
	observed    func(trustWindow)
	blockAddDir bool
}

// trustWatch распознаёт диалоги в начальном выводе и подтверждает их через последовательную очередь.
type trustWatch struct {
	selectMu         sync.Mutex
	selectBuf        []byte
	recentBuf        []byte
	selecting        bool
	checkingEnter    bool
	selectedDir      []byte
	selectionEvent   chan trustSelectionEvent // отдельное ожидание для каждого нажатия ↓ вместе с его Enter
	selectedNeedle   []byte
	buf              []byte
	accountBuf       []byte
	accountActive    bool
	accountBlocked   bool
	accountSelecting bool
	scanDone         bool
	repl             atomic.Bool // баннер беседы уже был: окна запуска позади
	homeDir          string
	addDirs          map[string]bool
	seen             map[string]bool
	windows          chan trustWindow
	stop             chan struct{}
	workerDone       chan struct{}
	stopOnce         sync.Once
	onWindow         func(trustWindow)
	pathError        trustPathError
	scanLimit        func(int)
	processed        func()
	observed         func(trustWindow)
	blockAddDir      bool
}

type trustSelectionEvent uint8

const (
	trustSelectionRedrawn trustSelectionEvent = iota + 1
	trustSelectionPrompt
	trustSelectionFocus
	trustSelectionGone
)

func newTrustWatch(home string, addDirs []string, onWindow func(trustWindow)) *trustWatch {
	return newTrustWatchWithCallbacks(home, addDirs, onWindow, trustWatchCallbacks{})
}

func newTrustWatchWithCallbacks(home string, addDirs []string, onWindow func(trustWindow), callback trustWatchCallbacks) *trustWatch {
	w := &trustWatch{
		homeDir:     cleanTrustDir(home, home),
		pathError:   callback.pathError,
		scanLimit:   callback.scanLimit,
		processed:   callback.processed,
		observed:    callback.observed,
		blockAddDir: callback.blockAddDir,
		seen:        make(map[string]bool),
		windows:     make(chan trustWindow, 128),
		stop:        make(chan struct{}),
		workerDone:  make(chan struct{}),
		onWindow:    onWindow,
	}
	w.addDirs = trustDirSetWithError(addDirs, home, w.pathError)
	go w.run()
	return w
}

func (w *trustWatch) run() {
	defer close(w.workerDone)
	for {
		select {
		case <-w.stop:
			return
		case win := <-w.windows:
			w.onWindow(win)
			if w.processed != nil {
				w.processed()
			}
		}
	}
}

func (w *trustWatch) close() {
	w.stopOnce.Do(func() { close(w.stop) })
	<-w.workerDone
}

func cleanTrustDir(dir, home string) string {
	if dir == "~" {
		return filepath.Clean(home)
	}
	if strings.HasPrefix(dir, "~/") {
		dir = filepath.Join(home, dir[2:])
	}
	return filepath.Clean(dir)
}

func trustDirKeys(dir, home string, report trustPathError) []string {
	dir = cleanTrustDir(dir, home)
	keys := []string{dir}
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		if !os.IsNotExist(err) && report != nil {
			report(dir, err)
		}
		return keys
	}
	resolved = filepath.Clean(resolved)
	if resolved != dir {
		keys = append(keys, resolved)
	}
	return keys
}

func trustDirSet(dirs []string, home string) map[string]bool {
	return trustDirSetWithError(dirs, home, nil)
}

func trustDirSetWithError(dirs []string, home string, report trustPathError) map[string]bool {
	set := make(map[string]bool, len(dirs)*2)
	for _, dir := range dirs {
		for _, key := range trustDirKeys(dir, home, report) {
			set[key] = true
		}
	}
	return set
}

func firstTrustPathError(report []trustPathError) trustPathError {
	if len(report) == 0 {
		return nil
	}
	return report[0]
}

// Write наблюдает начальные окна доверия и окно учётки в любой момент сессии; вывод проходит в терминал cl.
func (w *trustWatch) Write(p []byte) (int, error) {
	w.selectMu.Lock()
	w.recentBuf = append(w.recentBuf, p...)
	if len(w.recentBuf) > trustScanMax {
		w.recentBuf = append(w.recentBuf[:0], w.recentBuf[len(w.recentBuf)-trustScanMax:]...)
	}
	if w.selecting && w.selectionEvent != nil {
		w.selectBuf = append(w.selectBuf, p...)
		w.observeSelectionLocked()
	}
	w.observeAccountDialogLocked(p)
	w.selectMu.Unlock()

	if w.scanDone {
		return len(p), nil
	}
	w.buf = append(w.buf, p...)
	scan := w.buf
	if len(scan) > trustScanMax {
		scan = scan[:trustScanMax]
	}
	windows, complete := scanTrustWindows(scan, w.homeDir, w.addDirs, w.pathError)
	w.queueWindows(windows)
	limitReached := len(w.buf) >= trustScanMax
	if complete || limitReached {
		w.scanDone = true
		w.repl.Store(complete)
		w.buf = nil
		if limitReached && !complete && w.scanLimit != nil {
			w.scanLimit(trustScanMax)
		}
	}
	return len(p), nil
}

// observeAccountDialogLocked scans only the incoming chunk and the small title overlap, or one candidate frame.
// Caller holds selectMu.
func (w *trustWatch) observeAccountDialogLocked(p []byte) {
	leftDialog := bytes.Contains(p, []byte("\x1b[2J")) || bytes.Contains(p, []byte("\x1b[0J")) ||
		bytes.Contains(p, []byte("Claude Code v")) || bytes.Contains(p, []byte("\r\n❯ ")) || bytes.Contains(p, []byte("\n❯ "))
	if leftDialog {
		if w.accountBlocked {
			w.accountBlocked, w.accountActive = false, false
			w.accountBuf = nil
			delete(w.seen, "account-dialog\x00")
		}
	}
	if !w.accountActive && !w.accountBlocked {
		const accountTail = 4096
		if len(w.accountBuf) > accountTail {
			w.accountBuf = append(w.accountBuf[:0], w.accountBuf[len(w.accountBuf)-accountTail:]...)
		}
		// CSI G can split the title into words; "This" is a cheap candidate trigger,
		// while the normalized parser validates the complete frame.
		if bytes.Contains(p, []byte("This")) || bytes.Contains(w.accountBuf, []byte("This")) {
			combined := append(append([]byte(nil), w.accountBuf...), p...)
			w.accountBuf = combined
			if len(w.accountBuf) > accountTail {
				w.accountBuf = append(w.accountBuf[:0], w.accountBuf[len(w.accountBuf)-accountTail:]...)
			}
			if _, ok := parseAccountDialog(w.accountBuf); ok {
				w.accountActive = true
				w.queueWindows([]trustWindow{{key: "account-dialog", account: true}})
			}
		} else {
			// Keep a bounded overlap for titles split by CSI G and across writes.
			keep := 256
			if len(w.accountBuf) > keep {
				w.accountBuf = append(w.accountBuf[:0], w.accountBuf[len(w.accountBuf)-keep:]...)
			}
			w.accountBuf = append(w.accountBuf, p...)
		}
	}
}

// observeSelectionLocked — разобрать вывод, накопленный с последнего нажатия, и сообщить событие. Выбран «Yes» — остаток
// вывода сразу идёт в проверку Enter: возврат на «No» или другое окно могли прийти одним куском с выбором.
func (w *trustWatch) observeSelectionLocked() {
	event := w.classifySelectionLocked()
	if event == trustSelectionRedrawn && w.selectedNeedle != nil {
		w.selectionEvent <- event
		w.selectBuf = w.afterSelectedLocked()
		w.checkingEnter = true
		event = w.classifySelectionLocked()
	}
	if event != 0 {
		w.selecting = false
		w.selectionEvent <- event
	} else if len(w.selectBuf) > trustScanMax {
		w.selectBuf = append(w.selectBuf[:0], w.selectBuf[len(w.selectBuf)-trustScanMax:]...)
	}
}

// markerDown — выделение переехало строкой ниже без перерисовки текста пунктов.
var markerDown = []byte("\x1b[1B❯")

// afterSelectedLocked — вывод после выбора «Yes», каким бы из трёх способов (эхо диктора, ❯ строкой ниже, строка целиком)
// его ни показали.
func (w *trustWatch) afterSelectedLocked() []byte {
	if at := readerEcho.FindIndex(w.selectBuf); at != nil {
		return slices.Clone(w.selectBuf[at[1]:])
	}
	if _, rest, ok := bytes.Cut(w.selectBuf, markerDown); ok {
		return slices.Clone(rest)
	}
	_, rest, _ := bytes.Cut(compactText(escSeq.ReplaceAll(w.selectBuf, nil)), w.selectedNeedle)
	return slices.Clone(rest)
}

// classifySelectionLocked — что значит вывод, накопленный с последнего нажатия: проверка Enter (окно ушло, снова «❯ No»,
// подсказка), ожидание фокуса или выбор «Yes» после Down. 0 — ещё ничего.
func (w *trustWatch) classifySelectionLocked() trustSelectionEvent {
	compact := compactText(escSeq.ReplaceAll(w.selectBuf, nil))
	switch {
	case w.checkingEnter:
		return enterEvent(compact, w.selectedDir)
	case w.selectedNeedle == nil && trustNoFocusForDir(compact, w.selectedDir):
		return trustSelectionFocus
	case readerEcho.Match(w.selectBuf) || (len(w.selectedNeedle) > 0 && bytes.Contains(compact, w.selectedNeedle)) ||
		!w.accountSelecting && bytes.Contains(w.selectBuf, markerDown) ||
		w.accountSelecting && accountMenuTextRedraw(w.selectBuf):
		return trustSelectionRedrawn
	case trustRetryPrompt(compact):
		return trustSelectionPrompt
	}
	return 0
}

// enterEvent — вывод после Enter: баннер REPL или меню другого окна — окно ушло; «❯ No» в том же окне или без нового
// заголовка, подсказка — Enter не принят; прочее (кадр REPL с курсором поля ввода, недорисованное окно) — не событие.
func enterEvent(compact, dir []byte) trustSelectionEvent {
	// баннер REPL — окна позади; ниже него история беседы (--resume), где текст окна — не окно
	if bytes.Contains(bytes.ToLower(compact), replBanner) {
		return trustSelectionGone
	}
	heading := trustHeadingAt(compact)
	window := compact[max(heading, 0):]
	same, noFocus := heading < 0 || trustWindowOf(window, dir), trustNoFocusAt(window) >= 0
	switch {
	case !same && (noFocus || trustWindowOf(window, nil)): // «❯» в новом окне появляется позже самих пунктов
		return trustSelectionGone
	case same && noFocus:
		return trustSelectionFocus
	case trustRetryPrompt(compact):
		return trustSelectionPrompt
	}
	return 0
}

// trustWindowOf — в тексте окна спрашивают про папку dir: сразу за путём идёт пояснение окна. Одного пути мало:
// «/home/alice» есть и в «/home/alice/.cache/worktrees» следующего окна. Пустой dir — про любую.
func trustWindowOf(window, dir []byte) bool {
	return slices.ContainsFunc(trustLabels, func(p trustLabel) bool {
		return bytes.Contains(bytes.ToLower(window), bytes.ToLower(slices.Concat(dir, p.marker)))
	})
}

// replBanner — баннер беседы «Claude Code v…» строчными без пробелов.
var replBanner = []byte("claudecodev")

// trustNoChoices — отрицательный пункт окон: «No, exit» (окно рабочей папки и add-dir до 2.1.349) и «No, start without it»
// (add-dir с 2.1.349).
var trustNoChoices = [][]byte{compactText([]byte("❯No,exit")), compactText([]byte("❯No,start without it"))}

// trustNoFocusAt — где в тексте последний выделенный отрицательный пункт, -1 — нет.
func trustNoFocusAt(compact []byte) int {
	focus := -1
	for _, choice := range trustNoChoices {
		focus = max(focus, bytes.LastIndex(compact, choice))
	}
	return focus
}

func trustNoFocus(compact []byte) bool {
	focus := trustNoFocusAt(compact)
	return focus >= 0 && focus > trustHeadingAt(compact)
}

// trustHeadingAt — где в тексте последний заголовок окна доверия, -1 — нет.
func trustHeadingAt(compact []byte) int {
	at := -1
	for _, p := range trustLabels {
		at = max(at, bytes.LastIndex(compact, p.label))
	}
	return at
}

func trustNoFocusForDir(compact, dir []byte) bool {
	focus := trustNoFocusAt(compact)
	if focus < 0 {
		return false
	}
	if len(dir) == 0 {
		return trustNoFocus(compact)
	}
	path := bytes.LastIndex(compact, dir)
	return path >= 0 && focus > path
}

func (w *trustWatch) queueWindows(windows []trustWindow) {
	for _, win := range windows {
		win.blocked = win.addDir && w.blockAddDir
		key := win.key + "\x00" + win.dir
		if w.seen[key] {
			continue
		}
		w.seen[key] = true
		if w.observed != nil {
			w.observed(win)
		}
		select {
		case w.windows <- win:
		case <-w.stop:
		}
	}
}

func (w *trustWatch) finishAccountDialog() {
	w.selectMu.Lock()
	w.accountActive = false
	w.accountBlocked = true
	w.accountSelecting = false
	w.accountBuf = nil
	w.selectMu.Unlock()
}

// trustRetryPrompt matches the distinctive retry instruction. Claude may redraw it
// as a screen diff and leave the initial "E" of "Esc" from the prior frame in place.
func trustRetryPrompt(compact []byte) bool {
	return bytes.Contains(compact, compactText([]byte("To add it, press ↓ to Yes, then Enter")))
}

// compactText removes ANSI and whitespace while mapping each compact byte back to its source offset.
func compactText(raw []byte) []byte {
	compact, _ := compactOffsets(raw)
	return compact
}

func compactOffsets(raw []byte) ([]byte, []int) {
	var compact []byte
	var offsets []int
	for i := 0; i < len(raw); {
		r, size := utf8.DecodeRune(raw[i:])
		if !unicode.IsSpace(r) && r != rune(trustCursorGap) {
			compact = append(compact, raw[i:i+size]...)
			for range size {
				offsets = append(offsets, i)
			}
		}
		i += size
	}
	return compact, offsets
}

// trustScreenText removes terminal controls while retaining horizontal gaps that separate path words.
func trustScreenText(raw []byte) []byte {
	b := trustScreenBuilder{column: 1, columnKnown: true}
	for i := 0; i < len(raw); {
		if raw[i] == '\r' || raw[i] == '\n' {
			b.newLine(raw[i])
			i++
			continue
		}
		if end, ok := b.consumeCSI(raw, i); ok {
			i = end
			continue
		}
		if end, ok := consumeTrustEscape(raw, i); ok {
			i = end
			continue
		}
		i = b.appendRune(raw, i)
	}
	return b.text
}

type trustScreenBuilder struct {
	text        []byte
	column      int
	lineHasText bool
	columnKnown bool
}

func (b *trustScreenBuilder) consumeCSI(raw []byte, start int) (int, bool) {
	if start+1 >= len(raw) || raw[start] != '\x1b' || raw[start+1] != '[' {
		return start, false
	}
	end := start + 2
	for end < len(raw) && (raw[end] < 0x40 || raw[end] > 0x7e) {
		end++
	}
	if end == len(raw) {
		return start, false
	}
	b.applyCSI(raw[start+2:end], raw[end])
	return end + 1, true
}

func (b *trustScreenBuilder) applyCSI(params []byte, final byte) {
	switch final {
	case 'G':
		target, valid := trustCSIParam(params, 1)
		if !valid {
			b.markAmbiguous()
			return
		}
		b.setColumn(target)
	case 'C':
		step, valid := trustCSIParam(params, 1)
		if !valid {
			b.markAmbiguous()
			return
		}
		b.moveRight(step)
	case 'A', 'B', 'D', 'E', 'F', 'H', 'f', 'd':
		b.markAmbiguous()
	}
}

func (b *trustScreenBuilder) setColumn(target int) {
	if !b.lineHasText {
		b.column, b.columnKnown = target, true
		return
	}
	if !b.columnKnown || target < b.column {
		b.text = append(b.text, 0)
	} else if target > b.column {
		b.text = appendCursorGap(b.text)
	}
	b.column, b.columnKnown = target, true
}

func (b *trustScreenBuilder) moveRight(step int) {
	if b.lineHasText && step > 0 {
		b.text = appendCursorGap(b.text)
	}
	b.column += step
}

func (b *trustScreenBuilder) markAmbiguous() {
	if b.lineHasText {
		b.text = append(b.text, 0)
		b.columnKnown = false
	}
}

func (b *trustScreenBuilder) newLine(char byte) {
	b.text = append(b.text, char)
	b.column, b.lineHasText, b.columnKnown = 1, false, true
}

func (b *trustScreenBuilder) appendRune(raw []byte, start int) int {
	r, size := utf8.DecodeRune(raw[start:])
	if r == ' ' && !b.lineHasText {
		// Отступ в начале строки — разметка, как сдвиг ESC[nG: с 2.1.349 Claude Code отступает пробелами, и отступ
		// строки под путём иначе становится хвостом пути.
		b.column++
		return start + size
	}
	b.text = append(b.text, raw[start:start+size]...)
	b.lineHasText = b.lineHasText || !unicode.IsSpace(r)
	if r > 0x7f {
		b.columnKnown = false
	} else {
		b.column += size
	}
	return start + size
}

func consumeTrustEscape(raw []byte, start int) (int, bool) {
	if start >= len(raw) || raw[start] != '\x1b' {
		return start, false
	}
	if seq := escSeq.FindIndex(raw[start:]); seq != nil && seq[0] == 0 {
		return start + seq[1], true
	}
	return start, false
}

func trustCSIParam(params []byte, fallback int) (int, bool) {
	field := bytes.TrimLeft(params, "?><!")
	if end := bytes.IndexByte(field, ';'); end >= 0 {
		field = field[:end]
	}
	if len(field) == 0 {
		return fallback, true
	}
	value, err := strconv.Atoi(string(field))
	if value == 0 {
		value = fallback
	}
	return value, err == nil
}

func lastIsSpace(text []byte) bool {
	return len(text) > 0 && (text[len(text)-1] == ' ' || text[len(text)-1] == '\t')
}

func appendCursorGap(text []byte) []byte {
	if lastIsSpace(text) || len(text) > 0 && text[len(text)-1] == trustCursorGap {
		return text
	}
	return append(text, trustCursorGap)
}

// trustLabel — вид окна доверия текстом без пробелов: заголовок, пояснение сразу за путём, пункт согласия.
type trustLabel struct {
	label  []byte
	marker []byte
	yes    []byte
	key    string
}

var trustLabels = []trustLabel{
	{[]byte("Accessingworkspace:"), []byte("Quicksafetycheck"), []byte("Yes,Itrustthisfolder"), "home"},
	{[]byte("Trustthisfolder?"), []byte("Thisisyourhomefolder"), []byte("Yes,Itrustthisfolder"), "home"}, // с 2.1.355
	{[]byte("Addinganewdirectory:"), []byte("Thissessionhasn'tworkedherebefore"), []byte("Yes,addit"), "add-dir"},
}

// scanTrustWindows binds each path to its dialog marker and menu, and stops at the first REPL banner.
func scanTrustWindows(raw []byte, home string, addDirs map[string]bool, report ...trustPathError) ([]trustWindow, bool) {
	clean := trustScreenText(raw)
	compact, offsets := compactOffsets(clean)
	lower := bytes.ToLower(compact)
	end := len(compact)
	complete := false
	if banner := bytes.Index(lower, replBanner); banner >= 0 {
		end, complete = banner, true
	}
	var out []trustWindow
	for _, pattern := range trustLabels {
		for from := 0; from < end; {
			i := bytes.Index(lower[from:end], bytes.ToLower(pattern.label))
			if i < 0 {
				break
			}
			start := from + i
			win, next, ok := parseTrustWindow(clean, lower, offsets, pattern, start, end, home, addDirs, report...)
			if ok {
				out = append(out, win)
			}
			from = next
		}
	}
	return out, complete
}

func parseTrustWindow(clean, lower []byte, offsets []int, pattern struct {
	label  []byte
	marker []byte
	yes    []byte
	key    string
}, start, end int, home string, addDirs map[string]bool, report ...trustPathError) (trustWindow, int, bool) {
	label := bytes.ToLower(pattern.label)
	labelEnd := start + len(label)
	limit := end
	if nextLabel := nextTrustLabel(lower[labelEnd:end]); nextLabel >= 0 {
		limit = labelEnd + nextLabel
	}
	next := limit
	markerOffset := bytes.Index(lower[labelEnd:limit], bytes.ToLower(pattern.marker))
	if markerOffset < 0 || labelEnd >= len(offsets) {
		return trustWindow{}, next, false
	}
	marker := labelEnd + markerOffset
	if marker >= limit || !bytes.Contains(lower[marker:limit], bytes.ToLower(pattern.yes)) {
		return trustWindow{}, next, false
	}
	pathBytes := clean[offsets[labelEnd]:offsets[marker]]
	multilinePath := trustPathHasMultipleLines(pathBytes)
	ambiguous := bytes.Contains(pathBytes, []byte{0}) || multilinePath
	pathBytes = bytes.ReplaceAll(pathBytes, []byte{0}, nil)
	pathBytes = bytes.ReplaceAll(pathBytes, []byte("\r"), nil)
	pathBytes = bytes.ReplaceAll(pathBytes, []byte("\n"), nil)
	if multilinePath {
		pathBytes = bytes.ReplaceAll(pathBytes, []byte{trustCursorGap}, nil)
	} else {
		pathBytes = bytes.ReplaceAll(pathBytes, []byte{trustCursorGap}, []byte{' '})
	}
	dir := cleanTrustDir(string(pathBytes), home)
	if dir == "." || dir == "" {
		return trustWindow{}, next, false
	}
	win := trustWindow{
		dir: dir, key: pattern.key, reader: bytes.Contains(lower[marker:limit], []byte("entery/n:")),
		ambiguous: ambiguous, wrapped: multilinePath, addDir: pattern.key == "add-dir",
	}
	if ambiguous {
		win.key = "foreign"
		return win, next, true
	}
	switch pattern.key {
	case "home":
		if !sameTrustDirWithError(dir, home, home, firstTrustPathError(report)) {
			return trustWindow{}, next, false
		}
		win.yes = "Yes, I trust this folder"
	case "add-dir":
		if !trustDirMatchesWithError(dir, home, addDirs, firstTrustPathError(report)) {
			win.key = "foreign"
			return win, next, true
		}
		win.yes = "Yes, add it"
	}
	return win, next, true
}

func trustPathHasMultipleLines(path []byte) bool {
	nonEmpty := 0
	for line := range bytes.SplitSeq(path, []byte{'\n'}) {
		line = bytes.ReplaceAll(line, []byte{0}, nil)
		line = bytes.ReplaceAll(line, []byte{trustCursorGap}, nil)
		line = bytes.ReplaceAll(line, []byte{'\r'}, nil)
		if len(bytes.TrimSpace(line)) > 0 {
			nonEmpty++
		}
	}
	return nonEmpty > 1
}

func nextTrustLabel(lower []byte) int {
	next := -1
	for _, pattern := range trustLabels {
		if at := bytes.Index(lower, bytes.ToLower(pattern.label)); at >= 0 && (next < 0 || at < next) {
			next = at
		}
	}
	return next
}

func sameTrustDirWithError(a, b, home string, report trustPathError) bool {
	keys := trustDirSetWithError([]string{a}, home, report)
	for _, key := range trustDirKeys(b, home, report) {
		if keys[key] {
			return true
		}
	}
	return false
}

func trustDirMatchesWithError(dir, home string, allowed map[string]bool, report trustPathError) bool {
	for _, key := range trustDirKeys(dir, home, report) {
		if allowed[key] {
			return true
		}
	}
	return false
}

func (w *trustWatch) stopSelecting(event chan trustSelectionEvent) {
	w.selectMu.Lock()
	if w.selectionEvent == event {
		w.selecting = false
		w.selectionEvent = nil
		w.selectBuf = nil
	}
	w.selectMu.Unlock()
}

func (c *console) confirmTrust(win trustWindow, w *trustWatch) {
	dir := win.dir
	timer := time.NewTimer(trustSettle)
	select {
	case <-timer.C:
	case <-w.stop:
		timer.Stop()
		return
	}
	deadline := time.NewTimer(trustSelectWait)
	defer deadline.Stop()
	key := keyDown
	if win.reader {
		key = "y"
	}
	for retries := 0; ; {
		if !win.reader {
			c.waitTrustFocus(w, dir)
			select {
			case <-w.stop:
				return
			default:
			}
		}
		if w.repl.Load() { // пока cl ждал, окно ушло и беседа поднялась — клавиша попала бы в неё
			return
		}
		event := c.armTrustSelection(w, compactText([]byte("❯"+win.yes)), false, false, compactText([]byte(win.dir)))
		if err := c.write(key); err != nil {
			w.stopSelecting(event)
			c.say(cllog.TrustWriteFailed(dir, err))
			return
		}
		if retries > 0 {
			c.say(cllog.TrustSelectionRetry(dir, retries))
		}
		select {
		case result := <-event:
			if result != trustSelectionRedrawn {
				w.stopSelecting(event)
				if !c.retryTrustSelection(dir, w, deadline, &retries) {
					return
				}
				continue
			}
		case <-deadline.C:
			w.stopSelecting(event)
			c.say(cllog.TrustNotSelected(dir, trustSelectWait))
			return
		case <-w.stop:
			w.stopSelecting(event)
			return
		}

		switch c.enterTrust(win, w, event, deadline) {
		case enterRetry:
			if !c.retryTrustSelection(dir, w, deadline, &retries) {
				return
			}
		case enterDone:
			return
		}
	}
}

type enterResult uint8

const (
	enterDone  enterResult = iota // окно ушло (строка в журнале) или ждать дальше нечего (строка о сбое)
	enterRetry                    // Enter не принят: снова Down
)

// enterTrust — Enter на выбранном «Yes» и проверка, что окно ушло: заголовок другого окна или тишина trustEnterWait
// без «❯ No» и подсказки — «подтвердил»; выход claude (stop) — без строки: принятие не доказано.
// Экран смотрим и всю паузу до Enter: выбор вернулся на «No, exit» (человек нажал ↑, claude перерисовал окно) — Enter
// закрыл бы Claude Code, окно сменилось — ушёл бы в следующее.
func (c *console) enterTrust(win trustWindow, w *trustWatch, event chan trustSelectionEvent, deadline *time.Timer) enterResult {
	defer w.stopSelecting(event)
	pause := time.NewTimer(typePause)
	defer pause.Stop()
	select {
	case <-pause.C:
	case result := <-event:
		if result == trustSelectionGone {
			return enterDone
		}
		return enterRetry
	case <-w.stop:
		return enterDone
	}
	if w.repl.Load() {
		return enterDone
	}
	if err := c.write("\r"); err != nil {
		c.say(cllog.TrustWriteFailed(win.dir, err))
		return enterDone
	}
	enterTimer := time.NewTimer(trustEnterWait)
	defer enterTimer.Stop()
	select {
	case result := <-event:
		if result != trustSelectionGone {
			return enterRetry
		}
	case <-enterTimer.C:
	case <-deadline.C:
		c.say(cllog.TrustNotSelected(win.dir, trustSelectWait))
		return enterDone
	case <-w.stop:
		return enterDone
	}
	if win.key == "add-dir" {
		c.say(cllog.TrustAddedDir(win.dir))
	} else {
		c.say(cllog.TrustConfirmed(win.dir))
	}
	return enterDone
}

// armTrustSelection — следить за выводом с этого места; seed — и за последним уже полученным. С needle и dir вслед за
// выбором «Yes» в тот же канал придёт проверка Enter.
func (c *console) armTrustSelection(w *trustWatch, needle []byte, seed, checkingEnter bool, dir []byte) chan trustSelectionEvent {
	event := make(chan trustSelectionEvent, 2)
	w.selectMu.Lock()
	defer w.selectMu.Unlock()
	w.selectionEvent = event
	w.selectBuf = nil
	if seed {
		w.selectBuf = append(w.selectBuf, w.recentBuf...)
	}
	w.selecting = true
	w.checkingEnter = checkingEnter
	w.selectedDir = dir
	w.selectedNeedle = needle
	return event
}

func (c *console) waitTrustFocus(w *trustWatch, dir string) bool {
	w.selectMu.Lock()
	focused := trustNoFocusForDir(compactText(escSeq.ReplaceAll(w.recentBuf, nil)), compactText([]byte(dir)))
	w.selectMu.Unlock()
	if focused {
		return true
	}
	focusTimer := time.NewTimer(trustFocusWait)
	defer focusTimer.Stop()
	for {
		event := c.armTrustSelection(w, nil, true, false, compactText([]byte(dir)))
		select {
		case result := <-event:
			w.stopSelecting(event)
			if result == trustSelectionFocus {
				return true
			}
		case <-focusTimer.C:
			w.stopSelecting(event)
			return false
		case <-w.stop:
			w.stopSelecting(event)
			return false
		}
	}
}

func (c *console) retryTrustSelection(dir string, w *trustWatch, deadline *time.Timer, retries *int) bool {
	if *retries >= 3 {
		c.say(cllog.TrustNotSelected(dir, trustSelectWait))
		return false
	}
	retry := time.NewTimer(trustRetryPause)
	select {
	case <-retry.C:
		*retries++
		return true
	case <-deadline.C:
		retry.Stop()
		c.say(cllog.TrustNotSelected(dir, trustSelectWait))
		return false
	case <-w.stop:
		retry.Stop()
		return false
	}
}
