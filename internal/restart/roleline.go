package restart

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
)

// RoleWhy — {why} строки роли, первой реплики, которую cl подаёт сессии сам. Старт — «старт cl на Claude Code
// 2.1.310»; at — cl решил перезапустить сессию (подъём --resume при потерянных таймерах), это не старт cl. Сброс
// (reset) — что cl сделал и когда: строка без времени и причины выглядела сбоем (пользователь 27.10 09:39 CET, задание
// лида). Время местное, без пояса: строку читает человек в своей консоли.
func RoleWhy(reset bool, version string, at time.Time) string {
	switch {
	case reset:
		return fmt.Sprintf("cl начал новую беседу в %s вместо простаивавшей; Claude Code %s", at.Local().Format("15:04"), version)
	case !at.IsZero():
		return fmt.Sprintf("cl поднял сессию заново в %s на Claude Code %s", at.Local().Format("15:04"), version)
	}
	return "старт cl на Claude Code " + version
}

const roleWhyForms = `cl начал новую беседу в \d\d:\d\d вместо простаивавшей; Claude Code \d|cl поднял сессию заново в \d\d:\d\d на Claude Code \d|старт cl на Claude Code \d`

var (
	roleWhy = regexp.MustCompile(roleWhyForms)
	// clOnly — вся реплика — строка роли. Вопрос после скобки человек дописал сам.
	clOnly = regexp.MustCompile(`^Ты [^\n]*\((?:` + roleWhyForms + `)[^)\n]*\)[^?\n]*$`)
)

// PauseResume — первая реплика cl после перезапуска, ради которого он просил сессию о паузе. По пометке «cl: » журналы
// реплик пользователя отсеивают её: в транскрипте она не отличается от набранной человеком.
const PauseResume = "cl: Перезапуск сделан, продолжай работу с места паузы."

// pauseResumeOld — прежние виды PauseResume: остались в транскриптах.
var pauseResumeOld = []string{
	"Перезапуск сделан, продолжай работу с места паузы.",
	"Перезапуск на новую версию Claude Code сделан, продолжай работу с места паузы.",
}

// IsCLLine — реплику подал cl (строка роли или PauseResume): Claude Code пишет её в транскрипт как набранную человеком.
func IsCLLine(text string) bool {
	return roleWhy.MatchString(text) || strings.Contains(text, PauseResume) ||
		slices.ContainsFunc(pauseResumeOld, func(old string) bool { return strings.Contains(text, old) })
}

// OnlyCLLine — в реплике нет ничего, кроме строки cl. IsCLLine шире: узнаёт строку cl и внутри слов человека.
func OnlyCLLine(text string) bool {
	text = strings.TrimSpace(text)
	return text == PauseResume || slices.Contains(pauseResumeOld, text) || clOnly.MatchString(text)
}
