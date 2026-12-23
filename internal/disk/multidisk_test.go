package disk

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/policy"
)

func TestPassDisksAttributesFastDropAndRecordsByFilesystem(t *testing.T) {
	c := Default()
	c.Walk = 0
	t0 := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	path := "/home/u/cache"
	st := &State{
		LastWalk: t0.Add(-10 * time.Minute), LastWalkFree: 100 << 30,
		Free: []Point{{At: t0.Add(-10 * time.Minute), Bytes: 100 << 30}},
		DiskFree: map[string]FreeState{
			"/mnt/agents": {Series: []Point{{At: t0.Add(-10 * time.Minute), Bytes: 200 << 30}}, LastWalkFree: 200 << 30},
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
	var grew, fastOther bool
	for _, r := range recs {
		if r.Kind == KindGrew {
			grew = r.Path == path && r.Disk == "/home" && r.Free == 100<<30
			if r.Path == path && r.Disk != "/home" {
				t.Fatalf("запись получила чужую ФС: %+v", r)
			}
		}
		if r.Kind == KindFast && r.Path == "" && r.Disk == "/mnt/agents" && r.Free == 190<<30 {
			fastOther = true
		}
		if r.Kind == KindFast && r.Path == path {
			t.Fatalf("рост на системном диске назван виновником убыли другого: %+v", r)
		}
	}
	if !grew || !fastOther {
		t.Fatalf("рост/быстрая убыль не разделены по ФС: %+v", recs)
	}
}

func TestRoundStateKeepsOldFieldsAndAdditionalDiskSeries(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	old := `{"sizes":{"/home/u/cache":[{"at":"2026-12-22T11:00:00Z","bytes":123}]},"traces":{"/home/u/worktree":{"path":"/home/u/worktree"}},"free":[{"at":"2026-12-22T11:00:00Z","bytes":100}],"last_walk":"2026-12-22T11:00:00Z","last_walk_free":100,"told":{"grew /home/u/cache":"2026-12-22T11:00:00Z"}}`
	if err := os.WriteFile(path, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	st, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Sizes["/home/u/cache"]) != 1 || len(st.Traces) != 1 || st.Free[0].Bytes != 100 || st.Told["grew /home/u/cache"].IsZero() {
		t.Fatalf("старое состояние потеряно: %+v", st)
	}
	st.DiskFree = map[string]FreeState{"/mnt/agents": {Series: []Point{{At: time.Now(), Bytes: 900}}}}
	if err := st.Save(path); err != nil {
		t.Fatal(err)
	}
	got, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Sizes["/home/u/cache"]) != 1 || len(got.Traces) != 1 || len(got.DiskFree["/mnt/agents"].Series) != 1 {
		t.Fatalf("сохранение рядов дисков затёрло старое состояние: %+v", got)
	}
	b, err := os.ReadFile(RoundStatePath(path))
	if err != nil {
		t.Fatal(err)
	}
	var round struct {
		DiskFree map[string]FreeState `json:"disk_free"`
	}
	if err := json.Unmarshal(b, &round); err != nil || len(round.DiskFree) != 1 {
		t.Fatalf("round.json не сохранил второй ряд: %s %v", b, err)
	}
}

func TestWalkDueDisksFastOnAnyFilesystem(t *testing.T) {
	c := Default()
	t0 := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	st := &State{LastWalk: t0, LastWalkFree: 200 << 30,
		Free:     []Point{{At: t0.Add(time.Minute), Bytes: 200 << 30}},
		DiskFree: map[string]FreeState{"/mnt/agents": {Series: []Point{{At: t0.Add(time.Minute), Bytes: 100 << 30}}, LastWalkFree: 100 << 30}}}
	if got := st.WalkDueDisks(&c, t0.Add(10*time.Minute), map[string]int64{"/home": 200 << 30, "/mnt/agents": 90 << 30}); got != WalkFast {
		t.Fatalf("быстрая убыль второго диска не вызвала обход: %q", got)
	}
}

func TestPassDisksDoesNotInventFreeForFailedFilesystem(t *testing.T) {
	c := Default()
	c.Walk = 0
	c.Grow = 10
	t0 := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	homePath, agentPath := "/home/user/cache", "/mnt/agents/cache"
	st := &State{Free: []Point{{At: t0.Add(-time.Hour), Bytes: 100 << 30}}, LastWalkFree: 120 << 30, Sizes: map[string][]Point{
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
	if len(st.Free) != 1 || st.Free[0].Bytes != 100<<30 {
		t.Fatalf("ошибка замера системной ФС записала нулевую точку: %+v", st.Free)
	}
	if len(st.DiskFree["/mnt/agents"].Series) != 1 || st.DiskFree["/mnt/agents"].Series[0].Bytes != 80<<30 {
		t.Fatalf("доступная ФС не сохранила свою точку: %+v", st.DiskFree)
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
		DiskFree: map[string]FreeState{"/mnt/agents": {LastWalkFree: 80 << 30, Series: []Point{{At: t0, Bytes: 80 << 30}}}}}
	if got := quiet.WalkDueDisks(&c, t0.Add(time.Minute), map[string]int64{"/mnt/agents": 80 << 30}); got != "" {
		t.Fatalf("отсутствующий /home вызвал досрочный обход: %q", got)
	}
}

func TestPassWithoutWalkDoesNotEnumerateEntries(t *testing.T) {
	c := Default()
	c.Walk, c.WalkMax, c.WalkChange, c.Fast = policy.Duration(time.Hour), policy.Duration(6*time.Hour), 10<<30, 5<<30
	t0 := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	st := &State{
		LastWalk: t0, LastWalkFree: 100 << 30,
		Free: []Point{{At: t0, Bytes: 100 << 30}},
		DiskFree: map[string]FreeState{"/mnt/agents": {
			Series: []Point{{At: t0, Bytes: 200 << 30}}, LastWalkFree: 200 << 30,
		}},
	}
	called := false
	_, usage, err := st.Pass(&c, t0.Add(time.Minute), map[string]int64{"/home": 99 << 30}, map[uint64]string{},
		func() ([]string, error) { called = true; return nil, nil },
		func([]string) map[string]Usage { t.Fatal("обход записей вызван"); return nil },
		func(string) (string, string) { return "", "" })
	if err != nil || called || usage != nil {
		t.Fatalf("минутный проход без обхода прочитал записи: called=%v usage=%v err=%v", called, usage, err)
	}
}
