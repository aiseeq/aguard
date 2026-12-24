package restart

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime/debug"
	"sync"
	"time"

	"github.com/aiseeq/aguard/internal/cllog"
	"github.com/aiseeq/aguard/internal/record"
)

// Волна перезапусков на новую версию Claude Code: первой идёт одна сессия — проба, остальные ждут её исхода по журналу
// cl. Подъём не вышел — перезапусков на эту версию и писем-пауз нет ни у кого, пока исправление не установят и не
// снимут остановку (пользователь 16.12, tl 0feabd7d:5062: «Что-то не получается после апдейта - стоп апдейта, фикс. А
// не заставляй меня все окна обновлять»).

const (
	// WaveWait — срок живой и пустой пробы подъёма на новую версию.
	WaveWait = 3 * time.Minute
	waveWait = WaveWait

	// Коды служебного cl: успех, поломка версии и сбой механизма проверки.
	DryStartSuccess     = 0
	DryStartFailed      = 10
	DryStartUnavailable = 2
	// waveSkew — строка SIGTERM несёт время до вопроса cl, с точностью до секунды: она бывает раньше разрешения.
	waveSkew = 30 * time.Second

	waveCode      = "wave"
	waveProbeCode = "wave_probe"

	// WaveClearHint — чем снимается остановка: для письма и вывода команды.
	WaveClearHint = "исправить, установить, затем aguard restart wave -clear [-why «что исправлено»]"
)

// WaveState — что известно о подъёме на установленную версию.
type WaveState struct {
	Version string `json:"version"`
	// Since — с какого момента считаются перезапуски: до него — прежняя волна.
	Since     time.Time   `json:"since"`
	DryPassed bool        `json:"dry_passed,omitempty"`
	DryStatus string      `json:"dry_status,omitempty"`
	Probe     *WaveProbe  `json:"probe,omitempty"`
	Broken    *WaveBroken `json:"broken,omitempty"`
	Cleared   *WaveClear  `json:"cleared,omitempty"`
}

// WaveProbe — сессия, которой первой разрешили перезапуск на версию.
type WaveProbe struct {
	Name    string    `json:"name"`
	Session string    `json:"session"`
	At      time.Time `json:"at"`
	Passed  bool      `json:"passed,omitempty"`
}

// WaveBroken — подъём, который не вышел.
type WaveBroken struct {
	Name    string    `json:"name"`
	Session string    `json:"session"`
	Lift    time.Time `json:"lift"` // строка SIGTERM
	At      time.Time `json:"at"`   // когда aguard это увидел
	Line    string    `json:"line"` // чем не вышел: failure
}

// WaveClear — кто-то снял остановку после исправления Why.
type WaveClear struct {
	At  time.Time `json:"at"`
	Why string    `json:"why"`
}

// Text — довод против перезапуска.
func (s WaveState) Text() string {
	if s.Broken == nil {
		return ""
	}
	if s.Broken.Name == "пустая проба" {
		return fmt.Sprintf("пустой запуск версии %s не дошёл до беседы: %s", s.Version, s.Broken.Line)
	}
	return fmt.Sprintf("подъём на %s сломан: %s, %s", s.Version, s.Broken.Name, s.Broken.Line)
}

// Wave ведёт волну. Исход фоновой пробы записывается независимо от вопросов cl.
type Wave struct {
	mu             sync.Mutex
	path, journal  string
	cl             *cllog.Log
	lg             *slog.Logger
	readOnly       bool
	state          WaveState
	unsaved        bool
	dryCtx         context.Context
	dryProbe       func() (string, error, bool)
	dryRunning     *dryAttempt
	dryUnavailable string // версия, для которой механизм пробы не сработал
}

type dryAttempt struct{ version string }

// SetDryProbe enables the background check; infrastructure failures fall back to the live probe.
func (w *Wave) SetDryProbe(ctx context.Context, probe func() (string, error, bool)) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.dryCtx, w.dryProbe = ctx, probe
}

// NewWave — волна с состоянием из path по журналу cl journal. Битое состояние — предупреждение и пустое. readOnly —
// ручной вопрос: ответ тот же, пробой никто не становится.
func NewWave(path, journal string, cl *cllog.Log, lg *slog.Logger, readOnly bool) *Wave {
	w := &Wave{path: path, journal: journal, cl: cl, lg: lg, readOnly: readOnly}
	state, err := ReadWave(path)
	if err != nil {
		lg.Warn("aguard restart: состояние волны не прочитано, начинаю с пустого", "err", err)
	}
	w.state = state
	return w
}

// ReadWave — состояние волны из файла; файла нет — пустое.
func ReadWave(path string) (WaveState, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return WaveState{}, nil
	}
	if err != nil {
		return WaveState{}, fmt.Errorf("состояние волны: %w", err)
	}
	var s WaveState
	if err := json.Unmarshal(b, &s); err != nil {
		return WaveState{}, fmt.Errorf("состояние волны %s: %w", path, err)
	}
	return s, nil
}

// Apply ведёт волну по журналу и снимает разрешение перезапуска, если версия сломана или её проверяет другая сессия.
// dry — вопрос без действия (cl --cl-check): пробой сессия не становится.
func (w *Wave) Apply(a *Answer, now time.Time, dry bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if a.Installed == "" {
		return
	}
	probing := !dry && !w.readOnly && w.dryProbe != nil // вопрос может запустить пустую пробу
	if probing && w.dryCtx.Err() != nil {
		a.refuseProbe("служба останавливается")
		return
	}
	s := w.state
	if s.Version != a.Installed {
		s = WaveState{Version: a.Installed, Since: now}
	}
	lifts, err := w.cl.Lifts(w.journal, s.Since.Add(-waveSkew))
	if err != nil {
		w.lg.Warn("aguard restart: волна: журнал cl", "err", err)
	} else {
		s = s.settle(lifts, now)
	}
	if probing && w.awaitDry(a, &s) {
		return
	}
	a.Wave = s.Text()
	switch other := s.Probe != nil && (s.Probe.Session != a.SessionID || s.Probe.Name != a.Name); {
	case !a.Restart:
	case s.Broken != nil:
		a.refuse(waveCode, a.Wave)
	case err != nil: // исхода подъёмов не видно: лучше не поднимать никого
		a.refuse(waveProbeCode, fmt.Sprintf("исход подъёма на %s не прочитан: %v", s.Version, err))
	case s.Probe == nil:
		probed := s
		probed.Probe = &WaveProbe{Name: a.Name, Session: a.SessionID, At: now}
		if err := w.keep(probed, dry); err != nil {
			a.refuse(waveProbeCode, err.Error())
			break // пробы нет: без записи после перезапуска демона пошла бы вторая
		}
		return
	case !s.Probe.Passed && other:
		a.refuse(waveProbeCode, fmt.Sprintf("первый подъём на %s проверяется: %s", s.Version, s.Probe.Name))
	}
	if err := w.keep(s, dry); err != nil {
		a.refuseProbe(err.Error())
	}
}

// refuseProbe снимает разрешение до исхода пробы; отказ оставляет как есть.
func (a *Answer) refuseProbe(text string) {
	if a.Restart {
		a.refuse(waveProbeCode, text)
	}
}

// awaitDry запускает пустую пробу, если версию ещё никто не проверил: ни пустая, ни живая. true — ответ готов: до её
// исхода перезапуска нет.
func (w *Wave) awaitDry(a *Answer, s *WaveState) bool {
	if w.dryUnavailable == s.Version || s.Broken != nil || s.Probe != nil || s.DryPassed {
		return false
	}
	asked := a.Restart
	a.refuseProbe(w.startDryLocked(s))
	return asked
}

// startDryLocked запускает пустую пробу, если она ещё не идёт, и говорит, почему перезапуска пока нет.
func (w *Wave) startDryLocked(s *WaveState) string {
	if w.dryRunning == nil || w.dryRunning.version != s.Version {
		s.DryStatus = "running"
		if err := w.keep(*s, false); err != nil {
			return err.Error()
		}
		w.dryRunning = &dryAttempt{version: s.Version}
		go w.runDry(w.dryCtx, w.dryProbe, w.dryRunning)
	}
	return "пустой запуск новой версии проверяется"
}

// refuse снимает разрешение перезапуска.
func (a *Answer) refuse(code, text string) {
	a.Restart = false
	a.Against = append(a.Against, Reason{Code: code, Text: text})
	a.Key = a.Verdict.Key()
}

// settle — состояние после строк журнала cl о перезапусках lifts. s не меняет: Probe и Broken — новые значения.
// Остановку поздний подъём не снимает: из 405 подъёмов до 19.12 дольше waveWait заняли 24, все стояли на окне, и нажал
// его человек — в том числе окно, которого cl не узнал.
func (s WaveState) settle(lifts []cllog.Lift, now time.Time) WaveState {
	if s.Broken != nil {
		return s
	}
	s = s.settleProbe(lifts, now)
	for i := range lifts {
		// Неудача останавливает волну и после удачной пробы: у другой сессии другие папки.
		if l := &lifts[i]; s.Broken == nil && l.Version == s.Version && !l.At.Before(s.Since.Truncate(time.Second)) {
			s.Broken = broken(l, now)
		}
	}
	return s
}

func (s WaveState) settleProbe(lifts []cllog.Lift, now time.Time) WaveState {
	p := s.Probe
	if p == nil || p.Passed {
		return s
	}
	var l *cllog.Lift
	for i := range lifts {
		if c := &lifts[i]; c.Name == p.Name && c.Session == p.Session && c.Version == s.Version && !c.At.Before(p.At.Add(-waveSkew)) {
			l = c
		}
	}
	if l == nil {
		if now.Sub(p.At) >= waveWait { // cl не дошёл до SIGTERM: пробой станет следующая
			s.Probe = nil
		}
		return s
	}
	s.Broken = broken(l, now)
	switch {
	case s.Broken != nil:
	case l.Cancelled:
		s.Probe = nil
	case !l.Up.IsZero():
		passed := *p
		passed.Passed = true
		s.Probe = &passed
	}
	return s
}

// broken — неудача подъёма l к времени now; nil — поднялась, отменён или ещё поднимается.
func broken(l *cllog.Lift, now time.Time) *WaveBroken {
	line := l.Left()
	if line == "" {
		up := l.Up
		if up.IsZero() {
			up = now
		}
		if l.Cancelled || up.Sub(l.At) < waveWait {
			return nil
		}
		line = fmt.Sprintf("не поднялась за %d мин: окно, которого cl не знает, консоль закрыли или aguard не отвечал cl", int(waveWait.Minutes()))
	}
	return &WaveBroken{Name: l.Name, Session: l.Session, Lift: l.At, At: now, Line: line}
}

// keep запоминает состояние и пишет его, если оно новое или прошлая запись не удалась. Ошибка — в файле прежнее;
// состояние без новой пробы остаётся в памяти и пишется снова на следующем вопросе.
func (w *Wave) keep(s WaveState, dry bool) error {
	if dry || w.readOnly || s == w.state && !w.unsaved {
		return nil
	}
	if err := w.write(s); err != nil {
		if !w.unsaved {
			w.lg.Warn("aguard restart: волна", "err", err)
		}
		if s.Probe == nil || s.Probe == w.state.Probe || s.Probe.Passed {
			w.state = s
		}
		w.unsaved = true
		return err
	}
	w.state, w.unsaved = s, false
	return nil
}

func (w *Wave) write(s WaveState) error {
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return fmt.Errorf("состояние волны: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(w.path), 0o700); err != nil {
		return fmt.Errorf("состояние волны не записано: %w", err)
	}
	if err := record.WriteFileAtomic(w.path, append(b, '\n'), 0o600); err != nil {
		return fmt.Errorf("состояние волны не записано: %w", err)
	}
	return nil
}

// clear сбрасывает сломанную волну или удачную пустую пробу, чтобы проверить версию снова.
func (w *Wave) clear(why string, now time.Time) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.state.Broken == nil && !w.state.DryPassed {
		return errors.New("волна не остановлена, снимать нечего")
	}
	s := WaveState{Version: w.state.Version, Since: now, Cleared: &WaveClear{At: now, Why: why}}
	if err := w.write(s); err != nil {
		return err
	}
	w.state, w.unsaved = s, false
	w.dryRunning, w.dryUnavailable = nil, ""
	return nil
}

// runDry commits the result even if no cl asks again after starting the probe.
func (w *Wave) runDry(ctx context.Context, probe func() (string, error, bool), attempt *dryAttempt) {
	var text string
	var err error
	var infra bool
	func() {
		defer func() {
			if r := recover(); r != nil {
				err = fmt.Errorf("паника пустой пробы: %v", r)
				infra = true
				w.lg.Error("aguard restart: паника пустой пробы", "panic", r, "stack", string(debug.Stack()))
			}
		}()
		text, err, infra = probe()
	}()
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.dryRunning != attempt {
		return
	}
	w.dryRunning = nil
	if ctx.Err() != nil || w.state.Version != attempt.version {
		return
	}
	s := w.state
	if s.Broken != nil || s.DryPassed {
		return
	}
	switch {
	case infra:
		w.lg.Warn("aguard restart: пустая проба недоступна", "err", err, "output", text)
		w.dryUnavailable = s.Version
		s.DryStatus = "unavailable"
	case err != nil:
		now := time.Now()
		s.DryStatus = ""
		s.Broken = &WaveBroken{Name: "пустая проба", Lift: now, At: now, Line: text}
	default:
		s.DryPassed, s.DryStatus = true, "passed"
	}
	if keepErr := w.keep(s, false); keepErr != nil {
		w.lg.Warn("aguard restart: исход пустой пробы", "err", keepErr)
	}
}
