package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/disk"
	"github.com/aiseeq/akit/proc"
	"github.com/aiseeq/akit/session"
)

// liveNamed — живые сессии с сокетами: первая — pid теста, вторая — его родителя (реестр — по файлу на pid).
func liveNamed(t *testing.T, a *app, names ...string) map[string]<-chan string {
	t.Helper()
	a.reg = session.Registry{Dir: filepath.Join(t.TempDir(), "sessions"), ProcRoot: "/proc"}
	if err := os.MkdirAll(a.reg.Dir, 0o700); err != nil {
		t.Fatal(err)
	}
	out := map[string]<-chan string{}
	for i, name := range names {
		pid := []int{os.Getpid(), os.Getppid()}[i]
		st, err := proc.ReadStat("/proc", pid)
		if err != nil {
			t.Fatal(err)
		}
		sock := fmt.Sprintf("@aguard-test-%s-%d-%d", name, pid, time.Now().UnixNano())
		ln, err := net.Listen("unix", sock)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = ln.Close() })
		info, err := json.Marshal(session.Info{Pid: pid, ProcStart: st.Start, Name: name, SocketPath: sock})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(a.reg.Dir, strconv.Itoa(pid)+".json"), info, 0o600); err != nil {
			t.Fatal(err)
		}
		got := make(chan string, 32)
		go func() {
			for {
				conn, err := ln.Accept()
				if err != nil {
					return
				}
				b, _ := io.ReadAll(conn)
				got <- string(b)
				_ = conn.Close()
			}
		}()
		out[name] = got
	}
	return out
}

func diskRouteApp(t *testing.T) (*app, *bytes.Buffer) {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir()) // нет тихого режима
	a, _ := testIOApp(t)
	var logged bytes.Buffer
	a.log = slog.New(slog.NewTextHandler(&logged, nil))
	if err := os.MkdirAll(a.dir("disk"), 0o700); err != nil {
		t.Fatal(err)
	}
	return a, &logged
}

func alertDiskConfig() disk.Config {
	cfg := disk.Default()
	cfg.Lead, cfg.Mode, cfg.FreeTell = "lead", disk.ModeAlert, []string{"git-admin"}
	return cfg
}

func TestDiskFreeRecipientPicksFirstLiveOrLead(t *testing.T) {
	t.Run("first live in configured order", func(t *testing.T) {
		a, _ := diskRouteApp(t)
		liveNamed(t, a, "lead", "git-admin")
		cfg := alertDiskConfig()
		cfg.FreeTell = []string{"offline", "git-admin"}
		to, reason := a.diskFreeRecipient(&cfg)
		if to != "git-admin" || reason != "" {
			t.Fatalf("получатель %q, причина %q", to, reason)
		}
	})
	t.Run("all offline", func(t *testing.T) {
		a, _ := diskRouteApp(t)
		liveNamed(t, a, "lead")
		cfg := alertDiskConfig()
		to, reason := a.diskFreeRecipient(&cfg)
		if to != "lead" || reason != "git-admin" {
			t.Fatalf("получатель %q, причина %q", to, reason)
		}
	})
	t.Run("empty list", func(t *testing.T) {
		a, _ := diskRouteApp(t)
		liveNamed(t, a, "lead")
		cfg := alertDiskConfig()
		cfg.FreeTell = nil
		to, reason := a.diskFreeRecipient(&cfg)
		if to != "lead" || reason != "" {
			t.Fatalf("получатель %q, причина %q", to, reason)
		}
	})
}

func TestDiskFreeFailedFreeTellFallsBackToLead(t *testing.T) {
	a, _ := diskRouteApp(t)
	got := liveNamed(t, a, "lead", "git-admin")
	deadSocket(t, a, "git-admin")
	cfg := alertDiskConfig()
	if !a.diskFreeLetter(&cfg, true, "free", "disk.low_free", "test", 100<<30) {
		t.Fatal("письмо лиду после ошибки git-admin не подтверждено")
	}
	if m := letter(t, got["lead"], "лиду после сбоя git-admin"); !strings.Contains(m, "test") {
		t.Fatalf("письмо лиду: %q", m)
	}
	noLetter(t, got["git-admin"], "неработающему сокету git-admin")
}

func TestDiskFreeRegistryErrorWarnsOnce(t *testing.T) {
	a, logged := diskRouteApp(t)
	regDir := filepath.Join(t.TempDir(), "registry-file")
	if err := os.WriteFile(regDir, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	a.reg = session.Registry{Dir: regDir, ProcRoot: "/proc"}
	cfg := alertDiskConfig()
	cfg.FreeTell = []string{"lead"}
	if a.diskFreeLetter(&cfg, true, "free", "disk.low_free", "test", 100<<30) {
		t.Fatal("письмо неожиданно доставлено без реестра")
	}
	warnings := 0
	for line := range strings.SplitSeq(logged.String(), "\n") {
		if strings.Contains(line, "level=WARN") && strings.Contains(line, "реестр сессий") {
			warnings++
		}
	}
	if got := warnings; got != 1 {
		t.Fatalf("предупреждений об ошибке реестра: %d, журнал:\n%s", got, logged.String())
	}
}

func TestDiskFreeOfflineFreeTellSendsOnlyToLead(t *testing.T) {
	a, _ := diskRouteApp(t)
	got := liveNamed(t, a, "lead")
	alive, err := a.reg.Alive()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := alive["git-admin"]; ok {
		t.Fatal("git-admin неожиданно остался в реестре")
	}
	cfg := alertDiskConfig()
	if err := a.diskFree(&cfg, &disk.State{}, time.Now(), 100<<30); err != nil {
		t.Fatal(err)
	}
	letter(t, got["lead"], "единственное письмо лиду при недоступном git-admin")
	noLetter(t, got["lead"], "повторное письмо лиду в том же проходе")
}

func TestDiskFreeAndForecastFailedDeliveryRetryAfterFreeRetry(t *testing.T) {
	t.Run("free", func(t *testing.T) {
		a, _ := diskRouteApp(t)
		liveNamed(t, a, "lead", "git-admin")
		deadSocket(t, a, "lead")
		deadSocket(t, a, "git-admin")
		cfg := alertDiskConfig()
		now := time.Now()
		if err := a.diskFree(&cfg, &disk.State{}, now, 100<<30); err != nil {
			t.Fatal(err)
		}
		told, err := disk.LoadFreeTold(filepath.Join(a.dir("disk"), "free.json"))
		if err != nil {
			t.Fatal(err)
		}
		if len(told) != 1 || !told["low_free"].Equal(now.Add(time.Hour)) {
			t.Fatalf("отметка после двух неудачных отправок: %v", told)
		}
	})
	t.Run("forecast", func(t *testing.T) {
		a, _ := diskRouteApp(t)
		liveNamed(t, a, "lead", "git-admin")
		deadSocket(t, a, "lead")
		deadSocket(t, a, "git-admin")
		cfg := alertDiskConfig()
		now := time.Now()
		path := forecastSeries(t, a, now)
		if err := a.diskForecast(&cfg, now, 260<<30); err != nil {
			t.Fatal(err)
		}
		st, err := disk.LoadForecast(path)
		if err != nil {
			t.Fatal(err)
		}
		if len(st.Told) != 1 || !st.Told["low_free"].Equal(now.Add(time.Hour)) {
			t.Fatalf("отметка после двух неудачных отправок: %v", st.Told)
		}
	})
}

func letter(t *testing.T, ch <-chan string, who string) string {
	t.Helper()
	select {
	case m := <-ch:
		return m
	case <-time.After(5 * time.Second):
		t.Fatalf("письма %s нет", who)
	}
	return ""
}

func noLetter(t *testing.T, ch <-chan string, who string) {
	t.Helper()
	select {
	case m := <-ch:
		t.Fatalf("лишнее письмо %s: %s", who, m)
	case <-time.After(100 * time.Millisecond):
	}
}

// Приёмка (1) тикета и сценарий 2: запись выросла на 12 ГБ за 23 мин, хозяин жив — письмо ему (режим alert); через
// 10 мин ещё +100 ГБ, свободно 151 ГБ — второе письмо, несмотря на паузу пары, с нынешним остатком.
func TestDiskRouteFastLetterToLiveOwner(t *testing.T) {
	a, _ := diskRouteApp(t)
	got := liveNamed(t, a, "life-master", "lead")
	cfg := alertDiskConfig()
	st := &disk.State{}
	t0 := time.Now()
	p := filepath.Join(a.home, ".cache/claude-tmp/claude-1000/-home-u-git-life/8e689919")
	r := disk.Record{At: t0, Kind: disk.KindFast, Path: p, Bytes: 20 << 30, Delta: 12 << 30, Since: t0.Add(-23 * time.Minute),
		Owner: "life-master", Why: "session", Free: 250 << 30}
	if err := a.diskRoute(t.Context(), &cfg, st, []disk.Record{r}, t0); err != nil {
		t.Fatal(err)
	}
	if m := letter(t, got["life-master"], "хозяину"); !strings.Contains(m, "~/.cache/claude-tmp/claude-1000/-home-u-git-life/8e689919: +12 ГБ") {
		t.Fatalf("письмо хозяину: %s", m)
	}
	noLetter(t, got["lead"], "лиду")
	r.At, r.Bytes, r.Delta, r.Since, r.Free = t0.Add(10*time.Minute), 120<<30, 100<<30, t0, 151<<30
	if err := a.diskRoute(t.Context(), &cfg, st, []disk.Record{r}, r.At); err != nil {
		t.Fatal(err)
	}
	if m := letter(t, got["life-master"], "хозяину второе"); !strings.Contains(m, "свободно 151 ГБ") {
		t.Fatalf("второе письмо: %s", m)
	}
	r.At, r.Bytes, r.Delta, r.Free = t0.Add(20*time.Minute), 123<<30, 3<<30, 149<<30
	if err := a.diskRoute(t.Context(), &cfg, st, []disk.Record{r}, r.At); err != nil {
		t.Fatal(err)
	}
	noLetter(t, got["life-master"], "в паузе при малом росте")
}

// Сценарий 3 и хозяин не в сети: убыль без виновной записи — лиду, без выдуманной записи; хозяина нет среди живых —
// лиду с его именем; mode = log — ни одного письма, только журнал «написал бы».
func TestDiskRouteLeadLettersAndLogMode(t *testing.T) {
	a, logged := diskRouteApp(t)
	got := liveNamed(t, a, "lead")
	cfg := alertDiskConfig()
	st := &disk.State{}
	now := time.Now()
	recs := []disk.Record{
		{At: now, Kind: disk.KindFast, Delta: 6 << 30, Since: now.Add(-10 * time.Minute), Owner: "lead", Why: "lead", Free: 174 << 30},
		{At: now, Kind: disk.KindFast, Path: "/x/w", Bytes: 9 << 30, Delta: 6 << 30, Since: now.Add(-10 * time.Minute), Owner: "life-master", Free: 174 << 30},
	}
	if err := a.diskRoute(t.Context(), &cfg, st, recs, now); err != nil {
		t.Fatal(err)
	}
	first, second := letter(t, got["lead"], "лиду"), letter(t, got["lead"], "лиду о хозяине")
	if !strings.Contains(first, "убыло на 6.0 ГБ") || !strings.Contains(first, "виновника обход не нашёл") || strings.Contains(first, "\n- ") {
		t.Fatalf("письмо без виновника: %s", first)
	}
	if !strings.Contains(second, "Хозяин life-master не в сети — пишу лиду") || !strings.Contains(second, "/x/w: +6.0 ГБ") {
		t.Fatalf("письмо о хозяине не в сети: %s", second)
	}
	cfg.Mode = disk.ModeLog
	if err := a.diskRoute(t.Context(), &cfg, &disk.State{}, recs, now); err != nil {
		t.Fatal(err)
	}
	noLetter(t, got["lead"], "в режиме log")
	if !strings.Contains(logged.String(), "написал бы") {
		t.Fatalf("журнал log:\n%s", logged.String())
	}
}

// Сценарий 4: 20 stale одного хозяина в одном обходе — один тикет со всеми 20; при открытом тикете — одна заметка со
// всеми 20; до конца суток новые находки класса тикета не дают.
func TestDiskRouteStaleOneTicket(t *testing.T) {
	a, _ := diskRouteApp(t)
	proj := filepath.Join(a.home, "git", "dream")
	if err := os.MkdirAll(proj, 0o700); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	var recs []disk.Record
	for i := range 20 {
		recs = append(recs, disk.Record{At: now, Kind: disk.KindStale, Path: filepath.Join(a.home, ".cache", fmt.Sprintf("s%02d", i)),
			Bytes: 2 << 30, Since: now.Add(-72 * time.Hour), Owner: "dream-master", Why: "names"})
	}
	for _, tc := range []struct{ ls, want string }{
		{`[]`, proj + "|new disk-stale --prio MED"},
		{`[{"slug":"disk-stale","status":"открыт"}]`, proj + "|note disk-stale aguard disk: ещё 20:"},
	} {
		if err := os.Remove(filepath.Join(a.dir("disk"), "tickets.json")); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		cfg := alertDiskConfig()
		var calls string
		cfg.Tk, calls = fakeTk(t, t.TempDir(), tc.ls)
		if err := a.diskRoute(t.Context(), &cfg, &disk.State{}, recs, now); err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(calls)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Count(string(b), proj+"|") != 1 || !strings.Contains(string(b), tc.want) {
			t.Fatalf("вызовы tk:\n%s\nждал один с %q", b, tc.want)
		}
		for i := range 20 {
			if !strings.Contains(string(b), fmt.Sprintf("~/.cache/s%02d (2.0 ГБ) не менялась с", i)) {
				t.Fatalf("нет s%02d:\n%s", i, b)
			}
		}
		more := []disk.Record{{At: now, Kind: disk.KindStale, Path: "/x/s99", Bytes: 2 << 30, Owner: "dream-master"}}
		if err := a.diskRoute(t.Context(), &cfg, &disk.State{}, more, now.Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
		if b2, _ := os.ReadFile(calls); string(b2) != string(b) {
			t.Fatalf("второй тикет за сутки:\n%s", b2)
		}
	}
}

// Сценарий 5: след 3 ГБ мёртвой сессии, проект не определён — тикет в задачах лида с путём и размером; хозяин — лид —
// тикет в его домашней папке.
func TestDiskRouteTraceNoProjectToLead(t *testing.T) {
	a, _ := diskRouteApp(t)
	cfg := alertDiskConfig()
	var calls string
	cfg.Tk, calls = fakeTk(t, t.TempDir(), `[]`)
	now := time.Now()
	path := filepath.Join(a.home, ".cache/claude-tmp/claude-1000/-tmp-gone/0b9b0f0e-1111-2222-3333-444455556666")
	tr := disk.Trace{Path: path, Class: disk.ClassScratchpad, Kind: disk.TraceLeft, Owner: "gone-master", Bytes: 3 << 30, Born: now.Add(-50 * time.Hour)}
	recs := []disk.Record{
		{At: now, Kind: disk.KindTrace, Path: path, Bytes: 3 << 30, Since: tr.Born, Owner: "gone-master", Why: "names", Trace: &tr},
		{At: now, Kind: disk.KindGrew, Path: filepath.Join(a.home, ".cache/go-build"), Bytes: 165 << 30, Delta: 44 << 30, Since: now.Add(-24 * time.Hour), Owner: "lead", Why: "lead"},
	}
	if err := a.diskRoute(t.Context(), &cfg, &disk.State{}, recs, now); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(calls)
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	if !strings.Contains(s, a.home+"|new disk-trace") || !strings.Contains(s, "тикет лиду: lead (за gone-master)") ||
		!strings.Contains(s, "~/.cache/claude-tmp/claude-1000/-tmp-gone/0b9b0f0e-1111-2222-3333-444455556666, 3.0 ГБ") {
		t.Fatalf("тикет следа лиду:\n%s", s)
	}
	if !strings.Contains(s, a.home+"|new disk-grew") || !strings.Contains(s, "~/.cache/go-build выросла на 44 ГБ") {
		t.Fatalf("тикет роста лиду:\n%s", s)
	}
}

// Сценарий 6: прогноз получает один адресат (живой free_tell), раз в сутки; строка журнала — только при смене вывода.
func TestDiskForecastLetterDailyAndLineOnChange(t *testing.T) {
	a, _ := diskRouteApp(t)
	got := liveNamed(t, a, "lead", "git-admin")
	cfg := alertDiskConfig()
	now := time.Now()
	st := &disk.ForecastState{Told: disk.FreeTold{}}
	for age := 6 * time.Hour; age > 0; age -= 5 * time.Minute {
		st.Series = append(st.Series, disk.Point{At: now.Add(-age), Bytes: int64((320 - 10*(6-age.Hours())) * (1 << 30))})
	}
	path := filepath.Join(a.dir("disk"), "forecast.json")
	if err := st.Save(path); err != nil {
		t.Fatal(err)
	}
	if err := a.diskForecast(&cfg, now, 260<<30); err != nil {
		t.Fatal(err)
	}
	if m := letter(t, got["git-admin"], "git-admin"); !strings.Contains(m, "~11 ч до 150 ГБ") {
		t.Fatalf("письмо git-admin: %s", m)
	}
	noLetter(t, got["lead"], "лиду при живом git-admin")
	if err := a.diskForecast(&cfg, now.Add(time.Minute), 260<<30-160<<20); err != nil {
		t.Fatal(err)
	}
	noLetter(t, got["lead"], "второе за сутки")
	var lines []string
	if _, err := disk.NewStore(a.dir("disk")).Read(now.Add(-time.Hour), func(r *disk.Record) {
		if r.Kind == disk.KindForecast {
			lines = append(lines, r.Text)
		}
	}); err != nil {
		t.Fatal(err)
	}
	if len(lines) != 1 || !strings.Contains(lines[0], "~11 ч до 150 ГБ") {
		t.Fatalf("строки прогноза: %q", lines)
	}
	// Убыль встала: вывод сменился — строка «прогноза нет».
	if err := a.diskForecast(&cfg, now.Add(2*time.Hour), 260<<30); err != nil {
		t.Fatal(err)
	}
	lines = nil
	if _, err := disk.NewStore(a.dir("disk")).Read(now.Add(-time.Hour), func(r *disk.Record) {
		if r.Kind == disk.KindForecast {
			lines = append(lines, r.Text)
		}
	}); err != nil {
		t.Fatal(err)
	}
	if len(lines) != 2 || !strings.HasPrefix(lines[1], "прогноза нет") {
		t.Fatalf("строки прогноза после остановки убыли: %q", lines)
	}
}

// mode = log: тикетов нет, в журнале «завёл бы» с классом и числом находок.
func TestDiskRouteLogModeTicketWould(t *testing.T) {
	a, logged := diskRouteApp(t)
	cfg := alertDiskConfig()
	cfg.Mode = disk.ModeLog
	var calls string
	cfg.Tk, calls = fakeTk(t, t.TempDir(), `[]`)
	now := time.Now()
	recs := []disk.Record{{At: now, Kind: disk.KindStale, Path: "/x/s", Bytes: 2 << 30, Owner: "lead", Why: "lead"}}
	if err := a.diskRoute(t.Context(), &cfg, &disk.State{}, recs, now); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(calls); !os.IsNotExist(err) {
		b, _ := os.ReadFile(calls)
		t.Fatalf("в режиме log tk вызван:\n%s", b)
	}
	if !strings.Contains(logged.String(), "aguard disk: завёл бы тикет") || !strings.Contains(logged.String(), "slug=disk-stale") {
		t.Fatalf("журнал:\n%s", logged.String())
	}
}

// deadSocket — сессия name в реестре жива по pid, но её сокет никто не слушает: письмо ей не уходит.
func deadSocket(t *testing.T, a *app, name string) {
	t.Helper()
	all, err := a.reg.List()
	if err != nil {
		t.Fatal(err)
	}
	for _, in := range all {
		if in.Name != name {
			continue
		}
		in.SocketPath = fmt.Sprintf("@aguard-test-dead-%s-%d", name, time.Now().UnixNano())
		b, err := json.Marshal(in)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(a.reg.Dir, strconv.Itoa(in.Pid)+".json"), b, 0o600); err != nil {
			t.Fatal(err)
		}
		return
	}
	t.Fatalf("сессии %s нет в реестре", name)
}

// Дефект 5 проверки 10.11: хозяин в сети по реестру, но письмо ему не ушло (сокет молчит) — то же письмо лиду с
// пометкой «хозяин не в сети»: срочное не теряется.
func TestDiskRouteFastOwnerSendFailsToLead(t *testing.T) {
	a, _ := diskRouteApp(t)
	got := liveNamed(t, a, "lead", "life-master")
	deadSocket(t, a, "life-master")
	cfg := alertDiskConfig()
	now := time.Now()
	r := disk.Record{At: now, Kind: disk.KindFast, Path: "/x/w", Bytes: 9 << 30, Delta: 6 << 30, Since: now.Add(-10 * time.Minute),
		Owner: "life-master", Why: "session", Free: 174 << 30}
	if err := a.diskRoute(t.Context(), &cfg, &disk.State{}, []disk.Record{r}, now); err != nil {
		t.Fatal(err)
	}
	if m := letter(t, got["lead"], "лиду после неудачи хозяину"); !strings.Contains(m, "Хозяин life-master не в сети — пишу лиду") ||
		!strings.Contains(m, "/x/w: +6.0 ГБ") {
		t.Fatalf("письмо лиду: %s", m)
	}
}

// Дефект 8: реестр сессий не читается — хозяин считается в сети, письмо адресовано ему (в log — «написал бы» ему, без
// пометки «не в сети»), а не сразу лиду.
func TestDiskRouteRegistryErrorOwnerAlive(t *testing.T) {
	a, logged := diskRouteApp(t)
	a.reg = session.Registry{Dir: filepath.Join(t.TempDir(), "sessions"), ProcRoot: "/proc"}
	if err := os.MkdirAll(a.reg.Dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(a.reg.Dir, "4242.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := a.reg.Alive(); err == nil {
		t.Fatal("реестр читается — тест не проверяет ошибку")
	}
	cfg := alertDiskConfig()
	cfg.Mode = disk.ModeLog
	now := time.Now()
	r := disk.Record{At: now, Kind: disk.KindFast, Path: "/x/w", Bytes: 9 << 30, Delta: 6 << 30, Since: now.Add(-10 * time.Minute),
		Owner: "life-master", Why: "session", Free: 174 << 30}
	if err := a.diskRoute(t.Context(), &cfg, &disk.State{}, []disk.Record{r}, now); err != nil {
		t.Fatal(err)
	}
	s := logged.String()
	if !strings.Contains(s, "написал бы\" session=life-master kind=fast") || strings.Contains(s, "не в сети") {
		t.Fatalf("журнал:\n%s", s)
	}
}

// Дефект 4: tk упал — находки не теряются: ждут в tickets.json, повтор не раньше часа, и через час тикет заводится с ними.
func TestDiskRouteTicketFailureRetries(t *testing.T) {
	a, _ := diskRouteApp(t)
	cfg := alertDiskConfig()
	dir := t.TempDir()
	broken := filepath.Join(dir, "tk-broken")
	if err := os.WriteFile(broken, []byte("#!/bin/sh\nexit 3\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	cfg.Tk = broken
	now := time.Now()
	recs := []disk.Record{{At: now, Kind: disk.KindStale, Path: filepath.Join(a.home, ".cache/s1"), Bytes: 2 << 30,
		Since: now.Add(-72 * time.Hour), Owner: "lead", Why: "lead"}}
	if err := a.diskRoute(t.Context(), &cfg, &disk.State{}, recs, now); err != nil {
		t.Fatal(err)
	}
	var calls string
	cfg.Tk, calls = fakeTk(t, t.TempDir(), `[]`)
	if err := a.diskRoute(t.Context(), &cfg, &disk.State{}, nil, now.Add(time.Hour-time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(calls); !os.IsNotExist(err) {
		b, _ := os.ReadFile(calls)
		t.Fatalf("повтор раньше часа:\n%s", b)
	}
	if err := a.diskRoute(t.Context(), &cfg, &disk.State{}, nil, now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(calls)
	if err != nil {
		t.Fatalf("через час после сбоя tk тикета нет: %v", err)
	}
	if !strings.Contains(string(b), a.home+"|new disk-stale") || !strings.Contains(string(b), "~/.cache/s1 (2.0 ГБ)") {
		t.Fatalf("тикет после сбоя tk:\n%s", b)
	}
}

// forecastSeries — ряд с убылью 10 ГБ/ч за 6 ч до now (сценарий 6): прогноз ~11 ч до free_min при 260 ГБ.
func forecastSeries(t *testing.T, a *app, now time.Time) string {
	t.Helper()
	st := &disk.ForecastState{Told: disk.FreeTold{}}
	for age := 6 * time.Hour; age > 0; age -= 5 * time.Minute {
		st.Series = append(st.Series, disk.Point{At: now.Add(-age), Bytes: int64((320 - 10*(6-age.Hours())) * (1 << 30))})
	}
	path := filepath.Join(a.dir("disk"), "forecast.json")
	if err := st.Save(path); err != nil {
		t.Fatal(err)
	}
	return path
}

// В mode=log выбирается тот же один живой адресат, но письмо остаётся только в журнале.
func TestDiskForecastLogModeNoLetter(t *testing.T) {
	a, logged := diskRouteApp(t)
	got := liveNamed(t, a, "lead", "git-admin")
	cfg := alertDiskConfig()
	cfg.Mode = disk.ModeLog
	now := time.Now()
	forecastSeries(t, a, now)
	if err := a.diskForecast(&cfg, now, 260<<30); err != nil {
		t.Fatal(err)
	}
	noLetter(t, got["lead"], "лиду в режиме log")
	noLetter(t, got["git-admin"], "git-admin в режиме log")
	if s := logged.String(); !strings.Contains(s, "написал бы\" session=git-admin kind=forecast") ||
		strings.Contains(s, "написал бы\" session=lead kind=forecast") {
		t.Fatalf("журнал:\n%s", s)
	}
}

// При отсутствии живого free_tell прогноз сразу идёт лиду и смена адресата не повторяет его в течение суток.
func TestDiskForecastOfflineRecipientUsesLeadOncePerDay(t *testing.T) {
	a, _ := diskRouteApp(t)
	got := liveNamed(t, a, "lead") // git-admin не в сети: письмо ему не уходит
	cfg := alertDiskConfig()
	now := time.Now()
	path := forecastSeries(t, a, now)
	told := func() disk.FreeTold {
		t.Helper()
		st, err := disk.LoadForecast(path)
		if err != nil {
			t.Fatal(err)
		}
		return st.Told
	}
	if err := a.diskForecast(&cfg, now, 260<<30); err != nil {
		t.Fatal(err)
	}
	letter(t, got["lead"], "лиду")
	if tl := told(); len(tl) != 1 || !tl["low_free"].Equal(now.Add(24*time.Hour)) {
		t.Fatalf("отметки: %v", tl)
	}
	// Через час прогноз остаётся ниже порога, но отметка не зависит от смены выбранного адресата.
	if err := a.diskForecast(&cfg, now.Add(30*time.Minute), 255<<30); err != nil {
		t.Fatal(err)
	}
	if err := a.diskForecast(&cfg, now.Add(time.Hour), 250<<30); err != nil {
		t.Fatal(err)
	}
	noLetter(t, got["lead"], "лиду раньше суток")
	if tl := told(); len(tl) != 1 || !tl["low_free"].Equal(now.Add(24*time.Hour)) {
		t.Fatalf("отметки через час: %v", tl)
	}
}

// Дефект 6: в письме прогноза — grew-находки журнала, а не stale и прочие.
func TestDiskForecastLetterGrewOnly(t *testing.T) {
	a, _ := diskRouteApp(t)
	got := liveNamed(t, a, "lead")
	cfg := alertDiskConfig()
	cfg.FreeTell = nil
	now := time.Now()
	forecastSeries(t, a, now)
	recs := []disk.Record{
		{At: now.Add(-2 * time.Hour), Kind: disk.KindGrew, Path: filepath.Join(a.home, ".cache/go-build"), Bytes: 165 << 30,
			Delta: 44 << 30, Since: now.Add(-26 * time.Hour), Owner: "lead"},
		{At: now.Add(-2 * time.Hour), Kind: disk.KindStale, Path: filepath.Join(a.home, ".cache/old-stale"), Bytes: 7 << 30,
			Since: now.Add(-96 * time.Hour), Owner: "lead"},
	}
	if err := disk.NewStore(a.dir("disk")).Append(recs); err != nil {
		t.Fatal(err)
	}
	if err := a.diskForecast(&cfg, now, 260<<30); err != nil {
		t.Fatal(err)
	}
	m := letter(t, got["lead"], "лиду")
	if !strings.Contains(m, "~/.cache/go-build выросла на 44 ГБ") || strings.Contains(m, "old-stale") {
		t.Fatalf("письмо прогноза: %s", m)
	}
}

// Общий исполнитель classTicket (io и disk): новый тикет — текстом через stdin (`--text -`); хозяин — лид — тикет в
// домашней папке без пометки «папка хозяина не найдена».
func TestClassTicketLeadHomeTextStdin(t *testing.T) {
	a, _ := diskRouteApp(t)
	tk, calls := fakeTk(t, t.TempDir(), `[]`)
	err := a.classTicket(t.Context(), classTicket{watcher: "disk", owner: "lead", lead: "lead", tk: tk, base: "disk-grew",
		title: "Рост", what: "disk-grew", count: 1, unit: "records", note: "заметка",
		text: func(prev, redirect string) string { return "ТЕКСТ prev=" + prev + " redirect=" + redirect + "\n" }})
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(calls)
	if err != nil {
		t.Fatal(err)
	}
	want := a.home + "|new disk-grew --prio MED --diff HUNT --by aguard --title Рост --text -\nТЕКСТ prev= redirect=\n"
	if string(b) != want {
		t.Fatalf("вызов tk:\n%s\nждал:\n%s", b, want)
	}
}

// Повтор класса после закрытия (disk-stale-repeat-after-close): запись, названная в закрытом тикете и не менявшаяся
// после закрытия, нового тикета не даёт; другая запись, изменение после закрытия и след с другим путём — новый тикет.
func TestDiskRouteRepeatAfterClose(t *testing.T) {
	now := time.Now()
	closed := now.Add(-48 * time.Hour).Truncate(time.Minute)
	for _, tc := range []struct {
		name string
		recs func(home string) []disk.Record
		want []string // в вызовах tk; nil — вызовов нет
		not  []string
		log  string // в журнале демона «находки старой серии»
	}{
		{"та же запись без изменений — без тикета", func(home string) []disk.Record {
			return []disk.Record{{At: now, Kind: disk.KindStale, Path: filepath.Join(home, ".cache", "s00"), Bytes: 2 << 30,
				Since: now.Add(-72 * time.Hour), Owner: "dream-master", Why: "names"}}
		}, nil, nil, "~/.cache/s00"},
		{"другая запись и изменённая после закрытия — новый тикет только с ними", func(home string) []disk.Record {
			return []disk.Record{
				{At: now, Kind: disk.KindStale, Path: filepath.Join(home, ".cache", "s00"), Bytes: 2 << 30, Since: now.Add(-72 * time.Hour), Owner: "dream-master"},
				{At: now, Kind: disk.KindStale, Path: filepath.Join(home, ".cache", "s0"), Bytes: 2 << 30, Since: now.Add(-72 * time.Hour), Owner: "dream-master"},
				{At: now, Kind: disk.KindStale, Path: filepath.Join(home, ".cache", "s01"), Bytes: 2 << 30, Since: closed, Owner: "dream-master"},
			}
		}, []string{"|new disk-stale-2", "Прежний тикет класса: disk-stale (закрыт)", "Находки (2):\n- ~/.cache/s0 (", "~/.cache/s01 (",
			"разобраны там, не находки (1):\n- ~/.cache/s00 ("}, nil, "~/.cache/s00"},
	} {
		a, _ := diskRouteApp(t)
		var logBuf bytes.Buffer
		a.log = slog.New(slog.NewTextHandler(&logBuf, nil))
		proj := filepath.Join(a.home, "git", "dream")
		if err := os.MkdirAll(filepath.Join(proj, "docs", "tasks"), 0o700); err != nil {
			t.Fatal(err)
		}
		at := closed.Format("2006-01-02 15:04")
		// Тикет назвал s00 и s01 строками What; s01 потом изменилась (Since — closed), s00 — нет.
		s00 := disk.Record{Kind: disk.KindStale, Path: filepath.Join(a.home, ".cache", "s00"), Bytes: 2 << 30, Since: now.Add(-72 * time.Hour)}
		s01 := s00
		s01.Path = filepath.Join(a.home, ".cache", "s01")
		body := "# Остатки временного\n\nСтатус: готово\n\naguard disk: …\n\nНаходки (2):\n- " + s00.What(a.home) + "\n- " + s01.What(a.home) +
			"\n\n## Журнал\n- " + at + " готово — dream-master: оставляем, довод\n"
		if err := os.WriteFile(filepath.Join(proj, "docs", "tasks", "stale.md"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg := alertDiskConfig()
		var calls string
		cfg.Tk, calls = fakeTk(t, t.TempDir(), `[{"slug":"disk-stale","status":"готово","path":"docs/tasks/stale.md"}]`)
		if err := a.diskRoute(t.Context(), &cfg, &disk.State{}, tc.recs(a.home), now); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(logBuf.String(), "находки старой серии") || !strings.Contains(logBuf.String(), tc.log) {
			t.Fatalf("%s: нет строки старой серии с %q:\n%s", tc.name, tc.log, logBuf.String())
		}
		assertTkCalls(t, tc.name, calls, tc.want, tc.not)
	}
}
