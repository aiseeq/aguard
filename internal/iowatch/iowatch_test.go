package iowatch

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/evictors"
	"github.com/aiseeq/aguard/internal/policy"
)

func TestIsAgentScopeOnlyDirectSessionScope(t *testing.T) {
	for _, path := range []string{"user.slice/user-1000.slice/user@1000.service/agents.slice/agent-lead-41.scope", "agents.slice/agent-worker-9.scope", "agents.slice/worker-job-J.service"} {
		if !isAgentScope(path) {
			t.Errorf("не распознан scope сессии: %s", path)
		}
	}
	for _, path := range []string{"app.slice/adream.service", "app.slice/agent-bob-12.scope", "agents.slice/service.scope", "agents.slice/worker-job-.service", "agents.slice/worker-round-J.service", "agents.slice/worker-job-J.scope", "agents.slice/agent-lead-41.scope/nested.service"} {
		if isAgentScope(path) {
			t.Errorf("ошибочно распознан scope: %s", path)
		}
	}
}

func TestCandidateProcessSourceSelectsLargestRssAnon(t *testing.T) {
	root := t.TempDir()
	procRoot := filepath.Join(root, "proc")
	writeFile(t, filepath.Join(root, "app.slice", "adream.service", "cgroup.procs"), "41\n42\n")
	writeFile(t, filepath.Join(procRoot, "41", "status"), "Name:\tchild\nRssAnon:\t2048 kB\n")
	writeFile(t, filepath.Join(procRoot, "42", "status"), "Name:\tdreamstats\nRssAnon:\t4096 kB\n")
	r := newCgroupReader(root, nil)
	got, err := r.processSource("/app.slice/adream.service", procRoot)
	if err != nil || got != "dreamstats" {
		t.Fatalf("имя процесса в службе: %v", got)
	}
}

func TestProcessSourceSkipsInaccessibleMembersAndUsesReadablePeer(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "app.slice", "service", "cgroup.procs"), "41\n42\n")
	r := newCgroupReader(root, nil)
	r.readStatus = func(path string) ([]byte, error) {
		if strings.Contains(path, "/41/") {
			return nil, syscall.EACCES
		}
		return []byte("Name:\tworker\nRssAnon:\t4096 kB\n"), nil
	}
	if got, err := r.processSource("/app.slice/service", "/proc"); err != nil || got != "worker" {
		t.Fatalf("доступный участник должен остаться источником: name=%q err=%v", got, err)
	}
	r.readStatus = func(string) ([]byte, error) { return nil, syscall.EPERM }
	if got, err := r.processSource("/app.slice/service", "/proc"); err != nil || got != "" {
		t.Fatalf("без читаемых участников имя должно быть пустым: name=%q err=%v", got, err)
	}
}

func TestMissingSwapCurrentIncludesENODEV(t *testing.T) {
	for _, err := range []error{os.ErrNotExist, syscall.ENODEV} {
		if !missingCgroupFile(err) {
			t.Errorf("ошибка cgroup %v не распознана как исчезновение", err)
		}
	}
}

func TestDetailReaderEvictorsFlowThroughAggregateStorage(t *testing.T) {
	root := t.TempDir()
	procRoot := filepath.Join(root, "proc")
	tree := filepath.Join(root, "cgroup")
	user := fmt.Sprintf("/user.slice/user-%d.slice/user@%d.service", os.Getuid(), os.Getuid())
	cgRoot := filepath.Join(tree, user)
	blockRoot := filepath.Join(root, "block")
	writeFile(t, filepath.Join(procRoot, "meminfo"), "MemAvailable: 100000 kB\nDirty: 0 kB\nWriteback: 0 kB\nSwapTotal: 100000 kB\nSwapFree: 90000 kB\n")
	writeFile(t, filepath.Join(blockRoot, "nvme0n1", "dev"), "259:0\n")
	if err := os.MkdirAll(filepath.Join(blockRoot, "nvme0n1", "holders"), 0700); err != nil {
		t.Fatal(err)
	}
	type sample struct {
		path       string
		pids       []int
		anon, swap int64
		session    bool
	}
	groups := []sample{{path: "agents.slice/agent-alpha-101.scope", pids: []int{101}, anon: 2 << 20, session: true}, {path: "agents.slice/agent-beta-102.scope", pids: []int{102}, anon: 2 << 20, session: true}, {path: "app.slice/adream.service", pids: []int{201, 202}, anon: 3 << 20}, {path: "app.slice/noise.service", pids: []int{301}, anon: 1 << 20}}
	writeGroup := func(g sample) {
		base := filepath.Join(cgRoot, g.path)
		pids := make([]string, 0, len(g.pids))
		for _, pid := range g.pids {
			pids = append(pids, strconv.Itoa(pid))
		}
		writeFile(t, filepath.Join(base, "cgroup.procs"), strings.Join(pids, "\n")+"\n")
		writeFile(t, filepath.Join(base, "io.pressure"), "some avg10=0 total=0\nfull avg10=0 total=0\n")
		writeFile(t, filepath.Join(base, "memory.pressure"), "some avg10=0 total=0\nfull avg10=0 total=0\n")
		writeFile(t, filepath.Join(base, "memory.stat"), "anon "+strconv.FormatInt(g.anon, 10)+"\npswpin 0\npswpout 0\npgmajfault 0\n")
		writeFile(t, filepath.Join(base, "cpu.stat"), "usage_usec 0\n")
		writeFile(t, filepath.Join(base, "io.stat"), "259:0 rbytes=0 wbytes=0 rios=0 wios=0\n")
		if g.session {
			writeFile(t, filepath.Join(base, "memory.swap.current"), strconv.FormatInt(g.swap, 10)+"\n")
		}
	}
	for _, g := range groups {
		writeGroup(g)
	}
	procs := fakeProc{t, procRoot}
	for _, g := range groups {
		for _, pid := range g.pids {
			comm := "bash"
			rss := int64(1024)
			if pid == 201 {
				comm = "chrome"
				rss = 2048
			}
			if pid == 202 {
				comm = "helper"
				rss = 1024
			}
			procs.set(pid, 1, uint64(pid), comm, 0, 0, 0)
			cgPath := user + "/" + g.path
			writeFile(t, filepath.Join(procRoot, strconv.Itoa(pid), "cgroup"), "0::"+cgPath+"\n")
			writeFile(t, filepath.Join(procRoot, strconv.Itoa(pid), "status"), "Name:\t"+comm+"\nRssAnon:\t"+strconv.FormatInt(rss, 10)+" kB\n")
		}
	}
	r, err := NewDetailReader(Roots{Proc: procRoot, Cgroup: tree, Block: blockRoot}, "nvme0n1")
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	graftRoot := t.TempDir()
	graftBase := filepath.Join(graftRoot, "user.slice", fmt.Sprintf("user-%d.slice", os.Getuid()), fmt.Sprintf("user@%d.service", os.Getuid()))
	writeFile(t, filepath.Join(graftBase, "agents.slice", "agents-graft.slice", "memory.current"), "1234\n")
	writeFile(t, filepath.Join(graftBase, "app.slice", "app-graft.slice", "memory.current"), "5678\n")
	r.graftMem = NewGraftSliceMemReader(graftRoot, os.Getuid())
	at := time.Date(2026, 11, 15, 1, 0, 0, 0, time.UTC)
	seed, skipped, err := r.Read(at)
	if err != nil || skipped != nil {
		t.Fatalf("seed: %v %v", skipped, err)
	}
	if seed.TakeEvictorInterval() != nil {
		t.Fatal("seed создал интервал")
	}
	if seed.GraftSliceMem != 6912 || !seed.GraftSliceMemKnown {
		t.Fatalf("graft memory from same detail read: %d known=%v", seed.GraftSliceMem, seed.GraftSliceMemKnown)
	}
	for i := range groups {
		if groups[i].path == "app.slice/adream.service" {
			groups[i].anon += 4 << 20
		} else if groups[i].path == "app.slice/noise.service" {
			groups[i].anon += 512 << 10
		} else {
			groups[i].anon += 2 << 20
		}
		if groups[i].session {
			groups[i].swap = 2 << 20
		}
		writeGroup(groups[i])
	}
	writeFile(t, filepath.Join(cgRoot, "app.slice", "noise.service", "cgroup.procs"), "not-a-pid\n")
	writeFile(t, filepath.Join(graftBase, "agents.slice", "agents-graft.slice", "memory.current"), "2000\n")
	s, skipped, err := r.Read(at.Add(time.Minute))
	if err != nil || skipped != nil {
		t.Fatalf("снимок с приростом: %v %v", skipped, err)
	}
	if s.GraftSliceMem != 7678 || !s.GraftSliceMemKnown {
		t.Fatalf("graft memory next detail: %d known=%v", s.GraftSliceMem, s.GraftSliceMemKnown)
	}
	in := s.TakeEvictorInterval()
	if in == nil || len(in.Changes) != 4 {
		t.Fatalf("интервал от DetailReader.Read: %+v", in)
	}
	if len(s.memoryGroups) != 0 {
		t.Fatalf("сырые группы остались в Step после Read: %d", len(s.memoryGroups))
	}
	byPath := map[string]evictors.Change{}
	for _, c := range in.Changes {
		byPath[c.Path] = c
	}
	service := byPath[user+"/app.slice/adream.service"]
	if !service.Candidate || service.Anon != 4<<20 || service.OtherSwap != 4<<20 || service.Process != "chrome" {
		t.Fatalf("кандидат из связки cgroup/anon/swap/status: %+v", service)
	}
	if byPath[user+"/app.slice/noise.service"].Candidate || byPath[user+"/app.slice/noise.service"].Process != "" {
		t.Fatalf("для субпорогового anon не должен читаться источник процесса: %+v", byPath[user+"/app.slice/noise.service"])
	}
	if !byPath[user+"/agents.slice/agent-alpha-101.scope"].Session {
		t.Fatalf("session не отмечена кандидатом: %+v", byPath)
	}
	agg := evictors.NewAggregate()
	agg.Add(in)
	store := filepath.Join(root, "state", "evictors.json")
	if err := evictors.Save(store, agg); err != nil {
		t.Fatal(err)
	}
	loaded, err := evictors.Load(store, at.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	report := loaded.Report(at.Add(-time.Hour), 15)
	var out bytes.Buffer
	if err := report.Print(&out); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"/app.slice/adream.service", "chrome", "4.0 МБ", "/agents.slice/agent-alpha-101.scope [сессия]"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("нет %q в выводе из файла:\n%s", want, out.String())
		}
	}
	for i := range groups {
		if groups[i].session {
			groups[i].swap += 2 << 20
		}
		if groups[i].path == "app.slice/adream.service" {
			groups[i].anon -= 4 << 20
		}
		writeGroup(groups[i])
	}
	last, skipped, err := r.Read(at.Add(2 * time.Minute))
	if err != nil || skipped != nil {
		t.Fatalf("обратный anon delta: %v %v", skipped, err)
	}
	back := last.TakeEvictorInterval()
	if back == nil {
		t.Fatal("падение anon при приросте swap должно дойти до агрегата")
	}
	agg.Add(back)
	var chromeRow *evictors.Row
	report = agg.Report(at, 15)
	for i := range report.Rows {
		row := &report.Rows[i]
		if row.Cgroup == user+"/app.slice/adream.service" {
			chromeRow = row
		}
	}
	if chromeRow == nil || chromeRow.Anon != 0 || chromeRow.Process != "chrome" {
		t.Fatalf("отрицательная дельта должна свести anon к нулю без стирания процесса: %+v", chromeRow)
	}
	for i := range groups {
		groups[i].anon += 1 << 20
		writeGroup(groups[i])
	}
	quiet, skipped, err := r.Read(at.Add(3 * time.Minute))
	if err != nil || skipped != nil {
		t.Fatalf("интервал без прироста swap: %v %v", skipped, err)
	}
	if got := quiet.TakeEvictorInterval(); got != nil {
		t.Fatalf("интервал без прироста swap засчитан: %+v", got)
	}
	writeFile(t, filepath.Join(graftBase, "agents.slice", "agents-graft.slice", "memory.current"), "invalid\n")
	failed, skipped, err := r.Read(at.Add(4 * time.Minute))
	if err != nil || skipped == nil || failed.GraftSliceMemKnown {
		t.Fatalf("ошибка чтения graft-слайса должна оставить значение неизвестным: known=%v skipped=%v err=%v", failed.GraftSliceMemKnown, skipped, err)
	}
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestParseDiskstatsFullAndShort(t *testing.T) {
	data := []byte("   7       0 loop0 1 2 3 4 5 6 7 8 9 10 11\n 259       0 nvme0n1 10 0 20 30 40 0 50 60 7 80 90 2 0 0 3 0 4\n")
	got, err := parseDiskstats(data, "nvme0n1")
	if err != nil {
		t.Fatal(err)
	}
	want := diskCounters{readBytes: 20 * 512, writeBytes: 50 * 512, rios: 10, rms: 30, wios: 40, wms: 60, inflight: 7, busyMS: 80, weighted: 90, dios: 2, dms: 3, fios: 0, fms: 4}
	if got != want {
		t.Fatalf("полные diskstats: %+v", got)
	}
	short, err := parseDiskstats([]byte("8 0 sda 1 0 2 3 4 0 5 6 7 8 9\n"), "sda")
	if err != nil {
		t.Fatal(err)
	}
	if short.rios != 1 || short.rms != 3 || short.wios != 4 || short.wms != 6 || short.inflight != 7 || short.busyMS != 8 || short.weighted != 9 || short.dios != 0 || short.fms != 0 {
		t.Fatalf("короткие diskstats: %+v", short)
	}
	if _, err := parseDiskstats(data, "sdz"); err == nil {
		t.Fatal("нет устройства — должна быть ошибка")
	}
}

func TestParsePressureVMStatMemInfo(t *testing.T) {
	some, full, err := parsePressureTotals([]byte("some avg10=0.00 avg60=0.00 avg300=0.00 total=8\nfull avg10=1.50 avg60=0.00 avg300=0.00 total=9\n"))
	if err != nil || some != 8 || full != 9 {
		t.Fatalf("PSI: %d %d %v", some, full, err)
	}
	in, out, maj, err := parseVMStat([]byte("nr_free_pages 1\npswpin 5\npswpout 6\npgmajfault 7\npgmajfault_s 99\n"))
	if err != nil || in != 5 || out != 6 || maj != 7 {
		t.Fatalf("vmstat: %d %d %d %v", in, out, maj, err)
	}
	mem, err := parseMemInfo([]byte("MemTotal:  10 kB\nMemAvailable:  6 kB\nSwapTotal:  9 kB\nSwapFree:  4 kB\nDirty:   2 kB\nWriteback:   3 kB\n"))
	if err != nil || mem != (memInfo{dirty: 2048, writeback: 3072, available: 6144, swapTotal: 9216, swapFree: 4096}) || mem.swapUsed() != 5120 {
		t.Fatalf("meminfo: %+v %v", mem, err)
	}
	if _, err := parseMemInfo([]byte("MemTotal:  10 kB\nDirty:   2 kB\nWriteback:   3 kB\n")); err == nil || !strings.Contains(err.Error(), "найдено 2") {
		t.Fatalf("meminfo без MemAvailable и свопа — ошибка: %v", err)
	}
}

// /proc/pressure/cpu: строки full на старых ядрах нет или она нулевая — только some; без some — ошибка.
func TestParsePressureCPUWithoutFullAndLoadavg(t *testing.T) {
	for name, data := range map[string]string{
		"без full":     "some avg10=12.00 avg60=9.00 avg300=8.00 total=37814016426\n",
		"нулевая full": "some avg10=12.00 avg60=9.00 avg300=8.00 total=37814016426\nfull avg10=0.00 avg60=0.00 avg300=0.00 total=0\n",
	} {
		some, full, err := parsePressureTotals([]byte(data))
		if err != nil || some != 37814016426 || full != 0 {
			t.Errorf("%s: %d %d %v", name, some, full, err)
		}
	}
	for name, data := range map[string]string{"пусто": "", "только full": "full avg10=0.00 total=5\n", "some без total": "some avg10=1.00\n"} {
		if _, _, err := parsePressureTotals([]byte(data)); err == nil {
			t.Errorf("%s: без some нужна ошибка", name)
		}
	}
	n, err := parseLoadavgRunnable([]byte("17.65 16.94 14.02 8/5201 3854786\n"))
	if err != nil || n != 7 {
		t.Fatalf("loadavg: %d %v", n, err)
	}
	for _, bad := range []string{"17.65 16.94 14.02\n", "1 2 3 x/5 9\n", "1 2 3 85201 9\n", "1 2 3 0/5 9\n"} {
		if _, err := parseLoadavgRunnable([]byte(bad)); err == nil {
			t.Errorf("loadavg %q без ошибки", bad)
		}
	}
}

func TestParseProcStatCommWithParensAndSpaces(t *testing.T) {
	st, err := parseProcStat([]byte("123 (odd ) command) S 77 1 1 1 0 0 0 0 17 0 30 40 0 0 0 0 0 0 99 5 6\n"))
	if err != nil {
		t.Fatal(err)
	}
	if string(st.comm) != "odd ) command" || st.ppid != 77 || st.start != 99 || st.maj != 17 {
		t.Fatalf("stat: %+v comm=%q", st, st.comm)
	}
	if _, err := parseProcStat([]byte("1 (x) S 1 2")); err == nil {
		t.Fatal("короткий stat — должна быть ошибка")
	}
}

func TestParseBlockDevicesFollowsHolders(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "nvme0n1", "dev"), "259:0\n")
	writeFile(t, filepath.Join(root, "nvme0n1", "nvme0n1p1", "partition"), "1\n")
	writeFile(t, filepath.Join(root, "nvme0n1", "nvme0n1p6", "partition"), "6\n")
	writeFile(t, filepath.Join(root, "nvme0n1", "nvme0n1p6", "holders", "dm-0"), "")
	writeFile(t, filepath.Join(root, "dm-0", "dev"), "252:0\n")
	writeFile(t, filepath.Join(root, "dm-0", "holders", "dm-1"), "")
	writeFile(t, filepath.Join(root, "dm-1", "dev"), "252:1\n")
	got, err := blockDevices(root, "nvme0n1")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(got, ",") != "259:0,252:0,252:1" {
		t.Fatalf("устройства: %v", got)
	}
	if _, err := blockDevices(root, "sda"); err == nil {
		t.Fatal("нет диска — должна быть ошибка")
	}
}

// Буферная запись на LUKS учитывается в io.stat на диске и на dm одинаково, O_DIRECT — почти только на dm:
// по каждому полю берётся наибольшая дельта, а не сумма и не один диск.
func TestParseIOStatMaxOverDiskAndDM(t *testing.T) {
	root := t.TempDir()
	leaf := filepath.Join(root, "user.slice", "agent-s-1.scope")
	writeFile(t, filepath.Join(leaf, "cgroup.procs"), "1\n")
	for _, name := range []string{"io.pressure", "memory.pressure"} {
		writeFile(t, filepath.Join(leaf, name), "some avg10=0 total=0\nfull avg10=0 total=0\n")
	}
	stat := func(disk, dm string) {
		writeFile(t, filepath.Join(leaf, "io.stat"), "7:0 rbytes=1 wbytes=999999 rios=1 wios=1\n259:0 "+disk+"\n252:0 "+dm+"\n")
	}
	stat("rbytes=0 wbytes=0 rios=0 wios=0", "rbytes=0 wbytes=0 rios=0 wios=0")
	r := newCgroupReader(root, []string{"259:0", "252:0"})
	defer r.close()
	now := time.Now()
	if skipped, err := r.read(&Step{At: now}); err != nil || skipped != nil {
		t.Fatal(err, skipped)
	}
	// буферно 100 на обоих, O_DIRECT 1500 через dm (на диске — 47), чтение только на диске
	stat("rbytes=30 wbytes=147 rios=3 wios=60", "rbytes=0 wbytes=1600 rios=0 wios=50")
	s := Step{At: now.Add(time.Second)}
	if skipped, err := r.read(&s); err != nil || skipped != nil {
		t.Fatal(err, skipped)
	}
	if len(s.Cgroups) != 1 {
		t.Fatalf("листья: %+v", s.Cgroups)
	}
	if g := s.Cgroups[0]; g.WriteBytes != 1600 || g.ReadBytes != 30 || g.WriteOps != 60 || g.ReadOps != 3 || g.Path != "/user.slice/agent-s-1.scope" {
		t.Fatalf("io.stat по устройствам: %+v", g)
	}
}

func TestParseSnapshotSkipsBrokenAndUnfinishedLines(t *testing.T) {
	var buf bytes.Buffer
	at := time.Date(2026, 10, 28, 15, 0, 0, 0, time.Local)
	if err := WriteRecord(&buf, Record{Kind: KindStep, Step: Step{At: at, IOFullUS: 100}}); err != nil {
		t.Fatal(err)
	}
	buf.WriteString("broken json\n{\"k\":\"x\",\"at\":\"2026-10-28T15:00:00Z\"}\n")
	if err := WriteRecord(&buf, Record{Kind: KindDetail, Step: Step{At: at, Processes: []Process{{PID: 1, Comm: "dd", WriteBytes: 5}}}}); err != nil {
		t.Fatal(err)
	}
	buf.WriteString(`{"k":"s","at":"2026-10-28T15:00:01`) // файл ещё пишется
	var got []Record
	warnings := 0
	if err := ParseSnapshot(&buf, func(r Record) { got = append(got, r) }, func(error) { warnings++ }); err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].IOFullUS != 100 || got[1].Kind != KindDetail || got[1].Processes[0].Comm != "dd" || warnings != 2 {
		t.Fatalf("записи %+v, предупреждений %d", got, warnings)
	}
}

func TestDeltaFastCounterReset(t *testing.T) {
	root := t.TempDir()
	write := func(ioFull, swapIn, written, cpuSome, runnable int) {
		writeFile(t, filepath.Join(root, "pressure", "io"), "some avg10=0 total=1\nfull avg10=0 total="+strconv.Itoa(ioFull)+"\n")
		writeFile(t, filepath.Join(root, "pressure", "memory"), "some avg10=0 total=1\nfull avg10=0 total=1\n")
		writeFile(t, filepath.Join(root, "pressure", "cpu"), "some avg10=0 total="+strconv.Itoa(cpuSome)+"\n")
		writeFile(t, filepath.Join(root, "loadavg"), "1.00 2.00 3.00 "+strconv.Itoa(runnable)+"/5201 77\n")
		writeFile(t, filepath.Join(root, "vmstat"), "pswpin "+strconv.Itoa(swapIn)+"\npswpout 0\npgmajfault 0\n")
		writeFile(t, filepath.Join(root, "diskstats"), "259 0 nvme0n1 0 0 0 0 0 0 "+strconv.Itoa(written)+" 0 0 0 0\n")
	}
	write(1000, 10, 8, 500, 3)
	r := newFastReader(root, "nvme0n1", "", "")
	defer r.Close()
	now := time.Now()
	if s, err := r.Read(now); err != nil || s.IOFullUS != 0 {
		t.Fatalf("первое чтение — точка отсчёта: %+v %v", s, err)
	}
	write(61000, 4, 16, 12500, 18)
	s, err := r.Read(now.Add(100 * time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	if s.IOFullUS != 60000 || s.SwapIn != 0 || s.WriteBytes != 8*512 || s.CPUSomeUS != 12000 || s.Runnable != 17 { // 18 в loadavg без читающего потока
		t.Fatalf("дельты (своп сброшен), CPU some — дельта, runnable — моментальное: %+v", s)
	}
}

func TestFastReaderReadsRootIOStatVRateAndKeepsMissingUnknown(t *testing.T) {
	procRoot, cgroupRoot, blockRoot := t.TempDir(), t.TempDir(), t.TempDir()
	writeFile(t, filepath.Join(blockRoot, "nvme0n1", "dev"), "259:0\n")
	write := func(vrate string) {
		writeFile(t, filepath.Join(procRoot, "pressure", "io"), "some avg10=0 total=1\nfull avg10=0 total=1\n")
		writeFile(t, filepath.Join(procRoot, "pressure", "memory"), "some avg10=0 total=1\nfull avg10=0 total=1\n")
		writeFile(t, filepath.Join(procRoot, "pressure", "cpu"), "some avg10=0 total=1\n")
		writeFile(t, filepath.Join(procRoot, "loadavg"), "1 1 1 1/2 1\n")
		writeFile(t, filepath.Join(procRoot, "vmstat"), "pswpin 0\npswpout 0\npgmajfault 0\n")
		writeFile(t, filepath.Join(procRoot, "diskstats"), "259 0 nvme0n1 0 0 0 0 0 0 0 0 0 0 0\n")
		writeFile(t, filepath.Join(cgroupRoot, "io.stat"), "259:0 rbytes=0 wbytes=0 cost.vrate="+vrate+"\n")
	}
	write("30.00")
	r, err := NewFastReaderWithCgroup(procRoot, blockRoot, "nvme0n1", cgroupRoot)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if _, err := r.Read(time.Now()); err != nil {
		t.Fatal(err)
	}
	write("29.50")
	s, err := r.Read(time.Now().Add(time.Second))
	if err != nil || s.VRate == nil || *s.VRate != 29.5 {
		t.Fatalf("vrate быстрым шагом: %+v, err=%v", s, err)
	}
	writeFile(t, filepath.Join(cgroupRoot, "io.stat"), "259:0 rbytes=0 wbytes=0\n")
	s, err = r.Read(time.Now().Add(2 * time.Second))
	if err != nil || s.VRate != nil {
		t.Fatalf("без cost.vrate ожидали нет данных: %+v, err=%v", s, err)
	}
	writeFile(t, filepath.Join(cgroupRoot, "io.stat"), "259:0 rbytes=0 wbytes=0 cost.vrate=oops\n")
	s, err = r.Read(time.Now().Add(3 * time.Second))
	if err != nil || s.VRate != nil || r.LastVRateError() == nil {
		t.Fatalf("ошибка наблюдения должна быть нефатальной и сообщаемой: %+v, read=%v vrate=%v", s, err, r.LastVRateError())
	}
	missingRoot := t.TempDir()
	missing, err := NewFastReaderWithCgroup(procRoot, blockRoot, "nvme0n1", missingRoot)
	if err != nil {
		t.Fatal(err)
	}
	defer missing.Close()
	if _, err := missing.Read(time.Now().Add(4 * time.Second)); err != nil || missing.LastVRateError() == nil {
		t.Fatalf("ошибка чтения io.stat должна быть нефатальной: read=%v vrate=%v", err, missing.LastVRateError())
	}
}

// fakeProc — /proc с процессами: pid → stat и io.
type fakeProc struct {
	t    *testing.T
	root string
}

func (p fakeProc) set(pid, ppid int, start uint64, comm string, read, write, majflt int64) {
	dir := filepath.Join(p.root, strconv.Itoa(pid))
	writeFile(p.t, filepath.Join(dir, "stat"), strconv.Itoa(pid)+" ("+comm+") S "+strconv.Itoa(ppid)+" 1 1 1 0 0 0 0 "+strconv.FormatInt(majflt, 10)+" 0 0 0 0 0 0 0 0 0 "+strconv.FormatUint(start, 10)+" 0\n")
	writeFile(p.t, filepath.Join(dir, "io"), "rchar: 1\nread_bytes: "+strconv.FormatInt(read, 10)+"\nwrite_bytes: "+strconv.FormatInt(write, 10)+"\n")
	writeFile(p.t, filepath.Join(dir, "cgroup"), "0::/user.slice/agent-s-"+strconv.Itoa(pid)+".scope\n")
}

func (p fakeProc) setThreadStat(pid, ppid int, start uint64, comm string, flags uint64, utime, stime int64) {
	fields := make([]string, 21)
	for i := range fields {
		fields[i] = "0"
	}
	fields[0] = "S"
	fields[1] = strconv.Itoa(ppid)
	fields[6] = strconv.FormatUint(flags, 10)
	fields[9] = "0"
	fields[11] = strconv.FormatInt(utime, 10)
	fields[12] = strconv.FormatInt(stime, 10)
	fields[19] = strconv.FormatUint(start, 10)
	writeFile(p.t, filepath.Join(p.root, strconv.Itoa(pid), "stat"), strconv.Itoa(pid)+" ("+comm+") "+strings.Join(fields, " ")+"\n")
}

func (p fakeProc) remove(pid int) {
	if err := os.RemoveAll(filepath.Join(p.root, strconv.Itoa(pid))); err != nil {
		p.t.Fatal(err)
	}
}

func readPass(t *testing.T, r *processReader, at time.Time) map[int]Process {
	t.Helper()
	s := Step{At: at}
	if skipped, err := r.read(&s); err != nil || skipped != nil {
		t.Fatal(err, skipped)
	}
	out := map[int]Process{}
	for _, p := range s.Processes {
		out[p.PID] = p
	}
	return out
}

// bash ушёл, и его pid занят новым процессом в том же проходе, а внук bash ушёл ещё до списка pid: вычет внука
// доходит до деда, а не к новому процессу на pid bash.
func TestReusedParentPIDCarriesGrandchildExitToGrandparent(t *testing.T) {
	fp := fakeProc{t, t.TempDir()}
	fp.set(10, 1, 100, "make", 0, 0, 0)
	fp.set(20, 10, 200, "bash", 0, 0, 0)
	fp.set(30, 20, 300, "cc", 0, 0, 0)
	r := newProcessReader(fp.root)
	defer r.close()
	now := time.Now()
	readPass(t, r, now)
	fp.set(30, 20, 300, "cc", 0, 4096, 0)
	readPass(t, r, now.Add(time.Second))
	fp.remove(30)
	fp.set(20, 1, 250, "sleep", 0, 100, 0) // pid bash занят новым процессом
	fp.set(10, 1, 100, "make", 0, 4096, 0) // wait() отдал деду итог bash вместе с внуком
	got := readPass(t, r, now.Add(2*time.Second))
	if p := got[10]; p.WriteBytes != 0 {
		t.Fatalf("дед получил запись внука повторно: %+v", p)
	}
	if p := got[20]; p.WriteBytes != 100 || p.Children {
		t.Fatalf("новый процесс на pid bash получил чужой вычет: %+v", p)
	}
}

func TestDeltaProcessNewReusedAndGone(t *testing.T) {
	fp := fakeProc{t, t.TempDir()}
	fp.set(10, 1, 100, "bash", 0, 1000, 0)
	r := newProcessReader(fp.root)
	defer r.close()
	now := time.Now()
	if got := readPass(t, r, now); len(got) != 0 {
		t.Fatalf("первый проход — точка отсчёта: %+v", got)
	}
	fp.set(10, 1, 100, "bash", 0, 1500, 2)
	fp.set(20, 10, 150, "dd", 0, 700, 0) // родился после прошлого прохода: счётчики целиком его
	got := readPass(t, r, now.Add(time.Second))
	if got[10].WriteBytes != 500 || got[10].Majflt != 2 || got[20].WriteBytes != 700 || got[20].Comm != "dd" || got[20].Cgroup != "/user.slice/agent-s-20.scope" {
		t.Fatalf("дельты: %+v", got)
	}
	fp.set(20, 10, 160, "cc", 0, 30, 0) // pid переиспользован: другой starttime
	got = readPass(t, r, now.Add(2*time.Second))
	if got[20].Comm != "cc" || got[20].WriteBytes != 30 || got[20].Start != 160 {
		t.Fatalf("переиспользованный pid: %+v", got)
	}
	fp.remove(20)
	if got = readPass(t, r, now.Add(3*time.Second)); len(got) != 0 {
		t.Fatalf("исчезнувший процесс: %+v", got)
	}
}

func TestCleanerCPUAndPIDChange(t *testing.T) {
	fp := fakeProc{t, t.TempDir()}
	fp.set(10, 2, 100, "btrfs-cleaner", 0, 0, 0)
	fp.setThreadStat(10, 2, 100, "btrfs-cleaner", 0, 0, 5)
	fp.set(20, 1, 200, "btrfs-cleaner", 0, 0, 0)
	fp.setThreadStat(20, 1, 200, "btrfs-cleaner", 0, 0, 5) // тот же comm, но не поток ядра
	fp.set(21, 1, 210, "btrfs-cleaner", 0, 0, 0)
	fp.setThreadStat(21, 1, 210, "btrfs-cleaner", kernelThreadFlag, 0, 5)
	r := newProcessReader(fp.root)
	defer r.close()
	now := time.Now()
	pass := func(at time.Time) Step {
		t.Helper()
		s := Step{At: at}
		if skipped, err := r.read(&s); err != nil || skipped != nil {
			t.Fatal(err, skipped)
		}
		return s
	}
	if got := pass(now).CleanerMS; got != 0 {
		t.Fatalf("первый проход — точка отсчёта: cleaner %d мс", got)
	}
	fp.setThreadStat(10, 2, 100, "btrfs-cleaner", 0, 0, 25)
	fp.setThreadStat(20, 1, 200, "btrfs-cleaner", 0, 0, 25)
	fp.setThreadStat(21, 1, 210, "btrfs-cleaner", kernelThreadFlag, 7, 25)
	if got := pass(now.Add(time.Second)).CleanerMS; got != 470 {
		t.Fatalf("дельта utime+stime для ppid=2 и PF_KTHREAD, обычный процесс исключён: cleaner %d мс", got)
	}
	fp.remove(10)
	fp.set(11, 2, 101, "btrfs-cleaner", 0, 0, 0)
	fp.setThreadStat(11, 2, 101, "btrfs-cleaner", 0, 0, 500)
	if got := pass(now.Add(2 * time.Second)).CleanerMS; got != 0 {
		t.Fatalf("новый pid должен начать с нуля: cleaner %d мс", got)
	}
}

func TestCleanerStatErrorKeepsOtherProcesses(t *testing.T) {
	fp := fakeProc{t, t.TempDir()}
	fp.set(10, 2, 100, "btrfs-cleaner", 0, 0, 0)
	fp.setThreadStat(10, 2, 100, "btrfs-cleaner", 0, 0, 1)
	fp.set(30, 1, 300, "dd", 0, 100, 0)
	r := newProcessReader(fp.root)
	defer r.close()
	now := time.Now()
	readPass(t, r, now)
	writeFile(t, filepath.Join(fp.root, "10", "stat"), "malformed\n")
	fp.set(30, 1, 300, "dd", 0, 500, 0)
	s := Step{At: now.Add(time.Second)}
	skipped, err := r.read(&s)
	if err != nil || skipped == nil {
		t.Fatalf("stat ошибка должна быть skipped: %v %v", err, skipped)
	}
	for _, p := range s.Processes {
		if p.PID == 30 && p.WriteBytes == 400 {
			return
		}
	}
	t.Fatalf("ошибка cleaner повредила запись другого процесса: %+v", s.Processes)
}

// Два dd подряд из одного bash: у каждого свой I/O под своим pid; скачок родителя при wait() —
// родителю за вычетом уже учтённого у детей, с пометкой «+дети».
func TestDeltaChildExitParentKeepsJumpMarked(t *testing.T) {
	fp := fakeProc{t, t.TempDir()}
	fp.set(10, 1, 100, "bash", 0, 0, 0)
	fp.set(11, 10, 101, "dd", 0, 0, 0)
	r := newProcessReader(fp.root)
	defer r.close()
	now := time.Now()
	var details []Step
	pass := func(i int) map[int]Process {
		t.Helper()
		s := Step{At: now.Add(time.Duration(i) * time.Second)}
		if skipped, err := r.read(&s); err != nil || skipped != nil {
			t.Fatal(err, skipped)
		}
		details = append(details, s)
		out := map[int]Process{}
		for _, p := range s.Processes {
			out[p.PID] = p
		}
		return out
	}
	pass(0)
	fp.set(11, 10, 101, "dd", 0, 600<<20, 0)
	if got := pass(1); got[11].WriteBytes != 600<<20 || got[11].Comm != "dd" {
		t.Fatalf("первый dd (comm — после чтения io тем же буфером): %+v", got[11])
	}
	fp.remove(11)
	fp.set(10, 1, 100, "bash", 0, 1000<<20, 0) // 600 уже учтены у первого dd
	fp.set(12, 10, 102, "dd", 0, 300<<20, 0)   // второй dd родился после прохода: счётчики целиком
	got := pass(2)
	if p := got[10]; p.WriteBytes != 400<<20 || !p.Children || got[12].WriteBytes != 300<<20 || got[11].PID != 0 {
		t.Fatalf("скачок родителя и второй dd: %+v", got)
	}
	fp.remove(12)
	fp.set(10, 1, 100, "bash", 0, 1350<<20, 0)
	if p := pass(3)[10]; p.WriteBytes != 50<<20 || !p.Children {
		t.Fatalf("после второго dd: %+v", p)
	}
	fp.set(10, 1, 100, "bash", 0, 1351<<20, 0)
	if p := pass(4)[10]; p.WriteBytes != 1<<20 || p.Children {
		t.Fatalf("дальше I/O родителя — без пометки: %+v", p)
	}
	c := SumCulprits(details)
	if c.ProcWrite["dd(11)"] != 600<<20 || c.ProcWrite["dd(12)"] != 300<<20 || c.ProcWrite["bash(10)+дети"] != 451<<20 {
		t.Fatalf("итог: %v", c.ProcWrite)
	}
}

func TestProcessCommandAndCWDStoredInCulpritsAfterExit(t *testing.T) {
	fp := fakeProc{t, t.TempDir()}
	fp.set(10, 1, 100, "dd", 0, 0, 0)
	dir := filepath.Join(fp.root, "10")
	writeFile(t, filepath.Join(dir, "cmdline"), "dd\x00--write\x00")
	if err := os.Symlink("/workspace/project", filepath.Join(dir, "cwd")); err != nil {
		t.Fatal(err)
	}
	r := newProcessReader(fp.root)
	defer r.close()
	now := time.Now()
	readPass(t, r, now)
	fp.set(10, 1, 100, "dd", 0, 4096, 0)
	detail := Step{At: now.Add(time.Second)}
	if skipped, err := r.read(&detail); err != nil || skipped != nil {
		t.Fatal(err, skipped)
	}
	if len(detail.Processes) != 1 || detail.Processes[0].Cmdline != "dd --write" || detail.Processes[0].CWD != "/workspace/project" {
		t.Fatalf("метаданные топа: %+v", detail.Processes)
	}
	fp.remove(10)
	culprits := SumCulprits([]Step{detail})
	info, ok := culprits.ProcessDetails["dd(10)"]
	if !ok || info.Cmdline != "dd --write" || info.CWD != "/workspace/project" {
		t.Fatalf("метаданные виновника после выхода: %+v", culprits.ProcessDetails)
	}
}

func TestProcessCommandReadErrorKeepsProcessAndSkipsRetry(t *testing.T) {
	fp := fakeProc{t, t.TempDir()}
	fp.set(10, 1, 100, "dd", 0, 0, 0)
	if err := os.Mkdir(filepath.Join(fp.root, "10", "cmdline"), 0o700); err != nil {
		t.Fatal(err)
	}
	r := newProcessReader(fp.root)
	defer r.close()
	now := time.Now()
	readPass(t, r, now)
	fp.set(10, 1, 100, "dd", 0, 4096, 0)
	detail := Step{At: now.Add(time.Second)}
	skipped, err := r.read(&detail)
	if err != nil || skipped == nil {
		t.Fatalf("ошибка cmdline должна попасть в пропуски: skipped=%v err=%v", skipped, err)
	}
	if len(detail.Processes) != 1 || detail.Processes[0].PID != 10 || detail.Processes[0].WriteBytes != 4096 || detail.Processes[0].Cmdline != "" {
		t.Fatalf("процесс с ошибкой cmdline должен остаться в топе: %+v", detail.Processes)
	}
	if e := r.procs[10]; e == nil || !e.cmdlineRead {
		t.Fatal("ошибка cmdline не закэширована")
	}
	fp.set(10, 1, 100, "dd", 0, 8192, 0)
	if skipped, err = r.read(&Step{At: now.Add(2 * time.Second)}); err != nil || skipped != nil {
		t.Fatalf("сбойное чтение не должно повторяться: skipped=%v err=%v", skipped, err)
	}
}

func TestProcessCommandWithoutCWDPermission(t *testing.T) {
	fp := fakeProc{t, t.TempDir()}
	fp.set(10, 1, 100, "dd", 0, 0, 0)
	dir := filepath.Join(fp.root, "10")
	writeFile(t, filepath.Join(dir, "cmdline"), "dd\x00--read\x00")
	r := newProcessReader(fp.root)
	defer r.close()
	r.readlink = func(path string) (string, error) {
		if filepath.Base(path) == "cwd" {
			return "", os.ErrPermission
		}
		return os.Readlink(path)
	}
	now := time.Now()
	readPass(t, r, now)
	fp.set(10, 1, 100, "dd", 0, 1024, 0)
	detail := Step{At: now.Add(time.Second)}
	if skipped, err := r.read(&detail); err != nil || skipped != nil {
		t.Fatal(err, skipped)
	}
	if len(detail.Processes) != 1 || detail.Processes[0].Cmdline != "dd --read" || detail.Processes[0].CWD != "" {
		t.Fatalf("команда без cwd: %+v", detail.Processes)
	}
}

// Процесс с битым stat пропускается в этом проходе, остальные считаются.
func TestDeltaProcessErrorSkipsOnlyIt(t *testing.T) {
	fp := fakeProc{t, t.TempDir()}
	fp.set(10, 1, 100, "bash", 0, 0, 0)
	fp.set(11, 1, 101, "dd", 0, 0, 0)
	r := newProcessReader(fp.root)
	defer r.close()
	now := time.Now()
	readPass(t, r, now)
	fp.set(10, 1, 100, "bash", 0, 5, 0)
	writeFile(t, filepath.Join(fp.root, "11", "stat"), "мусор\n")
	s := Step{At: now.Add(time.Second)}
	skipped, err := r.read(&s)
	if err != nil || skipped == nil || !strings.Contains(skipped.Error(), "пропущено процессов: 1") {
		t.Fatalf("ошибка одного процесса: skipped=%v err=%v", skipped, err)
	}
	if len(s.Processes) != 1 || s.Processes[0].PID != 10 || s.Processes[0].WriteBytes != 5 {
		t.Fatalf("остальные должны считаться: %+v", s.Processes)
	}
	fp.set(11, 1, 101, "dd", 0, 70, 0)
	if p := readPass(t, r, now.Add(2*time.Second))[11]; p.WriteBytes != 70 {
		t.Fatalf("после починки — дельта от прежних счётчиков: %+v", p)
	}
}

func TestCaseProcessDetailsOnlyForTopProcesses(t *testing.T) {
	cfg := Default()
	r := NewRecorder(cfg)
	at := time.Now()
	processes := make([]Process, 6)
	for i := range processes {
		pid := i + 1
		processes[i] = Process{PID: pid, Start: uint64(pid), Comm: fmt.Sprintf("p%d", pid),
			WriteBytes: int64(100 - i), ReadBytes: int64(200 - i), Cmdline: fmt.Sprintf("p%d --arg", pid), Cgroup: "/user.slice/agent-sess1.scope"}
	}
	r.ring.Add(Record{Kind: KindDetail, Step: Step{At: at, Processes: processes}})
	c := Case{Start: at, End: at, DurMS: 1000}
	r.finish(&c)
	if c.Culprits == nil || len(c.Culprits.ProcWrite) != caseTop || len(c.Culprits.ProcRead) != caseTop {
		t.Fatalf("ранжирование: %+v", c.Culprits)
	}
	if _, ok := c.Culprits.ProcessDetails["p6(6)"]; ok {
		t.Fatalf("детали процесса вне топа сохранены: %+v", c.Culprits.ProcessDetails)
	}
	if len(c.Culprits.ProcessDetails) != caseTop {
		t.Fatalf("детали только для топа записи/чтения: %+v", c.Culprits.ProcessDetails)
	}
	// мера главной — запись её процессов: без неё шапка письма не сравнит главную с ядром
	if c.Culprits.Main != "/user.slice/agent-sess1.scope" || c.Culprits.MainValue != 100+99+98+97+96+95 {
		t.Fatalf("главная и её мера: %q %d", c.Culprits.Main, c.Culprits.MainValue)
	}
}

// Имя процесса — по последнему comm: обёртка с exec (timeout → dd) видна командой.
func TestDeltaCulpritNameLastComm(t *testing.T) {
	details := []Step{{Processes: []Process{{PID: 5, Start: 1, Comm: "timeout", WriteBytes: 1}}},
		{Processes: []Process{{PID: 5, Start: 1, Comm: "dd", WriteBytes: 2}}}}
	if c := SumCulprits(details); c.ProcWrite["dd(5)"] != 3 || len(c.ProcWrite) != 1 {
		t.Fatalf("имя по последнему comm: %v", c.ProcWrite)
	}
}

func TestParseProcIOSubtractsCancelledWrites(t *testing.T) {
	rchar, wchar, read, write, err := parseProcIO([]byte("rchar: 1\nwchar: 2\nread_bytes: 10\nwrite_bytes: 100\ncancelled_write_bytes: 40\n"))
	if err != nil || rchar != 1 || wchar != 2 || read != 10 || write != 60 {
		t.Fatalf("io: %d %d %d %d %v", rchar, wchar, read, write, err)
	}
	if _, _, _, write, _ := parseProcIO([]byte("write_bytes: 10\ncancelled_write_bytes: 40\n")); write != 0 {
		t.Fatalf("отменённых больше записанных: %d", write)
	}
}

func TestKernelCloneWriterAttribution(t *testing.T) {
	start := time.Unix(100, 0)
	end := start.Add(2 * time.Second)
	step := func(at time.Time, pid int, wchar, rchar, write int64, present bool) Step {
		s := Step{At: at, Processes: []Process{{PID: pid, Start: uint64(pid), Comm: "copy", WChar: wchar, RChar: rchar, WriteBytes: write}}}
		if wchar != 0 || rchar != 0 {
			s.processIO = []Process{s.Processes[0]}
		}
		if present {
			s.processSeen = []procID{{pid: pid, start: uint64(pid)}}
		}
		return s
	}
	rows := []Step{
		step(start.Add(-time.Second), 1, 0, 0, 0, true),
		step(start, 1, 0, 0, 0, true),
		step(start.Add(time.Second), 1, 150<<20, 1<<20, 0, true),
		step(end, 1, 150<<20, 1<<20, 1<<20, true),
		step(end.Add(time.Second), 1, 0, 0, 0, true),
	}
	interval := func(time.Time) time.Duration { return time.Second }
	got, others := kernelCloneWriters(&Culprit{DeviceWrite: 1000, KernelWrite: 700}, rows, start, end, interval)
	if len(got) != 1 || others != 0 || got[0].Name != "copy(1)" || got[0].WChar != 300<<20 {
		t.Fatalf("clone candidates = %+v", got)
	}
	small := []Step{
		step(start.Add(-time.Second), 1, 0, 0, 0, true),
		step(start, 1, 0, 0, 0, true),
		step(start.Add(time.Second), 1, 127<<20, 1<<20, 0, true),
		step(end, 1, 128<<20, 1<<20, 0, true),
		step(end.Add(time.Second), 1, 0, 0, 0, true),
	}
	if got, _ := cloneWriters(small, start, end, interval); len(got) != 0 {
		t.Fatalf("below-threshold candidates = %+v", got)
	}
	if got, _ := kernelCloneWriters(&Culprit{DeviceWrite: 1000, KernelWrite: 695, MainValue: 100}, rows, start, end, interval); len(got) != 0 {
		t.Fatalf("small kernel share candidates = %+v", got)
	}
	if got, _ := kernelCloneWriters(&Culprit{DeviceWrite: 1000, KernelWrite: 700, Main: "/user.slice/main", MainValue: 100}, rows, start, end, interval); len(got) != 1 {
		t.Fatalf("clone with a main cause = %+v", got)
	}
	ordinary := append([]Step(nil), rows...)
	ordinary[2].processIO = append([]Process(nil), rows[2].processIO...)
	ordinary[3].processIO = append([]Process(nil), rows[3].processIO...)
	ordinary[2].Processes[0].WriteBytes = 150 << 20
	ordinary[3].Processes[0].WriteBytes = 150 << 20
	ordinary[2].processIO[0].WriteBytes = 150 << 20
	ordinary[3].processIO[0].WriteBytes = 150 << 20
	if got, _ := cloneWriters(ordinary, start, end, interval); len(got) != 0 {
		t.Fatalf("ordinary write candidates = %+v", got)
	}
	equality := append([]Step(nil), rows...)
	equality[2].processIO = append([]Process(nil), rows[2].processIO...)
	equality[3].processIO = append([]Process(nil), rows[3].processIO...)
	equality[2].processIO[0].WriteBytes = 15 << 20
	equality[3].processIO[0].WriteBytes = 15 << 20
	if got, _ := cloneWriters(equality, start, end, interval); len(got) != 0 {
		t.Fatalf("10%% write boundary was accepted: %+v", got)
	}
	pipe := append([]Step(nil), rows...)
	pipe[2].processIO = append([]Process(nil), rows[2].processIO...)
	pipe[3].processIO = append([]Process(nil), rows[3].processIO...)
	pipe[2].Processes[0].RChar = 150 << 20
	pipe[3].Processes[0].RChar = 150 << 20
	pipe[2].processIO[0].RChar = 150 << 20
	pipe[3].processIO[0].RChar = 150 << 20
	pipe[2].Processes[0].WriteBytes = 0
	pipe[3].Processes[0].WriteBytes = 0
	pipe[2].processIO[0].WriteBytes = 0
	pipe[3].processIO[0].WriteBytes = 0
	if got, _ := cloneWriters(pipe, start, end, interval); len(got) != 1 || 2*got[0].RChar < got[0].WChar {
		t.Fatalf("pipe candidate = %+v", got)
	}
	vanished := rows[:3]
	if got, _ := cloneWriters(vanished, start, end, interval); len(got) != 0 {
		t.Fatalf("vanished process candidates = %+v", got)
	}
	endOnly := append([]Step(nil), rows[:4]...)
	endOnly = append(endOnly, step(end.Add(time.Second), 1, 0, 0, 0, false))
	if got, _ := cloneWriters(endOnly, start, end, interval); len(got) != 0 {
		t.Fatalf("process observed at end but absent after it = %+v", got)
	}
	reused := append([]Step(nil), rows...)
	reused[len(reused)-1].processSeen = []procID{{pid: 1, start: 2}}
	if got, _ := cloneWriters(reused, start, end, interval); len(got) != 0 {
		t.Fatalf("reused pid without matching starttime candidates = %+v", got)
	}
	boundary := []Step{
		step(start.Add(-time.Second), 1, 0, 0, 0, true),
		step(start, 1, 0, 0, 0, true),
		step(start.Add(time.Second), 1, 150<<20, 0, 0, true),
		step(end, 1, 100<<20, 0, 0, true),
		step(end.Add(time.Second), 1, 10<<20, 0, 0, true),
	}
	got, _ = cloneWriters(boundary, start, end, func(at time.Time) time.Duration {
		if at.Equal(end.Add(time.Second)) {
			return 2 * time.Second
		}
		return time.Second
	})
	if len(got) != 1 || got[0].WChar != 260<<20 {
		t.Fatalf("overlapping boundary interval was omitted: %+v", got)
	}
}

func TestKernelCloneWriterCountsActivityOutsideTopAndAcrossSteps(t *testing.T) {
	start, end := time.Unix(2000, 0), time.Unix(2002, 0)
	var steps []Step
	for i := range 6 {
		pid := i + 1
		p := Process{PID: pid, Start: uint64(pid), Comm: fmt.Sprintf("p%d", pid), WriteBytes: 1}
		steps = append(steps, Step{At: start.Add(-time.Second), processSeen: []procID{{pid: pid, start: uint64(pid)}}})
		if i == 0 {
			p.WChar = 300 << 20
			p.WriteBytes = 100 << 20
		}
		s := Step{At: start.Add(time.Second), Processes: []Process{{PID: pid, Start: uint64(pid), Comm: p.Comm, WriteBytes: 500 << 20}}, processSeen: []procID{{pid: pid, start: uint64(pid)}}}
		if i == 0 {
			s.processIO = []Process{p} // candidate is outside the five larger writers in Processes
		}
		steps = append(steps, s)
		steps = append(steps, Step{At: end.Add(time.Second), processSeen: []procID{{pid: pid, start: uint64(pid)}}})
	}
	got, _ := cloneWriters(steps, start, end, func(time.Time) time.Duration { return time.Second })
	if len(got) != 0 {
		t.Fatalf("candidate whose write delta was omitted by top was called a clone: %+v", got)
	}

	steps = []Step{
		{At: start, processSeen: []procID{{pid: 41, start: 900}}},
		{At: start.Add(time.Second), processSeen: []procID{{pid: 41, start: 900}}, processIO: []Process{{PID: 41, Start: 900, Comm: "pipe", RChar: 300 << 20}}},
		{At: end, processSeen: []procID{{pid: 41, start: 900}}, processIO: []Process{{PID: 41, Start: 900, Comm: "pipe", WChar: 300 << 20}}},
		{At: end.Add(time.Second), processSeen: []procID{{pid: 41, start: 900}}},
	}
	got, _ = cloneWriters(steps, start, end, func(time.Time) time.Duration { return time.Second })
	if len(got) != 1 || got[0].RChar != 300<<20 || 2*got[0].RChar < got[0].WChar {
		t.Fatalf("rchar from read-only interval was lost: %+v", got)
	}
}

func TestKernelCloneWriterUsesObservedIdleBoundaryProcess(t *testing.T) {
	fp := fakeProc{t: t, root: t.TempDir()}
	at := time.Unix(1000, 0)
	r := newProcessReader(fp.root)
	defer r.close()
	read := func(when time.Time) Step {
		t.Helper()
		var s Step
		s.At = when
		if skipped, err := r.read(&s); err != nil || skipped != nil {
			t.Fatalf("read fake proc: %v, %v", err, skipped)
		}
		return s
	}
	setIO := func(rchar, wchar, write int64) {
		writeFile(t, filepath.Join(fp.root, "41", "io"), "rchar: "+strconv.FormatInt(rchar, 10)+"\nwchar: "+strconv.FormatInt(wchar, 10)+"\nread_bytes: 0\nwrite_bytes: "+strconv.FormatInt(write, 10)+"\n")
	}
	steps := []Step{read(at.Add(-time.Second))}
	fp.set(41, 1, 900, "copy", 0, 0, 0)
	steps = append(steps, read(at)) // ровно на start — исходное наблюдение
	setIO((300<<20)+1, 0, 0)
	steps = append(steps, read(at.Add(time.Second))) // чтение без записи wchar
	setIO((300<<20)+1, 300<<20, 1<<20)
	steps = append(steps, read(at.Add(2*time.Second)))
	setIO((300<<20)+1, 300<<20, 1<<20)
	steps = append(steps, read(at.Add(3*time.Second))) // после окна опять без прироста
	if len(steps[1].Processes) != 0 || len(steps[2].Processes) != 0 || len(steps[4].Processes) != 0 {
		t.Fatalf("нулевые дельты попали в Process: %+v %+v %+v", steps[1].Processes, steps[2].Processes, steps[4].Processes)
	}
	got, _ := cloneWriters(steps, at, at.Add(2*time.Second), func(time.Time) time.Duration { return time.Second })
	if len(got) != 1 || got[0].Name != "copy(41)" || got[0].WChar != 300<<20 || got[0].RChar != 300<<20 {
		t.Fatalf("observer did not retain idle boundary presence: %+v", got)
	}
}

func TestKernelCloneWriterCountsCandidateOutsideTopFromFakeProc(t *testing.T) {
	fp := fakeProc{t: t, root: t.TempDir()}
	at := time.Unix(1500, 0)
	r := newProcessReader(fp.root)
	defer r.close()
	for pid := 1; pid <= 6; pid++ {
		fp.set(pid, 1, uint64(900+pid), fmt.Sprintf("p%d", pid), 0, 0, 0)
	}
	read := func(when time.Time) Step {
		t.Helper()
		var s Step
		s.At = when
		if skipped, err := r.read(&s); err != nil || skipped != nil {
			t.Fatalf("read fake proc: %v, %v", err, skipped)
		}
		return s
	}
	steps := []Step{read(at)}
	for pid := 1; pid <= 6; pid++ {
		wchar, write := int64(0), int64(500<<20)
		if pid == 1 {
			wchar, write = 300<<20, 100<<20
		}
		writeFile(t, filepath.Join(fp.root, strconv.Itoa(pid), "io"), fmt.Sprintf("rchar: 0\nwchar: %d\nread_bytes: 0\nwrite_bytes: %d\n", wchar, write))
	}
	active := read(at.Add(time.Second))
	steps = append(steps, active, read(at.Add(2*time.Second)))
	if len(active.Processes) != 5 {
		t.Fatalf("top should omit one of six writers: %d", len(active.Processes))
	}
	for _, p := range active.Processes {
		if p.PID == 1 {
			t.Fatalf("candidate unexpectedly entered top: %+v", active.Processes)
		}
	}
	got, _ := cloneWriters(steps, at, at.Add(time.Second), func(time.Time) time.Duration { return time.Second })
	if len(got) != 0 {
		t.Fatalf("candidate omitted from top was called a clone despite 100 MiB write_bytes: %+v", got)
	}
}

func TestKernelCloneWriterKeepsWriteOnlyActivityFromFakeProc(t *testing.T) {
	fp := fakeProc{t: t, root: t.TempDir()}
	at := time.Unix(2500, 0)
	r := newProcessReader(fp.root)
	defer r.close()
	fp.set(41, 1, 900, "copy", 0, 0, 0)
	read := func(when time.Time) Step {
		t.Helper()
		var s Step
		s.At = when
		if skipped, err := r.read(&s); err != nil || skipped != nil {
			t.Fatalf("read fake proc: %v, %v", err, skipped)
		}
		return s
	}
	steps := []Step{read(at)}
	writeFile(t, filepath.Join(fp.root, "41", "io"), "rchar: 1\nwchar: 0\nread_bytes: 0\nwrite_bytes: "+strconv.FormatInt(100<<20, 10)+"\n")
	writeOnly := read(at.Add(time.Second))
	writeFile(t, filepath.Join(fp.root, "41", "io"), "rchar: 1\nwchar: "+strconv.FormatInt(300<<20, 10)+"\nread_bytes: 0\nwrite_bytes: "+strconv.FormatInt(100<<20, 10)+"\n")
	wcharOnly := read(at.Add(2 * time.Second))
	steps = append(steps, writeOnly, wcharOnly, read(at.Add(3*time.Second)))
	if len(writeOnly.processIO) != 1 || writeOnly.processIO[0].WriteBytes != 100<<20 || writeOnly.processIO[0].WChar != 0 {
		t.Fatalf("write-only step was not retained: %+v", writeOnly.processIO)
	}
	if len(wcharOnly.processIO) != 1 || wcharOnly.processIO[0].WChar != 300<<20 || wcharOnly.processIO[0].WriteBytes != 0 {
		t.Fatalf("wchar-only step was not retained: %+v", wcharOnly.processIO)
	}
	var writeTotal int64
	for _, step := range steps {
		for _, p := range step.processIO {
			writeTotal += p.WriteBytes
		}
	}
	if writeTotal != 100<<20 {
		t.Fatalf("write_bytes total = %d, want 100 MiB", writeTotal)
	}
	got, _ := cloneWriters(steps, at, at.Add(2*time.Second), func(time.Time) time.Duration { return time.Second })
	if len(got) != 0 {
		t.Fatalf("candidate with 100 MiB write_bytes was called a clone: %+v", got)
	}
}

func TestFinishKernelCloneWithZeroContextIncludesStartObservation(t *testing.T) {
	finishKernelCloneWithZeroContext(t, 500*time.Millisecond)
}

func TestFinishKernelCloneWithZeroContextIncludesExactStartObservation(t *testing.T) {
	finishKernelCloneWithZeroContext(t, 0)
}

func finishKernelCloneWithZeroContext(t *testing.T, startOffset time.Duration) {
	t.Helper()
	fp := fakeProc{t: t, root: t.TempDir()}
	at := time.Unix(3000, 0)
	rp := newProcessReader(fp.root)
	defer rp.close()
	fp.set(41, 1, 900, "copy", 0, 0, 0)
	read := func(when time.Time) Step {
		t.Helper()
		var s Step
		s.At = when
		if skipped, err := rp.read(&s); err != nil || skipped != nil {
			t.Fatalf("read fake proc: %v, %v", err, skipped)
		}
		return s
	}
	initial := read(at)
	writeFile(t, filepath.Join(fp.root, "41", "io"), "rchar: 1\nwchar: "+strconv.FormatInt(300<<20, 10)+"\nread_bytes: 0\nwrite_bytes: 1\n")
	active := read(at.Add(time.Second))
	final := read(at.Add(2 * time.Second))
	r := NewRecorder(Default())
	r.cfg.Context = 0
	r.cfg.CaseMin = 0
	r.ring.Add(Record{Kind: KindDetail, Step: initial})
	r.ring.Add(Record{Kind: KindDetail, Step: active})
	r.ring.Add(Record{Kind: KindDetail, Step: final})
	r.ring.Add(Record{Kind: KindStep, Step: Step{At: at.Add(time.Second), WriteBytes: 1000}})
	c := Case{Start: at.Add(startOffset), End: at.Add(startOffset + time.Second), DurMS: 1000}
	r.finish(&c)
	if c.Culprits == nil || c.Culprits.KernelWrite != 1000 || c.Culprits.DeviceWrite != 1000 || len(c.Culprits.CloneWriters) != 1 {
		t.Fatalf("finish lost the initial observation with context=0: %+v", c.Culprits)
	}
}

// Лист cgroup, созданный после прошлого обхода, виден со следующего прохода (не через 10 с) и
// со счётчиками целиком; старый лист, получивший процессы, — только с дельтой.
func TestDeltaCgroupNewLeafFullCounters(t *testing.T) {
	root := t.TempDir()
	leaf := func(rel, procs, wbytes string) {
		dir := filepath.Join(root, rel)
		writeFile(t, filepath.Join(dir, "cgroup.procs"), procs)
		for _, name := range []string{"io.pressure", "memory.pressure"} {
			writeFile(t, filepath.Join(dir, name), "some avg10=0 total=0\nfull avg10=0 total=0\n")
		}
		writeFile(t, filepath.Join(dir, "io.stat"), "252:0 rbytes=0 wbytes="+wbytes+" rios=0 wios=1\n")
	}
	leaf("user.slice/a.scope", "1\n", "1000")
	leaf("user.slice/idle.scope", "", "7000")
	r := newCgroupReader(root, []string{"252:0"})
	defer r.close()
	now := time.Now()
	if skipped, err := r.read(&Step{At: now}); err != nil || skipped != nil {
		t.Fatal(err, skipped)
	}
	time.Sleep(10 * time.Millisecond) // время создания новой папки — позже прошлого обхода
	leaf("user.slice/short.scope", "2\n", "500")
	leaf("user.slice/idle.scope", "3\n", "7100")
	s := Step{At: now.Add(time.Second)}
	if skipped, err := r.read(&s); err != nil || skipped != nil {
		t.Fatal(err, skipped)
	}
	got := map[string]int64{}
	for _, g := range s.Cgroups {
		got[g.Path] = g.WriteBytes
	}
	if got["/user.slice/short.scope"] != 500 || got["/user.slice/idle.scope"] != 0 || len(got) != 1 {
		t.Fatalf("новый лист: %v", got)
	}
	if s.Cgroups[0].NoIO {
		t.Fatalf("лист с io.stat помечен no_io: %+v", s.Cgroups)
	}
	leaf("user.slice/idle.scope", "3\n", "7300")
	s = Step{At: now.Add(2 * time.Second)}
	if skipped, err := r.read(&s); err != nil || skipped != nil {
		t.Fatal(err, skipped)
	}
	if len(s.Cgroups) != 1 || s.Cgroups[0].Path != "/user.slice/idle.scope" || s.Cgroups[0].WriteBytes != 200 {
		t.Fatalf("старый лист с процессами — по дельте: %+v", s.Cgroups)
	}
}

// CPU листа — дельта usage_usec из cpu.stat, anon — моментальный из memory.stat. Лист только с
// anon (спит, CPU и IO нет) в проход не попадает; cpu.stat без usage_usec — ошибка этого листа.
func TestDeltaCgroupCPUAndAnon(t *testing.T) {
	root := t.TempDir()
	leaf := func(rel, usage, anon string) {
		dir := filepath.Join(root, rel)
		writeFile(t, filepath.Join(dir, "cgroup.procs"), "1\n")
		for _, name := range []string{"io.pressure", "memory.pressure"} {
			writeFile(t, filepath.Join(dir, name), "some avg10=0 total=0\nfull avg10=0 total=0\n")
		}
		writeFile(t, filepath.Join(dir, "cpu.stat"), "usage_usec "+usage+"\nuser_usec 1\nsystem_usec 1\n")
		writeFile(t, filepath.Join(dir, "memory.stat"), "anon "+anon+"\nanon_thp 4096\nfile 1\npgmajfault 0\n")
	}
	leaf("glint.service", "1000000", "1048576")
	leaf("sleep.scope", "500", "2097152")
	r := newCgroupReader(root, []string{"252:0"})
	defer r.close()
	now := time.Now()
	if skipped, err := r.read(&Step{At: now}); err != nil || skipped != nil {
		t.Fatal(err, skipped)
	}
	leaf("glint.service", "4000000", "3145728")
	leaf("sleep.scope", "500", "4194304")
	s := Step{At: now.Add(time.Second)}
	if skipped, err := r.read(&s); err != nil || skipped != nil {
		t.Fatal(err, skipped)
	}
	if len(s.Cgroups) != 1 || s.Cgroups[0].Path != "/glint.service" || s.Cgroups[0].CPUUS != 3_000_000 || s.Cgroups[0].AnonB != 3<<20 || !s.Cgroups[0].NoIO {
		t.Fatalf("CPU и anon, без io.stat — no_io: %+v", s.Cgroups)
	}
	writeFile(t, filepath.Join(root, "glint.service", "cpu.stat"), "user_usec 1\n")
	s = Step{At: now.Add(2 * time.Second)}
	if skipped, err := r.read(&s); err != nil || skipped == nil || !strings.Contains(skipped.Error(), "usage_usec") {
		t.Fatalf("cpu.stat без usage_usec: skipped=%v err=%v", skipped, err)
	}
}

func TestDeltaDeniedProcessSkipped(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root читает чужие файлы")
	}
	fp := fakeProc{t, t.TempDir()}
	fp.set(30, 1, 100, "sshd", 0, 0, 0)
	if err := os.Chmod(filepath.Join(fp.root, "30", "io"), 0); err != nil {
		t.Fatal(err)
	}
	r := newProcessReader(fp.root)
	defer r.close()
	readPass(t, r, time.Now())
	if _, ok := r.denied[30]; !ok || r.procs[30] != nil {
		t.Fatalf("чужой процесс должен пропускаться: denied=%v", r.denied)
	}
}

func TestDeltaTopAndZeroFields(t *testing.T) {
	r := newProcessReader(t.TempDir())
	defer r.close()
	for i := range 20 {
		p := Process{PID: i + 1, Start: 1}
		switch {
		case i < 7:
			p.WriteBytes = int64(20 - i)
		case i < 14:
			p.ReadBytes = int64(20 - i)
		default:
			p.Majflt = int64(20 - i)
		}
		r.collect(p)
	}
	r.collect(Process{PID: 99}) // нулевой — не попадает никуда
	s := Step{At: time.Now()}
	r.selectTop(&s, func(err error) { t.Fatal(err) })
	if len(s.Processes) != 3*topProcesses {
		t.Fatalf("объединение трёх топов: %d записей", len(s.Processes))
	}
	if s.Processes[0].PID != 1 || s.Processes[topProcesses].PID != 8 || s.Processes[2*topProcesses].PID != 15 {
		t.Fatalf("порядок по убыванию: %+v", s.Processes)
	}
	var buf bytes.Buffer
	if err := WriteRecord(&buf, Record{Kind: KindDetail, Step: Step{At: s.At, Processes: s.Processes[:1]}}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(buf.String(), "rd_b") || strings.Contains(buf.String(), "majflt") || strings.Contains(buf.String(), "swapin") {
		t.Fatalf("нулевые поля в записи: %s", buf.String())
	}
}

func TestRingOverflowOrderAndFiveMinutes(t *testing.T) {
	cfg := Default()
	r := NewRing(cfg)
	base := time.Date(2026, 10, 28, 15, 0, 0, 0, time.Local)
	for i := range 6000 { // 10 минут шагов по 100 мс и детальные раз в секунду
		at := base.Add(time.Duration(i) * 100 * time.Millisecond)
		r.Add(Record{Kind: KindStep, Step: Step{At: at}})
		if i%10 == 0 {
			r.Add(Record{Kind: KindDetail, Step: Step{At: at}})
		}
	}
	got := r.Records()
	last := got[len(got)-1].At
	if first := got[0].At; last.Sub(first) != 5*time.Minute || len(got) != 3001+300 {
		t.Fatalf("окно %s, записей %d", last.Sub(first), len(got))
	}
	for i := 1; i < len(got); i++ {
		if got[i].At.Before(got[i-1].At) {
			t.Fatalf("порядок нарушен на %d", i)
		}
	}
	small := &Ring{records: make([]Record, 3), window: time.Hour}
	for i := range 5 {
		small.Add(Record{Kind: KindStep, Step: Step{At: base.Add(time.Duration(i) * time.Second)}})
	}
	if got := small.Records(); len(got) != 3 || !got[0].At.Equal(base.Add(2*time.Second)) {
		t.Fatalf("переполнение: %+v", got)
	}
}

// feed — шаги по 100 мс с простоем idle[i] от base; detail — детальная запись в начале каждой секунды.
func feed(r *Recorder, base time.Time, idle []int64, detail func(at time.Time) Step) []Case {
	var out []Case
	for i, v := range idle {
		at := base.Add(time.Duration(i) * 100 * time.Millisecond)
		if i%10 == 0 && detail != nil {
			r.Detail(detail(at))
		}
		out = append(out, r.Step(Step{At: at, IOFullUS: v, WriteBytes: 1 << 20, WIOS: 2, WMS: 60, InFlight: int64(i)})...)
	}
	return out
}

// Простой длинного шага связывает его с прошлым шагом: сплошной простой склеивается, а спокойный промежуток дольше
// Gap перед длинным простоем делит случаи.
func TestRecorderGapWithLongStalledStep(t *testing.T) {
	base := time.Date(2026, 10, 28, 15, 0, 0, 0, time.Local)
	cfg := Default()
	cfg.CaseMin = policy.Duration(0)
	stalled := Step{IOFullUS: 90_000}
	run := func(at ...time.Duration) *Recorder {
		r := NewRecorder(cfg)
		for i, d := range at {
			s := Step{At: base.Add(d)}
			if i == 0 || i == len(at)-1 {
				s.IOFullUS = stalled.IOFullUS
				if i == len(at)-1 {
					s.IOFullUS = int64(d-at[i-1]) / 1000
				}
			}
			r.Step(s)
		}
		return r
	}
	ms := func(n int) time.Duration { return time.Duration(n) * time.Millisecond }
	if r := run(0, ms(100), ms(3100)); r.open == nil || !r.open.start.Equal(base.Add(-ms(100))) {
		t.Fatalf("сплошной простой склеивается через длинный шаг: %+v", r.open)
	}
	r := run(0, ms(100), ms(200), ms(300), ms(400), ms(500), ms(600), ms(3600))
	if r.open == nil || !r.open.start.Equal(base.Add(ms(600))) { // прежний случай закрыт: начало открытого — новое
		t.Fatalf("спокойный промежуток 600 мс больше Gap делит случаи: открыт %+v", r.open)
	}
	// спокойно 400 мс: спокойный шаг случай ещё не закрыл (400 не больше Gap+step), закрывает длинный шаг с простоем (400 больше Gap)
	r = NewRecorder(cfg)
	r.Step(Step{At: base, IOFullUS: stalled.IOFullUS})
	for _, d := range []int{100, 200, 300, 400} {
		r.Step(Step{At: base.Add(ms(d))})
	}
	if r.open == nil || !r.open.start.Equal(base.Add(-ms(100))) {
		t.Fatalf("спокойный шаг закрыл случай раньше длинного: %+v", r.open)
	}
	r = run(0, ms(100), ms(200), ms(300), ms(400), ms(3400))
	if r.open == nil || !r.open.start.Equal(base.Add(ms(400))) {
		t.Fatalf("длинный шаг с простоем после 400 мс покоя не закрыл прежний случай: %+v", r.open)
	}
}

func TestCaseSumsDiscardAndFlushWithinWindow(t *testing.T) {
	base := time.Date(2026, 11, 20, 9, 51, 38, 0, time.Local)
	cfg := Default()
	cfg.CaseMin = policy.Duration(0)
	r := NewRecorder(cfg)
	step := func(elapsed time.Duration, idle, dios, dms, fios, fms int64) []Case {
		return r.Step(Step{At: base.Add(elapsed), IOFullUS: idle, DIOS: dios, DMS: dms, FIOS: fios, FMS: fms})
	}
	step(0, 0, 100, 1000, 100, 1000) // до начала случая — исключить
	step(100*time.Millisecond, 100_000, 1, 10, 1, 10)
	step(200*time.Millisecond, 0, 2, 20, 2, 20) // спокойный шаг внутри случая — включить при продолжении
	step(300*time.Millisecond, 100_000, 3, 30, 3, 30)
	step(400*time.Millisecond, 0, 4, 40, 4, 40) // хвост спокойных шагов — исключить
	step(500*time.Millisecond, 0, 5, 50, 5, 50)
	step(800*time.Millisecond, 0, 6, 60, 6, 60) // закрывает случай; сам шаг уже вне окна
	cases := r.Close()
	if len(cases) != 1 {
		t.Fatalf("закрытых случаев %d: %+v", len(cases), cases)
	}
	c := cases[0]
	if c.DiscardOps != 6 || c.DiscardMS != 60 || c.Flushes != 6 || c.FlushMS != 60 {
		t.Fatalf("суммы только по окну случая: %+v", c)
	}
}

func TestRecorderUsesWallClockStepIntervals(t *testing.T) {
	base := time.Date(2026, 10, 28, 15, 0, 0, 0, time.Local)
	steps := []time.Duration{0, 100 * time.Millisecond, 200 * time.Millisecond}
	newRecorder := func() *Recorder {
		r := NewRecorder(Default())
		for _, elapsed := range steps {
			r.Step(Step{At: base.Add(elapsed)})
		}
		return r
	}

	t.Run("delayed stalled interval", func(t *testing.T) {
		r := newRecorder()
		series, live := NewSeries(time.Hour), NewLive()
		r.Attach(series, nil, live)
		r.Step(Step{At: base.Add(3200 * time.Millisecond), IOFullUS: 2_900_000, ReadBytes: 600, WriteBytes: 300, WMS: 3000, WIOS: 30, FIOS: 3, SwapIn: 9, Majflt: 6})
		if now, ok := live.Now(); !ok || now.W1s.StallMS != 1000 || now.W1s.IOFullMS != 966 || now.W1s.ReadBps != 200 || now.W1s.WriteBps != 100 || now.W1s.Flushes != 1 || now.W1s.SwapIn != 3 || now.W1s.Majflt != 2 || now.W5s.StallMS != 3000 || now.W5s.ReadBps != 120 || !now.Open.Open || now.Open.MS != 3000 {
			t.Fatalf("live после опоздавшего шага: %+v, есть=%t", now, ok)
		}
		r.Step(Step{At: base.Add(3300 * time.Millisecond)})
		r.Step(Step{At: base.Add(4 * time.Second)}) // закрывает секунду ряда на отметке 3 с
		r.Step(Step{At: base.Add(5 * time.Second)}) // закрывает секунду конца случая на отметке 4 с
		rows := series.Rows(time.Time{}).Seconds()
		var atThree *MachineSecond
		for i := range rows {
			if rows[i].At.Equal(base.Add(3 * time.Second)) {
				atThree = &rows[i]
			}
		}
		var stall, ioFull int64
		for _, row := range rows {
			stall += row.StallMS
			ioFull += row.IOFullMS
			if row.StallMS > 1000 || row.IOFullMS > 1000 {
				t.Fatalf("невозможная длительность в секунде: %+v", row)
			}
		}
		if atThree == nil || stall != 3000 || ioFull != 2898 {
			t.Fatalf("распределение по секундам: %+v (stall=%d io=%d)", rows, stall, ioFull)
		}
		got := r.Close()
		if len(got) != 1 || got[0].DurMS != 3000 || !got[0].Start.Equal(base.Add(200*time.Millisecond)) || got[0].IdleMS != 2900 {
			t.Fatalf("случай: %+v", got)
		}
	})

	t.Run("delayed interval without idle", func(t *testing.T) {
		r := newRecorder()
		r.Step(Step{At: base.Add(3200 * time.Millisecond)})
		if got := r.Close(); len(got) != 0 {
			t.Fatalf("случаи без простоя: %+v", got)
		}
	})

	t.Run("idle below real interval threshold", func(t *testing.T) {
		r := newRecorder()
		r.Step(Step{At: base.Add(3200 * time.Millisecond), IOFullUS: 200_000})
		if got := r.Close(); len(got) != 0 {
			t.Fatalf("случаи при простое 200 мс из 3 с: %+v", got)
		}
	})

	t.Run("delayed stalled interval continues open case", func(t *testing.T) {
		r := NewRecorder(Default())
		r.Step(Step{At: base, IOFullUS: 90_000})
		r.Step(Step{At: base.Add(100 * time.Millisecond)})
		r.Step(Step{At: base.Add(3200 * time.Millisecond), IOFullUS: 3_000_000})
		got := r.Close()
		if len(got) != 1 || got[0].DurMS != 3300 || !got[0].Start.Equal(base.Add(-100*time.Millisecond)) {
			t.Fatalf("случай после опоздавшего продолжающего шага: %+v", got)
		}
	})

	t.Run("short interval keeps nominal threshold", func(t *testing.T) {
		r := NewRecorder(Default())
		r.Step(Step{At: base})
		r.Step(Step{At: base.Add(50 * time.Millisecond), IOFullUS: 30_000})
		if got := r.Close(); len(got) != 0 {
			t.Fatalf("дрожание ниже номинального порога открыло случай: %+v", got)
		}
	})
}

func TestCaseStallsMergeAcrossShortCalmAndGetCulprits(t *testing.T) {
	cfg := Default()
	cfg.CaseMin = policy.Duration(200 * time.Millisecond)
	r := NewRecorder(cfg)
	base := time.Date(2026, 10, 28, 15, 0, 0, 0, time.Local)
	idle := make([]int64, 20)
	idle[1], idle[2], idle[3], idle[4] = 10_000, 60_000, 20_000, 70_000 // 10 мс — не простой; 20 мс между простоями входит в случай
	got := feed(r, base, idle, func(at time.Time) Step {
		return Step{At: at, Dirty: 5 << 20, CleanerMS: 120, Processes: []Process{{PID: 1, Start: 3, Comm: "dd", WriteBytes: 7 << 20, Cgroup: "/user.slice/agent-sess7-1.scope"}},
			Cgroups: []Cgroup{{Path: "/user.slice/agent-sess7-1.scope", WriteBytes: 7 << 20, IOFullUS: 90_000}}}
	})
	if len(got) != 1 {
		t.Fatalf("случаев %d: %+v", len(got), got)
	}
	c := got[0]
	if !c.Start.Equal(base.Add(100*time.Millisecond)) || !c.End.Equal(base.Add(400*time.Millisecond)) || c.DurMS != 300 ||
		c.IdleMS != 150 || c.PeakMS != 70 || c.IOFullMS != 150 || c.WriteB != 3<<20 || c.WAwaitMS != 30 || c.InFlight != 4 || c.Dirty != 5<<20 {
		t.Fatalf("сводка: %+v", c)
	}
	k := c.Culprits
	if k == nil || k.Main != "/user.slice/agent-sess7-1.scope" || k.CleanerMS != 240 || len(k.ProcWrite) != 1 || k.ProcWrite[0] != (Ranked{"dd(1)", 14 << 20}) ||
		k.CgroupWrite[0].Name != "sess7" || k.CgroupIdle[0].Value != 180 || !k.From.Equal(c.Start.Add(-5*time.Second)) {
		t.Fatalf("виновники (детальные 0 и 1 с в окне): %+v", k)
	}
}

// Коммит btrfs по чужому fsync: io.stat у postgres 870 МБ при своих 5 МБ, а тест, удаляющий тысячи файлов, сам пачкает
// 560 МБ метаданных и в io.stat почти не виден (случай 30.10 12:15) — главный тест; запись устройства сверх листьев cgroup —
// фон ядра.
func TestCulpritsMainByProcessWrite(t *testing.T) {
	cfg := Default()
	cfg.CaseMin = policy.Duration(200 * time.Millisecond)
	r := NewRecorder(cfg)
	base := time.Date(2026, 10, 30, 12, 15, 0, 0, time.Local)
	idle := make([]int64, 20)
	idle[1], idle[2], idle[3], idle[4] = 60_000, 60_000, 60_000, 60_000
	test := fmt.Sprintf("/user.slice/user-%d.slice/user@%d.service/agents.slice/agent-sess9-1.scope", os.Getuid(), os.Getuid())
	const pg = "/system.slice/postgresql.service"
	got := feed(r, base, idle, func(at time.Time) Step {
		return Step{At: at, Processes: []Process{
			{PID: 7, Start: 1, Comm: "dreamstats.test", WriteBytes: 280 << 20, Cgroup: test},
			{PID: 9, Start: 1, Comm: "postgres", WriteBytes: 2 << 20, Cgroup: pg}},
			Cgroups: []Cgroup{{Path: pg, WriteBytes: 435 << 20}, {Path: test, WriteBytes: 1 << 20}}}
	})
	if len(got) != 1 || got[0].Culprits == nil {
		t.Fatalf("случаи: %+v", got)
	}
	k := got[0].Culprits
	if k.Main != test || k.CgroupDirty[0] != (Ranked{"sess9", 560 << 20}) || k.CgroupOwn["sess9"] != 560<<20 {
		t.Fatalf("главный и своя запись: %+v", k)
	}
	if _, ok := k.CgroupOwn["postgresql.service"]; ok { // процессы чужого uid: своя запись не видна, ноль — не «не писал»
		t.Fatalf("своя запись системной службы: %+v", k.CgroupOwn)
	}
	// io.stat postgres 870 МиБ больше всей меры теста 560 МиБ: главная неточна
	if k.Foreign != (Ranked{"postgresql.service", 870 << 20}) {
		t.Fatalf("чужая cgroup сверх главной: %+v", k.Foreign)
	}
	var back Culprit
	if b, err := json.Marshal(Culprit{CgroupOwn: map[string]int64{}}); err != nil {
		t.Fatal(err)
	} else if err := json.Unmarshal(b, &back); err != nil || back.CgroupOwn == nil {
		t.Fatalf("пустая своя запись после чтения %s: %v %v", b, back.CgroupOwn, err)
	}
	// быстрые шаги по 1 МиБ: окно деталей 0 и 1 с — (−1 с, 1 с], в буфере шаги 0…1,0 с — 11 МиБ; cgroup — 872 МиБ
	if k.DeviceWrite != 11<<20 || k.KernelWrite != 0 {
		t.Fatalf("запись устройства и фон ядра: %d %d", k.DeviceWrite, k.KernelWrite)
	}
}

// Простои через промежуток больше gap — два случая; короче case_min — без виновников; случай
// отдаётся, только когда детальная запись за его конец уже пришла.
func TestCaseSplitByGapShortWithoutCulpritsWaitsDetail(t *testing.T) {
	cfg := Default()
	cfg.DetailIdle = cfg.Detail // этот сценарий проверяет ожидание при секундном сборе
	r := NewRecorder(cfg)
	base := time.Date(2026, 10, 28, 15, 0, 0, 0, time.Local)
	idle := make([]int64, 40)
	idle[5], idle[10] = 80_000, 80_000 // 10 − 5 = 500 мс > gap 300 + шаг
	var got []Case
	for i, v := range idle {
		at := base.Add(time.Duration(i) * 100 * time.Millisecond)
		if i%10 == 0 {
			r.Detail(Step{At: at})
		}
		cases := r.Step(Step{At: at, IOFullUS: v})
		if len(cases) > 0 && i < 10 {
			t.Fatalf("случай отдан на шаге %d, до детальной записи за его конец", i)
		}
		got = append(got, cases...)
	}
	if len(got) != 2 || got[0].DurMS != 100 || !got[1].End.Equal(base.Add(time.Second)) || got[0].Culprits != nil || got[1].Culprits != nil {
		t.Fatalf("случаи: %+v", got)
	}
}

func TestCaseCloseOnStopAndDump(t *testing.T) {
	r := NewRecorder(Default())
	base := time.Now()
	if got := r.Step(Step{At: base, IOFullUS: 90_000}); len(got) != 0 {
		t.Fatalf("случай закрылся сразу: %+v", got)
	}
	got := r.Close()
	if len(got) != 1 || got[0].IOFullMS != 90 || got[0].IdleMS != 90 || !got[0].Quiet {
		t.Fatalf("закрытие при остановке (без обмена с диском — тихий): %+v", got)
	}
	r.Step(Step{At: base.Add(100 * time.Millisecond), IOFullUS: 90_000, WriteBytes: 2 << 20})
	if got := r.Close(); len(got) != 1 || got[0].Quiet {
		t.Fatalf("с обменом 2 МиБ — не тихий: %+v", got)
	}
	dir := t.TempDir()
	snap := r.Dump(dir, base)
	if err := snap.Wait(); err != nil {
		t.Fatal(err)
	}
	if !IsManual(filepath.Base(snap.Path)) {
		t.Fatalf("имя ручного снимка %s", snap.Path)
	}
	if parts, err := filepath.Glob(filepath.Join(dir, "*.part")); err != nil || len(parts) != 0 {
		t.Fatalf("временный файл остался: %v %v", parts, err)
	}
	win, err := ReadSnapshots(dir, base.Add(-time.Minute), base.Add(time.Minute), time.Minute, func(err error) { t.Error(err) })
	if err != nil || len(win.Steps) != 2 {
		t.Fatalf("снимок: %d шагов, %v", len(win.Steps), err)
	}
}

func TestKeepRemovesOldSnapshotsOnly(t *testing.T) {
	dir := t.TempDir()
	old, fresh := filepath.Join(dir, "old.jsonl"), filepath.Join(dir, "fresh.jsonl")
	writeFile(t, old, "{}\n")
	writeFile(t, fresh, "{}\n")
	past := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(old, past, past); err != nil {
		t.Fatal(err)
	}
	if err := CleanupSnapshots(dir, time.Hour, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatalf("старый снимок остался: %v", err)
	}
	if _, err := os.Stat(fresh); err != nil {
		t.Fatalf("свежий снимок удалён: %v", err)
	}
}

func TestCasesSaveLoadMergeAndBrokenFile(t *testing.T) {
	base := time.Date(2026, 10, 28, 15, 0, 0, 0, time.Local)
	path := filepath.Join(t.TempDir(), "io", "cases.jsonl")
	if got, err := LoadCases(path); err != nil || got != nil {
		t.Fatalf("нет файла — пусто: %+v %v", got, err)
	}
	a := []Case{{Start: base, DurMS: 100}, {Start: base.Add(time.Hour), DurMS: 2500, Culprits: &Culprit{Main: "/x.scope", ProcWrite: []Ranked{{"dd(1)", 5}}}}}
	b := []Case{{Start: base.Add(time.Hour), DurMS: 2500}, {Start: base.Add(-48 * time.Hour)}, {Start: base.Add(30 * time.Minute)}}
	merged := MergeCases(a, b, base.Add(-time.Hour))
	if len(merged) != 3 || !merged[1].Start.Equal(base.Add(30*time.Minute)) || merged[2].Culprits == nil {
		t.Fatalf("слияние: повтор по началу — один, старше since — нет, по времени: %+v", merged)
	}
	if err := SaveCases(path, merged); err != nil {
		t.Fatal(err)
	}
	got, err := LoadCases(path)
	if err != nil || len(got) != 3 || got[2].Culprits.ProcWrite[0].Name != "dd(1)" || !got[0].Start.Equal(base) {
		t.Fatalf("прочитано: %+v %v", got, err)
	}
	writeFile(t, path, `{"start":"2026-10-28T15:00:00+01:00"}`+"\n{битая\n")
	if _, err := LoadCases(path); err == nil || !strings.Contains(err.Error(), "запись 2") {
		t.Fatalf("битая запись — ошибка с номером: %v", err)
	}
}

func TestMergeCasesKeepsUserFreezeAlongsideMachineCaseAtSameTime(t *testing.T) {
	at := time.Date(2026, 12, 9, 1, 0, 0, 0, time.Local)
	merged := MergeCases([]Case{{Start: at, DurMS: 1000}}, []Case{{Start: at, UserFreeze: &UserFreeze{InputUnknown: true}}}, at.Add(-time.Minute))
	if len(merged) != 2 || merged[0].UserFreeze != nil || merged[1].UserFreeze == nil {
		t.Fatalf("same-time machine and user cases collapsed: %+v", merged)
	}
}

func TestSummarizeBucketsHoursMainAndCulprits(t *testing.T) {
	base := time.Date(2026, 10, 29, 3, 10, 0, 0, time.Local)
	long := func(at time.Time, ms int64, main, proc string) Case {
		return Case{Start: at, DurMS: ms, IdleMS: ms / 2, Culprits: &Culprit{Main: main,
			ProcWrite: []Ranked{{proc + "(1)", 1 << 20}, {proc + "(2)", 1 << 20}}, CgroupSwapIn: []Ranked{{"sess7", 10}}}}
	}
	cases := []Case{
		{Start: base, DurMS: 100, IdleMS: 60},
		long(base.Add(time.Minute), 2500, "/user.slice/agent-sess7-1.scope", "chrome"),
		long(base.Add(2*time.Minute), 700, "/user.slice/agent-sess7-1.scope", "chrome"),
		long(base.Add(time.Hour), 6000, "/app.slice/app-com.google.Chrome@ab12.service", "rm"),
		{Start: base.Add(-time.Hour), DurMS: 9000}, // до since
	}
	s := Summarize(cases, base.Add(-time.Minute), base.Add(2*time.Hour), 500*time.Millisecond)
	if s.Total != 4 || s.IdleMS != 60+1250+350+3000 || s.Buckets[0].Count != 1 || s.Buckets[2].Count != 1 || s.Buckets[4].Count != 1 ||
		s.Buckets[5].Count != 1 || s.Buckets[5].Label != "≥5 с" || s.Buckets[5].ToMS != 0 {
		t.Fatalf("итог и корзины: %+v", s)
	}
	if len(s.Hours) != 2 || s.Hours[0].Count != 3 || s.Hours[0].Long != 2 || s.Hours[0].MaxDurMS != 2500 || !s.Hours[1].Hour.Equal(base.Add(time.Hour).Truncate(time.Hour)) {
		t.Fatalf("часы: %+v", s.Hours)
	}
	if len(s.Cases) != 3 || s.Cases[0].DurMS != 6000 || s.Main[0] != (RankedCases{"sess7", 3200, 2}) || s.Main[1].Name != "com.google.Chrome" {
		t.Fatalf("случаи и главные: %+v %+v", s.Cases, s.Main)
	}
	if w := s.Culprits.ProcWrite; len(w) != 2 || w[0] != (RankedCases{"chrome", 4 << 20, 2}) || s.Culprits.CgroupSwapIn[0] != (RankedCases{"sess7", 30, 3}) {
		t.Fatalf("виновники: процессы без pid, случай считается раз: %+v", s.Culprits)
	}
}

func TestCgroupNameSessionAppDocker(t *testing.T) {
	for path, want := range map[string]string{
		"/user.slice/user-1000.slice/user@1000.service/app.slice/app-com.google.Chrome@a1e2e36ed98.service": "com.google.Chrome",
		"/user.slice/user-1000.slice/user@1000.service/app.slice/app-com.google.Chrome-1020295.scope":       "com.google.Chrome",
		"/user.slice/app-flatpak-com.rtosta.zapzap-3652013825.scope":                                        "flatpak-com.rtosta.zapzap",
		"/system.slice/docker-ffa992139584eed83753dccdd082ae554395f6cc36ab18839a0eea1701d43e91.scope":       "docker-ffa992139584",
		"/system.slice/systemd-journald.service":                                                            "systemd-journald.service",
	} {
		if got := CgroupName(path); got != want {
			t.Errorf("%s → %q, хотели %q", path, got, want)
		}
	}
	if got := ProcBase("bash(123)+дети"); got != "bash" {
		t.Errorf("ProcBase: %q", got)
	}
}

// Сброс буфера 5 минут в файл (3000 шагов и 300 детальных) — ручной снимок.
func BenchmarkRecorderDump5m(b *testing.B) {
	r := NewRecorder(Default())
	base := time.Date(2026, 10, 28, 15, 0, 0, 0, time.Local)
	for i := range 3000 {
		at := base.Add(time.Duration(i) * 100 * time.Millisecond)
		r.Step(Step{At: at, IOFullUS: 1200, MemFullUS: 300, ReadBytes: 4096, WriteBytes: 8192, RIOS: 2, WIOS: 3, WMS: 8, InFlight: 1})
		if i%10 == 0 {
			r.Detail(Step{At: at, Processes: []Process{{PID: i + 1, Comm: "benchmark", ReadBytes: 4096, WriteBytes: 8192}, {PID: i + 2, Comm: "dd", WriteBytes: 1 << 20}},
				Cgroups: []Cgroup{{Path: "/user.slice/agent-s-1.scope", ReadBytes: 4096, WriteBytes: 8192, WriteOps: 3, IOFullUS: 1000}}})
		}
	}
	dir := b.TempDir()
	b.ReportAllocs()
	for b.Loop() {
		snap := r.Dump(dir, base.Add(5*time.Minute))
		if err := snap.Wait(); err != nil {
			b.Fatal(err)
		}
		if err := os.Remove(snap.Path); err != nil {
			b.Fatal(err)
		}
	}
}

// Ошибка чтения одного листа cgroup пропускает только его: остальные листья секунды считаются.
func TestDeltaCgroupErrorSkipsOnlyIt(t *testing.T) {
	root := t.TempDir()
	leaf := func(rel, pressure, wbytes string) {
		dir := filepath.Join(root, rel)
		writeFile(t, filepath.Join(dir, "cgroup.procs"), "1\n")
		for _, name := range []string{"io.pressure", "memory.pressure"} {
			writeFile(t, filepath.Join(dir, name), pressure)
		}
		writeFile(t, filepath.Join(dir, "io.stat"), "252:0 rbytes=0 wbytes="+wbytes+" rios=0 wios=1\n")
	}
	const ok = "some avg10=0 total=0\nfull avg10=0 total=0\n"
	leaf("a.scope", ok, "1000")
	leaf("b.scope", ok, "1000")
	r := newCgroupReader(root, []string{"252:0"})
	defer r.close()
	now := time.Now()
	if skipped, err := r.read(&Step{At: now}); err != nil || skipped != nil {
		t.Fatal(err, skipped)
	}
	leaf("a.scope", "full avg10=0 total=мусор\n", "3000")
	leaf("b.scope", ok, "1500")
	s := Step{At: now.Add(time.Second)}
	skipped, err := r.read(&s)
	if err != nil || skipped == nil || !strings.Contains(skipped.Error(), "пропущено cgroup: 1") {
		t.Fatalf("ошибка одного листа: skipped=%v err=%v", skipped, err)
	}
	if len(s.Cgroups) != 1 || s.Cgroups[0].Path != "/b.scope" || s.Cgroups[0].WriteBytes != 500 {
		t.Fatalf("остальные должны считаться: %+v", s.Cgroups)
	}
	leaf("a.scope", ok, "3000")
	s = Step{At: now.Add(2 * time.Second)}
	if skipped, err := r.read(&s); err != nil || skipped != nil {
		t.Fatal(err, skipped)
	}
	if len(s.Cgroups) != 1 || s.Cgroups[0].Path != "/a.scope" || s.Cgroups[0].WriteBytes != 2000 {
		t.Fatalf("пропущенная дельта — в следующий проход: %+v", s.Cgroups)
	}
}

// Быстрый шаг Recorder, как в цикле службы: шаг 100 мс, детальная запись раз в секунду, каждые
// 3 с — простой на 200 мс (случай открывается и закрывается); ряд, профили и живое состояние —
// как у службы (service) и без них (bare: `aguard io record`, прежний путь). Горячий путь: без аллокаций.
func BenchmarkRecorderStep(b *testing.B) {
	b.Run("bare", func(b *testing.B) { benchRecorderStep(b, NewRecorder(Default())) })
	b.Run("service", func(b *testing.B) {
		r := NewRecorder(Default())
		r.Attach(NewSeries(24*time.Hour), NewProfiles(), NewLive())
		benchRecorderStep(b, r)
	})
}

func benchRecorderStep(b *testing.B, r *Recorder) {
	base := time.Date(2026, 10, 28, 15, 0, 0, 0, time.Local)
	detail := Step{Dirty: 40 << 20, Writeback: 1 << 20, Processes: []Process{{PID: 7, Comm: "dd", WriteBytes: 1 << 20, Cgroup: "/user.slice/agent-s-1.scope"}},
		Cgroups: []Cgroup{{Path: "/user.slice/agent-s-1.scope", ReadBytes: 4096, WriteBytes: 1 << 20, WriteOps: 3, IOFullUS: 1000}}}
	b.ReportAllocs()
	i := 0
	for b.Loop() {
		at := base.Add(time.Duration(i) * 100 * time.Millisecond)
		if i%10 == 0 {
			detail.At = at
			r.Detail(detail)
		}
		s := Step{At: at, IOFullUS: 1200, MemFullUS: 300, ReadBytes: 4096, WriteBytes: 8192, RIOS: 2, WIOS: 3, WMS: 8, InFlight: 1, FIOS: 1}
		if i%30 < 2 {
			s.IOFullUS = 80_000
		}
		r.Step(s)
		i++
	}
}

// Чтение быстрого шага и детального прохода с настоящих /proc и /sys машины: сколько стоит шаг
// службы (fast), проход целиком (detail) и одни листья cgroup (cgroups). Не Linux или нет диска —
// пропуск. Машина живая: цифры сравнивать прогонами подряд (benchstat), не с чужой машиной.
func BenchmarkReadLive(b *testing.B) {
	roots, device := SystemRoots(), Default().Device
	if _, err := os.Stat(filepath.Join(roots.Block, device)); err != nil {
		b.Skipf("нет диска %s: %v", device, err)
	}
	b.Run("fast", func(b *testing.B) {
		r, err := NewFastReaderWithCgroup(roots.Proc, roots.Block, device, roots.Cgroup)
		if err != nil {
			b.Fatal(err)
		}
		defer r.Close()
		b.ReportAllocs()
		for b.Loop() {
			if _, err := r.Read(time.Now()); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("fast_without_iocost", func(b *testing.B) {
		r := newFastReader(roots.Proc, device, "", "")
		defer r.Close()
		b.ReportAllocs()
		for b.Loop() {
			if _, err := r.Read(time.Now()); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("detail", func(b *testing.B) {
		r, err := NewDetailReader(roots, device)
		if err != nil {
			b.Fatal(err)
		}
		defer r.Close()
		b.ReportAllocs()
		for b.Loop() {
			if _, _, err := r.Read(time.Now()); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("cgroups", func(b *testing.B) {
		devices, err := blockDevices(roots.Block, device)
		if err != nil {
			b.Fatal(err)
		}
		r := newCgroupReader(roots.Cgroup, devices)
		defer r.close()
		b.ReportAllocs()
		leaves, inPass, cpuOnly := 0, 0, 0
		for b.Loop() {
			s := Step{At: time.Now()}
			if _, err := r.read(&s); err != nil {
				b.Fatal(err)
			}
			leaves, inPass, cpuOnly = len(r.leaves), len(s.Cgroups), 0
			for _, g := range s.Cgroups {
				if g.ReadBytes|g.WriteBytes|g.ReadOps|g.WriteOps|g.SwapIn|g.SwapOut|g.Majflt|g.IOFullUS|g.MemFullUS == 0 {
					cpuOnly++ // в проходе только из-за CPU: столько добавила фаза 1б в буфер
				}
			}
		}
		b.ReportMetric(float64(leaves), "leaves")
		b.ReportMetric(float64(inPass), "in-pass")
		b.ReportMetric(float64(cpuOnly), "cpu-only")
	})
}

// Фон ядра: запись устройства 11 МиБ за окно, листья cgroup — 2 МиБ: 9 МиБ писали потоки ядра в корневую cgroup.
func TestSummarizeCleanerAsMain(t *testing.T) {
	base := time.Date(2026, 11, 3, 1, 20, 0, 0, time.Local)
	cases := []Case{{Start: base, DurMS: 2000, Culprits: &Culprit{Main: "/user.slice/agent-sess7-1.scope", MainValue: 100,
		DeviceWrite: 1000, KernelWrite: 500, CleanerMS: 200}}, {Start: base.Add(time.Minute), DurMS: 2000,
		Culprits: &Culprit{Main: "/user.slice/agent-sess8-1.scope", MainValue: 100, KernelWrite: 500}},
		{Start: base.Add(2 * time.Minute), DurMS: 2000, Culprits: &Culprit{KernelWrite: 500, CleanerMS: 200}}}
	s := Summarize(cases, base, base.Add(time.Hour), time.Second)
	got := map[string]int{}
	for _, item := range s.Main {
		got[item.Name] = item.Cases
	}
	if len(got) != 2 || got["btrfs-cleaner"] != 2 || got["фон ядра"] != 1 || s.Total != 3 {
		t.Fatalf("главные виновники сводки: %+v", s.Main)
	}
}

func TestSummarizeKernelBackgroundAsMain(t *testing.T) {
	base := time.Date(2026, 11, 15, 12, 0, 0, 0, time.Local)
	cases := []Case{{Start: base, DurMS: 2500, Culprits: &Culprit{KernelWrite: 100}},
		{Start: base.Add(time.Minute), DurMS: 3000, Culprits: &Culprit{Main: "worker.service", MainValue: 5}}}
	s := Summarize(cases, base, base.Add(time.Hour), 2*time.Second)
	got := map[string]int{}
	for _, item := range s.Main {
		got[item.Name] = item.Cases
	}
	if s.Total != 2 || got["фон ядра"] != 1 || got["worker.service"] != 1 {
		t.Fatalf("рейтинг главных не сходится с Total: total=%d main=%+v", s.Total, s.Main)
	}
}

func TestCulpritsKernelWrite(t *testing.T) {
	cfg := Default()
	cfg.CaseMin = policy.Duration(200 * time.Millisecond)
	r := NewRecorder(cfg)
	idle := make([]int64, 20)
	idle[1], idle[2], idle[3], idle[4] = 60_000, 60_000, 60_000, 60_000
	got := feed(r, time.Date(2026, 10, 30, 12, 15, 0, 0, time.Local), idle, func(at time.Time) Step {
		return Step{At: at, Cgroups: []Cgroup{{Path: "/system.slice/postgresql.service", WriteBytes: 1 << 20}}}
	})
	if len(got) != 1 || got[0].Culprits == nil || got[0].Culprits.DeviceWrite != 11<<20 || got[0].Culprits.KernelWrite != 9<<20 {
		t.Fatalf("фон ядра: %+v", got)
	}
}

// Чужая cgroup сверх главной — по всему I/O io.stat (docker: чтение 45 меньше 50 главной, с записью 55 — больше); имя и в
// user@<uid> — не своё: своя запись неизвестна; без главной берётся наибольшая чужая с ненулевым io.stat.
func TestCulpritsForeignOver(t *testing.T) {
	user := fmt.Sprintf("/user.slice/user-%d.slice/user@%d.service/", os.Getuid(), os.Getuid())
	sess := user + "agents.slice/agent-sess9-1.scope"
	c := SumCulprits([]Step{{Processes: []Process{{PID: 7, Start: 1, Comm: "go", WriteBytes: 50 << 20, Cgroup: sess}},
		Cgroups: []Cgroup{{Path: sess, WriteBytes: 40 << 20},
			{Path: "/system.slice/docker-0123456789abcdef0123.scope", WriteBytes: 10 << 20, ReadBytes: 45 << 20},
			{Path: "/system.slice/dbus-broker.service", WriteBytes: 1 << 20}, {Path: user + "dbus-broker.service", WriteBytes: 1 << 20},
			{Path: fmt.Sprintf("/user.slice/user-%d.slice/session-3.scope", os.Getuid()), WriteBytes: 1 << 20}}}})
	main := c.MainCgroup()
	if main != sess {
		t.Fatalf("главная %q", main)
	}
	if f, ok := c.ForeignOver(main); !ok || f != (Ranked{"docker-0123456789ab", 55 << 20}) {
		t.Fatalf("чужая сверх главной: %+v %v", f, ok)
	}
	if c.Readable["dbus-broker.service"] || !c.Readable["sess9"] || !c.Readable["session-3.scope"] {
		t.Fatalf("своё по имени: %+v", c.Readable)
	}
	if f, ok := c.ForeignOver(""); !ok || f != (Ranked{"docker-0123456789ab", 55 << 20}) {
		t.Fatalf("без главной не выбрана чужая cgroup с наибольшим I/O: %+v %v", f, ok)
	}
	// чужая не больше меры главной (запись её процессов, 50 МБ) — не названа: шапка старых случаев опирается на это
	for _, foreignMB := range []int64{50, 30} {
		c := SumCulprits([]Step{{Processes: []Process{{PID: 7, Start: 1, Comm: "go", WriteBytes: 50 << 20, Cgroup: sess}},
			Cgroups: []Cgroup{{Path: sess, WriteBytes: 40 << 20}, {Path: "/system.slice/snapperd.service", WriteBytes: foreignMB << 20}}}})
		if f, ok := c.ForeignOver(sess); ok {
			t.Fatalf("чужая %d МБ при главной 50 МБ названа: %+v", foreignMB, f)
		}
	}
}

func TestKernelOverWithoutMainOrForeign(t *testing.T) {
	c := Culprit{KernelWrite: 1}
	if !c.KernelOver() {
		t.Fatalf("фон ядра без cgroup не распознан: %+v", c)
	}
	small := Culprit{KernelWrite: 500 << 20, Foreign: Ranked{Name: "docker", Value: 1 << 20}} // чужая мала: фон не теряется
	if !small.KernelOver() {
		t.Fatalf("фон ядра 500 МБ при чужой 1 МБ без главной: %+v", small)
	}
	equal := Culprit{KernelWrite: 500 << 20, Foreign: Ranked{Name: "docker", Value: 500 << 20}}
	if !equal.KernelOver() {
		t.Fatalf("фон с пустой главной и равной чужой записью не распознан: %+v", equal)
	}
	c.Main = "/user.slice/agent-old.scope" // старый случай с неизвестной мерой главной сохраняет прежнее поведение
	if c.KernelOver() {
		t.Fatalf("старый случай с главной и нулевой MainValue изменил поведение: %+v", c)
	}
}

func TestSummarizeKernelOverClassAndMainWriterControl(t *testing.T) {
	now := time.Date(2026, 12, 3, 22, 3, 58, 0, time.FixedZone("CET", 3600))
	cases := []Case{
		{Start: now, DurMS: 3000, Culprits: &Culprit{Main: "/user.slice/app-com.google.Chrome@abcdef.service", MainValue: 370 << 20,
			MainWrite: 195 << 20, MainRead: 175 << 20, KernelWrite: 1096 << 20, DeviceWrite: 1291 << 20}},
		{Start: now.Add(time.Minute), DurMS: 3000, Culprits: &Culprit{Main: "/system.slice/app.service", MainValue: 800 << 20,
			MainWrite: 800 << 20, KernelWrite: 200 << 20, DeviceWrite: 1000 << 20}},
		{Start: now.Add(2 * time.Minute), DurMS: 3000, Culprits: &Culprit{Main: "/system.slice/clickhouse.service", MainValue: 1033 << 20,
			MainWrite: 1033 << 20, KernelWrite: 1236 << 20}},
		{Start: now.Add(3 * time.Minute), DurMS: 3000, Culprits: &Culprit{Main: "/system.slice/docker.service", MainValue: 5 << 20,
			MainWrite: 5 << 20, CgroupWrite: []Ranked{{Name: "docker.service", Value: 107 << 20}}, KernelWrite: 200 << 20}},
		{Start: now.Add(4 * time.Minute), DurMS: 3000, Culprits: &Culprit{Main: "/user.slice/agent.service", MainValue: 10 << 20,
			MainWrite: 10 << 20, CgroupDirty: []Ranked{{Name: "agent.service", Value: 300 << 20}},
			CgroupWrite: []Ranked{{Name: "agent.service", Value: 20 << 20}}, CgroupOwn: map[string]int64{"agent.service": 20 << 20}, KernelWrite: 500 << 20}},
	}
	s := Summarize(cases, now, now.Add(time.Hour), 0)
	got := map[string]int{}
	for _, row := range s.Main {
		got[row.Name] = row.Cases
	}
	if got["фон ядра"] != 1 || got["com.google.Chrome"] != 0 || got["app.service"] != 1 || got["clickhouse.service"] != 1 ||
		got["docker.service"] != 1 || got["agent.service"] != 1 {
		t.Fatalf("main classes = %+v", s.Main)
	}
}

// Переиспользованный pid может замкнуть цепочку предков: глубина конечна, проход не виснет.
func TestProcDepthStopsOnReusedPIDCycle(t *testing.T) {
	r := &processReader{procs: map[int]*procEntry{20: {ppid: 30}, 30: {ppid: 20}}}
	done := make(chan int, 1)
	go func() { done <- r.procDepth(20) }()
	select {
	case d := <-done:
		if d > len(r.procs) {
			t.Fatalf("глубина %d больше числа процессов %d", d, len(r.procs))
		}
	case <-time.After(5 * time.Second):
		t.Fatal("procDepth не вышел из цикла предков")
	}
}

func TestForgetUnseenCarriesGrandchildExitAccountingBottomUp(t *testing.T) {
	for range 50 {
		r := &processReader{pass: 10, exited: map[int]*exitedChildren{}, procs: map[int]*procEntry{
			10: {ppid: 1, read: 10, write: 20, pass: 9},
			20: {ppid: 10, read: 0, write: 0, pass: 9}, // bash без своего I/O
			30: {ppid: 20, read: 30, write: 40, pass: 9},
		}}
		r.forgetUnseen() // порядок map не должен влиять на перенос к init
		if _, ok := r.exited[20]; ok || r.exited[10] != nil {
			t.Fatalf("осиротевший вычет остался: %+v", r.exited)
		}
		if got := r.exited[1]; got == nil || got.read != 40 || got.write != 60 {
			t.Fatalf("вычет у init = %+v, want read=40 write=60", got)
		}
		r.all = []Process{{PID: 1, ReadBytes: 100, WriteBytes: 120}}
		r.applyExited()
		if got := r.all[0]; got.ReadBytes != 60 || got.WriteBytes != 60 || !got.Children {
			t.Fatalf("дед получил повторный I/O внука: %+v", got)
		}
	}
}

func TestSumCulpritsExcludesSwapInFromMainAndForeignMeasures(t *testing.T) {
	user := fmt.Sprintf("/user.slice/user-%d.slice/user@%d.service/", os.Getuid(), os.Getuid())
	a := user + "agents.slice/agent-a-1.scope"
	b := user + "agents.slice/agent-b-1.scope"
	service := "/system.slice/foreign.service"
	c := SumCulprits([]Step{{
		Processes: []Process{{PID: 1, Start: 1, Comm: "writer", WriteBytes: 1 << 20, Cgroup: a}},
		Cgroups:   []Cgroup{{Path: b, SwapIn: 25_600}, {Path: service, SwapIn: 25}},
	}})
	if got := c.MainCgroup(); got != a {
		t.Fatalf("swap-in вытеснил пишущую главную cgroup: %q", got)
	}
	if c.cgroupTotal[b] != 0 || c.cgroupTotal[service] != 0 {
		t.Fatalf("swap-in попал в меру главной: %+v", c.cgroupTotal)
	}
	if f, ok := c.ForeignOver(a); ok {
		t.Fatalf("чужая cgroup только со swap-in стала Foreign: %+v", f)
	}
	c = SumCulprits([]Step{{Cgroups: []Cgroup{{Path: b, SwapIn: 25}}}})
	if c.MainCgroup() != "" {
		t.Fatalf("cgroup только со swap-in стала главной: %q", c.MainCgroup())
	}
}

func TestForeignIOIgnoresSwapInWithoutMain(t *testing.T) {
	user := fmt.Sprintf("/user.slice/user-%d.slice/user@%d.service/", os.Getuid(), os.Getuid())
	main := user + "agents.slice/agent-a-1.scope"
	foreign := "/system.slice/foreign.service"
	c := SumCulprits([]Step{{
		Processes: []Process{{PID: 1, Start: 1, Comm: "writer", WriteBytes: 1 << 20, Cgroup: main}},
		Cgroups:   []Cgroup{{Path: foreign, SwapIn: 25_000}},
	}})
	if got := c.MainCgroup(); got != main {
		t.Fatalf("главная cgroup = %q, ожидалась пишущая %q", got, main)
	}
	if c.foreignIO["foreign.service"] != 0 {
		t.Fatalf("swap-in попал в меру чужой cgroup: %+v", c.foreignIO)
	}
	if got, ok := c.ForeignOver(""); ok {
		t.Fatalf("чужая cgroup только со swap-in стала Foreign без главной: %+v", got)
	}
}

func TestFinishStoresMainWriteAndRead(t *testing.T) {
	r := NewRecorder(Default())
	main := "/user.slice/agent-main-1.scope"
	r.ring.Add(Record{Kind: KindDetail, Step: Step{At: time.Now(),
		Processes: []Process{{PID: 1, Start: 1, Comm: "writer", WriteBytes: 100, Cgroup: main}},
		Cgroups:   []Cgroup{{Path: main, ReadBytes: 200}}}})
	c := Case{Start: time.Now(), End: time.Now(), DurMS: 1000}
	r.finish(&c)
	if c.Culprits == nil || c.Culprits.Main != main || c.Culprits.MainWrite != 100 || c.Culprits.MainRead != 200 || c.Culprits.MainValue != 300 {
		t.Fatalf("меры главной не сохранены: %+v", c.Culprits)
	}
	if !c.Culprits.ReadMostly() {
		t.Fatalf("чтение больше записи, но ReadMostly=false: %+v", c.Culprits)
	}
}

// Пустая команда на позднем шаге (процесс ушёл до чтения) не затирает прочитанную раньше.
func TestSumCulpritsKeepsEarlierCommand(t *testing.T) {
	c := SumCulprits([]Step{
		{Processes: []Process{{PID: 10, Start: 1, Comm: "dd", WriteBytes: 1, Cmdline: "dd --write", CWD: "/w"}}},
		{Processes: []Process{{PID: 10, Start: 1, Comm: "dd", WriteBytes: 1}}},
	})
	if got := c.ProcessDetails["dd(10)"]; got.Cmdline != "dd --write" || got.CWD != "/w" {
		t.Fatalf("команда затёрта: %+v", c.ProcessDetails)
	}
}

func TestSelfReadBytes(t *testing.T) {
	root := t.TempDir()
	if _, err := SelfReadBytes(root); err == nil {
		t.Fatal("нет файла io: нужна ошибка, а не ноль")
	}
	if err := os.MkdirAll(filepath.Join(root, "self"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "self", "io"), []byte("rchar: 7\nread_bytes: 4096\nwrite_bytes: 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := SelfReadBytes(root)
	if err != nil || got != 4096 {
		t.Fatalf("SelfReadBytes = %d, %v", got, err)
	}
	if err := os.WriteFile(filepath.Join(root, "self", "io"), []byte("write_bytes: 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got, err := SelfReadBytes(root); err == nil {
		t.Fatalf("нет строки read_bytes: нужна ошибка, а не %d", got)
	}
}

// Главный процесс — из главной cgroup, не самый большой по машине: класс тикета хозяину.
func TestMainProcFromMainCgroup(t *testing.T) {
	main, other := "/user.slice/a/agent-x-1.scope", "/user.slice/a/app-chrome.scope"
	details := []Step{{Processes: []Process{
		{PID: 1, Comm: "chrome", WriteBytes: 900, Cgroup: other},
		{PID: 2, Comm: "go", WriteBytes: 300, Cgroup: main},
		{PID: 3, Comm: "rg", ReadBytes: 200, Cgroup: main},
		{PID: 4, Comm: "bash", WriteBytes: 10, Cgroup: main},
	}, Cgroups: []Cgroup{{Path: main, ReadBytes: 2000}}}}
	c := SumCulprits(details)
	if got := c.MainCgroup(); got != main {
		t.Fatalf("главная %q", got)
	}
	if got := c.MainProc(main); got != "go(2)" {
		t.Fatalf("главный процесс %q", got)
	}
	if got := c.MainProc(""); got != "" {
		t.Fatalf("без главной: %q", got)
	}
}

func TestGraftParentChainCapturedFromDetails(t *testing.T) {
	main := "/user.slice/app.slice/graft-heavy-4018124.scope"
	chain := []Process{{PID: 80, PPID: 70, Comm: "bash", Cgroup: "/user.slice/agents.slice/agent-dream-master-12.scope"},
		{PID: 70, PPID: 1, Comm: "claude", Cgroup: "/user.slice/agents.slice/agent-dream-master-12.scope"}}
	steps := []Step{{Processes: []Process{
		{PID: 4018124, PPID: 80, Comm: "graft", Cgroup: main},
		{PID: 80, PPID: 70, Comm: "bash", Cgroup: "/user.slice/agents.slice/agent-other-master-12.scope"},
	}, graftScopes: []GraftScope{{Path: main, ParentChain: chain}}}}
	got := graftParentChain(main, steps)
	if len(got) != 2 || got[0].PID != 80 || got[1].PID != 70 {
		t.Fatalf("parent chain = %+v", got)
	}
	got[0].Cgroup = "changed"
	if steps[0].graftScopes[0].ParentChain[0].Cgroup == "changed" {
		t.Fatal("parent chain shares backing storage with detail record")
	}
	if got := graftParentChain("/user.slice/app.slice/graft-heavy-4018125.scope", steps); got != nil {
		t.Fatalf("chain for unrecorded graft process = %+v", got)
	}
	// Process tops alone must not be used to reconstruct a chain: the scope owner is captured live once.
	if got := graftParentChain(main, []Step{{Processes: steps[0].Processes}}); got != nil {
		t.Fatalf("reconstructed chain from process tops: %+v", got)
	}
}

func TestCaptureGraftScopeWhenChildHasIOButGraftIsNotTop(t *testing.T) {
	fp := fakeProc{t: t, root: t.TempDir()}
	const main = "/user.slice/agents.slice/agents-graft.slice/graft-heavy-4018124.scope"
	fp.set(4018124, 80, 1, "graft", 0, 0, 0)
	fp.set(80, 70, 2, "bash", 0, 0, 0)
	fp.set(70, 1, 3, "claude", 0, 0, 0)
	writeFile(t, filepath.Join(fp.root, "4018124", "cgroup"), "0::"+main+"\n")
	writeFile(t, filepath.Join(fp.root, "80", "cgroup"), "0::/user.slice/agents.slice/agent-dream-master-70.scope\n")
	writeFile(t, filepath.Join(fp.root, "70", "cgroup"), "0::/user.slice/agents.slice/agent-dream-master-70.scope\n")
	graftDir := t.TempDir()
	writeFile(t, filepath.Join(graftDir, "graft-heavy-4018124.scope"), "dream:exec:user-word\n")
	r := &DetailReader{procRoot: fp.root, graftDir: graftDir, cgroups: &cgroupReader{leaves: []string{"user.slice/agents.slice/agents-graft.slice/graft-heavy-4018124.scope"},
		groups: map[string]*cgroupEntry{strings.TrimPrefix(main, "/"): {}}, graftLeaves: []string{main}}}
	step := Step{Processes: []Process{{PID: 500, PPID: 4018124, Comm: "user-word", ReadBytes: 2 << 30, Cgroup: main},
		{PID: 900, PPID: 1, Comm: "chrome", WriteBytes: 1 << 20, Cgroup: "/user.slice/app.slice/chrome.scope"}}}
	if err := r.captureGraftScopes(&step); err != nil {
		t.Fatal(err)
	}
	if len(step.graftScopes) != 1 || step.graftScopes[0].Kind != "dream:exec:user-word" || len(step.graftScopes[0].ParentChain) != 2 {
		t.Fatalf("captured scope: %+v", step.graftScopes)
	}
	if chain := step.graftScopes[0].ParentChain; chain[0].PID != 80 || chain[1].PID != 70 || !strings.Contains(chain[0].Cgroup, "agent-dream-master") {
		t.Fatalf("live parent chain: %+v", chain)
	}
	rec := NewRecorder(Default())
	step.At = time.Now()
	step.Cgroups = []Cgroup{{Path: main, ReadBytes: 2 << 30}}
	rec.Detail(step)
	c := Case{Start: step.At, End: step.At, DurMS: 3_000}
	rec.finish(&c)
	if c.Culprits == nil || c.Culprits.GraftKind != "dream:exec:user-word" || len(c.Culprits.ParentChain) != 2 {
		t.Fatalf("recorded case missed discovered graft data: %+v", c.Culprits)
	}
	writeFile(t, filepath.Join(graftDir, "graft-heavy-4018124.scope"), "shop:test-unit\n")
	if err := r.captureGraftScopes(&step); err != nil {
		t.Fatal(err)
	}
	if got := step.graftScopes[len(step.graftScopes)-1].Kind; got != "dream:exec:user-word" {
		t.Fatalf("scope cache reread kind after observation: %q", got)
	}
	// A descriptor can report ENODEV between the tree walk and scope capture.
	rel := strings.TrimPrefix(main, "/")
	r.cgroups.forget(rel)
	step = Step{}
	if err := r.captureGraftScopes(&step); err != nil || len(step.graftScopes) != 0 {
		t.Fatalf("captured a removed scope: %+v %v", step.graftScopes, err)
	}
	r.cgroups.groups[rel] = &cgroupEntry{instance: evictors.Instance{Inode: 42}}
	if err := r.captureGraftScopes(&step); err != nil || len(step.graftScopes) != 1 || step.graftScopes[0].Kind != "shop:test-unit" {
		t.Fatalf("failed to capture the replacement: %+v %v", step.graftScopes, err)
	}
}

func TestCaptureGraftScopesDropsCacheWhenScopeDisappears(t *testing.T) {
	fp := fakeProc{t: t, root: t.TempDir()}
	const main = "/user.slice/app.slice/graft-heavy-4018124.scope"
	fp.set(4018124, 1, 1, "graft", 0, 0, 0)
	writeFile(t, filepath.Join(fp.root, "4018124", "cgroup"), "0::"+main+"\n")
	graftDir := t.TempDir()
	writeFile(t, filepath.Join(graftDir, "graft-heavy-4018124.scope"), "dream:exec:user-word\n")
	r := &DetailReader{procRoot: fp.root, graftDir: graftDir,
		cgroups: &cgroupReader{groups: map[string]*cgroupEntry{strings.TrimPrefix(main, "/"): {}}, graftLeaves: []string{main}}}
	var step Step
	if err := r.captureGraftScopes(&step); err != nil {
		t.Fatal(err)
	}
	if _, ok := r.cgroups.graftSeen[main]; !ok {
		t.Fatal("active scope missing from cache")
	}
	r.cgroups.graftLeaves = nil
	step = Step{}
	if err := r.captureGraftScopes(&step); err != nil {
		t.Fatal(err)
	}
	if len(r.cgroups.graftSeen) != 0 || len(step.graftScopes) != 0 {
		t.Fatalf("disappeared scope retained: cache=%v step=%+v", r.cgroups.graftSeen, step.graftScopes)
	}
}

func TestCgroupRefreshCachesGraftScopesFromLeaves(t *testing.T) {
	root := t.TempDir()
	main := filepath.Join(root, "user.slice", "app.slice", "graft-heavy-4018124.scope")
	child := filepath.Join(main, "child")
	if err := os.MkdirAll(child, 0o700); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(child, "cgroup.procs"), "4018124\n")
	r := newCgroupReader(root, nil)
	defer r.close()
	if err := r.refresh(time.Now()); err != nil {
		t.Fatal(err)
	}
	want := "/user.slice/app.slice/graft-heavy-4018124.scope"
	if len(r.graftLeaves) != 1 || r.graftLeaves[0] != want {
		t.Fatalf("graft scopes cached at leaf refresh = %v, want [%s]", r.graftLeaves, want)
	}
}

func TestFinishCopiesCapturedGraftMetadataIntoCase(t *testing.T) {
	const main = "/user.slice/agents.slice/agents-graft.slice/graft-heavy-4018124.scope"
	now := time.Now()
	chain := []Process{{PID: 80, PPID: 70, Comm: "bash", Cgroup: "/user.slice/agents.slice/agent-dream-master-70.scope"}}
	r := NewRecorder(Default())
	r.ring.Add(Record{Kind: KindDetail, Step: Step{At: now, Processes: []Process{{PID: 500, PPID: 4018124, Comm: "user-word", ReadBytes: 2 << 30, Cgroup: main}},
		Cgroups: []Cgroup{{Path: main, ReadBytes: 2 << 30}}, graftScopes: []GraftScope{{Path: main, Kind: "dream:exec:user-word", ParentChain: chain}}}})
	c := Case{Start: now, End: now, DurMS: 3_000}
	r.finish(&c)
	if c.Culprits == nil || c.Culprits.Main != main || c.Culprits.GraftKind != "dream:exec:user-word" || len(c.Culprits.ParentChain) != 1 || c.Culprits.ParentChain[0].PID != 80 {
		t.Fatalf("case graft metadata: %+v", c.Culprits)
	}
}

// Простой памяти без обмена с диском — не тихий (синтетика тикета io-memory-only-quiet: 25 шагов по 100 мс, memory
// full 2250 мс, обмен 0); записанный тихий случай 02.11 02:12:30 (1699 мс, io full 1104, memory full 523, чтение
// 272 КиБ) — тихий, как был; граница — половина случая.
func TestQuietNotMemoryStall(t *testing.T) {
	r := NewRecorder(Default())
	base := time.Now()
	for i := range 25 {
		r.Step(Step{At: base.Add(time.Duration(i) * 100 * time.Millisecond), MemFullUS: 90_000})
	}
	got := r.Close()
	if len(got) != 1 || got[0].MemFullMS != 2250 || got[0].Quiet {
		t.Fatalf("простой памяти без обмена: %+v", got)
	}
	q := Default().QuietBytes
	for _, tc := range []struct {
		c     Case
		quiet bool
	}{
		{Case{DurMS: 1699, IOFullMS: 1104, MemFullMS: 523, ReadB: 278528}, true},
		{Case{DurMS: 1000, MemFullMS: 499}, true},
		{Case{DurMS: 1000, MemFullMS: 500}, false},
		{Case{DurMS: 1000, IOFullMS: 900, WriteB: q}, false},
	} {
		if got := quietCase(&tc.c, q); got != tc.quiet {
			t.Errorf("%+v: тихий %v, ждали %v", tc.c, got, tc.quiet)
		}
	}
}

func TestCollectorEmptyLeafAndMissingSwap(t *testing.T) {
	root := t.TempDir()
	r := newCgroupReader(root, nil)
	defer r.close()
	empty := filepath.Join(root, r.userSlice, "session-3.scope")
	active := filepath.Join(root, r.userSlice, "user@1.service", "app.slice", "demo.service")
	for _, dir := range []string{empty, active, filepath.Join(root, "system.slice", "empty.service")} {
		writeFile(t, filepath.Join(dir, "cgroup.procs"), "")
		writeFile(t, filepath.Join(dir, "memory.stat"), "anon 1000\nfile_dirty 0\nfile_writeback 0\n")
	}
	writeFile(t, filepath.Join(active, "cgroup.procs"), "42\n")
	for _, name := range []string{"io.pressure", "memory.pressure"} {
		writeFile(t, filepath.Join(active, name), "some total=0\nfull total=0\n")
	}
	writeFile(t, filepath.Join(empty, "memory.swap.current"), "4096\n")
	read := func(wantErr bool) map[string]evictors.Group {
		t.Helper()
		s := Step{At: time.Now()}
		skipped, err := r.read(&s)
		if err != nil || (skipped != nil) != wantErr || wantErr && !strings.Contains(skipped.Error(), "memory.swap.current") {
			t.Fatalf("read: %v %v", skipped, err)
		}
		groups := make(map[string]evictors.Group)
		for _, g := range s.memoryGroups {
			groups[filepath.Base(g.Path)] = g
		}
		if len(groups) != 2 || groups["demo.service"].Anon != 1000 || groups["session-3.scope"].Anon != 1000 {
			t.Fatalf("groups: %+v", groups)
		}
		return groups
	}
	got := read(false)
	if !got["demo.service"].SwapMissing || got["session-3.scope"].Swap != 4096 {
		t.Fatalf("empty and missing: %+v", got)
	}
	for _, dir := range []string{active, empty} {
		writeFile(t, filepath.Join(dir, "memory.swap.current"), "invalid\n")
		got = read(true)
		if !got[filepath.Base(dir)].SwapMissing {
			t.Fatalf("bad counter: %+v", got)
		}
		writeFile(t, filepath.Join(dir, "memory.swap.current"), "16384\n")
	}
	got = read(false)
	for _, g := range got {
		if g.SwapMissing || g.Swap != 16384 {
			t.Fatalf("recovered: %+v", g)
		}
	}
}

func TestCollectorEmptyLeafReplacedBetweenPasses(t *testing.T) {
	root := t.TempDir()
	r := newCgroupReader(root, nil)
	defer r.close()
	dir := filepath.Join(root, r.userSlice, "session-1.scope")
	read := func(at time.Time, swap int64) evictors.Instance {
		t.Helper()
		writeFile(t, filepath.Join(dir, "cgroup.procs"), "")
		writeFile(t, filepath.Join(dir, "memory.stat"), "anon 10\n")
		writeFile(t, filepath.Join(dir, "memory.swap.current"), fmt.Sprintln(swap))
		s := Step{At: at}
		skip, err := r.read(&s)
		if skip != nil || err != nil || len(s.memoryGroups) != 1 || s.memoryGroups[0].Swap != swap || s.memoryGroups[0].Instance.Inode == 0 {
			t.Fatalf("empty leaf: %+v, %v %v", s.memoryGroups, skip, err)
		}
		return s.memoryGroups[0].Instance
	}
	at := time.Now()
	first := read(at, 4096)
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	if second := read(at.Add(cgroupLeavesEvery), 8192); second == first {
		t.Fatalf("reused empty leaf instance %+v", first)
	}
}

// A removed path and one replaced between walks must both release the entire
// entry. Keep the old directory outside the tree to preclude test inode reuse.
func TestCollectorDropWholeEntry(t *testing.T) {
	for _, replace := range []bool{false, true} {
		t.Run(fmt.Sprintf("replace=%t", replace), func(t *testing.T) {
			root := t.TempDir()
			r := newCgroupReader(root, []string{"259:0"})
			defer r.close()
			rel := filepath.Join(r.userSlice, "graft-heavy-4018124.scope")
			dir := filepath.Join(root, rel)
			write := func(n int) {
				for name, data := range map[string]string{
					"cgroup.procs":        "25\n",
					"io.pressure":         fmt.Sprintf("some total=%d\nfull total=%d\n", n, n),
					"memory.pressure":     fmt.Sprintf("some total=%d\nfull total=%d\n", n, n),
					"cpu.stat":            fmt.Sprintf("usage_usec %d\n", n),
					"io.stat":             fmt.Sprintf("259:0 rbytes=%d wbytes=0 rios=1 wios=0\n", n),
					"io.max":              fmt.Sprintf("259:0 rbps=%d\n", n),
					"memory.stat":         fmt.Sprintf("anon 65536\npswpin %d\npswpout %d\npgmajfault %d\n", n, n, n),
					"memory.swap.current": fmt.Sprintln(n),
				} {
					writeFile(t, filepath.Join(dir, name), data)
				}
			}
			at := time.Now()
			read := func() Step {
				at = at.Add(cgroupLeavesEvery)
				s := Step{At: at}
				if skip, err := r.read(&s); skip != nil || err != nil {
					t.Fatalf("%v %v", skip, err)
				}
				return s
			}
			write(1)
			read()
			write(10)
			read()
			old := r.groups[rel]
			files := []*cachedFile{&old.ioStat, &old.memStat, &old.ioPSI, &old.memPSI, &old.cpuStat, &old.swapCurrent, &old.ioMax}
			for _, f := range files {
				if f.f == nil {
					t.Fatalf("not opened: %s", f.path)
				}
			}
			r.graftSeen = map[string]GraftScope{"/" + rel: {Kind: "old"}}
			if err := os.Rename(dir, filepath.Join(t.TempDir(), "old")); err != nil {
				t.Fatal(err)
			}
			if replace {
				write(20)
			}
			s := read()
			for _, f := range files {
				if f.f != nil {
					t.Errorf("left open: %s", f.path)
				}
			}
			if _, ok := r.graftSeen["/"+rel]; ok {
				t.Error("old scope metadata retained")
			}
			if !replace {
				if r.groups[rel] != nil || len(s.memoryGroups) != 0 {
					t.Fatal("removed group still cached")
				}
				return
			}
			if len(s.Cgroups) != 1 || len(s.memoryGroups) != 1 || s.memoryGroups[0].Swap != 20 || s.memoryGroups[0].Instance == old.instance {
				t.Fatalf("missing replacement: %+v %+v", s.Cgroups, s.memoryGroups)
			}
			g := s.Cgroups[0]
			if g.ReadBytes != 20 || g.Cap.RBps != 20 || g.SwapIn != 20 || g.SwapOut != 20 || g.Majflt != 20 ||
				g.IOFullUS != 20 || g.MemFullUS != 20 || g.CPUUS != 20 {
				t.Fatalf("mixed counter baselines: %+v", g)
			}
		})
	}
}

func TestCollectorNewEmptyLeafBecomesActive(t *testing.T) {
	root := t.TempDir()
	r := newCgroupReader(root, []string{"259:0"})
	defer r.close()
	start := time.Now()
	read := func(offset time.Duration) Step {
		t.Helper()
		s := Step{At: start.Add(offset)}
		if skip, err := r.read(&s); skip != nil || err != nil {
			t.Fatalf("%v %v", skip, err)
		}
		return s
	}
	read(0)
	dir := filepath.Join(root, "new.scope")
	writeFile(t, filepath.Join(dir, "cgroup.procs"), "")
	writeFile(t, filepath.Join(dir, "io.pressure"), "some total=0\nfull total=0\n")
	writeFile(t, filepath.Join(dir, "memory.pressure"), "some total=0\nfull total=0\n")
	writeFile(t, filepath.Join(dir, "io.stat"), "259:0 rbytes=345 wbytes=0 rios=1 wios=0\n")
	read(cgroupLeavesEvery)
	writeFile(t, filepath.Join(dir, "cgroup.procs"), "42\n")
	got := read(cgroupLeavesEvery + time.Second)
	if len(got.Cgroups) != 1 || got.Cgroups[0].ReadBytes != 345 || r.newEmpty {
		t.Fatalf("missed activation: %+v", got.Cgroups)
	}
}
