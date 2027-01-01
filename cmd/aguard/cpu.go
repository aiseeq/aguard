// Наблюдатель cpu: серия перегрузки ноута и PC длится, пока load average за минуту выше числа потоков
// с коэффициентом настройки. На ноуте
// владельцы определяются по CPU cgroup за интервал, снимок готовых задач остаётся пояснением; после after (по умолчанию —
// с первого замера) — письма мастерам и сводка лиду, каждому адресату один раз за эпизод, между эпизодами не чаще repeat.
// Окно и отметки писем хранятся в состоянии aguard; наблюдатель ничего не снимает и не понижает.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sync"

	"strings"
	"time"

	"github.com/aiseeq/aguard/internal/cpuwatch"
	"github.com/aiseeq/aguard/internal/guide"
	"github.com/aiseeq/aguard/internal/iowatch"
	"github.com/aiseeq/aguard/internal/projectdir"
	"github.com/aiseeq/akit/v2/atomicfile"
	"github.com/aiseeq/akit/v2/proc"
	"github.com/aiseeq/akit/v2/session"
	"github.com/aiseeq/akit/v2/sessionname"
)

// sshTimeout — замер PC целиком; не успел — замера нет, окно PC ждёт следующего.
const sshTimeout = 10 * time.Second

// cpuHost — машина под наблюдением и её перегрузка.
type cpuHost struct {
	ssh         string // "" — своя машина
	root        string // локальный /proc
	cgroup      string
	cpuUsage    cpuwatch.CgroupCPU
	cpuDetailAt time.Time
	state       string // файл сохранённого окна
	win         cpuwatch.Host
	day         loadLimitDay
	pendingDays []loadLimitDay
	strays      cpuwatch.StrayWatch
	strayAt     time.Time // когда смотрели процессы без родителя
	strayBad    bool      // прошлый замер не удался: о сбое пишется раз
	spinner     spinnerWatch
	underBad    bool                      // прошлый замер недогрузки не удался: о сбое пишется раз
	under       *cpuwatch.UnderloadSample // удавшийся замер недогрузки этого прохода
}

func (h *cpuHost) findSpinners(now time.Time, s *cpuwatch.Sample, owner func(*cpuwatch.Task) cpuwatch.Owner, cfg *cpuwatch.Config) ([]cpuwatch.Spinner, error) {
	if h.ssh == "" {
		return h.spinner.find(now, h.root, s.Processes, owner, cfg)
	}
	ps := cpuwatch.RemoteProcesses(s.Tasks, now)
	return h.spinner.findProcesses(now, "", ps, owner, cfg, true)
}

type spinnerRecord struct {
	at  time.Time
	cpu float64
}

type cpuDetailBuffer struct {
	mu    sync.Mutex
	steps []iowatch.Step
}

var cpuDetailInit sync.Mutex

func (a *app) cpuDetailBuffer() *cpuDetailBuffer {
	cpuDetailInit.Lock()
	defer cpuDetailInit.Unlock()
	if a.cpuDetails == nil {
		a.cpuDetails = &cpuDetailBuffer{}
	}
	return a.cpuDetails
}

type spinnerWatch map[string]spinnerRecord

func (w *spinnerWatch) find(now time.Time, root string, ps []cpuwatch.Process, owner func(*cpuwatch.Task) cpuwatch.Owner, cfg *cpuwatch.Config) ([]cpuwatch.Spinner, error) {
	return w.findProcesses(now, root, ps, owner, cfg, false)
}

func (w *spinnerWatch) findProcesses(now time.Time, root string, ps []cpuwatch.Process, owner func(*cpuwatch.Task) cpuwatch.Owner, cfg *cpuwatch.Config, remote bool) ([]cpuwatch.Spinner, error) {
	if *w == nil {
		*w = spinnerWatch{}
	}
	seen := map[string]bool{}
	var out []cpuwatch.Spinner
	var errs []error
	for i := range ps {
		p := ps[i]
		key := fmt.Sprintf("%d:%d", p.Pid, p.Start)
		seen[key] = true
		rate := spinnerCPURate(now, p, (*w)[key], cfg)
		(*w)[key] = spinnerRecord{at: now, cpu: p.CPU}
		ok, err := spinnerProcessDetails(root, &p, rate, cfg, remote)
		if err != nil {
			if !cpuwatch.IsTransientProcessError(err) {
				errs = append(errs, fmt.Errorf("pid %d: %w", p.Pid, err))
			}
			continue
		}
		if !ok {
			continue
		}
		o := owner(&p.Task)
		if o.Master != "" {
			cmd := p.Cmdline
			if cmd == "" {
				cmd = p.Comm
			}
			out = append(out, cpuwatch.Spinner{Pid: p.Pid, Owner: o, Cmd: cmd, Age: p.Age, StartedAt: p.StartedAt, Rchar: p.Rchar, Wchar: p.Wchar})
		}
	}
	for k := range *w {
		if !seen[k] {
			delete(*w, k)
		}
	}
	return out, errors.Join(errs...)
}

func spinnerCPURate(now time.Time, p cpuwatch.Process, old spinnerRecord, cfg *cpuwatch.Config) float64 {
	dt := now.Sub(old.at).Seconds()
	if !old.at.IsZero() && dt > 0 && dt <= 2*cfg.Interval.D().Seconds() {
		return cpuwatch.CPUGrowth(old.cpu, p.CPU, true) / dt
	}
	if p.Age > 0 {
		return p.CPU / p.Age.Seconds()
	}
	return 0
}

func spinnerProcessDetails(root string, p *cpuwatch.Process, rate float64, cfg *cpuwatch.Config, remote bool) (bool, error) {
	if remote {
		return cpuwatch.SpinnerQualifies(p.Age, rate, p.IOKnown, p.Rchar, p.Wchar, cfg), nil
	}
	if p.Age < cfg.SpinnerAfter.D() || rate < cfg.SpinnerCPU {
		return false, nil
	}
	if err := cpuwatch.ReadProcessIO(root, p); err != nil {
		return false, err
	}
	if !cpuwatch.SpinnerQualifies(p.Age, rate, p.IOKnown, p.Rchar, p.Wchar, cfg) {
		return false, nil
	}
	if err := cpuwatch.ReadProcessOwner(root, p); err != nil {
		return false, err
	}
	return true, nil
}

func (a *app) cpuCmd(ctx context.Context, args []string) error {
	cmd, rest := sub(args)
	if cmd == "past-load" {
		return a.cpuPastLoad(ctx, rest)
	}
	if cmd == "report" {
		return a.cpuDayReport()
	}
	cfg, err := a.config()
	if err != nil {
		return err
	}
	if cmd == "tick" {
		fl := flag.NewFlagSet("cpu tick", flag.ContinueOnError)
		dry := fl.Bool("dry-run", false, "один замер каждой машины: load average и готовые задачи по владельцам, ничего не слать")
		parse(fl, rest)
		if !*dry {
			return a.cpuRound(ctx, &cfg.Cpu)
		}
		return a.cpuDry(ctx, &cfg.Cpu)
	}
	if cmd == "underload" {
		return a.cpuUnderloadDry(ctx, &cfg.Cpu)
	}
	usage()
	return nil
}

func (a *app) cpuDayReport() error {
	if a.stateDir == "" {
		return errors.New("пустой каталог состояния CPU")
	}
	path := filepath.Join(a.dir("cpu"), "days.jsonl")
	b, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	date := time.Now().In(time.Local).AddDate(0, 0, -1).Format(time.DateOnly)
	for line := range strings.SplitSeq(string(b), "\n") {
		var row cpuDayRecord
		if json.Unmarshal([]byte(line), &row) != nil || row.Date != date {
			continue
		}
		var total float64
		for _, value := range row.Owners {
			total += value
		}
		total += row.Unowned
		total += row.GraftUnowned
		fmt.Fprintf(a.writer(), "прошлые сутки %s (%s): %d мин, эпизодов %d, самый долгий %d мин, порог %.2f", row.Machine, row.Date, row.Minutes, row.Episodes, row.Longest, row.Threshold)
		for _, owner := range slices.Sorted(maps.Keys(row.Owners)) {
			pct := 0.0
			if total > 0 {
				pct = row.Owners[owner] * 100 / total
			}
			fmt.Fprintf(a.writer(), "; %s %.1f%%", owner, pct)
		}
		if row.Unowned > 0 {
			fmt.Fprintf(a.writer(), "; без хозяина %.1f%%", row.Unowned*100/total)
		}
		if row.GraftUnowned > 0 {
			fmt.Fprintf(a.writer(), "; graft-heavy без хозяина %.1f%%", row.GraftUnowned*100/total)
		}
		fmt.Fprintln(a.writer())
	}
	return nil
}

// cpuHosts — машины по конфигу; окна живут между проходами демона.
func (a *app) cpuHosts(cfg *cpuwatch.Config) []*cpuHost {
	if a.cpu == nil {
		a.cpu = map[string]*cpuHost{}
	}
	names := append([]string{""}, cfg.Hosts...)
	out := make([]*cpuHost, 0, len(names))
	for _, n := range names {
		h := a.cpu[n]
		if h == nil {
			stateName := "local.json"
			h = &cpuHost{ssh: n, root: procRoot, win: cpuwatch.Host{Name: cpuwatch.HostLocal}}
			if n == "" {
				mount := a.cgroupDir
				if mount == "" {
					mount = "/sys/fs/cgroup"
				}
				h.cgroup = proc.UserManagerCgroup(mount, a.uid)
				h.cpuUsage.MountRoot = mount
			}
			if n != "" {
				h.root, h.win.Name = "", n
				stateName = "host-" + n + ".json"
			}
			h.state = filepath.Join(a.dir("cpu"), stateName)
			if err := loadCPUStateWithDays(h.state, &h.win, &h.day, &h.pendingDays); err != nil {
				a.warn("cpu", "состояние окна не прочитано, начинаю с нуля", "host", h.win.Name, "err", err)
			}
			a.cpu[n] = h
		}
		out = append(out, h)
	}
	return out
}

// cpuSample решает о перегрузке по первому LA1. Второй ответ добавляет только снимок задач.
func (a *app) cpuSample(ctx context.Context, h *cpuHost, now time.Time, all bool, cfg *cpuwatch.Config) (*cpuwatch.Sample, error) {
	if h.ssh != "" {
		s, err := a.cpuRemote(ctx, h, now, all)
		if s != nil {
			s.OverloadRatio = cfg.OverloadRatio
		}
		if err != nil || all || !s.Over() {
			return s, err
		}
		details, err := a.cpuRemote(ctx, h, now, true)
		if err != nil {
			s.SnapshotErr = err.Error()
			return s, nil
		}
		s.Tasks, s.Processes, s.Docker = details.Tasks, details.Processes, details.Docker
		return s, nil
	}

	s := &cpuwatch.Sample{At: now, OverloadRatio: cfg.OverloadRatio}
	if err := s.ReadLoad(h.root); err != nil {
		return nil, err
	}
	if all || s.Over() {
		var err error
		if s.Tasks, err = cpuwatch.ReadTasks(h.root); err != nil {
			a.warn("cpu", "процессы прочитаны не все", "err", err)
			s.SnapshotErr = err.Error()
		}
		if s.Processes, err = cpuwatch.ReadProcessStats(h.root, now); err != nil {
			a.warn("cpu", "часть stat процессов не прочиталась", "err", err)
			if s.SnapshotErr == "" {
				s.SnapshotErr = err.Error()
			}
		}
	}
	s.Underload, s.UnderloadErr = s.LocalUnderload(ctx)
	return s, nil
}

func (a *app) cpuRemote(ctx context.Context, h *cpuHost, now time.Time, tasks bool) (*cpuwatch.Sample, error) {
	var out []byte
	var err error
	if a.cpuRemoteRead != nil {
		out, err = a.cpuRemoteRead(ctx, h, tasks)
	} else {
		arg := "load"
		if tasks {
			arg = "tasks"
		}
		out, err = a.cpuSSH(ctx, h, []string{"sh", "-s", arg}, []byte(a.cpuScript(h.ssh, tasks)))
	}
	out, err = a.resourceResponse(h.ssh, tasks, out, err)
	if err != nil {
		return nil, err
	}
	return cpuwatch.ParseRemote(out, now)
}

// cpuSSH shares cpu's ControlPersist master for all remote observers. On failure the output received so far is returned
// with the error: a broken extra section must not lose the finished CPU sample.
func (a *app) cpuSSH(parent context.Context, h *cpuHost, args []string, input []byte) ([]byte, error) {
	return a.hostSSH(parent, h, sshTimeout, args, input)
}

// hostSSH — cpuSSH со своим сроком.
func (a *app) hostSSH(parent context.Context, h *cpuHost, timeout time.Duration, args []string, input []byte) ([]byte, error) {
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	if err := os.MkdirAll(a.dir("cpu"), 0o700); err != nil {
		return nil, fmt.Errorf("папка состояния: %w", err)
	}
	argv := []string{"-o", "BatchMode=yes", "-o", "ConnectTimeout=5", "-o", "ControlMaster=auto", "-o", "ControlPath=" + filepath.Join(a.dir("cpu"), "ssh-%C"), "-o", "ControlPersist=10m", h.ssh}
	argv = append(argv, args...)
	c := exec.CommandContext(ctx, "ssh", argv...)
	c.WaitDelay = queueExternalKillWait
	c.Stdin = bytes.NewReader(input)
	out, err := c.Output()
	if ee, ok := errors.AsType[*exec.ExitError](err); ok {
		if forkguardDecisionsCommand(args) && (bytes.Contains(ee.Stderr, []byte("unknown command")) || bytes.Contains(ee.Stderr, []byte("decisions: not found")) || bytes.Contains(ee.Stderr, []byte("forkguard decisions не принимает аргументы"))) {
			return nil, fmt.Errorf("ssh %s: %w: %w", h.ssh, errForkguardPCUnsupported, err)
		}
		return out, fmt.Errorf("ssh %s: %w: %s", h.ssh, err, strings.TrimSpace(string(ee.Stderr)))
	}
	if err != nil {
		return out, fmt.Errorf("ssh %s: %w", h.ssh, err)
	}
	return out, nil
}

func forkguardDecisionsCommand(args []string) bool {
	return len(args) >= 3 && args[0] == "aguard" && args[1] == "forkguard" && args[2] == "decisions"
}

// cpuResolver — владельцы потоков на этот проход.
func (a *app) cpuResolver(cfg *cpuwatch.Config) *cpuwatch.Resolver {
	projects := sync.OnceValues(func() (*projectdir.Map, error) { return projectdir.New(a.home) })
	return &cpuwatch.Resolver{
		Jobs:            &cpuwatch.Jobs{Dir: cfg.Workers, Units: a.workerUnitDirs()},
		Home:            a.home,
		GraftHeavyDir:   filepath.Join(os.Getenv("XDG_RUNTIME_DIR"), "graft", "heavy"),
		ContainerMaster: func(name string) string { return iowatch.UnitOwner(cfg.Containers, name) },
		MasterForRepo: func(dir string) (string, error) {
			table, err := a.namesTable("cpu")
			if err != nil {
				return "", err
			}
			return sessionname.For(dir, a.home, table), nil
		},
		Project: func(dir string) (projectdir.Place, error) {
			m, err := projects()
			if err != nil {
				return projectdir.Place{}, err
			}
			return m.Of(dir)
		},
		ProcRoot: procRoot,
		Sessions: func(pid int) (string, error) {
			in, err := a.reg.Get(pid)
			if err != nil || in == nil {
				return "", err
			}
			return in.Name, nil
		},
	}
}

// cpuRound — проход демона: замер каждой машины, решение о перегрузке и письма.
func (a *app) cpuRound(ctx context.Context, cfg *cpuwatch.Config) error {
	if cfg.Mode == cpuwatch.ModeOff {
		return nil
	}
	r := a.cpuResolver(cfg)
	for _, h := range slices.Backward(a.cpuHosts(cfg)) { // ноутбук последним: cpuUnderloadFacts
		a.cpuRoundHost(ctx, cfg, r, h)
	}
	a.resourceRound(cfg)
	a.strayRound(ctx, cfg, r)
	if err := r.Err(); err != nil { // поток без найденного владельца идёт без мастера: в сводке лиду он виден
		a.warn("cpu", "владельцы найдены не все", "err", err)
	}
	return nil
}

func (a *app) cpuRoundHost(ctx context.Context, cfg *cpuwatch.Config, r *cpuwatch.Resolver, h *cpuHost) {
	now := time.Now()
	if a.cpuRoundNow != nil {
		now = a.cpuRoundNow()
	}
	sample := a.cpuSample
	if a.cpuRoundSample != nil {
		sample = a.cpuRoundSample
	}
	h.under = nil
	s, err := sample(ctx, h, now, false, cfg)
	h.win.Every = cfg.Interval.D()
	if err != nil {
		a.cpuSampleFailed(h, err)
		return
	}
	if h.win.Down {
		a.log.Info("aguard cpu: замер снова идёт", "host", h.win.Name)
		h.win.Down = false
	}
	a.cpuRoundHostSample(ctx, cfg, r, h, s, now)
}

func (a *app) cpuSampleFailed(h *cpuHost, err error) {
	if !h.win.Down {
		a.warn("cpu", "замер "+h.win.Name+" не удался, жду", "err", err)
	}
	h.win.Down = true
	h.win.Break()
	h.win.BreakUnderload()
	if err := saveCPUHostState(h.state, h); err != nil {
		a.warn("cpu", "состояние окна не сохранено", "host", h.win.Name, "err", err)
	}
}

// owner — владельцы процессов снимка s: один выбор для демона и для пробы cpu tick -dry-run.
func (h *cpuHost) owner(r *cpuwatch.Resolver, s *cpuwatch.Sample) func(*cpuwatch.Task) cpuwatch.Owner {
	if h.ssh != "" {
		return r.RemoteOwnerFor(s.Tasks)
	}
	return r.Owner
}

func (a *app) cpuRoundHostSample(ctx context.Context, cfg *cpuwatch.Config, r *cpuwatch.Resolver, h *cpuHost, s *cpuwatch.Sample, now time.Time) {
	owner := h.owner(r, s)
	if h.ssh == "" && h.cgroup != "" {
		a.cpuCgroupLoads(h, s, owner, now)
	}
	owner = a.cpuContainerOwner(h, r, s, owner)
	v := h.win.Judge(s, owner)
	a.cpuRoundUnderload(cfg, h, s, now)
	a.cpuRoundDay(ctx, cfg, h, s, now)
	spinners, err := h.findSpinners(now, s, owner, cfg)
	if err != nil {
		a.warn("cpu", "часть кандидатов долгой загрузки не прочиталась", "err", err)
	}
	v.Spinners = spinners
	a.cpuAct(cfg, &h.win, &v, now)
	if err := saveCPUHostState(h.state, h); err != nil {
		a.warn("cpu", "состояние окна не сохранено", "host", h.win.Name, "err", err)
	}
}

func (a *app) cpuCgroupLoads(h *cpuHost, s *cpuwatch.Sample, owner func(*cpuwatch.Task) cpuwatch.Owner, now time.Time) {
	loads, ready, err := h.cpuUsage.Sample(h.cgroup, now, owner, a.cpuDetailDeltas(&h.cpuDetailAt, now))
	s.CPUTracking = ready && err == nil
	if err != nil {
		a.warn("cpu", "usage_usec cgroup не прочитан", "err", err)
		return
	}
	if err := h.cpuUsage.MachineErr(); err != nil {
		a.warn("cpu", "CPU машины или контейнеров docker прочитан не весь, доли сессий целы", "err", err)
	}
	s.CPULoads = loads
	if ready {
		s.CPUInterval, s.CPUBusy = h.cpuUsage.IntervalSeconds(), h.cpuUsage.BusyCores()
	}
}

// cpuContainerOwner дополняет владельцев замера s контейнерами: задачи и доли CPU контейнера получают его имя и мастера.
func (a *app) cpuContainerOwner(h *cpuHost, r *cpuwatch.Resolver, s *cpuwatch.Sample, owner func(*cpuwatch.Task) cpuwatch.Owner) func(*cpuwatch.Task) cpuwatch.Owner {
	if !s.HasContainers() {
		return owner
	}
	remote := h.ssh != "" // PC отдал контейнеры вместе со снимком
	if !remote {
		s.Docker = a.localDocker(h.root, s.Processes)
	}
	if s.Docker.Err != nil {
		a.warn("cpu", "контейнеры прочитаны не все, без имени — id", "host", h.win.Name, "err", s.Docker.Err)
	}
	container := r.ContainerOwners(s, remote)
	cpuwatch.NameContainers(s.CPULoads, container)
	return cpuwatch.WithContainers(owner, container)
}

// localDocker — контейнеры своей машины и клиенты docker среди её процессов ps.
func (a *app) localDocker(procRoot string, ps []cpuwatch.Process) cpuwatch.Docker {
	cs, err := a.dockerContainers()
	if len(cs) == 0 {
		return cpuwatch.Docker{Err: err}
	}
	clients, clientsErr := cpuwatch.ReadDockerClients(procRoot, ps)
	return cpuwatch.Docker{Containers: cs, Clients: clients, Err: errors.Join(err, clientsErr)}
}

// dockerNames — полный id работающего контейнера → имя.
func (a *app) dockerNames() (map[string]string, error) {
	cs, err := a.dockerContainers()
	if err != nil {
		return nil, err
	}
	names := map[string]string{}
	for i := range cs {
		names[cs[i].ID] = cs[i].Name
	}
	return names, nil
}

// dockerContainers — работающие контейнеры своей машины.
func (a *app) dockerContainers() ([]cpuwatch.Container, error) {
	if a.dockerPS == nil {
		a.dockerPS = func() ([]byte, error) {
			ctx, cancel := context.WithTimeout(context.Background(), dockerTimeout)
			defer cancel()
			cmd := exec.CommandContext(ctx, "docker", "ps", "--no-trunc", "--format", cpuwatch.DockerPSFormat)
			cmd.WaitDelay = queueExternalKillWait
			return cmd.Output()
		}
	}
	out, err := a.dockerPS()
	if err != nil {
		return nil, fmt.Errorf("docker ps: %w", err)
	}
	return cpuwatch.ParseContainers(string(out))
}

// dockerTimeout — docker ps на перегруженной машине; дольше проход замера не ждёт.
const dockerTimeout = 5 * time.Second

func (a *app) cpuRoundUnderload(cfg *cpuwatch.Config, h *cpuHost, s *cpuwatch.Sample, now time.Time) {
	if err := s.UnderloadErr; err != nil {
		if cfg.Underload && !h.underBad {
			a.warn("cpu", "замер недогрузки "+h.win.Name+" не удался, жду", "err", err)
			h.underBad = true
		}
		h.win.BreakUnderload()
		return
	}
	if h.underBad {
		a.log.Info("aguard cpu: замер недогрузки снова идёт", "host", h.win.Name)
		h.underBad = false
	}
	u := a.cpuUnderloadFacts(cfg, h, s)
	u.Suppressed = u.Suppressed || !cfg.Underload
	uv := h.win.JudgeUnderload(u, cfg.UnderloadBelow)
	a.cpuUnderloadAct(cfg, &h.win, uv, now)
}

// cpuUnderloadFacts запоминает замер недогрузки h, а замер ноутбука дополняет его задачами, которые ждут на других
// машинах. Поэтому ноутбук замеряют последним: машина, чей замер в этом проходе не удался, в счёт не идёт.
func (a *app) cpuUnderloadFacts(cfg *cpuwatch.Config, h *cpuHost, s *cpuwatch.Sample) cpuwatch.UnderloadSample {
	u := s.Underload
	if h.ssh == "" {
		for _, name := range cfg.Hosts {
			if o := a.cpu[name]; o != nil && o.under != nil {
				u.AddAway(name, *o.under)
			}
		}
	}
	h.under = &u
	return u
}

func (a *app) cpuRoundDay(ctx context.Context, cfg *cpuwatch.Config, h *cpuHost, s *cpuwatch.Sample, now time.Time) {
	if !cpuHostTracksDay(h) {
		return
	}
	if err := a.cpuLoadLimitDay(ctx, cfg, h, s, now); err != nil && !quietOnly(err) {
		a.warn("cpu", "дневная сводка", "err", err)
	}
}

func (a *app) cpuUnderloadAct(cfg *cpuwatch.Config, h *cpuwatch.Host, v cpuwatch.UnderloadVerdict, now time.Time) {
	if !v.Ended.IsZero() {
		a.log.Info("aguard cpu: недогрузка кончилась", "host", h.Name, "lasted", v.Lasted.Round(time.Second).String(), "load1", v.Sample.Avg1, "below", cfg.UnderloadBelow, "queued", v.Sample.Queued, "away", v.Sample.Away, "away_wait", v.Sample.AwayWait.Round(time.Second).String())
		a.note("cpu", "underload_end", h.Name, "", int64(v.Lasted.Minutes()), "min")
	}
	if !v.Under {
		return
	}
	if v.Started {
		a.log.Info("aguard cpu: недогрузка", "host", h.Name, "load1", v.Sample.Avg1, "below", cfg.UnderloadBelow, "queued", v.Sample.Queued, "away", v.Sample.Away, "away_wait", v.Sample.AwayWait.Round(time.Second).String())
		a.note("cpu", "underload", h.Name, "", int64(v.Sample.Waiting()), "queued")
	}
	own, away := v.OwnLong(now, cfg.UnderloadAfter.D()), v.AwayLong(now, cfg.UnderloadAfter.D())
	if !own && !away || !h.UnderloadDue(now, cfg.UnderloadRepeat.D()) {
		return
	}
	alive, err := a.reg.Alive()
	if err != nil {
		a.warn("cpu", "реестр сессий", "err", err)
	}
	msg := fmt.Sprintf("%s: низкая загрузка при непустой очереди graft. LA1 %.2f меньше порога %g, живых талонов %d; подряд %.0f мин.",
		h.Name, v.Sample.Avg1, cfg.UnderloadBelow, v.Sample.Queued, now.Sub(v.Own).Minutes())
	waiting := int64(v.Sample.Queued)
	if !own {
		ownQueue := "своя очередь graft пуста"
		if v.Sample.Queued > 0 {
			ownQueue = fmt.Sprintf("в своей очереди graft живых талонов %d", v.Sample.Queued)
		}
		waiting = int64(v.Sample.Away)
		msg = fmt.Sprintf("%s: низкая загрузка, а отправленные с него тяжёлые задачи ждут на другой машине. LA1 %.2f меньше порога %g, %s; %s, там ждёт таких задач: %d, самая старая — %.0f мин; подряд %.0f мин.",
			h.Name, v.Sample.Avg1, cfg.UnderloadBelow, ownQueue, v.Sample.AwayLoad, v.Sample.Away, v.Sample.AwayWait.Minutes(), now.Sub(v.Since).Minutes())
	}
	if err := a.cpuSend(cfg, alive, cfg.Lead, "cpu.underload", msg, waiting); err != nil {
		a.cpuFailed(cfg.Lead, waiting, err)
		return
	}
	h.UnderloadSent(now)
}

func (a *app) cpuUnderloadDry(ctx context.Context, cfg *cpuwatch.Config) error {
	for _, h := range slices.Backward(a.cpuHosts(cfg)) { // ноутбук последним: cpuUnderloadFacts
		h.under = nil
		now := time.Now()
		s, err := a.cpuSample(ctx, h, now, false, cfg)
		if err != nil {
			fmt.Fprintf(a.writer(), "%s: замер CPU не удался: %v\n", h.win.Name, err)
			continue
		}
		if err := s.UnderloadErr; err != nil {
			fmt.Fprintf(a.writer(), "%s: замер недогрузки не удался: %v\n", h.win.Name, err)
			continue
		}
		facts := a.cpuUnderloadFacts(cfg, h, s)
		fmt.Fprintf(a.writer(), "%s: LA1 %.2f, порог %g, живых талонов %d, quiet/half=%v, underload=%v\n",
			h.win.Name, s.Load.Avg1, cfg.UnderloadBelow, facts.Queued, facts.Suppressed, facts.IsUnderload(cfg.UnderloadBelow))
		if facts.Away > 0 {
			fmt.Fprintf(a.writer(), "%s: отправленных отсюда задач ждёт на другой машине: %d (%s), самая старая — %.0f мин\n", h.win.Name, facts.Away, facts.AwayLoad, facts.AwayWait.Minutes())
		}
	}
	return nil
}

func cpuHostTracksDay(h *cpuHost) bool { return h.ssh == "" }

// cpuAct — журнал начала и конца перегрузки и письма по ней.
func (a *app) cpuAct(cfg *cpuwatch.Config, h *cpuwatch.Host, v *cpuwatch.Verdict, now time.Time) {
	if !v.Ended.IsZero() {
		a.log.Info("aguard cpu: перегрузка кончилась", "host", h.Name, "lasted", v.Lasted.Round(time.Second).String(),
			"load1", v.Avg1, "runnable", v.Runnable, "threads", v.Threads)
		a.note("cpu", "overload_end", h.Name, "", int64(v.Lasted.Minutes()), "min")
	}
	if !v.Over {
		return
	}
	if v.UseCPU {
		a.log.Info("aguard cpu: доли CPU", "host", h.Name, "owners", cpuwatch.CPUShareSummary(v.Loads, v.CPUBusy), "interval_s", fmt.Sprintf("%.3f", v.CPUInterval))
	} else {
		_, snapshotThreads := v.Masters()
		a.log.Info("aguard cpu: доли CPU", "host", h.Name, "owners", "по снимку", "snapshot_threads", snapshotThreads, "runnable", v.Runnable)
	}
	if v.Started {
		a.log.Info("aguard cpu: перегрузка", "host", h.Name, "load1", v.Avg1, "threshold", v.Threshold, "runnable", v.Runnable, "threads", v.Threads)
		a.note("cpu", "overload", h.Name, "", int64(v.Runnable), "runnable")
	}
	if a.overloadQuiet(now) {
		return
	}
	if !v.Long(now, cfg.After.D()) { // задержка после начала серии; по умолчанию нулевая — письмо на первом замере
		return
	}
	alive, err := a.reg.Alive()
	if err != nil {
		a.warn("cpu", "реестр сессий", "err", err)
	}
	// Отметки режима log («написал бы») — под своими ключами: переключение log → alert посреди эпизода не глушит
	// настоящее письмо до конца эпизода (повторная приёмка 1221-2231).
	key := func(to string) string {
		if cfg.Mode != cpuwatch.ModeAlert {
			return "log:" + to
		}
		return to
	}
	for _, m := range v.Recipients(cfg.Notify) {
		if !h.Due(key(m.Name), now, cfg.Repeat.D()) {
			continue
		}
		if err := a.cpuSend(cfg, alive, m.Name, "cpu.owner", cpuwatch.MasterMessage(h.Name, v, &m, now, h.First(key(m.Name))), int64(m.N)); err != nil {
			a.cpuFailed(m.Name, int64(m.N), err)
			continue
		}
		h.Sent(key(m.Name), now)
	}
	// Лид получает сигнал о каждом эпизоде независимо от числа мастеров, которым ушли письма.
	if h.Due(key(leadKey+cfg.Lead), now, cfg.Repeat.D()) {
		lead := cpuwatch.LeadMessage(h.Name, v, h.Told(), now)
		if err := a.cpuSend(cfg, alive, cfg.Lead, "cpu.summary", lead, int64(v.Runnable)); err != nil {
			a.cpuFailed(cfg.Lead, int64(v.Runnable), err)
			return
		}
		h.Sent(key(leadKey+cfg.Lead), now)
	}
}

type cpuStateFile struct {
	Version     int            `json:"version"`
	Window      cpuwatch.State `json:"window"`
	Day         loadLimitDay   `json:"load_limit_day"`
	PendingDays []loadLimitDay `json:"pending_days,omitempty"`
}

func loadCPUState(path string, h *cpuwatch.Host) error {
	return loadCPUStateWithDay(path, h, nil)
}

func loadCPUStateWithDay(path string, h *cpuwatch.Host, day *loadLimitDay) error {
	return loadCPUStateWithDays(path, h, day, nil)
}

func loadCPUHostState(path string, h *cpuHost) error {
	return loadCPUStateWithDays(path, &h.win, &h.day, &h.pendingDays)
}

func loadCPUStateWithDays(path string, h *cpuwatch.Host, day *loadLimitDay, pending *[]loadLimitDay) error {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("чтение %s: %w", path, err)
	}
	var saved cpuStateFile
	if err := json.Unmarshal(b, &saved); err != nil {
		return fmt.Errorf("разбор %s: %w", path, err)
	}
	if saved.Version != 1 || !saved.Window.Since.IsZero() &&
		(saved.Window.Last.IsZero() || saved.Window.Last.Before(saved.Window.Since)) {
		return fmt.Errorf("неверная версия или окно состояния")
	}
	h.Restore(saved.Window)
	if day != nil {
		*day = saved.Day
	}
	if pending != nil {
		*pending = saved.PendingDays
	}
	return nil
}

func saveCPUState(path string, h *cpuwatch.Host) error {
	return saveCPUStateWithDay(path, h, loadLimitDay{})
}

func saveCPUStateWithDay(path string, h *cpuwatch.Host, day loadLimitDay) error {
	return saveCPUStateWithDays(path, h, day, nil)
}

func saveCPUHostState(path string, h *cpuHost) error {
	return saveCPUStateWithDays(path, &h.win, h.day, h.pendingDays)
}

func saveCPUStateWithDays(path string, h *cpuwatch.Host, day loadLimitDay, pending []loadLimitDay) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("папка состояния: %w", err)
	}
	b, err := json.Marshal(cpuStateFile{Version: 1, Window: h.State(), Day: day, PendingDays: pending})
	if err != nil {
		return fmt.Errorf("кодирование состояния: %w", err)
	}
	return atomicfile.Write(path, append(b, '\n'), 0o600)
}

// leadKey — служебный ключ отметки сводки лиду (с «:» — не сессия): лид бывает и мастером — это другое письмо.
const leadKey = "сводка:"

func (a *app) cpuFailed(to string, value int64, err error) {
	if a.quietFailure("cpu", err) {
		return
	}
	a.warn("cpu", "письмо о перегрузке", "session", to, "err", err)
	a.note("cpu", "send_failed", "", to, value, "runnable")
}

// cpuSend — письмо сессии to; в режиме log — только журнал «написал бы».
func (a *app) cpuSend(cfg *cpuwatch.Config, alive map[string]session.Info, to string, kind guide.Kind, msg string, value int64) error {
	if cfg.Mode != cpuwatch.ModeAlert {
		a.log.Info("aguard cpu: написал бы", "session", to, "msg", msg)
		a.note("cpu", "would_send", "", to, value, "runnable")
		return nil
	}
	if err := a.sendAlive(alive, to, cfg.SendAuth, kind, msg); err != nil {
		return err
	}
	a.log.Info("aguard cpu: написал", "session", to, "msg", msg)
	a.note("cpu", "sent", "", to, value, "runnable")
	return nil
}

// cpuDry — один замер каждой машины: load average, готовые потоки по владельцам и, в перегрузку, письма.
func (a *app) cpuDry(ctx context.Context, cfg *cpuwatch.Config) error {
	r := a.cpuResolver(cfg)
	for _, h := range a.cpuHosts(cfg) {
		now := time.Now()
		s, err := a.cpuSample(ctx, h, now, true, cfg)
		if err != nil {
			fmt.Fprintf(a.out, "%s: %v\n", h.win.Name, err)
			continue
		}
		owner := a.cpuContainerOwner(h, r, s, h.owner(r, s))
		spinners, e := h.findSpinners(now, s, owner, cfg)
		if e != nil {
			a.warn("cpu", "часть кандидатов долгой загрузки не прочиталась", "err", e)
		}
		fmt.Fprintf(a.out, "%s: load average за минуту %.2f при пороге %.1f, готовых сейчас %d при %d потоках, перегружена: %v\n",
			h.win.Name, s.Load.Avg1, s.OverloadThreshold(), s.Runnable, s.Threads, s.Over())
		a.strayDry(ctx, cfg, r, h)
		for _, l := range cpuwatch.Owners(s.Tasks, owner) { // владельцы готовых потоков и у свободной машины
			fmt.Fprintf(a.out, "  %-20s %-8s %-40s %d %v\n", l.Owner.Master, l.Owner.Kind, l.Owner.Label, l.N, l.Comms)
		}
		win := cpuwatch.Host{Name: h.win.Name} // своя перегрузка: окно демона пробой не трогается; письма — какими были бы через after
		if v := win.Judge(s, owner); v.Over {
			v.Spinners = spinners
			cpuDryLetters(a.out, cfg, &win, &v, now)
		}
	}
	return r.Err()
}

// cpuDryLetters — письма перегрузки такими, какими они ушли бы: в сводке лиду — те, кому написано строкой выше.
func cpuDryLetters(w io.Writer, cfg *cpuwatch.Config, win *cpuwatch.Host, v *cpuwatch.Verdict, now time.Time) {
	for _, m := range v.Recipients(cfg.Notify) {
		fmt.Fprintf(w, "  → %s: %s\n", m.Name, cpuwatch.MasterMessage(win.Name, v, &m, now, true))
		win.Sent(m.Name, now) // отметка та же, что у настоящей отправки: список лиду даёт Host.Told
	}
	fmt.Fprintf(w, "  → %s: %s\n", cfg.Lead, cpuwatch.LeadMessage(win.Name, v, win.Told(), now))
}

// cpuDetailDeltas returns CPU leaf deltas from iowatch since this host's previous sample.
func (a *app) cpuDetailDeltas(cursor *time.Time, now time.Time) map[string]int64 {
	b := a.cpuDetailBuffer()
	b.mu.Lock()
	defer b.mu.Unlock()
	by := map[string]int64{}
	lastRead := *cursor
	for i := range b.steps {
		step := &b.steps[i]
		if step.At.After(lastRead) && !step.At.After(now) {
			for j := range step.Cgroups {
				cg := &step.Cgroups[j]
				by[cg.Path] += cg.CPUUS
			}
			lastRead = step.At
		}
	}
	*cursor = lastRead
	cut := now.Add(-2 * time.Minute)
	i := 0
	for i < len(b.steps) && b.steps[i].At.Before(cut) {
		i++
	}
	b.steps = b.steps[i:]
	return by
}

func (a *app) saveCPUDetail(step iowatch.Step) {
	b := a.cpuDetailBuffer()
	b.mu.Lock()
	b.steps = append(b.steps, iowatch.Step{At: step.At, Cgroups: append([]iowatch.Cgroup(nil), step.Cgroups...)})
	cut := step.At.Add(-2 * time.Minute)
	i := 0
	for i < len(b.steps) && b.steps[i].At.Before(cut) {
		i++
	}
	b.steps = b.steps[i:]
	b.mu.Unlock()
}
