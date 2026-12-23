package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/activity"
	"github.com/aiseeq/aguard/internal/iowatch"
	"github.com/aiseeq/aguard/internal/policy"
	"github.com/aiseeq/akit/v2/proc"
	"github.com/aiseeq/akit/v2/session"
)

// testIOApp — app без конфига на диске (действует Default) с выводом в буфер.
func testIOApp(t *testing.T) (*app, *bytes.Buffer) {
	t.Helper()
	dir := t.TempDir()
	out := &bytes.Buffer{}
	return &app{home: dir, cfgPath: filepath.Join(dir, "нет.toml"), stateDir: filepath.Join(dir, "state"), out: out,
		act: activity.New(filepath.Join(dir, "activity"), time.Now()), log: slog.New(slog.NewTextHandler(io.Discard, nil))}, out
}

// delaySink держит цикл на первом шаге и запоминает время шагов.
type delaySink struct {
	delay  time.Duration
	at     []time.Time
	enough func()
}

func (s *delaySink) step(st iowatch.Step) {
	s.at = append(s.at, st.At)
	if len(s.at) == 1 {
		time.Sleep(s.delay)
	}
	if len(s.at) == 2 {
		s.enough()
	}
}
func (s *delaySink) detail(iowatch.Step)           {}
func (s *delaySink) sampleErr(_ string, err error) { panic(err) }

// Цикл задержан дольше шага: буфер тикера отдаёт старый тик, а время шага — момент чтения, иначе простой
// за всю задержку лёг бы на 100 мс и случай вышел бы короче стены.
func TestIOSamplingStepTimeIsReadTime(t *testing.T) {
	dir := t.TempDir()
	proc, block := filepath.Join(dir, "proc"), filepath.Join(dir, "block")
	for name, body := range map[string]string{
		"pressure/io":     "some avg10=0 total=1\nfull avg10=0 total=1\n",
		"pressure/memory": "some avg10=0 total=1\nfull avg10=0 total=1\n",
		"pressure/cpu":    "some avg10=0 total=1\n",
		"loadavg":         "1.00 2.00 3.00 1/5201 77\n",
		"vmstat":          "pswpin 0\npswpout 0\npgmajfault 0\n",
		"diskstats":       "259 0 nvme0n1 0 0 0 0 0 0 0 0 0 0 0\n",
	} {
		path := filepath.Join(proc, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(block, "nvme0n1"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(block, "nvme0n1", "dev"), []byte("259:0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cgroup := filepath.Join(dir, "cgroup")
	if err := os.MkdirAll(cgroup, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cgroup, "io.stat"), []byte("259:0 cost.vrate=100.00\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := iowatch.Default()
	cfg.Device, cfg.Step, cfg.Detail = "nvme0n1", policy.Duration(20*time.Millisecond), policy.Duration(time.Hour)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	const delay = 300 * time.Millisecond
	sink := &delaySink{delay: delay, enough: cancel}
	err := runIOSampling(ctx, cfg, iowatch.Roots{Proc: proc, Cgroup: cgroup, Block: block}, sink, nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("цикл: %v", err)
	}
	if len(sink.at) < 2 || sink.at[1].Sub(sink.at[0]) < delay {
		t.Fatalf("второй шаг после задержки %v: времена %v", delay, sink.at)
	}
}

// recordFreeze — тот же Recorder, что у службы: секунда тишины с детальной записью, 3 шага по 60 мс
// простоя и спокойствие, затем ручной снимок буфера в dir. Отдаёт случай.
func recordFreeze(t *testing.T, dir string, base time.Time) iowatch.Case {
	t.Helper()
	cfg := iowatch.Default()
	cfg.CaseMin = policy.Duration(200 * time.Millisecond)
	r := iowatch.NewRecorder(cfg)
	var cases []iowatch.Case
	for i := range 30 {
		at := base.Add(time.Duration(i) * 100 * time.Millisecond)
		if i%10 == 0 {
			r.Detail(iowatch.Step{At: at, Processes: []iowatch.Process{{PID: 2, Start: 9, Comm: "dd", WriteBytes: 15 << 20}},
				Cgroups: []iowatch.Cgroup{{Path: "/user.slice/agent-sess7-123.scope", WriteBytes: 15 << 20, WriteOps: 865, IOFullUS: 120_000}}})
		}
		s := iowatch.Step{At: at, WriteBytes: 1 << 20, IOTicks: 40, WIOS: 1, WMS: 29, InFlight: 12}
		if i >= 10 && i < 13 {
			s.IOFullUS = 60_000
			s.FIOS = 1
		}
		cases = append(cases, r.Step(s)...)
	}
	if err := r.Dump(dir, base.Add(3*time.Second)).Wait(); err != nil {
		t.Fatal(err)
	}
	if len(cases) != 1 {
		t.Fatalf("случаев %d", len(cases))
	}
	return cases[0]
}

func TestAtWindowFormatCgroupFromIOStatAndManualSnapshot(t *testing.T) {
	a, out := testIOApp(t)
	dir := t.TempDir()
	base := time.Date(2026, 10, 28, 15, 54, 0, 0, time.Local)
	c := recordFreeze(t, dir, base)
	if !c.Start.Equal(base.Add(900*time.Millisecond)) || c.DurMS != 300 {
		t.Fatalf("случай: %+v", c)
	}
	if err := a.ioAt(dir, c.End, 10*time.Second); err != nil {
		t.Fatal(err)
	}
	text := out.String()
	for _, want := range []string{
		"15:54:00  io full 0 мс (пик 0)  mem full 0 мс  swapin 0 стр  диск R/W 0/10 МБ  занят 40%  ожид R/W 0/29 мс  очередь 12  flush 0\n",
		"15:54:01  io full 180 мс (пик 60)",
		"flush 3\n",
		"запись процессов: dd(2) 45 МБ\n",
		"запись cgroup: sess7 45 МБ\n",
		"простой IO cgroup: sess7 360 мс\n",
		"операции записи cgroup: sess7 2595 оп\n",
		"своп процессов: нет\n",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("нет %q в выводе:\n%s", want, text)
		}
	}
	if !regexp.MustCompile(`(?m)^\d\d:\d\d:\d\d  io full `).MatchString(text) {
		t.Errorf("формат строки секунды:\n%s", text)
	}
	out.Reset()
	if err := a.ioAt(dir, base.Add(-24*time.Hour), time.Minute); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(out.String(), "нет данных в окне\nближайший снимок: ") {
		t.Fatalf("пустое окно:\n%s", out.String())
	}
}

func TestAtTimeUsesLocalTimezone(t *testing.T) {
	now := time.Date(2026, 10, 28, 23, 10, 0, 0, time.FixedZone("MSK", 3*3600))
	got, err := parseIOTime("12:05", now)
	if err != nil || !got.Equal(time.Date(2026, 10, 28, 12, 5, 0, 0, now.Location())) {
		t.Fatalf("today's hour = %s, err=%v", got, err)
	}
	rfc := "2026-10-27T12:05:06+03:00"
	got, err = parseIOTime(rfc, now)
	wantRFC, _ := time.Parse(time.RFC3339, rfc)
	if err != nil || !got.Equal(wantRFC) {
		t.Fatalf("RFC3339 time = %s, err=%v", got, err)
	}
	if _, err := parseIOTime("21.12", now); err != nil {
		t.Fatalf("date = error %v", err)
	}
	got, err = parseIOTime("15:04:05", now)
	if err != nil {
		t.Fatal(err)
	}
	if want := time.Date(2026, 10, 28, 15, 4, 5, 0, now.Location()); !got.Equal(want) {
		t.Fatalf("время %s, хотели %s", got, want)
	}
	if _, err := parseIOTime("вчера", now); err == nil {
		t.Fatal("непонятное время — должна быть ошибка")
	}
	for _, relative := range []string{"3d", "30m", "90s"} {
		if _, err := parseIOTime(relative, now); err == nil || !strings.Contains(err.Error(), "назад") {
			t.Errorf("%s error = %v, want clear rejection of relative time", relative, err)
		}
	}
}

// alertCase — длинный случай с виновником sess7.
func alertCase(at time.Time, ms int64) iowatch.Case {
	return iowatch.Case{Start: at, End: at.Add(time.Duration(ms) * time.Millisecond), DurMS: ms, IdleMS: ms * 3 / 4, PeakMS: 99,
		IOFullMS: ms * 3 / 4, SwapIn: 1200, WriteB: 300 << 20, WAwaitMS: 40, InFlight: 30,
		Culprits: &iowatch.Culprit{From: at.Add(-5 * time.Second), Main: "/user.slice/agent-sess7-1.scope", MainProc: "dd",
			ProcWrite: []iowatch.Ranked{{Name: "dd(2)", Value: 300 << 20}}, CgroupWrite: []iowatch.Ranked{{Name: "sess7", Value: 300 << 20}}}}
}

// Сводки переживают перезапуск: остановка пишет файл, старт читает; старше cases_keep — не берутся;
// битый файл откладывается, история начинается заново.
func TestCasesSurviveRestartKeepAndBrokenFile(t *testing.T) {
	a, _ := testIOApp(t)
	var logged bytes.Buffer
	a.log = slog.New(slog.NewTextHandler(&logged, nil))
	now := time.Now()
	s := testIOService(t, a)
	s.cfg = iowatch.Default()
	s.cases = []iowatch.Case{{Start: now.Add(-15 * 24 * time.Hour)}, {Start: now.Add(-time.Hour), DurMS: 2500}}
	if err := iowatch.SaveCases(s.path, s.kept(now)); err != nil {
		t.Fatal(err)
	}
	next := testIOService(t, a)
	next.load()
	if len(next.cases) != 1 || next.cases[0].DurMS != 2500 {
		t.Fatalf("после перезапуска: %+v", next.cases)
	}
	if err := os.WriteFile(s.path, []byte("{битая\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	broken := testIOService(t, a)
	broken.load()
	moved, _ := filepath.Glob(s.path + ".broken")
	if len(broken.cases) != 0 || len(moved) != 1 || !strings.Contains(logged.String(), "файл отложен") {
		t.Fatalf("битый файл: cases=%d, отложено %v, журнал:\n%s", len(broken.cases), moved, logged.String())
	}
}

func TestReportTextAndJSONFromFile(t *testing.T) {
	a, out := testIOApp(t)
	path := filepath.Join(t.TempDir(), "cases.jsonl")
	base := time.Now().Add(-2 * time.Hour).Truncate(time.Hour)
	quiet := iowatch.Case{Start: base.Add(30 * time.Minute), DurMS: 1100, IdleMS: 1000, Quiet: true,
		Culprits: &iowatch.Culprit{CgroupIdle: []iowatch.Ranked{{Name: "thinkfan", Value: 1000}}}}
	capped := alertCase(base.Add(40*time.Minute), 12600)
	capped.IdleMS, capped.Capped, capped.OutsideIdleMS = 8100, true, 51
	capped.Culprits.CappedIdle = []iowatch.Ranked{{Name: "run-p2016228-i69065841.scope", Value: 9133}}
	cases := []iowatch.Case{{Start: base, DurMS: 100, IdleMS: 60}, alertCase(base.Add(time.Minute), 2500), quiet, capped, alertCase(base.Add(time.Hour), 700)}
	if err := iowatch.SaveCases(path, cases); err != nil {
		t.Fatal(err)
	}
	if err := a.ioReport(context.Background(), path, false, base.Add(-time.Minute), time.Now(), 0, "", false); err != nil {
		t.Fatal(err)
	}
	text := out.String()
	for _, want := range []string{": 3, простой всего 2,5 с\n", "по длительности: <300 мс 1 · 300–500 мс 0 · 0,5–1 с 1 · 1–2 с 0 · 2–5 с 1 · ≥5 с 0\n",
		"  " + base.Format("02.01 15:00") + "  2 / 1 / 2,5 с\n", "главная cgroup (случаев): sess7 2\n", "запись процессов: dd 600 МБ в 2\n",
		"самые длинные:\n- " + base.Add(time.Minute).Format("02.01 15:04:05") + ", 2,5 с",
		"тихих (простой без обмена с диском, не фриз): 1, простой 1,0 с; кто ждал (случаев от 500 мс): thinkfan 1\n",
		"под потолком io.max (ждали придержанный потолком IO, остальные — нет; не фриз): 1, простой 8,1 с; чей потолок: run-p2016228-i69065841.scope 1\n"} {
		if !strings.Contains(text, want) {
			t.Errorf("нет %q в итоге:\n%s", want, text)
		}
	}
	out.Reset()
	if err := a.ioReport(context.Background(), path, false, base.Add(-time.Minute), time.Now(), time.Second, "", true); err != nil {
		t.Fatal(err)
	}
	var sum iowatch.Summary
	if err := json.Unmarshal(out.Bytes(), &sum); err != nil || sum.Total != 3 || len(sum.Cases) != 1 || sum.Min != 1000 || len(sum.Hours) != 2 ||
		sum.Quiet != 1 || len(sum.QuietWho) != 1 || sum.Capped != 1 || sum.CappedIdleMS != 8100 || len(sum.CappedWho) != 1 {
		t.Fatalf("JSON: %+v %v", sum, err)
	}
}

func TestReportShowsDiscardAndFlushOnlyWhenPresent(t *testing.T) {
	a, out := testIOApp(t)
	path := filepath.Join(t.TempDir(), "cases.jsonl")
	base := time.Now().Add(-2 * time.Hour).Truncate(time.Hour)
	withIO := alertCase(base, 3000)
	withIO.DiscardOps, withIO.DiscardMS = 7, 300
	withIO.Flushes, withIO.FlushMS = 2, 15
	withoutIO := iowatch.Case{Start: base.Add(time.Minute), End: base.Add(time.Minute + time.Second), DurMS: 1000,
		Culprits: &iowatch.Culprit{Main: "/user.slice/agent-sess7-1.scope"}}
	withoutIO.Flushes = 9 // flush_ms у старой сводки неизвестно; строка должна остаться прежней.
	if err := iowatch.SaveCases(path, []iowatch.Case{withIO, withoutIO}); err != nil {
		t.Fatal(err)
	}
	if err := a.ioReport(context.Background(), path, false, base.Add(-time.Minute), time.Now(), 0, "", false); err != nil {
		t.Fatal(err)
	}
	text := out.String()
	if !strings.Contains(text, "discard 7 ops, задержки 300 мс") {
		t.Errorf("report не показывает discard:\n%s", text)
	}
	if strings.Contains(text, "; flush ") {
		t.Errorf("flush дублируется в строке случая:\n%s", text)
	}
	wantUnchanged := withoutIO.Start.Format("02.01 15:04:05") + ", 1,0 с (простой 0 мс, io; пик шага 0 мс), главная cgroup sess7"
	if got := ioCaseLine(&withoutIO); got != wantUnchanged {
		t.Errorf("строка без discard/flush изменилась: получено %q, ожидалось %q", got, wantUnchanged)
	}
	out.Reset()
	if err := a.ioReport(context.Background(), path, false, base.Add(-time.Minute), time.Now(), 0, "", true); err != nil {
		t.Fatal(err)
	}
	var sum iowatch.Summary
	if err := json.Unmarshal(out.Bytes(), &sum); err != nil {
		t.Fatal(err)
	}
	var got *iowatch.Case
	for i := range sum.Cases {
		if sum.Cases[i].DiscardOps != 0 {
			got = &sum.Cases[i]
		}
	}
	if got == nil || got.DiscardOps != 7 || got.DiscardMS != 300 || got.Flushes != 2 || got.FlushMS != 15 {
		t.Fatalf("JSON report: %+v", sum.Cases)
	}
}

// report -since/-until в формах series (30m, ЧЧ:ММ, RFC3339) — окно [since, until); -who — случаи, где подстрока в главной
// cgroup, топах процессов или их cmdline, и в тексте, и в -json; until раньше since — ошибка. У случая «в основном
// чтение» в «самых длинных» — топ чтения, у остальных — записи (08.11 04:25:48: текст называл chrome 4 МБ записи, а
// читал ugrep 3 355 МБ).
func TestReportUntilWhoAndReadersOfLongest(t *testing.T) {
	a, out := testIOApp(t)
	path := filepath.Join(t.TempDir(), "cases.jsonl")
	base := time.Now().Add(-2 * time.Hour).Truncate(time.Hour)
	reader := alertCase(base.Add(30*time.Minute), 3000)
	reader.Culprits.Main, reader.Culprits.MainRead, reader.Culprits.MainWrite = "/user.slice/agent-dream-1.scope", 3355<<20, 4<<20
	reader.Culprits.ProcWrite = []iowatch.Ranked{{Name: "chrome(5788)", Value: 4 << 20}}
	reader.Culprits.ProcRead = []iowatch.Ranked{{Name: "2.1.319(2244828)", Value: 3355 << 20}}
	reader.Culprits.ProcessDetails = map[string]iowatch.ProcessDetails{"2.1.319(2244828)": {Cmdline: "ugrep -r x /home/aisee/.claude/projects"}}
	writer := alertCase(base, 2500)
	writer.Culprits.ProcRead = []iowatch.Ranked{{Name: "cat(3)", Value: 1 << 20}}
	writer.Culprits.ProcessDetails = map[string]iowatch.ProcessDetails{"dd(2)": {Cmdline: "dd if=/dev/zero"}}
	if err := iowatch.SaveCases(path, []iowatch.Case{writer, reader, alertCase(base.Add(2*time.Hour), 2600)}); err != nil {
		t.Fatal(err)
	}
	report := func(args ...string) iowatch.Summary {
		t.Helper()
		out.Reset()
		if err := a.ioCmd(context.Background(), append([]string{"report", "-file", path, "-json"}, args...)); err != nil {
			t.Fatal(err)
		}
		var sum iowatch.Summary
		if err := json.Unmarshal(out.Bytes(), &sum); err != nil {
			t.Fatal(err)
		}
		return sum
	}
	since, until := base.Add(-time.Minute).Format(time.RFC3339), base.Add(time.Hour).Format(time.RFC3339)
	if sum := report("-since", since, "-until", until); sum.Total != 2 || !sum.Until.Equal(base.Add(time.Hour)) {
		t.Errorf("окно до %s: %d случаев, until %s", until, sum.Total, sum.Until)
	}
	if sum := report("-since", "4h", "-until", "1h"); sum.Total != 2 || !sum.Since.Before(base) {
		t.Errorf("-since 4h -until 1h: %d случаев, %s — %s", sum.Total, sum.Since, sum.Until)
	}
	if sum := report("-since", "3h1m", "-until", "1h"); sum.Total != 2 { // Go Duration — как -since report до 10.11
		t.Errorf("-since 3h1m: %d случаев, %s — %s", sum.Total, sum.Since, sum.Until)
	}
	if sum := report("-since", since, "-who", "ugrep"); sum.Total != 1 || len(sum.Cases) != 1 || !sum.Cases[0].Start.Equal(reader.Start) {
		t.Errorf("-who ugrep: %d случаев %+v", sum.Total, sum.Cases)
	}
	if sum := report("-since", since, "-who", "sess7"); sum.Total != 2 {
		t.Errorf("-who sess7 (главная cgroup): %d случаев", sum.Total)
	}
	if err := a.ioCmd(context.Background(), []string{"report", "-file", path, "-since", "10m", "-until", "1h"}); err == nil {
		t.Error("until раньше since — не ошибка")
	}
	for _, bad := range [][]string{{"-since", "bogus"}, {"-since", "1h", "-until", "bogus"}} {
		if err := a.ioCmd(context.Background(), append([]string{"report", "-file", path}, bad...)); err == nil {
			t.Errorf("%v — не ошибка, а пустое окно", bad)
		}
	}
	if sum := report("-since", since, "-until", since); sum.Total != 0 { // пустое окно — не ошибка
		t.Errorf("until = since: %d случаев", sum.Total)
	}
	if _, _, err := ioWindow("23:59", "", time.Date(2026, 11, 10, 0, 30, 0, 0, time.Local)); err == nil || !strings.Contains(err.Error(), "в будущем") {
		t.Errorf("будущий -since без -until: %v", err)
	}
	out.Reset()
	if err := a.ioCmd(context.Background(), []string{"report", "-file", path, "-since", since, "-until", until}); err != nil {
		t.Fatal(err)
	}
	text := out.String()
	for _, want := range []string{"(в основном чтение)\n  чтение процессов: 2.1.319(2244828) 3355 МБ\n  cmd 2.1.319(2244828): ugrep",
		"sess7\n  запись процессов: dd(2) 300 МБ\n  cmd dd(2): dd if=/dev/zero\n"} {
		if !strings.Contains(text, want) {
			t.Errorf("нет %q в итоге:\n%s", want, text)
		}
	}
	if strings.Contains(text, "  запись процессов: chrome(5788)") || strings.Contains(text, "  чтение процессов: cat(3)") {
		t.Errorf("у читателя — запись или у писателя — чтение:\n%s", text)
	}
}

// Старые снимки событий — через тот же Recorder в сводки; в файл службы — только при остановленной
// службе (в тесте её нет), с -remove снимки удаляются, ручные остаются. Не файл службы — службу не спрашивают:
// systemctl в PATH подменён и оставляет метку.
func TestImportEventSnapshotsToCases(t *testing.T) {
	a, out := testIOApp(t)
	bin := t.TempDir()
	called := filepath.Join(bin, "called")
	if err := os.WriteFile(filepath.Join(bin, "systemctl"), []byte("#!/bin/sh\n: >'"+called+"'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	dir := filepath.Join(t.TempDir(), "events")
	base := time.Now().Add(-time.Hour).Truncate(time.Second)
	var buf bytes.Buffer
	for i := range 40 {
		at := base.Add(time.Duration(i) * 100 * time.Millisecond)
		step := iowatch.Step{At: at}
		if i >= 5 && i < 15 {
			step.IOFullUS = 90_000
		}
		if err := iowatch.WriteRecord(&buf, iowatch.Record{Kind: iowatch.KindStep, Step: step}); err != nil {
			t.Fatal(err)
		}
		if i%10 == 0 {
			if err := iowatch.WriteRecord(&buf, iowatch.Record{Kind: iowatch.KindDetail, Step: iowatch.Step{At: at,
				Processes: []iowatch.Process{{PID: 7, Comm: "rm", WriteBytes: 1 << 20}}}}); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	event, manual := filepath.Join(dir, base.Format("2006-01-02T150405.000")+".jsonl"), filepath.Join(dir, iowatch.ManualName(base))
	for _, p := range []string{event, manual} {
		if err := os.WriteFile(p, buf.Bytes(), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	path := filepath.Join(t.TempDir(), "cases.jsonl")
	if err := a.ioImport(dir, path, false, true); err != nil {
		t.Fatal(err)
	}
	got, err := iowatch.LoadCases(path)
	if err != nil || len(got) != 1 || got[0].DurMS != 1000 || got[0].Culprits == nil || got[0].Culprits.ProcWrite[0].Name != "rm(7)" {
		t.Fatalf("случаи: %+v %v", got, err)
	}
	if _, err := os.Stat(event); !os.IsNotExist(err) {
		t.Fatalf("снимок события не удалён: %v", err)
	}
	if _, err := os.Stat(manual); err != nil || !strings.Contains(out.String(), "снимков 1, случаев 1") {
		t.Fatalf("ручной снимок: %v; вывод %q", err, out.String())
	}
	if _, err := os.Stat(called); err == nil {
		t.Error("не файл службы, а systemctl вызван")
	}
}

// liveLead — сессия lead в реестре a: pid этого процесса и абстрактный сокет; канал отдаёт письма по мере приёма, все
// соединения.
func liveLead(t *testing.T, a *app) <-chan string {
	t.Helper()
	ln := registerLiveLead(t, a)
	got := make(chan string, 32)
	go func() {
		defer close(got)
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			b, err := io.ReadAll(conn)
			if err != nil {
				got <- err.Error()
			} else {
				got <- string(b)
			}
			_ = conn.Close() // после канала: вернувшаяся отправка значит, что письмо уже в нём
		}
	}()
	return got
}

// registerLiveLead заводит сессию lead и её абстрактный Unix-сокет.
func registerLiveLead(t *testing.T, a *app) net.Listener {
	t.Helper()
	st, err := proc.ReadStat("/proc", os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	sock := fmt.Sprintf("@aguard-test-%d-%d", os.Getpid(), time.Now().UnixNano())
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	a.reg = session.Registry{Dir: filepath.Join(t.TempDir(), "sessions"), ProcRoot: "/proc"}
	info, err := json.Marshal(session.Info{Pid: os.Getpid(), ProcStart: st.Start, Name: "lead", SocketPath: sock})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(a.reg.Dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(a.reg.Dir, strconv.Itoa(os.Getpid())+".json"), info, 0o600); err != nil {
		t.Fatal(err)
	}
	return ln
}

// Нет диска: предупреждение один раз, повтор — через сутки.
func TestIONoDeviceWarnsDaily(t *testing.T) {
	a, _ := testIOApp(t)
	var logged bytes.Buffer
	a.log = slog.New(slog.NewTextHandler(&logged, nil))
	s := testIOService(t, a)
	now := time.Now()
	for i := range 3 {
		s.warnEvery(now.Add(time.Duration(i)*time.Hour), "device", ioNoDeviceEvery, "нет диска", iowatch.ErrNoDevice)
	}
	s.warnEvery(now.Add(25*time.Hour), "device", ioNoDeviceEvery, "нет диска", iowatch.ErrNoDevice)
	if n := strings.Count(logged.String(), "level=WARN"); n != 2 {
		t.Fatalf("предупреждений %d:\n%s", n, logged.String())
	}
}

func TestIOVRateReadWarningIsHourly(t *testing.T) {
	a, _ := testIOApp(t)
	var logged bytes.Buffer
	a.log = slog.New(slog.NewTextHandler(&logged, nil))
	s := testIOService(t, a)
	now := time.Now()
	for _, at := range []time.Time{now, now.Add(30 * time.Minute), now.Add(time.Hour)} {
		s.sampleErrAt(at, "vrate", errors.New("io.stat unavailable"))
	}
	if got := strings.Count(logged.String(), "level=WARN"); got != 2 {
		t.Fatalf("ожидали предупреждения раз в час, получили %d:\n%s", got, logged.String())
	}
}

func TestIORecordSampleWarningsAreHourlyPerKind(t *testing.T) {
	a, _ := testIOApp(t)
	var logged bytes.Buffer
	a.log = slog.New(slog.NewTextHandler(&logged, nil))
	s := &ioRecordSink{a: a}
	now := time.Now()
	for _, sample := range []struct {
		after time.Duration
		label string
	}{{0, "start"}, {30 * time.Minute, "30 minutes"}, {55 * time.Minute, "55 minutes"}, {time.Hour, "one hour"}} {
		s.sampleErrAt(now.Add(sample.after), "vrate", errors.New("vrate "+sample.label))
	}
	s.sampleErrAt(now.Add(30*time.Minute), "detail", errors.New("partial"))
	s.sampleErr("fast", errors.New("unavailable"))
	s.sampleErr("fast", errors.New("still unavailable"))
	text := logged.String()
	if got := strings.Count(text, "level=WARN"); got != 4 || !strings.Contains(text, "vrate start") || !strings.Contains(text, "vrate one hour") ||
		strings.Contains(text, "vrate 30 minutes") || strings.Contains(text, "vrate 55 minutes") {
		t.Fatalf("vrate должно предупреждать в начале и через час, повторы на 30 и 55 мин должны подавляться (WARN=%d):\n%s", got, text)
	}
}

// Цикл io — не safePass: проход отмечает сам, раз в ioPassEvery, иначе отчёт и страница Сна видят
// «ни одного прохода» (29.10).
func TestIOStepNotesPassEveryMinute(t *testing.T) {
	a, _ := testIOApp(t)
	s := testIOService(t, a)
	s.cfg = iowatch.Default()
	s.rec = iowatch.NewRecorder(s.cfg)
	base := time.Now()
	for i := range 1500 { // 2,5 мин шагов по 100 мс
		s.step(iowatch.Step{At: base.Add(time.Duration(i) * 100 * time.Millisecond)})
	}
	a.flush()
	passes := 0
	if _, err := activity.NewStore(filepath.Join(a.home, "activity")).Read(time.Time{}, func(r *activity.Record) {
		if r.Watcher == "io" && r.Kind == activity.KindPass {
			passes += r.Count
		}
	}); err != nil {
		t.Fatal(err)
	}
	if passes != 3 {
		t.Fatalf("отметок прохода io за 2,5 мин: %d, ждал 3", passes)
	}
}

func TestIOCaseIncludesProcessCommand(t *testing.T) {
	c := alertCase(time.Date(2026, 10, 31, 12, 0, 0, 0, time.Local), 7400)
	c.Culprits.ProcWrite = []iowatch.Ranked{{Name: "dd(10)", Value: 40}, {Name: "cp(12)", Value: 30}, {Name: "rg(13)", Value: 20}, {Name: "tar(14)", Value: 10}}
	c.Culprits.ProcRead = []iowatch.Ranked{{Name: "cat(11)", Value: 20}}
	c.Culprits.ProcessDetails = map[string]iowatch.ProcessDetails{
		"dd(10)":  {Cmdline: "dd --write", CWD: "/workspace/project"},
		"cp(12)":  {Cmdline: "cp a b"},
		"rg(13)":  {Cmdline: "rg needle"},
		"tar(14)": {Cmdline: "tar cf x"},
		"cat(11)": {Cmdline: "cat input"},
	}
	// aguard io report: под самыми длинными случаями — команды топ-3 записи; случай без команд (до 31.10) — без строки процессов.
	old := alertCase(time.Date(2026, 10, 30, 12, 0, 0, 0, time.Local), 3000)
	old.Culprits.ProcWrite = []iowatch.Ranked{{Name: "go(5)", Value: 10}}
	var b strings.Builder
	writeIOReport(&b, &iowatch.Summary{Total: 2, Cases: []iowatch.Case{c, old}, Min: 1000})
	text := b.String()
	for _, want := range []string{"  cmd dd(10): dd --write (в /workspace/project)\n", "  cmd rg(13): rg needle\n"} {
		if !strings.Contains(text, want) {
			t.Errorf("итог без команды %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "tar cf x") || strings.Contains(text, "go(5)") {
		t.Errorf("итог: команда вне топ-3 или процессы случая без команд:\n%s", text)
	}

	// aguard io at: итог окна с командой ушедшего процесса.
	b.Reset()
	writeIOSummary(&b, iowatch.Window{Details: []iowatch.Step{{Processes: []iowatch.Process{
		{PID: 10, Start: 1, Comm: "dd", WriteBytes: 4096, Cmdline: "dd --write", CWD: "/workspace/project"}}}}})
	if !strings.Contains(b.String(), "  cmd dd(10): dd --write (в /workspace/project)\n") {
		t.Errorf("aguard io at без команды:\n%s", b.String())
	}
}

// Письмо называет фон ядра и помечает io.stat, набранный чужим коммитом по fsync; своя запись в пределах — без пометки.
func TestIOCaseLineShowsLowIocostVRate(t *testing.T) {
	rate := 30.0
	before := 142.0
	c := iowatch.Case{Start: time.Now(), VRateMin: &rate, VRateBeforeCase: &before}
	line := ioCaseLine(&c)
	if !strings.Contains(line, "iocost vrate до 30 % (за 5 с до — 142 %)") {
		t.Fatalf("строка случая без vrate: %s", line)
	}
	rate = 100
	if line := ioCaseLine(&c); strings.Contains(line, "iocost vrate") {
		t.Fatalf("для vrate >= 100%% показали сообщение: %s", line)
	}
}

func TestCloneWriterAppearsInReportLine(t *testing.T) {
	c := iowatch.Case{Start: time.Now(), Culprits: &iowatch.Culprit{CloneWriters: []iowatch.CloneWriter{
		{Name: "python3(42)", WChar: 300 << 20},
	}, CloneWriterOthers: 1}}
	line := ioCaseLine(&c)
	if !strings.Contains(line, "вероятно, клон файлов (copy_file_range): python3(42) и ещё 1 процесса") ||
		!strings.Contains(line, "так виден только клон через copy_file_range") {
		t.Fatalf("report line missing clone attribution: %s", line)
	}
	c.Culprits.CloneWriters[0].RChar = 200 << 20
	if line := ioCaseLine(&c); !strings.Contains(line, "возможно, клон файлов") {
		t.Fatalf("comparable rchar was not qualified: %s", line)
	}
}

func TestWriteIOSeriesShowsVRateAndUnknown(t *testing.T) {
	known, last := 1.15, 0.29
	rows := []iowatch.MachineSecondFileRow{
		iowatch.MachineSecondFileRowOf(iowatch.MachineSecond{At: time.Now(), VRateMin: &known, VRateLast: &last}),
		iowatch.MachineSecondFileRowOf(iowatch.MachineSecond{At: time.Now().Add(time.Second)}),
	}
	var out bytes.Buffer
	writeIOSeries(&out, rows)
	if text := out.String(); !strings.Contains(text, "vrate min/last 1,15/0,29 %") || !strings.Contains(text, "vrate min/last нет данных") {
		t.Fatalf("строка ряда не показывает vrate/нет данных:\n%s", text)
	}
}

func TestIOCaseLineNamesForeignFirst(t *testing.T) {
	c := alertCase(time.Date(2026, 10, 30, 12, 15, 12, 0, time.Local), 7400)
	c.Culprits.Foreign = iowatch.Ranked{Name: "docker.service", Value: 900 << 20}
	if line := ioCaseLine(&c); !strings.Contains(line, "чужая cgroup docker.service (чужой uid, I/O по io.stat): 900 МБ; главная cgroup sess7") {
		t.Errorf("шапка не называет чужую cgroup первой: %s", line)
	}
}

func TestIOCaseCleanerAttribution(t *testing.T) {
	base := time.Date(2026, 11, 3, 1, 20, 0, 0, time.Local)
	c := alertCase(base, 2100)
	c.Culprits.MainValue = 100 << 20
	c.Culprits.DeviceWrite, c.Culprits.KernelWrite, c.Culprits.CleanerMS = 1000<<20, 960<<20, 2000
	want := "удаление снапшотов btrfs (btrfs-cleaner, CPU 2000 мс за окно): фон ядра 960 МБ, 96% записи устройства; главная cgroup sess7"
	if got := ioCaseAttribution(&c); got != want {
		t.Fatalf("подпись cleaner: %s", got)
	}
	c.Culprits.CleanerMS = 0
	if got := ioCaseAttribution(&c); !strings.HasPrefix(got, "фон ядра (writeback, коммит btrfs)") {
		t.Fatalf("без CPU cleaner должен остаться фон ядра: %s", got)
	}
	c.Culprits.CleanerMS, c.Culprits.MainValue = 2000, 970<<20
	if got := ioCaseAttribution(&c); got != "главная cgroup sess7" {
		t.Fatalf("без перевеса ядра должна остаться главная cgroup: %s", got)
	}
}

func TestIOCaseAttributionWithoutMainAndReadMostly(t *testing.T) {
	base := time.Date(2026, 11, 3, 1, 20, 0, 0, time.Local)
	c := alertCase(base, 2100)
	c.Culprits.Main = ""
	c.Culprits.MainValue = 0
	c.Culprits.KernelWrite = 500 << 20
	if got, want := ioCaseAttribution(&c), "фон ядра (writeback, коммит btrfs): 500 МБ, 0% записи устройства"; got != want {
		t.Fatalf("подпись фона ядра без главной: %q, want %q", got, want)
	}
	c.Culprits.KernelWrite = 0
	c.Culprits.CgroupSwapIn = []iowatch.Ranked{{Name: "victim-a", Value: 30}, {Name: "victim-b", Value: 20}, {Name: "victim-c", Value: 10}, {Name: "victim-d", Value: 1}}
	if got, want := ioCaseAttribution(&c), "главной нет, жертвы вытеснения: victim-a, victim-b, victim-c"; got != want {
		t.Fatalf("подпись жертв вытеснения: %q, want %q", got, want)
	}
	c.Culprits.CgroupSwapIn = nil
	if got := ioCaseAttribution(&c); got != "" {
		t.Fatalf("без главной и признаков виновника ожидалась пустая подпись, получено %q", got)
	}
	c.Culprits.KernelWrite, c.Culprits.CleanerMS = 500<<20, 100
	if got := ioCaseAttribution(&c); !strings.HasPrefix(got, "удаление снапшотов btrfs (") || strings.Contains(got, "главная cgroup") {
		t.Fatalf("снапшоты без главной: %q", got)
	}

	c = alertCase(base, 2100)
	c.Culprits.MainRead, c.Culprits.MainWrite = 200, 100
	if got, want := ioCaseAttribution(&c), "главная cgroup sess7 (в основном чтение)"; got != want {
		t.Fatalf("подпись читающей главной: %q, want %q", got, want)
	}
}

func TestIOCaseForeignWithoutMainAttribution(t *testing.T) {
	c := alertCase(time.Now(), 2100)
	c.Culprits.Main = ""
	c.Culprits.MainValue = 0
	c.Culprits.Foreign = iowatch.Ranked{Name: "postgresql.service", Value: 12 << 20}
	c.Culprits.CgroupSwapIn = []iowatch.Ranked{{Name: "victim", Value: 25_600}}
	want := "чужая cgroup postgresql.service (чужой uid, I/O по io.stat): 12 МБ"
	if got := ioCaseAttribution(&c); got != want {
		t.Fatalf("подпись чужой cgroup без главной: %q, want %q", got, want)
	}
}

func TestIOCaseOldJSONWithoutMainMeasures(t *testing.T) {
	const data = `{"main":"/user.slice/agent-old-1.scope","main_value":1048576}`
	var culprit iowatch.Culprit
	if err := json.Unmarshal([]byte(data), &culprit); err != nil {
		t.Fatal(err)
	}
	c := iowatch.Case{Culprits: &culprit}
	if got, want := ioCaseAttribution(&c), "главная cgroup old"; got != want {
		t.Fatalf("подпись старого случая: %q, want %q", got, want)
	}
	encoded, err := json.Marshal(&culprit)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &fields); err != nil {
		t.Fatal(err)
	}
	if _, ok := fields["main_write"]; ok {
		t.Fatalf("повторная сериализация добавила main_write: %s", encoded)
	}
	if _, ok := fields["main_read"]; ok {
		t.Fatalf("повторная сериализация добавила main_read: %s", encoded)
	}
}

func TestIOCaseSwapInLabelsIdentifyVictims(t *testing.T) {
	c := alertCase(time.Now(), 2100)
	c.Culprits.CgroupSwapIn = []iowatch.Ranked{{Name: "victim", Value: 25}}
	var report strings.Builder
	writeIOReport(&report, &iowatch.Summary{Total: 1, Cases: []iowatch.Case{c}, Culprits: iowatch.SumCulprit{
		CgroupSwapIn: []iowatch.RankedCases{{Name: "victim", Value: 25, Cases: 1}},
	}})
	if !strings.Contains(report.String(), "жертвы вытеснения: victim") || strings.Contains(report.String(), "своп cgroup") {
		t.Fatalf("сводка не обозначает swap-in как жертву вытеснения:\n%s", report.String())
	}
}

func TestIOCaseAttribution(t *testing.T) {
	base := time.Date(2026, 10, 30, 12, 15, 12, 0, time.Local)
	t.Run("ядро больше главной", func(t *testing.T) {
		c := alertCase(base, 7400)
		c.Culprits.MainValue = 100 << 20
		c.Culprits.DeviceWrite, c.Culprits.KernelWrite = 847<<20, 383<<20
		line := ioCaseLine(&c)
		if !strings.Contains(line, "фон ядра (writeback, коммит btrfs): 383 МБ, 45% записи устройства; главная cgroup sess7") {
			t.Fatalf("шапка не называет фон ядра первым: %s", line)
		}
	})
	const head = "30.10 12:15:12, 7,4 с (простой 5,5 с, io; пик шага 99 мс), "
	kernel := head + "фон ядра (writeback, коммит btrfs): 383 МБ, 45% записи устройства; главная cgroup sess7"
	foreign := head + "чужая cgroup snapperd (чужой uid, I/O по io.stat): 870 МБ; главная cgroup sess7"
	mainOnly := head + "главная cgroup sess7"
	// Foreign в случае — только больше меры главной (ForeignOver); MainValue 0 — случай до 31.10 без меры главной.
	for _, tc := range []struct {
		name                 string
		mainMB, kernelMB, fr int64
		want                 string
	}{
		{"ядро больше главной", 100, 383, 0, kernel},
		{"ядро равно главной", 383, 383, 0, mainOnly},
		{"главная больше ядра", 900, 383, 0, mainOnly},
		{"чужая больше главной", 560, 0, 870, foreign},
		{"ядро больше главной, чужая больше ядра", 100, 383, 870, foreign},
		{"ядро больше главной и чужой", 100, 383, 300, kernel},
		{"ядро больше главной и равно чужой", 100, 383, 383, kernel},
		{"старый случай: ядро больше чужой", 0, 383, 300, kernel},
		{"старый случай: чужая больше ядра", 0, 383, 870, foreign},
		{"старый случай без чужой", 0, 383, 0, mainOnly},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := alertCase(base, 7400)
			c.Culprits.MainValue = tc.mainMB << 20
			c.Culprits.DeviceWrite, c.Culprits.KernelWrite = 847<<20, tc.kernelMB<<20
			if tc.fr > 0 {
				c.Culprits.Foreign = iowatch.Ranked{Name: "snapperd", Value: tc.fr << 20}
			}
			if got := ioCaseLine(&c); got != tc.want {
				t.Fatalf("шапка:\nполучено: %s\nожидалось: %s", got, tc.want)
			}
		})
	}
}

func TestIOReconfigureRestartsForDetailIdle(t *testing.T) {
	a, _ := testIOApp(t)
	s := testIOService(t, a)
	s.cfg = iowatch.Default()
	s.rec = iowatch.NewRecorder(s.cfg)
	s.restart = func() {}
	next := s.cfg
	next.DetailIdle = policy.Duration(10 * time.Second)
	s.reconfigure(s.gen, next, nil)
	if !s.restarted {
		t.Fatal("смена detail_idle должна перестраивать цикл замера")
	}
}

// Сигнал службе — через systemd (`systemctl --user kill --kill-whom=main`), не kill(2) из процесса агента:
// agent-signal-guard отказывает агенту в сигнале чужому unit. systemctl подменён: пишет аргументы, MainPID —
// свой ребёнок sleep, который прямой сигнал оборвал бы.
func TestIOSignalViaSystemd(t *testing.T) {
	child := exec.Command("sleep", "30")
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = proc.StopChild(child.Process.Pid, 0, func() error { return child.Process.Kill() })
		_ = child.Wait()
	})
	bin := t.TempDir()
	calls := filepath.Join(bin, "calls")
	script := "#!/bin/sh\necho \"$*\" >>'" + calls + "'\n[ \"$2\" = show ] && echo " + strconv.Itoa(child.Process.Pid) + "\nexit 0\n"
	if err := os.WriteFile(filepath.Join(bin, "systemctl"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	if err := ioSignal(0); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(calls); strings.Contains(string(got), " kill ") {
		t.Errorf("сигнал 0 (служба запущена?) — systemctl kill; вызовы:\n%s", got)
	}
	if err := ioSignal(syscall.SIGUSR2); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(calls)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(got), "--user kill --kill-whom=main --signal=SIGUSR2 aguard.service") {
		t.Errorf("сигнал не через systemctl kill; вызовы:\n%s", got)
	}
	time.Sleep(50 * time.Millisecond)
	var ws syscall.WaitStatus
	if pid, _ := syscall.Wait4(child.Process.Pid, &ws, syscall.WNOHANG, nil); pid != 0 {
		t.Errorf("ребёнок получил сигнал напрямую: %v", ws)
	}
}
