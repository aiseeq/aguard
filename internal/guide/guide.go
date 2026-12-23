// Package guide is the source of truth for session letters, interruptions and
// the channels used by aguard.
package guide

import (
	"fmt"
	"maps"
	"slices"
	"strings"
)

type Kind string

type Quiet string

const (
	QuietWait Quiet = "ждёт конца тихого режима; повторная попытка — при следующем проходе, пока событие актуально"
	QuietPass Quiet = "идёт сквозь тихий режим"
	QuietLose Quiet = "теряется в тишине; автоматического повтора нет, новое письмо возможно при новом событии"
)

type Letter struct {
	Kind                     Kind
	Observer, To, When, Next string
	Quiet                    Quiet
	QuietDetail              string
	Overload                 bool // перегрузка или фриз: молчит в ночном окне [quiet] overload
}

type Interruption struct {
	ID, What, When, To, Config string
}

var letters = []Letter{
	{Kind: "pressure.failure", Observer: "disk, track", To: "лид", When: "замер занятости машины недоступен дольше часа", Next: "почините источник ошибки pressure; обходы будут продолжаться порциями после паузы", Quiet: QuietWait},
	{Kind: "claude_tmp.failure", Observer: "claude-tmp", To: "лид", When: "проход ночной уборки не смог безопасно завершить проверку", Next: "проверьте причину сбоя в журнале aguard; следующий проход будет в следующем окне", Quiet: QuietWait},
	{Kind: "bgtask.stalled", Observer: "bgtask", To: "владелец фоновой задачи", When: "обычная команда, уведённая Claude Code по таймауту, долго работает без нового вывода", Next: "проверьте, нужна ли задача; если нет — `TaskStop <id>` из письма", Quiet: QuietLose},
	{Kind: "bgtask.wait", Observer: "bgtask", To: "владелец задачи", When: "намеренное фоновое ожидание длится дольше `bgtask.age` (по умолчанию 1 ч) и ждёт сейчас", Next: "снимите ожидание через `TaskStop <id>` из письма; ждать дольше — отложите тикет через `tk wait`", Quiet: QuietLose},
	{Kind: "bgtask.other", Observer: "bgtask", To: "получатель уведомления", When: "получен неизвестный тип уведомления фоновой задачи; причина в a.log", Next: "проверьте тип уведомления и текст в a.log", Quiet: QuietLose},
	{Kind: "remote.owner", Observer: "remote", To: "владелец задачи", When: "graft-задача на PC не дошла и выполнена на ноуте", Next: "проверьте результат выполнения на ноуте и причину сбоя из письма", Quiet: QuietLose},
	{Kind: "remote.copy", Observer: "remote", To: "лид", When: "первый настоящий сбой удалённого пути за окно повтора; штатные переходы на ноут из-за очереди, go.work вне дерева и занятого замка исключены", Next: "проверьте причину сбоя и доступность PC из письма", Quiet: QuietLose},
	{Kind: "remote.summary", Observer: "remote", To: "лид", When: "путь на PC сломан у нескольких мастеров", Next: "проверьте перечисленные причины и доступность указанного PC", Quiet: QuietLose},
	{Kind: "remote.other", Observer: "remote", To: "получатель уведомления", When: "получен неизвестный тип сбоя удалённого пути; причина в a.log", Next: "проверьте уведомление и формат его ключа в a.log", Quiet: QuietLose},
	{Kind: "orphans.summary", Observer: "orphans", To: "мастер проекта, иначе администратор пространства или лид", When: "дерево умершей сессии прошло полное окно min_dead без прогресса и ожидания замка и было снято", Next: "если процесс нужен, запускайте его в systemd-run/graft start или добавьте исключение в конфиг; отвечать на письмо не нужно", Quiet: QuietLose},
	{Kind: "orphans.busy", Observer: "orphans", To: "мастер проекта, иначе администратор пространства или лид", When: "дерево умершей сессии работает, его прогресс неизвестен либо оно непрерывно не меньше min_dead ждёт замка или неизвестного замера замков", Next: "разберите работу; если дерево не нужно — контейнер остановите сами (`podman stop` из письма), а команду kill из письма передайте пользователю: агенту сигнал чужому процессу запрещает agent-signal-guard", Quiet: QuietWait},
	{Kind: "night.dream_run", Observer: "night", To: "лид", When: "ночь Сна не удалось запустить или unit завершился с ошибкой либо пропал", Next: "проверьте состояние unit и его журнал", Quiet: QuietWait},
	{Kind: "night.dream_pause", Observer: "night", To: "лид", When: "файл паузы ночи Сна не разобран", Next: "исправьте или удалите файл паузы", Quiet: QuietWait},
	{Kind: "night.digest", Observer: "night", To: "лид", When: "после 07:00 в маркере Дайджеста нет сегодняшней даты", Next: "запустите Дайджест по скиллу digest", Quiet: QuietWait},
	{Kind: "night.trust", Observer: "night", To: "лид", When: "окно доверия не подтверждено за trust_wait или стоит на нём", Next: "откройте консоль названной сессии; подтвердите стрелкой вниз и Enter либо разберите её состояние", Quiet: QuietWait},
	{Kind: "night.other", Observer: "night", To: "получатели сигнала", When: "получен неизвестный ключ ночного сигнала; точная причина записана в журнале демона", Next: "проверьте ключ и сообщение в a.log; добавьте известный формат в отображение", Quiet: QuietWait},
	{Kind: "liveness.stuck", Observer: "liveness", To: "указанные сессии", When: "файл состояния постоянного процесса сообщает остановку или процесс отсутствует", Next: "проверьте процесс и его файл состояния; после исправления aguard пришлёт отдельное письмо о восстановлении", Quiet: QuietWait},
	{Kind: "config.invalid", Observer: "config", To: "aguard-master, без него лид", When: "после годной настройки конфиг перестал загружаться", Next: "исправьте ключ или значение из ошибки; сторожа пока используют последнюю годную настройку", Quiet: QuietWait},
	{Kind: "liveness.recovered", Observer: "liveness", To: "указанные сессии", When: "состояние процесса восстановилось", Next: "продолжайте наблюдение за процессом", Quiet: QuietWait},
	{Kind: "disk.low_free", Observer: "disk", To: "первый живой free_tell, иначе лид", When: "свободное место ниже disk.free_min", Next: "освободите место и проверьте `aguard disk report`", Quiet: QuietWait},
	{Kind: "btrfs.threshold", Observer: "btrfs", To: "лид и btrfs.tell", When: "один из порогов Btrfs пересечён", Next: "проверьте числа из письма и справку по Snapper", Quiet: QuietWait},
	{Kind: "disk.fast", Observer: "disk", To: "владелец папки или лид", When: "свободное место быстро заканчивается", Next: "сверьте названные папки и освободите место; `aguard disk report`", Quiet: QuietLose, QuietDetail: "в тишине письмо пропадает: отметка ставится до отправки; следующее возможно не раньше fast_every, если быстрый расход сохранится"},
	{Kind: "disk.forecast", Observer: "disk", To: "первый живой free_tell, иначе лид", When: "по темпу роста прогнозируется заполнение диска", Next: "проверьте растущие пути через `aguard disk report` и освободите место", Quiet: QuietWait},
	{Kind: "disk.ticket_note", Observer: "disk", To: "владелец тикета", When: "заметка для тикета под git", Next: "прочитайте заметку из письма", Quiet: QuietWait},
	{Kind: "names.broken", Observer: "names_table", To: "лид", When: "таблица имён не читается или повреждена", Next: "исправьте указанную строку таблицы; следующий проход перечитает файл", Quiet: QuietWait},
	{Kind: "io.machine", Observer: "io_route", To: "лид", When: "обнаружен общий ущерб машины от фризов", Next: "изучите `aguard io report -since 168h` и разберите главные cgroup", Quiet: QuietLose, QuietDetail: "письмо пропадает; о росте за неделю из ночного окна — ждёт утра", Overload: true},
	{Kind: "io.urgent", Observer: "io_route", To: "владельцу виновника", When: "вред продолжается сейчас у хозяина", Next: "проверьте нагрузку и `aguard io report -since 168h`", Quiet: QuietLose, Overload: true},
	{Kind: "io.cross", Observer: "io_route", To: "лид", When: "один класс фризит у разных хозяев; классы-обёртки из `[io] wrappers` (bash, claude, node…) не считаются", Next: "сверьте тикеты `io-freeze-*` и общую причину класса", Quiet: QuietLose, Overload: true},
	{Kind: "io.offline", Observer: "io_route", To: "лид", When: "срочный вред продолжается, а хозяин не в сети", Next: "проверьте `aguard io report -since 168h` и тикет хозяина", Quiet: QuietLose, Overload: true},
	{Kind: "io.victim", Observer: "io_route", To: "лид", When: "возможная жертва вытеснения памяти вызывает фриз", Next: "проверьте cgroup и тикет владельца; подробности — `aguard io report -since 168h`", Quiet: QuietLose, Overload: true},
	{Kind: "io.no_owner", Observer: "io_route", To: "лид", When: "срочный вред есть, но хозяин не установлен", Next: "найдите виновника через `aguard io report -since 168h`", Quiet: QuietLose, Overload: true},
	{Kind: "io.after_pause", Observer: "io_route", To: "тот, чья пауза писем закончилась", When: "фризы продолжаются после паузы писем", Next: "изучите `aguard io report -since 168h`", Quiet: QuietLose, Overload: true},
	{Kind: "io.other", Observer: "io_route", To: "получатель маршрута", When: "получена неизвестная причина io; исходное значение записано в a.log", Next: "проверьте случай через `aguard io report -since 168h` и исходное значение в a.log", Quiet: QuietLose, Overload: true},
	{Kind: "io.ticket_note", Observer: "io_route", To: "владелец тикета", When: "заметка для тикета под git", Next: "прочитайте заметку из письма", Quiet: QuietWait, Overload: true},
	{Kind: "codex.rejected", Observer: "codex", To: "лид", When: "строка «да» на окно есть, но aguard её не принял", Next: "перепишите строку через `aguard codex approve` по реплике пользователя — coordinator, «Лимиты и темп»", Quiet: QuietWait},
	{Kind: "tmp.summary", Observer: "tmp", To: "владельцы записей", When: "сводка объёма временных файлов владельца готова", Next: "разберите перечисленные записи; `aguard tmp report` покажет историю", Quiet: QuietWait},
	{Kind: "tmp.test", Observer: "tmp", To: "адресат `aguard tmp send-test`", When: "пользователь вручную запросил тестовую сводку", Next: "проверьте сокет сессии; повторите `aguard tmp send-test` после окончания тишины, если нужно", Quiet: QuietLose},
	{Kind: "cpu.owner", Observer: "cpu", To: "мастеров с наибольшей долей готовых задач", When: "LA1 выше числа потоков машины, умноженного на cpu.overload_ratio (с первого замера; cpu.after задерживает), доля мастера не меньше cpu.notify; один раз за эпизод", Next: "проверьте свои готовые задачи и процессы; отложите тяжёлую работу", Quiet: QuietWait, Overload: true},
	{Kind: "cpu.summary", Observer: "cpu", To: "лид", When: "каждый эпизод перегрузки (LA1 выше числа потоков машины, умноженного на cpu.overload_ratio), один раз за эпизод", Next: "изучите сводку хозяев и распределение готовых задач в письме", Quiet: QuietWait, Overload: true},
	{Kind: "cpu.underload", Observer: "cpu", To: "лид", When: "машина свободна, а очередь graft не пуста дольше cpu.underload_after", Next: "выясните, почему очередь тяжёлых задач стоит", Quiet: QuietWait},
	{Kind: "cpu.day", Observer: "cpu", To: "лид и главные владельцы нагрузки", When: "LA1 был выше порога перегрузки (число потоков × cpu.overload_ratio) не менее 30 минут за местные сутки", Next: "проверьте нагрузку и допуски --past-load за сутки", Quiet: QuietWait, Overload: true},
	{Kind: "cpu.stray", Observer: "cpu", To: "мастер процесса без родителя или лид", When: "обнаружен достаточно старый процесс без родителя", Next: "если процесс не нужен и он в вашей сессии — снимите дерево (TERM, затем KILL при необходимости); процесс чужой или умершей сессии снимает пользователь — передайте ему PID (agent-signal-guard такой сигнал агенту не даст); если нужен в фоне — запустите службой `systemd-run --user`", Quiet: QuietWait, Overload: true},
	{Kind: "cpu.stray_copy", Observer: "cpu", To: "лид", When: "процесс без родителя повторно сообщён, а мастер его не снял", Next: "проверьте PID и решите, нужно ли останавливать процесс; снять его может только пользователь — агенту сигнал чужому процессу запрещает agent-signal-guard", Quiet: QuietWait, Overload: true},
	{Kind: "ceiling.oom", Observer: "ceiling", To: "сессия-жертва или лид", When: "ядро сняло процессы по MemoryMax/OOM", Next: "проверьте перечисленные процессы; при необходимости поднимите лимит через `aguard memory ceiling <N>`", Quiet: QuietPass},
	{Kind: "forkguard.stopped", Observer: "forkguard", To: "мастер worker-задачи; лид, если мастер задачи на PC неизвестен или письмо ему не дошло", When: "задача worker остановлена или две попытки остановить её не удались", Next: "проверьте причину и числа, затем задачу и повторите команду", Quiet: QuietWait},
	{Kind: "forkguard.warned", Observer: "forkguard", To: "сессия-владелец agent-scope; мастер задачи или лид для worker-command.scope; лид о событиях PC", When: "у agent-scope или worker-command.scope достигнут hard либо вырос pids.events max; unit исчез до остановки; решения PC потеряны или пришли поздно", Next: "проверьте причину и числа; для scope выполните `systemd-cgls <unit>` и решите, что остановить", Quiet: QuietWait, Overload: true},
	{Kind: "sigguard.denied", Observer: "sigguard", To: "владелец задания или лид", When: "agent-signal-guard запретил сигнал чужому unit; cgroup_ctl без SIGKILL — без письма, только журнал", Next: "найдите в письме, что послало сигнал", Quiet: QuietPass},
	{Kind: "selinux.denied", Observer: "selinux", To: "сессия, чья команда получила отказ; у бойца — запустившая его сессия или мастер; хозяин не найден — лид", When: "SELinux отказал программе; одно письмо на серию; ещё одно — если после него сняли бойца, снять не вышло или команда пережила три попытки остановки; о программе без хозяина — ещё письма о новых процессах, всё реже", Next: "не повторяйте команду, уберите действие с отказом; суб-агента, который её запустил, снимите через TaskStop", Quiet: QuietPass},
	{Kind: "sigguard.unparsed", Observer: "sigguard", To: "лид", When: "журнал отказов сигнала не удалось разобрать", Next: "разберите первую исходную строку из письма", Quiet: QuietPass},
	{Kind: "said.stalled", Observer: "said", To: "лид", When: "модель обработки реплик не отвечает дольше said.stall", Next: "выполните `aguard said report`; проверьте зависшую обработку", Quiet: QuietWait},
	{Kind: "queue.crit", Observer: "queue", To: "первому живому из мастера, администратора и лида", When: "открыт тикет CRIT", Next: "бросьте текущее, кроме другого CRIT: `tk show <slug>` (внешний тикет: `tk next`)", Quiet: QuietWait},
	{Kind: "queue.crit_copy", Observer: "queue", To: "лид", When: "мастер не взял CRIT или недоступен", Next: "проверьте `tk show <slug>` и связь с мастером", Quiet: QuietWait},
	{Kind: "queue.high", Observer: "queue", To: "свободному мастеру", When: "открытый HIGH доступен в очереди", Next: "выполните `tk next`", Quiet: QuietWait},
	{Kind: "queue.high_admin", Observer: "queue", To: "администратор или лид", When: "у HIGH нет живого мастера либо он не взят четыре часа", Next: "проверьте `tk show <slug>` и назначение мастера", Quiet: QuietWait},
	{Kind: "restart.wave", Observer: "restart", To: "лид и aguard-master", When: "сессия после перезапуска на новую версию Claude Code осталась на окне или не поднялась за 3 мин: перезапуски и письма-паузы на эту версию остановлены", Next: "исправьте подъём и установите исправление, затем `aguard restart wave -clear [-why «что исправлено»]`; следующая сессия пойдёт пробой", Quiet: QuietWait},
	{Kind: "cl.pause", Observer: "restart", To: "сессии из restart.pause_names конфига cl", When: "Claude Code сессии отстаёт от установленного дольше часа либо после письма-паузы перезапуск не вышел", Next: "поставьте работу на паузу и закончите ход; по второму письму — продолжайте", Quiet: QuietWait},
	{Kind: "queue.wake", Observer: "queue", To: "свободному мастеру", When: "у мастера появилась работа в `tk next`", Next: "выполните `tk next`; первый тикет не взять: ждёт внешнего (срок, человек, чужой тикет) — `tk wait <X> --until <когда и чего>`; ждёт своего тикета ID — `tk set <ID> --blocks <X>`, X — первый; просто не сейчас — оставьте открытым, но админу уйдёт «встал»", Quiet: QuietWait},
	{Kind: "queue.wake_rearm", Observer: "queue", To: "свободному мастеру", When: "тот же первый тикет остаётся после часа", Next: "выполните `tk next` или оставьте первый тикет открытым; администратору по этой паре тикет/сессия уйдёт одно «встал»", Quiet: QuietWait},
	{Kind: "queue.wake_stuck", Observer: "queue", To: "администратор или лид", When: "мастер получил будильник, но очередь осталась", Next: "проверьте первый тикет и ответьте мастеру", Quiet: QuietWait},
	{Kind: "queue.wake_admin", Observer: "queue", To: "администратор проекта", When: "живого мастера нет, администратору доступна работа", Next: "выполните указанную команду `cd … && tk next --by …` в отдельном дереве", Quiet: QuietWait},
	{Kind: "queue.back", Observer: "queue", To: "автору закрытого тикета; о закрытом q-тикете — ещё админу пространства", When: "назначенный тикет закрыт или перенесён", Next: "админу — снять карточку из дока вопросов; автору — проверьте результат тикета и при необходимости продолжите его; у q-тикета ответ пользователя — в письме после «ответ (из --check):»", Quiet: QuietWait},
	{Kind: "queue.back_lost", Observer: "queue", To: "письма нет, только журнал", When: "закрытый тикет не удалось сообщить автору за семь суток", Next: "проверьте журнал очереди при необходимости", Quiet: QuietLose, QuietDetail: "не применяется: письма нет, только журнал"},
	{Kind: "queue.cancel", Observer: "queue", To: "исполнителю тикета", When: "тикет, взятый в работу, отклонён или перенесён чужой рукой, или доставленный будильником открытый тикет отклонён или перенесён чужой рукой", Next: "остановите связанные с тикетом задачи бойцов", Quiet: QuietWait},
	{Kind: "queue.cancel_lost", Observer: "queue", To: "письма нет, только журнал", When: "отмену не удалось сообщить исполнителю за семь суток", Next: "проверьте журнал очереди и сообщите исполнителю вручную", Quiet: QuietLose, QuietDetail: "не применяется: письма нет, только журнал"},
	{Kind: "queue.cancel_unknown", Observer: "queue", To: "письма нет, только журнал", When: "тикет перенесён, автор переноса не указан", Next: "проверьте автора переноса и при необходимости сообщите исполнителю вручную", Quiet: QuietLose, QuietDetail: "не применяется: письма нет, только журнал"},
	{Kind: "queue.unreachable", Observer: "queue", To: "письма нет, только журнал", When: "по тикету очереди некому отправить уведомление", Next: "проверьте журнал очереди и доступность адресатов", Quiet: QuietLose, QuietDetail: "не применяется: письма нет, только журнал"},
	{Kind: "queue.other", Observer: "queue", To: "получатель уведомления", When: "получен неизвестный вид уведомления очереди; исходное значение в журнале очереди и a.log при отправке", Next: "проверьте исходное значение в журнале очереди или a.log", Quiet: QuietWait},
}

var interruptions = []Interruption{
	{ID: "io.journal_lag.reader", What: "процесс journalctl чтения журнала перезапускается", When: "journalctl завершился или молчит более 60 секунд", To: "письма нет; разрыв покрытия виден в `aguard io report`, детали — `aguard io journal-lag -from ... -to ...`", Config: "нет; повторный запуск не чаще раза в 10 секунд"},
	{ID: "io.journal_lag.lifecycle", What: "ioLoop запускает journalLagLoop; он завершает дочерний journalctl через StopChild при отмене контекста или сторожевом перезапуске; дочерние команды readJournalLag и journalLagLoop ограничены контекстом", When: "служба запускает цикл io; контекст отменён либо читатель завис или завершился", To: "письма нет; дочерний journalctl завершается, покрытие отмечается в io report", Config: "контекст службы; сторож 60 секунд"},
	{ID: "orphans.stop", What: "деревья процессов умершей сессии; контейнер целиком", When: "режим act, дерево не проявляло прогресс и не ждало замка за полное окно min_dead, замер замков известен и дерево не исключено", To: "сводка администратору/лиду", Config: "orphans.mode=act, min_dead, exclude, mute_until"},
	{ID: "orphans.term", What: "SIGTERM процессам дерева умершей сессии", When: "режим act прошёл планирование; pidfd подтверждает исходный процесс", To: "сводка по завершении снятия", Config: "orphans.mode=act, term_wait"},
	{ID: "orphans.kill", What: "SIGKILL процессам дерева, не вышедшим после ожидания", When: "SIGTERM не завершил процесс за term_wait", To: "сводка по завершении снятия", Config: "orphans.mode=act, term_wait"},
	{ID: "forkguard.action", What: "задача worker на PC определяется по Description и в режиме act снимается только `worker stop <id> --other-master` (до двух попыток); graft-heavy scope снимается systemctl stop; agent-scope и worker-command.scope получают только предупреждение", When: "forkguard.mode=act и pids.current достиг hard либо вырос pids.events max; Description читается один раз с таймаутом", To: "владелец задачи получает итог worker stop; без ID письмо уходит лиду; agent-сессия и владелец worker-command.scope уведомляются; graft-heavy — только журнал", Config: "forkguard.mode=act; hard=3500"},
	{ID: "orphans.container", What: "контейнер умершей сессии через podman stop", When: "режим act выбрал дерево контейнера", To: "сводка по завершении снятия", Config: "orphans.mode=act, term_wait"},
	{ID: "sigguard.deny", What: "сигнал процессу внутри защищённого unit", When: "agent-signal-guard запретил сигнал, адресованный чужому unit", To: "владелец задания/лид письмом sigguard.denied", Config: "политика службы agent-signal-guard; sigguard.mode=alert включает письмо"},
	{ID: "selinux.stop", What: "команда агента (вызов Bash) вместе с потомками, причина дописывается в её вывод; боец worker целиком — `worker stop <id> --other-master` (до двух попыток)", When: "команда получила отказ SELinux; боец — если отказов подряд не меньше selinux.fighter_denials или новая команда с отказом начата не позже selinux.fighter_repeat после остановки прежней; тишина остановку не держит", To: "хозяин команды письмом selinux.denied", Config: "selinux.mode=act; alert — только письма, log — только журнал, off — выключено"},
	{ID: "ceiling.oom", What: "процессы в cgroup сессии", When: "ядро достигло MemoryMax и OOM killer снял процессы", To: "целевая сессия/лид письмом ceiling.oom", Config: "MemoryMax из настройки сессии cl; ceiling.interval задаёт частоту наблюдения"},
	{ID: "night.run", What: "ночь Сна запускается отдельным systemd unit", When: "текущее местное время в трёхчасовом окне от night.dream_run_by; один раз за дату, если нет паузы", To: "лид получает письмо только при сбое запуска, ненулевом коде или пропаже unit", Config: "night.dream_run, night.dream_run_by"},
	{ID: "io.service", What: "импорт сводок io отклонён", When: "демон aguard запущен и мог бы перезаписать сводки", To: "пользователь команды получает отказ с просьбой остановить службу", Config: "нет; остановите `systemctl --user stop aguard` вручную"},
	{ID: "io.bench.scope", What: "scope прогона останавливается systemctl stop; bench-hold пересылает SIGTERM/SIGINT дочерней команде", When: "прогон превысил --run-timeout или контекст отменён; либо сигнал пришёл bench-hold", To: "письма нет; bench снимает своё тихое окно и возвращает код 2", Config: "aguard io bench --run-timeout"},
	{ID: "io.dump_signal", What: "служба aguard получает SIGUSR2 для ручного снимка io", When: "пользователь запускает `aguard io dump`", To: "письма нет; команда ждёт файл снимка", Config: "нет"},
	{ID: "cl.supervise", What: "watch по ответу aguard restart в режиме act запускает перезапуск; compactSession ждёт завершения `claude … /compact` без ограничения по времени и сообщает в stderr и журнал, если прошло compactTimeout; SIGTERM/SIGHUP передаются процессу Claude через signalChild", When: "watch получил restart от aguard при действующих restart.mode, compact_mode/reset_mode или idle; /compact превысил срок уведомления compactTimeout", To: "письма нет; срок даёт повторяемое сообщение, итог сжатия записывается в журнал cl", Config: "restart.mode=act, compact_mode, reset_mode, idle; compactTimeout=10m — интервал уведомления"},
	{ID: "cl.signal", What: "дочерний Claude получает SIGTERM при сигнале обёртке", When: "cl получил SIGTERM или SIGHUP", To: "письма нет", Config: "cl supervise"},
	{ID: "cl.console", What: "только что запущенный Claude снимается StopChild", When: "подключение консоли к pty не удалось", To: "письма нет", Config: "cl console"},
	{ID: "track.check.cleanup", What: "дочерний процесс временной проверки track", When: "проверка завершилась или обнаружила ошибку и чистит тестовый процесс", To: "письма нет", Config: "команда `aguard track check`"},
	{ID: "child.timeout", What: "дочерние команды сторожа завершаются по сроку контекста, а WaitDelay ограничивает ожидание оставшихся pipe-дескрипторов. Места: cmd/aguard diskFacts, findClassTicket, tkRun, appServer, noteTicket, saidWorkerPick, tlUserRef, startJournal, ceilingJournalCursor, cpuRemote, dockerNames, resourceEnded, writeQueueTicketNote, ticketFileTracked, queueTicketsWithTable, queueTicketsProject, nextForQueue, wakeCandidates, workerOwners, readQueueExternal, readStrays, nightPauseHolds, readJournal, setCeiling, ioSignal, systemdUnits.start/status/tail/clean, startBenchChild, systemdBenchScope.Stop, journalLagLoop, readJournalLag, seedJournalCursor, followKwinJournal, followKwinJournalOnce, storedTranscript; internal/guiwatch journalWindow/kernelJournalWindow; internal/orphans podmanStop", When: "истёк контекст команды", To: "письма нет; вызывающая команда получает ошибку таймаута", Config: "таймауты graftTimeout, queueExternalTimeout, codexReadTimeout, sshTimeout, tlListTimeout и родительские контексты"},
}

func Letters() []Letter             { return append([]Letter(nil), letters...) }
func Interruptions() []Interruption { return append([]Interruption(nil), interruptions...) }
func Lookup(k Kind) (Letter, bool) {
	for _, x := range letters {
		if x.Kind == k {
			return x, true
		}
	}
	return Letter{}, false
}
func Known() []string {
	out := make([]string, 0, len(letters))
	seen := map[string]bool{}
	for _, x := range letters {
		out = append(out, string(x.Kind))
		seen[x.Observer] = true
	}
	for observer := range seen {
		out = append(out, observer)
	}
	slices.Sort(out)
	return out
}

func ByName(name string) ([]Letter, bool) {
	if x, ok := Lookup(Kind(name)); ok {
		return []Letter{x}, true
	}
	var out []Letter
	for _, x := range Letters() {
		if x.Observer == name {
			out = append(out, x)
		}
	}
	return out, len(out) > 0
}

func Render() string {
	var b strings.Builder
	groups := map[string][]Letter{}
	for _, x := range letters {
		groups[x.Observer] = append(groups[x.Observer], x)
	}
	names := slices.Sorted(maps.Keys(groups))
	b.WriteString("Письма сторожа\n")
	for _, n := range names {
		fmt.Fprintf(&b, "\n%s:\n", n)
		for _, x := range groups[n] {
			renderLetter(&b, x)
		}
	}
	b.WriteString("\nПрерывания\n")
	for _, x := range Interruptions() {
		fmt.Fprintf(&b, "- %s — %s; условие: %s; письмо: %s; конфиг: %s\n", x.ID, x.What, x.When, x.To, x.Config)
	}
	b.WriteString("\nКак сторож сообщает\n- Сессии: только сокет сессии через deliver.ToSession.\n- Демон: журнал a.log.\n- Состояние: файлы состояния наблюдателей.\n- Новые записи агентов вне структуры: дневной журнал `~/.local/state/aguard/agent-writes/YYYY-MM-DD.md`; управляется `[agent_writes]` (`mode=log` по умолчанию, `off` выключает; `min_age=30m` — в сводку только записи, прожившие порог от создания). Создатель: сессия Claude, боец worker/Codex/OpenCode, `очередь graft` или иной процесс под `agents.slice`; новое — `create` или `rename` внутри корня без прежней цели. Журналы создателей читаются построчно по сохранённым смещениям и inode; первый проход засевает прямые имена и время и ставит курсоры в конец журналов. Строки дня накапливаются в `agent-writes/state.json`, записи последних минут дня, дожившие порог после полуночи, дописываются в сводку прошлого дня; битый `state.json` откладывается в `.bad` и засевается заново. В сводку входят только существующие пути, созданные после засева. Слежение за `$HOME`, `~/Documents` и `~/agent-data` не измеряет размеры и не читает содержимое записей. При ошибке fanotify для `agent-data` используется сравнение имён с создателем `нет`. Исключены `agent-data/.trash`, `agent-data/ticket`, `agent-data/month`, scratchpad и `[[disk.traces]]`.\n- Telegram, почта и другие пользовательские каналы не используются.\n")
	return b.String()
}

func RenderLetters(xs []Letter) string {
	var b strings.Builder
	for _, x := range xs {
		renderLetter(&b, x)
	}
	return b.String()
}
func renderLetter(b *strings.Builder, x Letter) {
	quiet := string(x.Quiet)
	if x.QuietDetail != "" {
		quiet = x.QuietDetail
	}
	if x.Overload {
		quiet += "; в ночном окне [quiet] overload молчит, до утра не откладывается"
	}
	fmt.Fprintf(b, "- %s — кому: %s; когда: %s; дальше: %s; тишина: %s.\n", x.Kind, x.To, x.When, x.Next, quiet)
}
