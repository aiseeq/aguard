package disk

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/policy"
	"github.com/aiseeq/akit/v2/session"
)

const gb = int64(1) << 30

func testConfig(t *testing.T, home string) *Config {
	t.Helper()
	c := Default()
	c.Roots = []string{"~/.cache"}
	c.Containers = []string{"~/.cache/claude-tmp/claude-*/*"}
	c.Lasting = []string{"~/.cache/go-build"}
	c.Owners = map[string]string{"~/.cache/farm-hard": "llmark-master"}
	if err := c.Validate(home); err != nil {
		t.Fatal(err)
	}
	return &c
}

func mkdir(t *testing.T, p string) {
	t.Helper()
	if err := os.MkdirAll(p, 0o755); err != nil {
		t.Fatal(err)
	}
}

func TestEntries(t *testing.T) {
	home := t.TempDir()
	c := testConfig(t, home)
	pad := filepath.Join(home, ".cache/claude-tmp/claude-1000/-home-u-git-x")
	mkdir(t, filepath.Join(pad, "s1"))
	mkdir(t, filepath.Join(home, ".cache/farm-hard"))
	if err := os.WriteFile(filepath.Join(home, ".cache/claude-tmp/claude-1000/state.json"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(pad, filepath.Join(home, ".cache/link")); err != nil {
		t.Fatal(err)
	}
	got, err := c.Entries()
	if err != nil {
		t.Fatal(err)
	}
	want := []string{filepath.Join(pad, "s1"), filepath.Join(home, ".cache/farm-hard")}
	if !slices.Equal(got, want) { // claude-tmp держит контейнер — не запись; файл рядом с контейнером и симлинк — тоже
		t.Errorf("Entries = %v, want %v", got, want)
	}
}

// fakeMeasure — замер по таблице размеров.
func fakeMeasure(sizes map[string]int64, changed time.Time) Measure {
	return func(entries []string) map[string]Usage {
		out := map[string]Usage{}
		for _, e := range entries {
			out[e] = Usage{Bytes: sizes[e], Changed: changed}
		}
		return out
	}
}

func TestPass(t *testing.T) {
	home := "/home/u"
	c := testConfig(t, home)
	farm, build, pad := home+"/.cache/farm-hard", home+"/.cache/go-build", home+"/.cache/claude-tmp/claude-1000/p/s"
	list := func() ([]string, error) { return []string{build, farm, pad}, nil }
	owner := func(p string) (string, string) { return "x", "test" }
	t0 := time.Date(2026, 10, 25, 12, 0, 0, 0, time.UTC)
	old := t0.Add(-72 * time.Hour)
	sizes := map[string]int64{farm: gb / 2, build: 100 * gb, pad: 3 * gb}
	s := &State{Sizes: map[string][]Point{}, Told: map[string]time.Time{}}

	recs, _, err := s.Pass(c, t0, map[string]int64{"/home": 300 * gb}, nil, list, fakeMeasure(sizes, old), owner)
	if err != nil {
		t.Fatal(err)
	}
	// первый обход: роста ещё не видно; старая большая запись — остаток, малая и долгоживущий кэш — нет
	if len(recs) != 1 || recs[0].Kind != KindStale || recs[0].Path != pad || !recs[0].Since.Equal(old) {
		t.Fatalf("первый обход: %+v", recs)
	}

	// через минуту: обход только раз в час
	if recs, _, _ := s.Pass(c, t0.Add(time.Minute), map[string]int64{"/home": 300 * gb}, nil, list, fakeMeasure(sizes, old), owner); recs != nil {
		t.Fatalf("обход раньше срока: %+v", recs)
	}

	// за 20 часов farm-hard вырос на 6 ГБ, go-build на 4: рост — только farm-hard; остаток повторно не пишется
	sizes[farm], sizes[build] = gb/2+6*gb, 104*gb
	recs, _, _ = s.Pass(c, t0.Add(20*time.Hour), map[string]int64{"/home": 290 * gb}, nil, list, fakeMeasure(sizes, t0.Add(19*time.Hour)), owner)
	if len(recs) != 1 || recs[0].Kind != KindGrew || recs[0].Path != farm || recs[0].Delta != 6*gb || !recs[0].Since.Equal(t0) {
		t.Fatalf("рост: %+v", recs)
	}

	// Рост pad учитывается по плановому обходу.
	at := t0.Add(21 * time.Hour)
	if recs, _, _ := s.Pass(c, at, map[string]int64{"/home": 290 * gb}, nil, list, fakeMeasure(sizes, at), owner); len(recs) != 0 {
		t.Fatalf("обычный обход: %+v", recs)
	}
	sizes[pad] = 8 * gb
	recs, _, _ = s.Pass(c, at.Add(time.Hour), map[string]int64{"/home": 284 * gb}, nil, list, fakeMeasure(sizes, at), owner)
	if len(recs) != 1 || recs[0].Kind != KindGrew || recs[0].Path != pad || recs[0].Delta != 5*gb {
		t.Fatalf("рост: %+v", recs)
	}

	// запись исчезла — её замеры уходят из состояния
	gone := func() ([]string, error) { return []string{build, farm}, nil }
	if _, _, err := s.Pass(c, at.Add(7*time.Hour), map[string]int64{"/home": 278 * gb}, nil, gone, fakeMeasure(sizes, at), owner); err != nil {
		t.Fatal(err)
	}
	if _, ok := s.Sizes[pad]; ok {
		t.Error("замеры исчезнувшей записи остались")
	}
}

func TestStateLegacyMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	at := time.Date(2026, 10, 26, 12, 0, 0, 0, time.UTC)
	old := &State{
		Sizes:        map[string][]Point{"/a": {{At: at, Bytes: 5}}},
		LastWalk:     at,
		LastWalkFree: 10,
		Told:         map[string]time.Time{"grew /a": at},
		Traces:       map[string]Trace{"/t": {Path: "/t", Lifetime: 72 * time.Hour}},
	}
	b, err := json.Marshal(old)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	loaded, err := Load(path)
	if err != nil || loaded.LastWalkFree != 10 || loaded.Told["grew /a"].IsZero() || loaded.Sizes["/a"][0].Bytes != 5 {
		t.Fatalf("старый state.json не прочитан полностью: %+v, %v", loaded, err)
	}
	if err := loaded.SaveFrequent(path); err != nil {
		t.Fatal(err)
	}
	reloaded, err := Load(path)
	if err != nil || reloaded.LastWalkFree != 10 || !reloaded.Told["grew /a"].Equal(at) ||
		len(reloaded.Sizes) != 1 || reloaded.Traces["/t"].Lifetime != 72*time.Hour {
		t.Fatalf("после разделения состояния потеряны данные: %+v, %v", reloaded, err)
	}
}

func TestStateSaveLoad(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	s, err := Load(path)
	if err != nil || len(s.Sizes) != 0 {
		t.Fatalf("нет файла: %v %v", s, err)
	}
	at := time.Date(2026, 10, 26, 12, 0, 0, 0, time.UTC)
	s.Sizes["/a"] = []Point{{At: at, Bytes: 5}}
	s.Told["grew /a"] = at
	s.Traces = map[string]Trace{"/t": {Path: "/t", Lifetime: 72 * time.Hour}} // срок следа читается обратно
	if err := s.Save(path); err != nil {
		t.Fatal(err)
	}
	back, err := Load(path)
	if err != nil || back.Sizes["/a"][0].Bytes != 5 || !back.Told["grew /a"].Equal(at) || back.Traces["/t"].Lifetime != 72*time.Hour {
		t.Fatalf("Load = %+v, %v", back, err)
	}
}

func TestStateEncodedBytesRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	at := time.Date(2026, 11, 16, 12, 0, 0, 0, time.UTC)
	s := &State{
		Sizes:  map[string][]Point{"/a": {{At: at, Bytes: 500, EncodedBytes: 410}}},
		Told:   map[string]time.Time{},
		Traces: map[string]Trace{"/t": {Path: "/t", Bytes: 300, EncodedBytes: 210}},
	}
	if err := s.Save(path); err != nil {
		t.Fatal(err)
	}
	back, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := back.Sizes["/a"][0].EncodedBytes; got != 410 {
		t.Errorf("Point.EncodedBytes = %d, want 410", got)
	}
	if got := back.Traces["/t"].EncodedBytes; got != 210 {
		t.Errorf("Trace.EncodedBytes = %d, want 210", got)
	}
	rec := Record{At: at, Kind: KindStale, Path: "/a", Bytes: 500, EncodedBytes: 410}
	b, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	var recordBack Record
	if err := json.Unmarshal(b, &recordBack); err != nil {
		t.Fatal(err)
	}
	if recordBack.EncodedBytes != 410 {
		t.Errorf("Record.EncodedBytes = %d, want 410", recordBack.EncodedBytes)
	}
	store := NewStore(filepath.Join(t.TempDir(), "records"))
	if err := store.Append([]Record{rec}); err != nil {
		t.Fatal(err)
	}
	var records []Record
	bad, err := store.Read(at.Add(-time.Second), func(r *Record) { records = append(records, *r) })
	if err != nil || bad != 0 || len(records) != 1 || records[0].EncodedBytes != 410 {
		t.Fatalf("journal round trip: records=%+v bad=%d err=%v", records, bad, err)
	}
}

func TestStateLegacyWithoutEncodedBytes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	old := `{"sizes":{"/a":[{"at":"2026-11-16T12:00:00Z","bytes":500}]},"traces":{"/t":{"path":"/t","bytes":300}}}`
	if err := os.WriteFile(path, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	back, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if back.Sizes["/a"][0].EncodedBytes != 0 || back.Traces["/t"].EncodedBytes != 0 {
		t.Fatalf("legacy fields should default to zero: %+v", back)
	}
	var rec Record
	if err := json.Unmarshal([]byte(`{"kind":"stale","bytes":500}`), &rec); err != nil {
		t.Fatal(err)
	}
	if rec.EncodedBytes != 0 {
		t.Errorf("legacy Record.EncodedBytes = %d, want zero", rec.EncodedBytes)
	}
}

func TestReportReadsLegacyFastRecord(t *testing.T) {
	at := time.Date(2026, 12, 22, 11, 0, 0, 0, time.UTC)
	store := NewStore(t.TempDir())
	if err := store.Append([]Record{{At: at, Kind: "fast", Delta: 10, Since: at.Add(-10 * time.Minute)}}); err != nil {
		t.Fatal(err)
	}
	var records []Record
	bad, err := store.Read(at.Add(-time.Second), func(rec *Record) { records = append(records, *rec) })
	if err != nil || bad != 0 || len(records) != 1 || records[0].Kind != "fast" {
		t.Fatalf("legacy fast journal: records=%+v bad=%d err=%v", records, bad, err)
	}
	var out bytes.Buffer
	if err := Print(&out, records, bad); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "fast") {
		t.Fatalf("legacy fast record missing from report: %q", out.String())
	}
}

func TestWhatEncodedBytes(t *testing.T) {
	for _, tc := range []struct {
		encoded int64
		marked  bool
	}{{0, false}, {1, true}} {
		r := Record{Kind: KindStale, Path: "/cache/x", Bytes: 2 << 30, EncodedBytes: tc.encoded}
		got := r.What("/home/u")
		if strings.Contains(got, "без учёта сжатия") != tc.marked {
			t.Errorf("What(encoded=%d) = %q", tc.encoded, got)
		}
	}
}

func TestOwners(t *testing.T) {
	const (
		s1    = "11111111-1111-4111-8111-111111111111"
		s2    = "22222222-2222-4222-8222-222222222222"
		old   = "33333333-3333-4333-8333-333333333333"
		older = "44444444-4444-4444-8444-444444444444"
	)
	home := t.TempDir()
	repo := filepath.Join(home, "git/sc2go")
	wt := filepath.Join(home, ".cache/worktrees/sc2go/w-x")
	mkdir(t, wt)
	if err := os.WriteFile(filepath.Join(wt, ".git"), []byte("gitdir: "+repo+"/.git/worktrees/w-x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(home, ".cache/worktrees/hedwig/w-y")
	mkdir(t, other)
	if err := os.WriteFile(filepath.Join(other, ".git"), []byte("gitdir: "+home+"/git/hedwig/.git/worktrees/w-y\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	pads := filepath.Join(home, ".cache/claude-tmp/claude-1000")
	o := &Owners{
		Table:    map[string]string{filepath.Join(home, ".cache/farm-hard"): "llmark-master"},
		Admins:   map[string]string{filepath.Join(home, "git"): "git-admin"},
		Lead:     "lead",
		Live:     []Session{{Name: "aguard-master", ID: s1, Cwd: filepath.Join(home, "git/aguard")}, {Name: "sc2go-master", ID: s2, Cwd: repo}, {Name: "aisee-c0", ID: "s3", Cwd: home}, {Name: "no-id", Cwd: "/"}},
		Projects: map[string]string{session.ProjectFolder(home): "lead", session.ProjectFolder(filepath.Join(home, "git/life")): "life-master"},
		Scratchpads: func() (session.Scratchpads, error) {
			life, hedwig := session.ProjectFolder(filepath.Join(home, "git/life")), session.ProjectFolder(filepath.Join(home, "git/hedwig"))
			return session.Scratchpads{
				"000000000001": {{ID: s1, Project: life}}, // имя живой сессии важнее её папки
				"000000000002": {{ID: old, Project: life}},
				"000000000003": {{ID: old, Project: hedwig}},
				"000000000004": {{ID: old, Project: life}, {ID: s2, Project: session.ProjectFolder(repo)}},
				"000000000005": {{ID: old, Project: hedwig}, {ID: older, Project: life}},
			}, nil
		},
	}
	cases := []struct{ path, owner, why string }{
		{filepath.Join(home, ".cache/farm-hard/sub"), "llmark-master", "config"},
		{filepath.Join(pads, session.ProjectFolder(filepath.Join(home, "git/aguard")), s1), "aguard-master", "session"},
		{filepath.Join(pads, session.ProjectFolder(filepath.Join(home, "git/aguard")), old), "aguard-master", "project"},
		{filepath.Join(pads, session.ProjectFolder(filepath.Join(home, "git/life")), old), "life-master", "names"},
		{filepath.Join(pads, session.ProjectFolder(home), old), "lead", "names"},
		{filepath.Join(pads, session.ProjectFolder(filepath.Join(home, "git/life")), "not-a-session"), "life-master", "names"},
		{filepath.Join(pads, session.ProjectFolder(filepath.Join(home, "git/hedwig")), old), "git-admin", "admin"},
		{filepath.Join(pads, "s/000000000001"), "aguard-master", "session"},
		{filepath.Join(pads, "s/000000000002"), "life-master", "names"},
		{filepath.Join(pads, "s/000000000003"), "git-admin", "admin"},
		{filepath.Join(pads, "s/000000000004"), "sc2go-master", "session"},
		{filepath.Join(pads, "s/000000000005"), "git-admin", "admin"}, // обе сессии умерли: последняя
		{filepath.Join(pads, "s/000000000009"), "lead", "lead"},
		{wt, "sc2go-master", "worktree"},
		{other, "git-admin", "admin"},
		{filepath.Join(home, ".cache/gotmp"), "lead", "lead"},
		{"", "lead", "lead"},
	}
	for _, c := range cases {
		if owner, why := o.Of(c.path); owner != c.owner || why != c.why {
			t.Errorf("Of(%s) = %s, %s; want %s, %s", c.path, owner, why, c.owner, c.why)
		}
	}
}

// Папки сессий не прочитались: сигнал о s/<N> уходит лиду с причиной.
func TestOwnersScratchpadsUnread(t *testing.T) {
	o := &Owners{Lead: "lead", Scratchpads: func() (session.Scratchpads, error) { return nil, os.ErrPermission }}
	if owner, why := o.Of("/home/u/.cache/claude-tmp/claude-1000/s/000000000001"); owner != "lead" || why != "lead: "+os.ErrPermission.Error() {
		t.Errorf("Of = %s, %s", owner, why)
	}
}

func TestSpanBytes(t *testing.T) {
	// одна копия экстента дважды, часть сжатого экстента с тем же адресом, перекрытие и отдельный экстент
	s := []span{{at: 100, n: 50}, {at: 100, n: 50}, {at: 100, n: 20}, {at: 140, n: 30}, {at: 500, n: 10}}
	if got := spanBytes(s); got != 80 {
		t.Errorf("spanBytes = %d, want 80", got)
	}
}

func TestEncodedExtentFlag(t *testing.T) {
	if !encodedExtent(extentEncoded) {
		t.Fatal("FIEMAP_EXTENT_ENCODED was not recognized")
	}
	if encodedExtent(extentShared | extentLast) {
		t.Fatal("ordinary shared extent was marked encoded")
	}
}

func TestCompressedExtentMarked(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", home)
	dir := t.TempDir()
	var fs syscall.Statfs_t
	if err := syscall.Statfs(dir, &fs); err != nil {
		t.Fatal(err)
	}
	if uint64(fs.Type) != 0x9123683E { // BTRFS_SUPER_MAGIC
		t.Skipf("$HOME не на btrfs (временная папка %s, тип ФС %#x)", dir, fs.Type)
	}
	compressed := filepath.Join(dir, "compressed")
	if err := os.WriteFile(compressed, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := exec.Command("chattr", "+c", compressed).Run(); err != nil {
		if propertyErr := exec.Command("btrfs", "property", "set", compressed, "compression", "zstd").Run(); propertyErr != nil {
			t.Fatalf("не удалось включить сжатие: chattr: %v; btrfs property: %v", err, propertyErr)
		}
	}
	data := bytes.Repeat([]byte("aguard-compressible-data-"), 1<<18)
	if err := os.WriteFile(compressed, data, 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(compressed, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Sync(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	syscall.Sync()

	ordinary := filepath.Join(dir, "ordinary")
	random := make([]byte, 1<<20)
	if _, err := rand.Read(random); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ordinary, random, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		path string
		want bool
	}{{compressed, true}, {ordinary, false}} {
		u := measure(t.Context(), tc.path, map[inode]bool{}, new(fiemapBuf), true, 0, nil)
		if u.Err != nil {
			t.Fatalf("measure %s: %v", tc.path, u.Err)
		}
		if got := u.EncodedBytes > 0; got != tc.want {
			t.Errorf("%s EncodedBytes=%d, want encoded=%t", tc.path, u.EncodedBytes, tc.want)
		}
		if tc.want {
			state := State{Sizes: map[string][]Point{}}
			cfg := Default()
			state.entry(&cfg, time.Now(), tc.path, u, func(Record, time.Duration) {})
			points := state.Sizes[tc.path]
			if len(points) != 1 || points[0].EncodedBytes != u.EncodedBytes {
				t.Errorf("state point=%+v, want encoded bytes %d", points, u.EncodedBytes)
			}
		}
	}
}

func TestFormatBytes(t *testing.T) {
	if got := FormatBytes(2<<30, 1<<30); !strings.Contains(got, "без учёта сжатия") {
		t.Errorf("compressed size %q has no marker", got)
	}
	if got := FormatBytes(2<<30, 0); strings.Contains(got, "без учёта сжатия") {
		t.Errorf("ordinary size %q has an unexpected marker", got)
	}
}

// ficlone — FICLONE: _IOW(0x94, 9, int).
const ficlone = 0x40049409

// cacheTempDir — папка теста в кэше пользователя: временная папка теста бывает на tmpfs, а reflink нужен btrfs или xfs.
func cacheTempDir(t *testing.T) string {
	t.Helper()
	cache, err := os.UserCacheDir()
	if err != nil {
		t.Fatal(err)
	}
	dir, err := os.MkdirTemp(cache, "aguard-test-")
	if errors.Is(err, os.ErrNotExist) { // песочница без кэша пользователя (go test на PC через graft)
		t.Skipf("кэша пользователя нет: %v", err)
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(dir); err != nil {
			t.Error(err)
		}
	})
	return dir
}

// reflinkPair создаёт файл size байт и его reflink-копию; файловая система не умеет — пропуск теста.
func reflinkPair(t *testing.T, dir, src, dst string, size int) {
	t.Helper()
	// Случайные данные: сжатый экстент (compress=zstd) занял бы на диске меньше длины, и соседние общие участки слились бы.
	data := make([]byte, size)
	if _, err := rand.Read(data); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, src)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	in, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	out, err := os.Create(filepath.Join(dir, dst))
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	if _, _, e := syscall.Syscall(syscall.SYS_IOCTL, out.Fd(), ficlone, in.Fd()); e != 0 {
		t.Skipf("reflink не поддержан: %v", e)
	}
	for _, f := range []*os.File{in, out} { // экстенты получают адрес только после записи на диск
		if err := f.Sync(); err != nil {
			t.Fatal(err)
		}
	}
}

// TestMeasureFiemapMin — ниже порога файл считается по st_blocks: reflink мелкого считается дважды, FIEMAP на него
// не зовётся; от порога reflink по-прежнему один раз. Тикет self-io-reads, выбор лида 05.11.
func TestMeasureFiemapMin(t *testing.T) {
	dir := cacheTempDir(t)
	const small, big = 16 << 10, 1 << 20
	reflinkPair(t, dir, "small-a", "small-b", small)
	reflinkPair(t, dir, "big-a", "big-b", big)
	exact := measure(t.Context(), dir, map[inode]bool{}, new(fiemapBuf), true, 0, nil)
	cut := measure(t.Context(), dir, map[inode]bool{}, new(fiemapBuf), true, 64<<10, nil)
	if exact.Fiemaps != 4 || cut.Fiemaps != 2 {
		t.Errorf("вызовов FIEMAP: без порога %d, с порогом %d", exact.Fiemaps, cut.Fiemaps)
	}
	if got := cut.Bytes - exact.Bytes; got != small {
		t.Errorf("порог прибавил %d байт, а должен reflink мелкого файла %d", got, small)
	}
	byDay := func(fiemapMin int64) int64 {
		days, err := ByDay(t.Context(), dir, true, fiemapMin)
		if err != nil {
			t.Fatal(err)
		}
		var sum int64
		for _, n := range days {
			sum += n.Bytes
		}
		return sum
	}
	if got := byDay(64<<10) - byDay(0); got != small {
		t.Errorf("ByDay: порог прибавил %d байт, а должен %d", got, small)
	}
	// Файл ровно на пороге — ещё по экстентам.
	if at := measure(t.Context(), dir, map[inode]bool{}, new(fiemapBuf), true, small, nil); at.Bytes != exact.Bytes {
		t.Errorf("файл на пороге: %d, по экстентам %d", at.Bytes, exact.Bytes)
	}
}

func TestByDayHardlinks(t *testing.T) {
	dir := t.TempDir()
	linked := filepath.Join(dir, "linked")
	if err := os.WriteFile(linked, []byte("hardlink data"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(linked, filepath.Join(dir, "hardlink")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "separate"), []byte("separate data"), 0o600); err != nil {
		t.Fatal(err)
	}
	var linkedStat, separateStat syscall.Stat_t
	if err := syscall.Stat(linked, &linkedStat); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Stat(filepath.Join(dir, "separate"), &separateStat); err != nil {
		t.Fatal(err)
	}
	if linkedStat.Dev == separateStat.Dev && linkedStat.Ino == separateStat.Ino {
		t.Fatal("отдельный файл неожиданно имеет тот же inode")
	}
	want := (linkedStat.Blocks + separateStat.Blocks) * 512

	byDay, err := ByDay(t.Context(), dir, false, 0)
	if err != nil {
		t.Fatal(err)
	}
	var got int64
	for _, n := range byDay {
		got += n.Bytes
	}
	if got != want {
		t.Errorf("ByDay насчитал %d байт, ожидалось по двум inode %d", got, want)
	}
	if got := measure(t.Context(), dir, map[inode]bool{}, new(fiemapBuf), false, 0, nil).Bytes; got != want {
		t.Errorf("measure насчитал %d байт, ожидалось по двум inode %d", got, want)
	}
}

func TestValidateFiemapMin(t *testing.T) {
	c := testConfig(t, t.TempDir())
	c.FiemapMin = -1
	if err := c.Validate(t.TempDir()); err == nil {
		t.Error("отрицательный fiemap_min принят")
	}
}

// TestMeasureReflink — reflink-копия файла внутри записи не удваивает место.
func TestMeasureReflink(t *testing.T) {
	dir := cacheTempDir(t)
	reflinkPair(t, dir, "a", "b", 1<<20)
	exact := measure(t.Context(), dir, map[inode]bool{}, new(fiemapBuf), true, 0, nil)
	blocks := measure(t.Context(), dir, map[inode]bool{}, new(fiemapBuf), false, 0, nil)
	if exact.Files != 3 || blocks.Bytes < 2<<20 || exact.Bytes >= 3<<19 {
		t.Errorf("по экстентам %d, по блокам %d, файлов %d", exact.Bytes, blocks.Bytes, exact.Files)
	}
}

// Остановка демона обрывает обход: отменённый ctx — ни одной записи и ошибка обхода, а не полный замер.
func TestMeasureCanceled(t *testing.T) {
	dir := t.TempDir()
	for _, n := range []string{"a", "b"} {
		if err := os.WriteFile(filepath.Join(dir, n), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if got := testConfig(t, dir).MeasureAll(ctx, []string{dir}, nil); len(got) != 0 {
		t.Errorf("отменённый замер: %v", got)
	}
	if u := measure(ctx, dir, map[inode]bool{}, new(fiemapBuf), true, 0, nil); !errors.Is(u.Err, context.Canceled) || u.Files != 0 {
		t.Errorf("обход после отмены: %+v", u)
	}
}

// TestFreeTold — ниже free_min письмо сразу, дальше раз в сутки; не дошло — повтор через час;
// место поднялось — следующее падение снова сразу; отметки переживают перезапуск (файл).
func TestFreeTold(t *testing.T) {
	c := Default()
	c.FreeMin = 150 << 30
	at := time.Date(2026, 10, 31, 12, 0, 0, 0, time.UTC)
	low, high := int64(140<<30), int64(160<<30)
	path := filepath.Join(t.TempDir(), "free.json")
	steps := []struct {
		after time.Duration
		free  int64
		want  bool
		sent  bool
	}{
		{0, high, false, false},
		{time.Hour, low, true, false},
		{90 * time.Minute, low, false, false},
		{2 * time.Hour, low, true, true},
		{25 * time.Hour, low, false, false},
		{26 * time.Hour, low, true, false},
		{27 * time.Hour, high, false, false},
		{28 * time.Hour, low, true, true},
		// у порога: чуть выше free_min, но ниже запаса — отметки целы, новое падение в пределах суток письма не даёт
		{29 * time.Hour, 151 << 30, false, false},
		{30 * time.Hour, 149 << 30, false, false},
		{31 * time.Hour, 154 << 30, false, false},
		{32 * time.Hour, 149 << 30, false, false},
		// один замер выше запаса запускает окно, но не снимает отметку
		{33 * time.Hour, 155 << 30, false, false},
		{34 * time.Hour, 149 << 30, false, false},
		// после нового непрерывного подъёма (замеры не реже freeRearmGap) отметка снимается лишь по истечении двух часов
		{35 * time.Hour, 155 << 30, false, false},
		{35*time.Hour + 25*time.Minute, 155 << 30, false, false},
		{35*time.Hour + 50*time.Minute, 155 << 30, false, false},
		{36*time.Hour + 15*time.Minute, 155 << 30, false, false},
		{36*time.Hour + 40*time.Minute, 155 << 30, false, false},
		{37 * time.Hour, 155 << 30, false, false},
		{38 * time.Hour, 149 << 30, true, true},
	}
	for _, st := range steps {
		told, err := LoadFreeTold(path)
		if err != nil {
			t.Fatal(err)
		}
		now := at.Add(st.after)
		got := told.Due(&c, now, st.free)
		if got != st.want {
			t.Fatalf("через %s свободно %d ГиБ: пора=%v, ждал %v", st.after, st.free>>30, got, st.want)
		}
		if got {
			told.Mark(now, st.sent)
		}
		if err := told.Save(path); err != nil {
			t.Fatal(err)
		}
	}
}

// TestFreeToldFlapNeedsSustainedRecovery — разовый всплеск на 20 ГиБ не снимает отметку; устойчивый подъём снимает.
func TestFreeToldFlapNeedsSustainedRecovery(t *testing.T) {
	c := Default()
	c.FreeMin = 150 << 30
	base := time.Date(2026, 12, 13, 19, 7, 0, 0, time.UTC)
	path := filepath.Join(t.TempDir(), "free.json")
	told := FreeTold{}
	if !told.Due(&c, base, 140<<30) {
		t.Fatal("первое падение ниже free_min должно отправить письмо")
	}
	told.Mark(base, true)

	// +20 ГиБ (140 → 160) только на один минутный замер: после отката письмо не повторяется в пределах суток.
	if told.Due(&c, base.Add(time.Minute), 160<<30) {
		t.Fatal("высокий разовый замер не должен отправлять письмо")
	}
	if told[freeRearmSinceKey].IsZero() {
		t.Fatal("не сохранено начало отсчёта подъёма")
	}
	if told.Due(&c, base.Add(2*time.Minute), 140<<30) {
		t.Fatal("разовый подъём снял отметку: второе письмо до суток")
	}
	if !told[freeRearmSinceKey].IsZero() {
		t.Fatal("низкий замер не сбросил начало отсчёта")
	}

	start := base.Add(time.Hour)
	if told.Due(&c, start, 160<<30) {
		t.Fatal("начало устойчивого подъёма не должно отправлять письмо")
	}
	if err := told.Save(path); err != nil {
		t.Fatal(err)
	}
	told, err := LoadFreeTold(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := told[freeRearmSinceKey]; !got.Equal(start) {
		t.Fatalf("отсчёт не пережил перезапуск: %v, ждали %v", got, start)
	}
	// Замеры подъёма — каждые 10 минут (промежуток меньше freeRearmGap; у живого демона — около минуты).
	for at := start.Add(10 * time.Minute); at.Before(start.Add(freeRearmWindow - time.Minute)); at = at.Add(10 * time.Minute) {
		if told.Due(&c, at, 160<<30) {
			t.Fatalf("письмо на подъёме в %v", at)
		}
	}
	if told.Due(&c, start.Add(freeRearmWindow-time.Minute), 160<<30) {
		t.Fatal("отметка снята раньше окна")
	}
	if _, marked := told[lowFreeToldKey]; !marked {
		t.Fatal("отметка снята до полного окна устойчивого подъёма")
	}
	if told.Due(&c, start.Add(freeRearmWindow), 160<<30) {
		t.Fatal("после полного устойчивого подъёма отметка не снялась")
	}
	if !told.Due(&c, start.Add(freeRearmWindow+time.Minute), 140<<30) {
		t.Fatal("после устойчивого подъёма новое падение не разрешило письмо сразу")
	}
}

// TestFreeToldSingleSpikeDoesNotRearm captures the regression without depending on the recovery-window internals.
func TestFreeToldSingleSpikeDoesNotRearm(t *testing.T) {
	c := Default()
	c.FreeMin = 150 << 30
	now := time.Date(2026, 12, 13, 19, 7, 0, 0, time.UTC)
	told := FreeTold{}
	told.Mark(now, true)
	if told.Due(&c, now.Add(time.Minute), 160<<30) {
		t.Fatal("подъём не отправляет письмо")
	}
	if told.Due(&c, now.Add(2*time.Minute), 140<<30) {
		t.Fatal("один высокий замер снял отметку: повторное письмо раньше суток")
	}
}

func TestFreeToldLegacyMarksUseLatest(t *testing.T) {
	path := filepath.Join(t.TempDir(), "free.json")
	early := time.Date(2026, 10, 31, 12, 0, 0, 0, time.UTC)
	late := early.Add(24 * time.Hour)
	data := fmt.Sprintf(`{"lead":%q,"git-admin":%q}`, early.Format(time.RFC3339Nano), late.Format(time.RFC3339Nano))
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	told, err := LoadFreeTold(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(told) != 1 || !told[lowFreeToldKey].Equal(late) || told.Pending(late.Add(-time.Second)) {
		t.Fatalf("старые отметки не сведены к поздней: %v", told)
	}
	if err := told.Save(path); err != nil {
		t.Fatal(err)
	}
	var saved map[string]time.Time
	b, err := os.ReadFile(path)
	if err != nil || json.Unmarshal(b, &saved) != nil || len(saved) != 1 || !saved[lowFreeToldKey].Equal(late) {
		t.Fatalf("сохранённые отметки: %s; %v", b, err)
	}
}

func TestFreeToldLegacyFileKeepsRecoveryStart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "free.json")
	mark := time.Date(2026, 10, 31, 12, 0, 0, 0, time.UTC)
	since := mark.Add(2 * time.Hour)
	data := fmt.Sprintf(`{"lead":%q,"git-admin":%q,%q:%q}`, mark.Format(time.RFC3339Nano),
		mark.Add(time.Hour).Format(time.RFC3339Nano), freeRearmSinceKey, since.Format(time.RFC3339Nano))
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	told, err := LoadFreeTold(path)
	if err != nil {
		t.Fatal(err)
	}
	if !told[lowFreeToldKey].Equal(mark.Add(time.Hour)) || !told[freeRearmSinceKey].Equal(since) {
		t.Fatalf("normalize потерял старую отметку или новый отсчёт: %v", told)
	}
}

func TestLowFreeMessage(t *testing.T) {
	c := Default()
	c.FreeMin = 150 << 30
	home := t.TempDir()
	paths := []string{
		filepath.Join(home, ".cache/go-build"),
		filepath.Join(home, ".cache/glint"),
		filepath.Join(home, ".local/state/x"),
		filepath.Join(home, ".cache/small"),
	}
	for _, path := range paths {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	s := &State{Sizes: map[string][]Point{
		paths[0]: {{Bytes: 300 << 30}}, paths[1]: {{Bytes: 5 << 30}},
		paths[2]: {{Bytes: 1 << 30}}, paths[3]: {{Bytes: 1 << 20}},
	}}
	msg := s.LowFreeMessage(&c, 140<<30, 0, home, "/home")
	for _, want := range []string{"свободно 140", "порога 150", "~/.cache/go-build 300", "~/.cache/glint 5", "~/.local/state/x 1"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("в письме нет %q: %s", want, msg)
		}
	}
	if strings.Contains(msg, "small") {
		t.Fatalf("в письме больше трёх записей: %s", msg)
	}
	s.LastWalk = time.Now()
	for used, want := range map[int64]bool{0: false, 330 << 30: false, 900 << 30: true} { // обход видит 306 ГБ
		msg := s.LowFreeMessage(&c, 140<<30, used, home, "/home")
		if got := strings.Contains(msg, "обход видит 306 ГБ из занятых 900 ГБ"); got != want || !want && strings.Contains(msg, "обход видит") {
			t.Fatalf("занято %d: %s", used, msg)
		}
	}
	if msg := (&State{}).LowFreeMessage(&c, 140<<30, 900<<30, home, "/home"); !strings.Contains(msg, "обхода записей ещё не было") || strings.Contains(msg, "обход видит") {
		t.Fatalf("письмо без обхода: %s", msg)
	}
}

// Занятое — не весь диск; диск без замера — ошибка, а не число.
func TestUsedIsNotWholeDisk(t *testing.T) {
	dir := t.TempDir()
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		t.Fatal(err)
	}
	if used, err := Used(dir); err != nil || used < 0 || used >= int64(st.Blocks)*st.Bsize {
		t.Errorf("занято %d из %d, %v", used, int64(st.Blocks)*st.Bsize, err)
	}
	if used, err := Used(filepath.Join(dir, "gone")); err == nil || used != 0 {
		t.Errorf("диска нет: %d, %v", used, err)
	}
}

// TestLowFreeMessageNearMin — у порога числа в письме различимы (01.12: «150 ГБ — меньше порога 150 ГБ»), а список
// записей назван временем обхода.
func TestLowFreeMessageNearMin(t *testing.T) {
	c := Default()
	c.FreeMin = 150 << 30
	home := t.TempDir()
	path := filepath.Join(home, "big")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	walked := time.Date(2026, 12, 1, 15, 40, 0, 0, time.Local)
	s := &State{Sizes: map[string][]Point{path: {{At: walked, Bytes: 79 << 30}}}}
	cases := []struct {
		free int64
		want string
	}{
		{150<<30 - 40<<20, "свободно 149.96 ГБ — меньше порога 150.00 ГБ"},
		{150<<30 - 1, "свободно 149.99 ГБ — меньше порога 150.00 ГБ"},
		{140 << 30, "свободно 140 ГБ — меньше порога 150 ГБ"},
	}
	for _, tc := range cases {
		if msg := s.LowFreeMessage(&c, tc.free, 0, home, "/home"); !strings.Contains(msg, tc.want) || !strings.Contains(msg, "по обходу 01.12 15:40: ~/big 79 ГБ") ||
			!strings.Contains(msg, "выше порога с запасом 5.0 ГБ непрерывно 2 ч") {
			t.Errorf("свободно %d Б: ждал %q, время обхода и запас: %s", tc.free, tc.want, msg)
		}
	}
}

// TestFreePair — у порога любой величины свободное и порог в письме записаны одинаково и различаются (ревью
// disk-free-flap: 150000M, 100M, 10G, 1T).
func TestFreePair(t *testing.T) {
	for _, limit := range []int64{150 << 30, 150000 << 20, 100 << 20, 10 << 30, 1 << 40} {
		for _, gap := range []int64{1 << 10, 1 << 20, 40 << 20, limit / 100} {
			if gap >= limit/50 {
				continue // вдали от порога — HumanBytes, проверено ниже
			}
			f, l := freePair(limit-gap, limit)
			if f == l || !strings.HasSuffix(f, " ГБ") || !strings.HasSuffix(l, " ГБ") || decimals(f) != decimals(l) {
				t.Errorf("порог %d Б, свободно на %d Б меньше: %q — %q", limit, gap, f, l)
			}
			if fv, lv := parseGB(t, f), parseGB(t, l); fv >= lv {
				t.Errorf("порог %d Б, свободно на %d Б меньше: %q не меньше %q", limit, gap, f, l)
			}
		}
	}
	if f, l := freePair(140<<30, 150<<30); f != "140 ГБ" || l != "150 ГБ" {
		t.Errorf("вдали от порога: %q — %q", f, l)
	}
}

// decimals — знаков после точки в «149.96 ГБ».
func decimals(s string) int {
	s = strings.TrimSuffix(s, " ГБ")
	if i := strings.IndexByte(s, 0x2e); i >= 0 {
		return len(s) - i - 1
	}
	return 0
}

func parseGB(t *testing.T, s string) float64 {
	t.Helper()
	v, err := strconv.ParseFloat(strings.TrimSuffix(s, " ГБ"), 64)
	if err != nil {
		t.Fatalf("%q: %v", s, err)
	}
	return v
}

func TestLowFreeMessageSkipsRemovedEntries(t *testing.T) {
	c := Default()
	home := t.TempDir()
	paths := []string{
		filepath.Join(home, "largest"),
		filepath.Join(home, "next"),
		filepath.Join(home, "third"),
		filepath.Join(home, "fourth"),
	}
	s := &State{Sizes: make(map[string][]Point, len(paths))}
	for i, path := range paths {
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		s.Sizes[path] = []Point{{Bytes: int64(4-i) << 30}}
	}
	if err := os.Remove(paths[0]); err != nil {
		t.Fatal(err)
	}

	msg := s.LowFreeMessage(&c, 100<<30, 0, home, "/home")
	if strings.Contains(msg, "largest") {
		t.Fatalf("удалённая запись попала в письмо: %s", msg)
	}
	for _, want := range []string{"~/next 3", "~/third 2", "~/fourth 1"} {
		if !strings.Contains(msg, want) {
			t.Errorf("в письме нет %q: %s", want, msg)
		}
	}
}

// Обход спрашивает о занятой машине каждые 1024 файла: 2100 файлов — два вызова.
func TestMeasureYield(t *testing.T) {
	dir := t.TempDir()
	for i := range 2100 {
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("f%d", i)), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	calls := 0
	u := testConfig(t, dir).MeasureAll(t.Context(), []string{dir}, func() { calls++ })[dir]
	if u.Files < 2100 || calls != 2 {
		t.Fatalf("файлов %d, пауз спрошено %d", u.Files, calls)
	}
	// записи мельче yieldEvery: счёт — на весь обход (3 записи по 700 файлов с папкой — 2103 — 2 вызова)
	root := t.TempDir()
	entries := make([]string, 3)
	for i := range entries {
		entries[i] = filepath.Join(root, fmt.Sprintf("e%d", i))
		if err := os.Mkdir(entries[i], 0o700); err != nil {
			t.Fatal(err)
		}
		for j := range 700 {
			if err := os.WriteFile(filepath.Join(entries[i], fmt.Sprintf("f%d", j)), nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	calls = 0
	testConfig(t, root).MeasureAll(t.Context(), entries, func() { calls++ })
	if calls != 2 {
		t.Fatalf("мелкие записи: пауз спрошено %d", calls)
	}
}

// При обходе раз в сутки прошлый замер старше 24 часов, но база роста — он: иначе база — сам текущий замер, и рост не виден.
func TestPassGrewOnDailyWalk(t *testing.T) {
	home := "/home/u"
	c := testConfig(t, home)
	c.Walk, c.WalkMax = policy.Duration(24*time.Hour), policy.Duration(24*time.Hour)
	farm := home + "/.cache/farm-hard"
	list := func() ([]string, error) { return []string{farm}, nil }
	owner := func(string) (string, string) { return "x", "test" }
	t0 := time.Date(2026, 10, 25, 4, 9, 0, 0, time.UTC)
	sizes := map[string]int64{farm: gb}
	s := &State{Sizes: map[string][]Point{}, Told: map[string]time.Time{}}
	if recs, _, err := s.Pass(c, t0, map[string]int64{"/home": 300 * gb}, nil, list, fakeMeasure(sizes, t0), owner); err != nil || len(recs) != 0 {
		t.Fatalf("первый обход: %+v, %v", recs, err)
	}
	// обход на минуту позже суток: рост с прошлого обхода
	sizes[farm] = 7 * gb
	at := t0.Add(24*time.Hour + time.Minute)
	recs, _, err := s.Pass(c, at, map[string]int64{"/home": 300 * gb}, nil, list, fakeMeasure(sizes, at), owner)
	if err != nil || len(recs) != 1 || recs[0].Kind != KindGrew || recs[0].Delta != 6*gb || !recs[0].Since.Equal(t0) {
		t.Fatalf("рост за сутки: %+v, %v", recs, err)
	}
	// обход задержан дольше history (машина спала): база — всё тот же прошлый обход, срок виден в Since
	sizes[farm] = 13 * gb
	late := at.Add(30 * time.Hour)
	recs, _, err = s.Pass(c, late, map[string]int64{"/home": 300 * gb}, nil, list, fakeMeasure(sizes, late), owner)
	if err != nil || len(recs) != 1 || recs[0].Kind != KindGrew || recs[0].Delta != 6*gb || !recs[0].Since.Equal(at) {
		t.Fatalf("рост после задержки: %+v, %v", recs, err)
	}
	// ровно сутки спустя: повтор не глотается
	sizes[farm] = 19 * gb
	day := late.Add(24 * time.Hour)
	recs, _, err = s.Pass(c, day, map[string]int64{"/home": 300 * gb}, nil, list, fakeMeasure(sizes, day), owner)
	if err != nil || len(recs) != 1 || recs[0].Kind != KindGrew || recs[0].Delta != 6*gb || !recs[0].Since.Equal(late) {
		t.Fatalf("повтор через сутки: %+v, %v", recs, err)
	}
	// новая запись: прошлого замера нет, роста нет
	s.Sizes = map[string][]Point{}
	sizes[farm] = 20 * gb
	s.Told = map[string]time.Time{}
	last := day.Add(25 * time.Hour)
	if recs, _, err := s.Pass(c, last, map[string]int64{"/home": 300 * gb}, nil, list, fakeMeasure(sizes, last), owner); err != nil || len(recs) != 0 {
		t.Fatalf("новая запись: %+v, %v", recs, err)
	}
}

// При обходе раз в час база — самый ранний замер за сутки, а окно сдвигается: рост копится от него, а не от прошлого обхода.
func TestPassGrewHourlyWalkWindow(t *testing.T) {
	home := "/home/u"
	c := testConfig(t, home)
	farm := home + "/.cache/farm-hard"
	list := func() ([]string, error) { return []string{farm}, nil }
	owner := func(string) (string, string) { return "x", "test" }
	t0 := time.Date(2026, 10, 25, 4, 0, 0, 0, time.UTC)
	s := &State{Sizes: map[string][]Point{}, Told: map[string]time.Time{}}
	var grew []Record
	for h := range 30 { // запись растёт на 1 ГБ в час, свободное тает на 3 ГБ в час: обход идёт каждый час
		at := t0.Add(time.Duration(h) * time.Hour)
		sizes := map[string]int64{farm: int64(h) * gb}
		recs, _, err := s.Pass(c, at, map[string]int64{"/home": 300*gb - int64(h)*3*gb}, nil, list, fakeMeasure(sizes, at), owner)
		if err != nil {
			t.Fatal(err)
		}
		grew = append(grew, recs...)
	}
	if len(grew) != 2 {
		t.Fatalf("сигналы роста: %+v", grew)
	}
	// первый — на пятом часу от начала; повтор — через сутки, база уже сдвинулась на сутки назад от него
	first, second := grew[0], grew[1]
	if first.Kind != KindGrew || first.Delta != 5*gb || !first.Since.Equal(t0) || !first.At.Equal(t0.Add(5*time.Hour)) {
		t.Fatalf("первый: %+v", first)
	}
	if second.Kind != KindGrew || second.Delta != 24*gb || !second.Since.Equal(t0.Add(5*time.Hour)) || !second.At.Equal(t0.Add(29*time.Hour)) {
		t.Fatalf("повтор: %+v", second)
	}
}

func TestDefaultExpandsTrackPaths(t *testing.T) {
	home := t.TempDir()
	c := Default()
	if err := c.Validate(home); err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(home, ".local/state/aguard/track-home/state.json")
	if c.Track[1] != want {
		t.Fatalf("persistent track path = %q, want %q", c.Track[1], want)
	}
}

// Корни по умолчанию видят кэш модулей Go, транскрипты и данные программ; это не остатки. ClickHouse — одна запись: снимок
// в shadow делит файлы со store, и порознь их размеры зависят от порядка обхода.
func TestDefaultRootsCoverLastingData(t *testing.T) {
	home := t.TempDir()
	c := Default()
	if err := c.Validate(home); err != nil {
		t.Fatal(err)
	}
	want := []string{filepath.Join(home, ".claude/projects/-x"), filepath.Join(home, ".local/share/clickhouse"), filepath.Join(home, "go/pkg/mod")}
	for _, d := range append([]string{filepath.Join(want[1], "shadow"), filepath.Join(want[1], "store")}, want...) {
		mkdir(t, d)
	}
	got, err := c.Entries()
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range want {
		if !slices.Contains(got, path) || !c.IsLasting(path) {
			t.Errorf("%s: в записях %v, долгоживущая %v", path, slices.Contains(got, path), c.IsLasting(path))
		}
	}
	if slices.Contains(got, filepath.Join(want[1], "shadow")) {
		t.Errorf("ClickHouse разбит на части: %v", got)
	}
}

// TestEntriesHeldBoundary — запись, которая держит контейнер на любой глубине, не мерится; соседи с тем же началом
// имени («a-b», «ab» рядом с «a») — отдельные записи.
func TestEntriesHeldBoundary(t *testing.T) {
	home := t.TempDir()
	c := Default()
	c.Roots = []string{"~/.cache"}
	c.Containers = []string{"~/.cache/a/b/*"}
	if err := c.Validate(home); err != nil {
		t.Fatal(err)
	}
	cache := filepath.Join(home, ".cache")
	for _, d := range []string{"a/b/x/s1", "a-b", "ab", "a/c"} {
		mkdir(t, filepath.Join(cache, d))
	}
	got, err := c.Entries()
	if err != nil {
		t.Fatal(err)
	}
	want := []string{filepath.Join(cache, "a-b"), filepath.Join(cache, "a/b/x/s1"), filepath.Join(cache, "ab")}
	if !slices.Equal(got, want) {
		t.Errorf("Entries = %v, want %v", got, want)
	}
}

// Промежуток без замеров дольше freeRearmGap (простой демона) не засчитывается в подъём: отсчёт заново (ревью 1214-1337).
func TestFreeToldRearmGapRestartsCount(t *testing.T) {
	c := Default()
	c.FreeMin = 150 << 30
	base := time.Date(2026, 12, 13, 19, 7, 0, 0, time.UTC)
	told := FreeTold{}
	told.Mark(base, true)
	told.Due(&c, base.Add(time.Minute), 160<<30)
	after := base.Add(time.Minute + 3*time.Hour)
	if told.Due(&c, after, 160<<30) {
		t.Fatal("подъём не отправляет письмо")
	}
	if _, marked := told[lowFreeToldKey]; !marked {
		t.Fatal("два высоких замера через 3 ч простоя сняли отметку")
	}
	if !told[freeRearmSinceKey].Equal(after) {
		t.Fatalf("отсчёт не начат заново после простоя: %v", told[freeRearmSinceKey])
	}
	if told.Due(&c, after.Add(time.Minute), 140<<30) {
		t.Fatal("после простоя и падения — второе письмо до суток")
	}
}

// Отсчёт подъёма без отметки письма — устаревший: нормализация и Due его убирают, всплеск после нового письма отметку
// не снимает (ревью 1214-1337).
func TestFreeToldStaleRearmWithoutMarkDropped(t *testing.T) {
	c := Default()
	c.FreeMin = 150 << 30
	base := time.Date(2026, 12, 13, 19, 7, 0, 0, time.UTC)
	path := filepath.Join(t.TempDir(), "free.json")
	stale := `{"` + freeRearmSinceKey + `":"` + base.Add(-5*time.Hour).Format(time.RFC3339) + `","` + freeRearmLastKey + `":"` +
		base.Add(-time.Minute).Format(time.RFC3339) + `"}`
	if err := os.WriteFile(path, []byte(stale), 0o600); err != nil {
		t.Fatal(err)
	}
	told, err := LoadFreeTold(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(told) != 0 {
		t.Fatalf("устаревший отсчёт без отметки пережил чтение: %v", told)
	}
	if !told.Due(&c, base, 140<<30) {
		t.Fatal("первое письмо")
	}
	told.Mark(base, true)
	told.Due(&c, base.Add(time.Minute), 160<<30)
	if told.Due(&c, base.Add(2*time.Minute), 140<<30) {
		t.Fatal("всплеск после письма снял отметку: два письма за две минуты")
	}
}
