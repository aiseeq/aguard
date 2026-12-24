package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/aiseeq/aguard/internal/night"
	"github.com/aiseeq/aguard/internal/record"
)

// fallbackRun — ночь Сна за дату; сохраняет исход для сообщения о сбое.
type fallbackRun struct {
	Unit    string    `json:"unit"`
	At      time.Time `json:"at"`
	Err     string    `json:"err,omitempty"` // systemd-run не запустил
	Done    bool      `json:"done,omitempty"`
	Lost    bool      `json:"lost,omitempty"` // unit пропал из systemd (перезагрузка, снят руками): кода нет
	Code    int       `json:"code,omitempty"`
	Result  string    `json:"result,omitempty"`
	Tail    string    `json:"tail,omitempty"`
	EndedAt time.Time `json:"ended_at,omitzero"`
}

// fallbackState — запуски по местной дате.
type fallbackState map[string]fallbackRun

// unitStatus — состояние unit по systemctl show; код — ExecMainStatus.
type unitStatus struct {
	Load, Active, Sub, Result string
	Code                      int
}

// lost — unit нет в systemd (перезагрузка, снят руками): show отдаёт для него inactive, success и код 0, а это не конец
// команды (проверка git-admin 30.10).
func (s unitStatus) lost() bool { return s.Load == "not-found" }

// finished — команда кончилась: с RemainAfterExit unit остаётся active/exited, упавший — failed; пропавший — тоже конец,
// но без кода.
func (s unitStatus) finished() bool {
	return s.lost() || s.Sub == "exited" || s.Active == "failed" || s.Active == "inactive"
}

// unitRunner — запуск команды отдельным unit пользователя и наблюдение за ним; в тестах — подмена.
type unitRunner interface {
	start(unit, dir, cmd string) error
	status(unit string) (unitStatus, error)
	tail(unit string) string
	clean(unit string) error
}

// systemdUnits — systemd-run --user: команда живёт отдельно от службы aguard (её перезапуск при `graft install` её не
// трогает), bash -l — PATH и окружение профиля, как в консоли.
// These short systemd requests finish during shutdown so started fallback units are recorded and cleaned consistently;
// WaitDelay bounds any inherited pipes.
type systemdUnits struct{}

func (systemdUnits) start(unit, dir, cmd string) error {
	child := exec.Command("systemd-run", "--user", "--unit="+unit, "--working-directory="+dir,
		"-p", "RemainAfterExit=yes", "--", "bash", "-lc", cmd)
	child.WaitDelay = queueExternalKillWait
	out, err := child.CombinedOutput()
	if err != nil {
		return fmt.Errorf("systemd-run %s: %w: %s", unit, err, strings.TrimSpace(string(out)))
	}
	return nil
}

func (systemdUnits) status(unit string) (unitStatus, error) {
	cmd := exec.Command("systemctl", "--user", "show", unit, "-p", "LoadState", "-p", "ActiveState", "-p", "SubState",
		"-p", "Result", "-p", "ExecMainStatus")
	cmd.WaitDelay = queueExternalKillWait
	out, err := cmd.Output()
	if err != nil {
		return unitStatus{}, fmt.Errorf("systemctl show %s: %w", unit, err)
	}
	var s unitStatus
	for line := range strings.Lines(string(out)) {
		key, value, _ := strings.Cut(strings.TrimSpace(line), "=")
		switch key {
		case "LoadState":
			s.Load = value
		case "ActiveState":
			s.Active = value
		case "SubState":
			s.Sub = value
		case "Result":
			s.Result = value
		case "ExecMainStatus":
			if s.Code, err = strconv.Atoi(value); err != nil {
				return s, fmt.Errorf("systemctl show %s: ExecMainStatus %q: %w", unit, value, err)
			}
		}
	}
	return s, nil
}

func (systemdUnits) tail(unit string) string {
	cmd := exec.Command("journalctl", "--user", "-u", unit, "-n", "12", "-o", "cat", "--no-pager")
	cmd.WaitDelay = queueExternalKillWait
	out, err := cmd.Output()
	if err != nil {
		return fmt.Sprintf("журнал unit не прочитан: %v", err)
	}
	return strings.TrimSpace(string(out))
}

// clean снимает кончившийся unit: имя за дату больше не нужно, а active/exited держал бы его до перезагрузки. Уже
// выгруженный (перезагрузка, снят руками) — не ошибка.
func (systemdUnits) clean(unit string) error {
	for _, verb := range []string{"stop", "reset-failed"} {
		cmd := exec.Command("systemctl", "--user", verb, unit)
		cmd.WaitDelay = queueExternalKillWait
		out, err := cmd.CombinedOutput()
		if err != nil && !strings.Contains(string(out), "not loaded") {
			return fmt.Errorf("systemctl %s %s: %w: %s", verb, unit, err, strings.TrimSpace(string(out)))
		}
	}
	return nil
}

// fallbackRound — запускает ночь Сна и сообщает только об ошибке запуска или ненулевом исходе unit.
// log — mode=log: только «запустил бы».
func fallbackRound(cfg *night.Config, now time.Time, facts night.Facts, state fallbackState, runner unitRunner, dir string,
	save func(fallbackState) error, log bool) ([]night.Signal, []string) {
	date := now.Format("2006-01-02")
	var notes []string
	if _, launched := state[date]; !launched && night.FallbackDue(now, *cfg, facts) {
		unit := night.FallbackUnit(now)
		if log {
			return nil, []string{fmt.Sprintf("запустил бы %s: %s", unit, cfg.DreamRun)}
		}
		state[date] = fallbackRun{Unit: unit, At: now}
		if err := save(state); err != nil {
			delete(state, date)
			return []night.Signal{{Key: "dream-night:" + date + ":save", To: []string{cfg.Lead}, Text: fmt.Sprintf(
					"Ночь Сна не запущена: не удалось сохранить защиту от повтора (%v). Исправь файл состояния; запуск заблокирован.", err)}},
				[]string{"не запустил " + unit + ": " + err.Error()}
		}
		rec := state[date]
		if err := runner.start(unit, dir, cfg.DreamRun); err != nil {
			rec.Err = err.Error()
		}
		state[date] = rec
		notes = append(notes, fmt.Sprintf("запустил %s: %s %s", unit, cfg.DreamRun, rec.Err))
	}
	var signals []night.Signal
	for _, d := range slices.Sorted(maps.Keys(state)) {
		if rec := state[d]; rec.Err == "" && !rec.Done {
			notes = append(notes, checkNightUnit(state, d, now, runner, save)...)
		}
		signals = append(signals, fallbackSignals(cfg, d, state[d])...)
	}
	if len(notes) > 0 {
		if err := save(state); err != nil {
			notes = append(notes, "состояние не записано: "+err.Error())
		}
	}
	return signals, notes
}

// checkNightUnit — исход unit ночи date: кончился — в state и на диск, затем unit снимается. Возвращает строки журнала.
func checkNightUnit(state fallbackState, date string, now time.Time, runner unitRunner, save func(fallbackState) error) []string {
	rec := state[date]
	st, err := runner.status(rec.Unit)
	if err != nil {
		return []string{err.Error()}
	}
	if !st.finished() {
		return nil
	}
	rec.Done, rec.EndedAt = true, now
	if rec.Lost = st.lost(); !rec.Lost {
		rec.Code, rec.Result = st.Code, st.Result
	}
	if rec.Lost || rec.Code != 0 {
		rec.Tail = runner.tail(rec.Unit)
	}
	state[date] = rec
	notes := []string{fmt.Sprintf("%s кончился: код %d, %s, пропал %v", rec.Unit, rec.Code, rec.Result, rec.Lost)}
	// исход — на диск до снятия unit: демон, упавший между ними, принял бы снятый unit за пропавший
	if err := save(state); err != nil {
		return append(notes, "состояние не записано: "+err.Error())
	}
	if !rec.Lost {
		if err := runner.clean(rec.Unit); err != nil {
			notes = append(notes, err.Error())
		}
	}
	return notes
}

// fallbackSignals — одно письмо лидеру только при сбое запуска или завершения: они исключают друг друга. У писем о
// состоянии, которые запуск только задержали, ключ свой (:read, :save): иначе они заглушили бы письмо о падении.
func fallbackSignals(cfg *night.Config, date string, rec fallbackRun) []night.Signal {
	var text string
	if rec.Err != "" {
		text = fmt.Sprintf("Ночь Сна: запуск `%s` не вышел: %s. Повторно за %s не запущу.", cfg.DreamRun, rec.Err, date)
	} else if rec.Lost {
		text = fmt.Sprintf("Ночь Сна: unit %s пропал из systemd к %s. Хвост журнала:\n%s", rec.Unit, rec.EndedAt.Format("15:04"), rec.Tail)
	} else if rec.Done && rec.Code != 0 {
		text = fmt.Sprintf("Ночь Сна: unit %s завершился с кодом %d (%s). Хвост журнала:\n%s", rec.Unit, rec.Code, rec.Result, rec.Tail)
	} else {
		return nil
	}
	return []night.Signal{{Key: "dream-night:" + date, To: []string{cfg.Lead}, Text: text}}
}

func loadFallbackState(path string) (fallbackState, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return fallbackState{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("ночь Сна: %w", err)
	}
	state := fallbackState{}
	if err := json.Unmarshal(b, &state); err != nil {
		return nil, fmt.Errorf("ночь Сна %s: %w", path, err)
	}
	return state, nil
}

func saveFallbackState(path string, state fallbackState) error {
	b, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return fmt.Errorf("ночь Сна: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("ночь Сна: %w", err)
	}
	// атомарно: обрезанный при сбое файл не читается, а без чтения шаг не запускает ничего
	if err := record.WriteFileAtomic(path, append(b, '\n'), 0o600); err != nil {
		return fmt.Errorf("ночь Сна: %w", err)
	}
	return nil
}
