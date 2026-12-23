package disk

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/aiseeq/aguard/internal/daily"
	"github.com/aiseeq/aguard/internal/jsonstream"
	"github.com/aiseeq/aguard/internal/policy"
	"github.com/aiseeq/aguard/internal/record"
)

// Виды записей журнала.
const (
	KindGrew  = "grew"  // запись выросла за сутки на grow и больше
	KindStale = "stale" // запись от stale_min лежит без изменений дольше stale
	KindFast  = "fast"  // свободное место за fast_window убыло на fast и больше: кто вырос с прошлого обхода
	// Следы работы (traces.go).
	KindTrace     = "trace"      // след встречен впервые: учтён
	KindTraceGone = "trace_gone" // след исчез с диска: убран хозяином или кем-то ещё
	KindFinding   = "finding"    // находка о работе по классу следов хозяина, раз в сутки
	// Прогноз запаса (forecast.go): строка — при смене вывода (появился, пропал, сменились целые сутки до free_min).
	KindForecast = "forecast"
)

// Повтор того же сигнала о той же записи — не чаще: рост и остаток — раз в сутки, быстрое наполнение — раз в окно.
const (
	repeatDaily = 24 * time.Hour
	// walkGap — обход по тревоге не чаще: сам обход ~20 с по ~/.cache (3,9 млн файлов 26.10).
	walkGap = 2 * time.Minute
	// history — сколько хранить замеры записи: сутки и запас на опоздавший обход.
	history = 25 * time.Hour
)

// Record — запись журнала: сигнал, который получил бы хозяин.
type Record struct {
	At           time.Time `json:"at"`
	Kind         string    `json:"kind"`
	Path         string    `json:"path"`                    // пусто у fast, когда рост не нашёлся ни в одной записи
	Bytes        int64     `json:"bytes,omitempty"`         // размер записи
	EncodedBytes int64     `json:"encoded_bytes,omitempty"` // часть размера с FIEMAP_EXTENT_ENCODED
	// Delta — рост: за сутки (grew), с прошлого обхода (fast); у fast без записи — убыль свободного места.
	Delta int64 `json:"delta,omitempty"`
	// Since — от какого замера рост (grew, fast) или последнее изменение (stale).
	Since   time.Time `json:"since"`
	Owner   string    `json:"owner"`
	Why     string    `json:"why"` // откуда хозяин: config, session, project, worktree, names, admin, lead
	Free    int64     `json:"free"`
	Disk    string    `json:"disk,omitempty"`
	Admin   string    `json:"admin,omitempty"`    // через кого сигнал хозяину: админ его пространства, иначе лид
	Trace   *Trace    `json:"trace,omitempty"`    // trace, trace_gone
	SkipLog bool      `json:"skip_log,omitempty"` // повтор тикетного trace не попадает в журнал до суток
	Text    string    `json:"text,omitempty"`     // finding: находка словами
}

// Point — замер.
type Point struct {
	At           time.Time `json:"at"`
	Bytes        int64     `json:"bytes"`
	EncodedBytes int64     `json:"encoded_bytes,omitempty"`
}

// FreeState хранит ряд свободного места и его значение на последнем общем обходе.
// Для системной ФС эти поля остаются в State.Free и State.LastWalkFree.
type FreeState struct {
	Series       []Point `json:"series"`
	LastWalkFree int64   `json:"last_walk_free"`
}

// State — между проходами: замеры записей за сутки, свободное место за окно, когда сигнал уже записан.
type State struct {
	Sizes        map[string][]Point   `json:"sizes"`
	Free         []Point              `json:"free"`
	LastWalk     time.Time            `json:"last_walk"`
	LastWalkFree int64                `json:"last_walk_free"`
	LastWindow   string               `json:"last_window,omitempty"`
	Told         map[string]time.Time `json:"told"`                   // вид и путь -> когда записан
	Traces       map[string]Trace     `json:"traces,omitempty"`       // учтённые следы, путь -> последний замер
	TraceLogged  map[string]time.Time `json:"trace_logged,omitempty"` // последняя строка тикетного следа в режиме log
	// Letters — письма о быстрой убыли: хозяин и запись -> последнее письмо (route.go); моложе fast_every.
	Letters  map[string]FastTold  `json:"letters,omitempty"`
	DiskFree map[string]FreeState `json:"disk_free,omitempty"`
}

// freeRetry — письмо о свободном месте не дошло (адресата нет среди живых сессий) — повтор через столько.
const freeRetry = time.Hour

// FreeTold — одна отметка сигнала о месте на письмо, независимо от получателя. Свой файл (free.json), сохраняется
// сразу после письма: обход записей бывает брошен остановкой демона, а письмо уже ушло.
type FreeTold map[string]time.Time

const lowFreeToldKey = "low_free"
const (
	freeRearmSinceKey = "rearm_above_since" // начало подъёма выше free_min + запас
	freeRearmLastKey  = "rearm_above_last"  // последний замер этого подъёма
)

// LoadFreeTold — отметки сигнала; файла нет — пусто.
func LoadFreeTold(path string) (FreeTold, error) {
	t := FreeTold{}
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return t, nil
	}
	if err != nil {
		return nil, fmt.Errorf("сигнал о свободном месте: %w", err)
	}
	if err := json.Unmarshal(b, &t); err != nil {
		return nil, fmt.Errorf("сигнал о свободном месте %s: %w", path, err)
	}
	return normalizeFreeTold(t), nil
}

// normalizeFreeTold сводит старые отметки сигнала к одной самой поздней; отсчёт подъёма живёт только при отметке.
func normalizeFreeTold(t FreeTold) FreeTold {
	var latest time.Time
	for key, next := range t {
		if key != freeRearmSinceKey && key != freeRearmLastKey && next.After(latest) {
			latest = next
		}
	}
	if latest.IsZero() {
		return FreeTold{}
	}
	clean := FreeTold{lowFreeToldKey: latest}
	for _, key := range []string{freeRearmSinceKey, freeRearmLastKey} {
		if v := t[key]; !v.IsZero() {
			clean[key] = v
		}
	}
	return clean
}

// Save пишет отметки атомарно.
func (t FreeTold) Save(path string) error {
	b, err := json.Marshal(t)
	if err != nil {
		return fmt.Errorf("сигнал о свободном месте: %w", err)
	}
	if err := record.WriteFileAtomic(path, b, 0o600); err != nil {
		return fmt.Errorf("сигнал о свободном месте: %w", err)
	}
	return nil
}

// freeRearm — запас над free_min. Место у порога колеблется на единицы ГБ:
// 01.12 письмо в 16:12 (149 ГБ), удаление 4,6 ГБ подняло место выше порога, к 17:05 оно снова ниже — и без запаса
// второе письмо ушло через 53 минуты вместо суток (тикет disk-free-flap). 5 ГиБ — больше такого колебания и ~3 %
// порога по умолчанию; у малого порога запас — десятая его часть.
const freeRearm = 5 << 30

// freeRearmWindow — подъём должен продержаться дольше наблюдавшихся колебаний места, чтобы один всплеск не снимал
// отметку; тикет 13.12 фиксирует размах ~10 ГиБ за десятки минут.
const freeRearmWindow = 2 * time.Hour

// freeRearmGap — наибольший промежуток между замерами одного подъёма. Замер места — каждый проход наблюдателя
// (около минуты; обход записей задерживает следующий замер — до 40 мин 5 с за 26.11–14.12, 9 из 63 обходов дольше
// 30 мин). Дольше часа — демон не смотрел, и место могло падать: отсчёт начинается заново (ревью 1214-1337: простой
// в 3 ч засчитывался как подъём).
const freeRearmGap = time.Hour

// Due — пора ли одно письмо: ниже free_min — сразу, дальше раз в сутки; отметка снимается, только если место
// непрерывно freeRearmWindow держится выше free_min с запасом freeRearm. Любой замер ниже уровня сбрасывает отсчёт.
func (t FreeTold) Due(c *Config, now time.Time, free int64) bool {
	threshold := int64(c.FreeMin) + c.freeRearm()
	_, marked := t[lowFreeToldKey]
	if marked && free >= threshold {
		since, started := t[freeRearmSinceKey]
		last, seen := t[freeRearmLastKey]
		if !started || !seen || now.Sub(last) > freeRearmGap {
			since = now
		}
		if now.Sub(since) >= freeRearmWindow {
			clear(t)
			return false
		}
		t[freeRearmSinceKey], t[freeRearmLastKey] = since, now
		return false
	}
	delete(t, freeRearmSinceKey)
	delete(t, freeRearmLastKey)
	if free >= threshold {
		return false
	}
	if free >= int64(c.FreeMin) {
		return false
	}
	return t.Pending(now)
}

// Pending — пора ли письмо: отметки нет или её срок прошёл.
func (t FreeTold) Pending(now time.Time) bool {
	if next, ok := t[lowFreeToldKey]; !ok || !now.Before(next) {
		return true
	}
	return false
}

// Mark — письмо ушло (sent) — следующее через сутки; не ушло — повтор через freeRetry.
func (t FreeTold) Mark(now time.Time, sent bool) {
	if sent {
		t[lowFreeToldKey] = now.Add(repeatDaily)
	} else {
		t[lowFreeToldKey] = now.Add(freeRetry)
	}
}

// LowFreeMessage — письмо о свободном месте: сколько, порог и самые большие записи по последнему обходу. used — занято
// на диске; когда обход видит заметно меньше, письмо это говорит: место съела не обязательно названная запись. 0 — неизвестно.
func (s *State) LowFreeMessage(c *Config, free, used int64, home, diskName string) string {
	type big struct {
		path, size string
		bytes      int64
	}
	var top []big
	var walked time.Time
	var tracked int64
	for path, pts := range s.Sizes {
		if len(pts) > 0 {
			if _, err := os.Lstat(path); errors.Is(err, fs.ErrNotExist) {
				continue
			}
			p := pts[len(pts)-1]
			top = append(top, big{path: path, size: FormatBytes(p.Bytes, p.EncodedBytes), bytes: p.Bytes})
			tracked += p.Bytes
			if p.At.After(walked) {
				walked = p.At
			}
		}
	}
	slices.SortFunc(top, func(a, b big) int { return cmp.Compare(b.bytes, a.bytes) })
	parts := make([]string, 0, 3)
	for _, b := range top[:min(3, len(top))] {
		parts = append(parts, short(b.path, home)+" "+b.size)
	}
	biggest := "обхода записей ещё не было"
	if !s.LastWalk.IsZero() {
		biggest = "записей наблюдения на этом диске нет"
	}
	if len(parts) > 0 {
		when := "последнему обходу"
		if !walked.IsZero() {
			when = "обходу " + walked.Local().Format("02.01 15:04")
		}
		biggest = "самые большие записи по " + when + ": " + strings.Join(parts, ", ")
	}
	if !s.LastWalk.IsZero() && tracked < used/10*9 {
		biggest += fmt.Sprintf("; обход видит %s из занятых %s, остальное — в папках вне наблюдения", policy.HumanBytes(tracked), policy.HumanBytes(used))
	}
	freeText, minText := freePair(free, int64(c.FreeMin))
	return fmt.Sprintf("aguard disk: на %s свободно %s — меньше порога %s (free_min); %s. Повтор — раз в сутки, пока "+
		"место не продержится выше порога с запасом %s непрерывно %.0f ч.", diskName, freeText, minText, biggest,
		policy.HumanBytes(c.freeRearm()), freeRearmWindow.Hours())
}

// freeRearm — запас над порогом для этого конфига: freeRearm, у малого порога — десятая его часть.
func (c *Config) freeRearm() int64 {
	return min(freeRearm, int64(c.FreeMin)/10)
}

// freePair — свободное место и порог для письма. Вдали от порога — HumanBytes; ближе 2 % от порога его округление
// может дать одно число («150 ГБ — меньше порога 150 ГБ») или одно число в разной записи («10.0 ГБ» и «10 ГБ») —
// тогда оба в ГБ с одинаковым числом знаков: свободное с отбрасыванием, порог с округлением, знаков — сколько нужно,
// чтобы числа различались (до 6).
func freePair(free, limit int64) (string, string) {
	if limit-free >= limit/50 {
		return policy.HumanBytes(free), policy.HumanBytes(limit)
	}
	var f, l string
	for prec := 2; prec <= 6; prec++ {
		scale := math.Pow10(prec)
		f = strconv.FormatFloat(math.Floor(float64(free)/(1<<30)*scale)/scale, 'f', prec, 64) + " ГБ"
		l = strconv.FormatFloat(float64(limit)/(1<<30), 'f', prec, 64) + " ГБ"
		if f != l {
			break
		}
	}
	return f, l
}

const roundStateName = "round.json"

// RoundStatePath возвращает путь к частому состоянию рядом с state.json.
func RoundStatePath(path string) string {
	return filepath.Join(filepath.Dir(path), roundStateName)
}

type roundState struct {
	Free         []Point              `json:"free"`
	LastWalk     time.Time            `json:"last_walk"`
	LastWalkFree int64                `json:"last_walk_free"`
	LastWindow   string               `json:"last_window,omitempty"`
	Told         map[string]time.Time `json:"told"`
	Letters      map[string]FastTold  `json:"letters,omitempty"`
	DiskFree     map[string]FreeState `json:"disk_free,omitempty"`
}

// LoadRound читает частое состояние; без sidecar загружает старый полный файл.
func LoadRound(path string) (*State, bool, error) {
	frequent, exists, err := loadFrequent(path)
	if err != nil {
		return nil, false, err
	}
	if !exists {
		st, err := Load(path)
		return st, true, err
	}
	return &State{Sizes: map[string][]Point{}, Free: frequent.Free, LastWalk: frequent.LastWalk,
		LastWalkFree: frequent.LastWalkFree, LastWindow: frequent.LastWindow, Told: frequent.Told, Letters: frequent.Letters, DiskFree: frequent.DiskFree}, false, nil
}

// Load читает полное состояние. round.json имеет приоритет над одноимёнными полями старого state.json.
func Load(path string) (*State, error) {
	s := &State{Sizes: map[string][]Point{}, Told: map[string]time.Time{}}
	b, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("состояние disk: %w", err)
	}
	if err == nil {
		// В старом state.json нет отметки trace_logged: первый обход может повторить строку; tickets.json отсекает уже отправленные следы.
		if err := json.Unmarshal(b, s); err != nil {
			return nil, fmt.Errorf("состояние disk %s: %w", path, err)
		}
	}
	if s.Sizes == nil {
		s.Sizes = map[string][]Point{}
	}
	if s.Told == nil {
		s.Told = map[string]time.Time{}
	}
	frequent, exists, err := loadFrequent(path)
	if err != nil {
		return nil, err
	}
	if !exists {
		return s, nil
	}
	s.Free, s.Told, s.Letters, s.DiskFree = frequent.Free, frequent.Told, frequent.Letters, frequent.DiskFree
	if frequent.LastWalk.After(s.LastWalk) {
		s.LastWalk, s.LastWalkFree, s.LastWindow = frequent.LastWalk, frequent.LastWalkFree, frequent.LastWindow
	}
	if s.Told == nil {
		s.Told = map[string]time.Time{}
	}
	return s, nil
}

func loadFrequent(path string) (roundState, bool, error) {
	name := RoundStatePath(path)
	b, err := os.ReadFile(name)
	if errors.Is(err, fs.ErrNotExist) {
		return roundState{}, false, nil
	}
	if err != nil {
		return roundState{}, false, fmt.Errorf("состояние disk: %w", err)
	}
	var frequent roundState
	if err := json.Unmarshal(b, &frequent); err != nil {
		return roundState{}, false, fmt.Errorf("состояние disk %s: %w", name, err)
	}
	if frequent.Told == nil {
		frequent.Told = map[string]time.Time{}
	}
	return frequent, true, nil
}

// SaveWalk пишет только данные обхода атомарно, потоком: Sizes — по записи, Traces — по следу. Состояние обхода —
// десятки МБ JSON (35 МБ 28.11), и json.Marshal целиком держал буфер 64–82 МБ — максимум памяти демона в 14:41
// (rss-growth-1118). Байты те же, что у json.Marshal полей sizes, last_walk, last_walk_free, last_window, traces,
// trace_logged.
func (s *State) SaveWalk(path string) error {
	head, err := json.Marshal(struct {
		LastWalk     time.Time `json:"last_walk"`
		LastWalkFree int64     `json:"last_walk_free"`
		LastWindow   string    `json:"last_window,omitempty"`
	}{s.LastWalk, s.LastWalkFree, s.LastWindow})
	if err != nil {
		return fmt.Errorf("состояние disk: %w", err)
	}
	return writeStateStream(path, func(w *jsonstream.Writer) error {
		w.Raw([]byte(`{"sizes":`))
		if err := jsonstream.Map(w, s.Sizes); err != nil {
			return fmt.Errorf("sizes: %w", err)
		}
		w.Raw([]byte(","))
		w.Raw(head[1 : len(head)-1]) // без скобок: в голове всегда есть last_walk
		if len(s.Traces) > 0 {
			w.Raw([]byte(`,"traces":`))
			if err := jsonstream.Map(w, s.Traces); err != nil {
				return fmt.Errorf("traces: %w", err)
			}
		}
		if len(s.TraceLogged) > 0 {
			w.Raw([]byte(`,"trace_logged":`))
			if err := jsonstream.Map(w, s.TraceLogged); err != nil {
				return fmt.Errorf("trace_logged: %w", err)
			}
		}
		w.Raw([]byte("}"))
		return nil
	})
}

// SaveFrequent пишет данные прохода атомарно.
func (s *State) SaveFrequent(path string) error {
	frequent := roundState{Free: s.Free, LastWalk: s.LastWalk, LastWalkFree: s.LastWalkFree,
		LastWindow: s.LastWindow, Told: s.Told, Letters: s.Letters, DiskFree: s.DiskFree}
	b, err := json.Marshal(frequent)
	if err != nil {
		return fmt.Errorf("состояние disk: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("состояние disk: %w", err)
	}
	return writeStateAtomic(RoundStatePath(path), b)
}

// Save пишет полное состояние; используется разовыми сохранениями и тестами.
func (s *State) Save(path string) error {
	if err := s.SaveWalk(path); err != nil {
		return err
	}
	return s.SaveFrequent(path)
}

func writeStateAtomic(path string, b []byte) error {
	return writeStateStream(path, func(w *jsonstream.Writer) error {
		w.Raw(b)
		return nil
	})
}

// writeStateStream пишет файл через write во временный рядом и переименовывает: сбой посреди записи оставляет
// прежний файл целым.
func writeStateStream(path string, write func(*jsonstream.Writer) error) error {
	f, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*.tmp")
	if err != nil {
		return fmt.Errorf("состояние disk: %w", err)
	}
	bw := bufio.NewWriterSize(f, 64<<10)
	w := jsonstream.New(bw)
	werr := write(w)
	if werr == nil {
		werr = bw.Flush() // ошибка записи в bufio липкая: Flush вернёт и её
	}
	if err := errors.Join(werr, f.Close()); err != nil {
		return fmt.Errorf("состояние disk: %w", errors.Join(err, os.Remove(f.Name())))
	}
	if err := os.Rename(f.Name(), path); err != nil {
		return fmt.Errorf("состояние disk: %w", err)
	}
	return nil
}

// Measure — замер всех записей одним обходом.
type Measure func(entries []string) map[string]Usage

// MeasureAll — замер с диска: жёсткие ссылки считаются один раз на весь обход; долгоживущие кэши — по st_blocks.
// Отменённый ctx обрывает обход (остановка демона): замер неполон, вызывающий его не сохраняет. yield зовётся каждые
// yieldEvery файлов всего обхода, не записи: записей тысячи, и почти все мельче yieldEvery (проверка 30.10); nil — без
// пауз (разовые команды).
func (c *Config) MeasureAll(ctx context.Context, entries []string, yield func()) map[string]Usage {
	seen := map[inode]bool{}
	buf := new(fiemapBuf)
	out := make(map[string]Usage, len(entries))
	var tick func()
	if yield != nil {
		files := 0
		tick = func() {
			if files++; files%yieldEvery == 0 {
				yield()
			}
		}
	}
	for _, e := range entries {
		if ctx.Err() != nil {
			break
		}
		out[e] = measure(ctx, e, seen, buf, !c.IsLasting(e), int64(c.FiemapMin), tick)
	}
	return out
}

// yieldEvery — через сколько файлов обход спрашивает, не занята ли машина: при холодном кэше метаданных 1024 stat и
// FIEMAP — доли секунды чтения диска.
const yieldEvery = 1024

type WalkReason string // причина планового, оконного или быстрого обхода.

const (
	WalkPlan   WalkReason = "plan"
	WalkWindow WalkReason = "window"
	WalkFast   WalkReason = "fast"
	WalkMissed WalkReason = "missed"
)

// parseWalkWindow разбирает местное окно в формате HH:MM-HH:MM.
func parseWalkWindow(value string) (start, end int, err error) {
	if len(value) != 11 || value[5] != '-' || value[2] != ':' || value[8] != ':' {
		return 0, 0, errors.New("ожидается формат ЧЧ:ММ-ЧЧ:ММ")
	}
	parse := func(s string) (int, bool) {
		for _, i := range []int{0, 1, 3, 4} {
			if s[i] < '0' || s[i] > '9' {
				return 0, false
			}
		}
		h := int(s[0]-'0')*10 + int(s[1]-'0')
		m := int(s[3]-'0')*10 + int(s[4]-'0')
		if h > 23 || m > 59 {
			return 0, false
		}
		return h*60 + m, true
	}
	start, okStart := parse(value[:5])
	end, okEnd := parse(value[6:])
	if !okStart || !okEnd {
		return 0, 0, errors.New("время должно быть в пределах 00:00-23:59")
	}
	if start == end {
		return 0, 0, errors.New("начало и конец должны различаться")
	}
	return start, end, nil
}

func civilTime(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), t.Day(), t.Hour(), t.Minute(), t.Second(), t.Nanosecond(), time.UTC)
}

// walkWindowInstance возвращает местную дату начала окна, содержащего now. Границы строятся через time.Date в Local;
// сравнение нормализованных местных компонентов учитывает оба повторения часа DST как один экземпляр.
func walkWindowInstance(start, end int, now time.Time) (string, bool) {
	local := now.In(time.Local)
	today := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, time.Local)
	dates := []time.Time{today}
	if start > end {
		dates = append(dates, today.AddDate(0, 0, -1))
	}
	wallNow := civilTime(local)
	for _, date := range dates {
		startAt := time.Date(date.Year(), date.Month(), date.Day(), start/60, start%60, 0, 0, time.Local)
		endDate := date
		if start > end {
			endDate = date.AddDate(0, 0, 1)
		}
		endAt := time.Date(endDate.Year(), endDate.Month(), endDate.Day(), end/60, end%60, 0, 0, time.Local)
		if !wallNow.Before(civilTime(startAt)) && wallNow.Before(civilTime(endAt)) {
			return date.Format("2006-01-02"), true
		}
	}
	return "", false
}

// WalkDue возвращает причину нужного обхода или пустую строку, если обход не нужен.
func (s *State) WalkDue(c *Config, now time.Time, free int64) WalkReason {
	return walkDueSeries(c, now, free, s.Free, s.LastWalk, s.LastWalkFree, s.LastWindow)
}

func walkDueSeries(c *Config, now time.Time, free int64, series []Point, lastWalk time.Time, lastWalkFree int64, lastWindow string) WalkReason {
	// падение — только по точкам после прошлого обхода: то же падение второго быстрого обхода не даёт
	points := slices.DeleteFunc(slices.Clone(series), func(p Point) bool {
		return now.Sub(p.At) > c.FastWindow.D() || p.At.Before(lastWalk)
	})
	points = append(points, Point{At: now, Bytes: free})
	drop := slices.MaxFunc(points, func(a, b Point) int { return cmp.Compare(a.Bytes, b.Bytes) }).Bytes - free
	fast := drop >= int64(c.Fast)
	since := now.Sub(lastWalk)
	if fast && since >= walkGap {
		return WalkFast
	}
	if c.WalkWindow != "" {
		if !lastWalk.IsZero() && since >= c.WalkMax.D()+24*time.Hour {
			return WalkMissed
		}
		if date, inside := walkWindowInstance(c.walkWindowStart, c.walkWindowEnd, now); inside && lastWindow != date {
			return WalkWindow
		}
		return ""
	}
	if since >= c.WalkMax.D() {
		return WalkPlan
	}
	if lastWalkFree == 0 {
		if since >= c.Walk.D() {
			return WalkPlan
		}
		return ""
	}
	change := free - lastWalkFree
	if change < 0 {
		change = -change
	}
	if since >= c.Walk.D() && change >= int64(c.WalkChange) {
		return WalkPlan
	}
	return ""
}

// WalkDueDisks учитывает тревогу и плановые изменения на каждой ФС, сохраняя единое время общего обхода.
func (s *State) WalkDueDisks(c *Config, now time.Time, free map[string]int64) WalkReason {
	reason := WalkReason("")
	if primary, ok := free["/home"]; ok {
		reason = s.WalkDue(c, now, primary)
	}
	for name, current := range free {
		if name == "/home" {
			continue
		}
		row := s.DiskFree[name]
		if due := walkDueSeries(c, now, current, row.Series, s.LastWalk, row.LastWalkFree, s.LastWindow); due == WalkFast {
			return WalkFast
		} else if reason == "" && due != "" {
			reason = due
		}
	}
	return reason
}

// Pass — один проход: свободное место по дискам; обход записей после заметной смены места, максимум через walk_max или по тревоге.
// Unread — записи, где не прочитались папки: их пишет вызывающий.
func (s *State) Pass(c *Config, now time.Time, free map[string]int64, diskByDev map[uint64]string, entries func() ([]string, error), m Measure,
	owner func(path string) (string, string)) ([]Record, map[string]Usage, error) {
	fastByDisk := s.updateDiskFree(now, c.FastWindow.D(), free)
	if s.WalkDueDisks(c, now, free) == "" {
		return nil, nil, nil
	}
	list, err := entries()
	if err != nil && len(list) == 0 {
		return nil, nil, err
	}
	usage := m(list)
	diskByPath := make(map[string]string, len(usage))
	for path, measured := range usage {
		name := diskByDev[measured.Dev]
		if name == "" {
			name = "/home"
		}
		diskByPath[path] = name
	}
	s.updateLastDiskWalk(now, free, c)
	out := s.diskRecords(c, now, free, diskByPath, fastByDisk, list, usage, owner)
	s.deleteMissingDiskSizes(usage)
	maps.DeleteFunc(s.Told, func(_ string, t time.Time) bool { return now.Sub(t) > repeatDaily })
	return out, usage, err
}

func (s *State) updateDiskFree(now time.Time, window time.Duration, free map[string]int64) map[string]int64 {
	fastByDisk := make(map[string]int64, len(free))
	if s.DiskFree == nil {
		s.DiskFree = make(map[string]FreeState)
	}
	if primary, ok := free["/home"]; ok {
		var drop int64
		s.Free, drop = freePointAndDrop(now, window, primary, s.Free)
		fastByDisk["/home"] = drop
	}
	for name, current := range free {
		if name == "/home" {
			continue
		}
		row := s.DiskFree[name]
		var drop int64
		row.Series, drop = freePointAndDrop(now, window, current, row.Series)
		fastByDisk[name] = drop
		s.DiskFree[name] = row
	}
	return fastByDisk
}

func (s *State) updateLastDiskWalk(now time.Time, free map[string]int64, c *Config) {
	primary, havePrimary := free["/home"]
	s.LastWalk = now
	if havePrimary {
		s.LastWalkFree = primary
	}
	for name, current := range free {
		if name != "/home" {
			row := s.DiskFree[name]
			row.LastWalkFree = current
			s.DiskFree[name] = row
		}
	}
	if c.WalkWindow != "" {
		if date, inside := walkWindowInstance(c.walkWindowStart, c.walkWindowEnd, now); inside {
			s.LastWindow = date
		}
	}
}

func (s *State) diskRecords(c *Config, now time.Time, free map[string]int64, diskByPath map[string]string,
	fastByDisk map[string]int64, list []string, usage map[string]Usage, owner func(string) (string, string)) []Record {
	if s.Told == nil {
		s.Told = make(map[string]time.Time)
	}
	if s.Sizes == nil {
		s.Sizes = make(map[string][]Point)
	}
	out := make([]Record, 0)
	foundFastByDisk := make(map[string]bool)
	for _, path := range list {
		name := diskByPath[path]
		if name == "" {
			name = "/home"
		}
		drop := fastByDisk[name]
		fast := drop >= int64(c.Fast)
		s.entry(c, now, path, usage[path], fast, func(r Record, every time.Duration) {
			r.Disk = name
			if r.Kind == KindFast && r.Path != "" {
				foundFastByDisk[name] = true
			}
			s.tellDiskRecord(c, now, free, r, every, owner, &out)
		})
	}
	for name, drop := range fastByDisk {
		if drop >= int64(c.Fast) && !foundFastByDisk[name] {
			series := s.Free
			if name != "/home" {
				series = s.DiskFree[name].Series
			}
			since := now
			if len(series) > 0 {
				since = series[0].At
			}
			s.tellDiskRecord(c, now, free, Record{Kind: KindFast, Disk: name, Delta: drop, Since: since}, c.FastWindow.D(), owner, &out)
		}
	}
	return out
}

func (s *State) tellDiskRecord(c *Config, now time.Time, free map[string]int64, r Record, every time.Duration,
	owner func(string) (string, string), out *[]Record) {
	currentFree, available := free[r.Disk]
	if !available {
		return // без замера ФС нельзя записывать нулевой остаток как реальный
	}
	key := r.Kind + " " + r.Path
	if r.Path == "" && r.Disk != "/home" { // убыль без виновника: у каждого диска своя отметка
		key += r.Disk
	}
	r.At, r.Free = now, currentFree
	t, ok := s.Told[key]
	if ok && now.Sub(t) < every {
		// Предел журнала fast — против шума строк, не против писем: находка, по которой письмо пары пора раньше
		// fast_every (сценарий 2: рост удвоился или место убыло ещё на fast), пишется и в окне. База Sizes двигается
		// всё равно: ранний повтор сравнивает размер и свободное место с прошлым письмом, не с прошлым обходом.
		if r.Kind != KindFast {
			return
		}
		if r.Owner, r.Why = owner(r.Path); !s.fastLetterDue(c, now, &r) {
			return
		}
	}
	s.Told[key] = now
	r.Owner, r.Why = owner(r.Path)
	*out = append(*out, r)
}

func (s *State) deleteMissingDiskSizes(usage map[string]Usage) {
	for path := range s.Sizes {
		if _, ok := usage[path]; !ok {
			delete(s.Sizes, path) // записи нет — нет и замеров
		}
	}
}

// freePointAndDrop обновляет ряд одной файловой системы и возвращает её быструю убыль.
func freePointAndDrop(now time.Time, window time.Duration, current int64, series []Point) ([]Point, int64) {
	points := append(slices.DeleteFunc(series, func(p Point) bool { return now.Sub(p.At) > window }), Point{At: now, Bytes: current})
	oldest := slices.MaxFunc(points, func(a, b Point) int { return cmp.Compare(a.Bytes, b.Bytes) }).Bytes
	return points, oldest - current
}

// entry — сигналы одной записи и её замер в историю; true — запись выросла с прошлого обхода на fast/2 при тающем месте.
func (s *State) entry(c *Config, now time.Time, path string, u Usage, fast bool, tell func(Record, time.Duration)) bool {
	pts := s.Sizes[path]
	grewFast := false
	if fast && len(pts) > 0 {
		if prev := pts[len(pts)-1]; u.Bytes-prev.Bytes >= int64(c.Fast)/2 {
			grewFast = true
			tell(Record{Kind: KindFast, Path: path, Bytes: u.Bytes, EncodedBytes: max(u.EncodedBytes, prev.EncodedBytes),
				Delta: u.Bytes - prev.Bytes, Since: prev.At}, c.FastWindow.D())
		}
	}
	if len(pts) > 0 { // база — из прошлых замеров, до текущего: при обходе раз в сутки прошлый старше 24 часов
		if base := baseline(pts, now); u.Bytes-base.Bytes >= int64(c.Grow) {
			tell(Record{Kind: KindGrew, Path: path, Bytes: u.Bytes, EncodedBytes: max(u.EncodedBytes, base.EncodedBytes),
				Delta: u.Bytes - base.Bytes, Since: base.At}, repeatDaily)
		}
	}
	s.Sizes[path] = append(slices.DeleteFunc(pts, func(p Point) bool { return now.Sub(p.At) > history }),
		Point{At: now, Bytes: u.Bytes, EncodedBytes: u.EncodedBytes})
	if u.Bytes >= int64(c.StaleMin) && !u.Changed.IsZero() && now.Sub(u.Changed) >= c.Stale.D() && !c.IsLasting(path) {
		tell(Record{Kind: KindStale, Path: path, Bytes: u.Bytes, EncodedBytes: u.EncodedBytes, Since: u.Changed}, repeatDaily)
	}
	return grewFast
}

// Account — учёт следов: новый след и исчезнувший с диска — в журнал (след учтён до уборки и после неё), находки по
// классу и хозяину — раз в сутки. exists — есть ли путь на диске; admin — через кого сигнал хозяину.
func (s *State) Account(c *Config, now time.Time, traces []Trace, free int64, home string, exists func(string) bool,
	admin func(owner string) string) []Record {
	return s.AccountWithTickets(c, now, traces, free, home, exists, admin, nil, nil)
}

// AccountWithTickets — Account, где sent — следы, по которым тикет уже ушёл (их переход в тикетный класс записи не
// даёт), unknown — записи, которых обход не знает (UnknownTo): не увиденный среди следов, такой след не исчезает.
// nil — всё известно.
func (s *State) AccountWithTickets(c *Config, now time.Time, traces []Trace, free int64, home string, exists func(string) bool,
	admin func(owner string) string, sent func(path string, born time.Time) bool, unknown func(path string) bool) []Record {
	if s.Traces == nil {
		s.Traces = map[string]Trace{}
	}
	if s.TraceLogged == nil {
		s.TraceLogged = map[string]time.Time{}
	}
	var out []Record
	rec := func(r Record) Record {
		r.At, r.Free, r.Admin = now, free, admin(r.Owner)
		return r
	}
	seen := make(map[string]bool, len(traces))
	for i := range traces {
		t := traces[i]
		seen[t.Path] = true
		_, known := s.Traces[t.Path]
		if !known {
			out = append(out, rec(Record{Kind: KindTrace, Path: t.Path, Bytes: t.Bytes, EncodedBytes: t.EncodedBytes,
				Since: t.Born, Owner: t.Owner, Why: t.Why, Trace: &t}))
			if c.TraceMode == ModeLog && worktreeTicket(&t) && !ticketWasSent(sent, t) {
				s.TraceLogged[t.Path] = now
			}
		} else if worktreeTicket(&t) && !ticketWasSent(sent, t) {
			repeat := Record{Kind: KindTrace, Path: t.Path, Bytes: t.Bytes, EncodedBytes: t.EncodedBytes,
				Since: t.Born, Owner: t.Owner, Why: t.Why, Trace: &t}
			if c.TraceMode == ModeLog {
				repeat.SkipLog = !traceLogDue(s.TraceLogged[t.Path], s.Traces[t.Path], t, now)
				if !repeat.SkipLog {
					s.TraceLogged[t.Path] = now
				}
			}
			out = append(out, rec(repeat))
		}
		s.Traces[t.Path] = t
	}
	for _, path := range slices.Sorted(maps.Keys(s.Traces)) {
		if seen[path] || (unknown != nil && unknown(path)) {
			continue
		}
		t := s.Traces[path]
		delete(s.Traces, path)
		delete(s.TraceLogged, path)
		if !exists(path) { // путь на месте, но уже не след (сессия ожила, ветка в работе) — не уборка
			out = append(out, rec(Record{Kind: KindTraceGone, Path: path, Bytes: t.Bytes, EncodedBytes: t.EncodedBytes,
				Since: t.Born, Owner: t.Owner, Why: t.Why, Trace: &t}))
		}
	}
	findings := c.Findings(now, traces)
	for i := range findings {
		g := &findings[i]
		key := KindFinding + " " + g.Class + " " + g.Owner + " " + g.Kind
		if t, ok := s.Told[key]; ok && now.Sub(t) < repeatDaily {
			continue
		}
		s.Told[key] = now
		out = append(out, rec(Record{Kind: KindFinding, Path: g.Class, Bytes: g.Bytes, EncodedBytes: g.EncodedBytes,
			Owner: g.Owner, Why: g.Why, Text: g.Text(home)}))
	}
	return out
}

func ticketWasSent(sent func(path string, born time.Time) bool, trace Trace) bool {
	return sent != nil && sent(trace.Path, trace.Born)
}

// traceLogDue — повторный след попадает в log при смене основания или раз в сутки.
func traceLogDue(last time.Time, previous, current Trace, now time.Time) bool {
	return traceReasonChanged(previous, current) || last.IsZero() || now.Sub(last) >= repeatDaily
}

// traceReasonChanged — смена сути ticketable следа: размер и время замера не создают новую строку журнала.
func traceReasonChanged(previous, current Trace) bool {
	return !previous.Born.Equal(current.Born) || previous.Class != current.Class || previous.Kind != current.Kind || previous.Producer != current.Producer ||
		previous.Branch != current.Branch || previous.Word != current.Word || previous.Note != current.Note ||
		previous.Owner != current.Owner
}

// baseline — самый ранний прошлый замер за последние сутки, а если за сутки их нет — последний: от него считается рост.
func baseline(pts []Point, now time.Time) Point {
	for _, p := range pts {
		if now.Sub(p.At) <= 24*time.Hour {
			return p
		}
	}
	return pts[len(pts)-1]
}

// NewStore — журнал сигналов по дням.
func NewStore(dir string) daily.Store[Record] {
	return daily.Store[Record]{Dir: dir, What: "записи диска", At: func(r *Record) time.Time { return r.At }}
}
