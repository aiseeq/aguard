package restart

import (
	"fmt"
	"strings"
	"time"
)

// Сброс беседы (/clear): журнал «сбросил бы» со сверкой исхода (задача лида 25.10 по слову пользователя 18:14 CET о
// сессии с закрытой работой и подсказкой Claude Code «/clear to save 235.7k tokens»: «ну вот в таком случае, например,
// я бы сбрасывал сессию») и вердикт cl в ответе. Сбрасывает cl: останавливает claude и поднимает новую беседу со
// строкой роли и файлом возобновления (задание Сна 26.10; ввод в сессию — через cl: пользователь 25.10 17:49 CET
// «Пускай отправляет сообщение cl, а тот уже пишет»). Беседа, брошенная надолго с большим контекстом, следующим
// запросом пишет весь контекст в кэш заново; если работа закрыта, контекст не нужен вовсе.

// ResetVerdict — сбросил бы беседу и почему нет.
type ResetVerdict struct {
	Reset   bool     `json:"reset"`
	Against []Reason `json:"against"`
	// Candidate — большой контекст и долгий простой: решение стоит записать.
	Candidate bool `json:"candidate"`
}

// decideReset — сбросить беседу: со своего порога контекста (ResetMinTokens) и того же простоя, что сжатие (After), без верхней границы
// окна — кэш новой беседе не нужен; сжатие беседы сброс не держит; сессия свободна, ничего не идёт, таймеров нет
// (включая сведения chooks, если таймер уже отсутствует в транскрипте), человек не печатает, аргументы запуска восстановимы (p.argsProblem: cl поднимает новую
// беседу с ними). Дерево git проверяет Judge последним: git — только когда остальное за. Где сброс можно, он вместо
// сжатия (Judge.Compact): пользователь 27.10 10:48 CET «мы должны использовать сброс везде где можем. Компакт это
// компромисс», вариант 3 лида — 11:12 CET «Да, давай 3»; подсказка Claude Code «/clear to save» больше не решает.
func decideReset(f facts, c *CompactConfig, p allowance, now time.Time) ResetVerdict {
	var v ResetVerdict
	v.Against, v.Candidate = idleChecks(f, c, p, idleWindow{c.ResetMinTokens, c.After.D(), 0, "сброс", true}, now)
	// Без набора /clear сброс выполняется перезапуском процесса. HookTasks всё равно держит его: новая беседа
	// не возобновит фоновую задачу из последнего снимка chooks. Для typedClear и для paused (любой набор) это уже
	// проверено в hookChecks — без второй причины, иначе ResetKey и счёт отказов в отчёте сжатия двоятся.
	if f.HookTasks && !p.typed && f.HookState != "paused" {
		v.Against = append(v.Against, Reason{Code: "hook-tasks", Text: "chooks: в .tasks есть фоновые задачи"})
	}
	if len(f.Transcript.Crons) > 0 {
		v.Against = append(v.Against, Reason{Code: "crons", Text: "таймеры CronCreate держат сброс: " + cronList(f.Transcript.Crons)})
	}
	if f.HookTimers {
		v.Against = append(v.Against, Reason{Code: "hook-timers", Text: "таймеры или расписания chooks держат сброс"})
	}
	v.Reset = len(v.Against) == 0
	return v
}

// Key — решение без чисел: cl пишет строку журнала, только когда оно меняется.
func (v ResetVerdict) Key() string {
	return verdictKey(v.Reset, v.Against)
}

// treeCheck — довод против сброса по git-дереву папки сессии: незакоммиченное — работа не закрыта.
func treeCheck(v *ResetVerdict, tree func(string) ([]string, error), dir string) {
	dirty, err := tree(dir)
	switch {
	case err != nil:
		v.Against = append(v.Against, Reason{Code: "tree", Text: err.Error()})
	case len(dirty) > 0:
		shown := dirty[:min(len(dirty), 3)]
		v.Against = append(v.Against, Reason{Code: "tree", Text: fmt.Sprintf("в %s незакоммиченное (%d): %s", dir, len(dirty), strings.Join(shown, "; "))})
	}
	v.Reset = len(v.Against) == 0
}
