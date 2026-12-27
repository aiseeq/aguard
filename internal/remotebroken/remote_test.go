package remotebroken

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const sample = `{"at":"2026-10-28T14:16:03+01:00","project":"/home/alice/git/graft","task":"exec","host":"pc","reason":"ssh: connect to host fedora-pc.local port 1: No route to host","pid":1772652,"ppid":1772642,"cwd":"/home/alice/git/graft","claude_pid":"1254137","worker":""}`

func TestParseExample(t *testing.T) {
	e, err := Parse([]byte(sample))
	if err != nil {
		t.Fatal(err)
	}
	if e.Host != "pc" || e.Task != "exec" || e.ClaudePID != "1254137" || e.At.Hour() != 14 {
		t.Fatalf("неверная запись: %+v", e)
	}
}

func TestReadNewSeedsAndReadsAppends(t *testing.T) {
	file := filepath.Join(t.TempDir(), "remote.jsonl")
	if err := os.WriteFile(file, []byte(sample+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var s State
	got, err := ReadNew(file, &s, nil)
	if err != nil || len(got) != 0 || !s.Seeded {
		t.Fatalf("первый проход: %v, %d, %+v", err, len(got), s)
	}
	f, err := os.OpenFile(file, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.WriteString(sample + "\n")
	f.Close()
	if err != nil {
		t.Fatal(err)
	}
	got, err = ReadNew(file, &s, nil)
	if err != nil || len(got) != 1 {
		t.Fatalf("дополнение: %v, %d", err, len(got))
	}
}

func TestReadNewMissingFileThenFirstEvent(t *testing.T) {
	file := filepath.Join(t.TempDir(), "remote.jsonl")
	var s State
	if got, err := ReadNew(file, &s, nil); err != nil || len(got) != 0 || !s.Seeded {
		t.Fatalf("пустой проход: err=%v events=%d state=%+v", err, len(got), s)
	}
	if err := os.WriteFile(file, []byte(sample+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := ReadNew(file, &s, nil)
	if err != nil || len(got) != 1 {
		t.Fatalf("первая запись после создания файла: err=%v events=%d", err, len(got))
	}
}

func TestReadNewTruncationAndBadLine(t *testing.T) {
	file := filepath.Join(t.TempDir(), "remote.jsonl")
	if err := os.WriteFile(file, []byte(sample+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	s := State{Seeded: true, Offset: 10000}
	if err := os.WriteFile(file, []byte("{bad}\n"+sample+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	warnings := 0
	got, err := ReadNew(file, &s, func(error) { warnings++ })
	if err != nil || len(got) != 1 || warnings != 1 {
		t.Fatalf("обрезка и битая строка: err=%v got=%d warn=%d", err, len(got), warnings)
	}
}

func TestReadNewLegacyOffsetAndMark(t *testing.T) {
	file := filepath.Join(t.TempDir(), "remote.jsonl")
	line := sample + "\n"
	if err := os.WriteFile(file, []byte(line+line), 0o600); err != nil {
		t.Fatal(err)
	}
	s := State{Seeded: true, Offset: int64(len(line))}
	got, err := ReadNew(file, &s, nil)
	if err != nil || len(got) != 1 || s.Offset != int64(2*len(line)) || s.Mark == nil {
		t.Fatalf("legacy continuation: events=%d state=%+v err=%v", len(got), s, err)
	}
}

func TestReadNewSameLengthRewrite(t *testing.T) {
	file := filepath.Join(t.TempDir(), "remote.jsonl")
	first := sample + "\n"
	if err := os.WriteFile(file, []byte(first), 0o600); err != nil {
		t.Fatal(err)
	}
	s := State{}
	if _, err := ReadNew(file, &s, nil); err != nil {
		t.Fatal(err)
	}
	rewritten := strings.Replace(sample, `"task":"exec"`, `"task":"newx"`, 1) + "\n"
	if len(rewritten) != len(first) {
		t.Fatal("fixture lengths differ")
	}
	if err := os.WriteFile(file, []byte(rewritten), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := ReadNew(file, &s, nil)
	if err != nil || len(got) != 1 || got[0].Task != "newx" {
		t.Fatalf("same-size rewrite: events=%+v err=%v", got, err)
	}
}

func TestOwnerWorkerSessionAndLead(t *testing.T) {
	e, _ := Parse([]byte(sample))
	e.Worker = "job-1"
	owner, err := Owner(e, func(string) (string, error) { return "worker-master", nil }, func(int) (string, error) {
		t.Fatal("сессия не должна запрашиваться")
		return "", nil
	}, "lead")
	if err != nil || owner != "worker-master" {
		t.Fatalf("worker: %q %v", owner, err)
	}
	e.Worker = ""
	owner, err = Owner(e, nil, func(pid int) (string, error) {
		if pid != 1254137 {
			t.Fatalf("pid=%d", pid)
		}
		return "claude-master", nil
	}, "lead")
	if err != nil || owner != "claude-master" {
		t.Fatalf("session: %q %v", owner, err)
	}
	owner, err = Owner(e, nil, func(int) (string, error) { return "", nil }, "lead")
	if err != nil || owner != "lead" {
		t.Fatalf("lead: %q %v", owner, err)
	}
}

func TestRepeatWindowAndSummary(t *testing.T) {
	e, _ := Parse([]byte(sample))
	now := time.Date(2026, 10, 28, 15, 0, 0, 0, time.Local)
	s := State{}
	first := s.Apply([]Event{e}, []string{"master-a"}, "lead", now, time.Hour)
	if len(first) != 2 || first[0].To != "master-a" || first[1].To != "lead" {
		t.Fatalf("первое письмо: %+v", first)
	}
	e.At = e.At.Add(time.Minute)
	if got := s.Apply([]Event{e}, []string{"master-a"}, "lead", now.Add(time.Minute), time.Hour); len(got) != 0 {
		t.Fatalf("ранний повтор: %+v", got)
	}
	e.At = e.At.Add(time.Minute)
	got := s.Apply([]Event{e}, []string{"master-a"}, "lead", now.Add(time.Hour), time.Hour)
	if len(got) != 1 || !strings.Contains(got[0].Message, "До этого ещё 1 раз") { // поломка та же — лиду не повторяется
		t.Fatalf("счётчик повторов: %+v", got)
	}

	e2 := e
	e2.Project = "/other/project"
	e2.At = e.At.Add(time.Minute)
	got = s.Apply([]Event{e, e2}, []string{"master-a", "master-b"}, "lead", now.Add(2*time.Hour), time.Hour)
	found := false
	for _, n := range got {
		if n.Summary && n.To == "lead" && strings.Contains(n.Message, "PC: путь сломан у 2 мастеров") {
			found = true
		}
	}
	if !found {
		t.Fatalf("нет сводки лиду: %+v", got)
	}
}

func TestFirstEventToLeadAndSummary(t *testing.T) {
	e, _ := Parse([]byte(sample))
	now := time.Date(2026, 10, 28, 15, 0, 0, 0, time.Local)
	s := State{}
	apply := func(event Event, owner string, at time.Time) []Notice {
		return s.Apply([]Event{event}, []string{owner}, "lead", at, time.Hour)
	}
	find := func(notices []Notice, to string, summary bool) (Notice, bool) {
		for _, n := range notices {
			if n.To == to && n.Summary == summary {
				return n, true
			}
		}
		return Notice{}, false
	}

	first := apply(e, "master-a", now)
	ownerNotice, ownerOK := find(first, "master-a", false)
	leadNotice, leadOK := find(first, "lead", false)
	if len(first) != 2 || !ownerOK || !leadOK || leadNotice.Key != "first:pc" ||
		leadNotice.Message != ownerNotice.Message || leadNotice.Count != 1 {
		t.Fatalf("первое событие мастеру и лиду: %+v", first)
	}

	e.At = e.At.Add(time.Minute)
	if got := apply(e, "master-a", now.Add(time.Minute)); len(got) != 0 {
		t.Fatalf("второе событие той же машины повторило письмо лиду: %+v", got)
	}
	e.Host = "laptop"
	otherHost := apply(e, "master-a", now.Add(2*time.Minute))
	if n, ok := find(otherHost, "lead", false); !ok || n.Key != "first:laptop" {
		t.Fatalf("другая машина не уведомила лида: %+v", otherHost)
	}

	e.Host = "pc"
	e.Project = "/other/project"
	e.At = e.At.Add(time.Minute)
	secondOwner := apply(e, "master-b", now.Add(3*time.Minute))
	if _, ok := find(secondOwner, "lead", false); ok {
		t.Fatalf("первое письмо лиду продублировано при сводке: %+v", secondOwner)
	}
	if n, ok := find(secondOwner, "lead", true); !ok || !strings.Contains(n.Message, "у 2 мастеров") {
		t.Fatalf("нет сводки двум мастерам: %+v", secondOwner)
	}

	leadState := State{}
	leadOwner := leadState.Apply([]Event{e}, []string{"lead"}, "lead", now, time.Hour)
	if len(leadOwner) != 1 || leadOwner[0].To != "lead" {
		t.Fatalf("владелец-лид получил не одно письмо: %+v", leadOwner)
	}
}

// Лиду — только переход в «сломана»: события подряд (чаще repeat) три часа — одно письмо first, хотя окна сводки
// сменились; после тишины не короче repeat — новая поломка, снова письмо.
func TestFirstLeadNoticeOncePerIncident(t *testing.T) {
	e, _ := Parse([]byte(sample))
	start := e.At
	s := State{}
	firsts := func(d time.Duration) int {
		x := e
		x.At = start.Add(d)
		count := 0
		for _, n := range s.Apply([]Event{x}, []string{"master-a"}, "lead", x.At, time.Hour) {
			if n.To == "lead" && n.Key == "first:pc" {
				count++
			}
		}
		return count
	}
	total := 0
	for d := time.Duration(0); d <= 3*time.Hour; d += 30 * time.Minute {
		total += firsts(d)
	}
	if total != 1 {
		t.Fatalf("поломка подряд три часа — писем лиду %d, want 1", total)
	}
	if got := firsts(3*time.Hour + 59*time.Minute); got != 0 {
		t.Fatalf("тишина 59 мин — письмо лиду %d, want 0", got)
	}
	if got := firsts(4*time.Hour + 59*time.Minute); got != 1 { // ровно repeat после события 3:59
		t.Fatalf("тишина час — новая поломка, писем лиду %d, want 1", got)
	}
}

func TestSummaryWindow(t *testing.T) {
	e, _ := Parse([]byte(sample))
	at := e.At
	ev := func(project string, d time.Duration) Event {
		x := e
		x.Project, x.At = project, at.Add(d)
		return x
	}
	s := State{}
	// мастера с разницей больше окна — не одна поломка, сводки нет
	s.Apply([]Event{ev("/a", 0)}, []string{"master-a"}, "lead", at, time.Hour)
	for _, n := range s.Apply([]Event{ev("/b", 2*time.Hour)}, []string{"master-b"}, "lead", at.Add(2*time.Hour), time.Hour) {
		if n.Summary {
			t.Fatalf("сводка по мастерам из разных окон: %+v", n)
		}
	}
	// второй мастер в окне — сводка с первым временем и причиной окна
	got := s.Apply([]Event{ev("/c", 2*time.Hour+time.Minute)}, []string{"master-c"}, "lead", at.Add(2*time.Hour+time.Minute), time.Hour)
	var sum []Notice
	for _, n := range got {
		if n.Summary {
			sum = append(sum, n)
		}
	}
	first := at.Add(2 * time.Hour).Local().Format("15:04")
	if len(sum) != 1 || !strings.Contains(sum[0].Message, "у 2 мастеров (master-b, master-c)") ||
		!strings.Contains(sum[0].Message, "первая в "+first) || !strings.Contains(sum[0].Message, "No route to host") {
		t.Fatalf("сводка окна: %+v", sum)
	}
	// после сводки и окна — новое окно, а не продолжение старого
	got = s.Apply([]Event{ev("/d", 4*time.Hour)}, []string{"master-d"}, "lead", at.Add(4*time.Hour), time.Hour)
	for _, n := range got {
		if n.Summary {
			t.Fatalf("сводка по одному мастеру нового окна: %+v", n)
		}
	}
}

func TestMessageCount(t *testing.T) {
	e, _ := Parse([]byte(sample))
	if m := Message(e); strings.Contains(m, "раз") {
		t.Fatalf("одиночное письмо со счётчиком: %s", m)
	}
}

func TestReadNewWaitsForLineEnd(t *testing.T) {
	file := filepath.Join(t.TempDir(), "remote.jsonl")
	s := State{Seeded: true}
	half := len(sample) / 2
	if err := os.WriteFile(file, []byte(sample[:half]), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := ReadNew(file, &s, func(err error) { t.Fatalf("недописанная строка — ошибка: %v", err) }); err != nil || len(got) != 0 || s.Offset != 0 {
		t.Fatalf("недописанная строка: %v, %d, %d", err, len(got), s.Offset)
	}
	if err := os.WriteFile(file, []byte(sample+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := ReadNew(file, &s, nil); err != nil || len(got) != 1 {
		t.Fatalf("дописанная строка: %v, %d", err, len(got))
	}
}

// graft с 2.169.0 пишет код tree вместе с текстом отказа: go.work вне дерева — штатный отказ, остальное — поломка.
func TestExpectedTreeRefusalText(t *testing.T) {
	for reason, want := range map[string]bool{
		"tree (go.work /var/tmp/x/go.work вне дерева: на PC не переносится)":              true,
		"tree (go.work /var/tmp/x y/go.work вне дерева: на PC не переносится)":            true,
		"tree (go.work /var/tmp/x/go.work: permission denied)":                            false,
		"tree (список деревьев: go.work /x/go.work вне дерева: на PC не переносится)":     false,
		"tree (go.work /x/go.work вне дерева: на PC не переносится; отправка: status 24)": false,
		"tree": false,
	} {
		if got := Expected(Event{Reason: reason}); got != want {
			t.Errorf("%q: штатный %v, нужно %v", reason, got, want)
		}
	}
}

// Штатные переходы на ноут не входят в письма и сводки; настоящие сбои остаются.
func TestSplitExpectedKeepsOnlyBroken(t *testing.T) {
	at := time.Date(2026, 11, 2, 3, 24, 45, 0, time.Local)
	ev := func(reason string) Event {
		return Event{At: at, Project: "/home/u/git/sc2demu", Task: "exec", Host: "pc", Reason: reason}
	}
	events := []Event{
		ev("run exited 125: pc: не впущен очередью graft за 176 с — шаг уходит на ноут (код 125)"),
		ev("run exited 125: worker: go.work /tmp/job/go.work вне дерева: на PC не переносится"),
		ev("run exited 125: pc: замок дерева w-arch-tick-p1-103 не освободился за 180 с — шаг уходит на ноут (код 125)"),
		ev("ssh: Could not resolve hostname fedora-pc.local: Name or service not known"),
		ev("run exited 125: worker: another failure; run exited 125: worker: go.work /tmp/job/go.work вне дерева: на PC не переносится"),
		ev("run exited 125: pc: замок дерева w-other: неожиданная ошибка"),
		ev("run exited 125: worker: очередь PC дольше 1ms"),
		ev("run exited 125: worker: отправка дерева на PC: exit status 24"),
		ev("run exited 125: worker: уборка не подтверждена: PC в карантине (текст: очередь PC дольше 1ms)"),
		ev("queue_timeout"),
		ev("cancelled"),
		ev("connect"),
		ev("transfer"),
		ev("tree"),
		ev("control"),
		ev("false: exit status 1"), // remote_heavy.up: [false] — PC снят конфигом
		ev("ssh -o ConnectTimeout=10 pc true: exit status 255"), // настоящая проверка не прошла — поломка
	}
	broken, expected := SplitExpected(events)
	if len(broken) != 10 || len(expected) != 7 || !strings.HasPrefix(broken[0].Reason, "ssh:") ||
		!strings.HasPrefix(broken[9].Reason, "ssh -o") || expected[6].Reason != "false: exit status 1" || Queued(expected[6]) ||
		!strings.Contains(broken[1].Reason, "another failure") || !strings.Contains(broken[2].Reason, "неожиданная ошибка") ||
		!strings.Contains(broken[3].Reason, "отправка дерева") || !strings.Contains(broken[4].Reason, "карантине") ||
		broken[5].Reason != "connect" || broken[6].Reason != "transfer" || broken[7].Reason != "tree" ||
		broken[8].Reason != "control" || Queued(broken[8]) ||
		expected[4].Reason != "queue_timeout" || !Queued(expected[4]) || Queued(ev("connect")) ||
		expected[5].Reason != "cancelled" || !Queued(expected[5]) || Queued(ev("cancelled: other")) {
		t.Fatalf("broken %v, expected %v", broken, expected)
	}
	state := State{}
	var notices []Notice
	for i := range broken {
		notices = append(notices, state.Apply([]Event{broken[i]}, []string{"master-a"}, "lead", at.Add(time.Duration(i)*time.Minute), time.Hour)...)
	}
	for _, n := range notices {
		if n.To == "lead" && n.Key == "first:pc" {
			return // настоящая поломка по-прежнему создаёт копию лиду
		}
	}
	t.Fatal("настоящая поломка не создала копию лиду")
}

func TestSummaryExcludesGoworkWhenMixedWithFailure(t *testing.T) {
	e, _ := Parse([]byte(sample))
	e2 := e
	e2.Project = "/other/project"
	e2.Reason = "run exited 125: worker: go.work /tmp/job/go.work вне дерева: на PC не переносится"
	broken, _ := SplitExpected([]Event{e, e2})
	if len(broken) != 1 || broken[0].Reason != e.Reason {
		t.Fatalf("штатный go.work попал в список поломок: %+v", broken)
	}
	owners := make([]string, len(broken))
	for i := range broken {
		owners[i] = "master-b"
		if broken[i].Reason == e2.Reason {
			owners[i] = "master-a"
		}
	}
	s := State{}
	got := s.Apply(broken, owners, "lead", e.At, time.Hour)
	for _, n := range got {
		if n.Summary {
			t.Fatalf("штатный go.work учтён в сводке поломок: %s", n.Message)
		}
		if n.To == "lead" && n.Key == "first:pc" {
			return
		}
	}
	t.Fatalf("настоящая поломка не создала копию лиду: %+v", got)
}

func TestSummaryListsDifferentReasonsOnce(t *testing.T) {
	e, _ := Parse([]byte(sample))
	e2 := e
	e2.Project = "/other/project"
	e2.Reason = "run exited 125: worker: отправка дерева на PC: exit status 24"
	e3 := e2 // повтор события с той же причиной не должен дублировать её
	s := State{}
	got := s.Apply([]Event{e, e2, e3}, []string{"master-a", "master-b", "master-b"}, "lead", e.At, time.Hour)
	for _, n := range got {
		if n.Summary {
			if !strings.Contains(n.Message, "путь сломан у 2 мастеров") ||
				strings.Count(n.Message, e.Reason) != 1 || strings.Count(n.Message, e2.Reason) != 1 {
				t.Fatalf("сводка не перечислила разные причины ровно по одному разу: %s", n.Message)
			}
			return
		}
	}
	t.Fatalf("нет сводки лиду: %+v", got)
}

func TestSummaryReasonListIsBounded(t *testing.T) {
	e, _ := Parse([]byte(sample))
	events := make([]Event, 7)
	owners := make([]string, 7)
	for i := range events {
		events[i] = e
		events[i].Project = "/project/" + string(rune('a'+i))
		events[i].Reason = "failure reason " + string(rune('a'+i))
		owners[i] = "master-" + string(rune('a'+i))
	}
	s := State{}
	got := s.Apply(events, owners, "lead", e.At, time.Hour)
	for _, n := range got {
		if n.Summary {
			if strings.Count(n.Message, "failure reason ") != 5 || !strings.Contains(n.Message, "ещё 2") {
				t.Fatalf("сводка не ограничила число причин: %s", n.Message)
			}
			return
		}
	}
	t.Fatalf("нет сводки лиду: %+v", got)
}

// Состояние прежней версии, где queue_timeout считался поломкой: после загрузки его отметки не глушат письмо о
// настоящей поломке и не попадают в сводку лиду; смещение журнала сохраняется (ревью 1214-2048).
func TestLoadStateDropsOldQueueTimeoutMarks(t *testing.T) {
	at := time.Date(2026, 12, 14, 20, 40, 0, 0, time.Local)
	path := filepath.Join(t.TempDir(), "state.json")
	old := `{"offset":123,"seeded":true,` +
		`"sent":{"/p/one\u0000pc":{"at":"` + at.Format(time.RFC3339) + `","event":{"at":"` + at.Format(time.RFC3339) + `","project":"/p/one","host":"pc","reason":"queue_timeout"}}},` +
		`"summaries":{"pc":{"at":"0001-01-01T00:00:00Z","last":"` + at.Format(time.RFC3339) + `","owners":{"master-a":true,"master-b":true},"first":"` + at.Format(time.RFC3339) + `","reasons":["queue_timeout"]}}}`
	if err := os.WriteFile(path, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := LoadState(path)
	if err != nil || s.Offset != 123 || !s.Seeded {
		t.Fatalf("состояние: %+v, %v", s, err)
	}
	now := at.Add(5 * time.Minute)
	one := Event{At: now, Project: "/p/one", Task: "exec", Host: "pc", Reason: "connect"}
	three := Event{At: now, Project: "/p/three", Task: "exec", Host: "pc", Reason: "connect"}
	notices := s.Apply([]Event{one}, []string{"master-a"}, "lead", now, time.Hour)
	notices = append(notices, s.Apply([]Event{three}, []string{"master-c"}, "lead", now, time.Hour)...)
	toA := false
	for _, n := range notices {
		if n.To == "master-a" && strings.Contains(n.Message, "/p/one") {
			toA = true
		}
		if strings.Contains(n.Message, "queue_timeout") {
			t.Fatalf("штатная очередь в письме: %+v", n)
		}
	}
	if !toA {
		t.Fatalf("настоящая поломка заглушена старой отметкой очереди: %+v", notices)
	}
}

// Смешанная сводка прежней версии (очередь и настоящая поломка) сохраняет окно: сводка уже ушла — повтора нет,
// письма first лиду внутри окна нет; штатная причина снята. Старое одиночное поле Reason с очередью — сводка снята.
func TestLoadStateKeepsMixedSummaryWindow(t *testing.T) {
	at := time.Date(2026, 12, 14, 20, 40, 0, 0, time.Local)
	ts := at.Format(time.RFC3339)
	path := filepath.Join(t.TempDir(), "state.json")
	old := `{"offset":7,"seeded":true,"summaries":{` +
		`"pc":{"at":"` + ts + `","last":"` + ts + `","owners":{"master-a":true,"master-b":true},"first":"` + ts + `","reasons":["queue_timeout","connect"]},` +
		`"nb":{"at":"0001-01-01T00:00:00Z","last":"` + ts + `","owners":{"master-a":true,"master-b":true},"first":"` + ts + `","reason":"queue_timeout"}}}`
	if err := os.WriteFile(path, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := LoadState(path)
	if err != nil {
		t.Fatal(err)
	}
	pc, ok := s.Summaries["pc"]
	if !ok || !pc.At.Equal(at) || !pc.Last.Equal(at) || len(pc.Owners) != 2 || len(pc.Reasons) != 1 || pc.Reasons[0] != "connect" {
		t.Fatalf("смешанная сводка: %+v, %v", pc, ok)
	}
	if _, ok := s.Summaries["nb"]; ok {
		t.Fatalf("сводка старого формата из одной очереди осталась: %+v", s.Summaries["nb"])
	}
	now := at.Add(5 * time.Minute)
	notices := s.Apply([]Event{{At: now, Project: "/p/c", Task: "exec", Host: "pc", Reason: "connect"}}, []string{"master-c"}, "lead", now, time.Hour)
	for _, n := range notices {
		if n.To == "lead" {
			t.Fatalf("внутри окна настоящей поломки лиду ушло лишнее письмо: %+v", n)
		}
	}
}
