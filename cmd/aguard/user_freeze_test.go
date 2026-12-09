package main

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/iowatch"
)

func TestInputObserverStoresOnlyEventTimes(t *testing.T) {
	typ := reflect.TypeFor[inputObserver]()
	allowed := map[string]bool{"mu": true, "devices": true, "last": true, "rescanned": true}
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
		if field.Type == reflect.TypeFor[[]byte]() || field.Type == reflect.TypeFor[[]uint64]() {
			t.Fatalf("raw event data retained in %s", field.Name)
		}
	}
}

func TestInputEventPathsSelectOnlyKeyboardAndPointerHandlers(t *testing.T) {
	devices := []byte("I: Bus=0011\nH: Handlers=sysrq kbd event3\n\n" +
		"I: Bus=0011\nH: Handlers=event4 mouse0\n\n" +
		"I: Bus=0003\nH: Handlers=event8 js0\n")
	got := inputEventPaths(devices)
	want := []string{"/dev/input/event3", "/dev/input/event4"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("inputEventPaths() = %v, want %v", got, want)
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
	if _, _, err := parseUserPressure([]byte("some avg10=0 total=2000000\n")); err == nil {
		t.Fatal("accepted PSI without full total")
	}
}

func TestUserFreezePSIWindowThresholdIsPerCgroup(t *testing.T) {
	base := time.Now()
	points := func(ioUS, memUS int64) []psiPoint {
		out := make([]psiPoint, 5)
		for i := range out {
			out[i] = psiPoint{at: base.Add(time.Duration(i) * time.Second), io: ioUS, mem: memUS}
		}
		return out
	}
	threshold := userFreezeThreshold(iowatch.Default())
	resource, fullUS, ready, candidate := userFreezePSIWindow(points(10_000, 5_000), base.Add(4*time.Second), threshold)
	if !ready || candidate || resource != "io" || fullUS >= threshold {
		t.Fatalf("quiet cgroup window = %q, %d, ready=%t candidate=%t", resource, fullUS, ready, candidate)
	}
	resource, fullUS, ready, candidate = userFreezePSIWindow(points(500_000, 100_000), base.Add(4*time.Second), threshold)
	if !ready || !candidate || resource != "io" || fullUS < threshold {
		t.Fatalf("session cgroup window = %q, %d, ready=%t candidate=%t", resource, fullUS, ready, candidate)
	}
	_, fullUS, ready, candidate = userFreezePSIWindow(points(400_000, 0), base.Add(4*time.Second), threshold)
	if !ready || !candidate || fullUS != threshold {
		t.Fatalf("threshold boundary = %d, ready=%t candidate=%t", fullUS, ready, candidate)
	}
	resource, fullUS, ready, candidate = userFreezePSIWindow(points(100_000, 600_000), base.Add(4*time.Second), threshold)
	if !ready || !candidate || resource != "memory" || fullUS < threshold {
		t.Fatalf("memory session window = %q, %d, ready=%t candidate=%t", resource, fullUS, ready, candidate)
	}
}

func TestUserFreezeInputFreshnessAndUnknownPolicy(t *testing.T) {
	old := int64(60_001)
	fresh := int64(60_000)
	after := int64(-1)
	if userFreezeInputAccept(&old, false) {
		t.Fatal("accepted input older than 60 seconds")
	}
	if !userFreezeInputAccept(&after, false) {
		t.Fatal("rejected input timestamp after the event")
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
	if len(s.cases) != 2 {
		t.Fatalf("got %d cases, want merged fresh case and unknown-input case", len(s.cases))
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
	s.refreshUserFreezeSnapshots(base.Add(21 * time.Second))
	merged = s.cases[0]
	if !merged.UserFreeze.SnapshotComplete || len(merged.UserFreeze.Machine) != 3 ||
		!merged.UserFreeze.Machine[0].At.Equal(base.Add(-20*time.Second)) ||
		!merged.UserFreeze.Machine[2].At.Equal(base.Add(20*time.Second)) {
		t.Fatalf("machine snapshot escaped ±20 seconds: %+v", merged.UserFreeze)
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		stored, err := iowatch.LoadCases(s.path)
		if err == nil && len(stored) == 2 && stored[0].UserFreeze != nil && stored[0].UserFreeze.SnapshotComplete {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("saved user-freeze episode missing: cases=%+v err=%v", stored, err)
		}
		time.Sleep(10 * time.Millisecond)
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
		done := make(chan struct{})
		go func() {
			defer close(done)
			followKwinJournal(ctx, cursorPath, sources, func(err error) { t.Errorf("followKwinJournal: %v", err) })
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
	defer o.close()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := o.poll(time.Now(), nil, false); err != nil {
			b.Fatal(err)
		}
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
