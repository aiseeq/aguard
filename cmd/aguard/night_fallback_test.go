package main

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/night"
	"github.com/aiseeq/aguard/internal/testutil"
)

// fakeUnits — подмена systemd: запуски, состояние unit и снятые.
type fakeUnits struct {
	started  []string
	startErr error
	onStart  func() // проверка в момент запуска
	st       unitStatus
	cleaned  []string
}

func (f *fakeUnits) start(unit, _, _ string) error {
	f.started = append(f.started, unit)
	if f.onStart != nil {
		f.onStart()
	}
	return f.startErr
}

func (f *fakeUnits) status(string) (unitStatus, error) { return f.st, nil }

func (f *fakeUnits) tail(string) string { return "шаг 9: готово" }

func (f *fakeUnits) clean(unit string) error {
	f.cleaned = append(f.cleaned, unit)
	return nil
}

func fallbackApp(t *testing.T, units *fakeUnits) (*app, *night.Config) {
	t.Helper()
	dir := t.TempDir()
	a := &app{home: dir, stateDir: filepath.Join(dir, "state"), log: slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)), units: units}
	cfg := night.Default(dir)
	cfg.Mode = night.ModeAlert
	cfg.Lead = "lead"
	return a, &cfg
}

func at(clock string) time.Time {
	t, err := time.ParseInLocation("2006-01-02 15:04", "2026-10-31 "+clock, time.Local)
	if err != nil {
		panic(err)
	}
	return t
}

// Запуск не зависит от маркера; в окне запускается один раз за дату, успешный проход не шлёт писем.
func TestNightFallbackOnce(t *testing.T) {
	units := &fakeUnits{st: unitStatus{Active: "active", Sub: "running"}}
	a, cfg := fallbackApp(t, units)
	for _, clock := range []string{"03:09", "03:10", "03:11", "06:09", "06:10"} {
		signals, err := a.fallbackStep(cfg, at(clock), night.Facts{}, false)
		if err != nil {
			t.Fatal(err)
		}
		if len(signals) != 0 {
			t.Fatalf("успешный запуск прислал письмо: %+v", signals)
		}
	}
	if strings.Join(units.started, ",") != "dream-night-2026-10-31" {
		t.Fatalf("запусков: %v", units.started)
	}
	a.nightFb = nil
	if signals, err := a.fallbackStep(cfg, at("03:30"), night.Facts{}, false); err != nil || len(signals) != 0 {
		t.Fatalf("повтор: %+v %v", signals, err)
	}
	if len(units.started) != 1 {
		t.Fatalf("повторный запуск: %v", units.started)
	}
}

// systemd-run упал — сигнал с ошибкой, повтора нет.
func TestNightFallbackStartFailed(t *testing.T) {
	units := &fakeUnits{startErr: errors.New("systemd-run: нет шины")}
	a, cfg := fallbackApp(t, units)
	for _, clock := range []string{"03:10", "03:11", "03:40"} {
		signals, err := a.fallbackStep(cfg, at(clock), night.Facts{}, false)
		if err != nil {
			t.Fatal(err)
		}
		if len(signals) != 1 || !strings.Contains(signals[0].Text, "нет шины") ||
			strings.Join(signals[0].To, ",") != "lead" || signals[0].Key != "dream-night:2026-10-31" {
			t.Fatalf("сигнал ошибки: %+v", signals)
		}
	}
	if len(units.started) != 1 {
		t.Fatalf("запусков: %v", units.started)
	}
}

// Кончился — сигнал конца с кодом и хвостом журнала, unit снят.
func TestNightFallbackEnd(t *testing.T) {
	units := &fakeUnits{st: unitStatus{Active: "active", Sub: "running"}}
	a, cfg := fallbackApp(t, units)
	if _, err := a.fallbackStep(cfg, at("03:10"), night.Facts{}, false); err != nil {
		t.Fatal(err)
	}
	units.st = unitStatus{Active: "failed", Sub: "failed", Result: "exit-code", Code: 3}
	signals, err := a.fallbackStep(cfg, at("08:30"), night.Facts{}, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(signals) != 1 {
		t.Fatalf("сигнал конца: %+v", signals)
	}
	if signals[0].Key != "dream-night:2026-10-31" || strings.Join(signals[0].To, ",") != "lead" ||
		!strings.Contains(signals[0].Text, "кодом 3 (exit-code)") {
		t.Fatalf("сигнал конца: key=%q to=%q code=%v signal=%+v", signals[0].Key, strings.Join(signals[0].To, ","),
			strings.Contains(signals[0].Text, "кодом 3 (exit-code)"), signals[0])
	}
	if strings.Join(units.cleaned, ",") != "dream-night-2026-10-31" {
		t.Fatalf("снятые unit: %v", units.cleaned)
	}
	a.nightFb = nil
	if _, err := a.fallbackStep(cfg, at("08:31"), night.Facts{}, false); err != nil {
		t.Fatal(err)
	}
	if len(units.cleaned) != 1 {
		t.Fatalf("кончившийся снова снят: %v", units.cleaned)
	}
}

// Успешный конец с RemainAfterExit — active/exited, код 0; пропавший unit (not-found: show отдаёт inactive, success, 0) —
// «пропал», без кода и без снятия.
func TestNightFallbackExitedLost(t *testing.T) {
	units := &fakeUnits{st: unitStatus{Load: "loaded", Active: "active", Sub: "running"}}
	a, cfg := fallbackApp(t, units)
	if _, err := a.fallbackStep(cfg, at("03:10"), night.Facts{}, false); err != nil {
		t.Fatal(err)
	}
	units.st = unitStatus{Load: "loaded", Active: "active", Sub: "exited", Result: "success"}
	signals, err := a.fallbackStep(cfg, at("08:30"), night.Facts{}, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(signals) != 0 {
		t.Fatalf("успешный конец прислал письмо: %+v", signals)
	}
	units = &fakeUnits{st: unitStatus{Load: "loaded", Active: "active", Sub: "running"}}
	a, cfg = fallbackApp(t, units)
	if _, err := a.fallbackStep(cfg, at("03:10"), night.Facts{}, false); err != nil {
		t.Fatal(err)
	}
	units.st = unitStatus{Load: "not-found", Active: "inactive", Sub: "dead", Result: "success"}
	signals, err = a.fallbackStep(cfg, at("05:00"), night.Facts{}, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(signals) != 1 || signals[0].Key != "dream-night:2026-10-31" || !strings.Contains(signals[0].Text, "пропал из systemd") || strings.Contains(signals[0].Text, "код 0") ||
		strings.Join(signals[0].To, ",") != "lead" {
		t.Fatalf("пропавший unit: %+v", signals)
	}
	if len(units.cleaned) != 0 {
		t.Fatalf("пропавший снят: %v", units.cleaned)
	}
}

// Запись о запуске — на диске до запуска; не записалась — запуска нет, письмо «запусти сам», ключа в памяти нет.
func TestNightFallbackSaveFirst(t *testing.T) {
	units := &fakeUnits{st: unitStatus{Load: "loaded", Active: "active", Sub: "running"}}
	a, cfg := fallbackApp(t, units)
	path := filepath.Join(a.dir("night"), "fallback.json")
	units.onStart = func() {
		state, err := loadFallbackState(path)
		if err != nil || state["2026-10-31"].Unit != "dream-night-2026-10-31" {
			t.Errorf("до запуска на диске: %+v %v", state, err)
		}
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0o700); err != nil { // путь занят папкой — запись не выйдет
		t.Fatal(err)
	}
	a.nightFb = fallbackState{}
	signals, err := a.fallbackStep(cfg, at("03:10"), night.Facts{}, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(units.started) != 0 || len(signals) != 1 || signals[0].Key != "dream-night:2026-10-31:save" ||
		!strings.Contains(signals[0].Text, "запуск заблокирован") || strings.Join(signals[0].To, ",") != "lead" {
		t.Fatalf("запуск без записи: %v %+v", units.started, signals)
	}
	if tmp, err := filepath.Glob(filepath.Join(filepath.Dir(path), "."+filepath.Base(path)+".tmp-*")); err != nil || len(tmp) != 0 {
		t.Fatalf("временные файлы после неудачной записи: %v %v", tmp, err)
	}
	if _, ok := a.nightFb["2026-10-31"]; ok {
		t.Fatal("ключ без записи остался в памяти")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	signals, err = a.fallbackStep(cfg, at("03:11"), night.Facts{}, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(units.started) != 1 || len(signals) != 0 {
		t.Fatalf("после починки: %v %+v", units.started, signals)
	}
}

// Битый fallback.json — запуска нет, письмо о выключенном шаге.
func TestNightFallbackBrokenState(t *testing.T) {
	units := &fakeUnits{}
	a, cfg := fallbackApp(t, units)
	path := filepath.Join(a.dir("night"), "fallback.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("{обрезан"), 0o600); err != nil {
		t.Fatal(err)
	}
	signals, err := a.fallbackStep(cfg, at("03:10"), night.Facts{}, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(units.started) != 0 || len(signals) != 1 || signals[0].Key != "dream-night:2026-10-31:read" ||
		!strings.Contains(signals[0].Text, "повторный запуск пока заблокирован") || strings.Join(signals[0].To, ",") != "lead" {
		t.Fatalf("битое состояние: %v %+v", units.started, signals)
	}
}

// Письмо о битом fallback.json не глушит письмо о падении ночи, запущенной после починки; повторы не приходят.
func TestNightFailureReportedAfterFixedState(t *testing.T) {
	units := &fakeUnits{st: unitStatus{Load: "loaded", Active: "active", Sub: "running"}}
	a, cfg := fallbackApp(t, units)
	path := filepath.Join(a.dir("night"), "fallback.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("{обрезан"), 0o600); err != nil {
		t.Fatal(err)
	}
	var sent []string
	state := nightState{}
	round := func(clock string) {
		signals := a.nightFallback(cfg, at(clock), night.Facts{}, false)
		var failed []nightFailure
		state, failed = dispatchNight(state, signals, cfg.Recipients(), at(clock), func(to, msg, _ string) error {
			sent = append(sent, clock+" "+to+": "+msg)
			return nil
		})
		if len(failed) != 0 {
			t.Fatal(failed)
		}
	}
	round("03:10")
	round("03:11")
	if len(sent) != 1 {
		t.Fatalf("о битом файле ждали одно письмо: %v", sent)
	}
	if got := a.nightFallback(cfg, at("03:12"), night.Facts{DreamPaused: true}, false); len(got) != 0 {
		t.Fatalf("письмо о битом файле при паузе: %+v", got)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	round("03:20")
	units.st = unitStatus{Load: "loaded", Active: "failed", Sub: "failed", Result: "exit-code", Code: 1}
	round("05:00")
	round("05:01")
	if len(units.started) != 1 {
		t.Fatalf("ночь не запущена: %v", units.started)
	}
	if len(sent) != 2 || !strings.Contains(sent[1], "завершился с кодом 1") {
		t.Errorf("ждали письма о битом файле и о падении ночи: %v", sent)
	}
}

// Запись атомарна: файл меняется целиком через переименование временного, старое содержимое не обрезается на месте.
func TestSaveFallbackStateAtomic(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fallback.json")
	if err := saveFallbackState(path, fallbackState{"2026-10-30": {Unit: "dream-night-2026-10-30"}}); err != nil {
		t.Fatal(err)
	}
	old, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := saveFallbackState(path, fallbackState{"2026-10-31": {Unit: "dream-night-2026-10-31"}}); err != nil {
		t.Fatal(err)
	}
	cur, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if os.SameFile(old, cur) {
		t.Fatal("файл переписан на месте, а не заменён")
	}
	state, err := loadFallbackState(path)
	if err != nil || len(state) != 1 || state["2026-10-31"].Unit != "dream-night-2026-10-31" {
		t.Fatalf("прочитано: %+v %v", state, err)
	}
	if tmp, err := filepath.Glob(filepath.Join(filepath.Dir(path), "."+filepath.Base(path)+".tmp-*")); err != nil || len(tmp) != 0 {
		t.Fatalf("временные файлы: %v %v", tmp, err)
	}
}

// mode=log — не запускает; выключенный (пустая команда) — ничего.
func TestNightFallbackLogOff(t *testing.T) {
	units := &fakeUnits{}
	a, cfg := fallbackApp(t, units)
	cfg.Mode = night.ModeLog
	if _, err := a.fallbackStep(cfg, at("03:10"), night.Facts{}, false); err != nil {
		t.Fatal(err)
	}
	cfg.Mode = night.ModeAlert
	cfg.DreamRun = ""
	if _, err := a.fallbackStep(cfg, at("03:11"), night.Facts{}, false); err != nil {
		t.Fatal(err)
	}
	if len(units.started) != 0 {
		t.Fatalf("запуск: %v", units.started)
	}
}

// Живой systemd пользователя: unit с кодом 3 и с кодом 0 (RemainAfterExit держит его active/exited) — конец, код, хвост
// журнала, снятие, после снятия — not-found. Только с AGUARD_LIVE_UNITS=1.
func TestSystemdUnitsLive(t *testing.T) {
	if !testutil.LiveTestEnabled(t, "AGUARD_LIVE_UNITS") {
		t.Skip("AGUARD_LIVE_UNITS=1 — проба на systemd пользователя")
	}
	testutil.UseOriginalCommandPath(t)
	for _, code := range []int{3, 0} {
		liveUnit(t, code)
	}
}

func liveUnit(t *testing.T, code int) {
	t.Helper()
	u := systemdUnits{}
	unit := fmt.Sprintf("aguard-probe-%d-%d", os.Getpid(), code)
	if err := u.start(unit, t.TempDir(), fmt.Sprintf("echo проба-$HOME; exit %d", code)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { // упавшая на середине проба не оставляет unit (проверка git-admin 30.10)
		if err := u.clean(unit); err != nil {
			t.Error(err)
		}
	})
	var st unitStatus
	for range 50 {
		var err error
		if st, err = u.status(unit); err != nil {
			t.Fatal(err)
		}
		if st.finished() {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !st.finished() || st.lost() || st.Code != code || code == 0 && st.Sub != "exited" {
		t.Fatalf("состояние: %+v", st)
	}
	tail := u.tail(unit)
	for i := 0; i < 20 && !strings.Contains(tail, "проба-/"); i++ { // журнал доходит с задержкой
		time.Sleep(100 * time.Millisecond)
		tail = u.tail(unit)
	}
	if !strings.Contains(tail, "проба-/") {
		t.Fatalf("хвост: %q", tail)
	}
	if err := u.clean(unit); err != nil {
		t.Fatal(err)
	}
	if st, err := u.status(unit); err != nil || !st.lost() {
		t.Fatalf("после снятия: %+v %v", st, err)
	}
	if err := u.clean(unit); err != nil {
		t.Fatalf("повторное снятие: %v", err)
	}
}

// Битый fallback.json после окна ночи Сна (06:10) — письма нет: о несостоявшемся Сне уже поздно.
func TestNightFallbackBrokenStateAfterWindow(t *testing.T) {
	units := &fakeUnits{}
	a, cfg := fallbackApp(t, units)
	path := filepath.Join(a.dir("night"), "fallback.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("{обрезан"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		clock string
		want  int
	}{{"06:09", 1}, {"06:10", 0}, {"10:34", 0}} {
		signals, err := a.fallbackStep(cfg, at(c.clock), night.Facts{}, false)
		if err != nil {
			t.Fatal(err)
		}
		if len(signals) != c.want || len(units.started) != 0 {
			t.Fatalf("%s: сигналов %d, ждали %d; запусков %v", c.clock, len(signals), c.want, units.started)
		}
	}
}

// Сон снят: ни битое состояние, ни ранее упавший запуск не дают писем о запасном Сне.
func TestNightFallbackPausedNoSignals(t *testing.T) {
	units := &fakeUnits{}
	a, cfg := fallbackApp(t, units)
	path := filepath.Join(a.dir("night"), "fallback.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	paused := night.Facts{DreamPaused: true}
	if err := os.WriteFile(path, []byte("{обрезан"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := a.nightFallback(cfg, at("03:10"), paused, false); len(got) != 0 {
		t.Fatalf("битое состояние при паузе: %+v", got)
	}
	a.nightFb = nil
	if err := saveFallbackState(path, fallbackState{"2026-10-31": {Unit: night.FallbackUnit(at("03:10")), At: at("03:10"),
		Err: "systemd-run: отказ"}}); err != nil {
		t.Fatal(err)
	}
	if got := a.nightFallback(cfg, at("03:20"), paused, false); len(got) != 0 {
		t.Fatalf("упавший запуск при паузе: %+v", got)
	}
	if len(units.started) != 0 {
		t.Fatalf("запуск при паузе: %v", units.started)
	}
	a.nightFb = nil
	if got := a.nightFallback(cfg, at("03:20"), night.Facts{}, false); len(got) == 0 {
		t.Fatal("без паузы упавший запуск не дал письма — тест не проверяет то, что должен")
	}
}

// Сбой ночи, замеченный после полуночи и перезапуска, доходит лиду и при паузе следующих ночей.
func TestNightFailureReportedUnderNextNightPause(t *testing.T) {
	units := &fakeUnits{}
	a, cfg := fallbackApp(t, units)
	if _, err := a.fallbackStep(cfg, at("03:10"), night.Facts{}, false); err != nil {
		t.Fatal(err)
	}
	units.st = unitStatus{Active: "failed", Sub: "failed", Result: "exit-code", Code: 3}
	a.nightFb = nil // перезапуск демона
	got := a.nightFallback(cfg, at("00:05").AddDate(0, 0, 1), night.Facts{DreamPaused: true}, false)
	if len(got) != 1 || got[0].Key != "dream-night:2026-10-31" {
		t.Fatalf("сбой прошлой ночи при паузе: %+v", got)
	}
}

// Исход пишется на диск до снятия unit: иначе демон, упавший между ними, счёл бы удачную ночь пропавшей.
func TestNightResultSavedBeforeClean(t *testing.T) {
	units := &fakeUnits{st: unitStatus{Active: "active", Sub: "exited", Result: "success"}}
	now := at("04:00")
	state := fallbackState{"2026-10-31": {Unit: night.FallbackUnit(now), At: at("03:10")}}
	cfg := night.Default(t.TempDir())
	saved := false
	save := func(s fallbackState) error {
		if !saved && len(units.cleaned) > 0 {
			t.Fatal("unit снят до записи исхода")
		}
		saved = s["2026-10-31"].Done
		return nil
	}
	if signals, _ := fallbackRound(&cfg, now, night.Facts{}, state, units, "", save, false); len(signals) != 0 {
		t.Fatalf("удачная ночь дала письмо: %+v", signals)
	}
	if !saved || len(units.cleaned) != 1 {
		t.Fatalf("исход записан %v, снято %v", saved, units.cleaned)
	}
}

// Сбой запуска даёт одно письмо за дату и после конца окна тоже.
func TestNightFallbackFailedLaunchAfterWindow(t *testing.T) {
	units := &fakeUnits{}
	a, cfg := fallbackApp(t, units)
	path := filepath.Join(a.dir("night"), "fallback.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := saveFallbackState(path, fallbackState{"2026-10-31": {Unit: night.FallbackUnit(at("03:10")), At: at("03:10"),
		Err: "systemd-run: отказ"}}); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		clock string
		want  int
	}{{"06:09", 1}, {"06:10", 1}, {"10:34", 1}} {
		a.nightFb = nil
		signals, err := a.fallbackStep(cfg, at(c.clock), night.Facts{}, false)
		if err != nil {
			t.Fatal(err)
		}
		if len(signals) != c.want {
			t.Fatalf("%s: сигналов %d, ждали %d: %+v", c.clock, len(signals), c.want, signals)
		}
	}
}
