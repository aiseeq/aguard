package policy

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
)

// HumanBytes — «1.2 ГБ», «350 МБ», «12 КБ», «-58 МБ» (двоичные единицы, точка в дробях).
func HumanBytes(b int64) string {
	if b < 0 && b > math.MinInt64 {
		return "-" + HumanBytes(-b)
	}
	units := []string{"Б", "КБ", "МБ", "ГБ", "ТБ"}
	f := float64(b)
	i := 0
	for f >= 1024 && i < len(units)-1 {
		f /= 1024
		i++
	}
	switch {
	case i == 0:
		return strconv.FormatInt(b, 10) + " Б"
	case f < 10:
		return strconv.FormatFloat(f, 'f', 1, 64) + " " + units[i]
	}
	return strconv.FormatFloat(f, 'f', 0, 64) + " " + units[i]
}

// HumanAge — «40 с», «25 мин», «3 ч 10 мин», «2 д 4 ч».
func HumanAge(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	s := int64(d.Seconds())
	switch {
	case s < 60:
		return fmt.Sprintf("%d с", s)
	case s < 3600:
		return fmt.Sprintf("%d мин", s/60)
	case s < 86400:
		if m := s % 3600 / 60; m != 0 {
			return fmt.Sprintf("%d ч %d мин", s/3600, m)
		}
		return fmt.Sprintf("%d ч", s/3600)
	}
	if h := s % 86400 / 3600; h != 0 {
		return fmt.Sprintf("%d д %d ч", s/86400, h)
	}
	return fmt.Sprintf("%d д", s/86400)
}

// FormatGBMin — мера «ГБ × минуты» с точкой.
func FormatGBMin(v float64) string {
	if v < 10 {
		return strconv.FormatFloat(v, 'f', 1, 64)
	}
	return strconv.FormatFloat(v, 'f', 0, 64)
}

// TestMark — первая строка тестовой сводки.
const TestMark = "тест aguard, отвечать не нужно."

func sectionTitle(l *Line) string {
	if title := remoteTitle(l); title != "" {
		return title
	}
	name := l.CreatorName
	if name == "" {
		name = "без имени"
	}
	switch l.Rel {
	case RelOwn:
		return "Ваши записи:"
	case RelFighter:
		return "Записи ваших бойцов:"
	case RelDeadOwner:
		if l.Item.Busy {
			return "Записи завершившейся сессии " + name + ":"
		}
		return "Записи завершившейся сессии " + name + " (вы следующая ступень, уберите за неё):"
	case RelIgnored:
		return fmt.Sprintf("Записи сессии %s, не убранные за %d сводки (напомните ей или уберите сами):", name, l.Sent)
	case RelWorkerLive:
		return "Идущие задания worker:"
	case RelNonAgent:
		return "Записи не агентов (процессы пользователя вне сессий Claude):"
	case RelOtherUID:
		return "Записи других учёток (root, службы):"
	}
	return "Записи без известного создателя (появились до запуска сторожа):"
}

// remoteTitle — заголовок записей чужой машины там, где слова о «сессии» и «бойцах» неверны: на PC запись оставляет
// задача, запущенная отсюда. Пусто — годится общий.
func remoteTitle(l *Line) string {
	if l.Item.Host == "" {
		return ""
	}
	switch l.Rel {
	case RelOwn, RelFighter:
		return "Записи ваших задач на " + l.Item.Host + ":"
	case RelNonAgent:
		return "Записи на " + l.Item.Host + ", чью задачу определить не удалось:"
	}
	return ""
}

// Message собирает текст сводки. test — пометка тестовой отправки.
func (c *Config) Message(s *Summary, now time.Time, test bool) string {
	var b strings.Builder
	if test {
		b.WriteString(TestMark + "\n\n")
	}
	onlyLiveJobs, onlyBusy := messageKinds(s)
	host := s.host()
	if host != "" {
		fmt.Fprintf(&b, "aguard: временные записи на %s; пути ниже — на той машине, /tmp там тоже в оперативке.\n", host)
	} else {
		writeMessageIntro(&b, s, onlyLiveJobs, onlyBusy)
	}
	listed := writeMessageLines(&b, c, s, now)
	if rest := len(s.Lines) - listed + s.Unlisted; rest > 0 {
		fmt.Fprintf(&b, "\nИ ещё записей: %d (меньше по мере).\n", rest)
	}
	writeMessageThreshold(&b, c, s)
	if !onlyLiveJobs {
		fmt.Fprintf(&b, " Сводка раз в %s; не убранное за %d сводки уходит выше: сессия-создатель, админ пространства, %s.",
			HumanAge(c.Interval.D()), c.Escalation.After, c.Lead)
	}
	return b.String()
}

// host — чужая машина, о которой сводка: записи разных машин в одну сводку не попадают.
func (s *Summary) host() string {
	if len(s.Lines) == 0 {
		return ""
	}
	return s.Lines[0].Item.Host
}

func messageKinds(s *Summary) (onlyLiveJobs, onlyBusy bool) {
	onlyLiveJobs, onlyBusy = len(s.Lines) > 0, len(s.Lines) > 0
	for i := range s.Lines {
		onlyLiveJobs = onlyLiveJobs && s.Lines[i].Rel == RelWorkerLive
		onlyBusy = onlyBusy && s.Lines[i].Item.Busy
	}
	return onlyLiveJobs, onlyBusy
}

func writeMessageIntro(b *strings.Builder, s *Summary, onlyLiveJobs, onlyBusy bool) {
	if onlyLiveJobs {
		b.WriteString("aguard: временные папки заданий worker.\n")
		return
	}
	if onlyBusy {
		b.WriteString("aguard: занятые временные записи; дождитесь завершения использующих их процессов.\n")
		return
	}
	allDisk, anyDisk := len(s.Lines) > 0, false
	for i := range s.Lines {
		allDisk = allDisk && s.Lines[i].Item.DiskBacked
		anyDisk = anyDisk || s.Lines[i].Item.DiskBacked
	}
	switch {
	case allDisk:
		b.WriteString("aguard: сводка по старым временным записям на диске /var/tmp.\n")
	case anyDisk:
		b.WriteString("aguard: сводка по временным записям: /tmp — tmpfs (оперативка), /var/tmp — диск.\n")
	default:
		b.WriteString("aguard: сводка по временным записям. /tmp и /tmp/claude-tmp — tmpfs, то есть оперативка; " +
			"записи ниже держат её дольше порога. Ненужное удалите, нужное перенесите на диск в scratchpad сессии.\n")
	}
}

func writeMessageLines(b *strings.Builder, c *Config, s *Summary, now time.Time) int {
	listed := 0
	section := ""
	for i := range s.Lines {
		l := &s.Lines[i]
		if listed >= c.Policy.MaxListed {
			break
		}
		if t := sectionTitle(l); t != section {
			section = t
			b.WriteString("\n" + t + "\n")
		}
		listed++
		e := &l.Item.Entry
		if l.Rel == RelWorkerLive {
			fmt.Fprintf(b, "%d. задание %s идёт, папку уберёт worker — %s, %s, возраст %s",
				listed, l.WorkerJobID, e.Path, HumanBytes(e.Bytes), HumanAge(now.Sub(e.Born)))
			if l.PreviousBytes > 0 {
				fmt.Fprintf(b, ", при прошлом письме %s", HumanBytes(l.PreviousBytes))
			}
			b.WriteString("\n")
			continue
		}
		if l.Item.DiskBacked {
			age := now.Sub(l.Item.DiskLastModified)
			fmt.Fprintf(b, "%d. %s — запись не менялась %s, занимает %s на диске; создал: %s",
				listed, e.Path, HumanAge(age), HumanBytes(e.Bytes), CreatorText(e.Owner))
			if l.Item.UnknownHolders > 0 {
				fmt.Fprintf(b, "; держатели проверены не все (%d процессов недоступны)", l.Item.UnknownHolders)
			}
			b.WriteByte('\n')
			b.WriteString("   действие: " + action(l) + "\n")
			continue
		}
		fmt.Fprintf(b, "%d. %s — %s", listed, e.Path, HumanBytes(e.Bytes))
		if e.Dir {
			fmt.Fprintf(b, ", файлов %d", e.Files)
		}
		fmt.Fprintf(b, ", возраст %s, мера %s ГБ·мин; создал: %s", HumanAge(now.Sub(e.Born)),
			FormatGBMin(l.Item.GBMin(now)), CreatorText(l.Item.Entry.Owner))
		if l.Item.ThresholdKnown {
			fmt.Fprintf(b, "; у владельца %s ГБ·мин при пороге %s ГБ·мин",
				FormatGBMin(l.Item.OwnerGBMin), FormatGBMin(l.Item.OwnerThresholdGBM))
		}
		if l.Item.Busy {
			b.WriteString("; занята: " + l.Item.BusyCommand)
			if l.Item.BusyPid != 0 {
				fmt.Fprintf(b, " (pid %d)", l.Item.BusyPid)
			}
		}
		if l.Item.Fighter != "" {
			b.WriteString(", боец " + l.Item.Fighter)
		}
		b.WriteString("\n   действие: " + action(l) + "\n")
	}
	return listed
}

func writeMessageThreshold(b *strings.Builder, c *Config, s *Summary) {
	allDisk := len(s.Lines) > 0
	for i := range s.Lines {
		allDisk = allDisk && s.Lines[i].Item.DiskBacked
	}
	if allDisk {
		return
	}
	budget := FormatGBMin(c.Policy.BudgetGBM)
	if s.Pressure {
		fmt.Fprintf(b, "\nПорог %s ГБ·мин на владельца сейчас ужесточён до ×%s: память под давлением.",
			budget, strconv.FormatFloat(s.Factor, 'f', -1, 64))
		return
	}
	minutes := func(gb float64) string {
		return HumanAge(time.Duration(c.Policy.BudgetGBM / gb * float64(time.Minute)))
	}
	fmt.Fprintf(b, "\nПорог %s ГБ·мин на владельца (1 ГБ на %s ≈ 100 МБ на %s ≈ 10 МБ на %s).",
		budget, minutes(1), minutes(100.0/1024), minutes(10.0/1024))
}

func action(l *Line) string {
	p := l.Item.Entry.Path
	q := ShellQuote(p)
	if l.Item.Busy {
		return "не удалять, пока занята"
	}
	if err := l.Item.OwnerUnverified; err != nil {
		return fmt.Sprintf("владелец graft merge не проверен (%v): убедиться, что graft merge в ней не идёт, потом убрать", err)
	}
	if host := l.Item.Host; host != "" {
		rm := "rm -rf " + q
		if l.Rel == RelOtherUID {
			rm = "sudo " + rm
		}
		text := "проверить, нужна ли; если нет — ssh " + host + " " + ShellQuote(rm)
		if !l.Item.DiskBacked {
			text += " ; нужную перенести из /tmp на диск той машины"
		}
		return text
	}
	switch l.Rel {
	case RelOtherUID:
		return "проверить, нужна ли; если нет — sudo rm -rf " + q
	case RelNonAgent, RelNoCreator:
		return "проверить, нужна ли; если нет — rm -rf " + q
	}
	return "rm -rf " + q + " , если не нужна; нужную — mv " + q + " в scratchpad на диске"
}

// ShellQuote — s одним словом для оболочки.
func ShellQuote(s string) string {
	if s != "" && strings.IndexFunc(s, func(r rune) bool {
		return !(r == '/' || r == '.' || r == '-' || r == '_' || r == '+' || r == ':' || r == ',' ||
			(r >= '0' && r <= '9') || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z'))
	}) < 0 {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
