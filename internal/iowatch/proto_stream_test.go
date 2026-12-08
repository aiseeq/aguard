package iowatch

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
	"time"
)

// Ответ пишется по элементу списков, а не одним буфером (rss-growth-1118: ответы series и cases — ступени пика 32 и
// 99 МБ), и байт в байт совпадает с json.Marshal(Answer): клиенты читают тот же JSON.
func TestAnswerStreamMatchesMarshal(t *testing.T) {
	at := time.Date(2026, 11, 27, 6, 27, 0, 0, time.UTC)
	cover := &CoverRecord{}
	many := []Case{{BootID: "freeze <&>", Start: at, End: at.Add(time.Second)}, {BootID: "stall", Start: at}, {}}
	mem := int64(3 << 10)
	rows := []MachineSecondFileRow{{GraftSliceMem: &mem}, {}}
	profiles := []Profile{{Name: "a<b>", Path: "/x", Start: at}, {}}
	for _, tc := range []struct {
		name string
		a    Answer
	}{
		{"ошибка", Answer{V: ProtoVersion, Error: "нет & <службы>"}},
		{"now", Answer{V: ProtoVersion, Now: &Now{At: at, NProc: 16}}},
		{"cases пусто без учёта", Answer{V: ProtoVersion}},
		{"cases пустой срез с учётом", Answer{V: ProtoVersion, Cases: []Case{}, Coverage: cover}},
		{"cases один", Answer{V: ProtoVersion, Cases: many[:1], Coverage: cover}},
		{"cases много, html-символы", Answer{V: ProtoVersion, Cases: many, Coverage: cover}},
		{"cases без учёта", Answer{V: ProtoVersion, Cases: many}},
		{"series", Answer{V: ProtoVersion, Series: rows}},
		{"profiles", Answer{V: ProtoVersion, Profiles: profiles}},
		{"series source", Answer{V: ProtoVersion, SeriesSource: []secondRow{{at: at.Unix(), readB: 4}, {at: at.Add(time.Second).Unix(), writeB: 9}}}},
		{"все списки сразу", Answer{V: ProtoVersion, Error: "e", Now: &Now{At: at}, Series: rows, Profiles: profiles, Cases: many, Coverage: cover}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wantAnswer := tc.a
			if len(tc.a.SeriesSource) != 0 {
				wantAnswer.Series = tc.a.SeriesSource.FileRows()
				wantAnswer.SeriesSource = nil
			}
			want, err := json.Marshal(wantAnswer)
			if err != nil {
				t.Fatal(err)
			}
			var got bytes.Buffer
			if err := tc.a.StreamJSON(&got); err != nil {
				t.Fatal(err)
			}
			if got.String() != string(want) {
				t.Fatalf("поток\n%s\nMarshal\n%s", got.String(), want)
			}
		})
	}
}

func BenchmarkAnswerSeriesMaterializedVsStream(b *testing.B) {
	rows := make(SeriesRows, 93600)
	for i := range rows {
		rows[i] = secondRow{at: int64(i + 1), readB: int64(i * 1024), dirtyKiB: int32(i % 100)}
	}
	b.Run("materialized", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			a := Answer{V: ProtoVersion, Series: rows.FileRows()}
			if _, err := json.Marshal(a); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("stream", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			if err := (Answer{V: ProtoVersion, SeriesSource: rows}).StreamJSON(io.Discard); err != nil {
				b.Fatal(err)
			}
		}
	})
}

func BenchmarkAnswerProfilesMaterializedVsStream(b *testing.B) {
	profiles := make([]Profile, 30000)
	for i := range profiles {
		profiles[i] = Profile{Name: strings.Repeat("p", 64), Path: "/system.slice/example.service", Kind: "graft:gate", End: time.Unix(int64(i+1), 0)}
	}
	since := time.Unix(15000, 0)
	b.Run("materialized", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			a := Answer{V: ProtoVersion, Profiles: FilterProfiles(profiles, "graft:gate", since)}
			if _, err := json.Marshal(a); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("stream", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			if err := (Answer{V: ProtoVersion, Profiles: FilterProfiles(profiles, "graft:gate", since)}).StreamJSON(io.Discard); err != nil {
				b.Fatal(err)
			}
		}
	})
}

// Большой ответ не собирается целиком: самая большая одна запись — меньше десятой части ответа
// (json.Marshal всего ответа — одна запись размером с ответ). Ряд и сводки — оба большие списки демона.
func TestAnswerStreamMemory(t *testing.T) {
	cases := make([]Case, 20000)
	for i := range cases {
		cases[i] = Case{BootID: strings.Repeat("k", 200), Start: time.Unix(int64(i), 0).UTC()}
	}
	rows := make([]MachineSecondFileRow, 20000)
	seriesSource := make(SeriesRows, 20000)
	for name, a := range map[string]Answer{
		"cases":         {V: ProtoVersion, Cases: cases, Coverage: &CoverRecord{}},
		"series":        {V: ProtoVersion, Series: rows},
		"series source": {V: ProtoVersion, SeriesSource: seriesSource},
	} {
		var w maxWriter
		if err := a.StreamJSON(&w); err != nil {
			t.Fatal(err)
		}
		if w.max*10 > w.total {
			t.Fatalf("%s: ответ %d Б, самая большая запись %d Б", name, w.total, w.max)
		}
	}
}

type maxWriter struct{ total, max int }

func (w *maxWriter) Write(b []byte) (int, error) {
	w.total += len(b)
	w.max = max(w.max, len(b))
	return len(b), nil
}

// failWriter отказывает с записи номер failAt и считает попытки после отказа.
type failWriter struct{ calls, failAt, after int }

func (w *failWriter) Write(b []byte) (int, error) {
	w.calls++
	if w.calls > w.failAt {
		w.after++
	}
	if w.calls >= w.failAt {
		return 0, errors.New("сокет закрыт")
	}
	return len(b), nil
}

// Отказ записи на любом шаге — ошибка с причиной, и после отказа в сокет больше ничего не пишется.
func TestAnswerStreamWriteError(t *testing.T) {
	cases := make([]Case, 3)
	for failAt := 1; failAt <= 11; failAt++ {
		w := &failWriter{failAt: failAt}
		err := Answer{V: ProtoVersion, Cases: cases, Coverage: &CoverRecord{}}.StreamJSON(w)
		if err == nil || !strings.Contains(err.Error(), "сокет закрыт") {
			t.Fatalf("отказ на записи %d: %v", failAt, err)
		}
		if w.after != 0 {
			t.Fatalf("отказ на записи %d: после отказа ещё %d записей", failAt, w.after)
		}
	}
}
