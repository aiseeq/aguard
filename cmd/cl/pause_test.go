package main

import (
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/cllog"
	"github.com/aiseeq/aguard/internal/restart"
)

// pauseWorld — cl сессии x-master на 2.1.309; 2.1.310 стоит released назад; letters — письма, что дошли бы.
type pauseWorld struct {
	l       launcher
	cfg     config
	letters []string
	refuse  bool
}

func newPauseWorld(t *testing.T, mode string, released time.Duration) *pauseWorld {
	t.Helper()
	w := &pauseWorld{}
	claude := filepath.Join(t.TempDir(), "claude")
	write(t, claude, "")
	at := time.Now().Add(-released)
	if err := os.Chtimes(claude, at, at); err != nil {
		t.Fatal(err)
	}
	w.cfg = defaultConfig(t.TempDir())
	w.cfg.Restart.Mode, w.cfg.Restart.PauseMode, w.cfg.Restart.PauseNames = modeAct, mode, []string{"x-*"}
	socket := fakeAguardFunc(t, func(req restart.Request) string {
		if req.Letter == "" || w.refuse {
			return `{"v":1,"error":"тихо"}`
		}
		w.letters = append(w.letters, req.Letter)
		return `{"v":1,"letter_sent":true}`
	})
	w.l = launcher{claude: claude, aguard: socket, name: "x-master", pause: &pauseNote{}}
	return w
}

func busyAnswer(codes ...string) restart.Answer {
	a := restart.Answer{SessionID: "s1", Running: "2.1.309", Installed: "2.1.310"}
	for _, c := range codes {
		a.Against = append(a.Against, restart.Reason{Code: c, Text: "причина " + c})
	}
	return a
}

func (w *pauseWorld) journal(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(w.cfg.Restart.Journal)
	if err != nil {
		return ""
	}
	return string(data)
}

const staleSettings1 = "файл настроек роли: no-artifact.json → no-artifact-opus56.json"

func staleAnswer(stale string, codes ...string) restart.Answer {
	a := busyAnswer(codes...)
	a.Installed, a.Stale, a.Fresh = a.Running, stale, stale == ""
	return a
}

// Расхождение аргументов при свежей версии: письмо через pauseWait от первой встречи, одно на расхождение; новое
// расхождение — новый срок и письмо.
func TestPauseLetterStaleArgs(t *testing.T) {
	w := newPauseWorld(t, modeAct, 2*time.Hour) // бинарник claude стоит давно: срок письма не от него
	now := time.Now()
	for i, tc := range []struct {
		stale   string
		after   time.Duration
		letters int
		waits   bool
	}{
		{staleSettings1, 0, 0, false},
		{staleSettings1, pauseWait - time.Second, 0, false},
		{staleSettings1, pauseWait, 1, true},
		{staleSettings1, pauseWait + 5*time.Minute, 1, true},
		{staleSettings1, pauseWait + pauseHold, 2, false}, // «продолжай»
		{staleSettings1, 4 * pauseWait, 2, false},
		{"модель: sonnet → opus", 5 * pauseWait, 2, false},
		{"модель: sonnet → opus", 6*pauseWait - time.Second, 2, false},
		{"модель: sonnet → opus", 6 * pauseWait, 3, true},
	} {
		w.l.pauseTick(w.cfg, now.Add(tc.after), 7, staleAnswer(tc.stale, "status"))
		if len(w.letters) != tc.letters || w.l.pause.waits("s1") != tc.waits {
			t.Fatalf("шаг %d: писем %d (%q), ждёт %v; want %d, %v", i, len(w.letters), w.letters, w.l.pause.Waiting, tc.letters, tc.waits)
		}
	}
	if !strings.Contains(w.letters[0], staleSettings1) || strings.Contains(w.letters[0], pauseVersion) || !strings.Contains(w.letters[1], "продолжай") {
		t.Errorf("письма: %q", w.letters)
	}
	if got := w.journal(t); !strings.Contains(got, "письмо-пауза отправлено: "+staleSettings1) {
		t.Errorf("журнал: %q", got)
	}
}

// Разошлись и версия, и аргументы: письмо о версии одно, конец паузы его не повторяет, смена расхождения тоже.
func TestPauseLetterVersionWithStaleOnce(t *testing.T) {
	w := newPauseWorld(t, modeAct, 2*time.Hour)
	now := time.Now()
	for i := range 40 {
		a := busyAnswer("status")
		a.Stale = staleSettings1
		if i > 20 {
			a.Stale = "модель: sonnet → opus"
		}
		w.l.pauseTick(w.cfg, now.Add(time.Duration(i)*5*time.Minute), 7, a)
	}
	if len(w.letters) != 2 || w.letters[0] != pauseLetter || !strings.Contains(w.letters[1], "продолжай") {
		t.Errorf("письма: %q", w.letters)
	}
}

// Расхождения нет или настройки на миг не читаются: письма нет, отсчёт и пауза целы; осталось так — «продолжай» в
// обычный срок.
func TestPauseStaleArgsGone(t *testing.T) {
	w := newPauseWorld(t, modeAct, 2*time.Hour)
	now := time.Now()
	for i, tc := range []struct {
		stale   string
		after   time.Duration
		letters int
		waits   bool
	}{
		{staleSettings1, 0, 0, false},
		{"", pauseWait - time.Minute, 0, false},
		{"", pauseWait, 0, false},
		{staleSettings1, pauseWait + time.Minute, 1, true},
		{"", pauseWait + 2*time.Minute, 1, true},
		{staleSettings1, pauseWait + 3*time.Minute, 1, true},
		{"", pauseWait + 4*time.Minute, 1, true},
		{"", pauseWait + 4*time.Minute + pauseGiveUp, 2, false},
	} {
		a := staleAnswer(tc.stale)
		if tc.stale != "" {
			a = staleAnswer(tc.stale, "status")
		}
		w.l.pauseTick(w.cfg, now.Add(tc.after), 7, a)
		if len(w.letters) != tc.letters || w.l.pause.waits("s1") != tc.waits {
			t.Fatalf("шаг %d: письма %q, ждёт %v; want %d, %v", i, w.letters, w.l.pause.Waiting, tc.letters, tc.waits)
		}
	}
	if !strings.Contains(w.letters[1], "расхождения сейчас нет") {
		t.Errorf("письмо: %q", w.letters[1])
	}
}

// Одно письмо на беседу и версию; новая версия или беседа — новое.
func TestPauseLetterOnce(t *testing.T) {
	w := newPauseWorld(t, modeAct, 2*time.Hour)
	now := time.Now()
	tick := func(a restart.Answer, after time.Duration) { w.l.pauseTick(w.cfg, now.Add(after), 7, a) }
	for i := range 3 {
		tick(busyAnswer("status"), time.Duration(i)*5*time.Minute)
	}
	if len(w.letters) != 1 || w.letters[0] != pauseLetter || !w.l.pause.waits("s1") {
		t.Fatalf("письма %q, %+v", w.letters, w.l.pause)
	}
	a := busyAnswer("status")
	a.SessionID = ""
	tick(a, 3*time.Hour) // сбой пробы беседы не забывает письмо
	a.SessionID = "s2"
	tick(a, 3*time.Hour)
	if len(w.letters) != 2 {
		t.Errorf("новой беседе письмо: %q", w.letters)
	}
}

func TestPauseLetterNotDue(t *testing.T) {
	fresh, ready := busyAnswer(), busyAnswer()
	fresh.Running, fresh.Fresh = fresh.Installed, true
	ready.Restart = true
	compact, reset := busyAnswer(), busyAnswer()
	compact.Compact, reset.Reset = true, true
	for name, tc := range map[string]struct {
		mode     string
		released time.Duration
		names    []string
		answer   restart.Answer
	}{
		"off": {modeOff, 2 * time.Hour, []string{"x-*"}, busyAnswer()},
		"версия стоит меньше часа":   {modeAct, 50 * time.Minute, []string{"x-*"}, busyAnswer()},
		"не в pause_names":           {modeAct, 2 * time.Hour, nil, busyAnswer()},
		"свежая версия":              {modeAct, 2 * time.Hour, []string{"x-*"}, fresh},
		"перезапуск и так разрешён":  {modeAct, 2 * time.Hour, []string{"x-*"}, ready},
		"сейчас сжатие":              {modeAct, 2 * time.Hour, []string{"x-*"}, compact},
		"сейчас сброс":               {modeAct, 2 * time.Hour, []string{"x-*"}, reset},
		"log: письма нет, есть след": {modeLog, 2 * time.Hour, []string{"x-*"}, busyAnswer()},
	} {
		t.Run(name, func(t *testing.T) {
			w := newPauseWorld(t, tc.mode, tc.released)
			w.cfg.Restart.PauseNames = tc.names
			for i := range 3 {
				got := w.l.pauseTick(w.cfg, time.Now().Add(time.Duration(i)*time.Minute), 7, tc.answer)
				if got.Restart != tc.answer.Restart || len(got.Against) != len(tc.answer.Against) {
					t.Errorf("ответ aguard изменён: %+v", got)
				}
			}
			want := 0
			if tc.mode == modeLog {
				want = 1
			}
			if n := strings.Count(w.journal(t), "отправил бы"); len(w.letters) != 0 || n != want || w.l.pause.Waiting {
				t.Errorf("писем %d, строк «отправил бы» %d (want %d), %+v", len(w.letters), n, want, w.l.pause)
			}
		})
	}
}

// Письмо не дошло — паузы нет, повтор через час.
func TestPauseLetterRefused(t *testing.T) {
	w := newPauseWorld(t, modeAct, 2*time.Hour)
	w.refuse = true
	now := time.Now()
	w.l.pauseTick(w.cfg, now, 7, busyAnswer("status"))
	a := busyAnswer()
	want := "письмо-пауза не ушло (повод: " + a.Running + " → " + a.Installed + ")"
	if w.l.pause.Waiting || !strings.Contains(w.journal(t), want) {
		t.Fatalf("%+v, журнал %q", w.l.pause, w.journal(t))
	}
	w.refuse = false
	w.l.pauseTick(w.cfg, now.Add(59*time.Minute), 7, busyAnswer("status"))
	if len(w.letters) != 0 {
		t.Error("повтор раньше часа")
	}
	w.l.pauseTick(w.cfg, now.Add(61*time.Minute), 7, busyAnswer("status"))
	if len(w.letters) != 1 || !w.l.pause.Waiting {
		t.Errorf("через час письмо повторить: %q", w.letters)
	}
}

func TestPauseWaveStopsAndCanRetryAfterRepair(t *testing.T) {
	w := newPauseWorld(t, modeAct, 2*time.Hour)
	now := time.Now()
	a := busyAnswer("status")
	a.Wave = "подъём сломан"
	w.l.pauseTick(w.cfg, now, 7, a)
	if len(w.letters) != 0 {
		t.Fatalf("письмо при сломанной волне: %q", w.letters)
	}
	a.Wave = ""
	w.l.pauseTick(w.cfg, now, 7, a)
	a.Wave = "подъём на 2.1.310 сломан: y, окно"
	w.refuse = true
	w.l.pauseTick(w.cfg, now.Add(time.Minute), 7, a)
	if len(w.letters) != 1 || !w.l.pause.Waiting {
		t.Fatalf("сбой доставки потерял паузу: %q, %+v", w.letters, w.l.pause)
	}
	w.refuse = false
	w.l.pauseTick(w.cfg, now.Add(2*time.Minute), 7, a)
	w.l.pauseTick(w.cfg, now.Add(3*time.Minute), 7, a)
	if len(w.letters) != 2 || !strings.Contains(w.letters[1], "продолжай") || !strings.Contains(w.letters[1], a.Wave) || w.l.pause.Waiting || w.l.pause.Over {
		t.Fatalf("завершение паузы: %q, %+v", w.letters, w.l.pause)
	}
	a.Wave = ""
	w.l.pauseTick(w.cfg, now.Add(4*time.Minute), 7, a)
	if len(w.letters) != 3 || !w.l.pause.Waiting {
		t.Fatalf("пауза после исправления: %q, %+v", w.letters, w.l.pause)
	}
}

// 16.12 в 20:44 писем-пауз не было бы ни одного, и новая сборка cl при той же версии их не возвращает: волна aguard по
// настоящему журналу → ответ → pauseTick.
func TestPauseIncident1216(t *testing.T) {
	data, err := os.ReadFile("../../internal/restart/testdata/wave-1216.log")
	if err != nil {
		t.Fatal(err)
	}
	head, _, ok := strings.Cut(string(data), "project1-master")
	if !ok || !strings.Contains(head, "work-admin pid=6882: окно доверия") {
		t.Fatalf("начало аварии: %q", head)
	}
	at := func(clock string) time.Time {
		tm, err := time.Parse(time.RFC3339, "2026-12-16T"+clock+"+01:00")
		if err != nil {
			t.Fatal(err)
		}
		return tm
	}
	dir := t.TempDir()
	journal := filepath.Join(dir, "restart.log")
	daemon := func() *restart.Wave {
		return restart.NewWave(filepath.Join(dir, "wave.json"), journal, &cllog.Log{}, slog.New(slog.DiscardHandler), false)
	}
	wave := daemon()
	_, rest, _ := strings.Cut(head, "--resume ")
	id, _, _ := strings.Cut(rest, " ")
	probe := restart.Answer{Verdict: restart.Verdict{Restart: true}, Name: "work-admin", SessionID: id, Installed: "2.1.349"}
	if wave.Apply(&probe, at("19:23:06"), false); !probe.Restart {
		t.Fatalf("проба: %+v", probe.Against)
	}
	write(t, journal, head)
	w := newPauseWorld(t, modeAct, 0)
	if err := os.Chtimes(w.l.claude, at("19:17:00"), at("19:17:00")); err != nil {
		t.Fatal(err)
	}
	tick := func(clock string) string {
		a := busyAnswer("status")
		a.Name, a.Running, a.Installed = "x-master", "2.1.348", "2.1.349"
		wave.Apply(&a, at(clock), false)
		w.l.pauseTick(w.cfg, at(clock), 7, a)
		return a.Wave
	}
	if why := tick("20:44:09"); why == "" || len(w.letters) != 0 {
		t.Errorf("20:44: wave=%q, письма %q", why, w.letters)
	}
	wave = daemon() // graft install: новый cl и новый демон, версия Claude Code та же
	w.l.pause = &pauseNote{}
	if why := tick("20:50:00"); why == "" || len(w.letters) != 0 {
		t.Errorf("новая сборка cl: wave=%q, письма %q", why, w.letters)
	}
}

// Сессия встала, а перезапуск не разрешён — «продолжай» ровно через pauseGiveUp простоя, один раз; пока она
// работает, срок простоя не идёт.
func TestPauseGiveUp(t *testing.T) {
	w := newPauseWorld(t, modeAct, 2*time.Hour)
	now := time.Now()
	w.l.pauseTick(w.cfg, now, 7, busyAnswer("status"))
	w.l.pauseTick(w.cfg, now.Add(2*time.Minute), 7, busyAnswer("status", "tasks"))
	idle := now.Add(3 * time.Minute)
	w.l.pauseTick(w.cfg, idle, 7, busyAnswer("tasks"))
	w.l.pauseTick(w.cfg, idle.Add(pauseGiveUp-time.Second), 7, busyAnswer("tasks"))
	if len(w.letters) != 1 {
		t.Fatalf("«продолжай» раньше срока простоя: %q", w.letters)
	}
	w.l.pauseTick(w.cfg, idle.Add(pauseGiveUp), 7, busyAnswer("tasks"))
	if len(w.letters) != 2 || !strings.Contains(w.letters[1], "причина tasks") || !strings.Contains(w.letters[1], "продолжай работу") {
		t.Fatalf("на сроке простоя: письма %q", w.letters)
	}
	for i := range 3 {
		w.l.pauseTick(w.cfg, now.Add(time.Duration(i+1)*time.Hour), 7, busyAnswer("tasks"))
	}
	if len(w.letters) != 2 || w.l.pause.waits("s1") {
		t.Errorf("повтор «продолжай»: %q, %+v", w.letters, w.l.pause)
	}
}

// Сессия «работает» всю паузу (фоновая задача держит статус shell) — «продолжай» ровно по сроку pauseHold, один раз
// (тикет cl-pause-blocks-busy-1217: 17.12 мастера стояли на паузе по 2 ч).
func TestPauseHoldWhileWorking(t *testing.T) {
	w := newPauseWorld(t, modeAct, 2*time.Hour)
	now := time.Now()
	// срок — числом, не константой: приёмка тикета — на паузе не дольше 30 мин с учётом проверки раз в минуту
	const pauseHold = 20 * time.Minute
	for m := time.Duration(0); m < pauseHold; m += time.Minute {
		w.l.pauseTick(w.cfg, now.Add(m), 7, busyAnswer("status", "tasks"))
	}
	w.l.pauseTick(w.cfg, now.Add(pauseHold-time.Second), 7, busyAnswer("status", "tasks"))
	if len(w.letters) != 1 {
		t.Fatalf("«продолжай» раньше срока паузы: %q", w.letters)
	}
	w.l.pauseTick(w.cfg, now.Add(pauseHold), 7, busyAnswer("status", "tasks"))
	if len(w.letters) != 2 || !strings.Contains(w.letters[1], "продолжай работу") || w.l.pause.waits("s1") {
		t.Fatalf("на сроке паузы: письма %q, %+v", w.letters, w.l.pause)
	}
	for i := range 3 {
		w.l.pauseTick(w.cfg, now.Add(pauseHold+time.Duration(i+1)*time.Hour), 7, busyAnswer("status", "tasks"))
	}
	if len(w.letters) != 2 {
		t.Errorf("повтор «продолжай»: %q", w.letters)
	}
}

// Перезапуск разрешён, но cl его не выполнит — restart.mode=log или свежий ввод в терминал на каждой проверке: пауза
// всё равно кончается «продолжай» не позже pauseHold, а перезапуск, который cl выполнит, срока не ждёт (ревью 1218-0019).
func TestPauseHoldRestartNotDone(t *testing.T) {
	ready := busyAnswer()
	ready.Restart = true
	for name, setup := range map[string]func(*pauseWorld){
		"restart.mode=log": func(w *pauseWorld) { w.cfg.Restart.Mode = modeLog },
		"ввод в терминал": func(w *pauseWorld) {
			w.l.console = &console{}
			w.l.console.typed.Store(time.Now().Add(time.Hour).UnixNano())
		},
	} {
		t.Run(name, func(t *testing.T) {
			w := newPauseWorld(t, modeAct, 2*time.Hour)
			now := time.Now()
			w.l.pauseTick(w.cfg, now, 7, busyAnswer("status"))
			setup(w)
			for m := time.Minute; m <= pauseHold; m += time.Minute {
				w.l.pauseTick(w.cfg, now.Add(m), 7, ready)
			}
			if len(w.letters) != 2 || w.l.pause.waits("s1") {
				t.Fatalf("письма %q, %+v", w.letters, w.l.pause)
			}
		})
	}
	w := newPauseWorld(t, modeAct, 2*time.Hour)
	now := time.Now()
	w.l.pauseTick(w.cfg, now, 7, busyAnswer("status"))
	if a := w.l.pauseTick(w.cfg, now.Add(pauseHold+time.Hour), 7, ready); !a.Restart || len(w.letters) != 1 || !w.l.pause.waits("s1") {
		t.Errorf("перезапуск после срока: %+v, письма %q", a, w.letters)
	}
}

// Пауза кончилась «продолжай» — смена режима act → log → act той же беседе на ту же версию второй паузы не шлёт.
func TestPauseOverSurvivesModeSwitch(t *testing.T) {
	w := newPauseWorld(t, modeAct, 2*time.Hour)
	now := time.Now()
	w.l.pauseTick(w.cfg, now, 7, busyAnswer("status"))
	w.cfg.Restart.Mode = modeLog
	w.l.pauseTick(w.cfg, now.Add(20*time.Minute), 7, busyAnswer("status"))
	w.l.pauseTick(w.cfg, now.Add(21*time.Minute), 7, busyAnswer("status"))
	w.cfg.Restart.Mode = modeAct
	for m := 22; m <= 200; m += 20 {
		w.l.pauseTick(w.cfg, now.Add(time.Duration(m)*time.Minute), 7, busyAnswer("status"))
	}
	if len(w.letters) != 2 || w.l.pause.waits("s1") {
		t.Fatalf("письма %q, %+v", w.letters, w.l.pause)
	}
}

// Пока пауза не кончилась, сброса и сжатия нет, а «продолжай» придёт и без записи chooks, и при выключенном режиме.
func TestPauseFinishes(t *testing.T) {
	w := newPauseWorld(t, modeAct, 2*time.Hour)
	now := time.Now()
	w.l.pauseTick(w.cfg, now, 7, busyAnswer("status"))
	w.cfg.Restart.PauseMode = modeOff
	a := busyAnswer("hook", "error")
	a.Reset, a.Compact = true, true
	if got := w.l.pauseTick(w.cfg, now.Add(time.Minute), 7, a); got.Reset || got.Compact {
		t.Errorf("сброс посреди паузы: %+v", got)
	}
	w.l.pauseTick(w.cfg, now.Add(17*time.Minute), 7, a)
	if len(w.letters) != 2 || w.l.pause.Waiting {
		t.Errorf("«продолжай»: %q", w.letters)
	}
}

// Вопрос о перезапуске после письма несёт беседу и время письма; ввод за время ответа перезапуск снимает.
func TestPauseAskAndInput(t *testing.T) {
	var got restart.Request
	l := launcher{name: "x-master", aguard: fakeAguardFunc(t, func(req restart.Request) string {
		got = req
		return `{"v":1}`
	}), pause: &pauseNote{Session: "s1", At: time.Now().Add(-time.Minute).UTC(), Waiting: true}}
	if _, err := l.ask(7, "", "", false); err != nil || got.PauseSession != "s1" || !got.PausedAt.Equal(l.pause.At) {
		t.Fatalf("вопрос %+v, %v", got, err)
	}
	cfg := defaultConfig(t.TempDir())
	cfg.Restart.Mode, cfg.Restart.PauseMode, cfg.Restart.PauseNames = modeAct, modeAct, []string{"x-*"}
	ready := busyAnswer()
	ready.Restart = true
	l.console = &console{}
	for ago, want := range map[time.Duration]bool{time.Second: false, 3 * time.Minute: true} {
		l.console.typed.Store(time.Now().Add(-ago).UnixNano())
		if a := l.pauseTick(cfg, time.Now(), 7, ready); a.Restart != want {
			t.Errorf("ввод %s назад: перезапуск %v", ago, a.Restart)
		}
	}
}

// Перезапуск после письма поднимает беседу с репликой «продолжай», обычный — без неё.
func TestPauseResumeReply(t *testing.T) {
	for name, waiting := range map[string]bool{"после письма": true, "обычный": false} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			d := w.dir
			cfg := `{"restart":{"mode":"act","check_seconds":10,"journal":"` + filepath.Join(d, "restart.log") + `","pause_mode":"act","pause_names":["x-*"]}}`
			write(t, filepath.Join(d, "config.json"), cfg)
			run := fakeTool(t, filepath.Join(d, "bin"), "systemd-run", "D='"+d+"'\n"+
				`if [ -e "$D/run1" ]; then printf '%s\n' "$@" > "$D/run2"; exit 4; fi
printf '%s\n' "$@" > "$D/run1"
exec sleep 25`)
			socket := fakeAguardFunc(t, func(req restart.Request) string {
				if _, err := os.Stat(filepath.Join(d, "run1")); err != nil {
					return `{"v":1,"error":"рано"}`
				}
				if req.Letter != "" {
					return `{"v":1,"letter_sent":true}`
				}
				ready := `"restart":false`
				if !waiting || req.PauseSession == "s1" {
					ready = `"restart":true`
				}
				return `{"v":1,` + ready + `,"key":"k` + ready[10:] + `","session_id":"s1","name":"x-master","running":"2.1.309","installed":"2.1.310"}`
			})
			l := launcher{systemdRun: run, claude: w.claude, home: d, configFile: filepath.Join(d, "config.json"),
				aguard: socket, name: "x-master", check: testCheck}
			if waiting { // письмо отправил прежний cl
				l.upgraded = &upgrade{V: upgradeV, Name: "x-master", Args: []string{"-n", "x-master"},
					Pause: pauseNote{Session: "s1", Version: "2.1.310", Mode: modeAct, At: time.Now(), Waiting: true}}
			}
			if code := l.supervise(sessionFlags(d), nil); code != 4 {
				t.Fatalf("код %d", code)
			}
			got := readLines(t, filepath.Join(d, "run2"))
			if i := slices.Index(got, "--resume"); i < 0 || got[i+1] != "s1" || (got[len(got)-1] == restart.PauseResume) != waiting {
				t.Errorf("подъём %q", got)
			}
		})
	}
}
