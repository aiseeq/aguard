package cllog

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/aiseeq/akit/v2/grown"
)

// Restart — cl останавливает claude и поднимает ту же беседу на установленной версии. Строка — «<имя> pid=<N>: » и это.
func Restart(sessionID, version string) string {
	return fmt.Sprintf("SIGTERM, поднимаю --resume %s на %s", sessionID, version)
}

var reLift = regexp.MustCompile(`^(.+?) pid=\d+: SIGTERM, поднимаю --resume (\S+) на (\S+)$`)
var reCompactLift = regexp.MustCompile(`^(.+?) pid=\d+ act: сжимаю: контекст \d+ тыс\.; SIGTERM, /compact, поднимаю --resume ([^\s;]+)(?:; .*)?$`)
var reResetLift = regexp.MustCompile(`^(.+?) pid=\d+ act: сбрасываю: контекст \d+ тыс\.; SIGTERM, поднимаю новую беседу вместо ([^\s;]+)(?:; .*)?$`)

// Lift — перезапуск сессии и чем он кончился. Version — на какую версию (строка Restart); у перезапуска со сжатием или
// со сбросом пусто, и подъёмом считается любая.
type Lift struct {
	Name, Session, Version string
	At                     time.Time
	// Up — первая строка решения о поднявшемся claude; ноль — её нет.
	Up time.Time
	// Cancelled — SIGTERM не дошёл, работает прежний claude.
	Cancelled bool
	left      []leftWindow
}

// leftWindow — окно папки dir, которое cl не прошёл; text — его строка без имени и pid.
type leftWindow struct{ dir, text string }

// Left — строка об оставленном до подъёма окне, которое cl потом не подтвердил; пусто — такого нет. Подъём её не
// снимает: окно нажал человек.
func (l *Lift) Left() string {
	if len(l.left) == 0 {
		return ""
	}
	return l.left[0].text
}

func (l *Lift) passed(dir string) {
	l.left = slices.DeleteFunc(l.left, func(w leftWindow) bool { return w.dir == dir })
}

// parseLift — строка о начале перезапуска: на версию, со сжатием или со сбросом.
func parseLift(body string) (Lift, bool) {
	if !strings.Contains(body, " SIGTERM, ") { // журнал — десятки тысяч строк, перезапусков в нём сотни
		return Lift{}, false
	}
	for _, re := range []*regexp.Regexp{reLift, reCompactLift, reResetLift} {
		if m := re.FindStringSubmatch(body); m != nil {
			l := Lift{Name: m[1], Session: m[2]}
			if len(m) > 3 {
				l.Version = m[3]
			}
			return l, true
		}
	}
	return Lift{}, false
}

// trackLift относит строку к последнему незаконченному перезапуску сессии с этим именем.
func (s *TrustState) trackLift(when time.Time, body string, window TrustEvent, isWindow bool, identity string, accountPassed bool) {
	if l, ok := parseLift(body); ok {
		if s.open == nil {
			s.open = map[string]int{}
		}
		s.open[l.Name] = len(s.lifts)
		l.At = when
		s.lifts = append(s.lifts, l)
		return
	}
	if len(s.open) == 0 {
		return
	}
	if isWindow {
		if i, ok := s.open[window.Name]; ok {
			l := &s.lifts[i]
			l.passed(window.Dir)
			if !window.Confirmed {
				_, text, _ := strings.Cut(body, ": ")
				l.left = append(l.left, leftWindow{window.Dir, text})
			}
		}
		return
	}
	if i, ok := s.open[identity]; ok {
		switch {
		case accountPassed:
			s.lifts[i].passed(accountDir)
		case strings.HasSuffix(body, cancelledSuffix):
			s.lifts[i].Cancelled = true
			delete(s.open, identity)
		}
		return
	}
	if m := reUp.FindStringSubmatch(body); m != nil {
		if i, ok := s.open[m[1]]; ok && (s.lifts[i].Version == "" || s.lifts[i].Version == m[2]) {
			s.lifts[i].Up = when
			delete(s.open, m[1])
		}
	}
}

// Log читает дописываемый журнал cl: каждый вызов разбирает только новые байты. Один на всех читателей демона.
type Log struct {
	mu     sync.Mutex
	state  TrustState
	offset int64
	loaded bool
	mark   grown.Mark
}

// Windows — окна доверия и учётки в журнале path.
func (l *Log) Windows(path string) ([]TrustEvent, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if err := l.refresh(path); err != nil {
		return nil, err
	}
	events, _, err := l.state.Snapshot()
	return events, err
}

// Lifts — перезапуски с since по порядку журнала path. Журнала нет — cl ещё ничего не писал, перезапусков нет.
func (l *Log) Lifts(path string, since time.Time) ([]Lift, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if err := l.refresh(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	return l.state.liftsSince(since), nil
}

// liftsSince — копии перезапусков с since: следующие строки журнала их не меняют.
func (s *TrustState) liftsSince(since time.Time) []Lift {
	var out []Lift
	for i := range s.lifts {
		if lift := s.lifts[i]; !lift.At.Before(since) {
			lift.left = slices.Clone(lift.left)
			out = append(out, lift)
		}
	}
	return out
}

// journalTail — сколько журнала читать при первом заходе: 8 МБ — больше недели самых шумных суток (17.12.2026: 0,9 МБ).
// Весь журнал растёт годами, а cl до конца этого чтения ждёт сокет перезапусков (cl-journal-growth).
const journalTail = 8 << 20

func (l *Log) refresh(path string) error {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		l.state.rotate()
		l.offset, l.loaded, l.mark = 0, false, grown.Mark{}
		return err
	}
	if err != nil {
		return fmt.Errorf("открыть журнал cl %s: %w", path, err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return fmt.Errorf("получить сведения о журнале cl %s: %w", path, err)
	}
	state, err := l.mark.Check(f)
	if err != nil {
		return fmt.Errorf("проверить журнал cl %s: %w", path, err)
	}
	if !l.loaded || state == grown.Rewritten || state == grown.Another {
		l.state.rotate()
		l.offset, l.loaded = 0, true
	}
	from := l.offset
	tail := from == 0 && info.Size() > journalTail
	if tail {
		from = info.Size() - journalTail
	}
	if info.Size() > from {
		chunk := make([]byte, int(info.Size()-from))
		if _, err := f.ReadAt(chunk, from); err != nil {
			return fmt.Errorf("дочитать журнал cl %s: %w", path, err)
		}
		if tail { // хвост начался посреди строки
			_, chunk, _ = bytes.Cut(chunk, []byte("\n"))
		}
		if err := l.state.Append(chunk); err != nil {
			l.state.Reset()
			l.offset = 0
			return err
		}
		l.offset = info.Size()
	}
	if l.mark, err = grown.Of(f, l.offset); err != nil { // обрезан, пока читался: в следующий раз с начала
		l.loaded = false
		return fmt.Errorf("отметить журнал cl %s: %w", path, err)
	}
	return nil
}

// rotate — журнал начался заново (ротация, усечение): окна забываются, а начатый подъём кончится уже в новом файле.
func (s *TrustState) rotate() { *s = TrustState{lifts: s.lifts, open: s.open} }
