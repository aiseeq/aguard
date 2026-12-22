package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/aiseeq/aguard/internal/record"
)

// quietHelp — справка aguard quiet; почему письма разбиты на такие группы — docs/spec.md, «Тихий режим».
const quietHelp = `aguard quiet — тишина писем сторожа сессиям на срок.

  aguard quiet                                         состояние
  aguard quiet on --until ВРЕМЯ [--why ТЕКСТ] [--by ИМЯ]   включить до ВРЕМЯ (RFC3339 или ГГГГ-ММ-ДД ЧЧ:ММ местного);
                                                       без --why, --by и со сроком дальше 7 суток — находка, режим включается
  aguard quiet off                                     снять

В тишине:
  идут сквозь неё (аварии): sigguard — отказ сигнала и неразобранные строки; selinux — отказ SELinux и остановка команды; ceiling — снятие процессов потолком памяти
  ждут её конца и уходят обычным повтором: queue, night, cpu, tmp, codex, disk, said
  ждут её конца и повторяются: forkguard, orphans.busy, io лиду
  пропадают: bgtask, remote, orphans.summary, disk о быстрой убыли места

Каждую ночь с 02:00 до 09:00 ([quiet] overload) молчат письма о перегрузке и фризах: cpu, io и предупреждения forkguard;
об остановленной задаче forkguard пишет и ночью.
Остальные идут как днём, замеры и журнал пишутся. Письма из окна не откладываются до утра, кроме письма о росте фризов за неделю; перегрузка, которая
держится и после него, — обычное письмо. quiet off это окно не снимает.

После загрузки действует автоматическое окно [quiet] after_boot (по умолчанию 45m). quiet off снимает его до следующей загрузки.

busy --quiet — другое: придерживает тяжёлую работу, писем не глушит.
`

func (a *app) quietCmd(args []string) error {
	if len(args) == 0 {
		return a.quietStatus()
	}
	switch args[0] {
	case "on":
		return a.quietOn(args[1:])
	case "off":
		return a.quietOff(args[1:])
	case "-h", "--help", "help":
		_, err := fmt.Fprint(a.out, quietHelp)
		return err
	default:
		return errors.New("aguard quiet: ожидается on или off")
	}
}

func (a *app) quietStatus() error {
	if err := a.loadQuietConfig(); err != nil {
		a.quietBootWarning("config", fmt.Errorf("конфиг: %w", err))
	}
	if err := a.quietStateLine(); err != nil {
		return err
	}
	if window := a.overloadWindow(); window != "" {
		mark := ""
		if a.overloadQuiet(a.currentTime()) {
			mark = ", идёт сейчас"
		}
		fmt.Fprintf(a.out, "ночное окно %s%s: письма о перегрузке и фризах (cpu, io, предупреждения forkguard) молчат\n", window, mark)
	}
	return nil
}

func (a *app) quietStateLine() error {
	state, active, err := a.readQuietAt(a.currentTime())
	if err != nil {
		return err
	}
	if !active {
		fmt.Fprintln(a.out, "громко")
		return nil
	}
	left := state.Until.Sub(a.currentTime()).Round(time.Second)
	if state.BootWindow {
		fmt.Fprintf(a.out, "тихо до %s (осталось %s): %s\n", state.Until.Local().Format("15:04:05 MST"), left, state.Why)
	} else {
		fmt.Fprintf(a.out, "тихо до %s (осталось %s): %s\n", state.Until.Local().Format("2006-01-02 15:04:05 MST"), left, state.Why)
	}
	return nil
}

func (a *app) quietOn(args []string) error {
	fl := flag.NewFlagSet("quiet on", flag.ContinueOnError)
	fl.SetOutput(os.Stderr)
	untilArg := fl.String("until", "", "срок RFC3339 или локальное время ГГГГ-ММ-ДД ЧЧ:ММ")
	why := fl.String("why", "", "причина")
	by := fl.String("by", "", "имя сессии или человек, включивший режим")
	if err := fl.Parse(args); err != nil {
		return fmt.Errorf("aguard quiet on: %w", err)
	}
	if *untilArg == "" || fl.NArg() != 0 {
		return errors.New("aguard quiet on: нужен --until")
	}
	// --why, --by и предел в 7 суток — находки, не отказ: их ввёл агент, слова пользователя на них нет
	// (сам режим — пользователь 06.11, tl 2a7ed31d:1285; снятие отказов — walls-no-word-1213, пользователь 13.12
	// «Любые ограничения - только по моему прямому слову», tl 34ec935c:128226).
	if strings.TrimSpace(*why) == "" {
		fmt.Fprintln(a.out, "aguard quiet on: находка — нет --why, причина режима не записана")
	}
	if strings.TrimSpace(*by) == "" {
		fmt.Fprintln(a.out, "aguard quiet on: находка — нет --by, не видно, кто включил режим")
	}
	until, err := parseQuietUntil(*untilArg)
	if err != nil {
		return err
	}
	now := time.Now()
	if !until.After(now) {
		return errors.New("aguard quiet on: срок должен быть в будущем")
	}
	if until.After(now.Add(7 * 24 * time.Hour)) {
		fmt.Fprintln(a.out, "aguard quiet on: находка — срок дальше 7 суток")
	}
	state := quietState{Until: until, Why: *why, By: *by, At: now}
	b, err := json.Marshal(state)
	if err != nil {
		return fmt.Errorf("кодирование тихого режима: %w", err)
	}
	if err := os.MkdirAll(a.dir("quiet"), 0o700); err != nil {
		return fmt.Errorf("создание папки тихого режима: %w", err)
	}
	if err := record.WriteFileAtomic(a.quietPath(), append(b, '\n'), 0o600); err != nil {
		return err
	}
	fmt.Fprintf(a.out, "тихо до %s: %s\n", until.Local().Format("2006-01-02 15:04:05 MST"), *why)
	return nil
}

func parseQuietUntil(value string) (time.Time, error) {
	until, rfcErr := time.Parse(time.RFC3339, value)
	if rfcErr == nil {
		return until, nil
	}
	until, localErr := time.ParseInLocation("2006-01-02 15:04", value, time.Local)
	if localErr != nil {
		return time.Time{}, fmt.Errorf("aguard quiet on: неверный --until: %w", localErr)
	}
	return until, nil
}

func (a *app) quietOff(args []string) error {
	if len(args) != 0 {
		return errors.New("aguard quiet off: лишние аргументы")
	}
	if err := a.loadQuietConfig(); err != nil {
		a.quietBootWarning("config", fmt.Errorf("конфиг: %w", err))
	}
	now := a.currentTime()
	_, bootID, bootActive, bootErr := a.quietBootWindowAt(now)
	if bootErr != nil {
		a.quietBootWarning(quietBootErrorReason(bootErr), bootErr)
	}
	stateExists := false
	if _, err := os.Stat(a.quietPath()); err == nil {
		stateExists = true
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("чтение %s: %w", a.quietPath(), err)
	}
	if !stateExists && !bootActive {
		fmt.Fprintln(a.out, "не был включён")
		return nil
	}
	if bootActive {
		if err := os.MkdirAll(a.dir("quiet"), 0o700); err != nil {
			return fmt.Errorf("создание папки тихого режима: %w", err)
		}
		b, marshalErr := json.Marshal(quietBootOff{BootID: bootID})
		if marshalErr != nil {
			return fmt.Errorf("кодирование отметки тихого режима: %w", marshalErr)
		}
		if err := record.WriteFileAtomic(a.quietBootOffPath(), append(b, '\n'), 0o600); err != nil {
			return err
		}
	}
	if err := os.Remove(a.quietPath()); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("удаление %s: %w", a.quietPath(), err)
	}
	fmt.Fprintln(a.out, "громко")
	return nil
}
