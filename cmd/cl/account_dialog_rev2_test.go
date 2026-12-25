package main

import (
	"bytes"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

// Позиционирование слов CSI G и перерисовки повторной проверки ревьюера.
func rv2Gsep(col int, s string) string {
	var b strings.Builder
	for word := range strings.SplitSeq(s, " ") {
		fmt.Fprintf(&b, "\x1b[%dG%s", col, word)
		col += len([]rune(word)) + 1
	}
	return b.String()
}

func rv2Frame(items []string, style string) string {
	line := func(col int, s string) string {
		if style == "gsep" {
			return rv2Gsep(col, s)
		}
		return strings.Repeat(" ", col-1) + s
	}
	var b strings.Builder
	b.WriteString(line(3, "This session belongs to another account") + "\r\n\r\n")
	b.WriteString(line(3, "Started as    b@example.com") + "\r\n")
	b.WriteString(line(3, "Logged in as  a@example.com") + "\r\n\r\n")
	for i, item := range items {
		if i == 0 {
			b.WriteString("\x1b[3G\x1b[38;2;177;185;249m❯" + line(5, item) + "\x1b[39m\r\n")
		} else {
			b.WriteString(line(5, item) + "\r\n")
		}
	}
	b.WriteString("\r\n" + line(3, "Enter to confirm · Esc to exit") + "\r\n")
	return b.String()
}

func rv2Colored(prev, next int, items []string, style string) string {
	line := func(col int, s string) string {
		if style == "gsep" {
			return rv2Gsep(col, s)
		}
		return fmt.Sprintf("\x1b[%dG%s", col, s)
	}
	return fmt.Sprintf("\x1b[%dA\r\x1b[2C \x1b[4G%s\r\x1b[2C\x1b[1B\x1b[38;2;177;185;249m❯%s\x1b[39m\r\r\n", 9-prev, line(5, items[prev]), line(5, items[next]))
}

func rv2Minimal(int, int, []string, string) string {
	return " \r\x1b[2C\x1b[1B❯\r\r\n\r\n\r\n\x1b[1C\x1b[3A"
}

type rv2Result struct {
	detected bool
	downs    int
	entered  int
	notes    []string
}

var rv2FourItems = []string{"Exit Claude Code", "Change login", "Copy to a@example.com and continue",
	"Continue, and don't ask again for b@example.com → a@example.com"}
var rv2ThreeItems = []string{"Exit Claude Code", "Change login",
	"Continue, and don't ask again for b@example.com → a@example.com"}

const rv2Closed = "\x1b[2J\x1b[HClaude Code v2.1.340\r\n❯ "

// rv2Run — окно с пунктами items; на стрелку оно отвечает redraw, на Enter — afterEnter.
func rv2Run(t *testing.T, items []string, style, afterEnter string, redraw func(int, int, []string, string) string) rv2Result {
	t.Helper()
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	defer writer.Close()
	var mu sync.Mutex
	result := rv2Result{entered: -1}
	c := &console{pauses: &pauses{selectWait: 700 * time.Millisecond, settle: 10 * time.Millisecond, enterWait: 300 * time.Millisecond}, master: writer, note: func(s string) { mu.Lock(); result.notes = append(result.notes, s); mu.Unlock() }}
	got := make(chan trustWindow, 4)
	w := newTrustWatch("", nil, func(win trustWindow) { got <- win })
	defer w.close()
	_, _ = serialWrite(w, []byte("Claude Code v2.1.340\r\n❯ \r\n"))
	_, _ = serialWrite(w, []byte(rv2Frame(items, style)))
	select {
	case <-got:
		result.detected = true
	case <-time.After(500 * time.Millisecond):
		return result
	}
	sel := 0
	go func() {
		buf := make([]byte, 16)
		for {
			n, err := reader.Read(buf)
			if err != nil {
				return
			}
			pending := string(buf[:n])
			for len(pending) > 0 {
				switch {
				case strings.HasPrefix(pending, keyDown):
					pending = pending[len(keyDown):]
					mu.Lock()
					result.downs++
					mu.Unlock()
					prev := sel
					if sel < len(items)-1 {
						sel++
					}
					_, _ = serialWrite(w, []byte(redraw(prev, sel, items, style)))
				case strings.HasPrefix(pending, "\r"):
					pending = pending[1:]
					mu.Lock()
					result.entered = sel
					mu.Unlock()
					_, _ = serialWrite(w, []byte(afterEnter))
				default:
					pending = pending[1:]
				}
			}
		}
	}()
	c.confirmAccountDialog(w)
	time.Sleep(50 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	return result
}

func TestAccountDialogIndentedFramesChooseOnlyPersistentContinue(t *testing.T) {
	t.Parallel()
	for _, style := range []string{"spaces", "gsep"} {
		for itemCount, items := range map[string][]string{"4": rv2FourItems, "3": rv2ThreeItems} {
			for redrawName, redraw := range map[string]func(int, int, []string, string) string{"colored": rv2Colored, "cursor-only": rv2Minimal} {
				t.Run(style+"/"+itemCount+"/"+redrawName, func(t *testing.T) {
					t.Parallel()
					got := rv2Run(t, items, style, rv2Closed, redraw)
					if redrawName == "cursor-only" {
						if !got.detected || got.entered != -1 || got.downs != 1 {
							t.Fatalf("без видимого текста выбранного пункта Enter запрещён: %+v", got)
						}
						return
					}
					if !got.detected || got.entered != len(items)-1 || got.downs != len(items)-1 {
						frameItems, frameOK := parseAccountDialog([]byte(rv2Frame(items, style)))
						draw := redraw(0, 1, items, style)
						t.Fatalf("распознавание/выбор: %+v, parse=(%v,%q), normalized=%q, redraw=%q", got, frameOK, frameItems, trustScreenText([]byte(rv2Frame(items, style))), bytes.ReplaceAll(trustScreenText([]byte(draw)), []byte{0}, nil))
					}
					if len(got.notes) == 0 || !strings.Contains(got.notes[len(got.notes)-1], "сам выбрал «Continue, and don't ask again»") {
						t.Fatalf("нет записи об успехе в журнале cl: %q", got.notes)
					}
				})
			}
		}
	}
}

func TestAccountDialogQuotedConversationNeverEntersAndCanRecover(t *testing.T) {
	t.Parallel()
	for name, titlePrefix := range map[string]string{"assistant": "  ", "tool": "  ⎿  "} {
		t.Run(name, func(t *testing.T) {
			reader, writer, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer reader.Close()
			defer writer.Close()
			c := &console{master: writer, pauses: &pauses{selectWait: 120 * time.Millisecond, settle: 10 * time.Millisecond, enterWait: defaultPauses.enterWait}}
			detected := make(chan trustWindow, 4)
			var w *trustWatch
			w = newTrustWatch("", nil, func(win trustWindow) {
				detected <- win
				c.handleTrustWindow(win, w)
			})
			defer w.close()
			_, _ = serialWrite(w, []byte("Claude Code v2.1.340\r\n❯ \r\n● Окно выглядело так:\r\n\r\n"))
			var quote strings.Builder
			rows := []string{"This session belongs to another account", "", "Started as    b@example.com", "Logged in as  a@example.com", "", "❯ Exit Claude Code", "  Change login", "  Copy to a@example.com and continue", "  Continue, and don't ask again for b@example.com → a@example.com", "", "Enter to confirm · Esc to exit"}
			for i, row := range rows {
				prefix := "    "
				if i == 0 {
					prefix = titlePrefix
				}
				quote.WriteString(prefix + row + "\r\n")
			}
			if _, err := serialWrite(w, []byte(quote.String())); err != nil {
				t.Fatal(err)
			}
			select {
			case win := <-detected:
				if !win.account {
					t.Fatalf("не account window: %+v", win)
				}
			case <-time.After(time.Second):
				t.Fatal("цитата не прошла через распознавание")
			}
			input := make(chan []byte, 4)
			go func() {
				for {
					b := make([]byte, 8)
					n, err := reader.Read(b)
					if err != nil {
						return
					}
					input <- append([]byte(nil), b[:n]...)
				}
			}()
			select {
			case got := <-input:
				if !bytes.Equal(got, []byte(keyDown)) {
					t.Fatalf("ожидалась не более одной стрелки вниз, получено %q", got)
				}
			case <-time.After(time.Second):
				t.Fatal("ожидалась одна проверочная стрелка вниз")
			}
			// The input-field redraw arrives as two writes. It must not authorize Enter.
			_, _ = serialWrite(w, []byte("\x1b[1B"))
			_, _ = serialWrite(w, []byte("❯"))
			select {
			case got := <-input:
				t.Fatalf("после цитаты отправлены лишние клавиши: %q", got)
			case <-time.After(250 * time.Millisecond):
			}
			_, _ = serialWrite(w, []byte("\x1b[2JClaude Code v2.1.340\r\n❯ \r\n"))
			_, _ = serialWrite(w, []byte(rv2Frame(rv2FourItems, "spaces")))
			select {
			case win := <-detected:
				if !win.account {
					t.Fatalf("после неудачи неверное событие: %+v", win)
				}
			case <-time.After(time.Second):
				t.Fatal("после неудачи следующее окно не распознано")
			}
			select {
			case got := <-input:
				if !bytes.Equal(got, []byte(keyDown)) {
					t.Fatalf("ожидалась одна стрелка для второго окна, получено %q", got)
				}
			case <-time.After(time.Second):
				t.Fatal("второй обработчик не запустился")
			}
		})
	}
}

func TestAccountDialogQuotedFieldRedrawsNeverEnter(t *testing.T) {
	t.Parallel()
	redraws := map[string]string{
		"no redraw":                  "",
		"only cursor down":           "\x1b[1B",
		"draft field":                "\x1b[2K\x1b[1A\x1b[2K\x1b[G❯ user draft\x1b[1B\r",
		"field 1B pointer and 3A":    " \r\x1b[2C\x1b[1B❯ draft\r\r\n\r\n\r\n\x1b[1C\x1b[3A",
		"field history Change login": "\x1b[1B\x1b[2G❯ Change login\r\n",
	}
	for _, prefix := range []string{"  ", "  ⎿  "} {
		for name, redraw := range redraws {
			t.Run(strings.TrimSpace(prefix)+"/"+name, func(t *testing.T) {
				t.Parallel()
				reader, writer, err := os.Pipe()
				if err != nil {
					t.Fatal(err)
				}
				var mu sync.Mutex
				downs, enters := 0, 0
				c := &console{master: writer, pauses: &pauses{selectWait: 350 * time.Millisecond, settle: 10 * time.Millisecond, enterWait: 200 * time.Millisecond}}
				var w *trustWatch
				done := make(chan struct{}, 1)
				w = newTrustWatch("", nil, func(win trustWindow) {
					c.handleTrustWindow(win, w)
					done <- struct{}{}
				})
				go func() {
					buf := make([]byte, 16)
					for {
						n, err := reader.Read(buf)
						if err != nil {
							return
						}
						s := string(buf[:n])
						for len(s) > 0 {
							switch {
							case strings.HasPrefix(s, keyDown):
								s = s[len(keyDown):]
								mu.Lock()
								downs++
								mu.Unlock()
								if redraw != "" {
									_, _ = serialWrite(w, []byte(redraw))
								}
							case strings.HasPrefix(s, "\r"):
								s = s[1:]
								mu.Lock()
								enters++
								mu.Unlock()
							default:
								s = s[1:]
							}
						}
					}
				}()
				var quote strings.Builder
				for i, row := range []string{"This session belongs to another account", "", "Started as    b@example.com", "Logged in as  a@example.com", "", "❯ Exit Claude Code", "  Change login", "  Copy to a@example.com and continue", "  Continue, and don't ask again for b@example.com → a@example.com", "", "Enter to confirm · Esc to exit"} {
					rowPrefix := "    "
					if i == 0 {
						rowPrefix = prefix
					}
					quote.WriteString(rowPrefix + row + "\r\n")
				}
				_, _ = serialWrite(w, []byte("Claude Code v2.1.340\r\n❯ \r\n● Quoted dialog:\r\n\r\n"+quote.String()))
				select {
				case <-done:
				case <-time.After(3 * time.Second):
					t.Fatal("обработчик цитаты не завершился")
				}
				w.close()
				_ = writer.Close()
				_ = reader.Close()
				mu.Lock()
				defer mu.Unlock()
				if enters != 0 {
					t.Fatalf("цитата %q вызвала Enter: downs=%d enters=%d", name, downs, enters)
				}
				if name == "field history Change login" {
					if downs > 2 {
						t.Fatalf("ожидалось максимум две стрелки из-за неразличимого текста Change login: %d", downs)
					}
				} else if downs > 1 {
					t.Fatalf("перерисовка поля вызвала больше одной стрелки: %q, downs=%d", name, downs)
				}
			})
		}
	}
}

// Enter нажат, а окно осталось: в журнале — неудача, а не «сам выбрал».
func TestAccountDialogStillOpenAfterEnterIsNotConfirmed(t *testing.T) {
	t.Parallel()
	for name, afterEnter := range map[string]string{"тишина": "", "то же окно": rv2Frame(rv2FourItems, "spaces"),
		"подсказка": "To add it, press ↓ to Yes, then Enter\r\n"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got := rv2Run(t, rv2FourItems, "spaces", afterEnter, rv2Colored)
			if got.entered != len(rv2FourItems)-1 || len(got.notes) == 0 {
				t.Fatalf("Enter не дошёл или журнал пуст: %+v", got)
			}
			for _, n := range got.notes {
				if strings.Contains(n, "сам выбрал") {
					t.Fatalf("окно не ушло, а в журнале выбор: %q", got.notes)
				}
			}
		})
	}
}

func TestAccountDialogDoesNotEnterWhenFinalHighlightDisagrees(t *testing.T) {
	t.Parallel()
	items := rv2FourItems
	got := rv2Run(t, items, "spaces", rv2Closed, func(prev, next int, items []string, _ string) string {
		if next == len(items)-1 {
			return "\x1b[1B\x1b[38;2;177;185;249m❯ Copy to a@example.com and continue\x1b[39m\r\n"
		}
		return rv2Colored(prev, next, items, "spaces")
	})
	if got.entered != -1 || got.downs != len(items)-1 {
		t.Fatalf("Enter при выделенном Copy to вместо Continue: %+v", got)
	}
}

func TestAccountDialogCannotConfirmFromCursorPositionAlone(t *testing.T) {
	t.Parallel()
	if accountDialogCanConfirm(false, rv2FourItems, len(rv2FourItems)-1) {
		t.Fatal("a cursor position without a visible selected line must not authorize Enter")
	}
	if !accountDialogCanConfirm(true, rv2FourItems, len(rv2FourItems)-1) {
		t.Fatal("a visibly selected Continue item should authorize Enter")
	}
}

func TestAccountDialogSecondWindowWithoutClear(t *testing.T) {
	got := make(chan trustWindow, 4)
	w := newTrustWatch("", nil, func(win trustWindow) { got <- win })
	defer w.close()
	_, _ = serialWrite(w, []byte(rv2Frame(rv2FourItems, "spaces")))
	select {
	case <-got:
	case <-time.After(time.Second):
		t.Fatal("первое окно не распознано")
	}
	w.finishAccountDialog()
	_, _ = serialWrite(w, []byte("ответ модели\r\n❯ \r\n"))
	_, _ = serialWrite(w, []byte(rv2Frame(rv2FourItems, "spaces")))
	select {
	case win := <-got:
		if !win.account {
			t.Fatalf("второе окно распознано неверно: %+v", win)
		}
	case <-time.After(time.Second):
		t.Fatal("второе окно без очистки экрана не распознано")
	}
}

func TestAccountDialogSplitFramesAndAgentFailureSequence(t *testing.T) {
	before := "\x1b[2G●\x1b[4GAgent \"Review\" failed: Agent terminated early due to an API error: This session belongs to another account, so nothing was sent. Send a message to choose which account to use. (error type invalid_request)\r\n\r\n" +
		"\x1b[2G::\x1b[4GThis session belongs to another account, so nothing was sent. Send a message to choose which account to use.\r\n\r\n" +
		"\x1b[2G›\x1b[4GMessage from @worker: worker 1 (luna): limit (ctrl+o to expand)\r\n\x1b[2G›\x1b[4GMessage from @worker: worker 2 (terra): limit (ctrl+o to expand)\r\n\r\n"
	frame := rv2Frame(rv2FourItems, "gsep")
	detect := func(chunks ...string) bool {
		t.Helper()
		got := make(chan trustWindow, 2)
		w := newTrustWatch("", nil, func(win trustWindow) { got <- win })
		defer w.close()
		for _, chunk := range chunks {
			if _, err := serialWrite(w, []byte(chunk)); err != nil {
				t.Fatal(err)
			}
		}
		select {
		case win := <-got:
			return win.account
		case <-time.After(time.Second):
			return false
		}
	}
	tests := map[string][]string{
		"agent failure shares frame chunk": {"Claude Code v2.1.340\r\n", before + frame},
		"agent failure preceding frame":    {"Claude Code v2.1.340\r\n", before, frame},
		"split before Change login":        {"Claude Code v2.1.340\r\n", frame[:strings.Index(frame, "\x1b[5GChange")], frame[strings.Index(frame, "\x1b[5GChange"):]},
		"split at midpoint":                {"Claude Code v2.1.340\r\n", frame[:len(frame)/2], frame[len(frame)/2:]},
	}
	for name, chunks := range tests {
		t.Run(name, func(t *testing.T) {
			if !detect(chunks...) {
				t.Fatal("account window was not detected")
			}
		})
	}
}

func TestAccountDialogRequiresExitInitiallySelected(t *testing.T) {
	frame := rv2Frame(rv2FourItems, "spaces")
	frame = strings.Replace(frame, "❯    Exit Claude Code", "    Exit Claude Code", 1)
	frame = strings.Replace(frame, "Change login", "❯Change login", 1)
	if accountDialogScreenText([]byte(frame)) {
		t.Fatal("окно с изначально выделенным не-Exit принято к обработке")
	}
	got := make(chan trustWindow, 1)
	w := newTrustWatch("", nil, func(win trustWindow) { got <- win })
	defer w.close()
	_, _ = serialWrite(w, []byte(frame))
	select {
	case win := <-got:
		t.Fatalf("неверное начальное выделение запустило обработчик: %+v", win)
	case <-time.After(150 * time.Millisecond):
	}
}

func BenchmarkAccountDialogWriteSteady(b *testing.B) {
	w := newTrustWatch("", nil, func(trustWindow) {})
	defer w.close()
	chunk := []byte(strings.Repeat("\x1b[38;2;1;2;3mЭто строка вывода REPL с текстом и цветом\x1b[39m\r\n", 40))
	for range 40 {
		_, _ = serialWrite(w, chunk)
	}
	b.SetBytes(int64(len(chunk)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = serialWrite(w, chunk)
	}
}

func BenchmarkAccountDialogWriteThis(b *testing.B) {
	w := newTrustWatch("", nil, func(trustWindow) {})
	defer w.close()
	chunk := []byte(strings.Repeat("\x1b[38;2;1;2;3mThis is a REPL output line with color\x1b[39m\r\n", 40))
	for range 40 {
		_, _ = serialWrite(w, chunk)
	}
	b.SetBytes(int64(len(chunk)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = serialWrite(w, chunk)
	}
}

// serialWriteMu упорядочивает записи тестов в trustWatch: в cl вывод PTY пишет одна горутина (io.Copy),
// а тесты окна учётки пишут перерисовку из горутины-«терминала» параллельно основной.
var serialWriteMu sync.Mutex

func serialWrite(w *trustWatch, p []byte) (int, error) {
	serialWriteMu.Lock()
	defer serialWriteMu.Unlock()
	return w.Write(p)
}
