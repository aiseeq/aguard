package bgtask

import (
	"testing"

	"github.com/aiseeq/akit/v2/proc"
)

// Скрипт оболочки — её файл, а не значение опции: по его имени видно, что задача ждёт. Команда из -c и ввод скрипта не
// называют: ожидание ищется среди детей оболочки.
func TestWaitingNowFindsShellScript(t *testing.T) {
	const command = "bash wait-ci.sh; graft merge w/x"
	for args, want := range map[string]bool{
		"bash wait-ci.sh":                    true,
		"/usr/bin/bash wait-ci.sh":           true,
		"bash -oe pipefail wait-ci.sh":       true,
		"bash -O extglob wait-ci.sh":         true,
		"bash --rcfile rc wait-ci.sh":        true,
		"bash +x wait-ci.sh":                 true,
		"bash -euo pipefail wait-ci.sh":      true,
		"bash -oe pipefail run.sh":           false,
		"bash -oe pipefail run.sh wait-x.sh": false, // это параметр скрипта
		"bash -c wait-ci.sh":                 true,
		"bash -c run.sh":                     true,
		"bash":                               true,
	} {
		snap := &proc.Snapshot{Procs: map[int]*proc.Proc{
			500: {Pid: 500, Comm: "bash", Args: args},
			510: {Pid: 510, Ppid: 500, Comm: "sleep", Args: "sleep 30"},
		}}
		if got := WaitingNow(snap, &Task{Pids: []int{500}}, command); got != want {
			t.Errorf("%s: ждёт = %v, нужно %v", args, got, want)
		}
	}
}
