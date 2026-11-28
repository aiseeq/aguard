package record

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// ReadStateUpdated берёт время из заголовка снимка, не разбирая записи: битое тело после updated не мешает;
// updated не первым ключом — тоже находится; нет файла и null — нулевое время; битое начало — ошибка.
func TestReadStateUpdated(t *testing.T) {
	at := time.Date(2026, 11, 28, 12, 19, 18, 551122714, time.FixedZone("CET", 3600))
	dir := t.TempDir()
	cases := []struct {
		name, body string
		want       time.Time
		fail       bool
	}{
		{"заголовок, тело битое", `{"updated":"2026-11-28T12:19:18.551122714+01:00","entries":[{"path":`, at, false},
		{"updated не первым", `{"roots":["/tmp"],"entries":[{"path":"/tmp/a"}],"updated":"2026-11-28T12:19:18.551122714+01:00"}`, at, false},
		{"без updated", `{"roots":[]}`, time.Time{}, false},
		{"null", `null`, time.Time{}, false},
		{"не объект", `[1]`, time.Time{}, true},
		{"битое начало", `{"updated":`, time.Time{}, true},
		{"updated не время", `{"updated":5}`, time.Time{}, true},
	}
	for i, tc := range cases {
		path := filepath.Join(dir, string(rune('a'+i)))
		if err := os.WriteFile(path, []byte(tc.body), 0o600); err != nil {
			t.Fatal(err)
		}
		got, err := ReadStateUpdated(path)
		if (err != nil) != tc.fail || !got.Equal(tc.want) {
			t.Fatalf("%s: %v, %v", tc.name, got, err)
		}
	}
	if got, err := ReadStateUpdated(filepath.Join(dir, "нет")); err != nil || !got.IsZero() {
		t.Fatalf("нет файла: %v, %v", got, err)
	}
}
