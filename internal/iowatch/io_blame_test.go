package iowatch

import (
	"bufio"
	"cmp"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/policy"
)

type ioBlameFixture struct {
	Class         string `json:"class"`
	Main          string `json:"main"`
	IOStatName    string `json:"io_stat_name"`
	IOStatPath    string `json:"io_stat_path"`
	DirtyName     string `json:"dirty_name"`
	DirtyPath     string `json:"dirty_path"`
	WaitingName   string `json:"waiting_name"`
	WaitingPath   string `json:"waiting_path"`
	DurMS         int64  `json:"dur_ms"`
	BusyMS        int64  `json:"busy_ms"`
	MainValue     int64  `json:"main_value"`
	MainRead      int64  `json:"main_read"`
	DeviceWrite   int64  `json:"device_wr"`
	KernelWrite   int64  `json:"kernel_wr"`
	DirtyValue    int64  `json:"dirty_value"`
	WaitingIdleMS int64  `json:"waiting_idle_ms"`
	IdleWindowMS  int64  `json:"idle_window_ms"`
	SecondDirty   int64  `json:"second_dirty"`
	OtherWrite    int64  `json:"other_write"`
	OtherOwn      int64  `json:"other_own"`
	MemFullMS     int64  `json:"mem_full_ms"`
	OutsideIdleMS int64  `json:"outside_idle_ms"`
	ProcName      string `json:"proc_name"`
}

func TestResolveMainFromJournalFixtures(t *testing.T) {
	f, err := os.Open("testdata/io-blame-cases.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var cases []Case
	var waitingCount int
	s := bufio.NewScanner(f)
	for s.Scan() {
		var in ioBlameFixture
		if err := json.Unmarshal(s.Bytes(), &in); err != nil {
			t.Fatal(err)
		}
		c := Case{DurMS: in.DurMS, BusyMS: in.BusyMS}
		c.MemFullMS = in.MemFullMS
		c.Culprits = &Culprit{Main: in.Main, MainValue: in.MainValue, MainRead: in.MainRead,
			DeviceWrite: in.DeviceWrite, KernelWrite: in.KernelWrite, IdleWindowMS: in.IdleWindowMS, ProcessDetails: map[string]ProcessDetails{},
			CgroupPaths: map[string]string{}}
		sum := Culprits{CgroupDirty: map[string]int64{}, cgroupIdle: map[string]int64{}, cgroupPaths: map[string]string{},
			cgroupTotal: map[string]int64{}, cgroupWrite: map[string]int64{}, cgroupRead: map[string]int64{},
			procCgroup: map[string]string{}, procIO: map[string]int64{}, ProcessDetails: map[string]ProcessDetails{}}
		if in.Class == "writeback" || in.Class == "weak-writeback" {
			sum.CgroupDirty[in.DirtyName] = in.DirtyValue
			if in.SecondDirty > 0 {
				sum.CgroupDirty["second"] = in.SecondDirty
			}
			if in.OtherWrite > 0 {
				c.Culprits.CgroupWrite = []Ranked{{Name: "competitor", Value: in.OtherWrite}}
				c.Culprits.CgroupOwn = map[string]int64{"competitor": in.OtherOwn}
			}
			sum.cgroupPaths[in.DirtyName] = in.DirtyPath
			sum.cgroupTotal[in.DirtyPath] = in.DirtyValue
			sum.cgroupWrite[in.DirtyPath] = in.DirtyValue
		} else if in.Class == "io-stat" {
			c.Culprits.CgroupWrite = []Ranked{{Name: in.IOStatName, Value: in.OtherWrite}}
			sum.cgroupPaths[in.IOStatName] = in.IOStatPath
		} else {
			sum.cgroupIdle[in.WaitingPath] = in.WaitingIdleMS
		}
		resolveCaseMain(&c, &sum, nil)
		switch in.Class {
		case "writeback":
			if !c.Culprits.KernelOver() || CgroupName(c.Culprits.Main) != in.DirtyName || !strings.Contains(c.Culprits.Main, "/") {
				t.Errorf("writeback %s: main=%q kernel_over=%v", in.Main, c.Culprits.Main, c.Culprits.KernelOver())
			}
		case "wait":
			waitingCount++
			if !c.Waiting || CgroupName(c.Culprits.Main) != in.WaitingName || c.Culprits.Main == in.Main {
				t.Errorf("wait %s: waiting=%v main=%q", in.Main, c.Waiting, c.Culprits.Main)
			}
		case "weak-writeback":
			if c.Culprits.Main != "" {
				t.Errorf("слабый грязный владелец должен остаться фоном ядра, main=%q", c.Culprits.Main)
			}
		case "io-stat":
			if c.Culprits.Main != in.IOStatPath || CgroupName(c.Culprits.Main) != in.IOStatName {
				t.Errorf("сильный писатель io.stat не выбран: main=%q", c.Culprits.Main)
			}
		default:
			t.Fatalf("unknown fixture class %q", in.Class)
		}
		cases = append(cases, c)
	}
	if err := s.Err(); err != nil {
		t.Fatal(err)
	}
	if waitingCount != 3 {
		t.Fatalf("ожиданий из фикстур %d, want 3", waitingCount)
	}
	summary := Summarize(cases, time.Time{}, time.Now().Add(time.Hour), 2*time.Second)
	var rankedCases int
	for _, item := range summary.Main {
		rankedCases += item.Cases
	}
	if summary.Total != 4 || summary.Waiting != 3 || len(summary.WaitingWho) != 1 || summary.WaitingWho[0].Name != "adream.service" ||
		len(summary.Main) != 2 || summary.Main[0].Name != "фон ядра" || summary.Main[0].Cases != 3 || summary.Main[1].Name != "docker.service" || summary.Main[1].Cases != 1 || rankedCases != summary.Total {
		t.Fatalf("атрибуция/ожидание: total=%d main=%+v waiting=%d who=%+v", summary.Total, summary.Main, summary.Waiting, summary.WaitingWho)
	}
}

func TestReattributeStoredCasesFromJournalFixtures(t *testing.T) {
	f, err := os.Open("testdata/io-blame-cases.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var cases []Case
	s := bufio.NewScanner(f)
	for s.Scan() {
		var in ioBlameFixture
		if err := json.Unmarshal(s.Bytes(), &in); err != nil {
			t.Fatal(err)
		}
		cul := &Culprit{Main: in.Main, MainValue: in.MainValue, MainRead: in.MainRead,
			DeviceWrite: in.DeviceWrite, KernelWrite: in.KernelWrite, IdleWindowMS: in.IdleWindowMS, CgroupPaths: map[string]string{}}
		if in.DirtyName != "" && in.DirtyPath != "" {
			cul.CgroupPaths[in.DirtyName] = in.DirtyPath
		}
		if in.WaitingName != "" && in.WaitingPath != "" {
			cul.CgroupPaths[in.WaitingName] = in.WaitingPath
		}
		if in.IOStatName != "" && in.IOStatPath != "" {
			cul.CgroupPaths[in.IOStatName] = in.IOStatPath
		}
		if in.ProcName != "" {
			cul.ProcWrite = []Ranked{{Name: in.ProcName, Value: in.DirtyValue}}
			cul.ProcessDetails = map[string]ProcessDetails{in.ProcName: {Cmdline: "cp --reflink=always", CWD: "/home/aisee/worktrees/dream/project"}}
		}
		if in.DirtyName != "" {
			cul.CgroupDirty = []Ranked{{Name: in.DirtyName, Value: in.DirtyValue}}
		}
		if in.WaitingName != "" {
			cul.CgroupIdle = []Ranked{{Name: in.WaitingName, Value: in.WaitingIdleMS}}
		}
		if in.Class == "writeback" || in.Class == "weak-writeback" || in.Class == "io-stat" {
			competitor := "competitor"
			if in.IOStatName != "" {
				competitor = in.IOStatName
			}
			cul.CgroupWrite = []Ranked{{Name: competitor, Value: in.OtherWrite}}
			cul.CgroupOwn = map[string]int64{competitor: in.OtherOwn}
			if in.SecondDirty > 0 {
				cul.CgroupDirty = append(cul.CgroupDirty, Ranked{Name: "second", Value: in.SecondDirty})
			}
		}
		cases = append(cases, Case{DurMS: in.DurMS, BusyMS: in.BusyMS, MemFullMS: in.MemFullMS, OutsideIdleMS: in.OutsideIdleMS, Culprits: cul})
	}
	if err := s.Err(); err != nil {
		t.Fatal(err)
	}
	ReattributeCases(cases)
	for i, c := range cases {
		switch {
		case c.DurMS == 2799 || c.DurMS == 3199 || c.DurMS == 3499:
			if CgroupName(c.Culprits.Main) != "dream-master" || c.Culprits.Main != map[int64]string{2799: "/user.slice/user-1000.slice/user@1000.service/agents.slice/agent-dream-master-683403-r1.scope", 3199: "/user.slice/user-1000.slice/user@1000.service/agents.slice/agent-dream-master-683403-r1.scope", 3499: "/user.slice/user-1000.slice/user@1000.service/agents.slice/agent-dream-master-683403-r1.scope"}[c.DurMS] {
				t.Errorf("исторический writeback %d: main=%q", i, c.Culprits.Main)
			}
			if c.Culprits.MainProc != "" {
				t.Errorf("процесс главной угадан по первому писателю: %q", c.Culprits.MainProc)
			}
		case c.DurMS == 3999 || c.DurMS == 6800 || c.DurMS == 20500:
			if !c.Waiting || CgroupName(c.Culprits.Main) != "adream.service" {
				t.Errorf("историческое ожидание %d: waiting=%v main=%q", i, c.Waiting, c.Culprits.Main)
			}
		case c.DurMS == 3000:
			if CgroupName(c.Culprits.Main) != "docker.service" || c.Culprits.Main != "/system.slice/docker.service" {
				t.Errorf("исторический сильный io.stat писатель: main=%q", c.Culprits.Main)
			}
		default:
			if c.Culprits.Main != "" {
				t.Errorf("слабый исторический writeback не фон ядра: main=%q", c.Culprits.Main)
			}
		}
	}
}

func TestStrongIOStatWriterWinsOverWeakDirtyOwner(t *testing.T) {
	const mb = int64(1 << 20)
	c := Case{DurMS: 3000, BusyMS: 2800}
	c.Culprits = &Culprit{Main: "/user.slice/agent-lead.scope", MainValue: 100 * mb, KernelWrite: 120 * mb}
	sum := Culprits{CgroupDirty: map[string]int64{"com.google.Chrome": 3_500_000, "aguard.service": 120_000},
		cgroupPaths: map[string]string{"com.google.Chrome": "/user.slice/user-1000.slice/user@1000.service/app.slice/com.google.Chrome"},
		cgroupTotal: map[string]int64{}, cgroupWrite: map[string]int64{}, cgroupRead: map[string]int64{},
		procCgroup: map[string]string{}, procIO: map[string]int64{}, ProcessDetails: map[string]ProcessDetails{}}
	c.Culprits.CgroupWrite = []Ranked{{Name: "docker.service", Value: 120 * mb}}
	resolveCaseMain(&c, &sum, nil)
	if c.Culprits.Main != "docker.service" {
		t.Fatalf("слабые 3,5 МБ Chrome не должны скрыть писателя io.stat, main=%q", c.Culprits.Main)
	}
}

func TestResolveCaseMainUpdatesAllMainProcessesWithCgroup(t *testing.T) {
	const oldMain = "/user.slice/old.scope"
	const newMain = "/user.slice/new.scope"
	c := Case{DurMS: 3000, BusyMS: 0, Culprits: &Culprit{Main: oldMain, MainProc: "codex(1)", MainLeafProc: "glint(2)",
		GraftKind: "dream:exec:old", ParentChain: []Process{{PID: 1, Comm: "old"}}, IdleWindowMS: 10_000, ProcessDetails: map[string]ProcessDetails{}}}
	sum := Culprits{cgroupIdle: map[string]int64{newMain: 10_000},
		procCgroup:     map[string]string{"codex(1)": oldMain, "glint(2)": oldMain, "codex(3)": newMain, "glint(4)": newMain},
		procIO:         map[string]int64{"codex(1)": 10, "glint(2)": 10, "codex(3)": 20, "glint(4)": 18},
		ProcessDetails: map[string]ProcessDetails{"codex(3)": {Cmdline: "codex"}, "glint(4)": {Cmdline: "glint"}}}
	resolveCaseMain(&c, &sum, []string{"codex"})
	if c.Culprits.Main != newMain || c.Culprits.MainProc != "codex(3)" || c.Culprits.MainLeafProc != "glint(4)" ||
		c.Culprits.GraftKind != "" || c.Culprits.ParentChain != nil {
		t.Fatalf("main and process fields not updated together: main=%q proc=%q leaf=%q", c.Culprits.Main, c.Culprits.MainProc, c.Culprits.MainLeafProc)
	}
}

func TestStrongIOStatWriterReplacesWeakDirtyOwner(t *testing.T) {
	const mb = int64(1 << 20)
	c := Case{DurMS: 3000, BusyMS: 2800, SwapIn: 20_000}
	c.Culprits = &Culprit{Main: "/user.slice/user-1000.slice/user@1000.service/app.slice/app-com.google.Chrome-3212381.scope",
		MainValue: 3 * mb, KernelWrite: 120 * mb, CgroupDirty: []Ranked{{Name: "com.google.Chrome", Value: 3_500_000}},
		CgroupWrite: []Ranked{{Name: "docker.service", Value: 120 * mb}, {Name: "com.google.Chrome", Value: 2 * mb}},
		CgroupRead:  []Ranked{{Name: "docker.service", Value: 50 * mb}},
		CgroupOwn:   map[string]int64{"com.google.Chrome": 2 * mb},
		CgroupPaths: map[string]string{"docker.service": "/system.slice/docker.service"}}
	sum := Culprits{CgroupDirty: map[string]int64{"com.google.Chrome": 3_500_000}, cgroupPaths: map[string]string{"docker.service": "/system.slice/docker.service"},
		cgroupTotal: map[string]int64{"/system.slice/docker.service": 50 * mb}, cgroupWrite: map[string]int64{},
		cgroupRead: map[string]int64{"/system.slice/docker.service": 50 * mb}, procCgroup: map[string]string{}, procIO: map[string]int64{}}
	resolveCaseMain(&c, &sum, nil)
	if c.Culprits.Main != "/system.slice/docker.service" || c.Culprits.MainWrite != 120*mb || c.Culprits.MainRead != 50*mb {
		t.Fatalf("писатель по io.stat не выбран с его read/write: main=%q write=%d read=%d", c.Culprits.Main, c.Culprits.MainWrite, c.Culprits.MainRead)
	}
	if c.Culprits.ReadMostly() || c.PagingVictim() {
		t.Fatalf("писатель io.stat ошибочно выглядит читающей жертвой: mostly=%v victim=%v", c.Culprits.ReadMostly(), c.PagingVictim())
	}
}

func TestIOStatWriterMustReachDirtyTop(t *testing.T) {
	const mb = int64(1 << 20)
	c := Case{DurMS: 3000, BusyMS: 2800, Culprits: &Culprit{Main: "/user.slice/agent-lead.scope", MainValue: 100 * mb, KernelWrite: 120 * mb,
		CgroupWrite: []Ranked{{Name: "io-owner", Value: 40 * mb}, {Name: "other", Value: 15 * mb}}}}
	sum := Culprits{CgroupDirty: map[string]int64{"dirty-owner": 50 * mb, "second": 30 * mb}, cgroupPaths: map[string]string{},
		cgroupTotal: map[string]int64{}, cgroupWrite: map[string]int64{}, cgroupRead: map[string]int64{}, procCgroup: map[string]string{}, procIO: map[string]int64{}}
	resolveCaseMain(&c, &sum, nil)
	if c.Culprits.Main != "" {
		t.Fatalf("io.stat writer 40 MiB при dirty top 50 MiB принят: main=%q", c.Culprits.Main)
	}
}

func TestWritebackDirtyThresholdsAreIndependent(t *testing.T) {
	const mb = int64(1 << 20)
	for _, tc := range []struct {
		name       string
		dirty      int64
		second     int64
		ownWrite   int64
		otherWrite int64
	}{
		{name: "absolute volume", dirty: 19 * mb, second: 2 * mb, ownWrite: 19 * mb, otherWrite: 1 * mb},
		{name: "two to one margin", dirty: 30 * mb, second: 16 * mb, ownWrite: 30 * mb, otherWrite: 20 * mb},
		{name: "io.stat competitor", dirty: 50 * mb, second: 20 * mb, ownWrite: 40 * mb, otherWrite: 51 * mb},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := Case{DurMS: 3000, BusyMS: 2800}
			c.Culprits = &Culprit{Main: "/user.slice/lead.scope", MainValue: 100 * mb, KernelWrite: 120 * mb,
				CgroupWrite: []Ranked{{Name: "owner", Value: tc.ownWrite}, {Name: "other", Value: tc.otherWrite}}}
			sum := Culprits{CgroupDirty: map[string]int64{"owner": tc.dirty, "second": tc.second}, cgroupPaths: map[string]string{},
				cgroupTotal: map[string]int64{}, cgroupWrite: map[string]int64{}, cgroupRead: map[string]int64{}, procCgroup: map[string]string{}, procIO: map[string]int64{}}
			resolveCaseMain(&c, &sum, nil)
			if c.Culprits.Main != "" {
				t.Fatalf("тест должен отсечь только порог %q; main=%q", tc.name, c.Culprits.Main)
			}
		})
	}
}

// Одно имя у пользовательской и системной служб: ждёт одна, пишет другая — всё о ждущей, в том числе при загрузке.
func TestWaiterWithSameNameAsWriter(t *testing.T) {
	const mb = int64(1 << 20)
	const waiter, writer = "/user.slice/user-1000.slice/user@1000.service/app.slice/same.service", "/system.slice/same.service"
	start := time.Unix(1_800_000_000, 0)
	for _, tc := range []struct {
		name, main, process string
		waiterUS, writerUS  int64
		wantValue           int64
		waiting             bool
	}{
		{"one waiter", waiter, "waiter(1)", 1_600_000, 0, mb, true},
		{"two below threshold", writer, "writer(2)", 800_000, 800_000, 200 * mb, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := NewRecorder(Default())
			r.cfg.Detail = policy.Duration(2 * time.Second)
			r.ring.Add(Record{Kind: KindDetail, Step: Step{At: start, Processes: []Process{
				{PID: 1, Start: 1, Comm: "waiter", WriteBytes: mb, Cgroup: waiter},
				{PID: 2, Start: 1, Comm: "writer", WriteBytes: 200 * mb, Cgroup: writer}},
				Cgroups: []Cgroup{{Path: waiter, IOFullUS: tc.waiterUS}, {Path: writer, IOFullUS: tc.writerUS}}}})
			c := Case{Start: start, End: start, DurMS: 3000, WriteB: mb}
			r.finish(&c)
			check := func(when string, c Case) {
				t.Helper()
				if c.Culprits.Main != tc.main || c.Culprits.MainProc != tc.process || c.Culprits.MainValue != tc.wantValue || c.Waiting != tc.waiting {
					t.Errorf("%s: main=%q proc=%q value=%d waiting=%v", when, c.Culprits.Main, c.Culprits.MainProc, c.Culprits.MainValue, c.Waiting)
				}
			}
			check("запись", c)
			path := filepath.Join(t.TempDir(), "cases.jsonl")
			if err := SaveCases(path, []Case{c}); err != nil {
				t.Fatal(err)
			}
			cases, err := LoadCases(path)
			if err != nil {
				t.Fatal(err)
			}
			ReattributeCases(cases)
			check("загрузка", cases[0])
		})
	}
}

func TestReattributeLegacyPSIRequiresUniquePath(t *testing.T) {
	const name = "same.service"
	const system, user = "/system.slice/same.service", "/user.slice/same.service"
	for _, tc := range []struct {
		name, previous, recordedPath, processPath, want, wantProc string
		waiting                                                   bool
	}{
		{"no full path", name, "", name, name, "", true},
		{"unique previously selected path", user, "", user, user, "previous(1)", true},
		{"unique process path", "/system.slice/other.service", "", system, system, "same(2)", true},
		// Имя нескольких путей: 1600 мс могли сложиться из двух пауз по 800 — это не ожидание одной группы.
		{"stored path conflicts with previous main", user, system, "", user, "previous(1)", false},
		{"process path conflicts with stored path", "/system.slice/other.service", system, user, "/system.slice/other.service", "previous(1)", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cases := []Case{{DurMS: 3000, Culprits: &Culprit{
				Main: tc.previous, MainProc: "previous(1)", MainLeafProc: "leaf(3)", IdleWindowMS: 2000,
				CgroupIdle:  []Ranked{{Name: name, Value: 1600}},
				CgroupPaths: map[string]string{name: tc.recordedPath}, CgroupMainProcPath: map[string]string{tc.processPath: "same(2)"},
			}}}
			if tc.recordedPath == "" {
				delete(cases[0].Culprits.CgroupPaths, name)
			}
			for range 2 {
				ReattributeCases(cases)
				c := cases[0]
				if c.Waiting != tc.waiting || c.Culprits.Main != tc.want || c.Culprits.MainProc != tc.wantProc ||
					(tc.wantProc == "" && c.Culprits.MainLeafProc != "") {
					t.Fatalf("waiting=%v main=%q proc=%q leaf=%q", c.Waiting, c.Culprits.Main, c.Culprits.MainProc, c.Culprits.MainLeafProc)
				}
			}
		})
	}
}

func TestWritebackWithSameNameInTwoCgroups(t *testing.T) {
	const mb = int64(1 << 20)
	const name = "same.service"
	const system, user = "/system.slice/same.service", "/user.slice/same.service"
	makeCase := func(sum *Culprits) Case {
		return Case{DurMS: 3000, BusyMS: 3000, Culprits: &Culprit{
			Main: "/system.slice/other.service", MainValue: 10 * mb, KernelWrite: 128 * mb,
			CgroupWrite: Rank(sum.CgroupWrite, caseTop), CgroupDirty: Rank(sum.CgroupDirty, caseTop),
			CgroupPaths: map[string]string{name: user}, CgroupMainProcPath: map[string]string{system: "other(2)", user: "writer(1)"},
		}}
	}
	check := func(when string, c Case, main, proc string, write int64) {
		t.Helper()
		if c.Culprits.Main != main || c.Culprits.MainProc != proc || c.Culprits.MainLeafProc != "" || write > 0 && c.Culprits.MainWrite != write {
			t.Errorf("%s: main=%q proc=%q leaf=%q write=%d", when, c.Culprits.Main, c.Culprits.MainProc, c.Culprits.MainLeafProc, c.Culprits.MainWrite)
		}
	}
	for _, dirty := range []int64{0, 32 * mb} {
		for _, twin := range []int64{0, 2 * mb, 40 * mb} { // запись тёзки по io.stat
			t.Run(fmt.Sprintf("dirty=%d twin=%d", dirty, twin), func(t *testing.T) {
				sum := SumCulprits([]Step{{
					Processes: []Process{{PID: 1, Comm: "writer", Cgroup: user, WriteBytes: dirty, ReadBytes: 2 * mb}},
					Cgroups:   []Cgroup{{Path: user, WriteBytes: 48 * mb, ReadBytes: 2 * mb}, {Path: system, WriteBytes: twin, CPUUS: 1}},
				}})
				main, proc, write := user, "writer(1)", max(dirty, 32*mb)
				if dirty == 0 {
					write = 48 * mb
				}
				if twin == 40*mb { // замеры тёзок не различают
					main, proc, write = name, "", 0
				}
				live := makeCase(&sum)
				resolveCaseMain(&live, &sum, nil)
				check("запись", live, main, proc, write)
				b, err := json.Marshal(live)
				if err != nil {
					t.Fatal(err)
				}
				loaded := make([]Case, 1)
				if err := json.Unmarshal(b, &loaded[0]); err != nil {
					t.Fatal(err)
				}
				ReattributeCases(loaded)
				check("загрузка", loaded[0], main, proc, write)
				old := []Case{makeCase(&sum)} // сводка прежней версии: пути автора нет
				ReattributeCases(old)
				check("загрузка старой", old[0], name, "", 0)
			})
		}
	}
}

// Тёзка с мелкой записью не прячет io.stat автора: фон ядра — его запись, случай не безымянный.
func TestKernelBackgroundCountsWriterAmongSameNames(t *testing.T) {
	const mb = int64(1 << 20)
	const system, user = "/system.slice/same.service", "/user.slice/same.service"
	at := time.Unix(1800000000, 0)
	rec := NewRecorder(Default())
	rec.ring.Add(Record{Kind: KindStep, Step: Step{At: at, WriteBytes: 226 * mb}})
	rec.ring.Add(Record{Kind: KindDetail, Step: Step{At: at,
		Processes: []Process{{PID: 1, Comm: "writer", Cgroup: user, WriteBytes: 32 * mb}},
		Cgroups:   []Cgroup{{Path: user, WriteBytes: 96 * mb}, {Path: system, WriteBytes: 2 * mb}}}})
	cases := []Case{{Start: at.Add(time.Second), End: at.Add(4 * time.Second), DurMS: 3000, BusyMS: 3000}}
	rec.finish(&cases[0])
	for _, when := range []string{"запись", "загрузка"} {
		if cul := cases[0].Culprits; cul.Main != user || cul.KernelWrite != 128*mb || cul.KernelBackground() {
			t.Errorf("%s: main=%q kernel=%d io=%d фон=%v", when, cul.Main, cul.KernelWrite, cul.MainIOWrite, cul.KernelBackground())
		}
		b, err := json.Marshal(cases)
		if err != nil {
			t.Fatal(err)
		}
		cases = nil
		if err := json.Unmarshal(b, &cases); err != nil {
			t.Fatal(err)
		}
		ReattributeCases(cases)
	}
}

// Сводка прежней версии: лист остался от прежней главной, своего процесса у нынешней нет.
func TestReattributeDropsOrphanLeaf(t *testing.T) {
	cases := []Case{{DurMS: 3000, BusyMS: 3000, Culprits: &Culprit{Main: "/system.slice/postgresql.service", MainLeafProc: "rsync(1)"}},
		{DurMS: 3000, BusyMS: 3000, Culprits: &Culprit{Main: "/user.slice/a.scope", MainProc: "sh(1)", MainLeafProc: "rsync(2)"}}}
	ReattributeCases(cases)
	if got := cases[0].Culprits.MainLeafProc; got != "" {
		t.Errorf("лист без процесса: %q", got)
	}
	if got := cases[1].Culprits.MainLeafProc; got != "rsync(2)" {
		t.Errorf("лист своего процесса: %q", got)
	}
}

// При загрузке главная сменилась — процесс новой по имени cgroup или первому писателю не угадывать.
func TestReattributeGuessesNoProcess(t *testing.T) {
	cases := []Case{{DurMS: 3000, Culprits: &Culprit{Main: "/user.slice/graft-heavy-1.scope", MainProc: "go(1)", MainLeafProc: "compile(2)",
		GraftKind: "dream:exec:old", ParentChain: []Process{{PID: 1, Comm: "graft"}}, IdleWindowMS: 10_000,
		CgroupIdle: []Ranked{{Name: "same.service", Value: 9_000}}, CgroupPaths: map[string]string{"same.service": "/system.slice/same.service"},
		CgroupDirty:    []Ranked{{Name: "same.service", Value: 1}},
		CgroupMainProc: map[string]string{"same.service": "foreign(3)"}, ProcWrite: []Ranked{{Name: "foreign(3)", Value: 100}}}}}
	ReattributeCases(cases)
	cul := cases[0].Culprits
	if cul.Main != "/system.slice/same.service" || cul.MainProc != "" || cul.MainLeafProc != "" || cul.GraftKind != "" || cul.ParentChain != nil {
		t.Errorf("%+v", cul)
	}
}

func TestResolveMainClearsStaleWaiting(t *testing.T) {
	c := Case{DurMS: 3000, BusyMS: 2500, Waiting: true, Culprits: &Culprit{Main: "worker.service"}}
	sum := Culprits{CgroupDirty: map[string]int64{}, cgroupIdle: map[string]int64{}, cgroupPaths: map[string]string{},
		cgroupTotal: map[string]int64{}, cgroupWrite: map[string]int64{}, cgroupRead: map[string]int64{}, procCgroup: map[string]string{}, procIO: map[string]int64{}}
	resolveCaseMain(&c, &sum, nil)
	if c.Waiting {
		t.Fatal("старый Waiting сохранился после пересчёта случая без признаков ожидания")
	}
}

func TestReattributeUsesOnlyStoredCgroupPaths(t *testing.T) {
	const mb = int64(1 << 20)
	oldMain := "/user.slice/user-1000.slice/user@1000.service/agents.slice/agent-lead-42.scope"
	cases := []Case{
		{DurMS: 3000, Culprits: &Culprit{Main: oldMain,
			MainValue: 100 * mb, KernelWrite: 120 * mb, CgroupDirty: []Ranked{{Name: "dream-master", Value: 30 * mb}},
			CgroupWrite: []Ranked{{Name: "docker.service", Value: 120 * mb}}, CgroupPaths: map[string]string{"docker.service": "/system.slice/docker.service"}}},
		{DurMS: 3000, Culprits: &Culprit{Main: oldMain,
			MainValue: 100 * mb, KernelWrite: 120 * mb, CgroupDirty: []Ranked{{Name: "dream-master", Value: 30 * mb}},
			CgroupWrite: []Ranked{{Name: "docker.service", Value: 120 * mb}}}},
	}
	ReattributeCases(cases)
	if got := cases[0].Culprits.Main; got != "/system.slice/docker.service" {
		t.Errorf("сохранённый путь не использован: main=%q", got)
	}
	if got := cases[1].Culprits.Main; got != "docker.service" {
		t.Errorf("для старой записи выдуман путь вместо имени: main=%q", got)
	}
}

func TestSnapshotDeletionStaysDistinctFromIOStatOwner(t *testing.T) {
	const mb = int64(1 << 20)
	c := Case{DurMS: 3000, BusyMS: 2800}
	c.Culprits = &Culprit{Main: "/user.slice/lead.scope", MainValue: 100 * mb, KernelWrite: 120 * mb, CleanerMS: cleanerBusyMS,
		CgroupDirty: []Ranked{{Name: "weak", Value: 2 * mb}}, CgroupWrite: []Ranked{{Name: "docker.service", Value: 120 * mb}}}
	sum := Culprits{CgroupDirty: map[string]int64{"weak": 2 * mb}, cgroupPaths: map[string]string{},
		cgroupTotal: map[string]int64{}, cgroupWrite: map[string]int64{}, cgroupRead: map[string]int64{}, procCgroup: map[string]string{}, procIO: map[string]int64{}}
	resolveCaseMain(&c, &sum, nil)
	if c.Culprits.Main != "" || !c.Culprits.SnapshotDeletion() {
		t.Fatalf("снапшотное удаление переназначено писателю: main=%q snapshot=%v", c.Culprits.Main, c.Culprits.SnapshotDeletion())
	}
	s := Summarize([]Case{c}, time.Time{}, time.Now().Add(time.Hour), time.Second)
	if len(s.Main) != 1 || s.Main[0].Name != "btrfs-cleaner" {
		t.Fatalf("снапшот выпал из рейтинга: %+v", s.Main)
	}
}

func TestFinishResolvesKernelWritebackFromLiveDetails(t *testing.T) {
	r := NewRecorder(Default())
	at := time.Now()
	lead := "/user.slice/user-1000.slice/user@1000.service/agents.slice/agent-lead-1.scope"
	dirty := "/user.slice/user-1000.slice/user@1000.service/agents.slice/agent-dream-master-1.scope"
	other := "/system.slice/docker.service"
	r.ring.Add(Record{Kind: KindStep, Step: Step{At: at, WriteBytes: 200 << 20}})
	r.ring.Add(Record{Kind: KindDetail, Step: Step{At: at,
		Processes: []Process{{PID: 10, Start: 1, Comm: "reader", ReadBytes: 100 << 20, Cgroup: lead},
			{PID: 11, Start: 1, Comm: "writer", WriteBytes: 30 << 20, Cgroup: dirty}},
		Cgroups: []Cgroup{{Path: lead, ReadBytes: 100 << 20}, {Path: dirty, WriteBytes: 30 << 20}, {Path: other, WriteBytes: 1 << 20}}}})
	c := Case{Start: at, End: at, DurMS: 1000, BusyMS: 900}
	r.finish(&c)
	if c.Culprits == nil || CgroupName(c.Culprits.Main) != "dream-master" || c.Culprits.MainProc != "writer(11)" {
		t.Fatalf("finish не переназначил writeback и MainProc: %+v", c.Culprits)
	}
}

func TestWaitingRequiresSameWindowLowMemoryAndUncappedCase(t *testing.T) {
	for _, tc := range []struct {
		name      string
		memFull   int64
		capped    bool
		dur, busy int64
		idle      int64
		waiting   bool
	}{
		{name: "фриз внутри долгого ожидания", dur: 9000, busy: 500, idle: 9000},
		{name: "долгое ожидание без фриза", dur: 9000, busy: 499, idle: 9000, waiting: true},
		{name: "same-window wait", idle: 9000, waiting: true},
		{name: "memory pressure", memFull: 700, idle: 9000},
		{name: "capped", capped: true, idle: 9000},
		{name: "idle only in case-sized comparison", idle: 5500},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := Case{DurMS: cmp.Or(tc.dur, 2200), BusyMS: cmp.Or(tc.busy, 100), MemFullMS: tc.memFull, Capped: tc.capped}
			c.Culprits = &Culprit{Main: "/user.slice/agent-lead.scope", MainValue: 1 << 20, IdleWindowMS: 10_000}
			sum := Culprits{cgroupIdle: map[string]int64{"/system.slice/adream.service": tc.idle}, cgroupTotal: map[string]int64{},
				cgroupWrite: map[string]int64{}, cgroupRead: map[string]int64{}, procCgroup: map[string]string{}, procIO: map[string]int64{},
				ProcessDetails: map[string]ProcessDetails{}}
			resolveCaseMain(&c, &sum, nil)
			if c.Waiting != tc.waiting {
				t.Fatalf("waiting=%v, want %v (main %q)", c.Waiting, tc.waiting, c.Culprits.Main)
			}
		})
	}
}

func TestCgroupPathRecordsAmbiguousDisplayName(t *testing.T) {
	low := "/user.slice/foo.service"
	high := "/system.slice/foo.service"
	sum := SumCulprits([]Step{{Processes: []Process{{PID: 1, Start: 1, Comm: "low", WriteBytes: 1, Cgroup: low},
		{PID: 2, Start: 1, Comm: "high", WriteBytes: 10, Cgroup: high}}}})
	if got, known := sum.cgroupPaths["foo.service"]; !known || got != "" {
		t.Fatalf("path for foo.service = %q, known=%v; want ambiguity", got, known)
	}
}

func TestCaseVRateMinimumMergesCalmSteps(t *testing.T) {
	base := time.Unix(1_800_000_000, 0)
	open := openCase{start: base, last: base.Add(time.Second)}
	first, calm, later := 40.0, 25.0, 30.0
	open.sum.add(Step{At: base, VRate: &first})
	open.calm.add(Step{At: base.Add(500 * time.Millisecond), VRate: &calm})
	open.sum.merge(open.calm)
	open.sum.add(Step{At: base.Add(time.Second), VRate: &later})
	c := open.toCase()
	if c.VRateMin == nil || *c.VRateMin != 25 {
		t.Fatalf("минимум не включил спокойный шаг из merge: %+v", c)
	}
}

func TestCaseVRateBeforeStartIncludesFiveSecondsNotFivePointOne(t *testing.T) {
	base := time.Unix(1_800_000_000, 0)
	start := base.Add(10 * time.Second)
	r := NewRecorder(Default())
	for _, sample := range []struct {
		at time.Time
		v  float64
	}{{start.Add(-5100 * time.Millisecond), 20}, {start.Add(-5 * time.Second), 35}, {start.Add(-time.Second), 42}, {start, 10}} {
		value := sample.v
		r.ring.Add(Record{Kind: KindStep, Step: Step{At: sample.at, VRate: &value}})
	}
	value := 10.0
	r.Step(Step{At: start.Add(100 * time.Millisecond), IOFullUS: 100_000, VRate: &value})
	c := r.open.toCase()
	if c.VRateBeforeCase == nil || *c.VRateBeforeCase != 35 {
		t.Fatalf("окно [start−5s,start): %+v", c.VRateBeforeCase)
	}
}

func TestCaseVRateBeforeCaseSurvivesRingEviction(t *testing.T) {
	base := time.Unix(1_800_000_000, 0)
	start := base.Add(10 * time.Second)
	r := NewRecorder(Default())
	r.ring.window = 6 * time.Second
	for i := 0; i <= 49; i++ {
		value := 42.0
		if i == 0 {
			value = 35
		}
		r.Step(Step{At: start.Add(-5*time.Second + time.Duration(i)*100*time.Millisecond), VRate: &value})
	}
	for i := 1; i <= 85; i++ {
		value := 10.0
		r.Step(Step{At: start.Add(time.Duration(i) * 100 * time.Millisecond), IOFullUS: 100_000, VRate: &value})
	}
	for i := 86; i <= 92; i++ {
		r.Step(Step{At: start.Add(time.Duration(i) * 100 * time.Millisecond)})
	}
	if got := r.ring.VRateMin(start.Add(-5*time.Second), start); got != nil {
		t.Fatalf("vrate до случая ещё в кольце: %v", *got)
	}
	r.Detail(Step{At: start.Add(20 * time.Second)})
	closed := r.Step(Step{At: start.Add(20 * time.Second)})
	if len(closed) != 1 || closed[0].VRateBeforeCase == nil || *closed[0].VRateBeforeCase != 35 {
		t.Fatalf("vrate до длинного случая потерян: %+v", closed)
	}
}
