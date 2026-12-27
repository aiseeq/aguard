package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/cpuwatch"
)

// strayApp — машина pc с одним процессом без родителя в проекте graft; ноут без них; лид есть, мастера graft — по live.
func strayApp(t *testing.T) (*app, *strings.Builder, *cpuwatch.Config) {
	t.Helper()
	dir := t.TempDir()
	logs := &strings.Builder{}
	a := &app{home: dir, stateDir: filepath.Join(dir, "state"), uid: 1000, log: slog.New(slog.NewTextHandler(logs, nil))}
	if err := os.MkdirAll(a.dir("cpu"), 0o700); err != nil {
		t.Fatal(err)
	}
	liveLead(t, a)
	a.strayRead = func(_ context.Context, h *cpuHost) ([]byte, error) {
		if h.ssh == "" {
			return []byte("##procs\n##strays\n##end\n"), nil
		}
		cwd := filepath.Join(a.home, "git", "graft")
		return []byte("##procs\n 7 1 7200 3600 bash\n##strays\n7\t555\t/user.slice/user-1000.slice/session-1.scope\t" + cwd + "\t\t\tbash -c x\t\t\n##end\n"), nil
	}
	cfg := cpuwatch.Default(dir)
	cfg.Mode, cfg.Lead = cpuwatch.ModeLog, "lead"
	if err := cfg.Validate(dir); err != nil {
		t.Fatal(err)
	}
	return a, logs, &cfg
}

func strayPass(a *app, cfg *cpuwatch.Config) {
	for _, h := range a.cpuHosts(cfg) {
		h.strayAt = time.Time{} // срок между проходами проверяется отдельно
	}
	a.strayRound(context.Background(), cfg, a.cpuResolver(cfg))
}

// Письмо один раз: мастера нет — лиду с его именем; рестарт демона (новое окно, отметка с диска) не повторяет.
func TestStrayLetterOnceAcrossRestart(t *testing.T) {
	a, logs, cfg := strayApp(t)
	strayPass(a, cfg)
	strayPass(a, cfg)
	a.cpu = nil // рестарт демона
	strayPass(a, cfg)
	out := logs.String()
	if n := strings.Count(out, "написал бы"); n != 1 {
		t.Fatalf("писем %d, журнал:\n%s", n, out)
	}
	for _, want := range []string{"session=lead", "graft-master нет в сессиях", "pid 7 bash", "cwd " + filepath.Join(a.home, "git", "graft"), "Ничего не снимаю"} {
		if !strings.Contains(out, want) {
			t.Fatalf("нет %q:\n%s", want, out)
		}
	}
}

// graft cancel видит только свою машину: одинаковый запуск graft на ноуте и на PC — подсказка лишь в письме о ноуте.
func TestStrayLetterGraftCancelLocalOnly(t *testing.T) {
	a, logs, cfg := strayApp(t)
	a.strayRead = func(_ context.Context, h *cpuHost) ([]byte, error) {
		pid := "7"
		if h.ssh == "" {
			pid = "8"
		}
		return []byte("##procs\n " + pid + " 1 7200 3600 graft\n##strays\n" + pid +
			"\t555\t/user.slice/user-1000.slice/session-1.scope\t" + filepath.Join(a.home, "git", "graft") + "\t\t\tgraft gate\t\t\n##end\n"), nil
	}
	strayPass(a, cfg)
	out := logs.String()
	if !strings.Contains(out, "pid 7 graft") || !strings.Contains(out, "graft cancel 8") || strings.Contains(out, "graft cancel 7") {
		t.Fatalf("%s", out)
	}
}

// Срок между проходами: второй проход сразу — замера нет.
func TestStrayEveryRespected(t *testing.T) {
	a, _, cfg := strayApp(t)
	reads := 0
	inner := a.strayRead
	a.strayRead = func(ctx context.Context, h *cpuHost) ([]byte, error) {
		reads++
		return inner(ctx, h)
	}
	r := a.cpuResolver(cfg)
	a.strayRound(context.Background(), cfg, r)
	a.strayRound(context.Background(), cfg, r)
	if reads != 2 { // ноут и pc, по разу
		t.Fatalf("замеров %d", reads)
	}
}

// Повтор через repeat, снятый забывается: появится снова — новое письмо, а не повтор.
func TestStrayRepeatAndForget(t *testing.T) {
	a, logs, cfg := strayApp(t)
	strayPass(a, cfg)
	path := filepath.Join(a.dir("cpu"), "strays.json")
	st, err := cpuwatch.LoadStrayState(path)
	if err != nil {
		t.Fatal(err)
	}
	for k := range st.Told {
		st.Told[k] = time.Now().Add(-cfg.Strays.Repeat.D() - time.Minute)
	}
	if err := st.Save(path); err != nil {
		t.Fatal(err)
	}
	strayPass(a, cfg)
	if !strings.Contains(logs.String(), "пишу повторно") {
		t.Fatalf("повтора нет:\n%s", logs.String())
	}
	inner := a.strayRead
	a.strayRead = func(context.Context, *cpuHost) ([]byte, error) { return []byte("##procs\n##strays\n##end\n"), nil }
	strayPass(a, cfg)
	if st, err = cpuwatch.LoadStrayState(path); err != nil || len(st.Told) != 0 {
		t.Fatalf("отметка не снята: %+v, %v", st, err)
	}
	a.strayRead = inner
	before := strings.Count(logs.String(), "пишу повторно")
	strayPass(a, cfg)
	if strings.Count(logs.String(), "пишу повторно") != before {
		t.Fatalf("после снятия — повтор:\n%s", logs.String())
	}
}

// Письмо не ушло: отметки нет, следующий проход пробует снова. Адресат — живой мастер: письмо ему, лиду не копия.
func TestStrayUnsentRetried(t *testing.T) {
	a, logs, cfg := strayApp(t)
	cfg.Mode = cpuwatch.ModeAlert
	cfg.Lead = "нет такого"
	strayPass(a, cfg)
	strayPass(a, cfg)
	if n := strings.Count(logs.String(), "письмо о перегрузке"); n != 2 {
		t.Fatalf("попыток %d, журнал:\n%s", n, logs.String())
	}
	st, err := cpuwatch.LoadStrayState(filepath.Join(a.dir("cpu"), "strays.json"))
	if err != nil || len(st.Told) != 0 {
		t.Fatalf("%+v, %v", st, err)
	}
}

// Сбой замера одной машины: другой идёт, отметки упавшей не теряются, о сбое — одна строка журнала.
func TestStrayHostFailureIsolated(t *testing.T) {
	a, logs, cfg := strayApp(t)
	strayPass(a, cfg)
	path := filepath.Join(a.dir("cpu"), "strays.json")
	a.strayRead = func(_ context.Context, h *cpuHost) ([]byte, error) {
		if h.ssh != "" {
			return nil, errors.New("ssh упал")
		}
		return []byte("##procs\n##strays\n##end\n"), nil
	}
	for range 2 {
		strayPass(a, cfg)
	}
	if n := strings.Count(logs.String(), "замер не удался"); n != 1 {
		t.Fatalf("строк о сбое %d:\n%s", n, logs.String())
	}
	st, err := cpuwatch.LoadStrayState(path)
	if err != nil || len(st.Told) != 1 {
		t.Fatalf("отметка при сбое ssh: %+v, %v", st, err)
	}
}

func TestStrayAddress(t *testing.T) {
	a, _, _ := strayApp(t)
	alive, err := a.reg.Alive()
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ master, to, absent string }{{"", "lead", ""}, {"lead", "lead", ""}, {"нет-master", "lead", "нет-master"}} {
		to, absent := strayAddress(c.master, "lead", alive)
		if to != c.to || absent != c.absent {
			t.Errorf("%s: %s %s", fmt.Sprint(c), to, absent)
		}
	}
}

// Рестарт демона: первый проход не знает занятости другого scope, но процесс жив — отметка остаётся, нового письма нет.
// Спокойный процесс тоже держит отметку: иначе дерево, занятое рывками, писало бы каждые 30 мин, а не раз в repeat.
func TestStrayRestartKeepsLiveMark(t *testing.T) {
	a, logs, cfg := strayApp(t)
	const other = "##procs\n 7 1 7200 3600 bash\n##strays\n7\t555\t/user.slice/user-1000.slice/user@1000.service/app.slice/run-r1.scope\t/home/u/git/graft\t\t\tbash -c x\t\t\n##end\n"
	a.strayRead = func(_ context.Context, h *cpuHost) ([]byte, error) {
		if h.ssh == "" {
			return []byte("##procs\n##strays\n##end\n"), nil
		}
		return []byte(other), nil
	}
	path := filepath.Join(a.dir("cpu"), "strays.json")
	told := time.Now().Add(-time.Minute).Round(0)
	st := cpuwatch.StrayState{Told: map[string]time.Time{"pc:7:555": told}}
	if err := st.Save(path); err != nil {
		t.Fatal(err)
	}
	strayPass(a, cfg)
	got, err := cpuwatch.LoadStrayState(path)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Told["pc:7:555"].Equal(told) {
		t.Fatalf("отметка живого процесса снята: %+v", got)
	}
	if strings.Contains(logs.String(), "написал") {
		t.Fatalf("письмо после рестарта:\n%s", logs.String())
	}
}

// Повтор живому мастеру: письмо ему и копия лиду.
func TestStrayRepeatCopiesLead(t *testing.T) {
	a, logs, cfg := strayApp(t)
	ents, err := os.ReadDir(a.reg.Dir)
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(a.reg.Dir, ents[0].Name())
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(p, []byte(strings.Replace(string(b), `"lead"`, `"graft-master"`, 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	h := a.cpuHosts(cfg)[1]
	now := time.Now()
	s := cpuwatch.Stray{Detail: cpuwatch.Detail{Pid: 7, Start: 555, Cwd: filepath.Join(a.home, "git", "graft")}}
	st := cpuwatch.StrayState{Told: map[string]time.Time{s.Key(h.win.Name): now.Add(-7 * time.Hour)}}
	a.strayLetters(cfg, a.cpuResolver(cfg), h, []cpuwatch.Stray{s}, &st, now)
	if !strings.Contains(logs.String(), "session=graft-master") || !strings.Contains(logs.String(), "session=lead") {
		t.Fatalf("нет мастера или копии лиду:\n%s", logs.String())
	}
}
