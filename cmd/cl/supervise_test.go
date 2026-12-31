package main

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/restart"
)

// testCheck — срок проверки в тестах act вместо 10 с конфига; оставляет время fake systemd-run записать run1.
var testCheck = 250 * time.Millisecond

// Перезапуск в режиме act целиком: первая проверка (через testCheck) получает от aguard
// «перезапустить», cl шлёт SIGTERM и поднимает claude снова с флагами сессии (dafd514: --allowedTools тоже), именем
// из ответа, повторяемыми аргументами пользователя, --resume и строкой роли перезапуска; код выхода второго запуска —
// код cl. Файл настроек роли (settings по папке сессии) — `--settings` в обоих запусках. systemd-run подменён: первый
// запуск ждёт сигнала, второй записывает аргументы и выходит с кодом 3.
func TestSuperviseRestart(t *testing.T) {
	answer := `{"v":1,"restart":true,"key":"true,false","session_id":"s1","name":"x-master",` +
		`"running":"2.1.309","installed":"2.1.310","crons":true` // свои таймеры есть — реплики всё равно нет: --resume их вернёт
	lost := answer + `,"lost":[{"id":"j1","cron":"47 1 * * *","prompt":"Сон","recurring":true}]}`
	t.Run("свои таймеры", func(t *testing.T) { superviseRestart(t, answer+`}`, "always", nil, "") })
	// Унаследованные через /clear таймеры --resume не вернёт — подъём со строкой роли, как у старта cl руками.
	t.Run("потерянные таймеры", func(t *testing.T) {
		superviseRestart(t, lost, "always", []string{"Роль (cl поднял сессию заново в ЧЧ:ММ на Claude Code 2.1.310)."},
			`таймер прошлой беседы j1 (47 1 * * *, "Сон") после подъёма не вернётся — поднимаю со строкой роли`)
	})
	// Роль без строки при старте (resume_file без файла) — подъём без реплики, журнал так и пишет.
	t.Run("потерянные таймеры, роль молчит", func(t *testing.T) {
		superviseRestart(t, lost, "resume_file", nil, `j1 (47 1 * * *, "Сон") после подъёма не вернётся — строки роли у подъёма нет`)
	})
}

// superviseRestart — перезапуск ради версии в act целиком: aguard отвечает answer, у роли on_start onStart; второй
// запуск — --resume s1 и line, в журнале — lostLine (пусто — строк о таймерах нет).
func superviseRestart(t *testing.T, answer, onStart string, line []string, lostLine string) {
	w := newWorld(t)
	d := w.dir
	settings := filepath.Join(d, "role.json")
	write(t, settings, `{"permissions":{"deny":["Artifact"]}}`)
	write(t, filepath.Join(d, "config.json"), `{"restart":{"mode":"act","check_seconds":10,`+
		`"journal":"`+filepath.Join(d, "restart.log")+`","resume_dir":"`+filepath.Join(d, "restart")+`"},`+
		`"roles":[{"names":["x-*"],"text":"Роль ({why}).","on_start":"`+onStart+`","settings":[{"dirs":["`+d+`"],"file":"`+settings+`"}]}]}`)
	// Нет перезапуска — sleep выходит сам через 25 с, и тест падает на отсутствии второго запуска, а не висит.
	run := fakeTool(t, filepath.Join(d, "bin"), "systemd-run", "D='"+d+"'\n"+
		`if [ -e "$D/run1" ]; then printf '%s\n' "$@" > "$D/run2"; exit 3; fi
printf '%s\n' "$@" > "$D/run1"
exec sleep 25`)
	t.Cleanup(func() { signal.Reset(syscall.SIGINT, syscall.SIGQUIT, syscall.SIGTERM, syscall.SIGHUP) })
	socket := fakeAguardAfterFile(t, answer, filepath.Join(d, "run1"))
	l := launcher{systemdRun: run, claude: w.claude, home: d, configFile: filepath.Join(d, "config.json"), name: "x-master",
		dir: filepath.Join(d, "proj"), aguard: socket, check: testCheck}

	code := l.supervise(append(sessionFlags(d), "-n", "x-master"), []string{"--model", "opus", "--effort=high"})
	if code != 3 {
		t.Errorf("код выхода cl = %d, want 3 (код второго запуска)", code)
	}
	unit := "--unit=agent-x-master-" + strconv.Itoa(os.Getpid())
	scope := []string{"--user", "--scope", "--quiet", "--collect", "--slice=agents.slice", "--property=IOAccounting=yes", "--property=TasksMax=4096"}
	// Свои аргументы — строки роли при старте нет (bare).
	first := append(append(slices.Clone(scope), unit, "--", w.claude), "--settings", settings,
		"--dangerously-skip-permissions", "--allowedTools=Grep,Glob", "-n", "x-master", "--model", "opus", "--effort=high")
	if got := readLines(t, filepath.Join(d, "run1")); !slices.Equal(got, first) {
		t.Errorf("первый запуск:\n%q\nwant\n%q", got, first)
	}
	second := append(append(append(slices.Clone(scope), unit+"-r1", "--", w.claude), "--settings", settings,
		"--dangerously-skip-permissions", "--allowedTools=Grep,Glob", "-n", "x-master", "--model", "opus", "--effort=high",
		"--resume", "s1"), line...)
	if _, err := os.Stat(filepath.Join(d, "run2")); err != nil {
		t.Fatalf("второго запуска нет: %v; журнал:\n%s", err, strings.Join(readLines(t, filepath.Join(d, "restart.log")), "\n"))
	}
	if got := anyClock(readLines(t, filepath.Join(d, "run2"))); !slices.Equal(got, second) {
		t.Errorf("перезапуск:\n%q\nwant\n%q", got, second)
	}
	if journalText := strings.Join(readLines(t, filepath.Join(d, "restart.log")), "\n"); !strings.Contains(journalText, "x-master pid=") ||
		!strings.Contains(journalText, "2.1.309→2.1.310 act: перезапускаю") || !strings.Contains(journalText, "SIGTERM, поднимаю --resume s1 на 2.1.310") ||
		(lostLine == "") == strings.Contains(journalText, "таймер прошлой беседы") || !strings.Contains(journalText, lostLine) {
		t.Errorf("журнал (строка о таймере %q):\n%s", lostLine, journalText)
	}
}

// exitCode — код claude как есть, убит сигналом — 128+сигнал, как у оболочки.
func TestExitCode(t *testing.T) {
	if got := exitCode(nil); got != 0 {
		t.Errorf("успех: %d", got)
	}
	if got := exitCode(exec.Command("/bin/sh", "-c", "exit 7").Run()); got != 7 {
		t.Errorf("exit 7: %d", got)
	}
	if got := exitCode(exec.Command("/bin/sh", "-c", "kill -TERM $$").Run()); got != 128+int(syscall.SIGTERM) {
		t.Errorf("SIGTERM: %d", got)
	}
}

// Сжатие в режиме act целиком, со сбоем сжатия: версия свежая (перезапуска нет), aguard отвечает «сжать». cl шлёт
// SIGTERM, запускает `claude -p --resume s1 /compact` — оно падает, — и всё равно поднимает беседу с теми же флагами,
// без строки роли (таймеров не было); в журнале — «сжимаю» и «не сжалось … поднимаю без сжатия». Флаги роли (файл
// настроек и промпт) — и у сжатия, и у подъёма.
func TestSuperviseCompact(t *testing.T) {
	answer := `{"v":1,"restart":false,"fresh":true,"key":"false,true","session_id":"s1","name":"x-master",` +
		`"running":"2.1.310","installed":"2.1.310","compact":true,"compact_key":"true","tokens":150000`
	t.Run("без потерянных таймеров", func(t *testing.T) { superviseCompact(t, answer+`}`, nil, "") })
	// Таймеры, унаследованные через /clear, --resume не вернёт и после сжатия: подъём как после перезапуска ради версии.
	t.Run("потерянные таймеры", func(t *testing.T) {
		superviseCompact(t, answer+`,"lost":[{"id":"j1","cron":"47 1 * * *","prompt":"Сон","recurring":true}]}`,
			[]string{"Роль (cl поднял сессию заново в ЧЧ:ММ на Claude Code 2.1.310)."},
			`таймер прошлой беседы j1 (47 1 * * *, "Сон") после подъёма не вернётся — поднимаю со строкой роли`)
	})
}

func TestCompactWaitsPastNoticeTimeout(t *testing.T) {
	oldTimeout := compactTimeout
	compactTimeout = 40 * time.Millisecond
	t.Cleanup(func() { compactTimeout = oldTimeout })

	w := newWorld(t)
	d := w.dir
	write(t, w.claude, "#!/bin/sh\nsleep 0.2\necho compact-done\n")
	if err := os.Chmod(w.claude, 0o755); err != nil {
		t.Fatal(err)
	}
	journalFile := filepath.Join(d, "restart.log")
	write(t, filepath.Join(d, "config.json"), `{"restart":{"journal":"`+journalFile+`"}}`)
	run := fakeTool(t, filepath.Join(d, "bin"), "systemd-run", `while [ "$1" != "--" ]; do shift; done
shift
exec "$@"`)
	l := launcher{systemdRun: run, claude: w.claude, home: d, configFile: filepath.Join(d, "config.json")}
	stop, err := l.compactSession(make(chan os.Signal), "test-compact", nil, outcome{name: "x-master", sessionID: "s1"})
	if err != nil || stop != 0 {
		t.Fatalf("compactSession = (%v, %v), want (0, nil)", stop, err)
	}
	journalText := strings.Join(readLines(t, journalFile), "\n")
	if !strings.Contains(journalText, "сжатие идёт дольше 40ms, жду") {
		t.Errorf("нет уведомления о долгом сжатии:\n%s", journalText)
	}
	if !strings.Contains(journalText, "x-master: /compact --resume s1") || !strings.Contains(journalText, "сжал, поднимаю") ||
		strings.Contains(journalText, "остановлено сигналом") {
		t.Errorf("нет обычного результата завершившегося сжатия:\n%s", journalText)
	}
}

// superviseCompact — сжатие в act целиком: aguard отвечает answer; подъём — --resume s1 и line, в журнале — lostLine
// (пусто — строк о таймерах нет).
func superviseCompact(t *testing.T, answer string, line []string, lostLine string) {
	w := newWorld(t)
	d := w.dir
	settings := filepath.Join(d, "role.json")
	write(t, settings, `{"permissions":{"deny":["Artifact"]}}`)
	write(t, filepath.Join(d, "config.json"), `{"restart":{"mode":"act","check_seconds":10,`+
		`"journal":"`+filepath.Join(d, "restart.log")+`","resume_dir":"`+filepath.Join(d, "restart")+`",`+
		`"compact_mode":"act","compact_names":["x-*"]},`+
		`"roles":[{"names":["x-*"],"text":"Роль ({why}).","on_start":"always","prompt":"Ты {name}.",`+
		`"settings":[{"dirs":["`+d+`"],"file":"`+settings+`"}]}]}`)
	run := fakeTool(t, filepath.Join(d, "bin"), "systemd-run", "D='"+d+"'\n"+
		`if [ -e "$D/run2" ]; then printf '%s\n' "$@" > "$D/run3"; exit 3; fi
if [ -e "$D/run1" ]; then printf '%s\n' "$@" > "$D/run2"; echo 'API Error: overloaded'; exit 1; fi
printf '%s\n' "$@" > "$D/run1"
exec sleep 25`)
	t.Cleanup(func() { signal.Reset(syscall.SIGINT, syscall.SIGQUIT, syscall.SIGTERM, syscall.SIGHUP) })
	socket := fakeAguardAfterFile(t, answer, filepath.Join(d, "run1"))
	l := launcher{systemdRun: run, claude: w.claude, home: d, configFile: filepath.Join(d, "config.json"),
		aguard: socket, name: "x-master", dir: filepath.Join(d, "proj"), check: testCheck}

	if code := l.supervise(append(sessionFlags(d), "-n", "x-master"), []string{"--model", "opus"}); code != 3 {
		t.Errorf("код выхода cl = %d, want 3 (код подъёма)", code)
	}
	pid := strconv.Itoa(os.Getpid())
	scope := []string{"--user", "--scope", "--quiet", "--collect", "--slice=agents.slice", "--property=IOAccounting=yes", "--property=TasksMax=4096"}
	own := append([]string{"--settings", settings, "--append-system-prompt", "Ты x-master."}, sessionFlags(d)...)
	compact := append(append(append(slices.Clone(scope), "--unit=agent-x-master-"+pid+"-c1", "--", w.claude), own...),
		"--model", "opus", "-p", "--resume", "s1", "/compact")
	journalText := strings.Join(readLines(t, filepath.Join(d, "restart.log")), "\n")
	if _, err := os.Stat(filepath.Join(d, "run3")); err != nil {
		t.Fatalf("подъёма нет: %v; журнал:\n%s", err, journalText)
	}
	if got := readLines(t, filepath.Join(d, "run2")); !slices.Equal(got, compact) {
		t.Errorf("сжатие:\n%q\nwant\n%q", got, compact)
	}
	resume := append(append(append(slices.Clone(scope), "--unit=agent-x-master-"+pid+"-r1", "--", w.claude), own...),
		"-n", "x-master", "--model", "opus", "--resume", "s1")
	resume = append(resume, line...)
	if got := anyClock(readLines(t, filepath.Join(d, "run3"))); !slices.Equal(got, resume) {
		t.Errorf("подъём:\n%q\nwant\n%q", got, resume)
	}
	if lostLine == "" && strings.Contains(journalText, "таймер прошлой беседы") {
		t.Errorf("строка о таймере без потерянных таймеров:\n%s", journalText)
	}
	if !strings.Contains(journalText, lostLine) {
		t.Errorf("в журнале нет %q:\n%s", lostLine, journalText)
	}
	for _, want := range []string{"act: сжимаю: контекст 150 тыс.", "не сжалось (exit status 1: API Error: overloaded) — поднимаю без сжатия"} {
		if !strings.Contains(journalText, want) {
			t.Errorf("в журнале нет %q:\n%s", want, journalText)
		}
	}
}

// Сброс: в act cl останавливает claude и поднимает новую беседу — без --resume, с промптом роли и строкой роли (есть
// файл возобновления).
func TestSuperviseReset(t *testing.T) {
	w := newWorld(t)
	d := w.dir
	write(t, filepath.Join(d, "config.json"), `{"restart":{"mode":"act","check_seconds":10,`+
		`"journal":"`+filepath.Join(d, "restart.log")+`","resume_dir":"`+filepath.Join(d, "restart")+`",`+
		`"compact_mode":"act","reset_mode":"act","reset_names":["x-*"]},`+
		`"roles":[{"names":["x-*"],"text":"Роль ({why}).","on_start":"resume_file","prompt":"Ты {name}."}],"resume_text":"Файл: {path}."}`)
	resume := filepath.Join(d, "restart", "2026-10-26", "x-master.md")
	write(t, resume, "сводка")
	run := fakeTool(t, filepath.Join(d, "bin"), "systemd-run", "D='"+d+"'\n"+
		`if [ -e "$D/run1" ]; then printf '%s\n' "$@" > "$D/run2"; exit 4; fi
printf '%s\n' "$@" > "$D/run1"
exec sleep 25`)
	t.Cleanup(func() { signal.Reset(syscall.SIGINT, syscall.SIGQUIT, syscall.SIGTERM, syscall.SIGHUP) })
	socket := fakeAguardAfterFile(t, `{"v":1,"restart":false,"fresh":true,"key":"false,true","session_id":"s1","name":"x-master",`+
		`"running":"2.1.310","installed":"2.1.310","compact":false,"compact_key":"false,late","tokens":200000,`+
		`"reset":true,"reset_key":"true"}`, filepath.Join(d, "run1"))
	// бинарник cl заменён установкой: перед новой беседой cl переходит в новый; exec не вышел — дальше прежний
	exe := filepath.Join(d, "exe")
	symlink(t, "/opt/cl (deleted)", exe)
	var execed, state string
	l := launcher{systemdRun: run, claude: w.claude, home: d, configFile: filepath.Join(d, "config.json"),
		aguard: socket, name: "x-master", check: testCheck, selfExe: exe, exec: func(path string, _, env []string) error {
			execed = path
			for _, e := range env {
				if s, ok := strings.CutPrefix(e, upgradeEnv+"="); ok {
					state = s
				}
			}
			return errors.New("нет файла")
		}}

	if code := l.supervise(append(sessionFlags(d), "-n", "x-master"), []string{"--model", "opus"}); code != 4 {
		t.Errorf("код выхода cl = %d, want 4 (код новой беседы)", code)
	}
	pid := strconv.Itoa(os.Getpid())
	scope := []string{"--user", "--scope", "--quiet", "--collect", "--slice=agents.slice", "--property=IOAccounting=yes", "--property=TasksMax=4096"}
	fresh := append(append(append(slices.Clone(scope), "--unit=agent-x-master-"+pid+"-r1", "--", w.claude, "--append-system-prompt", "Ты x-master."), sessionFlags(d)...),
		"-n", "x-master", "--model", "opus", "Роль (cl начал новую беседу в ЧЧ:ММ вместо простаивавшей; Claude Code 2.1.310). Файл: "+
			filepath.Join(d, "restart", "2026-10-26", "used", "x-master.md")+".")
	journalText := strings.Join(readLines(t, filepath.Join(d, "restart.log")), "\n")
	if got := anyClock(readLines(t, filepath.Join(d, "run2"))); !slices.Equal(got, fresh) {
		t.Errorf("новая беседа:\n%q\nwant\n%q\nжурнал:\n%s", got, fresh, journalText)
	}
	for _, want := range []string{"act: сбрасываю: контекст 200 тыс.; SIGTERM, поднимаю новую беседу вместо s1",
		"x-master pid=" + pid + ": cl обновлён — перехожу в новый бинарник /opt/cl", "exec /opt/cl: нет файла — дальше прежний cl"} {
		if !strings.Contains(journalText, want) {
			t.Errorf("в журнале нет %q:\n%s", want, journalText)
		}
	}
	var u upgrade
	if err := json.Unmarshal([]byte(state), &u); err != nil || execed != "/opt/cl" || u.Name != "x-master" || u.N != 1 ||
		!slices.Equal(anyClock(u.Args), fresh[slices.Index(fresh, "--append-system-prompt")+2:]) {
		t.Errorf("exec %q, состояние %+v %v", execed, u, err)
	}
	// файл возобновления разовый: отдан новой беседе — убран, следующий подъём его не получит
	if got, err := freshResume(filepath.Join(d, "restart"), "x-master", 24*time.Hour, time.Now()); err != nil || got != "" {
		t.Errorf("отданный файл возобновления снова выдаётся: %q %v", got, err)
	}
}

// wantReset: log — «сбросил бы» один раз на решение; act вне пилота — тоже; act — новая беседа.
func TestWantReset(t *testing.T) {
	cfg := defaultConfig(t.TempDir())
	l := launcher{name: "x-master"}
	a := restart.Answer{SessionID: "s1", Name: "x-master", Reset: true, ResetKey: "true", Tokens: 200_000}
	out, line, key := l.wantReset(cfg, 7, a, "")
	if out.restart || !strings.Contains(line, "log: сбросил бы: контекст 200 тыс.") {
		t.Errorf("log: %+v %q", out, line)
	}
	if _, line, _ := l.wantReset(cfg, 7, a, key); line != "" {
		t.Errorf("повтор того же решения: %q", line)
	}
	cfg.Restart.ResetMode, cfg.Restart.ResetNames = modeAct, []string{"lead"}
	if out, line, _ := l.wantReset(cfg, 7, a, key); out.restart || !strings.Contains(line, "сбросил бы (не в reset_names)") {
		t.Errorf("вне пилота: %+v %q", out, line)
	}
	cfg.Restart.ResetNames = nil
	if out, _, _ := l.wantReset(cfg, 7, a, ""); !out.restart || !out.reset || out.compact || out.sessionID != "s1" {
		t.Errorf("act: %+v", out)
	}
	cfg.Restart.CompactMode = modeAct
	if out, _ := l.next(cfg, time.Now(), 7, restart.Answer{SessionID: "s1", Compact: true, Reset: true, Tokens: 1}, nil, journalKeys{}); out.compact || !out.reset {
		t.Errorf("сброс важнее сжатия: %+v", out)
	}
}

// wantCompact: log и act вне пилота — «сжал бы» один раз на решение; ответ без беседы — не сжимать; таймеры —
// подъём со строкой роли.
func TestWantCompact(t *testing.T) {
	cfg := defaultConfig(t.TempDir())
	l := launcher{name: "x-master"}
	a := restart.Answer{SessionID: "s1", Name: "x-master", Compact: true, CompactKey: "true", Tokens: 120_000,
		ResetAgainst: []restart.Reason{{Code: "tree", Text: "рабочее дерево: 2 изменений"}}}
	out, line, key := l.wantCompact(cfg, 7, a, "")
	if out.restart || !strings.Contains(line, "log: сжал бы: контекст 120 тыс.") || !strings.Contains(line, "; сброс нельзя: рабочее дерево: 2 изменений") {
		t.Errorf("log: %+v %q", out, line)
	}
	if _, line, _ := l.wantCompact(cfg, 7, a, key); line != "" {
		t.Errorf("повтор того же решения: %q", line)
	}
	cfg.Restart.CompactMode, cfg.Restart.CompactNames = modeAct, []string{"lead"}
	if out, line, _ := l.wantCompact(cfg, 7, a, key); out.restart || !strings.Contains(line, "сжал бы (не в compact_names)") {
		t.Errorf("вне пилота: %+v %q", out, line)
	}
	cfg.Restart.CompactNames = nil
	if out, line, _ := l.wantCompact(cfg, 7, restart.Answer{Compact: true}, ""); out.restart || !strings.Contains(line, "не сжимаю") {
		t.Errorf("без беседы: %+v %q", out, line)
	}
	if out, _, _ := l.wantCompact(cfg, 7, a, ""); !out.restart || !out.compact || out.sessionID != "s1" {
		t.Errorf("act: %+v", out)
	}
	cfg.Restart.CompactMode = modeOff
	if out, line, _ := l.wantCompact(cfg, 7, a, ""); out.restart || line != "" {
		t.Errorf("off: %+v %q", out, line)
	}
}

// next: решает aguard. Нет ответа или «нет» — ничего не делать, строка в журнал один раз на решение; «да» — перезапуск
// только в act.
func TestNext(t *testing.T) {
	cfg := defaultConfig(t.TempDir())
	cfg.Restart.Mode = modeAct
	l := launcher{name: "x-master"}
	now := time.Now()
	yes := restart.Answer{Verdict: restart.Verdict{Restart: true}, Key: "true,false", SessionID: "s1", Name: "x-master", Installed: "2.1.311"}
	no := restart.Answer{Verdict: restart.Verdict{Against: []restart.Reason{{Code: "screen", Text: "в поле ввода набранный текст"}}},
		Key: "false,false,screen", SessionID: "s1", Name: "x-master"}
	cases := []struct {
		name string
		a    restart.Answer
		err  error
		want string
	}{
		{"нет ответа", restart.Answer{}, errors.New("dial: нет сокета"), "aguard не ответил (dial: нет сокета)"},
		{"против", no, nil, "act: не перезапускаю: в поле ввода набранный текст"},
	}
	for _, c := range cases {
		out, last := l.next(cfg, now, 7, c.a, c.err, journalKeys{})
		if out.restart {
			t.Errorf("%s: %+v", c.name, out)
		}
		l.next(cfg, now, 7, c.a, c.err, last) // повтор: вторую строку ловит подсчёт ниже
	}
	journalText := strings.Join(readLines(t, cfg.Restart.Journal), "\n")
	for _, c := range cases {
		if strings.Count(journalText, c.want) != 1 {
			t.Errorf("%s: в журнале не одна строка %q:\n%s", c.name, c.want, journalText)
		}
	}
	if out, _ := l.next(cfg, now, 7, yes, nil, journalKeys{}); !out.restart || out.sessionID != "s1" || out.version != "2.1.311" {
		t.Errorf("aguard за — перезапуск: %+v", out)
	}
	if out, _ := l.next(cfg, now, 7, restart.Answer{Verdict: yes.Verdict, Key: yes.Key}, nil, journalKeys{}); out.restart {
		t.Errorf("без беседы — без перезапуска: %+v", out)
	}
	cfg.Restart.Mode = modeLog
	if out, _ := l.next(cfg, now, 7, yes, nil, journalKeys{}); out.restart {
		t.Errorf("log — без перезапуска: %+v", out)
	}
}

func TestNextJournalDeduplicatesAgainstCodes(t *testing.T) {
	cfg := defaultConfig(t.TempDir())
	cfg.Restart.Mode = modeLog
	l := launcher{name: "x-master"}
	now := time.Now()
	answer := func(codes ...string) restart.Answer {
		against := make([]restart.Reason, len(codes))
		for i, code := range codes {
			against[i] = restart.Reason{Code: code, Text: code}
		}
		return restart.Answer{Verdict: restart.Verdict{Against: against}, Key: "false,false," + strings.Join(codes, ","), Name: "x-master", Running: "2.1.1", Installed: "2.1.2"}
	}
	var last journalKeys
	for _, a := range []restart.Answer{answer("busy"), answer("quiet_low"), answer("busy"), answer("quiet_low")} {
		_, last = l.next(cfg, now, 7, a, nil, last)
	}
	_, last = l.next(cfg, now, 7, answer("quiet_low", "busy"), nil, last)
	if got := len(readLines(t, cfg.Restart.Journal)); got != 2 {
		t.Fatalf("повтор доводов или их перестановка: строк %d, хотели 2", got)
	}

	_, last = l.next(cfg, now, 7, answer("new_code"), nil, last)
	if got := len(readLines(t, cfg.Restart.Journal)); got != 3 {
		t.Fatalf("новый код довода: строк %d, хотели 3", got)
	}

	versionChange := answer("new_code")
	versionChange.Installed = "2.1.3"
	_, last = l.next(cfg, now, 7, versionChange, nil, last)
	if got := len(readLines(t, cfg.Restart.Journal)); got != 4 {
		t.Fatalf("новая установленная версия: строк %d, хотели 4", got)
	}

	yes := restart.Answer{Verdict: restart.Verdict{Restart: true}, Key: "true,false", Name: "x-master", Running: "2.1.1", Installed: "2.1.3"}
	no := answer("new_code")
	no.Installed = yes.Installed
	_, last = l.next(cfg, now, 7, yes, nil, last)
	_, last = l.next(cfg, now, 7, no, nil, last)
	if got := len(readLines(t, cfg.Restart.Journal)); got != 6 {
		t.Fatalf("нет → да → нет: строк %d, хотели 6", got)
	}

	_, last = l.next(cfg, now, 7, restart.Answer{}, errors.New("нет сокета"), last)
	_, last = l.next(cfg, now, 7, answer("new_code"), nil, last)
	_, _ = l.next(cfg, now, 7, answer("new_code"), nil, last)
	if got := len(readLines(t, cfg.Restart.Journal)); got != 8 {
		t.Fatalf("aguard не ответил и снова ответил: строк %d, хотели 8", got)
	}
}

// Окно доверия посреди работы: cllog считает claude поднявшимся по строке решения после окна.
func TestNextJournalAfterConsoleNote(t *testing.T) {
	cfg := defaultConfig(t.TempDir())
	cfg.Restart.Mode = modeLog
	now := time.Now()
	l := launcher{name: "x-master", console: &console{note: func(s string) { journal(cfg.Restart.Journal, now, s) }}}
	installed := "2.1.2"
	answer := func(code string) restart.Answer {
		return restart.Answer{Verdict: restart.Verdict{Against: []restart.Reason{{Code: code, Text: code}}}, Key: code, Name: "x-master", Running: "2.1.1", Installed: installed}
	}
	var last journalKeys
	step := func(code string, want int, what string) {
		t.Helper()
		_, last = l.next(cfg, now, 7, answer(code), nil, last)
		if got := len(readLines(t, cfg.Restart.Journal)); got != want {
			t.Fatalf("%s: строк %d, хотели %d", what, got, want)
		}
	}
	step("busy", 1, "первая")
	step("quiet_low", 2, "новый довод")
	l.console.say("окно")
	step("quiet_low", 3, "окно ещё стоит, доводы те же")
	installed = "2.1.3"
	l.console.say("окно: повтор нажатия")
	step("quiet_low", 4, "окно ещё стоит, вышла новая версия")
	step("busy", 5, "доводы сменились после окна")
	step("quiet_low", 6, "после окна строка на каждую смену доводов")
}

func TestScreenAnswerWritesNoPTYBytes(t *testing.T) {
	cfg := defaultConfig(t.TempDir())
	cfg.Restart.Mode, cfg.Restart.TypeMode = modeAct, modeAct
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	l := launcher{name: "session-a", console: &console{master: w}}
	a := restart.Answer{
		SessionID:      "s1",
		Verdict:        restart.Verdict{Against: []restart.Reason{{Code: "screen", Text: "на экране открыто окно выбора Claude Code"}}},
		CompactAgainst: []restart.Reason{{Code: "screen", Text: "на экране открыто окно выбора Claude Code"}},
		ResetAgainst:   []restart.Reason{{Code: "screen", Text: "на экране открыто окно выбора Claude Code"}},
	}
	out, _ := l.next(cfg, time.Now(), 7, a, nil, journalKeys{})
	if out.typed != "" {
		l.typeInto(cfg, time.Now(), 7, out)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	_ = r.Close()
	if len(got) != 0 {
		t.Fatalf("screen answer wrote to pty: %q", got)
	}
}

// Перезапуск при таймерах, унаследованных через /clear: не набор, а подъём с ними в out.lost; строки о них пишет
// подъём (journalLost), не решение (тикет 20261108-2117).
func TestNextLostCrons(t *testing.T) {
	cfg := defaultConfig(t.TempDir())
	cfg.Restart.Mode = modeAct
	l := launcher{name: "x-master", console: &console{}}
	lost := []restart.LostCron{{ID: "j1", Cron: "47 1 * * *", Prompt: "Сон (скилл dream)", Recurring: true}}
	a := restart.Answer{Verdict: restart.Verdict{Restart: true, Lost: lost}, Key: "true,false", SessionID: "s1", Name: "x-master", Installed: "2.1.320"}
	out, _ := l.next(cfg, time.Now(), 7, a, nil, journalKeys{})
	if !out.restart || out.typed != "" || !slices.Equal(out.lost, lost) || out.sessionID != "s1" {
		t.Fatalf("подъём с потерянными таймерами: %+v", out)
	}
	a.Lost = nil
	if out, _ := l.next(cfg, time.Now(), 7, a, nil, journalKeys{}); !out.restart || len(out.lost) != 0 {
		t.Errorf("без потерянных таймеров — lost пуст: %+v", out)
	}
}

// Строка на каждый потерянный таймер, разовый тоже, с началом prompt одной строкой; хвост — по факту: есть у подъёма
// строка роли или нет (мастер с on_start resume_file без файла её не получит).
func TestJournalLost(t *testing.T) {
	d := t.TempDir()
	write(t, filepath.Join(d, "config.json"), `{"restart":{"journal":"`+filepath.Join(d, "restart.log")+`"}}`)
	l := launcher{home: d, configFile: filepath.Join(d, "config.json")}
	long := "Дайджест:\n" + strings.Repeat("я", 100)
	out := outcome{name: "x-master", lost: []restart.LostCron{{ID: "j1", Cron: "47 1 * * *", Prompt: "Сон (скилл dream)", Recurring: true},
		{ID: "j2", Cron: "11 6 * * *", Prompt: long, Recurring: true}, {ID: "j3", Cron: "57 7 9 11 *", Prompt: "снять выходное открытие"}}}
	l.journalLost(out, true)
	out.lost = out.lost[:1]
	l.journalLost(out, false)
	lines := readLines(t, filepath.Join(d, "restart.log"))
	journal := strings.Join(lines, "\n")
	if len(lines) != 4 {
		t.Errorf("строк %d, want 4 — по одной на таймер:\n%s", len(lines), journal)
	}
	for _, want := range []string{`x-master: таймер прошлой беседы j1 (47 1 * * *, "Сон (скилл dream)") после подъёма не вернётся — поднимаю со строкой роли`,
		`j2 (11 6 * * *, "Дайджест: ` + strings.Repeat("я", 70) + `…")`, `j3 (57 7 9 11 *, "снять выходное открытие")`,
		`j1 (47 1 * * *, "Сон (скилл dream)") после подъёма не вернётся — строки роли у подъёма нет`} {
		if !strings.Contains(journal, want) {
			t.Errorf("в журнале нет %q:\n%s", want, journal)
		}
	}
}

// anyClock заменяет время в {why} строки роли (часы теста) на «ЧЧ:ММ».
func anyClock(args []string) []string {
	clock := regexp.MustCompile(` в \d\d:\d\d `)
	for i := range args {
		args[i] = clock.ReplaceAllString(args[i], " в ЧЧ:ММ ")
	}
	return args
}

// Флаги роли при подъёме: файл настроек роли — `--settings <файл>` впереди аргументов, вместе с промптом; роль без
// settings — аргументы прежние; нет файла, в нём не объект JSON или свой --settings в аргументах — без файла роли,
// строка в журнал cl.
func TestWithRoleFlags(t *testing.T) {
	d := t.TempDir()
	good, notObject := filepath.Join(d, "role.json"), filepath.Join(d, "list.json")
	write(t, good, `{"permissions":{"deny":["Artifact"]}}`)
	write(t, notObject, `["Artifact"]`)
	journalFile := filepath.Join(d, "restart.log")
	config := func(file string) {
		write(t, filepath.Join(d, "config.json"), `{"restart":{"journal":"`+journalFile+`"},"roles":[`+
			`{"names":["x-master"],"prompt":"Ты {name}.","settings":[{"dirs":["`+d+`"],"file":"`+file+`"}]},`+
			`{"names":["y-master"],"prompt":"Ты {name}."}]}`)
	}
	l := launcher{home: d, configFile: filepath.Join(d, "config.json"), dir: filepath.Join(d, "proj")}
	args := []string{"-n", "x-master", "--resume", "s1"}

	config(good)
	want := append([]string{"--settings", good, "--append-system-prompt", "Ты x-master."}, args...)
	if got := l.withRoleFlags(slices.Clone(args), "x-master"); !slices.Equal(got, want) {
		t.Errorf("роль с settings:\n%q\nwant\n%q", got, want)
	}
	if got := l.withRoleFlags(slices.Clone(args), "y-master"); !slices.Equal(got, append([]string{"--append-system-prompt", "Ты y-master."}, args...)) {
		t.Errorf("роль без settings — только промпт: %q", got)
	}
	other := launcher{home: d, configFile: l.configFile, dir: "/elsewhere"}
	if got := other.withRoleFlags(slices.Clone(args), "x-master"); slices.Contains(got, "--settings") {
		t.Errorf("папка не подходит — без файла: %q", got)
	}
	if _, err := os.Stat(journalFile); err == nil {
		t.Errorf("без сбоев журнал пуст: %q", readLines(t, journalFile))
	}

	config(good)
	for _, flag := range [][]string{{"--system-prompt", "Свой."}, {"--system-prompt-file=/own.md"},
		{"--append-system-prompt=Свой."}, {"--append-system-prompt-file", "/own.md"}} {
		withOwn := append(slices.Clone(args), flag...)
		if got := l.withRoleFlags(slices.Clone(withOwn), "x-master"); slices.Contains(got, "Ты x-master.") {
			t.Errorf("свой флаг промпта %q заменяет роль, а промпт роли добавлен: %q", flag, got)
		}
	}
	if got := l.withRoleFlags(slices.Clone(args), "z-admin"); slices.ContainsFunc(got, promptFlag) {
		t.Errorf("без роли промпта нет: %q", got)
	}

	own := append(slices.Clone(args), "--settings=/own.json")
	if got := l.withRoleFlags(slices.Clone(own), "x-master"); !slices.Equal(got, append([]string{"--append-system-prompt", "Ты x-master."}, own...)) {
		t.Errorf("свой --settings — файл роли не добавляется: %q", got)
	}
	for _, file := range []string{filepath.Join(d, "missing.json"), notObject} {
		config(file)
		if got := l.withRoleFlags(slices.Clone(args), "x-master"); !slices.Equal(got, append([]string{"--append-system-prompt", "Ты x-master."}, args...)) {
			t.Errorf("%s — подъём без файла роли: %q", file, got)
		}
	}
	text := strings.Join(readLines(t, journalFile), "\n")
	for _, s := range []string{"свой --settings в аргументах — файл роли " + good + " не добавляю",
		"missing.json: no such file or directory — поднимаю без файла настроек роли", "list.json: не объект JSON"} {
		if !strings.Contains(text, s) {
			t.Errorf("в журнале нет %q:\n%s", s, text)
		}
	}
}

// Расхождение файла настроек живого claude с положенным по роли: --settings из /proc/<pid>/cmdline (обе формы, пути
// после Clean) против файла роли по папке. Судить не о чем — роль без settings, свой --settings, положенный файл не
// читается; cmdline не прочиталась — ошибка.
func TestStaleSettings(t *testing.T) {
	d := t.TempDir()
	good, broken := filepath.Join(d, "role.json"), filepath.Join(d, "broken.json")
	write(t, good, `{"permissions":{"deny":["Artifact"]}}`)
	write(t, broken, `{"permissions":`)
	proc := filepath.Join(d, "proc")
	cmdline := func(args ...string) {
		write(t, filepath.Join(proc, "7", "cmdline"), strings.Join(append([]string{"claude"}, args...), "\x00")+"\x00")
	}
	cfg := config{Roles: []role{{Names: []string{"x-master"}, Settings: []roleSettings{{Dirs: []string{d}, File: good}}},
		{Names: []string{"y-master"}}}}
	l := launcher{name: "x-master", dir: filepath.Join(d, "proj")}
	l.registry.ProcRoot = proc
	for _, c := range []struct {
		running []string
		want    string
	}{
		{nil, "файл настроек роли: нет → " + good},
		{[]string{"--settings", "/other.json", "-n", "x"}, "файл настроек роли: /other.json → " + good},
		{[]string{"--settings", good}, ""},
		{[]string{"--settings=" + d + "/./role.json"}, ""},
		{[]string{"--settings", d + "//role.json"}, ""},
		{[]string{"--settings", "/other.json", "--settings", good}, ""}, // Claude Code берёт последний
		{[]string{"--settings=/other.json", "--settings=" + good}, ""},
		{[]string{"--settings=" + good, "--settings=/other.json"}, "файл настроек роли: /other.json → " + good},
	} {
		cmdline(c.running...)
		if got, err := l.staleSettings(cfg, 7, nil); err != nil || got != c.want {
			t.Errorf("claude %q: %q, %v; want %q", c.running, got, err, c.want)
		}
	}
	cmdline()
	if got, err := l.staleSettings(cfg, 7, []string{"--settings=/own.json"}); err != nil || got != "" {
		t.Errorf("свой --settings — не судить: %q, %v", got, err)
	}
	if got, err := (launcher{name: "y-master", registry: l.registry}).staleSettings(cfg, 7, nil); err != nil || got != "" {
		t.Errorf("роль без settings — не судить: %q, %v", got, err)
	}
	if got, err := (launcher{name: "x-master", dir: "/elsewhere", registry: l.registry}).staleSettings(cfg, 7, nil); err != nil || got != "" {
		t.Errorf("папке файл не положен, у claude его нет — совпадает: %q, %v", got, err)
	}
	cmdline("--settings", good)
	if got, err := (launcher{name: "y-master", registry: l.registry}).staleSettings(cfg, 7, nil); err != nil || got != "" {
		t.Errorf("роль без settings, у claude файл остался — не судить: %q, %v", got, err)
	}
	if got, err := (launcher{name: "x-master", dir: "/elsewhere", registry: l.registry}).staleSettings(cfg, 7, nil); err != nil ||
		got != "файл настроек роли: "+good+" → нет" {
		t.Errorf("файл есть, а папке не положен: %q, %v", got, err)
	}
	cfg.Roles[0].Settings[0].File = broken
	cmdline()
	if got, err := l.staleSettings(cfg, 7, nil); err != nil || got != "" {
		t.Errorf("положенный файл битый (могут дописывать) — не судить: %q, %v", got, err)
	}
	cfg.Roles[0].Settings[0].File = good
	if _, err := l.staleSettings(cfg, 8, nil); err == nil {
		t.Error("cmdline не прочиталась — ошибка")
	}

	// staleAsk: ошибка сверки — не судить и строка в журнал один раз; то же расхождение, ради которого перезапускали, —
	// не просить (строка один раз); другое — просить.
	journalFile := filepath.Join(d, "restart.log")
	cfg.Restart.Journal = journalFile
	key := ""
	for range 2 {
		var got string
		if got, key = l.staleAsk(cfg, 8, nil, "", key); got != "" {
			t.Errorf("ошибка сверки — не судить: %q", got)
		}
	}
	cmdline()
	want := "файл настроек роли: нет → " + good
	for range 2 {
		var got string
		if got, key = l.staleAsk(cfg, 7, nil, want, key); got != "" {
			t.Errorf("то же расхождение после перезапуска ради него — не просить: %q", got)
		}
	}
	if got, _ := l.staleAsk(cfg, 7, nil, "файл настроек роли: нет → /old.json", key); got != want {
		t.Errorf("другое расхождение — просить: %q", got)
	}
	text := strings.Join(readLines(t, journalFile), "\n")
	for _, s := range []string{"— о файле настроек роли не сужу", "и после перезапуска ради него — больше не прошу"} {
		if n := strings.Count(text, s); n != 1 {
			t.Errorf("%q в журнале %d раз, want 1:\n%s", s, n, text)
		}
	}
}

// Перезапуск ради файла настроек роли целиком: у живого claude --settings нет, роль его кладёт — cl спрашивает aguard
// с stale, по «да» поднимает --resume уже с --settings. Новый процесс снова расходится так же: cl передаёт stale
// между запусками, подавляет повторный запрос и пишет об этом один раз.
func TestSuperviseStaleSettings(t *testing.T) {
	w := newWorld(t)
	d := w.dir
	settings := filepath.Join(d, "role.json")
	write(t, settings, `{"permissions":{"deny":["Artifact"]}}`)
	journalFile := filepath.Join(d, "restart.log")
	write(t, filepath.Join(d, "config.json"), `{"restart":{"mode":"act","check_seconds":10,`+
		`"journal":"`+journalFile+`","resume_dir":"`+filepath.Join(d, "restart")+`"},`+
		`"roles":[{"names":["x-*"],"settings":[{"dirs":["`+d+`"],"file":"`+settings+`"}]}]}`)
	run := fakeTool(t, filepath.Join(d, "bin"), "systemd-run", "D='"+d+"'\n"+
		`if [ -e "$D/run2" ]; then printf '%s\n' "$@" > "$D/run3"; exit 9; fi
if [ -e "$D/run1" ]; then
  printf '%s\n' "$@" > "$D/run2"
  exec sh -c 'i=0; while ! grep -q "больше не прошу" "$1/restart.log" 2>/dev/null && [ ! -e "$1/run3" ] && [ "$i" -lt 3000 ]; do sleep 0.01; i=$((i+1)); done' sh "$D"
fi
printf '%s\n' "$@" > "$D/run1"
exec sh -c 'i=0; while [ ! -e "$1/run2" ] && [ "$i" -lt 500 ]; do sleep 0.01; i=$((i+1)); done' sh "$D"`) // третий запуск — петля: cl выходит с кодом 9, тест не висит
	t.Cleanup(func() { signal.Reset(syscall.SIGINT, syscall.SIGQUIT, syscall.SIGTERM, syscall.SIGHUP) })
	var mu sync.Mutex
	stalePids := map[int]string{}
	asked := map[int]bool{}
	socket := fakeAguardFunc(t, func(req restart.Request) string {
		mu.Lock()
		defer mu.Unlock()
		asked[req.Pid] = true
		if req.Stale == "" {
			return `{"v":1,"fresh":true,"key":"false,true","session_id":"s1","name":"x-master","running":"2.1.319","installed":"2.1.319"}`
		}
		stalePids[req.Pid] = req.Stale
		return `{"v":1,"restart":true,"args_stale":true,"key":"true,false,stale","session_id":"s1","name":"x-master",` +
			`"running":"2.1.319","installed":"2.1.319","stale":` + strconv.Quote(req.Stale) + `}`
	})
	l := launcher{systemdRun: run, claude: w.claude, home: d, configFile: filepath.Join(d, "config.json"), name: "x-master",
		dir: filepath.Join(d, "proj"), aguard: socket, check: testCheck}
	l.registry.ProcRoot = "/proc"

	if code := l.supervise(append(sessionFlags(d), "-n", "x-master"), nil); code != 0 {
		t.Errorf("код выхода cl = %d, want 0 (второй запуск вышел сам)", code)
	}
	journalText := strings.Join(readLines(t, journalFile), "\n")
	if _, err := os.Stat(filepath.Join(d, "run2")); err != nil {
		t.Fatalf("подъёма нет: %v; журнал:\n%s", err, journalText)
	}
	if got := readLines(t, filepath.Join(d, "run2")); !slices.Contains(got, settings) || !slices.Contains(got, "--resume") {
		t.Fatalf("подъём без --settings или без --resume: %q; журнал:\n%s", got, journalText)
	}
	mu.Lock()
	defer mu.Unlock()
	if _, err := os.Stat(filepath.Join(d, "run3")); err == nil {
		t.Errorf("третий запуск — петля перезапусков; журнал:\n%s", journalText)
	}
	if n := strings.Count(journalText, "больше не прошу"); n != 1 {
		t.Errorf("строка подавления повтора %d раз, want 1:\n%s", n, journalText)
	}
	if len(stalePids) != 1 || len(asked) != 2 {
		t.Errorf("stale — только у первого процесса из двух: stale %v, спрошены %v", stalePids, asked)
	}
	for _, s := range stalePids {
		if s != "файл настроек роли: нет → "+settings {
			t.Errorf("stale %q", s)
		}
	}
	for _, want := range []string{"2.1.319→2.1.319, файл настроек роли: нет → " + settings + " act: перезапускаю",
		"файл настроек роли: нет → " + settings + " и после перезапуска ради него — больше не прошу"} {
		if !strings.Contains(journalText, want) {
			t.Errorf("в журнале нет %q:\n%s", want, journalText)
		}
	}
}
