package orphans

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/aiseeq/akit/proc"
)

func TestLockWaitersParsesOnlyPositiveWaiterPIDs(t *testing.T) {
	root := t.TempDir()
	contents := "1: -> FLOCK ADVISORY WRITE 1234 08:01:42 17 0 EOF\n" +
		"2: FLOCK ADVISORY WRITE 2345 08:01:42 18 0 EOF\n" +
		"3: -> POSIX ADVISORY READ -1 08:01:42 19 0 EOF\n" +
		"4: -> POSIX ADVISORY WRITE 3456 08:01:42 20 0 EOF\n" +
		"5: -> FLOCK ADVISORY WRITE 0 08:01:42 21 0 EOF\n"
	if err := os.WriteFile(filepath.Join(root, "locks"), []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	snapshot, err := ReadLocks(root)
	if err != nil {
		t.Fatal(err)
	}
	got := snapshot.waiters
	if len(got) != 2 {
		t.Fatalf("ожидающий PID: %v", got)
	}
	if _, ok := got[1234]; !ok {
		t.Fatalf("PID 1234 не распознан: %v", got)
	}
	if _, ok := got[3456]; !ok {
		t.Fatalf("ожидающий POSIX PID 3456 не распознан: %v", got)
	}
}

func TestMalformedLockWaiterMakesSnapshotUnknown(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "locks"), []byte("garbled ->\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	snapshot, err := ReadLocks(root)
	if err == nil || snapshot.known {
		t.Fatalf("битая строка ожидания должна дать неизвестный замер: known=%v err=%v", snapshot.known, err)
	}
}

func TestLockApplyResetsWindowAndOnlyChangesReap(t *testing.T) {
	for _, verdict := range []Verdict{Reap, Wait, Busy, Skip} {
		t.Run(verdict.String(), func(t *testing.T) {
			p := &proc.Proc{Pid: 321, StartRaw: "1"}
			tree := Tree{Root: p, Members: []*proc.Proc{p}, Verdict: verdict, Reason: "original"}
			key := tree.RootKey()
			now := time.Unix(100, 0)
			st := &State{Windows: map[string]WindowBase{key: {At: now.Add(-time.Hour), Awake: time.Hour}}}
			measure := Measurement{Known: true, Counters: map[string]Counters{"321@1": {CPU: 2}}}
			snapshot := LockSnapshot{known: true, waiters: map[int]struct{}{321: {}}}
			trees := []Tree{tree}
			snapshot.Apply(trees, st, map[string]Measurement{key: measure}, now, 2*time.Hour, time.Hour)
			if verdict == Skip && !st.Windows[key].At.Equal(now.Add(-time.Hour)) {
				t.Fatalf("исключённое дерево изменило базу окна: %+v", st.Windows[key])
			}
			if verdict == Reap && (trees[0].Verdict != Wait || st.LockSince[key] != now) {
				t.Fatalf("короткое ожидание не отложено: tree=%+v since=%v", trees[0], st.LockSince[key])
			}
			if verdict != Reap && (trees[0].Verdict != verdict || trees[0].Reason != "original") {
				t.Fatalf("решение/причина изменились: %+v", trees[0])
			}
			if verdict != Skip && (!st.Windows[key].At.Equal(now) || st.Windows[key].Awake != 2*time.Hour || st.Windows[key].Counters["321@1"].CPU != 2) {
				t.Fatalf("база окна не сброшена: %+v", st.Windows[key])
			}
			if verdict != Skip {
				trees[0].Verdict, trees[0].Reason = verdict, "original"
				snapshot.Apply(trees, st, map[string]Measurement{key: measure}, now.Add(time.Hour), 3*time.Hour, time.Hour)
				wantReason := ReasonLockWait
				if trees[0].Verdict != Busy || trees[0].Reason != wantReason {
					t.Fatalf("долгое ожидание не стало Busy: %+v", trees[0])
				}
			}
		})
	}
}

func TestLockWaitTracksNonRootMember(t *testing.T) {
	root, child := &proc.Proc{Pid: 100, StartRaw: "100"}, &proc.Proc{Pid: 200}
	trees := []Tree{{Root: root, Members: []*proc.Proc{root, child}, Verdict: Reap}}
	st := &State{}
	locks := LockSnapshot{known: true, waiters: map[int]struct{}{child.Pid: {}}}
	now := time.Unix(100, 0)
	locks.Apply(trees, st, nil, now, time.Hour, time.Hour)
	locks.Apply(trees, st, nil, now.Add(time.Hour), 2*time.Hour, time.Hour)
	if trees[0].Verdict != Busy || trees[0].Reason != ReasonLockWait {
		t.Fatalf("ожидающий потомок не удержал дерево: %+v", trees[0])
	}
}

func TestLockApplyChecksPOSIXAndSavedConmonDescendants(t *testing.T) {
	root := &proc.Proc{Pid: 100, StartRaw: "100"}
	child := &proc.Proc{Pid: 200}
	tree := Tree{Root: root, Members: []*proc.Proc{root}, LockMembers: []*proc.Proc{root, child}, Verdict: Reap}
	trees := []Tree{tree}
	st := &State{}
	now := time.Unix(100, 0)
	locks := LockSnapshot{known: true, waiters: map[int]struct{}{200: {}}}
	locks.Apply(trees, st, nil, now, time.Hour, time.Hour)
	locks.Apply(trees, st, nil, now.Add(time.Hour), 2*time.Hour, time.Hour)
	if trees[0].Verdict != Busy || trees[0].Reason != ReasonLockWait {
		t.Fatalf("ожидание потомка conmon не распознано: %+v", trees[0])
	}

	posix := LockSnapshot{known: true, waiters: map[int]struct{}{100: {}}}
	trees[0].Verdict = Reap
	posix.Apply(trees, st, nil, now.Add(2*time.Hour), 3*time.Hour, time.Hour)
	posix.Apply(trees, st, nil, now.Add(3*time.Hour), 4*time.Hour, time.Hour)
	if trees[0].Verdict != Busy {
		t.Fatalf("ожидание POSIX не распознано: %+v", trees[0])
	}
}

func TestUnknownLockSnapshotOnlyChangesReap(t *testing.T) {
	p := &proc.Proc{Pid: 321, StartRaw: "1"}
	key := "321@1"
	for _, verdict := range []Verdict{Reap, Wait, Busy, Skip} {
		trees := []Tree{{Root: p, Members: []*proc.Proc{p}, Verdict: verdict, Reason: "original"}}
		st := &State{}
		LockSnapshot{}.Apply(trees, st, nil, time.Unix(100, 0), time.Hour, time.Hour)
		if verdict == Reap && (trees[0].Verdict != Wait || !st.LockSince[key].Equal(time.Unix(100, 0))) {
			t.Fatalf("неизвестный замер не начал отсчёт: %+v", trees[0])
		}
		if verdict != Reap && (trees[0].Verdict != verdict || trees[0].Reason != "original") {
			t.Fatalf("изменилось исходное решение %v: %+v", verdict, trees[0])
		}
		if verdict != Skip && !st.Windows[key].At.Equal(time.Unix(100, 0)) {
			t.Fatalf("не сброшена база для %v: %+v", verdict, st.Windows[key])
		}
		if verdict != Skip {
			LockSnapshot{}.Apply(trees, st, nil, time.Unix(100, 0).Add(time.Hour), 2*time.Hour, time.Hour)
			wantReason := ReasonLockUnknown
			if trees[0].Verdict != Busy || trees[0].Reason != wantReason {
				t.Fatalf("долгое неизвестное ожидание: %+v", trees[0])
			}
		}
	}
}
