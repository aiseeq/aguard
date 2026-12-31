package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/queue"
	"github.com/aiseeq/akit/v2/gitroot"
)

// Приёмка stalled-letter-real-step-1231, п. 1: записи мастера, лежащие в невлитой ветке.

const (
	recordsTicket  = "docs/tasks/20261201-0900-HIGH-HUNT-a.md"
	recordsJournal = "docs/tasks-archive/journals/a.md"
	recordsHead    = "# A\n\nСтатус: в работе\n\nЖурнал: `" + recordsJournal + "`\n\n## Журнал\n- 2026-12-22 18:20 в работе — p-master\n"
)

type recordsRepo struct {
	t         *testing.T
	dir, tree string
}

// newRecordsRepo — проект, где дело «a» стоит с 22.12, а по делу «b» шаги были 28 и 29.12, и второе дерево на ветке
// от того же коммита. Название ветки ни о чём не говорит.
func newRecordsRepo(t *testing.T) *recordsRepo {
	t.Helper()
	root := t.TempDir()
	r := &recordsRepo{t: t, dir: filepath.Join(root, "p"), tree: filepath.Join(root, "side")}
	writeStalledFile(t, r.dir, recordsTicket, recordsHead)
	writeStalledFile(t, r.dir, "docs/tasks/b.md", "# B\n\n## Журнал\n- 2026-12-28 10:00 note — p-master: шаг\n- 2026-12-29 09:00 note — p-master: шаг\n")
	writeStalledFile(t, r.dir, "main.go", "package main\n")
	r.git(r.dir, "init", "-q", "-b", "main")
	r.commit(r.dir)
	r.git(r.dir, "worktree", "add", "-q", "-b", "side", r.tree)
	return r
}

func (r *recordsRepo) git(dir string, args ...string) {
	r.t.Helper()
	env, err := gitroot.CleanLocalEnv(os.Environ())
	if err != nil {
		r.t.Fatal(err)
	}
	cmd := exec.CommandContext(r.t.Context(), "git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@t", "-c", "core.hooksPath=/dev/null", "-c", "commit.gpgsign=false"}, args...)...)
	cmd.Env = env
	if out, err := cmd.CombinedOutput(); err != nil {
		r.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func (r *recordsRepo) commit(dir string) {
	r.t.Helper()
	r.git(dir, "add", "-A")
	r.git(dir, "commit", "-q", "-m", "x")
}

// work — дело «a», каким его видит письмо; false — среди начатых его нет.
func (r *recordsRepo) work() (queue.Work, bool) {
	r.t.Helper()
	a, b := stalledTicket(r.dir, "a", "HIGH"), stalledTicket(r.dir, "b", "HIGH")
	a.Path = recordsTicket
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.Local)
	works, err := queueWorks(r.t.Context(), []queue.Ticket{a}, []queue.Ticket{a, b}, func(*queue.WorkFile) bool { return false }, now)
	if err != nil {
		r.t.Fatal(err)
	}
	i := slices.IndexFunc(works, func(w queue.Work) bool { return w.Ticket.Slug == "a" })
	if i < 0 {
		return queue.Work{}, false
	}
	return works[i], true
}

func (r *recordsRepo) wantStep(step string, stalled bool) {
	r.t.Helper()
	w, ok := r.work()
	if !ok || w.Step.Format("02.01 15:04") != step || w.Since.IsZero() == stalled {
		r.t.Errorf("дело найдено: %v, шаг %s, стоит с %s; нужен шаг %s, стоит: %v", ok, w.Step.Format("02.01 15:04"), w.Since.Format("02.01"), step, stalled)
	}
}

func TestQueueWorksReadsRecordsBranch(t *testing.T) {
	const fresh = "- 2026-12-29 08:20 note — p-master: шаг\n"
	for _, c := range []struct {
		name    string
		prepare func(r *recordsRepo)
		step    string
		stalled bool
	}{
		{"ветка без своих коммитов", func(*recordsRepo) {}, "22.12 18:20", true},
		{"запись в тикете ветки новее", func(r *recordsRepo) {
			writeStalledFile(r.t, r.tree, recordsTicket, recordsHead+fresh)
			r.commit(r.tree)
		}, "29.12 08:20", false},
		{"запись ещё не в коммите ветки записей", func(r *recordsRepo) {
			writeStalledFile(r.t, r.tree, "docs/tasks/c.md", "# C\n")
			r.commit(r.tree)
			writeStalledFile(r.t, r.tree, recordsTicket, recordsHead+fresh)
		}, "29.12 08:20", false},
		{"тикет одинаков, запись только в журнале ветки", func(r *recordsRepo) {
			writeStalledFile(r.t, r.tree, recordsJournal, "### Исходы (29.12 08:20)\n")
			r.commit(r.tree)
		}, "29.12 08:20", false},
		{"в основном дереве запись новее", func(r *recordsRepo) {
			writeStalledFile(r.t, r.tree, recordsTicket, recordsHead+"- 2026-12-23 08:00 note — p-master: шаг\n")
			r.commit(r.tree)
			writeStalledFile(r.t, r.dir, recordsTicket, recordsHead+fresh)
			r.commit(r.dir)
		}, "29.12 08:20", false},
		{"в основном дереве новее только запись tk", func(r *recordsRepo) {
			writeStalledFile(r.t, r.tree, recordsTicket, recordsHead+"- 2026-12-28 08:00 note — p-master: шаг\n")
			r.commit(r.tree)
			writeStalledFile(r.t, r.dir, recordsTicket, recordsHead+"- 2026-12-29 08:00 note — tk: проверка: x\n")
			r.commit(r.dir)
		}, "28.12 08:00", false},
		{"ветка бойца: код и запись в тикете", func(r *recordsRepo) {
			writeStalledFile(r.t, r.tree, recordsTicket, recordsHead+fresh)
			writeStalledFile(r.t, r.tree, "main.go", "package main\n\nfunc main() {}\n")
			r.commit(r.tree)
		}, "22.12 18:20", true},
		{"ветка записей с мелкой правкой рядом, вторым коммитом", func(r *recordsRepo) {
			writeStalledFile(r.t, r.tree, recordsTicket, recordsHead+fresh)
			writeStalledFile(r.t, r.tree, recordsJournal, "### Исходы (24.12 08:20)\n")
			r.commit(r.tree)
			writeStalledFile(r.t, r.tree, "CLAUDE.md", "правило\n")
			r.commit(r.tree)
		}, "29.12 08:20", false},
		{"тикета в ветке нет, а той же минуты там два чужих", func(r *recordsRepo) {
			if err := os.Remove(filepath.Join(r.tree, recordsTicket)); err != nil {
				r.t.Fatal(err)
			}
			writeStalledFile(r.t, r.tree, "docs/tasks/20261201-0900-HIGH-HUNT-x.md", "# X\n\nСтатус: открыт\n")
			writeStalledFile(r.t, r.tree, "docs/tasks/20261201-0900-HIGH-HUNT-y.md", "# Y\n\nСтатус: открыт\n")
			r.commit(r.tree)
		}, "22.12 18:20", true},
		{"рядом ветка без единого коммита", func(r *recordsRepo) {
			writeStalledFile(r.t, r.tree, recordsTicket, recordsHead+fresh)
			r.commit(r.tree)
			r.git(r.dir, "worktree", "add", "-q", "--orphan", "-b", "empty", filepath.Join(filepath.Dir(r.dir), "empty"))
		}, "29.12 08:20", false},
		{"две ветки записей, запись в первой", func(r *recordsRepo) {
			writeStalledFile(r.t, r.tree, recordsTicket, recordsHead+fresh)
			r.commit(r.tree)
			second := filepath.Join(filepath.Dir(r.dir), "zside")
			r.git(r.dir, "worktree", "add", "-q", "-b", "zside", second)
			writeStalledFile(r.t, second, recordsTicket, recordsHead+"- 2026-12-23 08:00 note — p-master: шаг\n")
			r.commit(second)
		}, "29.12 08:20", false},
		{"папку ветки удалили", func(r *recordsRepo) {
			writeStalledFile(r.t, r.tree, recordsTicket, recordsHead+fresh)
			r.commit(r.tree)
			if err := os.RemoveAll(r.tree); err != nil {
				r.t.Fatal(err)
			}
		}, "22.12 18:20", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRecordsRepo(t)
			c.prepare(r)
			r.wantStep(c.step, c.stalled)
		})
	}
}

// Мастер вернул дело в очередь, поднял приоритет или закрыл его в ветке записей: tk ls основного дерева этого не видит.
func TestQueueWorksStatusFromRecordsBranch(t *testing.T) {
	const back = "- 2026-12-28 12:44 открыт — p-master\n"
	for name, c := range map[string]struct {
		file, record string
		begun        bool
	}{
		"вернул в очередь":                 {recordsTicket, back, false},
		"вернул и переименовал":            {"docs/tasks/20261201-0900-MED-HUNT-a.md", back, false},
		"закрыл, файл в архиве":            {"docs/tasks-archive/20261201-0900-DONE-a.md", "- 2026-12-28 12:44 готово — p-master\n", false},
		"вернул и взял снова":              {recordsTicket, back + "- 2026-12-28 13:00 в работе — p-master\n", true},
		"передал другому":                  {recordsTicket, "- 2026-12-28 12:44 в работе — x-master\n", false},
		"взял в работу раньше, чем вернул": {recordsTicket, "- 2026-12-28 12:44 в работе — p-master\n" + back, false},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRecordsRepo(t)
			if err := os.Remove(filepath.Join(r.tree, recordsTicket)); err != nil {
				t.Fatal(err)
			}
			writeStalledFile(t, r.tree, c.file, recordsHead+c.record)
			writeStalledFile(t, r.tree, "docs/tasks/c.md", "# C\n")
			r.commit(r.tree)
			if _, begun := r.work(); begun != c.begun {
				t.Errorf("среди начатых: %v, нужно %v", begun, c.begun)
			}
		})
	}
	t.Run("новых записей в ветке нет, шапка расходится с журналом", func(t *testing.T) {
		const waiting = "- 2026-12-23 08:00 ждёт — p-master — 30.12: ответ\n"
		r := newRecordsRepo(t)
		writeStalledFile(t, r.dir, recordsTicket, recordsHead+waiting)
		r.commit(r.dir)
		writeStalledFile(t, r.tree, recordsTicket, recordsHead+waiting+"- 2026-12-24 08:00 note — p-master: шаг\n")
		r.commit(r.tree)
		r.wantStep("24.12 08:00", true) // статус в основном дереве — из шапки, как его отдаёт tk ls
	})
	t.Run("после возврата в ветке взял снова в основном дереве", func(t *testing.T) {
		r := newRecordsRepo(t)
		writeStalledFile(t, r.tree, recordsTicket, recordsHead+back)
		r.commit(r.tree)
		writeStalledFile(t, r.dir, recordsTicket, recordsHead+"- 2026-12-29 08:00 в работе — p-master\n")
		r.commit(r.dir)
		r.wantStep("29.12 08:00", false)
	})
}

// Git упал или завис: письма нет, потому что по одному основному дереву оно назвало бы дела с записями в ветке.
func TestQueueWorksGitFails(t *testing.T) {
	old, oldKill := recordGitTimeout, queueExternalKillWait
	recordGitTimeout, queueExternalKillWait = 200*time.Millisecond, 25*time.Millisecond
	t.Cleanup(func() { recordGitTimeout, queueExternalKillWait = old, oldKill })
	for name, script := range map[string]string{"упал": "exit 1", "завис": "exec sleep 30"} {
		t.Run(name, func(t *testing.T) {
			r := newRecordsRepo(t)
			if _, err := gitroot.LocalEnvVars(); err != nil { // настоящий git отвечает один раз на процесс
				t.Fatal(err)
			}
			bin := t.TempDir()
			if err := os.WriteFile(filepath.Join(bin, "git"), []byte("#!/bin/sh\n"+script+"\n"), 0o700); err != nil { //nolint:gosec // подставной git должен запускаться
				t.Fatal(err)
			}
			t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
			a := stalledTicket(r.dir, "a", "HIGH")
			a.Path = recordsTicket
			start := time.Now()
			works, err := queueWorks(t.Context(), []queue.Ticket{a}, []queue.Ticket{a}, func(*queue.WorkFile) bool { return false }, time.Now())
			if err == nil {
				t.Errorf("ошибки git нет, дела %+v", works)
			}
			if took := time.Since(start); took > 10*time.Second {
				t.Errorf("ждал git %v", took)
			}
		})
	}
}
