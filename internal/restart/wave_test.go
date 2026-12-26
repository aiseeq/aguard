package restart

import (
	"bytes"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/cllog"
)

// waveWorld — волна с подставными часами, своим журналом cl и своим состоянием.
type waveWorld struct {
	dir  string
	log  bytes.Buffer
	wave *Wave
}

var waveStart = time.Date(2026, 12, 16, 19, 23, 6, 400_000_000, time.FixedZone("CET", 3600))

func newWaveWorld(t *testing.T) *waveWorld {
	t.Helper()
	w := &waveWorld{dir: t.TempDir()}
	w.restart()
	return w
}

// restart — демон aguard перезапущен: память пуста, файлы остались.
func (w *waveWorld) restart() {
	w.wave = NewWave(w.state(), w.journal(), &cllog.Log{}, slog.New(slog.NewTextHandler(&w.log, nil)), false)
}

func (w *waveWorld) state() string   { return filepath.Join(w.dir, "state", "wave.json") }
func (w *waveWorld) journal() string { return filepath.Join(w.dir, "restart.log") }

func (w *waveWorld) line(t *testing.T, at time.Time, text string) {
	t.Helper()
	f, err := os.OpenFile(w.journal(), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(cllog.Line(at, text)); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

const waveV = "2.1.349"

func (w *waveWorld) askOn(version, name string, at time.Time) Answer {
	a := Answer{Verdict: Verdict{Restart: true}, Name: name, SessionID: "id-" + name, Running: "2.1.348", Installed: version}
	w.wave.Apply(&a, at, false)
	return a
}

func (w *waveWorld) ask(name string, at time.Time) Answer { return w.askOn(waveV, name, at) }

func (w *waveWorld) sigterm(t *testing.T, name string, at time.Time) {
	t.Helper()
	w.line(t, at, name+" pid=7: "+cllog.Restart("id-"+name, waveV))
}

func (w *waveWorld) window(t *testing.T, name string, at time.Time) {
	t.Helper()
	w.line(t, at, name+" pid=8: "+cllog.TrustForeignDir("/x"))
}

func (w *waveWorld) up(t *testing.T, name string, at time.Time) {
	t.Helper()
	w.line(t, at, name+" pid=9 "+waveV+"→"+waveV+" act: версия свежая")
}

func code(a Answer) string {
	if len(a.Against) == 0 {
		return ""
	}
	return a.Against[len(a.Against)-1].Code
}

func wantAnswer(t *testing.T, what string, a Answer, yes bool, wantCode string) {
	t.Helper()
	if a.Restart != yes || code(a) != wantCode || (a.Wave != "") != (wantCode == waveCode) {
		t.Fatalf("%s: restart=%v %+v wave=%q, ждали %v %q", what, a.Restart, a.Against, a.Wave, yes, wantCode)
	}
}

// Десять cl спрашивают разом: «да» ровно одно, остальным названа та же сессия, и «да» уже записано в файл.
func TestWaveTenAtOnce(t *testing.T) {
	now := time.Now()
	sw := newSessionWorld(t, worldTimes{now: now, turnAgo: 30 * time.Minute, ttyAgo: 40 * time.Minute})
	turn := now.Add(-30 * time.Minute)
	sample, err := os.ReadFile(filepath.Join(sw.dir, "session.json"))
	if err != nil {
		t.Fatal(err)
	}
	for i := range 10 {
		pid, id := 5000+i, fmt.Sprintf("w%d", i)
		symlink(t, filepath.Join(sw.dir, "proc-tmpl"), filepath.Join(sw.p.proc, strconv.Itoa(pid)))
		own := strings.NewReplacer(`"s1"`, `"`+id+`"`, "x-master", "m"+strconv.Itoa(i)).Replace(string(sample))
		write(t, filepath.Join(sw.p.sessions, strconv.Itoa(pid)+".json"), own)
		stamped(t, filepath.Join(sw.p.hookStates, id), "done\n", turn, turn)
		stamped(t, filepath.Join(sw.p.projects, "-home-u-git-x", id+".jsonl"), "\n", turn, turn)
	}
	w := newWaveWorld(t)
	cfg, cc := Default(t.TempDir(), t.TempDir()), DefaultCompact()
	j := NewJudge(t.TempDir())
	j.paths, j.Wave = &sw.p, w.wave
	answers := make([]Answer, 10)
	var wg sync.WaitGroup
	for i := range answers {
		wg.Go(func() { answers[i] = j.Answer(&cfg, &cc, Request{V: Version, Pid: 5000 + i}, now) })
	}
	wg.Wait()
	saved, err := ReadWave(w.state())
	if err != nil || saved.Probe == nil {
		t.Fatalf("состояние %+v, %v", saved, err)
	}
	yes := 0
	for i := range answers {
		a := &answers[i]
		switch {
		case a.Error != "":
			t.Fatalf("ответ %+v", a)
		case a.Restart:
			yes++
			if a.Name != saved.Probe.Name {
				t.Errorf("«да» %s, в файле проба %s", a.Name, saved.Probe.Name)
			}
		case code(*a) != waveProbeCode || !strings.HasSuffix(a.Against[0].Text, "проверяется: "+saved.Probe.Name) || !strings.Contains(a.Key, waveProbeCode):
			t.Errorf("отказ %+v, ключ %s", a.Against, a.Key)
		}
	}
	if yes != 1 {
		t.Errorf("«да» %d, ждали 1", yes)
	}
	// Проверка человека (cl --cl-check) пробой никого не делает.
	j.Wave = newWaveWorld(t).wave
	if a := j.Answer(&cfg, &cc, Request{V: Version, Pid: 5000, Full: true}, now); !a.Restart || j.Wave.state.Probe != nil {
		t.Errorf("проверка заняла пробу: %+v, %+v", a.Against, j.Wave.state)
	}
}

// cl умер между разрешением и SIGTERM: ждут 3 минуты, перезапуск демона второй пробы не даёт, потом идёт следующая.
func TestWaveClDiedBeforeSigterm(t *testing.T) {
	w := newWaveWorld(t)
	wantAnswer(t, "проба", w.ask("a", waveStart), true, "")
	wantAnswer(t, "повтор той же", w.ask("a", waveStart.Add(time.Minute)), true, "")
	w.restart()
	wantAnswer(t, "после перезапуска демона", w.ask("b", waveStart.Add(2*time.Minute)), false, waveProbeCode)
	wantAnswer(t, "срок вышел", w.ask("b", waveStart.Add(waveWait)), true, "")
	wantAnswer(t, "новая проба одна", w.ask("a", waveStart.Add(waveWait+time.Second)), false, waveProbeCode)
}

// SIGTERM не дошёл: прежний claude жив, версия не сломана, проба свободна сразу.
func TestWaveCancelledRestart(t *testing.T) {
	w := newWaveWorld(t)
	wantAnswer(t, "проба", w.ask("a", waveStart), true, "")
	w.sigterm(t, "a", waveStart)
	w.line(t, waveStart.Add(time.Second), "a pid=7: "+cllog.Cancelled(os.ErrProcessDone))
	wantAnswer(t, "следующая", w.ask("b", waveStart.Add(10*time.Second)), true, "")
}

// Окно после удачной пробы тоже останавливает волну; подъём после окна (нажал человек) остановку не снимает.
func TestWaveBreaksAfterPassedProbe(t *testing.T) {
	w := newWaveWorld(t)
	w.ask("a", waveStart)
	w.sigterm(t, "a", waveStart)
	w.up(t, "a", waveStart.Add(time.Minute))
	at := waveStart.Add(time.Minute)
	wantAnswer(t, "без очереди", w.ask("b", at), true, "")
	wantAnswer(t, "без очереди", w.ask("c", at), true, "")
	w.sigterm(t, "b", at)
	w.line(t, at.Add(time.Second), "b pid=8: "+cllog.TrustSelectionRetry("/x", 1))
	wantAnswer(t, "повтор Down — не отказ", w.ask("d", at.Add(2*time.Second)), true, "")
	w.window(t, "b", at.Add(3*time.Second))
	w.up(t, "b", at.Add(time.Minute))
	a := w.ask("e", at.Add(2*time.Minute))
	wantAnswer(t, "окно после пробы", a, false, waveCode)
	if want := "подъём на 2.1.349 сломан: b, " + cllog.TrustForeignDir("/x"); a.Wave != want || a.Against[0].Text != want {
		t.Errorf("текст %q, ждали %q", a.Wave, want)
	}
	busy := Answer{Name: "f", SessionID: "id-f", Installed: waveV, Verdict: Verdict{Against: []Reason{{Code: "status"}}}}
	w.wave.Apply(&busy, at.Add(3*time.Minute), false)
	if busy.Wave == "" || len(busy.Against) != 1 {
		t.Errorf("занятой сессии поломка не видна: %+v", busy)
	}
}

// Окно учётки останавливает так же; окно, которое cl потом прошёл сам, — нет.
func TestWaveWindowKinds(t *testing.T) {
	left := cllog.AccountDialogNotSelected(time.Minute)
	for name, tc := range map[string]struct {
		lines []string
		code  string
	}{
		"застой учётки":          {[]string{left}, waveCode},
		"учётку cl прошёл":       {[]string{left, cllog.AccountDialogContinued()}, ""},
		"доверие cl подтвердил":  {[]string{cllog.TrustNotSelected("/x", time.Second), cllog.TrustAddedDir("/x")}, ""},
		"подтвердил не ту папку": {[]string{cllog.TrustNotSelected("/x", time.Second), cllog.TrustAddedDir("/y")}, waveCode},
	} {
		w := newWaveWorld(t)
		w.ask("a", waveStart)
		w.sigterm(t, "a", waveStart)
		for _, l := range tc.lines {
			w.line(t, waveStart.Add(time.Second), "a pid=8: "+l)
		}
		w.up(t, "a", waveStart.Add(time.Minute))
		if a := w.ask("b", waveStart.Add(time.Minute)); code(a) != tc.code {
			t.Errorf("%s: %+v, ждали %q", name, a.Against, tc.code)
		}
	}
}

// Строки двух сессий вперемешку: окно B не приписано A и не потеряно за её подъёмом.
func TestWaveMixedLines(t *testing.T) {
	w := newWaveWorld(t)
	w.ask("a", waveStart)
	w.sigterm(t, "a", waveStart)
	w.up(t, "a", waveStart.Add(time.Minute))
	at := waveStart.Add(2 * time.Minute)
	w.ask("a", at)
	w.ask("b", at)
	w.sigterm(t, "a", at)
	w.sigterm(t, "b", at)
	w.window(t, "b", at.Add(2*time.Second))
	w.up(t, "a", at.Add(4*time.Second))
	a := w.ask("c", at.Add(5*time.Second))
	wantAnswer(t, "сбой B", a, false, waveCode)
	if w.wave.state.Broken.Name != "b" {
		t.Errorf("сломала %q", w.wave.state.Broken.Name)
	}
	// Окно чужой сессии, которую cl не перезапускал, пробу не ломает.
	w = newWaveWorld(t)
	w.ask("a", waveStart)
	w.sigterm(t, "a", waveStart)
	w.window(t, "other", waveStart.Add(time.Second))
	w.up(t, "a", waveStart.Add(time.Minute))
	wantAnswer(t, "чужое окно", w.ask("c", waveStart.Add(time.Minute)), true, "")
}

// Граница трёх минут: раньше — удачно, позже — сломана. Поздний подъём остановку не снимает, хоть строки об окне и нет:
// 16.11 пять сессий стояли на окне, которого cl не знал, пока его не нажал человек.
func TestWaveSlowLift(t *testing.T) {
	sigterm := waveStart.Truncate(time.Second)
	for _, tc := range []struct {
		seconds int
		passed  bool
	}{{179, true}, {180, false}, {185, false}, {781, false}} {
		for _, seen := range []bool{true, false} { // спросил ли кто-то на исходе срока, до подъёма
			w := newWaveWorld(t)
			w.ask("a", waveStart)
			w.sigterm(t, "a", sigterm)
			if seen && !tc.passed {
				a := w.ask("b", sigterm.Add(waveWait))
				wantAnswer(t, "не поднялась", a, false, waveCode)
				if !strings.Contains(a.Wave, "не поднялась за 3 мин") {
					t.Errorf("текст %q", a.Wave)
				}
			}
			up := sigterm.Add(time.Duration(tc.seconds) * time.Second)
			w.up(t, "a", up)
			want := waveCode
			if tc.passed {
				want = ""
			}
			for i, name := range []string{"b", "c"} {
				wantAnswer(t, fmt.Sprintf("%d с: %s", tc.seconds, name), w.ask(name, up.Add(time.Duration(i+1)*time.Second)), tc.passed, want)
			}
		}
	}
	// Проба удалась, а следующая не поднялась и строки об окне нет.
	w := newWaveWorld(t)
	w.ask("a", waveStart)
	w.sigterm(t, "a", sigterm)
	w.up(t, "a", sigterm.Add(time.Minute))
	at := sigterm.Add(2 * time.Minute)
	wantAnswer(t, "после пробы", w.ask("b", at), true, "")
	w.sigterm(t, "b", at)
	wantAnswer(t, "b ещё поднимается", w.ask("c", at.Add(waveWait-time.Second)), true, "")
	wantAnswer(t, "b не поднялась", w.ask("c", at.Add(waveWait)), false, waveCode)
}

// Поломка переживает перезапуск демона и ротацию журнала; исход пробы — ротацию между SIGTERM и подъёмом.
func TestWaveSurvivesDaemonRestartAndRotation(t *testing.T) {
	w := newWaveWorld(t)
	w.ask("a", waveStart)
	w.sigterm(t, "a", waveStart)
	w.window(t, "a", waveStart.Add(2*time.Second))
	wantAnswer(t, "сломана", w.ask("b", waveStart.Add(time.Minute)), false, waveCode)
	rotate := func() {
		if err := os.Rename(w.journal(), w.journal()+".1"); err != nil {
			t.Fatal(err)
		}
	}
	rotate()
	w.line(t, waveStart.Add(37*time.Minute), "x pid=1: новый журнал")
	w.restart()
	wantAnswer(t, "после ротации и перезапуска", w.ask("b", waveStart.Add(38*time.Minute)), false, waveCode)

	w = newWaveWorld(t)
	w.ask("a", waveStart)
	w.sigterm(t, "a", waveStart)
	wantAnswer(t, "проба идёт", w.ask("b", waveStart.Add(30*time.Second)), false, waveProbeCode)
	rotate()
	w.window(t, "a", waveStart.Add(40*time.Second))
	wantAnswer(t, "окно в новом журнале", w.ask("b", waveStart.Add(time.Minute)), false, waveCode)

	// Ротация и перезапуск демона посреди пробы: исход потерян, но ожидание кончается одной новой пробой.
	w = newWaveWorld(t)
	w.ask("a", waveStart)
	w.sigterm(t, "a", waveStart)
	rotate()
	w.restart()
	wantAnswer(t, "исхода нет", w.ask("b", waveStart.Add(time.Minute)), false, waveProbeCode)
	wantAnswer(t, "новая проба", w.ask("b", waveStart.Add(waveWait)), true, "")
	wantAnswer(t, "одна", w.ask("c", waveStart.Add(waveWait)), false, waveProbeCode)
}

// Новая сборка cl при той же версии остановку не снимает (graft install меняет cl и без починки); снимают -clear с
// причиной и другая версия, каждый раз — по одной пробе.
func TestWaveOnlyClearOrNewVersionResumes(t *testing.T) {
	w := newWaveWorld(t)
	break1 := func(at time.Time) {
		t.Helper()
		w.sigterm(t, "a", at)
		w.window(t, "a", at.Add(time.Second))
		wantAnswer(t, "сломана", w.ask("b", at.Add(time.Minute)), false, waveCode)
	}
	w.ask("a", waveStart)
	if err := w.wave.clear("рано", waveStart); err == nil || w.wave.state.Probe == nil {
		t.Errorf("снятие без остановки: %v, проба %+v", err, w.wave.state.Probe)
	}
	break1(waveStart)
	w.line(t, waveStart.Add(2*time.Minute), "b pid=8: cl обновлён — перехожу в новый бинарник /home/u/bin/cl на ходу, claude pid=7 остаётся")
	w.restart() // graft install перезапускает и демон
	wantAnswer(t, "новый cl", w.ask("b", waveStart.Add(3*time.Minute)), false, waveCode)

	for i, why := range []string{"первое исправление", "второе исправление"} {
		at := waveStart.Add(time.Duration(i+1) * time.Hour)
		if err := w.wave.clear(why, at); err != nil {
			t.Fatal(err)
		}
		w.restart()
		wantAnswer(t, why, w.ask("a", at.Add(time.Second)), true, "")
		wantAnswer(t, why+": вторая", w.ask("b", at.Add(2*time.Second)), false, waveProbeCode)
		if c := w.wave.state.Cleared; c == nil || c.Why != why {
			t.Errorf("причина снятия %+v", c)
		}
		break1(at.Add(time.Second))
	}
	at := waveStart.Add(5 * time.Hour)
	wantAnswer(t, "новая версия", w.askOn("2.1.350", "b", at), true, "")
	wantAnswer(t, "новая версия: вторая", w.askOn("2.1.350", "c", at), false, waveProbeCode)
}

// Без записи состояния «да» нет; битый файл — предупреждение и пустое состояние.
func TestWaveStateFile(t *testing.T) {
	w := newWaveWorld(t)
	write(t, filepath.Join(w.dir, "state"), "не папка")
	a := w.ask("a", waveStart)
	wantAnswer(t, "запись не вышла", a, false, waveProbeCode)
	if !strings.Contains(a.Against[0].Text, "не записано") {
		t.Errorf("довод %q", a.Against[0].Text)
	}
	if err := os.Remove(filepath.Join(w.dir, "state")); err != nil {
		t.Fatal(err)
	}
	wantAnswer(t, "запись вышла", w.ask("b", waveStart.Add(time.Second)), true, "")

	w = newWaveWorld(t)
	write(t, w.state(), `{"version":"2.1`)
	w.restart()
	if !strings.Contains(w.log.String(), "не прочитано") {
		t.Errorf("журнал %q", w.log.String())
	}
	wantAnswer(t, "битый файл", w.ask("a", waveStart), true, "")

	w = newWaveWorld(t) // журнал cl нечитаем: исхода не видно — не поднимать
	if err := os.Mkdir(w.journal(), 0o700); err != nil {
		t.Fatal(err)
	}
	wantAnswer(t, "журнал нечитаем", w.ask("a", waveStart), false, waveProbeCode)
}

// Ответ, посчитанный при прежней версии, волну назад не возвращает.
func TestWaveVersionChangedDuringAnswer(t *testing.T) {
	sw := newSessionWorld(t, worldTimes{now: time.Now()})
	w := newWaveWorld(t)
	w.askOn("2.1.310", "a", waveStart)
	cfg := Default(t.TempDir(), t.TempDir())
	j := NewJudge(t.TempDir())
	j.paths, j.Wave = &sw.p, w.wave
	a := Answer{Verdict: Verdict{Restart: true}, Name: "b", Installed: "2.1.309"}
	j.wave(&cfg, &a, false, waveStart)
	if a.Restart || w.wave.state.Version != "2.1.310" || w.wave.state.Probe.Name != "a" {
		t.Errorf("%+v, состояние %+v", a, w.wave.state)
	}
}

// replay — настоящий журнал, прогнанный через волну: сессия спрашивает, когда в жизни была готова, и после отказа
// каждую минуту; на «да» в журнал ложатся её настоящие строки со сдвигом на ожидание.
type replayYes struct {
	name, version string
	ready, at     time.Time
}

type replayPause struct{ name, wave string }

var (
	reReady  = regexp.MustCompile(`^(\S+) pid=\d+ (\S+)→(\S+) act: перезапускаю: `)
	reLetter = regexp.MustCompile(`^(\S+) pid=\d+: письмо-пауза отправлено: (\S+) → (\S+)$`)
)

type replayLine struct {
	at         time.Time
	name, text string
	ready      []string // разбор reReady; nil — строка не о готовности
}

func readReplay(t *testing.T, file string) []replayLine {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", file))
	if err != nil {
		t.Fatal(err)
	}
	var lines []replayLine
	for s := range strings.Lines(string(data)) {
		stamp, text, _ := strings.Cut(strings.TrimSpace(s), " ")
		at, err := time.Parse(cllog.TimeFormat, stamp)
		if err != nil {
			t.Fatal(err)
		}
		name, _, _ := strings.Cut(text, " pid=")
		lines = append(lines, replayLine{at, name, text, reReady.FindStringSubmatch(text)})
	}
	return lines
}

// after — строки подъёма сессии: от SIGTERM до следующей готовности к перезапуску.
func after(lines []replayLine, i int) []replayLine {
	var out []replayLine
	for _, l := range lines[i+1:] {
		if l.name != lines[i].name {
			continue
		}
		if l.ready != nil {
			break
		}
		if !reLetter.MatchString(l.text) {
			out = append(out, l)
		}
	}
	return out
}

func replay(t *testing.T, file string) ([]replayYes, []replayPause) {
	t.Helper()
	lines := readReplay(t, file)
	w := newWaveWorld(t)
	type event struct {
		at    time.Time
		write string // строка журнала cl
		ask   *replayYes
		lift  []replayLine
		busy  string // письмо-пауза: имя занятой сессии
	}
	var events []event
	installed := func(at time.Time) string {
		v := ""
		for _, l := range lines {
			if m := l.ready; m != nil && (v == "" || !l.at.After(at)) {
				v = m[3]
			}
		}
		return v
	}
	for i, l := range lines {
		if m := l.ready; m != nil {
			events = append(events, event{at: l.at, ask: &replayYes{name: l.name, version: m[3], ready: l.at}, lift: after(lines, i)})
		}
		if reLetter.MatchString(l.text) {
			events = append(events, event{at: l.at, busy: l.name})
		}
	}
	end := lines[len(lines)-1].at.Add(5 * time.Minute)
	var yes []replayYes
	var pauses []replayPause
	for len(events) > 0 {
		slices.SortStableFunc(events, func(a, b event) int { return a.at.Compare(b.at) })
		e := events[0]
		events = events[1:]
		switch {
		case e.at.After(end):
			return yes, pauses
		case e.write != "":
			w.line(t, e.at, e.write)
		case e.busy != "":
			a := Answer{Name: e.busy, SessionID: e.busy, Installed: installed(e.at), Verdict: Verdict{Against: []Reason{{Code: "status"}}}}
			w.wave.Apply(&a, e.at, false)
			pauses = append(pauses, replayPause{e.busy, a.Wave})
		default:
			if v := installed(e.at); v != e.ask.version {
				continue // новая версия: сессия спросит о ней своей строкой
			}
			m := regexp.MustCompile(`--resume (\S+) `).FindStringSubmatch(e.lift[0].text)
			a := Answer{Verdict: Verdict{Restart: true}, Name: e.ask.name, SessionID: m[1], Installed: e.ask.version}
			w.wave.Apply(&a, e.at, false)
			if !a.Restart {
				e.at = e.at.Add(time.Minute)
				events = append(events, e)
				continue
			}
			e.ask.at = e.at
			yes = append(yes, *e.ask)
			for _, l := range e.lift {
				events = append(events, event{at: l.at.Add(e.at.Sub(e.ask.ready)), write: l.text})
			}
		}
	}
	return yes, pauses
}

// Авария 16.12: вместо 17 застрявших сессий — по одной на версию, писем-пауз в 20:44 не было бы.
func TestWaveReplay1216(t *testing.T) {
	yes, pauses := replay(t, "wave-1216.log")
	if len(yes) != 2 || yes[0].version != "2.1.349" || yes[0].at.Format("15:04:05") != "19:23:06" || yes[1].version != "2.1.350" {
		t.Errorf("«да»: %+v", yes)
	}
	if len(pauses) != 10 {
		t.Errorf("писем-пауз в журнале %d, ждали 10", len(pauses))
	}
	for _, p := range pauses {
		if !strings.HasPrefix(p.wave, "подъём на 2.1.349 сломан: work-admin, окно доверия к ") {
			t.Errorf("%s: cl отправил бы письмо-паузу, wave=%q", p.name, p.wave)
		}
	}
}

// Переход 18.12 без сбоя: «да» получают все, ждут только те, кто спросил во время пробы.
func TestWaveReplay1218(t *testing.T) {
	yes, pauses := replay(t, "wave-1218.log")
	ready := 0
	for _, l := range readReplay(t, "wave-1218.log") {
		if reReady.MatchString(l.text) {
			ready++
		}
	}
	if len(yes) != ready || ready != 11 {
		t.Errorf("«да» %d из %d готовых", len(yes), ready)
	}
	probeUp := yes[0].at.Add(time.Minute)
	for _, y := range yes {
		wait := y.at.Sub(y.ready)
		if y.ready.After(probeUp) && wait != 0 || wait > time.Minute {
			t.Errorf("%s ждала %v", y.name, wait)
		}
	}
	for _, p := range pauses {
		if p.wave != "" {
			t.Errorf("%s: ложная остановка %q", p.name, p.wave)
		}
	}
}
