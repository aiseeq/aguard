// Наблюдатель tmp (бывший tmpguard, user-часть): раз в интервал читает снимок
// слежения, считает «размер × время» по владельцам и шлёт сводки
// виновникам (режим alert) или только пишет, что отправил бы (observe).
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/aiseeq/aguard/internal/cpuwatch"
	"github.com/aiseeq/aguard/internal/guide"
	"github.com/aiseeq/aguard/internal/noatime"
	"github.com/aiseeq/aguard/internal/policy"
	"github.com/aiseeq/aguard/internal/pressuredelete"
	"github.com/aiseeq/aguard/internal/prune"
	"github.com/aiseeq/aguard/internal/record"
	"github.com/aiseeq/aguard/internal/report"
	"github.com/aiseeq/aguard/internal/track"
	"github.com/aiseeq/akit/v2/atomicfile"
	"github.com/aiseeq/akit/v2/pressure"
	"github.com/aiseeq/akit/v2/session"
	"golang.org/x/sys/unix"
)

const trackerCopyMtimeSkew = 30 * time.Second

func (a *app) tmpCmd(ctx context.Context, args []string) error {
	cmd, rest := sub(args)
	cfg, err := a.config()
	if err != nil {
		return err
	}
	switch cmd {
	case "tick":
		fl := flag.NewFlagSet("tmp tick", flag.ContinueOnError)
		dry := fl.Bool("dry-run", false, "напечатать сводки, ничего не слать и не менять")
		parse(fl, rest)
		if !*dry {
			if err := os.MkdirAll(a.dir("tmp"), 0o700); err != nil {
				return fmt.Errorf("папка состояния: %w", err)
			}
		}
		return a.tmpRoundContext(ctx, &cfg.Tmp, *dry)
	case "report":
		fl := flag.NewFlagSet("tmp report", flag.ContinueOnError)
		since := fl.Duration("since", 0, "только записи, закрытые за этот срок (0 — весь журнал)")
		parse(fl, rest)
		return a.tmpReport(&cfg.Tmp, *since)
	case "send-test":
		fl := flag.NewFlagSet("tmp send-test", flag.ContinueOnError)
		to := fl.String("to", "", "имя сессии-адресата (по умолчанию лид из конфига)")
		dry := fl.Bool("dry-run", false, "только напечатать")
		parse(fl, rest)
		return a.tmpSendTest(&cfg.Tmp, *to, *dry)
	}
	usage()
	return nil
}

func (a *app) tmpStatePath() string { return filepath.Join(a.dir("tmp"), "state.json") }

// snapshot возвращает свежий снимок слежения из памяти демона, а для отдельного CLI-процесса — из файлов.
func (a *app) snapshot(cfg *policy.Config) (*record.State, error) {
	if s := track.Snapshot(cfg.RunDir); s != nil {
		if s.Updated.IsZero() {
			return nil, errors.New("снимка слежения нет: проверьте aguard-track-helper и строки «слежение» в журнале aguard")
		}
		for _, p := range s.NoBorn {
			a.warn("tmp", "запись снимка без born исключена из сводок", "path", p)
		}
		return s, nil
	}
	runPath := filepath.Join(cfg.RunDir, record.StateFile)
	diskPath := filepath.Join(cfg.TrackDir, record.StateFile)
	runInfo, runErr := os.Stat(runPath)
	diskInfo, diskErr := os.Stat(diskPath)
	if runErr != nil && !errors.Is(runErr, os.ErrNotExist) {
		return nil, runErr
	}
	if diskErr != nil && !errors.Is(diskErr, os.ErrNotExist) {
		return nil, diskErr
	}
	path := runPath
	switch {
	case runErr != nil:
		path = diskPath
	case diskErr == nil && diskInfo.ModTime().After(runInfo.ModTime().Add(trackerCopyMtimeSkew)):
		path = diskPath
	}
	best, err := record.ReadState(path)
	if err != nil {
		return nil, err
	}
	if best.Updated.IsZero() {
		return nil, errors.New("снимка слежения нет: проверьте aguard-track-helper и строки «слежение» в журнале aguard")
	}
	for _, p := range best.NoBorn {
		a.warn("tmp", "запись снимка без born исключена из сводок", "path", p)
	}
	return best, nil
}

// liveSessions — policy.Live поверх реестра сессий.
type liveSessions struct {
	reg    session.Registry
	log    *slog.Logger
	byName map[string]session.Info
	jobs   *cpuwatch.Jobs
}

func (l *liveSessions) ByPid(pid int, procStart string) (policy.Target, bool) {
	if !l.reg.IsAlive(pid, procStart) {
		return policy.Target{}, false
	}
	in, err := l.reg.Get(pid)
	if err != nil {
		l.log.Warn("aguard tmp: реестр сессий", "pid", pid, "err", err)
		return policy.Target{}, false
	}
	if in == nil || in.SocketPath == "" {
		return policy.Target{}, false
	}
	return policy.Target{Name: in.Name, Pid: in.Pid, Socket: in.SocketPath}, true
}

func (l *liveSessions) ProcAlive(pid int, procStart string) bool {
	return l.reg.IsAlive(pid, procStart)
}

func (l *liveSessions) WorkerByUnit(unit string) (policy.WorkerJob, bool, error) {
	job, err := l.jobs.ByUnit(unit)
	if err != nil || job == nil {
		return policy.WorkerJob{}, false, err
	}
	unitLive, err := l.jobs.UnitLive(job.Unit)
	if err != nil {
		return policy.WorkerJob{}, false, err
	}
	cwd := ""
	if in, ok := l.byName[job.Master]; ok {
		cwd = in.Cwd
	}
	return policy.WorkerJob{ID: job.ID, Master: job.Master, Cwd: cwd, Live: unitLive}, true, nil
}

func (l *liveSessions) WorkerByPid(pid int, born time.Time) (policy.WorkerJob, bool, error) {
	job, err := l.jobs.ByPidBorn(pid, born)
	if job == nil {
		return policy.WorkerJob{}, false, err
	}
	// Задание нашлось, но часть файлов не прочиталась: задание и ошибка идут вместе, ResolveWorkerJobs ведёт
	// запись заказчику, а вызывающий проход пишет ошибку в журнал (worker_lookup_failed).
	procRoot := l.jobs.ProcRoot
	if procRoot == "" {
		procRoot = "/proc"
	}
	comm, readErr := os.ReadFile(filepath.Join(procRoot, strconv.Itoa(pid), "comm"))
	// Без ended задание живо только пока pid существует и comm остаётся worker;
	// иначе упавший worker без status.json навсегда отложил бы сводку.
	jobLive := job.Ended.IsZero() && readErr == nil && strings.TrimSpace(string(comm)) == "worker"
	cwd := ""
	if in, ok := l.byName[job.Master]; ok {
		cwd = in.Cwd
	}
	return policy.WorkerJob{ID: job.ID, Master: job.Master, Cwd: cwd, Live: jobLive}, true, err
}

func (l *liveSessions) ByName(name string) (policy.Target, bool) {
	in, ok := l.byName[name]
	if !ok || in.SocketPath == "" {
		return policy.Target{}, false
	}
	return policy.Target{Name: in.Name, Pid: in.Pid, Socket: in.SocketPath}, true
}

func (a *app) live() (*liveSessions, error) {
	m, err := a.reg.Alive()
	if err != nil {
		return nil, fmt.Errorf("живые сессии: %w", err)
	}
	return &liveSessions{reg: a.reg, log: a.log, byName: m, jobs: a.workerJobs()}, nil
}

// workerJobs — задания worker на ноуте: папка состояния и папка cgroup живых unit бойцов (подменяются в тестах).
func (a *app) workerJobs() *cpuwatch.Jobs {
	jobsDir := a.workerJobsDir
	if jobsDir == "" {
		jobsDir = filepath.Join(a.home, ".local", "state", "worker")
	}
	units := a.workerUnitDirs()
	if a.workerUnitsDir != "" {
		units = []string{a.workerUnitsDir}
	}
	return &cpuwatch.Jobs{Dir: jobsDir, Units: units}
}

// workerUnitDirs — папки cgroup, где живут unit бойцов worker: app.slice (до переноса) и agents.slice своего user@.
func (a *app) workerUnitDirs() []string {
	if a.workerUnitsDir != "" {
		return []string{a.workerUnitsDir}
	}
	base := fmt.Sprintf("/sys/fs/cgroup/user.slice/user-%d.slice/user@%d.service", a.uid, a.uid)
	return []string{filepath.Join(base, "app.slice"), filepath.Join(base, "agents.slice")}
}

// tmpFactor — множитель порога по давлению памяти. Давление не прочиталось —
// порог без поправки (множитель 1), с записью в журнал: недочитанный /proc
// не повод ни пропускать проход, ни ужесточать порог.
func (a *app) tmpFactor(cfg *policy.Config) float64 {
	if a.tmpFactorForTest != nil {
		return a.tmpFactorForTest()
	}
	p, err := pressure.ReadMemory(procRoot)
	if err != nil {
		a.warn("tmp", "давление памяти не прочиталось, порог без поправки", "err", err)
		return 1
	}
	return cfg.Factor(p)
}

// loadUserState — состояние эскалации; нет файла или он битый — с нуля
// (битый — с записью в журнал: счётчики сводок начнутся заново).
func (a *app) loadUserState() *policy.UserState {
	st := &policy.UserState{}
	b, err := os.ReadFile(a.tmpStatePath())
	if errors.Is(err, os.ErrNotExist) {
		return st
	}
	if err == nil {
		err = json.Unmarshal(b, st)
	}
	if err != nil {
		a.warn("tmp", "состояние сброшено", "err", err)
		return &policy.UserState{}
	}
	return st
}

func (a *app) saveUserState(st *policy.UserState) error {
	b, err := json.MarshalIndent(st, "", " ")
	if err != nil {
		return fmt.Errorf("состояние tmp: %w", err)
	}
	return atomicfile.Write(a.tmpStatePath(), b, 0o600)
}

func copyAlerts(m map[string]*policy.AlertState) map[string]*policy.AlertState {
	out := make(map[string]*policy.AlertState, len(m))
	for k, v := range m {
		c := *v
		out[k] = &c
	}
	return out
}

const tmpSummaryRoot = "/tmp"

// tmpfilesOctalDigits — длина восьмеричного escape в systemd (\NNN).
const tmpfilesOctalDigits = 3

// errTmpfilesNUL — escape даёт NUL: systemd отвергает такую строку целиком, в любом поле.
var errTmpfilesNUL = errors.New("escape даёт NUL")

func tmpfilesSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\r' || c == '\n'
}

func tmpfilesFields(line string) ([]string, error) {
	var fields []string
	for i := 0; i < len(line) && len(fields) < 6; {
		for i < len(line) && tmpfilesSpace(line[i]) {
			i++
		}
		if i == len(line) {
			break
		}
		field, next, err := tmpfilesField(line, i)
		if err != nil {
			return nil, err
		}
		fields = append(fields, field)
		i = next
	}
	return fields, nil
}

func tmpfilesField(line string, i int) (string, int, error) {
	var field strings.Builder
	var quote byte
	for i < len(line) {
		c := line[i]
		if quote != 0 && c == quote {
			quote = 0
			i++
			continue
		}
		if quote == 0 && (c == '\'' || c == '"') {
			quote = c
			i++
			continue
		}
		if quote == 0 && tmpfilesSpace(c) {
			return field.String(), i, nil
		}
		if c == '\\' {
			decoded, next, err := tmpfilesEscape(line, i)
			if err != nil {
				return "", i, err
			}
			field.WriteString(decoded)
			i = next
			continue
		}
		field.WriteByte(c)
		i++
	}
	if quote != 0 {
		return "", i, fmt.Errorf("незакрытая кавычка")
	}
	return field.String(), i, nil
}

func tmpfilesEscape(line string, i int) (string, int, error) {
	if i+1 >= len(line) {
		return "", i, fmt.Errorf("неполная C escape-последовательность")
	}
	c := line[i+1]
	plain := map[byte]byte{'a': '\a', 'b': '\b', 'f': '\f', 'n': '\n', 'r': '\r', 't': '\t', 'v': '\v', '\\': '\\', '\'': '\'', '"': '"', 's': ' '}
	if value, ok := plain[c]; ok {
		return string(value), i + 2, nil
	}
	width, bits := 0, 0
	switch c {
	case 'x':
		width, bits = 2, 8
	case 'u':
		width, bits = 4, 16
	case 'U':
		width, bits = 8, 32
	case '0', '1', '2', '3', '4', '5', '6', '7':
		// systemd cunescape: ровно три восьмеричные цифры, не больше \377.
		if i+tmpfilesOctalDigits+1 > len(line) {
			return "", i, fmt.Errorf("неполная C escape-последовательность \\%c", c)
		}
		value, err := strconv.ParseUint(line[i+1:i+tmpfilesOctalDigits+1], 8, 8)
		if err != nil {
			return "", i, fmt.Errorf("неверная C escape-последовательность \\%c", c)
		}
		if value == 0 {
			return "", i, errTmpfilesNUL
		}
		return string([]byte{byte(value)}), i + tmpfilesOctalDigits + 1, nil
	default:
		return "", i, fmt.Errorf("неизвестная C escape-последовательность \\%c", c)
	}
	if i+2+width > len(line) {
		return "", i, fmt.Errorf("неполная C escape-последовательность \\%c", c)
	}
	value, err := strconv.ParseUint(line[i+2:i+2+width], 16, bits)
	if err != nil {
		return "", i, fmt.Errorf("неверная C escape-последовательность \\%c", c)
	}
	if value == 0 {
		return "", i, errTmpfilesNUL
	}
	if bits == 8 {
		return string([]byte{byte(value)}), i + 2 + width, nil
	}
	if !utf8.ValidRune(rune(value)) {
		return "", i, fmt.Errorf("недопустимый Unicode escape")
	}
	return string(rune(value)), i + 2 + width, nil
}

// tmpfilesDirectory разбирает тип и путь правила, возвращая причину пропуска.
func tmpfilesDirectory(line string) (path, reason string, err error) {
	return tmpfilesDirectoryIn(line, []string{tmpSummaryRoot})
}

func tmpfilesDirectoryIn(line string, roots []string) (path, reason string, err error) {
	fields, err := tmpfilesFields(line)
	if err != nil {
		return "", "", err
	}
	if len(fields) < 2 {
		return "", "не хватает полей", nil
	}
	typeAndMods := fields[0]
	if typeAndMods == "" {
		return "", "пустой тип правила", nil
	}
	switch typeAndMods[0] {
	case 'd', 'D', 'v', 'q', 'Q':
	default:
		return "", "тип строки не создаёт каталог", nil
	}
	for _, mod := range typeAndMods[1:] {
		if !strings.ContainsRune("!-=~^+$", mod) {
			return "", "неизвестный модификатор", nil
		}
	}
	path = fields[1]
	if path == "" {
		return "", "пустой путь", nil
	}
	if strings.Contains(path, "%") {
		return "", "спецификатор %", nil
	}
	if !filepath.IsAbs(path) {
		return "", "путь не абсолютный", nil
	}
	path = filepath.Clean(path)
	root := ""
	for _, candidate := range roots {
		rel, relErr := filepath.Rel(candidate, path)
		if relErr != nil {
			return "", "", fmt.Errorf("путь %q: проверить корень сводки tmp: %w", path, relErr)
		}
		if rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			root = candidate
			break
		}
	}
	if root == "" {
		return "", "путь вне корня сводки tmp", nil
	}
	if path == root { // d /tmp — сама папка сводки: исключить её значило бы молча выключить всю сводку
		return "", "корень сводки tmp", nil
	}
	return path, "", nil
}

// tmpConfig добавляет user-tmpfiles.d к обычным правилам ignore для всех потребителей [tmp].
func (a *app) tmpConfig(cfg *policy.Config) *policy.Config {
	updated := *cfg
	updated.Ignore = append([]string(nil), cfg.Ignore...)
	dir := cfg.TmpfilesDir
	if dir == "" {
		return &updated
	}
	patterns, err := filepath.Glob(filepath.Join(dir, "*.conf"))
	if err != nil {
		a.log.Warn("aguard tmp: список user-tmpfiles.d", "err", err)
		return &updated
	}
	for _, name := range patterns {
		f, err := os.Open(name)
		if err != nil {
			a.log.Warn("aguard tmp: файл user-tmpfiles.d не прочитан", "path", name, "err", err)
			continue
		}
		scanner := bufio.NewScanner(f)
		lineNo := 0
		for scanner.Scan() {
			lineNo++
			line := strings.TrimSpace(scanner.Text())
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			path, reason, parseErr := tmpfilesDirectoryIn(line, cfg.Roots)
			if parseErr != nil {
				a.log.Debug("aguard tmp: строка user-tmpfiles.d пропущена", "path", name, "line", lineNo, "reason", parseErr.Error(), "text", line)
				continue
			}
			if reason != "" {
				a.log.Debug("aguard tmp: строка user-tmpfiles.d пропущена", "path", name, "line", lineNo, "reason", reason, "text", line)
				continue
			}
			updated.Ignore = append(updated.Ignore, path, filepath.Join(path, "**"))
		}
		if err := scanner.Err(); err != nil {
			a.log.Warn("aguard tmp: файл user-tmpfiles.d прочитан не полностью", "path", name, "err", err)
		}
		if err := f.Close(); err != nil {
			a.log.Warn("aguard tmp: файл user-tmpfiles.d не закрыт", "path", name, "err", err)
		}
	}
	return &updated
}

// tmpRound — один проход: учёт, план, доставка (или запись в observe), кеши.
func (a *app) tmpRound(cfg *policy.Config, dry bool) error {
	return a.tmpRoundContext(context.Background(), cfg, dry)
}

func (a *app) tmpRoundContext(ctx context.Context, cfg *policy.Config, dry bool) error {
	cfg = a.tmpConfig(cfg)
	now := a.currentTime()
	snap, err := a.snapshot(cfg)
	if err != nil {
		return err
	}
	if age := now.Sub(snap.Updated); age > 3*cfg.Interval.D() {
		a.warn("tmp", "снимок трекера старый: есть ли строки «слежение: простой» в журнале, жив ли aguard-track-helper?", "age", policy.HumanAge(age))
	}
	live, err := a.live()
	if err != nil {
		return err
	}
	st := a.loadUserState()
	if st.Mode != cfg.Mode {
		st = &policy.UserState{Mode: cfg.Mode}
	}
	prev := copyAlerts(st.Alerts)
	items := cfg.Items(snap.Entries, a.uid)
	if err := policy.ResolveWorkerJobs(items, live); err != nil {
		a.warn("tmp", "часть заданий worker не прочиталась: записи без найденного задания сгруппированы прежним способом", "err", err)
		a.note("tmp", "worker_lookup_failed", "", "", 1, "errors")
	}
	tmpItems, groups, varGroups, factor, varTmpScanned, err := a.tmpGroupsDetailed(ctx, cfg, now, items)
	if err != nil {
		return err
	}
	a.markTmpHolders(a.procRoot(), cfg, groups, live)
	sums, deferred := planTmp(cfg, now, groups, live, st, factor, tmpItems)
	litter := make([]report.Rec, 0, len(items))
	for i := range items {
		it := &items[i]
		litter = append(litter, report.Rec{Path: it.Entry.Path, Class: it.Class, Life: now.Sub(it.Entry.Born), MaxBytes: it.Entry.MaxBytes, Bytes: it.Entry.Bytes, Live: true})
	}
	allGroups := append(append([]policy.Group(nil), groups...), varGroups...)
	a.log.Info(fmt.Sprintf("aguard tmp %s: %s, сводок %d (записей %d), отложено записей %d, %s",
		cfg.Mode, policy.OverText(items, allGroups, factor), len(sums), policy.Count(sums), policy.Count(deferred), tmpLitterLogText(litter)))
	if dry {
		a.printDry(cfg, allGroups, sums, deferred, now)
		a.caches(ctx, cfg, tmpItems, true)
		return nil
	}
	var texts []byte
	for i := range sums {
		s := &sums[i]
		msg := cfg.Message(s, now, false)
		texts = fmt.Appendf(texts, "=== %s %s, записей %d\n%s\n\n", now.Format(time.RFC3339), s.Target.Key(), len(s.Lines), msg)
		if cfg.Mode != policy.ModeAlert {
			a.log.Info("aguard tmp observe: отправил бы", "to", s.Target.Key(), "entries", len(s.Lines))
			a.note("tmp", "would_send", "", s.Target.Key(), int64(len(s.Lines)), "entries")
			continue
		}
		if err := a.tmpSend(cfg, s.Target, "tmp.summary", msg); err != nil {
			quiet := a.quietFailure("tmp", err)
			if !quiet {
				a.log.Warn("aguard tmp: сводка не доставлена", "to", s.Target.Key(), "err", err)
				a.note("tmp", "send_failed", "", s.Target.Key(), int64(len(s.Lines)), "entries")
			}
			restoreTmpAlerts(st, s.Lines, prev)
			continue
		}
		a.log.Info("aguard tmp: сводка", "to", s.Target.Key(), "entries", len(s.Lines))
		a.note("tmp", "sent", "", s.Target.Key(), int64(len(s.Lines)), "entries")
	}
	varTmpSendFailed := false
	if len(varGroups) > 0 {
		target, ok := live.ByName(cfg.Lead)
		if !ok {
			varTmpSendFailed = true
			a.log.Warn("aguard tmp: живая сессия лида для /var/tmp не найдена", "lead", cfg.Lead)
			texts = fmt.Appendf(texts, "=== %s /var/tmp, сводка не доставлена: живая сессия лида %s не найдена\n\n", now.Format(time.RFC3339), cfg.Lead)
		} else {
			sum := varTmpSummary(target, varGroups, now, factor)
			msg := cfg.Message(sum, now, false)
			texts = fmt.Appendf(texts, "=== %s %s, записей %d\n%s\n\n", now.Format(time.RFC3339), target.Key(), len(sum.Lines), msg)
			varTmpSendFailed = a.sendVarTmpSummary(cfg, sum, now, a.tmpSend)
		}
	}
	if err := a.finishVarTmpScan(now, varTmpScanned, varTmpSendFailed, dry); err != nil {
		a.warn("tmp", "состояние обхода /var/tmp не сохранено", "err", err)
	}
	if len(texts) > 0 {
		if err := os.WriteFile(filepath.Join(a.dir("tmp"), "last-summaries.txt"), texts, 0o600); err != nil {
			a.warn("tmp", "последние сводки", "err", err)
		}
	}
	a.caches(ctx, cfg, tmpItems, false)
	return a.saveUserState(st)
}

func varTmpSummary(target policy.Target, groups []policy.Group, now time.Time, factor float64) *policy.Summary {
	sum := &policy.Summary{Target: target, Factor: factor, Pressure: factor < 1}
	for i := range groups {
		for j := range groups[i].Items {
			sum.Lines = append(sum.Lines, policy.Line{Item: groups[i].Items[j], Rel: policy.RelNoCreator})
		}
	}
	sort.SliceStable(sum.Lines, func(i, j int) bool { return sum.Lines[i].Item.GBMin(now) > sum.Lines[j].Item.GBMin(now) })
	return sum
}

func planTmp(cfg *policy.Config, now time.Time, groups []policy.Group, live policy.Live, st *policy.UserState, factor float64, items []policy.Item) ([]policy.Summary, []policy.Summary) {
	st.Forget(items)
	return cfg.Plan(now, groups, live, st, factor)
}

func (a *app) sendVarTmpSummary(cfg *policy.Config, sum *policy.Summary, now time.Time,
	send func(*policy.Config, policy.Target, guide.Kind, string) error) bool {
	msg := cfg.Message(sum, now, false)
	if cfg.Mode != policy.ModeAlert {
		a.log.Info("aguard tmp observe: отправил бы", "to", sum.Target.Key(), "entries", len(sum.Lines))
		a.note("tmp", "would_send", "", sum.Target.Key(), int64(len(sum.Lines)), "entries")
		return false
	}
	if err := send(cfg, sum.Target, "tmp.summary", msg); err != nil {
		a.log.Warn("aguard tmp: сводка /var/tmp не доставлена", "to", sum.Target.Key(), "err", err)
		return true
	}
	a.log.Info("aguard tmp: сводка /var/tmp", "to", sum.Target.Key(), "entries", len(sum.Lines))
	a.varTmpPending.Reported = appendUniqueVarTmpKeys(a.varTmpPending.Reported,
		varTmpSummaryKeys(sum, a.varTmpPendingKeys, cfg.Policy.MaxListed)...)
	return false
}

func varTmpSummaryKeys(sum *policy.Summary, candidates []varTmpKey, maxListed int) []varTmpKey {
	if maxListed < 1 {
		return nil
	}
	byPath := make(map[string]varTmpKey, len(candidates))
	for _, key := range candidates {
		byPath[key.Path] = key
	}
	var reported []varTmpKey
	for i := 0; i < len(sum.Lines) && i < maxListed; i++ {
		if key, ok := byPath[sum.Lines[i].Item.Entry.Path]; ok {
			reported = append(reported, key)
		}
	}
	return reported
}

func (a *app) varTmpScanAllowed(cfg *policy.Config, now time.Time) bool {
	if !cfg.VarTmp {
		return false
	}
	if err := a.loadVarTmpState(); err != nil {
		a.warn("tmp", "состояние обхода /var/tmp не прочитано", "err", err)
		return false
	}
	return varTmpScanDue(cfg, a.varTmpLastScan, now)
}

func (a *app) tmpGroups(ctx context.Context, cfg *policy.Config, now time.Time, items []policy.Item) ([]policy.Item, []policy.Group, float64, bool, error) {
	tmpItems, groups, varGroups, factor, scanned, err := a.tmpGroupsDetailed(ctx, cfg, now, items)
	return tmpItems, append(groups, varGroups...), factor, scanned, err
}

func (a *app) tmpGroupsDetailed(ctx context.Context, cfg *policy.Config, now time.Time, items []policy.Item) ([]policy.Item, []policy.Group, []policy.Group, float64, bool, error) {
	var tmpItems []policy.Item
	for i := range items {
		if !inTmpEntry(items[i].Entry.Path, []string{varTmpRoot}) {
			tmpItems = append(tmpItems, items[i])
		}
	}
	factor := a.tmpFactor(cfg)
	groups := cfg.Over(now, tmpItems, factor)
	if !a.varTmpScanAllowed(cfg, now) {
		return tmpItems, groups, nil, factor, false, nil
	}
	a.varTmpPendingKeys = nil
	procRoot := a.procRoot()
	yielder := a.pressureYielder("tmp-var-tmp", func(err error) {
		a.warn("tmp", "замер машины для паузы обхода /var/tmp", "err", err)
	}, cfg.Lead, cfg.SendAuth)
	root := a.varTmpRootDir
	if root == "" {
		root = varTmpRoot
	}
	statPath := a.varTmpStat
	if statPath == nil {
		statPath = os.Stat
	}
	entries, keys, present, rootErrors, err := readVarTmpRootWith(root, a.uid, statPath)
	if err != nil {
		a.warn("tmp", "записи /var/tmp не проверены", "err", err)
		return tmpItems, groups, nil, factor, false, nil
	}
	for _, e := range rootErrors {
		a.log.Warn("aguard tmp: запись /var/tmp неизвестна, пропущена", "path", e.Path, "err", e.Err)
	}
	keyByPath := make(map[string]varTmpKey, len(keys))
	for _, key := range keys {
		keyByPath[key.Path] = key
	}
	varItems := cfg.Items(entries, a.uid)
	varGroups, walkErrors, eligible, err := varTmpGroupsWithKeys(ctx, root, varItems, keyByPath, now, cfg.VarTmpAge.D(), int64(cfg.Policy.MinEntry), a.uid, procRoot, yielder.Wait)
	for _, e := range walkErrors {
		a.log.Warn("aguard tmp: запись /var/tmp неизвестна, пропущена", "err", e)
	}
	if err != nil {
		a.warn("tmp", "записи /var/tmp не проверены", "err", err)
		return tmpItems, groups, nil, factor, false, nil
	}
	state := pruneVarTmpState(a.varTmpState, present, keyByPath)
	if a.varTmpStateMissing {
		state.Seeded = appendUniqueVarTmpKeys(state.Seeded, eligible...)
		varGroups = nil
		if a.log != nil {
			a.log.Info(fmt.Sprintf("aguard tmp: засев /var/tmp: %d записей", len(eligible)))
		}
	} else {
		known := make(map[varTmpKey]bool, len(state.Seeded)+len(state.Reported))
		for _, k := range state.Seeded {
			known[k] = true
		}
		for _, k := range state.Reported {
			known[k] = true
		}
		varGroups = filterVarTmpGroups(varGroups, known, keyByPath, now)
		for _, g := range varGroups {
			for i := range g.Items {
				if k, ok := keyByPath[g.Items[i].Entry.Path]; ok {
					a.varTmpPendingKeys = append(a.varTmpPendingKeys, k)
				}
			}
		}
	}
	state.LastScan = now
	a.varTmpPending = &state
	return tmpItems, groups, varGroups, factor, true, nil
}

type varTmpPersistentState struct {
	LastScan time.Time   `json:"last_scan"`
	Seeded   []varTmpKey `json:"seeded,omitempty"`
	Reported []varTmpKey `json:"reported,omitempty"`
}

func (a *app) varTmpStatePath() string { return filepath.Join(a.dir("tmp"), "var-tmp-state.json") }

func (a *app) loadVarTmpState() error {
	if a.varTmpStateLoaded {
		return nil
	}
	data, err := os.ReadFile(a.varTmpStatePath())
	if errors.Is(err, os.ErrNotExist) {
		a.varTmpStateLoaded = true
		a.varTmpStateMissing = true
		return nil
	}
	if err != nil {
		return fmt.Errorf("прочитать состояние %s: %w", a.varTmpStatePath(), err)
	}
	var state varTmpPersistentState
	if err := json.Unmarshal(data, &state); err != nil {
		return fmt.Errorf("разобрать состояние %s: %w", a.varTmpStatePath(), err)
	}
	a.varTmpState, a.varTmpLastScan, a.varTmpStateLoaded = state, state.LastScan, true
	return nil
}

func appendUniqueVarTmpKeys(base []varTmpKey, add ...varTmpKey) []varTmpKey {
	set := make(map[varTmpKey]bool, len(base)+len(add))
	for _, k := range base {
		set[k] = true
	}
	for _, k := range add {
		if !set[k] {
			base = append(base, k)
			set[k] = true
		}
	}
	sort.Slice(base, func(i, j int) bool {
		if base[i].Path != base[j].Path {
			return base[i].Path < base[j].Path
		}
		if base[i].Dev != base[j].Dev {
			return base[i].Dev < base[j].Dev
		}
		return base[i].Ino < base[j].Ino
	})
	return base
}

func pruneVarTmpState(state varTmpPersistentState, present []string, current map[string]varTmpKey) varTmpPersistentState {
	paths := make(map[string]bool, len(present))
	for _, p := range present {
		paths[p] = true
	}
	prune := func(keys []varTmpKey) []varTmpKey {
		out := keys[:0]
		for _, k := range keys {
			if !paths[k.Path] {
				continue
			}
			if now, ok := current[k.Path]; ok && now != k {
				continue
			}
			out = append(out, k)
		}
		return out
	}
	state.Seeded, state.Reported = prune(state.Seeded), prune(state.Reported)
	return state
}

func filterVarTmpGroups(groups []policy.Group, known map[varTmpKey]bool, keys map[string]varTmpKey, now time.Time) []policy.Group {
	out := make([]policy.Group, 0, len(groups))
	for _, group := range groups {
		kept := group.Items[:0]
		group.Bytes, group.GBMin = 0, 0
		for i := range group.Items {
			item := group.Items[i]
			key, ok := keys[item.Entry.Path]
			if ok && known[key] {
				continue
			}
			kept = append(kept, item)
			group.Bytes += item.Entry.Bytes
			group.GBMin += item.GBMin(now)
		}
		group.Items = kept
		if len(kept) > 0 {
			out = append(out, group)
		}
	}
	return out
}

func (a *app) finishVarTmpScan(now time.Time, scanned, undelivered, dry bool) error {
	if !scanned || undelivered || dry || a.varTmpPending == nil {
		return nil
	}
	state := *a.varTmpPending
	data, err := json.Marshal(state)
	if err != nil {
		return fmt.Errorf("кодировать состояние /var/tmp: %w", err)
	}
	path := a.varTmpStatePath()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("создать каталог состояния /var/tmp: %w", err)
	}
	if err := atomicfile.Write(path, data, 0o600); err != nil {
		return fmt.Errorf("записать состояние /var/tmp %s: %w", path, err)
	}
	a.varTmpState, a.varTmpLastScan, a.varTmpStateMissing = state, now, false
	a.varTmpPending = nil
	a.varTmpPendingKeys = nil
	return nil
}

func varTmpScanDue(cfg *policy.Config, lastScan, now time.Time) bool {
	return cfg.VarTmp && (lastScan.IsZero() || now.Sub(lastScan) >= cfg.VarTmpInterval.D())
}

func summaryHasVarTmp(sum *policy.Summary) bool {
	if sum.UnlistedVarTmp > 0 {
		return true
	}
	for i := range sum.Lines {
		if sum.Lines[i].Item.DiskBacked {
			return true
		}
	}
	return false
}

func tmpLitterLogText(recs []report.Rec) string {
	groups := report.LitterSummary(recs)
	older := 0
	for _, group := range groups {
		older += group.OlderThanDay
	}
	pattern, count := "нет", 0
	if len(groups) > 0 {
		pattern, count = groups[0].Name, groups[0].Count
	}
	return fmt.Sprintf("малых живых записей старше суток %d, шаблон %s (%d)", older, pattern, count)
}

func restoreTmpAlerts(st *policy.UserState, lines []policy.Line, prev map[string]*policy.AlertState) {
	for i := range lines {
		k := policy.EntryKey(&lines[i].Item)
		if p, ok := prev[k]; ok {
			st.Alerts[k] = p
		} else {
			delete(st.Alerts, k)
		}
	}
}

// caches — общие кеши: при превышении размера чистим старое содержимое
// (только в alert и только своё; в observe и dry-run — запись в журнал).
func (a *app) caches(ctx context.Context, cfg *policy.Config, items []policy.Item, dry bool) {
	pacer := pressuredelete.New(cfg.Remove)
	for i := range items {
		it := &items[i]
		if it.Class != policy.ClassCache || it.Entry.Bytes <= int64(cfg.Cache.Max) {
			continue
		}
		if dry || cfg.Mode != policy.ModeAlert || !cfg.Cache.Clean {
			a.log.Info(fmt.Sprintf("aguard tmp: кеш %s %s > %s — почистил бы файлы старше %s", it.Entry.Path,
				policy.HumanBytes(it.Entry.Bytes), policy.HumanBytes(int64(cfg.Cache.Max)), cfg.Cache.CleanOlder.D()))
			if !dry {
				a.note("tmp", "would_clean", it.Entry.Path, "", it.Entry.Bytes, "bytes")
			}
			continue
		}
		c := cleanOldWithPacer(ctx, it.Entry.Path, time.Now().Add(-cfg.Cache.CleanOlder.D()), a.uid, pacer)
		a.log.Info("aguard tmp: кеш почищен", "path", it.Entry.Path, "files", c.files, "bytes", policy.HumanBytes(c.freed), "batches", c.batches, "waits", c.waits, "wait_limit", c.waitLimit)
		a.note("tmp", "cleaned", it.Entry.Path, "", c.freed, "bytes")
		if c.failed > 0 {
			a.warn("tmp", "часть кеша не почищена", "path", it.Entry.Path, "failed", c.failed, "first", c.first)
		}
	}
	pacer.Flush()
	s := pacer.Stats()
	if !dry && (s.Files > 0 || s.Waits > 0) {
		a.log.Info("aguard tmp: сводка пакетного удаления кешей", "files", s.Files, "bytes", s.Bytes, "batches", s.Batches, "waits", s.Waits, "waited", s.Waited, "wait_limit", s.WaitLimit, "pressure_read_errors", s.PressureReadErrors)
	}
}

// cleaned — итог чистки кеша: сколько файлов снято и места освободилось, сколько не вышло и первая ошибка.
type cleaned struct {
	files     int
	freed     int64
	batches   int64
	waits     int64
	waitLimit int64
	failed    int
	first     error
}

func (c *cleaned) fail(err error) {
	if c.first == nil {
		c.first = err
	}
	c.failed++
}

// cleanOld удаляет свои файлы, к которым не обращались и которые не меняли
// с cutoff, затем опустевшие папки (кроме самой папки кеша). Файлы, ушедшие
// во время обхода, ошибкой не считаются: кеш живёт своей жизнью.
func cleanOld(root string, cutoff time.Time, uid int) cleaned {
	return cleanOldWithConfig(context.Background(), root, cutoff, uid, pressuredelete.Defaults())
}

func cleanOldWithConfig(ctx context.Context, root string, cutoff time.Time, uid int, rmConfig pressuredelete.Config) cleaned {
	pacer := pressuredelete.New(rmConfig)
	c := cleanOldWithPacer(ctx, root, cutoff, uid, pacer)
	batches := pacer.Stats().Batches
	pacer.Flush()
	c.batches += pacer.Stats().Batches - batches
	return c
}

func cleanOldWithPacer(ctx context.Context, root string, cutoff time.Time, uid int, pacer *pressuredelete.Pacer) cleaned {
	var c cleaned
	before := pacer.Stats()
	var dirs []string
	walkErr := noatime.WalkDirStat(root, func(dirfd int, parent string, name []byte, typeID uint8, st *unix.Stat_t, err error) error {
		return cleanOldEntry(ctx, root, cutoff, uid, pacer, &c, &dirs, dirfd, parent, name, typeID, err)
	})
	if walkErr != nil {
		c.fail(walkErr)
	}
	if err := ctx.Err(); err != nil {
		if walkErr == nil {
			c.fail(err)
		}
	} else {
		removeOldDirs(ctx, dirs, uid, &c)
	}
	after := pacer.Stats()
	c.files = int(after.Files - before.Files)
	c.batches = after.Batches - before.Batches
	c.waits = after.Waits - before.Waits
	c.waitLimit = after.WaitLimit - before.WaitLimit
	return c
}

func cleanOldEntry(ctx context.Context, root string, cutoff time.Time, uid int, pacer *pressuredelete.Pacer, c *cleaned, dirs *[]string, dirfd int, parent string, name []byte, typeID uint8, walkErr error) error {
	path := root
	if parent != "" {
		path = filepath.Join(parent, string(name))
	}
	if walkErr != nil {
		if !errors.Is(walkErr, fs.ErrNotExist) {
			c.fail(walkErr)
		}
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if typeID == unix.DT_DIR {
		if path != root {
			*dirs = append(*dirs, path)
		}
		return nil
	}
	// Re-stat immediately before unlink through the parent directory fd from
	// the walk. A wait never separates metadata checks and unlink.
	var current unix.Stat_t
	if err := unix.Fstatat(dirfd, string(name), &current, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		if !errors.Is(err, unix.ENOENT) {
			c.fail(err)
		}
		return nil
	}
	if !eligibleForCleanOld(&current, uid, cutoff) {
		return nil
	}
	if err := unix.Unlinkat(dirfd, string(name), 0); err != nil {
		if !errors.Is(err, unix.ENOENT) {
			c.fail(err)
		}
		return nil
	}
	blocks := current.Blocks * 512
	pacer.Done(1)
	pacer.AddBytes(blocks)
	c.freed += blocks
	if err := pacer.Tick(ctx); err != nil {
		return err
	}
	return nil
}

func eligibleForCleanOld(current *unix.Stat_t, uid int, cutoff time.Time) bool {
	mtime := time.Unix(current.Mtim.Sec, current.Mtim.Nsec)
	atime := time.Unix(current.Atim.Sec, current.Atim.Nsec)
	return int(current.Uid) == uid && !mtime.After(cutoff) && !atime.After(cutoff) && current.Mode&unix.S_IFMT != unix.S_IFDIR
}

func removeOldDirs(ctx context.Context, dirs []string, uid int, c *cleaned) {
	removeOldDirsWith(ctx, dirs, uid, c, prune.RemoveEmptyOwnedDir)
}

func removeOldDirsWith(ctx context.Context, dirs []string, uid int, c *cleaned, removeEmpty func(string, int) error) {
	for i := len(dirs) - 1; i >= 0; i-- {
		if ctx.Err() != nil {
			c.fail(ctx.Err())
			break
		}
		// удаляется только пустая папка; непустая или уже ушедшая — не ошибка
		fi, statErr := os.Lstat(dirs[i])
		if errors.Is(statErr, fs.ErrNotExist) {
			continue
		}
		if statErr != nil {
			c.fail(statErr)
			continue
		}
		t, ok := statTimes(fi)
		if !ok || t.uid != uid || !fi.IsDir() || fi.Mode()&fs.ModeSymlink != 0 {
			continue
		}
		err := removeEmpty(dirs[i], uid)
		if err != nil && !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, syscall.ENOTEMPTY) && !errors.Is(err, syscall.EEXIST) {
			c.fail(err)
		}
	}
}

func (a *app) tmpReport(cfg *policy.Config, since time.Duration) error {
	cfg = a.tmpConfig(cfg)
	snap, err := a.snapshot(cfg)
	if err != nil {
		return err
	}
	var events []record.Event
	bad, err := record.ReadEventFiles(cfg.TrackDir, func(e record.Event) { events = append(events, e) })
	if err != nil {
		return err
	}
	now := time.Now()
	from := time.Time{}
	if since > 0 {
		from = now.Add(-since)
	}
	d := report.Collect(cfg, events, snap, from, a.uid, now)
	d.BadLines = bad
	if err := report.Print(a.out, d); err != nil {
		return err
	}
	live, err := a.live()
	if err != nil {
		return err
	}
	factor := a.tmpFactor(cfg)
	items := cfg.Items(snap.Entries, a.uid)
	if err := policy.ResolveWorkerJobs(items, live); err != nil {
		a.warn("tmp", "часть заданий worker не прочиталась: записи без найденного задания сгруппированы прежним способом", "err", err)
	}
	groups := cfg.Over(now, items, factor)
	a.markTmpHolders(a.procRoot(), cfg, groups, live)
	fmt.Fprintf(a.out, "\n6. Сейчас (режим %s): %s.\n", cfg.Mode, policy.OverText(items, groups, factor))
	for gi := range groups {
		for ii := range groups[gi].Items {
			it := &groups[gi].Items[ii]
			if it.Busy {
				fmt.Fprintf(a.out, "   %s — занята: %s (pid %d); не удалять, пока занята.\n",
					it.Entry.Path, it.BusyCommand, it.BusyPid)
			}
		}
	}
	st := a.loadUserState() // только читаем: report счётчики не меняет
	if st.Mode != cfg.Mode {
		st = &policy.UserState{Mode: cfg.Mode}
	}
	sums, deferred := cfg.Plan(now, groups, live, st, factor)
	for i := range sums {
		s := &sums[i]
		fmt.Fprintf(a.out, "   ближайшая сводка %s: записей %d, %s\n", s.Target.Key(), len(s.Lines), policy.HumanBytes(policy.LinesBytes(s.Lines)))
	}
	for i := range deferred {
		s := &deferred[i]
		until := "без срока (попутно)"
		if !s.NextAt.IsZero() {
			until = "до " + s.NextAt.Format("15:04")
		}
		fmt.Fprintf(a.out, "   отложено для %s %s: записей %d, %s\n", s.Target.Key(), until, len(s.Lines), policy.HumanBytes(policy.LinesBytes(s.Lines)))
	}
	return nil
}

func (a *app) tmpSendTest(cfg *policy.Config, to string, dry bool) error {
	cfg = a.tmpConfig(cfg)
	if to == "" {
		to = cfg.Lead
	}
	live, err := a.live()
	if err != nil {
		return err
	}
	target, ok := live.ByName(to)
	if !ok {
		return fmt.Errorf("живой сессии %q нет", to)
	}
	snap, err := a.snapshot(cfg)
	if err != nil {
		return err
	}
	now := time.Now()
	factor := a.tmpFactor(cfg)
	st := &policy.UserState{}
	var sum *policy.Summary
	items := cfg.Items(snap.Entries, a.uid)
	if err := policy.ResolveWorkerJobs(items, live); err != nil {
		a.warn("tmp", "часть заданий worker не прочиталась: записи без найденного задания сгруппированы прежним способом", "err", err)
	}
	groups := cfg.Over(now, items, factor)
	a.markTmpHolders(a.procRoot(), cfg, groups, live)
	planned, _ := cfg.Plan(now, groups, live, st, factor)
	for i := range planned {
		if planned[i].Target.Key() == target.Key() {
			sum = &planned[i]
		}
	}
	if sum == nil { // адресату сейчас нечего слать — покажем формат на любых записях сверх порога
		sum = &policy.Summary{Target: target, Factor: factor, Pressure: factor < 1}
		for _, g := range groups {
			for i := range g.Items {
				sum.Lines = append(sum.Lines, testLine(&g.Items[i]))
			}
		}
	}
	sort.SliceStable(sum.Lines, func(i, j int) bool {
		if sum.Lines[i].Rel != sum.Lines[j].Rel {
			return sum.Lines[i].Rel < sum.Lines[j].Rel
		}
		return sum.Lines[i].Item.GBMin(now) > sum.Lines[j].Item.GBMin(now)
	})
	if len(sum.Lines) > 5 {
		sum.Lines = sum.Lines[:5]
	}
	msg := cfg.Message(sum, now, true)
	fmt.Fprintln(a.out, msg)
	if dry {
		return nil
	}
	if err := a.tmpSend(cfg, target, "tmp.test", msg); err != nil {
		return err
	}
	fmt.Fprintf(a.out, "\nотправлено в %s (%s)\n", target.Key(), target.Socket)
	return nil
}

// testLine — строка тестовой сводки для записи, адресованной не этой сессии.
func testLine(it *policy.Item) policy.Line {
	l := policy.Line{Item: *it, Rel: policy.RelNoCreator}
	if it.WorkerLive {
		l.Rel, l.CreatorName, l.WorkerJobID = policy.RelWorkerLive, it.WorkerMaster, it.WorkerJobID
		return l
	}
	switch it.Class {
	case policy.ClassSession, policy.ClassFighter:
		l.Rel, l.CreatorName = policy.RelIgnored, it.Entry.Owner.Session.Name
	case policy.ClassNonAgent:
		l.Rel = policy.RelNonAgent
	case policy.ClassOtherUID:
		l.Rel = policy.RelOtherUID
	}
	return l
}

// tmpSend доставляет текст в сокет сессии; токен — только если включён send_auth.
func (a *app) tmpSend(cfg *policy.Config, t policy.Target, kind guide.Kind, msg string) error {
	return a.sendSocket(session.Info{Pid: t.Pid, SocketPath: t.Socket}, t.Key(), cfg.SendAuth, kind, msg)
}

// printDry печатает отправляемые сводки и причину, по которой строки отложены.
func (a *app) printDry(cfg *policy.Config, groups []policy.Group, sums, deferred []policy.Summary, now time.Time) {
	for i := range sums {
		fmt.Fprintf(a.out, "=== сводка %s (pid %d), записей %d\n%s\n\n", sums[i].Target.Key(), sums[i].Target.Pid,
			len(sums[i].Lines), cfg.Message(&sums[i], now, false))
	}
	for i := range deferred {
		a.printDeferred(cfg, &deferred[i], now)
	}
	switch {
	case len(groups) == 0:
		fmt.Fprintln(a.out, "сводок нет: никто не превысил порог")
	case len(sums) == 0 && len(deferred) == 0:
		fmt.Fprintln(a.out, "сводок нет: владельцы сверх порога есть, но ни их сессий, ни лида нет в живых")
	case len(sums) == 0:
		allLiveDeferred := policy.Count(deferred) > 0
		for i := range deferred {
			for j := range deferred[i].Lines {
				allLiveDeferred = allLiveDeferred && deferred[i].Lines[j].Rel == policy.RelWorkerLive
			}
		}
		if allLiveDeferred {
			fmt.Fprintln(a.out, "в этот проход сводок нет: строки живых заданий отложены до попутной отправки или условия повтора")
		} else {
			fmt.Fprintln(a.out, "в этот проход сводок нет: всё сверх порога отложено до повтора верхней ступени")
		}
	}
}

func (a *app) printDeferred(cfg *policy.Config, s *policy.Summary, now time.Time) {
	allLive, hasLive, hasOrdinary := len(s.Lines) > 0, false, false
	for i := range s.Lines {
		allLive = allLive && s.Lines[i].Rel == policy.RelWorkerLive
		if s.Lines[i].Rel == policy.RelWorkerLive {
			hasLive = true
		} else {
			hasOrdinary = true
		}
	}
	switch {
	case allLive:
		fmt.Fprintf(a.out, "=== отложено: %s — %s; записей %d:\n%s\n\n",
			s.Target.Key(), liveDeferredText(s, now, true), len(s.Lines), cfg.Message(s, now, false))
	case hasLive && hasOrdinary:
		fmt.Fprintf(a.out, "=== отложено: %s — строки лестницы уже получали; живые задания: %s; записей %d:\n%s\n\n",
			s.Target.Key(), liveDeferredText(s, now, false), len(s.Lines), cfg.Message(s, now, false))
	default:
		fmt.Fprintf(a.out, "=== отложено: %s уже получал(а) эти записи, повтор не раньше %s (top_repeat), записей %d; текст повтора:\n%s\n\n",
			s.Target.Key(), s.NextAt.Format("15:04"), len(s.Lines), cfg.Message(s, now, false))
	}
}

// liveNoActionText — причина для не названной строки живого задания.
const liveNoActionText = "не названные: строка без действия, отдельным письмом не шлётся — уйдёт попутно со сводкой с действием или при давлении памяти"

func liveDeferredText(s *policy.Summary, now time.Time, showNext bool) string {
	noAction, noRoom, repeat, namedLive := false, false, false, false
	for i := range s.Lines {
		switch s.Lines[i].DeferredReason {
		case policy.DeferredWorkerNoAction:
			noAction = true
		case policy.DeferredWorkerNoRoom:
			noRoom = true
		case policy.DeferredWorkerRepeat:
			repeat = true
			namedLive = true
		}
	}
	var reason strings.Builder
	if noAction {
		reason.WriteString(liveNoActionText)
	}
	if noRoom {
		appendReason(&reason, "не поместились в сводку: уйдут, когда в ней будет место")
	}
	if repeat && namedLive {
		appendReason(&reason, fmt.Sprintf("названные: повтор при росте в %d раза или давлении", policy.LiveWorkerGrowth))
		if showNext && s.NextAt.After(now) {
			fmt.Fprintf(&reason, ", не раньше %s", s.NextAt.Format("15:04"))
		}
	}
	if reason.Len() == 0 {
		reason.WriteString("строка живого задания отложена")
	}
	return reason.String()
}

func appendReason(b *strings.Builder, reason string) {
	if b.Len() > 0 {
		b.WriteString("; ")
	}
	b.WriteString(reason)
}
