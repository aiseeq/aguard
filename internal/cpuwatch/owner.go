package cpuwatch

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/aiseeq/aguard/internal/graftowner"
	"github.com/aiseeq/aguard/internal/procscan"
	"github.com/aiseeq/akit/v2/proc"
)

// Виды владельца нагрузки.
const (
	KindSession = "сессия" // сама сессия и её дети
	KindWorker  = "боец"   // боец worker: unit worker-* на ноуте, scope worker-* на PC
	KindFarm    = "ферма"  // ферма llmark: scope farm-*
	KindSystem  = "система"
	KindDocker  = "контейнер" // контейнер docker: system.slice/docker-<id>.scope
	KindOther   = "прочее"
)

// farmMaster — хозяин фермы llmark (`~/git/llmark/tool/cmd/farm`).
const farmMaster = "llmark-master"

// Owner — чья нагрузка. Master пуст — писать некому (система, рабочий стол, неизвестный unit), только сводка лиду.
type Owner struct {
	Master     string
	Kind       string
	Label      string // задание бойца, unit, процесс
	GraftHeavy bool   // нагрузка из scope graft-heavy
}

// Job — задание worker (~/.local/state/worker/<id>/job.json).
type Job struct {
	ID      string    `json:"id"`
	Dir     string    `json:"dir"`
	Task    string    `json:"task"`
	Master  string    `json:"master"`
	Unit    string    `json:"unit"` // unit бойца на ноуте без .service; повтор — <unit>-<n>.service
	Created time.Time `json:"created"`
	Pid     int       `json:"pid"` // процесс worker; Owner.Pid ниже — pid сессии-запускателя
	Ended   time.Time `json:"-"`   // из status.json, отсутствует у незавершённого задания
	// Owner — сессия, запустившая бойца (worker run); nil — задание старше поля.
	Owner *JobOwner `json:"owner"`
}

// JobOwner — запустившая задание сессия: pid и время старта процесса (поле 22 /proc/<pid>/stat, как procStart
// реестра сессий), имя — на момент запуска.
type JobOwner struct {
	Pid   int    `json:"pid"`
	Start string `json:"start"`
	Name  string `json:"name"`
}

// Jobs — задания worker по папке состояния; читаются по мере надобности.
type Jobs struct {
	Dir          string
	Units        []string        // папки cgroup, где systemd держит unit бойцов (app.slice и agents.slice user@): живой unit — папка в одной из них
	ProcRoot     string          // /proc; пустое значение означает /proc
	JobJSONReads int             // число прочитанных job.json (для диагностики стоимости поиска)
	byID         map[string]*Job // nil — задания нет
	all          []*Job          // живые задания папки, прочитанные ByTree
	read         bool
	byDir        map[string]*Job
	dirRead      bool
	byPid        map[int][]*Job
	pidScanned   map[int]map[string]bool
	jobDirs      []os.DirEntry
	jobDirsRead  bool
	jobDirsErr   error
}

// ByPidBorn ищет задания процесса worker, подходящие по времени рождения записи.
// ReadDir выполняется один раз на Jobs; job.json читается только у папок в окне [born-7d, born].
// Задание старше семи суток от born намеренно не находится и остаётся обычной записью для лида.
func (j *Jobs) ByPidBorn(pid int, born time.Time) (*Job, error) {
	if err := j.readPidJobDirs(); err != nil {
		return nil, err
	}
	if j.pidScanned[pid] == nil {
		j.pidScanned[pid] = map[string]bool{}
	}
	// Сбой чтения части кандидатов идёт в ответ вместе с найденным среди прочитанных.
	err := j.scanPidCandidates(pid, born)
	return j.bestPidJob(pid, born), err
}

func (j *Jobs) readPidJobDirs() error {
	if j.byPid == nil {
		j.byPid = map[int][]*Job{}
		j.pidScanned = map[int]map[string]bool{}
	}
	if !j.jobDirsRead {
		j.jobDirsRead = true
		j.jobDirs, j.jobDirsErr = os.ReadDir(j.Dir)
		if errors.Is(j.jobDirsErr, fs.ErrNotExist) {
			j.jobDirsErr = nil
		}
	}
	if j.jobDirsErr != nil {
		return fmt.Errorf("задания worker: %w", j.jobDirsErr)
	}
	return nil
}

func (j *Jobs) scanPidCandidates(pid int, born time.Time) error {
	candidates := j.pidJobCandidates(pid, born)
	slices.SortFunc(candidates, func(a, b jobDirTime) int { return b.created.Compare(a.created) })
	// Ошибка одного задания не обрывает минуту: ошибка уходит в ответ, совпадение сохраняется.
	var errs []error
	for start := 0; start < len(candidates); {
		minute := candidates[start].created
		// byPid может содержать подходящее задание из прежней записи того же pid с другим Born.
		// Оно задаёт нижнюю границу поиска, но кандидаты его минуты всё равно надо дочитать.
		if best := j.bestPidJob(pid, born); best != nil {
			bestMinute, ok := jobDirMinute(best.ID, born)
			if ok && minute.Before(bestMinute) {
				break
			}
		}
		end := pidMinuteEnd(candidates, start)
		errs = append(errs, j.scanPidCandidateMinute(pid, candidates[start:end])...)
		start = end
	}
	return errors.Join(errs...)
}

func (j *Jobs) pidJobCandidates(pid int, born time.Time) []jobDirTime {
	var candidates []jobDirTime
	for _, ent := range j.jobDirs {
		if !ent.IsDir() || j.pidScanned[pid][ent.Name()] {
			continue
		}
		created, ok := jobDirMinute(ent.Name(), born)
		if !ok || created.After(born) || created.Before(born.Add(-7*24*time.Hour)) {
			continue
		}
		candidates = append(candidates, jobDirTime{name: ent.Name(), created: created})
	}
	return candidates
}

func pidMinuteEnd(candidates []jobDirTime, start int) int {
	end := start + 1
	for end < len(candidates) && sameJobMinute(candidates[end].created, candidates[start].created) {
		end++
	}
	return end
}

func (j *Jobs) scanPidCandidateMinute(pid int, candidates []jobDirTime) []error {
	var errs []error
	for _, candidate := range candidates {
		if err := j.scanPidCandidate(pid, candidate); err != nil {
			errs = append(errs, err)
		}
	}
	return errs
}

func (j *Jobs) scanPidCandidate(pid int, candidate jobDirTime) error {
	j.pidScanned[pid][candidate.name] = true
	if _, cached := j.byID[candidate.name]; !cached {
		j.JobJSONReads++
	}
	job, err := j.get(candidate.name) // общий кеш прохода: другой pid того же прохода не читает job.json заново
	if err != nil {
		return err
	}
	if job == nil || job.Pid != pid {
		return nil
	}
	if err := j.readStatusEnded(candidate.name, job); err != nil {
		// Сохраняем атрибуцию как незавершённую: WorkerByPid признает её живой,
		// только пока процесс существует и его comm равен worker. Ошибку отдаём вызывающему.
		j.byPid[pid] = append(j.byPid[pid], job)
		return err
	}
	j.byPid[pid] = append(j.byPid[pid], job)
	return nil
}

func (j *Jobs) readStatusEnded(id string, job *Job) error {
	status, err := os.ReadFile(filepath.Join(j.Dir, id, "status.json"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("статус задания worker %s: %w", id, err)
	}
	var v struct {
		Ended time.Time `json:"ended"`
	}
	if err := json.Unmarshal(status, &v); err != nil {
		return fmt.Errorf("статус задания worker %s: %w", id, err)
	}
	job.Ended = v.Ended
	return nil
}

func sameJobMinute(a, b time.Time) bool {
	return a.Year() == b.Year() && a.Month() == b.Month() && a.Day() == b.Day() && a.Hour() == b.Hour() && a.Minute() == b.Minute()
}

func (j *Jobs) bestPidJob(pid int, born time.Time) *Job {
	var best *Job
	for _, job := range j.byPid[pid] {
		end := job.Ended
		if end.IsZero() {
			end = time.Now()
		}
		if !born.Before(job.Created) && !born.After(end) && (best == nil || job.Created.After(best.Created)) {
			best = job
		}
	}
	return best
}

type jobDirTime struct {
	name    string
	created time.Time
}

func jobDirMinute(name string, ref time.Time) (time.Time, bool) {
	if len(name) < 10 || name[4] != '-' || name[9] != '-' {
		return time.Time{}, false
	}
	for _, i := range []int{0, 1, 2, 3, 5, 6, 7, 8} {
		if name[i] < '0' || name[i] > '9' {
			return time.Time{}, false
		}
	}
	month, err1 := strconv.Atoi(name[:2])
	day, err2 := strconv.Atoi(name[2:4])
	hour, err3 := strconv.Atoi(name[5:7])
	minute, err4 := strconv.Atoi(name[7:9])
	if err1 != nil || err2 != nil || err3 != nil || err4 != nil {
		return time.Time{}, false
	}
	if month < 1 || month > 12 || day < 1 || day > 31 || hour > 23 || minute > 59 {
		return time.Time{}, false
	}
	// Год — по местному времени, как и имя папки: born в UTC 31.12 23:30 — уже 1 января по-местному.
	created := time.Date(ref.In(time.Local).Year(), time.Month(month), day, hour, minute, 0, 0, time.Local)
	if int(created.Month()) != month || created.Day() != day {
		return time.Time{}, false
	}
	if created.After(ref) {
		created = created.AddDate(-1, 0, 0)
	}
	return created, true
}

func (j *Jobs) get(id string) (*Job, error) {
	if j.byID == nil {
		j.byID = map[string]*Job{}
	}
	if v, ok := j.byID[id]; ok {
		return v, nil
	}
	v, err := readJob(filepath.Join(j.Dir, id, "job.json"))
	if err != nil {
		return nil, err
	}
	j.byID[id] = v
	return v, nil
}

// ByID — задание по id (имя его папки, env WORKER_JOB бойца); нет — nil.
func (j *Jobs) ByID(id string) (*Job, error) { return j.get(id) }

// ByIDWithStatus возвращает задание вместе с временем окончания из status.json.
// Отсутствующий status.json или поле ended означает, что задание не завершено.
func (j *Jobs) ByIDWithStatus(id string) (*Job, error) {
	job, err := j.get(id)
	if err != nil || job == nil {
		return job, err
	}
	if err := j.readStatusEnded(id, job); err != nil {
		return nil, err
	}
	return job, nil
}

// ByDir находит живые и завершённые задания с точным dir и берёт самое новое.
func (j *Jobs) ByDir(dir string) (*Job, error) {
	var scanErr error
	if !j.dirRead {
		j.dirRead = true
		j.byDir = map[string]*Job{}
		ents, err := os.ReadDir(j.Dir)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			scanErr = fmt.Errorf("задания worker: %w", err)
		}
		now := time.Now()
		for _, e := range ents {
			if !recentJobDir(e.Name(), now) || !e.IsDir() {
				continue
			}
			v, err := j.get(e.Name())
			if err != nil {
				scanErr = errors.Join(scanErr, err)
				continue
			}
			if v != nil {
				d := filepath.Clean(v.Dir)
				if prev := j.byDir[d]; prev == nil || v.Created.After(prev.Created) {
					j.byDir[d] = v
				}
			}
		}
	}
	return j.byDir[filepath.Clean(dir)], scanErr
}

// recentJobDir распознаёт префикс MMDD-HHMM- и оставляет задания последних семи суток.
// Для даты без года берётся ближайшее прошедшее в локальном времени вхождение.
func recentJobDir(name string, now time.Time) bool {
	if len(name) < 10 || name[4] != '-' || name[9] != '-' {
		return false
	}
	for _, i := range []int{0, 1, 2, 3, 5, 6, 7, 8} {
		if name[i] < '0' || name[i] > '9' {
			return false
		}
	}
	month := int(name[0]-'0')*10 + int(name[1]-'0')
	day := int(name[2]-'0')*10 + int(name[3]-'0')
	hour := int(name[5]-'0')*10 + int(name[6]-'0')
	minute := int(name[7]-'0')*10 + int(name[8]-'0')
	if month < 1 || month > 12 || day < 1 || day > 31 || hour > 23 || minute > 59 {
		return false
	}
	var created time.Time
	for _, year := range []int{now.Year(), now.Year() - 1} {
		candidate := time.Date(year, time.Month(month), day, hour, minute, 0, 0, now.Location())
		if int(candidate.Month()) != month || candidate.Day() != day {
			continue
		}
		if !candidate.After(now) && candidate.After(created) {
			created = candidate
		}
	}
	return !created.IsZero() && now.Sub(created) <= 7*24*time.Hour
}

// readJob — задание из job.json; файла нет (папка не задания или задание убрано) — nil.
func readJob(path string) (*Job, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil //nolint:return-nil-error // не задание: папка без job.json или задание уже убрано — владельца нет
	}
	if err != nil {
		return nil, fmt.Errorf("задание worker: %w", err)
	}
	var v Job
	if err := json.Unmarshal(b, &v); err != nil {
		return nil, fmt.Errorf("задание worker %s: %w", path, err)
	}
	if v.Master == "" {
		return nil, nil //nolint:return-nil-error // старое задание без мастера: писать некому
	}
	return &v, nil
}

// ByUnit — задание по unit бойца на ноуте: worker-<id>.service, повтор — worker-<id>-<n>.service.
func (j *Jobs) ByUnit(unit string) (*Job, error) {
	for _, id := range JobIDs(unit) {
		if v, err := j.get(id); v != nil || err != nil {
			return v, err
		}
	}
	return nil, nil
}

// LiveJobs перечисляет задания, у которых сейчас работает unit бойца. job.json читается только
// для id, полученных из живых worker-job/worker-round unit.
func (j *Jobs) LiveJobs() ([]*Job, error) {
	live, err := liveUnits(j.Units)
	if err != nil {
		return nil, err
	}
	ids := map[string]bool{}
	for unit := range live {
		for _, id := range JobIDs(unit + ".service") {
			ids[id] = true
		}
	}
	var jobs []*Job
	var errs []error
	for _, id := range slices.Sorted(maps.Keys(ids)) {
		if _, cached := j.byID[id]; !cached {
			j.JobJSONReads++
		}
		job, err := j.get(id)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if job != nil && job.Unit != "" && unitLive(live, job.Unit) {
			jobs = append(jobs, job)
		}
	}
	return jobs, errors.Join(errs...)
}

// Службы самого worker (llmark tool/cmd/worker): unit worker-*, но не боец.
const (
	settleUnit = "worker-settle" // подводит итоги заданий, settle.go
	pruneUnit  = "worker-prune"  // убирает старые задания по сроку, prune.go
)

// JobIDs — id задания (папка в состоянии worker) по unit бойца на ноуте, по порядку проб. Имена unit — llmark
// tool/cmd/worker/job.go jobUnit и roundUnit (с 12.11 3ab3552): worker-job-<id>.service — id; заход
// worker-round-<id>-<n>.service — id без хвоста -<n>. Прежний вид worker-<id>.service и повтор worker-<id>-<n>.service —
// сначала имя целиком (у задания бывает число на конце: 1110-1118-2026-11-10), потом без хвоста -<n>. Не unit бойца
// (нет префикса worker-, служба самого worker) — nil.
func JobIDs(unit string) []string {
	// worker-io-<pid>.scope содержит pid процесса, а не id папки задания.
	if strings.HasSuffix(unit, ".scope") {
		return nil
	}
	unit = strings.TrimSuffix(UnescapeUnit(unit), ".service")
	id, ok := strings.CutPrefix(unit, "worker-")
	if !ok || unit == settleUnit || unit == pruneUnit || id == "" {
		return nil
	}
	if job, ok := strings.CutPrefix(id, "job-"); ok && job != "" {
		return []string{job}
	}
	if round, ok := strings.CutPrefix(id, "round-"); ok {
		if i := strings.LastIndexByte(round, '-'); i > 0 && isPid(round[i+1:]) {
			return []string{round[:i]}
		}
	}
	i := strings.LastIndexByte(id, '-')
	if i <= 0 || !isPid(id[i+1:]) { // хвоста повтора нет
		return []string{id}
	}
	return []string{id, id[:i]}
}

// UnescapeUnit — имя unit без экранирования systemd: байты вне [A-Za-z0-9:_.-] systemd пишет как \xHH (кириллица
// в id задания: worker-1112-0123-\xd0\xbf…), так его видят /proc/<pid>/cgroup и agent-signal-guard. Неполное
// экранирование в конце (имя обрезано) и оборванный хвост UTF-8 отбрасываются.
func UnescapeUnit(s string) string {
	if !strings.Contains(s, `\x`) && !strings.HasSuffix(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] != '\\' {
			b.WriteByte(s[i])
			continue
		}
		if i+3 >= len(s) { // \, \x, \xH в конце — имя обрезано посреди экранирования
			break
		}
		if s[i+1] == 'x' {
			if v, err := strconv.ParseUint(s[i+2:i+4], 16, 8); err == nil {
				b.WriteByte(byte(v))
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	out := b.String()
	for out != "" && !utf8.ValidString(out) {
		out = out[:len(out)-1]
	}
	return out
}

// ByUnitPrefix — задание по обрезанному имени unit (agent-signal-guard режет имя cgroup на 127 байтах, экранированная
// кириллица вчетверо длиннее): обрезок — начало имени службы задания, <unit>.service или повтора <unit>-<n>.service
// (unit из job.json). Совпало несколько (<id> и повтор worker <id>-2 с тем же началом) — то, чей unit жив; иначе nil:
// хозяина письма не угадываем. Короче «MMDD-HHMM-» (10 знаков) обрезок не принимается. Ошибки чтения — только если
// задание не найдено.
func (j *Jobs) ByUnitPrefix(unit string) (*Job, error) {
	cut := UnescapeUnit(unit)
	id, ok := strings.CutPrefix(cut, "worker-")
	if rest, kind := strings.CutPrefix(id, "job-"); kind { // имена unit с 12.11: worker-job-<id>, worker-round-<id>-<n>
		id = rest
	} else if rest, kind := strings.CutPrefix(id, "round-"); kind {
		id = rest
	}
	if !ok || len(id) < 10 {
		return nil, nil
	}
	ents, err := os.ReadDir(j.Dir)
	if err != nil {
		return nil, fmt.Errorf("папка заданий worker: %w", err)
	}
	var found []*Job
	var errs []error
	for _, e := range ents {
		name := e.Name()
		if !e.IsDir() || !(strings.HasPrefix(name, id) || strings.HasPrefix(id, name)) {
			continue
		}
		v, err := j.get(name)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if v != nil && unitCut(v.Unit, cut) { // у вопроса worker ask unit пуст: unitCut ложно
			found = append(found, v)
		}
	}
	if len(found) > 1 && len(j.Units) > 0 {
		live, err := liveUnits(j.Units)
		if err != nil {
			errs = append(errs, err)
		} else {
			found = slices.DeleteFunc(found, func(v *Job) bool { return !unitLive(live, v.Unit) })
		}
	}
	if len(found) == 1 {
		return found[0], nil
	}
	return nil, errors.Join(errs...)
}

// unitCut — cut — начало имени службы задания: <unit>.service или повтора <unit>-<n>.service.
func unitCut(unit, cut string) bool {
	if strings.HasPrefix(unit+".service", cut) {
		return true
	}
	rest, ok := strings.CutPrefix(cut, unit+"-")
	if !ok {
		return false
	}
	tail := strings.TrimLeft(rest, "0123456789")
	return strings.HasPrefix(".service", tail)
}

// liveUnits — работающие unit бойцов: папки <имя>.service в папках cgroup dirs, имя без экранирования systemd и без
// .service. worker переносит тела бойцов из app.slice в agents.slice, старые доживают в app.slice: папки, которой нет,
// пропускаются; ошибка — если не прочиталась ни одна.
func liveUnits(dirs []string) (map[string]bool, error) {
	live := map[string]bool{}
	var errs []error
	read := 0
	for _, dir := range dirs {
		units, err := os.ReadDir(dir)
		if err != nil {
			if !errors.Is(err, fs.ErrNotExist) {
				errs = append(errs, fmt.Errorf("unit бойцов: %w", err))
			}
			continue
		}
		read++
		for _, u := range units {
			if name, ok := strings.CutSuffix(u.Name(), ".service"); ok && u.IsDir() {
				live[UnescapeUnit(name)] = true
			}
		}
	}
	if read == 0 && len(errs) == 0 {
		errs = append(errs, fmt.Errorf("unit бойцов: нет ни одной папки из %v", dirs))
	}
	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	return live, nil
}

// pcSpot — scope задания на PC: <префикс>-<имя дерева>.<16 hex>[-command].scope (llmark tool/internal/pcguard.NewSpot).
var pcSpot = regexp.MustCompile(`^(?:worker|farm)-(.+)\.[0-9a-f]{16}(?:-command)?\.scope$`)

// unsafeName — то же, что pcguard.Prefix: имя дерева в имени unit.
var unsafeName = regexp.MustCompile(`[^A-Za-z0-9_-]`)

// ByTree — живые задания (unit бойца работает на ноуте: `worker pc` идёт из него), чьё дерево (база dir) в имени
// scope на PC совпадает с tree. Имя scope знает только базу дерева, а она у разных мастеров бывает одна (tk-triage у
// sc2go-master и sc2demu-master, w-go126 у четырёх — ревью 5572a22, 27.10): поэтому все живые, а не самое новое.
// Живость — по unit, а не по status.json: в нём бывает фаза «запуск» без конца неделю (1021-0709-sgt-live), а после
// `worker continue` конец стирается. Сбой чтения задания или папки unit возвращается при первом вызове за проход;
// задания, что прочитались, идут в ответ и тогда.
func (j *Jobs) ByTree(tree string) ([]*Job, error) {
	var err error
	if !j.read {
		j.read = true
		err = j.readLive()
	}
	return jobsByTree(j.all, tree), err
}

// JobsForScope matches a PC scope without a job ID against a caller-supplied
// list of live jobs. Tree names need not be unique across checkouts.
func JobsForScope(scope string, live []*Job) []*Job {
	match := pcSpot.FindStringSubmatch(scope)
	if match == nil {
		return nil
	}
	return jobsByTree(live, match[1])
}

func jobsByTree(jobs []*Job, tree string) []*Job {
	var out []*Job
	for _, v := range jobs {
		if unsafeName.ReplaceAllString(filepath.Base(v.Dir), "_") == tree {
			out = append(out, v)
		}
	}
	return out
}

// ByPath — самое новое задание, чьё дерево (база dir) — папка пути path, живое или завершённое: на PC дерево лежит по
// другому пути (~/run/<дерево>). Папка задания — <дата-время>-<имя>; ищется по имени, все 3,5 тыс. job.json не читаются.
func (j *Jobs) ByPath(path string) (*Job, error) {
	ents, err := os.ReadDir(j.Dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("задания worker: %w", err)
	}
	var best *Job
	var errs []error
	for part := range strings.SplitSeq(path, "/") {
		if part == "" {
			continue
		}
		for _, e := range ents {
			if !strings.HasSuffix(e.Name(), "-"+part) {
				continue
			}
			v, err := j.get(e.Name())
			if err != nil {
				errs = append(errs, err)
				continue
			}
			if v != nil && filepath.Base(v.Dir) == part && (best == nil || v.Created.After(best.Created)) {
				best = v
			}
		}
	}
	return best, errors.Join(errs...)
}

// readLive — задания папки, чей unit сейчас работает.
func (j *Jobs) readLive() error {
	live, err := liveUnits(j.Units)
	if err != nil {
		return err
	}
	ents, err := os.ReadDir(j.Dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("задания worker: %w", err)
	}
	var errs []error
	for _, e := range ents {
		if !e.IsDir() { // служебные файлы worker (.prune.stamp, .settle.stamp) — не задания
			continue
		}
		v, err := j.get(e.Name())
		if err != nil {
			errs = append(errs, err)
		}
		if v != nil && v.Unit != "" && unitLive(live, v.Unit) {
			j.all = append(j.all, v)
		}
	}
	return errors.Join(errs...)
}

// UnitLive — работает ли unit задания или его повтор <unit>-<n>; unit — имя из job.json без .service.
func (j *Jobs) UnitLive(unit string) (bool, error) {
	live, err := liveUnits(j.Units)
	if err != nil {
		return false, err
	}
	return unitLive(live, strings.TrimSuffix(unit, ".service")), nil
}

// unitLive — работает unit бойца или его повтор <unit>-<n>.
func unitLive(live map[string]bool, unit string) bool {
	if live[unit] {
		return true
	}
	for name := range live {
		if n, ok := strings.CutPrefix(name, unit+"-"); ok && isPid(n) {
			return true
		}
	}
	return false
}

// Resolver находит владельца потока. Один на проход: кеши заданий живут проход. Сбой поиска (job.json не читается,
// реестр сессий) не роняет замер: поток идёт без мастера, сбой копится в Err.
type Resolver struct {
	Jobs          *Jobs
	Sessions      func(pid int) (string, error) // имя сессии Claude Code по pid claude, "" — нет такой
	ProcRoot      string                        // /proc ноута: ssh-клиент по порту для потоков PC
	Home          string
	GraftHeavyDir string
	MasterForRepo func(string) (string, error)
	errs          []error
}

// Err — сбои поиска владельцев за проход.
func (r *Resolver) Err() error { return errors.Join(r.errs...) }

func (r *Resolver) fail(err error) bool {
	if err != nil {
		r.errs = append(r.errs, err)
	}
	return err != nil
}

// Owner — владелец потока t на ноуте.
func (r *Resolver) Owner(t *Task) Owner {
	graftScope := filepath.Base(t.Cgroup)
	if isGraftHeavyScope(graftScope) {
		return r.graftHeavyOwner(t, graftScope)
	}
	if name, _, ok := proc.SessionScope(t.Cgroup); ok {
		return Owner{Master: name, Kind: KindSession}
	}
	if u := proc.ServiceUnit(t.Cgroup); strings.HasPrefix(u, "worker-") {
		if r.Jobs == nil {
			return Owner{Kind: KindWorker, Label: strings.TrimSuffix(u, ".service")}
		}
		v, err := r.Jobs.ByUnit(u)
		if !r.fail(err) && v != nil {
			return Owner{Master: v.Master, Kind: KindWorker, Label: v.Task}
		}
		return Owner{Kind: KindWorker, Label: strings.TrimSuffix(u, ".service")}
	}
	if u := unitOf(t.Cgroup); strings.HasPrefix(u, "farm-") {
		return Owner{Master: farmMaster, Kind: KindFarm}
	}
	if t.Claude > 0 && r.Sessions != nil {
		name, err := r.Sessions(t.Claude)
		if !r.fail(err) && name != "" {
			return Owner{Master: name, Kind: KindSession}
		}
	}
	return other(t)
}

func isGraftHeavyScope(scope string) bool {
	_, ok := graftowner.ScopePID(scope)
	return ok
}

func (r *Resolver) graftHeavyOwner(t *Task, scope string) Owner {
	kind := ""
	if b, err := os.ReadFile(filepath.Join(r.GraftHeavyDir, scope)); err == nil {
		kind = strings.TrimSpace(string(b))
		o, ok, err := r.graftKindOwner(kind)
		r.fail(err)
		if ok {
			return o
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		r.fail(fmt.Errorf("graft scope %s: %w", scope, err))
	}
	chain, err := graftowner.ParentChain(r.ProcRoot, t.Cgroup)
	r.fail(err)
	parentOwner, found, parentErr := graftowner.ResolveParentOwner(chain, func(unit string) (string, string, error) {
		if r.Jobs == nil {
			return "", "", nil
		}
		job, err := r.Jobs.ByUnit(unit)
		if err != nil {
			return "", "", err
		}
		if job == nil {
			return "", "", nil
		}
		return job.Master, job.Task, nil
	})
	r.fail(parentErr)
	if found && parentOwner.Master != "" {
		if parentOwner.Worker {
			// без GraftHeavy: Owner — ключ сложения долей (cgroup.go), флаг разделил бы задачу бойца на две строки;
			// метка задачи бойца без «:» в «Задачи graft» не попадает
			return Owner{Master: parentOwner.Master, Kind: KindWorker, Label: parentOwner.Label}
		}
		return Owner{Master: parentOwner.Master, Kind: KindOther, Label: kind, GraftHeavy: true}
	}
	return Owner{Kind: KindOther, Label: "graft-heavy без хозяина", GraftHeavy: true}
}

// graftKindOwner resolves metadata shared by local and remote graft-heavy scopes.
func (r *Resolver) graftKindOwner(kind string) (Owner, bool, error) {
	if kind == "" {
		return Owner{}, false, nil
	}
	master, _, err := graftowner.Resolve(kind, r.Home, r.MasterForRepo)
	if err != nil {
		return Owner{}, false, err
	}
	if master == "" {
		return Owner{}, false, nil
	}
	return Owner{Master: master, Kind: KindOther, Label: kind, GraftHeavy: true}, true, nil
}

// RemoteOwner — владелец потока t на чужой машине (PC): scope бойца — по номеру задания, а без него, как и
// scope фермы, — по имени, сессия ssh — по ssh-клиенту
// на ноуте, чей локальный порт в SSH_CONNECTION.
func (r *Resolver) RemoteOwner(t *Task) Owner {
	if graftHeavyComponent(t.Cgroup) != "" {
		return r.remoteGraftHeavyOwner(t)
	}
	u := unitOf(t.Cgroup)
	if t.RemoteJobID != "" && r.Jobs != nil {
		// номер задания точен: по имени дерева не гадаем, базы деревьев повторяются. Процесс, переживший
		// своё задание, — всё ещё его мастера
		job, err := r.Jobs.ByID(t.RemoteJobID)
		r.fail(err)
		if job == nil {
			return Owner{Kind: KindWorker, Label: u}
		}
		return Owner{Master: job.Master, Kind: KindWorker, Label: job.Task}
	}
	if m := pcSpot.FindStringSubmatch(u); m != nil {
		if strings.HasPrefix(u, "farm-") {
			return Owner{Master: farmMaster, Kind: KindFarm}
		}
		if r.Jobs == nil {
			return Owner{Kind: KindWorker, Label: u}
		}
		jobs, err := r.Jobs.ByTree(m[1])
		r.fail(err)             // что прочиталось — в ответе и при сбое
		if t.RemoteTree != "" { // путь точен: задание другого дерева с тем же именем не подходит
			jobs = slices.DeleteFunc(jobs, func(j *Job) bool { return filepath.Clean(j.Dir) != t.RemoteTree })
			if repo := projectRepo(t.RemoteTree); len(jobs) == 0 && repo != "" {
				o, ok, err := r.remoteGraftRepoOwner(repo, filepath.Base(t.RemoteTree))
				if !r.fail(err) && ok {
					return Owner{Master: o.Master, Kind: KindOther, Label: "worker pc " + o.Label} // бойца могло не быть: мастер гонял сам
				}
			}
		}
		masters := map[string]bool{}
		for _, v := range jobs {
			masters[v.Master] = true
		}
		if len(masters) == 1 {
			return Owner{Master: jobs[0].Master, Kind: KindWorker, Label: jobs[0].Task}
		}
		if len(masters) > 1 { // чей поток — не узнать: только сводке лиду, с именами
			return Owner{Kind: KindWorker, Label: u + " (" + strings.Join(slices.Sorted(maps.Keys(masters)), " или ") + ")"}
		}
		return Owner{Kind: KindWorker, Label: u}
	}
	if o, ok := r.remoteSSHOwner(t.SSH); ok {
		return o
	}
	return other(t)
}

// RemoteOwnerFor — владельцы процессов одного снимка PC: scope graft-heavy — одна задача, и процесс без хозяина
// (compile с cwd вне дерева) берёт хозяина соседей по scope. Мастера в scope разные — не берёт.
func (r *Resolver) RemoteOwnerFor(tasks []Task) func(*Task) Owner {
	owners := make(map[int]Owner, len(tasks))
	scopes := map[string]Owner{} // без мастера — в scope встретились разные
	for i := range tasks {
		t := &tasks[i]
		o := r.RemoteOwner(t)
		owners[t.Pid] = o
		scope := graftHeavyComponent(t.Cgroup)
		if scope == "" || o.Master == "" {
			continue
		}
		if first, ok := scopes[scope]; !ok {
			scopes[scope] = o
		} else if first.Master != o.Master {
			scopes[scope] = Owner{}
		}
	}
	for i := range tasks {
		t := &tasks[i]
		if o := scopes[graftHeavyComponent(t.Cgroup)]; o.Master != "" && owners[t.Pid].Master == "" {
			owners[t.Pid] = o
		}
	}
	return func(t *Task) Owner { return owners[t.Pid] }
}

func (r *Resolver) remoteGraftHeavyOwner(t *Task) Owner {
	o, ok, err := r.graftKindOwner(t.GraftKind)
	r.fail(err)
	if ok {
		return o
	}
	repo := t.RemoteRepo
	if repo == "" {
		repo = projectRepo(t.Cwd)
	}
	if repo != "" {
		if o, ok, err := r.remoteGraftRepoOwner(repo, t.Comm); ok || err != nil {
			r.fail(err)
			if ok {
				return o
			}
		}
	}
	// The remote cgroup is not in the laptop's /proc. Its SSH_CONNECTION can
	// still identify the local ssh client and preserve the previous owner path.
	if o, ok := r.remoteSSHOwner(t.SSH); ok {
		return o
	}
	return other(t)
}

func (r *Resolver) remoteSSHOwner(ssh string) (Owner, bool) {
	if ssh == "" {
		return Owner{}, false
	}
	c, err := r.sshClient(ssh)
	if r.fail(err) || c == nil {
		return Owner{}, false
	}
	o := r.Owner(c)
	return o, o.Master != ""
}

func graftHeavyComponent(cgroup string) string {
	for part := range strings.SplitSeq(strings.TrimPrefix(cgroup, "/"), "/") {
		if isGraftHeavyScope(part) {
			return part
		}
	}
	return ""
}

func (r *Resolver) graftRepoOwner(repo, label string) (Owner, bool, error) {
	if r.MasterForRepo == nil {
		if repo == "" {
			return Owner{}, false, nil
		}
		return Owner{Master: strings.ToLower(repo) + "-master", Kind: KindOther, Label: label, GraftHeavy: true}, true, nil
	}
	return r.resolveGraftRepoOwner(repo, label)
}

func (r *Resolver) remoteGraftRepoOwner(repo, label string) (Owner, bool, error) {
	return r.resolveGraftRepoOwner(repo, label)
}

func (r *Resolver) resolveGraftRepoOwner(repo, label string) (Owner, bool, error) {
	master, _, err := graftowner.ResolveRepo(repo, label, r.Home, r.MasterForRepo)
	if err != nil || master == "" {
		return Owner{}, false, err
	}
	return Owner{Master: master, Kind: KindOther, Label: label, GraftHeavy: true}, true, nil
}

// projectDir — проект в git/work, в worktree cache или в папке материалов агентов; мастер проекта — <проект>-master.
var projectDir = regexp.MustCompile(`^/home/[^/]+/(?:git|work)/([^/]+)|^/home/[^/]+/(?:\.cache/worktrees|agent-data/(?:ticket|month))/([^/]+)(?:/|$)`)

func projectRepo(cwd string) string {
	cwd = strings.TrimSpace(cwd)
	if m := projectDir.FindStringSubmatch(cwd); m != nil {
		if m[1] != "" {
			return m[1]
		}
		return m[2]
	}
	return ""
}

// StrayOwner — чей процесс без родителя: владелец по scope и окружению, как у потока; его сессия ssh умерла — боец по
// дереву в cwd, и завершённый: сирота переживает задание; затем мастер проекта по cwd. Подпись области назвала задание
// или дерево, а мастера по ней нет — по имени папки не гадаем: так находилось задание чужого проекта.
func (r *Resolver) StrayOwner(remote bool, d *Detail, comm string) Owner {
	t := &Task{Pid: d.Pid, Comm: comm, Cgroup: d.Cgroup, Claude: d.Claude, SSH: d.SSH, RemoteTree: WorkerScopeTree(d.WorkerDesc)}
	t.RemoteJobID, _, _ = WorkerScopeJob(d.WorkerDesc)
	var o Owner
	if remote {
		o = r.RemoteOwner(t)
	} else {
		o = r.Owner(t)
	}
	if o.Master != "" {
		return o
	}
	if r.Jobs == nil {
		return o
	}
	var v *Job
	var err error
	if t.RemoteJobID != "" { // область задания рядом с graft-heavy: RemoteOwner смотрит только на graft-heavy
		v, err = r.Jobs.ByID(t.RemoteJobID)
	} else if t.RemoteTree == "" {
		v, err = r.Jobs.ByPath(d.Cwd)
	}
	if !r.fail(err) && v != nil {
		return Owner{Master: v.Master, Kind: KindWorker, Label: v.Task}
	}
	if repo := projectRepo(d.Cwd); repo != "" {
		if project, found, err := r.graftRepoOwner(repo, comm); found || err != nil {
			r.fail(err)
			if found {
				project.GraftHeavy = graftHeavyComponent(d.Cgroup) != ""
				return project
			}
		}
		// Stray processes outside graft-heavy keep the historical cwd fallback:
		// ResolveRepo now requires a checkout to exist, while this path also
		// attributes sessions whose project checkout is absent on the laptop.
		if graftHeavyComponent(d.Cgroup) == "" {
			return Owner{Master: strings.ToLower(repo) + "-master", Kind: KindOther, Label: comm}
		}
	}
	return o
}

// sshClient — процесс ssh на ноуте, чьё соединение — SSH_CONNECTION «адрес порт адрес порт» (порт клиента второй);
// не нашёлся (соединение уже закрыто, ssh не с ноута) — nil.
func (r *Resolver) sshClient(conn string) (*Task, error) {
	f := strings.Fields(conn)
	if len(f) != 4 || r.ProcRoot == "" {
		return nil, nil
	}
	port, err := strconv.Atoi(f[1])
	if err != nil {
		return nil, fmt.Errorf("SSH_CONNECTION %q: %w", conn, err)
	}
	pid, err := socketOwner(r.ProcRoot, port)
	if err != nil || pid == 0 {
		return nil, err
	}
	t := &Task{Pid: pid}
	dir := filepath.Join(r.ProcRoot, strconv.Itoa(pid))
	cg, err := readProc(filepath.Join(dir, "cgroup"))
	if err != nil {
		return nil, err
	}
	t.Cgroup = proc.ParseCgroup(string(cg))
	env, err := readProc(filepath.Join(dir, "environ"))
	if err != nil {
		return nil, err
	}
	t.Claude, _, err = parseEnviron(env)
	return t, err
}

// socketOwner — pid процесса ssh, у которого TCP-сокет с локальным портом port; 0 — не нашёлся.
func socketOwner(procRoot string, port int) (int, error) {
	inodes := map[string]bool{}
	for _, f := range []string{"tcp", "tcp6"} {
		ino, err := localPortInodes(filepath.Join(procRoot, "net", f), port)
		if err != nil {
			return 0, err
		}
		for _, i := range ino {
			inodes["socket:["+i+"]"] = true
		}
	}
	if len(inodes) == 0 {
		return 0, nil
	}
	ents, err := os.ReadDir(procRoot)
	if err != nil {
		return 0, fmt.Errorf("процессы: %w", err)
	}
	for _, e := range ents {
		if !isPid(e.Name()) {
			continue
		}
		dir := filepath.Join(procRoot, e.Name())
		comm, err := readProc(filepath.Join(dir, "comm"))
		if err != nil {
			return 0, err
		}
		if strings.TrimSpace(string(comm)) != "ssh" {
			continue
		}
		if holds, err := holdsSocket(filepath.Join(dir, "fd"), inodes); holds || err != nil {
			pid, perr := strconv.Atoi(e.Name())
			return pid, errors.Join(err, perr)
		}
	}
	return 0, nil
}

// holdsSocket — среди открытых файлов процесса (папка fd) есть сокет из inodes. Процесс ушёл — нет.
func holdsSocket(fdDir string, inodes map[string]bool) (bool, error) {
	found := false
	_, err := procscan.ReadFDLinks(fdDir, func(link string) {
		if inodes[link] {
			found = true
		}
	})
	return found, err
}

// localPortInodes — inode сокетов из /proc/net/tcp{,6} с локальным портом port; файла нет (нет IPv6) — пусто.
func localPortInodes(path string, port int) ([]string, error) {
	f, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("сокеты: %w", err)
	}
	defer f.Close()
	want := fmt.Sprintf(":%04X", port)
	var out []string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fl := strings.Fields(sc.Text())
		if len(fl) > 9 && strings.HasSuffix(fl[1], want) {
			out = append(out, fl[9])
		}
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("сокеты %s: %w", path, err)
	}
	return out, nil
}

// unitOf — последний unit (.service или .scope) в пути cgroup.
func unitOf(cgroup string) string {
	parts := strings.Split(cgroup, "/")
	for i := len(parts) - 1; i >= 0; i-- {
		if strings.HasSuffix(parts[i], ".service") || strings.HasSuffix(parts[i], ".scope") {
			return parts[i]
		}
	}
	return ""
}

// other — поток без мастера: процесс пользователя вне сессий и бойцов (рабочий стол, службы) или системы.
func other(t *Task) Owner {
	if !strings.HasPrefix(t.Cgroup, "/user.slice/") {
		return Owner{Kind: KindSystem}
	}
	return Owner{Kind: KindOther, Label: unitOf(t.Cgroup)}
}
