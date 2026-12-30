package said

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func TestCallDays(t *testing.T) {
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.Local)
	rec := func(daysAgo int) Record { return Record{At: now.AddDate(0, 0, -daysAgo)} }
	store := NewStore(t.TempDir())
	if err := store.Append([]Record{rec(1), rec(2), rec(2)}); err != nil {
		t.Fatal(err)
	}
	st := &State{}
	if err := st.Called(store, nil, now); err != nil || !slices.Equal(st.CallDays, []string{"2026-12-28", "2026-12-29"}) {
		t.Fatal("дни из журнала", st.CallDays, err)
	}
	if err := st.Called(store, []Record{rec(0), rec(0), rec(-1)}, now); err != nil ||
		!slices.Equal(st.CallDays, []string{"2026-12-29", "2026-12-30", "2026-12-31"}) {
		t.Fatal("новые вызовы", st.CallDays, err)
	}
}

// Журнал не прочитался — вызовы этого прохода всё равно учтены.
func TestCallDaysUnreadableJournal(t *testing.T) {
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.Local)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "2026-12-29.jsonl.gz"), []byte("не gzip"), 0o600); err != nil {
		t.Fatal(err)
	}
	st := &State{}
	if err := st.Called(NewStore(dir), []Record{{At: now}}, now); err == nil || !slices.Equal(st.CallDays, []string{"2026-12-30"}) {
		t.Fatal(st.CallDays, err)
	}
}

func TestNoCalls(t *testing.T) {
	night := time.Date(2026, 12, 30, 0, 30, 0, 0, time.Local)
	yesterday := night.Add(-2 * time.Hour)
	for name, tc := range map[string]struct {
		pass time.Time
		days []string
		day  time.Time
		want bool
	}{
		"сегодня вызовов не было":      {night.Add(-time.Minute), []string{"2026-12-29"}, night, true},
		"вчера вызовов не было":        {night.Add(-time.Minute), []string{"2026-12-28"}, yesterday, true},
		"вчерашний журнал пропал":      {night.Add(-time.Minute), []string{"2026-12-29", "2026-12-30"}, yesterday, false},
		"сегодняшний журнал пропал":    {night.Add(-time.Minute), []string{"2026-12-30"}, night, false},
		"проход стоит":                 {night.Add(-11 * time.Minute), []string{"2026-12-28"}, night, false},
		"прохода не было":              {time.Time{}, []string{"2026-12-28"}, night, false},
		"дни вызовов ещё не известны":  {night.Add(-time.Minute), nil, night, false},
		"вчера, проход до конца суток": {night.Add(-31 * time.Minute), []string{"2026-12-28"}, yesterday, false},
	} {
		t.Run(name, func(t *testing.T) {
			if err := (&State{Pass: tc.pass, CallDays: tc.days}).NoCalls(tc.day, night); (err == nil) != tc.want {
				t.Fatal(err)
			}
		})
	}
	early := time.Date(2026, 12, 30, 0, 3, 0, 0, time.Local) // проход свежий, но сделан до полуночи
	if (&State{Pass: early.Add(-4 * time.Minute), CallDays: []string{"2026-12-28"}}).NoCalls(early.Add(-time.Hour), early) == nil {
		t.Fatal("вчерашний день закрыт проходом, который был до его конца")
	}
}
