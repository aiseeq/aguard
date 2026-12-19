package transcriptrotate

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/policy"
	"github.com/aiseeq/akit/v2/session"
	"github.com/aiseeq/akit/v2/transcriptdb"
)

type fakeDB struct {
	files            []transcriptdb.File
	raw              map[uint64]string
	filesErr, rawErr error
	rawErrByID       map[uint64]error
	onOpen           func(transcriptdb.File)
	calls            int
}

func (d *fakeDB) Files(context.Context, string, map[string]string) ([]transcriptdb.File, error) {
	return d.files, d.filesErr
}
func (d *fakeDB) OpenRaw(_ context.Context, f transcriptdb.File) (io.ReadCloser, error) {
	d.calls++
	if d.onOpen != nil {
		d.onOpen(f)
	}
	if err := d.rawErrByID[f.ID]; err != nil {
		return nil, err
	}
	if d.rawErr != nil {
		return nil, d.rawErr
	}
	return io.NopCloser(strings.NewReader(d.raw[f.ID])), nil
}

type fakeRegistry struct {
	infos []session.Info
	alive map[int]bool
	err   error
}

func (r fakeRegistry) List() ([]session.Info, error)  { return r.infos, r.err }
func (r fakeRegistry) IsAlive(pid int, _ string) bool { return r.alive[pid] }

func fixture(t *testing.T, disk, raw string) (transcriptdb.File, *fakeDB, Hooks, time.Time) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "11111111-1111-4111-8111-111111111111.jsonl")
	if err := os.WriteFile(path, []byte(disk), 0600); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	old := now.Add(-200 * time.Hour)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	f := transcriptdb.File{ID: 1, Path: path, Kind: "claude", Session: "11111111", Size: uint64(st.Size()), Ingested: uint64(st.Size())}
	d := &fakeDB{files: []transcriptdb.File{f}, raw: map[uint64]string{1: raw}}
	proc := t.TempDir()
	state := filepath.Join(t.TempDir(), "state.json")
	h := Hooks{Database: d, Registry: fakeRegistry{alive: map[int]bool{}}, Now: func() time.Time { return now }, ProcRoot: proc, StatePath: state}
	return f, d, h, now
}
func run(t *testing.T, h Hooks) (Result, error) {
	t.Helper()
	c := Default()
	c.Age = policy.Duration(168 * time.Hour)
	return Run(context.Background(), c, h)
}
func diskBytes(t *testing.T, path string) []byte {
	t.Helper()
	b, e := os.ReadFile(path)
	if e != nil {
		t.Fatal(e)
	}
	return b
}

func TestReportMatchAndDiffNeverChangesFiles(t *testing.T) {
	for _, tc := range []struct {
		name, raw string
		match     bool
	}{{"match", "same", true}, {"one byte differs", "sAme", false}} {
		t.Run(tc.name, func(t *testing.T) {
			f, d, h, _ := fixture(t, "same", tc.raw)
			before := diskBytes(t, f.Path)
			got, err := run(t, h)
			if err != nil {
				t.Fatal(err)
			}
			if got.Summary.Checked != 1 {
				t.Fatalf("summary=%+v", got.Summary)
			}
			if got.Summary.Match == 1 != tc.match || got.Summary.Diff == 1 == tc.match {
				t.Fatalf("summary=%+v", got.Summary)
			}
			if string(diskBytes(t, f.Path)) != string(before) {
				t.Fatal("transcript changed")
			}
			if d.calls != 1 {
				t.Fatalf("raw reads=%d", d.calls)
			}
		})
	}
}

func TestShorterThanIngestedAndYoungerAreSkipped(t *testing.T) {
	f, _, h, now := fixture(t, "short", "short")
	h.Database.(*fakeDB).files[0].Size = 99
	h.Database.(*fakeDB).files[0].Ingested = 99
	got, err := run(t, h)
	if err != nil {
		t.Fatal(err)
	}
	if got.Summary.Checked != 0 {
		t.Fatalf("short file checked: %+v", got.Summary)
	}
	if err := os.Chtimes(f.Path, now.Add(-time.Hour), now.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	h.Database.(*fakeDB).files[0].Size = 5
	h.Database.(*fakeDB).files[0].Ingested = 5
	got, err = run(t, h)
	if err != nil {
		t.Fatal(err)
	}
	if got.Summary.Candidates != 0 {
		t.Fatalf("young file candidate: %+v", got.Summary)
	}
}

func TestInodeReplacementInvalidatesCachedCheck(t *testing.T) {
	f, d, h, _ := fixture(t, "same", "same")
	if _, err := run(t, h); err != nil {
		t.Fatal(err)
	}
	path := f.Path
	replacement := path + ".replacement"
	if err := os.WriteFile(replacement, []byte("same"), 0600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-200 * time.Hour)
	_ = os.Chtimes(replacement, old, old)
	if err := os.Rename(replacement, path); err != nil {
		t.Fatal(err)
	}
	got, err := run(t, h)
	if err != nil {
		t.Fatal(err)
	}
	if got.Summary.Checked != 1 || d.calls != 2 {
		t.Fatalf("second pass=%+v raw reads=%d", got.Summary, d.calls)
	}
}

func TestOpenFileAndSessionIDsDefer(t *testing.T) {
	t.Run("open fd", func(t *testing.T) {
		f, _, h, _ := fixture(t, "same", "same")
		root := h.ProcRoot
		if err := os.MkdirAll(filepath.Join(root, "123", "fd"), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(f.Path, filepath.Join(root, "123", "fd", "7")); err != nil {
			t.Fatal(err)
		}
		got, err := run(t, h)
		if err != nil {
			t.Fatal(err)
		}
		if got.Summary.Open != 1 || got.Summary.Checked != 0 {
			t.Fatalf("%+v", got.Summary)
		}
	})
	t.Run("unnamed live session", func(t *testing.T) {
		_, _, h, _ := fixture(t, "same", "same")
		r := fakeRegistry{infos: []session.Info{{Pid: 1, SessionID: "11111111-1111-4111-8111-111111111111", Name: ""}}, alive: map[int]bool{1: true}}
		h.Registry = r
		got, err := run(t, h)
		if err != nil {
			t.Fatal(err)
		}
		if got.Summary.Live != 1 || got.Summary.Checked != 0 {
			t.Fatalf("%+v", got.Summary)
		}
	})
	t.Run("two live sessions share a name", func(t *testing.T) {
		_, _, h, _ := fixture(t, "same", "same")
		r := fakeRegistry{infos: []session.Info{{Pid: 1, SessionID: "11111111-1111-4111-8111-111111111111", Name: "duplicate"}, {Pid: 2, SessionID: "22222222-2222-4222-8222-222222222222", Name: "duplicate"}}, alive: map[int]bool{1: true, 2: true}}
		h.Registry = r
		got, err := run(t, h)
		if err != nil {
			t.Fatal(err)
		}
		if got.Summary.Live != 1 || got.Summary.Checked != 0 {
			t.Fatalf("%+v", got.Summary)
		}
	})
	t.Run("live subagent parent", func(t *testing.T) {
		f, _, h, _ := fixture(t, "same", "same")
		f.Kind = "sub"
		f.Session = "aaaaaaa1"
		f.Parent = "22222222"
		f.Path = filepath.Join(filepath.Dir(f.Path), "22222222-2222-4222-8222-222222222222", "subagents", "agent-aaaaaaaa.jsonl")
		if err := os.MkdirAll(filepath.Dir(f.Path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(f.Path, []byte("same"), 0600); err != nil {
			t.Fatal(err)
		}
		old := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC).Add(-200 * time.Hour)
		if err := os.Chtimes(f.Path, old, old); err != nil {
			t.Fatal(err)
		}
		h.Database.(*fakeDB).files[0] = f
		h.Registry = fakeRegistry{infos: []session.Info{{Pid: 4, SessionID: "22222222-2222-4222-8222-222222222222"}}, alive: map[int]bool{4: true}}
		got, err := run(t, h)
		if err != nil {
			t.Fatal(err)
		}
		if got.Summary.Live != 1 {
			t.Fatalf("%+v", got.Summary)
		}
	})
	t.Run("subagent path must use agent filename form", func(t *testing.T) {
		f, _, _, _ := fixture(t, "same", "same")
		f.Kind = "sub"
		f.Path = filepath.Join(filepath.Dir(f.Path), "22222222-2222-4222-8222-222222222222", "subagents", "not-an-agent.jsonl")
		if got := sessionPathID(f); got.valid {
			t.Fatalf("unexpected session path id: %+v", got)
		}
	})
}

func TestWorkerUnfinishedAndSourceErrors(t *testing.T) {
	t.Run("unfinished worker", func(t *testing.T) {
		f, _, h, _ := fixture(t, "same", "same")
		f.Kind = "codex"
		f.Project = "worker:task1"
		h.Database.(*fakeDB).files[0] = f
		h.WorkerState = t.TempDir()
		if err := os.MkdirAll(filepath.Join(h.WorkerState, "task1"), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(h.WorkerState, "task1", "job.json"), []byte(`{"id":"task1","master":"ticket"}`), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(h.WorkerState, "task1", "status.json"), []byte(`{"phase":"работа"}`), 0600); err != nil {
			t.Fatal(err)
		}
		got, err := run(t, h)
		if err != nil {
			t.Fatal(err)
		}
		if got.Summary.Worker != 1 || got.Summary.Checked != 0 {
			t.Fatalf("%+v", got.Summary)
		}
	})
	t.Run("ended from status.json permits rollout", func(t *testing.T) {
		f, _, h, _ := fixture(t, "same", "same")
		f.Kind = "codex"
		f.Project = "worker:task-complete"
		h.Database.(*fakeDB).files[0] = f
		h.WorkerState = t.TempDir()
		jobDir := filepath.Join(h.WorkerState, "task-complete")
		if err := os.MkdirAll(jobDir, 0700); err != nil {
			t.Fatal(err)
		}
		// The real worker schema stores completion in status.json; job.json has no ended field.
		if err := os.WriteFile(filepath.Join(jobDir, "job.json"), []byte(`{"id":"task-complete","master":"ticket"}`), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(jobDir, "status.json"), []byte(`{"phase":"готово","ended":"2026-12-18T10:00:00Z"}`), 0600); err != nil {
			t.Fatal(err)
		}
		got, err := run(t, h)
		if err != nil {
			t.Fatal(err)
		}
		if got.Summary.Worker != 0 || got.Summary.Rollouts != 1 || got.Summary.Checked != 1 || got.Summary.Match != 1 {
			t.Fatalf("%+v", got.Summary)
		}
	})
	t.Run("registry error", func(t *testing.T) {
		_, _, h, _ := fixture(t, "same", "same")
		h.Registry = fakeRegistry{err: errors.New("broken")}
		if _, err := run(t, h); err == nil {
			t.Fatal("wanted error")
		}
	})
	t.Run("database error", func(t *testing.T) {
		_, d, h, _ := fixture(t, "same", "same")
		d.filesErr = errors.New("offline")
		if _, err := run(t, h); err == nil {
			t.Fatal("wanted error")
		}
	})
}

func TestZeroSecondPassAndReadBudget(t *testing.T) {
	t.Run("zero", func(t *testing.T) {
		_, d, h, _ := fixture(t, "", "ignored")
		d.files = nil
		got, err := run(t, h)
		if err != nil || got.Summary.Checked != 0 {
			t.Fatalf("%+v %v", got, err)
		}
	})
	t.Run("cached", func(t *testing.T) {
		f, d, h, _ := fixture(t, "same", "same")
		if _, err := run(t, h); err != nil {
			t.Fatal(err)
		}
		got, err := run(t, h)
		if err != nil {
			t.Fatal(err)
		}
		if got.Summary.Checked != 0 || got.Summary.Cached != 1 || d.calls != 1 || got.Total.Checked != 1 || got.Total.Match != 1 || got.Total.Bytes != 4 {
			t.Fatalf("second=%+v calls=%d", got.Summary, d.calls)
		}
		if err := os.Remove(f.Path); err != nil {
			t.Fatal(err)
		}
		got, err = run(t, h)
		if err != nil || got.Total.Checked != 1 || got.Summary.Candidates != 0 || got.Summary.Gone != 0 {
			t.Fatalf("removed old record should remain in totals without blocking: %+v %v", got, err)
		}
		if b := diskBytes(t, h.StatePath); strings.Contains(string(b), f.Path) {
			t.Fatalf("запись исчезнувшего файла осталась в состоянии: %s", b)
		}
		if got, err = run(t, h); err != nil || got.Total.Checked != 1 || got.Total.Bytes != 4 {
			t.Fatalf("исчезнувший файл посчитан не один раз: %+v %v", got, err)
		}
	})
	t.Run("gone before compare", func(t *testing.T) {
		f, _, h, _ := fixture(t, "same", "same")
		if err := os.Remove(f.Path); err != nil {
			t.Fatal(err)
		}
		got, err := run(t, h)
		if err != nil || got.Summary.Gone != 0 || got.Summary.Checked != 0 {
			t.Fatalf("%+v %v", got.Summary, err)
		}
	})
	t.Run("budget", func(t *testing.T) {
		f, d, h, _ := fixture(t, "1234", "1234")
		f2 := f
		f2.ID = 2
		f2.Path = filepath.Join(t.TempDir(), "22222222-2222-4222-8222-222222222222.jsonl")
		if err := os.WriteFile(f2.Path, []byte("5678"), 0600); err != nil {
			t.Fatal(err)
		}
		old := time.Now().Add(-200 * time.Hour)
		_ = os.Chtimes(f2.Path, old, old)
		d.files = append(d.files, f2)
		d.raw[2] = "5678"
		h.Budget = 4
		got, err := run(t, h)
		if err != nil {
			t.Fatal(err)
		}
		if got.Summary.Checked != 1 || got.Summary.Budget != 1 || d.calls != 1 {
			t.Fatalf("%+v calls=%d", got.Summary, d.calls)
		}
	})
}

func TestDryRunHooksNeverReadOrWriteStateAndLimitChecks(t *testing.T) {
	f, d, h, _ := fixture(t, "same", "same")
	statePath := h.StatePath
	if err := os.WriteFile(statePath, []byte("invalid daemon state"), 0600); err != nil {
		t.Fatal(err)
	}
	h.StatePath = ""
	h.Limit = 1
	got, err := run(t, h)
	if err != nil || got.Summary.Checked != 1 || d.calls != 1 {
		t.Fatalf("probe=%+v err=%v calls=%d", got.Summary, err, d.calls)
	}
	if string(diskBytes(t, statePath)) != "invalid daemon state" {
		t.Fatal("stateless probe read or changed daemon state")
	}
	if _, err := os.Stat(f.Path); err != nil {
		t.Fatal(err)
	}
}

func TestPathSessionIDsAndLimitCountsChecks(t *testing.T) {
	f, d, h, _ := fixture(t, "same", "same")
	second := f
	second.ID = 2
	second.Path = filepath.Join(t.TempDir(), "22222222-2222-4222-8222-222222222222.jsonl")
	if err := os.WriteFile(second.Path, []byte("same"), 0600); err != nil {
		t.Fatal(err)
	}
	old := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC).Add(-200 * time.Hour)
	if err := os.Chtimes(second.Path, old, old); err != nil {
		t.Fatal(err)
	}
	second.Session = "22222222" // short database id; the full id is in the file name.
	d.files = []transcriptdb.File{f, second}
	d.raw[2] = "same"
	h.Registry = fakeRegistry{infos: []session.Info{{Pid: 2, SessionID: "11111111-1111-4111-8111-111111111111", Name: "same-name"}}, alive: map[int]bool{2: true}}
	h.StatePath = ""
	h.Limit = 1
	got, err := run(t, h)
	if err != nil || got.Summary.Live != 1 || got.Summary.Checked != 1 || got.Summary.Candidates != 2 || d.calls != 1 {
		t.Fatalf("limit must count checked files, with full path session ids: %+v err=%v calls=%d", got.Summary, err, d.calls)
	}
}

func TestPerFileSourceErrorContinuesAndDatabaseFailureKeepsCompletedState(t *testing.T) {
	t.Run("source error continues", func(t *testing.T) {
		f, d, h, _ := fixture(t, "same", "same")
		second := f
		second.ID = 2
		second.Path = filepath.Join(t.TempDir(), "22222222-2222-4222-8222-222222222222.jsonl")
		if err := os.WriteFile(second.Path, []byte("same"), 0600); err != nil {
			t.Fatal(err)
		}
		old := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC).Add(-200 * time.Hour)
		if err := os.Chtimes(second.Path, old, old); err != nil {
			t.Fatal(err)
		}
		d.files = []transcriptdb.File{f, second}
		d.raw[2] = "same"
		d.rawErrByID = map[uint64]error{1: &transcriptdb.SourceError{Err: errors.New("bad raw stream")}}
		got, err := run(t, h)
		if err != nil || got.Summary.Errors != 1 || got.Summary.Checked != 1 || got.Total.Checked != 1 || len(got.Errors) != 1 || !strings.Contains(got.Errors[0], f.Path) {
			t.Fatalf("result=%+v err=%v", got, err)
		}
	})
	t.Run("database unavailable after completed file", func(t *testing.T) {
		f, d, h, _ := fixture(t, "same", "same")
		second := f
		second.ID = 2
		second.Path = filepath.Join(t.TempDir(), "22222222-2222-4222-8222-222222222222.jsonl")
		if err := os.WriteFile(second.Path, []byte("same"), 0600); err != nil {
			t.Fatal(err)
		}
		old := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC).Add(-200 * time.Hour)
		if err := os.Chtimes(second.Path, old, old); err != nil {
			t.Fatal(err)
		}
		d.files = []transcriptdb.File{f, second}
		d.raw[2] = "same"
		// The client wraps a lost connection in a SourceError too.
		d.rawErrByID = map[uint64]error{2: &transcriptdb.SourceError{Err: fmt.Errorf("raw: %w", transcriptdb.ErrUnavailable)}}
		got, err := run(t, h)
		if err == nil || got.Summary.Checked != 1 || got.Total.Checked != 1 {
			t.Fatalf("partial result=%+v err=%v", got, err)
		}
		b, readErr := os.ReadFile(h.StatePath)
		if readErr != nil || !strings.Contains(string(b), f.Path) {
			t.Fatalf("completed file not saved: state=%s err=%v", b, readErr)
		}
	})
}

func TestGoneAfterBecomingCandidateOnlyCountsThatFile(t *testing.T) {
	f, d, h, _ := fixture(t, "same", "same")
	d.onOpen = func(transcriptdb.File) { _ = os.Remove(f.Path) }
	got, err := run(t, h)
	if err != nil || got.Summary.Candidates != 1 || got.Summary.Gone != 1 || got.Summary.Checked != 0 {
		t.Fatalf("result=%+v err=%v", got.Summary, err)
	}
}

// Файл больше предела чтения сверяется первым в проходе, а не откладывается навсегда.
func TestFileAboveBudgetIsChecked(t *testing.T) {
	_, _, h, _ := fixture(t, "12345", "12345")
	h.Budget = 4
	got, err := run(t, h)
	if err != nil || got.Summary.Match != 1 || got.Summary.Budget != 0 {
		t.Fatalf("%+v %v", got.Summary, err)
	}
}

// Файл дописали после сверки: запрос по возрасту его уже не отдаёт, а прежнее «совпало» из итога уходит.
func TestChangedFileLeavesTotals(t *testing.T) {
	f, d, h, _ := fixture(t, "same", "same")
	if _, err := run(t, h); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.Path, []byte("same+"), 0600); err != nil {
		t.Fatal(err)
	}
	d.files = nil
	got, err := run(t, h)
	if err != nil || got.Total.Checked != 0 || got.Total.Match != 0 {
		t.Fatalf("%+v %v", got.Total, err)
	}
}

// База не отвечает с начала прохода: итог прежних сверок остаётся в отчёте.
func TestTotalsSurviveDatabaseOutage(t *testing.T) {
	_, d, h, _ := fixture(t, "same", "same")
	if _, err := run(t, h); err != nil {
		t.Fatal(err)
	}
	d.filesErr = transcriptdb.ErrUnavailable
	got, err := run(t, h)
	if !errors.Is(err, transcriptdb.ErrUnavailable) || got.Total.Match != 1 {
		t.Fatalf("%+v %v", got.Total, err)
	}
}

// Сессию открыли снова после сверки: её файл снова живой, а не «проверен».
func TestCheckedFileOfReopenedSessionIsLive(t *testing.T) {
	_, _, h, _ := fixture(t, "same", "same")
	if _, err := run(t, h); err != nil {
		t.Fatal(err)
	}
	h.Registry = fakeRegistry{infos: []session.Info{{Pid: 2, SessionID: "11111111-1111-4111-8111-111111111111"}}, alive: map[int]bool{2: true}}
	got, err := run(t, h)
	if err != nil || got.Summary.Live != 1 || got.Summary.Cached != 0 {
		t.Fatalf("%+v %v", got.Summary, err)
	}
}

// Файл сменился между Lstat и Open: сверка откладывается, а открытый дескриптор не остаётся в демоне.
func TestChangedBeforeOpenClosesDescriptor(t *testing.T) {
	f, d, _, _ := fixture(t, "same", "same")
	match, outcome, err := checkOne(context.Background(), d, f, identity{Size: 4})
	if match || outcome != changedDuringCheck || err != nil {
		t.Fatalf("match=%v outcome=%v err=%v", match, outcome, err)
	}
	fds, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Fatal(err)
	}
	for _, fd := range fds {
		if link, err := os.Readlink(filepath.Join("/proc/self/fd", fd.Name())); err == nil && link == f.Path {
			t.Fatalf("дескриптор %s остался открытым: %s", fd.Name(), link)
		}
	}
}
