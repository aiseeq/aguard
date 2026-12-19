// Ночной сторож: сигнализирует, если Сон, Дайджест или подъём после окна доверия не состоялись.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/aiseeq/aguard/internal/cllog"
	"github.com/aiseeq/aguard/internal/guide"
	"github.com/aiseeq/aguard/internal/night"
	"github.com/aiseeq/aguard/internal/record"
	"github.com/aiseeq/akit/v2/session"
)

// nightSent — сигнал: когда и каким адресатам уже дошёл. Канал — письмо сессии: лиду и night.also_to; Telegram снят
// 28.10 (пользователь на сигналы в группе Дайджеста: «не надо так»).
type nightSent struct {
	At       time.Time            `json:"at"`
	Channels map[string]time.Time `json:"channels"`
}

// nightState — отправленное по ключу сигнала (night.Signal.Key).
type nightState map[string]nightSent

// nightFailure — канал, по которому сигнал не дошёл в этот проход.
type nightFailure struct {
	Key, Channel string
	Err          error
}

// dispatchNight шлёт каждый сигнал каждому адресату to и его собственным (Signal.To), которому он ещё не дошёл;
// дошедшему не повторяется, неудачный — в следующий проход.
func dispatchNight(state nightState, signals []night.Signal, to []string, now time.Time, send func(string, string, string) error) (nightState, []nightFailure) {
	var failed []nightFailure
	for _, s := range signals {
		rec := state[s.Key]
		if rec.Channels == nil {
			rec.Channels = map[string]time.Time{}
		}
		for _, channel := range nightAddressees(to, s.To) {
			if _, ok := rec.Channels[channel]; ok {
				continue
			}
			if err := send(channel, s.Text, s.Key); err != nil {
				failed = append(failed, nightFailure{s.Key, channel, err})
				continue
			}
			rec.Channels[channel] = now
		}
		if len(rec.Channels) > 0 {
			rec.At = now
			state[s.Key] = rec
		}
	}
	return state, failed
}

// nightAddressees — общие адресаты и свои адресаты сигнала без повторов, в этом порядке.
func nightAddressees(to, own []string) []string {
	out := slices.Clone(to)
	for _, name := range own {
		if !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	return out
}

// nightCmd — `aguard night tick [-dry-run]`.
func (a *app) nightCmd(ctx context.Context, args []string) error {
	cmd, rest := sub(args)
	cfg, err := a.config()
	if err != nil {
		return err
	}
	if cmd != "tick" {
		usage()
		return nil
	}
	fl := flag.NewFlagSet("night tick", flag.ContinueOnError)
	dry := fl.Bool("dry-run", false, "показать сигналы, не отправлять и не сохранять")
	parse(fl, rest)
	return a.nightRound(ctx, &cfg.Night, *dry)
}

// nightRound — один проход: факты, сигналы, доставка, состояние; dry и mode=log — только журнал «написал бы».
func (a *app) nightRound(ctx context.Context, cfg *night.Config, dry bool) error {
	if cfg.Mode == night.ModeOff {
		return nil
	}
	now := time.Now().In(time.Local)
	facts, err := a.nightFacts(ctx, cfg, now)
	if err != nil {
		return err
	}
	signals := night.Check(now, *cfg, facts)
	signals = append(signals, a.nightFallback(cfg, now, facts, dry)...)
	if dry {
		a.nightDry(cfg, now, facts, signals)
		return nil
	}
	if cfg.Mode == night.ModeLog { // учёт «написал бы» — только в памяти: переход на alert шлёт сегодняшнее по-настоящему
		if a.nightLogged == nil {
			a.nightLogged = map[string]bool{}
		}
		if err := a.nightPausedLine(now, facts); err != nil {
			return err
		}
		for _, s := range signals {
			if !a.nightLogged[s.Key] {
				a.nightLogged[s.Key] = true
				a.log.Info("aguard night: написал бы", "key", s.Key, "msg", s.Text)
				a.nightNote("would_send", s.Key, "", 0, "")
			}
		}
		return nil
	}
	if err := a.nightPausedLine(now, facts); err != nil {
		return err
	}
	statePath, state, err := a.nightStateForRound(now)
	if err != nil {
		return err
	}
	alive, regErr := a.reg.Alive()
	if regErr != nil {
		a.log.Warn("aguard night: реестр сессий", "err", regErr)
		a.nightNote("registry_failed", "", "", 0, "")
	}
	// состояние в памяти демона: сбой записи state.json не повторяет дошедшее каждую минуту
	state, failures := dispatchNight(state, signals, cfg.Recipients(), now, func(to, msg, key string) error {
		if regErr != nil {
			return fmt.Errorf("реестр сессий: %w", regErr)
		}
		kind := nightGuideKind(key)
		if kind == "night.other" {
			a.log.Warn("aguard night: неизвестный ключ сигнала", "key", key, "kind", kind)
		}
		err := a.nightEmail(cfg, alive, to, kind, msg)
		if a.act != nil && !errors.Is(err, errQuiet) {
			a.note("night", map[bool]string{true: "email_sent", false: "email_failed"}[err == nil], "", to, 0, "")
		}
		return err
	})
	for _, f := range failures {
		if a.quietFailure("night", f.Err) {
			continue
		}
		a.log.Warn("aguard night: канал доставки", "channel", f.Channel, "key", f.Key, "err", f.Err)
	}
	if err := saveNightState(statePath, state); err != nil {
		return err
	}
	return nil
}

// nightPausedLine — строка журнала о снятом Сне раз за местную дату в любом режиме: дата последней строки — в своём
// файле night/paused-logged, а не в состоянии доставок (режим log его не читает) и не в памяти (перезапуск).
func (a *app) nightPausedLine(now time.Time, facts night.Facts) error {
	if !facts.DreamPaused {
		return nil
	}
	path := filepath.Join(a.dir("night"), "paused-logged")
	date := now.Format("2006-01-02")
	b, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("night: отметка строки о снятом Сне %s: %w", path, err)
	}
	if strings.TrimSpace(string(b)) == date {
		return nil
	}
	a.log.Info("aguard night: Сон снят, письма и запасного Сна нет", "by", facts.DreamPausedBy)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("night: отметка строки о снятом Сне: %w", err)
	}
	return record.WriteFileAtomic(path, []byte(date+"\n"), 0o600)
}

// nightStateForRound загружает состояние доставок и убирает отметки старше недели.
func (a *app) nightStateForRound(now time.Time) (string, nightState, error) {
	path := filepath.Join(a.dir("night"), "state.json")
	state := a.nightSent
	if state == nil {
		var err error
		state, err = loadNightState(path)
		if err != nil {
			return "", nil, err
		}
		a.nightSent = state
	}
	for key, sent := range state {
		if now.Sub(sent.At) > 7*24*time.Hour {
			delete(state, key)
		}
	}
	return path, state, nil
}

// nightDry — печать прохода без отправки.
func (a *app) nightDry(cfg *night.Config, now time.Time, facts night.Facts, signals []night.Signal) {
	fmt.Fprintf(a.out, "Сон %s: маркер %s; Дайджест %s: дата %s в %s; окон доверия за сутки %d\n", cfg.DreamBy,
		map[bool]string{true: "есть", false: "нет"}[facts.DreamMarker], cfg.DigestBy,
		map[bool]string{true: "есть", false: "нет"}[strings.Contains(facts.DigestText, now.Format("2006-01-02"))],
		cfg.DigestMarker, recentTrust(facts.TrustEvents, now))
	fmt.Fprintf(a.out, "адресаты: %s; Сон — ещё %s\n", strings.Join(cfg.Recipients(), ", "), strings.Join(cfg.DreamTo, ", "))
	for _, e := range facts.TrustEvents {
		if now.Sub(e.At) <= 24*time.Hour {
			fmt.Fprintf(a.out, "  %s %s %s подтверждено=%v поднялась=%s\n", e.At.Format("15:04:05"), e.Name, e.Dir, e.Confirmed,
				map[bool]string{true: "нет", false: e.Recovered.Format("15:04:05")}[e.Recovered.IsZero()])
		}
	}
	for _, s := range signals {
		fmt.Fprintf(a.out, "  → %s: %s\n", s.Key, s.Text)
	}
}

// nightFallback — запасной Сон (night.dream_fallback): запуск, если пора, наблюдение за unit и сигналы о нём. dry —
// только печать, mode=log — журнал «запустил бы» раз за дату. Сбой — в журнал aguard: сигналы о Сне идут и без него.
func (a *app) nightFallback(cfg *night.Config, now time.Time, facts night.Facts, dry bool) []night.Signal {
	signals, err := a.fallbackStep(cfg, now, facts, dry)
	if err != nil {
		a.log.Warn("aguard night: запасной Сон", "err", err)
		a.nightNote("dream_fallback_failed", err.Error(), "", 0, "")
	}
	if facts.DreamPaused { // Сон снят: ни запуска, ни писем о запасном Сне — учёт начатого unit идёт дальше
		return nil
	}
	return signals
}

func (a *app) fallbackStep(cfg *night.Config, now time.Time, facts night.Facts, dry bool) ([]night.Signal, error) {
	if cfg.DreamFallback == "" {
		return nil, nil
	}
	path := filepath.Join(a.dir("night"), "fallback.json")
	date := now.Format("2006-01-02")
	if a.nightFb == nil {
		state, err := loadFallbackState(path)
		if err != nil { // не знаю, запускал ли уже: не запускаю и пишу, раз за дату (ключ), читаю снова каждый проход
			a.log.Warn("aguard night: запасной Сон", "err", err)
			var signals []night.Signal
			if now.Before(night.FallbackEndAt(now, *cfg)) { // после окна письмо уже ничего не спасёт: только журнал
				signals = append(signals, night.Signal{Key: "dream-fallback-state:" + date, To: cfg.DreamTo, Text: fmt.Sprintf(
					"Запасной Сон выключен: %v — не знаю, запускал ли я его уже. Почини или убери файл; до тех пор "+
						"без маркера к %s Сон сам не начнётся.", err, cfg.DreamFallbackBy)})
			}
			return signals, nil
		}
		a.nightFb = state
	}
	if dry {
		rec, launched := a.nightFb[date]
		fmt.Fprintf(a.out, "запасной Сон: `%s` в %s без маркера, unit %s; за %s %s\n", cfg.DreamFallback, cfg.DreamFallbackBy,
			night.FallbackUnit(now), date, map[bool]string{true: "запущен в " + rec.At.Format("15:04"), false: "не запускался"}[launched])
		if !launched && night.FallbackDue(now, *cfg, facts) {
			fmt.Fprintf(a.out, "  → запустил бы сейчас\n")
		}
		if !launched && facts.DreamPrevRunning && now.Before(night.FallbackEndAt(now, *cfg)) {
			fmt.Fprintf(a.out, "  ждёт прошлую ночь: её ведущий жив\n")
		}
		return nil, nil
	}
	if a.units == nil {
		return nil, errors.New("запасной Сон: нет запускателя unit")
	}
	for d, rec := range a.nightFb {
		if now.Sub(rec.At) > 7*24*time.Hour {
			delete(a.nightFb, d)
		}
	}
	save := func(s fallbackState) error { return saveFallbackState(path, s) }
	signals, notes := fallbackRound(cfg, now, facts, a.nightFb, a.units, a.home, save, cfg.Mode == night.ModeLog)
	for _, n := range notes {
		if cfg.Mode == night.ModeLog {
			if a.nightLogged == nil {
				a.nightLogged = map[string]bool{}
			}
			if a.nightLogged["dream-fallback-would:"+date] {
				continue
			}
			a.nightLogged["dream-fallback-would:"+date] = true
		}
		a.log.Info("aguard night: запасной Сон", "msg", n)
		a.nightNote("dream_fallback", n, "", 0, "")
	}
	return signals, nil
}

// recentTrust — окон доверия за последние сутки.
func recentTrust(events []cllog.TrustEvent, now time.Time) int {
	n := 0
	for _, e := range events {
		if now.Sub(e.At) <= 24*time.Hour {
			n++
		}
	}
	return n
}

// nightFacts — маркеры Сна и Дайджеста и окна доверия из журнала cl; сбой чтения паузы прерывает проход.
func (a *app) nightFacts(ctx context.Context, cfg *night.Config, now time.Time) (night.Facts, error) {
	facts := night.Facts{}
	marker := night.DreamPath(*cfg, now)
	_, err := os.Stat(marker)
	facts.DreamMarker = err == nil
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		a.log.Warn("aguard night: маркер Сна", "path", marker, "err", err)
	}
	facts.DreamPrevRunning = !facts.DreamMarker && a.dreamPrevRunning(cfg, now)
	_, err = os.Stat(cfg.DreamPaused)
	if err == nil {
		b, readErr := os.ReadFile(cfg.DreamPaused)
		if readErr != nil {
			return night.Facts{}, fmt.Errorf("night: файл паузы Сна %s: %w", cfg.DreamPaused, readErr)
		}
		holds, checkErr := nightPauseHolds(ctx, cfg, now)
		facts.DreamPaused = holds || checkErr != nil // статус не получен — ночь держится, сигнал хозяевам Сна
		if checkErr != nil {
			if ctx.Err() != nil {
				return night.Facts{}, fmt.Errorf("night: проверка паузы Сна отменена: %w", ctx.Err())
			}
			facts.DreamPauseErr = checkErr.Error()
		}
		if facts.DreamPaused {
			facts.DreamPausedBy = strings.TrimSpace(strings.SplitN(string(b), "\n", 2)[0])
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return night.Facts{}, fmt.Errorf("night: файл паузы Сна %s: %w", cfg.DreamPaused, err)
	}
	if b, err := os.ReadFile(cfg.DigestMarker); err == nil {
		facts.DigestText = string(b)
	} else if !errors.Is(err, os.ErrNotExist) {
		a.log.Warn("aguard night: маркер Дайджеста", "path", cfg.DigestMarker, "err", err)
	}
	facts.TrustEvents, err = a.readNightTrustEvents(cllog.Path(a.home))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		a.log.Warn("aguard night: журнал cl", "err", err)
	}
	return facts, nil
}

// dreamPrevRunning — ночь вчерашней даты ещё ведёт живая сессия из dream_to, или она кончила её только что
// (night.PrevGrace) и новую начать не успела. Не узнал — false: запасной Сон стартует, как без этой проверки, —
// пропущенная ночь хуже двойной.
func (a *app) dreamPrevRunning(cfg *night.Config, now time.Time) bool {
	prev := now.AddDate(0, 0, -1)
	if !a.nightMarker(night.DreamPath(*cfg, prev)) {
		return false
	}
	for _, name := range night.UnledMarkers { // ночь начала Terra или её сняли: вести её некому
		if a.nightMarker(filepath.Join(filepath.Dir(night.DreamPath(*cfg, prev)), name)) {
			return false
		}
	}
	info, err := os.Stat(night.DreamFinishedPath(*cfg, prev))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		a.log.Warn("aguard night: маркер конца прошлой ночи", "err", err)
		return false
	}
	if err == nil && now.Sub(info.ModTime()) >= night.PrevGrace {
		return false
	}
	return a.dreamLeaderAlive(cfg)
}

// nightMarker — есть ли файл-признак ночи; сбой чтения — предупреждение и «нет».
func (a *app) nightMarker(path string) bool {
	_, err := os.Stat(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		a.log.Warn("aguard night: признак прошлой ночи", "err", err)
	}
	return err == nil
}

// registryTries, registryRetry — сколько раз и с каким шагом перечитывать реестр сессий с недописанной записью:
// в журнале демона с 17.12.2026 она не читалась до 210 мс.
const (
	registryTries = 4
	registryRetry = 200 * time.Millisecond
)

// dreamLeaderAlive — жива ли сессия из dream_to. Реестр отдаёт прочитанную часть вместе с ошибкой о записи, которую в
// этот миг пишут: ведущего ищем в ней, не нашли — перечитываем, пока запись допишут.
func (a *app) dreamLeaderAlive(cfg *night.Config) bool {
	var err error
	for try := range registryTries {
		if try > 0 {
			time.Sleep(registryRetry)
		}
		var infos []session.Info
		infos, err = a.reg.List()
		for i := range infos {
			if slices.Contains(cfg.DreamTo, infos[i].Name) && a.reg.IsAlive(infos[i].Pid, infos[i].ProcStart) {
				return true
			}
		}
		if err == nil {
			return false
		}
	}
	a.log.Warn("aguard night: реестр сессий прочитан не весь, ведущего прошлой ночи в нём нет", "err", err)
	return false
}

type trustLogCache struct {
	state  cllog.TrustState
	offset int64
	inode  uint64
	loaded bool
}

func (a *app) readNightTrustEvents(path string) ([]cllog.TrustEvent, error) {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		a.nightTrust.state.Reset()
		a.nightTrust.offset, a.nightTrust.inode, a.nightTrust.loaded = 0, 0, false
		return nil, err
	}
	if err != nil {
		return nil, fmt.Errorf("night: открыть журнал cl %s: %w", path, err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("night: получить сведения о журнале cl %s: %w", path, err)
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return nil, errors.New("night: inode журнала cl недоступен")
	}
	if !a.nightTrust.loaded || a.nightTrust.inode != st.Ino || info.Size() < a.nightTrust.offset {
		a.nightTrust.state.Reset()
		a.nightTrust.offset, a.nightTrust.inode, a.nightTrust.loaded = 0, st.Ino, true
	}
	if info.Size() > a.nightTrust.offset {
		n := info.Size() - a.nightTrust.offset
		chunk := make([]byte, int(n))
		if _, err := f.ReadAt(chunk, a.nightTrust.offset); err != nil {
			return nil, fmt.Errorf("night: дочитать журнал cl %s: %w", path, err)
		}
		if err := a.nightTrust.state.Append(chunk); err != nil {
			a.nightTrust.state.Reset()
			a.nightTrust.offset = 0
			return nil, err
		}
		a.nightTrust.offset = info.Size()
	}
	events, _, err := a.nightTrust.state.Snapshot()
	if err != nil {
		return nil, err
	}
	return openTrust(events, clRunning), nil
}

// openTrust — окна, чей cl ещё жив: консоль закрыли — claude не стоит на окне (ревью 28.10: 3 закрытые пробы
// trustprobe 27.10 считались бы «не поднялась»). Строка без pid cl — проверить нечем, остаётся.
func openTrust(events []cllog.TrustEvent, running func(int) bool) []cllog.TrustEvent {
	var out []cllog.TrustEvent
	for _, e := range events {
		if e.PID == 0 || running(e.PID) {
			out = append(out, e)
		}
	}
	return out
}

// clRunning — процесс pid есть и это cl (pid не занят чужим процессом).
func clRunning(pid int) bool {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/comm", pid))
	return err == nil && strings.TrimSpace(string(b)) == "cl"
}

// nightNote — учёт срабатывания; учёта нет (тест) — ничего: нулевой activity.Recorder ничего не делает.
func (a *app) nightNote(kind, what, target string, value int64, unit string) {
	a.note("night", kind, what, target, value, unit)
}

// nightEmail — письмо сессии to.
func (a *app) nightEmail(cfg *night.Config, alive map[string]session.Info, to string, kind guide.Kind, msg string) error {
	if err := a.sendAlive(alive, to, cfg.SendAuth, kind, msg); err != nil {
		return err
	}
	a.log.Info("aguard night: написал", "session", to, "msg", msg)
	return nil
}

// loadNightState читает состояние; файла нет — пустое.
func loadNightState(path string) (nightState, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nightState{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("состояние night: чтение: %w", err)
	}
	var state nightState
	if err := json.Unmarshal(b, &state); err != nil {
		return nil, fmt.Errorf("состояние night: %w", err)
	}
	if state == nil {
		state = nightState{}
	}
	return state, nil
}

// saveNightState пишет состояние.
func saveNightState(path string, state nightState) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("состояние night: папка: %w", err)
	}
	b, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return fmt.Errorf("состояние night: кодирование: %w", err)
	}
	if err := os.WriteFile(path, append(b, '\n'), 0o600); err != nil {
		return fmt.Errorf("состояние night: %w", err)
	}
	return nil
}

// nightPauseHolds — статус паузы за ночь now от команды dream (night.dream_pause_check): ошибка — её код и stderr.
func nightPauseHolds(parent context.Context, cfg *night.Config, now time.Time) (bool, error) {
	args := night.PauseCommand(*cfg, now)
	ctx, cancel := context.WithTimeout(parent, 30*time.Second)
	defer cancel()
	var stderr strings.Builder
	cmd := exec.CommandContext(ctx, args[0], args[1:]...)
	cmd.WaitDelay = queueExternalKillWait
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return false, fmt.Errorf("%s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return night.PauseHolds(string(out))
}
