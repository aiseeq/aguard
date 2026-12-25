package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// Записи Claude Code 2.1.327 (cl-trust-after-live-upgrade, проба 18.11 02:0x CET в pty 200×50): окно «Adding a new
// directory» рисуется без фокуса, «❯ No, exit» встаёт отдельным кадром через ~0,45–0,5 с. Down до фокуса — подсказка
// «Esc to exit · To add it, press ↓ to Yes, then Enter», выбор остаётся на No, окно висит (chooks-master 01:44).
const (
	trustFrame327    = "testdata/trust-frame-2.1.327.raw"    // вывод до окна и само окно, ещё без «❯»
	trustFocus327    = "testdata/trust-focus-2.1.327.raw"    // кадр фокуса: «❯ No, exit»
	trustSelected327 = "testdata/trust-selected-2.1.327.raw" // кадр после Down: «❯ Yes, add it»
	trustHint327     = "testdata/trust-hint-2.1.327.raw"     // подсказка на Down до фокуса
)

// trustFiles пишет записи во временную папку: окно — с папкой dir вместо записанной.
func trustFiles(t *testing.T, dir string) (frame, focus, selected, hint string) {
	t.Helper()
	tmp := t.TempDir()
	write := func(name string, b []byte) string {
		p := filepath.Join(tmp, name)
		if err := os.WriteFile(p, b, 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	return write("frame.raw", replaceAddDir(t, readTrust(t, trustFrame327), dir)),
		write("focus.raw", readTrust(t, trustFocus327)),
		write("selected.raw", readTrust(t, trustSelected327)),
		write("hint.raw", readTrust(t, trustHint327))
}

// readKey — sh: прочесть n байт ввода за срок s; пусто — ничего не пришло.
const readKey = `key() { timeout --foreground "$2" dd bs=1 count="$1" 2>/dev/null | od -An -tx1 | tr -d ' \n'; }; `

func runTrustScript(t *testing.T, pace *pauses, dir, script string, args ...string) (*screen, []string) {
	return runTrustScriptMarked(t, pace, dir, script, "", args...)
}

func runTrustScriptMarked(t *testing.T, pace *pauses, dir, script, markerNote string, args ...string) (*screen, []string) {
	t.Helper()
	typer, tty, shown := outerTerminal(t)
	var mu sync.Mutex
	var notes []string
	marker := filepath.Join(t.TempDir(), "note.marker")
	c := openConsole(tty, tty, func(s string) {
		mu.Lock()
		notes = append(notes, s)
		mu.Unlock()
		if markerNote != "" && markerNote != "processed" && strings.Contains(s, markerNote) {
			if err := os.WriteFile(marker, nil, 0o600); err != nil {
				t.Errorf("mark trust note: %v", err)
			}
		}
	})
	c.pauses = pace
	if markerNote == "processed" {
		c.trustProcessed = func() {
			if err := os.WriteFile(marker, nil, 0o600); err != nil {
				t.Errorf("mark processed trust screen: %v", err)
			}
		}
	}
	if markerNote != "" {
		args = append(args, marker)
	}
	cmd := exec.Command("sh", append([]string{"-c", "stty raw -echo; " + readKey + script}, args...)...)
	finish, err := c.start(cmd, "", false, dir)
	if err != nil {
		t.Fatal(err)
	}
	finish = trackTrustFinish(t, finish)
	if _, err := typer.WriteString("\x1b_Gi=31;OK\x1b\\\x1b[6;28;13t\x1b[?62;1;4c"); err != nil {
		t.Fatal(err)
	}
	shown.wait(t, "DONE-")
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	finish()
	mu.Lock()
	defer mu.Unlock()
	return shown, append([]string(nil), notes...)
}

// Down — только после кадра фокуса: окно без «❯» ещё не принимает клавиши.
func TestTrustDownWaitsForFocus(t *testing.T) {
	t.Parallel()
	pace := trustPauses(10*time.Second, 20*time.Millisecond)
	pace.focusWait = 3 * time.Second
	pace.enterWait = 20 * time.Millisecond
	dir := filepath.Join(t.TempDir(), "shared")
	frame, focus, selected, _ := trustFiles(t, dir)
	shown, notes := runTrustScript(t, pace, dir,
		`cat "$0"; key 32 2 >/dev/null; k=$(key 3 1); [ -z "$k" ] || { echo "DONE-EARLY-$k"; exit 0; }; `+
			`cat "$1"; k=$(key 3 5); [ "$k" = 1b5b42 ] || { echo "DONE-NO-DOWN-$k"; exit 0; }; `+
			`cat "$2"; v=$(key 1 5); [ "$v" = 0d ] || { echo "DONE-NO-ENTER-$v"; exit 0; }; sleep 0.05; echo DONE-OK`,
		frame, focus, selected)
	if !shown.has("DONE-OK") {
		t.Fatalf("Down ушёл до фокуса окна или не ушёл: %q", shown.text())
	}
	if !hasNote(notes, "подтвердил доверие к "+dir) {
		t.Fatalf("нет строки о подтверждении: %q", notes)
	}
}

// Enter не принят (после него снова подсказка и «❯ No») — cl повторяет Down и Enter, а «подтвердил» пишет только
// после окна, которое ушло.
func TestTrustRetriesWhenEnterNotTaken(t *testing.T) {
	t.Parallel()
	pace := trustPauses(15*time.Second, 20*time.Millisecond)
	// Тест подаёт подсказку повтора через PTY после чтения Enter. Длинное окно
	// ожидания не даёт задержке планировщика превратить подсказку в ложное подтверждение.
	pace.enterWait = 5 * time.Second
	dir := filepath.Join(t.TempDir(), "shared")
	frame, focus, selected, hint := trustFiles(t, dir)
	shown, notes := runTrustScript(t, pace, dir,
		`cat "$0" "$1"; key 32 2 >/dev/null; k=$(key 3 5); [ "$k" = 1b5b42 ] || { echo "DONE-NO-DOWN-$k"; exit 0; }; `+
			`cat "$2"; v=$(key 1 5); [ "$v" = 0d ] || { echo "DONE-NO-ENTER-$v"; exit 0; }; `+
			`cat "$3" "$1"; k=$(key 3 10); [ "$k" = 1b5b42 ] || { echo "DONE-NO-RETRY-$k"; exit 0; }; `+
			`cat "$2"; v=$(key 1 5); [ "$v" = 0d ] || { echo "DONE-NO-ENTER2-$v"; exit 0; }; `+
			`printf '\033[2J\033[HClaude Code v2.1.327\r\n'; sleep 0.05; echo DONE-OK`,
		frame, focus, selected, hint)
	if !shown.has("DONE-OK") {
		t.Fatalf("после непринятого Enter нет повтора: %q", shown.text())
	}
	if n := countNotes(notes, "подтвердил доверие к "+dir); n != 1 {
		t.Fatalf("строк о подтверждении %d, нужна одна: %q", n, notes)
	}
}

// Курсор поля ввода после закрытия окна не означает, что выбор «Yes» не встал.
func TestTrustEnterIgnoresInputCursor(t *testing.T) {
	t.Parallel()
	pace := trustPauses(10*time.Second, 20*time.Millisecond)
	pace.focusWait = 3 * time.Second
	pace.enterWait = time.Second
	dir := filepath.Join(t.TempDir(), "shared")
	frame, focus, selected, _ := trustFiles(t, dir)
	cursor := filepath.Join(t.TempDir(), "cursor.raw")
	if err := os.WriteFile(cursor, []byte("\x1b[1B❯Claude Code input"), 0o600); err != nil {
		t.Fatal(err)
	}
	shown, notes := runTrustScript(t, pace, dir,
		`cat "$0" "$1"; key 32 2 >/dev/null; k=$(key 3 5); [ "$k" = 1b5b42 ] || { echo "DONE-NO-DOWN-$k"; exit 0; }; `+
			`cat "$2"; v=$(key 1 5); [ "$v" = 0d ] || { echo "DONE-NO-ENTER-$v"; exit 0; }; `+
			`cat "$3"; k=$(key 1 1.5); [ -z "$k" ] && echo DONE-OK || echo DONE-EXTRA-KEY-$k`,
		frame, focus, selected, cursor)
	if !shown.has("DONE-OK") {
		t.Fatalf("после кадра поля ввода cl отправил лишний ввод: %q", shown.text())
	}
	if n := countNotes(notes, "подтвердил доверие к "+dir); n != 1 {
		t.Fatalf("строк о подтверждении %d, нужна одна: %q", n, notes)
	}
}

func (s *screen) text() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.String()
}

func hasNote(notes []string, want string) bool { return countNotes(notes, want) > 0 }

func countNotes(notes []string, want string) int {
	n := 0
	for _, s := range notes {
		if strings.Contains(s, want) {
			n++
		}
	}
	return n
}

// После принятого Enter на последнем окне claude рисует баннер и историю беседы (--resume); текст окна в истории
// («❯ No, exit», подсказка, та же папка) — не окно: cl не шлёт клавиш в беседу и пишет «подтвердил».
func TestTrustEnterIgnoresReplHistory(t *testing.T) {
	t.Parallel()
	pace := trustPauses(10*time.Second, 20*time.Millisecond)
	pace.focusWait = 3 * time.Second
	pace.enterWait = time.Second
	for name, history := range map[string]string{
		"focus": "● Экран вкладки: выбрано «❯ No, exit», окно висит.",
		"hint":  "● Окно «Adding a new directory: %s», внизу «Esc to exit · To add it, press ↓ to Yes, then Enter»",
	} {
		t.Run(name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "shared")
			frame, focus, selected, _ := trustFiles(t, dir)
			repl := filepath.Join(t.TempDir(), "repl.raw")
			body := "\x1b[2J\x1b[H Claude Code v2.1.327\r\n\r\n" + strings.ReplaceAll(history, "%s", dir) + "\r\n\x1b[1B❯ \r\n"
			if err := os.WriteFile(repl, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			shown, notes := runTrustScriptMarked(t, pace, dir,
				`cat "$0" "$1"; key 32 2 >/dev/null; k=$(key 3 5); [ "$k" = 1b5b42 ] || { echo "DONE-NO-DOWN-$k"; exit 0; }; `+
					`cat "$2"; v=$(key 1 5); [ "$v" = 0d ] || { echo "DONE-NO-ENTER-$v"; exit 0; }; `+
					`rm -f "$4"; cat "$3"; i=0; while [ ! -e "$4" ] && [ "$i" -lt 1000 ]; do sleep 0.01; i=$((i+1)); done; `+
					`k=$(dd iflag=nonblock bs=1 count=1 2>/dev/null | od -An -tx1 | tr -d ' \n'); [ -z "$k" ] && echo DONE-OK || echo DONE-EXTRA-KEY-$k`,
				"processed",
				frame, focus, selected, repl)
			if !shown.has("DONE-OK") {
				t.Fatalf("после закрытия окна cl отправил клавишу в беседу: %q", shown.text())
			}
			if n := countNotes(notes, "подтвердил доверие к "+dir); n != 1 {
				t.Fatalf("строк о подтверждении %d, нужна одна: %q", n, notes)
			}
		})
	}
}

// Второе окно (сбой chooks был на втором): фокус первого окна в выводе не разрешает Down во второе, пока у второго
// не встал свой «❯ No».
func TestTrustSecondWindowWaitsForItsFocus(t *testing.T) {
	t.Parallel()
	pace := trustPauses(10*time.Second, 20*time.Millisecond)
	pace.focusWait = 3 * time.Second
	pace.enterWait = 20 * time.Millisecond
	one, two := filepath.Join(t.TempDir(), "one"), filepath.Join(t.TempDir(), "two")
	frame1, focus, selected, _ := trustFiles(t, one)
	frame2 := filepath.Join(t.TempDir(), "frame2.raw")
	if err := os.WriteFile(frame2, replaceAddDir(t, readTrust(t, trustFrame327), two), 0o600); err != nil {
		t.Fatal(err)
	}
	typer, tty, shown := outerTerminal(t)
	var mu sync.Mutex
	var notes []string
	c := openConsole(tty, tty, func(s string) { mu.Lock(); notes = append(notes, s); mu.Unlock() })
	c.pauses = pace
	cmd := exec.Command("sh", "-c", "stty raw -echo; "+readKey+
		`cat "$0" "$1"; key 32 2 >/dev/null; k=$(key 3 5); [ "$k" = 1b5b42 ] || { echo "DONE-NO-DOWN-$k"; exit 0; }; `+
		`cat "$2"; v=$(key 1 5); [ "$v" = 0d ] || { echo "DONE-NO-ENTER-$v"; exit 0; }; `+
		`cat "$3"; k=$(key 3 1.5); [ -z "$k" ] || { echo "DONE-EARLY-$k"; exit 0; }; `+
		`cat "$1"; k=$(key 3 5); [ "$k" = 1b5b42 ] || { echo "DONE-NO-DOWN2-$k"; exit 0; }; `+
		`cat "$2"; v=$(key 1 5); [ "$v" = 0d ] || { echo "DONE-NO-ENTER2-$v"; exit 0; }; sleep 0.3; echo DONE-OK`,
		frame1, focus, selected, frame2)
	finish, err := c.start(cmd, "", false, one, two)
	if err != nil {
		t.Fatal(err)
	}
	finish = trackTrustFinish(t, finish)
	if _, err := typer.WriteString("\x1b_Gi=31;OK\x1b\\\x1b[6;28;13t\x1b[?62;1;4c"); err != nil {
		t.Fatal(err)
	}
	shown.wait(t, "DONE-")
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	finish()
	if !shown.has("DONE-OK") {
		t.Fatalf("Down во второе окно ушёл до его фокуса или не ушёл: %q", shown.text())
	}
	waitTrustNote(t, &mu, &notes, "подтвердил доверие к "+one)
	waitTrustNote(t, &mu, &notes, "подтвердил доверие к "+two)
}

// claude вышел сразу после Enter — принятие не доказано: строки «подтвердил» нет.
func TestTrustNoConfirmWhenClaudeExitsAfterEnter(t *testing.T) {
	t.Parallel()
	pace := trustPauses(10*time.Second, 20*time.Millisecond)
	pace.focusWait = 3 * time.Second
	pace.enterWait = 3 * time.Second
	dir := filepath.Join(t.TempDir(), "shared")
	frame, focus, selected, _ := trustFiles(t, dir)
	_, notes := runTrustScript(t, pace, dir,
		`cat "$0" "$1"; key 32 2 >/dev/null; k=$(key 3 5); [ "$k" = 1b5b42 ] || { echo "DONE-NO-DOWN-$k"; exit 0; }; `+
			`cat "$2"; v=$(key 1 5); echo "DONE-EXIT-$v"`,
		frame, focus, selected)
	if hasNote(notes, "подтвердил доверие к "+dir) {
		t.Fatalf("claude вышел после Enter, а в журнале «подтвердил»: %q", notes)
	}
}

// Пока cl ждёт перед своим Enter, решает экран: выбор вернулся на «No, exit» — снова стрелка, а не Enter (он закрыл бы
// Claude Code); окно сменилось или поднялась беседа — клавиш нет; ответ терминала окна не меняет — Enter уходит
// (ревью 1222-0746 и 1222-0821).
func TestTrustEnterFollowsScreen(t *testing.T) {
	t.Parallel()
	banner := filepath.Join(t.TempDir(), "banner.raw")
	if err := os.WriteFile(banner, []byte("\r\nClaude Code v2.1.355\r\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	pace := trustPauses(5*time.Second, 20*time.Millisecond)
	pace.beforeEnter = 600 * time.Millisecond // клавиша человека должна прийти раньше Enter от cl
	pace.enterWait = time.Second              // под нагрузкой скрипт перерисовывает окно не сразу
	const selected = `cat "$0"; key 3 5 >/dev/null; cat "$1"; echo READY; `
	for _, tc := range []struct{ name, script, human, want string }{
		{"человек нажал ↑", selected + `key 3 2 >/dev/null; cat "$0"; echo "DONE-$(key 3 5)-"`, "\x1b[A", "DONE-1b5b42-"},
		{"человек нажал Enter", selected + `key 1 2 >/dev/null; cat testdata/trust-adddir-2.1.349.raw; echo "DONE-$(key 1 2)-"`, "\r", "DONE--"},
		{"возврат на No одним куском с Yes", `cat "$0"; key 3 5 >/dev/null; cat "$1" "$0"; echo READY; echo "DONE-$(key 3 5)-"`, "", "DONE-1b5b42-"},
		{"возврат на No одним куском с переездом ❯", `cat "$0"; key 3 5 >/dev/null; printf '%s\n' "$(printf '\033[1B❯'; cat "$0")"; echo READY; echo "DONE-$(key 3 5)-"`, "", "DONE-1b5b42-"},
		{"Enter не принят, дальше едет только ❯", selected + `key 1 5 >/dev/null; sleep 0.1; cat "$0"; key 3 5 >/dev/null; printf '\033[1B❯'; echo "DONE-$(key 1 5)-"`, "", "DONE-0d-"},
		{"баннер одним куском с Yes", `cat "$0"; key 3 5 >/dev/null; cat "$1" "$2"; echo READY; echo "DONE-$(key 1 2)-"`, "", "DONE--"},
		{"следующее окно ещё без ❯", selected + `key 1 2 >/dev/null; sed 's/❯/ /g' testdata/trust-adddir-2.1.349.raw; echo "DONE-$(key 1 2)-"`, "\r", "DONE--"},
		{"ответ терминала", selected + `key 12 2 >/dev/null; echo "DONE-$(key 1 5)-"`, "\x1b_Gi=31;OK\x1b\\", "DONE-0d-"},
		{"беседа уже поднялась", `cat "$0" "$2"; echo READY; echo "DONE-$(key 3 2)-"`, "", "DONE--"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			human, tty, shown := outerTerminal(t)
			c := openConsole(tty, tty, nil)
			c.pauses = pace
			cmd := exec.Command("sh", "-c", "stty raw -echo; "+readKey+tc.script, "testdata/trust-home-2.1.355.raw", "testdata/trust-home-down-2.1.355.raw", banner)
			finish, err := c.start(cmd, "/home/alice", false)
			if err != nil {
				t.Fatal(err)
			}
			finish = trackTrustFinish(t, finish)
			shown.wait(t, "READY")
			if _, err := human.WriteString(tc.human); err != nil {
				t.Fatal(err)
			}
			shown.wait(t, tc.want)
			if err := cmd.Wait(); err != nil {
				t.Fatal(err)
			}
			finish()
		})
	}
}
