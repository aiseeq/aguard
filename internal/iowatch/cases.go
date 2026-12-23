package iowatch

import (
	"fmt"
	"maps"
	"math"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/aiseeq/aguard/internal/evictors"
)

// Case — сводка случая фриза: подряд шаги с простоем (Stalled), спокойные промежутки до gap случай
// не делят. Хранится только сводка: машина за случай и виновники; сырые шаги остаются в буфере.
type Case struct {
	UserFreeze         *UserFreeze `json:"user_freeze,omitempty"`
	DeviceStall        bool        `json:"device_stall,omitempty"`          // признак по посекундному ряду устройства
	DeviceStallAwaitMS int64       `json:"device_stall_await_ms,omitempty"` // пик среднего ожидания записи за секунду случая
	BootID             string      `json:"boot_id,omitempty"`
	Start              time.Time   `json:"start"`  // начало первого шага с простоем
	End                time.Time   `json:"end"`    // конец последнего шага с простоем
	DurMS              int64       `json:"dur_ms"` // End − Start, по стене
	IdleMS             int64       `json:"idle_ms"`
	PeakMS             int64       `json:"peak_ms"` // наибольший простой шага
	BtrfsCommitMaxMS   int64       `json:"btrfs_commit_max_ms,omitempty"`
	VRateMin           *float64    `json:"vrate_min,omitempty"`
	VRateBeforeCase    *float64    `json:"vrate_before_case,omitempty"`
	IOFullMS           int64       `json:"io_full_ms,omitempty"`
	IOSomeMS           int64       `json:"io_some_ms,omitempty"`
	MemFullMS          int64       `json:"mem_full_ms,omitempty"`
	MemSomeMS          int64       `json:"mem_some_ms,omitempty"`
	SwapIn             int64       `json:"swapin,omitempty"` // страниц
	SwapOut            int64       `json:"swapout,omitempty"`
	Majflt             int64       `json:"majflt,omitempty"`
	ReadB              int64       `json:"rd_b,omitempty"`
	WriteB             int64       `json:"wr_b,omitempty"`
	BusyMS             int64       `json:"busy_ms,omitempty"`    // занятость устройства (io_ticks)
	RAwaitMS           int64       `json:"r_await_ms,omitempty"` // среднее ожидание операции чтения
	WAwaitMS           int64       `json:"w_await_ms,omitempty"`
	InFlight           int64       `json:"inflight,omitempty"` // наибольшая очередь устройства
	Flushes            int64       `json:"flushes,omitempty"`
	FlushMS            int64       `json:"flush_ms,omitempty"`
	DiscardOps         int64       `json:"discard_ops,omitempty"`
	DiscardMS          int64       `json:"discard_ms,omitempty"` // сумма задержек discard-запросов, не время занятости устройства
	Dirty              int64       `json:"dirty,omitempty"`      // наибольшие Dirty и Writeback за окно виновников, байт
	Writeback          int64       `json:"writeback,omitempty"`
	// Quiet — обмен с диском за случай меньше quiet_bytes и memory full меньше половины случая: простой без трафика
	// (одна задача ждёт датчик, как thinkfan) — PSI считает его 100 % full, а машина не стоит. В письма не идёт.
	// Простой памяти без обмена (reclaim, сжатие) — не тихий: у 219 тихих случаев от 1 с по cases.jsonl на 10.11
	// доля memory full не выше 31 % (io-memory-only-quiet).
	Quiet bool `json:"quiet,omitempty"`
	// Capped — ожидание под потолком io.max, а не фриз (cappedWait): только у случаев от case_min. OutsideIdleMS —
	// максимум суммы полных PSI-дельт каждой cgroup вне потолка по detail-интервалам, пересекающим случай; может быть больше DurMS.
	// В письма и в счёт фризов не идёт.
	Capped        bool  `json:"capped,omitempty"`
	OutsideIdleMS int64 `json:"outside_idle_ms,omitempty"`
	NeighborHarm  bool  `json:"neighbor_harm,omitempty"` // при упоре: вне него majflt или swapin достигли порога
	// Waiting — диск занят малую долю случая и меньше freezeBusyMS, а cgroup провела в PSI full io не менее 60% окна деталей.
	// Это локальное ожидание cgroup, не фриз машины.
	Waiting bool `json:"waiting,omitempty"`
	// OtherBusyMS — занятость остальных дисков: сумма по шагам, на шаге — самый занятый. OtherDisk — системный диск простаивал, а другой
	// работал: /proc/pressure/io общий на машину, а фризы на диске агентов пользователю не мешают (его слово 22.12.2026).
	OtherBusyMS int64     `json:"other_busy_ms,omitempty"`
	OtherDisk   bool      `json:"other_disk,omitempty"`
	Culprits    *Culprit  `json:"culprits,omitempty"` // только у случаев от case_min
	Sudo        *SudoInfo `json:"sudo,omitempty"`
	ForeignSudo *SudoInfo `json:"foreign_sudo,omitempty"`
	// OwnerOffline — хозяин случая был не в сети, когда маршрут решал (ioroute): засев после перезапуска повторяет
	// тогдашнее решение, а не по сессиям в сети сейчас.
	OwnerOffline bool `json:"owner_offline,omitempty"`
	AlertRouted  bool `json:"alert_routed,omitempty"`
}

// UserFreeze is an observed user-visible freeze. It is deliberately independent of
// the machine-wide PSI case counters and carries only the evidence needed by reports.
type UserFreeze struct {
	Sources      []UserFreezeSource  `json:"sources"`
	InputAgeMS   *int64              `json:"input_age_ms,omitempty"`
	InputUnknown bool                `json:"input_unknown,omitempty"`
	Machine      []MachineSecond     `json:"machine,omitempty"`
	Evidence     *UserFreezeEvidence `json:"evidence,omitempty"`
	evictors.FreezeGaps
	Evictors            []UserFreezeEvictor `json:"evictors,omitempty"`
	EvictorLoadError    string              `json:"evictor_load_error,omitempty"`
	EvictorTimesMissing bool                `json:"evictor_times_missing,omitempty"`
	Overlaps            []time.Time         `json:"overlaps,omitempty"`
	RoutedWith          []time.Time         `json:"routed_with,omitempty"` // начала машинных случаев, ушедших в письме о фризе
	SnapshotComplete    bool                `json:"snapshot_complete,omitempty"`
	Routed              bool                `json:"routed,omitempty"`
	Unsent              bool                `json:"unsent,omitempty"` // Routed без письма: давний
}

// UserFreezeEvidence summarizes detailed cgroup and process deltas in the freeze window.
type UserFreezeEvidence struct {
	// Bounds of the actual detail samples, distinct from the requested window.
	FirstDetail   time.Time        `json:"first_detail,omitzero"`
	LastDetail    time.Time        `json:"last_detail,omitzero"`
	Partial       bool             `json:"partial,omitempty"`
	From          time.Time        `json:"from"`
	To            time.Time        `json:"to"`
	CgroupSwapIn  []Ranked         `json:"cgroup_swapin,omitempty"`
	SwapInPaths   map[string]int64 `json:"swapin_paths,omitempty"` // full paths, before display name grouping
	CgroupSwapOut []Ranked         `json:"cgroup_swapout,omitempty"`
	ProcessMajflt []Ranked         `json:"process_majflt,omitempty"`
}

// UserFreezeEvictor records a candidate's total and last match in the freeze lookback.
type UserFreezeEvictor = evictors.TimedRow

type UserFreezeSource struct {
	Kind     string    `json:"kind"` // kwin or psi
	At       time.Time `json:"at"`
	Cgroup   string    `json:"cgroup,omitempty"`
	Resource string    `json:"resource,omitempty"`
	FullMS   int64     `json:"full_ms,omitempty"`
}

// CloneCases detaches mutable user-freeze evidence from cases shared with background writers or socket clients.
// Evictors of a completed snapshot are shared: they are replaced as a whole, never edited in place.
func CloneCases(cases []Case) []Case {
	out := slices.Clone(cases)
	for i := range out {
		if cases[i].UserFreeze == nil {
			continue
		}
		uf := *cases[i].UserFreeze
		uf.SwapInGaps = maps.Clone(uf.SwapInGaps)
		uf.SwapInAfter = maps.Clone(uf.SwapInAfter)
		uf.SwapInNext = maps.Clone(uf.SwapInNext)
		uf.Sources = slices.Clone(uf.Sources)
		uf.Machine = slices.Clone(uf.Machine)
		for j := range uf.Machine {
			row := &uf.Machine[j]
			if row.VRateMin != nil {
				row.VRateMin = new(*row.VRateMin)
			}
			if row.VRateLast != nil {
				row.VRateLast = new(*row.VRateLast)
			}
			if row.SwapOut != nil {
				row.SwapOut = new(*row.SwapOut)
			}
		}
		if uf.Evidence != nil {
			evidence := *uf.Evidence
			evidence.CgroupSwapIn = slices.Clone(evidence.CgroupSwapIn)
			evidence.SwapInPaths = maps.Clone(evidence.SwapInPaths)
			evidence.CgroupSwapOut = slices.Clone(evidence.CgroupSwapOut)
			evidence.ProcessMajflt = slices.Clone(evidence.ProcessMajflt)
			uf.Evidence = &evidence
		}
		if !uf.SnapshotComplete { // готовый список больше не правят, только заменяют целиком: копия всей истории — 70 МБ на ответ
			uf.Evictors = slices.Clone(uf.Evictors)
			for j := range uf.Evictors {
				uf.Evictors[j].Victims = slices.Clone(uf.Evictors[j].Victims)
			}
		}
		uf.Overlaps = slices.Clone(uf.Overlaps)
		uf.RoutedWith = slices.Clone(uf.RoutedWith)
		if uf.InputAgeMS != nil {
			age := *uf.InputAgeMS
			uf.InputAgeMS = &age
		}
		out[i].UserFreeze = &uf
	}
	return out
}

// graftParentChain returns the live chain captured when a graft scope first appeared in a detail pass.
func graftParentChain(main string, details []Step) []Process {
	for i := len(details) - 1; i >= 0; i-- {
		for j := range details[i].graftScopes {
			if details[i].graftScopes[j].Path == main {
				if len(details[i].graftScopes[j].ParentChain) > 0 {
					return slices.Clone(details[i].graftScopes[j].ParentChain)
				}
			}
		}
	}
	return nil
}

func graftKindForCase(main string, details []Step) string {
	for i := len(details) - 1; i >= 0; i-- {
		for j := range details[i].graftScopes {
			if details[i].graftScopes[j].Path == main {
				return details[i].graftScopes[j].Kind
			}
		}
	}
	return ""
}

// SudoInfo — команда, запущенная из root logind session.
type SudoInfo struct {
	Command    string    `json:"command"`
	TTY        string    `json:"tty,omitempty"`
	PWD        string    `json:"pwd,omitempty"`
	User       string    `json:"user,omitempty"`
	Owner      string    `json:"owner,omitempty"`
	OwnerLabel string    `json:"owner_label,omitempty"`
	Session    string    `json:"session,omitempty"`
	BootID     string    `json:"boot_id,omitempty"`
	OpenedAt   time.Time `json:"opened_at,omitzero"`
	//nolint:json-ignored-field-lost-in-roundtrip Close time is only used by the transient sudo lookup cache.
	ClosedAt time.Time `json:"-"`
}

// Culprit — виновники случая за окно From..End: до caseTop имён на меру.
type Culprit struct {
	From               time.Time                 `json:"from"`
	Main               string                    `json:"main,omitempty"`                  // путь cgroup, если известен, иначе сохранённое имя
	MainValue          int64                     `json:"main_value,omitempty"`            // мера, по которой главная cgroup выбрана главной
	MainWrite          int64                     `json:"main_write,omitempty"`            // запись процессов; у выбранного io.stat писателя — запись cgroup
	MainRead           int64                     `json:"main_read,omitempty"`             // чтение главной cgroup
	MainProc           string                    `json:"main_proc,omitempty"`             // процесс главной cgroup с наибольшим I/O, comm(pid): класс тикета, хозяин временного scope
	MainLeafProc       string                    `json:"main_leaf_proc,omitempty"`        // лист главной cgroup, когда MainProc — обёртка
	IdleWindowMS       int64                     `json:"idle_window_ms,omitempty"`        // интервал деталей, из которого сложен CgroupIdle
	CgroupMainProc     map[string]string         `json:"cgroup_main_proc,omitempty"`      // процесс с наибольшим I/O по имени cgroup (старые сводки)
	CgroupMainProcPath map[string]string         `json:"cgroup_main_proc_path,omitempty"` // процесс с наибольшим I/O по полному пути cgroup
	CgroupPaths        map[string]string         `json:"cgroup_paths,omitempty"`          // путь по отображаемому имени, пустой при совпадении имён
	MainIOWrite        int64                     `json:"main_io_write,omitempty"`         // запись главной cgroup по io.stat по её полному пути
	WriterPath         string                    `json:"writer_path,omitempty"`           // автор записи ядра среди cgroup с одним именем: путь по замерам при записи случая
	ProcWrite          []Ranked                  `json:"proc_write,omitempty"`
	ProcRead           []Ranked                  `json:"proc_read,omitempty"`
	ProcMajflt         []Ranked                  `json:"proc_majflt,omitempty"`
	ProcessDetails     map[string]ProcessDetails `json:"process_details,omitempty"`
	CloneWriters       []CloneWriter             `json:"clone_writers,omitempty"`
	CloneWriterOthers  int                       `json:"clone_writer_others,omitempty"`
	ParentChain        []Process                 `json:"parent_chain,omitempty"` // родители процесса graft-heavy на момент записи
	GraftKind          string                    `json:"graft_kind,omitempty"`   // вид задачи graft при первом наблюдении scope
	CgroupWrite        []Ranked                  `json:"cgroup_write,omitempty"`
	CgroupRead         []Ranked                  `json:"cgroup_read,omitempty"`
	CgroupSwapIn       []Ranked                  `json:"cgroup_swapin,omitempty"`
	CgroupIdle         []Ranked                  `json:"cgroup_idle,omitempty"`      // мс PSI full io
	CgroupIdlePath     []Ranked                  `json:"cgroup_idle_path,omitempty"` // мс PSI full io по полному пути
	CappedIdle         []Ranked                  `json:"capped_idle,omitempty"`      // мс PSI full io под потолками, в которые упирались
	OutsideIdle        []Ranked                  `json:"outside_idle,omitempty"`     // целые пересекающие случай записи, мс
	OutsideMajflt      []Ranked                  `json:"outside_majflt,omitempty"`   // majflt cgroup вне упора, те же записи
	OutsideSwapIn      []Ranked                  `json:"outside_swapin,omitempty"`   // страницы, те же записи
	// CgroupDirty — запись процессов cgroup (write_bytes, данные и метаданные): кто порождает запись.
	CgroupDirty           []Ranked `json:"cgroup_dirty,omitempty"`
	CgroupWriteback       []Ranked `json:"cgroup_writeback,omitempty"`        // пик уровня file_writeback по имени за окно
	CgroupDirtyPages      []Ranked `json:"cgroup_dirty_pages,omitempty"`      // уровень file_dirty на начале окна
	UnownedDirtyWriteback *int64   `json:"unowned_dirty_writeback,omitempty"` // оценка разности машины и листьев на начале окна
	CgroupPagesSkipped    int      `json:"cgroup_pages_skipped,omitempty"`    // нечитанные листья, учтённые нулём в этой оценке
	// CgroupOwn — запись процессов для каждой своей (Readable) cgroup из CgroupWrite: io.stat намного больше своей —
	// коммит btrfs по fsync; cgroup чужого uid здесь нет — её своя запись не видна.
	// Пустая — тоже в JSON: nil после чтения — случай до 30.10 без пометок.
	CgroupOwn map[string]int64 `json:"cgroup_own"`
	// Foreign — cgroup чужого uid, у которой I/O по io.stat больше всей меры главной (Culprits.ForeignOver): главная неточна.
	Foreign Ranked `json:"foreign,omitzero"`
	// DeviceWrite и KernelWrite — запись устройства за окно и её часть вне листьев cgroup: потоки ядра (writeback,
	// коммит и метаданные btrfs) в корневой cgroup.
	DeviceWrite int64 `json:"device_wr,omitempty"`
	KernelWrite int64 `json:"kernel_wr,omitempty"`
	CleanerMS   int64 `json:"cleaner_ms,omitempty"`
}

// CloneWriter — процесс с большим wchar и малым write_bytes за окно случая.
type CloneWriter struct {
	Name       string `json:"name"`
	WChar      int64  `json:"wchar"`
	RChar      int64  `json:"rchar,omitempty"`
	WriteBytes int64  `json:"write_bytes,omitempty"`
}

const cloneWCharMin = 256 << 20

// ReadMostly — главная cgroup читала больше, чем записала по мере, сохранённой в MainWrite.
func (c *Culprit) ReadMostly() bool { return c != nil && c.MainRead > c.MainWrite }

// pageBytes — страница свопа и majflt в байтах (x86_64).
const pageBytes = 4096

// waitDiskBusyPercent — ниже этой доли занятости диска случай относим к ожиданию cgroup.
// Целевые случаи 10.11 занимали 0,5–5,6%; порог оставляет запас до настоящих фризов с заметной занятостью.
const waitDiskBusyPercent = 10

const (
	waitMemoryFullPercent = 25 // существенный PSI памяти означает машинное давление, а не локальное ожидание диска
	waitIdleWindowPercent = 60 // PSI full io должен занимать большую часть того же окна, что и CgroupIdle
	writebackOwnerMin     = 20 << 20
	ioFsyncShare          = 4
	ioFsyncMin            = 32 << 20
)

// PagingVictim — главная читала больше, чем писала, и подкачка всей машины за случай (swap-in и majflt) — не меньше
// половины её чтения: чтение может быть возвратом вытесненного, главная — жертва. Читающая файлы главная (подкачка
// меньше) — виновник. Подкачка машины, а не главной, — с запасом в сторону жертвы. Пользователь 08.11 (alert-async):
// правило 03.11 «главная только читает — письмо только лиду» сужено до подкачки; фриз пробы 13:12:52 (387 МБ
// чтения при 6 МБ подкачки) уходил лиду.
func (c *Case) PagingVictim() bool {
	return c.Culprits.ReadMostly() && 2*(c.SwapIn+c.Majflt)*pageBytes >= c.Culprits.MainRead
}

// KernelOver — запись вне cgroup перевешивает главную cgroup и не меньше чужой; без обеих мер любой фон ядра виден.
func (c *Culprit) KernelOver() bool {
	return c != nil && (c.MainValue > 0 && c.KernelWrite > c.MainValue || c.Foreign.Value > 0 && c.KernelWrite > c.Foreign.Value || c.Main == "" && c.MainValue == 0 && c.KernelWrite > 0) && c.KernelWrite >= c.Foreign.Value
}

// KernelBackground означает, что фон ядра перевешивает и главная cgroup сама писала меньше половины KernelWrite.
// Для главной учитывается io.stat и мера CgroupDirty, если она выбрана владельцем writeback.
func (c *Culprit) KernelBackground() bool {
	if c == nil || c.SnapshotDeletion() || !c.KernelOver() {
		return false
	}
	mainWrite := max(c.MainWrite, c.MainIOWrite)
	paths := c.knownCgroupPaths()
	if cgroupNameOrPath(paths, CgroupName(c.Main)) == c.Main {
		mainWrite = max(mainWrite, cgroupIOStatWrite(c.CgroupWrite, c.Main))
	}
	if owner := kernelDirtyWritebackOwner(c.CgroupDirty, c.CgroupWrite, c.CgroupOwn); owner != "" && cgroupNameOrPath(paths, owner) == c.Main {
		for _, dirty := range c.CgroupDirty {
			if dirty.Name == owner {
				mainWrite = max(mainWrite, dirty.Value)
				break
			}
		}
	}
	return mainWrite >= 0 && mainWrite < c.KernelWrite-mainWrite
}

// cleanerBusyMS — CPU btrfs-cleaner за окно, с которого он виновник фона ядра: за 17 дней (до 03.11) поток набрал
// 498 с, в среднем ~1 мс на 10-секундное окно, а при удалении снапшотов 03.11 01:22 — 2,4 с за минуту.
const cleanerBusyMS = 100

// SnapshotDeletion — btrfs-cleaner (удаление снапшотов и subvolume) работал не меньше cleanerBusyMS, пока фон ядра
// перевешивал cgroup.
func (c *Culprit) SnapshotDeletion() bool { return c.KernelOver() && c.CleanerMS >= cleanerBusyMS }

// KernelPercent — доля фона ядра в записи устройства за окно, округлённая; записи нет — 0.
func (c *Culprit) KernelPercent() int64 {
	if c.DeviceWrite <= 0 {
		return 0
	}
	return (100*c.KernelWrite + c.DeviceWrite/2) / c.DeviceWrite
}

const caseTop = 5

// NotFreeze — случай учтён отдельно и в письма не идёт: тихий, под потолком, на другом диске или ожидание одной cgroup.
func (c *Case) NotFreeze() bool { return c.Quiet || c.Capped || c.OtherDisk || c.Waiting }

// freezeBusyMS — столько занятости системного диска уже могло быть фризом: доля одна прятала бы его в длинном случае.
const freezeBusyMS = 500

// otherDiskCase — простой дал не системный диск: он занят меньше waitDiskBusyPercent длительности случая и меньше
// freezeBusyMS, а другой — не меньше половины случая.
func otherDiskCase(c *Case) bool {
	return c.DurMS > 0 && c.BusyMS*100 < c.DurMS*waitDiskBusyPercent && c.BusyMS < freezeBusyMS && c.OtherBusyMS*2 >= c.DurMS && c.MemFullMS*100 < c.DurMS*waitMemoryFullPercent
}

// Dur — длительность случая.
func (c *Case) Dur() time.Duration { return time.Duration(c.DurMS) * time.Millisecond }

// stepSum — сумма быстрых шагов.
type stepSum struct {
	idle, peak, ioFull, ioSome, memFull, memSome                                  int64
	swapIn, swapOut, majflt, rd, wr, ticks, flush, flushMS, discardOps, discardMS int64
	rms, rios, wms, wios, inflight, otherTicks                                    int64
	vrateMin                                                                      float64
	vrateKnown                                                                    bool
}

func (t *stepSum) add(s Step) {
	idle := Idle(s)
	t.idle += idle
	t.peak = max(t.peak, idle)
	t.ioFull += s.IOFullUS
	t.ioSome += s.IOSomeUS
	t.memFull += s.MemFullUS
	t.memSome += s.MemSomeUS
	t.swapIn += s.SwapIn
	t.swapOut += s.SwapOut
	t.majflt += s.Majflt
	t.rd += s.ReadBytes
	t.wr += s.WriteBytes
	t.ticks += s.IOTicks
	t.otherTicks += s.OtherTicks
	t.flush += s.FIOS
	t.flushMS += s.FMS
	t.discardOps += s.DIOS
	t.discardMS += s.DMS
	t.rms += s.RMS
	t.rios += s.RIOS
	t.wms += s.WMS
	t.wios += s.WIOS
	t.inflight = max(t.inflight, s.InFlight)
	if s.VRate != nil {
		if !t.vrateKnown || *s.VRate < t.vrateMin {
			t.vrateMin = *s.VRate
		}
		t.vrateKnown = true
	}
}

func (t *stepSum) merge(o stepSum) {
	t.idle += o.idle
	t.peak = max(t.peak, o.peak)
	t.ioFull += o.ioFull
	t.ioSome += o.ioSome
	t.memFull += o.memFull
	t.memSome += o.memSome
	t.swapIn += o.swapIn
	t.swapOut += o.swapOut
	t.majflt += o.majflt
	t.rd += o.rd
	t.wr += o.wr
	t.ticks += o.ticks
	t.otherTicks += o.otherTicks
	t.flush += o.flush
	t.flushMS += o.flushMS
	t.discardOps += o.discardOps
	t.discardMS += o.discardMS
	t.rms += o.rms
	t.rios += o.rios
	t.wms += o.wms
	t.wios += o.wios
	t.inflight = max(t.inflight, o.inflight)
	if o.vrateKnown && (!t.vrateKnown || o.vrateMin < t.vrateMin) {
		t.vrateMin = o.vrateMin
	}
	t.vrateKnown = t.vrateKnown || o.vrateKnown
}

// openCase — идущий случай: шаги с простоем и спокойные между ними (calm — после последнего с
// простоем: войдут, если случай продлится).
type openCase struct {
	start, last time.Time
	sum, calm   stepSum
	vrateBefore *float64
}

func (o *openCase) toCase() Case {
	t := o.sum
	c := Case{Start: o.start, End: o.last, DurMS: o.last.Sub(o.start).Milliseconds(),
		IdleMS: t.idle / 1000, PeakMS: t.peak / 1000, IOFullMS: t.ioFull / 1000, IOSomeMS: t.ioSome / 1000,
		MemFullMS: t.memFull / 1000, MemSomeMS: t.memSome / 1000, SwapIn: t.swapIn, SwapOut: t.swapOut, Majflt: t.majflt,
		ReadB: t.rd, WriteB: t.wr, BusyMS: t.ticks, OtherBusyMS: t.otherTicks, RAwaitMS: AwaitMS(t.rms, t.rios), WAwaitMS: AwaitMS(t.wms, t.wios),
		InFlight: t.inflight, Flushes: t.flush, FlushMS: t.flushMS,
		DiscardOps: t.discardOps, DiscardMS: t.discardMS}
	if t.vrateKnown {
		v := t.vrateMin
		c.VRateMin = &v
	}
	c.VRateBeforeCase = o.vrateBefore
	return c
}

// Recorder — кольцевой буфер сырых записей и случаи фриза: один для службы, `aguard io record` и
// `aguard io import`. Принадлежит одной горутине (главный цикл замера).
//
// Шаг с простоем открывает случай или продлевает его; случай закрывается, когда после последнего
// шага с простоем прошло больше gap. Виновники нужны из детальных записей до конца случая, а запись
// за последнюю секунду приходит позже: закрытый случай ждёт detail и отдаётся с виновниками.
type Recorder struct {
	cfg     Config
	ring    *Ring
	open    *openCase
	lastAt  time.Time
	hasStep bool
	waiting []Case // закрыты, ждут детальной записи за свой конец
	// Ряд, профили и живое состояние службы (Attach); у `aguard io record` и import их нет.
	series     *Series
	profiles   *Profiles
	live       *Live
	lastDetail time.Time
}

func NewRecorder(cfg Config) *Recorder {
	return &Recorder{cfg: cfg, ring: NewRing(cfg)}
}

// SetConfig меняет пороги на ходу; размер буфера — с новым Recorder.
func (r *Recorder) SetConfig(cfg Config) { r.cfg = cfg }

// Attach — посекундный ряд, профили cgroup и живое состояние службы: они живут дольше цикла замера,
// каждый новый Recorder получает те же. nil — не копить.
func (r *Recorder) Attach(series *Series, profiles *Profiles, live *Live) {
	r.series, r.profiles, r.live = series, profiles, live
}

// Pressure reports whether a fast step currently belongs to an open case.
func (r *Recorder) Pressure() bool { return r.open != nil }

// FreezeEvidence sums the same detail deltas as a machine case, without picking a culprit.
// An empty ring (for example after restart) is distinct from a measured quiet window.
func (r *Recorder) FreezeEvidence(from, to time.Time) *UserFreezeEvidence {
	return r.ExtendFreezeEvidence(from, to, nil)
}

// ExtendFreezeEvidence recomputes an expanding window while the original
// samples are available. After a restart or ring eviction, only add deltas
// outside the saved sample range. The saved rankings may already be capped.
func (r *Recorder) ExtendFreezeEvidence(from, to time.Time, saved *UserFreezeEvidence) *UserFreezeEvidence {
	details := r.ring.Details(from, to)
	if len(details) == 0 && saved == nil {
		return nil
	}
	e := &UserFreezeEvidence{From: from, To: to, SwapInPaths: make(map[string]int64)}
	if saved != nil && (saved.Partial || !containsDetailAt(details, saved.FirstDetail)) {
		e.Partial = true
		e.FirstDetail, e.LastDetail = saved.FirstDetail, saved.LastDetail
		if e.LastDetail.IsZero() {
			// Older snapshots only tell us which window was requested.
			e.LastDetail = saved.To
		}
		details = withoutSavedDetails(details, saved.From, e.LastDetail)
		maps.Copy(e.SwapInPaths, saved.SwapInPaths)
	}
	sum := SumCulprits(details)
	if e.Partial {
		// Group all saved paths before taking the top 15. A former runner-up
		// can move to the top when the window grows.
		previous := make(map[string]int64)
		for path, pages := range saved.SwapInPaths {
			previous[CgroupName(path)] += pages
		}
		// Older snapshots may include ranked pages without path information.
		for i := range saved.CgroupSwapIn {
			row := &saved.CgroupSwapIn[i]
			previous[row.Name] = max(previous[row.Name], row.Value)
		}
		for name, pages := range previous {
			sum.CgroupSwapIn[name] += pages
		}
		addSavedRanks(sum.CgroupSwapOut, saved.CgroupSwapOut)
		addSavedRanks(sum.ProcMajflt, saved.ProcessMajflt)
	}
	for i := range details {
		step := &details[i]
		if e.FirstDetail.IsZero() || step.At.Before(e.FirstDetail) {
			e.FirstDetail = step.At
		}
		if step.At.After(e.LastDetail) {
			e.LastDetail = step.At
		}
		for j := range step.Cgroups {
			g := &step.Cgroups[j]
			if g.SwapIn > 0 {
				e.SwapInPaths[g.Path] += g.SwapIn
			}
		}
	}
	// A newly requested prefix can be lost even with every old sample still present.
	e.Partial = e.Partial || from.Before(r.ring.retainedFrom)
	e.CgroupSwapIn = Rank(sum.CgroupSwapIn, 15)
	e.CgroupSwapOut = Rank(sum.CgroupSwapOut, 15)
	e.ProcessMajflt = Rank(sum.ProcMajflt, 15)
	return e
}

func containsDetailAt(details []Step, at time.Time) bool {
	for i := range details {
		if details[i].At.Equal(at) {
			return true
		}
	}
	return false
}

func withoutSavedDetails(details []Step, savedFrom, lastDetail time.Time) []Step {
	kept := details[:0]
	for i := range details {
		step := &details[i]
		if step.At.After(savedFrom) && !step.At.After(lastDetail) {
			continue
		}
		kept = append(kept, *step)
	}
	return kept
}

func addSavedRanks(sum map[string]int64, saved []Ranked) {
	for _, row := range saved {
		sum[row.Name] += row.Value
	}
}

// PendingCaseOverlap reports whether an open or detail-queued machine case may
// overlap the supplied interval. Such cases have not yet been returned by Step.
func (r *Recorder) PendingCaseOverlap(from, to time.Time) (open, queued bool) {
	if r.open != nil && r.open.start.Before(to) && r.open.last.After(from) {
		open = true
	}
	for i := range r.waiting {
		c := &r.waiting[i]
		if c.Start.Before(to) && c.End.After(from) {
			queued = true
			break
		}
	}
	return open, queued
}

// Step кладёт быстрый шаг; готовые случаи (с виновниками) возвращаются.
func (r *Recorder) Step(s Step) []Case {
	r.ring.Add(Record{Kind: KindStep, Step: s})
	step := r.cfg.Step.D()
	interval := step
	if r.hasStep {
		interval = max(s.At.Sub(r.lastAt), 0)
	}
	r.lastAt, r.hasStep = s.At, true
	stalled := Stalled(s, r.cfg, interval)
	var closed liveCase
	if r.open != nil {
		sinceLastStall := s.At.Sub(r.open.last)
		closeAfter := r.cfg.Gap.D() + step
		if stalled {
			// Простой текущего интервала связывает его с предыдущим шагом, а не с At.
			sinceLastStall -= interval
			closeAfter = r.cfg.Gap.D()
		}
		if sinceLastStall > closeAfter {
			closed = liveCase{start: r.open.start, end: r.open.last}
			r.waiting = append(r.waiting, r.open.toCase())
			r.open = nil
		}
	}
	switch {
	case stalled && r.open == nil:
		start := s.At.Add(-interval)
		r.open = &openCase{start: start, last: s.At, vrateBefore: r.ring.VRateMin(start.Add(-5*time.Second), start)}
		r.open.sum.add(s)
	case stalled:
		r.open.sum.merge(r.open.calm)
		r.open.sum.add(s)
		r.open.calm, r.open.last = stepSum{}, s.At
	case r.open != nil:
		r.open.calm.add(s)
	}
	var stallUS int64
	if stalled {
		stallUS = interval.Microseconds()
	}
	if r.series != nil {
		r.series.step(&s, stallUS, interval)
	}
	if r.profiles != nil {
		r.profiles.step(&s)
	}
	if r.live != nil {
		var open time.Time
		if r.open != nil {
			open = r.open.start
		}
		r.live.step(&s, stallUS, interval, open, closed)
	}
	covered := s.At.Add(-r.cfg.DetailIdle.D() - r.cfg.Detail.D() - step)
	if r.lastDetail.After(covered) {
		covered = r.lastDetail
	}
	return r.ready(covered)
}

// Detail кладёт детальную запись в буфер, в ряд (Dirty, Writeback, память), профили и живое состояние.
func (r *Recorder) Detail(s Step) {
	interval := r.cfg.Detail.D()
	if !r.lastDetail.IsZero() {
		interval = s.At.Sub(r.lastDetail)
	}
	r.lastDetail = s.At
	r.ring.Add(Record{Kind: KindDetail, detailInterval: interval, Step: s})
	if r.series != nil {
		r.series.detail(&s)
	}
	if r.profiles != nil {
		r.profiles.detail(&s, interval)
	}
	if r.live != nil {
		r.live.detail(&s, interval)
		if o := r.open; o != nil {
			// Берём предыдущую запись даже при покое длиннее detail: её интервал может пересечь начало случая.
			lookback := max(interval, r.cfg.DetailIdle.D())
			details := r.ring.Details(o.start.Add(-2*lookback), s.At)
			firstInterval := interval
			if len(details) > 0 {
				firstInterval = r.ring.DetailInterval(details[0].At, firstInterval)
			}
			v := cappedWaitFirstInterval(details, o.start, o.last, firstInterval, o.last.Sub(o.start).Milliseconds(), o.sum.ticks)
			r.live.setOpenCapped(o.start, v.Capped)
		}
	}
}

// ready — закрытые случаи с концом не позже covered (детальные записи за них уже в буфере).
func (r *Recorder) ready(covered time.Time) []Case {
	var out, waiting []Case
	for i := range r.waiting {
		c := r.waiting[i]
		if c.End.After(covered) || (!covered.Equal(farFuture) && !r.caseSeriesClosed(c.End)) {
			waiting = append(waiting, c)
			continue
		}
		r.finish(&c)
		out = append(out, c)
	}
	r.waiting = waiting
	return out
}

func (r *Recorder) caseSeriesClosed(end time.Time) bool {
	if r.series == nil {
		return true
	}
	last, ok := r.series.LastAt()
	return ok && !last.Before(end.Truncate(time.Second).Add(time.Second))
}

// finish — Dirty, Writeback и (от case_min) виновники из детальных записей окна случая.
func (r *Recorder) finish(c *Case) {
	c.Quiet = quietCase(c, r.cfg.QuietBytes)
	c.OtherDisk = otherDiskCase(c)
	if r.series != nil {
		c.BtrfsCommitMaxMS = btrfsCommitMaxForCase(r.series, c.Start, c.End)
		c.DeviceStall, c.DeviceStallAwaitMS = deviceStallForCase(r.series, c.Start, c.End)
	}
	from := c.Start.Add(-r.cfg.Context.D())
	// Closing is detected on a fast step after the gap threshold; the step boundary can add
	// one more step. The next idle detail can then land detail_idle after closure.
	details := r.ring.Details(from, c.End.Add(r.cfg.DetailIdle.D()+r.cfg.Gap.D()+2*r.cfg.Step.D()))
	for i := range details {
		c.Dirty = max(c.Dirty, details[i].Dirty)
		c.Writeback = max(c.Writeback, details[i].Writeback)
	}
	if c.Dur() < r.cfg.CaseMin.D() {
		return
	}
	sum := SumCulprits(details)
	procWrite, procRead := Rank(sum.ProcWrite, caseTop), Rank(sum.ProcRead, caseTop)
	processDetails := make(map[string]ProcessDetails)
	main := sum.MainCgroup()
	mainProc := sum.MainProc(main)
	for _, top := range [][]Ranked{procWrite, procRead, {{Name: mainProc}}} {
		for _, p := range top {
			if info, ok := sum.ProcessDetails[p.Name]; ok {
				processDetails[p.Name] = info
			}
		}
	}
	cgroupMainProc, cgroupMainProcPath := caseCgroupMainProcs(&sum, processDetails)
	cgroupPaths := make(map[string]string)
	for _, top := range [][]Ranked{Rank(sum.CgroupWrite, caseTop), Rank(sum.CgroupRead, caseTop), Rank(sum.CgroupDirty, caseTop), Rank(sum.CgroupIdle, caseTop)} {
		for _, item := range top {
			if path, known := sum.cgroupPaths[item.Name]; known {
				cgroupPaths[item.Name] = path
			}
		}
	}
	c.Culprits = &Culprit{From: from, Main: main, MainValue: sum.cgroupTotal[main], MainWrite: sum.cgroupWrite[main], MainRead: sum.cgroupRead[main], MainProc: mainProc,
		MainLeafProc:   sum.LeafProc(main, r.cfg.Wrappers),
		CgroupMainProc: cgroupMainProc, CgroupMainProcPath: cgroupMainProcPath,
		CgroupPaths: cgroupPaths,
		ProcWrite:   procWrite, ProcRead: procRead, ProcMajflt: Rank(sum.ProcMajflt, caseTop),
		ProcessDetails: processDetails,
		CgroupWrite:    Rank(sum.CgroupWrite, caseTop), CgroupRead: Rank(sum.CgroupRead, caseTop),
		CgroupSwapIn: Rank(sum.CgroupSwapIn, caseTop), CgroupIdle: Rank(sum.CgroupIdle, caseTop), CgroupIdlePath: Rank(sum.cgroupIdle, caseTop),
		CgroupDirty: Rank(sum.CgroupDirty, caseTop), CgroupOwn: map[string]int64{}}
	c.Culprits.Foreign, _ = sum.ForeignOver(c.Culprits.Main)
	firstInterval := r.cfg.Detail.D()
	if len(details) > 0 {
		firstInterval = r.ring.DetailInterval(details[0].At, firstInterval)
		c.Culprits.IdleWindowMS = details[len(details)-1].At.Sub(details[0].At.Add(-firstInterval)).Milliseconds()
	}
	// Закрытый случай занятость диска (io_ticks) не сверяет: при одной очереди мелких чтений под потолком она близка
	// к 100 % и на быстром NVMe. Трасса 4 (19.11 12:03–14:03): 38 случаев, не признанных только из-за неё, — срез
	// интерфейса не пересёк ни один (capped-busy-ioticks). Идущий случай и окна Live её сверяют: их признание читает
	// akit busy, занятый диск там — занятость для допуска нагрузки.
	v := cappedWaitFirstInterval(details, c.Start, c.End, firstInterval, c.DurMS, 0)
	c.Capped, c.OutsideIdleMS, c.Culprits.CappedIdle = v.Capped, v.OutsideMS, v.Who
	c.Culprits.OutsideIdle, c.Culprits.OutsideMajflt, c.Culprits.OutsideSwapIn = v.OutsideWho, v.OutsideMajflt, v.OutsideSwapIn
	c.NeighborHarm = v.NeighborHarm // тихость (обмен случая с диском) не трогает: счётчики соседей — по целым записям шире случая
	for i := range details {
		c.Culprits.CleanerMS += details[i].CleanerMS
	}
	for _, g := range c.Culprits.CgroupWrite {
		if sum.Readable[g.Name] {
			c.Culprits.CgroupOwn[g.Name] = sum.CgroupDirty[g.Name]
		}
	}
	if len(details) > 0 { // детальная запись — дельта за интервал предыдущей записи
		c.Culprits.DeviceWrite = r.ring.DeviceWrite(details[0].At.Add(-firstInterval), details[len(details)-1].At)
		var cgroups int64
		for _, v := range sum.CgroupWrite {
			cgroups += v
		}
		c.Culprits.KernelWrite = max(0, c.Culprits.DeviceWrite-cgroups)
	}
	resolveCaseMain(c, &sum, r.cfg.Wrappers)
	c.Culprits.MainIOWrite = sum.cgroupIOWrite[c.Culprits.Main]
	c.Culprits.ParentChain = graftParentChain(c.Culprits.Main, details)
	c.Culprits.GraftKind = graftKindForCase(c.Culprits.Main, details)
	cloneDetails := details
	if initial, ok := r.ring.DetailAtOrBefore(c.Start); ok {
		// Counter deltas begin at the last observed baseline at or before the case, even with context=0.
		cloneDetails = append([]Step{initial}, details...)
	}
	c.Culprits.CloneWriters, c.Culprits.CloneWriterOthers = kernelCloneWriters(c.Culprits, cloneDetails, c.Start, c.End,
		func(at time.Time) time.Duration { return r.ring.DetailInterval(at, firstInterval) })
	for _, writer := range c.Culprits.CloneWriters {
		if info, ok := sum.ProcessDetails[writer.Name]; ok {
			c.Culprits.ProcessDetails[writer.Name] = info
		}
	}
	pageDetails := details
	if initial, ok := r.ring.DetailAtOrBefore(from); ok {
		pageDetails = append([]Step{initial}, details...)
	}
	fillCasePageGauges(c.Culprits, pageDetails, from)
}

// deviceStallForCase uses a complete second overlapping the case; the two conditions
// must hold in the same second. Empty/old series cannot establish the mark.
func deviceStallForCase(series *Series, start, end time.Time) (bool, int64) {
	marked := false
	var peak int64
	if !start.Before(end) {
		return false, 0
	}
	series.VisitSince(start.Truncate(time.Second), func(sec MachineSecond) {
		if sec.At.Before(end) {
			peak = max(peak, sec.WAwaitMS)
			marked = marked || deviceStallSecond(sec.WAwaitMS, sec.InFlightMax)
		}
	})
	// Close may finish a case before the current second is flushed.
	cur := &series.cur
	if cur.at != 0 && cur.at >= start.Unix() && time.Unix(cur.at, 0).Before(end) {
		await := AwaitMS(cur.wms, cur.wios)
		peak = max(peak, await)
		marked = marked || deviceStallSecond(await, cur.inflight)
	}
	if !marked {
		return false, 0
	}
	return true, peak
}

func deviceStallSecond(awaitMS, inflight int64) bool {
	return awaitMS >= 500 && inflight >= 8
}

func kernelCloneWriters(c *Culprit, details []Step, start, end time.Time, interval func(time.Time) time.Duration) ([]CloneWriter, int) {
	if c == nil || c.SnapshotDeletion() || !c.KernelOver() || !kernelShareAtLeast70(c.KernelWrite, c.DeviceWrite) {
		return nil, 0
	}
	return cloneWriters(details, start, end, interval)
}

func kernelShareAtLeast70(kernelWrite, deviceWrite int64) bool {
	if deviceWrite <= 0 {
		return false
	}
	quotient, remainder := deviceWrite/10, deviceWrite%10
	minimum := 7*quotient + (7*remainder+9)/10
	return kernelWrite >= minimum
}

// cloneWriters accepts only processes observed both outside the case boundaries: a partial lifetime
// cannot distinguish a counter reset from an unknown part of the case window.
func cloneWriters(details []Step, start, end time.Time, interval func(time.Time) time.Duration) ([]CloneWriter, int) {
	type totals struct {
		wchar, rchar, write int64
		name                string
		before, after       bool
	}
	byID := make(map[procID]*totals)
	for i := range details {
		step := &details[i]
		stepInterval := interval(step.At)
		intersects := step.At.After(start) && step.At.Add(-stepInterval).Before(end)
		if intersects {
			for j := range step.processIO {
				p := &step.processIO[j]
				id := procID{p.PID, p.Start}
				t := byID[id]
				if t == nil {
					t = &totals{name: fmt.Sprintf("%s(%d)", p.Comm, p.PID)}
					byID[id] = t
				}
				t.wchar += p.WChar
				t.rchar += p.RChar
				t.write += p.WriteBytes
			}
		}
	}
	var before, after []procID
	for i := range details {
		step := &details[i]
		if !step.At.After(start) {
			before = step.processSeen
		}
		if step.At.After(end) {
			after = step.processSeen
			break
		}
	}
	for id, t := range byID {
		t.before = hasProcID(before, id)
		t.after = hasProcID(after, id)
	}
	var result []CloneWriter
	for _, t := range byID {
		if !t.before || !t.after || t.wchar < cloneWCharMin || t.write >= (t.wchar+9)/10 {
			continue
		}
		result = append(result, CloneWriter{Name: t.name, WChar: t.wchar, RChar: t.rchar, WriteBytes: t.write})
	}
	slices.SortFunc(result, func(a, b CloneWriter) int {
		if a.WChar > b.WChar {
			return -1
		}
		if a.WChar < b.WChar {
			return 1
		}
		return strings.Compare(a.Name, b.Name)
	})
	if len(result) <= 1 {
		return result, 0
	}
	return []CloneWriter{result[0]}, len(result) - 1
}

func hasProcID(ids []procID, want procID) bool {
	return slices.Contains(ids, want)
}

// caseCgroupMainProcs собирает процессы cgroup и их подробности для рейтингов случая.
func caseCgroupMainProcs(sum *Culprits, processDetails map[string]ProcessDetails) (map[string]string, map[string]string) {
	result := make(map[string]string)
	byPath := make(map[string]string)
	for _, tops := range [][]Ranked{Rank(sum.CgroupDirty, caseTop), Rank(sum.CgroupRead, caseTop), Rank(sum.CgroupIdle, caseTop)} {
		for _, item := range tops {
			path := sum.cgroupPaths[item.Name]
			procName := sum.MainProc(path)
			if procName == "" {
				continue
			}
			result[item.Name] = procName
			byPath[path] = procName
			if info, ok := sum.ProcessDetails[procName]; ok {
				processDetails[procName] = info
			}
		}
	}
	return result, byPath
}

// fillCasePageGauges берёт начало из первого снимка и пик по суммам листьев одного имени за каждый момент.
// Остаток — оценка: meminfo прочитан раньше листьев, и страницы могли измениться между чтениями.
func fillCasePageGauges(c *Culprit, details []Step, from time.Time) {
	if len(details) == 0 {
		return
	}
	start := details[0]
	if start.CgroupPageTotals != nil {
		dirty := map[string]int64{}
		for i := range start.Cgroups {
			g := &start.Cgroups[i]
			dirty[CgroupName(g.Path)] += g.FileDirty
		}
		c.CgroupDirtyPages = Rank(dirty, caseTop)
		if start.CgroupPageTotals.Complete {
			unowned := max(int64(0), start.Dirty+start.Writeback-start.CgroupPageTotals.Dirty-start.CgroupPageTotals.Writeback)
			c.UnownedDirtyWriteback = &unowned
			c.CgroupPagesSkipped = start.CgroupPageTotals.Skipped
		}
	}
	peak := map[string]int64{}
	for i := range details {
		s := &details[i]
		if s.At.Before(from) || s.CgroupPageTotals == nil {
			continue
		}
		at := map[string]int64{}
		for j := range s.Cgroups {
			g := &s.Cgroups[j]
			at[CgroupName(g.Path)] += g.FileWriteback
		}
		for name, value := range at {
			peak[name] = max(peak[name], value)
		}
	}
	c.CgroupWriteback = Rank(peak, caseTop)
}

func btrfsCommitMaxForCase(series *Series, start, end time.Time) int64 {
	var longest int64
	series.VisitSince(start.Truncate(time.Second), func(sec MachineSecond) {
		for _, duration := range []int64{sec.BtrfsCommitCurMS, sec.BtrfsCommitLastMS} {
			if duration > 0 && BtrfsCommitOverlaps(sec.At, duration, start, end) {
				longest = max(longest, duration)
			}
		}
	})
	return longest
}

// BtrfsCommitOverlaps treats a sampled commit as spanning its measured duration plus the sysfs poll uncertainty.
func BtrfsCommitOverlaps(at time.Time, durationMS int64, start, end time.Time) bool {
	commitStart := at.Add(-time.Duration(durationMS)*time.Millisecond - time.Second)
	commitEnd := at.Add(time.Second)
	return commitStart.Before(end) && commitEnd.After(start)
}

// resolveCaseMain assigns one cause to the case: kernel writeback, a cgroup waiting while the disk is mostly idle,
// or the cgroup with the most process writes plus reads. Reports and routing consume this same Main.
func resolveCaseMain(c *Case, sum *Culprits, wrappers []string) {
	if c.Culprits == nil || sum == nil {
		return
	}
	c.Waiting = false
	main := c.Culprits.Main
	windowMS := c.Culprits.IdleWindowMS
	if windowMS <= 0 {
		// Старые строки журнала не хранят окно деталей; восстановим номинальные 5 с контекста и хвоста.
		windowMS = c.DurMS + 5_000 + 5_000 + 300 + 200
	}
	if !c.Quiet && !c.Capped && !c.NeighborHarm && c.DurMS > 0 && c.BusyMS*100 < c.DurMS*waitDiskBusyPercent && c.BusyMS < freezeBusyMS &&
		c.MemFullMS*100 < c.DurMS*waitMemoryFullPercent {
		if waiting := Rank(sum.cgroupIdle, 1); len(waiting) > 0 && waiting[0].Value*100 >= windowMS*waitIdleWindowPercent {
			main = waiting[0].Name
			c.Waiting = main != ""
		}
	}
	writeFromIOStat := false
	if !c.Waiting && c.Culprits.KernelOver() {
		main, writeFromIOStat = kernelWritebackMain(c.Culprits, sum)
	}
	if main == c.Culprits.Main {
		if writeFromIOStat {
			c.Culprits.MainValue, _, c.Culprits.MainRead = cgroupMetrics(sum, main)
			c.Culprits.MainWrite = sum.ioStatWrite(c.Culprits.CgroupWrite, main)
		}
		return
	}
	c.Culprits.Main = main
	c.Sudo, c.Culprits.MainIOWrite = nil, 0
	c.Culprits.GraftKind, c.Culprits.ParentChain = "", nil
	c.Culprits.MainValue, c.Culprits.MainWrite, c.Culprits.MainRead = cgroupMetrics(sum, main)
	if writeFromIOStat {
		c.Culprits.MainWrite = sum.ioStatWrite(c.Culprits.CgroupWrite, main)
	}
	c.Culprits.MainProc, c.Culprits.MainLeafProc = sum.MainProc(main), sum.LeafProc(main, wrappers)
	if c.Culprits.MainProc == "" && filepath.IsAbs(main) {
		c.Culprits.MainProc = c.Culprits.CgroupMainProcPath[main]
	}
	if info, ok := sum.ProcessDetails[c.Culprits.MainProc]; ok {
		c.Culprits.ProcessDetails[c.Culprits.MainProc] = info
	}
}

func kernelWritebackMain(cul *Culprit, sum *Culprits) (string, bool) {
	if cul.SnapshotDeletion() {
		return "", false
	}
	if owner := kernelDirtyWritebackOwner(Rank(sum.CgroupDirty, 2), cul.CgroupWrite, cul.CgroupOwn); owner != "" {
		path, _ := writebackPath(cul, sum, owner, sum.cgroupWrite)
		return path, false
	}
	dirty := Rank(sum.CgroupDirty, 2)
	if writer, ok := strongWritebackCgroup(cul.CgroupWrite, cul.CgroupOwn, dirtyValue(dirty, 0)); ok {
		return writebackPath(cul, sum, writer, sum.cgroupIOWrite)
	}
	return "", false
}

// writebackPath — cgroup, которую отображает имя name: её полный путь, у тёзок — по замерам записи. При пересчёте сводки
// замеров по путям нет: путь — выбранный при записи случая, false — меры случая уже по нему.
func writebackPath(cul *Culprit, sum *Culprits, name string, writes map[string]int64) (string, bool) {
	if sum.cgroupPaths[name] != "" {
		return sum.cgroupPaths[name], true
	}
	if sum.cgroupIOWrite == nil {
		if cul.WriterPath != "" && CgroupName(cul.WriterPath) == name {
			return cul.WriterPath, false
		}
		return name, true
	}
	if path := sum.writerPath(name, writes); path != "" {
		cul.WriterPath = path
		return path, true
	}
	return name, true
}

func kernelDirtyWritebackOwner(dirty, writes []Ranked, own map[string]int64) string {
	if len(dirty) > 0 && dirty[0].Value >= writebackOwnerMin && dirty[0].Value >= 2*dirtyValue(dirty, 1) &&
		dirty[0].Value >= maxOtherCgroupWrite(writes, own, dirty[0].Name) {
		return dirty[0].Name
	}
	return ""
}

// ioStatWrite — запись cgroup по io.stat: по пути, а в сумме из сводки — по отображаемому имени.
func (c *Culprits) ioStatWrite(items []Ranked, main string) int64 {
	if v, ok := c.cgroupIOWrite[main]; ok {
		return v
	}
	return cgroupIOStatWrite(items, main)
}

func cgroupIOStatWrite(items []Ranked, main string) int64 {
	name := main
	if filepath.IsAbs(main) {
		name = CgroupName(main)
	}
	for _, item := range items {
		if item.Name == name {
			return item.Value
		}
	}
	return 0
}

func cgroupMetrics(sum *Culprits, path string) (total, write, read int64) {
	if !filepath.IsAbs(path) {
		write, read = sum.CgroupDirty[path], sum.CgroupRead[path]
		return write + read, write, read
	}
	return sum.cgroupTotal[path], sum.cgroupWrite[path], sum.cgroupRead[path]
}

func dirtyValue(items []Ranked, i int) int64 {
	if i >= 0 && i < len(items) {
		return items[i].Value
	}
	return 0
}

func maxOtherCgroupWrite(items []Ranked, own map[string]int64, owner string) int64 {
	var maxWrite int64
	for _, item := range items {
		if item.Name != owner {
			value := item.Value
			if FsyncOverage(value, own[item.Name]) {
				value = own[item.Name]
			}
			maxWrite = max(maxWrite, value)
		}
	}
	return maxWrite
}

// strongWritebackCgroup finds an io.stat writer only when its volume and margin support attribution.
// The effective value discounts known btrfs fsync overage using the same evidence as the report.
func strongWritebackCgroup(items []Ranked, own map[string]int64, dirtyTop int64) (string, bool) {
	var first, second Ranked
	for _, item := range items {
		value := item.Value
		if FsyncOverage(value, own[item.Name]) {
			value = own[item.Name]
		}
		if value <= 0 {
			continue
		}
		candidate := Ranked{Name: item.Name, Value: value}
		if first.Name == "" || candidate.Value > first.Value || candidate.Value == first.Value && candidate.Name < first.Name {
			second, first = first, candidate
		} else if second.Name == "" || candidate.Value > second.Value || candidate.Value == second.Value && candidate.Name < second.Name {
			second = candidate
		}
	}
	if first.Name == "" || first.Value < writebackOwnerMin || first.Value < 2*second.Value || first.Value < dirtyTop {
		return "", false
	}
	return first.Name, true
}

func cgroupNameOrPath(paths map[string]string, name string) string {
	if path := paths[name]; path != "" {
		return path
	}
	// Сохраняем отображаемое имя, если путь не записан или имя общее для нескольких путей.
	return name
}

// knownCgroupPaths uses only the paths recorded in this case, including evidence of names shared by several paths.
func (c *Culprit) knownCgroupPaths() map[string]string {
	paths := make(map[string]string, len(c.CgroupPaths)+1)
	for name, path := range c.CgroupPaths {
		if path == "" {
			paths[name] = ""
		}
		rememberCgroupPath(paths, path)
	}
	rememberCgroupPath(paths, c.Main)
	for path := range c.CgroupMainProcPath {
		rememberCgroupPath(paths, path)
	}
	for _, item := range c.CgroupIdlePath {
		rememberCgroupPath(paths, item.Name)
	}
	return paths
}

// CgroupPath returns the unique full path recorded for a displayed name in the case.
func (c *Culprit) CgroupPath(name string) string {
	return c.knownCgroupPaths()[name]
}

// FsyncOverage is the known btrfs transaction commit that io.stat charges to an fsync caller.
// The report uses the same predicate to annotate the excess in its cgroup write list.
func FsyncOverage(write, own int64) bool {
	return own > 0 && write > ioFsyncShare*own && write-own > ioFsyncMin
}

// ReattributeCases reapplies current attribution rules to stored summaries, whose detailed steps may have expired.
// It reads only fields persisted in the case journal and does not modify the journal.
func ReattributeCases(cases []Case) {
	for i := range cases {
		c := &cases[i]
		if c.Culprits == nil {
			continue
		}
		sum := Culprits{CgroupDirty: map[string]int64{}, CgroupRead: map[string]int64{}, cgroupIdle: map[string]int64{}, cgroupPaths: c.Culprits.knownCgroupPaths(),
			cgroupTotal: map[string]int64{}, cgroupWrite: map[string]int64{}, cgroupRead: map[string]int64{},
			ProcessDetails: c.Culprits.ProcessDetails}
		for _, item := range c.Culprits.CgroupDirty {
			sum.CgroupDirty[item.Name] = item.Value
			if path := sum.cgroupPaths[item.Name]; path != "" {
				sum.cgroupWrite[path] = item.Value
				sum.cgroupTotal[path] = item.Value
			}
		}
		for _, item := range c.Culprits.CgroupRead {
			sum.CgroupRead[item.Name] = item.Value
			if path := sum.cgroupPaths[item.Name]; path != "" {
				sum.cgroupRead[path] = item.Value
				sum.cgroupTotal[path] += item.Value
			}
		}
		if len(c.Culprits.CgroupIdlePath) > 0 {
			for _, item := range c.Culprits.CgroupIdlePath {
				sum.cgroupIdle[item.Name] = item.Value
			}
		} else {
			for _, item := range c.Culprits.CgroupIdle {
				// Старая сводка складывала ожидание тёзок под одно имя: у имени нескольких путей это сумма, а не
				// ожидание одной группы — за «ожидание» её не принимаем.
				if path, ok := sum.cgroupPaths[item.Name]; ok && path == "" {
					continue
				}
				sum.cgroupIdle[cgroupNameOrPath(sum.cgroupPaths, item.Name)] = item.Value
			}
		}
		// Сохраняем неоднозначность даже после смены главной с полного пути на отображаемое имя.
		c.Culprits.CgroupPaths = sum.cgroupPaths
		resolveCaseMain(c, &sum, nil)
		if !filepath.IsAbs(c.Culprits.Main) {
			c.Culprits.MainProc = ""
			c.Culprits.GraftKind, c.Culprits.ParentChain = "", nil
		}
		if c.Culprits.MainProc == "" {
			c.Culprits.MainLeafProc = "" // лист без корня остался от прежней главной
		}
	}
}

// Close при остановке закрывает идущий случай и отдаёт все ждущие с тем, что есть в буфере.
func (r *Recorder) Close() []Case {
	if r.open != nil {
		r.waiting = append(r.waiting, r.open.toCase())
		r.open = nil
	}
	return r.ready(farFuture)
}

// farFuture — позже конца любого случая.
var farFuture = time.Unix(math.MaxInt64>>1, 0)

// Dump — ручной снимок буфера в dir/manual-<at>.jsonl. Файл появляется под этим именем, когда
// записан целиком; Wait — дождаться этого.
func (r *Recorder) Dump(dir string, at time.Time) *Snapshot {
	return startSnapshot(dir, at, r.ring.Records())
}

// quietCase — простой без обмена с диском и не простой памяти (Case.Quiet).
func quietCase(c *Case, quietBytes int64) bool {
	if quietBytes == 0 || c.DurMS <= 0 {
		return false
	}
	return c.ReadB+c.WriteB < quietBytes && 2*c.MemFullMS < c.DurMS
}
