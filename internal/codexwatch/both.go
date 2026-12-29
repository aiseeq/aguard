package codexwatch

import (
	"cmp"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

const (
	BothStep      = 10 * time.Minute
	growthWindow  = 2 * time.Hour
	explainWindow = growthWindow + 20*time.Minute
	launchWindow  = time.Hour
	slowWindow    = 6 * time.Hour // запуски реже нескольких в час: за час столько лишних не набирается
	seriesKeep    = slowWindow + time.Hour
	quietPeriod   = 6 * time.Hour
	minMisfit     = 3
)

// mixWindow — за какое время ищем запуски вперемешку и за какое — рост обеих учёток.
type mixWindow struct {
	launches, growth         time.Duration
	launchesText, growthText string
}

var mixWindows = []mixWindow{
	{launchWindow, growthWindow, "час", "2 ч"},
	{slowWindow, slowWindow, "6 ч", "6 ч"},
}

// Launch — новый выбор учётки. End — конец задачи worker, у незаконченной — её последняя запись. Доработка объясняет расход, но не меняет выбор.
type Launch struct {
	At, End            time.Time
	Account, Tool, Why string
	KeyFailure         string // причина неудачного обновления другой учётки
}

type point struct {
	At, Reset time.Time
	Used      float64
	Window    int // номер окна: расход может упасть и при прежнем сроке сброса
}

type series []point

// Снимок прежнего окна может прийти после сброса. В одном окне берём
// максимум, разброс resets_at до часа считаем одним и тем же сбросом.
// Падение больше windowDrop при том же сроке — новое окно, как и в State.record.
func (s series) add(p point) series {
	if len(s) > 0 {
		last := s[len(s)-1]
		d := p.Reset.Sub(last.Reset)
		if p.At.Before(last.At) || d < -time.Hour {
			return s
		}
		p.Window = last.Window
		switch {
		case d > time.Hour, p.Used < last.Used-windowDrop:
			p.Window++
		case p.Used <= last.Used:
			return s
		default:
			p.Reset = last.Reset
		}
	}
	// Ещё одна точка слева задаёт уровень, если за всё окно он не менялся.
	for len(s) > 1 && p.At.Sub(s[1].At) > seriesKeep {
		s = s[1:]
	}
	return append(s, p)
}

func (s series) growth(now time.Time, w mixWindow) (delta float64, full bool) {
	if len(s) == 0 {
		return 0, false
	}
	base, last := s[0], s[len(s)-1]
	for _, p := range s {
		if !p.At.After(now.Add(-w.growth)) {
			base = p
		}
		// До границы окна запусков нас интересует только последний известный
		// уровень, после неё — любое достижение 100 %, даже до сброса.
		if !p.At.After(now.Add(-w.launches)) {
			full = p.Used >= 100
		} else if p.Used >= 100 {
			full = true
		}
	}
	if last.Window != base.Window {
		return last.Used, full
	}
	return last.Used - base.Used, full
}

// BothState хранится отдельно от взвода сброса. Очередь переживает и закрытие случая.
type BothState struct {
	Work, Personal          series
	Checked, LastSign       time.Time
	Open                    bool
	KeyChecked, LastKeySign time.Time
	KeyOpen                 bool
	Pending                 []BothLetter
}

type BothLetter struct {
	To, Message string
	Key         bool
}

func (p BothLetter) Kind() string {
	if p.Key {
		return "key"
	}
	return "both"
}

func LoadBoth(path string) (BothState, error) { return load[BothState](path) }
func (s *BothState) Save(path string) error   { return save(path, s) }

// Measure берёт текущую пару замеров. При установке или после большого
// пропуска восстанавливает исходный уровень из обычной истории codex,
// пока сброс не очистил её. За пропущенные шаги писем не создаём.
func (s *BothState) Measure(dir string, readings []Reading, now time.Time) (bool, error) {
	if len(readings) != 2 {
		return false, nil
	}
	for _, r := range readings {
		if !validAccount(r.Account.Name) || r.At.IsZero() || r.At.After(now) || r.ResetsAt.IsZero() || r.Used < 0 || r.Used > 100 {
			return false, fmt.Errorf("неполный замер %s", r.Account.Name)
		}
	}
	if readings[0].Account.Name == readings[1].Account.Name {
		return false, nil
	}
	if now.Sub(s.Checked) > keep {
		s.Work, s.Personal = nil, nil
		for _, r := range readings {
			prev, err := LoadState(filepath.Join(dir, r.Account.Name+".json"))
			if err != nil {
				return false, err
			}
			for _, p := range prev.Samples {
				if !p.At.After(r.At) && now.Sub(p.At) <= keep {
					s.Record(Reading{Account: r.Account, At: p.At, Used: p.Used, ResetsAt: prev.ResetsAt})
				}
			}
		}
	}
	for _, r := range readings {
		s.Record(r)
	}
	// Вблизи 100 % codex снимает замеры чаще. Сохраняем их все,
	// чтобы не потерять достижение лимита перед сменой окна.
	return now.Sub(s.Checked) >= BothStep, nil
}

// Record получает замеры codexwatch в порядке их поступления, до текущего шага включительно.
func (s *BothState) Record(r Reading) {
	p := point{At: r.At, Reset: r.ResetsAt, Used: r.Used}
	switch r.Account.Name {
	case "work":
		s.Work = s.Work.add(p)
	case "personal":
		s.Personal = s.Personal.add(p)
	}
}

// misfit перебирает обе стороны и все места единственной допустимой смены.
// Возвращает, сколько запусков в лучший вариант не укладывается, и время последнего из них.
func misfit(xs []Launch) (best int, last time.Time) {
	var cut, work int
	var first string
	for _, x := range xs {
		if x.Account == "work" {
			work++
		}
	}
	best = len(xs) + 1
	left := 0
	for i := 0; i <= len(xs); i++ {
		if n := i - left + (work - left); n < best {
			best, cut, first = n, i, "work"
		}
		if n := left + (len(xs) - work - (i - left)); n < best {
			best, cut, first = n, i, "personal"
		}
		if i < len(xs) && xs[i].Account == "work" {
			left++
		}
	}
	for i, x := range xs {
		if (i < cut) != (x.Account == first) {
			last = x.At
		}
	}
	return best, last
}

// mixed ищет окно, где одной сменой учётки запуски не объяснить. xs — по времени.
func (s *BothState) mixed(now time.Time, xs []Launch) (w mixWindow, recent []Launch, last time.Time, ok bool) {
	for _, w = range mixWindows {
		_, workFull := s.Work.growth(now, w)
		_, personalFull := s.Personal.growth(now, w)
		recent = launchesSince(xs, now.Add(-w.launches))
		var k int
		if k, last = misfit(recent); k >= minMisfit && !workFull && !personalFull {
			return w, recent, last, true
		}
	}
	return mixWindows[0], launchesSince(xs, now.Add(-launchWindow)), time.Time{}, false
}

func launchesSince(xs []Launch, from time.Time) []Launch {
	i, _ := slices.BinarySearchFunc(xs, from, func(l Launch, t time.Time) int { return l.At.Compare(t) })
	return xs[i:]
}

// Check решает только за сейчас. При неполных журналах нельзя заключить,
// что запусков не было. Вперемешку на известных запусках — уже достаточный признак.
func (s *BothState) Check(now time.Time, launches []Launch, complete bool) string {
	s.Checked = now
	known := map[string]bool{}
	var past []Launch
	for _, l := range launches {
		if l.At.After(now) {
			continue
		}
		past = append(past, l)
		if !l.At.Before(now.Add(-explainWindow)) || !l.End.Before(now.Add(-explainWindow)) {
			known[l.Account] = true
		}
	}
	slices.SortFunc(past, func(a, b Launch) int {
		return cmp.Or(a.At.Compare(b.At), cmp.Compare(a.Account, b.Account))
	})
	var missing []string
	if work, _ := s.Work.growth(now, mixWindows[0]); complete && work >= 1 && !known["work"] {
		missing = append(missing, "work")
	}
	if personal, _ := s.Personal.growth(now, mixWindows[0]); complete && personal >= 1 && !known["personal"] {
		missing = append(missing, "personal")
	}
	w, recent, last, mixed := s.mixed(now, past)
	if !mixed && len(missing) == 0 {
		if complete && now.Sub(s.LastSign) >= quietPeriod {
			s.Open = false
		}
		return ""
	}
	// В длинном окне признак держится ещё часы после последнего запуска не на той учётке.
	if len(missing) > 0 || w.launches == launchWindow {
		last = now
	}
	if last.After(s.LastSign) {
		s.LastSign = last
	}
	work, _ := s.Work.growth(now, w)
	personal, _ := s.Personal.growth(now, w)
	if s.Open || work < 1 || personal < 1 {
		return ""
	}
	s.Open = true
	head := fmt.Sprintf("aguard codex %s. Расходуются обе учётки ChatGPT. За %s work +%.0f%%, personal +%.0f%%.", local(now), w.growthText, work, personal)
	if len(missing) > 0 {
		head += fmt.Sprintf("\nРасход мимо worker на %s. За 140 мин там не было задач и вызовов судей.", strings.Join(missing, " и "))
	}
	return head + describeLaunches(recent, w.launchesText, mixed)
}

func otherAccount(first string) string {
	if first == "work" {
		return "personal"
	}
	return "work"
}

func describeLaunches(xs []Launch, window string, mixed bool) string {
	var b strings.Builder
	accounts := map[string]int{}
	groups := make(map[string]map[string]int)
	for _, x := range xs {
		accounts[x.Account]++
		if groups[x.Tool] == nil {
			groups[x.Tool] = make(map[string]int)
		}
		groups[x.Tool][x.Account+" ("+cmp.Or(x.Why, "причина не записана")+")"]++
	}
	if mixed {
		fmt.Fprintf(&b, "\nЗапуски вперемешку. За %s work — %d, personal — %d, одной сменой учётки этого не объяснить.", window, accounts["work"], accounts["personal"])
		b.WriteString("\nУчётку всем выдаёт worker account pick. Сверьте, кто расходится с остальными и по какой причине.")
	}
	if len(groups["worker"]) == 0 {
		fmt.Fprintf(&b, "\nНовых задач worker за %s нет.", window)
	}
	for _, tool := range slices.Sorted(maps.Keys(groups)) {
		title := "Судья " + tool
		if tool == "worker" {
			title = "Новые задачи worker"
		}
		var parts []string
		for _, key := range slices.Sorted(maps.Keys(groups[tool])) {
			parts = append(parts, fmt.Sprintf("%s — %d", key, groups[tool][key]))
		}
		fmt.Fprintf(&b, "\n%s за %s — %s.", title, window, strings.Join(parts, ". "))
	}
	return b.String()
}
