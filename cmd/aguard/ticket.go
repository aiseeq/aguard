package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/aiseeq/akit/v2/sessionname"
	"github.com/aiseeq/akit/v2/taskstate"
)

// classTicket — тикет класса в папке хозяина: заметка в открытый
// <base>[-N] или новый со ссылкой на последний закрытый. Хозяина нет — лиду; папки хозяина нет — лиду с его именем.
type classTicket struct {
	watcher  string // disk: журнал и учёт
	owner    string // "" — тикет лиду
	lead     string
	tk       string
	log      bool   // mode = log: только журнал «завёл бы»
	base     string // slug класса: io-freeze-go, disk-stale
	title    string
	what     string // класс для учёта «завёл бы»
	count    int64  // находок или случаев в тикете
	unit     string // cases, records
	sendAuth bool
	// text — текст нового тикета: prev — последний закрытый тикет класса, redirect — «lead (за хозяин)», когда папки
	// хозяина нет и тикет лиду.
	text func(prev, redirect string) string
	note string // заметка в открытый тикет
	// fresh — что из находок ещё не разобрано в закрытом прежнем тикете (closed — время закрытия, body — его текст):
	// их число и текст нового тикета. Без этого закрытие давало дубль на хвосте старой серии (io-freeze-rg-3 18.11 на
	// случай 10:39 при rg-2, закрытом в 11:21), а у disk — на той же записи stale, оставленной с доводом. nil — все
	// новые. dropped — отсеянные находки для журнала: отброшенное можно найти.
	fresh func(closed time.Time, body string) (n int64, text func(prev, redirect string) string, dropped string)
}

// classTicket — тикет или заметка; ошибка — tk упал или ответил непонятно, либо письмо с заметкой не дошло.
func (a *app) classTicket(ctx context.Context, t classTicket) error {
	who := t.owner
	if who == "" {
		who = t.lead
	}
	dir, err := a.sessionDir(t.watcher, who, t.lead)
	redirect := ""
	if err != nil { // хозяин есть, его папки нет (задание бойца от сессии без проекта): тикет лиду с именем хозяина
		a.warn(t.watcher, "папка хозяина не найдена, тикет — лиду", "owner", who, "err", err)
		dir, redirect = a.home, t.lead+" (за "+who+")"
	}
	if t.log {
		a.log.Info("aguard "+t.watcher+": завёл бы тикет", "dir", dir, "slug", t.base, t.unit, t.count)
		a.note(t.watcher, "ticket_would", t.what, who, t.count, t.unit)
		return nil
	}
	res, err := tkSignal(ctx, t, dir, nil)
	if err != nil {
		return err
	}
	if res.outcome == "none" { // открытого нет; назван последний закрытый, если он был
		if res.slug != "" && t.fresh != nil {
			closed, body, ok, err := ticketClosedAt(res.path)
			if err != nil { // повтор не теряем: находки — в новый тикет целиком
				a.warn(t.watcher, "время закрытия прежнего тикета не прочитано", "prev", res.slug, "err", err)
			}
			if ok {
				n, text, dropped := t.fresh(closed, body)
				if dropped != "" {
					a.log.Info("aguard "+t.watcher+": находки старой серии — разобраны в закрытом тикете", "dir", dir,
						"prev", res.slug, "closed", closed.Format(time.DateTime), "started", dropped, "fresh", n)
					a.note(t.watcher, "ticket_old_series", res.slug, who, t.count-n, t.unit)
				}
				if n == 0 {
					return nil
				}
				t.count, t.text = n, text
			}
		}
		// Тикет за это время мог открыть другой: исход тогда noted или tracked.
		if res, err = tkSignal(ctx, t, dir, strings.NewReader(t.text(res.slug, redirect))); err != nil {
			return err
		}
	}
	switch res.outcome {
	case "created":
		a.note(t.watcher, "ticket_new", res.slug, who, t.count, t.unit)
	case "noted":
		a.note(t.watcher, "ticket_note", res.slug, who, t.count, t.unit)
	case "tracked":
		return a.classTrackedTicket(t, who, redirect, res)
	default:
		return fmt.Errorf("tk signal %s в %s: исход %q после --text", t.base, dir, res.outcome)
	}
	return nil
}

// classTrackedTicket — открытый тикет под git: tk ничего не записал, заметка уходит хозяину письмом.
func (a *app) classTrackedTicket(t classTicket, who, redirect string, res tkSignalResult) error {
	ticketOwner := who
	if redirect != "" {
		ticketOwner = t.lead
	}
	a.log.Info("aguard "+t.watcher+": заметка не записана в тикет под git", "path", res.path, "note", t.note)
	alive, aliveErr := a.reg.Alive()
	if aliveErr == nil {
		aliveErr = a.sendAlive(alive, ticketOwner, t.sendAuth, "disk.ticket_note", t.note)
	}
	if aliveErr != nil {
		a.warn(t.watcher, "письмо с заметкой не отправлено", "to", ticketOwner, "note", t.note, "err", aliveErr)
		a.note(t.watcher, "ticket_note_letter_failed", res.slug, ticketOwner, t.count, t.unit)
		return fmt.Errorf("письмо с заметкой в тикет %s хозяину %s: %w", res.slug, ticketOwner, aliveErr)
	}
	a.note(t.watcher, "ticket_note_letter", res.slug, ticketOwner, t.count, t.unit)
	return nil
}

// tkSignalResult — ответ tk signal: исход (created, noted, tracked, none), slug и полный путь тикета; у none они есть,
// когда у класса был закрытый тикет.
type tkSignalResult struct{ outcome, slug, path string }

// noteArg — заметка, которую tk примет: он отказывает на управляющих знаках, кроме табуляции, и битом UTF-8 (бывают в именах файлов), а
// ядро — на аргументе от 128 КиБ. Отказ оставил бы находки без тикета навсегда: заметка идёт и с --text.
func noteArg(note string) string {
	const limit = 32 << 10
	note = strings.Map(func(r rune) rune {
		if r != '\t' && unicode.IsControl(r) || unicode.In(r, unicode.Zl, unicode.Zp) {
			return unicode.ReplacementChar
		}
		return r
	}, note) // битые байты Map тоже меняет на ReplacementChar
	if len(note) <= limit {
		return note
	}
	return strings.ToValidUTF8(note[:limit], "") + "… (обрезано)" //nolint:string-truncation-splits-rune // ToValidUTF8 убирает разрезанный символ
}

// tkSignal — заметка в открытый тикет класса; text — новый тикет, если открытого нет (nil — не заводить).
func tkSignal(ctx context.Context, t classTicket, dir string, text io.Reader) (tkSignalResult, error) {
	args := []string{"signal", t.base, "--note", noteArg(t.note), "--by", "aguard"}
	if text != nil {
		args = append(args, "--text", "-", "--title", t.title, "--prio", "MED", "--diff", "HUNT")
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, t.tk, args...)
	cmd.WaitDelay = queueExternalKillWait
	cmd.Dir, cmd.Stdin = dir, text
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return tkSignalResult{}, fmt.Errorf("tk signal %s в %s: %w: %s", t.base, dir, err, strings.TrimSpace(stderr.String()))
	}
	res, ok := parseTkSignal(string(out))
	if !ok { // чужой ответ не принимается за «открытого нет»: иначе повтор завёл бы второй тикет
		return tkSignalResult{}, fmt.Errorf("tk signal %s в %s: непонятный ответ %q", t.base, dir, out)
	}
	return res, nil
}

// parseTkSignal разбирает ответ: одна строка «исход slug путь», в пути бывают пробелы; без slug и пути — только none.
func parseTkSignal(out string) (tkSignalResult, bool) {
	line := strings.TrimSuffix(out, "\n")
	outcome, rest, _ := strings.Cut(line, " ")
	slug, path, _ := strings.Cut(rest, " ")
	known := slices.Contains([]string{"created", "noted", "tracked", "none"}, outcome)
	named := slug != "" && filepath.IsAbs(path)
	if strings.Contains(line, "\n") || !known || !named && line != "none" {
		return tkSignalResult{}, false
	}
	return tkSignalResult{outcome, slug, path}, true
}

// ticketClosedAt — время закрытия тикета (последняя закрывающая запись журнала, местное время, начало минуты) и текст
// тикета до неё: заметка после закрытия в разборе не участвовала. Не поле changed из tk ls: поздняя заметка в закрытом
// тикете сдвинула бы границу и спрятала настоящий повтор. Файла или записи нет — false без ошибки: находки считаются
// новыми, повтор не теряется.
func ticketClosedAt(path string) (time.Time, string, bool, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return time.Time{}, "", false, nil
	}
	if err != nil {
		return time.Time{}, "", false, fmt.Errorf("тикет %s: %w", path, err)
	}
	text := string(data)
	record, ok := taskstate.LastClosingRecord(text, "")
	if !ok {
		return time.Time{}, "", false, nil
	}
	closed, err := time.ParseInLocation("2006-01-02 15:04", record.Stamp, time.Local)
	if err != nil {
		return time.Time{}, "", false, fmt.Errorf("тикет %s: %w", path, err)
	}
	return closed, text[:record.Offset], true, nil
}

// sessionDir — папка тикетов сессии: своя папка в ~/git или ~/work, иначе строка таблицы имён cl, иначе папка админа из
// [admins]; лид — домашняя.
// Таблица битая и прошлой нет — ошибка: тикет уходит лиду с именем хозяина, а не в папку по догадке. watcher — чей тикет.
func (a *app) sessionDir(watcher, who, lead string) (string, error) {
	if who == lead {
		return a.home, nil
	}
	table, err := a.namesTable(watcher)
	if err != nil {
		return "", err
	}
	if dir, err := sessionname.Primary(who, a.home, table); err != nil || dir != "" {
		return dir, err
	}
	c, err := a.config()
	if err != nil {
		return "", err
	}
	for _, dir := range slices.Sorted(maps.Keys(c.Admins)) {
		if c.Admins[dir] == who {
			return dir, nil
		}
	}
	return "", fmt.Errorf("папка сессии %s не найдена (таблица имён cl, admins, ~/git|~/work/<проект>)", who)
}
