package main

import (
	"bytes"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/evictors"
	"github.com/aiseeq/aguard/internal/iowatch"
)

type collectorRig struct {
	t     *testing.T
	roots iowatch.Roots
	r     *iowatch.DetailReader
	s     *ioService
	at    time.Time
	u     string
}

func setupCollector(t *testing.T) *collectorRig {
	root := t.TempDir()
	s := &ioService{a: &app{stateDir: root}, rec: iowatch.NewRecorder(iowatch.Default()), evictors: evictors.NewAggregate(), evictorPath: root + "/evictors.json"}
	q := &collectorRig{
		t: t, s: s, at: time.Date(2030, 3, 12, 12, 0, 0, 0, time.UTC),
		u:     fmt.Sprintf("/user.slice/user-%d.slice/user@%d.service/", os.Getuid(), os.Getuid()),
		roots: iowatch.Roots{Proc: root + "/proc", Block: root + "/block", Cgroup: root + "/cg"},
	}
	writeIOFile(t, q.roots.Proc+"/meminfo", "MemAvailable: 100000 kB\nDirty: 0 kB\nWriteback: 0 kB\nSwapTotal: 100000 kB\nSwapFree: 90000 kB\n")
	writeIOFile(t, q.roots.Block+"/nvme0n1/dev", "259:0\n")
	if err := os.MkdirAll(q.roots.Block+"/nvme0n1/holders", 0700); err != nil {
		t.Fatal(err)
	}
	q.restart()
	t.Cleanup(func() { q.r.Close() })
	return q
}

func (q *collectorRig) restart() {
	if q.r != nil {
		q.r.Close()
	}
	r, e := iowatch.NewDetailReader(q.roots, "nvme0n1")
	if e != nil {
		q.t.Fatal(e)
	}
	q.r = r
}

func (q *collectorRig) dir(p string) string { return q.roots.Cgroup + q.u + p }

func (q *collectorRig) write(p string, anon, swap, in int) {
	for f, v := range map[string]string{
		"memory.pressure":     "some total=0\nfull total=0\n",
		"io.pressure":         "some total=0\nfull total=0\n",
		"cgroup.procs":        "42\n",
		"cpu.stat":            "usage_usec 0\n",
		"io.stat":             "259:0 rbytes=0 wbytes=0 rios=0 wios=0\n",
		"memory.stat":         fmt.Sprintf("anon %d\nfile_dirty 0\nfile_writeback 0\npswpin %d\npswpout 0\npgmajfault 0\n", anon<<20, in),
		"memory.swap.current": fmt.Sprintln(swap << 20),
	} {
		writeIOFile(q.t, q.dir(p)+"/"+f, v)
	}
}

func (q *collectorRig) sample(sec int, wantSkip bool) {
	q.t.Helper()
	res := readIODetail(q.r, q.at.Add(time.Duration(sec)*time.Second))
	if res.err != nil {
		q.t.Fatal(res.err)
	}
	if (res.skipped != nil) != wantSkip {
		q.t.Fatalf("pass %d: skipped=%v, want skip=%t", sec, res.skipped, wantSkip)
	}
	q.s.detail(res.step)
}

func (q *collectorRig) freeze() *iowatch.Case {
	q.s.cases = []iowatch.Case{{Start: q.at.Add(-time.Second), End: q.at, DurMS: 1000, UserFreeze: &iowatch.UserFreeze{}}}
	q.s.refreshUserFreezeSnapshots(q.at.Add(time.Minute))
	return &q.s.cases[0]
}

func TestCheckLife(t *testing.T) {
	for _, sc := range []string{"stable", "idle", "inner", "empty-bad-stat", "empty-no-stat", "missing", "missing-restart", "missing-swap", "bad-psi", "old-swapin"} {
		t.Run(sc, func(t *testing.T) {
			q := setupCollector(t)
			s := q.s
			ag, app := "agents.slice/worker-job-J.service", "app.slice/app-chrome-123.scope"
			q.write(ag, 1, 0, 0)
			q.write(app, 1, 0, 0)
			q.sample(-40, false)
			q.write(ag, 9, 0, 0)
			q.write(app, 1, 8, 0)
			q.sample(-30, false)
			orig, _ := s.evictors.TimedRows(q.at.Add(-time.Hour), q.at, -1)
			if len(orig) != 1 || len(orig[0].Victims) != 1 || !orig[0].Session {
				t.Fatalf("initial %+v", orig)
			}
			if sc == "old-swapin" {
				q.write(app, 1, 6, 512)
			}
			q.sample(-17, false)
			switch sc {
			case "missing-restart", "missing", "old-swapin":
				if e := os.RemoveAll(q.dir(app)); e != nil {
					t.Fatal(e)
				}
				if sc == "missing-restart" {
					if e := evictors.Save(s.evictorPath, s.evictors); e != nil {
						t.Fatal(e)
					}
					a, e := evictors.Load(s.evictorPath, q.at)
					if e != nil {
						t.Fatal(e)
					}
					s.evictors = a
					q.restart()
				}
			case "bad-psi":
				writeIOFile(t, q.dir(app)+"/io.pressure", "some total=oops\n")
			case "missing-swap":
				writeIOFile(t, q.dir(app)+"/memory.swap.current", "bad\n")
			case "idle", "empty-bad-stat", "empty-no-stat":
				writeIOFile(t, q.dir(app)+"/cgroup.procs", "")
				if sc == "empty-no-stat" {
					if err := os.Remove(q.dir(app) + "/memory.stat"); err != nil {
						t.Fatal(err)
					}
				}
				if sc == "empty-bad-stat" {
					writeIOFile(t, q.dir(app)+"/memory.stat", "anon invalid\n")
				}
			case "inner":
				q.write(app+"/child", 0, 0, 0)
			}
			// Force discovery of the directory change even on coarse-mtime filesystems.
			if err := os.Chtimes(q.dir("app.slice"), q.at, q.at); err != nil {
				t.Fatal(err)
			}
			q.sample(-14, sc == "bad-psi" || sc == "missing-swap" || sc == "empty-bad-stat")
			if sc == "inner" {
				if err := os.RemoveAll(q.dir(app + "/child")); err != nil {
					t.Fatal(err)
				}
			}
			q.write(app, 1, 8, 0)
			q.sample(-4, false)
			if sc == "old-swapin" {
				q.write(ag, 15, 0, 0)
				q.write(app, 1, 14, 0)
			} else {
				q.write(app, 1, 7, 512)
			}
			q.sample(0, false)
			c := q.freeze()
			var b bytes.Buffer
			writeUserFreezeCase(&b, c)
			linked := strings.Contains(b.String(), "Возможная жертва со swap-in")
			want := sc != "missing" && sc != "missing-restart" && sc != "old-swapin"
			uf := c.UserFreeze
			if uf.Evidence == nil || uf.Evidence.SwapInPaths[q.u+app] != 512 || len(uf.Evictors) != 1 ||
				linked != want || (len(uf.Evictors[0].Victims) > 0) != want {
				t.Fatalf("link=%v, want %v, evidence=%+v, rows=%+v\n%s", linked, want, uf.Evidence, uf.Evictors, b.String())
			}
			if want && uf.Evictors[0].Victims[0].Matched != 8<<20 {
				t.Fatalf("lost original match: %+v", uf.Evictors)
			}
			if sc == "old-swapin" && uf.Evictors[0].Matched != 14<<20 {
				t.Fatalf("new match missing: %+v", uf.Evictors)
			}
		})
	}
}

func TestReviewAnonRecovery(t *testing.T) {
	for _, sc := range []string{"stable", "psi", "badmem", "no-anon", "empty-stat", "no-mem-file", "swap", "new"} {
		t.Run(sc, func(t *testing.T) {
			q := setupCollector(t)
			a, v := "agents.slice/worker-job-J.service", "app.slice/app-chrome-1.scope"
			if sc != "new" {
				q.write(a, 128, 0, 0)
				if sc == "no-mem-file" {
					if err := os.Remove(q.dir(a) + "/memory.stat"); err != nil {
						t.Fatal(err)
					}
				}
			}
			q.write(v, 1, 3, 0)
			q.sample(-30, false)
			switch sc {
			case "psi":
				writeIOFile(t, q.dir(a)+"/io.pressure", "oops\n")
			case "no-anon":
				writeIOFile(t, q.dir(a)+"/memory.stat", "file_dirty 0\nfile_writeback 0\n")
			case "empty-stat":
				writeIOFile(t, q.dir(a)+"/memory.stat", "")
			case "badmem":
				writeIOFile(t, q.dir(a)+"/memory.stat", "anon x\n")
			case "swap":
				writeIOFile(t, q.dir(a)+"/memory.swap.current", "invalid\n")
			}
			q.sample(-15, sc == "psi" || sc == "badmem" || sc == "swap")
			q.write(a, 128, 0, 0)
			q.write(v, 1, 11, 0)
			q.sample(-5, false)
			q.write(v, 1, 9, 512)
			q.sample(0, false)
			c := q.freeze()
			var b bytes.Buffer
			writeUserFreezeCase(&b, c)
			if c.UserFreeze.Evidence.SwapInPaths[q.u+v] != 512 || len(c.UserFreeze.Evictors) != 0 ||
				strings.Contains(b.String(), q.u+a) {
				t.Fatalf("128 MiB baseline counted as growth:\n%s", b.String())
			}

			// The missing reading must not suppress later real growth.
			q.write(a, 131, 0, 0)
			q.write(v, 1, 13, 512)
			q.sample(5, false)
			rows, _ := q.s.evictors.TimedRows(q.at, q.at.Add(5*time.Second), -1)
			if len(rows) != 1 || rows[0].Cgroup != q.u+a || rows[0].Matched != 3<<20 {
				t.Fatalf("growth after recovery: %+v", rows)
			}
		})
	}
}

func TestReviewUnlinkedGapRestart(t *testing.T) {
	for _, restart := range []int{0, -30, -17} {
		t.Run(fmt.Sprintf("restart=%d", restart), func(t *testing.T) {
			q := setupCollector(t)
			s := q.s
			a, v := "agents.slice/worker-job-J.service", "app.slice/app-chrome-1.scope"
			q.write(a, 1, 0, 0)
			q.write(v, 1, 3, 0)
			q.sample(-30, false)
			if err := os.RemoveAll(q.dir(v)); err != nil {
				t.Fatal(err)
			}
			reload := func() {
				if err := s.saveEvictorsStop(q.at.Add(time.Duration(restart) * time.Second)); err != nil {
					t.Fatal(err)
				}
				ag, err := evictors.Load(s.evictorPath, q.at)
				if err != nil {
					t.Fatal(err)
				}
				s.evictors = ag
				q.restart()
				s.rec = iowatch.NewRecorder(iowatch.Default())
			}
			if restart == -30 {
				reload()
			}
			q.sample(-17, false)
			if restart == -17 {
				reload()
			}
			q.write(v, 1, 1, 0)
			q.sample(-6, false)
			q.write(a, 9, 0, 0)
			q.write(v, 1, 9, 0)
			q.sample(-3, false)
			q.write(v, 1, 7, 512)
			q.sample(0, false)
			uf := q.freeze().UserFreeze
			if uf.Evidence.SwapInPaths[q.u+v] != 512 || len(uf.Evictors) != 1 ||
				uf.Evictors[0].Matched != 8<<20 || len(uf.Evictors[0].Victims) != 0 {
				t.Fatalf("gap inside freeze window: %+v", uf)
			}
		})
	}
}
