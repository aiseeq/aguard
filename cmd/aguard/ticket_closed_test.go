package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// Граница разбора — последняя закрывающая запись всех разделов «## Журнал»: не блок кода, не чужой раздел, не запись с
// невозможной датой. Текст — до её строки.
func TestTicketClosedAt(t *testing.T) {
	const (
		fence = "```"
		first = "# т\n\n## Журнал\n- 2026-11-01 09:00 открыт — a\n"
		done  = "- 2026-11-01 10:00 готово — a — x\n"
	)
	at := func(day int) time.Time { return time.Date(2026, 11, day, 10, 0, 0, 0, time.Local) }
	quote := first + "- 2026-11-01 11:00 note — a — цитата:\n      ## Приёмка\n"
	second := first + done + "\n## Заметки\nтекст\n\n## Журнал\n"
	for name, tc := range map[string]struct {
		body, text string
		closed     time.Time
	}{
		"заметка после":    {first + done + "- 2026-11-02 10:00 note — a — позже\n", first, at(1)},
		"отклонён":         {first + done + "- 2026-11-05 10:00 отклонён — a — y\n", first + done, at(5)},
		"второй журнал":    {second + "- 2026-11-02 10:00 готово — a — y\n", second, at(2)},
		"блок кода":        {first + done + "\n## Заметки\n" + fence + "\n## Журнал\n- 2026-11-03 10:00 готово — a — пример\n" + fence + "\n", first, at(1)},
		"чужой раздел":     {first + done + "\n## Заметки\n- 2026-11-03 10:00 готово — a — чужое\n", first, at(1)},
		"цитата заголовка": {quote + "- 2026-11-04 10:00 готово — a — x\n", quote, at(4)},
		"невозможная дата": {first + done + "- 2026-11-31 10:00 готово — a — y\n", first, at(1)},
		"нет записи":       {first, "", time.Time{}},
	} {
		path := filepath.Join(t.TempDir(), "x.md")
		if err := os.WriteFile(path, []byte(tc.body), 0o644); err != nil {
			t.Fatal(err)
		}
		closed, text, ok, err := ticketClosedAt(path)
		if err != nil || ok != !tc.closed.IsZero() || !closed.Equal(tc.closed) || text != tc.text {
			t.Errorf("%s: %s %v %v, текст %q", name, closed, ok, err, text)
		}
	}
	if _, _, ok, err := ticketClosedAt(filepath.Join(t.TempDir(), "нет.md")); ok || err != nil {
		t.Errorf("файла нет: %v %v", ok, err)
	}
}
