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

func rv2Run(t *testing.T, items []string, style string, redraw func(int, int, []string, string) string) rv2Result {
	t.Helper()
	oldWait, oldSettle, oldEnter := trustSelectWait, trustSettle, trustEnterWait
	trustSelectWait, trustSettle, trustEnterWait = 700*time.Millisecond, 10*time.Millisecond, 300*time.Millisecond
	t.Cleanup(func() { trustSelectWait, trustSettle, trustEnterWait = oldWait, oldSettle, oldEnter })
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	defer writer.Close()
	var mu sync.Mutex
	result := rv2Result{entered: -1}
	c := &console{master: writer, note: func(s string) { mu.Lock(); result.notes = append(result.notes, s); mu.Unlock() }}
	got := make(chan trustWindow, 4)
	w := newTrustWatch("", nil, func(win trustWindow) { got <- win })
	defer w.close()
	_, _ = w.Write([]byte("Claude Code v2.1.340\r\n❯ \r\n"))
	_, _ = w.Write([]byte(rv2Frame(items, style)))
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
					_, _ = w.Write([]byte(redraw(prev, sel, items, style)))
				case strings.HasPrefix(pending, "\r"):
					pending = pending[1:]
					mu.Lock()
					result.entered = sel
					mu.Unlock()
					_, _ = w.Write([]byte("\x1b[2J\x1b[HClaude Code v2.1.340\r\n❯ "))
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
	for _, style := range []string{"spaces", "gsep"} {
		for itemCount, items := range map[string][]string{"4": rv2FourItems, "3": rv2ThreeItems} {
			for redrawName, redraw := range map[string]func(int, int, []string, string) string{"colored": rv2Colored, "cursor-only": rv2Minimal} {
				t.Run(style+"/"+itemCount+"/"+redrawName, func(t *testing.T) {
					got := rv2Run(t, items, style, redraw)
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

func TestAccountDialogRejectsQuotedScreen(t *testing.T) {
	got := make(chan trustWindow, 2)
	w := newTrustWatch("", nil, func(win trustWindow) { got <- win })
	defer w.close()
	_, _ = w.Write([]byte("Claude Code v2.1.340\r\n❯ \r\n"))
	quote := "● В тикете окно выглядит так:\r\n\r\nThis session belongs to another account\r\n❯ Exit Claude Code\r\n  Change login\r\n  Continue, and don't ask again for x → y\r\nEnter to confirm · Esc to exit\r\n"
	_, _ = w.Write([]byte(quote))
	select {
	case win := <-got:
		t.Fatalf("цитата в беседе распознана окном: %+v", win)
	case <-time.After(150 * time.Millisecond):
	}
}

func TestAccountDialogRejectsIndentedConversationQuotes(t *testing.T) {
	for name, titlePrefix := range map[string]string{"assistant": "  ", "tool": "  ⎿  "} {
		t.Run(name, func(t *testing.T) {
			reader, writer, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer reader.Close()
			defer writer.Close()
			c := &console{master: writer}
			var w *trustWatch
			w = newTrustWatch("", nil, func(win trustWindow) { c.handleTrustWindow(win, w) })
			defer w.close()
			_, _ = w.Write([]byte("Claude Code v2.1.340\r\n❯ \r\n● Окно выглядело так:\r\n\r\n"))
			var quote strings.Builder
			rows := []string{"This session belongs to another account", "", "Started as    b@example.com", "Logged in as  a@example.com", "", "❯ Exit Claude Code", "  Change login", "  Copy to a@example.com and continue", "  Continue, and don't ask again for b@example.com → a@example.com", "", "Enter to confirm · Esc to exit"}
			for i, row := range rows {
				prefix := "    "
				if i == 0 {
					prefix = titlePrefix
				}
				quote.WriteString(prefix + row + "\r\n")
			}
			if _, err := w.Write([]byte(quote.String())); err != nil {
				t.Fatal(err)
			}
			input := make(chan []byte, 1)
			go func() {
				b := make([]byte, 8)
				n, _ := reader.Read(b)
				input <- b[:n]
			}()
			select {
			case got := <-input:
				if len(got) > 0 {
					t.Fatalf("цитата вызвала ввод в REPL: %q", got)
				}
			case <-time.After(200 * time.Millisecond):
			}
		})
	}
}

func TestAccountDialogTitleMustBeWholeLine(t *testing.T) {
	frame := rv2Frame(rv2FourItems, "spaces")
	frame = strings.Replace(frame, "  This session belongs to another account", "note: This session belongs to another account", 1)
	got := make(chan trustWindow, 1)
	w := newTrustWatch("", nil, func(win trustWindow) { got <- win })
	defer w.close()
	if _, err := w.Write([]byte(frame)); err != nil {
		t.Fatal(err)
	}
	select {
	case win := <-got:
		t.Fatalf("строка с префиксом распознана заголовком окна: %+v", win)
	case <-time.After(150 * time.Millisecond):
	}
}

func TestAccountDialogDoesNotEnterWhenFinalHighlightDisagrees(t *testing.T) {
	items := rv2ThreeItems
	got := rv2Run(t, items, "spaces", func(prev, next int, items []string, _ string) string {
		if next == len(items)-1 {
			return "\x1b[1B\x1b[38;2;177;185;249m❯ Exit Claude Code\x1b[39m\r\n"
		}
		return "\x1b[1B\x1b[38;2;177;185;249m❯ Change login\x1b[39m\r\n"
	})
	if got.entered != -1 || got.downs != len(items)-1 {
		t.Fatalf("Enter на последнем шаге при несовпадающем выделении: %+v", got)
	}
}

func TestAccountDialogSecondWindowWithoutClear(t *testing.T) {
	got := make(chan trustWindow, 4)
	w := newTrustWatch("", nil, func(win trustWindow) { got <- win })
	defer w.close()
	_, _ = w.Write([]byte(rv2Frame(rv2FourItems, "spaces")))
	select {
	case <-got:
	case <-time.After(time.Second):
		t.Fatal("первое окно не распознано")
	}
	w.finishAccountDialog()
	_, _ = w.Write([]byte("ответ модели\r\n❯ \r\n"))
	_, _ = w.Write([]byte(rv2Frame(rv2FourItems, "spaces")))
	select {
	case win := <-got:
		if !win.account {
			t.Fatalf("второе окно распознано неверно: %+v", win)
		}
	case <-time.After(time.Second):
		t.Fatal("второе окно без очистки экрана не распознано")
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
	_, _ = w.Write([]byte(frame))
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
		_, _ = w.Write(chunk)
	}
	b.SetBytes(int64(len(chunk)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = w.Write(chunk)
	}
}

func BenchmarkAccountDialogWriteThis(b *testing.B) {
	w := newTrustWatch("", nil, func(trustWindow) {})
	defer w.close()
	chunk := []byte(strings.Repeat("\x1b[38;2;1;2;3mThis is a REPL output line with color\x1b[39m\r\n", 40))
	for range 40 {
		_, _ = w.Write(chunk)
	}
	b.SetBytes(int64(len(chunk)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = w.Write(chunk)
	}
}
