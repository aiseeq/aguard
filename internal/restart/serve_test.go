package restart

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/linesock"
	"github.com/aiseeq/aguard/internal/screen"
)

func ask(t *testing.T, socket, line string) Answer {
	t.Helper()
	conn, err := net.DialTimeout("unix", socket, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := io.WriteString(conn, line+"\n"); err != nil {
		t.Fatal(err)
	}
	b, err := bufio.NewReader(conn).ReadBytes('\n')
	if err != nil {
		t.Fatal(err)
	}
	var a Answer
	if err := json.Unmarshal(b, &a); err != nil {
		t.Fatal(err)
	}
	return a
}

func TestServe(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "aguard", "aguard.sock")
	ln, err := linesock.Listen(socket)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- Serve(ctx, ln, func(r Request) Answer {
			return Answer{V: Version, Verdict: Verdict{Restart: r.Pid == 7}, Name: r.Name}
		}, slog.New(slog.DiscardHandler))
	}()
	if a := ask(t, socket, `{"v":1,"pid":7,"name":"x-master"}`); !a.Restart || a.Name != "x-master" {
		t.Errorf("ответ %+v", a)
	}
	if a := ask(t, socket, `не json`); a.Error == "" || a.Restart {
		t.Errorf("кривой вопрос: %+v", a)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestAnswerVersion(t *testing.T) {
	cfg, cc := Default(t.TempDir(), t.TempDir()), DefaultCompact()
	a := NewJudge(t.TempDir()).Answer(&cfg, &cc, Request{V: Version + 1, Pid: 1}, time.Now())
	if a.Error == "" || a.Restart || a.V != Version {
		t.Errorf("чужая версия: %+v", a)
	}
}

func TestAnswerDescendantsScannedOnce(t *testing.T) {
	now := time.Now()
	w := newSessionWorld(t, worldTimes{now: now, turnAgo: 10 * time.Minute, ttyAgo: 20 * time.Minute})
	w.link(t, 4242)
	reads := 0
	w.p.scanChildren = func(proc string, pid int) ([]string, error) {
		reads++
		return descendants(proc, pid)
	}
	cfg, cc := Default(t.TempDir(), t.TempDir()), DefaultCompact()
	j := NewJudge(t.TempDir())
	j.paths = &w.p
	a := j.Answer(&cfg, &cc, Request{V: Version, Pid: 4242}, now)
	if a.Error != "" || reads != 1 {
		t.Fatalf("Answer error %q, обход потомков вызван %d раз", a.Error, reads)
	}
}

// Короткая тишина — только беседе, которой cl писал, и только после хода по письму.
func TestAnswerPaused(t *testing.T) {
	now := time.Now()
	at := now.Add(-100 * time.Second).UTC()
	w := newSessionWorld(t, worldTimes{now: now, turnAgo: 90 * time.Second, ttyAgo: 3 * time.Minute},
		`{"type":"user","timestamp":"`+at.Format(time.RFC3339Nano)+`","message":{"role":"user","content":"пауза"}}`,
		`{"type":"assistant","timestamp":"`+at.Add(5*time.Second).Format(time.RFC3339Nano)+`","message":{"role":"assistant","usage":{"input_tokens":1},"content":[{"type":"text","text":"ок"}]}}`)
	w.link(t, 4246)
	cfg, cc := Default(t.TempDir(), t.TempDir()), DefaultCompact()
	j := NewJudge(t.TempDir())
	j.paths = &w.p
	for name, tc := range map[string]struct {
		session string
		at      time.Time
		want    bool
	}{
		"письма не было":   {},
		"ход по письму":    {"s1", at.Add(-time.Second), true},
		"хода ещё не было": {"s1", at.Add(time.Second), false},
		"другая беседа":    {"s2", at.Add(-time.Second), false},
	} {
		a := j.Answer(&cfg, &cc, Request{V: Version, Pid: 4246, PauseSession: tc.session, PausedAt: tc.at}, now)
		if a.Error != "" || a.Restart != tc.want {
			t.Errorf("%s: %+v", name, a)
		}
	}
}

// Память — повод в том же Request.Stale: после письма-паузы и хода по нему свежая версия перезапускается без полного
// простоя, а фоновая задача перезапуск держит.
func TestAnswerPausedByMemory(t *testing.T) {
	now := time.Now()
	at := now.Add(-100 * time.Second).UTC()
	turn := []string{
		`{"type":"user","timestamp":"` + at.Format(time.RFC3339Nano) + `","message":{"role":"user","content":"пауза"}}`,
		`{"type":"assistant","timestamp":"` + at.Add(5*time.Second).Format(time.RFC3339Nano) + `","message":{"role":"assistant","usage":{"input_tokens":1},"content":[{"type":"text","text":"ок"}]}}`,
	}
	background := []string{
		`{"type":"assistant","timestamp":"` + at.Add(-2*time.Second).Format(time.RFC3339Nano) + `","message":{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"Bash","input":{"command":"make","run_in_background":true}}]}}`,
		`{"type":"user","timestamp":"` + at.Add(-time.Second).Format(time.RFC3339Nano) + `","toolUseResult":{"backgroundTaskId":"b1"},"message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"Command running in background with ID: b1."}]}}`,
	}
	memory := "память 501 МБ при пороге 500 МБ"
	for name, tc := range map[string]struct {
		transcript []string
		stale      string
		restart    bool
		against    string
	}{
		"повод есть":     {turn, memory, true, ""},
		"повода нет":     {turn, "", false, ""},
		"фоновая задача": {append(background, turn...), memory, false, "tasks"},
	} {
		t.Run(name, func(t *testing.T) {
			w := newSessionWorld(t, worldTimes{now: now, turnAgo: 90 * time.Second, ttyAgo: 3 * time.Minute}, tc.transcript...)
			w.setRunning(t, "2.1.310")
			w.link(t, 4247)
			cfg, cc := Default(t.TempDir(), t.TempDir()), DefaultCompact()
			j := NewJudge(t.TempDir())
			j.paths = &w.p
			a := j.Answer(&cfg, &cc, Request{V: Version, Pid: 4247, PauseSession: "s1", PausedAt: at.Add(-time.Second), Stale: tc.stale}, now)
			if a.Error != "" || a.Restart != tc.restart || tc.against != "" && (len(a.Against) != 1 || a.Against[0].Code != tc.against) {
				t.Errorf("%+v", a)
			}
		})
	}
}

func TestAnswerCompactOff(t *testing.T) {
	cfg, cc := Default(t.TempDir(), t.TempDir()), DefaultCompact()
	cc.Mode = CompactOff
	a := NewJudge(t.TempDir()).Answer(&cfg, &cc, Request{V: Version, Pid: 1 << 22}, time.Now())
	if a.Compact || len(a.CompactAgainst) == 0 || a.CompactAgainst[0].Code != "off" {
		t.Errorf("сжатие выключено: %+v", a)
	}
}

func TestAnswerFullChecksTreeForBusySession(t *testing.T) {
	now := time.Now()
	w := newSessionWorld(t, worldTimes{now: now, turnAgo: 10 * time.Minute, ttyAgo: 20 * time.Minute})
	w.link(t, 4245)
	sessionFile := filepath.Join(w.dir, "session.json")
	data, err := os.ReadFile(sessionFile)
	if err != nil {
		t.Fatal(err)
	}
	jsonSession := strings.Replace(string(data), `"kind":"interactive"`, `"cwd":"/home/u/git/x","kind":"interactive"`, 1)
	jsonSession = strings.Replace(jsonSession, `"status":"idle"`, `"status":"busy"`, 1)
	if err := os.WriteFile(sessionFile, []byte(jsonSession), 0o644); err != nil {
		t.Fatal(err)
	}
	treeCalls := 0
	w.p.tree = func(dir string) ([]string, error) {
		treeCalls++
		if dir != "/home/u/git/x" {
			t.Errorf("git status dir = %q", dir)
		}
		return []string{"M draft.md"}, nil
	}
	cfg, cc := Default(t.TempDir(), t.TempDir()), DefaultCompact()
	j := NewJudge(t.TempDir())
	j.paths = &w.p

	withoutFull := j.Answer(&cfg, &cc, Request{V: Version, Pid: 4245}, now)
	if treeCalls != 0 || slices.Contains(codes(Verdict{Against: withoutFull.ResetAgainst}), "tree") {
		t.Fatalf("без Full вызвали git status или добавили tree: calls=%d reset=%+v", treeCalls, withoutFull.ResetAgainst)
	}
	withFull := j.Answer(&cfg, &cc, Request{V: Version, Pid: 4245, Full: true}, now)
	if treeCalls != 1 || !slices.Contains(codes(Verdict{Against: withFull.ResetAgainst}), "tree") ||
		!strings.Contains(Texts(withFull.ResetAgainst)[len(withFull.ResetAgainst)-1], "/home/u/git/x") {
		t.Fatalf("Full не показал грязное дерево занятой сессии: calls=%d reset=%+v", treeCalls, withFull.ResetAgainst)
	}
}

// Judge целиком на подменённой сессии: что cl сказал в вопросе, доходит до решений — унаследованные таймеры из
// транскрипта уходят в lost при любом typed, clean снимает «набранный текст» с подсказки и для перезапуска, и для
// сжатия, а пустое по экрану поле — в ответе field_empty (c794bfa).
func TestAnswerUsesRequest(t *testing.T) {
	now := time.Now()
	carry := `{"type":"attachment","timestamp":"` + now.Add(-30*time.Minute).UTC().Format(time.RFC3339Nano) +
		`","attachment":{"type":"session_cron_carry","otherArmed":[{"id":"B","cron":"11 6 * * *","prompt":"Дайджест","recurring":true}]}}`
	w := newSessionWorld(t, worldTimes{now: now, turnAgo: 20 * time.Minute, ttyAgo: 30 * time.Minute}, carry)
	w.link(t, 4242)
	cfg, cc := Default(t.TempDir(), t.TempDir()), DefaultCompact()
	j := NewJudge(t.TempDir())
	j.paths = &w.p
	answer := func(r Request) Answer {
		r.V, r.Pid = Version, 4242
		return j.Answer(&cfg, &cc, r, now)
	}
	held := func(rs []Reason, code string) bool {
		return slices.ContainsFunc(rs, func(r Reason) bool { return r.Code == code })
	}

	for _, typed := range []bool{false, true} {
		a := answer(Request{Typed: typed})
		if held(a.Against, "crons") || len(a.Lost) != 1 || a.Lost[0].Cron != "11 6 * * *" || a.Lost[0].Prompt != "Дайджест" || !a.FieldEmpty {
			t.Errorf("typed=%v: унаследованный таймер не держит, а уходит в lost; поле пусто: %+v", typed, a)
		}
	}

	if a := answer(Request{Stale: "файл настроек роли: нет → /x.json"}); a.Stale != "файл настроек роли: нет → /x.json" {
		t.Errorf("stale вопроса — в ответе для журнала cl: %q", a.Stale)
	}

	w.p.prompt = func(int) (screen.Prompt, error) { return screen.Draft, nil }
	if a := answer(Request{}); !held(a.Against, "screen") || !held(a.CompactAgainst, "screen") || a.FieldEmpty {
		t.Errorf("текст в поле, cl о нём не знает — держит перезапуск и сжатие: %+v", a)
	}
	if a := answer(Request{Clean: true}); held(a.Against, "screen") || held(a.CompactAgainst, "screen") {
		t.Errorf("cl: человек не набирал — текст в поле подсказка, не держит ни перезапуск, ни сжатие: against %+v, compact %+v",
			a.Against, a.CompactAgainst)
	}

	// Рабочая сборка читает поле из строк экрана (screenLines), не через prompt.
	w.p.prompt = func(int) (screen.Prompt, error) { return screen.Empty, nil }
	w.p.screenLines = func(int) ([]string, error) {
		return []string{"● разбор тикета", "", "────────────────────", "❯ недописанный вопрос", "────────────────────", "  ? for shortcuts"}, nil
	}
	if a := answer(Request{}); !slices.ContainsFunc(a.Against, func(r Reason) bool {
		return r.Code == "screen" && r.Text == "в поле ввода набранный текст"
	}) || a.FieldEmpty {
		t.Errorf("черновик по строкам экрана — держит перезапуск: %+v", a)
	}
	w.p.screenLines = func(int) ([]string, error) {
		return []string{"● разбор тикета", "", "────────────────────", "❯ ", "────────────────────", "  ? for shortcuts"}, nil
	}
	if a := answer(Request{}); held(a.Against, "screen") || !a.FieldEmpty {
		t.Errorf("пустое поле по строкам экрана — не держит: %+v", a)
	}
	w.p.screenLines = func(int) ([]string, error) { return nil, errors.New("tmux недоступен") }
	if a := answer(Request{}); a.FieldEmpty || !slices.ContainsFunc(a.Against, func(r Reason) bool {
		return r.Code == "screen" && strings.Contains(r.Text, "tmux недоступен")
	}) {
		t.Errorf("экран не прочитан — довод с причиной, поле не считается пустым: %+v", a)
	}
}

func TestAnswerAccountDialogScreenBlocksEveryAction(t *testing.T) {
	now := time.Now()
	w := newSessionWorld(t, worldTimes{now: now, turnAgo: 20 * time.Minute, ttyAgo: 30 * time.Minute})
	w.link(t, 4243)
	reads := 0
	promptReads := 0
	w.p.prompt = func(int) (screen.Prompt, error) {
		promptReads++
		return screen.Empty, nil
	}
	w.p.screenLines = func(int) ([]string, error) {
		reads++
		return []string{
			"This session belongs to another account",
			"❯ Exit Claude Code",
			"  Change login",
			"  Copy to a@example.com and continue",
			"  Continue, and don't ask again for b@example.com → a@example.com",
			"Enter to confirm · Esc to exit",
		}, nil
	}
	cfg, cc := Default(t.TempDir(), t.TempDir()), DefaultCompact()
	j := NewJudge(t.TempDir())
	j.paths = &w.p
	a := j.Answer(&cfg, &cc, Request{V: Version, Pid: 4243}, now)
	for label, reasons := range map[string][]Reason{
		"restart": a.Against, "compact": a.CompactAgainst, "reset": a.ResetAgainst,
	} {
		if !slices.ContainsFunc(reasons, func(r Reason) bool {
			return r.Code == "screen" && r.Text == "на экране открыто окно выбора Claude Code"
		}) {
			t.Errorf("%s: открытое окно не осталось общим доводом screen: %+v", label, reasons)
		}
	}
	if reads != 2 || promptReads != 0 {
		t.Fatalf("два state прочитали экран screenLines=%d, prompt=%d; want по одному чтению строк", reads, promptReads)
	}
}

// Ответ проходит через JSON целиком: поля вердикта не затеняются полями ответа с тем же именем.
func TestAnswerJSONRoundTrip(t *testing.T) {
	in := Answer{V: Version, Verdict: Verdict{Restart: true, ArgsStale: true}, Stale: "файл настроек роли: нет → /x.json"}
	data, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	var out Answer
	if err := json.Unmarshal(data, &out); err != nil || !out.ArgsStale || out.Stale != in.Stale || !out.Restart {
		t.Errorf("%s → %+v, %v", data, out, err)
	}
}

// Judge целиком на настоящем транскрипте: сжатие разрешено — таймеры прошлой беседы в lost при любой версии, а вердикт
// перезапуска при свежей транскрипт не читает, при нечитаемой установленной вообще выходит раньше (тикет cl-compact-lost-crons).
func TestAnswerCompactLostCrons(t *testing.T) {
	const b = `{"id":"B","cron":"11 6 * * *","prompt":"Дайджест","recurring":true}`
	inheritedOnly := `{"type":"session_cron_carry","otherArmed":[` + b + `]}`
	mixed := `{"type":"session_cron_carry","tasks":[{"id":"A","cron":"5 5 * * *","prompt":"Свой","recurring":true}],"otherArmed":[` + b + `]}`
	world := func(t *testing.T, now time.Time, carry string) (sessionWorld, func() Answer) {
		req := now.Add(-55 * time.Minute)
		at := func(x time.Time) string { return x.UTC().Format(time.RFC3339Nano) }
		w := newSessionWorld(t, worldTimes{now: now, turnAgo: 54 * time.Minute, ttyAgo: 30 * time.Minute},
			`{"type":"attachment","timestamp":"`+at(req.Add(-time.Minute))+`","attachment":`+carry+`}`,
			`{"type":"user","timestamp":"`+at(req)+`","message":{"role":"user","content":"hi"}}`,
			answer(at(req.Add(time.Minute)), "false", 10, 150000, 10, 10))
		w.link(t, 4244)
		cfg, cc := Default(t.TempDir(), t.TempDir()), DefaultCompact()
		cc.ResetMinTokens = 1 << 40
		j := NewJudge(t.TempDir())
		j.paths = &w.p
		return w, func() Answer { return j.Answer(&cfg, &cc, Request{V: Version, Pid: 4244}, now) }
	}
	wantB := func(t *testing.T, a Answer) {
		t.Helper()
		if !a.Compact || len(a.Lost) != 1 || a.Lost[0].ID != "B" || a.Lost[0].Cron != "11 6 * * *" {
			t.Errorf("сжатие разрешено, в lost только B: %+v", a)
		}
	}
	now := time.Now()
	for _, c := range []struct {
		name, carry string
		fresh       bool
	}{{"свежая, только унаследованный", inheritedOnly, true}, {"свежая, свой и унаследованный", mixed, true},
		{"старая, только унаследованный", inheritedOnly, false}, {"старая, свой и унаследованный", mixed, false}} {
		t.Run(c.name, func(t *testing.T) {
			w, ask := world(t, now, c.carry)
			if c.fresh {
				w.setRunning(t, "2.1.310")
			}
			a := ask()
			if a.Fresh != c.fresh {
				t.Fatalf("fresh=%v, want %v", a.Fresh, c.fresh)
			}
			wantB(t, a)
		})
	}
	t.Run("установленная версия не читается", func(t *testing.T) {
		w, ask := world(t, now, inheritedOnly)
		if err := os.Remove(w.p.claude); err != nil {
			t.Fatal(err)
		}
		wantB(t, ask())
	})
}

// Judge целиком: stale вопроса доходит до решения — версия свежая, без stale Fresh, со stale простаивающая сессия
// получает перезапуск ради аргументов (args_stale).
func TestAnswerStale(t *testing.T) {
	now := time.Now()
	w := newSessionWorld(t, worldTimes{now: now, turnAgo: 20 * time.Minute, ttyAgo: 30 * time.Minute})
	w.setRunning(t, "2.1.310")
	w.link(t, 4243)
	cfg, cc := Default(t.TempDir(), t.TempDir()), DefaultCompact()
	j := NewJudge(t.TempDir())
	j.paths = &w.p
	// Сначала stale: вопрос читает терминал, и его atime у второго вопроса был бы свежим.
	stale := "файл настроек роли: нет → /x.json"
	if a := j.Answer(&cfg, &cc, Request{V: Version, Pid: 4243, Stale: stale}, now); a.Fresh || !a.Restart || !a.ArgsStale || a.Stale != stale {
		t.Errorf("stale в простое — перезапуск ради аргументов: %+v, stale %q", a.Verdict, a.Stale)
	}
	if a := j.Answer(&cfg, &cc, Request{V: Version, Pid: 4243}, now); !a.Fresh || a.Restart {
		t.Errorf("свежая версия без stale: %+v", a.Verdict)
	}
}
