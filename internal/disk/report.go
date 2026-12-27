package disk

import (
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/aiseeq/aguard/internal/policy"
	"github.com/aiseeq/akit/v2/secretmask"
)

// FormatBytes formats a disk entry size and marks FIEMAP lengths reported before compression.
func FormatBytes(bytes, encodedBytes int64) string {
	size := policy.HumanBytes(bytes)
	if encodedBytes > 0 {
		return size + " (без учёта сжатия)"
	}
	return size
}

// Line — строка сигнала: что хозяин получил бы. home сворачивается в ~.
func (r *Record) Line(home string) string {
	at := r.At.Local().Format("02.01 15:04")
	to := r.Owner + " (" + r.Why + ")"
	if r.Admin != "" && r.Admin != r.Owner {
		to += " через " + r.Admin
	}
	return fmt.Sprintf("%s %-5s %s → %s; свободно %s", at, r.Kind, r.What(home), to, policy.HumanBytes(r.Free))
}

// What — находка словами, без времени и адресата: строка журнала, письма и тикета.
func (r *Record) What(home string) string {
	path := short(r.Path, home)
	switch r.Kind {
	case KindGrew:
		return fmt.Sprintf("%s выросла на %s с %s, теперь %s", path, FormatBytes(r.Delta, r.EncodedBytes),
			r.Since.Local().Format("02.01 15:04"), FormatBytes(r.Bytes, r.EncodedBytes))
	case KindStale:
		return fmt.Sprintf("%s (%s) не менялась с %s — остаток временного?", path, FormatBytes(r.Bytes, r.EncodedBytes),
			r.Since.Local().Format("02.01 15:04"))
	case KindFast:
		if path == "" {
			where := ""
			if r.Disk != "" { // в старых строках журнала диска нет
				where = " на " + r.Disk
			}
			return fmt.Sprintf("свободное место%s убыло на %s с %s, ни одна запись так не выросла", where, policy.HumanBytes(r.Delta),
				r.Since.Local().Format("15:04"))
		}
		return fmt.Sprintf("%s выросла на %s с %s — место тает быстро", path, FormatBytes(r.Delta, r.EncodedBytes),
			r.Since.Local().Format("15:04"))
	case KindTrace, KindTraceGone:
		return traceLine(r, path)
	case KindForecast:
		if r.Disk != "" {
			return r.Disk + ": " + r.Text
		}
		return r.Text
	case KindFinding:
		return r.Text
	}
	return r.Kind + " " + path
}

// traceLine — след: род, путь, размер, кто оставил, срок уборки.
func traceLine(r *Record, path string) string {
	t := r.Trace
	if t == nil {
		return path
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s: %s, %s", t.Kind, path, FormatBytes(t.Bytes, t.EncodedBytes))
	if t.Copies > 0 {
		fmt.Fprintf(&b, " (копии транскриптов %s)", policy.HumanBytes(t.Copies))
	}
	if t.Producer != "" {
		fmt.Fprintf(&b, ", оставил %s", t.Producer)
	}
	if t.Branch != "" && t.Branch != t.Producer {
		fmt.Fprintf(&b, ", ветка %s", t.Branch)
	}
	if t.Command != "" {
		command := secretmask.MaskCommand(t.Command) // строка уходит в тикет и заметку
		fmt.Fprintf(&b, " (%s)", command)
	}
	if !t.Born.IsZero() {
		fmt.Fprintf(&b, ", с %s", t.Born.Local().Format("02.01 15:04"))
		if r.Kind == KindTraceGone {
			fmt.Fprintf(&b, ", прожил %s", r.At.Sub(t.Born).Round(time.Minute))
		}
	}
	if t.Note != "" {
		fmt.Fprintf(&b, "; %s", t.Note)
	}
	if t.Outlived {
		fmt.Fprintf(&b, "; старше срока уборки «%s»", t.Cleanup)
	}
	return b.String()
}

// Print — журнал строками; bad — битые строки журнала.
func Print(w io.Writer, recs []Record, bad int) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return fmt.Errorf("домашняя папка: %w", err)
	}
	var b strings.Builder
	for i := range recs {
		b.WriteString(recs[i].Line(home))
		b.WriteByte('\n')
	}
	if len(recs) == 0 {
		b.WriteString("сигналов нет\n")
	}
	if bad > 0 {
		fmt.Fprintf(&b, "битых строк журнала: %d\n", bad)
	}
	if _, err := io.WriteString(w, b.String()); err != nil {
		return fmt.Errorf("вывод: %w", err)
	}
	return nil
}
