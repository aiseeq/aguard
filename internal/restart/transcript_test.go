package restart

import (
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Строки транскрипта в том виде, в каком их пишет Claude Code 2.1.309–2.1.310 (сокращённо).
const (
	tsOld = "2026-10-24T08:00:00.000Z"
	tsNew = "2026-10-24T10:00:00.000Z"
)

func use(ts, id, name, input string) string {
	return `{"type":"assistant","timestamp":"` + ts + `","message":{"content":[{"type":"tool_use","id":"` + id + `","name":"` + name + `","input":` + input + `}]}}`
}

func result(ts, id, content, toolUseResult string) string {
	return `{"type":"user","timestamp":"` + ts + `","message":{"content":[{"type":"tool_result","tool_use_id":"` + id + `","content":"` + content + `"}]},"toolUseResult":` + toolUseResult + `}`
}

// notice — уведомление о фоновой задаче: queue-operation — его поставили в очередь, user — прочитала сессия,
// attachment — прочитала посреди хода.
func notice(ts, typ, body string) string {
	text := `"<task-notification>\n` + body + `\n</task-notification>"`
	field := map[string]string{
		"queue-operation": `"operation":"enqueue","content":` + text,
		"user":            `"message":{"role":"user","content":` + text + `}`,
		"attachment":      `"attachment":{"type":"queued_command","commandMode":"task-notification","prompt":` + text + `}`,
	}[typ]
	return `{"type":"` + typ + `","timestamp":"` + ts + `",` + field + `}`
}

func scanLines(t *testing.T, since, now time.Time, lines ...string) transcriptFacts {
	t.Helper()
	s, err := scanTranscript(strings.NewReader(strings.Join(lines, "\n")+"\n"), since)
	if err != nil {
		t.Fatal(err)
	}
	return s.facts(now)
}

func TestScanTranscriptTasks(t *testing.T) {
	since, _ := time.Parse(time.RFC3339, "2026-10-24T09:00:00Z")
	now := since.Add(75 * time.Minute)
	f := scanLines(t, since, now,
		// Запуск прошлого процесса не считается: его задачи умерли с ним.
		use(tsOld, "t0", "Bash", `{"command":"sleep 1000","run_in_background":true}`),
		result(tsOld, "t0", "Command running in background with ID: bold", `{"backgroundTaskId":"bold"}`),
		// Фоновая команда, закрытая уведомлением.
		use(tsNew, "t1", "Bash", `{"command":"make","description":"сборка","run_in_background":true}`),
		result(tsNew, "t1", "Command running in background with ID: b1", `{"backgroundTaskId":"b1"}`),
		notice(tsNew, "user", `<task-id>b1</task-id>\n<status>completed</status>`),
		// Суб-агент, который ждёт свою фоновую работу: статус completed, но он не закончил.
		use(tsNew, "t2", "Agent", `{"description":"ревью"}`),
		result(tsNew, "t2", "Async agent launched", `{"isAsync":true,"agentId":"a2"}`),
		notice(tsNew, "queue-operation", `<task-id>a2</task-id>\n<status>completed</status>\n<summary>Agent \"ревью\" is waiting on its own background work</summary>`),
		// Суб-агент, вернувшийся после ожидания.
		use(tsNew, "t3", "Agent", `{"description":"поиск"}`),
		result(tsNew, "t3", "Async agent launched", `{"isAsync":true,"agentId":"a3"}`),
		notice(tsNew, "user", `<task-id>a3</task-id>\n<status>completed</status>\n<summary>Agent \"поиск\" is waiting on its own background work</summary>`),
		notice(tsNew, "user", `<task-id>a3</task-id>\n<status>completed</status>\n<summary>Agent \"поиск\" finished</summary>`),
		// Монитор: событие не закрывает, истечение закрывает; второй монитор снят TaskStop.
		use(tsNew, "t4", "Monitor", `{"description":"полосы"}`),
		result(tsNew, "t4", "Monitor started (task m4, expires in 30m)", `null`),
		notice(tsNew, "user", `<task-id>m4</task-id>\n<event>[Monitor expired after 30m with 5 events delivered.]</event>`),
		use(tsNew, "t5", "Monitor", `{"description":"логи"}`),
		result(tsNew, "t5", "Monitor started (task m5, expires in 30m)", `null`),
		notice(tsNew, "user", `<task-id>m5</task-id>\n<event>строка лога</event>`),
		use(tsNew, "t6", "Monitor", `{"description":"журнал"}`),
		result(tsNew, "t6", "Monitor started (task m6, expires in 30m)", `null`),
		use(tsNew, "t7", "TaskStop", `{"task_id":"m6"}`),
		result(tsNew, "t7", "ok", `{"message":"Successfully stopped task: m6","task_id":"m6"}`),
		// Монитор после своего срока: уведомления об истечении нет, но Claude Code его уже снял.
		use(tsNew, "t9", "Monitor", `{"description":"короткий"}`),
		result(tsNew, "t9", "Monitor started (task m9, expires in 5m unless the source ends first)", `null`),
		// Инструмент без результата: идёт или ждёт ответа человека.
		use(tsNew, "t8", "AskUserQuestion", `{}`),
		`{"type":"api-request-blob","sessionId":"x","content":"tool_use"}`,
	)
	if want := []string{"Agent «ревью» a2", "Monitor «логи» m5"}; !slices.Equal(f.Tasks, want) {
		t.Errorf("Tasks = %q, want %q", f.Tasks, want)
	}
	if want := []string{"Agent «ревью» a2"}; !slices.Equal(f.Agents, want) {
		t.Errorf("Agents = %q, want %q", f.Agents, want)
	}
	if want := []string{"AskUserQuestion t8"}; !slices.Equal(f.Pending, want) {
		t.Errorf("Pending = %q, want %q", f.Pending, want)
	}
}

// Суб-агент кончил ход, пока его фоновая работа жила, — «is waiting on its own background work»: задача открыта, пока
// не придёт «finished» (Claude Code 2.1.329 шлёт его родителю, пробы Сна 20.11 cc-subagent-monitor-silent). Транскрипт
// суб-агента не читается: его может и не быть.
func TestScanTranscriptWaitingAgent(t *testing.T) {
	since, _ := time.Parse(time.RFC3339, "2026-10-24T09:00:00Z")
	missing := filepath.Join(t.TempDir(), "a1.output")
	lines := []string{
		use(tsNew, "t1", "Agent", `{"description":"части"}`),
		result(tsNew, "t1", "Async agent launched", `{"isAsync":true,"agentId":"a1"}`),
		notice(tsNew, "queue-operation", `<task-id>a1</task-id>\n<output-file>`+missing+`</output-file>\n<status>completed</status>\n<summary>Agent \"части\" is waiting on its own background work</summary>`),
	}
	if f := scanLines(t, since, mustTime(t, tsNew).Add(2*time.Hour), lines...); !slices.Equal(f.Tasks, []string{"Agent «части» a1"}) || !slices.Equal(f.Agents, []string{"Agent «части» a1"}) {
		t.Errorf("агент ждёт свою работу, finished не было — задача открыта: Tasks %q, Agents %q", f.Tasks, f.Agents)
	}
	lines = append(lines, notice(tsNew, "queue-operation", `<task-id>a1</task-id>\n<output-file>`+missing+`</output-file>\n<status>completed</status>\n<summary>Agent \"части\" finished</summary>\n<result>Отчёт: родителю приходило «is waiting on its own background work».</result>`))
	if f := scanLines(t, since, mustTime(t, tsNew).Add(2*time.Hour), lines...); len(f.Tasks) != 0 || len(f.Agents) != 0 {
		t.Errorf("пришло finished — задача закрыта: Tasks %q, Agents %q", f.Tasks, f.Agents)
	}
}

// Ответы TaskStop — как в транскрипте случая 22.12.2026: ошибка в обёртке, toolUseResult — строка.
func TestScanTranscriptTaskStopMissingID(t *testing.T) {
	since := mustTime(t, tsNew)
	stop := func(id, answer string) []string {
		return []string{
			use(tsNew, "agent-call", "Agent", `{"description":"work"}`),
			result(tsNew, "agent-call", "Async agent launched", `{"isAsync":true,"agentId":"agent-id"}`),
			use(tsNew, "stop-call", "TaskStop", `{"task_id":"`+id+`"}`),
			result(tsNew, "stop-call", "<tool_use_error>"+answer+"</tool_use_error>", `"Error: `+answer+`"`),
		}
	}
	for name, tc := range map[string]struct {
		lines []string
		holds bool
	}{
		"неизвестна":       {stop("agent-id", "No task found with ID: agent-id"), false},
		"уже не идёт":      {stop("agent-id", "Task agent-id is not running (status: killed)"), false},
		"без TaskStop":     {stop("agent-id", "")[:2], true},
		"ответ о другой":   {stop("other-id", "No task found with ID: other-id"), true},
		"не снял по иному": {stop("agent-id", "Permission denied for agent-id"), true},
	} {
		f := scanLines(t, since, since.Add(time.Hour), tc.lines...)
		if (len(f.Tasks) != 0) != tc.holds || (len(f.Agents) != 0) != tc.holds {
			t.Errorf("%s: Tasks %q, Agents %q", name, f.Tasks, f.Agents)
		}
	}
}

// Законченного суб-агента SendMessage поднимает под тем же id: он снова держит перезапуск до своего уведомления.
func TestScanTranscriptResumedAgent(t *testing.T) {
	since := mustTime(t, tsNew)
	lines := []string{
		use(tsNew, "agent-call", "Agent", `{"description":"work"}`),
		result(tsNew, "agent-call", "Async agent launched", `{"isAsync":true,"agentId":"agent-id"}`),
		use(tsNew, "stop-call", "TaskStop", `{"task_id":"agent-id"}`),
		result(tsNew, "stop-call", "<tool_use_error>No task found with ID: agent-id</tool_use_error>", `"Error: No task found with ID: agent-id"`),
		use(tsNew, "send-call", "SendMessage", `{"to":"agent-id","summary":"ещё"}`),
		result(tsNew, "send-call", "Resuming agent", `{"success":true,"resumedAgentId":"agent-id"}`),
	}
	want := []string{"Agent «work» agent-id"}
	if f := scanLines(t, since, since.Add(time.Hour), lines...); !slices.Equal(f.Tasks, want) || !slices.Equal(f.Agents, want) {
		t.Errorf("поднятый агент: Tasks %q, Agents %q", f.Tasks, f.Agents)
	}
	// Запуск прошлого процесса в разбор не попал, подъём — попал.
	if f := scanLines(t, since, since.Add(time.Hour), lines[4:]...); !slices.Equal(f.Tasks, []string{"SendMessage «ещё» agent-id"}) {
		t.Errorf("подъём без запуска: Tasks %q", f.Tasks)
	}
	done := notice(tsNew, "queue-operation", `<task-id>agent-id</task-id><status>completed</status>`)
	if f := scanLines(t, since, since.Add(time.Hour), append(lines, done)...); len(f.Tasks) != 0 || len(f.Agents) != 0 {
		t.Errorf("поднятый и законченный: Tasks %q, Agents %q", f.Tasks, f.Agents)
	}
}

// Уведомление закрывает задачу, в какой бы записи ни пришло.
func TestScanTranscriptNoticeKinds(t *testing.T) {
	since := mustTime(t, tsNew)
	started := []string{
		use(tsNew, "t1", "Bash", `{"command":"make","description":"сборка","run_in_background":true}`),
		result(tsNew, "t1", "Command running in background with ID: b1", `{"backgroundTaskId":"b1"}`),
	}
	if f := scanLines(t, since, since.Add(time.Hour), started...); !slices.Equal(f.Tasks, []string{"Bash «сборка» b1"}) || len(f.Agents) != 0 {
		t.Fatalf("до уведомления: Tasks %q, Agents %q", f.Tasks, f.Agents)
	}
	for _, typ := range []string{"queue-operation", "user", "attachment"} {
		done := notice(tsNew, typ, `<task-id>b1</task-id>\n<status>completed</status>\n<summary>Background command \"сборка\" completed (exit code 0)</summary>`)
		if f := scanLines(t, since, since.Add(time.Hour), append(slices.Clone(started), done)...); len(f.Tasks) != 0 {
			t.Errorf("%s: Tasks %q", typ, f.Tasks)
		}
	}
}

// Транскрипт повторяет уведомление, когда его читает сессия: повтор «finished» прежнего запуска поднятого агента не
// закрывает (случай 24.12.2026).
func TestScanTranscriptNoticeRepeatedAfterResume(t *testing.T) {
	since := mustTime(t, tsNew)
	finished := `<task-id>a1</task-id>\n<status>completed</status>\n<summary>Agent \"части\" finished</summary>`
	lines := []string{
		use(tsNew, "t1", "Agent", `{"description":"части"}`),
		result(tsNew, "t1", "Async agent launched", `{"isAsync":true,"agentId":"a1"}`),
		notice(tsNew, "queue-operation", finished),
		use(tsNew, "t2", "SendMessage", `{"to":"a1","summary":"ещё"}`),
		result(tsNew, "t2", "Resuming agent", `{"success":true,"resumedAgentId":"a1"}`),
		notice(tsNew, "user", finished),
	}
	want := []string{"Agent «части» a1"}
	if f := scanLines(t, since, since.Add(time.Hour), lines...); !slices.Equal(f.Tasks, want) || !slices.Equal(f.Agents, want) {
		t.Errorf("поднятый агент идёт: Tasks %q, Agents %q", f.Tasks, f.Agents)
	}
}

// Конец команды виден и по её файлу вывода; файл не прочитать — считаем, что задача идёт.
func TestScanTranscriptTaskOutput(t *testing.T) {
	since := mustTime(t, tsNew)
	dir := t.TempDir()
	out := filepath.Join(dir, "b1.output")
	lines := []string{
		use(tsNew, "t1", "Bash", `{"command":"make","description":"сборка","run_in_background":true}`),
		result(tsNew, "t1", "Command running in background with ID: b1", `{"backgroundTaskId":"b1","backgroundOutputPath":"`+out+`"}`),
	}
	tasks := func() transcriptFacts { return scanLines(t, since, since.Add(time.Hour), lines...) }
	if f := tasks(); len(f.Tasks) != 0 {
		t.Errorf("файла вывода нет — задача кончилась: %q", f.Tasks)
	}
	write(t, out, "ok 12 tests\n")
	if f := tasks(); !slices.Equal(f.Tasks, []string{"Bash «сборка» b1"}) {
		t.Errorf("вывод без метки конца — задача идёт: %q", f.Tasks)
	}
	write(t, out, "ok 12 tests\n[exited with code 0]\n")
	if f := tasks(); len(f.Tasks) != 0 {
		t.Errorf("вывод с меткой конца: %q", f.Tasks)
	}
	out = dir // папку не прочитать как файл
	lines[1] = result(tsNew, "t1", "Command running in background with ID: b1", `{"backgroundTaskId":"b1","backgroundOutputPath":"`+out+`"}`)
	if f := tasks(); len(f.Tasks) != 1 || len(f.Agents) != 1 || !strings.Contains(f.Tasks[0], "не узнать") {
		t.Errorf("вывод не прочитать — задачи считаем идущими: Tasks %q, Agents %q", f.Tasks, f.Agents)
	}
}

func TestScanTranscriptCrons(t *testing.T) {
	since, _ := time.Parse(time.RFC3339, "2026-10-24T09:00:00Z")
	now := since.Add(2 * time.Hour)
	f := scanLines(t, since, now,
		use(tsNew, "c1", "CronCreate", `{"cron":"47 1 * * *","prompt":"Сон (скилл sleep)","recurring":true}`),
		result(tsNew, "c1", "ok", `{"id":"j1","recurring":true}`),
		use(tsNew, "c2", "CronCreate", `{"cron":"13 21 24 10 *","prompt":"замер","recurring":false}`),
		result(tsNew, "c2", "ok", `{"id":"j2","recurring":false}`),
		use(tsNew, "c3", "CronCreate", `{"cron":"5 10 24 10 *","prompt":"разовый","recurring":false}`),
		result(tsNew, "c3", "ok", `{"id":"j3","recurring":false}`),
		`{"type":"system","subtype":"scheduled_task_fire","timestamp":"`+tsNew+`","taskId":"j3"}`,
		use(tsNew, "c4", "CronCreate", `{"cron":"0 * * * *","prompt":"удалённый","recurring":true}`),
		result(tsNew, "c4", "ok", `{"id":"j4","recurring":true}`),
		use(tsNew, "c5", "CronDelete", `{"id":"j4"}`),
		result(tsNew, "c5", "ok", `{"id":"j4"}`),
		use(tsNew, "w1", "ScheduleWakeup", `{"delaySeconds":1200}`),
		result(tsNew, "w1", "ok", `null`),
	)
	ids := make([]string, 0, len(f.Crons))
	for _, c := range f.Crons {
		ids = append(ids, c.ID)
	}
	if !slices.Equal(ids, []string{"j1", "j2"}) {
		t.Errorf("Crons = %q, want j1 j2", ids)
	}
	if len(f.Wakeups) != 0 {
		t.Errorf("будильник через 20 минут после 10:00 к 11:00 сработал: %q", f.Wakeups)
	}

	// CronList — снимок списка целиком; будильник в будущем держит.
	f = scanLines(t, since, since.Add(time.Hour+5*time.Minute),
		use(tsNew, "c1", "CronCreate", `{"prompt":"Сон (скилл sleep)","recurring":true}`),
		result(tsNew, "c1", "ok", `{"id":"j1","recurring":true}`),
		use(tsNew, "l1", "CronList", `{}`),
		result(tsNew, "l1", "ok", `{"jobs":[{"id":"j9","prompt":"Дайджест (скилл digest)","recurring":true}]}`),
		use(tsNew, "w1", "ScheduleWakeup", `{"delaySeconds":1200}`),
		result(tsNew, "w1", "ok", `null`),
	)
	if len(f.Crons) != 1 || f.Crons[0].ID != "j9" {
		t.Errorf("CronList: %+v", f.Crons)
	}
	if len(f.Wakeups) != 1 {
		t.Errorf("будильник до 10:20 при now 10:05 должен держать: %q", f.Wakeups)
	}
}

func TestTranscriptCronCarry(t *testing.T) {
	since := mustTime(t, tsNew)
	f := scanLines(t, since, since.Add(time.Hour),
		`{"type":"attachment","timestamp":"`+tsNew+`","attachment":{"type":"session_cron_carry","tasks":[{"id":"A","cron":"47 1 * * *","prompt":"Сон","recurring":true}],"otherArmed":[{"id":"B","cron":"11 6 * * *","prompt":"Дайджест","recurring":true},{"id":"C","cron":"0 9 * * *","prompt":"Старый","recurring":false}]}}`,
		use(tsNew, "new", "CronCreate", `{"cron":"30 12 * * *","prompt":"Новый","recurring":true}`),
		result(tsNew, "new", "ok", `{"id":"D","recurring":true}`),
		use(tsNew, "del", "CronDelete", `{"id":"C"}`),
		result(tsNew, "del", "ok", `{"id":"C"}`),
	)
	want := map[string]struct {
		cron string
		own  bool
	}{"A": {"47 1 * * *", true}, "B": {"11 6 * * *", false}, "D": {"30 12 * * *", true}}
	checkCrons(t, f.Crons, want)

	// CronList после carry — снимок без признака «свой»: признак и cron берутся из прежних записей.
	f = scanLines(t, since, since.Add(time.Hour),
		`{"type":"attachment","timestamp":"`+tsNew+`","attachment":{"type":"session_cron_carry","tasks":[{"id":"A","cron":"47 1 * * *","prompt":"Сон","recurring":true}],"otherArmed":[{"id":"B","cron":"11 6 * * *","prompt":"Дайджест","recurring":true}]}}`,
		use(tsNew, "l1", "CronList", `{}`),
		result(tsNew, "l1", "ok", `{"jobs":[{"id":"A","prompt":"Сон","recurring":true},{"id":"B","prompt":"Дайджест","recurring":true}]}`),
	)
	checkCrons(t, f.Crons, map[string]struct {
		cron string
		own  bool
	}{"A": {"47 1 * * *", true}, "B": {"11 6 * * *", false}})
}

func TestTranscriptCronCarryBeforeSinceDelete(t *testing.T) {
	since := mustTime(t, tsNew)
	before := since.Add(-time.Minute).Format(time.RFC3339)
	carry := `{"type":"attachment","timestamp":"` + before + `","attachment":{"type":"session_cron_carry","tasks":[{"id":"X","cron":"47 1 * * *","prompt":"Сон","recurring":true}]}}`
	deleteX := []string{
		use(before, "del", "CronDelete", `{"id":"X"}`),
		result(before, "del", "ok", `{"id":"X"}`),
	}

	f := scanLines(t, since, since.Add(time.Hour), append([]string{carry}, deleteX...)...)
	if len(f.Crons) != 0 {
		t.Errorf("после старого CronDelete таймер остался: %+v", f.Crons)
	}

	f = scanLines(t, since, since.Add(time.Hour), carry)
	checkCrons(t, f.Crons, map[string]struct {
		cron string
		own  bool
	}{"X": {"47 1 * * *", true}})

	f = scanLines(t, since, since.Add(time.Hour),
		use(before, "create", "CronCreate", `{"cron":"47 1 * * *","prompt":"Сон","recurring":true}`),
		result(before, "create", "ok", `{"id":"X","recurring":true}`),
	)
	if len(f.Crons) != 0 {
		t.Errorf("CronCreate до since попал в Crons: %+v", f.Crons)
	}
}

func TestTranscriptCronDeleteBeforeCarry(t *testing.T) {
	since := mustTime(t, tsNew)
	before := since.Add(-time.Minute).Format(time.RFC3339)
	carry := `{"type":"attachment","timestamp":"` + before + `","attachment":{"type":"session_cron_carry","tasks":[{"id":"X","cron":"47 1 * * *","prompt":"Сон","recurring":true}]}}`
	f := scanLines(t, since, since.Add(time.Hour),
		use(before, "del", "CronDelete", `{"id":"X"}`),
		result(before, "del", "ok", `{"id":"X"}`),
		carry,
	)
	checkCrons(t, f.Crons, map[string]struct {
		cron string
		own  bool
	}{"X": {"47 1 * * *", true}})
}

func checkCrons(t *testing.T, got []cronJob, want map[string]struct {
	cron string
	own  bool
}) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("Crons = %+v", got)
	}
	for _, job := range got {
		w, ok := want[job.ID]
		if !ok || job.Cron != w.cron || job.Own != w.own {
			t.Errorf("таймер %+v, ожидался cron=%q own=%t", job, w.cron, w.own)
		}
	}
}

func TestScanTranscriptBrokenLine(t *testing.T) {
	// Недописанная последняя строка живого файла — не ошибка; битая целая строка — ошибка (сомнение).
	if _, err := scanTranscript(strings.NewReader(`{"type":"user","message":{"content":[{"type":"tool_result"`), time.Time{}); err != nil {
		t.Errorf("недописанная строка: %v", err)
	}
	if _, err := scanTranscript(strings.NewReader(`{"type":"user","tool_result":x}`+"\n"), time.Time{}); err == nil {
		t.Error("битая строка должна быть ошибкой")
	}
}

func answer(ts, sidechain string, input, cacheRead, cacheWrite, output int) string {
	return `{"type":"assistant","isSidechain":` + sidechain + `,"timestamp":"` + ts + `","message":{"model":"claude-opus-5-5","content":[{"type":"text","text":"ok"}],` +
		`"usage":{"input_tokens":` + itoa(input) + `,"cache_read_input_tokens":` + itoa(cacheRead) +
		`,"cache_creation_input_tokens":` + itoa(cacheWrite) + `,"output_tokens":` + itoa(output) + `}}}`
}

func itoa(n int) string { return strconv.Itoa(n) }

// Последний запрос основной ветки: начало — реплика перед ответом, контекст — расход ответа; суб-агенты не считаются;
// запросы прошлого процесса той же беседы считаются: кэш у беседы общий.
func TestScanTranscriptContext(t *testing.T) {
	since, _ := time.Parse(time.RFC3339, "2026-10-24T09:00:00Z")
	f := scanLines(t, since, since.Add(5*time.Hour),
		`{"type":"user","timestamp":"`+tsOld+`","message":{"content":"привет"}}`,
		answer("2026-10-24T08:00:30.000Z", "false", 3, 0, 5000, 100),
		`{"type":"user","timestamp":"2026-10-24T08:05:00.000Z","message":{"content":[{"type":"tool_result","tool_use_id":"x","content":"вывод"}]}}`,
		`{"type":"user","isMeta":true,"timestamp":"2026-10-24T08:06:00.000Z","message":{"content":"служебное"}}`,
		`{"type":"user","timestamp":"2026-10-24T08:10:00.000Z","message":{"content":[{"type":"text","text":"дальше,\n  по плану"}]}}`,
		answer("2026-10-24T08:12:00.000Z", "false", 2, 120000, 3000, 900),
		answer("2026-10-24T08:12:01.000Z", "false", 2, 120000, 3000, 1000), // тот же ответ, следующий блок
		`{"type":"user","isSidechain":true,"timestamp":"2026-10-24T08:20:00.000Z","message":{"content":"суб-агент"}}`,
		answer("2026-10-24T08:21:00.000Z", "true", 5, 0, 900000, 10),
	)
	want := contextFacts{Request: mustTime(t, "2026-10-24T08:10:00Z"), Tokens: 2 + 120000 + 3000 + 1000, CacheRead: 120000,
		Model: "claude-opus-5-5", Reply: "ok", Prompt: "дальше, по плану", PromptAt: mustTime(t, "2026-10-24T08:10:00Z")}
	if f.Context != want {
		t.Errorf("запрос: %+v, ждали %+v", f.Context, want)
	}
	marks := []RequestMark{{At: mustTime(t, "2026-10-24T08:00:00Z")}, {At: mustTime(t, "2026-10-24T08:10:00Z"), CacheRead: 120000}}
	if !slices.Equal(f.Requests, marks) {
		t.Errorf("запросы: %+v, ждали %+v", f.Requests, marks)
	}
	f = scanLines(t, since, since,
		answer(tsNew, "false", 1, 0, 200000, 10),
		`{"type":"system","subtype":"compact_boundary","timestamp":"2026-10-24T10:54:00.000Z","compactMetadata":{"trigger":"auto","preTokens":200011}}`,
	)
	if !f.Context.Compacted.Equal(mustTime(t, "2026-10-24T10:54:00Z")) || f.Context.Trigger != "auto" || !f.Context.Request.Equal(mustTime(t, tsNew)) {
		t.Errorf("сжатие: %+v", f.Context)
	}
}

func mustTime(t *testing.T, s string) time.Time {
	t.Helper()
	at, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		t.Fatal(err)
	}
	return at
}
