// Package agentdata removes expired ticket and month records from agent-data.
package agentdata

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/aiseeq/aguard/internal/policy"
	"github.com/aiseeq/aguard/internal/pressuredelete"
	cleanupprune "github.com/aiseeq/aguard/internal/prune"
	"golang.org/x/sys/unix"
)

const (
	ModeLog = "log"
	ModeAct = "act"
)

var journalTime = regexp.MustCompile(`^\s*-\s*(\d{4}-\d\d-\d\d \d\d:\d\d)\s+(готово|отклонён)(?:\s|—|$)`)
var ticketFileName = regexp.MustCompile(`^[0-9]{8}-[0-9]{4}-(?:CRIT|HIGH|MED|MEDIUM|LOW)-(?:(?:DO|HUNT|ARCH)-)?([a-z0-9]+(?:-[a-z0-9]+)*)$`)

type Config struct {
	Root, Home, Mode, Window string
	MonthAge                 policy.Duration `toml:"month_age"`
	TicketAge                policy.Duration `toml:"ticket_age"`
	TrashAge                 policy.Duration `toml:"trash_age"`
	// TicketRoots overrides the project map when supplied; roots may include
	// archive folders or docs/tasks-archive directly.
	TicketRoots map[string][]string
	Remove      pressuredelete.Config
}

type Hooks struct {
	Now           func() time.Time
	Yield         func(context.Context) error
	References    func(context.Context) (map[string]bool, error)
	DirectoryTime func(string) (birth, change time.Time, err error)
}

type Item struct {
	Path, Term, Reason string
	Removed            bool
}

type Report struct {
	Items        []Item
	EntryErrors  []EntryError
	TrashRemoved []string
	TrashSkipped []TrashSkip
	Err          error
	Removal      pressuredelete.Stats
}

type EntryError struct{ Path, Reason string }

type TrashSkip struct {
	Path   string
	Reason string
}

func Run(ctx context.Context, c Config, h Hooks) Report {
	var report Report
	if h.Now == nil {
		h.Now = time.Now
	}
	now := h.Now()
	if c.Root == "" || c.Mode != ModeLog && c.Mode != ModeAct || c.MonthAge.D() <= 0 || c.TicketAge.D() <= 0 || c.TrashAge.D() <= 0 {
		report.Err = errors.New("invalid agent-data cleanup config")
		return report
	}
	refs := map[string]bool{}
	if h.References != nil {
		var err error
		refs, err = h.References(ctx)
		if err != nil {
			report.Err = fmt.Errorf("open ticket references: %w", err)
			return report
		}
	}
	if err := scanEntries(ctx, c, now, refs, h, &report); err != nil {
		report.Err = err
		return sortedReport(report)
	}
	if err := pruneTrash(ctx, c, now, h.Yield, &report); err != nil {
		report.Err = err
	}
	return sortedReport(report)
}

func sortedReport(report Report) Report {
	sort.Slice(report.Items, func(i, j int) bool { return report.Items[i].Path < report.Items[j].Path })
	return report
}

func scanEntries(ctx context.Context, c Config, now time.Time, refs map[string]bool, h Hooks, report *Report) error {
	for _, term := range []string{"month", "ticket"} {
		termRoot := filepath.Join(c.Root, term)
		projects, err := os.ReadDir(termRoot)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return fmt.Errorf("read %s: %w", termRoot, err)
		}
		for _, project := range projects {
			if !project.IsDir() || project.Type()&fs.ModeSymlink != 0 {
				continue
			}
			if err := scanProject(ctx, c, now, term, project.Name(), refs, h, report); err != nil {
				if errors.Is(err, fs.ErrNotExist) {
					continue
				}
				report.EntryErrors = append(report.EntryErrors, EntryError{Path: filepath.Join(termRoot, project.Name()), Reason: err.Error()})
			}
		}
	}
	return nil
}

func scanProject(ctx context.Context, c Config, now time.Time, term, project string, refs map[string]bool, h Hooks, report *Report) error {
	root := filepath.Join(c.Root, term, project)
	entries, err := os.ReadDir(root)
	if err != nil {
		return fmt.Errorf("read project %s: %w", project, err)
	}
	for _, entry := range entries {
		if !entry.IsDir() || entry.Type()&fs.ModeSymlink != 0 {
			continue
		}
		item, eligible, err := inspectEntry(ctx, c, now, term, project, entry.Name(), refs, h)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			report.EntryErrors = append(report.EntryErrors, EntryError{Path: filepath.Join(root, entry.Name()), Reason: err.Error()})
			continue
		}
		if eligible {
			report.Items = append(report.Items, item)
		}
	}
	return nil
}

func inspectEntry(ctx context.Context, c Config, now time.Time, term, project, name string, refs map[string]bool, h Hooks) (Item, bool, error) {
	path := filepath.Join(c.Root, term, project, name)
	rel := filepath.ToSlash(filepath.Join(term, project, name))
	if refs[strings.ToLower(rel)] {
		return Item{}, false, nil
	}
	if h.Yield != nil {
		if err := h.Yield(ctx); err != nil {
			return Item{}, false, err
		}
	}
	expired, reason, err := entryExpiration(ctx, c, now, term, project, name, path, h.Yield, h.DirectoryTime)
	if err != nil || !expired {
		return Item{}, false, err
	}
	item := Item{Path: path, Term: term, Reason: reason}
	if c.Mode == ModeAct {
		dest := filepath.Join(c.Root, ".trash", now.Local().Format("2006-01-02"), rel)
		if err := os.MkdirAll(filepath.Dir(dest), 0o700); err != nil {
			return Item{}, false, fmt.Errorf("create trash path: %w", err)
		}
		if err := os.Rename(path, dest); err != nil {
			return Item{}, false, fmt.Errorf("move %s to trash: %w", path, err)
		}
		item.Removed = true
	}
	return item, true, nil
}

func entryExpiration(ctx context.Context, c Config, now time.Time, term, project, name, path string, yield func(context.Context) error, directoryTime func(string) (time.Time, time.Time, error)) (bool, string, error) {
	if term == "ticket" {
		status, closed, found, err := ticketStatus(c, project, name)
		if err != nil {
			return false, "", err
		}
		if found {
			if (status != "готово" && status != "отклонён") || closed.IsZero() || now.Sub(closed) < c.TicketAge.D() {
				return false, "", nil
			}
			return true, fmt.Sprintf("тикет %s закрыт %s", name, closed.Local().Format("02.01")), nil
		}
	}
	latest, err := newestMtime(ctx, path, yield, directoryTime)
	if err != nil {
		return false, "", fmt.Errorf("inspect %s: %w", path, err)
	}
	if latest.IsZero() || now.Sub(latest) < c.MonthAge.D() {
		return false, "", nil
	}
	return true, "последняя правка " + latest.Local().Format("02.01"), nil
}

func newestMtime(ctx context.Context, root string, yield func(context.Context) error, directoryTime func(string) (time.Time, time.Time, error)) (time.Time, error) {
	latest, err := entryDirectoryAge(root, directoryTime)
	if err != nil {
		return time.Time{}, err
	}
	err = filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if entry.Type()&fs.ModeSymlink != 0 {
			return nil
		}
		if yield != nil {
			if err := yield(ctx); err != nil {
				return err
			}
		}
		info, err := entry.Info()
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		if !info.IsDir() && info.ModTime().After(latest) {
			latest = info.ModTime()
		}
		return nil
	})
	return latest, err
}

func entryDirectoryAge(path string, readTimes func(string) (time.Time, time.Time, error)) (time.Time, error) {
	if readTimes == nil {
		readTimes = readDirectoryTimes
	}
	_, change, err := readTimes(path)
	if err != nil {
		return time.Time{}, err
	}
	return change, nil
}

func readDirectoryTimes(path string) (time.Time, time.Time, error) {
	info, err := os.Stat(path)
	if err != nil {
		return time.Time{}, time.Time{}, fmt.Errorf("stat entry directory %s: %w", path, err)
	}
	if stat, ok := info.Sys().(*unix.Stat_t); ok {
		return time.Time{}, time.Unix(stat.Ctim.Sec, stat.Ctim.Nsec), nil
	}
	return time.Time{}, info.ModTime(), nil
}

func ticketRoots(c Config, project string) []string {
	if roots, ok := c.TicketRoots[project]; ok {
		return roots
	}
	var roots []string
	switch project {
	case "lead":
		roots = append(roots, filepath.Join(c.Home, "docs", "tasks"))
	case "git-admin":
		roots = append(roots, filepath.Join(c.Home, "git", "docs", "tasks"))
	case "work-admin":
		roots = append(roots, filepath.Join(c.Home, "work", "docs", "tasks"))
	default:
		roots = append(roots,
			filepath.Join(c.Home, "git", project, "docs", "tasks"),
			filepath.Join(c.Home, "work", project, "docs", "tasks"),
			filepath.Join(c.Home, "git", "tasks", project),
			filepath.Join(c.Home, "work", "tasks", project))
	}
	// Archive folders are searched as part of task roots and as adjacent siblings.
	var expanded []string
	for _, root := range roots {
		resolved := root
		if real, err := filepath.EvalSymlinks(root); err == nil {
			resolved = real
		}
		expanded = append(expanded, root, filepath.Join(root, "archive"), filepath.Clean(filepath.Join(root, "..", "tasks-archive")), filepath.Join(resolved, "archive"), filepath.Clean(filepath.Join(resolved, "..", "tasks-archive")))
	}
	return expanded
}

func ticketStatus(c Config, project, slug string) (string, time.Time, bool, error) {
	var found bool
	var latest time.Time
	latestStatus := ""
	for _, root := range ticketRoots(c, project) {
		entries, err := os.ReadDir(root)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return "", time.Time{}, false, fmt.Errorf("read ticket directory %s: %w", root, err)
		}
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(strings.ToLower(e.Name()), ".md") {
				continue
			}
			base := strings.TrimSuffix(e.Name(), filepath.Ext(e.Name()))
			if !matchesTicketSlug(base, slug) {
				continue
			}
			found = true
			body, err := os.ReadFile(filepath.Join(root, e.Name()))
			if err != nil {
				return "", time.Time{}, false, fmt.Errorf("read ticket %s: %w", e.Name(), err)
			}
			status, closed, err := parseTicket(string(body))
			if err != nil {
				return "", time.Time{}, false, fmt.Errorf("parse ticket %s: %w", e.Name(), err)
			}
			if (status != "готово" && status != "отклонён") || closed.IsZero() {
				return status, time.Time{}, true, nil
			}
			if closed.After(latest) {
				latest, latestStatus = closed, status
			}
		}
	}
	return latestStatus, latest, found, nil
}

func matchesTicketSlug(base, slug string) bool {
	if base == slug {
		return true
	}
	m := ticketFileName.FindStringSubmatch(base)
	return len(m) == 2 && m[1] == slug
}

func parseTrashDate(name string) (time.Time, error) {
	date, err := time.ParseInLocation("2006-01-02", name, time.Local)
	if err != nil {
		return time.Time{}, fmt.Errorf("invalid trash date %q: %w", name, err)
	}
	return date, nil
}

func parseTicket(body string) (string, time.Time, error) {
	lines := strings.Split(body, "\n")
	status := ""
	journal := false
	headerDone := false
	var closed time.Time
	for _, line := range lines {
		trim := strings.TrimSpace(line)
		if strings.HasPrefix(trim, "## ") {
			if journal {
				break
			}
			if strings.EqualFold(trim, "## Журнал") {
				journal = true
			}
			headerDone = true
			continue
		}
		if status == "" && !headerDone && strings.HasPrefix(trim, "Статус:") {
			status = strings.TrimSpace(strings.TrimPrefix(trim, "Статус:"))
		}
		if journal && (status == "готово" || status == "отклонён") {
			if m := journalTime.FindStringSubmatch(line); len(m) == 3 && m[2] == status {
				parsed, err := time.ParseInLocation("2006-01-02 15:04", m[1], time.Local)
				if err != nil {
					return status, time.Time{}, fmt.Errorf("invalid closure journal time %q: %w", m[1], err)
				}
				// Journal rows are append ordered: use the last matching row,
				// even if its timestamp was corrected later.
				closed = parsed
			}
		}
	}
	return status, closed, nil
}

func pruneTrash(ctx context.Context, c Config, now time.Time, yield func(context.Context) error, report *Report) error {
	pacer := pressuredelete.New(c.Remove)
	defer func() { pacer.Flush(); report.Removal = pacer.Stats() }()
	root := filepath.Join(c.Root, ".trash")
	dates, err := os.ReadDir(root)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read trash: %w", err)
	}
	for _, date := range dates {
		if !date.IsDir() {
			continue
		}
		parsed, parseErr := parseTrashDate(date.Name())
		if parseErr != nil {
			report.TrashSkipped = append(report.TrashSkipped, TrashSkip{
				Path: filepath.Join(root, date.Name()), Reason: parseErr.Error(),
			})
			continue
		}
		if now.Sub(parsed) <= c.TrashAge.D() {
			continue
		}
		if err := cleanupprune.Yield(ctx, yield); err != nil {
			return err
		}
		path := filepath.Join(root, date.Name())
		if c.Mode == ModeAct {
			if err := pruneTrashDate(ctx, path, yield, pacer); err != nil {
				if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
					return err
				}
				if errors.Is(err, syscall.ENOTEMPTY) || errors.Is(err, fs.ErrNotExist) {
					continue
				}
				report.EntryErrors = append(report.EntryErrors, EntryError{path, err.Error()})
				continue
			}
		}
		report.TrashRemoved = append(report.TrashRemoved, path)
	}
	return nil
}

func pruneTrashDate(ctx context.Context, path string, yield func(context.Context) error, pacer *pressuredelete.Pacer) error {
	children, err := os.ReadDir(path)
	if err != nil {
		return fmt.Errorf("read trash date directory %s: %w", path, err)
	}
	for _, child := range children {
		if err := cleanupprune.Yield(ctx, yield); err != nil {
			return err
		}
		if err := removeTrashEntry(ctx, filepath.Join(path, child.Name()), pacer); err != nil {
			return err
		}
	}
	return os.Remove(path)
}

func removeTrashEntry(ctx context.Context, path string, pacer *pressuredelete.Pacer) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	info, err := os.Lstat(path)
	if err != nil {
		return fmt.Errorf("stat trash entry %s: %w", path, err)
	}
	if info.IsDir() && info.Mode()&fs.ModeSymlink == 0 {
		entries, err := os.ReadDir(path)
		if err != nil {
			return fmt.Errorf("read trash directory %s: %w", path, err)
		}
		for _, entry := range entries {
			if err := removeTrashEntry(ctx, filepath.Join(path, entry.Name()), pacer); err != nil {
				return err
			}
		}
		return os.Remove(path)
	}
	if err := os.Remove(path); err != nil {
		return fmt.Errorf("remove trash entry %s: %w", path, err)
	}
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		pacer.AddBytes(st.Blocks * 512)
	}
	pacer.Done(1)
	return pacer.Tick(ctx)
}
