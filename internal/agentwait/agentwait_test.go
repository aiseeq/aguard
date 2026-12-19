package agentwait

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/statefile"

	"github.com/aiseeq/akit/v2/transcript"
	"github.com/aiseeq/akit/v2/transcript/waits"
)

var stamp = time.Date(2026, 10, 27, 10, 0, 0, 0, time.UTC)

func at(min int) string { return stamp.Add(time.Duration(min) * time.Minute).Format(time.RFC3339) }

func readForTest(p *Pass, f Source, s *File, now time.Time, limit int64) ([]Wait, int64, error) {
	return p.readWithReader(f, s, now, limit, bufio.NewReaderSize(bytes.NewReader(nil), 1<<20))
}

// read keeps older black-box probes working; production calls readWithReader
// with the Run-scoped buffer.
func (p *Pass) read(f Source, s *File, now time.Time, limit int64) ([]Wait, int64, error) {
	return readForTest(p, f, s, now, limit)
}

func processWorkerTasksForTest(p *Pass, st *State, now time.Time) ([]Source, []error, error) {
	if st.Files == nil {
		st.Files = make(map[string]*File)
	}
	return p.processWorkerTasks(&st.Workers, st.Workers.Tasks, false, 0, st, now)
}

func hasKey[K comparable, V any](m map[K]V, key K) bool {
	_, ok := m[key]
	return ok
}

func TestCodexTokenCountReachesWaitRecognizer(t *testing.T) {
	c := &chunk{rec: waits.New(), parser: transcript.NewParser(), src: Source{Runner: RunnerCodex},
		seen: map[string]int64{}, linePos: map[int]int64{}, openAt: map[int]int64{}}
	c.rec.Add(transcript.Event{Role: transcript.Cmd, Who: "exec_command", Text: "sleep 60", CallID: "c1", Time: stamp})
	c.add([]byte(`{"timestamp":"2026-10-27T10:00:01Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"total_tokens":52},"last_token_usage":{"input_tokens":50,"total_tokens":52}}}}`), 0)
	c.keep(c.rec.Close())
	if len(c.out) != 1 || c.out[0].Tokens != 52 {
		t.Fatalf("parsed Codex wait = %#v, want one wait with 52 tokens", c.out)
	}
}

func TestCodexAgentDoesNotLeakIntoWait(t *testing.T) {
	f := Source{Runner: RunnerCodex, Agent: "internal-marker"}
	w := f.wait(&waits.Wait{Start: stamp}, "session")
	if w.Agent != "" {
		t.Fatalf("Codex Agent leaked into Wait: %q", w.Agent)
	}
}

func TestWorkerFinalTaskSurvivesRootChange(t *testing.T) {
	projects, workers := t.TempDir(), t.TempDir()
	rel := filepath.Join("t", "codex", "sessions", "2026", "11", "18", "rollout-x.jsonl")
	path := filepath.Join(workers, rel)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	key := RunnerCodex + "/" + filepath.ToSlash(rel)
	st := &State{Started: true, Files: map[string]*File{key: {Offset: info.Size()}}, Workers: workerCache{
		RootMod: 1,
		Tasks: map[string]*workerTask{"t": {Done: true, Final: true, StatusRead: true,
			Sources: []workerTranscript{{Key: key, Size: info.Size(), Mtime: info.ModTime().UnixNano()}}}},
	}}
	p := &Pass{Projects: projects, Workers: workers, Budget: 1 << 20, MaxOpen: 6 * time.Hour}
	for round := range 2 {
		if _, err := p.Run(st, stamp.Add(time.Duration(round)*time.Minute)); err != nil {
			t.Fatal(err)
		}
		if st.Workers.Tasks["t"] == nil {
			t.Fatalf("round %d: final task dropped from worker cache", round)
		}
		if s := st.Files[key]; s == nil || s.Offset != info.Size() {
			t.Fatalf("round %d: transcript state lost: %+v", round, st.Files[key])
		}
	}
}

func TestStateRoundTripMainFormat(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "offsets.json")
	mainFiles := `{"started":true,"files":{"claude/p/s.jsonl":{"offset":123,"seen":{"toolu_old":45},"line":7,"pending_at":20,"open_at":{"3":19},"cwd":"/home/alice/project"}}}`
	mainWorkers := `{"root_mod":99,"tasks":{"task-1":{"status_mod":11,"status_size":22,"done":true,"final":true,"status_read":true,"ended":"2026-11-27T10:00:00Z","prune_check_at":"2026-11-27T11:00:00Z","sources":[{"key":"codex/task-1.jsonl","size":33,"mtime":44}]}}}`
	if err := os.WriteFile(path, []byte(mainFiles), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(workerCachePath(path), []byte(mainWorkers), 0o600); err != nil {
		t.Fatal(err)
	}
	want, err := LoadState(path)
	if err != nil {
		t.Fatal(err)
	}
	want.Files["claude/p/s.jsonl"].Offset++
	want.Files["claude/p/s.jsonl"].Pending = pendingForTest("round-trip")
	if err := want.Save(path); err != nil {
		t.Fatal(err)
	}
	got, err := LoadState(path)
	if err != nil {
		t.Fatal(err)
	}
	if want.Started != got.Started || !persistedFilesEqual(want.Files, got.Files) || !reflect.DeepEqual(want.Workers, got.Workers) {
		t.Fatalf("round trip main format changed state: started %v/%v files equal=%v workers equal=%v", want.Started, got.Started,
			persistedFilesEqual(want.Files, got.Files), reflect.DeepEqual(want.Workers, got.Workers))
	}
}

func TestWorkerTaskDeletedDuringLegacyCacheMigrationCanReturn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "offsets.json")
	task := &workerTask{StatusMod: 11, StatusSize: 22, Done: true, Ended: stamp}
	legacy, err := json.Marshal(struct {
		Started bool             `json:"started"`
		Files   map[string]*File `json:"files"`
		Workers workerCache      `json:"workers"`
	}{true, map[string]*File{}, workerCache{Tasks: map[string]*workerTask{"task": task}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, legacy, 0o600); err != nil {
		t.Fatal(err)
	}
	st, err := LoadState(path)
	if err != nil {
		t.Fatal(err)
	}
	delete(st.Workers.Tasks, "task")
	st.workersDirty = true
	if err := st.Save(path); err != nil {
		t.Fatal(err)
	}
	st.Workers.Tasks["task"] = task
	st.workersDirty = true
	if err := st.Save(path); err != nil {
		t.Fatal(err)
	}
	got, err := LoadState(path)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got.Workers.Tasks["task"], task) {
		t.Fatalf("re-added task missing after legacy cache migration: got %#v want %#v", got.Workers.Tasks["task"], task)
	}
}

func persistedFilesEqual(a, b map[string]*File) bool {
	if len(a) != len(b) {
		return false
	}
	for key, left := range a {
		right, ok := b[key]
		if !ok {
			return false
		}
		if left == nil || right == nil {
			if left != right {
				return false
			}
			continue
		}
		leftFields, rightFields := *left, *right
		leftFields.Pending, rightFields.Pending = nil, nil
		if !reflect.DeepEqual(leftFields, rightFields) {
			return false
		}
		leftPending, leftErr := json.Marshal(left.Pending)
		rightPending, rightErr := json.Marshal(right.Pending)
		if leftErr != nil || rightErr != nil || !bytes.Equal(leftPending, rightPending) {
			return false
		}
	}
	return true
}

func TestFileIntegerMapsPreserveJSONSemantics(t *testing.T) {
	var got File
	if err := json.Unmarshal([]byte(`{"seen":{"first":1},"seen":{"x\u0031":2,"first":3},"open_at":{"-4":5,"2":null}}`), &got); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got.Seen, map[string]int64{"first": 3, "x1": 2}) {
		t.Fatalf("Seen = %#v", got.Seen)
	}
	if !reflect.DeepEqual(got.OpenAt, map[int]int64{-4: 5, 2: 0}) {
		t.Fatalf("OpenAt = %#v", got.OpenAt)
	}
}

func TestStateSnapshotReusesFileDecodeBufferWithoutLeakingFields(t *testing.T) {
	var got State
	data := `{"files":{"first":{"offset":1,"seen":{"old":2},"cwd":"/old"},"nil":null,"last":{"offset":3}}}`
	if err := decodeStateSnapshot(strings.NewReader(data), &got); err != nil {
		t.Fatal(err)
	}
	if got.Files["nil"] != nil {
		t.Fatalf("null file decoded as %#v", got.Files["nil"])
	}
	if file := got.Files["last"]; file == nil || file.Offset != 3 || file.Seen != nil || file.Cwd != "" {
		t.Fatalf("fields from preceding record leaked into last file: %#v", file)
	}
}

func TestSavePersistsEveryFileFieldChange(t *testing.T) {
	tests := []struct {
		name   string
		change func(*File)
		check  func(*testing.T, *File)
	}{
		{"offset", func(f *File) { f.Offset++ }, func(t *testing.T, f *File) {
			if f.Offset != 11 {
				t.Fatalf("Offset = %d", f.Offset)
			}
		}},
		{"seen", func(f *File) { f.Seen["old"] = 21 }, func(t *testing.T, f *File) {
			if f.Seen["old"] != 21 {
				t.Fatalf("Seen = %v", f.Seen)
			}
		}},
		{"pending", func(f *File) { f.Pending = pendingForTest("changed") }, func(t *testing.T, f *File) {
			if f.Pending == nil {
				t.Fatal("Pending is nil")
			}
			encoded, err := f.Pending.MarshalJSON()
			if err != nil || !bytes.Contains(encoded, []byte("changed")) {
				t.Fatalf("Pending = %s, err=%v", encoded, err)
			}
		}},
		{"line", func(f *File) { f.Line = 22 }, func(t *testing.T, f *File) {
			if f.Line != 22 {
				t.Fatalf("Line = %d", f.Line)
			}
		}},
		{"pending_at", func(f *File) { f.PendingAt = 23 }, func(t *testing.T, f *File) {
			if f.PendingAt != 23 {
				t.Fatalf("PendingAt = %d", f.PendingAt)
			}
		}},
		{"open_at", func(f *File) { f.OpenAt[3] = 24 }, func(t *testing.T, f *File) {
			if f.OpenAt[3] != 24 {
				t.Fatalf("OpenAt = %v", f.OpenAt)
			}
		}},
		{"cwd", func(f *File) { f.Cwd = "/changed" }, func(t *testing.T, f *File) {
			if f.Cwd != "/changed" {
				t.Fatalf("Cwd = %q", f.Cwd)
			}
		}},
		{"pending_bad", func(f *File) { f.PendingBad = true }, func(t *testing.T, f *File) {
			if !f.PendingBad {
				t.Fatal("PendingBad was not saved")
			}
		}},
		{"pending_error", func(f *File) { f.PendingError = "changed error" }, func(t *testing.T, f *File) {
			if f.PendingError != "changed error" {
				t.Fatalf("PendingError = %q", f.PendingError)
			}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "offsets.json")
			initial := &State{Started: true, Files: map[string]*File{"transcript": {
				Offset: 10, Seen: map[string]int64{"old": 20}, Line: 1, PendingAt: 2,
				OpenAt: map[int]int64{3: 4}, Cwd: "/original", Pending: pendingForTest("original"),
			}}}
			if err := initial.Save(path); err != nil {
				t.Fatal(err)
			}
			state, err := LoadState(path)
			if err != nil {
				t.Fatal(err)
			}
			tt.change(state.Files["transcript"])
			if err := state.Save(path); err != nil {
				t.Fatal(err)
			}
			got, err := LoadState(path)
			if err != nil {
				t.Fatal(err)
			}
			tt.check(t, got.Files["transcript"])
		})
	}
}

func TestSaveFingerprintTracksStateAfterWrite(t *testing.T) {
	path := filepath.Join(t.TempDir(), "offsets.json")
	state := &State{Started: true, Files: map[string]*File{"transcript": {Offset: 10}}}
	if err := state.Save(path); err != nil {
		t.Fatal(err)
	}
	state, err := LoadState(path)
	if err != nil {
		t.Fatal(err)
	}
	f := state.Files["transcript"]
	f.Offset = 20
	f.Cwd = strings.Repeat("x", 300<<10)
	if err := state.Save(path); err != nil {
		t.Fatal(err)
	}
	if _, err := statefile.Load(path); err != nil {
		t.Fatal(err)
	}
	f.Offset = 10
	f.Cwd = ""
	if err := state.Save(path); err != nil {
		t.Fatal(err)
	}
	got, err := LoadState(path)
	if err != nil {
		t.Fatal(err)
	}
	if got.Files["transcript"].Offset != 10 || got.Files["transcript"].Cwd != "" {
		t.Fatalf("reverted state was lost after intervening load: %+v", got.Files["transcript"])
	}
}

func TestEveryPersistedFieldRoundTripsAndAffectsFingerprint(t *testing.T) {
	base := &File{Offset: 41, Seen: map[string]int64{"seen": 42}, Pending: pendingForTest("m3"), Line: 43, PendingAt: 44, OpenAt: map[int]int64{4: 45}, Cwd: "/m3", PendingBad: true, PendingError: "m3 error"}
	encoded, err := json.Marshal(base)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := decodeFileBytes(encoded)
	if err != nil {
		t.Fatal(err)
	}
	if !persistedFilesEqual(map[string]*File{"file": base}, map[string]*File{"file": decoded}) {
		t.Fatalf("File persisted fields differ after Marshal and read: got %#v want %#v", decoded, *base)
	}
	mutations := map[string]func(*File){
		"Offset": func(f *File) { f.Offset++ }, "Seen": func(f *File) { f.Seen["new"]++ }, "Pending": func(f *File) { f.Pending = pendingForTest("changed") },
		"Line": func(f *File) { f.Line++ }, "PendingAt": func(f *File) { f.PendingAt++ }, "OpenAt": func(f *File) { f.OpenAt[5] = 46 },
		"Cwd": func(f *File) { f.Cwd += "/changed" }, "PendingBad": func(f *File) { f.PendingBad = false }, "PendingError": func(f *File) { f.PendingError += " changed" },
	}
	fileType := reflect.TypeFor[File]()
	fileValue := reflect.ValueOf(base).Elem()
	persistedFileFields := 0
	for i := 0; i < fileType.NumField(); i++ {
		field := fileType.Field(i)
		if field.PkgPath != "" || field.Tag.Get("json") == "-" {
			continue
		}
		persistedFileFields++
		if _, ok := mutations[field.Name]; !ok {
			t.Fatalf("File reflection guard has no mutation for %s", field.Name)
		}
		if fileValue.Field(i).IsZero() {
			t.Fatalf("File reflection sample field %s is zero", field.Name)
		}
	}
	if len(mutations) != persistedFileFields {
		t.Fatalf("File reflection guard has %d mutations for %d persisted fields", len(mutations), persistedFileFields)
	}
	fileHash := func(f *File) [32]byte {
		sum, err := hashFile(sha256.New(), f, make([]byte, 8))
		if err != nil {
			t.Fatal(err)
		}
		return sum
	}
	baseline := fileHash(base)
	for name, mutate := range mutations {
		t.Run("File/"+name, func(t *testing.T) {
			copy := *base
			copy.Seen = maps.Clone(base.Seen)
			copy.OpenAt = maps.Clone(base.OpenAt)
			mutate(&copy)
			if fileHash(&copy) == baseline {
				t.Fatalf("%s did not change File fingerprint", name)
			}
		})
	}

	task := &workerTask{StatusMod: 51, StatusSize: 52, Done: true, Final: true, StatusRead: true, Ended: stamp.Add(123 * time.Nanosecond), PruneCheckAt: stamp.Add(time.Minute + 321*time.Nanosecond), Sources: []workerTranscript{{Key: "source", Size: 53, Mtime: 54}}}
	workerBytes, err := json.Marshal(workerCache{Tasks: map[string]*workerTask{"task": task}})
	if err != nil {
		t.Fatal(err)
	}
	var decodedWorkers workerCache
	if err := decodeWorkerSnapshot(bytes.NewReader(workerBytes), &decodedWorkers); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(task, decodedWorkers.Tasks["task"]) {
		t.Fatalf("workerTask round trip differs: got %#v want %#v", decodedWorkers.Tasks["task"], *task)
	}
	taskMutations := map[string]func(*workerTask){
		"StatusMod": func(v *workerTask) { v.StatusMod++ }, "StatusSize": func(v *workerTask) { v.StatusSize++ }, "Done": func(v *workerTask) { v.Done = false },
		"Final": func(v *workerTask) { v.Final = false }, "StatusRead": func(v *workerTask) { v.StatusRead = false }, "Ended": func(v *workerTask) { v.Ended = v.Ended.Add(time.Nanosecond) },
		"PruneCheckAt": func(v *workerTask) { v.PruneCheckAt = v.PruneCheckAt.Add(time.Nanosecond) }, "Sources": func(v *workerTask) {
			v.Sources = append(v.Sources, workerTranscript{Key: "changed", Size: 1, Mtime: 2})
		},
	}
	taskType := reflect.TypeFor[workerTask]()
	taskValue := reflect.ValueOf(task).Elem()
	for i := 0; i < taskType.NumField(); i++ {
		field := taskType.Field(i)
		if field.PkgPath != "" || field.Tag.Get("json") == "-" {
			continue
		}
		if _, ok := taskMutations[field.Name]; !ok {
			t.Fatalf("workerTask reflection guard has no mutation for %s", field.Name)
		}
		if taskValue.Field(i).IsZero() {
			t.Fatalf("workerTask reflection sample field %s is zero", field.Name)
		}
	}
	if len(taskMutations) != taskType.NumField() {
		t.Fatalf("workerTask reflection guard has %d mutations for %d persisted fields", len(taskMutations), taskType.NumField())
	}
	taskHash := func(v *workerTask) [32]byte {
		var sumBuf [sha256.Size]byte
		hash, err := hashWorkerTask(sha256.New(), v, &sumBuf)
		if err != nil {
			t.Fatal(err)
		}
		return hash
	}
	taskBaseline := taskHash(task)
	if got, want := fmt.Sprintf("%x", taskBaseline), "36bad1b9d463b668d521127f4d3ba572a164f40c4f7a5afe9cb0cbe8f5aaa6cd"; got != want {
		t.Fatalf("workerTask fingerprint changed: got %s want %s", got, want)
	}
	zoneChanged := *task
	zoneChanged.Ended = task.Ended.In(time.FixedZone("test offset", 3600))
	if taskHash(&zoneChanged) == taskBaseline {
		t.Fatal("worker Ended JSON offset did not change the fingerprint")
	}
	for name, mutate := range taskMutations {
		t.Run("workerTask/"+name, func(t *testing.T) {
			copy := *task
			copy.Sources = slices.Clone(task.Sources)
			mutate(&copy)
			if taskHash(&copy) == taskBaseline {
				t.Fatalf("%s did not change workerTask fingerprint", name)
			}
		})
	}
}

func TestSaveDetectsSnapshotReplacementAfterLoad(t *testing.T) {
	path := filepath.Join(t.TempDir(), "offsets.json")
	state := &State{Started: true, Files: map[string]*File{"transcript": {Offset: 10}}}
	if err := state.Save(path); err != nil {
		t.Fatal(err)
	}
	state, err := LoadState(path)
	if err != nil {
		t.Fatal(err)
	}
	replaced := []byte(`{"started":true,"files":{"transcript":{"offset":20}}}`)
	if err := os.WriteFile(path, replaced, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := state.Save(path); err != nil {
		t.Fatal(err)
	}
	got, err := LoadState(path)
	if err != nil {
		t.Fatal(err)
	}
	if got.Files["transcript"].Offset != 10 {
		t.Fatalf("Save skipped after snapshot replacement: Offset = %d, want 10", got.Files["transcript"].Offset)
	}
}

func pendingForTest(callID string) *waits.Recognizer {
	r := waits.New()
	r.Add(transcript.Event{Role: transcript.Cmd, Who: "Bash", Text: "sleep 30", CallID: callID, Time: stamp,
		Raw: []byte(`{"command":"sleep 30"}`), Line: 1})
	return r
}

func TestFileUnmarshalUsesLastDuplicateAndFoldedKey(t *testing.T) {
	for _, tc := range []struct {
		name string
		data string
		want int64
	}{
		{"last duplicate", `{"offset":1,"offset":2}`, 2},
		{"case folded", `{"OFFSET":7}`, 7},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var file File
			if err := json.Unmarshal([]byte(tc.data), &file); err != nil {
				t.Fatal(err)
			}
			if file.Offset != tc.want {
				t.Fatalf("Offset = %d, want %d", file.Offset, tc.want)
			}
		})
	}
}

func TestStateSaveUnchangedDoesNotCreateJournal(t *testing.T) {
	path := filepath.Join(t.TempDir(), "offsets.json")
	state := &State{Started: true, Files: map[string]*File{}}
	if err := state.Save(path); err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadState(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := loaded.Save(path); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path + ".journal"); !os.IsNotExist(err) {
		t.Fatalf("unchanged Save created journal: %v", err)
	}
}

func TestStateSaveUnchangedAvoidsMarshallingFiles(t *testing.T) {
	path := filepath.Join(t.TempDir(), "offsets.json")
	state := &State{Started: true, Files: map[string]*File{"claude/p/s.jsonl": {Cwd: strings.Repeat("x", 4<<20)}}}
	if err := state.Save(path); err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadState(path)
	if err != nil {
		t.Fatal(err)
	}
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	if err := loaded.Save(path); err != nil {
		t.Fatal(err)
	}
	runtime.ReadMemStats(&after)
	if allocated := after.TotalAlloc - before.TotalAlloc; allocated >= 2<<20 {
		t.Fatalf("unchanged Save allocated %d bytes for a 4 MiB state", allocated)
	}
}

func TestRememberFileHashesSkipsAllocatingForEmptyMaps(t *testing.T) {
	files := make(map[string]*File, 20_000)
	for i := range 20_000 {
		files[fmt.Sprintf("file-%05d", i)] = &File{Offset: int64(i)}
	}
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	if _, _, err := rememberFileHashes(files); err != nil {
		t.Fatal(err)
	}
	runtime.ReadMemStats(&after)
	allocated := after.TotalAlloc - before.TotalAlloc
	if allocated > 1_500_000 {
		t.Fatalf("remembering file hashes allocated %.2f MB for empty per-file maps", float64(allocated)/1e6)
	}
}

func TestStreamingDecodeDoesNotRetainInputBuffer(t *testing.T) {
	input := []byte(`{"started":true,"files":{"session":{"offset":123,"cwd":"/tmp/project"}}}`)
	st := &State{}
	if err := decodeStateSnapshot(bytes.NewReader(input), st); err != nil {
		t.Fatal(err)
	}
	clear(input)
	file := st.Files["session"]
	if file == nil || file.Offset != 123 || file.Cwd != "/tmp/project" {
		t.Fatalf("decoded state changed with its input buffer: %+v", file)
	}
}

func TestRunResumeAppendedOldTranscriptAfterStateRoundTrip(t *testing.T) {
	projects, workers := t.TempDir(), t.TempDir()
	transcriptPath := filepath.Join(projects, "p", "old-session.jsonl")
	appendLines(t, transcriptPath,
		call(0, "still-open", "go test ./...", true), result(0, "still-open", "Command running in background with ID: b1."),
		call(1, "finished", "sleep 60", false), result(2, "finished", ""), call(3, "done", "ls", false), result(3, "done", "ok"))
	statePath := filepath.Join(t.TempDir(), "offsets.json")
	st := &State{Started: true, Files: map[string]*File{}}
	pass := &Pass{Projects: projects, Workers: workers, Budget: 1 << 20, MaxOpen: 6 * time.Hour}
	first, err := pass.Run(st, stamp.Add(5*time.Minute))
	if err != nil || len(first) != 1 || first[0].How != "sleep" {
		t.Fatalf("initial pass: waits=%+v err=%v", first, err)
	}
	key := "claude/p/old-session.jsonl"
	file := st.Files[key]
	if file == nil || file.Pending == nil || len(file.Pending.OpenStates()) == 0 || !hasKey(file.Seen, "finished") {
		t.Fatalf("initial state lacks open expectation: %+v", file)
	}
	previousOffset := file.Offset
	previousSeen := maps.Clone(file.Seen)
	previousPending, err := file.Pending.MarshalJSON()
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Save(statePath); err != nil {
		t.Fatal(err)
	}
	st, err = LoadState(statePath)
	if err != nil {
		t.Fatal(err)
	}
	file = st.Files[key]
	if file == nil || file.Offset != previousOffset || !reflect.DeepEqual(file.Seen, previousSeen) || file.Pending == nil {
		t.Fatalf("state changed across save/load: %+v, previous offset %d", file, previousOffset)
	}
	resumedPending, err := file.Pending.MarshalJSON()
	if err != nil || !bytes.Equal(resumedPending, previousPending) {
		t.Fatalf("pending snapshot changed across save/load: err=%v equal=%v", err, bytes.Equal(resumedPending, previousPending))
	}
	appendLines(t, transcriptPath, notification(10, "still-open"))
	got, err := pass.Run(st, stamp.Add(15*time.Minute))
	if err != nil || len(got) != 1 || got[0].How != "background" {
		t.Fatalf("resume pass duplicated/lost waits: waits=%+v err=%v", got, err)
	}
	if file = st.Files[key]; file.Offset != int64(len(mustRead(t, transcriptPath))) || file.Seen != nil || file.Pending != nil {
		t.Fatalf("resume state did not advance and close: %+v", file)
	}
	got, err = pass.Run(st, stamp.Add(16*time.Minute))
	if err != nil || len(got) != 0 {
		t.Fatalf("repeat pass duplicated wait: waits=%+v err=%v", got, err)
	}
}

func mustRead(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func call(min int, id, command string, bg bool) string {
	return fmt.Sprintf(`{"type":"assistant","timestamp":%q,"cwd":"/home/alice/git/aguard","message":{"role":"assistant","content":[{"type":"tool_use","id":%q,"name":"Bash","input":{"command":%q,"run_in_background":%v}}]}}`, at(min), id, command, bg)
}

func result(min int, id, text string) string {
	return fmt.Sprintf(`{"type":"user","timestamp":%q,"message":{"role":"user","content":[{"type":"tool_result","tool_use_id":%q,"content":%q}]}}`, at(min), id, text)
}

func notification(min int, id string) string {
	return fmt.Sprintf(`{"type":"user","origin":{"kind":"task-notification"},"timestamp":%q,"message":{"role":"user","content":"<task-notification><task-id>b1</task-id><tool-use-id>%s</tool-use-id><status>completed</status><summary>Background command completed (exit code 0)</summary></task-notification>"}}`, at(min), id)
}

func appendLines(t *testing.T, path string, lines ...string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(strings.Join(lines, "\n") + "\n"); err != nil {
		t.Fatal(err)
	}
}

// Незаконченное ожидание хранит распознаватель и продолжает с конца файла после JSON round-trip.
func TestRunRereadsOpen(t *testing.T) {
	projects := t.TempDir()
	file := filepath.Join(projects, "-home-alice-git-aguard", "s1.jsonl")
	appendLines(t, file, call(0, "t1", "go test ./...", true), result(0, "t1", "Command running in background with ID: b1."),
		call(1, "t2", "sleep 30", false), result(2, "t2", ""), call(3, "t3", "ls", false), result(3, "t3", "a"))
	p := &Pass{Projects: projects, Workers: t.TempDir(), Backfill: time.Hour, Budget: 1 << 20, MaxOpen: 6 * time.Hour,
		Name: func(cwd string) string { return filepath.Base(cwd) + "-master" }}
	st := &State{Started: true, Files: map[string]*File{}}
	now := stamp.Add(5 * time.Minute)
	got, err := p.Run(st, now)
	if err != nil || len(got) != 1 || got[0].How != "sleep" || got[0].Ms != 60_000 || got[0].Name != "aguard-master" || got[0].Session != "s1" {
		t.Fatalf("первый проход: %+v %v", got, err)
	}
	if s := st.Files["claude/-home-alice-git-aguard/s1.jsonl"]; s.Offset == 0 || s.Pending == nil || !hasKey(s.Seen, "t2") {
		t.Fatalf("конец файла и открытое ожидание сохранены: %+v", s)
	}
	b, err := json.Marshal(st.Files["claude/-home-alice-git-aguard/s1.jsonl"])
	if err != nil {
		t.Fatal(err)
	}
	var resumed File
	if err := json.Unmarshal(b, &resumed); err != nil {
		t.Fatal(err)
	}
	st.Files["claude/-home-alice-git-aguard/s1.jsonl"] = &resumed
	appendLines(t, file, notification(10, "t1"))
	got, err = p.Run(st, now.Add(10*time.Minute))
	if err != nil || len(got) != 1 || got[0].How != "background" || got[0].Class != "test" || got[0].Ms != 600_000 || got[0].Name != "aguard-master" {
		t.Fatalf("второй проход: %+v %v", got, err)
	}
	if got, err = p.Run(st, now.Add(20*time.Minute)); err != nil || len(got) != 0 {
		t.Fatalf("третий проход пуст: %+v %v", got, err)
	}
	if s := st.Files["claude/-home-alice-git-aguard/s1.jsonl"]; s.Seen != nil {
		t.Errorf("открытых нет — записанные не хранятся: %+v", s)
	}
}

func TestReadOpenIncremental(t *testing.T) {
	projects, workers := t.TempDir(), t.TempDir()
	file := filepath.Join(projects, "p", "s.jsonl")
	appendLines(t, file, call(0, "before", "sleep 10", false), result(1, "before", ""),
		call(2, "bg", "go test ./...", true), result(2, "bg", "Command running in background with ID: b1."))
	initialInfo, err := os.Stat(file)
	if err != nil {
		t.Fatal(err)
	}
	p := &Pass{Projects: projects, Workers: workers, Budget: 1 << 20, MaxOpen: 6 * time.Hour}
	files, err := listProjectSources(projects, nil)
	if err != nil || len(files) != 1 {
		t.Fatalf("List: %v, %v", files, err)
	}
	s := &File{}
	if _, _, err := readForTest(p, files[0], s, stamp.Add(time.Minute), 1<<20); err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	var resumed File
	if err := json.Unmarshal(b, &resumed); err != nil {
		t.Fatal(err)
	}
	s = &resumed
	previous := initialInfo.Size()
	appendLines(t, file, `{"type":"summary"}`, `{"type":"summary"}`)
	info, _ := os.Stat(file)
	files, err = listProjectSources(projects, nil)
	if err != nil {
		t.Fatal(err)
	}
	added := info.Size() - previous
	got2, n2, err := readForTest(p, files[0], s, stamp.Add(2*time.Minute), 1<<20)
	if err != nil || n2 != added || len(got2) != 0 {
		t.Fatalf("второй проход: %+v, прочитал %d байт, дописано %d: %v", got2, n2, added, err)
	}
	previous = info.Size()
	appendLines(t, file, notification(3, "bg"))
	info, _ = os.Stat(file)
	files, err = listProjectSources(projects, nil)
	if err != nil {
		t.Fatal(err)
	}
	added = info.Size() - previous
	got, n3, err := readForTest(p, files[0], s, stamp.Add(3*time.Minute), 1<<20)
	if err != nil || n3 != added || len(got) != 1 {
		t.Fatalf("третий проход: %+v, прочитано %d из %d: %v", got, n3, added, err)
	}
	full, _, err := readForTest(p, files[0], &File{}, stamp.Add(3*time.Minute), 1<<20)
	if err != nil || len(full) != 2 {
		t.Fatalf("полный проход: %+v %v", full, err)
	}
	var expected *Wait
	for i := range full {
		if full[i].How == "background" {
			expected = &full[i]
		}
	}
	if expected == nil || got[0] != *expected {
		t.Fatalf("результат с продолжением %+v, полный проход %+v", got[0], expected)
	}
}

func TestReadOpenRestoresToolCall(t *testing.T) {
	projects, workers := t.TempDir(), t.TempDir()
	file := filepath.Join(projects, "p", "s.jsonl")
	appendLines(t, file, call(0, "sleep", "sleep 60", false))
	p := &Pass{Projects: projects, Workers: workers, Budget: 1 << 20, MaxOpen: 6 * time.Hour}
	files, err := listProjectSources(projects, nil)
	if err != nil || len(files) != 1 {
		t.Fatalf("List: %v, %v", files, err)
	}
	s := &File{}
	if got, _, err := readForTest(p, files[0], s, stamp.Add(time.Minute), 1<<20); err != nil || len(got) != 0 {
		t.Fatalf("первый проход: %+v %v", got, err)
	}
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	var resumed File
	if err := json.Unmarshal(b, &resumed); err != nil {
		t.Fatal(err)
	}
	s = &resumed
	previous := s.Offset
	appendLines(t, file, result(1, "sleep", ""), call(2, "other", "ls", false))
	info, _ := os.Stat(file)
	files, err = listProjectSources(projects, nil)
	if err != nil {
		t.Fatal(err)
	}
	got, n, err := readForTest(p, files[0], s, stamp.Add(2*time.Minute), 1<<20)
	if err != nil || n != info.Size()-previous || len(got) != 1 || got[0].How != "sleep" {
		t.Fatalf("продолжение: %+v, прочитано %d байт: %v", got, n, err)
	}
	full, _, err := readForTest(p, files[0], &File{}, stamp.Add(2*time.Minute), 1<<20)
	if err != nil || len(full) != 1 || got[0] != full[0] {
		t.Fatalf("продолжение %+v, полный проход %+v: %v", got, full, err)
	}
}

// Файл больше бюджета читается кусками по остатку бюджета, хотя хвост помельче идёт первым. Снимок распознавателя
// сохраняет открытые ожидания между кусками, каждое законченное отдаётся ровно один раз.
func TestRunChunksBig(t *testing.T) {
	projects := t.TempDir()
	small := filepath.Join(projects, "p", "small.jsonl")
	big := filepath.Join(projects, "p", "big.jsonl")
	appendLines(t, small, call(0, "s1", "sleep 5", false), result(1, "s1", ""))
	const n = 40
	for i := range n {
		id := fmt.Sprintf("b%d", i)
		appendLines(t, big, call(2*i, id, fmt.Sprintf("sleep %d", 60+i), false), result(2*i+1, id, ""), call(2*i+1, id+"l", "ls", false), result(2*i+1, id+"l", "a"))
	}
	info, err := os.Stat(big)
	if err != nil {
		t.Fatal(err)
	}
	p := &Pass{Projects: projects, Workers: t.TempDir(), Backfill: 7 * 24 * time.Hour, Budget: info.Size() / 5, MaxOpen: 6 * time.Hour}
	st := &State{Files: map[string]*File{}}
	got := 0
	for pass := range 10 {
		ws, err := p.Run(st, stamp.Add(time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		got += len(ws)
		if s := st.Files["claude/p/big.jsonl"]; s.Offset == info.Size() {
			break
		}
		if pass == 9 {
			t.Fatalf("большой файл не дочитан: %+v из %d, ожиданий %d", st.Files["claude/p/big.jsonl"], info.Size(), got)
		}
	}
	if got != n {
		t.Errorf("ожиданий %d, нужно %d", got, n)
	}
}

// Открытое дольше MaxOpen закрывается с исходом none, смещение уходит в конец.
func TestRunFlushesStale(t *testing.T) {
	projects := t.TempDir()
	file := filepath.Join(projects, "p", "s1", "subagents", "agent-a1.jsonl")
	appendLines(t, file, call(0, "t1", "make e2e", true), result(0, "t1", "Command running in background with ID: b1."))
	p := &Pass{Projects: projects, Workers: t.TempDir(), Backfill: time.Hour, Budget: 1 << 20, MaxOpen: 6 * time.Hour}
	st := &State{Started: true, Files: map[string]*File{}}
	if got, err := p.Run(st, stamp.Add(time.Minute)); err != nil || len(got) != 0 {
		t.Fatalf("первый проход: %+v %v", got, err)
	}
	key := "claude/p/s1/subagents/agent-a1.jsonl"
	b, err := json.Marshal(st.Files[key])
	if err != nil {
		t.Fatal(err)
	}
	var resumed File
	if err := json.Unmarshal(b, &resumed); err != nil {
		t.Fatal(err)
	}
	st.Files[key] = &resumed
	closed := 0
	for hour := 1; hour <= 8; hour++ {
		got, err := p.Run(st, stamp.Add(time.Duration(hour)*time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		if len(got) == 0 {
			continue
		}
		if len(got) != 1 || got[0].Outcome != "none" || got[0].Agent != "a1" || got[0].Session != "s1" {
			t.Fatalf("проход %d: %+v", hour, got)
		}
		closed++
		if hour != 6 {
			t.Errorf("просроченное ожидание закрылось на часу %d, нужно 6", hour)
		}
	}
	if closed != 1 {
		t.Fatalf("без дописывания закрытий %d, нужно 1", closed)
	}
	info, _ := os.Stat(file)
	if s := st.Files[key]; s.Offset != info.Size() {
		t.Errorf("смещение: %+v", s)
	}
}

func TestReadKeepsLegacySeen(t *testing.T) {
	projects, workers := t.TempDir(), t.TempDir()
	file := filepath.Join(projects, "p", "s.jsonl")
	p := &Pass{Projects: projects, Workers: workers, Budget: 1 << 20, MaxOpen: 6 * time.Hour}
	appendLines(t, file, call(0, "old", "sleep 60", false), result(1, "old", ""), call(2, "done", "ls", false), result(2, "done", "ok"))
	files, err := listProjectSources(projects, nil)
	if err != nil {
		t.Fatal(err)
	}
	base, _, err := readForTest(p, files[0], &File{}, stamp.Add(time.Minute), 1<<20)
	if err != nil || len(base) != 1 {
		t.Fatalf("базовое ожидание: %+v %v", base, err)
	}
	s := &File{Seen: map[string]int64{"old": 0}}
	got, _, err := readForTest(p, files[0], s, stamp.Add(time.Minute), 1<<20)
	if err != nil || len(got) != 0 {
		t.Fatalf("legacy Seen подавляет повтор: %+v %v", got, err)
	}
}

func TestReadLineBaseOrdersPending(t *testing.T) {
	projects, workers := t.TempDir(), t.TempDir()
	file := filepath.Join(projects, "p", "s.jsonl")
	appendLines(t, file,
		call(0, "a", "sleep 1", false), result(0, "a", ""),
		call(0, "b", "sleep 1", false), result(0, "b", ""),
		call(0, "c", "sleep 1", false), result(0, "c", ""),
		call(0, "d", "sleep 1", false), result(0, "d", ""),
		call(0, "old", "go test ./...", true))
	p := &Pass{Projects: projects, Workers: workers, Budget: 1 << 20, MaxOpen: 6 * time.Hour}
	files, err := listProjectSources(projects, nil)
	if err != nil {
		t.Fatal(err)
	}
	s := &File{}
	if _, _, err := readForTest(p, files[0], s, stamp.Add(time.Minute), 1<<20); err != nil {
		t.Fatal(err)
	}
	appendLines(t, file, call(420, "fresh", "go test ./...", true))
	files, err = listProjectSources(projects, nil)
	if err != nil {
		t.Fatal(err)
	}
	got, _, err := readForTest(p, files[0], s, stamp.Add(7*time.Hour), 1<<20)
	if err != nil || len(got) != 2 {
		t.Fatalf("старое ожидание должно определить срок обоих ожиданий: %+v %v", got, err)
	}
}

func TestReadSkipsWhenFileShrinks(t *testing.T) {
	projects, workers := t.TempDir(), t.TempDir()
	file := filepath.Join(projects, "p", "s.jsonl")
	appendLines(t, file,
		call(0, "a", "sleep 1", false), result(1, "a", ""),
		call(2, "b", "sleep 1", false), result(3, "b", ""),
		call(4, "c", "sleep 1", false), result(5, "c", ""),
		call(6, "old", "sleep 30", false))
	p := &Pass{Projects: projects, Workers: workers, Budget: 1 << 20, MaxOpen: 6 * time.Hour}
	files, err := listProjectSources(projects, nil)
	if err != nil {
		t.Fatal(err)
	}
	s := &File{}
	if _, _, err := readForTest(p, files[0], s, stamp.Add(time.Minute), 1<<20); err != nil {
		t.Fatal(err)
	}
	short := result(2, "old", "") + "\n"
	if err := os.WriteFile(file, []byte(short), 0o644); err != nil {
		t.Fatal(err)
	}
	files, err = listProjectSources(projects, nil)
	if err != nil {
		t.Fatal(err)
	}
	got, _, err := readForTest(p, files[0], s, stamp.Add(3*time.Minute), 1<<20)
	if err != nil || len(got) != 0 || s.Pending == nil || s.Offset != int64(len(short)) {
		t.Fatalf("пропустить укороченный файл: %+v, state=%+v, err=%v", got, s, err)
	}
}

func TestRunSkipsShortenedFileWithoutPending(t *testing.T) {
	projects, workers := t.TempDir(), t.TempDir()
	file := filepath.Join(projects, "p", "s.jsonl")
	completed := []string{call(0, "sleep", "sleep 60", false), result(1, "sleep", ""), call(2, "done", "ls", false), result(2, "done", "ok")}
	appendLines(t, file, append(completed, strings.Repeat(`{"type":"summary"}`, 24))...)
	info, err := os.Stat(file)
	if err != nil {
		t.Fatal(err)
	}
	p := &Pass{Projects: projects, Workers: workers, Backfill: time.Hour, Budget: 1 << 20, MaxOpen: 6 * time.Hour}
	key := "claude/p/s.jsonl"
	st := &State{Started: true, Files: map[string]*File{key: {Offset: info.Size(), Seen: map[string]int64{"sleep": 0}}}}
	if err := os.WriteFile(file, []byte(strings.Join(completed, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	short, err := os.Stat(file)
	if err != nil {
		t.Fatal(err)
	}
	got, err := p.Run(st, stamp.Add(time.Minute))
	if err != nil || len(got) != 0 || st.Files[key].Offset != short.Size() {
		t.Fatalf("укороченный файл: got=%+v offset=%d want=%d err=%v", got, st.Files[key].Offset, short.Size(), err)
	}
}

func TestRunIgnoresSubagentsFileAndPrunesUnreadableRoot(t *testing.T) {
	projects, workers := t.TempDir(), t.TempDir()
	session := filepath.Join(projects, "p", "s")
	if err := os.MkdirAll(session, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(session, "subagents"), []byte("ordinary file"), 0o600); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(projects, "p", "live.jsonl")
	appendLines(t, file, `{"type":"summary"}`)
	info, err := os.Stat(file)
	if err != nil {
		t.Fatal(err)
	}
	key := "claude/p/live.jsonl"
	state := &State{Started: true, Files: map[string]*File{key: {Offset: info.Size()}}}
	p := &Pass{Projects: projects, Workers: workers, Budget: 1 << 20, MaxOpen: 6 * time.Hour}
	if _, err := p.Run(state, stamp); err != nil {
		t.Fatalf("обычный файл subagents остановил проход: %v", err)
	}
	if state.Files[key] == nil {
		t.Fatal("корректный проектный ключ неожиданно удалён")
	}
	if err := os.RemoveAll(projects); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(projects, []byte("closed root"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Run(state, stamp.Add(time.Minute)); err != nil {
		t.Fatalf("ошибка листинга корня: %v", err)
	}
	if len(state.Files) != 0 {
		t.Fatalf("ключи Claude должны удаляться при пустом Glob-результате: %#v", state.Files)
	}
}

func TestWorkerStatusErrorDoesNotHideOffsetBeyondCachedSize(t *testing.T) {
	workers := t.TempDir()
	root, err := os.Stat(workers)
	if err != nil {
		t.Fatal(err)
	}
	key := "codex/task/codex/sessions/2026/11/18/rollout-old.jsonl"
	cache := &workerCache{RootMod: root.ModTime().UnixNano(), Tasks: map[string]*workerTask{
		"task": {Sources: []workerTranscript{{Key: key, Size: 10, Mtime: stamp.UnixNano()}}},
	}}
	state := &State{Files: map[string]*File{key: {Offset: 11}}, Workers: *cache}
	p := &Pass{Workers: workers, statStatus: func(string) (os.FileInfo, error) { return nil, os.ErrPermission }}
	sources, errs, err := p.workerSources(state, stamp)
	if err != nil || len(errs) != 1 || len(sources) != 1 || sources[0].Key != key {
		t.Fatalf("source при ошибке статуса и offset>size: sources=%+v errs=%v err=%v", sources, errs, err)
	}
	if state.Files[key].listed {
		t.Fatal("устаревший cache source ошибочно помечен дочитанным")
	}
}

func TestCachedWorkerSourcesSkipsOffsetAtCachedSize(t *testing.T) {
	key := "codex/task/codex/sessions/2026/11/18/rollout-old.jsonl"
	state := &State{Files: map[string]*File{key: {Offset: 10}}}
	pass := &Pass{Workers: t.TempDir()}
	sources := pass.cachedWorkerSources("task", []workerTranscript{{Key: key, Size: 10}}, state, stamp, false)
	if len(sources) != 0 {
		t.Fatalf("дочитанный cached source вернулся: %+v", sources)
	}
	if !state.Files[key].listed {
		t.Fatal("дочитанный cached source не помечен перечисленным")
	}
}

func TestRunSkipsShortenedFileWithPending(t *testing.T) {
	projects, workers := t.TempDir(), t.TempDir()
	file := filepath.Join(projects, "p", "s.jsonl")
	lines := []string{
		call(0, "sleep", "sleep 60", false), result(1, "sleep", ""),
		call(2, "bg", "go test ./...", true), result(2, "bg", "Command running in background with ID: b1."),
		`{"type":"summary"}`, `{"type":"summary"}`, `{"type":"summary"}`, `{"type":"summary"}`, `{"type":"summary"}`,
	}
	appendLines(t, file, lines...)
	p := &Pass{Projects: projects, Workers: workers, Backfill: time.Hour, Budget: 1 << 20, MaxOpen: 6 * time.Hour}
	st := &State{Started: true, Files: map[string]*File{}}
	key := "claude/p/s.jsonl"
	got, err := p.Run(st, stamp.Add(3*time.Minute))
	if err != nil || len(got) != 1 || got[0].How != "sleep" {
		t.Fatalf("первый проход: %+v %v", got, err)
	}
	s := st.Files[key]
	if s.Pending == nil {
		t.Fatal("открытый фон не сохранён")
	}
	opened := 0
	p.openFile = func(path string) (io.ReaderAt, io.Closer, error) {
		opened++
		f, err := os.Open(path)
		return f, f, err
	}
	pendingBefore, err := json.Marshal(s.Pending)
	if err != nil {
		t.Fatal(err)
	}
	seenBefore, err := json.Marshal(s.Seen)
	if err != nil {
		t.Fatal(err)
	}
	// Переписывание удалило пять строк после уже выданного sleep и открытого фона.
	if err := os.WriteFile(file, []byte(strings.Join(lines[:4], "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(file)
	if err != nil {
		t.Fatal(err)
	}
	got, err = p.Run(st, stamp.Add(4*time.Minute))
	if err != nil || len(got) != 0 || s.Offset != info.Size() || s.Pending == nil || opened != 0 {
		t.Fatalf("укороченный файл с ожиданием: got=%+v state=%+v err=%v", got, s, err)
	}
	pendingAfter, err := json.Marshal(s.Pending)
	if err != nil {
		t.Fatal(err)
	}
	seenAfter, err := json.Marshal(s.Seen)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(pendingBefore, pendingAfter) || !bytes.Equal(seenBefore, seenAfter) {
		t.Fatalf("снимок изменился: pending %s -> %s, seen %s -> %s", pendingBefore, pendingAfter, seenBefore, seenAfter)
	}
}

type failedReader struct {
	data   []byte
	failAt int64
}

func (r *failedReader) ReadAt(p []byte, off int64) (int, error) {
	if off >= r.failAt {
		return 0, fmt.Errorf("synthetic read failure")
	}
	end := min(int64(len(r.data)), r.failAt)
	n := copy(p, r.data[off:end])
	if off+int64(n) == r.failAt {
		return n, fmt.Errorf("synthetic read failure")
	}
	return n, nil
}
func (*failedReader) Close() error { return nil }

func TestReadErrorDoesNotCommitRecognizer(t *testing.T) {
	projects, workers := t.TempDir(), t.TempDir()
	file := filepath.Join(projects, "p", "s.jsonl")
	appendLines(t, file, call(0, "bg", "go test ./...", true), result(0, "bg", "Command running in background with ID: b1."))
	p := &Pass{Projects: projects, Workers: workers, Budget: 1 << 20, MaxOpen: 6 * time.Hour}
	files, err := listProjectSources(projects, nil)
	if err != nil {
		t.Fatal(err)
	}
	s := &File{}
	if _, _, err := readForTest(p, files[0], s, stamp.Add(time.Minute), 1<<20); err != nil {
		t.Fatal(err)
	}
	before, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	appendLines(t, file, call(1, "sleep", "sleep 60", false), result(2, "sleep", ""), call(3, "done", "ls", false), result(3, "done", "ok"))
	files, err = listProjectSources(projects, nil)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	p.openFile = func(string) (io.ReaderAt, io.Closer, error) {
		return &failedReader{data: data, failAt: int64(len(data))}, nilCloser{}, nil
	}
	if got, _, err := readForTest(p, files[0], s, stamp.Add(3*time.Minute), 1<<20); err == nil || len(got) != 0 {
		t.Fatalf("ошибка чтения должна отменить проход: %+v %v", got, err)
	}
	after, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatalf("состояние изменилось после ошибки:\n%s\n%s", before, after)
	}
	p.openFile = nil
	appendLines(t, file, notification(4, "bg"))
	files, err = listProjectSources(projects, nil)
	if err != nil {
		t.Fatal(err)
	}
	got, _, err := readForTest(p, files[0], s, stamp.Add(4*time.Minute), 1<<20)
	if err != nil || len(got) != 2 || got[0].How != "sleep" || got[1].How != "background" {
		t.Fatalf("повтор после ошибки: %+v %v", got, err)
	}
}

func TestRunRecoversCorruptPendingOnce(t *testing.T) {
	projects, workers := t.TempDir(), t.TempDir()
	file := filepath.Join(projects, "p", "s.jsonl")
	appendLines(t, file, call(0, "done", "sleep 10", false), result(1, "done", ""),
		call(2, "open", "go test ./...", true), result(2, "open", "Command running in background with ID: b1."))
	p := &Pass{Projects: projects, Workers: workers, Budget: 1 << 20, MaxOpen: 6 * time.Hour}
	st := &State{Started: true, Files: map[string]*File{}}
	if got, err := p.Run(st, stamp.Add(3*time.Minute)); err != nil || st.Files["claude/p/s.jsonl"].Pending == nil {
		t.Fatalf("первый проход: %+v, state=%+v, %v", got, st.Files["claude/p/s.jsonl"], err)
	}
	key := "claude/p/s.jsonl"
	data, err := json.Marshal(st.Files[key])
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		t.Fatal(err)
	}
	fields["pending"] = json.RawMessage(`{"pending":"corrupt"}`)
	data, err = json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	var damaged File
	if err := json.Unmarshal(data, &damaged); err != nil {
		t.Fatal(err)
	}
	if !damaged.PendingBad {
		t.Fatal("повреждённый снимок не отмечен")
	}
	st.Files[key] = &damaged
	got, err := p.Run(st, stamp.Add(4*time.Minute))
	if err == nil || !strings.Contains(err.Error(), "снимок распознавателя") || len(got) != 0 {
		t.Fatalf("восстановление снимка: %+v %v", got, err)
	}
	if st.Files[key].Pending == nil || st.Files[key].PendingBad {
		t.Fatalf("ожидание не восстановлено: %+v", st.Files[key])
	}
	if _, err := p.Run(st, stamp.Add(5*time.Minute)); err != nil {
		t.Fatalf("повторная ошибка после восстановления: %v", err)
	}
}

func TestRunCorruptPendingAtTruncatedEndKeepsSeen(t *testing.T) {
	projects, workers := t.TempDir(), t.TempDir()
	file := filepath.Join(projects, "p", "s.jsonl")
	prefix := []string{
		call(0, "sleep", "sleep 60", false), result(1, "sleep", ""),
		call(2, "done", "ls", false), result(2, "done", "ok"),
	}
	appendLines(t, file, prefix...)
	p := &Pass{Projects: projects, Workers: workers, Budget: 1 << 20, MaxOpen: 6 * time.Hour}
	st := &State{Started: true, Files: map[string]*File{}}
	key := "claude/p/s.jsonl"
	got, err := p.Run(st, stamp.Add(3*time.Minute))
	if err != nil || len(got) != 1 || got[0].How != "sleep" {
		t.Fatalf("sleep должен выдаться первым проходом: %+v %v", got, err)
	}
	prefixSize, err := os.Stat(file)
	if err != nil {
		t.Fatal(err)
	}
	appendLines(t, file, call(4, "bg", "go test ./...", true), result(4, "bg", "Command running in background with ID: b1."))
	got, err = p.Run(st, stamp.Add(5*time.Minute))
	if err != nil || len(got) != 0 || st.Files[key].Pending == nil || st.Files[key].PendingAt != prefixSize.Size() {
		t.Fatalf("второй проход должен сохранить начало нового фона: waits=%+v state=%+v err=%v", got, st.Files[key], err)
	}
	data, err := json.Marshal(st.Files[key])
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		t.Fatal(err)
	}
	fields["pending"] = json.RawMessage(`{"pending":"corrupt"}`)
	data, err = json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	var damaged File
	if err := json.Unmarshal(data, &damaged); err != nil {
		t.Fatal(err)
	}
	if !damaged.PendingBad {
		t.Fatal("повреждённый снимок не отмечен")
	}
	st.Files[key] = &damaged
	if err := os.WriteFile(file, []byte(strings.Join(prefix, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err = p.Run(st, stamp.Add(6*time.Minute))
	if err == nil || len(got) != 0 || st.Files[key].Offset != prefixSize.Size() {
		t.Fatalf("восстановление не должно повторно выдать sleep: waits=%+v state=%+v err=%v", got, st.Files[key], err)
	}
}

func TestRunCorruptPendingKeepsSeen(t *testing.T) {
	projects, workers := t.TempDir(), t.TempDir()
	file := filepath.Join(projects, "p", "s.jsonl")
	appendLines(t, file, call(0, "bg", "go test ./...", true), result(0, "bg", "Command running in background with ID: b1."),
		call(1, "sleep", "sleep 60", false), result(2, "sleep", ""), call(3, "done", "ls", false), result(3, "done", "ok"))
	p := &Pass{Projects: projects, Workers: workers, Budget: 1 << 20, MaxOpen: 6 * time.Hour}
	st := &State{Started: true, Files: map[string]*File{}}
	got, err := p.Run(st, stamp.Add(4*time.Minute))
	if err != nil || len(got) != 1 || got[0].How != "sleep" {
		t.Fatalf("первый проход: %+v %v", got, err)
	}
	key := "claude/p/s.jsonl"
	data, err := json.Marshal(st.Files[key])
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		t.Fatal(err)
	}
	fields["pending"] = json.RawMessage(`{"pending":"corrupt"}`)
	data, err = json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	var damaged File
	if err := json.Unmarshal(data, &damaged); err != nil {
		t.Fatal(err)
	}
	st.Files[key] = &damaged
	got, err = p.Run(st, stamp.Add(5*time.Minute))
	if err == nil || len(got) != 0 {
		t.Fatalf("повреждённый снимок повторил выданный sleep: %+v %v", got, err)
	}
	appendLines(t, file, notification(6, "bg"))
	got, err = p.Run(st, stamp.Add(7*time.Minute))
	if err != nil || len(got) != 1 || got[0].How != "background" {
		t.Fatalf("после восстановления: %+v %v", got, err)
	}
}

type nilCloser struct{}

func (nilCloser) Close() error { return nil }

// До первого прохода старые файлы пропускаются, свежие читаются с начала; codex — по папке задачи.
func TestRunBackfill(t *testing.T) {
	projects, workers := t.TempDir(), t.TempDir()
	old := filepath.Join(projects, "p", "old.jsonl")
	appendLines(t, old, call(0, "t1", "sleep 10", false), result(1, "t1", ""))
	ago := time.Now().Add(-30 * 24 * time.Hour)
	if err := os.Chtimes(old, ago, ago); err != nil {
		t.Fatal(err)
	}
	rollout := filepath.Join(workers, "1027-fix", "codex", "sessions", "2026", "10", "27", "rollout-2026-10-27T10-00-00-abc.jsonl")
	appendLines(t, rollout, `{"timestamp":"2026-10-27T10:00:00Z","type":"session_meta","payload":{"id":"abc","cwd":"/w"}}`)
	p := &Pass{Projects: projects, Workers: workers, Backfill: 7 * 24 * time.Hour, Budget: 1 << 20, MaxOpen: 6 * time.Hour}
	st := &State{Files: map[string]*File{}}
	if got, err := p.Run(st, time.Now()); err != nil || len(got) != 0 {
		t.Fatalf("%+v %v", got, err)
	}
	info, _ := os.Stat(old)
	if s := st.Files["claude/p/old.jsonl"]; s.Offset != info.Size() {
		t.Errorf("старый файл не пропущен: %+v", s)
	}
	key := "codex/1027-fix/codex/sessions/2026/10/27/rollout-2026-10-27T10-00-00-abc.jsonl"
	if s := st.Files[key]; s == nil || s.Offset == 0 {
		t.Errorf("rollout не прочитан: %+v", st.Files)
	}
	files, err := listProjectSources(projects, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		if f.Runner == RunnerCodex && (f.Project != "1027-fix" || f.Session != "2026-10-27T10-00-00-abc") {
			t.Errorf("codex: %+v", f)
		}
	}
}

func TestWorkerCacheFindsNewTasksContinueAndTail(t *testing.T) {
	projects, workers := t.TempDir(), t.TempDir()
	writeTask := func(task, phase, session string) string {
		base := filepath.Join(workers, task)
		if err := os.MkdirAll(base, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(base, "status.json"), fmt.Appendf(nil, `{"phase":%q,"thread":"thread-%s"}`, phase, session), 0o600); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(base, "codex", "sessions", "2026", "11", "18", "rollout-"+session+".jsonl")
		appendLines(t, path, `{"timestamp":"2026-11-18T10:00:00Z","type":"session_meta","payload":{"id":"`+session+`"}}`)
		return path
	}
	p := &Pass{Projects: projects, Workers: workers, Budget: 1 << 20, MaxOpen: 6 * time.Hour}
	st := &State{Files: map[string]*File{}}
	writeTask("new-task", "готово", "first")
	if _, err := p.Run(st, stamp); err != nil {
		t.Fatal(err)
	}
	if st.Workers.Tasks["new-task"].Final {
		t.Fatal("готовая задача без worker done ошибочно признана окончательной")
	}
	key := "codex/new-task/codex/sessions/2026/11/18/rollout-first.jsonl"
	if st.Files[key] == nil || st.Files[key].Offset == 0 {
		t.Fatalf("новая задача не считана: %+v", st.Files[key])
	}
	info, err := os.Stat(filepath.Join(workers, "new-task", "codex", "sessions", "2026", "11", "18", "rollout-first.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	cached := st.Workers.Tasks["new-task"].Sources[0]
	if cached.Size != info.Size() || cached.Mtime != info.ModTime().UnixNano() {
		t.Fatalf("size/mtime не сохранены: %+v, info=%+v", cached, info)
	}
	stateJSON, err := json.Marshal(st)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(stateJSON), workers) {
		t.Fatal("абсолютный путь транскрипта дублируется в worker-кеше")
	}
	var resumed State
	if err := json.Unmarshal(stateJSON, &resumed); err != nil {
		t.Fatal(err)
	}
	st = &resumed
	cached = st.Workers.Tasks["new-task"].Sources[0]
	if cached.Size != info.Size() || cached.Mtime != info.ModTime().UnixNano() {
		t.Fatalf("JSON round-trip потерял size/mtime: %+v", cached)
	}
	opened := 0
	listed := 0
	p.openFile = func(path string) (io.ReaderAt, io.Closer, error) {
		opened++
		f, err := os.Open(path)
		return f, f, err
	}
	p.listWorker = func(root, task string) ([]Source, error) {
		listed++
		return listWorkerTask(root, task)
	}
	if _, err := p.Run(st, stamp.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if opened != 0 || listed != 0 {
		t.Fatalf("готовая задача обойдена: transcript-открытий %d, списков каталогов %d", opened, listed)
	}
	if st.Files[key] == nil || st.Files[key].Offset == 0 {
		t.Fatalf("неперечисленный кэшем offset удалён: %+v", st.Files[key])
	}

	// worker continue оставляет задачу готовой, но меняет status.json и добавляет новый rollout.
	writeTask("new-task", "готово", "continued")
	status := filepath.Join(workers, "new-task", "status.json")
	future := time.Now().Add(time.Hour)
	if err := os.Chtimes(status, future, future); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Run(st, stamp.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if listed == 0 {
		t.Fatal("continue не вызвал повторное перечисление rollout")
	}
	continuedKey := "codex/new-task/codex/sessions/2026/11/18/rollout-continued.jsonl"
	if st.Files[continuedKey] == nil || st.Files[continuedKey].Offset == 0 {
		t.Fatalf("continue не найден: %+v", st.Files)
	}

	// Новая задача после построения кэша находится по mtime каталога worker.
	live := writeTask("another-task", "работает", "live")
	if _, err := p.Run(st, stamp.Add(3*time.Minute)); err != nil {
		t.Fatal(err)
	}
	liveKey := "codex/another-task/codex/sessions/2026/11/18/rollout-live.jsonl"
	before := st.Files[liveKey].Offset
	appendLines(t, live, `{"timestamp":"2026-11-18T10:01:00Z","type":"session_meta","payload":{"id":"live"}}`)
	if _, err := p.Run(st, stamp.Add(4*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if st.Files[liveKey].Offset <= before {
		t.Fatalf("дописанный хвост не прочитан: до %d после %d", before, st.Files[liveKey].Offset)
	}
}

func TestWorkerFinalTasksAvoidStatusStat(t *testing.T) {
	const count = 17_000
	workers := t.TempDir()
	statCalls := 0
	p := &Pass{Workers: workers, statStatus: func(string) (os.FileInfo, error) {
		statCalls++
		return nil, os.ErrNotExist
	}, listWorker: func(string, string) ([]Source, error) { return nil, nil }}
	for i := range count {
		task := workerTask{}
		if _, err := p.workerTaskSources(fmt.Sprintf("task-%05d", i), &task, stamp, &State{Files: map[string]*File{}}); err != nil {
			t.Fatal(err)
		}
	}
	before := statCalls
	if before != count {
		t.Fatalf("stat status.json до кеша: %d, want %d", before, count)
	}
	statCalls = 0
	finalTasks := make(map[string]*workerTask, count)
	for i := range count {
		finalTasks[fmt.Sprintf("task-%05d", i)] = &workerTask{Done: true, Final: true}
	}
	st := &State{Files: make(map[string]*File), Workers: workerCache{Tasks: finalTasks}}
	if _, _, err := processWorkerTasksForTest(p, st, stamp); err != nil {
		t.Fatal(err)
	}
	if statCalls != 0 {
		t.Fatalf("stat status.json для %d окончательных задач: %d; до кеша окончательности было бы %d", count, statCalls, before)
	}
	t.Logf("stat status.json на проход: до %d, после %d (задач %d)", before, statCalls, count)
}

func TestWorkerLegacyDoneCacheMigratesOnce(t *testing.T) {
	workers := t.TempDir()
	writeStatus := func(name, data string) os.FileInfo {
		t.Helper()
		base := filepath.Join(workers, name)
		if err := os.MkdirAll(base, 0o755); err != nil {
			t.Fatal(err)
		}
		status := filepath.Join(base, "status.json")
		if err := os.WriteFile(status, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(status)
		if err != nil {
			t.Fatal(err)
		}
		return info
	}
	finalInfo := writeStatus("legacy-final", `{"phase":"готово","thread":"t","released_at":"2026-11-19T10:00:00Z"}`)
	noEndedInfo := writeStatus("legacy-no-ended", `{"phase":"готово","thread":"t"}`)
	stats := 0
	p := &Pass{Workers: workers, statStatus: func(path string) (os.FileInfo, error) {
		stats++
		return os.Stat(path)
	}, listWorker: func(string, string) ([]Source, error) { return nil, nil }}
	cachedRollout := []workerTranscript{{Key: RunnerCodex + "/legacy-final/codex/sessions/2026/11/19/rollout-1.jsonl", Size: 10, Mtime: 1}}
	legacyFinal := workerTask{Done: true, StatusMod: finalInfo.ModTime().UnixNano(), StatusSize: finalInfo.Size(), Sources: cachedRollout}
	legacyNoEnded := workerTask{Done: true, StatusMod: noEndedInfo.ModTime().UnixNano(), StatusSize: noEndedInfo.Size()}
	st := &State{Files: map[string]*File{}, Workers: workerCache{Tasks: map[string]*workerTask{
		"legacy-final": &legacyFinal, "legacy-no-ended": &legacyNoEnded,
	}}}
	noEndedStatus := filepath.Join(workers, "legacy-no-ended", "status.json")
	for i := range 3 {
		srcs, _, err := processWorkerTasksForTest(p, st, stamp.Add(time.Duration(i)*time.Minute))
		if err != nil {
			t.Fatal(err)
		}
		// миграция и Final не теряют закешированные транскрипты: иначе открытое ожидание в них не дочитается
		if len(srcs) != 1 || len(st.Workers.Tasks["legacy-final"].Sources) != 1 {
			t.Fatalf("pass %d: legacy final sources=%d cached=%d, want 1", i, len(srcs), len(st.Workers.Tasks["legacy-final"].Sources))
		}
		if i == 0 {
			// Same-size edit with the original mtime would be read again by a migration
			// keyed only on Ended.IsZero(). StatusRead must make migration one-shot.
			if err := os.WriteFile(noEndedStatus, []byte(`{"phase":"работа","thread":"t"}`), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(noEndedStatus, noEndedInfo.ModTime(), noEndedInfo.ModTime()); err != nil {
				t.Fatal(err)
			}
		}
	}
	legacyFinal = *st.Workers.Tasks["legacy-final"]
	legacyNoEnded = *st.Workers.Tasks["legacy-no-ended"]
	if stats != 4 || !legacyFinal.Final || legacyNoEnded.Final || !legacyNoEnded.Done || !legacyNoEnded.StatusRead {
		t.Fatalf("old cache migration: status stats=%d final=%t no-ended done=%t final=%t read=%t", stats, legacyFinal.Final, legacyNoEnded.Done, legacyNoEnded.Final, legacyNoEnded.StatusRead)
	}
}

func TestWorkerFinalRequiresNoContinuationPath(t *testing.T) {
	workers := t.TempDir()
	status := filepath.Join(workers, "task", "status.json")
	if err := os.MkdirAll(filepath.Dir(status), 0o755); err != nil {
		t.Fatal(err)
	}
	info := func(data string) os.FileInfo {
		t.Helper()
		if err := os.WriteFile(status, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
		fi, err := os.Stat(status)
		if err != nil {
			t.Fatal(err)
		}
		return fi
	}
	p := &Pass{Workers: workers}
	for _, tc := range []struct {
		name string
		json string
		want bool
	}{
		{"released_at запрещает continue", `{"phase":"готово","thread":"t","released_at":"2026-11-20T00:01:00Z"}`, true},
		{"keep-tree разрешает continue", `{"phase":"готово","thread":"t","closed":"2026-11-20T00:00:00Z","keep_tree":true}`, false},
		{"closed без released_at разрешает continue", `{"phase":"готово","thread":"t","closed":"2026-11-20T00:00:00Z"}`, false},
		{"нет thread для продолжения", `{"phase":"готово"}`, true},
		{"работает без thread не окончательно", `{"phase":"работает"}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			task := workerTask{}
			if err := p.readWorkerStatus("task", status, info(tc.json), &task); err != nil {
				t.Fatal(err)
			}
			if task.Final != tc.want {
				t.Fatalf("Final=%t, want %t", task.Final, tc.want)
			}
		})
	}
}

func TestWorkerPruneMarkerMakesOldTaskFinal(t *testing.T) {
	workers := t.TempDir()
	marker := filepath.Join(workers, "task", "pruned")
	if err := os.MkdirAll(filepath.Dir(marker), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(marker, []byte("pruned\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	statusStats := 0
	writeOldStatus := func(name string) {
		t.Helper()
		base := filepath.Join(workers, name)
		if err := os.MkdirAll(base, 0o755); err != nil {
			t.Fatal(err)
		}
		data := fmt.Appendf(nil, `{"phase":"готово","thread":"t","ended":%q}`, stamp.Add(-workerPruneAfter-time.Hour).Format(time.RFC3339))
		if err := os.WriteFile(filepath.Join(base, "status.json"), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeOldStatus("task")
	writeOldStatus("unpruned")
	p := &Pass{Workers: workers, listWorker: func(string, string) ([]Source, error) { return nil, nil }, statStatus: func(path string) (os.FileInfo, error) {
		statusStats++
		return os.Stat(path)
	}}
	st := &State{Files: map[string]*File{}, Workers: workerCache{Tasks: map[string]*workerTask{"task": {}}}}
	if _, _, err := processWorkerTasksForTest(p, st, stamp); err != nil {
		t.Fatal(err)
	}
	task := *st.Workers.Tasks["task"]
	if !task.Final || statusStats != 1 {
		t.Fatalf("pruned task: Final=%t status stat calls=%d", task.Final, statusStats)
	}
	sources, _, err := processWorkerTasksForTest(p, st, stamp.Add(time.Minute))
	if err != nil || len(sources) != 0 || statusStats != 1 {
		t.Fatalf("cached pruned task: sources=%d status stat calls=%d err=%v", len(sources), statusStats, err)
	}

	// Age is only eligibility for prune. Without the marker, continuation remains possible.
	pruneStats := 0
	p.statPruned = func(string) (os.FileInfo, error) {
		pruneStats++
		return nil, os.ErrNotExist
	}
	st.Workers.Tasks["unpruned"] = &workerTask{}
	if _, _, err := processWorkerTasksForTest(p, st, stamp); err != nil {
		t.Fatal(err)
	}
	stale := *st.Workers.Tasks["unpruned"]
	if stale.Final || stale.PruneCheckAt != stamp {
		t.Fatalf("old unpruned task: Final=%t prune check=%v", stale.Final, stale.PruneCheckAt)
	}
	if _, _, err := processWorkerTasksForTest(p, st, stamp.Add(workerPruneRecheck-time.Minute)); err != nil {
		t.Fatal(err)
	}
	stale = *st.Workers.Tasks["unpruned"]
	if pruneStats != 1 {
		t.Fatalf("prune проверен до истечения интервала: stat=%d want=1", pruneStats)
	}
	if _, _, err := processWorkerTasksForTest(p, st, stamp.Add(workerPruneRecheck)); err != nil {
		t.Fatal(err)
	}
	stale = *st.Workers.Tasks["unpruned"]
	if pruneStats != 2 {
		t.Fatalf("prune не перепроверен через интервал: stat=%d want=2", pruneStats)
	}
}

func TestWorkerCacheExpiresSkippedDoneTask(t *testing.T) {
	projects, workers := t.TempDir(), t.TempDir()
	path := filepath.Join(workers, "done", "codex", "sessions", "2026", "11", "18", "rollout-open.jsonl")
	appendLines(t, path, `{"timestamp":"2026-10-27T10:00:00Z","type":"session_meta","payload":{"id":"open"}}`)
	if err := os.WriteFile(filepath.Join(workers, "done", "status.json"), []byte(`{"phase":"готово"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	p := &Pass{Projects: projects, Workers: workers, Budget: 1 << 20, MaxOpen: time.Hour}
	st := &State{Started: true, Files: map[string]*File{}}
	if _, err := p.Run(st, stamp); err != nil {
		t.Fatal(err)
	}
	key := "codex/done/codex/sessions/2026/11/18/rollout-open.jsonl"
	r := waits.New()
	r.Add(transcript.Event{Role: transcript.Cmd, Who: "Bash", Text: "sleep 30", CallID: "wait", Time: stamp,
		Raw: []byte(`{"command":"sleep 30"}`), Line: 1})
	st.Files[key].Pending = r
	got, err := p.Run(st, stamp.Add(2*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Outcome != "none" {
		t.Fatalf("ожидание завершённой пропущенной задачи не истекло: %+v", got)
	}
}

func TestWorkerCacheSidecarNotWrittenWhenClean(t *testing.T) {
	projects, workers := t.TempDir(), t.TempDir()
	rvTask(t, workers, "done", "готово", "s", 1)
	offsets := filepath.Join(t.TempDir(), "offsets.json")
	p := &Pass{Projects: projects, Workers: workers, Budget: 1 << 20}
	st := &State{Files: map[string]*File{}}
	if _, err := p.Run(st, stamp); err != nil {
		t.Fatal(err)
	}
	st.workersDirty = true
	if err := st.Save(offsets); err != nil {
		t.Fatal(err)
	}
	cachePath := workerCachePath(offsets)
	cacheBefore, err := os.Stat(cachePath)
	if err != nil {
		t.Fatal(err)
	}
	offsetBytes, err := os.ReadFile(offsets)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(offsetBytes), `"workers"`) {
		t.Fatal("offsets.json содержит worker-кеш")
	}
	loaded, err := LoadState(offsets)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.Run(loaded, stamp.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if loaded.workersDirty {
		t.Fatal("неизменившийся кеш отмечен грязным")
	}
	if err := loaded.Save(offsets); err != nil {
		t.Fatal(err)
	}
	cacheAfter, err := os.Stat(cachePath)
	if err != nil {
		t.Fatal(err)
	}
	if cacheAfter.Size() != cacheBefore.Size() || !cacheAfter.ModTime().Equal(cacheBefore.ModTime()) {
		t.Fatalf("sidecar переписан без изменений: before=%v after=%v", cacheBefore, cacheAfter)
	}
}

func TestWorkerCachePendingBadDoesNotSkipDoneTask(t *testing.T) {
	projects, workers := t.TempDir(), t.TempDir()
	rvTask(t, workers, "done", "готово", "s", 1)
	p := &Pass{Projects: projects, Workers: workers, Budget: 1 << 20, MaxOpen: time.Hour}
	st := &State{Started: true, Files: map[string]*File{}}
	if _, err := p.Run(st, stamp); err != nil {
		t.Fatal(err)
	}
	key := "codex/done/codex/sessions/2026/11/18/rollout-s.jsonl"
	st.Files[key].PendingBad = true
	opened := 0
	p.openFile = func(path string) (io.ReaderAt, io.Closer, error) {
		opened++
		f, err := os.Open(path)
		return f, f, err
	}
	_, _ = p.Run(st, stamp.Add(time.Minute))
	if opened == 0 {
		t.Fatal("готовая задача с PendingBad пропущена без чтения")
	}
}

func TestWorkerCacheStatusErrorKeepsKnownSources(t *testing.T) {
	projects, workers := t.TempDir(), t.TempDir()
	path := rvTask(t, workers, "known", "готово", "s", 1)
	p := &Pass{Projects: projects, Workers: workers, Budget: 1 << 20, MaxOpen: time.Hour}
	st := &State{Started: true, Files: map[string]*File{}}
	if _, err := p.Run(st, stamp); err != nil {
		t.Fatal(err)
	}
	key := "codex/known/codex/sessions/2026/11/18/rollout-s.jsonl"
	oldOffset := st.Files[key].Offset
	status := filepath.Join(workers, "known", "status.json")
	if err := os.Remove(status); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(status, 0o755); err != nil {
		t.Fatal(err)
	}
	_, err := p.Run(st, stamp.Add(time.Minute))
	if err == nil {
		t.Fatal("ожидалась ошибка чтения status.json-каталога")
	}
	if got := st.Files[key]; got == nil || got.Offset < oldOffset {
		t.Fatalf("ошибка статуса удалила или откатила прежний файл: before=%d after=%+v", oldOffset, got)
	}
	if len(st.Workers.Tasks["known"].Sources) != 1 {
		t.Fatalf("прежний список транскриптов потерян: %+v", st.Workers.Tasks["known"])
	}
	_ = path
}

func TestWorkerCacheRootModRetriesNewTaskAfterStatusError(t *testing.T) {
	projects, workers := t.TempDir(), t.TempDir()
	p := &Pass{Projects: projects, Workers: workers, Budget: 1 << 20}
	st := &State{Started: true, Files: map[string]*File{}}
	if _, err := p.Run(st, stamp); err != nil {
		t.Fatal(err)
	}
	oldRootMod := st.Workers.RootMod
	base := filepath.Join(workers, "transient")
	if err := os.MkdirAll(filepath.Join(base, "codex", "sessions", "2026", "11", "18"), 0o755); err != nil {
		t.Fatal(err)
	}
	appendLines(t, filepath.Join(base, "codex", "sessions", "2026", "11", "18", "rollout-s.jsonl"),
		`{"timestamp":"2026-11-18T10:00:00Z","type":"session_meta","payload":{"id":"s"}}`)
	if err := os.Mkdir(filepath.Join(base, "status.json"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Run(st, stamp.Add(time.Minute)); err == nil {
		t.Fatal("ошибка статуса новой задачи не возвращена")
	}
	if st.Workers.RootMod != oldRootMod {
		t.Fatalf("RootMod сдвинулся при ошибке новой задачи: before=%d after=%d", oldRootMod, st.Workers.RootMod)
	}
	if err := os.Remove(filepath.Join(base, "status.json")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(base, "status.json"), []byte(`{"phase":"работает"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Run(st, stamp.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	key := "codex/transient/codex/sessions/2026/11/18/rollout-s.jsonl"
	if st.Files[key] == nil || st.Files[key].Offset == 0 {
		t.Fatalf("новая задача после временной ошибки не найдена: %+v", st.Files)
	}
}

func TestWorkerCacheStatusChangeMarksCacheDirtyAndPersists(t *testing.T) {
	projects, workers := t.TempDir(), t.TempDir()
	status := filepath.Join(workers, "done", "status.json")
	rvTask(t, workers, "done", "готово", "s", 1)
	offsets := filepath.Join(t.TempDir(), "offsets.json")
	p := &Pass{Projects: projects, Workers: workers, Budget: 1 << 20}
	st := &State{Started: true, Files: map[string]*File{}}
	if _, err := p.Run(st, stamp); err != nil {
		t.Fatal(err)
	}
	if err := st.Save(offsets); err != nil {
		t.Fatal(err)
	}
	st, err := LoadState(offsets)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(status, []byte(`{"phase":"работает"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(time.Hour)
	if err := os.Chtimes(status, future, future); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Run(st, stamp.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if !st.workersDirty {
		t.Fatal("изменившаяся задача не пометила worker-кеш как изменённый")
	}
	if err := st.Save(offsets); err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadState(offsets)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Workers.Tasks["done"].Done {
		t.Fatal("LoadState не увидел сохранённое изменение статуса задачи")
	}
}

func TestWorkerCacheRemovesNullTaskOnStatusError(t *testing.T) {
	projects, workers := t.TempDir(), t.TempDir()
	taskDir := filepath.Join(workers, "transient")
	if err := os.MkdirAll(filepath.Join(taskDir, "status.json"), 0o755); err != nil {
		t.Fatal(err)
	}
	root, err := os.Stat(workers)
	if err != nil {
		t.Fatal(err)
	}
	st := &State{Started: true, Files: map[string]*File{}, Workers: workerCache{
		RootMod: root.ModTime().UnixNano(), Tasks: map[string]*workerTask{"transient": nil},
	}}
	p := &Pass{Projects: projects, Workers: workers, Budget: 1 << 20}
	_, errs, err := p.workerSources(st, stamp)
	if err != nil || len(errs) == 0 {
		t.Fatal("ошибка статуса задачи вернулась без ошибки")
	}
	if _, ok := st.Workers.Tasks["transient"]; ok {
		t.Fatal("нулевая задача осталась в кеше после ошибки статуса при неизменном корне")
	}
	if !st.workersDirty {
		t.Fatal("удаление нулевой задачи не пометило кеш для сохранения")
	}
}

// Сводка: окна, классы по времени ожидания, примеры «прочего», очередь graft только верхнего уровня.
func TestCollect(t *testing.T) {
	now := stamp.Add(24 * time.Hour)
	waits := []Wait{
		{At: now.Add(-time.Hour), Ms: 600_000, Runner: "claude", Session: "s1", How: "loop", Class: "test", Calls: 3, Repeats: 2, Tokens: 300_000, Outcome: "done"},
		{At: now.Add(-2 * time.Hour), Ms: 30_000, Runner: "codex", Session: "x", How: "stdin_poll", Class: "other", Command: "go test", Calls: 5, Tokens: 250_000, Outcome: "done"},
		{At: now.Add(-3 * 24 * time.Hour), Ms: 5_000, Runner: "claude", Session: "s2", How: "sleep", Class: "other", Command: "sleep 5", Calls: 1, Outcome: "done"},
	}
	graft := filepath.Join(t.TempDir(), "stats.jsonl")
	var b bytes.Buffer
	for _, l := range []string{
		`{"time":%q,"kind":"task","top":"exec","wall_s":50,"wait_s":36,"wait_why":{"swap":6,"settle":30}}`,
		`{"time":%q,"kind":"task","top":"commit","in":"gate","wait_s":20,"wait_why":{"queue":20}}`,
		`{"time":%q,"kind":"task","top":"test","wait_s":4}`,
		`{"time":%q,"kind":"step","top":"exec","wall_s":1}`,
	} {
		fmt.Fprintf(&b, l+"\n", now.Add(-time.Hour).Format(time.RFC3339))
	}
	b.WriteString("не json\n")
	if err := os.WriteFile(graft, b.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	s, err := Collect(now, func(fn func(*Wait)) (int, error) {
		for i := range waits {
			fn(&waits[i])
		}
		return 0, nil
	}, []string{graft + ".1", graft})
	if err != nil {
		t.Fatal(err)
	}
	day, week := s.Windows["day"], s.Windows["week"]
	if day.Total.Waits != 2 || week.Total.Waits != 3 || day.Total.Calls != 8 || day.Total.Tokens != 550_000 {
		t.Errorf("итог: день %+v, неделя %+v", day.Total, week.Total)
	}
	if day.Classes[0].Class != "test" || day.Classes[0].Label != "тест или гейт" || day.Classes[0].Repeats != 2 {
		t.Errorf("классы: %+v", day.Classes[0])
	}
	if len(week.Other) != 2 || week.Other[0].Runner != "codex" { // при равном числе — дольше ждали выше
		t.Errorf("прочее: %+v", week.Other)
	}
	if g := day.Graft; g.Tasks != 2 || g.Waited != 2 || g.WaitS != 40 || g.Why["settle"] != 30 || g.Why[WhyUnknown] != 4 || g.ByTop["exec"] != 36 {
		t.Errorf("graft: %+v", g)
	}
	if s.Bad != 1 {
		t.Errorf("bad %d", s.Bad)
	}
	var out bytes.Buffer
	if err := s.Print(&out, "week"); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"тест или гейт", "всего", "Прочее", "Очередь graft: из 2 задач ждали 2"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("нет %q в\n%s", want, out.String())
		}
	}
}

func TestValidate(t *testing.T) {
	c := Default()
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	c.MaxOpen = 0
	if c.Validate() == nil {
		t.Error("max_open 0 прошёл")
	}
}

func TestGraftStatsRotated(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(home, ".cache", "graft")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"stats.jsonl.1", "stats.jsonl.10", "stats.jsonl.2", "stats.jsonl.tmp", "stats.jsonl.0"} {
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	f := filepath.Join(dir, "stats.jsonl")
	want := []string{f + ".10", f + ".2", f + ".1", f}
	got, err := GraftStats(home)
	if err != nil || !slices.Equal(got, want) {
		t.Errorf("GraftStats = %q, %v; want %q", got, err, want)
	}
}

// TestOpenAtCarriedAcrossRounds: two background waits open across rounds keep their OpenAt positions while
// several lines arrive in the next round (the chunk's openAt/nextOpenAt swap must not alias).
func TestOpenAtCarriedAcrossRounds(t *testing.T) {
	projects, workers := t.TempDir(), t.TempDir()
	file := filepath.Join(projects, "p", "s.jsonl")
	appendLines(t, file, call(0, "bg1", "go test ./a", true), result(0, "bg1", "Command running in background with ID: b1."),
		call(1, "bg2", "go test ./b", true), result(1, "bg2", "Command running in background with ID: b2."))
	p := &Pass{Projects: projects, Workers: workers, Budget: 1 << 20, MaxOpen: 6 * time.Hour}
	st := &State{Started: true, Files: map[string]*File{}}
	if _, err := p.Run(st, stamp.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	s := st.Files["claude/p/s.jsonl"]
	if s == nil || len(s.OpenAt) != 2 {
		t.Fatalf("round 1 state: %+v", s)
	}
	want := maps.Clone(s.OpenAt)
	appendLines(t, file, `{"type":"summary"}`, `{"type":"summary"}`, `{"type":"summary"}`)
	if _, err := p.Run(st, stamp.Add(3*time.Minute)); err != nil {
		t.Fatal(err)
	}
	s = st.Files["claude/p/s.jsonl"]
	if !reflect.DeepEqual(s.OpenAt, want) {
		t.Fatalf("OpenAt after round 2 = %v, want %v", s.OpenAt, want)
	}
}

// TestTranscriptListErrorLoggedOnce: one warning per directory and error; a changed or recovered error warns again.
func TestTranscriptListErrorLoggedOnce(t *testing.T) {
	var buf bytes.Buffer
	old := transcriptListLogger
	transcriptListLogger = slog.New(slog.NewTextHandler(&buf, nil))
	path := filepath.Join(t.TempDir(), "d")
	t.Cleanup(func() {
		transcriptListLogger = old
		transcriptListErrors.Delete("open-dir\x00" + path)
	})
	count := func() int { return strings.Count(buf.String(), "transcript directory operation") }
	logTranscriptDirOpen(path, errors.New("e1"))
	logTranscriptDirOpen(path, errors.New("e1"))
	if n := count(); n != 1 {
		t.Fatalf("repeated error: %d warnings, want 1", n)
	}
	logTranscriptDirOpen(path, errors.New("e2"))
	if n := count(); n != 2 {
		t.Fatalf("changed error: %d warnings, want 2", n)
	}
	logTranscriptDirOpen(path, nil)
	logTranscriptDirOpen(path, errors.New("e2"))
	if n := count(); n != 3 {
		t.Fatalf("error after recovery: %d warnings, want 3", n)
	}
}
