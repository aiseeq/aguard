// Package remotebroken — события graft, когда путь на PC сломан и задача выполнена на ноуте.
package remotebroken

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/aiseeq/aguard/internal/bgtask"
	"github.com/aiseeq/aguard/internal/policy"
	"github.com/aiseeq/akit/v2/atomicfile"
	"github.com/aiseeq/akit/v2/grown"
)

const (
	ModeOff   = bgtask.ModeOff
	ModeLog   = bgtask.ModeLog
	ModeAlert = bgtask.ModeAlert
)

// Config — раздел [remote] конфига aguard.
type Config struct {
	Mode     string          `toml:"mode"`
	Interval policy.Duration `toml:"interval"`
	Repeat   policy.Duration `toml:"repeat"`
	File     string          `toml:"file"`
	Lead     string          `toml:"-"`
	SendAuth bool            `toml:"-"`
}

// Default — события graft проверяются раз в минуту; письмо повторяется не чаще часа.
func Default(home string) Config {
	return Config{Mode: ModeAlert, Interval: policy.Duration(time.Minute), Repeat: policy.Duration(time.Hour),
		File: filepath.Join(home, ".cache", "graft", "remote-broken.jsonl")}
}

// Validate проверяет и раскрывает путь журнала.
func (c *Config) Validate(home string) error {
	if c.Mode != ModeOff && c.Mode != ModeLog && c.Mode != ModeAlert {
		return fmt.Errorf("remote.mode = %q: off, log или alert", c.Mode)
	}
	if c.Interval.D() < 10*time.Second || c.Repeat.D() < c.Interval.D() {
		return errors.New("remote.interval >= 10s, remote.repeat >= remote.interval")
	}
	c.File = policy.ExpandHome(c.File, home)
	if c.File == "" {
		return errors.New("remote.file пуст")
	}
	return nil
}

// Event — одна строка remote-broken.jsonl от graft.
type Event struct {
	At        time.Time `json:"at"`
	Project   string    `json:"project"`
	Task      string    `json:"task"`
	Host      string    `json:"host"`
	Reason    string    `json:"reason"`
	PID       int       `json:"pid"`
	PPID      int       `json:"ppid"`
	CWD       string    `json:"cwd"`
	ClaudePID string    `json:"claude_pid"`
	Worker    string    `json:"worker"`
}

// Parse разбирает запись журнала.
func Parse(line []byte) (Event, error) {
	var e Event
	if err := json.Unmarshal(line, &e); err != nil {
		return e, fmt.Errorf("JSON события: %w", err)
	}
	if e.At.IsZero() || e.Project == "" || e.Task == "" || e.Host == "" {
		return e, errors.New("обязательные поля at, project, task, host не заданы")
	}
	return e, nil
}

// Notice — письмо владельцу или сводка лиду.
type Notice struct {
	To, Key, Message string
	Count            int
	Summary          bool
}
type sent struct {
	At        time.Time `json:"at"`
	PendingAt time.Time `json:"pending_at,omitzero"`
	Pending   int       `json:"pending,omitempty"`
	Event     Event     `json:"event"`
}
type summary struct {
	At time.Time `json:"at"` // когда ушла сводка этого окна; ноль — ещё не уходила
	// Last — последнее событие по машине, переживает смену окна: тишина от него не короче repeat — новая поломка,
	// о ней лиду письмо first.
	Last    time.Time       `json:"last,omitzero"`
	Owners  map[string]bool `json:"owners"`
	First   time.Time       `json:"first"`
	Reason  string          `json:"reason,omitempty"`
	Reasons []string        `json:"reasons,omitempty"`
}

// State — смещение журнала и отметки писем.
type State struct {
	Offset    int64              `json:"offset"`
	Seeded    bool               `json:"seeded"`
	Mark      *grown.Mark        `json:"mark,omitempty"` // в записях прежних версий метки нет
	Sent      map[string]sent    `json:"sent,omitempty"`
	Summaries map[string]summary `json:"summaries,omitempty"`
}

func LoadState(path string) (State, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return State{}, nil
	}
	if err != nil {
		return State{}, fmt.Errorf("состояние remote: %w", err)
	}
	var s State
	if err := json.Unmarshal(b, &s); err != nil {
		return s, fmt.Errorf("состояние remote %s: %w", path, err)
	}
	s.dropExpected()
	return s, nil
}

// dropExpected снимает из отметок события, которые прежняя версия считала поломкой, а нынешняя — штатными
// (код queue_timeout до 718d34e2): иначе окно повтора глушит письмо о настоящей поломке того же проекта, а сводка
// лиду собирает причины штатной очереди. Из сводки снимаем только штатные причины (и из старого одиночного поля
// Reason); сводку из одних штатных причин — целиком. Смешанная сводка сохраняет окно настоящей поломки (At, Last,
// владельцев): владельцев по причинам она не делит, и мастер одной лишь очереди остаётся в ней до конца окна —
// это дешевле лишнего письма first и повтора или пропуска сводки (ревью 1214-2048, раунд 2). Смещение журнала не
// трогаем — старые события заново не читаются.
func (s *State) dropExpected() {
	for key := range s.Sent {
		if Expected(s.Sent[key].Event) {
			delete(s.Sent, key)
		}
	}
	expected := func(r string) bool { return Expected(Event{Reason: r}) }
	for host := range s.Summaries {
		x := s.Summaries[host]
		if x.Reason != "" && len(x.Reasons) == 0 { // формат до списка причин
			x.Reasons = []string{x.Reason}
		}
		x.Reason = ""
		if !slices.ContainsFunc(x.Reasons, expected) {
			continue
		}
		x.Reasons = slices.DeleteFunc(x.Reasons, expected)
		if len(x.Reasons) == 0 {
			delete(s.Summaries, host)
			continue
		}
		s.Summaries[host] = x
	}
}

func (s *State) Save(path string) error {
	b, err := json.Marshal(s)
	if err != nil {
		return fmt.Errorf("сериализация состояния remote: %w", err)
	}
	if err := atomicfile.Write(path, b, 0o600); err != nil {
		return fmt.Errorf("состояние remote: %w", err)
	}
	return nil
}

// ReadNew читает только новые байты. Состояние без засечки сначала засевается концом файла.
func ReadNew(path string, s *State, warn func(error)) ([]Event, error) {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		if !s.Seeded {
			s.Seeded = true
			s.Offset = 0
		}
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("открытие журнала graft: %w", err)
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("размер журнала graft: %w", err)
	}
	if !s.Seeded {
		s.Offset, s.Seeded = st.Size(), true
		return nil, s.mark(f)
	}
	mark := grown.Mark{End: s.Offset} // запись прежней версии — без отпечатка
	if s.Mark != nil {
		mark = *s.Mark
	}
	state, err := mark.Check(f)
	if err != nil {
		return nil, fmt.Errorf("проверка журнала graft: %w", err)
	}
	if state == grown.Rewritten || state == grown.Another {
		s.Offset = 0
	}
	if _, err := f.Seek(s.Offset, io.SeekStart); err != nil {
		return nil, fmt.Errorf("смещение журнала graft: %w", err)
	}
	r := bufio.NewReader(f)
	var out []Event
	for {
		line, e := r.ReadBytes('\n')
		if e == io.EOF && len(line) > 0 { // graft дописывает строку прямо сейчас — дочитать в следующий проход
			break
		}
		if len(line) > 0 {
			s.Offset += int64(len(line))
			if v, pe := Parse(line); pe != nil {
				if warn != nil {
					warn(fmt.Errorf("строка remote-broken: %w", pe))
				}
			} else {
				out = append(out, v)
			}
		}
		if e == io.EOF {
			break
		}
		if e != nil {
			return out, e
		}
	}
	return out, s.mark(f)
}

func (s *State) mark(f *os.File) error {
	mark, err := grown.Of(f, s.Offset)
	if err != nil {
		return fmt.Errorf("метка журнала graft: %w", err)
	}
	s.Mark = &mark
	return nil
}

// Owner возвращает мастера по worker, затем по сессии Claude Code.
func Owner(e Event, worker func(string) (string, error), session func(int) (string, error), lead string) (string, error) {
	if e.Worker != "" && worker != nil {
		name, err := worker(e.Worker)
		if err != nil {
			return lead, err
		}
		if name != "" {
			return name, nil
		}
	}
	if e.ClaudePID != "" && session != nil {
		pid, err := strconv.Atoi(e.ClaudePID)
		if err != nil {
			return lead, fmt.Errorf("claude_pid %q: %w", e.ClaudePID, err)
		}
		name, err := session(pid)
		if err != nil {
			return lead, err
		}
		if name != "" {
			return name, nil
		}
	}
	return lead, nil
}

// expectedReasons — штатные переходы на ноут при исправном PC: очередь, go.work вне дерева и занятый замок.
// Поломка — связь, запуск, отправка дерева, уборка, карантин, сбой самой задачи. Сверяем начало причины,
// чтобы совпавшая подстрока в тексте карантина или задачи не скрывала поломку.
var expectedReasons = []string{
	"run exited 125: pc: не впущен очередью graft ",
	"run exited 125: worker: очередь PC дольше ",
}

var queueReasons = expectedReasons[:2]

// queueTimeoutCode — код статуса worker (llmark cmd/worker/pc.go, pcStatusFromResponse), который graft с {status}
// пишет в журнал вместо текста: очередь PC не впустила задачу за срок. Прочие коды: ok — не отказ; cleanup, usage,
// worker, transfer, connect, control — поломка; tree смешивает go.work вне дерева (штатно) с ошибкой пути и брокером без
// WORKER_PC_TREES (поломка). graft с 2.169.0 пишет «tree (текст отказа)», и штатный отказ узнаётся по тексту; голое tree
// из старых версий считаем поломкой.
const queueTimeoutCode = "queue_timeout"

// queueCancelledCode — тот же статус worker при {control} в remote_heavy (graft remote-heavy-requeue): задача
// ждала в очередях ноута и PC сразу, ноут впустил раньше, и graft отменил попытку на PC. Штатная гонка очередей.
// Сбой канала управления (EOF, READY не отправлен, плохой ответ, таймаут READY) worker с 5c5c09c (16.12) пишет
// кодом control — он не в queueCode и считается поломкой; cancelled — только намеренный CANCEL.
const queueCancelledCode = "cancelled"

// queueCode — код статуса worker о занятой очереди PC.
func queueCode(reason string) bool {
	return reason == queueTimeoutCode || reason == queueCancelledCode
}

// goWorkOutside — конец отказа worker: проекту с go.work вне дерева путь на PC закрыт, сам путь исправен.
const goWorkOutside = " вне дерева: на PC не переносится"

const treeLockPrefix = "run exited 125: pc: замок дерева "

// upDisabledReason — причина graft, когда проверка remote_heavy.up — сама команда `false` (graft remoteUp: «<up>:
// <ошибка>» без вывода): PC снят из работы конфигом намеренно (перенос, ремонт), это не поломка. Настоящая проверка
// (ssh … true) даёт другой текст — вывод ssh или «ssh …: exit status 255».
const upDisabledReason = "false: exit status 1"

// Expected — штатный отказ переноса на PC, а не поломка удалённого пути.
func Expected(e Event) bool {
	if queueCode(e.Reason) || e.Reason == upDisabledReason {
		return true
	}
	for _, r := range expectedReasons {
		if strings.HasPrefix(e.Reason, r) {
			return true
		}
	}
	if after, ok := strings.CutPrefix(e.Reason, treeLockPrefix); ok {
		tree, timeout, ok := strings.Cut(after, " не освободился за ")
		if ok && strings.TrimSpace(tree) != "" && strings.TrimSpace(timeout) != "" {
			return true
		}
	}
	if strings.HasPrefix(e.Reason, "tree (go.work ") {
		return strings.HasSuffix(e.Reason, goWorkOutside+")")
	}
	return strings.HasPrefix(e.Reason, "run exited 125: worker: go.work ") && strings.Contains(e.Reason, goWorkOutside)
}

// Queued — событие о занятой очереди PC.
func Queued(e Event) bool {
	if queueCode(e.Reason) {
		return true
	}
	for _, r := range queueReasons {
		if strings.HasPrefix(e.Reason, r) {
			return true
		}
	}
	return false
}

// SplitExpected делит события на поломки и штатные отказы переноса, порядок сохраняется.
func SplitExpected(events []Event) (broken, expected []Event) {
	for i := range events {
		if Expected(events[i]) {
			expected = append(expected, events[i])
		} else {
			broken = append(broken, events[i])
		}
	}
	return broken, expected
}

// Message — письмо об одном событии в одну строку, время местное.
func Message(e Event) string {
	return fmt.Sprintf("graft-задача %s в %s на %s не дошла (%s): %s; выполнена на ноуте.", e.Task, e.Project, e.Host,
		e.At.Local().Format("15:04"), e.Reason)
}

// Apply учитывает события, отдаёт due письма владельцам и сводки лиду.
func (s *State) Apply(events []Event, owners []string, lead string, now time.Time, repeat time.Duration) []Notice {
	if s.Sent == nil {
		s.Sent = map[string]sent{}
	}
	if s.Summaries == nil {
		s.Summaries = map[string]summary{}
	}
	var out []Notice
	byHost := map[string]bool{}
	newOwner := map[string]bool{}
	for i := range events {
		e := events[i]
		owner := owners[i]
		out = append(out, s.applyEvent(e, owner, lead, now, repeat, newOwner)...)
		byHost[e.Host] = true
	}
	for _, host := range slices.Sorted(maps.Keys(byHost)) {
		if n, ok := s.applySummary(host, newOwner[host], lead, now); ok {
			out = append(out, n)
		}
	}
	return out
}

func (s *State) applyEvent(e Event, owner, lead string, now time.Time, repeat time.Duration, newOwner map[string]bool) []Notice {
	var out []Notice
	key := e.Project + "\x00" + e.Host
	v := s.Sent[key]
	if !v.At.IsZero() && now.Sub(v.At) < repeat {
		if v.Pending == 0 {
			v.PendingAt = e.At
		}
		v.Pending++
		s.Sent[key] = v
	} else {
		msg := Message(e)
		if v.Pending > 0 {
			msg += fmt.Sprintf(" До этого ещё %d раз с %s.", v.Pending, v.PendingAt.Local().Format("15:04"))
		}
		out = append(out, Notice{To: owner, Key: key, Message: msg, Count: v.Pending + 1})
		s.Sent[key] = sent{At: now, Event: e}
	}

	// Окно сводки начинается с первого события и после сводки — с её времени.
	x := s.Summaries[e.Host]
	last := x.Last
	if x.Owners == nil || (x.At.IsZero() && e.At.Sub(x.First) >= repeat) || (!x.At.IsZero() && now.Sub(x.At) >= repeat) {
		x = summary{Owners: map[string]bool{}, First: e.At}
	}
	addSummaryReason(&x, e.Reason)
	if !x.Owners[owner] {
		newOwner[e.Host] = true
	}
	x.Owners[owner] = true
	if (last.IsZero() || e.At.Sub(last) >= repeat) && owner != lead {
		out = append(out, Notice{To: lead, Key: "first:" + e.Host, Message: Message(e), Count: 1})
	}
	x.Last = last
	if e.At.After(last) {
		x.Last = e.At
	}
	s.Summaries[e.Host] = x
	return out
}

func addSummaryReason(x *summary, reason string) {
	if x.Reason != "" { // миграция состояния, записанного до списка причин
		if len(x.Reasons) == 0 {
			x.Reasons = []string{x.Reason} // прежняя версия хранила одну причину; «; » бывает внутри текста ssh
		}
		x.Reason = ""
	}
	if slices.Contains(x.Reasons, reason) {
		return
	}
	x.Reasons = append(x.Reasons, reason)
}

func (s *State) applySummary(host string, newOwner bool, lead string, now time.Time) (Notice, bool) {
	x := s.Summaries[host]
	if len(x.Owners) < 2 || !newOwner || !x.At.IsZero() { // один мастер, повтор владельца или сводка этого окна уже ушла
		return Notice{}, false
	}
	reasonLabel := "причины"
	if len(x.Reasons) == 1 {
		reasonLabel = "причина"
	}
	shown := x.Reasons
	msgReasons := strings.Join(shown[:min(len(shown), 5)], "; ")
	if len(shown) > 5 {
		msgReasons += fmt.Sprintf("; ещё %d", len(shown)-5)
	}
	msg := fmt.Sprintf("%s: путь сломан у %d мастеров (%s), первая в %s, %s %s", strings.ToUpper(host), len(x.Owners), joinNames(slices.Sorted(maps.Keys(x.Owners))), x.First.Local().Format("15:04"), reasonLabel, msgReasons)
	x.At = now
	s.Summaries[host] = x
	return Notice{To: lead, Key: "summary:" + host, Message: msg, Count: len(x.Owners), Summary: true}, true
}

func joinNames(names []string) string {
	if len(names) < 2 {
		if len(names) == 1 {
			return names[0]
		}
		return ""
	}
	var r strings.Builder
	r.WriteString(names[0])
	for _, n := range names[1:] {
		r.WriteString(", " + n)
	}
	return r.String()
}
