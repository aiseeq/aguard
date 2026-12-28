package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/restart"
	"github.com/aiseeq/akit/v2/session"
)

const day = 24 * time.Hour

// procStatus — /proc/<pid>/status процесса, у которого своей памяти mb: часть в ОЗУ, часть в свопе; VmRSS выше неё.
func procStatus(mb int) string {
	return fmt.Sprintf("Name:\tclaude\nUid:\t1000\t1000\t1000\t1000\nVmRSS:\t%d kB\nRssAnon:\t%d kB\nRssFile:\t300000 kB\nVmSwap:\t%d kB\n",
		(mb-100)*1024+300000, (mb-100)*1024, 100*1024)
}

// memory — своя память процесса 7, о котором спрашивают тесты; 0 — status не прочитать.
func (w *pauseWorld) memory(t *testing.T, mb int) {
	t.Helper()
	if w.l.registry.ProcRoot == "" {
		w.l.registry = session.Registry{ProcRoot: filepath.Join(t.TempDir(), "proc")}
	}
	file := filepath.Join(w.l.registry.ProcRoot, "7", "status")
	if mb == 0 {
		if err := os.Remove(file); err != nil {
			t.Fatal(err)
		}
		return
	}
	write(t, file, procStatus(mb))
}

// freshAnswer — беседа session на свежей версии занята фоновой задачей.
func freshAnswer(session string) restart.Answer {
	a := staleAnswer("")
	a.SessionID = session
	return a
}

// pausedFresh — ответ той же беседе на паузе: вопрос нёс память поводом, перезапуск держит code.
func (w *pauseWorld) pausedFresh(code string) restart.Answer {
	a := staleAnswer(w.l.pause.Memory, code)
	a.ArgsStale = true
	return a
}

// Версия свежая: письмо уходит выше порога, при нём и ниже — нет.
func TestPauseMemoryThreshold(t *testing.T) {
	for mb, want := range map[int]int{499: 0, 500: 0, 501: 1} {
		t.Run(strconv.Itoa(mb), func(t *testing.T) {
			w := newPauseWorld(t, modeAct, 100*day)
			w.memory(t, mb)
			w.l.pauseTick(w.cfg, time.Now(), 7, freshAnswer("s1"))
			if len(w.letters) != want || w.l.pause.waits("s1") != (want == 1) {
				t.Fatalf("письма %q, %+v", w.letters, w.l.pause)
			}
			if want == 1 && (!strings.Contains(w.letters[0], "заняла 501 МБ памяти при пороге 500 МБ") || !strings.HasSuffix(w.letters[0], pauseTail) ||
				!strings.Contains(w.letters[0], "Отвечать на это письмо не нужно") ||
				!strings.Contains(w.journal(t), "письмо-пауза отправлено: память 501 МБ при пороге 500 МБ")) {
				t.Errorf("письмо %q, журнал %q", w.letters[0], w.journal(t))
			}
		})
	}
}

// Попытка не вышла: второе письмо — через сутки после первого, не раньше, и /clear срок не сбрасывает.
func TestPauseMemoryRepeatsDaily(t *testing.T) {
	for _, next := range []string{"s1", "s2"} {
		t.Run(next, func(t *testing.T) {
			w := newPauseWorld(t, modeAct, 100*day)
			w.memory(t, 700)
			now := time.Now()
			w.l.pauseTick(w.cfg, now, 7, freshAnswer("s1"))
			w.l.pauseTick(w.cfg, now.Add(pauseHold), 7, w.pausedFresh("tasks"))
			if len(w.letters) != 2 || !strings.Contains(w.letters[1], "продолжай") || w.l.pause.Waiting {
				t.Fatalf("конец паузы: %q, %+v", w.letters, w.l.pause)
			}
			for at := pauseHold + time.Minute; at < day; at += 7 * time.Minute {
				w.l.pauseTick(w.cfg, now.Add(at), 7, freshAnswer(next))
			}
			if len(w.letters) != 2 {
				t.Fatalf("второе письмо раньше суток: %q", w.letters)
			}
			w.l.pauseTick(w.cfg, now.Add(day), 7, freshAnswer(next))
			if len(w.letters) != 3 || !strings.Contains(w.letters[2], "700 МБ") || !w.l.pause.waits(next) {
				t.Errorf("через сутки: %q, %+v", w.letters, w.l.pause)
			}
		})
	}
}

// Старая версия, пауза ради неё кончилась: ниже порога повтора нет, выше — письмо о памяти через сутки после письма о
// версии, а само письмо о версии больше не уходит и после него.
func TestPauseMemoryAfterVersionLetter(t *testing.T) {
	for mb, want := range map[int]int{499: 2, 501: 4} {
		t.Run(strconv.Itoa(mb), func(t *testing.T) {
			w := newPauseWorld(t, modeAct, 2*time.Hour)
			w.memory(t, mb)
			now := time.Now()
			memoryAt := time.Duration(0)
			for at := time.Duration(0); at < 2*day; at += 5 * time.Minute {
				w.l.pauseTick(w.cfg, now.Add(at), 7, busyAnswer("tasks"))
				if memoryAt == 0 && len(w.letters) == 3 {
					memoryAt = at
				}
			}
			if len(w.letters) != want || w.letters[0] != pauseLetter {
				t.Fatalf("письма %q", w.letters)
			}
			if want == 4 && (memoryAt != day || !strings.Contains(w.letters[2], "501 МБ")) {
				t.Errorf("письмо о памяти через %v: %q", memoryAt, w.letters[2])
			}
		})
	}
}

// Письмо ради новой версии уходит как прежде и вскоре после неудачной паузы ради памяти.
func TestPauseVersionAfterMemory(t *testing.T) {
	w := newPauseWorld(t, modeAct, 2*time.Hour)
	w.memory(t, 700)
	now := time.Now()
	w.l.pauseTick(w.cfg, now, 7, freshAnswer("s1"))
	w.l.pauseTick(w.cfg, now.Add(pauseHold), 7, w.pausedFresh("tasks"))
	w.l.pauseTick(w.cfg, now.Add(pauseHold+time.Minute), 7, busyAnswer("tasks"))
	if len(w.letters) != 3 || w.letters[2] != pauseLetter {
		t.Errorf("письма %q", w.letters)
	}
}

// Прежний cl поля Tried не писал: его письмо о версии сутки держит письмо о памяти.
func TestPauseMemoryOldState(t *testing.T) {
	now := time.Now()
	for ago, want := range map[time.Duration]int{day - time.Minute: 0, day: 1} {
		w := newPauseWorld(t, modeAct, 100*day)
		w.memory(t, 700)
		*w.l.pause = pauseNote{Session: "s1", Version: "2.1.310", Mode: modeAct, At: now.Add(-ago), Over: true}
		w.l.pauseTick(w.cfg, now, 7, busyAnswer("tasks"))
		if len(w.letters) != want {
			t.Errorf("письмо о версии %v назад: %q", ago, w.letters)
		}
	}
}

// Память не прочиталась: письма нет, причина в журнале один раз; прочиталась — письмо.
func TestPauseMemoryUnreadable(t *testing.T) {
	w := newPauseWorld(t, modeAct, 100*day)
	w.memory(t, 700)
	w.memory(t, 0)
	now := time.Now()
	for m := range 5 {
		w.l.pauseTick(w.cfg, now.Add(time.Duration(m)*time.Minute), 7, freshAnswer("s1"))
	}
	if got := w.journal(t); len(w.letters) != 0 || strings.Count(got, "память claude не прочитана") != 1 {
		t.Fatalf("письма %q, журнал %q", w.letters, got)
	}
	w.memory(t, 700)
	w.l.pauseTick(w.cfg, now.Add(5*time.Minute), 7, freshAnswer("s1"))
	if len(w.letters) != 1 {
		t.Errorf("письма %q", w.letters)
	}
}

// Кому и когда о памяти не пишут; недоставленное письмо повторяется через pauseWait, а не через сутки.
func TestPauseMemoryNotDue(t *testing.T) {
	for name, change := range map[string]func(*pauseWorld, *restart.Answer){
		"порог 0":           func(w *pauseWorld, _ *restart.Answer) { w.cfg.Restart.PauseMemoryMB = 0 },
		"не в pause_names":  func(w *pauseWorld, _ *restart.Answer) { w.cfg.Restart.PauseNames = []string{"y-*"} },
		"режим off":         func(w *pauseWorld, _ *restart.Answer) { w.cfg.Restart.PauseMode = modeOff },
		"режим log":         func(w *pauseWorld, _ *restart.Answer) { w.cfg.Restart.PauseMode = modeLog },
		"версия сломана":    func(_ *pauseWorld, a *restart.Answer) { a.Wave = "сломана" },
		"беседа не названа": func(_ *pauseWorld, a *restart.Answer) { a.SessionID = "" },
		"версия неизвестна": func(_ *pauseWorld, a *restart.Answer) { a.Running, a.Installed = "", "" },
	} {
		t.Run(name, func(t *testing.T) {
			w := newPauseWorld(t, modeAct, 100*day)
			w.memory(t, 700)
			a := freshAnswer("s1")
			change(w, &a)
			now := time.Now()
			for m := range 180 {
				w.l.pauseTick(w.cfg, now.Add(time.Duration(m)*time.Minute), 7, a)
			}
			if len(w.letters) != 0 || w.l.pause.Waiting || strings.Count(w.journal(t), "отправил бы письмо-паузу: память 700 МБ") > 1 {
				t.Errorf("письма %q, журнал %q", w.letters, w.journal(t))
			}
		})
	}
	w := newPauseWorld(t, modeAct, 100*day)
	w.memory(t, 700)
	w.refuse = true
	now := time.Now()
	w.l.pauseTick(w.cfg, now, 7, freshAnswer("s1"))
	w.refuse = false
	w.l.pauseTick(w.cfg, now.Add(pauseWait-time.Minute), 7, freshAnswer("s1"))
	if len(w.letters) != 0 {
		t.Fatalf("повтор раньше срока: %q", w.letters)
	}
	w.l.pauseTick(w.cfg, now.Add(pauseWait), 7, freshAnswer("s1"))
	if len(w.letters) != 1 {
		t.Errorf("повтор недоставленного: %q", w.letters)
	}
}

// Повод «память» идёт в вопрос aguard только на паузе по такому письму и не вытесняет расхождение настроек.
func TestPauseMemoryAsk(t *testing.T) {
	var got restart.Request
	l := launcher{name: "x-master", aguard: fakeAguardFunc(t, func(req restart.Request) string {
		got = req
		return `{"v":1}`
	}), pause: &pauseNote{Session: "s1", At: time.Now(), Memory: "память 700 МБ при пороге 500 МБ"}}
	for _, tc := range []struct {
		waiting     bool
		stale, want string
	}{{false, "", ""}, {true, "", l.pause.Memory}, {true, staleSettings1, staleSettings1}} {
		l.pause.Waiting = tc.waiting
		if _, err := l.ask(7, "", tc.stale, false); err != nil || got.Stale != tc.want {
			t.Errorf("ждёт %v, настройки %q: повод %q, %v", tc.waiting, tc.stale, got.Stale, err)
		}
	}
}

// /clear посреди паузы: новую беседу никто не предупреждал — ради памяти её не перезапускают и второго письма до конца
// суток нет.
func TestPauseMemoryClearedMidPause(t *testing.T) {
	w := newPauseWorld(t, modeAct, 100*day)
	w.memory(t, 700)
	now := time.Now()
	w.l.pauseTick(w.cfg, now, 7, freshAnswer("s1"))
	a := w.pausedFresh("quiet")
	a.SessionID, a.Restart, a.Against = "s2", true, nil
	if got := w.l.pauseTick(w.cfg, now.Add(time.Minute), 7, a); got.Restart || w.l.pause.Waiting {
		t.Errorf("перезапуск новой беседы: %+v, %+v", got, w.l.pause)
	}
	for at := 2 * time.Minute; at < day; at += 7 * time.Minute {
		w.l.pauseTick(w.cfg, now.Add(at), 7, freshAnswer("s2"))
	}
	if len(w.letters) != 1 {
		t.Errorf("письма %q", w.letters)
	}
}

// Целиком: свежая версия, память выше порога — письмо, перезапуск той же версии с «продолжай»; у нового процесса память
// снова выше, но сутки не прошли — письма нет, а как прошли — всё повторяется.
func TestPauseMemoryRestarts(t *testing.T) {
	for name, tc := range map[string]struct {
		repeat bool // на паузу поставил прежний cl, его письму сутки: после перезапуска срок следующего уже подошёл
		tasks  bool // фоновая задача держит перезапуск
		runs   int
	}{
		"перезапуск один":      {runs: 2},
		"сутки прошли — снова": {repeat: true, runs: 3},
		"фоновая задача":       {tasks: true, runs: 1},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			d := w.dir
			write(t, filepath.Join(d, "proc-tmpl", "status"), procStatus(700))
			write(t, filepath.Join(d, "config.json"), `{"restart":{"mode":"act","check_seconds":10,"journal":"`+filepath.Join(d, "restart.log")+
				`","pause_mode":"act","pause_names":["x-*"],"pause_repeat_hours":24}}`)
			run := fakeTool(t, filepath.Join(d, "bin"), "systemd-run", "D='"+d+"'\n"+`n=1; while [ -e "$D/run$n" ]; do n=$((n+1)); done
printf '%s\n' "$@" > "$D/run$n.tmp"; mv "$D/run$n.tmp" "$D/run$n"
[ $n -gt `+strconv.Itoa(tc.runs)+` ] && exit 4 # лишний перезапуск: дальше не крутить
exec sleep 3`)
			var letters []string
			linked := map[int]bool{}
			socket := fakeAguardFunc(t, func(req restart.Request) string {
				if req.Letter != "" {
					letters = append(letters, req.Letter)
					return `{"v":1,"letter_sent":true}`
				}
				if !linked[req.Pid] {
					linked[req.Pid] = true
					w.link(t, req.Pid)
				}
				answer := func(rest string) string {
					return `{"v":1,"session_id":"s1","name":"x-master","running":"2.1.310","installed":"2.1.310",` + rest + `}`
				}
				switch {
				case req.Stale == "" || req.PauseSession != "s1": // aguard: свежая версия без повода
					return answer(`"fresh":true,"key":"fresh"`)
				case tc.tasks:
					return answer(`"args_stale":true,"key":"tasks","against":[{"code":"tasks","text":"фон"}]`)
				}
				return answer(`"restart":true,"args_stale":true,"key":"go"`)
			})
			l := launcher{systemdRun: run, claude: w.claude, home: d, configFile: filepath.Join(d, "config.json"),
				aguard: socket, name: "x-master", check: testCheck, registry: w.registry}
			if tc.repeat {
				sent := time.Now().Add(-day)
				l.upgraded = &upgrade{V: upgradeV, Name: "x-master", Args: []string{"-n", "x-master"},
					Pause: pauseNote{Session: "s1", Memory: "память 700 МБ при пороге 500 МБ", Mode: modeAct, At: sent, Tried: sent, Waiting: true}}
			}
			l.supervise(sessionFlags(d), nil)
			for n := 1; n <= tc.runs; n++ {
				got := readLines(t, filepath.Join(d, "run"+strconv.Itoa(n)))
				if i := slices.Index(got, "--resume"); (i >= 0) != (n > 1) || n > 1 && (got[i+1] != "s1" || got[len(got)-1] != restart.PauseResume) {
					t.Errorf("запуск %d: %q", n, got)
				}
			}
			if _, err := os.Stat(filepath.Join(d, "run"+strconv.Itoa(tc.runs+1))); err == nil {
				t.Errorf("лишний запуск; письма %q", letters)
			}
			if len(letters) != 1 || !strings.Contains(letters[0], "700 МБ") {
				t.Errorf("письма %q", letters)
			}
		})
	}
}

// Повод «память» в ответе aguard — не расхождение настроек: их отсчёт он не сбивает.
func TestPauseMemoryIsNotStaleArgs(t *testing.T) {
	w := newPauseWorld(t, modeAct, 100*day)
	w.memory(t, 700)
	now := time.Now()
	w.l.pauseTick(w.cfg, now, 7, freshAnswer("s1"))
	w.l.pauseTick(w.cfg, now.Add(time.Minute), 7, w.pausedFresh("tasks"))
	if !w.l.pause.Waiting || w.l.pause.Stale != "" || !w.l.pause.StaleAt.IsZero() {
		t.Errorf("отсчёт настроек: %+v", w.l.pause)
	}
}

// Волна остановила паузу: «продолжай» сразу, а сутки до письма о памяти считаются и от этой попытки. Пауза ради памяти
// не возвращает и письмо о версии, которое этой беседе уже было.
func TestPauseMemoryWave(t *testing.T) {
	now := time.Now()
	broken := busyAnswer("tasks")
	broken.Wave = "сломана"
	for name, tc := range map[string]struct {
		pause  pauseNote
		answer restart.Answer // после снятия волны
	}{
		"пауза ради версии": {pauseNote{Session: "s1", Version: "2.1.310", Mode: modeAct, At: now.Add(-time.Minute), Waiting: true}, freshAnswer("s1")},
		"пауза ради памяти": {pauseNote{Session: "s1", Version: "2.1.310", Memory: "память 700 МБ при пороге 500 МБ", Mode: modeAct,
			At: now.Add(-time.Minute), Tried: now.Add(-time.Minute), Waiting: true, Over: true}, busyAnswer("tasks")},
	} {
		t.Run(name, func(t *testing.T) {
			w := newPauseWorld(t, modeAct, 100*day)
			w.memory(t, 700)
			*w.l.pause = tc.pause
			w.l.pauseTick(w.cfg, now, 7, broken)
			for at := time.Minute; at < day-2*time.Minute; at += 7 * time.Minute {
				w.l.pauseTick(w.cfg, now.Add(at), 7, tc.answer)
			}
			if len(w.letters) != 1 || !strings.Contains(w.letters[0], "продолжай") {
				t.Errorf("письма %q", w.letters)
			}
		})
	}
}

// Режим log, версия старая и память выше порога: о версии — одна строка, о памяти — раз в сутки.
func TestPauseMemoryLogLines(t *testing.T) {
	w := newPauseWorld(t, modeLog, 100*day)
	w.memory(t, 700)
	now := time.Now()
	for at := time.Duration(0); at < 2*day; at += 10 * time.Minute {
		w.l.pauseTick(w.cfg, now.Add(at), 7, busyAnswer("tasks"))
	}
	text := w.journal(t)
	version, memory := strings.Count(text, "отправил бы письмо-паузу: 2."), strings.Count(text, "отправил бы письмо-паузу: память")
	if version != 1 || memory != 2 || len(w.letters) != 0 {
		t.Errorf("строк о версии %d, о памяти %d, писем %d:\n%s", version, memory, len(w.letters), text)
	}
}

// Новый cl, подхваченный между запусками claude, помнит срок письма о памяти.
func TestPauseMemoryUpgradeBetweenRuns(t *testing.T) {
	d := t.TempDir()
	exe := filepath.Join(d, "exe")
	symlink(t, "/opt/cl (deleted)", exe)
	tried := time.Now().UTC().Truncate(time.Second)
	var got upgrade
	l := launcher{name: "x-master", home: d, configFile: filepath.Join(d, "нет.json"), selfExe: exe, pause: &pauseNote{Tried: tried},
		exec: func(_ string, _, env []string) error {
			for _, kv := range env {
				if s, ok := strings.CutPrefix(kv, upgradeEnv+"="); ok {
					return json.Unmarshal([]byte(s), &got)
				}
			}
			return nil
		}}
	l.upgrade(2, []string{"--resume", "s1"})
	if got.N != 2 || !got.Pause.Tried.Equal(tried) {
		t.Errorf("состояние: %+v", got)
	}
}
