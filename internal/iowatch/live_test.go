package iowatch

import (
	"math"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unsafe"
)

// Шаги сворачиваются в секунду по At (как Window.Seconds): шаг ровно на границе — уже следующая
// секунда; идущая секунда в ряд не попадает. Stall — мс шагов с простоем, WAwait — WMS/WIOS секунды,
// CPUSome — сумма, RunnableMax — наибольшее; Dirty, Writeback, MemAvail и SwapUsed — последние из
// детального прохода.
// Задержка цикла на 2 минуты с простоем: простой размазан по секундам, ни одна не показывает больше секунды.
func TestSeriesLongStallSpreads(t *testing.T) {
	r := NewRecorder(Default())
	series := NewSeries(time.Hour)
	r.Attach(series, nil)
	base := time.Date(2026, 10, 29, 21, 0, 0, 0, time.Local)
	r.Step(Step{At: base})
	end := base.Add(2 * time.Minute)
	r.Step(Step{At: end, IOFullUS: 110_000_000})
	r.Step(Step{At: end.Add(2 * time.Second)})
	rows := series.Rows(base.Add(-time.Second)).Seconds()
	if len(rows) < 120 {
		t.Fatalf("простой за 2 минуты не размазан: %d секунд", len(rows))
	}
	var total int64
	for _, row := range rows {
		if row.StallMS > 1000 {
			t.Fatalf("секунда показывает простой %d мс", row.StallMS)
		}
		total += int64(row.StallMS)
	}
	if total < 119_000 || total > 120_000 {
		t.Fatalf("простой всего %d мс, хотим 120 с", total)
	}
}

// Сон машины в ряд пустыми секундами не ложится: дыра остаётся дырой, значения шага — в секунде At.
func TestSeriesLongGapStaysGap(t *testing.T) {
	r := NewRecorder(Default())
	series := NewSeries(time.Hour)
	r.Attach(series, nil)
	base := time.Date(2026, 10, 29, 21, 0, 0, 0, time.Local)
	r.Step(Step{At: base.Add(100 * time.Millisecond)})
	wake := base.Add(10 * time.Minute)
	r.Step(Step{At: wake, CPUSomeUS: 5000})
	r.Step(Step{At: wake.Add(2 * time.Second)})
	rows := series.Rows(base.Add(-time.Second))
	if n := len(rows); n > 3 {
		t.Fatalf("сон лёг в ряд: %d секунд", n)
	}
}

// Длинный шаг ниже порога простоя: 50 с PSI за 120 с не ложатся в одну секунду, в ней — её доля.
func TestSeriesLongGapKeepsSecondShare(t *testing.T) {
	series := NewSeries(time.Hour)
	at := time.Date(2026, 10, 29, 21, 2, 0, 0, time.Local)
	series.step(&Step{At: at, IOFullUS: 50_000_000, IOSomeUS: 60_000_000, MemFullUS: 12_000_000, CPUSomeUS: 24_000_000}, 0, 2*time.Minute)
	series.step(&Step{At: at.Add(time.Second)}, 0, time.Second) // закрывает секунду
	rows := series.Rows(at.Add(-time.Hour)).Seconds()
	if len(rows) != 1 {
		t.Fatalf("пропуск лёг в ряд: %d секунд", len(rows))
	}
	r := rows[0]
	if r.IOFullMS != 416 || r.MemFullMS != 100 || r.CPUSomeMS != 200 {
		t.Fatalf("доля секунды: %+v", r)
	}
}

func TestSeriesFoldsStepsIntoSeconds(t *testing.T) {
	r := NewRecorder(Default())
	series := NewSeries(time.Hour)
	r.Attach(series, nil)
	base := time.Date(2026, 10, 29, 21, 0, 0, 0, time.Local)
	r.Detail(Step{At: base, Dirty: 30 << 20, Writeback: 2 << 20, MemAvail: 3 << 30, SwapUsed: 1 << 30})
	for i := 1; i <= 10; i++ { // 21:00:00.1 … 21:00:01.0
		s := Step{At: base.Add(time.Duration(i) * 100 * time.Millisecond), IOFullUS: 10_000, WriteBytes: 1 << 20, WIOS: 2, WMS: 10, InFlight: int64(i), FIOS: 1,
			CPUSomeUS: 12_000, Runnable: int64(10 + i%4)}
		if i == 3 || i == 4 {
			s.IOFullUS = 70_000 // шаги с простоем
			s.WIOS, s.WMS = 1, 200
		}
		if i == 9 {
			r.Detail(Step{At: s.At, Dirty: 50 << 20, Writeback: 4 << 20, MemAvail: 1100 << 20, SwapUsed: 15 << 30})
		}
		r.Step(s)
	}
	if series.Len() != 1 { // 21:00:00 закрыл шаг 1.0, 21:00:01 идёт
		t.Fatalf("закрытых секунд %d, ждали 1", series.Len())
	}
	r.Step(Step{At: base.Add(2 * time.Second)})
	got := series.Rows(time.Time{}).Seconds()
	if len(got) != 2 {
		t.Fatalf("секунд %d: %+v", len(got), got)
	}
	first, second := got[0], got[1]
	// 21:00:00: шаги .1–.9 (9 шагов), из них 2 с простоем; WIOS 7·2+2·1 = 16, WMS 7·10+2·200 = 470 → 29 мс.
	if !first.At.Equal(base) || first.IOFullMS != 7*10+2*70 || first.StallMS != 200 || first.WriteB != 9<<20 ||
		first.WAwaitMS != 470/16 || first.InFlightMax != 9 || first.Flushes != 9 || first.Dirty != 50<<20 || first.Writeback != 4<<20 ||
		first.CPUSomeMS != 9*12 || first.RunnableMax != 13 || first.MemAvail != 1100<<20 || first.SwapUsed != 15<<30 {
		t.Fatalf("секунда 0: %+v", first)
	}
	// 21:00:01: шаг ровно на границе (1.0) — эта секунда; шаг 2.0 закрыл её.
	if !second.At.Equal(base.Add(time.Second)) || second.IOFullMS != 10 || second.StallMS != 0 || second.InFlightMax != 10 || second.WAwaitMS != 5 ||
		second.CPUSomeMS != 12 || second.RunnableMax != 12 {
		t.Fatalf("секунда 1: %+v", second)
	}
	if size := unsafe.Sizeof(secondRow{}); size != 112 {
		t.Fatalf("строка ряда %d байт, в доке — 112", size)
	}
}

func TestSeriesStoresVRateMinAndLastWithUnknown(t *testing.T) {
	base := time.Unix(1_800_000_000, 0)
	s := NewSeries(time.Minute)
	first, lower := 45.0, 30.0
	s.step(&Step{At: base.Add(100 * time.Millisecond), VRate: &first}, 0, time.Second)
	s.step(&Step{At: base.Add(500 * time.Millisecond), VRate: &lower}, 0, time.Second)
	s.step(&Step{At: base.Add(time.Second)}, 0, time.Second)
	got := s.Rows(time.Time{}).Seconds()[0]
	if got.VRateMin == nil || *got.VRateMin != 30 || got.VRateLast == nil || *got.VRateLast != 30 {
		t.Fatalf("vrate min/last: %+v", got)
	}
	unknown := NewSeries(time.Minute)
	unknown.step(&Step{At: base}, 0, time.Second)
	unknown.step(&Step{At: base.Add(time.Second)}, 0, time.Second)
	if sec := unknown.Rows(time.Time{}).Seconds()[0]; sec.VRateMin != nil || sec.VRateLast != nil {
		t.Fatalf("без iocost появились данные: %+v", sec)
	}
}

func TestSeriesVRateRoundsHundredths(t *testing.T) {
	for _, value := range []float64{1.15, 0.29} {
		row := rowOf(&MachineSecond{VRateMin: &value, VRateLast: &value})
		want := int32(math.Round(value * 100))
		if row.vrateMin != want || row.vrateLast != want {
			t.Errorf("rowOf(%v) = %d/%d, want %d", value, row.vrateMin, row.vrateLast, want)
		}
		base := time.Unix(1_800_000_000, 0)
		series := NewSeries(time.Minute)
		series.step(&Step{At: base, VRate: &value}, 0, time.Second)
		series.step(&Step{At: base.Add(time.Second)}, 0, time.Second)
		got := series.Rows(time.Time{}).Seconds()[0]
		if got.VRateMin == nil || *got.VRateMin != value || got.VRateLast == nil || *got.VRateLast != value {
			t.Errorf("series step %v: %+v", value, got)
		}
	}
}

// series.jsonl фазы 1 (без CPU и памяти) загружается: новых полей нет — нули.
func TestLoadSeriesOldLineWithoutCPU(t *testing.T) {
	path := filepath.Join(t.TempDir(), "series.jsonl")
	writeFile(t, path, `{"at":"2026-10-29T22:56:30+01:00","io_full_ms":2,"mem_full_ms":2,"wr_b":1048576,"dirty":3145728,"swapin":5349,"majflt":4015}`+"\n")
	seconds, err := LoadSeries(path, time.Time{})
	if err != nil || len(seconds) != 1 || seconds[0].GraftSliceMemKnown {
		t.Fatalf("старая строка: %+v %v", seconds, err)
	}
	s := NewSeries(time.Hour)
	s.Add(seconds[0])
	got := s.Rows(time.Time{}).Seconds()[0]
	if got.SwapIn != 5349 || got.Majflt != 4015 || got.Dirty != 3<<20 || got.CPUSomeMS != 0 || got.RunnableMax != 0 || got.MemAvail != 0 || got.SwapUsed != 0 {
		t.Fatalf("строка в ряду: %+v", got)
	}
}

// Кольцо ряда держит keep: старые секунды вытесняются, Rows(since) режет по времени, Resize
// переносит то, что влезает.
func TestSeriesKeepSinceAndResize(t *testing.T) {
	s := NewSeries(10 * time.Second)
	base := time.Date(2026, 10, 29, 21, 0, 0, 0, time.Local)
	for i := range 30 {
		s.Add(MachineSecond{At: base.Add(time.Duration(i) * time.Second), WriteB: int64(i)})
	}
	s.Add(MachineSecond{At: base}) // старше лежащих — не берётся
	rows := s.Rows(time.Time{}).Seconds()
	if len(rows) != 10 || rows[0].WriteB != 20 || rows[9].WriteB != 29 {
		t.Fatalf("кольцо: %d строк, %+v", len(rows), rows)
	}
	if got := s.Rows(base.Add(25 * time.Second)); len(got) != 5 {
		t.Fatalf("since: %d", len(got))
	}
	small := s.Resize(3 * time.Second)
	if got := small.Rows(time.Time{}).Seconds(); len(got) != 3 || got[0].WriteB != 27 || small.Keep() != 3*time.Second {
		t.Fatalf("resize: %+v", got)
	}
}

// Живое состояние: окна по быстрым шагам, идущий случай, закрытые случаи за 30 и 60 с, писатели
// последнего прохода.
func TestLiveNowWindowsCasesWriters(t *testing.T) {
	cfg := Default()
	r := NewRecorder(cfg)
	live := NewLive()
	r.Attach(nil, live)
	if _, ok := live.Now(); ok {
		t.Fatal("состояние до первого шага")
	}
	base := time.Date(2026, 10, 29, 21, 0, 0, 0, time.Local)
	step := func(i int, idle int64) {
		r.Step(Step{At: base.Add(time.Duration(i) * 100 * time.Millisecond), IOFullUS: idle, WriteBytes: 1 << 20, ReadBytes: 1 << 19, WIOS: 4, WMS: 40, InFlight: int64(i % 7),
			CPUSomeUS: 11_000, Runnable: int64(i % 20), SwapIn: 130, Majflt: 100})
	}
	for i := range 600 { // 60 с
		var idle int64
		switch {
		case i == 100: // случай 100 мс, конец 10.0 с — старше 30 с к концу
			idle = 80_000
		case i >= 400 && i < 403: // случай 300 мс, конец 40.2 с
			idle = 80_000
		case i >= 597: // идущий случай с 59.6 с
			idle = 90_000
		}
		step(i, idle)
	}
	chrome := "/user.slice/user-1000.slice/user@1000.service/app.slice/app-google\\x2dchrome-1234.scope"
	r.Detail(Step{At: base.Add(59 * time.Second), Dirty: 70 << 20, Writeback: 3 << 20, MemAvail: 1100 << 20, SwapUsed: 15 << 30,
		Cgroups: []Cgroup{{Path: "/a.slice/dd.scope", WriteBytes: 50 << 20}, {Path: "/a.slice/b.service", WriteBytes: 2 << 20, SwapIn: 40, Majflt: 30},
			{Path: "/a.slice/r.scope", ReadBytes: 1}, {Path: chrome, SwapIn: 5000, Majflt: 687}}})
	n, ok := live.Now()
	if !ok || !n.At.Equal(base.Add(59900*time.Millisecond)) {
		t.Fatalf("at: %v %v", n.At, ok)
	}
	if n.W1s.Steps != 10 || n.W1s.WriteBps != 10<<20 || n.W1s.ReadBps != 5<<20 || n.W1s.WAwaitMS != 10 || n.W1s.StallMS != 300 ||
		n.W1s.IOFullMS != 270 || n.W1s.InFlightMax != 6 || n.W30s.Steps != 300 || n.W30s.StallMS != 300+300 {
		t.Fatalf("окна: 1с %+v, 30с %+v", n.W1s, n.W30s)
	}
	// 1 с — шаги 590–599: runnable 10…19; 5 с — 550–599, в них 559 и 579 дают 19.
	if n.W1s.CPUSomeMS != 110 || n.W1s.RunnableMax != 19 || n.W1s.Majflt != 1000 || n.W1s.SwapIn != 1300 ||
		n.W5s.CPUSomeMS != 550 || n.W5s.RunnableMax != 19 || n.W30s.CPUSomeMS != 3300 || n.W30s.Majflt != 30_000 {
		t.Fatalf("CPU и вытеснение в окнах: 1с %+v, 5с %+v, 30с %+v", n.W1s, n.W5s, n.W30s)
	}
	if n.NProc < 1 || n.MemAvailable != 1100<<20 || n.SwapUsed != 15<<30 {
		t.Fatalf("машина: nproc %d, avail %d, swap %d", n.NProc, n.MemAvailable, n.SwapUsed)
	}
	if len(n.Swappers) != 2 || n.Swappers[0].Name != "google\\x2dchrome" || n.Swappers[0].SwapInPS != 5000 || n.Swappers[0].MajfltPS != 687 ||
		n.Swappers[1].Name != "b.service" || n.Swappers[1].MajfltPS != 30 {
		t.Fatalf("жертвы вытеснения: %+v", n.Swappers)
	}
	if !n.Open.Open || n.Open.MS != 300 {
		t.Fatalf("идущий случай: %+v", n.Open)
	}
	c := n.Cases
	if c.From100ms30s != 1 || c.From200ms30s != 1 || c.From100ms60s != 2 || c.From200ms60s != 1 || c.LastEnd == nil || !c.LastEnd.Equal(base.Add(40200*time.Millisecond)) {
		t.Fatalf("случаи: %+v", c)
	}
	if n.Dirty != 70<<20 || len(n.Writers) != 2 || n.Writers[0].Name != "dd.scope" || n.Writers[0].WriteBps != 50<<20 || n.Writers[1].Name != "b.service" {
		t.Fatalf("писатели: %+v", n.Writers)
	}
}

func TestCheckRequestVersionQueryAndSince(t *testing.T) {
	if _, err := CheckRequest(Request{V: 2, Q: QueryNow}); err == nil || !strings.Contains(err.Error(), "версия") {
		t.Errorf("другая версия: %v", err)
	}
	if _, err := CheckRequest(Request{V: 1, Q: "что-то"}); err == nil {
		t.Error("неизвестный запрос без ошибки")
	}
	if _, err := CheckRequest(Request{V: 1, Q: QuerySeries, Since: "1h"}); err == nil {
		t.Error("since не RFC3339 без ошибки")
	}
}
