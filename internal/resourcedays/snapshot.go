// Package resourcedays accounts for non-overlapping cgroup usage by local day.
package resourcedays

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"github.com/aiseeq/aguard/internal/iowatch"
)

// RawGroup carries kernel text so both collectors use the same parsers.
type RawGroup struct {
	Inode        uint64
	CPU, RAM, IO *string
}

// Raw is the tree at one instant. Missing controllers are distinct from zero.
type Raw struct {
	Boot, Stat string
	Disks      [][]string
	Groups     map[string]RawGroup
	Ended      string // вывод EndedArgs: итоги закрытых областей
}

// Snapshot stores the baseline, including resolved owners for surviving groups.
type Snapshot struct {
	Boot   string
	Busy   int64
	Disks  [][]string
	Groups map[string]Group
	//nolint:json-ignored-field-lost-in-roundtrip Итоги каждый проход читаются из журнала заново, сохранённые дали бы двойной счёт.
	Ended map[string]End `json:"-"` // закрытые unit за окно журнала; nil — журнал не прочитан
}

// End — итог закрытого unit: весь его CPU за жизнь, мкс, и подпись при запуске.
type End struct {
	CPU         int64
	Description string
}

const (
	unitStarted  = "39f53479d3a045ac8e11786248231fbf"
	unitConsumed = "ae8f7b866b0347b9af31fe1c80b127c0"
)

// EndedArgs — аргументы journalctl: запуски и итоги («Consumed … CPU time») областей и служб пользователя. Окно с
// запасом на пропущенные снимки: повторно прочитанный итог второй раз не считается.
var EndedArgs = []string{"--user", "--since", "-10min", "--no-pager", "-o", "json", "--output-fields=MESSAGE,MESSAGE_ID,USER_UNIT,CPU_USAGE_NSEC",
	"MESSAGE_ID=" + unitStarted, "MESSAGE_ID=" + unitConsumed}

// parseEnded — последний итог каждого unit.
func parseEnded(journal string) (map[string]End, error) {
	if journal == "" {
		return nil, nil
	}
	started, ended := map[string]string{}, map[string]End{}
	for line := range strings.Lines(journal) {
		var e struct {
			ID      string `json:"MESSAGE_ID"`
			Message any    `json:"MESSAGE"` // с непечатным знаком journalctl отдаёт массив байтов
			Unit    string `json:"USER_UNIT"`
			CPU     string `json:"CPU_USAGE_NSEC"`
		}
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			return nil, fmt.Errorf("журнал закрытых областей: %w", err)
		}
		if e.ID == unitStarted {
			message, _ := e.Message.(string)
			started[e.Unit] = strings.TrimSuffix(strings.TrimPrefix(message, "Started "+e.Unit+" - "), ".")
			delete(ended, e.Unit) // итог прошлого запуска к новому не относится
			continue
		}
		if e.Unit == "" || e.CPU == "" { // учёт CPU у unit выключен
			continue
		}
		n, err := strconv.ParseInt(e.CPU, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("журнал закрытых областей, %s: %w", e.Unit, err)
		}
		ended[e.Unit] = End{CPU: n / 1000, Description: started[e.Unit]}
	}
	return ended, nil
}

type Group struct {
	Inode uint64
	CPU   int64
	RAM   *int64 `json:",omitempty"`
	IO    iowatch.DiskIO
	Owner Owner `json:",omitzero"`
}

// BusyUsec counts user, nice, system, irq, softirq and steal. Linux USER_HZ is
// 100 on both hosts. Guest time is already included in user and nice.
func BusyUsec(stat string) (int64, error) {
	line, _, _ := strings.Cut(stat, "\n")
	f := strings.Fields(line)
	if len(f) < 9 || f[0] != "cpu" {
		return 0, errors.New("нет общей строки cpu в /proc/stat")
	}
	var ticks int64
	for _, i := range []int{1, 2, 3, 6, 7, 8} {
		n, err := strconv.ParseInt(f[i], 10, 64)
		if err != nil {
			return 0, fmt.Errorf("/proc/stat cpu поле %d: %w", i, err)
		}
		if n < 0 {
			return 0, errors.New("отрицательный счётчик /proc/stat")
		}
		ticks += n
	}
	return ticks * 10000, nil
}

// Shared holders (e.g. a volume spanning two disks) cannot be charged to
// either stack. Only the underlying physical counters are independent.
func independent(disks [][]string) [][]string {
	count := map[string]int{}
	for _, stack := range disks {
		for _, id := range stack {
			count[id]++
		}
	}
	var result [][]string
	for _, stack := range disks {
		ids := slices.DeleteFunc(slices.Clone(stack), func(id string) bool { return count[id] > 1 })
		if len(ids) > 0 {
			result = append(result, ids)
		}
	}
	return result
}

func (r Raw) Parse() (Snapshot, error) {
	busy, err := BusyUsec(r.Stat)
	if err != nil {
		return Snapshot{}, err
	}
	if r.Boot == "" || r.Groups["/"].Inode == 0 {
		return Snapshot{}, errors.New("нет boot_id или корня cgroup")
	}
	s := Snapshot{Boot: r.Boot, Busy: busy, Disks: independent(r.Disks), Groups: make(map[string]Group, len(r.Groups))}
	for path, raw := range r.Groups {
		if raw.Inode == 0 || raw.CPU == nil || !filepath.IsAbs(path) || filepath.Clean(path) != path || r.Groups[filepath.Dir(path)].Inode == 0 {
			return Snapshot{}, fmt.Errorf("неполная cgroup %q", path)
		}
		g := Group{Inode: raw.Inode}
		g.CPU, err = iowatch.ParseCPUStatUsage([]byte(*raw.CPU))
		if err != nil {
			return Snapshot{}, fmt.Errorf("%s/cpu.stat: %w", path, err)
		}
		if raw.RAM != nil {
			n, err := strconv.ParseInt(strings.TrimSpace(*raw.RAM), 10, 64)
			if err != nil {
				return Snapshot{}, fmt.Errorf("%s/memory.current: %w", path, err)
			}
			g.RAM = &n
		}
		if raw.IO != nil && len(s.Disks) > 0 {
			g.IO, err = iowatch.ParseDiskIO([]byte(*raw.IO), s.Disks)
			if err != nil {
				return Snapshot{}, err
			}
		}
		s.Groups[path] = g
	}
	if s.Ended, err = parseEnded(r.Ended); err != nil {
		return Snapshot{}, err
	}
	return s, nil
}

func optional(path string) (*string, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("чтение счётчика cgroup: %w", err)
	}
	return new(string(b)), nil
}

// Local reads the whole hierarchy, tolerating scopes that exit during the walk.
// ended returns the output of journalctl with EndedArgs; it runs after the walk, so a scope the walk missed is there.
// If only block device discovery fails, return the CPU and RAM snapshot with the error.
func Local(proc, root, block string, ended func() string) (Snapshot, error) {
	disks, diskErr := iowatch.PhysicalDisks(block)
	boot, err := os.ReadFile(filepath.Join(proc, "sys/kernel/random/boot_id"))
	if err != nil {
		return Snapshot{}, fmt.Errorf("загрузка машины: %w", err)
	}
	stat, err := os.ReadFile(filepath.Join(proc, "stat"))
	if err != nil {
		return Snapshot{}, fmt.Errorf("общий CPU: %w", err)
	}
	r := Raw{Boot: strings.TrimSpace(string(boot)), Stat: string(stat), Disks: disks, Groups: map[string]RawGroup{}}
	err = filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if path != root && (errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENODEV)) {
			return filepath.SkipDir
		}
		if err != nil || !d.IsDir() {
			return err
		}
		g, err := readGroup(path)
		if path != root && (errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENODEV)) {
			return filepath.SkipDir
		}
		if err != nil {
			return err
		}
		r.Groups[filepath.Join("/", strings.TrimPrefix(path, root))] = g
		return nil
	})
	if err != nil {
		return Snapshot{}, err
	}
	r.Ended = ended()
	s, err := r.Parse()
	if err != nil {
		return Snapshot{}, err
	}
	return s, diskErr
}

func readGroup(path string) (RawGroup, error) {
	info, err := os.Stat(path)
	if err != nil {
		return RawGroup{}, fmt.Errorf("inode cgroup: %w", err)
	}
	cpu, err := os.ReadFile(filepath.Join(path, "cpu.stat"))
	if err != nil {
		return RawGroup{}, fmt.Errorf("CPU cgroup: %w", err)
	}
	ram, err := optional(filepath.Join(path, "memory.current"))
	if err != nil {
		return RawGroup{}, err
	}
	io, err := optional(filepath.Join(path, "io.stat"))
	if err != nil {
		return RawGroup{}, err
	}
	end, err := os.Stat(path)
	if err != nil {
		return RawGroup{}, fmt.Errorf("проверка inode cgroup: %w", err)
	}
	if !os.SameFile(info, end) {
		return RawGroup{}, os.ErrNotExist
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return RawGroup{}, fmt.Errorf("нет inode для %s", path)
	}
	return RawGroup{Inode: st.Ino, CPU: new(string(cpu)), RAM: ram, IO: io}, nil
}
