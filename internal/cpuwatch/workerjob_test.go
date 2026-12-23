package cpuwatch

import "testing"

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
