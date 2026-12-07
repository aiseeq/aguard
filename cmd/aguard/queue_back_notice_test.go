package main

import (
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/aiseeq/aguard/internal/config"
)

func TestQueueTicketFromJSONClosedBy(t *testing.T) {
	const actualTKRow = `{"repo":"p","slug":"disk-trace","status":"готово","prio":"HIGH","title":"Ревью","path":"docs/tasks/20261206-0020-HIGH-disk-trace.md","back":"aguard-master","checker":"agent-aa7b39df","checker_session":"aguard-master"}`
	for _, tc := range []struct {
		name           string
		checker        string
		checkerSession string
		want           string
	}{
		{name: "закрыл заказчик", checker: "agent-aa7b39df", checkerSession: "aguard-master", want: "aguard-master"},
		{name: "закрыла другая сессия", checker: "agent-aa7b39df", checkerSession: "other-session", want: "other-session"},
		{name: "закрыл заказчик без by", checker: "aguard-master", want: "aguard-master"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var row queueTicketJSON
			data := []byte(actualTKRow)
			var fields map[string]any
			if err := json.Unmarshal(data, &fields); err != nil {
				t.Fatal(err)
			}
			fields["checker"] = tc.checker
			fields["checker_session"] = tc.checkerSession
			data, err := json.Marshal(fields)
			if err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(data, &row); err != nil {
				t.Fatal(err)
			}

			root := filepath.Join(t.TempDir(), "git", "p")
			cfg := &config.Config{Lead: "aguard-master"}
			ticket, ok := (&app{}).queueTicketFromJSON(cfg, root, true, &row, nil)
			if !ok {
				t.Fatal("queueTicketFromJSON отклонил строку tk")
			}
			if ticket.ClosedBy != tc.want {
				t.Fatalf("ClosedBy = %q, want %q", ticket.ClosedBy, tc.want)
			}
			if ticket.Back != "aguard-master" {
				t.Fatalf("Back = %q", ticket.Back)
			}
		})
	}
}
