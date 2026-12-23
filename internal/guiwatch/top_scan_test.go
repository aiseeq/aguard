package guiwatch

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/policy"
)

const (
	topRigStep  = .25 // секунд между замерами
	topRigTicks = 25  // hog занимает ядро целиком
)

// topRig ведёт сторожа шагами step, как рабочий цикл: цель фризит по заданным промежуткам, процесс hog ест ядро.
type topRig struct {
	t      *testing.T
	w      *Watcher
	root   string
	pid    int
	t0, at time.Time
	hog    int
	scans  int
}

func newTopRig(t *testing.T) *topRig {
	t.Helper()
	root, dir, pid, at := fixture(t)
	stubJournalctl(t)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	r := &topRig{t: t, root: root, pid: pid, t0: at, at: at, hog: 9000}
	r.w = New(root, dir, Default(), []Target{{Name: "victim", PID: pid, Main: true}})
	r.w.clock = func() (time.Duration, time.Duration, error) { return 0, 0, nil }
	r.w.now = func() time.Time { return r.at }
	t.Cleanup(r.w.closeAll)
	r.set("S")
	return r
}

func (r *topRig) second(x float64) time.Time {
	return r.t0.Add(time.Duration(x * float64(time.Second)))
}

func (r *topRig) set(state string) {
	r.t.Helper()
	pid := fmt.Sprint(r.pid)
	write(r.t, filepath.Join(r.root, pid, "stat"), statLineCPU(state, 100, 5))
	write(r.t, filepath.Join(r.root, pid, "task", pid, "stat"), statLineCPU(state, 100, 5))
	write(r.t, filepath.Join(r.root, "50", "stat"), statLineCPU("R", 10, r.hog))
}

// run шагает от from до to; freezes — пары «начало, конец» фризов. Обходы считаются по отметке lastTop.
func (r *topRig) run(from, to float64, freezes ...float64) {
	r.t.Helper()
	for x := from; x < to; x += topRigStep {
		state := "S"
		for i := 0; i < len(freezes); i += 2 {
			if x >= freezes[i] && x < freezes[i+1] {
				state = "D"
			}
		}
		last := r.w.lastTop
		r.at = r.second(x)
		r.hog += topRigTicks
		r.set(state)
		if err := r.w.step(r.at); err != nil {
			r.t.Fatal(err)
		}
		if !r.w.lastTop.Equal(last) {
			r.scans++
		}
	}
}

// fill занимает предел срезов чужим срезом: место освободится в секунду freeAt.
func (r *topRig) fill(freeAt float64) {
	r.w.Config.MaxPerHour = 1
	r.w.document.Slices = append(r.w.document.Slices, Slice{ID: "full", Target: "other", PID: 7, Start: r.t0.Add(-2 * time.Hour), End: r.second(freeAt).Add(-time.Hour)})
}

// victims — срезы цели с содержимым, выгруженным на диск.
func (r *topRig) victims() []Slice {
	r.t.Helper()
	var out []Slice
	for i := range r.w.document.Slices {
		item := r.w.document.Slices[i]
		if item.Target != "victim" {
			continue
		}
		if _, err := r.w.loadSliceContents(&item); err != nil {
			r.t.Fatal(err)
		}
		out = append(out, item)
	}
	return out
}

func (r *topRig) hogMS(item Slice) uint64 {
	for _, p := range item.Top {
		if p.PID == 50 {
			return p.CPUMS
		}
	}
	return 0
}

// Процессы обходятся дважды на срез — база и сам срез — и ни разу ради эпизода, которому среза не достанется.
func TestTopScansPerEpisode(t *testing.T) {
	never := 7200.0
	minute := []float64{}
	for x := 1.0; x < 60; x += 3 {
		minute = append(minute, x, x+topRigStep)
	}
	for _, c := range []struct {
		name          string
		freeAt, until float64 // freeAt 0 — предел свободен
		freezes       []float64
		scans, slices int
		hogMS         uint64
	}{
		{"тихо", 0, 12, nil, 0, 0, 0},
		{"короткий рывок", 0, 12, []float64{1, 1.25}, 1, 0, 0},
		{"минута коротких рывков", 0, 61, minute, 20, 0, 0},
		{"фриз 8 с", 0, 20, []float64{1, 9}, 2, 1, 750},
		{"предел исчерпан, фриз", never, 14, []float64{1, 6}, 0, 0, 0},
		{"предел исчерпан, рывок", never, 14, []float64{1, 1.5}, 0, 0, 0},
		{"место освободилось посреди фриза", 3, 16, []float64{1, 8}, 2, 1, 1000},
		{"место освободилось под конец фриза", 4, 16, []float64{1, 4.9}, 2, 1, 1500},
		{"место освободилось в хвосте", 7, 16, []float64{1, 5}, 0, 1, 0},
		{"место освободилось в последнюю секунду, рядом второй фриз", 4.25, 20, []float64{1, 5, 7, 12}, 2, 1, 1250},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newTopRig(t)
			if c.freeAt > 0 {
				r.fill(c.freeAt)
			}
			r.run(0, c.until, c.freezes...)
			got := r.victims()
			if r.scans != c.scans || len(got) != c.slices {
				t.Fatalf("обходов %d, срезов %d; want %d и %d", r.scans, len(got), c.scans, c.slices)
			}
			if c.slices == 1 && got[0].Start.After(r.second(c.freezes[0])) {
				t.Errorf("первый фриз не попал в срез: начало %v", got[0].Start)
			}
			if c.slices == 1 && r.hogMS(got[0]) != c.hogMS {
				t.Errorf("hog в top %d мс, want %d: %v", r.hogMS(got[0]), c.hogMS, got[0].Top)
			}
		})
	}
}

// Обновление и слияние среза оставляют top того эпизода, который срез создал.
func TestTopSurvivesUpdateAndMerge(t *testing.T) {
	r := newTopRig(t)
	r.run(0, 12, 1, 4)
	if got := r.victims(); len(got) != 1 || r.hogMS(got[0]) != 750 || r.scans != 2 {
		t.Fatalf("после обновлений: обходов %d, %+v", r.scans, got)
	}
	r.run(12, 25, 12, 14)
	if got := r.victims(); len(got) != 1 || got[0].Merged != 1 || r.hogMS(got[0]) != 750 || r.scans != 3 {
		t.Fatalf("после слияния: обходов %d, %+v", r.scans, got)
	}
	// предел исчерпан: слиянию место не нужно, а база ему ни к чему
	r.w.Config.MaxPerHour = 1
	r.run(25, 40, 25, 27)
	if got := r.victims(); len(got) != 1 || got[0].Merged != 2 || r.scans != 3 {
		t.Fatalf("после слияния при исчерпанном пределе: обходов %d, %+v", r.scans, got)
	}
}

// Обход ради поиска целей счётчиков не хранит: эпизод сразу после него снимает свою базу, а не берёт прошлую.
func TestTargetScanIsNotTopBase(t *testing.T) {
	r := newTopRig(t)
	r.run(0, 40, 1, 4)
	if err := r.w.scanTop(true); err != nil {
		t.Fatal(err)
	}
	r.run(40, 52, 40, 43)
	if got := r.victims(); len(got) != 2 || r.hogMS(got[1]) != 750 {
		t.Fatalf("срезы %+v", got)
	}
}

// Фриз, ждавший места, пишется и при разрыве опроса, и при смерти цели.
func TestWaitingEpisodeWrittenOnGapAndDeath(t *testing.T) {
	for name, end := range map[string]func(r *topRig) error{
		"разрыв опроса": func(r *topRig) error { return r.w.recordSamplerGap(r.at, 10*time.Second) },
		"смерть цели":   func(r *topRig) error { return r.w.forget(r.pid) },
	} {
		t.Run(name, func(t *testing.T) {
			r := newTopRig(t)
			r.fill(6)
			r.run(0, 5, 1, 99)
			if len(r.victims()) != 0 {
				t.Fatal("срез записан сверх предела")
			}
			r.at = r.second(15)
			if err := end(r); err != nil {
				t.Fatal(err)
			}
			if got := r.victims(); len(got) != 1 || !got[0].End.Equal(r.second(4.75)) {
				t.Fatalf("срезы %+v", got)
			}
		})
	}
}

// Предел занял другой эпизод уже после базы: когда место освободится, база снимается заново, иначе окно top растянулось бы
// на всё ожидание. Подавленный эпизод посчитан один раз.
func TestTopBaseRetakenAfterSuppression(t *testing.T) {
	r := newTopRig(t)
	r.run(0, 1.5, 1, 99)
	r.fill(6)
	r.run(1.5, 16, 1, 10)
	got := r.victims()
	if len(got) != 1 || r.hogMS(got[0]) != 1000 || r.w.document.Suppressed != 1 {
		t.Fatalf("подавлено %d, срезы %+v", r.w.document.Suppressed, got)
	}
}

// Рендерер опрашивается реже min_stall: порог переходит первый же плохой замер, и срез пишется сразу.
func TestRareRendererSingleBadSampleGetsSlice(t *testing.T) {
	r := newTopRig(t)
	r.w.PIDs[0].Main = false
	r.w.Config.RendererEvery = policy.Duration(time.Second)
	r.run(0, 12, 1.75, 2.25)
	if got := r.victims(); len(got) != 1 {
		t.Fatalf("срезов %d, want 1", len(got))
	}
}

// Процесс старше базы, который она не прочла, в top не идёт: его прошлое CPU к эпизоду не относится.
func TestTopSkipsOldProcessMissedByBaseline(t *testing.T) {
	r := newTopRig(t)
	r.run(0, 1.5, 1, 99)
	write(t, filepath.Join(r.root, "60", "stat"), statLineCPU("R", 20, 500000))
	r.run(1.5, 12, 1, 4)
	got := r.victims()
	if len(got) != 1 {
		t.Fatalf("срезов %d, want 1", len(got))
	}
	for _, p := range got[0].Top {
		if p.PID == 60 {
			t.Fatalf("в top попал процесс со всем временем жизни: %v", got[0].Top)
		}
	}
}

// Остановка сторожа дописывает и закрывающийся эпизод, когда текущий до среза не дорос.
func TestFinishAllWritesClosingBesideShortEpisode(t *testing.T) {
	r := newTopRig(t)
	r.run(0, 7.25, 1, 5, 7, 99)
	s := r.w.states[r.pid]
	if s == nil || len(s.closing) != 1 || s.episode == nil || s.episode.detected {
		t.Fatalf("нет закрывающегося эпизода рядом с коротким: %+v", s)
	}
	if err := r.w.finishAll(r.at, false); err != nil {
		t.Fatal(err)
	}
	if s.closing != nil || s.episode != nil || !s.lastWritten.Equal(r.at) {
		t.Fatalf("закрывающийся эпизод не дописан: lastWritten=%v, want %v", s.lastWritten, r.at)
	}
}
