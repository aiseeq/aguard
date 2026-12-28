package liveness

import (
	"encoding/json"
	"testing"
	"time"
)

func TestCheck(t *testing.T) {
	now := time.Date(2026, 11, 22, 12, 0, 0, 0, time.UTC)
	oldPIDAlive := PIDAlive
	PIDAlive = func(pid int) bool { return pid == 123 }
	t.Cleanup(func() { PIDAlive = oldPIDAlive })
	state := State{Heartbeat: now.Add(-time.Minute), LastRowAt: now.Add(-time.Hour), LagBytes: 0, PID: 123}
	encoded := func(s State) []byte { b, _ := json.Marshal(s); return b }
	tests := []struct {
		name  string
		state State
		raw   []byte
		want  string // причина; пусто — всё в порядке
	}{
		{"fresh and idle", state, nil, ""},
		{"old heartbeat", State{Heartbeat: now.Add(-11 * time.Minute), PID: 123}, nil, "heartbeat старше max_age"},
		{"after boot: old heartbeat, dead pid", State{Heartbeat: now.Add(-time.Hour), PID: 456}, nil, "процесс pid 456 отсутствует"},
		{"old row with lag", State{Heartbeat: now, LastRowAt: now.Add(-11 * time.Minute), LagBytes: 1, PID: 123}, nil, "есть lag, last_row_at старше max_age"},
		{"idle despite old row", state, nil, ""},
		{"dead pid", State{Heartbeat: now, PID: 456}, nil, "процесс pid 456 отсутствует"},
		{"broken JSON", State{}, []byte("{"), "битый JSON состояния: unexpected end of JSON input"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			raw := tt.raw
			if raw == nil {
				raw = encoded(tt.state)
			}
			stuck, reason := Check(raw, now, 10*time.Minute)
			if stuck != (tt.want != "") || reason != tt.want {
				t.Fatalf("Check() = %t, %q, want %q", stuck, reason, tt.want)
			}
		})
	}
}
