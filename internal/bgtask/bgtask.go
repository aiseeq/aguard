// Package bgtask — забытые фоновые задачи Bash сессий Claude Code. Задача — процессы, чей stdout — файл её вывода
// (claude-tmp/<проект>/<беседа>/tasks/<id>.output). Забытой считается обычная команда, которую Claude Code сам увёл
// в фон по таймауту (агент ждал её минуты), если она идёт дольше Age и вывод не меняется дольше Quiet. Замер
// 20–27.10 (задание лида 27.10): из 10 таких уведённых по таймауту задач дольше часа все 10 — зависшие или забытые
// (медленный grep -o по jsonl, ssh с sudo, циклы pgrep -f).
//
// Нарочно фоновая задача (run_in_background) — по команде и живым процессам: ожидание (цикл со sleep, wfor, worker
// wait, sleep), которое ждёт и сейчас, дольше Age нарушает правило «срок ожидания — не дальше часа» (пользователь 27.10 15:00 CET в shop: «у каждого
// ожидания должно быть время когда оно кончается вне зависимости от того, дождались или нет, а то оно будет вечно
// висеть и не давать рестартнуть консоль»), и владельцу — письмо; прогон (Сон evals, серии llmark, тесты, бенчмарк)
// кончается сам и не трогается. Замер 20–27.10: из 38 нарочно фоновых дольше часа ожиданий 26, прогонов 12.
package bgtask

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/aiseeq/aguard/internal/policy"
	"github.com/aiseeq/aguard/internal/record"
	"github.com/aiseeq/akit/v2/proc"
	"github.com/aiseeq/akit/v2/secretmask"
	"github.com/aiseeq/akit/v2/shellcmd"
	"github.com/aiseeq/akit/v2/transcript"
	"github.com/aiseeq/akit/v2/transcript/waits"
)

// Режимы: ModeOff — выключено, ModeLog — только журнал «написал бы», ModeAlert — письмо сессии-владельцу.
const (
	ModeOff   = "off"
	ModeLog   = "log"
	ModeAlert = "alert"
)

// Config — раздел [bgtask] конфига aguard.
type Config struct {
	Mode     string          `toml:"mode"`
	Interval policy.Duration `toml:"interval"`
	Age      policy.Duration `toml:"age"`   // задача идёт дольше этого
	Quiet    policy.Duration `toml:"quiet"` // и вывод не меняется дольше этого
	SendAuth bool            `toml:"-"`     // слать peerToken первой строкой (общий send_auth)
}

// Default — письма по задачам, идущим час с молчащим часом выводом; проход раз в 5 минут.
func Default() Config {
	return Config{Mode: ModeAlert, Interval: policy.Duration(5 * time.Minute), Age: policy.Duration(time.Hour),
		Quiet: policy.Duration(time.Hour)}
}

// Validate проверяет раздел.
func (c *Config) Validate() error {
	if c.Mode != ModeOff && c.Mode != ModeLog && c.Mode != ModeAlert {
		return fmt.Errorf("bgtask.mode = %q: ожидается %s, %s или %s", c.Mode, ModeOff, ModeLog, ModeAlert)
	}
	if c.Interval.D() < 10*time.Second {
		return fmt.Errorf("bgtask.interval = %v: не чаще раза в 10 с", c.Interval.D())
	}
	// Обычная команда ждёт до 10 минут (наибольший таймаут Bash), меньший порог задел бы ещё идущие.
	if c.Age.D() < 15*time.Minute || c.Quiet.D() < 15*time.Minute {
		return fmt.Errorf("bgtask: age = %v, quiet = %v: не меньше 15 мин", c.Age.D(), c.Quiet.D())
	}
	return nil
}

// Task — живая фоновая задача.
type Task struct {
	ID     string
	Output string // файл вывода
	// Holder — pid сессии Claude Code (CLAUDE_PID процессов задачи), 0 — не нашлась.
	Holder     int
	Start      time.Time // старт самого раннего процесса задачи
	Written    time.Time // последняя запись в вывод
	Pids       []int
	SessionIDs map[string]struct{} // CLAUDE_CODE_SESSION_ID процессов задачи, без пустых и повторов
}

// Stale — задача идёт дольше age, и вывод не меняется дольше quiet.
func (t *Task) Stale(now time.Time, age, quiet time.Duration) bool {
	return now.Sub(t.Start) >= age && now.Sub(t.Written) >= quiet
}

var outputName = regexp.MustCompile(`/tasks/([A-Za-z0-9_-]+)\.output$`)

// Find — фоновые задачи среди процессов снимка своего uid: stdout процесса — файл вывода задачи.
func Find(snap *proc.Snapshot, procRoot string, uid int) ([]Task, error) {
	byOutput := map[string]*Task{}
	var errs []error
	for _, pid := range slices.Sorted(maps.Keys(snap.Procs)) {
		p := snap.Procs[pid]
		if p.UID != uid || p.Session == 0 {
			continue
		}
		fd := filepath.Join(procRoot, fmt.Sprint(p.Pid), "fd", "1")
		link, err := os.Readlink(fd)
		if errors.Is(err, fs.ErrNotExist) {
			continue // процесс ушёл или stdout закрыт: не задача
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("stdout процесса %d: %w", p.Pid, err))
			continue
		}
		m := outputName.FindStringSubmatch(link)
		if m == nil {
			continue
		}
		t := byOutput[link]
		if t == nil {
			// через fd процесса: у бойцов фермы /tmp свой (другое пространство имён), путь из ссылки снаружи не открыть
			info, err := os.Stat(fd)
			if errors.Is(err, fs.ErrNotExist) {
				continue // процесс ушёл между readlink и stat
			}
			if err != nil {
				errs = append(errs, fmt.Errorf("вывод задачи %s: %w", m[1], err))
				continue
			}
			t = &Task{ID: m[1], Output: link, Start: p.StartAt, Written: info.ModTime()}
			if h := snap.Holder(p); h != nil {
				t.Holder = h.Pid
			}
			byOutput[link] = t
		}
		t.Pids = append(t.Pids, p.Pid)
		if p.SessionID != "" {
			if t.SessionIDs == nil {
				t.SessionIDs = map[string]struct{}{}
			}
			t.SessionIDs[p.SessionID] = struct{}{}
		}
		if p.StartAt.Before(t.Start) {
			t.Start = p.StartAt
		}
	}
	out := make([]Task, 0, len(byOutput))
	for _, t := range byOutput {
		slices.Sort(t.Pids)
		out = append(out, *t)
	}
	slices.SortFunc(out, func(a, b Task) int { return strings.Compare(a.ID, b.ID) })
	return out, errors.Join(errs...)
}

// Origin — как задача попала в фон, по транскрипту беседы.
type Origin struct {
	Found bool     // результат вызова с этим id нашёлся
	Paths []string // транскрипты, проверенные при поиске
	// Auto — обычная команда, которую Claude Code увёл в фон по таймауту (timedOutAfterMs); иначе запущена фоном.
	Auto        bool
	Description string
	Command     string
	Agent       string // id суб-агента, если задачу запустил он; пусто — сама сессия
}

// OriginCache — указатель фоновых вызовов прочитанных транскриптов и уже найденные ответы. Файл читается один раз,
// дальше только дописанное, сколько бы задач о нём ни спросили. Живёт в памяти: после перезапуска службы файлы
// читаются с начала.
type OriginCache struct {
	files   map[string]*originFile // по пути транскрипта
	origins map[originKey]cachedOrigin
}

type originKey struct {
	id, output string
}

type cachedOrigin struct {
	origin Origin
	file   string
	info   os.FileInfo
}

// originFile — фоновые вызовы одного транскрипта, прочитанного до offset.
type originFile struct {
	info   os.FileInfo
	offset int64
	tail   []byte                // последние байты перед offset: по ним видно, что файл переписан на месте
	calls  map[string]originCall // по id фоновой задачи
}

// originCall — результат вызова, увёдшего задачу в фон; at — смещение его строки.
type originCall struct {
	useID string
	auto  bool
	at    int64
}

// tailSize — сколько байт перед смещением сверяется до дочитки. Переписанный файл прошёл бы сверку, только если те же
// байты кончаются в нём ровно на прежнем смещении.
const tailSize = 512

// callWindow — вызов ищется сначала в стольких байтах по обе стороны от строки результата, затем по всему файлу.
const callWindow = 8 << 20

// RetainTasks забывает ответы о завершённых задачах и указатели удалённых транскриптов. Указатель живого файла
// остаётся: о нём спросит следующая задача той же беседы.
func (c *OriginCache) RetainTasks(tasks []Task) {
	if c == nil {
		return
	}
	active := make(map[originKey]struct{}, len(tasks))
	for _, t := range tasks {
		active[originKey{t.ID, t.Output}] = struct{}{}
	}
	for id := range c.origins {
		if _, ok := active[id]; !ok {
			delete(c.origins, id)
		}
	}
	for file := range c.files {
		if _, err := os.Stat(file); errors.Is(err, os.ErrNotExist) {
			delete(c.files, file)
		}
	}
}

func (c *OriginCache) origin(key originKey) (Origin, bool, error) {
	saved, ok := c.origins[key]
	if !ok {
		return Origin{}, false, nil
	}
	info, err := os.Stat(saved.file)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return Origin{}, false, fmt.Errorf("транскрипт %s: %w", saved.file, err)
	}
	// Транскрипт только дописывается: рост размера — дописка. Уменьшение относительно последней проверки
	// или смена mtime без роста — перезапись на месте (усечение хвоста), запись сбрасывается.
	if err == nil && os.SameFile(saved.info, info) && (info.Size() > saved.info.Size() ||
		info.Size() == saved.info.Size() && info.ModTime().Equal(saved.info.ModTime())) {
		saved.info = info
		c.origins[key] = saved
		o := saved.origin
		o.Paths = slices.Clone(o.Paths)
		return o, true, nil
	}
	delete(c.origins, key)
	delete(c.files, saved.file)
	return Origin{}, false, nil
}

// index дочитывает транскрипт и возвращает его указатель; файла нет — nil.
func (c *OriginCache) index(file string, r *lineReader) (*originFile, error) {
	info, err := os.Stat(file)
	if errors.Is(err, os.ErrNotExist) {
		delete(c.files, file)
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("транскрипт %s: %w", file, err)
	}
	f := c.files[file]
	known := f != nil && os.SameFile(f.info, info) && info.Size() >= f.offset
	if known && (info.Size() != f.info.Size() || !info.ModTime().Equal(f.info.ModTime())) {
		tail, err := readTail(file, f.offset)
		if err != nil {
			return nil, err
		}
		known = bytes.Equal(tail, f.tail)
	}
	if !known {
		f = &originFile{calls: map[string]originCall{}}
		if c.files == nil {
			c.files = map[string]*originFile{}
		}
		c.files[file] = f
	}
	f.info = info
	if info.Size() == f.offset {
		return f, nil
	}
	parser := transcript.NewParser()
	f.offset, err = r.each(file, f.offset, math.MaxInt64, []byte(`"backgroundTaskId":"`), func(line []byte, at int64) bool {
		events, err := parser.Parse(line)
		if err != nil { //nolint:error-masking,silent-error-handling // битая JSONL строка пропускается; ищем дальше
			return true
		}
		for i := range events {
			var res struct {
				ID       string `json:"backgroundTaskId"`
				TimedOut int64  `json:"timedOutAfterMs"`
			}
			if events[i].Role != transcript.Out || json.Unmarshal(events[i].Result, &res) != nil || res.ID == "" {
				continue
			}
			if _, ok := f.calls[res.ID]; !ok { // первый результат главнее повтора
				f.calls[res.ID] = originCall{useID: events[i].CallID, auto: res.TimedOut > 0, at: at}
			}
		}
		return true
	})
	if err != nil {
		return f, err
	}
	f.tail, err = readTail(file, f.offset)
	return f, err
}

// readTail — до tailSize байт файла перед offset; файл исчез или стал короче — сколько есть.
func readTail(file string, offset int64) ([]byte, error) {
	f, err := os.Open(file)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("транскрипт: %w", err)
	}
	defer f.Close()
	tail := make([]byte, min(offset, tailSize))
	n, err := f.ReadAt(tail, offset-int64(len(tail)))
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("транскрипт %s: %w", file, err)
	}
	return tail[:n], nil
}

// FindOrigin ищет вызов в беседе из пути вывода и в беседах из снимка процессов задачи; у каждой проверяет
// транскрипт и суб-агентов, от недавно изменённых к старым: живая задача обычно запущена недавно.
func FindOrigin(projects string, t *Task, cache *OriginCache) (Origin, error) {
	if cache == nil {
		cache = &OriginCache{}
	}
	key := originKey{t.ID, t.Output}
	if o, ok, err := cache.origin(key); err != nil || ok {
		return o, err
	}
	sessionDir := filepath.Dir(filepath.Dir(t.Output))
	project, session := filepath.Base(filepath.Dir(sessionDir)), filepath.Base(sessionDir)
	sessions := []string{session}
	for _, id := range slices.Sorted(maps.Keys(t.SessionIDs)) {
		if id != "" && !slices.Contains(sessions, id) {
			sessions = append(sessions, id)
		}
	}
	var files []string
	var paths []string
	for _, sid := range sessions {
		main := filepath.Join(projects, project, sid+".jsonl")
		files = append(files, main)
		paths = append(paths, main)
		subPattern := filepath.Join(projects, project, sid, "subagents", "*.jsonl")
		subs, err := filepath.Glob(subPattern)
		if err != nil {
			return Origin{}, fmt.Errorf("транскрипты суб-агентов: %w", err)
		}
		if len(subs) == 0 {
			paths = append(paths, subPattern)
		} else {
			paths = append(paths, subs...)
			files = append(files, newestFirst(subs)...)
		}
	}
	var r lineReader
	for _, file := range files {
		f, err := cache.index(file, &r)
		if err != nil {
			return Origin{Paths: paths}, err
		}
		if f == nil {
			continue
		}
		call, ok := f.calls[t.ID]
		if !ok {
			continue
		}
		o := Origin{Found: true, Auto: call.auto, Paths: paths}
		complete, err := findCall(file, call, &r, &o)
		if err != nil {
			return Origin{Paths: paths}, err
		}
		if strings.Contains(file, string(filepath.Separator)+"subagents"+string(filepath.Separator)) {
			o.Agent = strings.TrimPrefix(strings.TrimSuffix(filepath.Base(file), ".jsonl"), "agent-")
		}
		if complete {
			if cache.origins == nil {
				cache.origins = make(map[originKey]cachedOrigin)
			}
			stored := o
			stored.Paths = slices.Clone(o.Paths)
			cache.origins[key] = cachedOrigin{origin: stored, file: file, info: f.info}
		}
		return o, nil
	}
	return Origin{Paths: paths}, nil
}

// newestFirst — те же файлы от недавно изменённых к старым; исчезнувшие — в конце.
func newestFirst(files []string) []string {
	mod := make(map[string]time.Time, len(files))
	for _, f := range files {
		if info, err := os.Stat(f); err == nil {
			mod[f] = info.ModTime()
		}
	}
	out := slices.Clone(files)
	slices.SortStableFunc(out, func(a, b string) int { return mod[b].Compare(mod[a]) })
	return out
}

// findCall дописывает в o команду и описание вызова по id его tool_use; false — вызова в файле ещё нет.
func findCall(file string, call originCall, r *lineReader, o *Origin) (bool, error) {
	for _, span := range [][2]int64{{max(0, call.at-callWindow), call.at + callWindow}, {0, math.MaxInt64}} {
		found := false
		parser := transcript.NewParser()
		_, err := r.each(file, span[0], span[1], []byte(`"id":"`+call.useID+`"`), func(line []byte, _ int64) bool {
			events, err := parser.Parse(line)
			if err != nil { //nolint:error-masking,silent-error-handling // битая JSONL строка пропускается; ищем дальше
				return true
			}
			for i := range events {
				if events[i].Role != transcript.Cmd || events[i].CallID != call.useID {
					continue
				}
				var input struct {
					Command     string `json:"command"`
					Description string `json:"description"`
				}
				if json.Unmarshal(events[i].Raw, &input) != nil {
					return true
				}
				o.Description, o.Command, found = input.Description, input.Command, true
				return false
			}
			return true
		})
		if found || err != nil {
			return found, err
		}
	}
	return false, nil
}

// lineReader читает строки файлов в одни и те же буферы: транскрипты занимают гигабайты, а нужны из них единицы строк.
type lineReader struct {
	r    *bufio.Reader
	long []byte // строка длиннее буфера r
}

// next — следующая строка вместе с '\n'; живёт до следующего вызова. Последнюю строку без '\n' отдаёт с io.EOF.
func (l *lineReader) next() ([]byte, error) {
	line, err := l.r.ReadSlice('\n')
	if !errors.Is(err, bufio.ErrBufferFull) {
		return line, err
	}
	l.long = append(l.long[:0], line...)
	for errors.Is(err, bufio.ErrBufferFull) {
		line, err = l.r.ReadSlice('\n')
		l.long = append(l.long, line...)
	}
	return l.long, err
}

// each читает строки, начинающиеся в [from, to), отдаёт fn те, где есть want, с их смещением и возвращает смещение
// после полных строк. Если fn вернул false, смещение остаётся перед этой строкой. Последнюю строку без '\n' тоже
// проверяет.
func (l *lineReader) each(file string, from, to int64, want []byte, fn func(line []byte, at int64) bool) (int64, error) {
	f, err := os.Open(file)
	if errors.Is(err, os.ErrNotExist) {
		return from, nil
	}
	if err != nil {
		return from, fmt.Errorf("транскрипт: %w", err)
	}
	defer f.Close()
	if _, err := f.Seek(from, io.SeekStart); err != nil {
		return from, fmt.Errorf("транскрипт %s: %w", file, err)
	}
	if l.r == nil {
		l.r = bufio.NewReaderSize(f, 1<<20)
	} else {
		l.r.Reset(f)
	}
	for from < to {
		line, err := l.next()
		if bytes.Contains(line, want) && !fn(bytes.Clone(line), from) {
			return from, nil
		}
		if len(line) > 0 && line[len(line)-1] == '\n' {
			from += int64(len(line))
		}
		if errors.Is(err, io.EOF) {
			return from, nil
		}
		if err != nil {
			return from, fmt.Errorf("транскрипт %s: %w", file, err)
		}
	}
	return from, nil
}

// Message — письмо сессии-владельцу об уведённой по таймауту задаче, одной строкой.
func Message(t *Task, o *Origin, now time.Time) string {
	return fmt.Sprintf("aguard: фоновая задача %s идёт %s, вывод не меняется %s; это обычная команда, которую Claude Code "+
		"увёл в фон по таймауту. Нужна ли? Если нет — TaskStop %s.", title(t, o), Span(now.Sub(t.Start)), Span(now.Sub(t.Written)), t.ID)
}

// WaitMessage — письмо владельцу нарочно фонового ожидания дольше срока из конфига, одной строкой.
func WaitMessage(t *Task, o *Origin, now time.Time, cfg Config) string {
	return fmt.Sprintf("aguard: фоновое ожидание %s идёт %s, срок — %s (bgtask.age): сними — TaskStop %s; "+
		"ждать дольше — отложи тикет: tk wait <тикет> --until <когда>.",
		title(t, o), Span(now.Sub(t.Start)), Span(cfg.Age.D()), t.ID)
}

// title — id задачи, её описание или начало команды и суб-агент.
func title(t *Task, o *Origin) string {
	what := t.ID
	label, _ := secretmask.Mask(o.Description)
	if label == "" {
		command := secretmask.MaskCommand(o.Command) // до обрезки: разрезанный секрет маска не узнает
		label = short(command)
	}
	if label != "" {
		what += " «" + label + "»"
	}
	if o.Agent != "" {
		what += " суб-агента " + o.Agent
	}
	return what
}

// scriptRun — запуск скрипта: путь .sh от корня или от ~, командой или аргументом bash/sh.
var scriptRun = regexp.MustCompile(`(?:^|[\s;&|(])(?:(?:bash|sh)\s+)?((?:~|/)[^\s;&|<>'"()]+\.sh)\b`)

// maxScript — скрипт больше не разбирается: ожидания в scratchpad — десятки строк.
const maxScript = 256 << 10

// WaitHow — способ ожидания команды задачи (akit transcript/waits); не узнан, а команда запускает скрипт .sh — по
// тексту скрипта: «bash scratchpad/series.sh» снаружи не видно. Не ожидание — пусто; скрипта уже нет — не ожидание
// по нему.
func WaitHow(cmd, home string) (string, error) {
	if how := waits.CommandHow(cmd); how != "" {
		return how, nil
	}
	for _, m := range scriptRun.FindAllStringSubmatch(cmd, -1) {
		path := m[1]
		if rest, ok := strings.CutPrefix(path, "~/"); ok {
			path = filepath.Join(home, rest)
		}
		info, err := os.Stat(path)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return "", fmt.Errorf("скрипт задачи: %w", err)
		}
		if !info.Mode().IsRegular() || info.Size() > maxScript {
			continue
		}
		text, err := os.ReadFile(path)
		if err != nil {
			return "", fmt.Errorf("скрипт задачи: %w", err)
		}
		if how := waits.CommandHow(string(text)); how != "" {
			return how, nil
		}
	}
	return "", nil
}

// WaitingNow — ждёт ли задача с командой cmd сейчас: жив sleep, wfor, worker wait или другой ждущий процесс её оболочек.
// По тексту команды этого не видно: «дождаться, потом graft merge» ждёт минуту, а дальше идёт прогон, которому срок не
// ставят. Обход — только через оболочки и обёртки, а в скрипт — на один уровень и только если сама команда не ждёт:
// ожидание тогда нашлось в его тексте (WaitHow). Глубже — уже прогон, и его sleep сошёл бы за ожидание задачи. Между
// двумя sleep цикла ждущего процесса нет, поэтому «нет» — не решение: вызывающий спрашивает снова на следующем проходе.
func WaitingNow(snap *proc.Snapshot, t *Task, cmd string) bool {
	children := map[int][]*proc.Proc{}
	for _, p := range snap.Procs {
		children[p.Ppid] = append(children[p.Ppid], p)
	}
	var waiting func(p *proc.Proc, intoScript bool) bool
	waiting = func(p *proc.Proc, intoScript bool) bool {
		child := func(c *proc.Proc) bool { return waiting(c, intoScript) }
		name, args := program(p)
		switch {
		case slices.Contains([]string{"sleep", "wfor", "inotifywait", "wait-file"}, name):
			return true
		case name == "worker":
			return len(args) > 0 && args[0] == "wait"
		case shellcmd.IsShell(name):
			if script := shellScript(args); script != "" {
				if !intoScript && waits.CommandHow("bash "+filepath.Base(script)) == "" {
					return false
				}
				intoScript = false
			}
			return slices.ContainsFunc(children[p.Pid], child)
		case slices.Contains([]string{"timeout", "env", "nice", "setsid"}, name):
			return slices.ContainsFunc(children[p.Pid], child)
		}
		return false
	}
	for _, pid := range t.Pids {
		p := snap.Procs[pid]
		// Процесс с родителем в той же задаче обойдён от родителя — или родитель уже прогон.
		if p != nil && !slices.Contains(t.Pids, p.Ppid) && waiting(p, waits.CommandHow(cmd) == "") {
			return true
		}
	}
	return false
}

// graftQueueFile — билет очереди graft (load.lock.queue.<номер>.<случайное>.lticket) или записка ждущего замка
// (graft.lock.<случайное>.lwaiter): graft держит их открытыми, пока ждёт, и отпускает, когда допущен.
var graftQueueFile = regexp.MustCompile(`\.queue\.[^/]+\.lticket$|\.lock\.[^/]+\.lwaiter$`)

// InGraftQueue — ждёт ли graft где-то в дереве процессов задачи очереди или замка: вывод тогда молчит часами (graft
// печатает итог гейта после него), а задача не зависла (случай 20.12 00:45, задача graft release akit, тикет
// bgtask-stalled-in-graft-queue). Дескрипторы читаются только у процессов graft.
func InGraftQueue(snap *proc.Snapshot, t *Task, procRoot string) (bool, error) {
	for _, p := range tree(snap, t) {
		if name, _ := program(p); name != "graft" {
			continue
		}
		pid := p.Pid
		dir := filepath.Join(procRoot, fmt.Sprint(pid), "fd")
		fds, err := os.ReadDir(dir)
		if errors.Is(err, fs.ErrNotExist) {
			continue // процесс ушёл между снимком и чтением
		}
		if err != nil {
			return false, fmt.Errorf("дескрипторы graft %d: %w", pid, err)
		}
		for _, fd := range fds {
			link, err := os.Readlink(filepath.Join(dir, fd.Name()))
			if errors.Is(err, fs.ErrNotExist) {
				continue // дескриптор закрыт между чтением каталога и ссылки
			}
			if err != nil {
				return false, fmt.Errorf("дескриптор %s graft %d: %w", fd.Name(), pid, err)
			}
			if graftQueueFile.MatchString(strings.TrimSuffix(link, " (deleted)")) {
				return true, nil
			}
		}
	}
	return false, nil
}

// WriteMarks — смещения дескрипторов, открытых на запись в обычные файлы, по ключу «pid/начало/fd», и отметки
// «task/<id>» задач, смотревшихся в проходе.
type WriteMarks map[string]int64

// Writing — пишет ли задача не в вывод: процесс из её дерева сдвинул с прошлого прохода (prev) смещение дескриптора,
// открытого на запись в обычный файл. Боец worker на переднем плане печатает лишь итог, а ход захода codex пишет в
// attN.jsonl (случай 20.12 03:59 у git-admin, тикет bgtask-stalled-worker-fg); так же «команда > лог» в скрипте.
// Смещение — у открытого дескриптора самого процесса: чужой писатель того же файла и подмена пути при ротации его не
// двигают, а зависший процесс не двигает вовсе. Смещения этого прохода ложатся в next. first — задача смотрится
// впервые (после перезапуска демона тоже) и у неё есть дескриптор на запись: сравнить не с чем, решит следующий проход;
// отсрочка — одна на задачу, новые дескрипторы потом её не продлевают. Ошибка одного процесса не мешает смотреть
// остальные. Не видит запись, не двигающую смещение (pwrite, mmap), — тогда вопрос приходит, как без признака.
func Writing(snap *proc.Snapshot, t *Task, procRoot string, prev, next WriteMarks) (path string, first bool, err error) {
	var errs []error
	_, known := prev["task/"+t.ID]
	next["task/"+t.ID] = 0
	output, err := os.Stat(t.Output) // вывод задачи молчит дольше quiet — по нему уже решено
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		errs = append(errs, fmt.Errorf("вывод задачи: %w", err))
	}
	for _, p := range tree(snap, t) {
		dir := filepath.Join(procRoot, fmt.Sprint(p.Pid), "fd")
		fds, err := os.ReadDir(dir)
		if errors.Is(err, fs.ErrNotExist) {
			continue // процесс ушёл между снимком и чтением
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("дескрипторы %d: %w", p.Pid, err))
			continue
		}
		for _, fd := range fds {
			pos, file, err := writePos(procRoot, p.Pid, fd.Name())
			if err != nil {
				errs = append(errs, err)
				continue
			}
			if file == nil || output != nil && os.SameFile(file, output) {
				continue
			}
			key := fmt.Sprintf("%d/%d/%s", p.Pid, p.StartAt.UnixNano(), fd.Name())
			next[key] = pos
			first = first || !known
			if was, seen := prev[key]; seen && pos > was && path == "" {
				// путь — только для журнала; не прочёлся — ход всё равно есть, а ошибка уходит в предупреждение
				if path, err = os.Readlink(filepath.Join(dir, fd.Name())); err != nil {
					path = fmt.Sprintf("fd %s процесса %d", fd.Name(), p.Pid)
					errs = append(errs, fmt.Errorf("путь дескриптора: %w", err))
				}
			}
		}
	}
	return path, first, errors.Join(errs...)
}

// writePos — смещение дескриптора fd процесса pid и сам открытый файл, если он обычный и открыт на запись; каналы,
// сокеты, терминал, чтение и закрытые за это время дескрипторы — file=nil.
func writePos(procRoot string, pid int, fd string) (pos int64, file fs.FileInfo, err error) {
	st, err := os.Stat(filepath.Join(procRoot, fmt.Sprint(pid), "fd", fd)) // сам открытый файл, не путь
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil, nil
	}
	if err != nil {
		return 0, nil, fmt.Errorf("дескриптор %s процесса %d: %w", fd, pid, err)
	}
	if !st.Mode().IsRegular() {
		return 0, nil, nil
	}
	info, err := os.ReadFile(filepath.Join(procRoot, fmt.Sprint(pid), "fdinfo", fd))
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil, nil
	}
	if err != nil {
		return 0, nil, fmt.Errorf("fdinfo %s процесса %d: %w", fd, pid, err)
	}
	var flags uint64
	havePos, haveFlags := false, false
	for line := range strings.Lines(string(info)) {
		key, value, _ := strings.Cut(line, ":")
		value = strings.TrimSpace(value)
		switch key {
		case "pos":
			if pos, err = strconv.ParseInt(value, 10, 64); err != nil {
				return 0, nil, fmt.Errorf("fdinfo %s процесса %d: pos: %w", fd, pid, err)
			}
			havePos = true
		case "flags":
			if flags, err = strconv.ParseUint(value, 8, 64); err != nil {
				return 0, nil, fmt.Errorf("fdinfo %s процесса %d: flags: %w", fd, pid, err)
			}
			haveFlags = true
		}
	}
	if !havePos || !haveFlags {
		return 0, nil, fmt.Errorf("fdinfo %s процесса %d: нет pos или flags", fd, pid)
	}
	if flags&3 == 0 { // O_ACCMODE: только чтение
		return 0, nil, nil
	}
	return pos, st, nil
}

// tree — процессы задачи и все их потомки.
func tree(snap *proc.Snapshot, t *Task) []*proc.Proc {
	children := map[int][]*proc.Proc{}
	for _, p := range snap.Procs {
		children[p.Ppid] = append(children[p.Ppid], p)
	}
	var out []*proc.Proc
	seen := map[int]bool{}
	stack := slices.Clone(t.Pids)
	for len(stack) > 0 {
		pid := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		p := snap.Procs[pid]
		if p == nil || seen[pid] {
			continue
		}
		seen[pid] = true
		out = append(out, p)
		for _, c := range children[pid] {
			stack = append(stack, c.Pid)
		}
	}
	return out
}

// program — имя программы процесса и её аргументы; командной строки нет — имя из stat.
func program(p *proc.Proc) (name string, args []string) {
	f := strings.Fields(p.Args)
	if len(f) == 0 {
		return p.Comm, nil
	}
	return filepath.Base(f[0]), f[1:]
}

// shellScript — файл скрипта, который исполняет оболочка с аргументами args; команда из -c или ввода — пусто.
func shellScript(args []string) string {
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case !strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "+"):
			return a
		case strings.HasPrefix(a, "--"):
		case strings.Contains(a, "c"):
			return ""
		case strings.HasSuffix(a, "o"): // -o pipefail, -euo pipefail
			i++
		}
	}
	return ""
}

// Span — длительность словами: «1 ч 05 мин», «42 мин».
func Span(d time.Duration) string {
	m := int(d.Minutes())
	if m < 60 {
		return fmt.Sprintf("%d мин", m)
	}
	if m%60 == 0 {
		return fmt.Sprintf("%d ч", m/60)
	}
	return fmt.Sprintf("%d ч %02d мин", m/60, m%60)
}

func short(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > 60 {
		return string(r[:60]) + "…"
	}
	return s
}

// Seen — решение по задаче: по разу на задачу, пока она жива.
type Seen struct {
	At      time.Time `json:"at"`
	Auto    bool      `json:"auto"`              // уведена в фон по таймауту: письмо (или «написал бы» в log)
	Wait    string    `json:"wait,omitempty"`    // нарочно фоновое ожидание (способ): письмо о сроке
	Missing bool      `json:"missing,omitempty"` // застывшая задача без вызова в транскриптах: уже записано в журнал
}

// State — решённые задачи по id; хранится в state.json папки наблюдателя.
type State map[string]Seen

// LoadState читает состояние; файла нет — пустое.
func LoadState(file string) (State, error) {
	b, err := os.ReadFile(file)
	if errors.Is(err, os.ErrNotExist) {
		return State{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("состояние bgtask: %w", err)
	}
	s := State{}
	if err := json.Unmarshal(b, &s); err != nil {
		return nil, fmt.Errorf("состояние bgtask %s: %w", file, err)
	}
	return s, nil
}

// Save пишет состояние без задач, которых больше нет среди alive.
func (s State) Save(file string, alive []Task) error {
	keep := State{}
	for _, t := range alive {
		if seen, ok := s[t.ID]; ok {
			keep[t.ID] = seen
		}
	}
	b, err := json.Marshal(keep)
	if err != nil {
		return fmt.Errorf("состояние bgtask: %w", err)
	}
	if err := record.WriteFileAtomic(file, b, 0o600); err != nil {
		return fmt.Errorf("состояние bgtask: %w", err)
	}
	return nil
}
