package codexwatch

import (
	"bufio"
	"compress/gzip"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

type fixtureEvent struct {
	Kind, Account, Tool string
	At                  time.Time
	Used, Ended         float64
	ResetsAt            int64 `json:"resets_at"`
	Escalated           bool
	pick
}

func readBothFixture(t *testing.T) []fixtureEvent {
	t.Helper()
	f, err := os.Open("testdata/both.jsonl.gz")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	z, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	defer z.Close()
	var out []fixtureEvent
	s := bufio.NewScanner(z)
	for s.Scan() {
		var x fixtureEvent
		dec := json.NewDecoder(strings.NewReader(s.Text()))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&x); err != nil {
			t.Fatal(err)
		}
		if !validAccount(x.Account) || (x.Kind != "limit" && x.Kind != "launch") {
			t.Fatalf("неверная запись %+v", x)
		}
		out = append(out, x)
	}
	if err := s.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestBothHistory(t *testing.T) {
	events := readBothFixture(t)
	cet := time.FixedZone("CET", 3600)
	start := time.Date(2026, 12, 14, 8, 0, 0, 0, cet)
	end := time.Date(2026, 12, 29, 19, 30, 0, 0, cet)
	var state BothState
	var active []Launch
	var times, messages []string
	for now := start; !now.After(end); now = now.Add(BothStep) {
		for len(events) > 0 && !events[0].At.After(now) {
			e := events[0]
			events = events[1:]
			if e.Kind == "limit" {
				state.Record(Reading{Account: Account{Name: e.Account}, At: e.At, Used: e.Used, ResetsAt: time.Unix(e.ResetsAt, 0)})
				continue
			}
			stop := time.Unix(0, int64(e.Ended*1e9))
			if stop.Before(e.At) {
				stop = e.At
			}
			active = append(active, Launch{At: e.At, End: stop, Account: e.Account, Tool: e.Tool, Why: e.why(), KeyFailure: e.keyFailure(e.Account)})
		}
		active = slices.DeleteFunc(active, func(l Launch) bool { return l.End.Before(now.Add(-explainWindow)) && l.At.Before(now.Add(-slowWindow)) })
		visible := slices.Clone(active)
		for i, l := range visible {
			if l.End.After(now) {
				visible[i].End = now // задача ещё пишет
			}
		}
		if msg := state.CheckKey(now, visible, nil, true); msg != "" {
			t.Fatalf("лишнее письмо %s", msg)
		}
		if msg := state.Check(now, visible, true); msg != "" {
			times = append(times, now.Format("02 15:04"))
			messages = append(messages, msg)
			t.Log(times[len(times)-1], msg)
		}
	}
	want := []string{"14 10:00", "15 06:40", "15 23:10", "26 22:20", "29 14:40"}
	if !slices.Equal(times, want) {
		t.Fatalf("письма %v, ожидались %v", times, want)
	}
	for i, parts := range [][]string{
		{"work +1%, personal +1%", "worker за час — personal (причина не записана) — 6", "work (причина не записана) — 5"},
		{"work +5%, personal +1%", "worker за час — personal (причина не записана) — 31", "work (причина не записана) — 22"},
		{"work +1%, personal +2%", "work — 93, personal — 9", "chooks за час — work (причина не записана) — 83", "said за час — work (причина не записана) — 10", "worker за час — personal"},
		{"work +1%, personal +1%", "мимо worker на work"},
		{"work +1%, personal +3%", "ключ или подписка кончаются до задачи", "правило"},
	} {
		for _, part := range parts {
			if !strings.Contains(messages[i], part) {
				t.Errorf("%s нет %q", times[i], part)
			}
		}
		if i != 3 && strings.Contains(messages[i], "мимо worker") {
			t.Error(times[i], "ложное «мимо worker»")
		}
	}
}

func bothGrowth(now time.Time) BothState {
	var s BothState
	for _, a := range []string{"work", "personal"} {
		s.Record(Reading{Account: Account{Name: a}, At: now.Add(-2 * time.Hour), Used: 10, ResetsAt: reset})
		s.Record(Reading{Account: Account{Name: a}, At: now, Used: 11, ResetsAt: reset})
	}
	return s
}

func alternating(now time.Time) []Launch {
	var xs []Launch
	for i := range 8 {
		x := Launch{At: now.Add(time.Duration(i-8) * time.Minute), Account: "personal", Tool: "worker"}
		if i%2 == 0 {
			x.Account, x.Tool = "work", "chooks"
		}
		xs = append(xs, x)
	}
	return xs
}

func TestBothJudgesAndRotation(t *testing.T) {
	s := bothGrowth(t0)
	xs := alternating(t0)
	if msg := s.Check(t0, xs[:6], true); msg != "" {
		t.Fatal(msg)
	}
	if msg := s.Check(t0, xs, true); !strings.Contains(msg, "chooks") || strings.Contains(msg, "мимо worker") || !strings.Contains(msg, "За час work — 4, personal — 4") || strings.Contains(msg, "лишн") {
		t.Fatal(msg)
	}
	s = bothGrowth(t0)
	for i := range xs {
		xs[i].Tool = "worker"
		if i < 4 {
			xs[i].Account = "work"
		} else {
			xs[i].Account = "personal"
		}
	}
	if msg := s.Check(t0, xs, true); msg != "" {
		t.Fatal(msg)
	}
}

// Запуск раз в 12 минут вперемешку: за час трёх лишних нет, за шесть часов — есть.
func TestBothSlowMix(t *testing.T) {
	var s BothState
	var xs []Launch
	var letters []time.Time
	step := func(now time.Time, mixed bool) {
		since := now.Sub(t0)
		for i, a := range []string{"work", "personal"} {
			if !mixed && a == "personal" {
				continue // чередование кончилось: дальше тратит одна учётка
			}
			s.Record(Reading{Account: Account{Name: a}, At: now, Used: 10 + float64(since/time.Hour), ResetsAt: reset})
			at := now.Add(time.Duration(i-1) * 5 * time.Minute)
			xs = append(xs, Launch{At: at, End: at, Account: a, Tool: "worker"})
		}
		if msg := s.Check(now, xs, true); msg != "" {
			letters = append(letters, now)
			if !strings.Contains(msg, "За 6 ч work +") || !strings.Contains(msg, "Новые задачи worker за 6 ч") || strings.Contains(msg, "мимо worker") {
				t.Fatal(msg)
			}
		}
	}
	now := t0
	for ; now.Before(t0.Add(12 * time.Hour)); now = now.Add(30 * time.Minute) {
		step(now, true)
	}
	if len(letters) != 1 || letters[0].Sub(t0) > 3*time.Hour {
		t.Fatal("письма", letters)
	}
	stopped := now
	for ; s.Open && now.Before(stopped.Add(12*time.Hour)); now = now.Add(30 * time.Minute) {
		step(now, false)
	}
	if len(letters) != 1 || now.Sub(stopped) > quietPeriod+time.Hour {
		t.Fatal("случай не закрыт через 6 ч после последнего лишнего запуска", letters, now.Sub(stopped))
	}
}

func TestBothUnexplainedAndDraining(t *testing.T) {
	s := bothGrowth(t0)
	xs := []Launch{{At: t0, Tool: "worker", Account: "personal"}, {At: t0.Add(-6 * time.Hour), End: t0, Tool: "worker", Account: "work"}}
	if msg := s.Check(t0, xs, true); msg != "" {
		t.Fatal(msg)
	}
	xs[1].End = t0.Add(-explainWindow)
	if msg := s.Check(t0, xs, true); msg != "" {
		t.Fatal(msg)
	}
	xs[1].End = xs[1].End.Add(-time.Second)
	if msg := s.Check(t0, xs, false); msg != "" {
		t.Fatal(msg)
	}
	if msg := s.Check(t0, xs, true); !strings.Contains(msg, "мимо worker на work") {
		t.Fatal(msg)
	}
}

func TestBothResetLateAndFull(t *testing.T) {
	var s series
	for i, p := range []point{{Used: 98, Reset: reset}, {Used: 100, Reset: reset}, {Used: 3, Reset: reset.Add(7 * 24 * time.Hour)}, {Used: 100, Reset: reset}, {Used: 1, Reset: reset.Add(7 * 24 * time.Hour)}} {
		p.At = t0.Add(time.Duration(i-5) * 10 * time.Minute)
		s = s.add(p)
	}
	if d, full := s.growth(t0, mixWindows[0]); d != 3 || !full {
		t.Fatal(s, d, full)
	}
	state := bothGrowth(t0)
	state.Work = s
	if msg := state.Check(t0, alternating(t0), true); msg != "" {
		t.Fatal(msg)
	}
}

func TestBothDropInSameWindow(t *testing.T) {
	var s series
	for i, used := range []float64{100, 0, 2, 5, 4} {
		s = s.add(point{At: t0.Add(time.Duration(i-13) * 10 * time.Minute), Reset: reset, Used: used})
	}
	if d, full := s.growth(t0, mixWindows[0]); d != 5 || full {
		t.Fatal(s, d, full)
	}
}

func TestBothCaseRestart(t *testing.T) {
	s := bothGrowth(t0)
	path := filepath.Join(t.TempDir(), "state.json")
	if s.Check(t0, nil, true) == "" {
		t.Fatal("нет первого письма")
	}
	if err := s.Save(path); err != nil {
		t.Fatal(err)
	}
	s, err := LoadBoth(path)
	if err != nil {
		t.Fatal(err)
	}
	if s.Check(t0.Add(BothStep), nil, true) != "" {
		t.Fatal("повтор после перезапуска")
	}
	later := t0.Add(7 * time.Hour)
	s.Check(later, alternating(later), true)
	s.Check(later.Add(quietPeriod-BothStep), nil, true)
	if !s.Open {
		t.Fatal("признак без роста должен продлевать случай")
	}
	s.Check(later.Add(quietPeriod), nil, true)
	if s.Open {
		t.Fatal("не закрыт после тишины")
	}
	next := later.Add(quietPeriod + BothStep)
	for _, a := range []string{"work", "personal"} {
		s.Record(Reading{Account: Account{Name: a}, At: next, Used: 12, ResetsAt: reset})
	}
	if s.Check(next, nil, true) == "" {
		t.Fatal("нет нового письма")
	}
}
