package orphans

import (
	"fmt"
	"maps"
	"slices"
	"time"
)

// Пороги за час бодрствования — часовой эквивалент замера мастера 02.12 14:04–14:07 на простаивающих
// демонах: ksecretd 0,2 с CPU и 170 КиБ IO; вспомогательные процессы 0,2–0,4 с
// и 24–56 КиБ. pidstat и strace -o дают заметно больше. Контейнерный порог
// намеренно такой же; его превышение может дать лишнее письмо, но не снятие.
const (
	ProgressCPUThreshold = 36.0
	ProgressIOThreshold  = 1 << 20
)

// Counters — накопленные счётчики одного процесса (CPU в секундах, IO в байтах).
type Counters struct {
	CPU float64 `json:"cpu"`
	IO  uint64  `json:"io"`
}

// Measurement — полный доступный снимок счётчиков для дерева.
type Measurement struct {
	Counters map[string]Counters
	Known    bool
}

// WindowBase — база текущего окна.
type WindowBase struct {
	At       time.Time           `json:"at"`
	Awake    time.Duration       `json:"awake"`
	BootID   string              `json:"boot_id,omitempty"`
	Counters map[string]Counters `json:"counters"`
	Known    bool                `json:"known"`
}

// WindowResult — итог последнего закрытого окна.
type WindowResult struct {
	At       time.Time `json:"at"`
	Progress string    `json:"progress"` // none, yes, unknown
	CPU      float64   `json:"cpu"`
	IO       uint64    `json:"io"`
}

// ApplyProgress переводит Reap в Wait/Busy/Reap по счётчикам и связывает pasta.
func ApplyProgress(trees []Tree, measures map[string]Measurement, st *State, now time.Time, awake, window time.Duration, bootID string) {
	if st.Windows == nil {
		st.Windows = map[string]WindowBase{}
	}
	if st.LastWindow == nil {
		st.LastWindow = map[string]WindowResult{}
	}
	for i := range trees {
		t := &trees[i]
		if t.Verdict != Reap && t.Verdict != Wait {
			continue
		}
		key := t.RootKey()
		m := measures[key]
		base, ok := st.Windows[key]
		if !ok {
			st.Windows[key] = windowBase(now, awake, m, bootID)
			t.Verdict, t.Reason = Wait, "окно прогресса начато"
			continue
		}
		if shouldResetProgressWindow(base, awake, bootID) {
			// Windows are keyed by pid@start tick and pruned against each live snapshot.
			// A missing or changed boot ID, or an awake regression, starts a new window.
			// A closing sample can miss a child's progress if its parent was read
			// before the child finished and the child exits before its own read;
			// the child is gone from the next snapshot, so that progress is lost.
			// We accept this bounded snapshot race: the tree still needs a complete
			// quiet min_dead window, and retaining exited-child counters needs a
			// separate persistent source of child history.
			st.Windows[key] = windowBase(now, awake, m, bootID)
			delete(st.LastWindow, key)
			t.Verdict, t.Reason = Wait, "окно прогресса сброшено после перезагрузки или старого состояния"
			continue
		}
		if awake-base.Awake < window {
			if !m.Known {
				base.Known = false
				st.Windows[key] = base
			}
			if result, exists := st.LastWindow[key]; exists && result.Progress != "none" {
				t.Verdict, t.Reason = Busy, "работает: последнее закрытое окно показывает прогресс или неизвестный замер"
			} else if t.Verdict == Reap {
				t.Verdict, t.Reason = Wait, "окно прогресса ещё не закрыто"
			}
			continue
		}
		result := compareWindow(base, m, now, window)
		st.LastWindow[key] = result
		st.Windows[key] = windowBase(now, awake, m, bootID)
		switch result.Progress {
		case "none":
			deadAt := t.DeadBy
			if t.Root.StartAt.After(deadAt) {
				deadAt = t.Root.StartAt
			}
			if now.Sub(deadAt) >= window {
				t.Verdict, t.Reason = Reap, fmt.Sprintf("полное окно без прогресса (CPU %.1f с, IO %d Б)", result.CPU, result.IO)
			} else {
				t.Verdict, t.Reason = Wait, fmt.Sprintf("нет полного окна без прогресса (CPU %.1f с, IO %d Б)", result.CPU, result.IO)
			}
		case "yes":
			t.Verdict, t.Reason = Busy, fmt.Sprintf("работает: прирост CPU %.1f с, IO %d Б", result.CPU, result.IO)
		case "unknown":
			t.Verdict, t.Reason = Busy, "прогресс неизвестен: счётчики недоступны"
		}
	}
	LinkPasta(trees)
}

func shouldResetProgressWindow(base WindowBase, awake time.Duration, bootID string) bool {
	bootChanged := bootID != "" && (base.BootID == "" || base.BootID != bootID)
	return bootChanged || base.Awake <= 0 || awake < base.Awake
}

func windowBase(now time.Time, awake time.Duration, m Measurement, bootID string) WindowBase {
	c := make(map[string]Counters, len(m.Counters))
	maps.Copy(c, m.Counters)
	return WindowBase{At: now, Awake: awake, BootID: bootID, Counters: c, Known: m.Known}
}

func compareWindow(base WindowBase, current Measurement, now time.Time, window time.Duration) WindowResult {
	r := WindowResult{At: now, Progress: "unknown"}
	if !base.Known || !current.Known {
		return r
	}
	r.Progress = "none"
	for _, key := range slices.Sorted(maps.Keys(current.Counters)) {
		cur := current.Counters[key]
		old, existed := base.Counters[key]
		cpu, io := cur.CPU, cur.IO
		if existed {
			cpu -= old.CPU
			if cur.IO >= old.IO {
				io = cur.IO - old.IO
			} else {
				io = cur.IO // счётчик обнулился: новое значение — прирост нового процесса
			}
			if cpu < 0 {
				cpu = cur.CPU
			}
		}
		r.CPU += cpu
		r.IO += io
	}
	// Scale hourly noise thresholds with the observation window so a shorter
	// configured min_dead does not make an active tree easier to reap.
	if window <= 0 {
		window = time.Hour
	}
	factor := float64(window) / float64(time.Hour)
	if r.CPU >= ProgressCPUThreshold*factor || float64(r.IO) >= float64(ProgressIOThreshold)*factor {
		r.Progress = "yes"
	}
	return r
}
