package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/aiseeq/aguard/internal/config"
	"github.com/aiseeq/aguard/internal/disk"
	"github.com/aiseeq/aguard/internal/record"
	"github.com/aiseeq/aguard/internal/track"
)

type agentWritesState struct {
	Date          string                 `json:"date"`
	Seen          []string               `json:"seen"`
	SeenAgentData []string               `json:"seen_agent_data"`
	SeedNames     []string               `json:"seed_names,omitempty"`
	Seeded        bool                   `json:"seeded"`
	NewVarTmp     []string               `json:"new_var_tmp,omitempty"`
	NewAgentData  []string               `json:"new_agent_data,omitempty"`
	LogCursors    []agentWriteLogCursor  `json:"log_cursors,omitempty"`
	Events        []agentWriteOccurrence `json:"events,omitempty"`
}

type agentWriteLogCursor struct {
	Device uint64 `json:"device"`
	Inode  uint64 `json:"inode"`
	Offset int64  `json:"offset"`
}

type agentWriteOccurrence struct {
	Path    string `json:"path"`
	Creator string `json:"creator"`
}

func compactAgentWriteEvents(events []agentWriteOccurrence) []agentWriteOccurrence {
	type key struct{ path, creator string }
	seen := make(map[key]struct{}, len(events))
	kept := make([]agentWriteOccurrence, 0, len(events))
	for _, event := range events {
		if _, err := os.Lstat(event.Path); os.IsNotExist(err) {
			continue
		}
		k := key{path: event.Path, creator: event.Creator}
		if _, ok := seen[k]; ok {
			continue
		}
		seen[k] = struct{}{}
		kept = append(kept, event)
	}
	return kept
}

type agentWriteRow struct {
	folder, creator string
	examples        []string
	paths           []string
}

const (
	agentWritesDirMode  = 0700
	agentWritesFileMode = 0600
)

func agentCreator(o *record.Owner) string {
	if o == nil {
		return ""
	}
	if o.Session != nil {
		name := o.Session.Name
		if name == "" {
			name = o.Session.ID
		}
		if name != "" {
			return "сессия Claude " + name
		}
	}
	if strings.Contains(o.Proc.Cgroup, "worker-") {
		return "боец worker"
	}
	for _, p := range o.Chain {
		if p.Comm == "codex" || p.Comm == "codex.exe" || p.Comm == "opencode" || p.Comm == "opencode.exe" {
			return "боец " + p.Comm
		}
	}
	return ""
}

func isUnder(path, root string) bool {
	return path == root || strings.HasPrefix(path, filepath.Clean(root)+string(filepath.Separator))
}

func excludedAgentWrite(path, home, tmpRoot string, traces []disk.TraceClass) bool {
	data := filepath.Join(home, "agent-data")
	if isUnder(path, filepath.Join(data, ".trash")) || isUnder(path, filepath.Join(data, "ticket")) || isUnder(path, filepath.Join(data, "month")) {
		return true
	}
	for _, root := range []string{filepath.Join(home, ".cache", "claude-tmp"), filepath.Join(tmpRoot, "claude-tmp")} {
		if isUnder(path, root) {
			return true
		}
	}
	for _, tr := range traces {
		if isUnder(path, tr.Dir) {
			return true
		}
	}
	return false
}

func eligibleAgentWritePath(path, home, tmpRoot string, traces []disk.TraceClass) bool {
	if excludedAgentWrite(path, home, tmpRoot, traces) {
		return false
	}
	_, err := os.Lstat(path)
	return err == nil
}

func agentWritesRoots(home, tmpRoot string) []string {
	return []string{home, filepath.Join(home, "Documents"), filepath.Join(home, "agent-data"), tmpRoot}
}

func (a *app) agentWritesTmpRoot() string {
	if a.agentWritesTmpRootDir != "" {
		return a.agentWritesTmpRootDir
	}
	return "/tmp"
}

func agentDataRootUnmarked(home string) bool {
	root := filepath.Join(home, "agent-data")
	s := track.Snapshot(record.TrackRunDir("track-agent-writes"))
	if s == nil {
		return true // пока нет живого снимка, суточное сравнение страхует первый запуск/повтор трекера
	}
	for _, failed := range s.UnmarkedRoots {
		if filepath.Clean(failed) == filepath.Clean(root) {
			return true
		}
	}
	return false
}

func agentWriteRows(events []agentWriteOccurrence, varTmp, agentData []string, home, tmpRoot string, traces []disk.TraceClass) []agentWriteRow {
	groups := map[string]*agentWriteRow{}
	add := func(path, creator string) {
		if !eligibleAgentWritePath(path, home, tmpRoot, traces) {
			return
		}
		folder := filepath.Dir(path)
		key := folder + "\x00" + creator
		row := groups[key]
		if row == nil {
			row = &agentWriteRow{folder: folder, creator: creator}
			groups[key] = row
		}
		row.paths = append(row.paths, path)
		if len(row.examples) < 3 && !slices.Contains(row.examples, filepath.Base(path)) {
			row.examples = append(row.examples, filepath.Base(path))
		}
	}
	for _, event := range events {
		add(event.Path, event.Creator)
	}
	for _, path := range append(append([]string(nil), varTmp...), agentData...) {
		add(path, "нет")
	}
	out := make([]agentWriteRow, 0, len(groups))
	for _, r := range groups {
		sort.Strings(r.examples)
		out = append(out, *r)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].folder == out[j].folder {
			return out[i].creator < out[j].creator
		}
		return out[i].folder < out[j].folder
	})
	return out
}

func agentWritesReport(rows []agentWriteRow, date string) []byte {
	groups := map[string]*agentWriteRow{}
	add := func(folder, creator, example string) {
		key := folder + "\x00" + creator
		row := groups[key]
		if row == nil {
			row = &agentWriteRow{folder: folder, creator: creator}
			groups[key] = row
		}
		if len(row.examples) >= 3 || slices.Contains(row.examples, example) {
			return
		}
		row.examples = append(row.examples, example)
	}
	for _, row := range rows {
		for _, example := range row.examples {
			add(row.folder, row.creator, example)
		}
	}
	ordered := make([]agentWriteRow, 0, len(groups))
	for _, row := range groups {
		sort.Strings(row.examples)
		ordered = append(ordered, *row)
	}
	sort.Slice(ordered, func(i, j int) bool {
		if ordered[i].folder == ordered[j].folder {
			return ordered[i].creator < ordered[j].creator
		}
		return ordered[i].folder < ordered[j].folder
	})
	var b strings.Builder
	fmt.Fprintf(&b, "# Записи агентов вне структуры — %s\n\n", date)
	for _, row := range ordered {
		fmt.Fprintf(&b, "%s → %s → %s\n", row.folder, row.creator, strings.Join(row.examples, ", "))
	}
	return []byte(b.String())
}

func readAgentWriteLog(path string, cursor agentWriteLogCursor, exists bool) ([]record.Event, agentWriteLogCursor, int64, error) {
	f, err := os.Open(path)
	if os.IsNotExist(err) {
		return nil, agentWriteLogCursor{}, 0, nil
	}
	if err != nil {
		return nil, agentWriteLogCursor{}, 0, fmt.Errorf("открыть журнал %s: %w", path, err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, agentWriteLogCursor{}, 0, fmt.Errorf("stat журнала %s: %w", path, err)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return nil, agentWriteLogCursor{}, 0, fmt.Errorf("нет inode для журнала %s", path)
	}
	id := [2]uint64{uint64(stat.Dev), stat.Ino}
	offset := int64(0)
	if exists && cursor.Device == id[0] && cursor.Inode == id[1] && cursor.Offset <= info.Size() {
		offset = cursor.Offset
	}
	if offset < 0 || offset > info.Size() {
		offset = 0
	}
	updated := agentWriteLogCursor{Device: id[0], Inode: id[1], Offset: offset}
	if info.Size() <= offset {
		return nil, updated, 0, nil
	}
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return nil, agentWriteLogCursor{}, 0, fmt.Errorf("перейти в журнал %s: %w", path, err)
	}
	raw, err := io.ReadAll(io.LimitReader(f, info.Size()-offset))
	readBytes := int64(len(raw))
	if err != nil {
		return nil, agentWriteLogCursor{}, readBytes, fmt.Errorf("читать журнал %s: %w", path, err)
	}
	complete := bytes.LastIndexByte(raw, '\n') + 1
	var events []record.Event
	if complete > 0 {
		_, err = record.ParseEvents(bytes.NewReader(raw[:complete]), func(e record.Event) { events = append(events, e) })
		if err != nil {
			return nil, agentWriteLogCursor{}, readBytes, fmt.Errorf("разобрать журнал %s: %w", path, err)
		}
		updated.Offset += int64(complete)
	}
	return events, updated, readBytes, nil
}

func scanAgentWriteLogs(dirs []string, cursors []agentWriteLogCursor) ([]record.Event, []agentWriteLogCursor, int64, error) {
	byID := make(map[[2]uint64]agentWriteLogCursor, len(cursors))
	for _, cursor := range cursors {
		byID[[2]uint64{cursor.Device, cursor.Inode}] = cursor
	}
	var events []record.Event
	var readBytes int64
	var updated []agentWriteLogCursor
	for _, dir := range dirs {
		for _, name := range []string{record.RotatedOwner, record.OwnersFile} {
			path := filepath.Join(dir, name)
			info, err := os.Stat(path)
			if os.IsNotExist(err) {
				continue
			}
			if err != nil {
				return nil, nil, readBytes, fmt.Errorf("stat журнала %s: %w", path, err)
			}
			idStat, ok := info.Sys().(*syscall.Stat_t)
			if !ok {
				return nil, nil, readBytes, fmt.Errorf("нет inode для журнала %s", path)
			}
			id := [2]uint64{uint64(idStat.Dev), idStat.Ino}
			cursor, exists := byID[id]
			got, next, n, err := readAgentWriteLog(path, cursor, exists)
			readBytes += n
			if err != nil {
				return nil, nil, readBytes, err
			}
			events = append(events, got...)
			byID[[2]uint64{next.Device, next.Inode}] = next
			updated = append(updated, next)
		}
	}
	return events, updated, readBytes, nil
}

func readAgentWritesState(path string) (agentWritesState, error) {
	var st agentWritesState
	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return st, nil
	}
	if err != nil {
		return st, fmt.Errorf("прочитать состояние agent-writes: %w", err)
	}
	if err := json.Unmarshal(raw, &st); err != nil {
		return st, fmt.Errorf("разобрать состояние agent-writes: %w", err)
	}
	return st, nil
}

func updateDirectNameSnapshot(root string, previous []string, seeded bool) ([]string, []string, error) {
	entries, err := os.ReadDir(root)
	if os.IsNotExist(err) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("прочитать прямые записи %s: %w", root, err)
	}
	old := make(map[string]bool, len(previous))
	for _, path := range previous {
		old[path] = true
	}
	current := make([]string, 0, len(entries))
	var added []string
	for _, entry := range entries {
		path := filepath.Join(root, entry.Name())
		current = append(current, path)
		if seeded && !old[path] {
			added = append(added, path)
		}
	}
	return current, added, nil
}

func (a *app) updateAgentWritesSnapshots(st *agentWritesState, traces []disk.TraceClass) error {
	root := "/var/tmp"
	if a.varTmpRootDir != "" {
		root = a.varTmpRootDir
	}
	current, added, err := updateDirectNameSnapshot(root, st.Seen, st.Seeded)
	if err != nil {
		return fmt.Errorf("список /var/tmp: %w", err)
	}
	st.Seen = current
	if !st.Seeded {
		st.NewVarTmp = nil
	} else {
		st.NewVarTmp = append(st.NewVarTmp, added...)
	}

	dataRoot := filepath.Join(a.home, "agent-data")
	current, added, err = updateDirectNameSnapshot(dataRoot, st.SeenAgentData, st.Seeded)
	if err != nil {
		return fmt.Errorf("список agent-data: %w", err)
	}
	st.SeenAgentData = current
	if !st.Seeded {
		st.NewAgentData = nil
	} else if agentDataRootUnmarked(a.home) {
		for _, path := range added {
			if !excludedAgentWrite(path, a.home, a.agentWritesTmpRoot(), traces) {
				st.NewAgentData = append(st.NewAgentData, path)
			}
		}
	}
	if !st.Seeded {
		var names []string
		for _, root := range agentWritesRoots(a.home, a.agentWritesTmpRoot()) {
			entries, err := os.ReadDir(root)
			if os.IsNotExist(err) {
				continue
			}
			if err != nil {
				return fmt.Errorf("засев прямых записей %s: %w", root, err)
			}
			for _, entry := range entries {
				names = append(names, filepath.Join(root, entry.Name()))
			}
		}
		st.SeedNames = names
	}
	return nil
}

func (a *app) agentWritesRound(now time.Time, cfg config.AgentWritesConfig, traces []disk.TraceClass) error {
	_, err := a.agentWritesRoundWithOwners(now, cfg, traces, nil)
	return err
}

func (a *app) agentWritesRoundWithOwners(now time.Time, cfg config.AgentWritesConfig, traces []disk.TraceClass, ownerDirs []string) (int64, error) {
	if cfg.Mode != "log" {
		return 0, nil
	}
	statePath := filepath.Join(a.dir("agent-writes"), "state.json")
	st, err := readAgentWritesState(statePath)
	if err != nil {
		return 0, err
	}
	date := now.Format("2006-01-02")
	if st.Date != date {
		st.Date = date
		st.NewVarTmp = nil
		st.NewAgentData = nil
		st.Events = nil
	}
	if err := a.updateAgentWritesSnapshots(&st, traces); err != nil {
		return 0, err
	}
	if ownerDirs == nil {
		ownerDirs = []string{record.TrackStateDir(a.home, "track"), record.TrackStateDir(a.home, "track-agent-writes")}
	}
	events, cursors, readBytes, err := scanAgentWriteLogs(ownerDirs, st.LogCursors)
	if err != nil {
		return readBytes, err
	}
	st.LogCursors = cursors
	roots := agentWritesRoots(a.home, a.agentWritesTmpRoot())
	seeded := make(map[string]bool, len(st.SeedNames))
	for _, path := range st.SeedNames {
		seeded[path] = true
	}
	for i := range events {
		event := &events[i]
		if event.Ev != record.EvCreate || event.T.Format("2006-01-02") != date || !slices.Contains(roots, filepath.Dir(event.Path)) {
			continue
		}
		creator := agentCreator(event.Owner)
		if creator == "" || excludedAgentWrite(event.Path, a.home, a.agentWritesTmpRoot(), traces) || seeded[event.Path] {
			continue
		}
		st.Events = append(st.Events, agentWriteOccurrence{Path: event.Path, Creator: creator})
	}
	st.Events = compactAgentWriteEvents(st.Events)
	st.Seeded = true
	if err := os.MkdirAll(filepath.Dir(statePath), agentWritesDirMode); err != nil {
		return readBytes, fmt.Errorf("создать каталог agent-writes: %w", err)
	}
	stateBytes, err := json.Marshal(st)
	if err != nil {
		return readBytes, fmt.Errorf("сериализовать состояние agent-writes: %w", err)
	}
	if err := record.WriteFileAtomic(statePath, stateBytes, agentWritesFileMode); err != nil {
		return readBytes, err
	}
	rows := agentWriteRows(st.Events, st.NewVarTmp, st.NewAgentData, a.home, a.agentWritesTmpRoot(), traces)
	return readBytes, record.WriteFileAtomic(filepath.Join(a.dir("agent-writes"), date+".md"), agentWritesReport(rows, date), agentWritesFileMode)
}
