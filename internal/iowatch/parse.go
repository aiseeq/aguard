package iowatch

import (
	"bytes"
	"errors"
	"fmt"
	"io"

	"github.com/aiseeq/aguard/internal/meminfo"
	"github.com/aiseeq/akit/v2/pressure"
	"math"
	"os"
	"path/filepath"
	"strconv"
)

// Разборщики файлов /proc и cgroup — без копий строк: замер идёт 10 раз в секунду.

// nextLine отрезает первую строку data.
func nextLine(data []byte) (line, rest []byte) {
	if before, after, ok := bytes.Cut(data, []byte{'\n'}); ok {
		return before, after
	}
	return data, nil
}

// nextField отрезает первое поле строки, разделители — пробелы и табуляции.
func nextField(line []byte) (field, rest []byte) {
	start := 0
	for start < len(line) && (line[start] == ' ' || line[start] == '\t') {
		start++
	}
	end := start
	for end < len(line) && line[end] != ' ' && line[end] != '\t' {
		end++
	}
	return line[start:end], line[end:]
}

func parseIntBytes(value []byte) (int64, error) {
	n, err := parseUintBytes(value)
	if err != nil {
		return 0, err
	}
	if n > math.MaxInt64 {
		return 0, fmt.Errorf("число %q не помещается в int64", value)
	}
	return int64(n), nil
}

func parseUintBytes(value []byte) (uint64, error) {
	if len(value) == 0 || len(value) > 20 {
		return 0, fmt.Errorf("неверное число %q", value)
	}
	var n uint64
	for _, digit := range value {
		if digit < '0' || digit > '9' {
			return 0, fmt.Errorf("неверное число %q", value)
		}
		next := n*10 + uint64(digit-'0')
		if next < n {
			return 0, fmt.Errorf("число %q не помещается в uint64", value)
		}
		n = next
	}
	return n, nil
}

// delta — прирост счётчика; сброшенный счётчик (новое меньше старого) даёт 0.
func delta(cur, prev int64) int64 {
	if cur < prev {
		return 0
	}
	return cur - prev
}

// parsePressureTotals — total строк some и full файла PSI (/proc/pressure/*, cgroup *.pressure), мкс.
// Строки full может не быть (/proc/pressure/cpu до 5.13) — тогда full 0; без total в some — ошибка.
func parsePressureTotals(data []byte) (some, full int64, err error) {
	seenSome := false
	pressure.ScanPSI(data, func(record pressure.ProcRecord) {
		if err != nil || !record.HasValue || !bytes.Equal(record.Key, []byte("total")) {
			return
		}
		isSome, isFull := bytes.Equal(record.Kind, []byte("some")), bytes.Equal(record.Kind, []byte("full"))
		if !isSome && !isFull {
			return
		}
		if record.State != pressure.Valid || !record.IntOK {
			err = fmt.Errorf("%s total: неверное число %q", record.Kind, record.Raw)
			return
		}
		if isSome {
			some, seenSome = record.Int, true
		} else {
			full = record.Int
		}
	})
	if err != nil {
		return 0, 0, err
	}
	if !seenSome {
		return 0, 0, errors.New("нет строки some с total")
	}
	return some, full, nil
}

// BenchPressureTotals разбирает PSI тем же парсером, что использует iowatch.
func BenchPressureTotals(data []byte) (some, full int64, err error) {
	return parsePressureTotals(data)
}

// parseLoadavgRunnable — готовые к работе сущности планировщика из /proc/loadavg: четвёртое поле
// «выполняются/всего» до косой черты без читающего потока, которого ядро считает тоже (`8/5201` → 7):
// тот же смысл, что у Runnable в akit/pressure (procs_running − 1).
func parseLoadavgRunnable(data []byte) (int64, error) {
	var n int64
	seen := false
	var err error
	pressure.ScanLoadAvg(data, func(record pressure.ProcRecord) {
		if err != nil || !bytes.Equal(record.Key, []byte("running")) {
			return
		}
		if record.State != pressure.Valid || !record.IntOK {
			err = fmt.Errorf("loadavg выполняются: неверное число %q", record.Raw)
			return
		}
		n, seen = record.Int, true
	})
	if err != nil {
		return 0, err
	}
	if !seen {
		return 0, fmt.Errorf("loadavg: нет поля выполняются/всего в %.60q", data)
	}
	if n < 1 {
		return 0, fmt.Errorf("loadavg: выполняются %d — нет даже читающего потока", n)
	}
	return n - 1, nil
}

// parseVMStat — pswpin, pswpout, pgmajfault из /proc/vmstat.
func parseVMStat(data []byte) (in, out, maj int64, err error) {
	var badKey, badRaw []byte
	pressure.ScanVMStat(data, func(record pressure.ProcRecord) {
		var dst *int64
		switch {
		case bytes.Equal(record.Key, []byte("pswpin")):
			dst = &in
		case bytes.Equal(record.Key, []byte("pswpout")):
			dst = &out
		case bytes.Equal(record.Key, []byte("pgmajfault")):
			dst = &maj
		default:
			return
		}
		if record.State != pressure.Valid || !record.IntOK {
			if badKey == nil {
				badKey, badRaw = record.Key, record.Raw
			}
			return
		}
		*dst = record.Int
	})
	if badKey != nil {
		return 0, 0, 0, fmt.Errorf("vmstat %s: неверное число %q", badKey, badRaw)
	}
	return in, out, maj, nil
}

// diskCounters — накопительные счётчики строки /proc/diskstats.
type diskCounters struct{ readBytes, writeBytes, rios, rms, wios, wms, inflight, busyMS, weighted, dios, dms, fios, fms int64 }

// Номера полей строки diskstats после major, minor и имени (Documentation/admin-guide/iostats.rst).
const (
	diskReadOps = iota
	_
	diskReadSectors
	diskReadMS
	diskWriteOps
	_
	diskWriteSectors
	diskWriteMS
	diskInFlight
	diskBusyMS
	diskWeightedMS
	diskDiscardOps
	_
	_
	diskDiscardMS
	diskFlushOps
	diskFlushMS
	diskFields
)

// parseDiskstats — счётчики устройства dev; старые ядра без discard и flush дают там нули.
func parseDiskstats(data []byte, dev string) (diskCounters, error) {
	for len(data) > 0 {
		var line []byte
		line, data = nextLine(data)
		_, rest := nextField(line)
		_, rest = nextField(rest)
		name, rest := nextField(rest)
		if string(name) != dev {
			continue
		}
		var v [diskFields]int64
		for i := range v {
			var field []byte
			if field, rest = nextField(rest); len(field) == 0 {
				break
			}
			n, err := parseIntBytes(field)
			if err != nil {
				return diskCounters{}, fmt.Errorf("diskstats %s поле %d: %w", dev, i+4, err)
			}
			v[i] = n
		}
		return diskCounters{
			readBytes: v[diskReadSectors] * 512, writeBytes: v[diskWriteSectors] * 512,
			rios: v[diskReadOps], rms: v[diskReadMS], wios: v[diskWriteOps], wms: v[diskWriteMS],
			inflight: v[diskInFlight], busyMS: v[diskBusyMS], weighted: v[diskWeightedMS],
			dios: v[diskDiscardOps], dms: v[diskDiscardMS], fios: v[diskFlushOps], fms: v[diskFlushMS],
		}, nil
	}
	return diskCounters{}, fmt.Errorf("%w: %s нет в diskstats", ErrNoDevice, dev)
}

// BenchDiskBytes возвращает сумму чтения и записи устройства из diskstats.
func BenchDiskBytes(data []byte, dev string) (int64, error) {
	c, err := parseDiskstats(data, dev)
	return c.readBytes + c.writeBytes, err
}

// Поля io.stat, которые берём: байты и операции чтения и записи.
const (
	ioReadBytes = iota
	ioWriteBytes
	ioReadOps
	ioWriteOps
	ioFields
)

// parseIOStat раскладывает io.stat по устройствам devices (major:minor); строки других устройств
// пропускаются, отсутствующее устройство даёт нули.
func parseIOStat(data []byte, devices []string, dst [][ioFields]int64) error {
	clear(dst)
	for len(data) > 0 {
		var line []byte
		line, data = nextLine(data)
		id, rest := nextField(line)
		index := -1
		for i, device := range devices {
			if string(id) == device {
				index = i
				break
			}
		}
		if index < 0 {
			continue
		}
		for len(rest) > 0 {
			var field []byte
			field, rest = nextField(rest)
			key, value, ok := bytes.Cut(field, []byte{'='})
			if !ok {
				continue
			}
			var slot int
			switch {
			case bytes.Equal(key, []byte("rbytes")):
				slot = ioReadBytes
			case bytes.Equal(key, []byte("wbytes")):
				slot = ioWriteBytes
			case bytes.Equal(key, []byte("rios")):
				slot = ioReadOps
			case bytes.Equal(key, []byte("wios")):
				slot = ioWriteOps
			default:
				continue
			}
			n, err := parseIntBytes(value)
			if err != nil {
				return fmt.Errorf("io.stat %s %s: %w", id, key, err)
			}
			dst[index][slot] = n
		}
	}
	return nil
}

// parseIOStatVRate reads cost.vrate from a selected device row. Missing iocost data is unknown, not zero.
func parseIOStatVRate(data []byte, device string) (float64, bool, error) {
	for len(data) > 0 {
		line, rest := nextLine(data)
		data = rest
		id, fields := nextField(line)
		if string(id) != device {
			continue
		}
		for len(fields) > 0 {
			field, rest := nextField(fields)
			fields = rest
			key, value, ok := bytes.Cut(field, []byte{'='})
			if !ok || !bytes.Equal(key, []byte("cost.vrate")) {
				continue
			}
			n, err := strconv.ParseFloat(string(value), 64)
			if err != nil || math.IsNaN(n) || math.IsInf(n, 0) || n < 0 {
				return 0, false, fmt.Errorf("io.stat %s cost.vrate: неверное число %q", device, value)
			}
			return n, true, nil
		}
	}
	return 0, false, nil
}

// BenchIOStatBytes возвращает максимальные счётчики чтения и записи stacked devices.
func BenchIOStatBytes(data []byte, devices []string) (read, write int64, err error) {
	if len(devices) == 0 {
		return 0, 0, errors.New("пустой список устройств io.stat")
	}
	counters := make([][ioFields]int64, len(devices))
	if err := parseIOStat(data, devices, counters); err != nil {
		return 0, 0, err
	}
	for _, c := range counters {
		read = max(read, c[ioReadBytes])
		write = max(write, c[ioWriteBytes])
	}
	return read, write, nil
}

// ParseIOStatMax — rbytes и wbytes io.stat как максимум по устройствам: dm и диск под ним видят одну и ту же
// запись, сумма посчитала бы её дважды (как maxDelta).
func ParseIOStatMax(data []byte) (read, write int64, err error) {
	var devices []string
	for rest := data; len(rest) > 0; {
		line, next := nextLine(rest)
		rest = next
		id, _ := nextField(line)
		if len(id) != 0 {
			devices = append(devices, string(id))
		}
	}
	if len(devices) == 0 {
		return 0, 0, nil
	}
	return BenchIOStatBytes(data, devices)
}

// parseProcIO — счётчики I/O из одного чтения /proc/<pid>/io.
//
// Запись — write_bytes минус cancelled_write_bytes: грязные страницы, отброшенные усечением или
// удалением файла до сброса, на диск не попали.
func parseProcIO(data []byte) (rchar, wchar, readBytes, writeBytes int64, err error) {
	var cancelled int64
	for len(data) > 0 {
		var line []byte
		line, data = nextLine(data)
		key, value, ok := bytes.Cut(line, []byte{':'})
		if !ok {
			continue
		}
		var dst *int64
		switch {
		case bytes.Equal(key, []byte("rchar")):
			dst = &rchar
		case bytes.Equal(key, []byte("wchar")):
			dst = &wchar
		case bytes.Equal(key, []byte("read_bytes")):
			dst = &readBytes
		case bytes.Equal(key, []byte("write_bytes")):
			dst = &writeBytes
		case bytes.Equal(key, []byte("cancelled_write_bytes")):
			dst = &cancelled
		default:
			continue
		}
		if *dst, err = parseIntBytes(bytes.TrimSpace(value)); err != nil {
			return 0, 0, 0, 0, fmt.Errorf("io процесса %s: %w", key, err)
		}
	}
	return rchar, wchar, readBytes, max(0, writeBytes-cancelled), nil
}

// SelfReadBytes — read_bytes своего процесса: сколько он прочитал с диска мимо кэша.
func SelfReadBytes(procRoot string) (int64, error) {
	data, err := os.ReadFile(filepath.Join(procRoot, "self", "io"))
	if err != nil {
		return 0, fmt.Errorf("io своего процесса: %w", err)
	}
	if !bytes.Contains(data, []byte("read_bytes:")) { // ядро без учёта IO: ноль соврал бы
		return 0, fmt.Errorf("%s/self/io: нет read_bytes", procRoot)
	}
	_, _, read, _, err := parseProcIO(data)
	return read, err
}

// procStat — нужные поля /proc/<pid>/stat.
type procStat struct {
	comm        []byte // ссылается на буфер чтения
	ppid        int
	start       uint64
	maj         int64
	flags       uint64
	userTicks   int64
	systemTicks int64
}

// Номера полей stat после «pid (comm)»: state — 0.
const (
	statPPID        = 1
	statFlags       = 6
	statMajflt      = 9
	statUserTicks   = 11
	statSystemTicks = 12
	statStartTime   = 19
)

// parseProcStat разбирает /proc/<pid>/stat; comm может содержать пробелы и скобки, режем по последней ')'.
// Свой разбор здесь вместо proc.ScanStat, пока тот медленнее впятеро: детальный проход читает stat каждого процесса
// машины и дорожает на десятую часть (замер — BenchmarkParseProcStat; ускорение — тикет akit scanstat-speed-1227).
func parseProcStat(s []byte) (procStat, error) {
	l, r := bytes.IndexByte(s, '('), bytes.LastIndexByte(s, ')')
	if l < 0 || r <= l {
		return procStat{}, errors.New("stat без comm")
	}
	st := procStat{comm: s[l+1 : r]}
	rest := s[r+1:]
	for i := 0; i <= statStartTime; i++ {
		var field []byte
		if field, rest = nextField(rest); len(field) == 0 {
			return procStat{}, fmt.Errorf("короткий stat: %d полей", i)
		}
		var err error
		switch i {
		case statPPID:
			var n int64
			n, err = parseIntBytes(field)
			st.ppid = int(n)
		case statFlags:
			st.flags, err = parseUintBytes(field)
		case statMajflt:
			st.maj, err = parseIntBytes(field)
		case statUserTicks:
			st.userTicks, err = parseIntBytes(field)
		case statSystemTicks:
			st.systemTicks, err = parseIntBytes(field)
		case statStartTime:
			st.start, err = parseUintBytes(field)
		}
		if err != nil {
			return procStat{}, fmt.Errorf("stat поле %d: %w", i+3, err)
		}
	}
	return st, nil
}

// memInfo — нужное из /proc/meminfo, байты.
type memInfo struct{ dirty, writeback, available, swapTotal, swapFree int64 }

// swapUsed — занятый своп, байты.
func (m memInfo) swapUsed() int64 { return m.swapTotal - m.swapFree }

// parseMemInfo — Dirty, Writeback, MemAvailable, SwapTotal и SwapFree из /proc/meminfo, байты.
func parseMemInfo(data []byte) (memInfo, error) {
	values, err := meminfo.Parse(data, "Dirty:", "Writeback:", "MemAvailable:", "SwapTotal:", "SwapFree:")
	if err != nil {
		return memInfo{}, err
	}
	return memInfo{
		dirty: values["Dirty:"], writeback: values["Writeback:"], available: values["MemAvailable:"],
		swapTotal: values["SwapTotal:"], swapFree: values["SwapFree:"],
	}, nil
}

// cachedFile — открытый файл счётчика: ядро пересчитывает содержимое на каждое чтение с нуля,
// так что pread без повторного open дешевле в три системных вызова.
type cachedFile struct {
	path string
	f    *os.File
}

// read читает файл целиком в buf, при нехватке места буфер растёт; возвращает буфер для повторного
// использования и прочитанное.
func (c *cachedFile) read(buf []byte) ([]byte, []byte, error) {
	if c.f == nil {
		f, err := os.Open(c.path)
		if err != nil {
			return buf, nil, fmt.Errorf("прочитать %s: %w", c.path, err)
		}
		c.f = f
	}
	for {
		n, err := c.f.ReadAt(buf, 0)
		if err != nil && !errors.Is(err, io.EOF) {
			return buf, nil, fmt.Errorf("прочитать %s: %w", c.path, err)
		}
		if n < len(buf) {
			return buf, buf[:n], nil
		}
		buf = make([]byte, 2*len(buf))
	}
}

func (c *cachedFile) close() {
	if c.f != nil {
		_ = c.f.Close()
		c.f = nil
	}
}

// DiskIO stores the absolute io.stat counters in device order, one slice per physical disk.
type DiskIO [][][ioFields]int64

// ParseDiskIO keeps the layers separate until both ends of the interval are known.
func ParseDiskIO(data []byte, disks [][]string) (DiskIO, error) {
	out := make(DiskIO, len(disks))
	for i, ids := range disks {
		out[i] = make([][ioFields]int64, len(ids))
		if err := parseIOStat(data, ids, out[i]); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// Delta sums independent disks, taking the larger increment within each stack.
func (c DiskIO) Delta(prev DiskIO) (read, write int64) {
	for i, disk := range c {
		var before [][ioFields]int64
		if i < len(prev) {
			before = prev[i]
		}
		if len(before) != len(disk) {
			before = make([][ioFields]int64, len(disk))
		}
		read += maxDelta(disk, before, ioReadBytes)
		write += maxDelta(disk, before, ioWriteBytes)
	}
	return read, write
}
