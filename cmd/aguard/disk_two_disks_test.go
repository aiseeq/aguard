package main

import (
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/config"
	"github.com/aiseeq/aguard/internal/disk"
	"github.com/aiseeq/aguard/internal/policy"
	"golang.org/x/sys/unix"
)

const gib = int64(1) << 30

// twoDisks — проходы диска, где папка записей лежит на /mnt/agents: устройство настоящее, свободное место подставное.
type twoDisks struct {
	t     *testing.T
	a     *app
	cfg   config.Config
	root  string
	log   func() string
	free  map[string]int64
	fails []diskFreeFailure
}

func newTwoDisks(t *testing.T) *twoDisks {
	t.Helper()
	a, logged := diskRouteApp(t)
	r := &twoDisks{t: t, a: a, cfg: config.Default(a.home), root: filepath.Join(a.home, "agents"), log: logged.String,
		free: map[string]int64{"/home": 100 * gib, "/mnt/agents": 90 * gib}}
	if err := os.MkdirAll(r.root, 0o700); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(r.root)
	if err != nil {
		t.Fatal(err)
	}
	dev := info.Sys().(*syscall.Stat_t).Dev
	a.diskPoints = func(string, []string) (diskMeasurements, error) {
		return diskMeasurements{FreeByDisk: maps.Clone(r.free), DiskByDev: map[uint64]string{dev: "/mnt/agents"}, Failures: r.fails}, nil
	}
	d := &r.cfg.Disk
	d.Roots, d.Containers, d.Track, d.Traces = []string{r.root}, nil, nil, nil
	d.Lead, d.FreeTell, d.Mode, d.FreeMode, d.TraceMode = "lead", nil, disk.ModeAlert, disk.FreeAlert, disk.ModeLog
	d.FreeMin, d.Fast, d.Grow, d.TraceMin = policy.Size(150*gib), policy.Size(1<<20), policy.Size(1<<20), 1
	return r
}

func (r *twoDisks) write(name string, size int) string {
	r.t.Helper()
	path := filepath.Join(r.root, name, "f")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		r.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(strings.Repeat("x", size)), 0o600); err != nil {
		r.t.Fatal(err)
	}
	return filepath.Dir(path)
}

func (r *twoDisks) round() {
	r.t.Helper()
	if err := r.a.diskRound(r.t.Context(), &r.cfg); err != nil {
		r.t.Fatal(err)
	}
}

func (r *twoDisks) records() map[string][]disk.Record {
	r.t.Helper()
	out := map[string][]disk.Record{}
	if _, err := disk.NewStore(r.a.dir("disk")).Read(time.Time{}, func(rec *disk.Record) { out[rec.Kind] = append(out[rec.Kind], *rec) }); err != nil {
		r.t.Fatal(err)
	}
	return out
}

// letters — сколько писем: ждёт n и проверяет, что лишних нет.
func letters(t *testing.T, ch <-chan string, n int) []string {
	t.Helper()
	var out []string
	for range n {
		out = append(out, letter(t, ch, "лиду"))
	}
	noLetter(t, ch, "лиду")
	return out
}

func only(t *testing.T, list []string, part string) string {
	t.Helper()
	var found []string
	for _, m := range list {
		if strings.Contains(m, part) {
			found = append(found, m)
		}
	}
	if len(found) != 1 {
		t.Fatalf("писем с «%s» %d, want 1:\n%s", part, len(found), strings.Join(list, "\n"))
	}
	return found[0]
}

// Полный проход: запись на /mnt/agents выросла, место убыло на обоих дисках. Виновник назван только своему диску, в письмах
// и журнале видно, о каком диске речь.
func TestDiskRoundNamesDiskOfEachSignal(t *testing.T) {
	r := newTwoDisks(t)
	got := liveNamed(t, r.a, "lead")
	path := r.write("cache", 4<<20)
	now := time.Now()
	st := &disk.State{LastWalk: now.Add(-time.Hour), LastWalkFree: 110 * gib,
		Free:     []disk.Point{{At: now.Add(-5 * time.Minute), Bytes: 110 * gib}},
		DiskFree: map[string]disk.FreeState{"/mnt/agents": {Series: []disk.Point{{At: now.Add(-6 * time.Minute), Bytes: 95 * gib}}, LastWalkFree: 95 * gib}},
		Sizes:    map[string][]disk.Point{path: {{At: now.Add(-time.Hour), Bytes: 1}}}}
	if err := st.Save(filepath.Join(r.a.dir("disk"), "state.json")); err != nil {
		t.Fatal(err)
	}
	if err := (&disk.FreeTold{}).Save(filepath.Join(r.a.dir("disk"), "fs-mnt-agents-free.json")); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"forecast.json", "fs-mnt-agents-forecast.json"} { // прогноз был и пропал — строка о смене
		if err := (&disk.ForecastState{Last: "9"}).Save(filepath.Join(r.a.dir("disk"), name)); err != nil {
			t.Fatal(err)
		}
	}
	r.fails = []diskFreeFailure{{Name: "/mnt/gone", Err: errors.New("точка не подключена")}}
	r.a.diskUsedAt = func(path string) (int64, error) {
		return map[string]int64{r.a.home: 300 * gib, "/mnt/agents": 870 * gib}[path], nil
	}
	r.round()

	list := letters(t, got["lead"], 4)
	low := func(name string) string { return only(t, list, "на "+name+" свободно") }
	if m := low("/home"); strings.Contains(m, "agents/cache") || !strings.Contains(m, "записей наблюдения на этом диске нет") || !strings.Contains(m, "из занятых 300 ГБ") {
		t.Errorf("письмо о месте на /home: %s", m)
	}
	if m := low("/mnt/agents"); !strings.Contains(m, "agents/cache") || !strings.Contains(m, "из занятых 870 ГБ") {
		t.Errorf("письмо о месте на /mnt/agents не назвало запись: %s", m)
	}
	recs := r.records()
	fast := map[string]string{}
	for _, rec := range recs[disk.KindFast] {
		fast[rec.Disk] = rec.Path
	}
	if want := map[string]string{"/home": "", "/mnt/agents": path}; !maps.Equal(fast, want) {
		t.Errorf("быстрая убыль %v, want %v", fast, want)
	}
	if n := len(recs[disk.KindGrew]); n != 1 || recs[disk.KindGrew][0].Disk != "/mnt/agents" {
		t.Errorf("рост записан не своему диску: %+v", recs[disk.KindGrew])
	}
	var forecast []string
	for _, rec := range recs[disk.KindForecast] {
		forecast = append(forecast, rec.Disk)
	}
	slices.Sort(forecast)
	if !slices.Equal(forecast, []string{"/home", "/mnt/agents"}) {
		t.Errorf("прогноз по дискам %v", forecast)
	}
	for _, want := range []string{"свободное место на /home убыло", "свободное место на /mnt/gone", "/mnt/agents: "} {
		if !strings.Contains(r.log(), want) {
			t.Errorf("в журнале нет «%s»:\n%s", want, r.log())
		}
	}
}

// Письмо прогноза называет диск, на котором место кончается.
func TestDiskForecastLetterNamesDisk(t *testing.T) {
	r := newTwoDisks(t)
	got := liveNamed(t, r.a, "lead")
	d := &r.cfg.Disk
	d.FreeMode, d.FreeMin = disk.FreeOff, policy.Size(60*gib)
	now := time.Now()
	series := []disk.Point{{At: now.Add(-d.ForecastRecent.D() - time.Hour), Bytes: 190 * gib}}
	if err := (&disk.ForecastState{Series: series}).Save(filepath.Join(r.a.dir("disk"), "fs-mnt-agents-forecast.json")); err != nil {
		t.Fatal(err)
	}
	m, err := r.a.measureDisks(d)
	if err != nil {
		t.Fatal(err)
	}
	r.a.diskFilesystemSignals(&r.cfg, &disk.State{}, now, m)
	if text := letters(t, got["lead"], 1)[0]; !strings.Contains(text, "/mnt/agents") {
		t.Fatalf("письмо прогноза не назвало диск: %s", text)
	}
}

// Находка по классу следов и исчезнувший след остаются в журнале и при двух дисках.
func TestDiskRoundKeepsTraceRecordsWithTwoDisks(t *testing.T) {
	r := newTwoDisks(t)
	liveNamed(t, r.a, "lead")
	r.cfg.Disk.FreeMode, r.cfg.Disk.Mode = disk.FreeOff, disk.ModeLog
	r.cfg.Disk.Traces = []disk.TraceClass{{Dir: r.root, Kind: "неудача", What: "сверка", Owner: "x-master"}}
	path := r.write("run-1", 1<<20)
	r.round()
	recs := r.records()
	if len(recs[disk.KindFinding]) != 1 || len(recs[disk.KindTrace]) != 1 {
		t.Fatalf("находок %d, следов %d, want по одному\n%s", len(recs[disk.KindFinding]), len(recs[disk.KindTrace]), r.log())
	}
	if err := os.RemoveAll(path); err != nil {
		t.Fatal(err)
	}
	r.a.diskState.LastWalk = time.Now().Add(-r.cfg.Disk.WalkMax.D() - time.Hour)
	r.round()
	if gone := r.records()[disk.KindTraceGone]; len(gone) != 1 || gone[0].Path != path {
		t.Fatalf("исчезнувший след: %+v\n%s", gone, r.log())
	}
}

// Отключённый на время обхода диск выглядит пустым: его следы не исчезают и после возвращения не заводятся снова.
func TestDiskRoundUnpluggedDiskKeepsTraces(t *testing.T) {
	r := newTwoDisks(t)
	liveNamed(t, r.a, "lead")
	r.cfg.Disk.FreeMode, r.cfg.Disk.Mode = disk.FreeOff, disk.ModeLog
	r.cfg.Disk.Traces = []disk.TraceClass{{Dir: r.root, Kind: "неудача", What: "сверка", Owner: "x-master"}}
	path := r.write("run-1", 1<<20)
	points, unplugged := r.a.diskPoints, false
	r.a.diskPoints = func(home string, disks []string) (diskMeasurements, error) {
		m, err := points(home, disks)
		if unplugged {
			delete(m.FreeByDisk, "/mnt/agents")
			m.Failures = []diskFreeFailure{{Name: "/mnt/agents", Err: errors.New("точка не подключена")}}
		}
		return m, err
	}
	walk := func() map[string][]disk.Record {
		if r.a.diskState != nil {
			r.a.diskState.LastWalk = time.Now().Add(-r.cfg.Disk.WalkMax.D() - time.Hour)
		}
		r.round()
		return r.records()
	}
	walk()
	if err := os.RemoveAll(path); err != nil {
		t.Fatal(err)
	}
	unplugged = true
	if recs := walk(); len(recs[disk.KindTraceGone]) != 0 {
		t.Fatalf("след отключённого диска исчез: %+v", recs[disk.KindTraceGone])
	}
	r.write("run-1", 1<<20)
	unplugged = false
	if recs := walk(); len(recs[disk.KindTrace]) != 1 || len(recs[disk.KindTraceGone]) != 0 {
		t.Fatalf("после возвращения диска следов %d, исчезло %d\n%s", len(recs[disk.KindTrace]), len(recs[disk.KindTraceGone]), r.log())
	}
	if err := os.RemoveAll(path); err != nil {
		t.Fatal(err)
	}
	if recs := walk(); len(recs[disk.KindTraceGone]) != 1 {
		t.Fatalf("настоящая уборка не записана: %+v\n%s", recs[disk.KindTraceGone], r.log())
	}
}

// Точку отключили, а папки её диска, примонтированные в домашние, живы: устройство помнится с прошлого замера.
func TestMeasureDisksRemembersDeviceOfFailedDisk(t *testing.T) {
	a, _ := testIOApp(t)
	devs := map[uint64]string{1: "/home", 2: "/mnt/agents"}
	var fails []diskFreeFailure
	a.diskPoints = func(string, []string) (diskMeasurements, error) {
		return diskMeasurements{FreeByDisk: map[string]int64{"/home": gib}, DiskByDev: maps.Clone(devs), Failures: fails}, nil
	}
	cfg := disk.Default()
	if _, err := a.measureDisks(&cfg); err != nil {
		t.Fatal(err)
	}
	devs = map[uint64]string{1: "/home"}
	fails = []diskFreeFailure{{Name: "/mnt/agents", Err: errors.New("точка не подключена")}}
	for range 2 { // помнится и на следующих проходах
		m, err := a.measureDisks(&cfg)
		if err != nil {
			t.Fatal(err)
		}
		if m.DiskByDev[2] != "/mnt/agents" {
			t.Fatalf("устройство отключённого диска забыто: %v", m.DiskByDev)
		}
	}
	fails = nil // диск убран из настройки
	if m, err := a.measureDisks(&cfg); err != nil || len(m.DiskByDev) != 1 {
		t.Fatalf("диск вне настройки остался: %v, %v", m.DiskByDev, err)
	}
}

// free-test показывает те же письма, что уйдут: по одному на диск ниже порога, с записями этого диска.
func TestDiskFreeTestPrintsLetterPerDisk(t *testing.T) {
	r := newTwoDisks(t)
	liveNamed(t, r.a, "lead")
	path := r.write("cache", 1)
	st := &disk.State{LastWalk: time.Now(), Sizes: map[string][]disk.Point{path: {{At: time.Now(), Bytes: gib}}}}
	if err := st.Save(filepath.Join(r.a.dir("disk"), "state.json")); err != nil {
		t.Fatal(err)
	}
	r.a.diskUsedAt = func(path string) (int64, error) {
		if path != "/mnt/agents" {
			return 0, errors.New("не замерено")
		}
		return 870 * gib, nil
	}
	var out strings.Builder
	r.a.out = &out
	if err := r.a.diskFreeTest(&r.cfg.Disk, "", ""); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(out.String(), "\n")
	if m := only(t, lines, "на /home свободно"); strings.Contains(m, "agents/cache") {
		t.Errorf("письмо о /home назвало чужую папку: %s", m)
	}
	if m := only(t, lines, "на /mnt/agents свободно"); !strings.Contains(m, "agents/cache") || !strings.Contains(m, "обход видит 1.0 ГБ из занятых 870 ГБ") {
		t.Errorf("письмо о /mnt/agents: %s", m)
	}
	out.Reset()
	if err := r.a.diskFreeTest(&r.cfg.Disk, "95G", ""); err != nil {
		t.Fatal(err)
	}
	only(t, strings.Split(out.String(), "\n"), "/home: свободно")
	only(t, strings.Split(out.String(), "\n"), "на /mnt/agents свободно")
}

// Минутный проход без обхода не открывает папок записей: их список на каждом проходе стоил сотен тысяч lstat.
func TestDiskRoundWithoutWalkOpensNoRoots(t *testing.T) {
	r := newTwoDisks(t)
	r.free["/home"], r.free["/mnt/agents"] = 200*gib, 200*gib
	r.write("one", 1)
	fd, err := unix.InotifyInit1(unix.IN_NONBLOCK | unix.IN_CLOEXEC)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = unix.Close(fd) })
	if _, err := unix.InotifyAddWatch(fd, r.root, unix.IN_OPEN); err != nil {
		t.Fatal(err)
	}
	opened := func() bool {
		buf, seen := make([]byte, 4096), false
		for {
			n, err := unix.Read(fd, buf)
			if errors.Is(err, unix.EAGAIN) {
				return seen
			}
			if err != nil {
				t.Fatal(err)
			}
			seen = seen || n > 0
		}
	}
	r.round()
	if !opened() {
		t.Fatal("первый проход обязан обойти записи, а их папку никто не открыл")
	}
	r.round()
	if opened() {
		t.Fatal("проход без обхода открыл папку записей")
	}
}
