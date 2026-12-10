package main

import (
	"bufio"
	"encoding/json"
	"errors"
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
	"github.com/aiseeq/aguard/internal/daily"
	"github.com/aiseeq/aguard/internal/disk"
	"github.com/aiseeq/aguard/internal/record"
	"github.com/aiseeq/aguard/internal/track"
)

type agentWritesState struct {
	Date          string   `json:"date"`
	Seen          []string `json:"seen"`
	SeenAgentData []string `json:"seen_agent_data"`
	// Present — прямые записи корней слежения, о которых известно, что они есть: засев,
	// дальше — события журнала, урезанные по нынешнему списку корней в конце круга.
	// По нему переименование поверх живой записи (.claude.json) отличается от создания.
	Present    []string              `json:"present,omitempty"`
	Seeded     bool                  `json:"seeded"`
	SeedTime   time.Time             `json:"seed_time,omitzero"` // засев глушит только события не позже этого времени
	LogCursors []agentWriteLogCursor `json:"log_cursors,omitempty"`
	// Pending — новые записи агентов, ещё не прожившие порог min_age: в сводку они идут,
	// только если существуют на круге не раньше «создание + порог».
	Pending []agentWritePending `json:"pending,omitempty"`
	// Events — дожившие порог записи дня Date (из /var/tmp и сравнения agent-data — с создателем «нет»).
	Events []agentWriteOccurrence `json:"events,omitempty"`
	// PrevDate и PrevEvents — сводка прошлого дня, открытая после полуночи, пока записи
	// её последних минут ждут порога.
	PrevDate   string                 `json:"prev_date,omitempty"`
	PrevEvents []agentWriteOccurrence `json:"prev_events,omitempty"`
	// KeepDate — день засева, к которому сводка уже была (состояние потеряно или битое): она дополняется, не перезаписывается.
	KeepDate string `json:"keep_date,omitempty"`
}

type agentWritePending struct {
	agentWriteOccurrence
	T time.Time `json:"t"` // время создания (для /var/tmp и сравнения agent-data — первого круга, где запись видна)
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
	// Всё под agents.slice запущено агентами: сессии — agent-*.scope, бойцы — worker-*,
	// очередь graft (graft exec --heavy) — agents-graft.slice/graft-heavy-N.scope.
	if strings.Contains(o.Proc.Cgroup, "/agents.slice/") {
		if strings.Contains(o.Proc.Cgroup, "/agents-graft.slice/") {
			return "очередь graft"
		}
		return "агент (cgroup " + filepath.Base(o.Proc.Cgroup) + ")"
	}
	return ""
}

func isUnder(path, root string) bool {
	return path == root || strings.HasPrefix(path, filepath.Clean(root)+string(filepath.Separator))
}

func excludedAgentWrite(path, home, tmpRoot string, traces []disk.TraceClass) bool {
	base := filepath.Base(path)
	if filepath.Dir(path) == home && (base == ".claude.json" || strings.HasPrefix(base, ".claude.json.")) { // Claude Code заменяет файл через rename
		return true
	}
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

func agentWriteRows(events []agentWriteOccurrence, home, tmpRoot string, traces []disk.TraceClass) []agentWriteRow {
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

type countingReader struct {
	r io.Reader
	n int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

// readAgentWriteLog читает журнал от курсора построчно: в памяти — одна строка и
// отобранные keep события. Без курсора при засеве (toEnd) курсор встаёт в конец файла
// и журнал не читается: прошлое засев всё равно отбрасывает. Обрыв последней строки
// при засеве даст одну битую строку в следующем круге — она пропускается, как в ParseEvents.
func readAgentWriteLog(path string, cursors map[[2]uint64]agentWriteLogCursor, toEnd bool, keep func(record.Event) bool) ([]record.Event, agentWriteLogCursor, int64, error) {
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
	cursor, exists := cursors[id]
	offset := int64(0)
	switch {
	case exists && cursor.Device == id[0] && cursor.Inode == id[1] && cursor.Offset <= info.Size():
		offset = cursor.Offset
	case !exists && toEnd:
		offset = info.Size()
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
	src := &countingReader{r: io.LimitReader(f, info.Size()-offset)}
	events, consumed, err := readAgentWriteLines(bufio.NewReaderSize(src, 64<<10), keep)
	if err != nil {
		return nil, agentWriteLogCursor{}, src.n, fmt.Errorf("читать журнал %s: %w", path, err)
	}
	updated.Offset += consumed
	return events, updated, src.n, nil
}

// readAgentWriteLines разбирает целые строки; consumed — их длина. Битые строки пропускаются.
func readAgentWriteLines(br *bufio.Reader, keep func(record.Event) bool) ([]record.Event, int64, error) {
	var events []record.Event
	var consumed int64
	for {
		line, err := br.ReadBytes('\n')
		if err == io.EOF {
			return events, consumed, nil // неполная последняя строка дочитается в следующем круге
		}
		if err != nil {
			return nil, consumed, fmt.Errorf("строка после %d байт: %w", consumed, err)
		}
		consumed += int64(len(line))
		var e record.Event
		if json.Unmarshal(line, &e) != nil || e.Ev == "" || !keep(e) {
			continue
		}
		events = append(events, e)
	}
}

func scanAgentWriteLogs(dirs []string, cursors []agentWriteLogCursor, toEnd bool, keep func(record.Event) bool) ([]record.Event, []agentWriteLogCursor, int64, error) {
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
			got, next, n, err := readAgentWriteLog(path, byID, toEnd, keep)
			readBytes += n
			if err != nil {
				return nil, nil, readBytes, err
			}
			events = append(events, got...)
			if next.Inode != 0 {
				byID[[2]uint64{next.Device, next.Inode}] = next
				updated = append(updated, next)
			}
		}
	}
	return events, updated, readBytes, nil
}

// errAgentWritesStateBroken — state.json не разбирается: круг откладывает его в .bad и засевает заново.
var errAgentWritesStateBroken = errors.New("битое состояние agent-writes")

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
		return agentWritesState{}, fmt.Errorf("%w: %w", errAgentWritesStateBroken, err)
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

// updateAgentWritesSnapshots сравнивает прямые имена /var/tmp и корня agent-data с прошлым
// кругом и отдаёт новые как записи без создателя («нет») со временем этого круга.
func (a *app) updateAgentWritesSnapshots(st *agentWritesState, traces []disk.TraceClass, now time.Time) ([]agentWritePending, error) {
	root := "/var/tmp"
	if a.varTmpRootDir != "" {
		root = a.varTmpRootDir
	}
	current, added, err := updateDirectNameSnapshot(root, st.Seen, st.Seeded)
	if err != nil {
		return nil, fmt.Errorf("список /var/tmp: %w", err)
	}
	st.Seen = current
	var out []agentWritePending
	for _, path := range added {
		out = append(out, agentWritePending{agentWriteOccurrence: agentWriteOccurrence{Path: path, Creator: "нет"}, T: now})
	}

	dataRoot := filepath.Join(a.home, "agent-data")
	current, added, err = updateDirectNameSnapshot(dataRoot, st.SeenAgentData, st.Seeded)
	if err != nil {
		return nil, fmt.Errorf("список agent-data: %w", err)
	}
	st.SeenAgentData = current
	if len(added) > 0 && agentDataRootUnmarked(a.home) {
		for _, path := range added {
			if !excludedAgentWrite(path, a.home, a.agentWritesTmpRoot(), traces) {
				out = append(out, agentWritePending{agentWriteOccurrence: agentWriteOccurrence{Path: path, Creator: "нет"}, T: now})
			}
		}
	}
	return out, nil
}

// listAgentWriteRoots — прямые записи корней, без обхода вглубь.
func listAgentWriteRoots(roots []string) ([]string, error) {
	var names []string
	for _, root := range roots {
		entries, err := os.ReadDir(root)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("прочитать прямые записи %s: %w", root, err)
		}
		for _, entry := range entries {
			names = append(names, filepath.Join(root, entry.Name()))
		}
	}
	return names, nil
}

type datedAgentWrite struct {
	date string
	agentWriteOccurrence
}

// droppedAgentWrites — удалённые записи, ждавшие порога: удаление могло быть началом перезаписи.
type droppedAgentWrites map[string]agentWritePending

// drop убирает запись path из list.
func (d droppedAgentWrites) drop(list []agentWritePending, path string) []agentWritePending {
	return slices.DeleteFunc(list, func(p agentWritePending) bool {
		if p.Path == path {
			d[path] = p
		}
		return p.Path == path
	})
}

// back возвращает запись path в list, если она перезаписана, а не создана заново.
func (d droppedAgentWrites) back(list []agentWritePending, path string, created bool) []agentWritePending {
	p, ok := d[path]
	delete(d, path)
	if ok && !created {
		list = append(list, p)
	}
	return list
}

// agentWritesFromEvents проходит события журнала по порядку, ведёт st.Present и отдаёт
// новые записи агентов в корнях со временем создания. Создание (create) и переименование
// (rename) — новая запись, если оно позже засева и цели перед ним не было: трекер перед
// переименованием поверх живой записи пишет её delete с тем же временем, а если не знал
// исходного файла (переполнение очереди, перезапуск) — gone и create с тем же временем.
func agentWritesFromEvents(events []record.Event, st *agentWritesState, roots []string, home, tmpRoot string, traces []disk.TraceClass) []agentWritePending {
	present := make(map[string]bool, len(st.Present))
	for _, path := range st.Present {
		present[path] = true
	}
	removedAt := map[string]time.Time{}
	inRoots := func(path string) bool { return path != "" && slices.Contains(roots, filepath.Dir(path)) }
	overwritten := func(event *record.Event) bool {
		if present[event.Path] {
			return true
		}
		at, ok := removedAt[event.Path]
		return ok && at.Equal(event.T)
	}
	var out []agentWritePending
	dropped := droppedAgentWrites{}
	for i := range events {
		event := &events[i]
		created := false
		switch event.Ev {
		case record.EvCreate:
			created = inRoots(event.Path) && !overwritten(event)
		case record.EvRename:
			if inRoots(event.Old) {
				delete(present, event.Old)
			}
			if inRoots(event.Path) {
				overwrite := overwritten(event)
				created = !overwrite
			}
		case record.EvDelete, record.EvGone:
			if inRoots(event.Path) {
				delete(present, event.Path)
				removedAt[event.Path] = event.T
				st.Pending, out = dropped.drop(st.Pending, event.Path), dropped.drop(out, event.Path)
			}
			continue
		default:
			continue
		}
		if !inRoots(event.Path) {
			continue
		}
		present[event.Path] = true
		out = dropped.back(out, event.Path, created)
		if !created || !event.T.After(st.SeedTime) {
			continue
		}
		creator := agentCreator(event.Owner)
		if creator == "" || excludedAgentWrite(event.Path, home, tmpRoot, traces) {
			continue
		}
		out = append(out, agentWritePending{agentWriteOccurrence: agentWriteOccurrence{Path: event.Path, Creator: creator}, T: event.T})
	}
	// Удалённые в этом круге остаются кандидатами: если строка delete перезаписи дочитана,
	// а её rename ещё нет, цель на диске есть и сверка в конце круга её сохранит.
	for path := range removedAt {
		present[path] = true
	}
	st.Present = st.Present[:0]
	for path := range present {
		st.Present = append(st.Present, path)
	}
	sort.Strings(st.Present)
	return out
}

// agentWriteEventFilter оставляет из журнала только события о прямых записях корней.
func agentWriteEventFilter(roots []string) func(record.Event) bool {
	return func(e record.Event) bool {
		switch e.Ev {
		case record.EvCreate, record.EvDelete, record.EvGone:
			return slices.Contains(roots, filepath.Dir(e.Path))
		case record.EvRename:
			return slices.Contains(roots, filepath.Dir(e.Path)) || slices.Contains(roots, filepath.Dir(e.Old))
		}
		return false
	}
}

// addAgentWritePending добавляет новые записи в ожидание порога. Запись, созданная заново
// (не перезаписанная), отсчитывает порог от нового создания.
func addAgentWritePending(pending, add []agentWritePending) []agentWritePending {
	at := make(map[string]int, len(pending))
	for i, p := range pending {
		at[p.Path] = i
	}
	for _, p := range add {
		if i, ok := at[p.Path]; ok {
			pending[i] = p
			continue
		}
		at[p.Path] = len(pending)
		pending = append(pending, p)
	}
	return pending
}

// matureAgentWrites отдаёт записи, прожившие порог: существуют на круге не раньше
// «создание + порог». Исчезнувшие раньше — временные и выбывают; остальные ждут.
func matureAgentWrites(st *agentWritesState, now time.Time, minAge time.Duration) []datedAgentWrite {
	var out []datedAgentWrite
	kept := st.Pending[:0]
	for _, p := range st.Pending {
		if _, err := os.Lstat(p.Path); err != nil { //nolint:silent-error-handling // нет записи (или не видна) — в сводку не идёт
			continue
		}
		if now.Before(p.T.Add(minAge)) {
			kept = append(kept, p)
			continue
		}
		out = append(out, datedAgentWrite{date: p.T.Format("2006-01-02"), agentWriteOccurrence: p.agentWriteOccurrence})
	}
	st.Pending = kept
	return out
}

// updatePrevAgentWritesDay дописывает в сводку прошлого дня его записи, дожившие порог после
// полуночи, и закрывает её, когда записей этого дня в ожидании не осталось.
func (a *app) updatePrevAgentWritesDay(st *agentWritesState, writes []datedAgentWrite, traces []disk.TraceClass) error {
	if st.PrevDate == "" {
		return nil
	}
	for _, w := range writes {
		if w.date == st.PrevDate {
			st.PrevEvents = append(st.PrevEvents, w.agentWriteOccurrence)
		}
	}
	st.PrevEvents = compactAgentWriteEvents(st.PrevEvents)
	if err := a.writeAgentWritesReport(st.PrevDate, st.PrevEvents, traces, st.PrevDate == st.KeepDate); err != nil {
		return err
	}
	waiting := slices.ContainsFunc(st.Pending, func(p agentWritePending) bool { return p.T.Format("2006-01-02") <= st.PrevDate })
	if !waiting {
		st.PrevDate, st.PrevEvents = "", nil
	}
	return nil
}

// pruneAgentWritesPresent урезает Present по нынешнему списку корней (пропущенное удаление);
// новых имён список не добавляет: их приносят события журнала.
func pruneAgentWritesPresent(st *agentWritesState, roots []string) error {
	listed, err := listAgentWriteRoots(roots)
	if err != nil {
		return err
	}
	onDisk := make(map[string]bool, len(listed))
	for _, path := range listed {
		onDisk[path] = true
	}
	st.Present = slices.DeleteFunc(st.Present, func(path string) bool { return !onDisk[path] })
	return nil
}

func (a *app) writeAgentWritesReport(date string, events []agentWriteOccurrence, traces []disk.TraceClass, preserve bool) error {
	rows := agentWriteRows(events, a.home, a.agentWritesTmpRoot(), traces)
	path := filepath.Join(a.dir("agent-writes"), date+".md")
	current, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	updated := agentWritesReport(rows, date)
	if preserve && len(current) > 0 {
		lines := map[string]bool{}
		for line := range strings.SplitSeq(string(current), "\n") {
			lines[line] = true
		}
		var b strings.Builder
		b.Write(current)
		for _, line := range strings.Split(strings.TrimSuffix(string(updated), "\n"), "\n")[1:] {
			if line != "" && !lines[line] {
				b.WriteString(line)
				b.WriteByte('\n')
			}
		}
		updated = []byte(b.String())
	}
	return record.WriteFileAtomic(path, updated, agentWritesFileMode)
}

// updateAgentWritesDays дописывает открытую сводку прошлого дня, а при смене даты открывает сводку вчерашнего. Позапрошлый
// день закрывается до смены: его записи при min_age не больше 12 часов к этому времени дозрели.
func (a *app) updateAgentWritesDays(st *agentWritesState, date string, writes []datedAgentWrite, traces []disk.TraceClass) error {
	if err := a.updatePrevAgentWritesDay(st, writes, traces); err != nil {
		return err
	}
	if st.Date == date {
		return nil
	}
	st.PrevDate, st.PrevEvents = st.Date, st.Events
	st.Date, st.Events = date, nil
	return a.updatePrevAgentWritesDay(st, writes, traces)
}

// loadAgentWritesState читает состояние; битый файл откладывает в .bad (строка в журнал) и
// отдаёт пустое состояние: круг засевает заново, а не останавливает сводку навсегда.
func (a *app) loadAgentWritesState(statePath string) (agentWritesState, error) {
	st, err := readAgentWritesState(statePath)
	if !errors.Is(err, errAgentWritesStateBroken) {
		return st, err
	}
	bad := statePath + ".bad"
	if rerr := os.Rename(statePath, bad); rerr != nil {
		return agentWritesState{}, fmt.Errorf("отложить битое состояние agent-writes: %w", rerr)
	}
	a.log.Warn("aguard agent-writes: битое состояние отложено, засев заново", "bad", bad, "err", err)
	return agentWritesState{}, nil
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
	st, err := a.loadAgentWritesState(statePath)
	if err != nil {
		return 0, err
	}
	if err := os.MkdirAll(filepath.Dir(statePath), agentWritesDirMode); err != nil {
		return 0, fmt.Errorf("создать каталог agent-writes: %w", err)
	}
	if err := daily.Prune(filepath.Dir(statePath), ".md", now, activityKeep); err != nil {
		return 0, fmt.Errorf("очистить старые сводки agent-writes: %w", err)
	}
	tmpRoot := a.agentWritesTmpRoot()
	roots := agentWritesRoots(a.home, tmpRoot)
	seeding := !st.Seeded
	if seeding {
		st.SeedTime = now
		report := filepath.Join(filepath.Dir(statePath), now.Format(time.DateOnly)+".md")
		if _, err := os.Stat(report); err == nil { // сводка дня уже есть: состояние потеряно или битое
			st.KeepDate = now.Format(time.DateOnly)
		} else if !os.IsNotExist(err) {
			return 0, fmt.Errorf("сводка agent-writes: %w", err)
		}
	}
	if ownerDirs == nil {
		ownerDirs = []string{record.TrackStateDir(a.home, "track"), record.TrackStateDir(a.home, "track-agent-writes")}
	}
	// При засеве курсоры встают в конец журналов: прошлое засеяно, читать его незачем.
	events, cursors, readBytes, err := scanAgentWriteLogs(ownerDirs, st.LogCursors, seeding, agentWriteEventFilter(roots))
	if err != nil {
		return readBytes, err
	}
	st.LogCursors = cursors
	if seeding {
		names, err := listAgentWriteRoots(roots)
		if err != nil {
			return readBytes, fmt.Errorf("засев прямых записей: %w", err)
		}
		st.Present = names
	}
	created := agentWritesFromEvents(events, &st, roots, a.home, tmpRoot, traces)
	listed, err := a.updateAgentWritesSnapshots(&st, traces, now)
	if err != nil {
		return readBytes, err
	}
	st.Pending = addAgentWritePending(st.Pending, append(created, listed...))
	writes := matureAgentWrites(&st, now, cfg.MinAge.D())
	date := now.Format("2006-01-02")
	if err := a.updateAgentWritesDays(&st, date, writes, traces); err != nil {
		return readBytes, err
	}
	for _, w := range writes {
		if w.date == date {
			st.Events = append(st.Events, w.agentWriteOccurrence)
		}
	}
	st.Events = compactAgentWriteEvents(st.Events)
	if err := pruneAgentWritesPresent(&st, roots); err != nil {
		return readBytes, err
	}
	st.Seeded = true
	stateBytes, err := json.Marshal(st)
	if err != nil {
		return readBytes, fmt.Errorf("сериализовать состояние agent-writes: %w", err)
	}
	if err := record.WriteFileAtomic(statePath, stateBytes, agentWritesFileMode); err != nil {
		return readBytes, err
	}
	return readBytes, a.writeAgentWritesReport(st.Date, st.Events, traces, st.Date == st.KeepDate)
}
