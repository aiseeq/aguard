// Package prune implements the guarded cleanup of Claude scratchpad sessions.
package prune

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/aiseeq/aguard/internal/policy"
	"github.com/aiseeq/aguard/internal/pressuredelete"
	"golang.org/x/sys/unix"
)

const (
	ModeLog       = "log"
	ModeAct       = "act"
	DefaultWindow = "02:00-05:00"
)

var ErrWindowEnded = errors.New("night window ended")
var ErrYield = errors.New("machine yield failed")
var ErrMountBoundary = errors.New("session directory crosses a mount boundary")
var ErrLiveSession = errors.New("session became live before deletion")
var ErrCandidateProtected = errors.New("cleanup candidate is protected")

// ErrForeignOwner — в кандидате есть папка или файл другого пользователя: проход его не трогает. Права родителя
// позволили бы ядру удалить чужое, поэтому владельца сверяет сам проход.
var ErrForeignOwner = errors.New("cleanup candidate holds an entry of another user")

// entryOwner — владелец записи по её stat; тест подменяет его, чтобы своя запись выглядела чужой.
var entryOwner = func(stat *unix.Stat_t) uint32 { return stat.Uid }

var uuidRE = regexp.MustCompile(`(?i)^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
var uuidInTextRE = regexp.MustCompile(`(?i)[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`)
var claudeNumberRE = regexp.MustCompile(`(?i)^claude-[0-9]+$`)
var scratchpadDirRE = regexp.MustCompile(`^[0-9]{12}$`)

type Config struct {
	Mode        string                `toml:"mode"`
	OutsideMode string                `toml:"outside_mode"`
	Age         policy.Duration       `toml:"age"`
	Window      string                `toml:"-"`
	Root        string                `toml:"-"`
	Projects    string                `toml:"-"`
	Home        string                `toml:"-"`
	Remove      pressuredelete.Config `toml:"-"`
}
type Candidate struct {
	Path, ID, Reason string
	Bytes            int64
	Age              time.Duration
	Removed          bool
	Ownerless        bool // a claude-1000/s/<N> no transcript names as its scratchpadDirectory
}
type Report struct {
	Items, Outside []Candidate
	Linked         int64
	Err            error
	Removal        pressuredelete.Stats
}

func (r Report) ItemTotals() (deleted, bytes, skipped int64) {
	for _, item := range r.Items {
		if item.Removed {
			deleted++
			bytes += item.Bytes
		} else {
			skipped++
		}
	}
	return deleted, bytes, skipped
}

// ReasonScratchpadNoOwner keeps an old claude-1000/s/<N> that no transcript names as its scratchpadDirectory.
const ReasonScratchpadNoOwner = "хозяин неизвестен: ни один транскрипт не называет этот scratchpad"

// OwnerlessScratchpads counts the claude-1000/s/<N> entries with no owner found, whatever kept them, and their bytes.
func (r Report) OwnerlessScratchpads() (count, bytes int64) {
	for _, item := range r.Items {
		if item.Ownerless {
			count++
			bytes += item.Bytes
		}
	}
	return count, bytes
}

// ReasonIndexRebuilt keeps every claude-1000/s/<N> in a pass that rebuilt a damaged transcript index; removal
// resumes with the next pass (decision of the master, return 6).
const ReasonIndexRebuilt = "индекс транскриптов перестроен в этом проходе"

type Hooks struct {
	Now        func() time.Time
	Live       func(context.Context) (map[string]bool, error)
	Yield      func(context.Context) error
	SetIdle    func() (func() error, error)
	Tickets    func(context.Context) (map[string]bool, error)
	Measure    func(context.Context, string) (int64, time.Time, error)
	References func(context.Context, time.Time, func(context.Context) error) (*References, error)
	ProcRoot   string
}

// SetThreadIdle sets Linux ioprio on the current OS thread. LockOSThread is required
// because Go may otherwise move filesystem work to a thread with default priority.
func SetThreadIdle() (func() error, error) {
	runtime.LockOSThread()
	tid := unix.Gettid()
	const whoProcess = 1
	old, _, errno := unix.Syscall(unix.SYS_IOPRIO_GET, whoProcess, uintptr(tid), 0)
	if errno != 0 {
		runtime.UnlockOSThread()
		return nil, errno
	}
	_, _, errno = unix.Syscall(unix.SYS_IOPRIO_SET, whoProcess, uintptr(tid), uintptr(3<<13))
	if errno != 0 {
		runtime.UnlockOSThread()
		return nil, errno
	}
	return restoreIOPriority(func() error {
		_, _, restoreErr := unix.Syscall(unix.SYS_IOPRIO_SET, whoProcess, uintptr(tid), old)
		if restoreErr != 0 {
			return restoreErr
		}
		return nil
	}, runtime.UnlockOSThread), nil
}

// restoreIOPriority keeps a thread pinned if restoring its old priority fails.
// The locked goroutine exits after Run; the runtime then retires that OS thread.
func restoreIOPriority(set func() error, unlock func()) func() error {
	return func() error {
		if err := set(); err != nil {
			return fmt.Errorf("restore IO priority: %w", err)
		}
		unlock()
		return nil
	}
}

// InWindow uses a local, half-open wall-clock window and supports midnight crossing.
func InWindow(window string, now time.Time) bool {
	start, end, ok := windowBounds(window)
	if !ok || start == end {
		return false
	}
	n := now.In(time.Local)
	m := n.Hour()*60 + n.Minute()
	if start < end {
		return m >= start && m < end
	}
	return m >= start || m < end
}

// ValidWindow reports whether window is a valid local HH:MM-HH:MM interval.
func ValidWindow(window string) bool { _, _, ok := windowBounds(window); return ok }

// WindowKey identifies the local calendar date on which an overnight window began.
func WindowKey(window string, now time.Time) string {
	start, _, ok := windowBounds(window)
	if !ok {
		return ""
	}
	local := now.In(time.Local)
	if start > local.Hour()*60+local.Minute() {
		local = local.AddDate(0, 0, -1)
	}
	return local.Format("2006-01-02")
}

func windowBounds(window string) (int, int, bool) {
	if len(window) != 11 || window[5] != '-' {
		return 0, 0, false
	}
	a, ea := time.Parse("15:04", window[:5])
	b, eb := time.Parse("15:04", window[6:])
	if ea != nil || eb != nil {
		return 0, 0, false
	}
	return a.Hour()*60 + a.Minute(), b.Hour()*60 + b.Minute(), true
}

// Run performs only one bounded pass. It never considers entries outside Root/project/UUID.
func Run(ctx context.Context, c Config, h Hooks) Report {
	result := make(chan Report, 1)
	go func() {
		defer func() {
			if recovered := recover(); recovered != nil {
				result <- Report{Err: fmt.Errorf("prune panic: %v", recovered)}
			}
		}()
		result <- run(ctx, c, h)
	}()
	return <-result
}

// run owns a dedicated goroutine so a failed ioprio restore can leave its OS
// thread locked until this goroutine exits, without pinning the scheduler loop.
func run(ctx context.Context, c Config, h Hooks) (report Report) {
	now := time.Now()
	if h.Now != nil {
		now = h.Now()
	}
	if !InWindow(c.Window, now) {
		return report
	}
	if c.Mode != ModeLog && c.Mode != ModeAct {
		report.Err = fmt.Errorf("invalid mode %q", c.Mode)
		return report
	}
	pass := newScanPass(ctx, c, h, now)
	pass.pacer = pressuredelete.New(c.Remove)
	defer func() { pass.pacer.Flush(); report.Removal = pass.pacer.Stats() }()
	if pass.cfg.OutsideMode == "" {
		pass.cfg.OutsideMode = ModeLog
	}
	if pass.cfg.OutsideMode != ModeLog && pass.cfg.OutsideMode != ModeAct {
		report.Err = fmt.Errorf("invalid outside mode %q", pass.cfg.OutsideMode)
		return report
	}
	pass.yield = pass.guardedYield
	if h.SetIdle == nil {
		report.Err = errors.New("missing IO priority setter")
		return report
	}
	restore, err := h.SetIdle()
	if err != nil {
		report.Err = fmt.Errorf("set IO idle: %w", err)
		return report
	}
	defer func() {
		if restore != nil {
			if restoreErr := restore(); restoreErr != nil {
				report.Err = errors.Join(report.Err, restoreErr)
			}
		}
	}()
	if err := pass.loadLive(); err != nil {
		report.Err = err
		return report
	}
	if err := pass.loadReferences(now); err != nil {
		if !errors.Is(err, ErrWindowEnded) {
			report.Err = err
		}
		return report
	}
	if err := pass.scan(&report); err != nil && !errors.Is(err, ErrWindowEnded) {
		report.Err = err
	}
	for _, item := range report.Items {
		if strings.Contains(item.Reason, "ссылка") {
			report.Linked++
		}
	}
	return report
}

func (p *scanPass) loadLive() error {
	if p.hooks.Live == nil {
		return errors.New("missing liveness checker")
	}
	live, err := p.hooks.Live(p.ctx)
	if err != nil {
		return fmt.Errorf("live sessions: %w", err)
	}
	p.live = live
	return nil
}

func (p *scanPass) loadReferences(now time.Time) error {
	if p.hooks.References != nil {
		return p.loadIndexedReferences(now)
	}
	return p.loadBasicReferences()
}

func (p *scanPass) loadIndexedReferences(now time.Time) error {
	refs, err := p.hooks.References(p.ctx, now.Add(-p.cfg.Age.D()), p.yield)
	if err != nil {
		if errors.Is(err, ErrWindowEnded) {
			return ErrWindowEnded
		}
		return fmt.Errorf("references: %w", err)
	}
	if refs == nil {
		return errors.New("references: empty snapshot")
	}
	p.refs, p.links, p.transcripts, p.owners = refs, refs.TicketIDs(), refs.TranscriptIDs(), refs.ScratchpadOwners()
	p.indexRebuilt = refs.IndexDropped() != ""
	return nil
}

func (p *scanPass) loadBasicReferences() error {
	if p.hooks.Tickets == nil {
		return errors.New("missing ticket checker")
	}
	links, err := p.hooks.Tickets(p.ctx)
	if err != nil {
		return fmt.Errorf("open tickets: %w", err)
	}
	p.links, p.index = links, newTranscriptIndex()
	if err := p.updateIndex(); err != nil {
		if errors.Is(err, ErrWindowEnded) {
			return ErrWindowEnded
		}
		return fmt.Errorf("transcripts: %w", err)
	}
	return nil
}

// updateIndex brings the pass's own transcript index (no References hook) up to date.
func (p *scanPass) updateIndex() error {
	if err := p.index.update(p.ctx, p.cfg.Projects, p.yield); err != nil {
		return err
	}
	p.transcripts, p.owners = p.index.mentions(p.now.Add(-p.cfg.Age.D())), p.index.owners()
	return nil
}

func newScanPass(ctx context.Context, c Config, h Hooks, now time.Time) scanPass {
	return scanPass{ctx: ctx, cfg: c, hooks: h, now: now, inside: func() bool {
		at := time.Now()
		if h.Now != nil {
			at = h.Now()
		}
		return InWindow(c.Window, at)
	}}
}

type scanPass struct {
	ctx                      context.Context
	cfg                      Config
	hooks                    Hooks
	now                      time.Time
	inside                   func() bool
	yield                    func(context.Context) error
	live, links, transcripts map[string]bool
	refs                     *References
	index                    *transcriptIndex
	owners                   map[string]map[string]bool
	procTargets              procTargets
	procErr                  error
	opened                   map[string]openedDir                // own closed directories opened this pass
	readDir                  func(string) ([]fs.DirEntry, error) // os.ReadDir; tests replace it
	indexRebuilt             bool                                // the saved transcript index was dropped this pass
	pacer                    *pressuredelete.Pacer
}

func (p *scanPass) guardedYield(ctx context.Context) error {
	if !p.inside() {
		return ErrWindowEnded
	}
	if p.hooks.Yield != nil {
		if err := p.hooks.Yield(ctx); err != nil {
			return fmt.Errorf("%w: %w", ErrYield, err)
		}
	}
	if !p.inside() {
		return ErrWindowEnded
	}
	return nil
}

func (p *scanPass) scan(report *Report) error {
	info, err := os.Lstat(p.cfg.Root)
	if err != nil {
		return fmt.Errorf("claude-1000: lstat root: %w", err)
	}
	if !info.IsDir() || info.Mode()&fs.ModeSymlink != 0 {
		return errors.New("claude-1000: root is not a real directory")
	}
	projects, err := os.ReadDir(p.cfg.Root)
	if err != nil {
		return fmt.Errorf("claude-1000: read root: %w", err)
	}
	for _, projectEntry := range projects {
		if err := p.guardedYield(p.ctx); err != nil {
			return err
		}
		if err := p.scanProject(projectEntry, report); err != nil {
			return err
		}
	}
	return p.scanOutside(report)
}

// scanScratchpads covers claude-1000/s/<12 digits>: subagent scratchpads that carry no session UUID.
// Each one is aged and guarded like an outside entry and removed under the inside mode.
func (p *scanPass) scanScratchpads(report *Report) error {
	root := filepath.Join(p.cfg.Root, "s")
	info, err := os.Lstat(root)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err == nil && (!info.IsDir() || info.Mode()&fs.ModeSymlink != 0) {
		err = errors.New("not a real directory")
	}
	var entries []fs.DirEntry
	if err == nil {
		entries, err = os.ReadDir(root)
	}
	if err != nil {
		report.Items = append(report.Items, Candidate{Path: root, Reason: "ошибка чтения scratchpad: " + err.Error()})
		return nil
	}
	prefix := filepath.Base(p.cfg.Root) + "/s/" // scratchpadRefPrefix for the live claude-1000 root
	for _, entry := range entries {
		if err := p.guardedYield(p.ctx); err != nil {
			return err
		}
		if !entry.IsDir() || entry.Type()&fs.ModeSymlink != 0 || !scratchpadDirRE.MatchString(entry.Name()) {
			continue
		}
		if err := p.scanOutsideCandidate(outsideSlot{parent: root, name: entry.Name(), id: prefix + entry.Name(), mode: p.cfg.Mode, list: &report.Items}); err != nil {
			return err
		}
	}
	return nil
}

func (p *scanPass) scanProject(entry fs.DirEntry, report *Report) error {
	if !entry.IsDir() || entry.Type()&fs.ModeSymlink != 0 || !strings.HasPrefix(entry.Name(), "-") {
		return nil
	}
	project := filepath.Join(p.cfg.Root, entry.Name())
	info, err := os.Lstat(project)
	if err != nil || !info.IsDir() || info.Mode()&fs.ModeSymlink != 0 {
		if err == nil {
			err = errors.New("not a real directory")
		}
		report.Items = append(report.Items, Candidate{Path: project, Reason: "ошибка проверки проекта: " + err.Error()})
		return nil
	}
	entries, err := os.ReadDir(project)
	if err != nil {
		report.Items = append(report.Items, Candidate{Path: project, Reason: "ошибка чтения проекта: " + err.Error()})
		return nil
	}
	for _, entry := range entries {
		if err := p.guardedYield(p.ctx); err != nil {
			return err
		}
		if !entry.IsDir() || entry.Type()&fs.ModeSymlink != 0 || !uuidRE.MatchString(entry.Name()) {
			continue
		}
		item, err := p.inspectCandidate(project, entry)
		if item != nil {
			report.Items = append(report.Items, *item)
		}
		if errors.Is(err, ErrWindowEnded) {
			return ErrWindowEnded
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func (p *scanPass) inspectCandidate(project string, entry fs.DirEntry) (*Candidate, error) {
	path := filepath.Join(project, entry.Name())
	item := &Candidate{Path: path, ID: entry.Name()}
	bytes, changed, err := p.measureCandidate(path)
	if err != nil {
		if errors.Is(err, ErrWindowEnded) {
			return nil, ErrWindowEnded
		}
		if errors.Is(err, ErrYield) {
			return nil, err
		}
		item.Reason = "ошибка обхода: " + err.Error()
		return item, nil
	}
	item.Bytes, item.Age = bytes, p.now.Sub(changed)
	item.Reason = eligibleReason(*item, p.cfg.Age.D(), p.live, p.transcripts, p.links)
	if item.Reason == "" && p.cfg.Mode == ModeLog {
		item.Reason = "удалил бы"
	}
	if item.Reason == "" && p.cfg.Mode == ModeAct {
		stop, err := p.revalidateAndAct(item, entry.Name(), filepath.Base(project))
		if err != nil {
			return nil, err
		}
		if stop {
			return item, ErrWindowEnded
		}
	}
	return item, nil
}

func (p *scanPass) measureCandidate(path string) (int64, time.Time, error) {
	return measureWith(p.hooks, path, p.ctx, p.yield)
}

func (p *scanPass) handleCandidateError(item *Candidate, err error, reason string) (bool, error) {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, pressuredelete.ErrPressureRead) {
		return false, err
	}
	if errors.Is(err, ErrWindowEnded) {
		item.Reason = "ночное окно закончилось"
		return true, nil
	}
	if errors.Is(err, ErrYield) {
		return false, err
	}
	if errors.Is(err, ErrMountBoundary) {
		item.Reason = "точка монтирования: " + err.Error()
		return false, nil
	}
	if errors.Is(err, ErrForeignOwner) {
		item.Reason = "чужой владелец: " + err.Error()
		return false, nil
	}
	item.Reason = reason + err.Error()
	return false, nil
}

func (p *scanPass) scanOutside(report *Report) error {
	parent := filepath.Dir(p.cfg.Root)
	targets, procErr := collectProcTargets(p.ctx, p.hooks.ProcRoot, filepath.Dir(p.cfg.Root), os.Getuid(), p.yield)
	if errors.Is(procErr, ErrWindowEnded) || errors.Is(procErr, ErrYield) || errors.Is(procErr, context.Canceled) {
		return procErr
	}
	p.procTargets, p.procErr = targets, procErr
	if err := p.scanScratchpads(report); err != nil {
		return err
	}
	entries, err := os.ReadDir(parent)
	if err != nil {
		return fmt.Errorf("вне claude-1000: read parent: %w", err)
	}
	for _, entry := range entries {
		if !p.inside() {
			return ErrWindowEnded
		}
		if err := p.scanOutsideEntry(entry.Name(), report); err != nil {
			return err
		}
	}
	return nil
}

func (p *scanPass) scanOutsideEntry(name string, report *Report) error {
	if name == filepath.Base(p.cfg.Root) || claudeNumberRE.MatchString(name) {
		return nil
	}
	path := filepath.Join(filepath.Dir(p.cfg.Root), name)
	if name == "glint-probes" {
		// Each child of a real glint-probes directory ages and goes on its own; a symlink stays one entry.
		if info, err := os.Lstat(path); err == nil && info.IsDir() {
			return p.scanGlintProbes(path, report)
		}
	}
	return p.scanOutsideCandidate(outsideSlot{parent: filepath.Dir(p.cfg.Root), name: name, id: name, mode: p.cfg.OutsideMode, list: &report.Outside})
}

func (p *scanPass) scanGlintProbes(root string, report *Report) error {
	entries, err := os.ReadDir(root)
	if err != nil {
		report.Outside = append(report.Outside, Candidate{Path: root, ID: "glint-probes", Reason: "ошибка чтения: " + err.Error()})
		return nil
	}
	for _, entry := range entries {
		if err := p.guardedYield(p.ctx); err != nil {
			return err
		}
		if entry.Type()&fs.ModeSymlink != 0 || (!entry.IsDir() && !entry.Type().IsRegular()) {
			continue
		}
		slot := outsideSlot{parent: root, name: entry.Name(), id: "glint-probes/" + entry.Name(), mode: p.cfg.OutsideMode, list: &report.Outside}
		slot.byMtime = !entry.IsDir()
		if err := p.scanOutsideCandidate(slot); err != nil {
			return err
		}
	}
	return nil
}

// outsideSlot is one directly removable child of parent; list receives its report line.
// byMtime ages a loose file in glint-probes by its own mtime (ctime is ignored).
type outsideSlot struct {
	parent, name, id, mode string
	byMtime                bool
	list                   *[]Candidate
}

func (s outsideSlot) age(now time.Time, tree outsideTree) time.Duration {
	if s.byMtime {
		return now.Sub(tree.Modified)
	}
	return now.Sub(tree.Changed)
}

func (p *scanPass) scanOutsideCandidate(slot outsideSlot) error {
	path := filepath.Join(slot.parent, slot.name)
	tree, err := p.measureOutside(path)
	item := Candidate{Path: path, ID: slot.id, Bytes: tree.Bytes}
	scratchpad := strings.HasPrefix(strings.ToLower(slot.id), scratchpadRefPrefix)
	item.Ownerless = scratchpad && len(p.owners[strings.ToLower(slot.id)]) == 0
	if len(tree.Closed) > 0 {
		// The part in sight decides first: what is hidden can only make the entry younger, and
		// permissions of an entry somebody works in are not ours to change.
		item.Age = slot.age(p.now, tree)
		reason, checkErr := p.outsideKeep(item, tree.Busy, scratchpad)
		switch {
		case checkErr != nil:
			return checkErr
		case reason != "":
			err = nil
		case slot.mode == ModeAct:
			tree, err = p.openAndMeasure(path, tree.Closed)
			item.Bytes = tree.Bytes
		}
	}
	if err == nil && p.hooks.Measure != nil {
		if _, _, measureErr := p.hooks.Measure(p.ctx, path); measureErr != nil {
			err = fmt.Errorf("measure outside candidate: %w", measureErr)
		}
	}
	if err != nil {
		if errors.Is(err, ErrWindowEnded) || errors.Is(err, ErrYield) {
			return err
		}
		if errors.Is(err, errMountIDUnknown) {
			item.Reason = "сомнение: ошибка чтения /proc: " + err.Error()
		} else {
			item.Reason = "ошибка обхода: " + err.Error()
		}
	} else {
		item.Age = slot.age(p.now, tree)
		reason, checkErr := p.outsideKeep(item, tree.Busy, scratchpad)
		if checkErr != nil {
			return checkErr
		}
		item.Reason = reason
		if item.Reason == "" && slot.mode == ModeLog {
			item.Reason = "удалил бы"
		}
		if item.Reason == "" && slot.mode == ModeAct {
			stop, actErr := p.revalidateOutsideAndAct(&item, slot)
			if actErr != nil {
				return actErr
			}
			if stop {
				*slot.list = append(*slot.list, item)
				return ErrWindowEnded
			}
		}
	}
	*slot.list = append(*slot.list, item)
	return nil
}

func (p *scanPass) measureOutside(path string) (outsideTree, error) {
	return measureOutside(path, p.procTargets, p.opened, p.yield, p.ctx)
}

// openAndMeasure opens the closed directories of a candidate and measures it again, until nothing is hidden.
func (p *scanPass) openAndMeasure(path string, closed []string) (outsideTree, error) {
	for {
		for _, dir := range closed {
			if _, again := p.opened[dir]; again {
				return outsideTree{}, fmt.Errorf("directory %s stays closed after chmod: %w", dir, fs.ErrPermission)
			}
			ctimes, err := openOwnDir(path, dir, uint32(os.Getuid()))
			if err != nil {
				return outsideTree{}, err
			}
			if p.opened == nil {
				p.opened = map[string]openedDir{}
			}
			p.opened[dir] = ctimes
		}
		tree, err := p.measureOutside(path)
		if len(tree.Closed) == 0 {
			return tree, err
		}
		closed = tree.Closed
	}
}

// outsideKeep tells why the entry stays, empty when nothing keeps it.
func (p *scanPass) outsideKeep(item Candidate, busy, scratchpad bool) (string, error) {
	if reason := p.outsideReason(item, busy); reason != "" || !scratchpad {
		return reason, nil
	}
	return p.liveTranscriptReason(item.ID)
}

func (p *scanPass) outsideReason(item Candidate, busy bool) string {
	if item.Age < p.cfg.Age.D() {
		return "свежее порога"
	}
	if reason := p.outsideProtection(item.ID, item.Age); reason != "" {
		return reason
	}
	if p.procErr != nil {
		return "сомнение: ошибка чтения /proc: " + p.procErr.Error()
	}
	if busy {
		return "открытый файл или cwd живого процесса"
	}
	return ""
}

// outsideProtection keeps an entry named by an open ticket. A subagent scratchpad claude-1000/s/<N> also stays
// while a transcript changed within the age window names it and the entry itself is younger than 2 × age: sessions that
// check the cleanup list old entries and would keep them forever. It goes only when some main or subagent transcript
// names it as its scratchpadDirectory and none of those sessions is live: with no such transcript its owner is unknown.
func (p *scanPass) outsideProtection(id string, age time.Duration) string {
	id = strings.ToLower(id)
	if outsideTicketLinked(id, p.links) {
		return "ссылка из открытого тикета"
	}
	if !strings.HasPrefix(id, scratchpadRefPrefix) {
		return ""
	}
	if p.transcripts[id] && age < 2*p.cfg.Age.D() {
		return "упоминание в свежем транскрипте"
	}
	if p.indexRebuilt {
		return ReasonIndexRebuilt
	}
	sessions := p.owners[id]
	if len(sessions) == 0 {
		return ReasonScratchpadNoOwner
	}
	if sessions[""] {
		return "сомнение: транскрипт-хозяин без id сессии"
	}
	for session := range sessions {
		if p.live[session] {
			return "scratchpad живой сессии"
		}
	}
	return ""
}

// outsideTicketLinked matches an entry ID (relative to claude-tmp, for example "rev",
// "glint-probes/run-1" or "claude-1000/s/123456789012") against ticket references.
// A reference protects only the entry it names: a parent ("glint-probes") does not
// protect its children, and a wildcard matches only at its own level.
func outsideTicketLinked(name string, links map[string]bool) bool {
	name = strings.TrimRight(name, ".")
	for ref := range links {
		if !strings.HasPrefix(ref, "outside:") {
			continue
		}
		pattern := strings.TrimPrefix(ref, "outside:")
		if pattern == name {
			return true
		}
		prefix, wildcard := strings.CutSuffix(pattern, "*")
		if wildcard && strings.HasPrefix(name, prefix) && refParent(name) == refParent(pattern) {
			return true
		}
	}
	return false
}

// refParent is the part of a claude-tmp relative reference before its last slash ("" at top level).
func refParent(ref string) string {
	if i := strings.LastIndexByte(ref, '/'); i >= 0 {
		return ref[:i]
	}
	return ""
}

func (p *scanPass) revalidateOutsideAndAct(item *Candidate, slot outsideSlot) (bool, error) {
	if err := p.refreshOutsideLinks(); err != nil {
		return false, err
	}
	tree, err := measureOutside(item.Path, procTargets{Inodes: map[inodeKey]struct{}{}, MountDevices: p.procTargets.MountDevices}, p.opened, p.yield, p.ctx)
	if err != nil {
		return p.handleCandidateError(item, err, "повторная проверка возраста: ")
	}
	item.Bytes, item.Age = tree.Bytes, slot.age(p.now, tree)
	item.Reason = p.outsideReason(*item, false)
	if item.Reason != "" {
		return false, nil
	}
	if !p.inside() {
		item.Reason = "ночное окно закончилось"
		return true, nil
	}
	protected := ""
	err = removeRootEntryPaced(slot.parent, slot.name, p.yield, p.ctx, func() error {
		return p.beforeRemoveOutside(item, slot, &protected)
	}, p.afterUnlinkFor(item, ""))
	if errors.Is(err, ErrLiveSession) {
		item.Reason = "живая сессия"
		return false, nil
	}
	if errors.Is(err, ErrCandidateProtected) {
		item.Reason = protected
		return false, nil
	}
	if err != nil {
		return p.handleCandidateError(item, err, "ошибка удаления: ")
	}
	item.Removed, item.Reason = true, "удалил"
	return false, nil
}

func (p *scanPass) refreshOutsideLinks() error {
	if p.refs != nil {
		if err := p.refs.Refresh(p.ctx, p.yield); err != nil {
			return fmt.Errorf("refresh reference snapshot: %w", err)
		}
		p.links, p.transcripts, p.owners = p.refs.TicketIDs(), p.refs.TranscriptIDs(), p.refs.ScratchpadOwners()
		return nil
	}
	links, err := p.hooks.Tickets(p.ctx)
	if err != nil {
		return fmt.Errorf("recheck ticket links: %w", err)
	}
	p.links = links
	if err := p.updateIndex(); err != nil {
		return fmt.Errorf("recheck transcripts: %w", err)
	}
	return nil
}

func (p *scanPass) beforeRemoveOutside(item *Candidate, slot outsideSlot, protected *string) error {
	if err := p.refreshOutsideLinks(); err != nil {
		*protected = "сомнение: ошибка чтения ссылок: " + err.Error()
		return ErrCandidateProtected
	}
	if strings.HasPrefix(strings.ToLower(item.ID), scratchpadRefPrefix) {
		live, err := p.hooks.Live(p.ctx)
		if err != nil {
			*protected = "сомнение: живые сессии: " + err.Error()
			return ErrCandidateProtected
		}
		p.live = live
	}
	targets, err := collectProcTargets(p.ctx, p.hooks.ProcRoot, filepath.Dir(p.cfg.Root), os.Getuid(), p.yield)
	if err != nil {
		if errors.Is(err, ErrWindowEnded) || errors.Is(err, ErrYield) || errors.Is(err, context.Canceled) {
			return err
		}
		*protected = "сомнение: ошибка чтения /proc: " + err.Error()
		return ErrCandidateProtected
	}
	latest, err := measureOutside(item.Path, targets, p.opened, p.yield, p.ctx)
	if err != nil {
		return err
	}
	item.Bytes, item.Age = latest.Bytes, slot.age(p.now, latest)
	if latest.Busy {
		*protected = "открытый файл или cwd живого процесса"
		return ErrCandidateProtected
	}
	if item.Age < p.cfg.Age.D() {
		*protected = "свежее порога"
		return ErrCandidateProtected
	}
	if reason := p.outsideProtection(item.ID, item.Age); reason != "" {
		*protected = reason
		return ErrCandidateProtected
	}
	if strings.HasPrefix(strings.ToLower(item.ID), scratchpadRefPrefix) {
		reason, err := p.liveTranscriptReason(item.ID)
		if err != nil {
			return err
		}
		if reason != "" {
			*protected = reason
			return ErrCandidateProtected
		}
	}
	if !p.inside() {
		return ErrWindowEnded
	}
	return nil
}

// liveTranscriptReason is the check of a claude-1000/s/<N> that does not trust the transcript index: it reads the
// transcripts of live sessions, main and subagent, directly and keeps the entry if one names s/<N> by the rule of
// eachScratchpadMention, the same as the index, or if they cannot be read. Only the end of the night window and a
// yield failure are errors.
func (p *scanPass) liveTranscriptReason(id string) (string, error) {
	found, err := p.liveTranscriptsName([]byte(strings.TrimPrefix(strings.ToLower(id), scratchpadRefPrefix)))
	if errors.Is(err, ErrWindowEnded) || errors.Is(err, ErrYield) || errors.Is(err, context.Canceled) {
		return "", err
	}
	if err != nil {
		return "сомнение: прямая проверка транскриптов живых сессий: " + err.Error(), nil
	}
	if found {
		return "упоминание в транскрипте живой сессии", nil
	}
	return "", nil
}

func (p *scanPass) liveTranscriptsName(name []byte) (bool, error) {
	paths, err := p.liveTranscriptPaths()
	if err != nil {
		return false, err
	}
	for _, path := range paths {
		// A file listed a moment ago that is gone now is an error too: the entry stays.
		if found, err := transcriptNamesScratchpad(p.ctx, path, name, p.yield); err != nil || found {
			return found, err
		}
	}
	return false, nil
}

// liveTranscriptPaths lists the main and subagent transcripts of live sessions; any directory it cannot read is
// an error (filepath.Glob would hide it).
func (p *scanPass) liveTranscriptPaths() ([]string, error) {
	readDir := p.readDir
	if readDir == nil {
		readDir = os.ReadDir
	}
	live := map[string]bool{}
	for session, alive := range p.live {
		if session = strings.ToLower(session); alive && uuidRE.MatchString(session) {
			live[session] = true
		}
	}
	if len(live) == 0 {
		return nil, nil
	}
	projects, err := readDir(p.cfg.Projects)
	if err != nil {
		return nil, fmt.Errorf("read transcript projects %s: %w", p.cfg.Projects, err)
	}
	var paths []string
	for _, project := range projects {
		if !project.IsDir() || project.Type()&fs.ModeSymlink != 0 {
			continue
		}
		dir := filepath.Join(p.cfg.Projects, project.Name())
		entries, err := readDir(dir)
		if err != nil {
			return nil, fmt.Errorf("read transcript directory %s: %w", dir, err)
		}
		for _, entry := range entries {
			name := strings.ToLower(entry.Name())
			if entry.Type().IsRegular() && live[strings.TrimSuffix(name, ".jsonl")] && strings.HasSuffix(name, ".jsonl") {
				paths = append(paths, filepath.Join(dir, entry.Name()))
			}
			if !entry.IsDir() || entry.Type()&fs.ModeSymlink != 0 || !live[name] {
				continue
			}
			subagents, err := p.liveSubagentPaths(readDir, filepath.Join(dir, entry.Name()))
			if err != nil {
				return nil, err
			}
			paths = append(paths, subagents...)
		}
	}
	return paths, nil
}

func (p *scanPass) liveSubagentPaths(readDir func(string) ([]fs.DirEntry, error), sessionDir string) ([]string, error) {
	entries, err := readDir(sessionDir)
	if err != nil {
		return nil, fmt.Errorf("read session directory %s: %w", sessionDir, err)
	}
	var paths []string
	for _, entry := range entries {
		if entry.Name() != "subagents" || !entry.IsDir() {
			continue
		}
		dir := filepath.Join(sessionDir, entry.Name())
		files, err := readDir(dir)
		if err != nil {
			return nil, fmt.Errorf("read subagent transcripts %s: %w", dir, err)
		}
		for _, file := range files {
			if file.Type().IsRegular() && strings.HasSuffix(file.Name(), ".jsonl") {
				paths = append(paths, filepath.Join(dir, file.Name()))
			}
		}
	}
	return paths, nil
}

func (p *scanPass) revalidateAndAct(item *Candidate, id, project string) (bool, error) {
	transcripts := p.transcripts
	var links map[string]bool
	var err error
	if p.refs != nil {
		if err := p.refs.Refresh(p.ctx, p.yield); err != nil {
			return false, fmt.Errorf("refresh reference snapshot: %w", err)
		}
		links, transcripts = p.refs.TicketIDs(), p.refs.TranscriptIDs()
	} else {
		links, err = p.hooks.Tickets(p.ctx)
		if err != nil {
			return false, fmt.Errorf("recheck ticket links: %w", err)
		}
	}
	p.links, p.transcripts = links, transcripts
	bytes, changed, err := p.measureCandidate(item.Path)
	if err != nil {
		return p.handleCandidateError(item, err, "повторная проверка возраста: ")
	}
	item.Bytes, item.Age = bytes, p.now.Sub(changed)
	item.Reason = eligibleReason(*item, p.cfg.Age.D(), nil, transcripts, links)
	if item.Reason != "" {
		return false, nil
	}
	if !p.inside() {
		item.Reason = "ночное окно закончилось"
		return true, nil
	}
	err = removeSessionPaced(p.cfg.Root, project, id, p.yield, p.ctx, func() error {
		live, err := p.hooks.Live(p.ctx)
		if err != nil {
			return fmt.Errorf("recheck session liveness: %w", err)
		}
		if live[strings.ToLower(id)] || live[id] {
			return ErrLiveSession
		}
		return nil
	}, p.afterUnlinkFor(item, id))
	if err != nil {
		if errors.Is(err, ErrLiveSession) {
			item.Reason = "живая сессия"
			return false, nil
		}
		return p.handleCandidateError(item, err, "ошибка удаления: ")
	}
	item.Removed, item.Reason = true, "удалил"
	return false, nil
}

func (p *scanPass) afterUnlink(bytes int64) error {
	p.pacer.Done(1)
	p.pacer.AddBytes(bytes)
	return p.pacer.Tick(p.ctx)
}

func (p *scanPass) afterUnlinkFor(item *Candidate, session string) func(int64) error {
	return func(bytes int64) error {
		before := p.pacer.Stats().Waits
		if err := p.afterUnlink(bytes); err != nil {
			return err
		}
		if p.pacer.Stats().Waits == before {
			return nil
		}
		live, err := p.hooks.Live(p.ctx)
		if err != nil {
			return fmt.Errorf("recheck session liveness after pressure wait: %w", err)
		}
		p.live = live
		if session != "" && (live[strings.ToLower(session)] || live[session]) {
			item.Reason = "живая сессия"
			return ErrLiveSession
		}
		for owner := range p.owners[strings.ToLower(item.ID)] {
			if live[strings.ToLower(owner)] || live[owner] {
				item.Reason = "живая сессия"
				return ErrLiveSession
			}
		}
		return nil
	}
}

func removeSession(root, project, id string, yield func(context.Context) error, ctx context.Context) (result error) {
	return removeSessionChecked(root, project, id, yield, ctx, nil)
}

// removeRootEntryChecked removes one direct child without following its name if it is a symlink.
func removeRootEntryChecked(root, name string, yield func(context.Context) error, ctx context.Context, beforeRemove func() error) (result error) {
	return removeRootEntryPaced(root, name, yield, ctx, beforeRemove, nil)
}

func removeRootEntryPaced(root, name string, yield func(context.Context) error, ctx context.Context, beforeRemove func() error, afterUnlink func(int64) error) (result error) {
	const dirFlags = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_CLOEXEC | unix.O_NOFOLLOW
	rootFD, err := unix.Open(root, dirFlags, 0)
	if err != nil {
		return fmt.Errorf("open cleanup parent %s: %w", root, err)
	}
	defer func() {
		if err := unix.Close(rootFD); err != nil {
			result = errors.Join(result, fmt.Errorf("close cleanup parent %s: %w", root, err))
		}
	}()
	var rootStat unix.Stat_t
	if err := unix.Fstat(rootFD, &rootStat); err != nil {
		return fmt.Errorf("stat cleanup parent %s: %w", root, err)
	}
	rootMountID, err := mountIDAt(rootFD, "", unix.AT_EMPTY_PATH)
	if err != nil {
		return fmt.Errorf("mount id cleanup parent %s: %w", root, err)
	}
	if err := yield(ctx); err != nil {
		return err
	}
	var entry unix.Stat_t
	if err := unix.Fstatat(rootFD, name, &entry, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return fmt.Errorf("stat outside entry %s: %w", name, err)
	}
	if crossesMount(rootStat.Dev, entry.Dev) {
		return fmt.Errorf("%w: %s", ErrMountBoundary, name)
	}
	if err := requireOwnEntry(&entry, name); err != nil {
		return err
	}
	if err := verifyMountBoundaryAt(rootFD, name, unix.AT_SYMLINK_NOFOLLOW, name, rootMountID); err != nil {
		return err
	}
	if entry.Mode&unix.S_IFMT == unix.S_IFDIR {
		if err := preflightDirAt(rootFD, name, rootStat.Dev, rootMountID, yield, ctx); err != nil {
			return err
		}
		if beforeRemove != nil {
			if err := beforeRemove(); err != nil {
				return err
			}
		}
		return removeDirAtPaced(rootFD, name, rootStat.Dev, rootMountID, yield, ctx, afterUnlink)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if beforeRemove != nil {
		if err := beforeRemove(); err != nil {
			return err
		}
	}
	if err := yield(ctx); err != nil {
		return err
	}
	if err := unix.Unlinkat(rootFD, name, 0); err != nil {
		return fmt.Errorf("unlink outside entry %s: %w", name, err)
	}
	if afterUnlink != nil {
		return afterUnlink(entry.Blocks * 512)
	}
	return nil
}

func removeSessionChecked(root, project, id string, yield func(context.Context) error, ctx context.Context, beforeRemove func() error) (result error) {
	return removeSessionPaced(root, project, id, yield, ctx, beforeRemove, nil)
}

func removeSessionPaced(root, project, id string, yield func(context.Context) error, ctx context.Context, beforeRemove func() error, afterUnlink func(int64) error) (result error) {
	const dirFlags = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_CLOEXEC | unix.O_NOFOLLOW
	rootFD, err := unix.Open(root, dirFlags, 0)
	if err != nil {
		return fmt.Errorf("open cleanup root %s: %w", root, err)
	}
	defer func() {
		if err := unix.Close(rootFD); err != nil {
			result = errors.Join(result, fmt.Errorf("close cleanup root %s: %w", root, err))
		}
	}()
	var rootStat unix.Stat_t
	if err := unix.Fstat(rootFD, &rootStat); err != nil {
		return fmt.Errorf("stat cleanup root %s: %w", root, err)
	}
	rootMountID, err := mountIDAt(rootFD, "", unix.AT_EMPTY_PATH)
	if err != nil {
		return fmt.Errorf("mount id cleanup root %s: %w", root, err)
	}
	projectFD, err := unix.Openat(rootFD, project, dirFlags, 0)
	if err != nil {
		return fmt.Errorf("open project %s/%s: %w", root, project, err)
	}
	defer func() {
		if err := unix.Close(projectFD); err != nil {
			result = errors.Join(result, fmt.Errorf("close project %s/%s: %w", root, project, err))
		}
	}()
	var projectStat unix.Stat_t
	if err := unix.Fstat(projectFD, &projectStat); err != nil {
		return fmt.Errorf("stat project %s/%s: %w", root, project, err)
	}
	if crossesMount(rootStat.Dev, projectStat.Dev) {
		return fmt.Errorf("%w: project %s", ErrMountBoundary, project)
	}
	projectMountID, err := mountIDAt(projectFD, "", unix.AT_EMPTY_PATH)
	if err != nil {
		return fmt.Errorf("mount id project %s: %w", project, err)
	}
	if projectMountID != rootMountID {
		return fmt.Errorf("%w: project %s", ErrMountBoundary, project)
	}
	if err := preflightDirAt(projectFD, id, rootStat.Dev, rootMountID, yield, ctx); err != nil {
		return err
	}
	if beforeRemove != nil {
		if err := beforeRemove(); err != nil {
			return err
		}
	}
	return removeDirAtPaced(projectFD, id, rootStat.Dev, rootMountID, yield, ctx, afterUnlink)
}

func crossesMount(rootDev, entryDev uint64) bool { return rootDev != entryDev }

func preflightDirAt(parentFD int, name string, rootDev, rootMountID uint64, yield func(context.Context) error, ctx context.Context) (retErr error) {
	return preflightDirAtWithStat(parentFD, name, rootDev, rootMountID, yield, ctx, unix.Fstatat)
}

func preflightDirAtWithStat(parentFD int, name string, rootDev, rootMountID uint64, yield func(context.Context) error, ctx context.Context, statEntry func(int, string, *unix.Stat_t, int) error) (retErr error) {
	if err := yield(ctx); err != nil {
		return err
	}
	const dirFlags = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_CLOEXEC | unix.O_NOFOLLOW
	fd, err := unix.Openat(parentFD, name, dirFlags, 0)
	if err != nil {
		return fmt.Errorf("open for mount preflight %s: %w", name, err)
	}
	dir := os.NewFile(uintptr(fd), name)
	defer func() { retErr = errors.Join(retErr, dir.Close()) }()
	if err := verifyDirectoryMount(fd, name, rootDev, rootMountID); err != nil {
		return err
	}
	var opened unix.Stat_t
	if err := unix.Fstat(fd, &opened); err != nil {
		return fmt.Errorf("stat for owner preflight %s: %w", name, err)
	}
	if err := requireOwnEntry(&opened, name); err != nil {
		return err
	}
	if err := eachDirectoryEntry(dir, func(entry os.DirEntry) error {
		if err := yield(ctx); err != nil {
			return err
		}
		var stat unix.Stat_t
		if err := statEntry(fd, entry.Name(), &stat, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			return fmt.Errorf("stat for mount preflight %s/%s: %w", name, entry.Name(), err)
		}
		if crossesMount(rootDev, stat.Dev) {
			return fmt.Errorf("%w: %s/%s", ErrMountBoundary, name, entry.Name())
		}
		if err := requireOwnEntry(&stat, filepath.Join(name, entry.Name())); err != nil {
			return err
		}
		if err := verifyMountBoundaryAt(fd, entry.Name(), unix.AT_SYMLINK_NOFOLLOW, filepath.Join(name, entry.Name()), rootMountID); err != nil {
			return err
		}
		if stat.Mode&unix.S_IFMT == unix.S_IFDIR {
			if err := preflightDirAtWithStat(fd, entry.Name(), rootDev, rootMountID, yield, ctx, statEntry); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return fmt.Errorf("read for mount preflight %s: %w", name, err)
	}
	return nil
}

func removeDirAtPaced(parentFD int, name string, rootDev, rootMountID uint64, yield func(context.Context) error, ctx context.Context, afterUnlink func(int64) error) error {
	if err := yield(ctx); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	const dirFlags = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_CLOEXEC | unix.O_NOFOLLOW
	fd, err := unix.Openat(parentFD, name, dirFlags, 0)
	if err != nil {
		return fmt.Errorf("open session entry %s: %w", name, err)
	}
	dir := os.NewFile(uintptr(fd), name)
	if err := verifyDirectoryMount(fd, name, rootDev, rootMountID); err != nil {
		return closeDirectoryAfterError(dir, err)
	}
	var opened unix.Stat_t
	if err := unix.Fstat(fd, &opened); err != nil {
		return closeDirectoryAfterError(dir, fmt.Errorf("stat opened directory %s: %w", name, err))
	}
	if err := requireOwnEntry(&opened, name); err != nil {
		return closeDirectoryAfterError(dir, err)
	}
	if err := allowDirWrite(fd, name); err != nil {
		return closeDirectoryAfterError(dir, err)
	}
	if err := eachDirectoryEntry(dir, func(entry os.DirEntry) error {
		if err := yield(ctx); err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := removeSessionEntryPaced(fd, name, entry.Name(), rootDev, rootMountID, yield, ctx, afterUnlink); err != nil {
			return err
		}
		return nil
	}); err != nil {
		var readErr *directoryReadError
		if errors.As(err, &readErr) {
			err = fmt.Errorf("read session directory %s: %w", name, err)
		}
		return closeDirectoryAfterError(dir, err)
	}
	if err := dir.Close(); err != nil {
		return fmt.Errorf("close session directory %s: %w", name, err)
	}
	if err := yield(ctx); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := nameStillPointsTo(parentFD, name, opened); err != nil {
		return err
	}
	if err := unix.Unlinkat(parentFD, name, unix.AT_REMOVEDIR); err != nil {
		return fmt.Errorf("remove session directory %s: %w", name, err)
	}
	return nil
}

// allowDirWrite gives the owner back the right to remove entries of a read-only directory. The kernel refuses it for
// a directory of another user. A directory that cannot be read never gets here: its contents cannot be checked first.
func allowDirWrite(fd int, name string) error {
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil {
		return fmt.Errorf("stat directory %s: %w", name, err)
	}
	if stat.Mode&0o200 != 0 {
		return nil
	}
	if err := unix.Fchmod(fd, stat.Mode&0o7777|0o200); err != nil {
		return fmt.Errorf("make directory writable %s: %w", name, err)
	}
	return nil
}

func verifyDirectoryMount(fd int, name string, rootDev, rootMountID uint64) error {
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil {
		return fmt.Errorf("stat directory %s: %w", name, err)
	}
	if crossesMount(rootDev, stat.Dev) {
		return fmt.Errorf("%w: %s", ErrMountBoundary, name)
	}
	return verifyMountBoundaryAt(fd, "", unix.AT_EMPTY_PATH, name, rootMountID)
}

func removeSessionEntryPaced(fd int, parentName, entryName string, rootDev, rootMountID uint64, yield func(context.Context) error, ctx context.Context, afterUnlink func(int64) error) error {
	return removeSessionEntryWithStat(fd, parentName, entryName, rootDev, rootMountID, yield, ctx, unix.Fstatat, afterUnlink)
}

func removeSessionEntryWithStat(fd int, parentName, entryName string, rootDev, rootMountID uint64, yield func(context.Context) error, ctx context.Context, statEntry func(int, string, *unix.Stat_t, int) error, afterUnlink func(int64) error) error {
	var stat unix.Stat_t
	if err := statEntry(fd, entryName, &stat, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return fmt.Errorf("stat session entry %s/%s: %w", parentName, entryName, err)
	}
	if crossesMount(rootDev, stat.Dev) {
		return fmt.Errorf("%w: %s/%s", ErrMountBoundary, parentName, entryName)
	}
	if err := requireOwnEntry(&stat, filepath.Join(parentName, entryName)); err != nil {
		return err
	}
	if err := verifyMountBoundaryAt(fd, entryName, unix.AT_SYMLINK_NOFOLLOW, filepath.Join(parentName, entryName), rootMountID); err != nil {
		return err
	}
	if stat.Mode&unix.S_IFMT == unix.S_IFDIR {
		return removeDirAtPaced(fd, entryName, rootDev, rootMountID, yield, ctx, afterUnlink)
	}
	if err := unix.Unlinkat(fd, entryName, 0); err != nil {
		return fmt.Errorf("unlink session entry %s/%s: %w", parentName, entryName, err)
	}
	if afterUnlink != nil {
		return afterUnlink(stat.Blocks * 512)
	}
	return nil
}

func verifyMountBoundaryAt(dirfd int, path string, flags int, label string, rootMountID uint64) error {
	var err error
	mountID, err := mountIDAt(dirfd, path, flags)
	if err != nil {
		return fmt.Errorf("stat mount id %s: %w", label, err)
	}
	if mountID != rootMountID {
		return fmt.Errorf("%w: %s", ErrMountBoundary, label)
	}
	mountRoot, err := mountRootAt(dirfd, path, flags)
	if err != nil {
		return fmt.Errorf("stat mount-root attribute %s: %w", label, err)
	}
	if mountRoot {
		return fmt.Errorf("%w: %s", ErrMountBoundary, label)
	}
	return nil
}

func mountIDAt(dirfd int, path string, flags int) (uint64, error) {
	var stat unix.Statx_t
	if err := unix.Statx(dirfd, path, flags, unix.STATX_BASIC_STATS|unix.STATX_MNT_ID, &stat); err != nil {
		return 0, fmt.Errorf("statx %q: %w", path, err)
	}
	if stat.Mask&unix.STATX_MNT_ID == 0 {
		return 0, errors.New("statx did not provide mount id")
	}
	return stat.Mnt_id, nil
}

// RemoveOwnedTree removes one path using descriptor-relative operations. Every
// inode must belong to uid and descendants may not cross the root mount.
func RemoveOwnedTree(ctx context.Context, path string, uid int, afterUnlink func(int64) error) error {
	parent, name := filepath.Dir(path), filepath.Base(path)
	pfd, err := openAbsoluteDirNoFollow(parent)
	if err != nil {
		return err
	}
	defer unix.Close(pfd)
	var pst unix.Stat_t
	if err = unix.Fstat(pfd, &pst); err != nil {
		return fmt.Errorf("stat removal parent: %w", err)
	}
	mountID, err := mountIDAt(pfd, "", unix.AT_EMPTY_PATH)
	if err != nil {
		return err
	}
	return removeOwnedAt(ctx, pfd, name, pst.Dev, mountID, uid, afterUnlink)
}

// openAbsoluteDirNoFollow walks every component from / with openat. A parent
// swapped to a symlink after EvalSymlinks cannot redirect removal elsewhere.
func openAbsoluteDirNoFollow(path string) (int, error) {
	clean := filepath.Clean(path)
	if !filepath.IsAbs(clean) {
		return -1, fmt.Errorf("directory path is not absolute: %s", path)
	}
	const flags = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_CLOEXEC | unix.O_NOFOLLOW
	fd, err := unix.Open(string(filepath.Separator), flags, 0)
	if err != nil {
		return -1, fmt.Errorf("open filesystem root: %w", err)
	}
	for component := range strings.SplitSeq(strings.TrimPrefix(clean, string(filepath.Separator)), string(filepath.Separator)) {
		if component == "" {
			continue
		}
		next, openErr := unix.Openat(fd, component, flags, 0)
		if openErr != nil {
			unix.Close(fd)
			return -1, fmt.Errorf("open parent component %s: %w", component, openErr)
		}
		if closeErr := unix.Close(fd); closeErr != nil {
			unix.Close(next)
			return -1, fmt.Errorf("close parent component %s: %w", component, closeErr)
		}
		fd = next
	}
	return fd, nil
}

// RemoveEmptyOwnedDir removes one currently empty owned directory without
// resolving its parent path through symlinks. Not-exist and not-empty are
// returned to the caller so its cleanup policy can decide whether to ignore them.
func RemoveEmptyOwnedDir(path string, uid int) error {
	parent, name := filepath.Dir(path), filepath.Base(path)
	pfd, err := openAbsoluteDirNoFollow(parent)
	if err != nil {
		return err
	}
	defer unix.Close(pfd)
	var st unix.Stat_t
	if err := unix.Fstatat(pfd, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return fmt.Errorf("stat directory for removal: %w", err)
	}
	if st.Mode&unix.S_IFMT != unix.S_IFDIR || int(st.Uid) != uid {
		return nil
	}
	return unix.Unlinkat(pfd, name, unix.AT_REMOVEDIR)
}

func removeOwnedAt(ctx context.Context, parentFD int, name string, rootDev, rootMount uint64, uid int, afterUnlink func(int64) error) error {
	return removeOwnedAtWithOpen(ctx, parentFD, name, rootDev, rootMount, uid, afterUnlink, unix.Openat)
}

func removeOwnedAtWithOpen(ctx context.Context, parentFD int, name string, rootDev, rootMount uint64, uid int, afterUnlink func(int64) error, openDir func(int, string, int, uint32) (int, error)) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	var st unix.Stat_t
	if err := unix.Fstatat(parentFD, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return fmt.Errorf("stat owned entry %s: %w", name, err)
	}
	if err := requireOwner(st.Uid, uid); err != nil {
		return err
	}
	if crossesMount(rootDev, st.Dev) {
		return fmt.Errorf("%w: %s", ErrMountBoundary, name)
	}
	if err := verifyMountBoundaryAt(parentFD, name, unix.AT_SYMLINK_NOFOLLOW, name, rootMount); err != nil {
		return err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFDIR {
		return unlinkOwnedEntry(ctx, parentFD, name, st.Blocks*512, afterUnlink)
	}
	if err := openOwnClosedDir(parentFD, name, st, rootDev, rootMount, openDir); err != nil {
		return err
	}
	return removeOwnedDirectoryAt(ctx, parentFD, name, rootDev, rootMount, uid, afterUnlink, openDir)
}

// openOwnClosedDir возвращает владельцу доступ к каталогу без чтения или обхода: такие оставляют тесты на отказ
// доступа, и без этого дерево не удалить. Права меняются у сверенного каталога, а не у имени: имя могли подменить
// после сверки. Запрет одной записи (0500) бывает намеренным и остаётся.
func openOwnClosedDir(parentFD int, name string, checked unix.Stat_t, rootDev, rootMount uint64, openDir func(int, string, int, uint32) (int, error)) error {
	const readAndSearch = unix.S_IRUSR | unix.S_IXUSR
	if checked.Mode&readAndSearch == readAndSearch {
		return nil
	}
	fd, err := openDir(parentFD, name, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return fmt.Errorf("open closed directory %s: %w", name, err)
	}
	defer unix.Close(fd)
	var actual unix.Stat_t
	if err := unix.Fstat(fd, &actual); err != nil {
		return fmt.Errorf("stat closed directory %s: %w", name, err)
	}
	if actual.Dev != checked.Dev || actual.Ino != checked.Ino || actual.Uid != checked.Uid {
		return fmt.Errorf("directory name %s no longer names the checked inode", name)
	}
	if err := verifyDirectoryMount(fd, name, rootDev, rootMount); err != nil {
		return err
	}
	if err := unix.Fchmodat(fd, "", actual.Mode&0o7777|unix.S_IRWXU, unix.AT_EMPTY_PATH); err != nil {
		return fmt.Errorf("open access to owned directory %s: %w", name, err)
	}
	return nil
}

func unlinkOwnedEntry(ctx context.Context, parentFD int, name string, bytes int64, afterUnlink func(int64) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := unix.Unlinkat(parentFD, name, 0); err != nil {
		return fmt.Errorf("unlink owned entry %s: %w", name, err)
	}
	if afterUnlink != nil {
		return afterUnlink(bytes)
	}
	return nil
}

func removeOwnedDirectoryAt(ctx context.Context, parentFD int, name string, rootDev, rootMount uint64, uid int, afterUnlink func(int64) error, openDir func(int, string, int, uint32) (int, error)) error {
	const flags = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_CLOEXEC | unix.O_NOFOLLOW
	fd, err := openDir(parentFD, name, flags, 0)
	if err != nil {
		return fmt.Errorf("open owned directory %s: %w", name, err)
	}
	dir := os.NewFile(uintptr(fd), name)
	var actual unix.Stat_t
	if err = unix.Fstat(fd, &actual); err != nil {
		dir.Close()
		return fmt.Errorf("stat owned directory %s: %w", name, err)
	}
	if err := requireOwner(actual.Uid, uid); err != nil {
		dir.Close()
		return err
	}
	if err = verifyDirectoryMount(fd, name, rootDev, rootMount); err != nil {
		dir.Close()
		return err
	}
	if err := eachDirectoryEntry(dir, func(entry os.DirEntry) error {
		if err := removeOwnedAt(ctx, fd, entry.Name(), rootDev, rootMount, uid, afterUnlink); err != nil {
			return err
		}
		return nil
	}); err != nil {
		dir.Close()
		var readErr *directoryReadError
		if errors.As(err, &readErr) {
			return fmt.Errorf("read owned directory %s: %w", name, err)
		}
		return err
	}
	if err = dir.Close(); err != nil {
		return fmt.Errorf("close owned directory %s: %w", name, err)
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	if err := nameStillPointsTo(parentFD, name, actual); err != nil {
		return err
	}
	return unix.Unlinkat(parentFD, name, unix.AT_REMOVEDIR)
}

func eachDirectoryEntry(dir *os.File, visit func(os.DirEntry) error) error {
	for {
		entries, err := dir.ReadDir(128)
		for _, entry := range entries {
			if visitErr := visit(entry); visitErr != nil {
				return visitErr
			}
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return &directoryReadError{err: err}
		}
	}
}

type directoryReadError struct{ err error }

func (e *directoryReadError) Error() string { return "read directory entries: " + e.err.Error() }
func (e *directoryReadError) Unwrap() error { return e.err }

func nameStillPointsTo(parentFD int, name string, opened unix.Stat_t) error {
	var named unix.Stat_t
	if err := unix.Fstatat(parentFD, name, &named, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return fmt.Errorf("recheck directory name %s: %w", name, err)
	}
	if named.Mode&unix.S_IFMT != unix.S_IFDIR || named.Dev != opened.Dev || named.Ino != opened.Ino {
		return fmt.Errorf("directory name %s no longer names the opened inode", name)
	}
	return nil
}

// requireOwnEntry отказывает, если запись принадлежит не тому, чьё удаляет проход.
func requireOwnEntry(stat *unix.Stat_t, label string) error {
	if got, want := entryOwner(stat), os.Getuid(); int(got) != want {
		return fmt.Errorf("%w: %s: uid %d, want %d", ErrForeignOwner, label, got, want)
	}
	return nil
}

func requireOwner(got uint32, want int) error {
	if int(got) != want {
		return fmt.Errorf("%w: uid %d, want %d", ErrCandidateProtected, got, want)
	}
	return nil
}

func mountRootAt(dirfd int, path string, flags int) (bool, error) {
	var stat unix.Statx_t
	if err := unix.Statx(dirfd, path, flags, unix.STATX_BASIC_STATS|unix.STATX_MNT_ID, &stat); err != nil {
		return false, fmt.Errorf("statx %q: %w", path, err)
	}
	if stat.Attributes_mask&unix.STATX_ATTR_MOUNT_ROOT == 0 {
		return false, nil
	}
	return stat.Attributes&unix.STATX_ATTR_MOUNT_ROOT != 0, nil
}

func closeDirectoryAfterError(dir *os.File, cause error) error {
	if err := dir.Close(); err != nil {
		return errors.Join(cause, fmt.Errorf("close session directory %s: %w", dir.Name(), err))
	}
	return cause
}

func measureWith(h Hooks, path string, ctx context.Context, yield func(context.Context) error) (int64, time.Time, error) {
	if h.Measure != nil {
		return h.Measure(ctx, path)
	}
	return measure(path, yield, ctx)
}

func eligibleReason(i Candidate, age time.Duration, live, transcripts, links map[string]bool) string {
	id := strings.ToLower(i.ID)
	if live[id] || live[i.ID] {
		return "живая сессия"
	}
	// Свежий транскрипт или упоминание пути — не живой процесс: в отчёте прохода это отдельная причина, чтобы старые папки без процесса не числились живыми (тикет claude-tmp-dead-1215).
	if transcripts[id] || transcripts[i.ID] {
		return "свежий транскрипт или упоминание"
	}
	if links[id] || links[i.ID] {
		return "ссылка из открытого тикета"
	}
	if i.Age < age {
		return "свежее порога"
	}
	return ""
}

func measure(root string, yield func(context.Context) error, ctx context.Context) (int64, time.Time, error) {
	var size int64
	var newest time.Time
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return fmt.Errorf("walk %s: %w", path, err)
		}
		if e := ctx.Err(); e != nil {
			return e
		}
		if yield != nil {
			if e := yield(ctx); e != nil {
				return e
			}
		}
		info, e := d.Info()
		if e != nil {
			return fmt.Errorf("stat %s: %w", path, e)
		}
		if info.ModTime().After(newest) {
			newest = info.ModTime()
		}
		if info.Mode().IsRegular() {
			size += info.Size()
		}
		return nil
	})
	if err != nil {
		return size, newest, fmt.Errorf("measure tree %s: %w", root, err)
	}
	return size, newest, nil
}

// outsideTree: Changed is the newest mtime or ctime in the tree, Modified the newest mtime.
type outsideTree struct {
	Bytes             int64
	Changed, Modified time.Time
	Busy              bool
	Closed            []string // directories we may not read; the rest is measured
}

func latest(t time.Time, others ...time.Time) time.Time {
	for _, o := range others {
		if o.After(t) {
			t = o
		}
	}
	return t
}

// measureOutside measures a tree. Directories closed to us are stepped over and listed in Closed, and the measure of the
// rest comes with an error. opened — our own chmods, they do not make a directory younger.
func measureOutside(root string, targets procTargets, opened map[string]openedDir, yield func(context.Context) error, ctx context.Context) (result outsideTree, retErr error) {
	closed := func(dir string) error {
		if !slices.Contains(result.Closed, dir) {
			result.Closed = append(result.Closed, dir)
		}
		return fs.SkipDir
	}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
		if d != nil && errors.Is(walkErr, fs.ErrPermission) {
			return closed(path)
		}
		if walkErr != nil {
			return fmt.Errorf("walk %s: %w", path, walkErr)
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if yield != nil {
			if err := yield(ctx); err != nil {
				return err
			}
		}
		info, err := d.Info()
		if path != root && errors.Is(err, fs.ErrPermission) { // names are readable, the entries are not
			return closed(filepath.Dir(path))
		}
		if err != nil {
			return fmt.Errorf("stat %s: %w", path, err)
		}
		ctime := statChangeTime(info)
		if o, ok := opened[path]; ok && ctime.Equal(o.after) {
			ctime = o.before
		}
		result.Modified = latest(result.Modified, info.ModTime())
		result.Changed = latest(result.Changed, info.ModTime(), ctime)
		if info.Mode().IsRegular() {
			result.Bytes += info.Size()
		}
		if id, err := statxInode(path); err != nil {
			return fmt.Errorf("statx %s: %w", path, err)
		} else {
			dev, ok := targets.MountDevices[id.MountID]
			if !ok {
				return fmt.Errorf("mount ID %d for tree entry %s is absent from self mountinfo: %w", id.MountID, path, errMountIDUnknown)
			}
			if _, watched := targets.Inodes[inodeKey{Dev: dev, Ino: id.Ino}]; watched {
				result.Busy = true
			}
		}
		return nil
	})
	if err != nil {
		return result, fmt.Errorf("measure tree %s: %w", root, err)
	}
	if len(result.Closed) > 0 {
		return result, fmt.Errorf("measure tree %s: closed directories %s: %w", root, strings.Join(result.Closed, ", "), fs.ErrPermission)
	}
	return result, nil
}

// openedDir is the ctime of a directory before our chmod and right after it: any later change, or another directory
// under the same name, has a ctime of its own.
type openedDir struct{ before, after time.Time }

// openOwnDir gives the owner read and search on a closed directory inside root.
// It works on one descriptor opened without following links; a foreign owner or another mount is refused.
func openOwnDir(root, path string, uid uint32) (openedDir, error) {
	rootParent, err := openAbsoluteDirNoFollow(filepath.Dir(root))
	if err != nil {
		return openedDir{}, err
	}
	defer unix.Close(rootParent)
	mount, err := mountIDAt(rootParent, filepath.Base(root), unix.AT_SYMLINK_NOFOLLOW)
	if err != nil {
		return openedDir{}, err
	}
	parent, err := openAbsoluteDirNoFollow(filepath.Dir(path))
	if err != nil {
		return openedDir{}, err
	}
	defer unix.Close(parent)
	fd, err := unix.Openat(parent, filepath.Base(path), unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return openedDir{}, fmt.Errorf("open directory %s: %w", path, err)
	}
	defer unix.Close(fd)
	if err := verifyMountBoundaryAt(fd, "", unix.AT_EMPTY_PATH, path, mount); err != nil {
		return openedDir{}, err
	}
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return openedDir{}, fmt.Errorf("stat directory %s: %w", path, err)
	}
	if st.Uid != uid {
		return openedDir{}, fmt.Errorf("%w: %s", ErrForeignOwner, path)
	}
	if err := unix.Fchmodat(fd, "", st.Mode&0o7777|unix.S_IRUSR|unix.S_IXUSR, unix.AT_EMPTY_PATH); err != nil {
		return openedDir{}, fmt.Errorf("open access to own directory %s: %w", path, err)
	}
	before := time.Unix(st.Ctim.Sec, st.Ctim.Nsec)
	if err := unix.Fstat(fd, &st); err != nil {
		return openedDir{}, fmt.Errorf("stat opened directory %s: %w", path, err)
	}
	return openedDir{before: before, after: time.Unix(st.Ctim.Sec, st.Ctim.Nsec)}, nil
}
