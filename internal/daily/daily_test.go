package daily

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

type rec struct {
	At time.Time `json:"at"`
	N  int       `json:"n"`
}

func TestAppendByDay(t *testing.T) {
	st := Store[rec]{Dir: t.TempDir(), What: "записи", At: func(r *rec) time.Time { return r.At }}
	day1 := time.Date(2026, 10, 24, 23, 0, 0, 0, time.Local)
	day2 := day1.Add(2 * time.Hour)
	// задним числом: одна пачка с записями двух дней
	if err := st.Append([]rec{{At: day2, N: 2}, {At: day1, N: 1}}); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"2026-10-24.jsonl", "2026-10-25.jsonl"} {
		if _, err := os.Stat(filepath.Join(st.Dir, name)); err != nil {
			t.Errorf("нет файла дня: %v", err)
		}
	}
	if err := st.Rotate(day2, 30*24*time.Hour); err != nil {
		t.Fatal(err)
	}
	var got []int
	bad, err := st.Read(day1, func(r *rec) { got = append(got, r.N) })
	if err != nil || bad != 0 || !slices.Equal(got, []int{1, 2}) {
		t.Errorf("чтение: %v, битых %d, %v", got, bad, err)
	}
}

func TestDayOf(t *testing.T) {
	for name, want := range map[string]bool{
		"2026-10-25.jsonl": true, "2026-10-25.jsonl.gz": true,
		"2026-1-25.jsonl": false, "2026x10-25.jsonl": false, "state.json": false,
	} {
		if _, _, ok := dayOf(name); ok != want {
			t.Errorf("dayOf(%q) = %v", name, ok)
		}
	}
}

// TestAppendToCompressedDay — запись задним числом в уже сжатый день не теряет прежние записи, а сам день заменяется целым
// файлом: дописанный на месте при нехватке места остался бы оборванным.
func TestAppendToCompressedDay(t *testing.T) {
	st := Store[rec]{Dir: t.TempDir(), What: "записи", At: func(r *rec) time.Time { return r.At }}
	day1 := time.Date(2026, 10, 24, 12, 0, 0, 0, time.Local)
	now := day1.Add(30 * time.Hour)
	gz, before := filepath.Join(st.Dir, day1.Format(dayForm)+".jsonl.gz"), filepath.Join(t.TempDir(), "before.gz")
	var packed []byte
	for _, n := range []int{1, 2} {
		if err := st.Append([]rec{{At: day1, N: n}}); err != nil {
			t.Fatal(err)
		}
		if err := st.Rotate(now, 30*24*time.Hour); err != nil {
			t.Fatal(err)
		}
		if n == 1 {
			var err error
			if packed, err = os.ReadFile(gz); err != nil {
				t.Fatal(err)
			}
			if err := os.Link(gz, before); err != nil {
				t.Fatal(err)
			}
		}
	}
	var got []int
	if after, err := os.ReadFile(before); err != nil || !bytes.Equal(after, packed) {
		t.Errorf("сжатый день дописан на месте: было %d байт, стало %d, %v", len(packed), len(after), err)
	}
	if info, err := os.Stat(gz); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("права сжатого дня: %v, %v", info, err)
	}
	if _, err := st.Read(day1.Add(-time.Hour), func(r *rec) { got = append(got, r.N) }); err != nil || !slices.Equal(got, []int{1, 2}) {
		t.Errorf("после двух сжатий: %v, %v", got, err)
	}
	if entries, err := os.ReadDir(st.Dir); err != nil || len(entries) != 1 {
		t.Errorf("в папке, кроме сжатого дня, остались файлы: %v, %v", entries, err)
	}
}

func TestPruneKeepsRecentAndForeign(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"2026-10-10.md", "2026-10-12.md", "2026-10-10.txt", "notes.md"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := Prune(dir, ".md", time.Date(2026, 12, 10, 12, 0, 0, 0, time.Local), 60*24*time.Hour); err != nil {
		t.Fatal(err)
	}
	left, err := filepath.Glob(filepath.Join(dir, "*"))
	if err != nil {
		t.Fatal(err)
	}
	for i := range left {
		left[i] = filepath.Base(left[i])
	}
	if want := []string{"2026-10-10.txt", "2026-10-12.md", "notes.md"}; !slices.Equal(left, want) {
		t.Fatalf("осталось %v, нужно %v", left, want)
	}
}
