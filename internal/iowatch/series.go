package iowatch

import (
	"math"
	"time"
)

// MachineSecond — секунда машины из быстрых шагов: простой и байты — сумма, очередь и готовые к
// работе — пик, ожидание записи — среднее за секунду (WMS/WIOS), Stall — мс шагов с простоем
// (Stalled); Dirty, Writeback, MemAvail, SwapUsed и GraftSliceMem — последние из детального прохода.
type MachineSecond struct {
	At                 time.Time `json:"at"`
	VRateMin           *float64  `json:"vrate_min,omitempty"`
	VRateLast          *float64  `json:"vrate_last,omitempty"`
	IOFullMS           int64     `json:"io_full_ms,omitempty"`
	IOSomeMS           int64     `json:"io_some_ms,omitempty"`
	MemFullMS          int64     `json:"mem_full_ms,omitempty"`
	CPUSomeMS          int64     `json:"cpu_some_ms,omitempty"`
	RunnableMax        int64     `json:"runnable_max,omitempty"`
	StallMS            int64     `json:"stall_ms,omitempty"`
	ReadB              int64     `json:"rd_b,omitempty"`
	WriteB             int64     `json:"wr_b,omitempty"`
	WAwaitMS           int64     `json:"w_await_ms,omitempty"`
	InFlightMax        int64     `json:"inflight_max,omitempty"`
	Flushes            int64     `json:"flushes,omitempty"`
	Dirty              int64     `json:"dirty,omitempty"`
	Writeback          int64     `json:"writeback,omitempty"`
	SwapIn             int64     `json:"swapin,omitempty"`
	SwapOut            *int64    `json:"swapout,omitempty"` // nil в старых рядах, где pswpout не сохранялся
	Majflt             int64     `json:"majflt,omitempty"`
	MemAvail           int64     `json:"mem_avail,omitempty"`       // байт
	SwapUsed           int64     `json:"swap_used,omitempty"`       // байт
	GraftSliceMem      int64     `json:"graft_slice_mem,omitempty"` // байт
	BtrfsCommitCurMS   int64     `json:"btrfs_commit_cur_ms,omitempty"`
	BtrfsCommits       int64     `json:"btrfs_commits,omitempty"`
	BtrfsCommitLastMS  int64     `json:"btrfs_commit_last_ms,omitempty"`
	GraftSliceMemKnown bool      `json:"-"`
}

// secondRow — секунда ряда в памяти: 112 байт с выравниванием (байты диска — int64, остальное — int32,
// Dirty, Writeback, MemAvail, SwapUsed и graftSliceMem — КиБ).
type secondRow struct {
	at, readB, writeB                                             int64 // at — unix-секунды
	vrateMin, vrateLast                                           int32 // сотые доли процента; -1 — нет данных
	ioFull, ioSome, memFull, stall, wAwait, inflight              int32
	flushes, swapIn, swapOut, majflt, dirtyKiB, writebackKiB      int32
	cpuSome, runnable, memAvailKiB, swapUsedKiB, graftSliceMemKiB int32
	btrfsCommitCurMS, btrfsCommits, btrfsCommitLastMS             int32
}

// i32 — значение в int32 с насыщением: ряд не врёт знаком на редком выбросе.
func i32(v int64) int32 { return int32(max(math.MinInt32, min(math.MaxInt32, v))) }

func (r *secondRow) second() MachineSecond {
	known := r.graftSliceMemKiB >= 0
	graftBytes := int64(0)
	if known {
		graftBytes = int64(r.graftSliceMemKiB) << 10
	}
	sec := MachineSecond{At: time.Unix(r.at, 0), IOFullMS: int64(r.ioFull), IOSomeMS: int64(r.ioSome), MemFullMS: int64(r.memFull),
		StallMS: int64(r.stall), ReadB: r.readB, WriteB: r.writeB, WAwaitMS: int64(r.wAwait), InFlightMax: int64(r.inflight),
		Flushes: int64(r.flushes), Dirty: int64(r.dirtyKiB) << 10, Writeback: int64(r.writebackKiB) << 10,
		BtrfsCommitCurMS: int64(r.btrfsCommitCurMS), BtrfsCommits: int64(r.btrfsCommits), BtrfsCommitLastMS: int64(r.btrfsCommitLastMS),
		SwapIn: int64(r.swapIn), Majflt: int64(r.majflt), CPUSomeMS: int64(r.cpuSome), RunnableMax: int64(r.runnable),
		MemAvail: int64(r.memAvailKiB) << 10, SwapUsed: int64(r.swapUsedKiB) << 10, GraftSliceMem: graftBytes, GraftSliceMemKnown: known}
	if r.swapOut >= 0 {
		sec.SwapOut = new(int64(r.swapOut))
	}
	if r.vrateMin >= 0 {
		v := float64(r.vrateMin) / 100
		sec.VRateMin = &v
	}
	if r.vrateLast >= 0 {
		v := float64(r.vrateLast) / 100
		sec.VRateLast = &v
	}
	return sec
}

func rowOf(s *MachineSecond) secondRow {
	graftMem := int32(-1)
	if s.GraftSliceMemKnown || s.GraftSliceMem != 0 {
		graftMem = i32(s.GraftSliceMem >> 10)
	}
	row := secondRow{at: s.At.Unix(), readB: s.ReadB, writeB: s.WriteB, ioFull: i32(s.IOFullMS), ioSome: i32(s.IOSomeMS),
		memFull: i32(s.MemFullMS), stall: i32(s.StallMS), wAwait: i32(s.WAwaitMS), inflight: i32(s.InFlightMax),
		flushes: i32(s.Flushes), swapIn: i32(s.SwapIn), swapOut: -1, majflt: i32(s.Majflt), dirtyKiB: i32(s.Dirty >> 10),
		writebackKiB: i32(s.Writeback >> 10), cpuSome: i32(s.CPUSomeMS), runnable: i32(s.RunnableMax),
		memAvailKiB: i32(s.MemAvail >> 10), swapUsedKiB: i32(s.SwapUsed >> 10), graftSliceMemKiB: graftMem,
		btrfsCommitCurMS: i32(s.BtrfsCommitCurMS), btrfsCommits: i32(s.BtrfsCommits), btrfsCommitLastMS: i32(s.BtrfsCommitLastMS),
		vrateMin: -1, vrateLast: -1}
	if s.SwapOut != nil {
		row.swapOut = i32(*s.SwapOut)
	}
	if s.VRateMin != nil {
		row.vrateMin = i32(int64(math.Round(*s.VRateMin * 100)))
	}
	if s.VRateLast != nil {
		row.vrateLast = i32(int64(math.Round(*s.VRateLast * 100)))
	}
	return row
}

// secondAcc — идущая секунда: суммы быстрых шагов в их единицах.
type secondAcc struct {
	at                                                        int64 // unix-секунды; 0 — секунды нет
	ioFull, ioSome, memFull, cpuSome, stall                   int64 // мкс
	rd, wr, wms, wios, inflight, flush, swap, swapOut, majflt int64
	runnable                                                  int64 // пик
	vrateMin, vrateLast                                       int32 // сотые доли процента; -1 — нет данных
	btrfsCommitCurMS, btrfsCommits, btrfsCommitLastMS         int32
}

// detailLast — последние значения детального прохода: идут в секунды, закрытые после него. Байты.
type detailLast struct {
	dirty, writeback, memAvail, swapUsed, graftSliceMem int64
	graftSliceMemKnown                                  bool
}

// Series — посекундный ряд машины за keep: кольцо строк, свёрнутых из быстрых шагов. Принадлежит
// горутине замера; живёт дольше одного цикла (служба передаёт его новому Recorder).
type Series struct {
	rows        []secondRow
	head, count int
	keep        time.Duration
	cur         secondAcc
	last        detailLast
}

// NewSeries — ряд на keep секунд; память под кольцо выделяется сразу.
func NewSeries(keep time.Duration) *Series {
	return &Series{rows: make([]secondRow, max(1, int(keep/time.Second))), keep: keep}
}

// seriesSpreadMax — шаг длиннее этого и без простоя — пропуск, а не задержка цикла: в ряд пустыми секундами он не
// ложится, дыра остаётся дырой, в секунду At идёт только её доля PSI. Шаг с простоем размазывается при любой длине:
// секунда не показывает простой больше себя.
const seriesSpreadMax = time.Minute

// step распределяет интервальные значения длинного шага по пересекаемым секундам; короткие шаги
// сохраняют привязку к At. Моментальные значения и счётчики остаются в секунде At.
func (s *Series) step(st *Step, stallUS int64, interval time.Duration) {
	if interval > time.Second && (stallUS > 0 || interval <= seriesSpreadMax) {
		from, to := st.At.Add(-interval), st.At
		duration := to.Sub(from)
		elapsed := time.Duration(0)
		for cur := from; cur.Before(to); {
			end := time.Unix(cur.Unix()+1, 0)
			if end.After(to) {
				end = to
			}
			part := end.Sub(cur)
			c := s.acc(cur.Unix())
			share := func(v int64) int64 {
				before := int64(float64(v) * float64(elapsed) / float64(duration))
				after := int64(float64(v) * float64(elapsed+part) / float64(duration))
				return after - before
			}
			c.ioFull += share(st.IOFullUS)
			c.ioSome += share(st.IOSomeUS)
			c.memFull += share(st.MemFullUS)
			c.cpuSome += share(st.CPUSomeUS)
			c.stall += share(stallUS)
			elapsed += part
			cur = end
		}
	} else {
		c := s.acc(st.At.Unix())
		share := func(v int64) int64 {
			if interval <= time.Second {
				return v
			}
			return int64(float64(v) * float64(time.Second) / float64(interval))
		}
		c.ioFull += share(st.IOFullUS)
		c.ioSome += share(st.IOSomeUS)
		c.memFull += share(st.MemFullUS)
		c.cpuSome += share(st.CPUSomeUS)
		c.stall += stallUS
	}
	c := s.acc(st.At.Unix())
	if st.VRate != nil {
		value := i32(int64(math.Round(*st.VRate * 100)))
		if c.vrateMin < 0 || value < c.vrateMin {
			c.vrateMin = value
		}
		c.vrateLast = value
	}
	c.runnable = max(c.runnable, st.Runnable)
	c.rd += st.ReadBytes
	c.wr += st.WriteBytes
	c.wms += st.WMS
	c.wios += st.WIOS
	c.inflight = max(c.inflight, st.InFlight)
	c.flush += st.FIOS
	c.swap += st.SwapIn
	c.swapOut += st.SwapOut
	c.majflt += st.Majflt
	c.btrfsCommitCurMS = max(c.btrfsCommitCurMS, i32(st.BtrfsCommitCurMS))
	c.btrfsCommits = i32(int64(c.btrfsCommits) + st.BtrfsCommits)
	c.btrfsCommitLastMS = max(c.btrfsCommitLastMS, i32(st.BtrfsCommitLastMS))
}

// acc выбирает секунду накопления, закрывая предыдущую при переходе.
func (s *Series) acc(sec int64) *secondAcc {
	if s.cur.at != 0 && sec != s.cur.at {
		s.flush()
	}
	if s.cur.at == 0 {
		s.cur.vrateMin, s.cur.vrateLast = -1, -1
	}
	s.cur.at = sec
	return &s.cur
}

// detail — Dirty, Writeback, MemAvail и SwapUsed детального прохода: идут в секунды, закрытые после него.
func (s *Series) detail(st *Step) {
	s.last = detailLast{dirty: st.Dirty, writeback: st.Writeback, memAvail: st.MemAvail, swapUsed: st.SwapUsed,
		graftSliceMem: st.GraftSliceMem, graftSliceMemKnown: st.GraftSliceMemKnown}
}

// flush — идущая секунда в кольцо.
func (s *Series) flush() {
	c, d := &s.cur, &s.last
	s.push(secondRow{at: c.at, readB: c.rd, writeB: c.wr, vrateMin: c.vrateMin, vrateLast: c.vrateLast, ioFull: i32(c.ioFull / 1000), ioSome: i32(c.ioSome / 1000),
		memFull: i32(c.memFull / 1000), stall: i32(c.stall / 1000), wAwait: i32(AwaitMS(c.wms, c.wios)), inflight: i32(c.inflight),
		flushes: i32(c.flush), swapIn: i32(c.swap), swapOut: i32(c.swapOut), majflt: i32(c.majflt), dirtyKiB: i32(d.dirty >> 10), writebackKiB: i32(d.writeback >> 10),
		cpuSome: i32(c.cpuSome / 1000), runnable: i32(c.runnable), memAvailKiB: i32(d.memAvail >> 10), swapUsedKiB: i32(d.swapUsed >> 10), graftSliceMemKiB: rowGraftMemKiB(d),
		btrfsCommitCurMS: c.btrfsCommitCurMS, btrfsCommits: c.btrfsCommits, btrfsCommitLastMS: c.btrfsCommitLastMS})
	s.cur = secondAcc{}
}

func rowGraftMemKiB(d *detailLast) int32 {
	if !d.graftSliceMemKnown {
		return -1
	}
	return i32(d.graftSliceMem >> 10)
}

// push кладёт строку и вытесняет строки старше keep от неё.
func (s *Series) push(row secondRow) {
	// При откате часов строка не попадёт в ряд; шаги потеряны, пока время не обгонит последнюю строку.
	// Порядок нужен бинарному поиску в Rows и VisitSince.
	if s.count > 0 && row.at <= s.rows[(s.head+s.count-1)%len(s.rows)].at {
		return
	}
	if s.count == len(s.rows) {
		s.head = (s.head + 1) % len(s.rows)
		s.count--
	}
	s.rows[(s.head+s.count)%len(s.rows)] = row
	s.count++
	cutoff := row.at - int64(s.keep/time.Second)
	for s.count > 0 && s.rows[s.head].at < cutoff {
		s.head = (s.head + 1) % len(s.rows)
		s.count--
	}
}

// Add — секунда из файла копии (при старте службы), по порядку времени; старше уже лежащих — не берётся.
func (s *Series) Add(sec MachineSecond) {
	row := rowOf(&sec)
	s.push(row)
}

// Len — сколько закрытых секунд в ряду.
func (s *Series) Len() int { return s.count }

// LastAt returns the timestamp of the newest closed second.
func (s *Series) LastAt() (time.Time, bool) {
	if s.count == 0 {
		return time.Time{}, false
	}
	return time.Unix(s.rows[(s.head+s.count-1)%len(s.rows)].at, 0), true
}

// VisitSince calls visit for each closed second at or after since in chronological order, without allocating.
func (s *Series) VisitSince(since time.Time, visit func(MachineSecond)) {
	from := since.Unix()
	if since.IsZero() {
		from = math.MinInt64
	}
	lo, hi := 0, s.count
	for lo < hi {
		mid := lo + (hi-lo)/2
		if s.rows[(s.head+mid)%len(s.rows)].at < from {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	for i := lo; i < s.count; i++ {
		row := s.rows[(s.head+i)%len(s.rows)]
		visit((&row).second())
	}
}

// Rows — закрытые секунды с At не раньше since: копия строк (дешёвая, для горутины замера),
// развернуть — SeriesRows.Seconds в своей горутине.
func (s *Series) Rows(since time.Time) SeriesRows {
	from := since.Unix()
	if since.IsZero() {
		from = math.MinInt64
	}
	lo, hi := 0, s.count
	for lo < hi {
		mid := lo + (hi-lo)/2
		if s.rows[(s.head+mid)%len(s.rows)].at < from {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	out := make(SeriesRows, s.count-lo)
	start := (s.head + lo) % len(s.rows)
	first := min(len(out), len(s.rows)-start)
	copy(out, s.rows[start:start+first])
	copy(out[first:], s.rows[:len(out)-first])
	return out
}

// Resize — ряд на новый keep с сохранением строк, которые в него влезают.
func (s *Series) Resize(keep time.Duration) *Series {
	next := NewSeries(keep)
	for _, row := range s.Rows(time.Time{}) {
		next.push(row)
	}
	next.cur, next.last = s.cur, s.last
	return next
}

// SeriesRows — копия строк ряда.
type SeriesRows []secondRow

// Seconds — строки в секунды для ответа и файла.
func (rows SeriesRows) Seconds() []MachineSecond {
	out := make([]MachineSecond, len(rows))
	for i := range rows {
		out[i] = rows[i].second()
	}
	return out
}

// FileRows converts copied series rows directly to the shared JSON format without an intermediate seconds slice.
func (rows SeriesRows) FileRows() []MachineSecondFileRow {
	out := make([]MachineSecondFileRow, len(rows))
	for i := range rows {
		out[i] = MachineSecondFileRowOf(rows[i].second())
	}
	return out
}

// Keep — срок ряда.
func (s *Series) Keep() time.Duration { return s.keep }
