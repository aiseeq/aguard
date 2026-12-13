package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/iowatch"
	"github.com/aiseeq/aguard/internal/linesock"
	"github.com/aiseeq/aguard/internal/policy"
)

// ioLiveService — служба с сокетом в t.TempDir() по конфигу; шаги и проход уже в Recorder.
func ioLiveService(t *testing.T, ctx context.Context) (*ioService, *bytes.Buffer, string) {
	t.Helper()
	a, out := testIOApp(t)
	socket := filepath.Join(t.TempDir(), "io-state.sock")
	if err := os.WriteFile(a.cfgPath, fmt.Appendf(nil, "[io]\nsocket = %q\n", socket), 0o600); err != nil {
		t.Fatal(err)
	}
	s := newIOService(ctx, a)
	s.cfg = iowatch.Default()
	s.rec = iowatch.NewRecorder(s.cfg)
	s.rec.Attach(s.series, s.profiles, s.live)
	return s, out, socket
}

func TestKeptProfilesCompactsAndClearsTail(t *testing.T) {
	now := time.Now()
	since := now.Add(-iowatch.Default().ProfilesKeep.D())
	profiles := []iowatch.Profile{
		{Kind: "recent-first", Name: "kept-before-expired", End: since.Add(time.Hour)},
		{Kind: "expired", Name: "drop-with-references", End: since.Add(-time.Hour), Procs: []iowatch.Ranked{{Name: "worker", Value: 1}}},
		{Kind: "boundary", Name: "keep-boundary", End: since},
		{Kind: "recent", Name: "keep-after", End: since.Add(2 * time.Hour)},
	}
	expectedProfiles := iowatch.FilterProfiles(profiles, "", since)
	s := &ioService{cfg: iowatch.Default(), ended: profiles}
	backing := &s.ended[0]
	capacity := cap(s.ended)

	got := s.keptProfiles(now)
	if !reflect.DeepEqual(got, expectedProfiles) {
		t.Fatalf("оставшиеся профили: got %+v, want %+v", got, expectedProfiles)
	}
	if &s.ended[0] != backing || cap(s.ended) != capacity {
		t.Fatalf("срез пересоздан/расширен: backing %p→%p, cap %d→%d", backing, &s.ended[0], capacity, cap(s.ended))
	}
	if tail := profiles[len(got):]; !reflect.DeepEqual(tail, []iowatch.Profile{{}}) {
		t.Fatalf("хвост не обнулён: %+v", tail)
	}

	dir := t.TempDir()
	actualPath, expectedPath := filepath.Join(dir, "actual.jsonl"), filepath.Join(dir, "expected.jsonl")
	if err := iowatch.SaveProfiles(actualPath, got); err != nil {
		t.Fatal(err)
	}
	if err := iowatch.SaveProfiles(expectedPath, expectedProfiles); err != nil {
		t.Fatal(err)
	}
	actual, err := os.ReadFile(actualPath)
	if err != nil {
		t.Fatal(err)
	}
	expected, err := os.ReadFile(expectedPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(actual, expected) {
		t.Fatalf("profiles.jsonl differs:\nactual %q\nexpected %q", actual, expected)
	}
	var actualReport, expectedReport bytes.Buffer
	writeIOProfiles(&actualReport, got)
	writeIOProfiles(&expectedReport, expectedProfiles)
	if !bytes.Equal(actualReport.Bytes(), expectedReport.Bytes()) {
		t.Fatalf("io profiles report differs:\nactual %q\nexpected %q", actualReport.String(), expectedReport.String())
	}
}

func TestKeptProfilesNoExpiryKeepsBackingArray(t *testing.T) {
	now := time.Now()
	s := &ioService{cfg: iowatch.Default(), ended: make([]iowatch.Profile, 1, 4)}
	s.ended[0].End = now.Add(time.Hour)
	backing, capacity := &s.ended[0], cap(s.ended)
	got := s.keptProfiles(now)
	if len(got) != 1 || &got[0] != backing || cap(got) != capacity {
		t.Fatalf("backing изменился без удалений: len=%d cap=%d, want cap=%d", len(got), cap(got), capacity)
	}
}

func TestKeptProfilesAcrossRetentionWindows(t *testing.T) {
	origin := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name string
		now  time.Time
		keep time.Duration
	}{
		{name: "same-day narrow", now: origin, keep: 6 * time.Hour},
		{name: "hours later", now: origin.Add(9 * time.Hour), keep: 24 * time.Hour},
		{name: "next day wide", now: origin.Add(24 * time.Hour), keep: 45 * 24 * time.Hour},
		{name: "day earlier", now: origin.Add(-24 * time.Hour), keep: 7 * 24 * time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := iowatch.Default()
			cfg.ProfilesKeep = policy.Duration(tc.keep)
			profiles := []iowatch.Profile{
				{Kind: "later", End: tc.now.Add(time.Hour)},
				{Kind: "old", End: tc.now.Add(-tc.keep - time.Hour)},
				{Kind: "boundary", End: tc.now.Add(-tc.keep)},
				{Kind: "middle", End: tc.now.Add(-tc.keep / 2)},
			}
			expected := iowatch.FilterProfiles(profiles, "", tc.now.Add(-tc.keep))
			s := &ioService{cfg: cfg, ended: profiles}
			got := s.keptProfiles(tc.now)
			if !reflect.DeepEqual(got, expected) {
				t.Fatalf("got %+v, want %+v", got, expected)
			}
		})
	}
}

// Живые запросы через настоящий unix-сокет: службы нет — «не запущена»; now (с писателями; kind
// старого клиента — без ошибки и без свода вида), series и profiles; неизвестный запрос и другая
// версия — ошибка в ответе.
func TestIOSocketNowSeriesProfiles(t *testing.T) {
	ctx := t.Context()
	s, out, socket := ioLiveService(t, ctx)
	a := s.a
	if err := a.ioLive(iowatch.Request{Q: iowatch.QueryNow}, false); !errors.Is(err, errIONotRunning) {
		t.Fatalf("службы нет: %v", err)
	}
	base := time.Now().Add(-3 * time.Second).Truncate(time.Second)
	for i := range 25 {
		at := base.Add(time.Duration(i) * 100 * time.Millisecond)
		if i%10 == 0 {
			s.rec.Detail(iowatch.Step{At: at, Dirty: 40 << 20, MemAvail: 1126 << 20, SwapUsed: 15 << 30, Cgroups: []iowatch.Cgroup{{Path: "/user.slice/run-dd.scope", WriteBytes: 30 << 20},
				{Path: "/user.slice/app.slice/app-chrome-1.scope", SwapIn: 5000, Majflt: 687}}})
		}
		s.rec.Step(iowatch.Step{At: at, WriteBytes: 1 << 20, WIOS: 1, WMS: 3, CPUSomeUS: 12_000, Runnable: 18, SwapIn: 128})
	}
	s.ended = []iowatch.Profile{{Kind: "worker:glint-правило", Name: "worker-a.service", End: time.Now().Add(-time.Hour), WriteB: 20 << 20, PeakWriteBps: 8 << 20, DurMS: 90_000,
		CPUMS: 330_000, PeakCPUMilli: 3650},
		{Kind: iowatch.KindAgent, Name: "x-master", End: time.Now().Add(-time.Hour)}}
	go s.serve()
	go s.wait(time.Minute) // горутина цикла: исполняет extra
	for deadline := time.Now().Add(2 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if _, err := os.Stat(socket); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("сокет не открылся")
		}
	}
	if info, _ := os.Stat(socket); info.Mode().Perm() != 0o600 {
		t.Fatalf("права сокета %v", info.Mode().Perm())
	}

	// kind в now от старого клиента: без ошибки и без свода профилей вида — по сырому ответу службы
	var rawNow json.RawMessage
	if err := linesock.Ask(socket, time.Second, json.RawMessage(`{"v":1,"q":"now","kind":"worker:glint-правило"}`), &rawNow); err != nil ||
		!bytes.Contains(rawNow, []byte(`"at"`)) || bytes.Contains(rawNow, []byte(`"profile`)) || bytes.Contains(rawNow, []byte(`"error"`)) {
		t.Fatalf("now с kind (%v): %s", err, rawNow)
	}
	if err := a.ioLive(iowatch.Request{Q: iowatch.QueryNow}, true); err != nil {
		t.Fatal(err)
	}
	var now iowatch.Answer
	if err := json.Unmarshal(out.Bytes(), &now); err != nil || now.Now == nil {
		t.Fatalf("now JSON %v: %s", err, out)
	}
	if !now.At.Equal(base.Add(2400*time.Millisecond)) || now.W1s.WriteBps != 10<<20 || now.W1s.WAwaitMS != 3 || now.Dirty != 40<<20 ||
		len(now.Writers) != 1 || now.Writers[0].Name != "run-dd.scope" || now.Writers[0].WriteBps != 30<<20 {
		t.Fatalf("now: %+v", now.Now)
	}
	if now.W1s.CPUSomeMS != 120 || now.W1s.RunnableMax != 18 || now.MemAvailable != 1126<<20 || now.SwapUsed != 15<<30 ||
		len(now.Swappers) != 1 || now.Swappers[0].Name != "chrome" || now.Swappers[0].SwapInPS != 5000 || now.Swappers[0].MajfltPS != 687 {
		t.Fatalf("now CPU и вытеснение: 1с %+v, swappers %+v", now.W1s, now.Swappers)
	}
	out.Reset()
	if err := a.ioLive(iowatch.Request{Q: iowatch.QueryNow}, false); err != nil || strings.Count(out.String(), "\n") != 2 ||
		!strings.Contains(out.String(), "пишут: run-dd.scope 30 МБ/с") ||
		!strings.Contains(out.String(), fmt.Sprintf("cpu some 120 мс/с, runnable 18/%d, avail 1,1 ГиБ, swap-in %s МБ/с (chrome); dirty", runtime.NumCPU(),
			ioDecimal(megabytes(10*128*int64(os.Getpagesize()))))) {
		t.Fatalf("now текстом (%v):\n%s", err, out)
	}

	out.Reset()
	if err := a.ioLiveSince(iowatch.Request{Q: iowatch.QuerySeries}, "1h", true); err != nil {
		t.Fatal(err)
	}
	var series iowatch.Answer
	if err := json.Unmarshal(out.Bytes(), &series); err != nil || len(series.Series) != 2 || series.Series[0].MachineSecond().WriteB != 10<<20 || series.Now != nil {
		t.Fatalf("series (%v): %s", err, out)
	}

	out.Reset()
	if err := a.ioLiveSince(iowatch.Request{Q: iowatch.QueryProfiles, Kind: "worker:glint-правило"}, "7d", false); err != nil ||
		!strings.Contains(out.String(), "worker:glint-правило  worker-a.service  W 20 МБ (пик 8 МБ/с)") || strings.Contains(out.String(), "x-master") ||
		!strings.Contains(out.String(), "CPU 5,5 мин (пик 3,6 ядра)") {
		t.Fatalf("profiles текстом (%v):\n%s", err, out)
	}

	for req, want := range map[string]string{`{"v":1,"q":"bogus"}`: "неизвестный запрос", `{"v":2,"q":"now"}`: "версия протокола 2"} {
		var raw iowatch.Answer
		if err := linesock.Ask(socket, time.Second, json.RawMessage(req), &raw); err != nil {
			t.Fatalf("%s: %v", req, err)
		}
		if raw.V != iowatch.ProtoVersion || !strings.Contains(raw.Error, want) || raw.Now != nil {
			t.Fatalf("%s: %+v", req, raw)
		}
	}
}

func TestIOSocketSeriesGraftKnownZeroRoundTrip(t *testing.T) {
	s, _, _ := ioLiveService(t, t.Context())
	s.series = iowatch.NewSeries(time.Hour)
	base := time.Unix(1_800_000_000, 0)
	s.series.Add(iowatch.MachineSecond{At: base, GraftSliceMemKnown: true})
	s.series.Add(iowatch.MachineSecond{At: base.Add(time.Second)})
	s.series.Add(iowatch.MachineSecond{At: base.Add(2 * time.Second), GraftSliceMem: 3 << 10, GraftSliceMemKnown: true})
	go func() {
		select {
		case action := <-s.extra:
			action()
		case <-time.After(2 * time.Second):
		}
	}()
	answer := s.answer([]byte(`{"v":1,"q":"series"}`))
	streamed, ok := answer.(linesock.Streamer)
	if !ok {
		t.Fatalf("answer is %T, want streamer", answer)
	}
	var streamedJSON bytes.Buffer
	if err := streamed.StreamJSON(&streamedJSON); err != nil {
		t.Fatal(err)
	}
	data := streamedJSON.Bytes()
	var decoded iowatch.Answer
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatal(err)
	}
	if len(decoded.Series) != 3 {
		t.Fatalf("decoded socket series rows: %d", len(decoded.Series))
	}
	zero, unknown, value := decoded.Series[0].MachineSecond(), decoded.Series[1].MachineSecond(), decoded.Series[2].MachineSecond()
	if !zero.GraftSliceMemKnown || zero.GraftSliceMem != 0 || unknown.GraftSliceMemKnown || unknown.GraftSliceMem != 0 ||
		!value.GraftSliceMemKnown || value.GraftSliceMem != 3<<10 {
		t.Fatalf("decoded socket series zero/unknown/value: %+v, %+v, %+v", zero, unknown, value)
	}
	data, err := json.Marshal(decoded)
	if err != nil {
		t.Fatal(err)
	}
	var wire struct {
		Series []struct {
			GraftSliceMem *int64 `json:"graft_slice_mem"`
		} `json:"series"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		t.Fatal(err)
	}
	if len(wire.Series) != 3 || wire.Series[0].GraftSliceMem == nil || *wire.Series[0].GraftSliceMem != 0 ||
		wire.Series[1].GraftSliceMem != nil || wire.Series[2].GraftSliceMem == nil || *wire.Series[2].GraftSliceMem != 3<<10 {
		t.Fatalf("socket series zero/unknown/value did not survive JSON round trip: %s", data)
	}
}

func TestWriteIOSeriesUsesCaseVRateFormat(t *testing.T) {
	var out bytes.Buffer
	min, last := 28.63, 12500.0
	row := iowatch.MachineSecondFileRowOf(iowatch.MachineSecond{At: time.Unix(1_800_000_000, 0), VRateMin: &min, VRateLast: &last})
	writeIOSeries(&out, []iowatch.MachineSecondFileRow{row})
	if !strings.Contains(out.String(), "vrate min/last 28,63/12500 %") {
		t.Fatalf("vrate ряда отличается от формата строки случая:\n%s", out.String())
	}
}

// Ряд и профили переживают перезапуск: остановка пишет файлы, старт читает с отсечением по
// series_keep и profiles_keep; битый файл откладывается, история начинается заново.
func TestSeriesProfilesSurviveRestartKeepAndBrokenFile(t *testing.T) {
	a, _ := testIOApp(t)
	var logged bytes.Buffer
	a.log = slog.New(slog.NewTextHandler(&logged, nil))
	now := time.Now()
	s := testIOService(t, a)
	s.cfg = iowatch.Default()
	for _, at := range []time.Time{now.Add(-25 * time.Hour), now.Add(-2 * time.Hour), now.Add(-time.Hour)} {
		s.series.Add(iowatch.MachineSecond{At: at, WriteB: 5 << 20, Dirty: 3 << 20})
	}
	s.ended = []iowatch.Profile{{Kind: "agent", End: now.Add(-31 * 24 * time.Hour)}, {Kind: "worker:x", End: now.Add(-time.Hour), WriteB: 70 << 20}}
	s.saveStop(now)
	next := testIOService(t, a)
	next.load()
	seconds := next.series.Rows(time.Time{}).Seconds()
	if len(seconds) != 3 || seconds[0].WriteB != 5<<20 || seconds[0].Dirty != 3<<20 || len(next.ended) != 1 || next.ended[0].WriteB != 70<<20 {
		t.Fatalf("после перезапуска: ряд %+v, профили %+v", seconds, next.ended)
	}
	for _, path := range []string{s.seriesPath, s.profilesPath} {
		if err := os.WriteFile(path, []byte("{битая\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	broken := testIOService(t, a)
	broken.load()
	moved, _ := filepath.Glob(filepath.Join(filepath.Dir(s.seriesPath), "*.broken"))
	if broken.series.Len() != 0 || len(broken.ended) != 0 || len(moved) != 2 || strings.Count(logged.String(), "файл отложен") != 2 {
		t.Fatalf("битые файлы: ряд %d, профили %d, отложено %v, журнал:\n%s", broken.series.Len(), len(broken.ended), moved, logged.String())
	}
}

// Конец cgroup ищет горутина housekeep раз в минуту: папки нет — профиль с видом из job.json в
// память и в свод now.
func TestCheckCgroupsEndsProfile(t *testing.T) {
	ctx := t.Context()
	s, _, _ := ioLiveService(t, ctx)
	s.cgroupRoot, s.kindSources.WorkerState = t.TempDir(), t.TempDir()
	unit := "/user.slice/user-1000.slice/user@1000.service/app.slice/worker-j1.service"
	writeIOFile(t, filepath.Join(s.kindSources.WorkerState, "j1", "job.json"), `{"class":"правка"}`)
	writeIOFile(t, filepath.Join(s.cgroupRoot, unit, "cgroup.procs"), "1\n")
	base := time.Now().Add(-time.Minute)
	for i := range 3 {
		s.rec.Detail(iowatch.Step{At: base.Add(time.Duration(i) * time.Second), Cgroups: []iowatch.Cgroup{{Path: unit, WriteBytes: 8 << 20}}})
	}
	run := func() {
		done := make(chan struct{})
		go func() { s.checkCgroups(ctx, time.Now()); close(done) }()
		for {
			select {
			case f := <-s.extra:
				f()
			case <-done:
				for len(s.extra) > 0 {
					(<-s.extra)()
				}
				return
			}
		}
	}
	run()
	if len(s.ended) != 0 || len(s.profiles.Open()) != 1 {
		t.Fatalf("живая cgroup закрыта: %+v", s.ended)
	}
	if err := os.RemoveAll(filepath.Join(s.cgroupRoot, unit)); err != nil {
		t.Fatal(err)
	}
	run()
	if len(s.ended) != 1 || s.ended[0].Kind != "worker:правка" || s.ended[0].WriteB != 24<<20 || len(s.profiles.Open()) != 0 {
		t.Fatalf("профиль: %+v", s.ended)
	}
}

func writeIOFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// Профиль без меры IO (лист без io.stat) — «IO не мерено», а не W 0.
func TestIOProfilesNoIOText(t *testing.T) {
	var b strings.Builder
	writeIOProfiles(&b, []iowatch.Profile{{Kind: "graft:gate", Name: "graft-heavy-1.scope", NoIO: true, DurMS: 78_000, CPUMS: 60_000}})
	if line := b.String(); !strings.Contains(line, "IO не мерено") || strings.Contains(line, "W 0 МБ") {
		t.Fatalf("профиль без IO: %q", line)
	}
}

// Ответ cases службы — потоковый (linesock.Streamer): сводки недели не собираются одним буфером json.Marshal
// (ступень пика памяти демона, rss-growth-1118); ответ остаётся тем же JSON с v и учётом покрытия.
func TestIOSocketCasesStreams(t *testing.T) {
	s, _, _ := ioLiveService(t, t.Context())
	go func() {
		select {
		case action := <-s.extra:
			action()
		case <-time.After(2 * time.Second):
		}
	}()
	answer := s.answer([]byte(`{"v":1,"q":"cases"}`))
	st, ok := answer.(linesock.Streamer)
	if !ok {
		t.Fatalf("ответ cases не потоковый: %T", answer)
	}
	var buf bytes.Buffer
	if err := st.StreamJSON(&buf); err != nil {
		t.Fatal(err)
	}
	var decoded iowatch.Answer
	if err := json.Unmarshal(buf.Bytes(), &decoded); err != nil {
		t.Fatalf("%v: %s", err, buf.Bytes())
	}
	if decoded.V != iowatch.ProtoVersion || decoded.Coverage == nil {
		t.Fatalf("ответ cases: %s", buf.Bytes())
	}
}
