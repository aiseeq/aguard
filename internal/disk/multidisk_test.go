package disk

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/policy"
)

func TestPassDisksRecordsByFilesystem(t *testing.T) {
	c := Default()
	c.Walk = 0
	t0 := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	path := "/home/u/cache"
	st := &State{
		LastWalk: t0.Add(-10 * time.Minute), LastWalkFree: 100 << 30,
		DiskFree: map[string]FreeState{
			"/mnt/agents": {LastWalkFree: 200 << 30},
		},
		Sizes: map[string][]Point{path: {{At: t0.Add(-time.Hour), Bytes: 2 << 30}}},
	}
	var measured []string
	recs, usage, err := st.Pass(&c, t0, map[string]int64{"/home": 100 << 30, "/mnt/agents": 190 << 30}, map[uint64]string{2: "/mnt/agents"},
		func() ([]string, error) { return []string{path}, nil },
		func(paths []string) map[string]Usage {
			measured = append(measured, paths...)
			return map[string]Usage{path: {Bytes: 8 << 30, Dev: 1}}
		}, func(string) (string, string) { return "owner", "test" })
	if err != nil || len(usage) != 1 || len(measured) != 1 || measured[0] != path {
		t.Fatalf("один общий обход: usage=%v measured=%v err=%v", usage, measured, err)
	}
	var grew bool
	for _, r := range recs {
		if r.Kind == KindGrew {
			grew = r.Path == path && r.Disk == "/home" && r.Free == 100<<30
			if r.Path == path && r.Disk != "/home" {
				t.Fatalf("запись получила чужую ФС: %+v", r)
			}
		}
	}
	if !grew {
		t.Fatalf("рост не записан: %+v", recs)
	}
}

func TestRoundStateIgnoresRemovedFieldsAndKeepsCurrentState(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	old := `{"sizes":{"/home/u/cache":[{"at":"2026-12-22T11:00:00Z","bytes":123}]},"traces":{"/home/u/worktree":{"path":"/home/u/worktree"}},"free":[{"at":"2026-12-22T11:00:00Z","bytes":100}],"letters":{"/x":{"at":"2026-12-22T11:00:00Z"}},"disk_free":{"/mnt/agents":{"series":[{"at":"2026-12-22T11:00:00Z","bytes":900}],"last_walk_free":800}},"last_walk":"2026-12-22T11:00:00Z","last_walk_free":100,"last_window":"2026-12-22","told":{"grew /home/u/cache":"2026-12-22T11:00:00Z"}}`
	if err := os.WriteFile(path, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	st, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Sizes["/home/u/cache"]) != 1 || len(st.Traces) != 1 || st.LastWalkFree != 100 || st.LastWalk.IsZero() || st.LastWindow != "2026-12-22" || st.Told["grew /home/u/cache"].IsZero() {
		t.Fatalf("старое состояние потеряно: %+v", st)
	}
	if err := st.Save(path); err != nil {
		t.Fatal(err)
	}
	got, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Sizes["/home/u/cache"]) != 1 || len(got.Traces) != 1 || got.LastWalk.IsZero() || got.LastWindow != "2026-12-22" {
		t.Fatalf("сохранение рядов дисков затёрло старое состояние: %+v", got)
	}
	b, err := os.ReadFile(RoundStatePath(path))
	if err != nil {
		t.Fatal(err)
	}
	var round struct {
		DiskFree map[string]FreeState `json:"disk_free"`
	}
	if err := json.Unmarshal(b, &round); err != nil {
		t.Fatalf("round.json не читается: %s %v", b, err)
	}
	if round.DiskFree["/mnt/agents"].LastWalkFree != 800 {
		t.Fatalf("round.json потерял обход диска: %+v", round.DiskFree)
	}
}

// Обычные сборки за день не раз забирают и возвращают десятки гигабайт. Обход от этого не запускается, он идёт раз за ночь.
func TestPassFallingFreeDoesNotStartWalk(t *testing.T) {
	oldLocal := time.Local
	time.Local = time.UTC
	defer func() { time.Local = oldLocal }()

	c := Default()
	c.WalkWindow = "02:00-05:00"
	c.WalkMax = policy.Duration(24 * time.Hour)
	if err := c.Validate(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	start := time.Date(2026, 12, 22, 2, 0, 0, 0, time.UTC)
	const path = "/home/user/cache"
	st := &State{}
	var walks []string
	for now := start; now.Before(start.Add(48 * time.Hour)); now = now.Add(10 * time.Minute) {
		// каждый проход место меняется на 100 ГБ: на одном диске падает, на другом возвращается
		low, high := int64(500<<30), int64(600<<30)
		if now.Sub(start)/(10*time.Minute)%2 == 1 {
			low, high = high, low
		}
		_, _, err := st.Pass(&c, now, map[string]int64{"/home": low, "/mnt/agents": high}, map[uint64]string{2: "/mnt/agents"},
			func() ([]string, error) { return []string{path}, nil },
			func([]string) map[string]Usage {
				walks = append(walks, now.Format("02 15:04"))
				return map[string]Usage{path: {Bytes: 1 << 30, Dev: 1}}
			}, func(string) (string, string) { return "owner", "test" })
		if err != nil {
			t.Fatal(err)
		}
	}
	if want := []string{"22 02:00", "23 02:00"}; !slices.Equal(walks, want) {
		t.Fatalf("обходы %v, ожидались %v", walks, want)
	}
}

func TestPassDisksDoesNotInventFreeForFailedFilesystem(t *testing.T) {
	c := Default()
	c.Walk = 0
	c.Grow = 10
	t0 := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	homePath, agentPath := "/home/user/cache", "/mnt/agents/cache"
	st := &State{LastWalkFree: 120 << 30, Sizes: map[string][]Point{
		homePath:  {{At: t0.Add(-time.Hour), Bytes: 1}},
		agentPath: {{At: t0.Add(-time.Hour), Bytes: 1}},
	}}
	recs, _, err := st.Pass(&c, t0, map[string]int64{"/mnt/agents": 80 << 30}, map[uint64]string{2: "/mnt/agents"},
		func() ([]string, error) { return []string{homePath, agentPath}, nil },
		func(paths []string) map[string]Usage {
			return map[string]Usage{homePath: {Bytes: 20, Dev: 1}, agentPath: {Bytes: 30, Dev: 2}}
		},
		func(string) (string, string) { return "owner", "test" })
	if err != nil {
		t.Fatal(err)
	}
	if len(recs) == 0 {
		t.Fatal("на доступной ФС не записана находка")
	}
	for _, rec := range recs {
		if rec.Free == 0 || rec.Disk != "/mnt/agents" || rec.Free != 80<<30 {
			t.Fatalf("запись получила ноль или место другой ФС: %+v", rec)
		}
	}
	if got := st.DiskFree["/mnt/agents"].LastWalkFree; got != 80<<30 {
		t.Fatalf("место второго диска при обходе не запомнено: %d", got)
	}
	if st.LastWalkFree != 120<<30 {
		t.Fatalf("недоступный /home изменил отметку системного обхода: %d", st.LastWalkFree)
	}
	quiet := &State{LastWalk: t0, LastWalkFree: 100 << 30,
		DiskFree: map[string]FreeState{"/mnt/agents": {LastWalkFree: 80 << 30}}}
	if got := quiet.WalkDueDisks(&c, t0.Add(time.Minute), map[string]int64{"/mnt/agents": 80 << 30}); got != "" {
		t.Fatalf("отсутствующий /home вызвал досрочный обход: %q", got)
	}
}

func TestPassWithoutWalkDoesNotEnumerateEntries(t *testing.T) {
	c := Default()
	c.Walk, c.WalkMax, c.WalkChange = policy.Duration(time.Hour), policy.Duration(6*time.Hour), 10<<30
	t0 := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	st := &State{
		LastWalk: t0, LastWalkFree: 100 << 30,
		DiskFree: map[string]FreeState{"/mnt/agents": {LastWalkFree: 200 << 30}},
	}
	called := false
	_, usage, err := st.Pass(&c, t0.Add(time.Minute), map[string]int64{"/home": 99 << 30, "/mnt/new": 50 << 30}, map[uint64]string{},
		func() ([]string, error) { called = true; return nil, nil },
		func([]string) map[string]Usage { t.Fatal("обход записей вызван"); return nil },
		func(string) (string, string) { return "", "" })
	if err != nil || called || usage != nil {
		t.Fatalf("минутный проход без обхода прочитал записи: called=%v usage=%v err=%v", called, usage, err)
	}
	if _, seen := st.DiskFree["/mnt/new"]; !seen { // отключат до первого обхода — его следы не должны стать убранными
		t.Fatalf("измеренный диск не отмечен виденным: %+v", st.DiskFree)
	}
}
