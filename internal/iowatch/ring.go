package iowatch

import "time"

// Ring — кольцевой буфер записей за последние window. Ёмкость считается от шагов, так что при
// штатном темпе вытеснение идёт по времени; при переполнении уходит самая старая запись.
type Ring struct {
	records      []Record
	head, count  int
	window       time.Duration
	retainedFrom time.Time // левая граница с учётом вытеснений по времени и по ёмкости
}

// NewRing — буфер на cfg.Ring: быстрые шаги и детальные записи с запасом на неровный тикер.
func NewRing(cfg Config) *Ring {
	window := cfg.Ring.D()
	capacity := int(window/cfg.Step.D()+window/cfg.Detail.D())*11/10 + 16
	return &Ring{records: make([]Record, capacity), window: window}
}

// Add кладёт запись и вытесняет записи старше window от неё.
func (r *Ring) Add(rec Record) {
	// Новое кольцо не покрывает время до первого замера, даже если
	// с перезапуска ещё не прошёл срок хранения.
	if r.retainedFrom.IsZero() {
		r.retainedFrom = rec.At
	}
	if r.count == len(r.records) {
		if lost := r.records[r.head].At; !lost.Before(r.retainedFrom) {
			r.retainedFrom = lost.Add(time.Nanosecond)
		}
		r.head = (r.head + 1) % len(r.records)
		r.count--
	}
	r.records[(r.head+r.count)%len(r.records)] = rec
	r.count++
	cutoff := rec.At.Add(-r.window)
	// Запоздалый детальный замер не возвращает уже вытесненные секунды.
	if cutoff.After(r.retainedFrom) {
		r.retainedFrom = cutoff
	}
	for r.count > 0 && r.records[r.head].At.Before(cutoff) {
		r.records[r.head] = Record{} // не держать срезы процессов вытесненной записи
		r.head = (r.head + 1) % len(r.records)
		r.count--
	}
}

// Records — копия записей по порядку добавления.
func (r *Ring) Records() []Record {
	out := make([]Record, r.count)
	for i := range out {
		out[i] = r.records[(r.head+i)%len(r.records)]
	}
	return out
}

// Details — детальные записи буфера с временем в (from, to].
func (r *Ring) Details(from, to time.Time) []Step {
	var out []Step
	for i := range r.count {
		rec := &r.records[(r.head+i)%len(r.records)]
		if rec.Kind == KindDetail && rec.At.After(from) && !rec.At.After(to) {
			out = append(out, rec.Step)
		}
	}
	return out
}

// DetailAtOrBefore — последняя детальная запись на границе или до неё.
func (r *Ring) DetailAtOrBefore(at time.Time) (Step, bool) {
	var found Step
	ok := false
	for i := range r.count {
		rec := &r.records[(r.head+i)%len(r.records)]
		if rec.Kind == KindDetail && !rec.At.After(at) && (!ok || rec.At.After(found.At)) {
			found, ok = rec.Step, true
		}
	}
	return found, ok
}

// DetailInterval — длительность детальной записи at по соседней предыдущей записи в кольце.
// Для первой записи наблюдения используется fallback.
func (r *Ring) DetailInterval(at time.Time, fallback time.Duration) time.Duration {
	var previous time.Time
	for i := range r.count {
		rec := &r.records[(r.head+i)%len(r.records)]
		if rec.Kind != KindDetail {
			continue
		}
		if rec.At.Equal(at) && rec.detailInterval > 0 {
			return rec.detailInterval
		}
		if rec.At.Before(at) && rec.At.After(previous) {
			previous = rec.At
		}
	}
	if !previous.IsZero() && at.After(previous) {
		return at.Sub(previous)
	}
	return fallback
}

// DeviceWrite — запись устройства по быстрым шагам с временем в (from, to].
func (r *Ring) DeviceWrite(from, to time.Time) int64 {
	var sum int64
	for i := range r.count {
		rec := &r.records[(r.head+i)%len(r.records)]
		if rec.Kind == KindStep && rec.At.After(from) && !rec.At.After(to) {
			sum += rec.WriteBytes
		}
	}
	return sum
}

// VRateMin returns the minimum known cost.vrate from fast steps in [from, to).
func (r *Ring) VRateMin(from, to time.Time) *float64 {
	var minRate *float64
	for i := range r.count {
		rec := &r.records[(r.head+i)%len(r.records)]
		if rec.Kind != KindStep || rec.At.Before(from) || !rec.At.Before(to) || rec.VRate == nil {
			continue
		}
		if minRate == nil || *rec.VRate < *minRate {
			v := *rec.VRate
			minRate = &v
		}
	}
	return minRate
}

// Len — сколько записей в буфере.
func (r *Ring) Len() int { return r.count }
