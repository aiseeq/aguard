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
	quietPeriod   = 6 * time.Hour
	minMisfit     = 3
)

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
	// Ещё одна точка слева задаёт уровень, если за три часа он не менялся.
	for len(s) > 1 && p.At.Sub(s[1].At) > keep {
		s = s[1:]
	}
	return append(s, p)
}

func (s series) growth(now time.Time) (delta float64, full bool) {
	if len(s) == 0 {
		return 0, false
	}
	base, last := s[0], s[len(s)-1]
	for _, p := range s {
		if !p.At.After(now.Add(-growthWindow)) {
			base = p
		}
		// До границы часа нас интересует только последний известный
		// уровень, после неё — любое достижение 100 %, даже до сброса.
		if !p.At.After(now.Add(-launchWindow)) {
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
	for i := range readings {
		r := &readings[i]
		if !validAccount(r.Account.Name) || r.At.IsZero() || r.At.After(now) || r.ResetsAt.IsZero() || r.Used < 0 || r.Used > 100 {
			return false, fmt.Errorf("неполный замер %s", r.Account.Name)
		}
	}
	if readings[0].Account.Name == readings[1].Account.Name {
		return false, nil
	}
	if now.Sub(s.Checked) > keep {
		s.Work, s.Personal = nil, nil
		for i := range readings {
			r := &readings[i]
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
	for i := range readings {
		s.Record(readings[i])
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

// misfit — сколько запусков останется не на той учётке при лучшем месте и направлении единственной допустимой смены.
func misfit(xs []Launch) int {
	work := 0
	for _, x := range xs {
		if x.Account == "work" {
			work++
		}
	}
	best := len(xs)
	left := 0 // запуски work до места смены
	for i := 0; i <= len(xs); i++ {
		best = min(best, i-left+work-left, left+len(xs)-work-(i-left))
		if i < len(xs) && xs[i].Account == "work" {
			left++
		}
	}
	return best
}

// launchesNow — запуски за launchWindow по времени и учётки, у которых за explainWindow был хоть один запуск.
func launchesNow(launches []Launch, now time.Time) (recent []Launch, known map[string]bool) {
	known = map[string]bool{}
	for _, l := range launches {
		if l.At.After(now) {
			continue
		}
		if !l.At.Before(now.Add(-launchWindow)) {
			recent = append(recent, l)
		}
		if !l.At.Before(now.Add(-explainWindow)) || !l.End.Before(now.Add(-explainWindow)) {
			known[l.Account] = true
		}
	}
	slices.SortFunc(recent, func(a, b Launch) int {
		return cmp.Or(a.At.Compare(b.At), cmp.Compare(a.Account, b.Account))
	})
	return recent, known
}

// Check решает только за сейчас. При неполных журналах нельзя заключить,
// что запусков не было. Вперемешку на известных запусках — уже достаточный признак.
func (s *BothState) Check(now time.Time, launches []Launch, complete bool) string {
	s.Checked = now
	work, wf := s.Work.growth(now)
	personal, pf := s.Personal.growth(now)
	recent, known := launchesNow(launches, now)
	var missing []string
	if complete && work >= 1 && !known["work"] {
		missing = append(missing, "work")
	}
	if complete && personal >= 1 && !known["personal"] {
		missing = append(missing, "personal")
	}
	mixed := misfit(recent) >= minMisfit && !wf && !pf
	if !mixed && len(missing) == 0 {
		if complete && now.Sub(s.LastSign) >= quietPeriod {
			s.Open = false
		}
		return ""
	}
	s.LastSign = now
	if s.Open || work < 1 || personal < 1 {
		return ""
	}
	s.Open = true
	msg := fmt.Sprintf("aguard codex %s. Расходуются обе учётки ChatGPT. За 2 ч work +%.0f%%, personal +%.0f%%.", local(now), work, personal)
	if len(missing) > 0 {
		msg += fmt.Sprintf("\nРасход мимо worker на %s. За 140 мин там не было задач и вызовов судей.", strings.Join(missing, " и "))
	}
	return msg + describeLaunches(recent, mixed)
}

func otherAccount(first string) string {
	if first == "work" {
		return "personal"
	}
	return "work"
}

func describeLaunches(xs []Launch, mixed bool) string {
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
		fmt.Fprintf(&b, "\nЗапуски вперемешку. За час work — %d, personal — %d, одной сменой учётки этого не объяснить.", accounts["work"], accounts["personal"])
		b.WriteString("\nУчётку всем выдаёт worker account pick. Сверьте, кто расходится с остальными и по какой причине.")
	}
	if len(groups["worker"]) == 0 {
		b.WriteString("\nНовых задач worker за час нет.")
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
		fmt.Fprintf(&b, "\n%s за час — %s.", title, strings.Join(parts, ". "))
	}
	return b.String()
}
