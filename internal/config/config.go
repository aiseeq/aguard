// Package config — единый конфиг aguard (~/.config/aguard/config.toml):
// общие поля (лид, админы пространств) и разделы наблюдателей [orphans], [tmp],
// [memory], [restart], [waits], [agentwaits], [compact], [disk], [said], [bgtask], [cpu], [remote], [codex]. Перечитывается каждый проход.
package config

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/aiseeq/aguard/internal/agentdata"
	"github.com/aiseeq/aguard/internal/agentwait"
	"github.com/aiseeq/aguard/internal/bgtask"
	"github.com/aiseeq/aguard/internal/btrfswatch"
	ceilingwatch "github.com/aiseeq/aguard/internal/ceiling"
	"github.com/aiseeq/aguard/internal/codexwatch"
	"github.com/aiseeq/aguard/internal/cpuwatch"
	"github.com/aiseeq/aguard/internal/disk"
	"github.com/aiseeq/aguard/internal/forkguard"
	"github.com/aiseeq/aguard/internal/guiwatch"
	"github.com/aiseeq/aguard/internal/iowatch"
	"github.com/aiseeq/aguard/internal/liveness"
	"github.com/aiseeq/aguard/internal/memwatch"
	"github.com/aiseeq/aguard/internal/night"
	"github.com/aiseeq/aguard/internal/orphans"
	"github.com/aiseeq/aguard/internal/policy"
	"github.com/aiseeq/aguard/internal/pressuredelete"
	"github.com/aiseeq/aguard/internal/prune"
	"github.com/aiseeq/aguard/internal/queue"
	"github.com/aiseeq/aguard/internal/record"
	"github.com/aiseeq/aguard/internal/remotebroken"
	"github.com/aiseeq/aguard/internal/restart"
	"github.com/aiseeq/aguard/internal/said"
	"github.com/aiseeq/aguard/internal/selinux"
	"github.com/aiseeq/aguard/internal/sigguard"
	"github.com/aiseeq/aguard/internal/transcriptrotate"
	"github.com/aiseeq/aguard/internal/waits"
)

// Config — весь конфиг.
type Config struct {
	Lead     string            `toml:"lead"`      // имя сессии лида
	SendAuth bool              `toml:"send_auth"` // слать peerToken первой строкой
	Admins   map[string]string `toml:"admins"`    // префикс cwd сессии -> имя админа пространства

	Orphans     orphans.Config    `toml:"orphans"`      // процессы умерших сессий (бывший procguard)
	Tmp         policy.Config     `toml:"tmp"`          // записи в /tmp (бывший tmpguard)
	Remove      RemoveConfig      `toml:"remove"`       // общее пакетное удаление с ожиданием давления
	AgentWrites AgentWritesConfig `toml:"agent_writes"` // дневная сводка новых записей агентов вне структуры
	Memory      memwatch.Config   `toml:"memory"`       // пики памяти сессий
	Restart     restart.Config    `toml:"restart"`      // можно ли cl перезапустить сессию
	Waits       waits.Config      `toml:"waits"`        // отказы и ожидания агентов по транскриптам
	// Agentwaits — ожидания, которые агенты заводят сами: циклы sleep, wfor, фоновые команды, ответы сессий.
	Agentwaits agentwait.Config `toml:"agentwaits"`
	// Compact — своё сжатие сессий в простое, пока кэш подсказки жив.
	Compact          restart.CompactConfig   `toml:"compact"`
	Disk             disk.Config             `toml:"disk"`       // рост папок кэшей и состояний, остатки временного
	Btrfs            btrfswatch.Config       `toml:"btrfs"`      // запас Btrfs, заполнение метаданных и квоты
	ClaudeTmp        prune.Config            `toml:"claude_tmp"` // уборка старых scratchpad-сессий
	AgentData        agentdata.Config        `toml:"agent_data"` // уборка записей ticket/ и month/
	Said             said.Config             `toml:"said"`       // указатель сказанного пользователем
	Bgtask           bgtask.Config           `toml:"bgtask"`     // забытые фоновые задачи Bash: письмо владельцу
	Cpu              cpuwatch.Config         `toml:"cpu"`        // перегрузка процессора ноута и PC: письмо тем, чья она
	IO               iowatch.Config          `toml:"io"`         // телеметрия диска, свопа и фризов
	GUI              guiwatch.Config         `toml:"gui"`        // потоки графического интерфейса
	Remote           remotebroken.Config     `toml:"remote"`     // сломанный путь graft на PC: письмо владельцу и сводка лиду
	Codex            codexwatch.Config       `toml:"codex"`      // недельный лимит Codex: журнал прогноза 100%, сброс по «да» на окно
	TranscriptRotate transcriptrotate.Config `toml:"transcript_rotate"`
	Queue            queue.Config            `toml:"queue"`
	Night            night.Config            `toml:"night"` // Сон, Дайджест и окна доверия
	Liveness         liveness.Config         `toml:"liveness"`
	Sigguard         sigguard.Config         `toml:"sigguard"`
	Selinux          selinux.Config          `toml:"selinux"`
	Ceiling          ceilingwatch.Config     `toml:"ceiling"`
	Quiet            QuietConfig             `toml:"quiet"`
	Forkguard        ForkguardConfig         `toml:"forkguard"`
}

// RemoveConfig задаёт общие параметры пакетных удалений. По замеру 15.12:
// 2000 файлов, Dirty+Writeback < 64 МиБ, PSI io full avg10 < 1%, ожидание до 30 с.
type RemoveConfig struct {
	BatchFiles   int             `toml:"batch_files"`
	DirtyBytes   policy.Size     `toml:"dirty_writeback"`
	PSIFullAvg10 float64         `toml:"psi_io_full_avg10"`
	WaitMax      policy.Duration `toml:"wait_max"`
}

func (c RemoveConfig) Validate() error {
	if c.BatchFiles <= 0 || c.DirtyBytes < 0 || c.PSIFullAvg10 < 0 || c.WaitMax.D() < 0 {
		return errors.New("remove: batch_files > 0, dirty_writeback, psi_io_full_avg10 и wait_max не меньше нуля")
	}
	return nil
}

func (c RemoveConfig) Engine() pressuredelete.Config {
	return pressuredelete.Config{BatchFiles: c.BatchFiles, DirtyBytes: int64(c.DirtyBytes), PSIFullAvg10: c.PSIFullAvg10, WaitMax: c.WaitMax.D()}
}

// AgentWritesConfig управляет локальным журналом новых агентских записей.
type AgentWritesConfig struct {
	Mode     string          `toml:"mode"` // log — писать дневную сводку; off — выключить
	Interval policy.Duration `toml:"interval"`
	// MinAge — сколько запись должна прожить от создания, чтобы попасть в сводку:
	// временные записи (go-build*, файлы на минуты) в неё не идут. 0 — без порога.
	MinAge policy.Duration `toml:"min_age"`
}

func (c AgentWritesConfig) Validate() error {
	if c.Mode != "log" && c.Mode != "off" {
		return errors.New("agent_writes.mode = log или off")
	}
	if c.Interval.D() <= 0 {
		return errors.New("agent_writes.interval должен быть > 0")
	}
	if c.MinAge.D() < 0 || c.MinAge.D() > 12*time.Hour {
		return errors.New("agent_writes.min_age должен быть от 0 до 12h")
	}
	return nil
}

type ForkguardConfig struct {
	Lead      string          `toml:"-"`
	Mode      string          `toml:"mode"`
	Interval  policy.Duration `toml:"interval"`
	Window    policy.Duration `toml:"window"`
	Hard      int64           `toml:"hard"`
	Floor     int64           `toml:"floor"`
	Rise      int64           `toml:"rise"`
	Slice     string          `toml:"slice"`
	SliceWarn int64           `toml:"slice_warn"`
	PC        string          `toml:"-"`
}

func (c ForkguardConfig) Validate() error {
	if c.Mode != "log" && c.Mode != "act" {
		return errors.New("forkguard.mode = log или act")
	}
	if c.Interval.D() <= 0 || c.Window.D() <= 0 || c.Hard <= 0 || c.Floor <= 0 || c.Rise <= 0 || c.Slice == "" || c.SliceWarn < 1 || c.SliceWarn > 100 {
		return errors.New("forkguard: interval, window, hard, floor, rise, slice заданы; slice_warn от 1 до 100")
	}
	return nil
}

func (c ForkguardConfig) EngineConfig() forkguard.Config {
	return forkguard.Config{Window: c.Window.D(), Hard: c.Hard, Floor: c.Floor, Rise: c.Rise, SliceWarn: c.SliceWarn}
}

// LoadForkguard reads only the forkguard table; unrelated observer settings cannot block its sampler.
func LoadForkguard(path string) (ForkguardConfig, error) {
	c := ForkguardConfig{Lead: "lead", Mode: "log", Interval: policy.Duration(time.Second), Window: policy.Duration(10 * time.Second), Hard: 3500, Floor: 1500, Rise: 1000, Slice: "agents.slice", SliceWarn: 80}
	c.PC = cpuwatch.DefaultHosts()[0]
	b, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return c, fmt.Errorf("config: %w", err)
	}
	if err == nil {
		var partial struct {
			Lead      string          `toml:"lead"`
			Forkguard ForkguardConfig `toml:"forkguard"`
			CPU       struct {
				Hosts []string `toml:"hosts"`
			} `toml:"cpu"`
		}
		partial.Lead = c.Lead
		partial.Forkguard = c
		md, err := toml.Decode(string(b), &partial)
		if err != nil {
			return c, fmt.Errorf("%s [forkguard]: %w", path, err)
		}
		// опечатка в своём разделе — ошибка, как в общем конфиге; чужие разделы сторожа не касаются
		for _, k := range md.Undecoded() {
			if len(k) > 0 && k[0] == "forkguard" {
				return c, fmt.Errorf("%s: неизвестный ключ %s", path, k.String())
			}
		}
		c = partial.Forkguard
		c.Lead = partial.Lead
		hosts := partial.CPU.Hosts
		if len(hosts) == 0 {
			hosts = cpuwatch.DefaultHosts()
		}
		c.PC = hosts[0]
	}
	return c, c.Validate()
}

// QuietConfig — окна тишины писем: после загрузки машины и ночное для писем о перегрузке и фризах.
type QuietConfig struct {
	AfterBoot policy.Duration `toml:"after_boot"`
	Overload  string          `toml:"overload"` // местное окно ЧЧ:ММ-ЧЧ:ММ каждую ночь; пусто — без окна
}

// QuietOverload — пользователь 22.12.2026 (tl 091a6f8b:1649): «дефолтное время для суровых действий с 2 до 9 ночи.
// Давай ещё сделаем так, чтобы в это время не триггерились алерты, которые следят за перегрузкой системы, фризами».
const QuietOverload = "02:00-09:00"

func (c QuietConfig) Validate() error {
	if c.AfterBoot.D() < 0 {
		return fmt.Errorf("quiet.after_boot должен быть не меньше нуля")
	}
	if c.Overload != "" && !prune.ValidWindow(c.Overload) {
		return fmt.Errorf("quiet.overload = %q: ожидается ЧЧ:ММ-ЧЧ:ММ", c.Overload)
	}
	return nil
}

// Path — путь конфига в домашней папке.
func Path(home string) string { return filepath.Join(home, ".config", "aguard", "config.toml") }

// Default — значения по умолчанию.
func Default(home string) Config {
	return Config{
		Lead: "lead",
		Admins: map[string]string{
			filepath.Join(home, "work"): "work-admin",
			filepath.Join(home, "git"):  "git-admin",
		},
		Orphans:          orphans.Default(home),
		Tmp:              policy.Default(home),
		Remove:           RemoveConfig{BatchFiles: 2000, DirtyBytes: 64 << 20, PSIFullAvg10: 1, WaitMax: policy.Duration(30 * time.Second)},
		AgentWrites:      AgentWritesConfig{Mode: "log", Interval: policy.Duration(5 * time.Minute), MinAge: policy.Duration(30 * time.Minute)},
		Memory:           memwatch.Default(),
		Restart:          restart.Default(home, record.RuntimeDir()),
		Waits:            waits.Default(),
		Agentwaits:       agentwait.Default(),
		Compact:          restart.DefaultCompact(),
		Disk:             disk.Default(),
		Btrfs:            btrfswatch.Default(),
		ClaudeTmp:        prune.Config{Mode: prune.ModeLog, OutsideMode: prune.ModeLog, Age: policy.Duration(7 * 24 * time.Hour), Window: prune.DefaultWindow},
		AgentData:        agentdata.Config{Mode: agentdata.ModeLog, MonthAge: policy.Duration(30 * 24 * time.Hour), TicketAge: policy.Duration(14 * 24 * time.Hour), TrashAge: policy.Duration(7 * 24 * time.Hour), Window: "00:00-01:40"},
		Said:             said.Default(),
		Bgtask:           bgtask.Default(),
		Cpu:              cpuwatch.Default(home),
		IO:               ioDefault(),
		GUI:              guiwatch.Default(),
		Remote:           remotebroken.Default(home),
		Codex:            codexwatch.Default(home),
		TranscriptRotate: transcriptrotate.Default(),
		Queue:            queue.Default(home),
		Night:            night.Default(home),
		Liveness:         liveness.Default(),
		Sigguard:         sigguard.Default(),
		Selinux:          selinux.Default(),
		Ceiling:          ceilingwatch.Default(),
		Quiet:            QuietConfig{AfterBoot: policy.Duration(45 * time.Minute), Overload: QuietOverload},
		Forkguard:        ForkguardConfig{Mode: "log", Interval: policy.Duration(time.Second), Window: policy.Duration(10 * time.Second), Hard: 3500, Floor: 1500, Rise: 1000, Slice: "agents.slice", SliceWarn: 80},
	}
}

// ioDefault — раздел [io] по умолчанию с сокетом в $XDG_RUNTIME_DIR.
func ioDefault() iowatch.Config {
	c := iowatch.Default()
	c.Socket = iowatch.DefaultSocket(record.RuntimeDir())
	return c
}

// Load читает конфиг поверх значений по умолчанию; нет файла — значения по
// умолчанию. Неизвестный ключ — ошибка: опечатка не должна молча менять режим.
func Load(path, home string, uid int) (Config, error) {
	c := Default(home)
	b, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return c, fmt.Errorf("конфиг: %w", err)
	}
	if err == nil {
		admins := c.Admins
		c.Admins = nil // [admins] в файле заменяет список по умолчанию, а не дополняет его
		md, err := toml.Decode(string(b), &c)
		if c.Admins == nil {
			c.Admins = admins
		}
		if err != nil {
			return c, fmt.Errorf("%s: %w", path, err)
		}
		if und := md.Undecoded(); len(und) > 0 {
			keys := make([]string, len(und))
			for i, k := range und {
				keys[i] = k.String()
			}
			return c, fmt.Errorf("%s: неизвестные ключи: %s", path, strings.Join(keys, ", "))
		}
	}
	if err := c.Quiet.Validate(); err != nil {
		return c, err
	}
	return c, c.finish(home, uid)
}

// finish раздаёт общие поля разделам и проверяет их.
func (c *Config) finish(home string, uid int) error {
	if err := c.Remove.Validate(); err != nil {
		return err
	}
	admins := make(map[string]string, len(c.Admins))
	for k, v := range c.Admins {
		admins[policy.ExpandHome(k, home)] = v
	}
	c.Admins = admins
	c.Orphans.Lead, c.Orphans.SendAuth, c.Orphans.Admins = c.Lead, c.SendAuth, maps.Clone(admins)
	c.Tmp.Lead, c.Tmp.SendAuth, c.Tmp.Escalation.Admins = c.Lead, c.SendAuth, maps.Clone(admins)
	c.Tmp.Remove = c.Remove.Engine()
	c.Bgtask.SendAuth = c.SendAuth
	c.Cpu.Lead, c.Cpu.SendAuth = c.Lead, c.SendAuth
	c.Disk.Lead, c.Disk.SendAuth = c.Lead, c.SendAuth
	c.Disk.ScratchLife = 2 * c.ClaudeTmp.Age.D()
	c.Btrfs.Lead, c.Btrfs.SendAuth = c.Lead, c.SendAuth
	c.IO.Lead, c.IO.SendAuth = c.Lead, c.SendAuth
	c.IO.BtrfsSysfsRoot, c.IO.Home = c.Btrfs.SysfsRoot, home
	c.IO.Socket = policy.ExpandHome(c.IO.Socket, home)
	c.IO.Tk = policy.ExpandHome(c.IO.Tk, home)
	c.Disk.Tk = c.IO.Tk // тикеты хозяевам disk — тем же tk
	c.Remote.Lead, c.Remote.SendAuth = c.Lead, c.SendAuth
	c.Codex.Lead, c.Codex.SendAuth = c.Lead, c.SendAuth
	c.Night.Lead, c.Night.SendAuth = c.Lead, c.SendAuth
	c.Liveness.Lead, c.Liveness.SendAuth = c.Lead, c.SendAuth
	c.Sigguard.Lead, c.Sigguard.SendAuth = c.Lead, c.SendAuth
	c.Selinux.Lead, c.Selinux.SendAuth = c.Lead, c.SendAuth
	if err := c.Orphans.Compile(home); err != nil {
		return fmt.Errorf("orphans: %w", err)
	}
	if err := c.Tmp.Validate(home); err != nil {
		return fmt.Errorf("tmp: %w", err)
	}
	if err := c.Memory.Validate(uid); err != nil {
		return fmt.Errorf("memory: %w", err)
	}
	if err := c.Restart.Validate(home); err != nil {
		return err
	}
	if err := c.Waits.Validate(); err != nil {
		return fmt.Errorf("waits: %w", err)
	}
	if err := c.Agentwaits.Validate(); err != nil {
		return fmt.Errorf("agentwaits: %w", err)
	}
	if err := c.Disk.Validate(home); err != nil {
		return err
	}
	if c.Btrfs.Interval.D() < time.Minute || c.Btrfs.UnallocatedMin <= 0 || c.Btrfs.MetadataUnallocatedMax <= c.Btrfs.UnallocatedMin || c.Btrfs.MetadataPercent < 1 || c.Btrfs.MetadataPercent > 99 || c.Btrfs.SysfsRoot == "" {
		return errors.New("btrfs: interval >= 1m, пороги места положительны, metadata_percent от 1 до 99, sysfs_root задан")
	}
	if err := c.finishClaudeTmp(home); err != nil {
		return err
	}
	if err := c.finishAgentData(home); err != nil {
		return err
	}
	return c.finishRemaining(home)
}

func (c *Config) finishAgentData(home string) error {
	if c.AgentData.Root == "" {
		c.AgentData.Root = filepath.Join(home, "agent-data")
	}
	if c.AgentData.Home == "" {
		c.AgentData.Home = home
	}
	if c.AgentData.Window == "" {
		c.AgentData.Window = "00:00-01:40"
	}
	if c.AgentData.Mode != agentdata.ModeLog && c.AgentData.Mode != agentdata.ModeAct {
		return fmt.Errorf("agent_data.mode = %q: log или act", c.AgentData.Mode)
	}
	if c.AgentData.MonthAge <= 0 || c.AgentData.TicketAge <= 0 || c.AgentData.TrashAge <= 0 {
		return errors.New("agent_data: сроки month_age, ticket_age, trash_age должны быть положительными")
	}
	if !prune.ValidWindow(c.AgentData.Window) {
		return fmt.Errorf("agent_data.window = %q: ожидается HH:MM-HH:MM", c.AgentData.Window)
	}
	return nil
}

func (c *Config) finishRemaining(home string) error {
	if err := c.TranscriptRotate.Validate(); err != nil {
		return err
	}
	if err := c.AgentWrites.Validate(); err != nil {
		return err
	}
	if err := c.Forkguard.Validate(); err != nil {
		return err
	}
	if err := c.Said.Validate(home); err != nil {
		return err
	}
	if err := c.Bgtask.Validate(); err != nil {
		return err
	}
	if err := c.Cpu.Validate(home); err != nil {
		return err
	}
	if err := c.IO.Validate(); err != nil {
		return fmt.Errorf("io: %w", err)
	}
	if err := c.GUI.Validate(); err != nil {
		return fmt.Errorf("gui: %w", err)
	}
	if err := c.Remote.Validate(home); err != nil {
		return fmt.Errorf("remote: %w", err)
	}
	if err := c.Codex.Validate(home); err != nil {
		return fmt.Errorf("codex: %w", err)
	}
	if err := c.Queue.Validate(home); err != nil {
		return err
	}
	if err := c.Night.Validate(home); err != nil {
		return err
	}
	if err := c.Liveness.Validate(home); err != nil {
		return err
	}
	if err := c.Selinux.Validate(); err != nil {
		return fmt.Errorf("selinux: %w", err)
	}
	if err := c.Sigguard.Validate(); err != nil {
		return fmt.Errorf("sigguard: %w", err)
	}
	if err := c.Ceiling.Validate(); err != nil {
		return fmt.Errorf("ceiling: %w", err)
	}
	return c.Compact.Validate()
}

func (c *Config) finishClaudeTmp(home string) error {
	if c.ClaudeTmp.Mode != prune.ModeLog && c.ClaudeTmp.Mode != prune.ModeAct {
		return fmt.Errorf("claude_tmp.mode = %q: log или act", c.ClaudeTmp.Mode)
	}
	if c.ClaudeTmp.OutsideMode != prune.ModeLog && c.ClaudeTmp.OutsideMode != prune.ModeAct {
		return fmt.Errorf("claude_tmp.outside_mode = %q: log или act", c.ClaudeTmp.OutsideMode)
	}
	if c.ClaudeTmp.Age.D() < 24*time.Hour {
		return errors.New("claude_tmp.age >= 24h")
	}
	c.ClaudeTmp.Window = prune.DefaultWindow
	c.ClaudeTmp.Home = home
	c.ClaudeTmp.Root = filepath.Join(home, ".cache", "claude-tmp", "claude-1000")
	c.ClaudeTmp.Projects = filepath.Join(home, ".claude", "projects")
	return nil
}
