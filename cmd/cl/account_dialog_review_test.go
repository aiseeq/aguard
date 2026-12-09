package main

import (
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

// Проверочные пробы ревьюера: окно учётки с реальным набором пунктов и разными стилями перерисовки Ink.

type probeResult struct {
	downs   int
	entered int // -1 — Enter не нажат, иначе индекс выделенного пункта на Enter
	notes   []string
}

func runAccountProbe(t *testing.T, items []string, redraw func(prev, next int, items []string) string) probeResult {
	t.Helper()
	oldWait, oldSettle, oldEnter := trustSelectWait, trustSettle, trustEnterWait
	trustSelectWait, trustSettle, trustEnterWait = 700*time.Millisecond, 10*time.Millisecond, 300*time.Millisecond
	defer func() { trustSelectWait, trustSettle, trustEnterWait = oldWait, oldSettle, oldEnter }()

	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	defer writer.Close()
	var mu sync.Mutex
	res := probeResult{entered: -1}
	c := &console{master: writer, note: func(s string) { mu.Lock(); res.notes = append(res.notes, s); mu.Unlock() }}
	got := make(chan trustWindow, 4)
	w := newTrustWatch("", nil, func(win trustWindow) { got <- win })
	defer w.close()
	var screen strings.Builder
	screen.WriteString("This session belongs to another account\r\n\r\n  Started as    b@example.com\r\n  Logged in as  a@example.com\r\n\r\n")
	for i, it := range items {
		if i == 0 {
			screen.WriteString("\x1b[38;2;177;185;249m❯ " + it + "\x1b[39m\r\n")
		} else {
			screen.WriteString("  " + it + "\r\n")
		}
	}
	screen.WriteString("\r\n  Enter to confirm · Esc to exit\r\n")
	if _, err := w.Write([]byte(screen.String())); err != nil {
		t.Fatal(err)
	}
	var win trustWindow
	select {
	case win = <-got:
	case <-time.After(time.Second):
		t.Fatal("окно не распознано")
	}
	if !win.account {
		t.Fatalf("не окно учётки: %+v", win)
	}
	sel := 0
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
					res.downs++
					mu.Unlock()
					prev := sel
					if sel < len(items)-1 {
						sel++
					}
					_, _ = w.Write([]byte(redraw(prev, sel, items)))
				case strings.HasPrefix(s, "\r"):
					s = s[1:]
					mu.Lock()
					res.entered = sel
					mu.Unlock()
					_, _ = w.Write([]byte("\x1b[2J\x1b[HClaude Code v2.1.340\r\n❯ "))
				default:
					s = s[1:]
				}
			}
		}
	}()
	c.confirmAccountDialog(w)
	time.Sleep(50 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	return res
}

// стиль 2.1.327 (trust-selected-2.1.327.raw): обе строки переписаны, ❯ в цвете
func colored(prev, next int, items []string) string {
	return fmt.Sprintf("\x1b[%dA\r\x1b[1C \x1b[4G%s\r\x1b[1C\x1b[1B\x1b[38;2;177;185;249m❯\x1b[4G%s\x1b[39m\r\r\n", 9-prev, items[prev], items[next])
}

// стиль 2.1.326 (trust-dialog-2.1.326.raw): двигается только ❯
func minimal(prev, next int, items []string) string {
	return " \r\x1b[1C\x1b[1B❯\r\r\n\r\n\r\n\x1b[1C\x1b[3A"
}

var realItems = []string{"Exit Claude Code", "Change login", "Copy to a@example.com and continue",
	"Continue, and don't ask again for b@example.com → a@example.com"}
var threeItems = []string{"Exit Claude Code", "Change login",
	"Continue, and don't ask again for b@example.com → a@example.com"}

func TestReviewProbeRealFourColored(t *testing.T) {
	r := runAccountProbe(t, realItems, colored)
	if r.entered != len(realItems)-1 || r.downs != len(realItems)-1 {
		t.Fatalf("4 пункта, цвет: %+v", r)
	}
}
func TestReviewProbeRealFourMinimal(t *testing.T) {
	r := runAccountProbe(t, realItems, minimal)
	if r.entered != len(realItems)-1 || r.downs != len(realItems)-1 {
		t.Fatalf("4 пункта, только курсор: %+v", r)
	}
}
func TestReviewProbeThreeColored(t *testing.T) {
	r := runAccountProbe(t, threeItems, colored)
	if r.entered != len(threeItems)-1 || r.downs != len(threeItems)-1 {
		t.Fatalf("3 пункта, цвет: %+v", r)
	}
}
func TestReviewProbeThreeMinimal(t *testing.T) {
	r := runAccountProbe(t, threeItems, minimal)
	if r.entered != len(threeItems)-1 || r.downs != len(threeItems)-1 {
		t.Fatalf("3 пункта, только курсор: %+v", r)
	}
}

func TestAccountDialogRedrawFixturesMatchClaudeTrustCaptures(t *testing.T) {
	coloredCapture, err := os.ReadFile("testdata/trust-selected-2.1.327.raw")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(coloredCapture), "\x1b[38;2;177;185;249m❯") {
		t.Fatal("цветная перерисовка не соответствует захвату окна доверия")
	}
	minimalCapture, err := os.ReadFile("testdata/trust-dialog-2.1.326.raw")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(minimalCapture), "\x1b[1B❯") {
		t.Fatal("перерисовка только курсора не соответствует захвату окна доверия")
	}
}

func TestAccountDialogDoesNotEnterWrongHighlightedItem(t *testing.T) {
	r := runAccountProbe(t, realItems, func(_, _ int, _ []string) string {
		return "\x1b[1B\x1b[38;2;177;185;249m❯\x1b[4GCopy to a@example.com and continue\x1b[39m\r\n"
	})
	if r.entered != -1 || r.downs != 1 {
		t.Fatalf("Enter на неправильном пункте: %+v", r)
	}
}

// После завершения первой попытки выход из диалога сбрасывает active и позволяет поймать следующее окно.
func TestReviewProbeSecondWindowAfterFailure(t *testing.T) {
	got := make(chan trustWindow, 4)
	w := newTrustWatch("", nil, func(win trustWindow) { got <- win })
	defer w.close()
	full := "This session belongs to another account\r\nStarted as b@example.com\r\nLogged in as a@example.com\r\n❯ Exit Claude Code\r\n  Change login\r\n  Continue, and don't ask again\r\nEnter to confirm · Esc to exit\r\n"
	_, _ = w.Write([]byte(full))
	<-got
	w.finishAccountDialog()
	if w.accountActive {
		t.Fatal("accountActive остался установлен после неудачной попытки")
	}
	// Окно закрыто пользователем; позднее оно возникает снова в той же PTY.
	_, _ = w.Write([]byte("\x1b[2J\x1b[HClaude Code v2.1.340\r\n❯ " + strings.Repeat("x", 70<<10) + "\r\n"))
	_, _ = w.Write([]byte(full))
	select {
	case win := <-got:
		if !win.account {
			t.Fatalf("второе событие не окно учётки: %+v", win)
		}
	case <-time.After(300 * time.Millisecond):
		t.Fatal("второе окно после ухода с первого не распознано")
	}
}

// Ложное срабатывание: текст окна в выводе беседы (ассистент цитирует окно) — сколько нажатий уйдёт в REPL.
func TestReviewProbeQuotedInConversation(t *testing.T) {
	oldWait := trustSelectWait
	trustSelectWait = 300 * time.Millisecond
	defer func() { trustSelectWait = oldWait }()
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	var notes []string
	c := &console{master: writer, note: func(s string) { notes = append(notes, s) }}
	var w *trustWatch
	w = newTrustWatch("", nil, func(win trustWindow) { c.handleTrustWindow(win, w) })
	_, _ = w.Write([]byte("Claude Code v2.1.340\r\n❯ "))
	quote := "● В тикете окно выглядит так:\r\n  This session belongs to another account\r\n  ❯ Exit Claude Code\r\n    Change login\r\n    Continue, and don't ask again for x → y\r\n  Enter to confirm · Esc to exit\r\n"
	_, _ = w.Write([]byte(quote))
	time.Sleep(600 * time.Millisecond)
	w.close()
	writer.Close()
	b := make([]byte, 64)
	n, _ := reader.Read(b)
	if n != 0 {
		t.Fatalf("цитата окна отправила клавиши в REPL: %q; журнал %q", b[:n], notes)
	}
}

// Цена наблюдения окна учётки на всём сроке PTY: Write куска вывода после заполнения 64 КиБ.
func BenchmarkReviewWriteSteady(b *testing.B) {
	w := newTrustWatch("", nil, func(trustWindow) {})
	defer w.close()
	chunk := []byte(strings.Repeat("\x1b[38;2;1;2;3mЭто строка вывода REPL с текстом и цветом\x1b[39m\r\n", 40)) // ~2,4 КиБ
	for range 40 {
		_, _ = w.Write(chunk)
	}
	b.SetBytes(int64(len(chunk)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = w.Write(chunk)
	}
}
