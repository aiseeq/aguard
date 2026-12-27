package agentdata

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/policy"
	"github.com/aiseeq/aguard/internal/prune"
	"golang.org/x/sys/unix"
)

func TestRunRetentionTrashReferencesAndLog(t *testing.T) {
	now := time.Now().Add(31 * 24 * time.Hour)
	root := t.TempDir()
	home := filepath.Join(root, "home")
	data := filepath.Join(root, "agent-data")
	makeEntry := func(term, project, name, file string, age time.Duration) string {
		t.Helper()
		path := filepath.Join(data, term, project, name, filepath.FromSlash(file))
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("data"), 0o600); err != nil {
			t.Fatal(err)
		}
		stamp := now.Add(-age)
		if err := os.Chtimes(path, stamp, stamp); err != nil {
			t.Fatal(err)
		}
		return filepath.Join(data, term, project, name)
	}
	oldMonth := makeEntry("month", "demo", "old-1201", "deep/file", 31*24*time.Hour)
	freshMonth := makeEntry("month", "demo", "fresh-1201", "deep/fresh", 31*24*time.Hour)
	fresh := now.Add(-time.Hour)
	if err := os.Chtimes(filepath.Join(freshMonth, "deep", "fresh"), fresh, fresh); err != nil {
		t.Fatal(err)
	}
	linked := makeEntry("month", "demo", "linked-1201", "result.txt", 90*24*time.Hour)
	openTasks := filepath.Join(home, "docs", "tasks")
	if err := os.MkdirAll(openTasks, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(openTasks, "open-link.md"), []byte("Статус: в работе\n\nagent-data/month/demo/linked-1201/result.txt\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	closedArchive := makeEntry("ticket", "demo", "archived-old", "run/output", 20*24*time.Hour)
	closedAdjacent := makeEntry("ticket", "demo", "adjacent-old", "run/output", 20*24*time.Hour)
	recent := makeEntry("ticket", "demo", "recent", "brief.md", 20*24*time.Hour)
	open := makeEntry("ticket", "demo", "open", "brief.md", 90*24*time.Hour)
	missing := makeEntry("ticket", "demo", "missing", "output", 31*24*time.Hour)
	outside := filepath.Join(data, "legacy", "keep-me")
	if err := os.MkdirAll(outside, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "file"), []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	ticketTasks := filepath.Join(home, "git", "demo", "docs", "tasks")
	archive := filepath.Join(ticketTasks, "archive")
	adjacent := filepath.Join(home, "git", "demo", "docs", "tasks-archive")
	for _, dir := range []string{archive, adjacent} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	writeTicket := func(dir, name, status string, closeAt time.Time) {
		t.Helper()
		journal := ""
		if !closeAt.IsZero() {
			journal = "\n\n## Журнал\n- " + closeAt.Format("2006-01-02 15:04") + " " + status + " — test\n"
		}
		body := "# ticket\n\nСтатус: " + status + journal + "\n"
		if err := os.WriteFile(filepath.Join(dir, name+".md"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeTicket(archive, "20261118-1000-MED-archived-old", "готово", now.Add(-20*24*time.Hour))
	writeTicket(adjacent, "20261118-1000-MED-adjacent-old", "отклонён", now.Add(-20*24*time.Hour))
	writeTicket(ticketTasks, "20261128-1000-MED-recent", "готово", now.Add(-10*24*time.Hour))
	writeTicket(ticketTasks, "20261101-1000-MED-open", "в работе", time.Time{})
	c := Config{Root: data, Home: home, Mode: ModeLog, MonthAge: policy.Duration(30 * 24 * time.Hour), TicketAge: policy.Duration(14 * 24 * time.Hour), TrashAge: policy.Duration(7 * 24 * time.Hour), Window: "00:00-01:40"}
	makeTrash := func(days int) string {
		path := filepath.Join(data, ".trash", now.AddDate(0, 0, -days).Format("2006-01-02"), "month", "demo", "trash")
		if err := os.MkdirAll(path, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(path, "file"), []byte("trash"), 0o600); err != nil {
			t.Fatal(err)
		}
		return filepath.Join(data, ".trash", now.AddDate(0, 0, -days).Format("2006-01-02"))
	}
	oldTrash := makeTrash(8)
	newTrash := makeTrash(6)
	run := func(mode string) Report {
		c.Mode = mode
		return Run(context.Background(), c, Hooks{Now: func() time.Time { return now }, References: func(ctx context.Context) (map[string]bool, error) {
			return prune.OpenTicketAgentDataReferences(ctx, home, nil)
		}})
	}
	logReport := run(ModeLog)
	if logReport.Err != nil {
		t.Fatal(logReport.Err)
	}
	want := []string{closedAdjacent, closedArchive, missing, oldMonth}
	sort.Strings(want)
	got := make([]string, 0, len(logReport.Items))
	for _, item := range logReport.Items {
		got = append(got, item.Path)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("log candidates = %#v, want %#v", got, want)
	}
	for _, path := range []string{oldMonth, closedArchive, closedAdjacent, recent, open, freshMonth, linked, outside, oldTrash, newTrash} {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("log moved %s: %v", path, err)
		}
	}
	actReport := run(ModeAct)
	if actReport.Err != nil {
		t.Fatal(actReport.Err)
	}
	if len(actReport.Items) != len(logReport.Items) || !reflect.DeepEqual(actReport.TrashRemoved, logReport.TrashRemoved) {
		t.Fatalf("log/act summary candidates differ: log=%+v act=%+v", logReport, actReport)
	}
	for _, item := range actReport.Items {
		rel, err := filepath.Rel(data, item.Path)
		if err != nil {
			t.Fatal(err)
		}
		dest := filepath.Join(data, ".trash", now.Format("2006-01-02"), rel)
		if _, err := os.Stat(dest); err != nil {
			t.Fatalf("candidate not in trash %s: %v", dest, err)
		}
	}
	for _, path := range []string{oldMonth, closedArchive, closedAdjacent} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("expired entry remains %s: %v", path, err)
		}
	}
	for _, path := range []string{recent, open, freshMonth, linked, outside, newTrash} {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("protected entry removed %s: %v", path, err)
		}
	}
	if _, err := os.Stat(oldTrash); !os.IsNotExist(err) {
		t.Fatalf("old trash remains: %v", err)
	}
}

func TestRunPrunesProjectFilesAndUndatedClosedTickets(t *testing.T) {
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.Local)
	root := t.TempDir()
	data := filepath.Join(root, "agent-data")
	home := filepath.Join(root, "home")
	makeFile := func(term, name string, age time.Duration) string {
		t.Helper()
		path := filepath.Join(data, term, "demo", name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("data"), 0o600); err != nil {
			t.Fatal(err)
		}
		stamp := now.Add(-age)
		if err := os.Chtimes(path, stamp, stamp); err != nil {
			t.Fatal(err)
		}
		return path
	}
	oldAge := 31 * 24 * time.Hour
	oldMonthFile := makeFile("month", "old.txt", oldAge)
	oldTicketFile := makeFile("ticket", "old.txt", oldAge)
	recentFile := makeFile("month", "recent.txt", 24*time.Hour)
	linkedFile := makeFile("month", "open-ticket.txt", oldAge)
	linkPath := filepath.Join(data, "month", "demo", "symlink.txt")
	if err := os.Symlink(linkedFile, linkPath); err != nil {
		t.Fatal(err)
	}
	oldStamp := now.Add(-oldAge)
	if err := unix.UtimesNanoAt(unix.AT_FDCWD, linkPath, []unix.Timespec{unix.NsecToTimespec(oldStamp.UnixNano()), unix.NsecToTimespec(oldStamp.UnixNano())}, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		t.Fatal(err)
	}
	closedOld := filepath.Join(data, "ticket", "demo", "closed-undated")
	closedFresh := filepath.Join(data, "ticket", "demo", "fresh-undated")
	openOld := filepath.Join(data, "ticket", "demo", "open-ticket")
	closedDated := filepath.Join(data, "ticket", "demo", "closed-dated")
	closedDue := filepath.Join(data, "ticket", "demo", "due-undated") // старше срока тикета, моложе срока месяца
	reopened := filepath.Join(data, "ticket", "demo", "reopened")
	reclosed := filepath.Join(data, "ticket", "demo", "reclosed") // второе закрытие без даты: срок — по правке папки
	for _, dir := range []string{closedOld, closedFresh, openOld, closedDated, closedDue, reopened, reclosed} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		file := filepath.Join(dir, "edit.txt")
		if err := os.WriteFile(file, []byte("data"), 0o600); err != nil {
			t.Fatal(err)
		}
		stamp := now.Add(-oldAge)
		if dir == closedFresh || dir == reclosed {
			stamp = now.Add(-24 * time.Hour)
		}
		if dir == closedDue {
			stamp = now.Add(-15 * 24 * time.Hour)
		}
		if err := os.Chtimes(file, stamp, stamp); err != nil {
			t.Fatal(err)
		}
	}
	tasks := filepath.Join(home, "git", "demo", "docs", "tasks")
	if err := os.MkdirAll(tasks, 0o700); err != nil {
		t.Fatal(err)
	}
	writeTicket := func(slug, status, journal string) {
		t.Helper()
		body := "Статус: " + status + "\n" + journal
		if err := os.WriteFile(filepath.Join(tasks, slug+".md"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeTicket("closed-undated", "готово", "")
	writeTicket("fresh-undated", "отклонён", "")
	writeTicket("open-ticket", "в работе", "")
	writeTicket("closed-dated", "готово", "## Журнал\n- 2026-11-01 10:00 готово — закрыт\n")
	writeTicket("due-undated", "готово", "")
	writeTicket("20261101-1000-LOW-DO-reopened", "готово", "")
	writeTicket("20261201-1000-LOW-DO-reopened", "открыт", "")
	writeTicket("20261101-1000-LOW-DO-reclosed", "готово", "## Журнал\n- 2026-11-01 10:00 готово — закрыт\n")
	writeTicket("20261201-1000-LOW-DO-reclosed", "готово", "")

	c := Config{
		Root: data, Home: home, Mode: ModeAct,
		MonthAge: policy.Duration(30 * 24 * time.Hour), TicketAge: policy.Duration(14 * 24 * time.Hour), TrashAge: policy.Duration(7 * 24 * time.Hour),
		TicketRoots: map[string][]string{"demo": {tasks}},
	}
	r := Run(context.Background(), c, Hooks{
		Now: func() time.Time { return now },
		References: func(context.Context) (map[string]bool, error) {
			return map[string]bool{"month/demo/open-ticket.txt": true}, nil
		},
		ChangeTime: func(path string) (time.Time, error) {
			info, err := os.Stat(path)
			if err != nil {
				return time.Time{}, err
			}
			if info.IsDir() {
				return now.Add(-oldAge), nil
			}
			return info.ModTime(), nil
		},
	})
	if r.Err != nil {
		t.Fatal(r.Err)
	}
	for _, path := range []string{oldMonthFile, oldTicketFile, closedOld, closedDated, closedDue} {
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Errorf("expired entry remains at source %s: %v", path, err)
		}
		rel, err := filepath.Rel(data, path)
		if err != nil {
			t.Fatal(err)
		}
		moved := filepath.Join(data, ".trash", now.Format("2006-01-02"), rel)
		if _, err := os.Lstat(moved); err != nil {
			t.Errorf("expired entry not moved to trash %s: %v", moved, err)
		}
	}
	for _, path := range []string{recentFile, linkedFile, closedFresh, openOld, reopened, reclosed} {
		if _, err := os.Lstat(path); err != nil {
			t.Errorf("protected or fresh entry removed %s: %v", path, err)
		}
	}
	if _, err := os.Lstat(linkPath); err != nil {
		t.Errorf("symbolic link removed: %v", err)
	}
}

func TestParseTicketUsesLastMatchingJournalEvent(t *testing.T) {
	body := "Статус: готово\n## Журнал\n- 2026-11-01 10:00 готово — earlier\n- 2026-12-01 10:00 note — mentions готово but is not closure\n- 2026-10-20 10:00 готово — final\n"
	status, closed, err := parseTicket(body)
	if err != nil {
		t.Fatal(err)
	}
	if status != "готово" || !closed.Equal(time.Date(2026, 10, 20, 10, 0, 0, 0, time.Local)) {
		t.Fatalf("parsed %q at %s", status, closed)
	}
}

// Закрытие ищется во всех разделах «## Журнал», но не в блоке кода и не в чужом разделе; цитата заголовка внутри записи
// журнал не обрывает, а запись с невозможной датой уступает предыдущей.
func TestParseTicketFindsClosingRecord(t *testing.T) {
	const fence = "```"
	at := func(day int) time.Time { return time.Date(2026, 11, day, 10, 0, 0, 0, time.Local) }
	for name, tc := range map[string]struct {
		journal string
		want    time.Time
	}{
		"second journal":  {"## Журнал\n- 2026-11-01 10:00 готово — a — x\n\n## Заметки\nтекст\n\n## Журнал\n- 2026-11-02 10:00 готово — a — y\n", at(2)},
		"code block":      {"## Журнал\n- 2026-11-01 10:00 готово — a — x\n\n## Заметки\n" + fence + "\n## Журнал\n- 2026-11-03 10:00 готово — a — пример\n" + fence + "\n", at(1)},
		"other section":   {"## Журнал\n- 2026-11-01 10:00 готово — a — x\n\n## Заметки\n- 2026-11-03 10:00 готово — a — чужое\n", at(1)},
		"quoted heading":  {"## Журнал\n- 2026-11-01 10:00 note — a — цитата:\n      ## Приёмка\n- 2026-11-04 10:00 готово — a — x\n", at(4)},
		"impossible date": {"## Журнал\n- 2026-11-01 10:00 готово — a — x\n- 2026-11-31 10:00 готово — a — y\n", at(1)},
		"other status":    {"## Журнал\n- 2026-11-01 10:00 готово — a — x\n- 2026-11-05 10:00 отклонён — a — y\n", at(1)},
		"no record":       {"## Журнал\n- 2026-11-01 10:00 открыт — a\n", time.Time{}},
	} {
		status, closed, err := parseTicket("Статус: готово\n\n" + tc.journal)
		if err != nil || status != "готово" || !closed.Equal(tc.want) {
			t.Errorf("%s: %q %s %v, want %s", name, status, closed, err, tc.want)
		}
	}
}

func TestTicketLookupClosedStatuses(t *testing.T) {
	closed := time.Date(2026, 11, 1, 10, 0, 0, 0, time.Local)
	for status, want := range map[string]time.Time{"готово": closed, "отклонён": closed, "в работе": {}} {
		home := t.TempDir()
		root := filepath.Join(home, "git", "demo", "docs", "tasks")
		if err := os.MkdirAll(root, 0o700); err != nil {
			t.Fatal(err)
		}
		body := "Статус: " + status + "\n\n## Журнал\n- 2026-11-01 10:00 " + status + " — a — x\n"
		if err := os.WriteFile(filepath.Join(root, "20261030-1000-LOW-DO-fixture.md"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		got, at, found, err := ticketStatus(Config{Home: home}, "demo", "fixture")
		if err != nil || !found || got != status || !at.Equal(want) {
			t.Errorf("%s: %q %s %v %v, ждали %s", status, got, at, found, err, want)
		}
	}
}

func TestTicketLookupMatchesWholeSlugAndAllFiles(t *testing.T) {
	now := time.Date(2026, 12, 8, 0, 30, 0, 0, time.Local)
	root := t.TempDir()
	home := filepath.Join(root, "home")
	data := filepath.Join(root, "agent-data")
	tasks := filepath.Join(home, "git", "demo", "docs", "tasks")
	archive := filepath.Join(tasks, "archive")
	for _, dir := range []string{tasks, archive} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	makeEntry := func(name string, age time.Duration) string {
		t.Helper()
		path := filepath.Join(data, "ticket", "demo", name)
		if err := os.MkdirAll(path, 0o700); err != nil {
			t.Fatal(err)
		}
		file := filepath.Join(path, "entry")
		if err := os.WriteFile(file, []byte("data"), 0o600); err != nil {
			t.Fatal(err)
		}
		stamp := now.Add(-age)
		if err := os.Chtimes(file, stamp, stamp); err != nil {
			t.Fatal(err)
		}
		return path
	}
	writeTicket := func(dir, filename, status string, closed time.Time) {
		t.Helper()
		journal := ""
		if !closed.IsZero() {
			journal = "\n\n## Журнал\n- " + closed.Format("2006-01-02 15:04") + " " + status + " — test\n"
		}
		body := "Статус: " + status + journal
		if err := os.WriteFile(filepath.Join(dir, filename), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	watch := makeEntry("watch", 20*24*time.Hour)
	writeTicket(tasks, "20261207-1736-MED-DO-var-tmp-watch.md", "готово", now.Add(-40*24*time.Hour))
	reopened := makeEntry("reopened", 60*24*time.Hour)
	writeTicket(tasks, "20261207-1737-MEDIUM-DO-reopened.md", "в работе", time.Time{})
	writeTicket(archive, "20261101-1000-MED-reopened.md", "готово", now.Add(-40*24*time.Hour))
	latestClosed := makeEntry("two-closed", 60*24*time.Hour)
	writeTicket(tasks, "20261001-1000-HIGH-two-closed.md", "готово", now.Add(-40*24*time.Hour))
	writeTicket(archive, "20261201-1000-LOW-ARCH-two-closed.md", "отклонён", now.Add(-10*24*time.Hour))

	c := Config{
		Root: data, Home: home, Mode: ModeLog,
		MonthAge: policy.Duration(30 * 24 * time.Hour), TicketAge: policy.Duration(14 * 24 * time.Hour), TrashAge: policy.Duration(7 * 24 * time.Hour),
		TicketRoots: map[string][]string{"demo": {tasks, archive}},
	}
	r := Run(context.Background(), c, Hooks{Now: func() time.Time { return now }})
	if r.Err != nil {
		t.Fatal(r.Err)
	}
	for _, path := range []string{watch, reopened, latestClosed} {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("protected ticket entry removed %s: %v", path, err)
		}
	}
	if len(r.Items) != 0 {
		t.Fatalf("unexpected expired entries: %+v", r.Items)
	}
}

// Папки тикетов заданы явно — список точный: закрытый тикет в незаданном соседнем архиве срок данным не ставит
// (ревью 1222-0822).
func TestTicketRootsOverrideIsExact(t *testing.T) {
	want := []string{"/repo/docs/tasks"}
	if got := ticketRoots(Config{Home: "/home/alice", TicketRoots: map[string][]string{"demo": want}}, "demo"); !slices.Equal(got, want) {
		t.Fatalf("ticketRoots = %q, ждали %q", got, want)
	}
}

func TestInvalidTrashDirectoryIsReportedAndSkipped(t *testing.T) {
	now := time.Date(2026, 12, 8, 0, 30, 0, 0, time.Local)
	root := t.TempDir()
	bad := filepath.Join(root, ".trash", "not-a-date")
	badCalendar := filepath.Join(root, ".trash", "2026-02-31")
	for _, path := range []string{bad, badCalendar} {
		if err := os.MkdirAll(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	c := Config{Root: root, Mode: ModeLog, MonthAge: policy.Duration(time.Hour), TicketAge: policy.Duration(time.Hour), TrashAge: policy.Duration(time.Hour)}
	r := Run(context.Background(), c, Hooks{Now: func() time.Time { return now }})
	if r.Err != nil {
		t.Fatalf("invalid trash directory stopped pass: %v", r.Err)
	}
	if len(r.TrashSkipped) != 2 {
		t.Fatalf("skipped trash = %#v, want two invalid-date folders", r.TrashSkipped)
	}
	skipped := make(map[string]string, len(r.TrashSkipped))
	for _, entry := range r.TrashSkipped {
		skipped[entry.Path] = entry.Reason
	}
	for _, path := range []string{bad, badCalendar} {
		if skipped[path] == "" {
			t.Errorf("invalid trash directory %s lacks a reported reason: %#v", path, r.TrashSkipped)
		}
	}
}

func TestMonthAgeIncludesEntryDirectoryBirth(t *testing.T) {
	root := t.TempDir()
	entry := filepath.Join(root, "month", "demo", "moved")
	if err := os.MkdirAll(entry, 0o700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(entry, "old")
	if err := os.WriteFile(file, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	now := time.Now().Add(10 * 24 * time.Hour)
	old := now.Add(-60 * 24 * time.Hour)
	if err := os.Chtimes(file, old, old); err != nil {
		t.Fatal(err)
	}
	c := Config{Root: root, Mode: ModeLog, MonthAge: policy.Duration(30 * 24 * time.Hour), TicketAge: policy.Duration(time.Hour), TrashAge: policy.Duration(time.Hour)}
	r := Run(context.Background(), c, Hooks{Now: func() time.Time { return now }})
	if r.Err != nil {
		t.Fatal(r.Err)
	}
	if len(r.Items) != 0 {
		t.Fatalf("newly appeared directory considered old by file mtime: %+v", r.Items)
	}
}

func TestMovedTicketEntryUsesChangeTimeInsteadOfOldBirth(t *testing.T) {
	root := t.TempDir()
	from := filepath.Join(root, "ticket", "demo", "moved")
	to := filepath.Join(root, "month", "demo", "moved")
	if err := os.MkdirAll(from, 0o700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(from, "old")
	if err := os.WriteFile(file, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	old := now.Add(-60 * 24 * time.Hour)
	if err := os.Chtimes(file, old, old); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(to), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(from, to); err != nil {
		t.Fatal(err)
	}
	change := now.Add(-time.Hour)
	readTimes := func(path string) (time.Time, error) {
		if path == to {
			return change, nil
		}
		info, err := os.Stat(path)
		if err != nil {
			return time.Time{}, err
		}
		return info.ModTime(), nil
	}
	c := Config{
		Root: root, Mode: ModeLog,
		MonthAge: policy.Duration(30 * 24 * time.Hour), TicketAge: policy.Duration(time.Hour), TrashAge: policy.Duration(time.Hour),
	}
	r := Run(context.Background(), c, Hooks{Now: func() time.Time { return now }, ChangeTime: readTimes})
	if r.Err != nil {
		t.Fatal(r.Err)
	}
	if len(r.Items) != 0 {
		t.Fatalf("entry with recent change time was considered expired after rename: %+v", r.Items)
	}
}

func TestVanishedEntryDoesNotStopPassOrTrashCleanup(t *testing.T) {
	now := time.Now().Add(60 * 24 * time.Hour)
	root := t.TempDir()
	for _, name := range []string{"a-error", "b-expired"} {
		p := filepath.Join(root, "month", "demo", name)
		if err := os.MkdirAll(p, 0o700); err != nil {
			t.Fatal(err)
		}
		f := filepath.Join(p, "file")
		if err := os.WriteFile(f, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		old := now.Add(-60 * 24 * time.Hour)
		if err := os.Chtimes(f, old, old); err != nil {
			t.Fatal(err)
		}
	}
	trash := filepath.Join(root, ".trash", now.AddDate(0, 0, -9).Format("2006-01-02"), "old")
	if err := os.MkdirAll(trash, 0o700); err != nil {
		t.Fatal(err)
	}
	first := true
	c := Config{Root: root, Mode: ModeLog, MonthAge: policy.Duration(30 * 24 * time.Hour), TicketAge: policy.Duration(time.Hour), TrashAge: policy.Duration(7 * 24 * time.Hour)}
	r := Run(context.Background(), c, Hooks{Now: func() time.Time { return now }, Yield: func(context.Context) error {
		if first {
			first = false
			return os.RemoveAll(filepath.Join(root, "month", "demo", "a-error"))
		}
		return nil
	}})
	if r.Err != nil {
		t.Fatalf("vanished entry aborted pass: %v", r.Err)
	}
	if len(r.EntryErrors) != 0 {
		t.Fatalf("entry errors = %+v", r.EntryErrors)
	}
	if len(r.Items) != 1 || !strings.HasSuffix(r.Items[0].Path, "b-expired") {
		t.Fatalf("remaining entries not inspected: %+v", r.Items)
	}
	if len(r.TrashRemoved) != 1 {
		t.Fatalf("trash cleanup did not run: %+v", r.TrashRemoved)
	}
}

func TestTrashDestinationConflictDoesNotStopPass(t *testing.T) {
	now := time.Now().Add(60 * 24 * time.Hour)
	root := t.TempDir()
	for _, name := range []string{"a-conflict", "b-movable"} {
		p := filepath.Join(root, "month", "demo", name)
		if err := os.MkdirAll(p, 0o700); err != nil {
			t.Fatal(err)
		}
		file := filepath.Join(p, "file")
		if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		old := now.Add(-60 * 24 * time.Hour)
		if err := os.Chtimes(file, old, old); err != nil {
			t.Fatal(err)
		}
	}
	conflict := filepath.Join(root, ".trash", now.Format("2006-01-02"), "month", "demo", "a-conflict")
	if err := os.MkdirAll(conflict, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(conflict, "existing"), []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	c := Config{Root: root, Mode: ModeAct, MonthAge: policy.Duration(30 * 24 * time.Hour), TicketAge: policy.Duration(time.Hour), TrashAge: policy.Duration(7 * 24 * time.Hour)}
	r := Run(context.Background(), c, Hooks{Now: func() time.Time { return now }})
	if r.Err != nil {
		t.Fatalf("conflict aborted pass: %v", r.Err)
	}
	if len(r.EntryErrors) != 1 || !strings.Contains(r.EntryErrors[0].Reason, "move") {
		t.Fatalf("conflict not reported per entry: %+v", r.EntryErrors)
	}
	moved := filepath.Join(root, ".trash", now.Format("2006-01-02"), "month", "demo", "b-movable")
	if _, err := os.Stat(moved); err != nil {
		t.Fatalf("later entry not moved: %v", err)
	}
}

func TestTicketStatusComesFromHeaderBeforeFirstSection(t *testing.T) {
	status, _, err := parseTicket("Статус: в работе\n## Описание\nСтатус: готово\n## Журнал\n- 2026-01-01 10:00 готово — stale\n")
	if err != nil {
		t.Fatal(err)
	}
	if status != "в работе" {
		t.Fatalf("status = %q", status)
	}
}

func TestTicketWithoutKnownStatusKeepsFolder(t *testing.T) {
	const closed = "\n## Журнал\n- 2026-01-01 10:00 готово — x\n"
	if status, at, err := parseTicket("# x\n" + closed); err != nil || status != "открыт" || !at.IsZero() {
		t.Fatalf("без статуса: %q, %v, %v", status, at, err)
	}
	if status, at, err := parseTicket("# x\nСтатус: отложен\n" + closed); err == nil {
		t.Fatalf("неизвестный статус принят: %q, %v", status, at)
	}
}

func TestWorkAdminArchiveUsesUnresolvedSiblingPath(t *testing.T) {
	home := t.TempDir()
	linkRoot := filepath.Join(home, "git", "tasks", "admin-work")
	target := filepath.Join(home, "work", "docs", "admin-work")
	if err := os.MkdirAll(filepath.Dir(linkRoot), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(target, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, linkRoot); err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(home, "work", "docs", "tasks-archive")
	roots := ticketRoots(Config{Home: home}, "admin-work")
	found := false
	for _, root := range roots {
		if root == want {
			found = true
		}
	}
	if !found {
		t.Fatalf("unresolved sibling archive %s absent from %#v", want, roots)
	}
}

// Папка и файл с mtime 60-дневной давности только что появились в month (mv из старого места, cp -a, rsync -a):
// ctime свежий, и срок идёт от него. Время папки читается настоящее, без подмены.
func TestMovedEntryWithOldMtimeStays(t *testing.T) {
	now := time.Now()
	old := now.Add(-60 * 24 * time.Hour)
	root := t.TempDir()
	dir := filepath.Join(root, "month", "demo", "moved-1224")
	single := filepath.Join(root, "month", "demo", "report.html")
	inner := filepath.Join(dir, "a.txt")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{inner, single} {
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, p := range []string{inner, single, dir} {
		if err := os.Chtimes(p, old, old); err != nil {
			t.Fatal(err)
		}
	}
	c := Config{Root: root, Mode: ModeAct, MonthAge: policy.Duration(30 * 24 * time.Hour), TicketAge: policy.Duration(14 * 24 * time.Hour), TrashAge: policy.Duration(7 * 24 * time.Hour)}
	r := Run(context.Background(), c, Hooks{})
	if r.Err != nil {
		t.Fatal(r.Err)
	}
	for _, it := range r.Items {
		t.Errorf("убрано в корзину в день появления: %s (%s)", it.Path, it.Reason)
	}
}
