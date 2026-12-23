package selinux

import (
	"fmt"
	"strings"
	"time"
	"unicode/utf8"
)

// Letter — данные письма об одной серии.
type Letter struct {
	First   Denial
	Count   int
	Last    time.Time
	Origin  Origin
	Owner   string // хозяин словами; пусто — не найден
	Hint    string // чей файл назван в отказе
	Command string // командная строка без секретов
	Report  *Report
	Tries   int    // попыток остановки
	PIDs    []int  // процессы программы без хозяина
	Session bool   // хозяин — сессия, команду мог запустить её суб-агент
	Job     string // задание бойца
	Fighter string // что сделано с бойцом целиком
	NoStop  bool   // режим alert: остановка выключена настройкой
}

const letterField = 200

func cut(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) <= letterField {
		return s
	}
	end := letterField
	for end > 0 && !utf8.RuneStart(s[end]) {
		end--
	}
	return s[:end] + "…"
}

// Message — текст письма.
func Message(l Letter) string {
	var b strings.Builder
	l.writeDenial(&b)
	l.writeOwner(&b)
	stopped := l.writeOutcome(&b)
	told := l.Report != nil && l.Report.Told
	if told {
		b.WriteString(" Агенту причина дописана в вывод команды.")
	}
	if l.Fighter != "" {
		fmt.Fprintf(&b, " Боец %s: %s.", l.Job, l.Fighter)
	}
	l.writeAdvice(&b, stopped, told)
	b.WriteString(" Алерты, setroubleshoot и правила SELinux не трогайте. ")
	if l.Origin.Unknown {
		b.WriteString("Об отказах других процессов этой программы придёт ещё письмо: чьи они, тоже может быть неизвестно.")
	} else {
		b.WriteString("Повторы этой серии писем не добавят.")
	}
	return b.String()
}

func (l *Letter) writeDenial(b *strings.Builder) {
	d := l.First
	fmt.Fprintf(b, "aguard: авария — SELinux отказал программе %s (pid %d): действие %s, цель %q (%s", cut(d.Comm), d.PID, d.Action, cut(d.Target), d.Class)
	if d.Dev != "" {
		fmt.Fprintf(b, ", dev %s", d.Dev)
	}
	fmt.Fprintf(b, "), метки %s → %s. Отказов к этому письму: %d, с %s по %s.", d.SContext, d.TContext, l.Count, d.At.Local().Format("15:04:05"), l.Last.Local().Format("15:04:05"))
}

func (l *Letter) writeOwner(b *strings.Builder) {
	if l.Owner != "" {
		fmt.Fprintf(b, " Хозяин: %s.", l.Owner)
	} else {
		b.WriteString(" Хозяин не найден.")
		if len(l.PIDs) > 1 {
			list := make([]Process, len(l.PIDs))
			for i, pid := range l.PIDs {
				list[i].PID = pid
			}
			fmt.Fprintf(b, " Процессов этой программы с отказами: %d (pid %s).", len(l.PIDs), pids(list))
		}
	}
	if l.Hint != "" {
		fmt.Fprintf(b, " Цель отказа — %s.", l.Hint)
	}
}

// writeOutcome — что сделано с командой; stopped — она остановлена, хотя бы частью.
func (l *Letter) writeOutcome(b *strings.Builder) (stopped bool) {
	command := ""
	if l.Command != "" {
		command = fmt.Sprintf(" «%s»", cut(l.Command))
	}
	switch r := l.Report; {
	case r != nil && r.Refused():
		fmt.Fprintf(b, " Ничего не остановлено: %v. Команда%s работает — остановите её сами.", r.Err, command)
	case r != nil && len(r.Left) > 0:
		stopped = true
		fmt.Fprintf(b, " Команда%s остановлена не полностью: завершено процессов %d, живы pid %s.", command, r.Stopped, pids(r.Left))
		if r.Err != nil {
			fmt.Fprintf(b, " Ошибка: %v.", r.Err)
		}
		if l.Tries > 1 {
			fmt.Fprintf(b, " Отказы продолжались, попыток остановки %d, больше их не будет: завершите эти процессы сами.", l.Tries)
		}
	case r != nil && r.Stopped == 0:
		fmt.Fprintf(b, " Команда%s до остановки не дожила: %v.", command, r.Err)
	case r != nil && l.Origin.Scope:
		stopped = true
		fmt.Fprintf(b, " Остановлено: команда%s, весь unit %s.", command, l.Origin.Unit)
	case r != nil:
		stopped = true
		fmt.Fprintf(b, " Остановлено: команда%s вместе с потомками, процессов %d; её код выхода — от этой остановки.", command, r.Stopped)
	case l.NoStop && l.Origin.Command != nil:
		fmt.Fprintf(b, " Ничего не остановлено: остановка выключена настройкой [selinux] mode. Команда%s работает — остановите её сами.", command)
	default:
		fmt.Fprintf(b, " Ничего не остановлено: %s.", l.Origin.Why)
		if l.Origin.Ended != nil && command != "" {
			fmt.Fprintf(b, " Команда —%s.", command)
		}
	}
	return stopped
}

func (l *Letter) writeAdvice(b *strings.Builder, stopped, told bool) {
	b.WriteString(" Что сделать: ")
	switch {
	case l.Job != "" && l.Fighter != "":
		b.WriteString("разберите, что именно запускал боец, до нового запуска задания.")
	case l.Job != "" && stopped && told:
		b.WriteString("боец жив; проверьте, что он не повторяет команду: повтор снимет его целиком.")
	case l.Job != "" && stopped:
		b.WriteString("боец жив, но причины не знает: проверьте, что он не повторяет команду; повтор снимет его целиком.")
	case l.Job != "":
		b.WriteString("найдите, что запускал боец, и проверьте, что он этого не повторяет.")
	case l.Session && stopped:
		b.WriteString("не повторяйте команду в прежнем виде, сначала уберите действие, на которое идёт отказ. Если её запустил суб-агент, сейчас же снимите его (TaskStop) и разберитесь.")
	case l.Session:
		b.WriteString("найдите у себя, что это запустило, и остановите; если это суб-агент, снимите его (TaskStop).")
	default:
		b.WriteString("найдите, кто это запустил, и остановите его.")
	}
}

func pids(list []Process) string {
	out := make([]string, 0, len(list))
	for _, p := range list[:min(5, len(list))] {
		out = append(out, fmt.Sprint(p.PID))
	}
	if len(list) > 5 {
		out = append(out, fmt.Sprintf("и ещё %d", len(list)-5))
	}
	return strings.Join(out, ", ")
}
