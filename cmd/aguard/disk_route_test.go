package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/config"
	"github.com/aiseeq/aguard/internal/disk"
	"github.com/aiseeq/aguard/internal/policy"
	"github.com/aiseeq/akit/v2/proc"
	"github.com/aiseeq/akit/v2/session"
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
	if err := a.diskFree(&cfg, &disk.State{}, time.Now(), 100<<30, "/home", "free.json", true, nil); err != nil {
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
		if err := a.diskFree(&cfg, &disk.State{}, now, 100<<30, "/home", "free.json", true, nil); err != nil {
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
		if err := a.diskForecast(&cfg, now, 260<<30, "/home", "forecast.json", nil); err != nil {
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
	if err := a.diskRoute(t.Context(), &cfg, st, []disk.Record{r}, t0, nil); err != nil {
		t.Fatal(err)
	}
	if m := letter(t, got["life-master"], "хозяину"); !strings.Contains(m, "~/.cache/claude-tmp/claude-1000/-home-u-git-life/8e689919: +12 ГБ") {
		t.Fatalf("письмо хозяину: %s", m)
	}
	noLetter(t, got["lead"], "лиду")
	r.At, r.Bytes, r.Delta, r.Since, r.Free = t0.Add(10*time.Minute), 120<<30, 100<<30, t0, 151<<30
	if err := a.diskRoute(t.Context(), &cfg, st, []disk.Record{r}, r.At, nil); err != nil {
		t.Fatal(err)
	}
	if m := letter(t, got["life-master"], "хозяину второе"); !strings.Contains(m, "свободно 151 ГБ") {
		t.Fatalf("второе письмо: %s", m)
	}
	r.At, r.Bytes, r.Delta, r.Free = t0.Add(20*time.Minute), 123<<30, 3<<30, 149<<30
	if err := a.diskRoute(t.Context(), &cfg, st, []disk.Record{r}, r.At, nil); err != nil {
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
	if err := a.diskRoute(t.Context(), &cfg, st, recs, now, nil); err != nil {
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
	if err := a.diskRoute(t.Context(), &cfg, &disk.State{}, recs, now, nil); err != nil {
		t.Fatal(err)
	}
	noLetter(t, got["lead"], "в режиме log")
	if !strings.Contains(logged.String(), "написал бы") {
		t.Fatalf("журнал log:\n%s", logged.String())
	}
}

// Сценарий 4: 20 stale одного хозяина в одном обходе — один тикет со всеми 20; при открытом тикете — одна заметка со
// всеми 20; до конца суток новые находки класса тикета не дают.
func TestDiskTraceModeSendsOnlyTicketableWorktrees(t *testing.T) {
	a, logged := diskRouteApp(t)
	tk, calls := fakeTk(t, t.TempDir(), `[]`)
	cfg := alertDiskConfig()
	cfg.Tk, cfg.Mode, cfg.TraceMode, cfg.TraceMin = tk, disk.ModeLog, disk.ModeLog, 1<<30
	now := time.Now()
	traces := []disk.Trace{
		{Path: filepath.Join(a.home, "w", "check"), Class: disk.ClassWorktree, Word: "check", Note: "check: conflict", Owner: "lead", Producer: "topic/check", Bytes: 1 << 20},
		{Path: filepath.Join(a.home, "w", "dirty"), Class: disk.ClassWorktree, Word: "in work", Note: "in work: 1 uncommitted change", Owner: "lead", Producer: "topic/dirty", Bytes: 1 << 20},
		{Path: filepath.Join(a.home, "w", "remove"), Class: disk.ClassWorktree, Word: "would remove", Note: "would remove: merged", Owner: "lead", Bytes: 2 << 30},
		{Path: filepath.Join(a.home, "w", "locked"), Class: disk.ClassWorktree, Word: "in work", Note: "in work: locked: worker 123", Owner: "lead", Producer: "topic/locked", Bytes: 2 << 30},
		{Path: filepath.Join(a.home, "w", "unmerged"), Class: disk.ClassWorktree, Word: "unmerged", Note: "unmerged", Owner: "lead", Producer: "topic/unmerged", Bytes: 2 << 30},
		{Path: filepath.Join(a.home, "scratch"), Class: disk.ClassScratchpad, Owner: "lead", Bytes: 2 << 30},
	}
	toRecords := func(st *disk.State, at time.Time) []disk.Record {
		tickets, err := disk.LoadTickets(filepath.Join(a.dir("disk"), "tickets.json"))
		if err != nil {
			t.Fatal(err)
		}
		recs := st.AccountWithTickets(&cfg, at, traces, 0, a.home, func(string) bool { return true }, func(string) string { return "admin" }, tickets.TraceTicketSent, nil)
		tracesOnly := recs[:0]
		for _, r := range recs {
			if r.Kind == disk.KindTrace {
				tracesOnly = append(tracesOnly, r)
			}
		}
		return tracesOnly
	}
	st := &disk.State{Told: map[string]time.Time{}}
	recs := toRecords(st, now)
	if err := a.diskRoute(t.Context(), &cfg, st, recs, now, nil); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(calls); err == nil && len(b) != 0 {
		t.Fatalf("trace_mode=alert должен маршрутизировать ticketable traces; initial records: %s", b)
	}
	if !strings.Contains(logged.String(), "завёл бы тикет") {
		t.Fatalf("обычные следы не прошли режим log: %s", logged.String())
	}
	statePath := filepath.Join(a.dir("disk"), "state.json")
	if err := st.SaveWalk(statePath); err != nil {
		t.Fatal(err)
	}
	restarted, err := disk.Load(statePath)
	if err != nil {
		t.Fatal(err)
	}
	cfg.TraceMode = disk.ModeAlert
	recs = toRecords(restarted, now.Add(time.Minute))
	if len(recs) != 2 {
		t.Fatalf("alert после перезапуска не получил две находки: %+v", recs)
	}
	if err := a.diskRoute(t.Context(), &cfg, restarted, recs, now.Add(time.Minute), nil); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(calls)
	if err != nil {
		t.Fatal(err)
	}
	if newTickets(string(b), "", "disk-trace") != 1 || !strings.Contains(string(b), "check") || !strings.Contains(string(b), "dirty") ||
		strings.Contains(string(b), "remove") || strings.Contains(string(b), "locked") || strings.Contains(string(b), "unmerged") || strings.Contains(string(b), "scratch") {
		t.Fatalf("alert отправил не тот состав: %s", b)
	}
	tickets, err := disk.LoadTickets(filepath.Join(a.dir("disk"), "tickets.json"))
	if err != nil {
		t.Fatal(err)
	}
	if len(tickets.TraceTickets) != 2 || !tickets.TraceTickets[traces[0].Path] || !tickets.TraceTickets[traces[1].Path] {
		t.Fatalf("отметки после реальной отправки: %+v", tickets.TraceTickets)
	}
	if recs := toRecords(restarted, now.Add(2*time.Minute)); len(recs) != 0 {
		t.Fatalf("успешно отправленные worktree снова появились: %+v", recs)
	}
}

func TestDiskTraceTicketFailureDoesNotMarkSent(t *testing.T) {
	a, _ := diskRouteApp(t)
	dir := t.TempDir()
	tk := filepath.Join(dir, "tk")
	if err := os.WriteFile(tk, []byte("#!/bin/sh\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := alertDiskConfig()
	cfg.Tk, cfg.TraceMode, cfg.TraceMin = tk, disk.ModeAlert, 1<<30
	now := time.Now()
	trace := disk.Trace{Path: filepath.Join(a.home, "w", "check"), Class: disk.ClassWorktree, Word: "check", Note: "check: conflict", Owner: "lead"}
	st := &disk.State{Traces: map[string]disk.Trace{trace.Path: trace}}
	account := func(at time.Time) []disk.Record {
		return st.Account(&cfg, at, []disk.Trace{trace}, 0, a.home, func(string) bool { return true }, func(string) string { return "admin" })
	}
	recs := account(now)
	if err := a.diskRoute(t.Context(), &cfg, st, recs, now, nil); err != nil {
		t.Fatal(err)
	}
	beforeTickets, err := disk.LoadTickets(filepath.Join(a.dir("disk"), "tickets.json"))
	if err != nil {
		t.Fatal(err)
	}
	if beforeTickets.TraceTickets[trace.Path] {
		t.Fatal("неудачная отправка отметила тикет")
	}
	if err := os.WriteFile(tk, []byte(signalNone+signalCreated), 0o700); err != nil {
		t.Fatal(err)
	}
	recs = account(now.Add(time.Hour))
	if len(recs) != 1 {
		t.Fatalf("после tk failure нет повтора: %+v", recs)
	}
	if err := a.diskRoute(t.Context(), &cfg, st, recs, now.Add(time.Hour), nil); err != nil {
		t.Fatal(err)
	}
	afterTickets, err := disk.LoadTickets(filepath.Join(a.dir("disk"), "tickets.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !afterTickets.TraceTickets[trace.Path] {
		t.Fatal("успешный повтор не отметил тикет")
	}
}

// traceRound — проход демона целиком (diskRound) по дому с одним worktree: вердикт даёт фальшивый graft, тикеты —
// фальшивый tk; состояние — настоящие файлы state.json, round.json, tickets.json и журнал, перезапуск — новый app.
type traceRound struct {
	t                         *testing.T
	home, stateDir, wt, calls string
	verdict                   string // файл с выводом graft worktree clean; пустой — graft падает
	cfg                       config.Config
	log                       bytes.Buffer // журнал демона всех проходов: в сообщение провала
}

func newTraceRound(t *testing.T) *traceRound {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir()) // нет тихого режима
	home, bin := t.TempDir(), t.TempDir()
	r := &traceRound{t: t, home: home, stateDir: filepath.Join(home, "state"), wt: filepath.Join(home, "wt", "a"),
		verdict: filepath.Join(bin, "verdict")}
	repo := filepath.Join(home, "repo")
	for _, dir := range []string{filepath.Join(repo, ".git", "worktrees", "a"), filepath.Join(r.stateDir, "disk")} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	r.makeWorktree()
	graft := "#!/bin/sh\nif [ -s " + r.verdict + " ]; then cat " + r.verdict + "; exit 0; fi\necho 'graft: нет ответа' >&2\nexit 1\n"
	if err := os.WriteFile(filepath.Join(bin, "graft"), []byte(graft), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	var tk string
	tk, r.calls = fakeTk(t, bin, `[]`)
	r.cfg = config.Default(home)
	r.cfg.Disk.Roots, r.cfg.Disk.Containers, r.cfg.Disk.Track = []string{filepath.Join(home, "wt")}, nil, nil
	r.cfg.Disk.FreeMode, r.cfg.Disk.Lead, r.cfg.Disk.Tk = disk.FreeOff, "lead", tk
	r.cfg.Disk.Mode, r.cfg.Disk.TraceMode = disk.ModeLog, disk.ModeAlert
	return r
}

func (r *traceRound) makeWorktree() {
	gitdir := "gitdir: " + filepath.Join(r.home, "repo", ".git", "worktrees", "a") + "\n"
	if err := os.MkdirAll(r.wt, 0o700); err != nil {
		r.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(r.wt, ".git"), []byte(gitdir), 0o600); err != nil {
		r.t.Fatal(err)
	}
}

// say — вердикт graft о worktree; "" — graft падает, вердикта нет; silent — graft отвечает (код 0) без строки о нём.
func (r *traceRound) say(word string) {
	out := ""
	switch word {
	case "":
	case silent:
		out = "graft: nothing to clean\n"
	default:
		out = "graft: " + word + " " + r.wt + " (topic/a): conflict\n"
	}
	if err := os.WriteFile(r.verdict, []byte(out), 0o600); err != nil {
		r.t.Fatal(err)
	}
}

// round — проход свежего демона (холодный старт); walk — обход записей в этом проходе или без него.
func (r *traceRound) round(walk bool) {
	r.t.Helper()
	a, _ := testIOApp(r.t)
	a.home, a.stateDir = r.home, r.stateDir
	a.log = slog.New(slog.NewTextHandler(&r.log, nil))
	cfg := r.cfg
	cfg.Disk.Walk, cfg.Disk.WalkMax = policy.Duration(time.Nanosecond), policy.Duration(time.Nanosecond)
	if !walk {
		cfg.Disk.Walk, cfg.Disk.WalkMax = policy.Duration(1000*time.Hour), policy.Duration(1000*time.Hour)
	}
	if err := a.diskRound(r.t.Context(), &cfg); err != nil {
		r.t.Fatal(err)
	}
}

// silent — graft worktree clean ответил кодом 0, но строки вердикта о worktree нет.
const silent = "silent"

// traceLines — сколько строк «trace» (след учтён) о worktree записали проходы в журнал демона.
func (r *traceRound) traceLines() int {
	return strings.Count(r.log.String(), " trace ")
}

// sent — сколько раз tk завёл тикет или записал заметку.
func (r *traceRound) sent() int {
	b, err := os.ReadFile(r.calls)
	if errors.Is(err, fs.ErrNotExist) {
		return 0
	}
	if err != nil {
		r.t.Fatal(err)
	}
	return newTickets(string(b), "", "")
}

func (r *traceRound) tickets() *disk.TicketState {
	ts, err := disk.LoadTickets(filepath.Join(r.stateDir, "disk", "tickets.json"))
	if err != nil {
		r.t.Fatal(err)
	}
	return ts
}

func (r *traceRound) snapshot() map[string][]byte {
	dir := filepath.Join(r.stateDir, "disk")
	des, err := os.ReadDir(dir)
	if err != nil {
		r.t.Fatal(err)
	}
	out := map[string][]byte{}
	for _, de := range des {
		if b, err := os.ReadFile(filepath.Join(dir, de.Name())); err == nil {
			out[de.Name()] = b
		} else {
			r.t.Fatal(err)
		}
	}
	return out
}

func (r *traceRound) restore(files map[string][]byte) {
	dir := filepath.Join(r.stateDir, "disk")
	if err := os.RemoveAll(dir); err != nil {
		r.t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		r.t.Fatal(err)
	}
	for name, b := range files {
		if err := os.WriteFile(filepath.Join(dir, name), b, 0o600); err != nil {
			r.t.Fatal(err)
		}
	}
}

// Ревью 5, HIGH: тикет по следу ушёл → перезапуск (холодный старт: round.json без следов) → проход без обхода →
// обход без перемен — ни заметки, ни тикета. То же при остановке демона между любыми двумя записями прохода:
// tickets.json, журнал, state.json, round.json пишутся по очереди, перезапуск застаёт первые k новыми, прочие старыми.
func TestDiskRoundTraceTicketSurvivesRestartAtAnySave(t *testing.T) {
	r := newTraceRound(t)
	r.say("would remove") // след учтён до перехода: как 46 следов журнала до правки
	r.round(true)
	before := r.snapshot()
	r.say("check")
	r.round(true)
	if n := r.sent(); n != 1 {
		t.Fatalf("переход в check: tk вызван %d раз, нужен один", n)
	}
	after := r.snapshot()
	stage := func(name string) int { // порядок записей прохода в diskRound
		switch name {
		case "tickets.json":
			return 1
		case "state.json":
			return 3
		case disk.RoundStatePath("state.json"):
			return 4
		}
		return 2 // журнал и прочее
	}
	for k := 1; k <= 4; k++ {
		files := map[string][]byte{}
		for name, b := range before {
			if stage(name) > k {
				files[name] = b
			}
		}
		for name, b := range after {
			if stage(name) <= k {
				files[name] = b
			}
		}
		r.restore(files)
		r.round(false)
		r.round(true)
		if n := r.sent(); n != 1 {
			t.Fatalf("перезапуск после %d-й записи прохода: tk вызван %d раз, нужен один", k, n)
		}
		if ts := r.tickets(); !ts.TraceTickets[r.wt] || len(ts.Pending) != 0 {
			t.Fatalf("перезапуск после %d-й записи: отметка %v, очередь %+v", k, ts.TraceTickets, ts.Pending)
		}
	}
}

// Пакет, отложенный сбоем tk, уходит проходом без обхода после холодного старта: следов в памяти нет, отметка
// ставится по записям пакета, и следующий обход повтора в очередь не кладёт.
func TestDiskRoundDeferredTraceTicketSentAfterColdStart(t *testing.T) {
	r := newTraceRound(t)
	tk := r.cfg.Disk.Tk
	r.cfg.Disk.Tk = filepath.Join(t.TempDir(), "нет-tk")
	r.say("check")
	r.round(true)
	ts := r.tickets()
	if len(ts.Pending) != 1 || len(ts.TraceTickets) != 0 {
		t.Fatalf("сбой tk: очередь %+v, отметки %v\n%s", ts.Pending, ts.TraceTickets, &r.log)
	}
	for key := range ts.Next { // час повтора прошёл
		ts.Next[key] = time.Now().Add(-time.Minute)
	}
	if err := ts.Save(filepath.Join(r.stateDir, "disk", "tickets.json")); err != nil {
		t.Fatal(err)
	}
	r.cfg.Disk.Tk = tk
	r.round(false)
	if n := r.sent(); n != 1 {
		t.Fatalf("отложенный пакет: tk вызван %d раз, нужен один", n)
	}
	r.round(true)
	if ts := r.tickets(); !ts.TraceTickets[r.wt] || len(ts.Pending) != 0 {
		t.Fatalf("после обхода: отметка %v, очередь %+v", ts.TraceTickets, ts.Pending)
	}
}

// Обход, где graft не ответил, не знает, след ли worktree: отметка цела, и следующий обход повтора не даёт.
// Настоящее исчезновение снимает отметку, и возврат пути — новая находка.
func TestDiskRoundTraceMarkKeptWhenVerdictUnknown(t *testing.T) {
	r := newTraceRound(t)
	r.say("check")
	r.round(true)
	r.say("")
	r.round(true)
	if ts := r.tickets(); !ts.TraceTickets[r.wt] {
		t.Fatalf("graft не ответил — отметка снята: %v\n%s", ts.TraceTickets, &r.log)
	}
	r.say("check")
	r.round(true)
	if n := r.sent(); n != 1 {
		t.Fatalf("после обхода без вердикта tk вызван %d раз, нужен один", n)
	}
	if ts := r.tickets(); len(ts.Pending) != 0 {
		t.Fatalf("после обхода без вердикта след снова в очереди: %+v", ts.Pending)
	}

	// Ревью 6, HIGH: graft ответил кодом 0, но строки о worktree нет — путь неизвестен, а не «не след».
	r.say(silent)
	r.round(true)
	if ts := r.tickets(); !ts.TraceTickets[r.wt] {
		t.Fatalf("graft без строки вердикта — отметка снята: %v\n%s", ts.TraceTickets, &r.log)
	}
	r.say("check")
	r.round(true)
	if n := r.sent(); n != 1 {
		t.Fatalf("после ответа graft без строки вердикта tk вызван %d раз, нужен один", n)
	}
	if ts := r.tickets(); len(ts.Pending) != 0 {
		t.Fatalf("после ответа graft без строки вердикта след снова в очереди: %+v", ts.Pending)
	}
	if n := r.traceLines(); n != 1 {
		t.Fatalf("неизвестный обходу след учтён в журнале заново: строк trace %d, нужна одна\n%s", n, &r.log)
	}

	// Список записей неполон (папка worktree не читается, другая — да): обход есть, но сверки по нему нет.
	other := filepath.Join(r.home, "other")
	if err := os.MkdirAll(filepath.Join(other, "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	r.cfg.Disk.Roots = append(r.cfg.Disk.Roots, other)
	root := filepath.Dir(r.wt)
	if err := os.Chmod(root, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { // провал до возврата прав не должен оставить нечитаемую папку уборке TempDir
		if err := os.Chmod(root, 0o700); err != nil {
			t.Error(err)
		}
	})
	r.round(true)
	if err := os.Chmod(root, 0o700); err != nil {
		t.Fatal(err)
	}
	if ts := r.tickets(); !ts.TraceTickets[r.wt] {
		t.Fatalf("неполный список записей снял отметку: %v\n%s", ts.TraceTickets, &r.log)
	}
	r.round(true)
	if n := r.sent(); n != 1 {
		t.Fatalf("после неполного обхода tk вызван %d раз, нужен один", n)
	}
	if ts := r.tickets(); len(ts.Pending) != 0 {
		t.Fatalf("после неполного обхода след снова в очереди: %+v", ts.Pending)
	}
	// Ревью 6, MED: неполный проход не стирает след из state.json — полный не учитывает его в журнале заново.
	if n := r.traceLines(); n != 1 {
		t.Fatalf("после неполного обхода след учтён в журнале заново: строк trace %d, нужна одна\n%s", n, &r.log)
	}
	if err := os.RemoveAll(r.wt); err != nil {
		t.Fatal(err)
	}
	r.round(true)
	if ts := r.tickets(); ts.TraceTickets[r.wt] {
		t.Fatalf("исчезнувший след сохранил отметку: %v", ts.TraceTickets)
	}
	r.makeWorktree()
	r.round(true)
	if ts := r.tickets(); len(ts.Pending) != 1 {
		t.Fatalf("вернувшийся след не стал новой находкой: %+v", ts.Pending)
	}
}

// Остановка после записи tickets.json, до state.json: отметка есть, а следа в state.json нет. Неполный список
// записей (папка worktree не читается) не видит след — сверки по такому обходу нет, отметка цела, повтора нет.
func TestDiskRoundTraceMarkKeptWhenListingIncompleteAfterCrash(t *testing.T) {
	r := newTraceRound(t)
	r.say("check")
	r.round(true)
	files := r.snapshot()
	if _, ok := files["tickets.json"]; !ok {
		t.Fatalf("первый проход не записал tickets.json: %v", files)
	}
	r.restore(map[string][]byte{"tickets.json": files["tickets.json"]})
	other := filepath.Join(r.home, "other")
	if err := os.MkdirAll(filepath.Join(other, "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	r.cfg.Disk.Roots = append(r.cfg.Disk.Roots, other)
	root := filepath.Dir(r.wt)
	if err := os.Chmod(root, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { // провал до возврата прав не должен оставить нечитаемую папку уборке TempDir
		if err := os.Chmod(root, 0o700); err != nil {
			t.Error(err)
		}
	})
	r.round(true)
	if err := os.Chmod(root, 0o700); err != nil {
		t.Fatal(err)
	}
	if ts := r.tickets(); !ts.TraceTickets[r.wt] {
		t.Fatalf("неполный список записей без следа в state.json снял отметку: %v\n%s", ts.TraceTickets, &r.log)
	}
	r.round(true)
	if n := r.sent(); n != 1 {
		t.Fatalf("после неполного обхода tk вызван %d раз, нужен один\n%s", n, &r.log)
	}
	if ts := r.tickets(); len(ts.Pending) != 0 {
		t.Fatalf("после неполного обхода след снова в очереди: %+v", ts.Pending)
	}
}

// Пакеты хозяев пишутся в tickets.json каждый сразу после своего tk: перезапуск во время тикета второго хозяина
// застаёт первый пакет отправленным (отметка и пауза) и не повторяет его.
func TestDiskTicketsSavedAfterEachBatch(t *testing.T) {
	a, _ := diskRouteApp(t)
	dir := t.TempDir()
	tk, snaps := filepath.Join(dir, "tk"), filepath.Join(dir, "snaps")
	tsPath := filepath.Join(a.dir("disk"), "tickets.json")
	script := signalNone + "cat > /dev/null\n" +
		"cat " + tsPath + " >> " + snaps + " 2>/dev/null\necho >> " + snaps + "\necho --- >> " + snaps + "\n" + signalCreated
	if err := os.WriteFile(tk, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := alertDiskConfig()
	cfg.Tk, cfg.TraceMode = tk, disk.ModeAlert
	now := time.Now()
	var recs []disk.Record
	for _, owner := range []string{"a-master", "b-master"} {
		tr := disk.Trace{Path: filepath.Join(a.home, "w", owner), Class: disk.ClassWorktree, Word: "check", Note: "check: conflict", Owner: owner}
		recs = append(recs, disk.Record{At: now, Kind: disk.KindTrace, Path: tr.Path, Owner: owner, Trace: &tr})
	}
	if err := a.diskRoute(t.Context(), &cfg, &disk.State{}, recs, now, nil); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(snaps)
	if err != nil {
		t.Fatal(err)
	}
	chunks := strings.Split(string(b), "---\n")
	if len(chunks) != 3 {
		t.Fatalf("tk вызван %d раз, нужно два: %q", len(chunks)-1, b)
	}
	var seen disk.TicketState
	if err := json.Unmarshal([]byte(chunks[1]), &seen); err != nil {
		t.Fatalf("tickets.json ко второму tk: %v: %q", err, chunks[1])
	}
	first := disk.TicketTrace + " a-master"
	if !seen.TraceTickets[recs[0].Path] || seen.TraceTickets[recs[1].Path] || seen.Next[first].IsZero() || len(seen.Pending[first]) != 0 {
		t.Fatalf("ко второму tk первый пакет не записан: %+v", seen)
	}
}

func TestDiskTraceDeferredRetryWaitsForAlertMode(t *testing.T) {
	a, logged := diskRouteApp(t)
	dir := t.TempDir()
	tk := filepath.Join(dir, "tk")
	calls := filepath.Join(dir, "calls.log")
	script := signalNone +
		"echo \"$PWD|$*\" >> " + calls + "\ncat >> " + calls + "\nexit 1\n"
	if err := os.WriteFile(tk, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := alertDiskConfig()
	cfg.Tk, cfg.TraceMode = tk, disk.ModeAlert
	trace := disk.Trace{Path: filepath.Join(a.home, "w", "check"), Class: disk.ClassWorktree,
		Word: "check", Note: "check: conflict", Owner: "lead"}
	rec := disk.Record{At: time.Now(), Kind: disk.KindTrace, Path: trace.Path, Owner: trace.Owner, Trace: &trace}
	st := &disk.State{}
	if err := a.diskRoute(t.Context(), &cfg, st, []disk.Record{rec}, rec.At, nil); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(calls)
	if err != nil {
		t.Fatal(err)
	}
	if len(before) == 0 {
		t.Fatal("первый тикетный вызов tk не произошёл")
	}
	cfg.TraceMode = disk.ModeLog
	if err := a.diskRoute(t.Context(), &cfg, st, []disk.Record{rec}, rec.At.Add(time.Hour), nil); err != nil {
		t.Fatal(err)
	}
	after, err := os.ReadFile(calls)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(before) {
		t.Fatalf("отложенный пакет вызвал tk при trace_mode=log:\nдо: %s\nпосле: %s", before, after)
	}
	if err := a.diskRoute(t.Context(), &cfg, st, []disk.Record{rec}, rec.At.Add(2*time.Hour), nil); err != nil {
		t.Fatal(err)
	}
	if got := strings.Count(logged.String(), "завёл бы тикет disk-trace хозяину lead: 1 следов"); got != 1 {
		t.Fatalf("строка log для отложенного пакета выдана %d раз, нужна одна за сутки: %s", got, logged.String())
	}
	ts, err := disk.LoadTickets(filepath.Join(a.dir("disk"), "tickets.json"))
	if err != nil {
		t.Fatal(err)
	}
	if len(ts.Pending[disk.TicketTrace+" lead"]) != 1 {
		t.Fatalf("пакет должен остаться отложенным до alert: %+v", ts.Pending)
	}
}

func TestDiskTraceTicketMarkStoresBornAndAllowsRecreatedTrace(t *testing.T) {
	a, _ := diskRouteApp(t)
	dir := t.TempDir()
	tk, calls := fakeTk(t, dir, `[]`)
	cfg := alertDiskConfig()
	cfg.Tk, cfg.TraceMode, cfg.TraceMin = tk, disk.ModeAlert, 1<<30
	path := filepath.Join(a.home, "w", "same")
	born := time.Date(2026, 12, 2, 8, 0, 0, 0, time.UTC)
	trace := disk.Trace{Path: path, Born: born, Class: disk.ClassWorktree, Word: "check", Note: "check: conflict", Owner: "lead"}
	st := &disk.State{Traces: map[string]disk.Trace{path: trace}}
	now := born.Add(time.Hour)
	rec := disk.Record{At: now, Kind: disk.KindTrace, Path: path, Owner: "lead", Trace: &trace}
	if err := a.diskRoute(t.Context(), &cfg, st, []disk.Record{rec}, now, nil); err != nil {
		t.Fatal(err)
	}
	tsPath := filepath.Join(a.dir("disk"), "tickets.json")
	ts, err := disk.LoadTickets(tsPath)
	if err != nil {
		t.Fatal(err)
	}
	if !ts.TraceTickets[path] || !ts.TraceTicketBorn[path].Equal(born) {
		t.Fatalf("успешная отправка не сохранила отметку с Born следа: %+v", ts)
	}
	firstCalls, err := os.ReadFile(calls)
	if err != nil {
		t.Fatal(err)
	}

	trace.Born = born.Add(2 * time.Hour)
	got := st.AccountWithTickets(&cfg, now.Add(time.Hour), []disk.Trace{trace}, 0, a.home,
		func(string) bool { return true }, func(string) string { return "admin" }, ts.TraceTicketSent, nil)
	if len(got) != 1 || got[0].Kind != disk.KindTrace || got[0].Trace == nil || !got[0].Trace.Born.Equal(trace.Born) {
		t.Fatalf("новое рождение по тому же пути не выдало строку trace: %+v", got)
	}
	if err := a.diskRoute(t.Context(), &cfg, st, got, now.Add(time.Hour), nil); err != nil {
		t.Fatal(err)
	}
	ts, err = disk.LoadTickets(tsPath)
	if err != nil {
		t.Fatal(err)
	}
	pending := ts.Pending[disk.TicketTrace+" lead"]
	if len(pending) != 1 || pending[0].Trace == nil || !pending[0].Trace.Born.Equal(trace.Born) {
		t.Fatalf("новый след не попал в очередь тикета: %+v", pending)
	}
	// Успешный пакет задаёт суточную паузу класса: даём её пройти, чтобы проверить реальную повторную отправку.
	if err := a.diskRoute(t.Context(), &cfg, st, nil, now.Add(25*time.Hour), nil); err != nil {
		t.Fatal(err)
	}
	afterCalls, err := os.ReadFile(calls)
	if err != nil {
		t.Fatal(err)
	}
	if len(afterCalls) <= len(firstCalls) {
		t.Fatalf("тикет нового следа не отправлен через tk: до %q, после %q", firstCalls, afterCalls)
	}
	ts, err = disk.LoadTickets(tsPath)
	if err != nil {
		t.Fatal(err)
	}
	if !ts.TraceTicketBorn[path].Equal(trace.Born) {
		t.Fatalf("после отправки нового следа отметка хранит Born %v, нужно %v", ts.TraceTicketBorn[path], trace.Born)
	}
}

func TestDiskTraceDisappearanceClearsRetryAndAllowsSamePathAgain(t *testing.T) {
	a, _ := diskRouteApp(t)
	dir := t.TempDir()
	tk := filepath.Join(dir, "tk")
	calls := filepath.Join(dir, "calls.log")
	if err := os.WriteFile(tk, []byte(signalNone+"echo failed >> "+calls+"\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := alertDiskConfig()
	cfg.Tk, cfg.TraceMode, cfg.TraceMin = tk, disk.ModeAlert, 1<<30
	path := filepath.Join(a.home, "w", "same")
	trace := disk.Trace{Path: path, Class: disk.ClassWorktree, Word: "check", Note: "check: conflict", Owner: "lead"}
	st := &disk.State{Traces: map[string]disk.Trace{path: trace}}
	now := time.Now()
	rec := disk.Record{At: now, Kind: disk.KindTrace, Path: path, Owner: "lead", Trace: &trace}
	if err := a.diskRoute(t.Context(), &cfg, st, []disk.Record{rec}, now, nil); err != nil {
		t.Fatal(err)
	}
	tsPath := filepath.Join(a.dir("disk"), "tickets.json")
	ts, err := disk.LoadTickets(tsPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(ts.Pending[disk.TicketTrace+" lead"]) != 1 {
		t.Fatalf("сбой tk не оставил пакет: %+v", ts.Pending)
	}
	gone := st.AccountWithTickets(&cfg, now.Add(time.Minute), nil, 0, a.home, func(string) bool { return false }, func(string) string { return "admin" }, ts.TraceTicketSent, nil)
	if len(gone) != 1 || gone[0].Kind != disk.KindTraceGone {
		t.Fatalf("исчезнувший след: %+v", gone)
	}
	if err := a.diskRoute(t.Context(), &cfg, st, gone, now.Add(time.Minute), &disk.TraceWalk{Current: st.Traces}); err != nil {
		t.Fatal(err)
	}
	ts, err = disk.LoadTickets(tsPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(ts.Pending[disk.TicketTrace+" lead"]) != 0 || ts.TraceTickets[path] {
		t.Fatalf("исчезновение не очистило пакет и отметку: %+v", ts)
	}

	trace.Word, trace.Note = "would remove", "would remove: merged"
	returned := st.AccountWithTickets(&cfg, now.Add(2*time.Minute), []disk.Trace{trace}, 0, a.home,
		func(string) bool { return true }, func(string) string { return "admin" }, ts.TraceTicketSent, nil)
	if len(returned) != 1 || returned[0].Kind != disk.KindTrace {
		t.Fatalf("возврат с нетикетным вердиктом: %+v", returned)
	}
	if err := a.diskRoute(t.Context(), &cfg, st, returned, now.Add(2*time.Minute), &disk.TraceWalk{Current: st.Traces}); err != nil {
		t.Fatal(err)
	}
	// Пауза повтора после сбоя tk (час) — пауза хозяина: чистка пакета её не сняла, check уходит после неё.
	trace.Word, trace.Note = "check", "check: conflict"
	check := st.AccountWithTickets(&cfg, now.Add(time.Hour+3*time.Minute), []disk.Trace{trace}, 0, a.home,
		func(string) bool { return true }, func(string) string { return "admin" }, ts.TraceTicketSent, nil)
	if len(check) != 1 || check[0].Kind != disk.KindTrace {
		t.Fatalf("переход обратно к check не выдал находку: %+v", check)
	}
	if err := os.WriteFile(tk, []byte(signalNone+"echo success >> "+calls+"\n"+signalCreated), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := a.diskRoute(t.Context(), &cfg, st, check, now.Add(time.Hour+3*time.Minute), &disk.TraceWalk{Current: st.Traces}); err != nil {
		t.Fatal(err)
	}
	ts, err = disk.LoadTickets(tsPath)
	if err != nil {
		t.Fatal(err)
	}
	if !ts.TraceTickets[path] {
		t.Fatalf("возвращённый check не отправлен: %+v", ts)
	}
	if gone := st.AccountWithTickets(&cfg, now.Add(time.Hour+4*time.Minute), nil, 0, a.home,
		func(string) bool { return false }, func(string) string { return "admin" }, ts.TraceTicketSent, nil); len(gone) != 1 || gone[0].Kind != disk.KindTraceGone {
		t.Fatalf("исчезновение уже отмеченного следа: %+v", gone)
	} else if err := a.diskRoute(t.Context(), &cfg, st, gone, now.Add(time.Hour+4*time.Minute), &disk.TraceWalk{Current: st.Traces}); err != nil {
		t.Fatal(err)
	}
	ts, err = disk.LoadTickets(tsPath)
	if err != nil {
		t.Fatal(err)
	}
	if ts.TraceTickets[path] {
		t.Fatalf("исчезновение не сняло отметку: %+v", ts.TraceTickets)
	}
	again := st.AccountWithTickets(&cfg, now.Add(time.Hour+5*time.Minute), []disk.Trace{trace}, 0, a.home,
		func(string) bool { return true }, func(string) string { return "admin" }, ts.TraceTicketSent, nil)
	if len(again) != 1 || again[0].Kind != disk.KindTrace {
		t.Fatalf("возврат после исчезновения не выдал новую находку: %+v", again)
	}
}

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
	for _, tc := range []struct {
		ls, want   string
		calls, new int
	}{
		{`[]`, " --prio MED --diff HUNT", 2, 1},
		{`[{"slug":"disk-stale","status":"открыт"}]`, proj + "|signal disk-stale --note aguard disk: ещё 20:", 1, 0},
	} {
		if err := os.Remove(filepath.Join(a.dir("disk"), "tickets.json")); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		cfg := alertDiskConfig()
		var calls string
		cfg.Tk, calls = fakeTk(t, t.TempDir(), tc.ls)
		if err := a.diskRoute(t.Context(), &cfg, &disk.State{}, recs, now, nil); err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(calls)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Count(string(b), proj+"|") != tc.calls || newTickets(string(b), proj, "disk-stale") != tc.new || !strings.Contains(string(b), tc.want) {
			t.Fatalf("вызовы tk:\n%s\nждал %d, новых тикетов %d, с %q", b, tc.calls, tc.new, tc.want)
		}
		for i := range 20 {
			if !strings.Contains(string(b), fmt.Sprintf("~/.cache/s%02d (2.0 ГБ) не менялась с", i)) {
				t.Fatalf("нет s%02d:\n%s", i, b)
			}
		}
		more := []disk.Record{{At: now, Kind: disk.KindStale, Path: "/x/s99", Bytes: 2 << 30, Owner: "dream-master"}}
		if err := a.diskRoute(t.Context(), &cfg, &disk.State{}, more, now.Add(time.Hour), nil); err != nil {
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
	if err := a.diskRoute(t.Context(), &cfg, &disk.State{}, recs, now, nil); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(calls)
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	if newTickets(s, a.home, "disk-trace") != 1 || !strings.Contains(s, "тикет лиду: lead (за gone-master)") ||
		!strings.Contains(s, "~/.cache/claude-tmp/claude-1000/-tmp-gone/0b9b0f0e-1111-2222-3333-444455556666, 3.0 ГБ") {
		t.Fatalf("тикет следа лиду:\n%s", s)
	}
	if newTickets(s, a.home, "disk-grew") != 1 || !strings.Contains(s, "~/.cache/go-build выросла на 44 ГБ") {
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
	if err := a.diskForecast(&cfg, now, 260<<30, "/home", "forecast.json", nil); err != nil {
		t.Fatal(err)
	}
	if m := letter(t, got["git-admin"], "git-admin"); !strings.Contains(m, "~11 ч до 150 ГБ") {
		t.Fatalf("письмо git-admin: %s", m)
	}
	noLetter(t, got["lead"], "лиду при живом git-admin")
	if err := a.diskForecast(&cfg, now.Add(time.Minute), 260<<30-160<<20, "/home", "forecast.json", nil); err != nil {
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
	if err := a.diskForecast(&cfg, now.Add(2*time.Hour), 260<<30, "/home", "forecast.json", nil); err != nil {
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
	if err := a.diskRoute(t.Context(), &cfg, &disk.State{}, recs, now, nil); err != nil {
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
	if err := a.diskRoute(t.Context(), &cfg, &disk.State{}, []disk.Record{r}, now, nil); err != nil {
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
	if err := a.diskRoute(t.Context(), &cfg, &disk.State{}, []disk.Record{r}, now, nil); err != nil {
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
	if err := a.diskRoute(t.Context(), &cfg, &disk.State{}, recs, now, nil); err != nil {
		t.Fatal(err)
	}
	var calls string
	cfg.Tk, calls = fakeTk(t, t.TempDir(), `[]`)
	if err := a.diskRoute(t.Context(), &cfg, &disk.State{}, nil, now.Add(time.Hour-time.Second), nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(calls); !os.IsNotExist(err) {
		b, _ := os.ReadFile(calls)
		t.Fatalf("повтор раньше часа:\n%s", b)
	}
	if err := a.diskRoute(t.Context(), &cfg, &disk.State{}, nil, now.Add(time.Hour), nil); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(calls)
	if err != nil {
		t.Fatalf("через час после сбоя tk тикета нет: %v", err)
	}
	if newTickets(string(b), a.home, "disk-stale") != 1 || !strings.Contains(string(b), "~/.cache/s1 (2.0 ГБ)") {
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
	if err := a.diskForecast(&cfg, now, 260<<30, "/home", "forecast.json", nil); err != nil {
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
	if err := a.diskForecast(&cfg, now, 260<<30, "/home", "forecast.json", nil); err != nil {
		t.Fatal(err)
	}
	letter(t, got["lead"], "лиду")
	if tl := told(); len(tl) != 1 || !tl["low_free"].Equal(now.Add(24*time.Hour)) {
		t.Fatalf("отметки: %v", tl)
	}
	// Через час прогноз остаётся ниже порога, но отметка не зависит от смены выбранного адресата.
	if err := a.diskForecast(&cfg, now.Add(30*time.Minute), 255<<30, "/home", "forecast.json", nil); err != nil {
		t.Fatal(err)
	}
	if err := a.diskForecast(&cfg, now.Add(time.Hour), 250<<30, "/home", "forecast.json", nil); err != nil {
		t.Fatal(err)
	}
	noLetter(t, got["lead"], "лиду раньше суток")
	if tl := told(); len(tl) != 1 || !tl["low_free"].Equal(now.Add(24*time.Hour)) {
		t.Fatalf("отметки через час: %v", tl)
	}
}

// Дефект 6: в письме прогноза — grew-находки журнала со своего диска, а не stale и прочие.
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
		{At: now.Add(-2 * time.Hour), Kind: disk.KindGrew, Path: "/mnt/agents/other-disk", Bytes: 90 << 30,
			Delta: 40 << 30, Since: now.Add(-26 * time.Hour), Owner: "lead"},
	}
	if err := disk.NewStore(a.dir("disk")).Append(recs); err != nil {
		t.Fatal(err)
	}
	onHome := func(path string) bool { return strings.HasPrefix(path, a.home) }
	if err := a.diskForecast(&cfg, now, 260<<30, "/home", "forecast.json", onHome); err != nil {
		t.Fatal(err)
	}
	m := letter(t, got["lead"], "лиду")
	if !strings.Contains(m, "~/.cache/go-build выросла на 44 ГБ") || strings.Contains(m, "old-stale") || strings.Contains(m, "other-disk") {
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
	want := a.home + "|signal disk-grew --note заметка --by aguard\n" +
		a.home + "|signal disk-grew --note заметка --by aguard --text - --title Рост --prio MED --diff HUNT\nТЕКСТ prev= redirect=\n"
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
		want []string // в тексте нового тикета; nil — тикета нет
		log  string   // в журнале демона «находки старой серии»
	}{
		{"та же запись без изменений — без тикета", func(home string) []disk.Record {
			return []disk.Record{{At: now, Kind: disk.KindStale, Path: filepath.Join(home, ".cache", "s00"), Bytes: 2 << 30,
				Since: now.Add(-72 * time.Hour), Owner: "dream-master", Why: "names"}}
		}, nil, "~/.cache/s00"},
		{"другая запись и изменённая после закрытия — новый тикет только с ними", func(home string) []disk.Record {
			return []disk.Record{
				{At: now, Kind: disk.KindStale, Path: filepath.Join(home, ".cache", "s00"), Bytes: 2 << 30, Since: now.Add(-72 * time.Hour), Owner: "dream-master"},
				{At: now, Kind: disk.KindStale, Path: filepath.Join(home, ".cache", "s0"), Bytes: 2 << 30, Since: now.Add(-72 * time.Hour), Owner: "dream-master"},
				{At: now, Kind: disk.KindStale, Path: filepath.Join(home, ".cache", "s01"), Bytes: 2 << 30, Since: closed, Owner: "dream-master"},
			}
		}, []string{"Прежний тикет класса: disk-stale (закрыт)", "Находки (2):\n- ~/.cache/s0 (", "~/.cache/s01 (",
			"разобраны там, не находки (1):\n- ~/.cache/s00 ("}, "~/.cache/s00"},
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
		if err := a.diskRoute(t.Context(), &cfg, &disk.State{}, tc.recs(a.home), now, nil); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(logBuf.String(), "находки старой серии") || !strings.Contains(logBuf.String(), tc.log) {
			t.Fatalf("%s: нет строки старой серии с %q:\n%s", tc.name, tc.log, logBuf.String())
		}
		b, err := os.ReadFile(calls)
		if err != nil {
			t.Fatal(err)
		}
		if n := newTickets(string(b), proj, "disk-stale"); n != min(1, len(tc.want)) || strings.Count(string(b), proj+"|") != 1+n {
			t.Fatalf("%s: новых тикетов %d, вызовы tk:\n%s", tc.name, n, b)
		}
		_, text, _ := strings.Cut(string(b), " --text - ") // в заметке первого вызова названы все находки
		for _, w := range tc.want {
			if !strings.Contains(text, w) {
				t.Fatalf("%s: в тикете нет %q:\n%s", tc.name, w, text)
			}
		}
	}
}
