package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"

	"github.com/aiseeq/aguard/internal/config"
	"github.com/aiseeq/aguard/internal/cpuwatch"
	"github.com/aiseeq/aguard/internal/forkguard"
	"github.com/aiseeq/akit/session"
)

const forkguardDecisionLogLimit int64 = 1 << 20

var errForkguardPCUnsupported = errors.New("PC does not support forkguard decisions")

type forkguardEvent struct {
	Number      uint64             `json:"number"`
	Decision    forkguard.Decision `json:"decision"`
	TaskID      string             `json:"task_id,omitempty"`
	Disappeared bool               `json:"disappeared,omitempty"`
	Line        string             `json:"line,omitempty"`
}

type forkguardDecisionBatch struct {
	Epoch       string           `json:"epoch"`
	Current     uint64           `json:"current"`
	MissingFrom uint64           `json:"missing_from,omitempty"`
	MissingTo   uint64           `json:"missing_to,omitempty"`
	Events      []forkguardEvent `json:"events"`
}

type forkguardCursor struct {
	Epoch  string `json:"epoch,omitempty"`
	Last   uint64 `json:"last"`
	Seeded bool   `json:"seeded"`
	// StaleUpTo — последний номер журнала PC на первом контакте: события до него записаны до первого опроса ноутом,
	// возможно часы назад, — письмо лиду без действия. Граница в курсоре, а не в памяти: повтор после сбоя доставки
	// посреди первого пакета тоже не останавливает задачу по старому решению (forkguard-pc-seed-stale).
	StaleUpTo uint64 `json:"stale_up_to,omitempty"`
}

type forkguardDecisionState struct {
	Epoch   string `json:"epoch"`
	Current uint64 `json:"current"`
}

const (
	forkguardStateDirMode  os.FileMode = 0700
	forkguardStateFileMode os.FileMode = 0600
)

func forkguardEventList(r forkguard.Result) []forkguardEvent {
	var events []forkguardEvent
	for i := range r.Decisions {
		events = append(events, forkguardEvent{Decision: r.Decisions[i]})
	}
	for i := range r.Disappeared {
		events = append(events, forkguardEvent{Decision: r.Disappeared[i], Disappeared: true})
	}
	for i := range r.Lines {
		events = append(events, forkguardEvent{Line: r.Lines[i]})
	}
	return events
}

// appendForkguardEvents assigns durable, increasing numbers while holding the
// same lock used by the decisions command. At most the current and one 1 MiB
// predecessor are retained.
func appendForkguardEvents(dir string, events []forkguardEvent) error {
	if err := os.MkdirAll(dir, forkguardStateDirMode); err != nil {
		return fmt.Errorf("create decisions directory: %w", err)
	}
	return withFileLock(filepath.Join(dir, ".decisions.lock"), func() error {
		if _, err := forkguardDecisionEpoch(dir, true); err != nil {
			return err
		}
		batch, err := readForkguardDecisionFiles(dir, 0)
		if err != nil {
			return err
		}
		currentPath := filepath.Join(dir, "decisions.jsonl")
		for i := range events {
			event := events[i]
			event.Number = batch.Current + 1
			row, err := json.Marshal(event)
			if err != nil {
				return err
			}
			row = append(row, '\n')
			info, err := os.Stat(currentPath)
			size := int64(0)
			if err == nil {
				size = info.Size()
			} else if !errors.Is(err, os.ErrNotExist) {
				return err
			}
			if size > 0 && size+int64(len(row)) > forkguardDecisionLogLimit {
				oldPath := currentPath + ".1"
				if err := os.Remove(oldPath); err != nil && !errors.Is(err, os.ErrNotExist) {
					return err
				}
				if err := os.Rename(currentPath, oldPath); err != nil {
					return err
				}
			}
			if int64(len(row)) > forkguardDecisionLogLimit {
				return fmt.Errorf("decision row exceeds %d bytes", forkguardDecisionLogLimit)
			}
			f, err := os.OpenFile(currentPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, forkguardStateFileMode)
			if err != nil {
				return err
			}
			_, writeErr := f.Write(row)
			closeErr := f.Close()
			if writeErr != nil {
				return writeErr
			}
			if closeErr != nil {
				return closeErr
			}
			batch.Current = event.Number
		}
		statePath := filepath.Join(dir, "decision-state.json")
		state, err := readForkguardDecisionState(statePath)
		if err != nil {
			return err
		}
		state.Current = batch.Current
		if err := writeForkguardDecisionState(statePath, state); err != nil {
			return err
		}
		return nil
	})
}

func readForkguardDecisionFiles(dir string, after uint64) (forkguardDecisionBatch, error) {
	var batch forkguardDecisionBatch
	state, err := readForkguardDecisionState(filepath.Join(dir, "decision-state.json"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return batch, err
	}
	if err == nil {
		batch.Epoch = state.Epoch
	}
	for _, name := range []string{"decisions.jsonl.1", "decisions.jsonl"} {
		path := filepath.Join(dir, name)
		events, err := readForkguardDecisionFile(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return batch, fmt.Errorf("read %s: %w", name, err)
		}
		for i := range events {
			event := events[i]
			if event.Number == 0 || (batch.Current > 0 && event.Number <= batch.Current) {
				return batch, fmt.Errorf("non-increasing decision number %d after %d", event.Number, batch.Current)
			}
			if event.Number > batch.Current+1 {
				forkguardRecordDecisionGap(&batch, batch.Current+1, event.Number-1, after)
			}
			batch.Current = event.Number
			if event.Number > after {
				batch.Events = append(batch.Events, event)
			}
		}
	}
	if err == nil && state.Current > batch.Current {
		forkguardRecordDecisionGap(&batch, batch.Current+1, state.Current, after)
		batch.Current = state.Current
	}
	return batch, nil
}

func forkguardRecordDecisionGap(batch *forkguardDecisionBatch, from, to, after uint64) {
	if batch.MissingFrom != 0 || from > to || to <= after {
		return
	}
	if from <= after {
		from = after + 1
	}
	batch.MissingFrom, batch.MissingTo = from, to
}

func readForkguardDecisionFile(path string) ([]forkguardEvent, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read decision log: %w", err)
	}
	var events []forkguardEvent
	validEnd := 0
	for offset := 0; offset < len(data); {
		event, next, damaged, err := parseForkguardDecisionRow(data, offset)
		if err != nil {
			return nil, err
		}
		if damaged {
			if err := truncateForkguardDecisionTail(path, int64(validEnd)); err != nil {
				return nil, fmt.Errorf("truncate incomplete decision tail: %w", err)
			}
			break
		}
		events = append(events, event)
		validEnd, offset = next, next
	}
	return events, nil
}

func parseForkguardDecisionRow(data []byte, offset int) (forkguardEvent, int, bool, error) {
	var event forkguardEvent
	relativeEnd := bytes.IndexByte(data[offset:], '\n')
	if relativeEnd < 0 {
		return event, offset, true, nil
	}
	lineEnd := offset + relativeEnd
	next := lineEnd + 1
	line := data[offset:lineEnd]
	if len(bytes.TrimSpace(line)) == 0 {
		if trailingForkguardDecisionBytesAreEmpty(data[next:]) {
			return event, offset, true, nil
		}
		return event, offset, false, fmt.Errorf("empty decision row at byte %d", offset)
	}
	if err := json.Unmarshal(line, &event); err != nil {
		var syntaxErr *json.SyntaxError
		var typeErr *json.UnmarshalTypeError
		if (errors.As(err, &syntaxErr) || errors.As(err, &typeErr)) && trailingForkguardDecisionBytesAreEmpty(data[next:]) {
			return event, offset, true, nil
		}
		return event, offset, false, fmt.Errorf("decode decision row at byte %d: %w", offset, err)
	}
	return event, next, false, nil
}

func trailingForkguardDecisionBytesAreEmpty(data []byte) bool {
	return len(bytes.TrimSpace(data)) == 0
}

func truncateForkguardDecisionTail(path string, size int64) error {
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		return fmt.Errorf("open decision log for truncation: %w", err)
	}
	truncateErr := f.Truncate(size)
	closeErr := f.Close()
	if truncateErr != nil {
		return fmt.Errorf("truncate decision log: %w", truncateErr)
	}
	return closeErr
}

func forkguardDecisionEpoch(dir string, create bool) (string, error) {
	path := filepath.Join(dir, "decision-state.json")
	state, err := readForkguardDecisionState(path)
	if err == nil {
		if state.Epoch == "" {
			return "", errors.New("empty decision epoch")
		}
		return state.Epoch, nil
	}
	if !errors.Is(err, os.ErrNotExist) || !create {
		return "", err
	}
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		return "", fmt.Errorf("create decision epoch: %w", err)
	}
	state = forkguardDecisionState{Epoch: hex.EncodeToString(random[:])}
	if err := writeForkguardDecisionState(path, state); err != nil {
		return "", fmt.Errorf("write decision epoch: %w", err)
	}
	return state.Epoch, nil
}

func readForkguardDecisionState(path string) (forkguardDecisionState, error) {
	var state forkguardDecisionState
	b, err := os.ReadFile(path)
	if err != nil {
		return state, fmt.Errorf("read decision state: %w", err)
	}
	if err := json.Unmarshal(b, &state); err != nil {
		return state, fmt.Errorf("decode decision state: %w", err)
	}
	if state.Epoch == "" {
		return state, errors.New("empty decision epoch")
	}
	return state, nil
}

func writeForkguardDecisionState(path string, state forkguardDecisionState) error {
	b, err := json.Marshal(state)
	if err != nil {
		return fmt.Errorf("encode decision state: %w", err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "decision-state-*.tmp")
	if err != nil {
		return fmt.Errorf("create decision state: %w", err)
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if err := tmp.Chmod(forkguardStateFileMode); err != nil {
		tmp.Close()
		return fmt.Errorf("set decision state permissions: %w", err)
	}
	if _, err := tmp.Write(append(b, '\n')); err != nil {
		tmp.Close()
		return fmt.Errorf("write decision state: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close decision state: %w", err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("replace decision state: %w", err)
	}
	return nil
}

// withFileLock — fn под исключительной flock-блокировкой файла lockPath (создаётся при нужде): процессы демона и ручные
// команды не пишут один файл вдвоём.
func withFileLock(lockPath string, fn func() error) error {
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, forkguardStateFileMode)
	if err != nil {
		return fmt.Errorf("open lock %s: %w", lockPath, err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		return errors.Join(fmt.Errorf("lock %s: %w", lockPath, err), f.Close())
	}
	fnErr := fn()
	unlockErr := syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	closeErr := f.Close()
	if fnErr != nil {
		return fnErr
	}
	if unlockErr != nil {
		return fmt.Errorf("unlock %s: %w", lockPath, unlockErr)
	}
	if closeErr != nil {
		return fmt.Errorf("close lock %s: %w", lockPath, closeErr)
	}
	return nil
}

func (a *app) forkguardDecisionsCmd(args []string) error {
	if len(args) != 2 || args[0] != "--after" {
		return fmt.Errorf("aguard forkguard decisions --after N")
	}
	after, err := strconv.ParseUint(args[1], 10, 64)
	if err != nil {
		return fmt.Errorf("invalid decision number: %w", err)
	}
	dir := a.dir("forkguard")
	if err := os.MkdirAll(dir, forkguardStateDirMode); err != nil {
		return fmt.Errorf("create decisions directory: %w", err)
	}
	var batch forkguardDecisionBatch
	err = withFileLock(filepath.Join(dir, ".decisions.lock"), func() error {
		if _, err := forkguardDecisionEpoch(dir, true); err != nil {
			return err
		}
		var readErr error
		batch, readErr = readForkguardDecisionFiles(dir, after)
		return readErr
	})
	if err != nil {
		return err
	}
	return json.NewEncoder(a.out).Encode(batch)
}

func (a *app) forkguardConsumePC(ctx context.Context, c *config.ForkguardConfig) {
	if c.PC == "" {
		return
	}
	h := a.forkguardHost(c.PC)
	if h == nil {
		return
	}
	path := a.dir("forkguard/pc-number.json")
	cursor, err := loadForkguardCursor(path)
	if err != nil {
		a.log.Error("forkguard PC cursor", "err", err)
		return
	}
	batch, err := a.forkguardReadPC(ctx, h, cursor.Last)
	if err != nil {
		a.forkguardLogPCReadError(err)
		return
	}
	if !a.forkguardAcceptPCBatch(path, &cursor, batch) {
		return
	}
	for i := range batch.Events {
		event := batch.Events[i]
		if event.Number <= cursor.Last {
			continue
		}
		if event.Number != cursor.Last+1 {
			from, to := cursor.Last+1, event.Number-1
			if batch.MissingFrom == 0 || from < batch.MissingFrom || to > batch.MissingTo {
				a.log.Error("forkguard PC decision gap", "expected", from, "got", event.Number)
				return
			}
			if err := a.forkguardDeliverPCGap(path, c, &cursor, from, to); err != nil {
				a.log.Warn("forkguard PC gap delivery", "err", err)
				return
			}
		}
		if err := a.forkguardHandlePCEvent(c, event, event.Number <= cursor.StaleUpTo); err != nil {
			a.log.Warn("forkguard PC decision delivery", "number", event.Number, "err", err)
			return
		}
		cursor.Last = event.Number
		if err := a.saveForkguardCursor(path, cursor); err != nil {
			a.log.Error("forkguard PC cursor save", "err", err)
			return
		}
	}
	if batch.MissingFrom != 0 && cursor.Last < batch.MissingTo {
		from := max(cursor.Last+1, batch.MissingFrom)
		if err := a.forkguardDeliverPCGap(path, c, &cursor, from, batch.MissingTo); err != nil {
			a.log.Warn("forkguard PC gap delivery", "err", err)
		}
	}
}

func (a *app) forkguardDeliverPCGap(path string, c *config.ForkguardConfig, cursor *forkguardCursor, from, to uint64) error {
	if from > to {
		return nil
	}
	if err := a.forkguardSendPCGap(c, from, to); err != nil {
		return err
	}
	cursor.Last = to
	if err := a.saveForkguardCursor(path, *cursor); err != nil {
		return fmt.Errorf("save PC cursor after gap: %w", err)
	}
	return nil
}

func (a *app) forkguardAcceptPCBatch(path string, cursor *forkguardCursor, batch forkguardDecisionBatch) bool {
	if !cursor.Seeded {
		cursor.Epoch, cursor.Seeded = batch.Epoch, true
		cursor.Last = batch.Current
		if len(batch.Events) > 0 || batch.MissingFrom != 0 {
			cursor.Last, cursor.StaleUpTo = 0, batch.Current
		}
		if err := a.saveForkguardCursor(path, *cursor); err != nil {
			a.log.Error("forkguard PC cursor save", "err", err)
			return false
		}
		return len(batch.Events) > 0 || batch.MissingFrom != 0
	}
	if cursor.Epoch == "" {
		// Upgrade from the number-only cursor: preserve the acknowledged number.
		cursor.Epoch = batch.Epoch
		if err := a.saveForkguardCursor(path, *cursor); err != nil {
			a.log.Error("forkguard PC cursor save", "err", err)
			return false
		}
		return true
	}
	if batch.Epoch == cursor.Epoch {
		return true
	}
	a.log.Warn("forkguard PC decision epoch changed; reseeding", "previous", cursor.Epoch, "current", batch.Epoch, "number", batch.Current)
	// граница старых событий — номер прежней эпохи; новая эпоха нумерует заново, её события не старые
	cursor.Epoch, cursor.Last, cursor.StaleUpTo = batch.Epoch, batch.Current, 0
	if err := a.saveForkguardCursor(path, *cursor); err != nil {
		a.log.Error("forkguard PC cursor save", "err", err)
	}
	return false
}

func (a *app) forkguardSendPCGap(c *config.ForkguardConfig, from, to uint64) error {
	a.log.Warn("forkguard PC decisions lost", "from", from, "to", to)
	if c.Lead == "" {
		return errors.New("forkguard lead is not configured")
	}
	alive, err := a.forkguardSessions()
	if err != nil {
		return err
	}
	return a.forkguardSendLetter(alive, c.Lead, fmt.Sprintf("Потеряны решения PC с %d по %d.", from, to))
}

func (a *app) forkguardLogPCReadError(err error) {
	now := time.Now()
	if a.forkguardNow != nil {
		now = a.forkguardNow()
	}
	if errors.Is(err, errForkguardPCUnsupported) {
		if !a.forkguardPCUnavailableAt.IsZero() && now.Sub(a.forkguardPCUnavailableAt) < time.Hour {
			return
		}
		a.forkguardPCUnavailableAt = now
	}
	a.log.Warn("forkguard PC read", "err", err)
}

func (a *app) forkguardHost(name string) *cpuHost {
	for _, host := range a.cpuHosts(&cpuwatch.Config{Hosts: []string{name}}) {
		if host.ssh != "" {
			return host
		}
	}
	return nil
}

func (a *app) forkguardReadPC(ctx context.Context, h *cpuHost, after uint64) (forkguardDecisionBatch, error) {
	if a.forkguardRemoteDecisions != nil {
		return a.forkguardRemoteDecisions(ctx, h, after)
	}
	out, err := a.cpuSSH(ctx, h, []string{"aguard", "forkguard", "decisions", "--after", strconv.FormatUint(after, 10)}, nil)
	if err != nil {
		return forkguardDecisionBatch{}, err
	}
	var batch forkguardDecisionBatch
	if err := json.Unmarshal(out, &batch); err != nil {
		return batch, fmt.Errorf("decode PC decisions: %w", err)
	}
	return batch, nil
}

func loadForkguardCursor(path string) (forkguardCursor, error) {
	var cursor forkguardCursor
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return cursor, nil
	}
	if err != nil {
		return cursor, fmt.Errorf("read cursor: %w", err)
	}
	if err := json.Unmarshal(b, &cursor); err != nil {
		return cursor, fmt.Errorf("decode cursor: %w", err)
	}
	return cursor, nil
}

func saveForkguardCursor(path string, cursor forkguardCursor) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, forkguardStateDirMode); err != nil {
		return fmt.Errorf("create cursor directory: %w", err)
	}
	b, err := json.Marshal(cursor)
	if err != nil {
		return fmt.Errorf("marshal cursor: %w", err)
	}
	tmp, err := os.CreateTemp(dir, filepath.Base(path)+"-*.tmp")
	if err != nil {
		return fmt.Errorf("create cursor temporary file: %w", err)
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if err := tmp.Chmod(forkguardStateFileMode); err != nil {
		tmp.Close()
		return fmt.Errorf("set cursor permissions: %w", err)
	}
	if _, err := tmp.Write(append(b, '\n')); err != nil {
		tmp.Close()
		return fmt.Errorf("write cursor: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close cursor: %w", err)
	}
	return os.Rename(tmpPath, path)
}

func (a *app) saveForkguardCursor(path string, cursor forkguardCursor) error {
	if a.forkguardSaveCursorForTest != nil {
		return a.forkguardSaveCursorForTest(path, cursor)
	}
	return saveForkguardCursor(path, cursor)
}

// stale — событие записано до первого опроса ноутом (forkguardCursor.StaleUpTo): письмо лиду с id задачи, без действия.
func (a *app) forkguardHandlePCEvent(c *config.ForkguardConfig, event forkguardEvent, stale bool) error {
	if event.Line != "" {
		a.log.Warn(event.Line)
		return nil
	}
	d := event.Decision
	if d.Reason == "" {
		return nil
	}
	if d.Reason == "rapid growth" || isForkguardGraftHeavyScope(d.Unit.Name) {
		a.log.Warn(d.LogLine())
		return nil
	}
	if !isPCWorkerScope(d.Unit.Name) {
		a.log.Warn(d.LogLine())
		return nil
	}
	validID := event.TaskID != "" && forkguardValidPCWorkerTaskID(event.TaskID)
	stop := validID && c.Mode == "act" && !event.Disappeared && !stale
	if validID {
		d.Would = "worker stop " + event.TaskID + " --other-master"
		d.Stopping = stop
	}
	a.log.Warn(d.LogLine())
	if stop {
		// Stop выполняем до курсора: повторный stop неактивной задачи идемпотентен, а курсор заранее мог бы потерять остановку при сбое.
		return a.forkguardStopPCWorker(d, event.TaskID, c.Lead)
	}
	alive, err := a.forkguardSessions()
	if err != nil {
		return err
	}
	msg := fmt.Sprintf("Сторож процессов на PC: %s. Причина: %s. current=%d, max=%s.", d.Unit.Name, d.Reason, d.Unit.Current, limitStringForkguard(d.Unit.Max))
	if stale && validID {
		msg += fmt.Sprintf(" Задача %s: решение записано на PC до первого опроса ноутом, действие не выполнено (команда была бы: %s).", event.TaskID, d.Would)
	}
	if c.Lead == "" {
		return errors.New("forkguard lead is not configured")
	}
	return a.forkguardSendLetter(alive, c.Lead, msg)
}

func (a *app) forkguardStopPCWorker(d forkguard.Decision, id, lead string) error {
	if !forkguardValidPCWorkerTaskID(id) {
		return fmt.Errorf("invalid PC worker task id %q", id)
	}
	for attempt := 1; attempt <= 2; attempt++ {
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		err := a.forkguardExecCommand(ctx, "worker", "stop", id, "--other-master")
		cancel()
		if err == nil {
			a.log.Warn("forkguard PC worker stop complete", "unit", d.Unit.Name, "attempt", attempt, "task_id", id)
			a.forkguardPCWorkerLetter(d, id, "действие выполнено: worker stop "+id+" --other-master", lead)
			return nil
		}
		a.log.Error("forkguard PC worker stop failed", "unit", d.Unit.Name, "attempt", attempt, "task_id", id, "err", err)
		if attempt == 2 {
			a.forkguardPCWorkerLetter(d, id, "действие не выполнено после двух попыток: "+err.Error()+"; команда: worker stop "+id+" --other-master", lead)
		}
	}
	return nil
}

// forkguardValidPCWorkerTaskID — id задачи llmark (taskIDBase, tool/cmd/worker/job.go): «MMDD-HHMM-» и слаг из букв,
// цифр, «.», «_», «-»; без «/», чтобы id из Description или события PC не вёл в чужой каталог
// задач и не останавливал чужую задачу (ревью 4).
func forkguardValidPCWorkerTaskID(id string) bool {
	// слаг может быть пустым: taskIDBase даёт «MMDD-HHMM-», если в имени задачи не осталось допустимых знаков
	if len(id) < len("0102-1504-") {
		return false
	}
	for i, r := range id {
		if i < 10 {
			// «MMDD-HHMM-»: цифры, дефисы на местах 4 и 9; байт i совпадает с руной — тут только ASCII
			if (i == 4 || i == 9) != (r == '-') || r != '-' && (r < '0' || r > '9') {
				return false
			}
			continue
		}
		// \p{N} llmark slugRe — вся категория чисел (Ⅻ, ²), не только десятичные цифры
		if !unicode.IsLetter(r) && !unicode.IsNumber(r) && r != '.' && r != '_' && r != '-' {
			return false
		}
	}
	return slices.Contains(cpuwatch.JobIDs("worker-"+id+".service"), id)
}

func (a *app) forkguardPCWorkerLetter(d forkguard.Decision, id, outcome, lead string) {
	alive, to, ok := a.forkguardPCWorkerRecipient(id)
	if !ok || to == "" {
		a.log.Warn("forkguard PC worker owner unavailable; falling back to lead", "task_id", id, "lead", lead)
		to = lead
		if to == "" {
			a.log.Warn("forkguard PC worker lead is not configured", "task_id", id)
			return
		}
		var err error
		alive, err = a.forkguardSessions()
		if err != nil {
			a.log.Warn("forkguard session registry", "err", err)
			return
		}
	}
	msg := fmt.Sprintf("Сторож процессов на PC: %s. Причина: %s. current=%d, max=%s, рост=%d. %s.", d.Unit.Name, d.Reason, d.Unit.Current, limitStringForkguard(d.Unit.Max), d.Growth, outcome)
	msg += " Перезапуск: проверьте задачу и повторите команду владельца."
	if err := a.forkguardSendLetter(alive, to, msg); err != nil {
		a.log.Warn("forkguard letter failed", "unit", d.Unit.Name, "to", to, "err", err)
		if to != lead && lead != "" {
			fallback := fmt.Sprintf("%s хозяину %s не доставлено: %v.", msg, to, err)
			if leadErr := a.forkguardSendLetter(alive, lead, fallback); leadErr != nil {
				a.log.Warn("forkguard letter failed", "unit", d.Unit.Name, "to", lead, "err", leadErr)
			}
		}
	}
}

func (a *app) forkguardPCWorkerRecipient(id string) (map[string]session.Info, string, bool) {
	jobsDir := a.workerJobsDir
	if jobsDir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			a.log.Warn("forkguard worker home", "err", err)
			return nil, "", false
		}
		jobsDir = filepath.Join(home, ".local/state/worker")
	}
	jobs := cpuwatch.Jobs{Dir: jobsDir}
	job, err := jobs.ByID(id)
	if err != nil || job == nil || job.Master == "" {
		a.log.Warn("forkguard PC worker owner", "task_id", id, "err", err, "owner_missing", job == nil || job.Master == "")
		return nil, "", false
	}
	alive, err := a.forkguardSessions()
	if err != nil {
		a.log.Warn("forkguard session registry", "err", err)
		return nil, "", false
	}
	return alive, job.Master, true
}

func forkguardPCWorkerTaskID(unit string, descriptions ...string) (string, bool) {
	if forkguard.PCWorkerID(cpuwatch.UnescapeUnit(unit)) == "" || len(descriptions) != 1 {
		return "", false
	}
	// значение уже без «Description=» и пробелов по краям (systemctl show --value, TrimSpace при чтении);
	// id — только из двух форм llmark побуквенно: «worker job <id>» и «worker job <id> command», разделитель —
	// один пробел; любой другой хвост, таб, вторая строка или префикс — чужая форма, без id (ревью 2 и 3)
	rest, ok := strings.CutPrefix(descriptions[0], "worker job ")
	if !ok {
		return "", false
	}
	id, tail, hasTail := strings.Cut(rest, " ")
	if hasTail && tail != "command" {
		return "", false
	}
	if id == "" || strings.ContainsAny(id, " \t\r\n") || !forkguardValidPCWorkerTaskID(id) {
		return "", false
	}
	return id, true
}

func isPCWorkerScope(unit string) bool {
	name := cpuwatch.UnescapeUnit(unit)
	return forkguard.PCWorkerID(name) != "" || isForkguardWorkerCommandScope(name)
}

func isForkguardGraftHeavyScope(unit string) bool {
	name := cpuwatch.UnescapeUnit(unit)
	return strings.HasPrefix(name, "graft-heavy-") && strings.HasSuffix(name, ".scope")
}

func (a *app) forkguardPCPoll(ctx context.Context, c *config.ForkguardConfig) {
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()
	for {
		callCtx, cancel := context.WithTimeout(ctx, sshTimeout)
		a.forkguardConsumePC(callCtx, c)
		cancel()
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
