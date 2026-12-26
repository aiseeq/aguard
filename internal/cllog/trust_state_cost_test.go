package cllog

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// Цена строки не растёт с числом ждущих окон: имена из строки считаются один раз.
// 04.12 демон после перезапуска дочитывал restart.log (14,8 МБ) больше минуты CPU.
func TestTrustStateLineCostDoesNotGrowWithPendingWindows(t *testing.T) {
	var b strings.Builder
	for i := range 400 {
		fmt.Fprintf(&b, "2026-10-28T10:04:35+01:00 s%d: подтвердил доверие к /home/alice: Claude Code не сохраняет доверие к домашней папке\n", i)
	}
	var s TrustState
	if err := s.Append([]byte(b.String())); err != nil {
		t.Fatal(err)
	}
	if len(s.pending) != 400 {
		t.Fatalf("ждущих окон %d, ждали 400", len(s.pending))
	}
	line := []byte("2026-10-28T10:05:00+01:00 other pid=1 2.1.1→2.1.1 act: ok\n")
	allocs := testing.AllocsPerRun(50, func() {
		if err := s.Append(line); err != nil {
			t.Fatal(err)
		}
	})
	if allocs > 40 {
		t.Fatalf("выделений на строку %.0f при 400 ждущих окнах, ждали ≤ 40", allocs)
	}
	if len(s.pending) != 400 {
		t.Fatalf("строка чужой сессии сняла окна: ждущих %d", len(s.pending))
	}
}

// Большой фрагмент разбирается за линейное время: остаток не сдвигается после каждой строки.
// Сравнивается время n и 4n строк (лучшее из трёх): линейный разбор даёт ~4×, сдвиг после строки — 42–44× (ревью 05.12).
func TestTrustStateLargeChunkIsLinear(t *testing.T) {
	parse := func(lines int) time.Duration {
		chunk := []byte(strings.Repeat("2026-10-28T10:04:35+01:00 x pid=1: строка\n", lines))
		best := time.Duration(1<<63 - 1)
		for range 3 {
			var s TrustState
			start := time.Now()
			if err := s.Append(chunk); err != nil {
				t.Fatal(err)
			}
			best = min(best, time.Since(start))
			if len(s.tail) != 0 {
				t.Fatalf("остаток %d байт, ждали 0", len(s.tail))
			}
		}
		return best
	}
	small, large := parse(10000), parse(40000)
	if ratio := float64(large) / float64(small); ratio > 16 {
		t.Fatalf("4× строк разобраны в %.1f раза дольше (%v против %v), ждали ≤ 16: разбор не линейный", ratio, large, small)
	}
}

// Ошибка длинной строки посреди фрагмента срезает уже разобранные строки:
// повторный Append без Reset не добавляет их событий второй раз.
func TestTrustStateLongLineErrorDoesNotReplayParsedLines(t *testing.T) {
	window := "2026-10-28T10:04:35+01:00 s1: подтвердил доверие к /home/alice: Claude Code не сохраняет доверие к домашней папке\n"
	long := "2026-10-28T10:04:36+01:00 " + strings.Repeat("x", 1024*1024+1) + "\n"
	var s TrustState
	if err := s.Append([]byte(window + long)); err == nil {
		t.Fatal("строка больше 1 МБ прошла без ошибки")
	}
	if err := s.Append([]byte(window)); err == nil {
		t.Fatal("длинная строка в остатке прошла без ошибки")
	}
	if len(s.events) != 1 {
		t.Fatalf("событий %d, ждали 1: разобранная строка добавлена повторно", len(s.events))
	}
}

// Остаток после большого фрагмента не держит ёмкость фрагмента: 13.12 журнал cl при старте
// (21 МБ) оставался в tail до конца работы демона, 20 МиБ живой кучи (rss-growth-1118).
func TestTrustStateTailDropsChunkCapacity(t *testing.T) {
	var b strings.Builder
	// Строки длинные: важен размер фрагмента, а не их число, и разбор стоит дешевле.
	line := "2026-10-28T10:05:00+01:00 other pid=1 2.1.1→2.1.1 act: ok" + strings.Repeat(" ", 4000) + "\n"
	for b.Len() < 4<<20 {
		b.WriteString(line)
	}
	for _, lead := range []string{"", "2026-10-28T10:05:00+01:00 other "} {
		var s TrustState
		if lead != "" {
			if err := s.Append([]byte(lead)); err != nil {
				t.Fatal(err)
			}
		}
		chunk := []byte("pid=1 act: ok\n" + b.String() + "2026-10-28T10:06:00+01:00 s1: подтвердил")
		if err := s.Append(chunk); err != nil {
			t.Fatal(err)
		}
		if cap(s.tail) > tailKeep {
			t.Fatalf("начало %q: ёмкость остатка %d после фрагмента %d, ждали ≤ %d", lead, cap(s.tail), len(chunk), tailKeep)
		}
		// Остаток — копия: вызывающий может переиспользовать свой буфер.
		clear(chunk)
		if got, want := string(s.tail), "2026-10-28T10:06:00+01:00 s1: подтвердил"; got != want {
			t.Fatalf("начало %q: остаток %q, ждали %q", lead, got, want)
		}
	}
}

// После ошибки длинной строки остаток тоже копия: буфер вызывающего не меняет tail.
func TestTrustStateLongLineTailIsCopy(t *testing.T) {
	var s TrustState
	long := strings.Repeat("a", 1024*1024+1)
	chunk := []byte("2026-10-28T10:05:00+01:00 other pid=1 act: ok\n" + long + "\n")
	if err := s.Append(chunk); err == nil {
		t.Fatal("строка длиннее 1 МБ принята")
	}
	for i := range chunk {
		chunk[i] = 'x'
	}
	if got, want := string(s.tail), long+"\n"; got != want {
		t.Fatalf("остаток после ошибки изменился вместе с буфером вызывающего: %d байт, начало %q", len(got), got[:min(len(got), 20)])
	}
}
