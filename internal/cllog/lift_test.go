package cllog

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLogResetsAfterAppendError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "restart.log")
	if err := os.WriteFile(path, []byte(strings.Repeat("x", 1024*1024+1)), 0o600); err != nil {
		t.Fatal(err)
	}
	var l Log
	if _, err := l.Lifts(path, time.Time{}); err == nil {
		t.Fatal("строка длиннее 1 МБ прочитана")
	}
	if _, bad, err := l.state.Snapshot(); l.offset != 0 || bad != 0 || err != nil {
		t.Fatalf("после сбоя: offset=%d bad=%d err=%v", l.offset, bad, err)
	}
}

func TestLiftsIncludesCompactAndReset(t *testing.T) {
	path := filepath.Join(t.TempDir(), "restart.log")
	at := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	text := Line(at, "compact-master pid=12 act: "+Compact(90000, "session-compact")+NoReset([]string{"рабочее дерево: 2 изменений"})) +
		Line(at.Add(time.Second), "reset-master pid=13 act: "+Reset(80000, "session-old")) +
		Line(at.Add(2*time.Second), "reset-master pid=13 2.1.4→2.1.4 act: готов")
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	lifts, err := new(Log).Lifts(path, at)
	if err != nil || len(lifts) != 2 {
		t.Fatalf("перезапуски: %+v, %v", lifts, err)
	}
	if lifts[0].Name != "compact-master" || lifts[0].Session != "session-compact" || !lifts[0].Up.IsZero() || lifts[1].Name != "reset-master" || lifts[1].Up.IsZero() {
		t.Fatalf("результаты сжатия и сброса: %+v", lifts)
	}
}

// Перезапуски видны по мере дописывания; окна и подъём относятся к своему перезапуску; чужая версия — не подъём.
func TestLogLifts(t *testing.T) {
	path := filepath.Join(t.TempDir(), "restart.log")
	at := time.Date(2026, 12, 16, 19, 0, 0, 0, time.UTC)
	var l Log
	if lifts, err := l.Lifts(path, time.Time{}); err != nil || len(lifts) != 0 {
		t.Fatalf("журнала нет: %+v, %v", lifts, err)
	}
	var text strings.Builder
	add := func(lines ...string) []Lift {
		t.Helper()
		for _, s := range lines {
			at = at.Add(time.Second)
			text.WriteString(Line(at, s))
		}
		if err := os.WriteFile(path, []byte(text.String()), 0o600); err != nil {
			t.Fatal(err)
		}
		lifts, err := l.Lifts(path, time.Time{})
		if err != nil {
			t.Fatal(err)
		}
		return lifts
	}
	lifts := add("a pid=1: окно доверия к /old: x", "a pid=1: "+Restart("s1", "2.2"), "a pid=1 2.1→2.2 act: x")
	if len(lifts) != 1 || lifts[0].Session != "s1" || lifts[0].Version != "2.2" || lifts[0].Left() != "" || !lifts[0].Up.IsZero() {
		t.Fatalf("начало: %+v", lifts)
	}
	early := lifts[0]
	lifts = add("a pid=2: "+TrustForeignDir("/x"), "b pid=2 2.2→2.2 act: x")
	if lifts[0].Left() != TrustForeignDir("/x") || !lifts[0].Up.IsZero() || early.Left() != "" {
		t.Fatalf("окно: %+v, отданное раньше: %+v", lifts, early)
	}
	lifts = add("a pid=3 2.2→2.2 act: x", "a pid=2: "+TrustForeignDir("/y"))
	if lifts[0].Up.IsZero() || len(lifts[0].left) != 1 {
		t.Fatalf("подъём: %+v", lifts)
	}
	if lifts, err := l.Lifts(path, at); err != nil || len(lifts) != 0 {
		t.Fatalf("старые перезапуски отданы: %+v, %v", lifts, err)
	}
}

// Первый заход берёт хвост журнала с целой строки: старое начало не читается, а дописанное потом видно всё.
func TestLogReadsTailAtFirstLoad(t *testing.T) {
	path := filepath.Join(t.TempDir(), "restart.log")
	at := time.Date(2026, 12, 21, 9, 0, 0, 0, time.UTC)
	text := Line(at, "a pid=1: "+Restart("old", "2.1")) + strings.Repeat(Line(at, strings.Repeat("x", 100_000)), 90) +
		Line(at.Add(time.Hour), "a pid=1: "+Restart("new", "2.2"))
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	var l Log
	lifts, err := l.Lifts(path, time.Time{})
	if err != nil || len(lifts) != 1 || lifts[0].Session != "new" {
		t.Fatalf("первый заход: %+v, %v", lifts, err)
	}
	if _, bad, err := l.state.Snapshot(); bad != 0 || err != nil {
		t.Fatalf("обрезок строки учтён как битая: %d, %v", bad, err)
	}
	text += Line(at.Add(2*time.Hour), "b pid=2: "+Restart("next", "2.2"))
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	if lifts, err = l.Lifts(path, time.Time{}); err != nil || len(lifts) != 2 || lifts[1].Session != "next" {
		t.Fatalf("дописанное: %+v, %v", lifts, err)
	}
}
