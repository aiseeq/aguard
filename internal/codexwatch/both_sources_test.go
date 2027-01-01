package codexwatch

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func bothFile(t *testing.T, path, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestBothWorkerCacheAndEscalation(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2027, 1, 1, 1, 0, 0, 0, time.Local)
	var w workers
	defer w.close()
	jobFile := func(name, extra string) {
		bothFile(t, filepath.Join(dir, name, "job.json"), fmt.Sprintf(`{"created":%q,"account":"work"%s}`, now.Add(-time.Hour).Format(time.RFC3339), extra))
		bothFile(t, filepath.Join(dir, name, "status.json"), "{}")
	}
	old := "1229-0059-old"
	bothFile(t, filepath.Join(dir, old, "job.json"), "{")
	parent := "1231-2300-initial"
	jobFile(parent, `,"account_pick":{"rule":"правило 3","accounts":[{"name":"personal","reason":"короткий срок"}]}`)
	jobFile("0101-0000-child", `,"escalated_from":"1231-2300-initial"`)
	status := filepath.Join(dir, parent, "status.json")
	bothFile(t, status, fmt.Sprintf(`{"ended":%q}`, now.Format(time.RFC3339)))
	xs, err := w.read(dir, now)
	if err != nil || len(xs) != 2 {
		t.Fatal(xs, err)
	}
	for _, x := range xs {
		if !strings.Contains(x.Why, "короткий срок") || !strings.Contains(x.Why, "правило 3") {
			t.Fatal(x)
		}
	}
	jobFile("0101-0101-new", "")
	bothFile(t, filepath.Join(dir, "0101-0000-child/status.json"), fmt.Sprintf(`{"ended":%q}`, now.Format(time.RFC3339)))
	xs, err = w.read(dir, now.Add(BothStep))
	if err != nil || len(xs) != 3 || len(w.live) != 3 || w.live[parent].IsZero() || !w.live["0101-0101-new"].IsZero() {
		t.Fatal(xs, w.live, err)
	}
	bothFile(t, filepath.Join(dir, "0101-0111-pending/job.json"), "{")
	if err := os.Chtimes(filepath.Join(dir, "0101-0111-pending"), now, now); err != nil {
		t.Fatal(err)
	}
	if _, err = w.read(dir, now.Add(2*BothStep)); err == nil {
		t.Fatal("ошибка job потеряна")
	}
	jobFile("0101-0111-pending", "")
	cancelled := filepath.Join(dir, "0101-0130-cancelled")
	if err := os.Mkdir(cancelled, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(cancelled); err != nil {
		t.Fatal(err)
	}
	if _, err = w.read(dir, now.Add(3*BothStep)); err == nil {
		t.Fatal("пропавшая задача не замечена")
	}
	for _, running := range []string{"0101-0101-new", "0101-0111-pending"} {
		att := filepath.Join(dir, running, "att1.jsonl")
		bothFile(t, att, "{}")
		if err := os.Chtimes(att, now, now.Add(3*time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	xs, err = w.read(dir, now.Add(3*time.Hour))
	if err != nil || len(xs) != 2 {
		t.Fatal(xs, err)
	}
	if _, err = w.read(dir, now.Add(96*time.Hour)); err != nil || len(w.live) != 0 || len(w.known) != 0 {
		t.Fatal("старые задачи не забыты", w.live, w.known, err)
	}
}

// worker continue переписывает status.json законченной задачи: её расход снова объяснён.
// Папка, созданная в следующую минуту после now, но до чтения списка или событий, остаётся; имя не по форме — не задание.
func TestBothFolderOfNextMinute(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2027, 1, 1, 1, 0, 59, 0, time.Local)
	mkdir := func(name string) {
		path := filepath.Join(dir, name)
		if err := os.Mkdir(path, 0o700); err != nil {
			t.Fatal(err)
		}
		old := now.Add(-2 * explainWindow) // давно тихая папка без job.json — не ошибка; время теста, а не машины
		if err := os.Chtimes(path, old, old); err != nil {
			t.Fatal(err)
		}
	}
	var w workers
	defer w.close()
	mkdir("0101-0101-start")
	mkdir("1231-9999-x")
	mkdir("1231-x")
	for _, want := range [][]string{{"0101-0101-start"}, {"0101-0101-event", "0101-0101-start"}} {
		_, err := w.read(dir, now)
		if got := slices.Sorted(maps.Keys(w.live)); err != nil || !slices.Equal(got, want) {
			t.Fatalf("задачи %v, ждали %v; %v", got, want, err)
		}
		if len(want) == 1 {
			mkdir("0101-0101-event")
		}
	}
}

func TestBothContinuedWorker(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	created := now.Add(-10 * time.Hour)
	task := filepath.Join(dir, created.Format("0102-1504")+"-done")
	bothFile(t, filepath.Join(task, "job.json"), fmt.Sprintf(`{"created":%q,"account":"work"}`, created.Format(time.RFC3339)))
	status := filepath.Join(task, "status.json")
	bothFile(t, status, fmt.Sprintf(`{"ended":%q}`, created.Add(time.Hour).Format(time.RFC3339)))
	if err := os.Chtimes(status, created, created); err != nil {
		t.Fatal(err)
	}
	var w workers
	defer w.close()
	if xs, err := w.read(dir, now); err != nil || len(xs) != 0 {
		t.Fatal("давно законченная", xs, err)
	}
	bothFile(t, status, "{}")
	bothFile(t, filepath.Join(task, "att2.jsonl"), "{}")
	xs, err := w.read(dir, now.Add(BothStep))
	if err != nil || len(xs) != 1 || xs[0].Account != "work" {
		t.Fatal("продолжение не замечено", xs, err)
	}
	s := bothGrowth(now)
	xs = append(xs, Launch{At: now, Account: "personal", Tool: "worker"})
	if msg := s.Check(now, xs, true); msg != "" {
		t.Fatal(msg)
	}
	bothFile(t, status, fmt.Sprintf(`{"ended":%q}`, now.Add(time.Minute).Format(time.RFC3339)))
	if xs, err = w.read(dir, now.Add(2*BothStep)); err != nil || len(xs) != 1 || !xs[0].End.Equal(now.Add(time.Minute).Truncate(time.Second)) {
		t.Fatal("конец продолжения", xs, err)
	}
}

// status.json не прочитать: задача остаётся на счету как незаконченная, при старте и на ходу.
func TestBothUnreadableStatus(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	task := filepath.Join(dir, now.Format("0102-1504")+"-loop")
	bothFile(t, filepath.Join(task, "job.json"), fmt.Sprintf(`{"created":%q,"account":"work"}`, now.Format(time.RFC3339)))
	status := filepath.Join(task, "status.json")
	var w workers
	defer w.close()
	for i, body := range []string{"", fmt.Sprintf(`{"ended":%q}`, now.Format(time.RFC3339)), ""} {
		if err := os.RemoveAll(status); err != nil {
			t.Fatal(err)
		}
		if body != "" {
			bothFile(t, status, body)
		} else if err := os.Symlink("status.json", status); err != nil {
			t.Fatal(err)
		}
		if xs, err := w.read(dir, now.Add(time.Duration(i)*BothStep)); err != nil || len(xs) != 1 || xs[0].Account != "work" {
			t.Fatalf("шаг %d: %v, %v", i, xs, err)
		}
	}
}

func TestBothClaimStart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "claim-check.jsonl")
	old := fmt.Sprintf(`{"time":%q}`+"\n", t0.Add(-5*time.Hour).Format(time.RFC3339))
	recent := fmt.Sprintf(`{"time":%q,"account":"/u/.codex"}`+"\n", t0.Format(time.RFC3339))
	bothFile(t, path, "{\n"+strings.Repeat(old, 20000)+recent)
	var c claimLog
	if xs, err := c.read(path, t0); err != nil || len(xs) != 1 {
		t.Fatal(xs, err)
	}
}

func TestBothClaimLog(t *testing.T) {
	var c claimLog
	path := filepath.Join(t.TempDir(), "claim-check.jsonl")
	row := func(at time.Time, home string) string {
		return fmt.Sprintf(`{"time":%q,"account":%q}`+"\n", at.Format(time.RFC3339), home)
	}
	first := row(t0.Add(-3*time.Hour), "/u/.codex") + row(t0, "/u/.codex-personal")
	bothFile(t, path, first)
	for range 2 {
		xs, err := c.read(path, t0)
		if err != nil || len(xs) != 1 || xs[0].Account != "personal" || c.mark.End != int64(len(first)) {
			t.Fatal(xs, err, c.mark)
		}
	}
	bothFile(t, path, first+"{")
	if _, err := c.read(path, t0); err == nil || c.mark.End != int64(len(first)) {
		t.Fatal(err, c.mark)
	}
	bothFile(t, path, first+row(t0.Add(time.Minute), "/u/.codex"))
	if xs, err := c.read(path, t0.Add(BothStep)); err != nil || len(xs) != 2 {
		t.Fatal(xs, err)
	}
	if err := os.Rename(path, path+".1"); err != nil {
		t.Fatal(err)
	}
	bothFile(t, path, row(t0.Add(2*BothStep), "/u/.codex"))
	xs, err := c.read(path, t0.Add(2*BothStep))
	if err == nil || len(xs) != 3 || xs[2].Account != "work" {
		t.Fatal(xs, err)
	}
	if xs, err = c.read(path, t0.Add(3*time.Hour)); err != nil || len(xs) > 0 {
		t.Fatal(xs, err)
	}
}

func TestBothDirectAndFarm(t *testing.T) {
	home := t.TempDir()
	cfg := Default(home)
	now := time.Now()
	for i := range 5 {
		at := now.Add(-time.Duration(i) * time.Minute)
		if i == 4 {
			at = now.Add(-5 * time.Hour)
		}
		path := filepath.Join(cfg.Accounts[0].Home, "sessions", at.Format("2006/01/02"), fmt.Sprintf("rollout-%d.jsonl", i))
		first := ""
		if i == 1 { // session_meta бывает и второй записью
			first = fmt.Sprintf(`{"timestamp":%q,"type":"event_msg","payload":{"type":"task_started"}}`+"\n", at.Format(time.RFC3339))
		}
		bothFile(t, path, first+fmt.Sprintf(`{"timestamp":%q,"type":"session_meta","payload":{"cwd":"/work/%d"}}`+"\n{\n", at.Format(time.RFC3339), i))
	}
	bothFile(t, filepath.Join(home, "sc2/demu/bench-data/runs/run/attempt-1.jsonl"), "{}\n")
	msg, err := BothContext(home, cfg.Accounts, now.Add(time.Minute))
	if err != nil || !strings.Contains(msg, "work — 4") || !strings.Contains(msg, "personal — 0") || strings.Count(msg, "/work/") != 3 || !strings.Contains(msg, "/work/1") || !strings.Contains(msg, "farm") {
		t.Fatal(msg, err)
	}
	bothFile(t, filepath.Join(cfg.Accounts[1].Home, "sessions", now.Format("2006/01/02"), "rollout-bad.jsonl"), "{\n")
	if msg, err = BothContext(home, cfg.Accounts, now.Add(time.Minute)); err == nil || !strings.Contains(msg, "данные неполны") {
		t.Fatal(msg, err)
	}
	bothFile(t, filepath.Join(cfg.Accounts[1].Home, "sessions", now.Format("2006/01/02"), "rollout-bad.jsonl"), "")
	if msg, err = BothContext(home, cfg.Accounts, now.Add(time.Minute)); err == nil || !strings.Contains(msg, "данные неполны") {
		t.Fatal("пустой журнал:", msg, err)
	}
}

func TestBothMissingAndBrokenSources(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(home, ".local/state")
	said := filepath.Join(dir, "aguard/said")
	claim := filepath.Join(dir, "chooks/claim-check.jsonl")
	day := filepath.Join(said, t0.Format(time.DateOnly)+".jsonl")
	job := filepath.Join(dir, "worker", t0.Format("0102-1504")+"-job")
	bothFile(t, filepath.Join(job, "job.json"), fmt.Sprintf(`{"created":%q,"account":"personal"}`, t0.Format(time.RFC3339)))
	status := filepath.Join(job, "status.json")
	bothFile(t, status, "{}")
	bothFile(t, claim, fmt.Sprintf(`{"time":%q,"event":"stop"}`+"\n", t0.Format(time.RFC3339)))
	bothFile(t, day, fmt.Sprintf(`{"at":%q,"account":"personal"}`+"\n", t0.Format(time.RFC3339)))
	read := func() ([]Launch, error) {
		var src BothSources
		defer src.Close()
		return src.Read(home, said, t0, func(time.Time) error { return errors.New("проход said стоит") })
	}
	if xs, err := read(); err != nil || len(xs) != 2 || !slices.ContainsFunc(xs, func(x Launch) bool { return x.Tool == "said" }) {
		t.Fatal(xs, err)
	}
	for _, path := range []string{claim, day, filepath.Join(job, "job.json")} {
		original, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			xs, err := read()
			s := bothGrowth(t0)
			if msg := s.Check(t0, xs, err == nil); err == nil || msg != "" {
				t.Fatal(path, msg, err)
			}
			bothFile(t, path, "{\n")
		}
		bothFile(t, path, string(original))
	}
}

func TestBothUnfinishedWorker(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	name := func(at time.Time, slug string) string { return at.Format("0102-1504") + slug }
	old := now.Add(-48 * time.Hour)
	key := `,"account_pick":{"rule":"правило 1; personal выпала: ключ кончается до задачи, 29.12 15:05 CET; обновить не вышло: нет ответа"}`
	put := func(n string, at time.Time, extra string) string {
		bothFile(t, filepath.Join(dir, n, "job.json"), fmt.Sprintf(`{"created":%q%s}`, at.Format(time.RFC3339), extra))
		att := filepath.Join(dir, n, "att1.jsonl")
		bothFile(t, att, "{}")
		return att
	}
	dead := put(name(old, "-dead"), old, `,"account":"work"`)
	if err := os.Chtimes(dead, old, old); err != nil {
		t.Fatal(err)
	}
	broken := filepath.Join(dir, name(old, "-broken"))
	bothFile(t, filepath.Join(broken, "job.json"), "{")
	if err := os.Chtimes(broken, old, old); err != nil {
		t.Fatal(err)
	}
	var w workers
	defer w.close()
	if xs, err := w.read(dir, now); err != nil || len(xs) != 0 {
		t.Fatal("умершая или давно битая запись", xs, err)
	}
	put(name(old, "-running"), old, "") // пустая учётка — рабочая
	put(name(now, "-key"), now, `,"account":"work"`+key)
	bothFile(t, filepath.Join(dir, name(now, "-key"), "status.json"), "{")
	xs, err := w.read(dir, now)
	if err != nil || len(xs) != 2 || xs[0].Account != "work" || xs[1].Account != "work" {
		t.Fatal(xs, err)
	}
	if !slices.ContainsFunc(xs, func(x Launch) bool { return x.KeyFailure == "нет ответа" }) {
		t.Fatal("битый статус скрыл сломанный вход", xs)
	}
}
