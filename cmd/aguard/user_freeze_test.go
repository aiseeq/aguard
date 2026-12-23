package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/evictors"
	"github.com/aiseeq/aguard/internal/iowatch"
	"golang.org/x/sys/unix"
)

func TestInputObserverStoresOnlyEventTimes(t *testing.T) {
	typ := reflect.TypeFor[inputObserver]()
	allowed := map[string]bool{"mu": true, "devices": true, "last": true, "rescanned": true, "since": true} // since — начало наблюдения, не событие ввода
	for field := range typ.Fields() {
		if !allowed[field.Name] {
			t.Fatalf("input observer retains event state in %s (%v)", field.Name, field.Type)
		}
		if field.Name == "devices" && field.Type != reflect.TypeFor[map[string]int]() {
			t.Fatalf("device handles have type %v", field.Type)
		}
		if field.Name == "last" && field.Type != reflect.TypeFor[time.Time]() {
			t.Fatalf("last input state has type %v", field.Type)
		}
		if field.Name == "rescanned" && field.Type != reflect.TypeFor[time.Time]() {
			t.Fatalf("rescan timestamp has type %v", field.Type)
		}
		if field.Name == "since" && field.Type != reflect.TypeFor[time.Time]() {
			t.Fatalf("observation start has type %v", field.Type)
		}
		if field.Type == reflect.TypeFor[[]byte]() || field.Type == reflect.TypeFor[[]uint64]() {
			t.Fatalf("raw event data retained in %s", field.Name)
		}
	}
}

func TestInputEventPathsSelectCapabilitiesFromMachineProcSnapshot(t *testing.T) {
	// Captured from /proc/bus/input/devices on this host. The pseudo-kbd
	// devices expose only sleep/power/media keys and must not count as activity.
	devices := []byte(`I: Bus=0019 Vendor=0000 Product=0003 Version=0000
N: Name="Sleep Button"
H: Handlers=kbd event0
B: KEY=4000 0 0

I: Bus=0011 Vendor=0001 Product=0001 Version=ab83
N: Name="AT Translated Set 2 keyboard"
H: Handlers=sysrq kbd event3
B: KEY=402000007 ff803078f800d001 feffffdfffcfffff fffffffffffffffe

I: Bus=0011 Vendor=0002 Product=000a Version=0063
N: Name="TPPS/2 Elan TrackPoint"
H: Handlers=mouse0 event4
B: KEY=70000 0 0 0 0
B: REL=3

I: Bus=0018 Vendor=06cb Product=cec6 Version=0100
N: Name="SYNA801A:00 06CB:CEC6 Touchpad"
H: Handlers=mouse3 event11
B: KEY=e520 10000 0 0 0 0
B: ABS=2e0800000000003

I: Bus=0019 Vendor=0000 Product=0005 Version=0000
N: Name="Power Button"
H: Handlers=kbd event2
B: KEY=8000 10000000000000 0

I: Bus=0019 Vendor=0000 Product=0006 Version=0000
N: Name="Video Bus"
H: Handlers=kbd event9
B: KEY=3e000b00000000 0 0 0

I: Bus=0019 Vendor=0000 Product=0001 Version=0000
N: Name="Intel HID events"
H: Handlers=kbd event12
B: KEY=81000300000000 5000004000 1e294000000020 0

I: Bus=0019 Vendor=0000 Product=0001 Version=0000
N: Name="PC Speaker"
H: Handlers=kbd event13

I: Bus=0019 Vendor=0000 Product=0001 Version=0000
N: Name="ThinkPad Extra Buttons"
H: Handlers=kbd event14
B: KEY=400000000010040 40000 18040000 f000000000000000 50010000000000 0 101701b02102c04 280051195000 10e000000000000 0

I: Bus=0003 Vendor=046d Product=4086 Version=0111
N: Name="Logitech G703 LS"
H: Handlers=sysrq kbd leds mouse1 event5
B: KEY=3f00733fff 0 0 483ffff17aff32d bfd4444600000000 ffff0001 130ff38b17d007 ffff7bfad9415fff ffbeffdfffefffff fffffffffffffffe
B: REL=1943

I: Bus=0018 Vendor=06cb Product=cec6 Version=0100
N: Name="SYNA801A:00 06CB:CEC6 Mouse"
H: Handlers=mouse2 event10
B: KEY=30000 0 0 0 0
B: REL=3

I: Bus=0003 Vendor=03f0 Product=05b7 Version=0110
N: Name="HP, Inc HyperX Cloud III Wireless"
H: Handlers=event6
B: EV=9
B: ABS=10000000000

I: Bus=0003 Vendor=03f0 Product=05b7 Version=0110
N: Name="HP, Inc HyperX Cloud III Wireless Consumer Control"
H: Handlers=kbd event7
B: KEY=3800000000 e000000000000 0

I: Bus=0003 Vendor=03f0 Product=05b7 Version=0110
N: Name="HP, Inc HyperX Cloud III Wireless"
H: Handlers=kbd leds event8
B: KEY=1 100000000000000 0 0 0
B: MSC=10
B: LED=80
`)
	got := inputEventPaths(devices)
	want := []string{"/dev/input/event10", "/dev/input/event11", "/dev/input/event3", "/dev/input/event4", "/dev/input/event5"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("inputEventPaths() = %v, want %v", got, want)
	}
}

func TestConsumeInputEventsUses24ByteEventAndClearsRawBytes(t *testing.T) {
	buf := make([]byte, 24)
	stamp := uint64(42)
	binary.LittleEndian.PutUint64(buf[0:8], stamp)
	binary.LittleEndian.PutUint64(buf[8:16], 250_000)
	for i := 16; i < len(buf); i++ {
		buf[i] = byte(i + 1)
	}
	monoNS := int64(41*time.Second + 250*time.Millisecond)
	now := time.Unix(10, 0)
	got := consumeInputEvents(buf, now, monoNS, time.Time{})
	if want := now.Add(time.Second); !got.Equal(want) {
		t.Fatalf("event timestamp = %s, want %s", got, want)
	}
	if !bytes.Equal(buf, make([]byte, len(buf))) {
		t.Fatalf("raw input bytes remain after parsing: %x", buf)
	}
}

func TestInputObserverPollSetsMonotonicClockOnOpenedDevice(t *testing.T) {
	file, err := os.CreateTemp(t.TempDir(), "input-device")
	if err != nil {
		t.Fatal(err)
	}
	path := "/dev/input/event3"
	devices := []byte("I: Bus=0011\nN: Name=\"AT Translated Set 2 keyboard\"\nH: Handlers=kbd event3\nB: KEY=402000007 ff803078f800d001 feffffdfffcfffff fffffffffffffffe\n")
	opened, configured := false, false
	o := newInputObserver()
	readable, err := o.pollWith(time.Now(), devices, true,
		func(gotPath string, flags int, mode uint32) (int, error) {
			opened = gotPath == path
			return unix.Open(file.Name(), flags, mode)
		},
		func(fd int, request uint, clock int) error {
			configured = fd >= 0 && request == 0x400445a0 && clock == unix.CLOCK_MONOTONIC
			return nil
		})
	if err != nil {
		t.Fatal(err)
	}
	if !opened || !configured || !readable || len(o.devices) != 1 {
		t.Fatalf("poll did not open and configure device: opened=%t configured=%t readable=%t devices=%v", opened, configured, readable, o.devices)
	}
	o.close()
}

func TestInputObserverPollUsesWorkingClockIoctlOnHostDevices(t *testing.T) {
	procDevices, err := os.ReadFile("/proc/bus/input/devices")
	if err != nil {
		t.Skipf("input device snapshot unavailable: %v", err)
	}
	if len(inputEventPaths(procDevices)) == 0 {
		t.Skip("host has no keyboard or pointer devices")
	}
	o := newInputObserver()
	readable, pollErr := o.poll(time.Now(), procDevices, true)
	defer o.close()
	if len(o.devices) > 0 && !readable {
		t.Fatalf("poll opened devices but reported none readable: %v", pollErr)
	}
	if strings.Contains(fmt.Sprint(pollErr), "set EVIOCSCLOCKID(CLOCK_MONOTONIC)") {
		t.Fatalf("production poll could not set monotonic evdev clock: %v", pollErr)
	}
	if !readable {
		t.Skipf("host input devices are not readable by this test user: %v", pollErr)
	}
}

func TestUserFreezeLeavesDefaultDetailIntervalUntouched(t *testing.T) {
	if got, want := iowatch.Default().DetailIdle.D(), 5*time.Second; got != want {
		t.Fatalf("default detail idle interval is %s, want %s", got, want)
	}
}

func TestUserFreezeCgroupSelectionExcludesBackgroundAndConfiguredServices(t *testing.T) {
	for _, path := range []string{
		"/user.slice/user-1000.slice/user@1000.service/session.slice",
		"/user.slice/user-1000.slice/user@1000.service/session.slice/plasma-kwin_wayland.service",
		"/user.slice/user-1000.slice/user@1000.service/session.slice/plasma-plasmashell.service",
		"/user.slice/user-1000.slice/user@1000.service/session.slice/pipewire.service",
		"/user.slice/user-1000.slice/user@1000.service/app.slice/app-org.kde.konsole-824997.scope",
		"/user.slice/user-1000.slice/user@1000.service/app.slice/app-org.kde.konsole@6395d92ba85e4da996b404a1d9988072.service",
	} {
		if !sessionCgroupPath(path) {
			t.Errorf("sessionCgroupPath(%q) = false", path)
		}
	}
	for _, path := range []string{
		"/agents.slice/agent-1.scope",
		"/clickhouse.slice/server.service",
		"/user.slice/user-1000.slice/user@1000.service/app.slice/google-workspace-mcp.service",
		"/user.slice/user-1000.slice/user@1000.service/app.slice/aguard-forkguard.service",
		"/user.slice/user-1000.slice/user@1000.service/app.slice/drkonqi-coredump-launcher@52-16387-1943025_186294746-0.service",
		"/user.slice/user-1000.slice/user@1000.service/app.slice/app-google-workspace-mcp@abc.service",
		"/user.slice/user-1000.slice/user@1000.service/app.slice/app-aguard-forkguard@abc.service",
		"/user.slice/user-1000.slice/user@1000.service/app.slice/app-drkonqi-123@abc.service",
	} {
		if sessionCgroupPath(path) {
			t.Errorf("sessionCgroupPath(%q) = true", path)
		}
	}
}

func TestKwinMachineJournalRecordUsesUserUnitAndIdentifier(t *testing.T) {
	// Captured from this machine's journal: _SYSTEMD_UNIT=user@1000.service,
	// _SYSTEMD_USER_UNIT=plasma-kwin_wayland.service, SYSLOG_IDENTIFIER=kwin_wayland.
	const captured = `{"_SYSTEMD_UNIT":"user@1000.service","_SYSTEMD_USER_UNIT":"plasma-kwin_wayland.service","SYSLOG_IDENTIFIER":"kwin_wayland","MESSAGE":"The main thread was hanging temporarily!","__REALTIME_TIMESTAMP":"1796734803534330","__CURSOR":"s=c7c91d8d0da44886ae8f4fdb43aea485;i=77a28a5;b=5203cb8f805446078a780adf39154dbb;m=8f41b0814c;t=6621eebb861fa;x=778def66958de32c"}`
	line, ok := parseKwinJournalLine([]byte(captured))
	if !ok {
		t.Fatal("rejected captured kwin journal record")
	}
	if _, hang, err := kwinHangTime(line); err != nil || !hang {
		t.Fatalf("captured kwin record: hang=%t err=%v", hang, err)
	}
	line.UserUnit = ""
	if _, hang, err := kwinHangTime(line); err != nil || hang {
		t.Fatalf("system-unit-only record accepted: hang=%t err=%v", hang, err)
	}
	line, ok = parseKwinJournalLine([]byte(strings.Replace(captured, "The main thread was hanging temporarily!", "normal repaint", 1)))
	if !ok {
		t.Fatal("rejected valid non-hang journal record")
	}
	if _, hang, err := kwinHangTime(line); err != nil || hang {
		t.Fatalf("non-hang message treated as a freeze: hang=%t err=%v", hang, err)
	}
}

func TestSessionCgroupDiscoveryIncludesMachineSessionLeaves(t *testing.T) {
	root := t.TempDir()
	for _, rel := range []string{
		"user.slice/user-1000.slice/user@1000.service/session.slice/plasma-kwin_wayland.service",
		"user.slice/user-1000.slice/user@1000.service/session.slice/plasma-plasmashell.service/child.scope",
	} {
		if err := os.MkdirAll(filepath.Join(root, rel), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	paths, err := sessionCgroups(root)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{
		filepath.Join(root, "user.slice/user-1000.slice/user@1000.service/session.slice"):                                        true,
		filepath.Join(root, "user.slice/user-1000.slice/user@1000.service/session.slice/plasma-kwin_wayland.service"):            true,
		filepath.Join(root, "user.slice/user-1000.slice/user@1000.service/session.slice/plasma-plasmashell.service"):             true,
		filepath.Join(root, "user.slice/user-1000.slice/user@1000.service/session.slice/plasma-plasmashell.service/child.scope"): true,
	}
	for _, path := range paths {
		delete(want, path)
	}
	if len(want) != 0 {
		t.Fatalf("session cgroup traversal omitted paths: %v", want)
	}
}

func TestUserFreezePSIRequiresFullTotal(t *testing.T) {
	some, full, err := parseUserPressure([]byte("some avg10=0.00 total=900000\nfull avg10=0.00 total=2500000\n"))
	if err != nil || some != 900000 || full != 2500000 {
		t.Fatalf("parseUserPressure() = %d, %d, %v", some, full, err)
	}
	for _, damaged := range []string{"some avg10=0 total=5\nfull\ttotal=x\n", "some avg10=0 total=5\n full total=x\n", "some\ttotal=5\nfull avg10=0 total=6\n"} {
		if some, full, err := parseUserPressure([]byte(damaged)); err == nil {
			t.Errorf("испорченная строка %q прочитана как %d, %d", damaged, some, full)
		}
	}
	if _, _, err := parseUserPressure([]byte("some avg10=0 total=2000000\n")); err == nil {
		t.Fatal("accepted PSI without full total")
	}
}

func TestUserFreezePSIWindowThresholdIsPerCgroupAndExactlyFiveSeconds(t *testing.T) {
	base := time.Now()
	points := func(ioUS, memUS int64) []psiPoint {
		out := make([]psiPoint, 5)
		for i := range out {
			from := base.Add(time.Duration(i) * time.Second)
			out[i] = psiPoint{from: from, to: from.Add(time.Second), io: ioUS, mem: memUS}
		}
		return out
	}
	threshold := userFreezeThreshold(iowatch.Default())
	resource, fullUS, ready, candidate := userFreezePSIWindow(points(10_000, 5_000), base.Add(5*time.Second), threshold)
	if !ready || candidate || resource != "io" || fullUS >= threshold {
		t.Fatalf("quiet cgroup window = %q, %d, ready=%t candidate=%t", resource, fullUS, ready, candidate)
	}
	resource, fullUS, ready, candidate = userFreezePSIWindow(points(500_000, 100_000), base.Add(5*time.Second), threshold)
	if !ready || !candidate || resource != "io" || fullUS < threshold {
		t.Fatalf("session cgroup window = %q, %d, ready=%t candidate=%t", resource, fullUS, ready, candidate)
	}
	_, fullUS, ready, candidate = userFreezePSIWindow(points(400_000, 0), base.Add(5*time.Second), threshold)
	if !ready || !candidate || fullUS != threshold {
		t.Fatalf("threshold boundary = %d, ready=%t candidate=%t", fullUS, ready, candidate)
	}
	resource, fullUS, ready, candidate = userFreezePSIWindow(points(100_000, 600_000), base.Add(5*time.Second), threshold)
	if !ready || !candidate || resource != "memory" || fullUS < threshold {
		t.Fatalf("memory session window = %q, %d, ready=%t candidate=%t", resource, fullUS, ready, candidate)
	}
}

func TestUserFreezeCPUPressureUsesSameThresholdAndWindow(t *testing.T) {
	base := time.Now()
	points := func(cpu int64, kind string) []psiPoint {
		out := make([]psiPoint, 5)
		for i := range out {
			from := base.Add(time.Duration(i) * time.Second)
			out[i] = psiPoint{from: from, to: from.Add(time.Second), cpu: cpu, cpuKind: kind}
		}
		return out
	}
	threshold := userFreezeThreshold(iowatch.Default())
	resource, value, ready, candidate := userFreezePSIWindow(points(threshold/5, "cpu-full"), base.Add(5*time.Second), threshold)
	if !ready || !candidate || resource != "cpu-full" || value != threshold {
		t.Fatalf("CPU above threshold = %q, %d, ready=%t candidate=%t", resource, value, ready, candidate)
	}
	resource, value, ready, candidate = userFreezePSIWindow(points(threshold/10, "cpu-some"), base.Add(5*time.Second), threshold)
	if !ready || candidate || resource != "cpu-some" || value != threshold/2 {
		t.Fatalf("CPU below threshold = %q, %d, ready=%t candidate=%t", resource, value, ready, candidate)
	}
}

func TestReadCPUPSIUsesSomeWhenFullUnsupported(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cpu.pressure")
	if err := os.WriteFile(path, []byte("some avg10=0.2 total=1250000\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	value, kind, err := readCPUPSI(path)
	if err != nil || value != 1250000 || kind != "cpu-some" {
		t.Fatalf("readCPUPSI = %d, %q, %v", value, kind, err)
	}
}

func TestUserFreezePSIWindowDropsPressureOutsideFiveSeconds(t *testing.T) {
	base := time.Now()
	history := []psiPoint{
		{from: base, to: base.Add(time.Second), io: 2_000_000},
		{from: base.Add(time.Second), to: base.Add(2 * time.Second)},
		{from: base.Add(2 * time.Second), to: base.Add(3 * time.Second)},
		{from: base.Add(3 * time.Second), to: base.Add(4 * time.Second)},
		{from: base.Add(4 * time.Second), to: base.Add(5 * time.Second)},
	}
	_, value, ready, candidate := userFreezePSIWindow(history, base.Add(6*time.Second), 2_000_000)
	if !ready || candidate || value != 0 {
		t.Fatalf("pressure outside sliding five-second window counted: %d, ready=%t candidate=%t", value, ready, candidate)
	}
}

func TestUserFreezePSIWindowWeightsPartialPointOverlap(t *testing.T) {
	base := time.Now()
	history := []psiPoint{{from: base, to: base.Add(2 * time.Second), io: 2_000_000}}
	_, value, ready, candidate := userFreezePSIWindow(history, base.Add(6*time.Second), 1_500_000)
	if !ready || candidate || value != 1_000_000 {
		t.Fatalf("partially overlapping PSI point counted as %d, ready=%t candidate=%t; want 1000000 us", value, ready, candidate)
	}
}

func TestUserFreezePSIWindowRequiresFiveSecondsOfObservedHistory(t *testing.T) {
	now := time.Now()
	history := []psiPoint{{from: now.Add(-time.Second), to: now, io: 3_000_000}}
	_, _, ready, candidate := userFreezePSIWindow(history, now, 2_000_000)
	if ready || candidate {
		t.Fatalf("one second of pressure was treated as a complete five-second window: ready=%t candidate=%t", ready, candidate)
	}
}

func TestUserFreezePSIWindowDoesNotTreatShortHistoryAsReady(t *testing.T) {
	now := time.Now()
	history := []psiPoint{{from: now.Add(-4 * time.Second), to: now, io: 3_000_000}}
	_, value, ready, candidate := userFreezePSIWindow(history, now, 2_000_000)
	if ready || candidate || value != 0 {
		t.Fatalf("short PSI history produced a partial-window result: value=%d ready=%t candidate=%t", value, ready, candidate)
	}
}

func TestUserFreezeSnapshotWaitsUntilEpisodeEndPlusTwentySeconds(t *testing.T) {
	base := time.Now().Truncate(time.Second)
	rec := iowatch.NewRecorder(iowatch.Default())
	rec.Detail(iowatch.Step{At: base, Cgroups: []iowatch.Cgroup{{Path: "/user.slice/chrome.service", SwapIn: 7}}})
	s := &ioService{series: iowatch.NewSeries(time.Second), rec: rec}
	s.cases = []iowatch.Case{{Start: base, End: base.Add(40 * time.Second), UserFreeze: &iowatch.UserFreeze{}}}
	s.refreshUserFreezeSnapshots(base.Add(25 * time.Second))
	if s.cases[0].UserFreeze.SnapshotComplete {
		t.Fatal("snapshot completed before the end of a long episode plus 20 seconds")
	}
	s.refreshUserFreezeSnapshots(base.Add(61 * time.Second))
	if !s.cases[0].UserFreeze.SnapshotComplete {
		t.Fatal("snapshot did not complete after the end of the episode plus 20 seconds")
	}
	if got := s.cases[0].UserFreeze.Evidence; got == nil || len(got.CgroupSwapIn) != 1 || got.CgroupSwapIn[0].Value != 7 {
		t.Fatalf("snapshot completed without capturing swap-in evidence: %+v", got)
	}
}

func TestUserFreezeCapturesSwapAndMajfltDetailsWithHourlyEvictor(t *testing.T) {
	base := time.Now().Truncate(time.Second)
	rec := iowatch.NewRecorder(iowatch.Default())
	rec.Detail(iowatch.Step{At: base, Cgroups: []iowatch.Cgroup{{Path: "/user.slice/chrome.service", SwapIn: 7, SwapOut: 3}},
		Processes: []iowatch.Process{{PID: 42, Start: 1, Comm: "chrome", Majflt: 11}}})
	agg := evictors.NewAggregate()
	agg.Add(&evictors.Interval{At: base.Add(-time.Hour), Changes: []evictors.Change{{Path: "/user.slice/agent-owner-9.scope",
		Session: true, Process: "agent", Anon: 2 << 20, OtherSwap: 5 << 20, Candidate: true}}})
	s := &ioService{rec: rec, evictors: agg}
	c := iowatch.Case{Start: base.Add(time.Second), End: base.Add(2 * time.Second), UserFreeze: &iowatch.UserFreeze{}}
	s.captureUserFreezeEvidence(&c)
	if got := c.UserFreeze.Evidence; got == nil || len(got.CgroupSwapIn) != 1 || got.CgroupSwapIn[0].Value != 7 ||
		len(got.CgroupSwapOut) != 1 || got.CgroupSwapOut[0].Value != 3 || len(got.ProcessMajflt) != 1 || got.ProcessMajflt[0].Value != 11 {
		t.Fatalf("freeze detail evidence = %+v", got)
	}
	if len(c.UserFreeze.Evictors) != 1 || c.UserFreeze.Evictors[0].Process != "agent" {
		t.Fatalf("hourly evictor evidence = %+v", c.UserFreeze.Evictors)
	}
}

func TestUserFreezeEvictorWindowAtEpisodeEndAndMissingTimes(t *testing.T) {
	end := time.Date(2026, 12, 12, 19, 56, 8, 0, time.Local)
	start := end.Add(-8 * time.Second)
	c := iowatch.Case{Start: start, End: end, UserFreeze: &iowatch.UserFreeze{}}
	a := evictors.NewAggregate()
	a.Hours = []evictors.Hour{{At: end.Add(-time.Hour).Truncate(time.Hour), Rows: []evictors.Row{{Cgroup: "/untimed", Intervals: 1, Matched: 99 << 20}}}}
	for _, sample := range []struct {
		path string
		when time.Time
	}{
		{"/outside", end.Add(-24*time.Hour - time.Second)},
		{"/boundary", end.Add(-24 * time.Hour)},
		{"/last", end},
	} {
		a.Add(&evictors.Interval{At: sample.when, Changes: []evictors.Change{{Path: sample.path, Anon: 8 << 20, OtherSwap: 8 << 20, Candidate: true}}})
	}
	s := ioService{evictors: a}
	s.captureUserFreezeEvidence(&c)
	got := c.UserFreeze.Evictors
	if !c.UserFreeze.EvictorTimesMissing || len(got) != 2 || got[0].Cgroup != "/boundary" || got[1].Cgroup != "/last" {
		t.Fatalf("freeze candidates = %+v, omitted unknown times = %t", got, c.UserFreeze.EvictorTimesMissing)
	}
	var out bytes.Buffer
	writeUserFreezeCase(&out, &c)
	if !strings.Contains(out.String(), "время вкладов не сохранялось") || strings.Contains(out.String(), "/untimed") {
		t.Fatalf("missing candidate timestamp not explained: %s", out.String())
	}
}

func TestUserFreezeSwapReportAndLeadLetter(t *testing.T) {
	a, _ := testIOApp(t)
	var logged bytes.Buffer
	a.log = slog.New(slog.NewTextHandler(&logged, nil))
	s := testIOService(t, a)
	cfg := iowatch.Default()
	cfg.Mode, cfg.Lead = iowatch.ModeLog, "lead"
	s.cfg = cfg
	s.setRoute(cfg)
	s.rec = iowatch.NewRecorder(cfg)
	s.rec.Attach(s.series, nil, nil)
	at := time.Date(2026, 12, 12, 19, 56, 8, 0, time.Local)
	age := int64(5500)
	s.cases = []iowatch.Case{{Start: at, End: at, UserFreeze: &iowatch.UserFreeze{
		InputAgeMS: &age, Sources: []iowatch.UserFreezeSource{{Kind: "kwin", At: at}},
	}}}
	// Рост свопа виден у другой сессии. Chrome виден отдельно в дельтах swap-in.
	tr := evictors.NewTracker(0, 0)
	groups := []evictors.Group{{Path: "/agents.slice/other.scope", Session: true},
		{Path: "/agents.slice/agent-job.scope", Session: true}, {Path: "/system.slice/db.service"}}
	tr.Sample(at.Add(-2*time.Hour), groups)
	groups[0].Swap, groups[1].Anon = 8<<20, 8<<20
	s.evictors.Add(tr.Sample(at.Add(-time.Hour), groups))
	groups[0].Swap, groups[2].Anon = 12<<20, 4<<20
	s.evictors.Add(tr.Sample(at.Add(-time.Minute), groups))
	groups[0].Swap, groups[2].Anon = 50<<20, 42<<20
	s.evictors.Add(tr.Sample(at.Add(10*time.Second), groups))
	s.rec.Step(iowatch.Step{At: at, SwapIn: 120, SwapOut: 2})
	s.rec.Step(iowatch.Step{At: at.Add(500 * time.Millisecond), SwapIn: 180, SwapOut: 5})
	s.rec.Detail(iowatch.Step{At: at, Cgroups: []iowatch.Cgroup{{Path: "/app.slice/chrome.service", SwapIn: 300, SwapOut: 7}},
		Processes: []iowatch.Process{{PID: 42, Start: 1, Comm: "chrome", Majflt: 11}}})
	s.rec.Step(iowatch.Step{At: at.Add(time.Second)})
	s.rec.Step(iowatch.Step{At: at.Add(2 * time.Second)})

	check := func(text string) {
		t.Helper()
		for _, want := range []string{"жертвы swap-in по cgroup", "chrome.service: 300 стр", "swap-out по cgroup", "chrome.service: 7 стр",
			"majflt процессов", "chrome(42): 11", "своп in/out 300/7 стр", "своп in/out 0/0 стр",
			"Кандидаты: рост anon при росте свопа", "связь с жертвами не доказана",
			"/agents.slice/agent-job.scope: совпало 8.0 МиБ, время последнего вклада 12.12 18:56:08",
			"/system.slice/db.service: совпало 4.0 МиБ, время последнего вклада 12.12 19:55:08"} {
			if !strings.Contains(text, want) {
				t.Errorf("missing %q in %s", want, text)
			}
		}
		if strings.Index(text, "agent-job.scope") >= strings.Index(text, "db.service") || strings.Contains(text, "не сохранены") {
			t.Errorf("wrong order or missing evidence: %s", text)
		}
	}

	// Fast loop at +20 s before the first snapshot tick.
	s.routeReadyUserFreezes(at.Add(20 * time.Second))
	s.letters.Wait()
	if !strings.Contains(logged.String(), "to=lead") || s.cases[0].UserFreeze.SnapshotComplete {
		t.Fatalf("early letter: %s", logged.String())
	}
	check(logged.String())
	s.refreshUserFreezeSnapshots(at.Add(21 * time.Second))
	if err := iowatch.SaveCases(s.path, s.cases); err != nil {
		t.Fatal(err)
	}
	cases, err := iowatch.LoadCases(s.path)
	if err != nil || len(cases) != 1 {
		t.Fatalf("reloaded %v: %v", cases, err)
	}
	var report bytes.Buffer
	writeUserFreezeCase(&report, &cases[0])
	check(report.String())
	check((&ioService{}).freezeLetterText("", &cases[0]))
}

func TestUserFreezeLateKwinExtendsClosedSnapshotWithoutRerouting(t *testing.T) {
	at := time.Date(2026, 12, 12, 19, 56, 8, 0, time.Local)
	a, _ := testIOApp(t)
	s := testIOService(t, a)
	s.rec = iowatch.NewRecorder(iowatch.Default())
	inputs := newInputObserver()
	accept := func(offset, observed time.Duration) {
		t.Helper()
		if !s.acceptUserFreezeAt(iowatch.UserFreezeSource{Kind: "kwin", At: at.Add(offset)}, inputs, at.Add(observed)) {
			t.Fatalf("KWin record at offset %s rejected", offset)
		}
	}
	detail := func(offset time.Duration, path string, pages int64) {
		when := at.Add(offset)
		s.series.Add(iowatch.MachineSecond{At: when, SwapIn: pages})
		s.rec.Detail(iowatch.Step{At: when, Cgroups: []iowatch.Cgroup{{Path: path, SwapIn: pages}}})
	}
	detail(-23*time.Second, "/earlier", 20)
	detail(0, "/first", 50)
	accept(0, 0)
	c := &s.cases[0]
	uf := c.UserFreeze
	uf.Routed = true
	uf.RoutedWith = []time.Time{at}
	for _, when := range []time.Time{at.Add(-24 * time.Hour), at.Add(8 * time.Second)} {
		s.evictors.Add(&evictors.Interval{At: when, Changes: []evictors.Change{{Path: "/agent", Anon: 8 << 20, OtherSwap: 8 << 20, Candidate: true}}})
	}
	s.refreshUserFreezeSnapshots(at.Add(21 * time.Second))
	if !uf.SnapshotComplete || len(uf.Evidence.CgroupSwapIn) != 1 || len(uf.Evictors) != 1 || !uf.Evictors[0].At.Equal(at.Add(-24*time.Hour)) {
		t.Fatalf("first snapshot = %+v", uf)
	}
	detail(24*time.Second, "/second", 300)
	accept(8*time.Second, 25*time.Second)
	if uf.SnapshotComplete || !c.End.Equal(at.Add(8*time.Second)) || !uf.Evidence.To.Equal(at.Add(28*time.Second)) {
		t.Fatalf("late extension kept closed snapshot: %+v", uf)
	}
	detail(27*time.Second, "/second", 2)
	s.refreshUserFreezeSnapshots(at.Add(29 * time.Second))
	if !uf.SnapshotComplete || len(uf.Machine) != 3 || len(uf.Evidence.CgroupSwapIn) != 2 || uf.Evidence.CgroupSwapIn[0].Value != 302 ||
		len(uf.Evictors) != 1 || !uf.Evictors[0].At.Equal(c.End) || uf.Evictors[0].Matched != 8<<20 {
		t.Fatalf("extended window: %+v, candidates: %+v, seconds: %d", uf.Evidence, uf.Evictors, len(uf.Machine))
	}
	accept(-5*time.Second, 30*time.Second)
	if !uf.Evidence.From.Equal(at.Add(-25*time.Second)) || len(uf.Evidence.CgroupSwapIn) != 3 {
		t.Fatalf("earlier start not reflected immediately: %+v", uf.Evidence)
	}
	s.refreshUserFreezeSnapshots(at.Add(31 * time.Second))
	if len(uf.Machine) != 4 || len(uf.Evidence.CgroupSwapIn) != 3 || !uf.Evidence.From.Equal(at.Add(-25*time.Second)) {
		t.Fatalf("earlier start: %+v", uf.Evidence)
	}
	if !uf.Routed || len(uf.RoutedWith) != 1 || !uf.RoutedWith[0].Equal(at) || len(s.cases) != 1 {
		t.Fatalf("extension changed route: %+v", uf)
	}
}

func TestUserFreezeEarlyLetterSurvivesRestartBeforeSnapshotTick(t *testing.T) {
	a, _ := testIOApp(t)
	var logged bytes.Buffer
	a.log = slog.New(slog.NewTextHandler(&logged, nil))
	s := testIOService(t, a)
	cfg := iowatch.Default()
	cfg.Mode, cfg.Lead = iowatch.ModeLog, "lead"
	s.cfg = cfg
	s.setRoute(cfg)
	s.rec = iowatch.NewRecorder(cfg)
	at := time.Now().Truncate(time.Second).Add(-21 * time.Second)
	s.cases = []iowatch.Case{{Start: at, End: at, UserFreeze: &iowatch.UserFreeze{}}}
	s.rec.Detail(iowatch.Step{At: at, Cgroups: []iowatch.Cgroup{{Path: "/app.slice/chrome.service", SwapIn: 300}},
		Processes: []iowatch.Process{{PID: 42, Comm: "chrome", Majflt: 11}}})
	s.series.Add(iowatch.MachineSecond{At: at, SwapIn: 300, SwapOut: new(int64(7))})
	s.evictors.Add(&evictors.Interval{At: at, Changes: []evictors.Change{{Path: "/agent", Anon: 8 << 20, OtherSwap: 8 << 20, Candidate: true}}})
	s.routeReadyUserFreezes(at.Add(20 * time.Second))
	s.letters.Wait()
	if !strings.Contains(logged.String(), "chrome.service: 300 стр") || !strings.Contains(logged.String(), "to=lead") {
		t.Fatalf("early letter: %s", logged.String())
	}
	s.saveStop(at.Add(20 * time.Second))
	saved, err := iowatch.LoadCases(s.path)
	if err != nil || len(saved) != 1 {
		t.Fatalf("saved cases: %+v, %v", saved, err)
	}
	uf := saved[0].UserFreeze
	if uf.SnapshotComplete || !uf.Routed || uf.Evidence == nil || len(uf.Evictors) != 1 || len(uf.Machine) != 1 {
		t.Fatalf("early snapshot not saved with case: %+v", uf)
	}
	restarted := testIOService(t, a)
	restarted.cases = saved
	restarted.rec = iowatch.NewRecorder(cfg)
	restarted.refreshUserFreezeSnapshots(at.Add(21 * time.Second))
	var out bytes.Buffer
	writeUserFreezeCase(&out, &saved[0])
	for _, want := range []string{"chrome.service: 300 стр", "chrome(42): 11", "своп in/out 300/7 стр", "/agent: совпало 8.0 МиБ"} {
		if !uf.SnapshotComplete || !strings.Contains(out.String(), want) {
			t.Errorf("after restart missing %q: %s", want, out.String())
		}
	}
	// Without restart a detail pass can still arrive after the early letter.
	s.rec.Detail(iowatch.Step{At: at.Add(20 * time.Second), Cgroups: []iowatch.Cgroup{{Path: "/late", SwapIn: 22}}})
	s.refreshUserFreezeSnapshots(at.Add(21 * time.Second))
	if got := s.cases[0].UserFreeze.Evidence; len(got.CgroupSwapIn) != 2 || got.CgroupSwapIn[1].Value != 22 {
		t.Fatalf("early letter blocked final detail pass: %+v", got)
	}
}

func TestUserFreezeSwapWindowAndNoDetails(t *testing.T) {
	at := time.Date(2026, 12, 12, 19, 56, 8, 0, time.Local)
	s := ioService{rec: iowatch.NewRecorder(iowatch.Default()), evictors: evictors.NewAggregate()}
	c := iowatch.Case{Start: at, End: at.Add(time.Second), UserFreeze: &iowatch.UserFreeze{}}
	add := func(when time.Time, n int64) {
		s.rec.Detail(iowatch.Step{At: when, Cgroups: []iowatch.Cgroup{{Path: "/victim", SwapIn: n}},
			Processes: []iowatch.Process{{PID: 1, Comm: "app", Majflt: n}}})
	}
	add(c.Start.Add(-20*time.Second), 1000)
	s.captureUserFreezeEvidence(&c)
	if c.UserFreeze.Evidence != nil {
		t.Fatal("empty window reported as measured")
	}
	add(c.Start.Add(-19*time.Second), 10)
	add(c.End.Add(20*time.Second), 20)
	add(c.End.Add(20*time.Second+time.Nanosecond), 1000)
	s.captureUserFreezeEvidence(&c)
	e := c.UserFreeze.Evidence
	if e == nil || len(e.CgroupSwapIn) != 1 || e.CgroupSwapIn[0].Value != 30 || len(e.ProcessMajflt) != 1 || e.ProcessMajflt[0].Value != 30 {
		t.Fatalf("wrong window: %+v", e)
	}
}

func TestLatestInputEventParsesReal24ByteInputEvent(t *testing.T) {
	var ev [24]byte // struct input_event on this 64-bit Linux host
	var clock unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_MONOTONIC, &clock); err != nil {
		t.Fatal(err)
	}
	stamp := clock.Nano() - int64(250*time.Millisecond)
	binary.LittleEndian.PutUint64(ev[0:8], uint64(stamp/int64(time.Second)))
	binary.LittleEndian.PutUint64(ev[8:16], uint64(stamp%int64(time.Second)/int64(time.Microsecond)))
	binary.LittleEndian.PutUint16(ev[16:18], 1)  // EV_KEY; payload must not be retained
	binary.LittleEndian.PutUint16(ev[18:20], 30) // KEY_A
	binary.LittleEndian.PutUint32(ev[20:24], 1)
	var monoNow unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_MONOTONIC, &monoNow); err != nil {
		t.Fatal(err)
	}
	got := latestInputEvent(ev[:], time.Now(), monoNow.Nano(), time.Time{})
	if got.IsZero() || time.Since(got) < 200*time.Millisecond || time.Since(got) > time.Second {
		t.Fatalf("parsed monotonic timestamp is not fresh: %s (age %s)", got, time.Since(got))
	}
}

func TestUserFreezePSIRejectsStaleInputAndAcceptsFreshInput(t *testing.T) {
	now := time.Now()
	st := &sessionPSIState{}
	for i := range 5 {
		from := now.Add(-5*time.Second + time.Duration(i)*time.Second)
		st.history = append(st.history, psiPoint{from: from, to: from.Add(time.Second), io: 500_000})
	}
	inputs := newInputObserver()
	inputs.devices["test"] = -1
	inputs.last = now.Add(-61 * time.Second)
	sources := make(chan iowatch.UserFreezeSource, 1)
	s := &ioService{a: &app{log: slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil))}}
	s.considerSessionPSI(context.Background(), iowatch.Default(), now, "/session.slice/plasma.service", st, inputs, sources)
	if len(sources) != 0 || st.fired {
		t.Fatalf("stale input created PSI episode: sources=%d fired=%t", len(sources), st.fired)
	}
	inputs.last = now.Add(-time.Second)
	s.considerSessionPSI(context.Background(), iowatch.Default(), now, "/session.slice/plasma.service", st, inputs, sources)
	if len(sources) != 1 || !st.fired {
		t.Fatalf("fresh input did not create one PSI episode: sources=%d fired=%t", len(sources), st.fired)
	}
	s.considerSessionPSI(context.Background(), iowatch.Default(), now.Add(time.Second), "/session.slice/plasma.service", st, inputs, sources)
	if len(sources) != 1 || !st.fired {
		t.Fatalf("continuous PSI episode was emitted more than once: sources=%d fired=%t", len(sources), st.fired)
	}
}

func TestUserFreezeBackgroundCgroupsDoNotProduceCase(t *testing.T) {
	root := t.TempDir()
	for _, rel := range []string{"agents.slice/agent.service", "clickhouse.slice/server.service"} {
		if err := os.MkdirAll(filepath.Join(root, rel), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	paths, err := sessionCgroups(root)
	if err != nil || len(paths) != 0 {
		t.Fatalf("background-only cgroup tree selected %v, err=%v", paths, err)
	}
	sources := make(chan iowatch.UserFreezeSource, 1)
	s := &ioService{cgroupRoot: root}
	s.observeSessionPSI(context.Background(), iowatch.Default(), time.Now(), paths, map[string]*sessionPSIState{}, newInputObserver(), sources)
	if len(sources) != 0 {
		t.Fatalf("background cgroup caused %d user-freeze source(s)", len(sources))
	}
}

func TestUserFreezePSIGapDoesNotCreateSingleLargeDelta(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "user.slice", "user-1000.slice", "user@1000.service", "session.slice", "plasma.service")
	if err := os.MkdirAll(path, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, file := range []string{"io.pressure", "memory.pressure", "cpu.pressure"} {
		if err := os.WriteFile(filepath.Join(path, file), []byte("some avg10=0 total=0\nfull avg10=0 total=3000000\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	old := time.Now().Add(-3 * time.Second)
	states := map[string]*sessionPSIState{path: {totals: psiTotals{at: old, io: 0, mem: 0}, history: []psiPoint{{from: old.Add(-time.Second), to: old, io: 0, mem: 0}}}}
	sources := make(chan iowatch.UserFreezeSource, 1)
	s := &ioService{a: &app{log: slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil))}, cgroupRoot: root}
	inputs := newInputObserver()
	inputs.devices["test"] = -1
	inputs.last = time.Now()
	s.observeSessionCgroup(context.Background(), iowatch.Default(), time.Now(), path, states, inputs, sources)
	if len(sources) != 0 || len(states[path].history) != 0 || states[path].fired {
		t.Fatalf("PSI gap became a candidate: sources=%d state=%+v", len(sources), states[path])
	}
}

func TestUserFreezePSISecondReadKeepsFirstInterval(t *testing.T) {
	at := time.Now()
	st := &sessionPSIState{}
	for i := range int64(2) {
		advanceSessionPSI(st, at.Add(time.Duration(i)*time.Second), i*100, true, 0, true, 0, "cpu-full", true)
	}
	if len(st.history) != 1 || st.history[0].io != 100 {
		t.Fatalf("first interval lost: %+v", st)
	}
}

// Счётчик пропал, уменьшился или сменил вид — другая cgroup: прежнее давление с новым не складывается. Ресурс, которого
// нет с начала, остальным не мешает.
func TestUserFreezePSIHistoryReset(t *testing.T) {
	const io, mem, cpu = 2_000_000, 3_000_000, 4_000_000
	for _, tc := range []struct {
		name                string
		ioTotal, memTotal   int64
		ioOK, memOK         bool
		cpuTotal            int64
		cpuKind             string
		cpuOK, ioNeverThere bool
		reset               bool
	}{
		{"steady", io, mem, true, true, cpu, "cpu-full", true, false, false},
		{"io missing", 0, mem, false, true, cpu, "cpu-full", true, false, true},
		{"io went back", 1, mem, true, true, cpu, "cpu-full", true, false, true},
		{"memory missing", io, 0, true, false, cpu, "cpu-full", true, false, true},
		{"memory went back", io, 1, true, true, cpu, "cpu-full", true, false, true},
		{"cpu missing", io, mem, true, true, 0, "", false, false, true},
		{"cpu went back", io, mem, true, true, 1, "cpu-full", true, false, true},
		{"cpu kind changed", io, mem, true, true, cpu + 1, "cpu-some", true, false, true},
		{"io never there", 0, mem, false, true, cpu + 1, "cpu-full", true, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			at := time.Now()
			st := &sessionPSIState{totals: psiTotals{at: at.Add(-time.Second), io: io, ioValid: !tc.ioNeverThere, mem: mem, memValid: true,
				cpu: cpu, cpuKind: "cpu-full", cpuValid: true},
				history: []psiPoint{{from: at.Add(-5 * time.Second), to: at.Add(-time.Second), io: 2_400_000}}, fired: true,
				calibration: &userFreezeCalibrationEpisode{start: at.Add(-5 * time.Second)}}
			advanceSessionPSI(st, at, tc.ioTotal, tc.ioOK, tc.memTotal, tc.memOK, tc.cpuTotal, tc.cpuKind, tc.cpuOK)
			if got := len(st.history) == 0 && !st.fired && st.calibration == nil; got != tc.reset {
				t.Fatalf("reset=%t want %t: %+v", got, tc.reset, st)
			}
		})
	}
}

func TestUserFreezeCalibrationLogsEpisodePeakAndInputAgeOnce(t *testing.T) {
	var log bytes.Buffer
	s := &ioService{a: &app{log: slog.New(slog.NewTextHandler(&log, nil))}}
	inputs := newInputObserver()
	inputs.devices["test"] = -1
	base := time.Now()
	inputs.last = base.Add(-3 * time.Second)
	st := &sessionPSIState{}
	for i, ms := range []int64{600, 1500, 900} {
		s.logUserFreezeCalibrationWindow("/session.slice/app.scope", base.Add(time.Duration(i)*time.Second), "io", ms*1000, st, inputs)
	}
	if log.Len() != 0 {
		t.Fatalf("calibration logged before episode ended: %s", log.String())
	}
	s.logUserFreezeCalibrationWindow("/session.slice/app.scope", base.Add(3*time.Second), "io", 400_000, st, inputs)
	line := log.String()
	if strings.Count(line, "aguard io: user-freeze psi calibration") != 1 || !strings.Contains(line, "peak_full_ms=1500") ||
		!strings.Contains(line, "input_age_ms=4000") || !strings.Contains(line, "interrupted=false") || !strings.Contains(line, "user_freeze_fired=false") {
		t.Fatalf("wrong completed calibration line: %s", line)
	}
}

func TestUserFreezeCalibrationLogsInterruptedEpisode(t *testing.T) {
	var log bytes.Buffer
	s := &ioService{a: &app{log: slog.New(slog.NewTextHandler(&log, nil))}}
	st := &sessionPSIState{calibration: &userFreezeCalibrationEpisode{
		start: time.Now().Add(-time.Second), peakAt: time.Now(), peakResource: "memory", peakFullUS: 700_000, inputAgeUnknown: true,
	}}
	s.finishUserFreezeCalibration("/session.slice/app.scope", time.Now(), st, "history_reset")
	line := log.String()
	if strings.Count(line, "aguard io: user-freeze psi calibration") != 1 || !strings.Contains(line, "peak_full_ms=700") ||
		!strings.Contains(line, "input_age_ms=неизвестен") || !strings.Contains(line, "interrupted=true") || !strings.Contains(line, "end_reason=history_reset") {
		t.Fatalf("wrong interrupted calibration line: %s", line)
	}
	if st.calibration != nil {
		t.Fatalf("finished episode retained: %+v", st.calibration)
	}
}

func newCalibrationObserverFixture(t *testing.T) (*ioService, string, *inputObserver, chan iowatch.UserFreezeSource, *bytes.Buffer) {
	t.Helper()
	root := t.TempDir()
	path := filepath.Join(root, "user.slice", "user-1000.slice", "user@1000.service", "session.slice", "app.scope")
	if err := os.MkdirAll(path, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, file := range []string{"io.pressure", "memory.pressure", "cpu.pressure"} {
		if err := os.WriteFile(filepath.Join(path, file), []byte("some avg10=0 total=0\nfull avg10=0 total=0\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var log bytes.Buffer
	s := &ioService{a: &app{log: slog.New(slog.NewTextHandler(&log, nil))}, cgroupRoot: root, extra: make(chan func(), 4)}
	inputs := newInputObserver()
	inputs.devices["test"] = -1
	inputs.last = time.Now().Add(-4 * time.Second)
	return s, path, inputs, make(chan iowatch.UserFreezeSource, 1), &log
}

// Seed one synthetic prior interval, then exercise the same observer path used by the worker.
func seedCalibrationObserverWindow(st *sessionPSIState, now time.Time, fullUS int64) {
	old := now.Add(-time.Second)
	st.totals = psiTotals{at: old, ioValid: true, memValid: true, cpuValid: true, cpuKind: "cpu-full"}
	st.history = []psiPoint{{from: old.Add(-4 * time.Second), to: old, io: fullUS + 1_000}}
}

func TestUserFreezeCalibrationObserverLogsEpisodePeakOnDrop(t *testing.T) {
	s, path, inputs, sources, log := newCalibrationObserverFixture(t)
	states := map[string]*sessionPSIState{path: {}}
	for _, ms := range []int64{600, 1500, 900} {
		seedCalibrationObserverWindow(states[path], time.Now(), ms*1000)
		s.observeSessionPSI(context.Background(), iowatch.Default(), time.Now(), []string{path}, states, inputs, sources)
	}
	seedCalibrationObserverWindow(states[path], time.Now(), 400_000)
	s.observeSessionPSI(context.Background(), iowatch.Default(), time.Now(), []string{path}, states, inputs, sources)
	line := log.String()
	if strings.Count(line, "aguard io: user-freeze psi calibration") != 1 || !strings.Contains(line, "interrupted=false") {
		t.Fatalf("observer did not log one peak calibration episode: %s", line)
	}
	// Пик — 1500 мс с точностью до обрезки окна по реальным часам наблюдателя (1499 при задержке в миллисекунды).
	_, peakText, _ := strings.Cut(line, "peak_full_ms=")
	peakText, _, _ = strings.Cut(peakText, " ")
	if peak, err := strconv.ParseInt(peakText, 10, 64); err != nil || peak < 1400 || peak > 1500 {
		t.Fatalf("peak_full_ms=%q вне 1400–1500: %s", peakText, line)
	}
	// Наблюдатель читает время сам: возраст ввода — 4 с плюс время прогона, не ровно 4000 (ревью 1214-1618, LOW).
	_, ageText, _ := strings.Cut(line, "input_age_ms=")
	ageText, _, _ = strings.Cut(ageText, " ")
	if age, err := strconv.ParseInt(ageText, 10, 64); err != nil || age < 4000 || age > 5000 {
		t.Fatalf("input_age_ms=%q вне 4000–5000: %s", ageText, line)
	}
}

func TestUserFreezeCalibrationObserverLogsResetAndMissingCgroup(t *testing.T) {
	for _, tc := range []struct {
		name    string
		observe func(*ioService, string, map[string]*sessionPSIState, chan<- iowatch.UserFreezeSource)
		reason  string
	}{
		{"history reset", func(s *ioService, path string, states map[string]*sessionPSIState, sources chan<- iowatch.UserFreezeSource) {
			seedCalibrationObserverWindow(states[path], time.Now(), 700_000)
			states[path].totals.at = time.Now().Add(-2 * time.Second)
			s.observeSessionPSI(context.Background(), iowatch.Default(), time.Now(), []string{path}, states, newInputObserver(), sources)
		}, "history_reset"},
		{"cgroup missing", func(s *ioService, _ string, states map[string]*sessionPSIState, sources chan<- iowatch.UserFreezeSource) {
			s.observeSessionPSI(context.Background(), iowatch.Default(), time.Now(), nil, states, newInputObserver(), sources)
		}, "cgroup_missing"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, path, _, sources, log := newCalibrationObserverFixture(t)
			states := map[string]*sessionPSIState{path: {calibration: &userFreezeCalibrationEpisode{
				start: time.Now().Add(-time.Second), peakAt: time.Now(), peakResource: "io", peakFullUS: 700_000, inputAgeUnknown: true,
			}}}
			tc.observe(s, path, states, sources)
			line := log.String()
			if strings.Count(line, "aguard io: user-freeze psi calibration") != 1 || !strings.Contains(line, "end_reason="+tc.reason) ||
				!strings.Contains(line, "interrupted=true") {
				t.Fatalf("observer did not log interrupted episode: %s", line)
			}
		})
	}
}

func TestUserFreezeCalibrationObserverLogsStoppedEpisode(t *testing.T) {
	var log bytes.Buffer
	s := &ioService{a: &app{log: slog.New(slog.NewTextHandler(&log, nil))}}
	states := map[string]*sessionPSIState{"/session.slice/app.scope": {calibration: &userFreezeCalibrationEpisode{
		start: time.Now().Add(-time.Second), peakAt: time.Now(), peakResource: "io", peakFullUS: 600_000, inputAgeUnknown: true,
	}}}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.runUserFreezeObservationLoop(ctx, states, make(chan iowatch.UserFreezeSource), make(chan time.Time), func(iowatch.UserFreezeSource) {}, func(time.Time) {})
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("observer did not stop")
	}
	if line := log.String(); strings.Count(line, "aguard io: user-freeze psi calibration") != 1 ||
		!strings.Contains(line, "end_reason=stopped") || !strings.Contains(line, "interrupted=true") {
		t.Fatalf("observer did not flush stopped episode: %s", line)
	}
}

func TestUserFreezeCalibrationNotFiredWhenSourceQueueIsFull(t *testing.T) {
	s, path, inputs, _, _ := newCalibrationObserverFixture(t)
	st := &sessionPSIState{}
	seedCalibrationObserverWindow(st, time.Now(), 2_500_000)
	inputs.last = time.Now()
	sources := make(chan iowatch.UserFreezeSource, 1)
	sources <- iowatch.UserFreezeSource{}
	s.considerSessionPSI(context.Background(), iowatch.Default(), time.Now(), path, st, inputs, sources)
	if !st.fired || st.calibration == nil || st.calibration.fired {
		t.Fatalf("dropped source marked calibration fired: fired=%t calibration=%+v", st.fired, st.calibration)
	}
}

func TestUserFreezePSIStartupSeedsExistingTotalsWithoutBackdatedFreeze(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "user.slice", "user-1000.slice", "user@1000.service", "session.slice", "plasma.service")
	if err := os.MkdirAll(path, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, file := range []string{"io.pressure", "memory.pressure", "cpu.pressure"} {
		if err := os.WriteFile(filepath.Join(path, file), []byte("some avg10=90 total=9000000\nfull avg10=90 total=9000000\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	states := map[string]*sessionPSIState{}
	sources := make(chan iowatch.UserFreezeSource, 1)
	s := &ioService{a: &app{log: slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil))}, cgroupRoot: root}
	s.observeSessionCgroup(context.Background(), iowatch.Default(), time.Now(), path, states, newInputObserver(), sources)
	if len(sources) != 0 || len(states[path].history) != 0 {
		t.Fatalf("startup PSI totals produced a historical freeze: sources=%d state=%+v", len(sources), states[path])
	}
}

func TestUserFreezeIOPressureSurvivesMissingCPUPressure(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "user.slice", "user-1000.slice", "user@1000.service", "session.slice", "plasma.service")
	if err := os.MkdirAll(path, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, file := range []string{"io.pressure", "memory.pressure"} {
		if err := os.WriteFile(filepath.Join(path, file), []byte("some avg10=0 total=0\nfull avg10=0 total=3000000\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	at := time.Now()
	old := at.Add(-time.Second)
	states := map[string]*sessionPSIState{path: {totals: psiTotals{at: old, ioValid: true, memValid: true}, history: []psiPoint{{
		from: at.Add(-5 * time.Second), to: old, io: 0, mem: 0,
	}}}}
	sources := make(chan iowatch.UserFreezeSource, 1)
	s := &ioService{a: &app{log: slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil))}, cgroupRoot: root, extra: make(chan func(), 3)}
	inputs := newInputObserver()
	inputs.devices["test"] = -1
	inputs.last = at
	s.observeSessionCgroup(context.Background(), iowatch.Default(), at, path, states, inputs, sources)
	if len(sources) != 1 {
		t.Fatalf("IO pressure was discarded without cpu.pressure: sources=%d state=%+v", len(sources), states[path])
	}
	if source := <-sources; source.Resource != "io" {
		t.Fatalf("resource = %q, want io", source.Resource)
	}
}

func TestUserFreezeOverlapsRecomputedWhenMachineCaseCloses(t *testing.T) {
	base := time.Now().Truncate(time.Second)
	s := &ioService{cfg: iowatch.Default(), bootID: "boot", series: iowatch.NewSeries(time.Minute), a: &app{log: slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil))}}
	s.cases = []iowatch.Case{{Start: base, End: base.Add(time.Second), UserFreeze: &iowatch.UserFreeze{Sources: []iowatch.UserFreezeSource{{Kind: "kwin", At: base}}}}}
	machine := iowatch.Case{Start: base.Add(5 * time.Second), End: base.Add(7 * time.Second), DurMS: 100}
	s.closed(machine)
	if got := s.cases[0].UserFreeze.Overlaps; len(got) != 1 || !got[0].Equal(machine.Start) {
		t.Fatalf("closed machine case not linked to prior user freeze: %v", got)
	}
	s.closed(iowatch.Case{Start: base.Add(22 * time.Second), End: base.Add(23 * time.Second), DurMS: 100})
	if got := s.cases[0].UserFreeze.Overlaps; len(got) != 1 {
		t.Fatalf("non-overlapping machine case linked to user freeze: %v", got)
	}
}

func TestUserFreezeOverlapLinksOnlyMachineCasesAndRefreshesOnEarlierStart(t *testing.T) {
	base := time.Now().Truncate(time.Second)
	inputs := newInputObserver()
	inputs.devices["readable"] = -1
	inputs.last = base.Add(-5 * time.Second)
	s := &ioService{cfg: iowatch.Default(), bootID: "boot", series: iowatch.NewSeries(time.Minute), a: &app{log: slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil))}}
	oldMachine := iowatch.Case{Start: base.Add(-30 * time.Second), End: base.Add(-29 * time.Second), DurMS: 100}
	priorFreeze := iowatch.Case{Start: base.Add(15 * time.Second), End: base.Add(15 * time.Second), UserFreeze: &iowatch.UserFreeze{}}
	s.cases = []iowatch.Case{oldMachine, priorFreeze}
	s.acceptUserFreezeAt(iowatch.UserFreezeSource{Kind: "kwin", At: base}, inputs, base)
	if got := s.cases[2].UserFreeze.Overlaps; len(got) != 0 {
		t.Fatalf("new user freeze linked another user freeze: %v", got)
	}
	s.acceptUserFreezeAt(iowatch.UserFreezeSource{Kind: "kwin", At: base.Add(-10 * time.Second)}, inputs, base)
	got := s.cases[2].UserFreeze.Overlaps
	if len(got) != 1 || !got[0].Equal(oldMachine.Start) {
		t.Fatalf("earlier episode start did not add newly overlapping machine case: %v", got)
	}
}

func TestUserFreezeCreationLinksOpenMachineCase(t *testing.T) {
	base := time.Now().Truncate(time.Second)
	inputs := newInputObserver()
	inputs.devices["test"] = -1
	inputs.last = base.Add(time.Second)
	s := &ioService{cfg: iowatch.Default(), bootID: "boot", series: iowatch.NewSeries(time.Minute), a: &app{log: slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil))}}
	s.cases = []iowatch.Case{{Start: base, End: base.Add(5 * time.Second), DurMS: 5000, BootID: "boot"}}
	s.acceptUserFreezeAt(iowatch.UserFreezeSource{Kind: "kwin", At: base.Add(time.Second)}, inputs, base.Add(time.Second))
	if len(s.cases) != 2 {
		t.Fatalf("expected machine and user-freeze cases, got %d", len(s.cases))
	}
	got := s.cases[1].UserFreeze.Overlaps
	if len(got) != 1 || !got[0].Equal(base) {
		t.Fatalf("open machine case not linked to new user freeze: %v", got)
	}
}

func TestDelayedJournalRowKeepsFreezeWithUnknownInput(t *testing.T) {
	base := time.Now().Truncate(time.Second)
	inputs := newInputObserver()
	inputs.devices["readable"] = -1
	inputs.last = base.Add(4 * time.Second)
	s := &ioService{cfg: iowatch.Default(), bootID: "boot", series: iowatch.NewSeries(time.Minute),
		a: &app{log: slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil))}}
	s.acceptUserFreezeAt(iowatch.UserFreezeSource{Kind: "kwin", At: base}, inputs, base.Add(6*time.Second))
	if len(s.cases) != 1 || s.cases[0].UserFreeze == nil || !s.cases[0].UserFreeze.InputUnknown || s.cases[0].UserFreeze.InputAgeMS != nil {
		t.Fatalf("delayed journal row was dropped or treated as fresh input: %+v", s.cases)
	}
}

func TestCloneCasesDetachesUserFreezeEvidenceForAsyncReaders(t *testing.T) {
	const initialAge = int64(1200)
	age := initialAge
	original := []iowatch.Case{{UserFreeze: &iowatch.UserFreeze{
		Sources: []iowatch.UserFreezeSource{{Kind: "kwin"}}, Machine: []iowatch.MachineSecond{{ReadB: 1, SwapOut: new(int64(7)), VRateMin: new(0.1), VRateLast: new(0.5)}, {}},
		Overlaps: []time.Time{time.Now()}, InputAgeMS: &age,
		Evictors: []iowatch.UserFreezeEvictor{{Cgroup: "/agent.slice"}},
		Evidence: &iowatch.UserFreezeEvidence{CgroupSwapIn: []iowatch.Ranked{{Value: 9}}, CgroupSwapOut: []iowatch.Ranked{{Value: 7}}, ProcessMajflt: []iowatch.Ranked{{Name: "chrome(42)", Value: 11}}},
	}}}
	copy := iowatch.CloneCases(original)
	*original[0].UserFreeze.Machine[0].VRateMin = 0.2
	*original[0].UserFreeze.Machine[0].VRateLast = 0.6
	if *copy[0].UserFreeze.Machine[0].VRateMin != 0.1 || *copy[0].UserFreeze.Machine[0].VRateLast != 0.5 {
		t.Error("machine vrate shared")
	}
	*original[0].UserFreeze.Machine[0].SwapOut = 77
	original[0].UserFreeze.Evidence.CgroupSwapOut[0].Value = 77
	if *copy[0].UserFreeze.Machine[0].SwapOut != 7 || copy[0].UserFreeze.Machine[1].SwapOut != nil {
		t.Error("machine swap-out shared or missing value turned into zero")
	}
	if copy[0].UserFreeze.Evidence.CgroupSwapOut[0].Value != 7 {
		t.Error("cgroup swap-out ranking shared")
	}
	original[0].UserFreeze.Evictors[0].Cgroup = "/changed.slice"
	original[0].UserFreeze.Evidence.CgroupSwapIn[0].Value = 99
	original[0].UserFreeze.Evidence.ProcessMajflt[0].Value = 88
	if copy[0].UserFreeze.Evidence.ProcessMajflt[0].Value != 11 {
		t.Fatalf("cloned majflt shares the original slice: %+v", copy[0].UserFreeze.Evidence)
	}
	if copy[0].UserFreeze.Evictors[0].Cgroup != "/agent.slice" || copy[0].UserFreeze.Evidence.CgroupSwapIn[0].Value != 9 {
		t.Fatalf("evictor evidence is not detached: %+v", copy[0].UserFreeze.Evictors)
	}
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := range 1000 {
			original[0].UserFreeze.Sources[0].Kind = "psi"
			original[0].UserFreeze.Machine[0].ReadB = int64(i)
			original[0].UserFreeze.Overlaps[0] = time.Unix(int64(i), 0)
			*original[0].UserFreeze.InputAgeMS = int64(i)
		}
	}()
	go func() {
		defer wg.Done()
		for range 1000 {
			_ = copy[0].UserFreeze.Sources[0].Kind
			_ = copy[0].UserFreeze.Machine[0].ReadB
			_ = copy[0].UserFreeze.Overlaps[0]
			_ = *copy[0].UserFreeze.InputAgeMS
		}
	}()
	wg.Wait()
	if copy[0].UserFreeze.Sources[0].Kind != "kwin" || copy[0].UserFreeze.Machine[0].ReadB != 1 || *copy[0].UserFreeze.InputAgeMS != initialAge {
		t.Fatalf("cloned user-freeze evidence changed with source: %+v", copy[0].UserFreeze)
	}
}

func TestSaveStopWaitsForPeriodicSaveLock(t *testing.T) {
	dir := t.TempDir()
	s := &ioService{
		path: filepath.Join(dir, "cases.jsonl"), coverPath: filepath.Join(dir, "coverage.json"),
		profilesPath: filepath.Join(dir, "profiles.jsonl"), seriesPath: filepath.Join(dir, "series.jsonl"),
		series: iowatch.NewSeries(time.Minute), cover: iowatch.NewCoverer(iowatch.CoverRecord{}, time.Now()),
	}
	s.saveMu.Lock()
	done := make(chan struct{})
	go func() {
		s.saveStop(time.Now())
		close(done)
	}()
	select {
	case <-done:
		t.Fatal("stop save bypassed the periodic save lock")
	case <-time.After(20 * time.Millisecond):
	}
	s.saveMu.Unlock()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("stop save did not finish after the lock was released")
	}
}

func TestUserFreezeInputFreshnessAndUnknownPolicy(t *testing.T) {
	old := int64(60_001)
	fresh := int64(60_000)
	after := int64(-1)
	tooFarAfter := -userInputFuture.Milliseconds() - 1
	if userFreezeInputAccept(&old, false) {
		t.Fatal("accepted input older than 60 seconds")
	}
	if !userFreezeInputAccept(&after, false) {
		t.Fatal("rejected input timestamp after the event")
	}
	if userFreezeInputAccept(&tooFarAfter, false) {
		t.Fatalf("accepted input %d ms after the event, beyond %s allowance", -tooFarAfter, userInputFuture)
	}
	if !userFreezeInputAccept(&fresh, false) {
		t.Fatal("rejected input at 60 seconds")
	}
	if !userFreezeInputAccept(nil, true) {
		t.Fatal("rejected event when input state is unknown")
	}
	if userFreezeInputAccept(nil, false) {
		t.Fatal("accepted event without known input timestamp")
	}
}

func TestUserFreezeAcceptsInputAfterJournalEventUntilObserved(t *testing.T) {
	base := time.Now().Truncate(time.Second)
	inputs := newInputObserver()
	inputs.devices["readable"] = -1
	inputs.last = base.Add(3 * time.Second)
	if age, unknown := inputs.age(base, base.Add(4*time.Second)); unknown || age == nil || *age != -3000 || !userFreezeInputAccept(age, unknown) {
		t.Fatalf("post-event input age=%v unknown=%t", age, unknown)
	}
	if age, unknown := inputs.age(base, base.Add(2*time.Second)); unknown || age != nil {
		t.Fatalf("input observed after processing cutoff accepted: age=%v unknown=%t", age, unknown)
	}
}

func TestUserFreezeEventsCreateAndMergeCasesByInputConfidence(t *testing.T) {
	dir := t.TempDir()
	ctx := t.Context()
	s := &ioService{
		a:            &app{log: slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil))},
		ctx:          ctx,
		path:         filepath.Join(dir, "cases.jsonl"),
		coverPath:    filepath.Join(dir, "coverage.json"),
		profilesPath: filepath.Join(dir, "profiles.json"),
		series:       iowatch.NewSeries(time.Minute),
		cover:        iowatch.NewCoverer(iowatch.CoverRecord{}, time.Now()),
		extra:        make(chan func(), 32),
	}
	base := time.Now().Truncate(time.Second)
	for _, offset := range []time.Duration{-21, -20, 0, 20, 21} {
		s.series.Add(iowatch.MachineSecond{At: base.Add(offset * time.Second)})
	}
	inputs := newInputObserver()
	inputs.devices["readable"] = -1
	inputs.last = base.Add(-30 * time.Second)
	s.acceptUserFreezeAt(iowatch.UserFreezeSource{Kind: "kwin", At: base}, inputs, base.Add(time.Second))
	s.acceptUserFreeze(iowatch.UserFreezeSource{Kind: "psi", At: base.Add(8 * time.Second), Cgroup: "/app.slice/app-demo.scope", Resource: "io", FullMS: 2100}, inputs)
	inputs.last = base
	s.acceptUserFreeze(iowatch.UserFreezeSource{Kind: "kwin", At: base.Add(100 * time.Second)}, inputs)
	inputs.devices = map[string]int{}
	s.acceptUserFreeze(iowatch.UserFreezeSource{Kind: "kwin", At: base.Add(110 * time.Second)}, inputs)
	s.acceptUserFreeze(iowatch.UserFreezeSource{Kind: "kwin", At: base.Add(200 * time.Second)}, inputs)
	s.acceptUserFreeze(iowatch.UserFreezeSource{Kind: "kwin", At: base.Add(189 * time.Second)}, inputs)
	if len(s.cases) != 4 {
		t.Fatalf("got %d cases, want merged case and three distinct unknown-input cases", len(s.cases))
	}
	merged := s.cases[0]
	if merged.UserFreeze == nil || len(merged.UserFreeze.Sources) != 2 || !merged.Start.Equal(base) || !merged.End.Equal(base.Add(8*time.Second)) {
		t.Fatalf("fresh events were not merged: %+v", merged)
	}
	if alertable(&merged, iowatch.Default()) {
		t.Fatal("user-freeze episode entered the mail or ticket route")
	}
	unknown := s.cases[1]
	if unknown.UserFreeze == nil || !unknown.UserFreeze.InputUnknown || unknown.UserFreeze.InputAgeMS != nil {
		t.Fatalf("unknown input confidence not retained: %+v", unknown.UserFreeze)
	}
	s.refreshUserFreezeSnapshots(base.Add(29 * time.Second))
	merged = s.cases[0]
	if !merged.UserFreeze.SnapshotComplete || len(merged.UserFreeze.Machine) != 4 ||
		!merged.UserFreeze.Machine[0].At.Equal(base.Add(-20*time.Second)) ||
		!merged.UserFreeze.Machine[2].At.Equal(base.Add(20*time.Second)) ||
		!merged.UserFreeze.Machine[3].At.Equal(base.Add(21*time.Second)) {
		t.Fatalf("machine snapshot escaped ±20 seconds: %+v", merged.UserFreeze)
	}
	if _, err := os.Stat(s.path); !os.IsNotExist(err) {
		t.Fatalf("user-freeze event triggered an immediate full-file save: stat err=%v", err)
	}
}

func TestKwinCursorReadTrimsPersistedCursor(t *testing.T) {
	path := t.TempDir() + "/cursor"
	if err := saveUserFreezeCursor(path, "cursor-42"); err != nil {
		t.Fatal(err)
	}
	got, err := readUserFreezeCursor(path)
	if err != nil || got != "cursor-42" {
		t.Fatalf("read cursor %q", got)
	}
	got, err = readUserFreezeCursor(path)
	if err != nil || strings.TrimSpace(got) == "" {
		t.Fatal("persisted cursor is empty")
	}
}

func TestJournalctlCursorErrorClassifier(t *testing.T) {
	for _, stderr := range []string{
		"Failed to seek to cursor: Invalid argument",
		"Cannot find cursor: no such entry",
	} {
		if !journalctlCursorInvalid(stderr) {
			t.Errorf("did not classify cursor failure %q", stderr)
		}
	}
	for _, stderr := range []string{"Failed to get journal: Permission denied", "journal file corrupted"} {
		if journalctlCursorInvalid(stderr) {
			t.Errorf("classified non-cursor error %q as invalid cursor", stderr)
		}
	}
}

func TestFollowKwinJournalOnceClassifiesCursorFailure(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	if err := os.Mkdir(bin, 0o700); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\nprintf '%s\\n' 'Failed to seek to cursor: Invalid argument' >&2\nexit 1\n"
	if err := os.WriteFile(filepath.Join(bin, "journalctl"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	warnings := 0
	cursor, stopped, invalid := followKwinJournalOnce(t.Context(), "bad-cursor", filepath.Join(dir, "cursor"), func(string, *iowatch.UserFreezeSource) bool { return true }, func(error) { warnings++ })
	if cursor != "bad-cursor" || stopped || !invalid || warnings != 1 {
		t.Fatalf("cursor error classification: cursor=%q stopped=%t invalid=%t warnings=%d", cursor, stopped, invalid, warnings)
	}
}

// Отказ курсора journalctl: новое место журнала не пишется в файл, пока принятый фриз не на диске.
func TestKwinInvalidCursorWaitsForCases(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	if err := os.Mkdir(bin, 0o700); err != nil {
		t.Fatal(err)
	}
	trace := filepath.Join(dir, "args")
	script := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> \"$TRACE\"\nif [ \"$1\" = -n ]; then printf '%s\\n' '-- cursor: end-1'; exit 0; fi\n" +
		"case \"$*\" in *--after-cursor=end-1*) exit 0;; esac\nprintf '%s\\n' 'Failed to seek to cursor: Invalid argument' >&2\nexit 1\n"
	if err := os.WriteFile(filepath.Join(bin, "journalctl"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	t.Setenv("TRACE", trace)
	for _, tc := range []struct {
		name string
		save bool
		want string
	}{{name: "случай не на диске", want: "bad"}, {name: "держать нечего", save: true, want: "end-1"}} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(trace, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			cursorPath := filepath.Join(t.TempDir(), kwinCursorFile)
			if err := saveUserFreezeCursor(cursorPath, "bad"); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			var held atomic.Value
			done := make(chan struct{})
			go func() {
				defer close(done)
				followKwinJournal(ctx, cursorPath, "", func(cursor string, _ *iowatch.UserFreezeSource) bool {
					held.Store(cursor)
					return tc.save
				}, func(error) {})
			}()
			deadline := time.Now().Add(10 * time.Second)
			for time.Now().Before(deadline) {
				if data, _ := os.ReadFile(trace); strings.Contains(string(data), "--after-cursor=end-1") {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
			cancel()
			<-done
			got, err := readUserFreezeCursor(cursorPath)
			if err != nil || got != tc.want || held.Load() != "end-1" {
				t.Fatalf("курсор в файле %q (%v), ждали %q; циклу io отдан %v", got, err, tc.want, held.Load())
			}
		})
	}
}

func TestInputDeviceWarningUsesPerDeviceThrottleKey(t *testing.T) {
	ctx := t.Context()
	extra := make(chan func(), 1)
	s := &ioService{a: &app{log: slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil))}, extra: extra}
	now := time.Now()
	s.warnInputPoll(ctx, now, inputDeviceError{path: "/dev/input/event5", err: unix.EACCES})
	select {
	case action := <-extra:
		action()
	default:
		t.Fatal("device warning was not posted to the io loop")
	}
	if _, ok := s.warnings.at["user-freeze-input-device-/dev/input/event5"]; !ok {
		t.Fatalf("warning limiter has no per-device key: %v", s.warnings.at)
	}
}

func TestKwinJournalSeedsAtEndAndResumesFromSavedCursor(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	if err := os.Mkdir(bin, 0o700); err != nil {
		t.Fatal(err)
	}
	trace := filepath.Join(dir, "args")
	journalctl := filepath.Join(bin, "journalctl")
	script := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> \"$TRACE\"\nif [ \"$1\" = -n ]; then printf '%s\\n' '-- cursor: end-1'; fi\n"
	if err := os.WriteFile(journalctl, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	t.Setenv("TRACE", trace)
	cursorPath := filepath.Join(dir, "kwin.cursor")
	run := func() []string {
		t.Helper()
		ctx, cancel := context.WithCancel(context.Background())
		sources := make(chan iowatch.UserFreezeSource, 4)
		line := func(_ string, hang *iowatch.UserFreezeSource) bool {
			if hang != nil {
				sources <- *hang
			}
			return true
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			followKwinJournal(ctx, cursorPath, "", line, func(err error) { t.Errorf("followKwinJournal: %v", err) })
		}()
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			data, _ := os.ReadFile(trace)
			if strings.Contains(string(data), "--after-cursor=end-1") {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		cancel()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatal("journal follower did not stop")
		}
		if len(sources) != 0 {
			t.Fatalf("historic journal produced %d source(s)", len(sources))
		}
		data, err := os.ReadFile(trace)
		if err != nil {
			t.Fatal(err)
		}
		return strings.Split(strings.TrimSpace(string(data)), "\n")
	}
	first := run()
	if len(first) < 2 || first[0] != "-n 0 --show-cursor --no-pager" ||
		!strings.Contains(first[1], "--after-cursor=end-1") ||
		!strings.Contains(first[1], "_SYSTEMD_USER_UNIT=plasma-kwin_wayland.service") ||
		!strings.Contains(first[1], "SYSLOG_IDENTIFIER=kwin_wayland") {
		t.Fatalf("first journal commands = %q", first)
	}
	got, err := readUserFreezeCursor(cursorPath)
	if err != nil || got != "end-1" {
		t.Fatalf("seed cursor = %q", got)
	}
	if err := os.Remove(trace); err != nil {
		t.Fatal(err)
	}
	second := run()
	if len(second) == 0 || strings.Contains(strings.Join(second, "\n"), "--show-cursor") || !strings.Contains(second[0], "--after-cursor=end-1") {
		t.Fatalf("resumed journal commands = %q", second)
	}
}

// Авария между приёмом фриза и записью случаев: курсор в файле стоит до фриза, после загрузки фриз читается снова и
// принимается ровно один раз — и когда случай уже на диске, а курсор ещё нет.
func TestKwinCursorWaitsForCases(t *testing.T) {
	base := time.Now().Truncate(time.Second)
	newService := func(dir string, cases []iowatch.Case) (*ioService, *inputObserver) {
		inputs := newInputObserver()
		inputs.devices["test"], inputs.last = -1, base
		return &ioService{
			ctx: t.Context(), extra: make(chan func(), 4), cases: cases, cfg: iowatch.Default(), bootID: "boot",
			path: filepath.Join(dir, "cases.jsonl"), coverPath: filepath.Join(dir, "coverage.json"),
			profilesPath: filepath.Join(dir, "profiles.jsonl"), seriesPath: filepath.Join(dir, "series.jsonl"),
			series: iowatch.NewSeries(time.Minute), cover: iowatch.NewCoverer(iowatch.CoverRecord{}, time.Now()),
			a: &app{log: slog.New(slog.DiscardHandler)},
		}, inputs
	}
	hang := iowatch.UserFreezeSource{Kind: "kwin", At: base}
	s, inputs := newService(t.TempDir(), nil)
	if !s.kwinLine("c1", nil, inputs) {
		t.Fatal("строка без фриза держит курсор")
	}
	if s.kwinLine("c2", &hang, inputs) || s.kwinLine("c3", nil, inputs) {
		t.Fatal("курсор ушёл за фриз, чей случай не на диске")
	}
	s.save()
	select {
	case done := <-s.extra: // курсор записан к случаям
		done()
	case <-time.After(10 * time.Second):
		t.Fatal("копия случаев не записала курсор")
	}
	got, err := readUserFreezeCursor(filepath.Join(filepath.Dir(s.path), kwinCursorFile))
	if err != nil || got != "c3" || s.kwinCursor != "" || !s.kwinLine("c4", nil, inputs) {
		t.Fatalf("после записи случаев: курсор %q (%v), держится %q", got, err, s.kwinCursor)
	}
	// Авария до первой записи случаев: на диске нет ни случая, ни курсора за фризом — фриз принимается заново.
	dir := t.TempDir()
	if err := saveUserFreezeCursor(filepath.Join(dir, kwinCursorFile), "c1"); err != nil {
		t.Fatal(err)
	}
	crashed, inputs := newService(dir, nil)
	if crashed.kwinLine("c2", &hang, inputs) {
		t.Fatal("курсор ушёл за фриз, чей случай не на диске")
	}
	lost, err := iowatch.LoadCases(crashed.path)
	if err != nil || len(lost) != 0 {
		t.Fatalf("случаи до первой записи: %+v, %v", lost, err)
	}
	if got, err := readUserFreezeCursor(filepath.Join(dir, kwinCursorFile)); err != nil || got != "c1" {
		t.Fatalf("курсор после аварии %q, %v — не до фриза", got, err)
	}
	after, inputs := newService(dir, lost)
	if after.kwinLine("c2", &hang, inputs) {
		t.Fatal("после аварии курсор ушёл за фриз, чей случай не на диске")
	}
	if after.kwinLine("c2", &hang, inputs) || len(after.cases) != 1 || len(after.cases[0].UserFreeze.Sources) != 1 {
		t.Fatalf("фриз после аварии принят не ровно один раз: %+v", after.cases)
	}
	saved, err := iowatch.LoadCases(s.path)
	if err != nil {
		t.Fatal(err)
	}
	again, inputs := newService(t.TempDir(), saved)
	if !again.kwinLine("c2", &hang, inputs) || len(again.cases) != 1 || len(again.cases[0].UserFreeze.Sources) != 1 {
		t.Fatalf("перечитанный фриз принят второй раз: %+v", again.cases)
	}
}

// Авария до первой записи случаев, журнал подставной: запуск читает с c1 фриз c2, и загрузка снова читает с c1, а не с
// конца; фриз принят ровно один раз, запись случаев продвигает курсор.
func TestKwinJournalRereadAfterCrash(t *testing.T) {
	dir, bin := t.TempDir(), t.TempDir()
	trace := filepath.Join(bin, "args")
	base := time.Now().Truncate(time.Second)
	row := fmt.Sprintf(`{"__CURSOR":"c2","__REALTIME_TIMESTAMP":"%d","_SYSTEMD_USER_UNIT":"plasma-kwin_wayland.service","SYSLOG_IDENTIFIER":"kwin_wayland","MESSAGE":"%s"}`,
		base.UnixMicro(), "The main thread was hanging temporarily!")
	script := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> \"$TRACE\"\ncase \"$*\" in *--after-cursor=c1*) cat <<'ROW'\n" + row + "\nROW\n;; esac\nexec sleep 60\n"
	if err := os.WriteFile(filepath.Join(bin, "journalctl"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	t.Setenv("TRACE", trace)
	cursorPath := filepath.Join(dir, kwinCursorFile)
	if err := saveUserFreezeCursor(cursorPath, "c1"); err != nil {
		t.Fatal(err)
	}
	start := func() *ioService { // запуск демона: случаи с диска, журнал — с сохранённого места
		cases, err := iowatch.LoadCases(filepath.Join(dir, "cases.jsonl"))
		if err != nil {
			t.Fatal(err)
		}
		inputs := newInputObserver()
		inputs.devices["test"], inputs.last = -1, base
		s := &ioService{
			ctx: t.Context(), extra: make(chan func(), 4), cases: cases, cfg: iowatch.Default(), bootID: "boot",
			path: filepath.Join(dir, "cases.jsonl"), coverPath: filepath.Join(dir, "coverage.json"),
			profilesPath: filepath.Join(dir, "profiles.jsonl"), seriesPath: filepath.Join(dir, "series.jsonl"),
			series: iowatch.NewSeries(time.Minute), cover: iowatch.NewCoverer(iowatch.CoverRecord{}, time.Now()),
			a: &app{log: slog.New(slog.DiscardHandler)},
		}
		ctx, cancel := context.WithCancel(t.Context())
		read, done := make(chan struct{}), make(chan struct{})
		go func() {
			defer close(done)
			followKwinJournal(ctx, cursorPath, "", func(cursor string, hang *iowatch.UserFreezeSource) bool {
				save := s.kwinLine(cursor, hang, inputs)
				close(read)
				return save
			}, func(error) {})
		}()
		select {
		case <-read:
		case <-time.After(10 * time.Second):
			t.Fatal("фриз из журнала не прочитан")
		}
		cancel()
		<-done
		return s
	}
	for range 2 { // второй запуск — после аварии: записи случаев не было
		s := start()
		if got, err := readUserFreezeCursor(cursorPath); err != nil || got != "c1" || len(s.cases) != 1 || len(s.cases[0].UserFreeze.Sources) != 1 {
			t.Fatalf("курсор %q (%v), случаев %d", got, err, len(s.cases))
		}
	}
	s := start()
	s.save()
	select {
	case saved := <-s.extra:
		saved()
	case <-time.After(10 * time.Second):
		t.Fatal("копия случаев не записала курсор")
	}
	got, err := readUserFreezeCursor(cursorPath)
	cases, loadErr := iowatch.LoadCases(s.path)
	if err != nil || loadErr != nil || got != "c2" || len(cases) != 1 || len(cases[0].UserFreeze.Sources) != 1 {
		t.Fatalf("после записи: курсор %q (%v), случаи %+v (%v)", got, err, cases, loadErr)
	}
}

// Фриз до начала наблюдения за вводом (перезапуск) принимается с неизвестным вводом, а не отбрасывается.
func TestKwinHangBeforeObserverStartIsKept(t *testing.T) {
	base := time.Now().Truncate(time.Second)
	inputs := newInputObserver()
	inputs.devices["test"], inputs.since = -1, base
	s := &ioService{cfg: iowatch.Default(), bootID: "boot", series: iowatch.NewSeries(time.Minute), a: &app{log: slog.New(slog.DiscardHandler)}}
	if !s.acceptUserFreezeAt(iowatch.UserFreezeSource{Kind: "kwin", At: base.Add(-time.Second)}, inputs, base.Add(time.Second)) || !s.cases[0].UserFreeze.InputUnknown {
		t.Fatalf("фриз до начала наблюдения: %+v", s.cases)
	}
	if s.acceptUserFreezeAt(iowatch.UserFreezeSource{Kind: "kwin", At: base.Add(time.Second)}, inputs, base.Add(2*time.Second)) {
		t.Fatal("фриз без ввода при идущем наблюдении принят")
	}
}

// Часовая копия случаев, дождавшаяся замка после остановки, не затирает копию остановки.
func TestQueuedSaveSkippedAfterStop(t *testing.T) {
	dir := t.TempDir()
	s := &ioService{
		ctx: t.Context(), extra: make(chan func(), 4), cfg: iowatch.Default(), a: &app{log: slog.New(slog.DiscardHandler)},
		path: filepath.Join(dir, "cases.jsonl"), coverPath: filepath.Join(dir, "coverage.json"),
		profilesPath: filepath.Join(dir, "profiles.jsonl"), seriesPath: filepath.Join(dir, "series.jsonl"),
		series: iowatch.NewSeries(time.Minute), cover: iowatch.NewCoverer(iowatch.CoverRecord{}, time.Now()),
	}
	seq := s.saveSeq.Load()
	s.saveStop(time.Now())
	if s.saveSeq.Load() == seq {
		t.Fatal("остановка не отменяет ждущую копию")
	}
}

// Читатель журнала пишет курсор в файл, только когда строку разрешено считать сохранённой.
func TestFollowKwinJournalSavesAcceptedCursorOnly(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	if err := os.Mkdir(bin, 0o700); err != nil {
		t.Fatal(err)
	}
	row := `{"__CURSOR":"%s","_SYSTEMD_USER_UNIT":"plasma-kwin_wayland.service","SYSLOG_IDENTIFIER":"kwin_wayland","MESSAGE":"%s","__REALTIME_TIMESTAMP":"1796000000000000"}`
	script := "#!/bin/sh\necho '" + fmt.Sprintf(row, "c1", "обычная") + "'\necho '" + fmt.Sprintf(row, "c2", "The main thread was hanging temporarily!") + "'\n"
	if err := os.WriteFile(filepath.Join(bin, "journalctl"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	path := filepath.Join(dir, "cursor")
	hangs := 0
	line := func(_ string, hang *iowatch.UserFreezeSource) bool {
		if hang != nil {
			hangs++
		}
		return hang == nil
	}
	cursor, _, _ := followKwinJournalOnce(t.Context(), "c0", path, line, func(err error) { t.Error(err) })
	saved, err := readUserFreezeCursor(path)
	if err != nil || hangs != 1 || cursor != "c2" || saved != "c1" {
		t.Fatalf("фризов %d, курсор %q, в файле %q (%v)", hangs, cursor, saved, err)
	}
}

func BenchmarkInputObserver(b *testing.B) {
	devices, err := os.ReadFile("/proc/bus/input/devices")
	if err != nil {
		b.Fatal(err)
	}
	o := newInputObserver()
	readable, err := o.poll(time.Now(), devices, true)
	if err != nil {
		b.Fatal(err)
	}
	if !readable {
		b.Skip("no readable keyboard or pointer devices")
	}
	for path := range o.devices {
		b.Logf("opened readable evdev device: %s", path)
	}
	defer o.close()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := o.poll(time.Now(), nil, false); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkUserFreezeOverlapRefresh14d(b *testing.B) {
	base := time.Now().Add(-14 * 24 * time.Hour).Truncate(time.Second)
	s := &ioService{}
	for i := range 26_082 { // 1,863 closed machine cases/day × 14 days.
		at := base.Add(time.Duration(i) * (14 * 24 * time.Hour / 26_082))
		s.cases = append(s.cases, iowatch.Case{Start: at, End: at.Add(time.Second)})
	}
	for i := range 28_000 { // 2,000 user freezes/day × 14 days.
		at := base.Add(time.Duration(i) * (14 * 24 * time.Hour / 28_000))
		s.cases = append(s.cases, iowatch.Case{Start: at, End: at, UserFreeze: &iowatch.UserFreeze{}})
	}
	closed := iowatch.Case{Start: time.Now(), End: time.Now().Add(time.Second)}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		s.refreshUserFreezeOverlapsNear(closed)
	}
}

func BenchmarkUserFreezePSIPass(b *testing.B) {
	paths, err := sessionCgroups("/sys/fs/cgroup")
	if err != nil {
		b.Fatal(err)
	}
	if len(paths) == 0 {
		b.Skip("no parent session cgroups")
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		for _, path := range paths {
			if _, err := readFullPSI(path + "/io.pressure"); err != nil {
				b.Fatal(err)
			}
			if _, err := readFullPSI(path + "/memory.pressure"); err != nil {
				b.Fatal(err)
			}
		}
	}
}

// All links here must originate in the same file reads used by the daemon.
func TestUserFreezeCollectorChromeAndWorker(t *testing.T) {
	root := t.TempDir()
	roots := iowatch.Roots{Proc: filepath.Join(root, "proc"), Cgroup: filepath.Join(root, "cg"), Block: filepath.Join(root, "block")}
	writeIOFile(t, filepath.Join(roots.Proc, "meminfo"), "MemAvailable: 100000 kB\nDirty: 0 kB\nWriteback: 0 kB\nSwapTotal: 100000 kB\nSwapFree: 90000 kB\n")
	writeIOFile(t, filepath.Join(roots.Block, "nvme0n1/dev"), "259:0\n")
	if err := os.MkdirAll(filepath.Join(roots.Block, "nvme0n1/holders"), 0700); err != nil {
		t.Fatal(err)
	}
	user := fmt.Sprintf("/user.slice/user-%d.slice/user@%d.service/", os.Getuid(), os.Getuid())
	chrome, other := user+"app.slice/app-chrome-42.scope", user+"app.slice/app-chrome-43.scope"
	browser := user + "app.slice/web-browser.service"
	agent, worker := user+"agents.slice/agent-alice-123.scope", user+"agents.slice/worker-job-J.service"
	kwin, konsole := user+"session.slice/plasma-kwin.service", user+"app.slice/app-konsole-45.scope"
	foreign := fmt.Sprintf("/user.slice/user-%d.slice/session-1.scope", os.Getuid()+1)
	const system = "/system.slice/db.service"
	write := func(path string, anon, swap, in int) {
		dir := filepath.Join(roots.Cgroup, path)
		for file, value := range map[string]string{
			"cgroup.procs": "42\n", "cpu.stat": "usage_usec 0\n", "io.stat": "259:0 rbytes=0 wbytes=0 rios=0 wios=0\n",
			"io.pressure": "some total=0\nfull total=0\n", "memory.pressure": "some total=0\nfull total=0\n",
			"memory.stat":         fmt.Sprintf("anon %d\npswpin %d\npswpout 0\npgmajfault 0\n", anon<<20, in),
			"memory.swap.current": fmt.Sprintln(swap << 20),
		} {
			writeIOFile(t, filepath.Join(dir, file), value)
		}
	}
	for _, path := range []string{chrome, browser, other, agent, worker, kwin, konsole, foreign, system} {
		write(path, 1, 10, 0)
	}
	r, err := iowatch.NewDetailReader(roots, "nvme0n1")
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	end := time.Date(2026, 12, 12, 19, 56, 8, 0, time.Local)
	s := ioService{a: &app{stateDir: root}, rec: iowatch.NewRecorder(iowatch.Default()), evictors: evictors.NewAggregate(), evictorPath: filepath.Join(root, "evictors.json")}
	read := func(at time.Time) {
		t.Helper()
		step, skip, err := r.Read(at)
		if err != nil || skip != nil {
			t.Fatalf("detail: %v %v", skip, err)
		}
		s.detail(step)
	}
	read(end.Add(-time.Minute))
	if len(s.evictors.Hours) != 0 {
		t.Fatal("seed produced a match")
	}
	write(agent, 9, 10, 0)
	write(worker, 9, 10, 0)
	write(chrome, 1, 18, 0)
	write(browser, 1, 18, 0)
	write(system, 3, 20, 0)
	write(foreign, 1, 20, 0)
	read(end.Add(-30 * time.Second))
	// Both browsers gained 8 MiB. Only one disappears for a quiet pass.
	before, _ := s.evictors.TimedRows(end.Add(-time.Minute), end, -1)
	if len(before) != 3 || len(before[0].Victims) != 2 || before[0].Victims[0].Cgroup != chrome ||
		before[0].Victims[1].Cgroup != browser || before[0].Victims[1].Matched != 8<<20 {
		t.Fatalf("initial browser links: %+v", before)
	}
	if err := os.RemoveAll(filepath.Join(roots.Cgroup, browser)); err != nil {
		t.Fatal(err)
	}
	read(end.Add(-20 * time.Second))
	write(browser, 0, 18, 0) // no anon growth while the other apps swap out
	write(agent, 13, 10, 0)
	write(other, 1, 16, 0)
	write(konsole, 1, 12, 0)
	write(kwin, 1, 13, 0)
	read(end.Add(-10 * time.Second))
	write(chrome, 1, 18, 300)
	write(browser, 1, 18, 300)
	read(end)
	write(chrome, 1, 58, 301)
	write(worker, 49, 10, 0)
	read(end.Add(time.Second))
	if err := s.saveEvictorsStop(end.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	s.evictors, err = evictors.Load(s.evictorPath, end.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	rows, missing := s.evictors.TimedRows(end.Add(-time.Minute), end, -1)
	if missing || len(rows) != 3 || rows[0].Cgroup != agent || rows[0].Matched != 12<<20 || len(rows[0].Victims) != 4 ||
		rows[0].Victims[1].Cgroup != other || rows[0].Victims[2].Cgroup != kwin || rows[0].Victims[3].Cgroup != konsole ||
		rows[2].Cgroup != system || rows[2].Session {
		t.Fatalf("full rows: %+v", rows)
	}
	s.cases = []iowatch.Case{{Start: end, End: end, UserFreeze: &iowatch.UserFreeze{}}}
	s.refreshUserFreezeSnapshots(end.Add(time.Minute))
	cases := iowatch.CloneCases(s.cases)
	uf := s.cases[0].UserFreeze
	if len(uf.Evictors) != 3 || len(uf.Evictors[0].Victims) != 1 {
		t.Fatalf("snapshot: %+v", uf)
	}
	uf.Evictors = nil // готовый список цикл не правит, а заменяет целиком (extendUserFreeze)
	uf.Evidence.SwapInPaths[chrome] = 0
	path := filepath.Join(root, "cases.jsonl")
	if err := iowatch.SaveCases(path, cases); err != nil {
		t.Fatal(err)
	}
	loaded, err := iowatch.LoadCases(path)
	if err != nil || len(loaded) != 1 {
		t.Fatalf("reload: %v %+v", err, loaded)
	}
	got := loaded[0].UserFreeze
	if got.Evidence.SwapInPaths[chrome] != 301 || got.Evidence.SwapInPaths[browser] != 300 ||
		len(got.Evidence.SwapInPaths) != 2 || !got.Evictors[0].At.Equal(end.Add(-10*time.Second)) {
		t.Fatalf("evidence: %+v", got)
	}
	for i, path := range []string{agent, worker, system} {
		row := got.Evictors[i]
		if row.Cgroup != path || row.Session != (path != system) || len(row.Victims) != 1 || row.Victims[0].Cgroup != chrome ||
			!row.Victims[0].At.Equal(end.Add(-30*time.Second)) || row.Victims[0].Matched != min(row.Matched, 8<<20) {
			t.Fatalf("link for %s: %+v", path, row)
		}
	}
	var out bytes.Buffer
	writeUserFreezeCase(&out, &loaded[0])
	if strings.Count(out.String(), "Возможная жертва со swap-in "+chrome+", совпало 8.0 МиБ, последний вклад 12.12 19:55:38") != 2 ||
		strings.Contains(out.String(), other) || !strings.Contains(out.String(), worker) {
		t.Fatalf("report: %s", out.String())
	}
	t.Log(out.String())
}

func TestUserFreezeCollectorBeforeTopLimit(t *testing.T) {
	at := time.Date(2026, 12, 12, 19, 56, 8, 0, time.Local)
	tr := evictors.NewTracker(0, 0)
	groups := []evictors.Group{{Path: "/chrome"}, {Path: "/other"}, {Path: "/linked"}, {Path: "/unrelated"}}
	for i := range 15 {
		groups = append(groups, evictors.Group{Path: fmt.Sprintf("/large-%02d", i)})
	}
	tr.Sample(at.Add(-time.Minute), groups)
	s := ioService{evictors: evictors.NewAggregate(), rec: iowatch.NewRecorder(iowatch.Default())}
	groups[1].Swap = 4 << 20
	groups[3].Anon = 1 << 20
	for i := 4; i < len(groups); i++ {
		groups[i].Anon = 4 << 20
	}
	s.evictors.Add(tr.Sample(at.Add(-30*time.Second), groups))
	groups[0].Swap = 2 << 20
	groups[2].Anon = 2 << 20
	s.evictors.Add(tr.Sample(at, groups))
	s.rec.Detail(iowatch.Step{At: at, Cgroups: []iowatch.Cgroup{{Path: "/chrome", SwapIn: 300}}})
	c := iowatch.Case{Start: at, End: at, UserFreeze: &iowatch.UserFreeze{}}
	s.captureUserFreezeEvidence(&c)
	var out bytes.Buffer
	writeUserFreezeCase(&out, &c)
	rows := c.UserFreeze.Evictors
	if len(rows) != 16 || rows[15].Cgroup != "/linked" || len(rows[0].Victims) != 0 ||
		!strings.Contains(out.String(), "Возможная жертва со swap-in /chrome") || strings.Contains(out.String(), "/large-14") ||
		strings.Contains(out.String(), "/unrelated") {
		t.Fatalf("rows: %+v\n%s", rows, out.String())
	}
	var letter bytes.Buffer
	writeFreezeDetails(&letter, c.UserFreeze, 3, false)
	if strings.Contains(letter.String(), "/linked") || !strings.Contains(letter.String(), "/large-02") {
		t.Fatal(letter.String())
	}
}

// Случай хранит первые места рейтинга, а не каждую пару кандидат–жертва (rss-growth-1118).
func TestUserFreezeKeepsTopEvictorsAndVictims(t *testing.T) {
	const victims, linked = freezeVictimsKept + 2, freezeEvictorsKept + 5
	at := time.Date(2026, 12, 12, 19, 56, 8, 0, time.Local)
	tr := evictors.NewTracker(0, 0)
	var groups []evictors.Group
	var swapIn []iowatch.Cgroup
	for i := range victims {
		path := fmt.Sprintf("/victim-%02d", i)
		groups = append(groups, evictors.Group{Path: path})
		swapIn = append(swapIn, iowatch.Cgroup{Path: path, SwapIn: 300})
	}
	for i := range linked {
		groups = append(groups, evictors.Group{Path: fmt.Sprintf("/linked-%02d", i)})
	}
	tr.Sample(at.Add(-30*time.Second), groups)
	for i := range groups {
		if i < victims {
			groups[i].Swap = int64(i+1) << 20
		} else {
			groups[i].Anon = int64(100+i) << 20
		}
	}
	s := ioService{evictors: evictors.NewAggregate(), rec: iowatch.NewRecorder(iowatch.Default())}
	s.evictors.Add(tr.Sample(at, groups))
	s.rec.Detail(iowatch.Step{At: at, Cgroups: swapIn})
	c := iowatch.Case{Start: at, End: at, UserFreeze: &iowatch.UserFreeze{}}
	s.captureUserFreezeEvidence(&c)
	rows := c.UserFreeze.Evictors
	if len(rows) != freezeEvictorsKept {
		t.Fatalf("кандидатов %d, хранить %d", len(rows), freezeEvictorsKept)
	}
	for _, row := range rows {
		if len(row.Victims) != freezeVictimsKept || cap(row.Victims) >= 2*freezeVictimsKept {
			t.Fatalf("%s: жертв %d (cap %d), хранить %d", row.Cgroup, len(row.Victims), cap(row.Victims), freezeVictimsKept)
		}
		if row.Victims[0].Cgroup != fmt.Sprintf("/victim-%02d", victims-1) {
			t.Fatalf("%s: первая жертва %s — не самая большая", row.Cgroup, row.Victims[0].Cgroup)
		}
	}
}

// Источник без EAGAIN (/dev/zero) не держит чтение ввода бесконечно: не больше maxInputReads чтений за проход.
func TestReadInputEventsBoundedOnEndlessSource(t *testing.T) {
	fd, err := unix.Open("/dev/zero", unix.O_RDONLY|unix.O_NONBLOCK, 0)
	if err != nil {
		t.Fatalf("/dev/zero: %v", err)
	}
	defer unix.Close(fd)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = readInputEvents(fd, time.Now(), 0, time.Time{})
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("чтение ввода не вернулось с бесконечного источника")
	}
}

// Копия для ответа и записи делит с циклом список вытеснивших готового снимка (копия истории — 70 МБ на каждый ответ,
// пик 18.12.2026 21:06), поэтому поздний пересъём случая не должен его менять.
func TestCloneCasesSharesFinishedEvictorsSafely(t *testing.T) {
	end := time.Now().Add(-time.Hour)
	rows := func() []iowatch.UserFreezeEvictor {
		return []iowatch.UserFreezeEvictor{
			{Cgroup: "/a.slice", Matched: 5, At: end, Victims: []evictors.Victim{{Cgroup: "/v2", Matched: 1, At: end}, {Cgroup: "/v1", Matched: 3, At: end}}},
			{Cgroup: "/b.slice", Matched: 9, At: end},
		}
	}
	s := &ioService{evictors: &evictors.Aggregate{}, cases: []iowatch.Case{
		{Start: end.Add(-time.Second), End: end, UserFreeze: &iowatch.UserFreeze{SnapshotComplete: true, Evictors: rows()}},
		{Start: end.Add(-time.Second), End: end, UserFreeze: &iowatch.UserFreeze{Evictors: rows()}},
	}}
	cloned := iowatch.CloneCases(s.cases)
	if &cloned[0].UserFreeze.Evictors[0] != &s.cases[0].UserFreeze.Evictors[0] {
		t.Error("готовый список скопирован")
	}
	if &cloned[1].UserFreeze.Evictors[0].Victims[0] == &s.cases[1].UserFreeze.Evictors[0].Victims[0] {
		t.Error("незаконченный список общий с циклом")
	}
	s.extendUserFreeze(&s.cases[0], s.cases[0].Start.Add(-time.Second)) // запоздавшая строка: снимок собирается заново
	if !reflect.DeepEqual(cloned[0].UserFreeze.Evictors, rows()) {
		t.Errorf("пересъём изменил отданную копию: %+v", cloned[0].UserFreeze.Evictors)
	}
}
