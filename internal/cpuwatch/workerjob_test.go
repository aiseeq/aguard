package cpuwatch

import (
	"strings"
	"testing"
	"time"
)

func TestWorkerScopeTree(t *testing.T) {
	for description, want := range map[string]string{
		"worker pc tree=/home/u/git/demo":         "/home/u/git/demo",
		"worker pc tree=/home/u/git/demo command": "/home/u/git/demo",
		"worker pc tree=/home/u/my demo command":  "/home/u/my demo",
		"worker pc command":                       "",
		"worker pc tree=demo":                     "",
		"worker pc tree=/a\nExecStart=x":          "",
		"worker job 1221-2359-try command":        "",
	} {
		if got := WorkerScopeTree(description); got != want {
			t.Errorf("%q: %q, ждали %q", description, got, want)
		}
	}
}

func TestSentScope(t *testing.T) {
	for description, want := range map[string]bool{
		"worker pc tree=/home/u/git/demo":         true,
		"worker job 1228-1832-demo":               true,
		"worker job 1228-1832-demo ssh":           false,
		"worker job 1228-1832-demo command":       false,
		"worker pc tree=/home/u/git/demo command": false,
		"worker pc-serve":                         false,
		"session-7.scope":                         false,
		"":                                        false,
	} {
		if got := SentScope(description); got != want {
			t.Errorf("%q: %v, ждали %v", description, got, want)
		}
	}
}

func TestAddAwaySkipsQuietAndEmptyMachines(t *testing.T) {
	var u UnderloadSample
	u.AddAway("quiet", UnderloadSample{Queued: 3, Sent: 3, Suppressed: true})
	u.AddAway("ssh", UnderloadSample{Queued: 3})
	if u != (UnderloadSample{}) {
		t.Fatalf("чужая очередь посчитана: %+v", u)
	}
	u.AddAway("pc", UnderloadSample{Avg1: 22.88, Queued: 5, Sent: 4, SentWait: 7 * time.Minute})
	u.AddAway("pc2", UnderloadSample{Avg1: 3, Queued: 1, Sent: 1, SentWait: time.Minute})
	if u.Away != 5 || u.AwayWait != 7*time.Minute || u.AwayLoad != "pc LA1 22.88, pc2 LA1 3.00" || u.Waiting() != 5 {
		t.Fatalf("чужая очередь: %+v", u)
	}
}

func TestRemoteTaskDescriptionPercent(t *testing.T) {
	line := strings.Join([]string{"1", "7", "go", "/c", "", "", "100", "1", "1", "", "", "cmd", "/w", "", "", "worker pc tree=/h/git/a%%b"}, "\t")
	task, err := parseRemoteTask(line)
	if err != nil || task.RemoteTree != "/h/git/a%b" {
		t.Fatalf("дерево %q, ошибка %v", task.RemoteTree, err)
	}
}
