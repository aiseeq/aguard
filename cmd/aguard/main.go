// aguard — страж агентов: один демон с одним конфигом
// (~/.config/aguard/config.toml) следит за всеми сессиями агентов и машиной.
// Наблюдатели идут каждый со своим интервалом:
//
//   - orphans — процессы умерших сессий Claude Code (бывший procguard);
//
//   - tmp — записи в /tmp по снимку слежения и сводки владельцам (бывший tmpguard); слежение (internal/track) — тоже здесь;
//
//   - memory — пики памяти сессий;
//
//   - ceiling — безопасное изменение потолка с учётом shmem и письма об OOM;
//
//   - restart — ответ cl в сокет, можно ли перезапустить сессию на новую версию Claude Code;
//
//   - waits — отказы и ожидания агентов по транскриптам: таймауты хуков, ошибки API, сжатия;
//
//   - agentwaits — ожидания, которые агенты заводят сами: чего ждали, сколько, во сколько вызовов и токенов;
//
//   - compact — своё сжатие сессий в простое, пока кэш подсказки жив: пока только журнал «сжал бы» и сверка;
//
//   - disk — рост папок кэшей и состояний за сутки, остатки временного, быстрое наполнение: журнал, кому сообщил бы;
//
//   - said — реплики пользователя лиду, админам и мастерам: правила, решения и обещания — в ~/.claude/said.tsv;
//
//   - cpu — перегрузка процессора ноута и PC: письмо мастерам, чьих готовых задач больше всего, и сводка лиду.
//
//   - remote — сломанный путь graft на PC: письмо владельцу задачи и сводка лиду.
//
//   - codex — недельный лимит Codex по каждой учётке: строка журнала за ~2 ч до 100% раньше планового сброса, при 100%
//     и когда лимит кончился на всех учётках; сброс по «да» на окно; письмо лиду — только об отклонённой строке «да».
//
//     aguard run                                         демон (user-сервис)
//     aguard orphans tick [-dry-run] [-min-dead 0s]      один проход сирот
//     aguard tmp tick [-dry-run] | report [-since 24h] | send-test [-to lead] [-dry-run]
//     aguard memory tick [-dry-run] | report [-since 168h] | evictors [-since 24h] [-top 15] [-json]
//     aguard memory ceiling [размер] | --default
//     aguard restart ask -pid N [-name имя]              вопрос, как его задаёт cl
//     aguard restart wave [-clear [-why TEXT]]            волна перезапусков на новую версию; -clear — снять остановку после исправления
//     aguard waits tick [-dry-run] | report [-since 24h]
//     aguard compact tick [-dry-run] | report [-since 168h] [-json] [-at время]
//     aguard disk tick [-dry-run] | retro [-days 7] | traces [-all] | report [-since 168h]
//     aguard said supersede -ref REF [-why TEXT] | tick [-dry-run] | report [-since 168h] | status [-max 30m] [-json]  разметка реплик, расход по суткам, отставание
//     aguard bgtask tick [-dry-run]                     забытые фоновые задачи: письмо владельцу
//     aguard agentwaits tick [-dry-run] | report [-json] [-window week]  ожидания, которые агенты заводят сами
//     aguard cpu tick [-dry-run]                        замер ноута и PC: готовые задачи по владельцам
//     aguard remote tick [-dry-run] [-file путь] [-from-start]  события сломанного пути graft
//     aguard codex tick [-dry-run]                      замер лимита Codex: темп, прогноз 100%, взвод сброса
//     aguard codex approve --account work|personal --said '<реплика>'  запись «да» на текущее окно
//     aguard report [-json] [-at время]                 срабатывания и сбои за сутки, неделю, месяц
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/aiseeq/aguard/internal/activity"
	"github.com/aiseeq/aguard/internal/bgtask"
	"github.com/aiseeq/aguard/internal/ceiling"
	"github.com/aiseeq/aguard/internal/cllog"
	"github.com/aiseeq/aguard/internal/config"
	"github.com/aiseeq/aguard/internal/cpuwatch"
	"github.com/aiseeq/aguard/internal/disk"
	"github.com/aiseeq/aguard/internal/forkguard"
	"github.com/aiseeq/aguard/internal/guide"
	"github.com/aiseeq/aguard/internal/journal"
	"github.com/aiseeq/aguard/internal/memwatch"
	"github.com/aiseeq/aguard/internal/orphans"
	"github.com/aiseeq/aguard/internal/prune"
	"github.com/aiseeq/aguard/internal/queue"
	"github.com/aiseeq/aguard/internal/restart"
	"github.com/aiseeq/aguard/internal/said"
	"github.com/aiseeq/aguard/internal/track"
	"github.com/aiseeq/aguard/internal/trackfd"
	"github.com/aiseeq/akit/v2/proc"
	"github.com/aiseeq/akit/v2/session"
)

const procRoot = "/proc"

type app struct {
	resources                  *resourceMonitor
	forkguardExec              func(context.Context, string, ...string) error
	forkguardDescForTest       func(context.Context, string) (string, error)
	forkguardDescBudget        time.Duration
	forkguardNow               func() time.Time
	forkguardSampled           func(forkguard.Sample)
	forkguardSampleSource      func(config.ForkguardConfig) (forkguard.Sample, error)
	forkguardRemoteDecisions   func(context.Context, *cpuHost, uint64) (forkguardDecisionBatch, error)
	forkguardSaveCursorForTest func(string, forkguardCursor) error
	forkguardAppendForTest     func([]forkguardEvent) error
	forkguardPCUnavailableAt   time.Time
	forkguardHostname          func() (string, error)
	forkguardResolveSSHHost    func(context.Context, string) (string, error)
	forkguardInterfaceAddrs    func() ([]net.Addr, error)
	forkguardProcRoot          string
	forkguardAlive             func() (map[string]session.Info, error)
	forkguardSend              func(map[string]session.Info, string, bool, guide.Kind, string) error
	forkguardLetters           *forkguardLetterQueue
	forkguardActions           *sync.WaitGroup
	home                       string
	cpuDayOps                  *cpuDayOperations
	cpuRoundNow                func() time.Time
	dockerPS                   func() ([]byte, error) // nil — docker ps
	resourceEnded              func() (string, error) // nil — journalctl с EndedArgs
	cpuRoundSample             func(context.Context, *cpuHost, time.Time, bool, *cpuwatch.Config) (*cpuwatch.Sample, error)
	orphansNow                 func() time.Time
	orphansAwake               func() time.Duration
	orphansSnapshot            func(string, int, time.Time) (*proc.Snapshot, error)
	orphansIO                  func(string, *cpuwatch.Process) error
	orphansAlive               func() (map[string]session.Info, error)
	orphansBusySend            func(session.Info, bool, string) error
	orphansStop                func(context.Context, []*orphans.Tree, time.Duration, string) []orphans.Outcome
	procDir                    string // подменяется в тестах потолка; пусто — /proc
	bgtaskSnapshot             func(string, int, time.Time) (*proc.Snapshot, error)
	bgtaskOriginCache          bgtask.OriginCache
	bgtaskWrites, bgtaskNext   bgtask.WriteMarks // смещения записи застывших задач: прошлый проход и этот
	cgroupDir                  string            // подменяется в тестах потолка; пусто — /sys/fs/cgroup
	ceilingAlive               map[string]session.Info
	ceilingAliveAt             time.Time
	ceilingAliveErr            error
	ceilingNotified            map[string]int64
	ceilingPIDs                map[string]map[int]time.Time
	ceilingLimits              map[string]int64
	ceilingShmem               map[string]int64
	ceilingStatCache           map[string]ceilingStatCacheEntry
	ceilingStateCache          map[string]ceilingStateCacheEntry
	ceilingBaseline            map[string]int64
	ceilingCursors             map[string]string
	ceilingUnpersisted         map[string]bool
	ceilingSeedRetries         map[string]ceilingSeedRetry
	ceilingJournalSource       func(context.Context, string, time.Time) ([]oomVictim, time.Time, error)
	journalLagSave             func(string, journalLagState) error
	ceilingNoticeSend          func(ceiling.State, []oomVictim, int64, int64, int64, map[string]session.Info, error) error
	cfgPath                    string
	configKept                 *configKept // последняя годная настройка службы; у команд nil — негодная для них ошибка
	configNoticeSend           func(to, message string) error
	stateDir                   string     // ~/.local/state/aguard: у каждого наблюдателя своя подпапка
	nightSent                  nightState // отправленное ночным сторожем; nil — ещё не прочитано из state.json
	livenessSend               func(string, string, string) error
	waveSent                   nightState      // письма о сломанной волне перезапусков; nil — ещё не прочитано из wave-letters.json
	nightLogged                map[string]bool // mode=log: ключи, о которых уже написал «написал бы»
	nightFb                    fallbackState   // запуски ночи Сна; nil — ещё не прочитано из fallback.json
	units                      unitRunner      // запуск ночи Сна отдельным unit; nil — ночь Сна не запускается (ошибка)
	projects                   string
	reg                        session.Registry
	uid                        int
	workerJobsDir              string
	workerUnitsDir             string
	log                        *slog.Logger
	out                        io.Writer                                             // вывод команд для человека и агента (dry-run, report)
	act                        *activity.Recorder                                    // учёт срабатываний; только у демона, у команд nil
	cpu                        map[string]*cpuHost                                   // окна наблюдателя cpu по машинам ("" — своя): живут между проходами
	cpuRemoteRead              func(context.Context, *cpuHost, bool) ([]byte, error) // тестовый источник готового SSH-ответа
	cpuDetails                 *cpuDetailBuffer
	strayRead                  strayReader                  // замер процессов без родителя; подменяется в тестах
	trackFetch                 func() (trackfd.Pair, error) // пара дескрипторов слежения; подменяется в тестах
	trackShared                *track.SharedTombs
	trackFanFetch              func() (int, error)
	trackRunShared             func(context.Context, *track.Config, int, *track.Tombs) error
	trackRunLegacy             func(context.Context, *track.Config, trackfd.Pair) error
	trackMode                  *trackModeState
	diskState                  *disk.State                                                 // состояние наблюдателя disk в памяти демона
	diskPoints                 func(home string, disks []string) (diskMeasurements, error) // nil — measureDiskPoints
	diskUsedAt                 func(path string) (int64, error)                            // nil — disk.Used
	diskDevs                   map[uint64]string                                           // устройство → диск по последнему замеру
	diskFailed                 map[string]string                                           // незамеренный диск → причина в последней строке журнала
	diskWalkLoaded             bool                                                        // sizes и traces загружены до первого обхода
	diskStateMtimes            diskStateMtimes                                             // версии state.json и round.json, принятые кешем
	diskLoadRound              func(string) (*disk.State, bool, error)                     // подмена загрузчика в тестах
	clLog                      *cllog.Log                                                  // журнал cl: окна для night, перезапуски для волны restart; брать через clJournal
	tmpFactorForTest           func() float64                                              // подмена давления памяти в тестах tmp
	queueCache                 queueTicketCache
	queueRemovePause           func(string, queue.Pause) (bool, error) // снятие строки паузы; подменяется в тестах
	queueExternalAt            time.Time                               // последний обход внешнего трекера
	queueNext                  map[string]queueNextResult
	queueWorkers               func() ([]string, error)
	namesMem                   namesMemory // таблица имён cl: прошлая удачная и письмо лиду о битой
	graftExecutable            func() (orphans.GraftExecutable, error)
	graftIdentities            []orphans.GraftIdentity
	varTmpLastScan             time.Time // последний редкий обход /var/tmp
	varTmpRootDir              string    // подменяется в тестах; пусто — /var/tmp
	agentWritesTmpRootDir      string    // подменяется в тестах; пусто — /tmp
	varTmpStateLoaded          bool
	varTmpStateMissing         bool
	varTmpState                varTmpPersistentState
	varTmpPending              *varTmpPersistentState
	varTmpPendingKeys          []varTmpKey
	varTmpStat                 func(string) (os.FileInfo, error)

	queueUnsaved       *queue.State // прошлая запись state.json не удалась: отметки живут здесь, письма не повторяются
	queueStateSave     func(*queue.State, string) error
	codexStep          time.Duration   // шаг codex, выбранный прошлым проходом; 0 — interval
	codexRead          codexReader     // замер лимита Codex; подменяется в тестах
	codexConsume       codexConsumer   // досрочный сброс Codex; подменяется в тестах
	codexApproved      codexApprovals  // «да» на окно из файла одобрений
	codexUserRef       userRefResolver // реплика по ссылке tl для approve; nil — tl
	codexNote          codexNoter      // строка исхода в тикет
	codexApprovalOpen  func(string, int, os.FileMode) (*os.File, error)
	codexApprovalWrite func(*os.File, []byte) (int, error)
	sigSource          sigguardSource
	sigSend            sigguardSender
	sigJobs            *cpuwatch.Jobs
	sigPause           func(context.Context, time.Duration) bool
	sigAlive           func() (map[string]session.Info, error)
	now                func() time.Time
	bootTime           func() (time.Time, error)
	bootID             func() (string, error)
	quietRuntime       *quietRuntime
	pressureAlerts     *pressureAlerts
	benchIO            benchBackend
	sudoJournalSource  func(context.Context, string, string, ...string) ([]journalRecord, error)
	saidModel          func(string, string) said.Model
	saidWorker         string
}

type quietRuntime struct {
	mu        sync.RWMutex
	afterBoot time.Duration
	overload  string // [quiet] overload
	warnedAt  map[string]time.Time
}

func main() {
	lg := journal.New()
	home, err := os.UserHomeDir()
	if err != nil {
		lg.Error("aguard: домашняя папка", "err", err)
		os.Exit(1)
	}
	a := &app{
		home:          home,
		cfgPath:       config.Path(home),
		stateDir:      filepath.Join(home, ".local", "state", "aguard"),
		projects:      filepath.Join(home, ".claude", "projects"),
		reg:           session.ForHome(home),
		uid:           os.Getuid(),
		log:           lg,
		quietRuntime:  &quietRuntime{afterBoot: 45 * time.Minute, overload: config.QuietOverload},
		cpuDetails:    &cpuDetailBuffer{},
		out:           os.Stdout,
		units:         systemdUnits{},
		codexRead:     readCodex,
		codexConsume:  consumeCodex,
		codexApproved: defaultCodexApprovals(),
		codexNote:     noteTicket,
	}
	if _, err := a.refreshGraftExecutable(); err != nil {
		lg.Warn("graft executable identity unavailable", "err", err)
	}
	a.strayRead = a.readStrays
	if len(os.Args) < 2 {
		usage()
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	cmd := os.Args[1]
	err = a.dispatch(ctx, cmd, os.Args[2:])
	if code, ok := exitStatus(err); ok {
		stop()
		os.Exit(code)
	}
	if err != nil {
		lg.Error("aguard "+cmd, "err", err)
		stop()
		os.Exit(1)
	}
}

func (a *app) dispatch(ctx context.Context, cmd string, args []string) error {
	switch cmd {
	case "run":
		return a.run(ctx)
	case "orphans":
		return a.orphansCmd(ctx, args)
	case "tmp":
		return a.tmpCmd(ctx, args)
	case "track":
		return a.trackCmd(args)
	case "memory":
		return a.memoryCmd(args)
	case "restart":
		return a.restartCmd(args)
	case "waits":
		return a.waitsCmd(args)
	case "compact":
		return a.compactCmd(args)
	case "disk":
		return a.diskCmd(ctx, args)
	case "said":
		return a.saidCmd(ctx, args)
	case "bgtask":
		return a.bgtaskCmd(args)
	case "agentwaits":
		return a.agentwaitsCmd(args)
	case "cpu":
		return a.cpuCmd(ctx, args)
	case "io":
		return a.ioCmd(ctx, args)
	case "gui":
		return a.guiCmd(ctx, args)
	case "remote":
		return a.remoteCmd(args)
	case "codex":
		return a.codexCmd(ctx, args)
	case "quiet":
		return a.quietCmd(args)
	case "config":
		return a.configCmd(args)
	case "guide":
		return a.guideCmd(args)
	default:
		return a.dispatchLate(ctx, cmd, args)
	}
}

func (a *app) dispatchLate(ctx context.Context, cmd string, args []string) error {
	switch cmd {
	case "rm":
		return a.rmCmd(ctx, args)
	case "queue":
		return a.queueCmd(ctx, args)
	case "transcript-rotate":
		return a.transcriptRotateCmd(ctx, args)
	case "forkguard":
		return a.forkguardCmd(ctx, args)
	case "night":
		return a.nightCmd(ctx, args)
	case "liveness":
		return a.livenessCmd(args)
	case "report":
		return a.reportCmd(args)
	case "limit-reset-check":
		return a.limitResetCheck(args, time.Now())
	default:
		usage()
		return nil
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, `использование:
  aguard run
  aguard rm [флаги] PATH...                         пакетное удаление с ожиданием давления; только ваш HOME, /tmp, /var/tmp
  aguard forkguard run [-for duration] | tick
  aguard guide [вид|наблюдатель]
  aguard orphans tick [-dry-run] [-min-dead 0s]
  aguard tmp tick [-dry-run] | report [-since 24h] | send-test [-to lead] [-dry-run]
  aguard track check
  aguard memory tick [-dry-run] | report [-since 168h] | evictors [-since 24h] [-top 15] [-json]
  aguard memory ceiling [размер] | --default
  aguard restart ask -pid N [-name имя]
  aguard restart wave [-clear [-why TEXT]]              волна перезапусков на новую версию Claude Code; -clear — снять остановку, когда исправление установлено
  aguard waits tick [-dry-run] | report [-since 24h]
  aguard compact tick [-dry-run] | report [-since 168h] [-json] [-at время RFC3339]   цена — % недели $100 Claude
  aguard disk tick [-dry-run] | retro [-days 7] | traces [-all] | report [-since 168h]
  aguard said supersede -ref REF [-why TEXT] | tick [-dry-run] | report [-since 168h]   цена — % недели $100 по каждому поставщику
  aguard said status [-max 30m] [-json]                 отставание said.tsv; код 3 — проход старше max или не было, режим не write, реплика ждёт дольше max, транскрипт не прочитан
  aguard bgtask tick [-dry-run]
  aguard agentwaits tick [-dry-run] | report [-json] [-window week]
  aguard cpu tick [-dry-run]
  aguard cpu underload                              один замер недогрузки каждой машины: порог, живые талоны graft, решение; ничего не слать
  aguard cpu past-load [-admissions F] [-stats F] [-since T] [-until T]
  aguard io report [-since 24h] [-until время] [-who подстрока] [-min 0] [-json] [-file сводки]   прошлые фризы: случаи, виновники
  aguard io journal-lag -from RFC3339 -to RFC3339 [-json]   задержки строк журнала
  aguard io route [-since 168h] [-v] [-file сводки]   маршрут случаев: письма хозяевам и лиду, тикеты; рядом — прежняя рассылка
  aguard io now [-json] | series [-since 1h] [-json] | profiles [-kind вид] [-since 7d] [-json]   из службы: сейчас, посекундный ряд, профили задач
  aguard io bench --variant 'A: <команда>' --variant 'B: <команда>' [--file <проба>] [--runs 3] [--cap 30M] [--dirty-floor 4M] [--unthrottled] [--run-timeout 60s] [--prep-timeout 60s] [--prep-stall 1s] [--wait 0]   сравнение IO в чистом старте
  aguard io record [-for 30s] [-dir папка] | dump | at время [-window 2m] [-dir папка]   ручные снимки: at читает только их — прошлый фриз смотреть через io report и io series
  aguard gui watch -for 10s [-dir папка] [-pid имя=PID]… | report [-since 24h] [-json] [-dir папка]
  aguard io import [-dir папка] [-remove] [-out файл]   снимки событий прежнего наблюдателя — в сводки, при остановленной службе
  aguard night tick [-dry-run]
  aguard liveness tick [-dry-run]
  aguard codex tick [-dry-run] | approve --account work|personal --said '<реплика>'
  aguard transcript-rotate -dry-run [-act] [-n N]      отчёт о совпадении закрытых транскриптов с базой; с -act или при mode = "act" — что ушло бы в корзину и почему остальное осталось
  aguard transcript-rotate -restore <id или путь>      вернуть сессию из корзины на прежнее место
  aguard config check [-file путь]                 проверка настройки
  aguard quiet [on --until время [--why текст] [--by имя] | off]
  aguard queue tick [-dry-run] | report [-since 168h] [-json]
  aguard queue pause --by имя [--reason "слова пользователя"] [--until срок] | resume --by имя | paused   без срока — до конца начатого; --until — только срок из слов пользователя
  aguard report [-json] [-at время RFC3339]
  aguard limit-reset-check --account почта --since время RFC3339 [--history путь]   сброс лимита: расход в % недели $100 учётки Claude; код 0 есть, 1 нет, 2 ошибка входа`)
	os.Exit(2)
}

// sub — подкоманда наблюдателя и её аргументы.
func sub(args []string) (string, []string) {
	if len(args) == 0 {
		usage()
	}
	return args[0], args[1:]
}

// parse разбирает флаги подкоманды; -h и --help — справка в stdout, код 0; ошибка — текст ошибки и справка, код 2.
func parse(fl *flag.FlagSet, args []string) {
	fl.SetOutput(io.Discard)
	if err := fl.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fl.SetOutput(os.Stdout)
			fl.Usage()
			os.Exit(0)
		}
		fmt.Fprintf(os.Stderr, "aguard %s: %v\n", fl.Name(), err)
		fl.SetOutput(os.Stderr)
		fl.PrintDefaults()
		os.Exit(2)
	}
}

func (a *app) closeWatcher(mw *memwatch.Watcher) {
	if err := mw.Close(); err != nil {
		a.log.Warn("aguard memory: закрытие", "err", err)
	}
}

// config — настройка с диска. Негодная службу не останавливает: действует последняя годная, об ошибке пишется письмо.
func (a *app) config() (config.Config, error) {
	c, err := config.Load(a.cfgPath, a.home, a.uid)
	if err == nil {
		a.configKept.set(&c)
		a.setQuietWindow(c.Quiet.AfterBoot.D())
		a.setOverloadWindow(c.Quiet.Overload)
		return c, nil
	}
	good, report := a.configKept.instead(err.Error(), a.currentTime())
	if good == nil {
		a.setQuietWindow(0)
		a.quietBootWarning("config", fmt.Errorf("конфиг: %w", err))
		return c, err
	}
	if report {
		a.reportConfigFailure(good, err)
	}
	return *good, nil
}

// setQuietWindow запоминает окно тишины после загрузки. quietRuntime создаёт
// конструктор app: ленивое создание здесь гонялось бы с config() из других
// горутин (сокет io report), поэтому без него окно не запоминается.
func (a *app) setQuietWindow(d time.Duration) {
	if a.quietRuntime == nil {
		return
	}
	a.quietRuntime.mu.Lock()
	a.quietRuntime.afterBoot = d
	a.quietRuntime.mu.Unlock()
}

// setOverloadWindow запоминает ночное окно; при сбое чтения конфига действует прежнее.
func (a *app) setOverloadWindow(window string) {
	if a.quietRuntime == nil {
		return
	}
	a.quietRuntime.mu.Lock()
	a.quietRuntime.overload = window
	a.quietRuntime.mu.Unlock()
}

func (a *app) overloadWindow() string {
	if a.quietRuntime == nil {
		return ""
	}
	a.quietRuntime.mu.RLock()
	defer a.quietRuntime.mu.RUnlock()
	return a.quietRuntime.overload
}

// overloadQuiet — идёт ночное окно: письма о перегрузке и фризах (guide.Letter.Overload) молчат.
func (a *app) overloadQuiet(now time.Time) bool { return prune.InWindow(a.overloadWindow(), now) }

func (a *app) loadQuietConfig() error {
	_, err := a.config()
	return err
}

func (a *app) currentTime() time.Time {
	if a.now != nil {
		return a.now()
	}
	return time.Now()
}

func (a *app) systemBootTime() (time.Time, error) {
	if a.bootTime != nil {
		return a.bootTime()
	}
	return proc.BootTime(procRoot)
}

func (a *app) systemBootID() (string, error) {
	if a.bootID != nil {
		return a.bootID()
	}
	b, err := os.ReadFile(filepath.Join(procRoot, "sys", "kernel", "random", "boot_id"))
	if err != nil {
		return "", fmt.Errorf("чтение /proc/sys/kernel/random/boot_id: %w", err)
	}
	id := strings.TrimSpace(string(b))
	if id == "" {
		return "", fmt.Errorf("пустой /proc/sys/kernel/random/boot_id")
	}
	return id, nil
}

func (a *app) quietWindow() time.Duration {
	if a.quietRuntime == nil {
		return 0
	}
	a.quietRuntime.mu.RLock()
	defer a.quietRuntime.mu.RUnlock()
	return a.quietRuntime.afterBoot
}

func (a *app) quietBootWarning(reason string, err error) {
	now := a.currentTime()
	rt := a.quietRuntime
	if rt == nil {
		a.log.Warn("aguard тихо: окно после загрузки недоступно", "err", err)
		return
	}
	rt.mu.Lock()
	if rt.warnedAt == nil {
		rt.warnedAt = map[string]time.Time{}
	}
	last := rt.warnedAt[reason]
	if !last.IsZero() && now.Sub(last) >= 0 && now.Sub(last) < 10*time.Minute {
		rt.mu.Unlock()
		return
	}
	rt.warnedAt[reason] = now
	rt.mu.Unlock()
	a.log.Warn("aguard тихо: окно после загрузки недоступно", "err", err)
}

func (a *app) logQuietStartup() {
	quiet, active, err := a.readQuiet()
	if err != nil || !active || !quiet.BootActive {
		return
	}
	if quiet.BootWindow {
		a.log.Info("тихо после загрузки до " + quiet.Until.Local().Format("2006-01-02 15:04:05 MST"))
		return
	}
	a.log.Info("тихо после загрузки: действует явная тишина до " + quiet.Until.Local().Format("2006-01-02 15:04:05 MST"))
}

func (a *app) dir(name string) string { return filepath.Join(a.stateDir, name) }

// watcher — наблюдатель демона: проход и пауза до следующего из конфига.
type watcher struct {
	name  string
	pass  func(ctx context.Context, cfg *config.Config) error
	every func(cfg *config.Config) time.Duration
}

func startTrackLoops(wg *sync.WaitGroup, ctx context.Context, a *app, instances []track.Config) {
	if len(instances) == 0 {
		return
	}
	wg.Go(func() { a.trackLoop(ctx, &instances[0], trackRetry) })
	startTrackLoops(wg, ctx, a, instances[1:])
}

func startWatcherLoops(wg *sync.WaitGroup, ctx context.Context, a *app, watchers []watcher) {
	if len(watchers) == 0 {
		return
	}
	wg.Go(func() { a.loop(ctx, watchers[0]) })
	startWatcherLoops(wg, ctx, a, watchers[1:])
}

// run — демон: наблюдатели в своих горутинах. Конфиг перечитывается каждый
// проход; не прочитался — проход пропускается (по неизвестным правилам ничего
// не делаем), пауза — по умолчанию.
func (a *app) run(ctx context.Context) error {
	started := time.Now()
	a.configKept = &configKept{}
	// SIGUSR2 делает ручной снимок буфера; подписка до старта наблюдателей. SIGUSR1 пишет профиль кучи
	// (heapLoop); подписка, а не signal.Ignore — игнор унаследовали бы дочерние процессы.
	usr1, usr2 := make(chan os.Signal, 1), make(chan os.Signal, 1)
	signal.Notify(usr1, syscall.SIGUSR1)
	defer signal.Stop(usr1)
	signal.Notify(usr2, syscall.SIGUSR2)
	defer signal.Stop(usr2)
	for _, n := range []string{"orphans", "tmp", "memory", "ceiling", "waits", "agentwaits", "compact", "disk", "claude-tmp", "said", "bgtask", "cpu", "io", "gui", "remote", "codex", "transcript-rotate", "queue", "night", "liveness", "sigguard", "activity", "restart"} {
		if err := os.MkdirAll(a.dir(n), 0o700); err != nil {
			return fmt.Errorf("папка состояния: %w", err)
		}
	}
	mw := memwatch.NewWatcher(a.reg)
	defer a.closeWatcher(mw)
	judge := restart.NewJudge(a.home) // общий разбор транскриптов для ответов cl и сжатия
	judge.Wave = a.newWave(false)
	initialCfg := config.Default(a.home)
	if loadedCfg, err := a.config(); err != nil {
		a.log.Warn("aguard restart: кеш будет сохраняться с интервалом по умолчанию", "err", err)
	} else {
		initialCfg = loadedCfg
	}
	if err := judge.LoadScanCache(filepath.Join(a.dir("restart"), "state.json"), time.Now()); err != nil {
		a.log.Warn("aguard restart: кеш разбора не загружен", "err", err)
	}
	a.resources = &resourceMonitor{}
	a.resources.store.Dir = a.dir("resources")
	defer a.saveResources()
	ws := a.watchers(mw, judge)
	a.act = activity.New(a.dir("activity"), time.Now())
	a.note("aguard", activity.KindStart, "", "", 0, "")
	if _, err := a.config(); err != nil {
		a.log.Debug("aguard: конфиг недоступен; окно после загрузки отключено", "err", err)
	}
	a.logQuietStartup()
	if ctx.Err() != nil {
		return nil
	}
	var wg sync.WaitGroup
	wg.Go(func() { a.restartServe(ctx, judge) })
	wg.Go(func() { a.ioLoop(ctx, usr2) })
	wg.Go(func() { a.heapLoop(ctx, usr1) })
	wg.Go(func() { a.hwmLoop(ctx, filepath.Join(procRoot, "self", "status")) })
	wg.Go(func() { a.guiLoop(ctx) })
	wg.Go(func() { a.sigguardLoop(ctx) })
	wg.Go(func() { a.ceilingLoop(ctx) })
	insts := a.trackInstances()
	a.trackMode = &trackModeState{}
	a.trackShared = track.NewSharedTombs(2*time.Minute, a.log, a.openTrackConnector)
	wg.Go(func() { a.selinuxLoop(ctx) }) // после trackShared: вышедшего виновника он ищет там
	startTrackLoops(&wg, ctx, a, insts)
	startWatcherLoops(&wg, ctx, a, ws)
	wg.Go(func() { a.flushLoop(ctx) })
	wg.Go(func() { a.restartScanCacheLoop(ctx, judge, initialCfg.Restart.ScanCacheInterval.D()) })
	wg.Wait()
	if err := judge.SaveScanCache(time.Now()); err != nil {
		a.log.Error("aguard restart: кеш разбора не сохранён", "err", err)
	}
	a.flush() // остановка: несохранённое — в файл
	a.logRunSummary(started)
	return nil
}

func (a *app) restartScanCacheLoop(ctx context.Context, judge *restart.Judge, interval time.Duration) {
	if interval <= 0 {
		interval = 5 * time.Minute
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := judge.SaveScanCache(time.Now()); err != nil {
				a.log.Warn("aguard restart: кеш разбора не сохранён", "err", err)
			}
		}
	}
}

// watchers — наблюдатели демона по кругу; каждому нужна строка в reportSpecs.
func (a *app) watchers(mw *memwatch.Watcher, judge *restart.Judge) []watcher {
	return []watcher{
		{"orphans", func(ctx context.Context, c *config.Config) error { return a.orphansRound(ctx, &c.Orphans, false) },
			func(c *config.Config) time.Duration { return c.Orphans.Interval.D() }},
		{"tmp", func(ctx context.Context, c *config.Config) error { return a.tmpRoundContext(ctx, &c.Tmp, false) },
			func(c *config.Config) time.Duration { return c.Tmp.Interval.D() }},
		{"agent-writes", func(_ context.Context, c *config.Config) error {
			return a.agentWritesRound(a.currentTime(), c.AgentWrites, c.Disk.Traces)
		},
			func(c *config.Config) time.Duration { return c.AgentWrites.Interval.D() }},
		{"memory", func(_ context.Context, c *config.Config) error { return a.memoryRound(mw, &c.Memory, false) },
			func(c *config.Config) time.Duration { return c.Memory.Interval.D() }},
		{"waits", func(_ context.Context, c *config.Config) error { return a.waitsRound(&c.Waits, false) },
			func(c *config.Config) time.Duration { return c.Waits.Interval.D() }},
		{"agentwaits", func(_ context.Context, c *config.Config) error { return a.agentwaitsRound(&c.Agentwaits, false) },
			func(c *config.Config) time.Duration { return c.Agentwaits.Interval.D() }},
		{"compact", func(_ context.Context, c *config.Config) error { return a.compactRound(judge, c, false) },
			func(c *config.Config) time.Duration { return c.Compact.Interval.D() }},
		{"disk", func(ctx context.Context, c *config.Config) error { return a.diskRound(ctx, c) },
			func(c *config.Config) time.Duration { return c.Disk.Interval.D() }},
		{"btrfs", func(ctx context.Context, c *config.Config) error { return a.btrfsRound(ctx, c) },
			func(c *config.Config) time.Duration { return c.Btrfs.Interval.D() }},
		{"claude-tmp", func(ctx context.Context, c *config.Config) error { return a.claudeTmpRound(ctx, c) },
			func(*config.Config) time.Duration { return 10 * time.Minute }},
		{"agent-data", func(ctx context.Context, c *config.Config) error { return a.agentDataRound(ctx, c) },
			func(*config.Config) time.Duration { return 10 * time.Minute }},
		{"said", func(ctx context.Context, c *config.Config) error { return a.saidRound(ctx, c, false) },
			func(c *config.Config) time.Duration { return c.Said.Interval.D() }},
		{"bgtask", func(_ context.Context, c *config.Config) error { return a.bgtaskRound(&c.Bgtask, false) },
			func(c *config.Config) time.Duration { return c.Bgtask.Interval.D() }},
		{"cpu", a.resourceCPURound,
			func(c *config.Config) time.Duration { return c.Cpu.Interval.D() }},
		{"remote", func(_ context.Context, c *config.Config) error { return a.remoteRound(&c.Remote, false, "", false) },
			func(c *config.Config) time.Duration { return c.Remote.Interval.D() }},
		{"codex", func(ctx context.Context, c *config.Config) error { return a.codexRound(ctx, &c.Codex, false) },
			func(c *config.Config) time.Duration { return a.codexEvery(&c.Codex) }},
		{"transcript-rotate", func(ctx context.Context, c *config.Config) error { return a.transcriptRotateRound(ctx, *c) }, a.transcriptRotateEvery},
		{"queue", func(ctx context.Context, c *config.Config) error { return a.queueRound(ctx, c, judge, false) },
			func(c *config.Config) time.Duration { return c.Queue.Interval.D() }},
		{"night", func(ctx context.Context, c *config.Config) error {
			return errors.Join(a.waveLetter(c, time.Now()), a.nightRound(ctx, &c.Night, false))
		},
			func(c *config.Config) time.Duration { return c.Night.Interval.D() }},
		{"liveness", func(_ context.Context, c *config.Config) error { return a.livenessRound(&c.Liveness, false) },
			func(c *config.Config) time.Duration { return c.Liveness.Interval.D() }},
	}
}

func (a *app) loop(ctx context.Context, w watcher) {
	for {
		pause := a.safePass(ctx, w)
		select {
		case <-ctx.Done():
			return
		case <-time.After(pause):
		}
	}
}

// safePass — один проход наблюдателя; паника пишется в журнал и не роняет
// остальных наблюдателей.
func (a *app) safePass(ctx context.Context, w watcher) (pause time.Duration) {
	def := config.Default(a.home)
	pause = w.every(&def)
	defer func() {
		if r := recover(); r != nil {
			a.log.Error("aguard "+w.name+": паника в проходе", "panic", r, "stack", string(debug.Stack()))
			a.note(w.name, activity.KindPanic, fmt.Sprint(r), "", 0, "")
		}
	}()
	a.note(w.name, activity.KindPass, "", "", 0, "")
	cfg, err := a.config()
	if err != nil {
		a.log.Error("aguard "+w.name+": конфиг, проход пропущен", "err", err)
		a.note(w.name, activity.KindConfigSkipped, "", "", 0, "")
		return pause
	}
	if err := w.pass(ctx, &cfg); err != nil {
		a.log.Error("aguard "+w.name+": проход", "err", err)
		a.note(w.name, activity.KindPassFailed, "", "", 0, "")
	}
	return w.every(&cfg)
}
