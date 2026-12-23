package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/config"
	"github.com/aiseeq/aguard/internal/cpuwatch"
	"github.com/aiseeq/aguard/internal/forkguard"
	"github.com/aiseeq/aguard/internal/guide"
	"github.com/aiseeq/akit/v2/session"
)

func overloadClock(hour, minute int) time.Time {
	return time.Date(2026, 12, 23, hour, minute, 0, 0, time.Local)
}

// overloadApp — сторож с окном 02:00–09:00 и часами *at.
func overloadApp(t *testing.T, at *time.Time) (*app, *bytes.Buffer) {
	t.Helper()
	a := quietTestApp(t)
	var log bytes.Buffer
	a.log = slog.New(slog.NewTextHandler(&log, nil))
	a.quietRuntime.overload = config.QuietOverload
	a.now = func() time.Time { return *at }
	a.bootTime = func() (time.Time, error) { return at.Add(-48 * time.Hour), nil }
	return a, &log
}

func TestOverloadWindowMutesOnlyOverloadLetters(t *testing.T) {
	var at time.Time
	a, _ := overloadApp(t, &at)
	received := liveNamed(t, a, "lead")["lead"]
	alive, err := a.reg.Alive()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		hour, minute int
		kind         guide.Kind
		muted        bool
	}{
		{1, 59, "cpu.summary", false}, {2, 0, "cpu.summary", true}, {8, 59, "cpu.owner", true}, {9, 0, "cpu.summary", false},
		{4, 0, "cpu.day", true}, {4, 0, "cpu.stray", true}, {4, 0, "cpu.stray_copy", true}, {4, 0, "io.urgent", true},
		{4, 0, "io.machine", true}, {4, 0, "forkguard.warned", true}, {4, 0, "forkguard.stopped", false}, {4, 0, "btrfs.threshold", false},
		{4, 0, "cpu.underload", false}, {4, 0, "queue.wake", false}, {4, 0, "night.digest", false},
		{4, 0, "liveness.stuck", false}, {4, 0, "disk.low_free", false}, {4, 0, "pressure.failure", false},
	} {
		at = overloadClock(tc.hour, tc.minute)
		if _, ok := guide.Lookup(tc.kind); !ok {
			t.Fatalf("вида %s нет в справочнике", tc.kind)
		}
		err := a.sendAlive(alive, "lead", false, tc.kind, "письмо")
		if tc.muted {
			if !errors.Is(err, errOverloadQuiet) || !quietOnly(err) {
				t.Errorf("%s %s: ожидалось молчание, err=%v", at.Format("15:04"), tc.kind, err)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s %s: %v", at.Format("15:04"), tc.kind, err)
			continue
		}
		select {
		case <-received:
		case <-time.After(5 * time.Second):
			t.Fatalf("%s %s: письмо не пришло", at.Format("15:04"), tc.kind)
		}
	}
	at = overloadClock(4, 0)
	if err := a.sendUrgent(alive, "lead", false, "ceiling.oom", "авария"); err != nil {
		t.Fatalf("авария в ночном окне: %v", err)
	}
	<-received
}

// Ночная перегрузка не даёт дневного письма ни ночью, ни в 09:00; архив суток её помнит; дневная — даёт, без ночных минут.
func TestOverloadWindowKeepsNightOutOfDayLetter(t *testing.T) {
	at := overloadClock(2, 0)
	a, _ := overloadApp(t, &at)
	h := &cpuHost{win: cpuwatch.Host{Name: "local"}}
	var letters []string
	ops := dayOps(time.Time{}, 12, map[string]session.Info{"lead": {SocketPath: "l"}, "night": {SocketPath: "n"}, "day": {SocketPath: "d"}},
		func(string, string, string, time.Time, time.Time) (pastLoadResult, error) {
			return pastLoadResult{}, nil
		},
		func(to, msg string) error { letters = append(letters, to+": "+msg); return nil }, func(*cpuHost) error { return nil })
	round := func(minutes int, owner string) {
		t.Helper()
		for range minutes {
			s := &cpuwatch.Sample{Threads: 12, OverloadRatio: cpuwatch.DefaultOverloadRatio, CPULoads: dayLoads(owner)}
			s.Load.Avg1 = 99
			if err := a.cpuLoadLimitDayWithOps(&cpuwatch.Config{Mode: cpuwatch.ModeAlert, Lead: "lead"}, h, s, at, ops); err != nil {
				t.Fatal(err)
			}
			at = at.Add(time.Minute)
		}
	}
	round(60, "night")
	b, err := json.Marshal(h.day) // перезапуск демона посреди ночи
	if err != nil {
		t.Fatal(err)
	}
	h.day = loadLimitDay{}
	if err := json.Unmarshal(b, &h.day); err != nil {
		t.Fatal(err)
	}
	at = overloadClock(9, 0)
	round(loadLimitMinutes-1, "day")
	if len(letters) != 0 {
		t.Fatalf("письма о ночной перегрузке: %q", letters)
	}
	round(1, "day")
	if len(letters) != 2 {
		t.Fatalf("после дневной перегрузки писем %d, нужно 2 (lead и day): %q", len(letters), letters)
	}
	if got := strings.Join(letters, "\n"); strings.Contains(got, "night") || !strings.Contains(got, "держался 30 минут") {
		t.Fatalf("ночь попала в дневное письмо: %s", got)
	}
	at = overloadClock(0, 0).AddDate(0, 0, 1)
	round(1, "day")
	b, err = os.ReadFile(filepath.Join(a.dir("cpu"), "days.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var row cpuDayRecord
	if err := json.Unmarshal(bytes.TrimSpace(b), &row); err != nil {
		t.Fatal(err)
	}
	if row.Minutes != 90 || row.Episodes != 2 || row.Longest != 60 || row.Owners["night"] == 0 || row.Owners["day"] == 0 {
		t.Fatalf("архив суток неполон: %+v", row)
	}
}

func TestOverloadWindowDropsForkguardLetter(t *testing.T) {
	at := overloadClock(4, 0)
	a, log := overloadApp(t, &at)
	received := liveNamed(t, a, "lead")["lead"]
	a.forkguardAlive = a.reg.Alive
	a.forkguardLetter(forkguard.Decision{Unit: forkguard.Unit{Name: "worker-x-command.scope"}, Reason: "hard threshold"}, "ночная лавина", "lead")
	if n := len(a.forkguardHeldQueue().letters); n != 0 {
		t.Fatalf("ночное письмо отложено: %d", n)
	}
	at = overloadClock(9, 1)
	a.forkguardFlushHeld("lead")
	select {
	case msg := <-received:
		t.Fatalf("утреннее письмо о ночном случае: %s", msg)
	default:
	}
	if !strings.Contains(log.String(), "ночная лавина") {
		t.Fatalf("случая нет в журнале: %s", log)
	}
}

func TestOverloadWindowSkipsHeldForkguardFlush(t *testing.T) {
	at := overloadClock(1, 55)
	a, log := overloadApp(t, &at)
	a.forkguardAlive = a.reg.Alive
	if err := os.MkdirAll(a.dir("quiet"), 0o700); err != nil {
		t.Fatal(err)
	}
	state, err := json.Marshal(quietState{Until: overloadClock(2, 5), Why: "x", By: "y", At: at})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(a.quietPath(), state, 0o600); err != nil {
		t.Fatal(err)
	}
	a.forkguardHold(forkguardWarned, "lead", "отложенная лавина")
	if got := len(a.forkguardHeldQueue().letters); got != 1 {
		t.Fatalf("письмо до окна не отложено: %d", got)
	}
	attempts := 0
	a.forkguardSend = func(map[string]session.Info, string, bool, guide.Kind, string) error {
		attempts++
		return errOverloadQuiet
	}
	log.Reset()
	at = overloadClock(2, 10)
	for range 12 {
		a.forkguardFlushHeld("lead")
	}
	if log.Len() != 0 {
		t.Fatalf("в окне flush пишет в журнал: %s", log.String())
	}
	if attempts != 0 {
		t.Fatalf("flush пробовал доставить письмо %d раз в окне", attempts)
	}
	if got := len(a.forkguardHeldQueue().letters); got != 1 {
		t.Fatalf("письмо снято с паузы в окне: %d", got)
	}
}

// Об остановке задачи пишут и ночью: своей, на PC и отложенной тишиной; предупреждение рядом ждёт конца окна.
func TestOverloadWindowPassesForkguardStop(t *testing.T) {
	at := overloadClock(4, 0)
	a, _ := overloadApp(t, &at)
	received := liveNamed(t, a, "lead")["lead"]
	a.forkguardAlive = a.reg.Alive
	a.workerJobsDir = t.TempDir()
	expect := func(want string) {
		t.Helper()
		select {
		case msg := <-received:
			if !strings.Contains(msg, want) {
				t.Fatalf("письмо %q, нужно %q", msg, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("письмо %q ночью не пришло", want)
		}
	}
	a.forkguardLetter(forkguard.Decision{Unit: forkguard.Unit{Name: "worker-x-command.scope"}, Stopping: true}, "действие выполнено", "lead")
	expect("действие выполнено")
	a.forkguardExec = func(context.Context, string, ...string) error { return nil }
	stop := forkguardEvent{TaskID: "1222-1801-x", Decision: forkguard.Decision{Unit: forkguard.Unit{Name: "worker-proj.0123456789abcdef.scope"}, Reason: "лавина PC"}}
	if err := a.forkguardHandlePCEvent(&config.ForkguardConfig{Mode: "act", Lead: "lead"}, stop, false); err != nil {
		t.Fatal(err)
	}
	expect("worker stop 1222-1801-x")
	a.forkguardHold(forkguardWarned, "lead", "отложенное предупреждение")
	a.forkguardHold(forkguardStopped, "lead", "отложенная остановка")
	a.forkguardFlushHeld("lead")
	expect("отложенная остановка")
	if held := a.forkguardHeldQueue().letters; len(held) != 1 || held[0].Kind != forkguardWarned {
		t.Fatalf("в окне должно остаться одно предупреждение: %+v", held)
	}
	at = overloadClock(9, 1)
	a.forkguardFlushHeld("lead")
	expect("отложенное предупреждение")
}

// Файл отложенных писем прежней версии не хранил вид: письмо доходит настоящей доставкой.
func TestForkguardHeldLetterWithoutKindIsDelivered(t *testing.T) {
	at := overloadClock(4, 0)
	a, _ := overloadApp(t, &at)
	received := liveNamed(t, a, "lead")["lead"]
	a.forkguardAlive = a.reg.Alive
	if err := os.MkdirAll(filepath.Dir(a.forkguardHeldPath()), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(a.forkguardHeldPath(), []byte(`[{"to":"lead","message":"старое письмо"}]`), 0o600); err != nil {
		t.Fatal(err)
	}
	a.forkguardLoadHeld()
	a.forkguardFlushHeld("lead")
	select {
	case msg := <-received:
		if !strings.Contains(msg, "старое письмо") {
			t.Fatalf("пришло другое: %s", msg)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("письмо без вида потеряно")
	}
}

// Виды писем PC: пропуск решений — предупреждение, остановка остаётся остановкой и в запасном письме лиду.
func TestForkguardPCLetterKinds(t *testing.T) {
	at := overloadClock(4, 0)
	a, _ := overloadApp(t, &at)
	a.workerJobsDir = t.TempDir()
	job := filepath.Join(a.workerJobsDir, "1222-1801-x")
	if err := os.MkdirAll(job, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(job, "job.json"), []byte(`{"id":"1222-1801-x","master":"master"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	a.forkguardAlive = func() (map[string]session.Info, error) {
		return map[string]session.Info{"master": {Name: "master"}, "lead": {Name: "lead"}}, nil
	}
	var sent []string
	a.forkguardSend = func(_ map[string]session.Info, to string, _ bool, kind guide.Kind, _ string) error {
		sent = append(sent, to+" "+string(kind))
		if to == "master" {
			return errors.New("сокет закрыт")
		}
		return nil
	}
	if err := a.forkguardSendPCGap(&config.ForkguardConfig{Lead: "lead"}, 3, 7); err != nil {
		t.Fatal(err)
	}
	a.forkguardPCWorkerLetter(forkguard.Decision{Unit: forkguard.Unit{Name: "worker-proj.0123456789abcdef.scope"}, Stopping: true}, "1222-1801-x", "действие выполнено", "lead")
	if got, want := strings.Join(sent, ", "), "lead forkguard.warned, master forkguard.stopped, lead forkguard.stopped"; got != want {
		t.Fatalf("письма: %s; нужно: %s", got, want)
	}
}

// В режиме log ночная перегрузка не пишет «написал бы», а дневная пишет.
func TestOverloadWindowMutesCPUJournalLetters(t *testing.T) {
	var at time.Time
	a, log := overloadApp(t, &at)
	for _, tc := range []struct {
		hour int
		want bool
	}{{4, false}, {12, true}} {
		at = overloadClock(tc.hour, 0)
		log.Reset()
		host := &cpuwatch.Host{Name: cpuwatch.HostLocal}
		v := host.Judge(cpuSample(at, 99, 30, nil), cpuOwner)
		a.cpuAct(&cpuwatch.Config{Mode: cpuwatch.ModeLog, Lead: "lead"}, host, &v, at)
		if got := strings.Contains(log.String(), "написал бы"); got != tc.want {
			t.Errorf("%02d:00: «написал бы» = %v, нужно %v: %s", tc.hour, got, tc.want, log)
		}
	}
}

func TestOverloadWindowStatusAndConfig(t *testing.T) {
	at := overloadClock(4, 0)
	a, _ := overloadApp(t, &at)
	a.cfgPath = filepath.Join(a.home, "config.toml")
	var out bytes.Buffer
	a.out = &out
	for _, tc := range []struct{ body, want string }{
		{"", "ночное окно 02:00-09:00, идёт сейчас"},
		{"[quiet]\noverload = \"01:00-03:00\"\n", "ночное окно 01:00-03:00:"},
		{"[quiet]\noverload = \"\"\n", ""},
	} {
		if err := os.WriteFile(a.cfgPath, []byte(tc.body), 0o600); err != nil {
			t.Fatal(err)
		}
		out.Reset()
		if err := a.quietCmd(nil); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(out.String(), "громко") || !strings.Contains(out.String(), tc.want) ||
			tc.want == "" && strings.Contains(out.String(), "ночное") {
			t.Errorf("конфиг %q: %s", tc.body, out.String())
		}
	}
}
