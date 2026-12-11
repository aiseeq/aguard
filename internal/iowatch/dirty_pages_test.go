package iowatch

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func TestDirtyPagesParse(t *testing.T) {
	m, err := parseMemStat([]byte("anon 19\npswpout 7\nfile_dirty 12345\nfile_writeback 6789\n"))
	if err != nil {
		t.Fatal(err)
	}
	v := reflect.ValueOf(m)
	for name, want := range map[string]int64{"fileDirty": 12345, "fileWriteback": 6789} {
		f := v.FieldByName(name)
		if !f.IsValid() || f.Int() != want {
			t.Errorf("%s = %v, want %d", name, f, want)
		}
	}
}

func TestDirtyPagesInactiveThreshold(t *testing.T) {
	root := t.TempDir()
	for _, g := range []struct {
		name      string
		dirty, wb int64
	}{{"below", (1 << 20) - 1, 0}, {"combined", 600000, 448576}, {"writeback", 0, 1 << 20}, {"zero", 0, 0}, {"empty", 0, 2 << 20}, {"empty-below", (1 << 20) - 1, 0}} {
		dir := filepath.Join(root, g.name)
		procs := "123\n"
		if g.name == "empty" || g.name == "empty-below" {
			procs = ""
		}
		writeFile(t, filepath.Join(dir, "cgroup.procs"), procs)
		writeFile(t, filepath.Join(dir, "io.pressure"), "some avg10=0 total=0\nfull avg10=0 total=0\n")
		writeFile(t, filepath.Join(dir, "memory.pressure"), "some avg10=0 total=0\nfull avg10=0 total=0\n")
		writeFile(t, filepath.Join(dir, "memory.stat"), fmt.Sprintf("file_dirty %d\nfile_writeback %d\n", g.dirty, g.wb))
		writeFile(t, filepath.Join(dir, "cpu.stat"), "usage_usec 0\n")
	}
	writeFile(t, filepath.Join(root, "memory.stat"), "file_dirty 999999999\nfile_writeback 999999999\n")
	r := newCgroupReader(root, nil)
	defer r.close()
	var s Step
	s.At = time.Now()
	skipped, err := r.read(&s)
	if err != nil || skipped != nil {
		t.Fatalf("read: %v %v", err, skipped)
	}
	got := map[string]bool{}
	for _, g := range s.Cgroups {
		got[g.Path] = true
	}
	if !reflect.DeepEqual(got, map[string]bool{"/combined": true, "/writeback": true, "/empty": true}) {
		t.Fatalf("inactive leaves: %v", got)
	}
	data, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	var totals struct {
		Pages *struct {
			Complete         bool `json:"complete"`
			Dirty, Writeback int64
		} `json:"cgroup_page_totals"`
	}
	if err := json.Unmarshal(data, &totals); err != nil {
		t.Fatal(err)
	}
	if totals.Pages == nil || !totals.Pages.Complete || totals.Pages.Dirty != 2*((1<<20)-1)+600000 || totals.Pages.Writeback != 448576+3*(1<<20) {
		t.Fatalf("leaf totals: %s", data)
	}
}

func TestDirtyPagesCase(t *testing.T) {
	r := NewRecorder(Default())
	base := time.Unix(1800000000, 0)
	samples := []string{
		`{"dirty":10485760,"writeback":5242880,"cgroup_page_totals":{"complete":true,"dirty":6291456,"writeback":3145728},"cgroups":[{"path":"/alpha.service","file_dirty":4194304,"file_writeback":1048576},{"path":"/beta.service","file_dirty":2097152,"file_writeback":2097152}]}`,
		`{"dirty":20971520,"writeback":10485760,"cgroup_page_totals":{"complete":true,"dirty":9437184,"writeback":5242880},"cgroups":[{"path":"/alpha.service","file_dirty":1048576,"file_writeback":3145728},{"path":"/beta.service","file_dirty":8388608,"file_writeback":2097152}]}`,
	}
	for i, data := range samples {
		var s Step
		if err := json.Unmarshal([]byte(data), &s); err != nil {
			t.Fatal(err)
		}
		s.At = base.Add(time.Duration(i) * time.Second)
		r.ring.Add(Record{Kind: KindDetail, Step: s})
	}
	c := Case{Start: base.Add(5 * time.Second), End: base.Add(6 * time.Second), DurMS: 1000, BusyMS: 900}
	r.finish(&c)
	data, err := json.Marshal(c.Culprits)
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Writeback []Ranked `json:"cgroup_writeback"`
		Dirty     []Ranked `json:"cgroup_dirty_pages"`
		Unowned   *int64   `json:"unowned_dirty_writeback"`
	}
	if err = json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got.Writeback, []Ranked{{"alpha.service", 3 << 20}, {"beta.service", 2 << 20}}) || !reflect.DeepEqual(got.Dirty, []Ranked{{"alpha.service", 4 << 20}, {"beta.service", 2 << 20}}) || got.Unowned == nil || *got.Unowned != 6<<20 {
		t.Fatalf("unexpected gauges: %s", data)
	}
}

func TestDirtyPagesPeakStartsAtWindowBoundary(t *testing.T) {
	from := time.Unix(1800000000, 0)
	r := NewRecorder(Default())
	for _, s := range []Step{
		{At: from.Add(-time.Second), Dirty: 8 << 20, Writeback: 2 << 20, CgroupPageTotals: &CgroupPageTotals{Complete: true, Dirty: 4 << 20, Writeback: 2 << 20}, Cgroups: []Cgroup{{Path: "/alpha.service", FileDirty: 4 << 20, FileWriteback: 2 << 20}}},
		{At: from.Add(time.Second), CgroupPageTotals: &CgroupPageTotals{Complete: true}, Cgroups: []Cgroup{{Path: "/alpha.service", FileDirty: 1 << 20, FileWriteback: 1 << 20}}},
	} {
		r.ring.Add(Record{Kind: KindDetail, Step: s})
	}
	c := Case{Start: from.Add(5 * time.Second), End: from.Add(6 * time.Second), DurMS: 1000, BusyMS: 900}
	r.finish(&c)
	if got := c.Culprits; !reflect.DeepEqual(got.CgroupDirtyPages, []Ranked{{"alpha.service", 4 << 20}}) || !reflect.DeepEqual(got.CgroupWriteback, []Ranked{{"alpha.service", 1 << 20}}) {
		t.Fatalf("initial level / window peak: %+v", got)
	}
}

func TestDirtyPagesSkippedLeavesAndNoWarnings(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("нужен пользователь без обхода прав")
	}
	root := t.TempDir()
	setup := func(name, procs, stat string) {
		dir := filepath.Join(root, name)
		writeFile(t, filepath.Join(dir, "cgroup.procs"), procs)
		writeFile(t, filepath.Join(dir, "io.pressure"), "some avg10=0 total=0\nfull avg10=0 total=0\n")
		writeFile(t, filepath.Join(dir, "memory.pressure"), "some avg10=0 total=0\nfull avg10=0 total=0\n")
		writeFile(t, filepath.Join(dir, "cpu.stat"), "usage_usec 0\n")
		if stat != "" {
			writeFile(t, filepath.Join(dir, "memory.stat"), stat)
		}
	}
	setup("missing", "123\n", "")
	setup("unreadable", "", "file_dirty 0\nfile_writeback 0\n")
	setup("active", "123\n", "file_dirty 1048576\nfile_writeback 0\n")
	if err := os.Chmod(filepath.Join(root, "unreadable", "memory.stat"), 0); err != nil {
		t.Fatal(err)
	}
	r := newCgroupReader(root, nil)
	defer r.close()
	at := time.Unix(1800000000, 0)
	for i := range 2 {
		s := Step{At: at.Add(time.Duration(i) * time.Second), Dirty: 8 << 20, Writeback: 2 << 20}
		skipped, err := r.read(&s)
		if err != nil || skipped != nil {
			t.Fatalf("pass %d: unwanted warning: %v %v", i, skipped, err)
		}
		if s.CgroupPageTotals == nil || !s.CgroupPageTotals.Complete {
			t.Fatalf("pass %d: incomplete totals: %+v", i, s.CgroupPageTotals)
		}
		rec := NewRecorder(Default())
		rec.ring.Add(Record{Kind: KindDetail, Step: s})
		c := Case{Start: s.At.Add(5 * time.Second), End: s.At.Add(6 * time.Second), DurMS: 1000, BusyMS: 900}
		rec.finish(&c)
		if c.Culprits.UnownedDirtyWriteback == nil || *c.Culprits.UnownedDirtyWriteback != 9<<20 {
			t.Fatalf("unowned: %+v", c.Culprits)
		}
		b, err := json.Marshal(c.Culprits)
		if err != nil {
			t.Fatal(err)
		}
		var got struct {
			Skipped int `json:"cgroup_pages_skipped"`
		}
		if err = json.Unmarshal(b, &got); err != nil || got.Skipped != 2 {
			t.Fatalf("skipped leaf count: %s, %v", b, err)
		}
	}
}

func TestDirtyPagesDoNotExtendOrCreateProfiles(t *testing.T) {
	at := time.Unix(1800000000, 0)
	build := func(withPages bool) []Profile {
		p := NewProfiles()
		p.detail(&Step{At: at, Cgroups: []Cgroup{{Path: "/active.service", WriteBytes: 64 << 20}}}, time.Second)
		if withPages {
			p.detail(&Step{At: at.Add(40 * time.Second), Cgroups: []Cgroup{{Path: "/active.service", FileDirty: 2 << 20}, {Path: "/empty.service", FileWriteback: 2 << 20}}}, time.Second)
		}
		return p.End(map[string]string{"/active.service": "service:active", "/empty.service": "service:empty"}, time.Second)
	}
	got, want := build(true), build(false)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("profiles changed from page-only records: got %+v want %+v", got, want)
	}
	dir := t.TempDir()
	paths := []string{filepath.Join(dir, "tree.jsonl"), filepath.Join(dir, "main.jsonl")}
	for i, rows := range [][]Profile{got, want} {
		if err := SaveProfiles(paths[i], rows); err != nil {
			t.Fatal(err)
		}
	}
	a, err := os.ReadFile(paths[0])
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(paths[1])
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(a, b) {
		t.Fatalf("profiles.jsonl changed: %s / %s", a, b)
	}
}

func TestDirtyPagesPeakSumsLeavesWithSameName(t *testing.T) {
	at := time.Unix(1800000000, 0)
	c := &Culprit{}
	details := []Step{
		{At: at, CgroupPageTotals: &CgroupPageTotals{Complete: true}, Cgroups: []Cgroup{{Path: "/one.slice/shared.service", FileWriteback: 3 << 20}, {Path: "/two.slice/shared.service", FileWriteback: 4 << 20}, {Path: "/other.service", FileWriteback: 6 << 20}}},
		{At: at.Add(time.Second), CgroupPageTotals: &CgroupPageTotals{Complete: true}, Cgroups: []Cgroup{{Path: "/one.slice/shared.service", FileWriteback: 2 << 20}, {Path: "/two.slice/shared.service", FileWriteback: 1 << 20}}},
	}
	fillCasePageGauges(c, details, at)
	if !reflect.DeepEqual(c.CgroupWriteback, []Ranked{{"shared.service", 7 << 20}, {"other.service", 6 << 20}}) {
		t.Fatalf("peak by name: %+v", c.CgroupWriteback)
	}
}

func TestDirtyPagesOnlyLeavesDoNotChangeCaseAttribution(t *testing.T) {
	user := fmt.Sprintf("/user.slice/user-%d.slice/user@%d.service/app.slice/", os.Getuid(), os.Getuid())
	active := Cgroup{Path: user + "app-foo@b.service", IOFullUS: 4_000_000}
	onlyPages := Cgroup{Path: user + "app-foo@a.service", FileDirty: 8 << 20}
	own := Cgroup{Path: user + "init.scope", WriteBytes: 64 << 20}
	foreignPages := Cgroup{Path: "/init.scope", FileDirty: 2 << 20}
	makeStep := func(extra bool) Step {
		s := Step{At: time.Unix(1800000000, 0), Cgroups: []Cgroup{active, own}, Processes: []Process{{PID: 12, Start: 1, Comm: "writer", Cgroup: own.Path, WriteBytes: 10 << 20}}}
		if extra {
			s.Cgroups = append(s.Cgroups, onlyPages, foreignPages)
		}
		return s
	}
	base, more := SumCulprits([]Step{makeStep(false)}), SumCulprits([]Step{makeStep(true)})
	if base.cgroupPaths["foo"] != active.Path || more.cgroupPaths["foo"] != "" || !base.Readable["init.scope"] || !more.Readable["init.scope"] {
		t.Errorf("page-only leaves should only make the display name ambiguous: base %q/%v, with %q/%v",
			base.cgroupPaths["foo"], base.Readable["init.scope"], more.cgroupPaths["foo"], more.Readable["init.scope"])
	}
	run := func(extra bool) *Case {
		r := NewRecorder(Default())
		s := makeStep(extra)
		r.ring.Add(Record{Kind: KindDetail, Step: s})
		c := &Case{Start: s.At.Add(-time.Second), End: s.At, DurMS: 1000, ReadB: 1 << 40}
		r.finish(c)
		return c
	}
	a, b := run(false), run(true)
	ambiguous, recorded := b.Culprits.CgroupPaths["foo"]
	if !a.Waiting || !b.Waiting || a.Culprits.Main != active.Path || b.Culprits.Main != active.Path || !recorded || ambiguous != "" ||
		!reflect.DeepEqual(a.Culprits.CgroupOwn, b.Culprits.CgroupOwn) || b.Culprits.CgroupOwn["init.scope"] != 10<<20 {
		t.Fatalf("page-only leaves changed case: base=%+v with=%+v", a.Culprits, b.Culprits)
	}
}

func TestDirtyPagesEmptyLeafKeepsCapFileOnRefresh(t *testing.T) {
	root := t.TempDir()
	leaf := filepath.Join(root, "empty.scope")
	writeFile(t, filepath.Join(leaf, "cgroup.procs"), "")
	writeFile(t, filepath.Join(leaf, "memory.stat"), "file_dirty 1048576\nfile_writeback 0\n")
	writeFile(t, filepath.Join(leaf, "io.max"), "259:0 rbps=30000000 wbps=max riops=max wiops=max\n")
	r := newCgroupReader(root, []string{"259:0"})
	defer r.close()
	now := time.Now()
	if skipped, err := r.read(&Step{At: now}); err != nil || skipped != nil {
		t.Fatalf("read: %v %v", skipped, err)
	}
	f := r.capFiles["empty.scope"]
	if f == nil || f.f == nil {
		t.Fatal("empty leaf cap not opened")
	}
	if err := r.refresh(now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if r.capFiles["empty.scope"] != f || f.f == nil {
		t.Fatal("refresh closed cap of surviving empty leaf")
	}
}
