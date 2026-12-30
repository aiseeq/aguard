package said

import (
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/aiseeq/aguard/internal/daily"
)

const (
	keptCallDays = 3                // сколько последних дней с вызовами помнит состояние
	callDaysSeed = 72 * time.Hour   // за сколько брать их из журнала, пока отметок нет
	passFresh    = 10 * time.Minute // проход старше ничего не говорит о том, звали ли модель с тех пор
)

// Called запоминает дни, за которые в журнале есть вызовы. Отметок ещё нет — берёт их из самого журнала.
func (st *State) Called(store daily.Store[Record], recs []Record, now time.Time) error {
	empty := len(st.CallDays) == 0
	for i := range recs {
		st.calledOn(recs[i].At) // до журнала: сбой его чтения не должен терять новые вызовы
	}
	if !empty {
		return nil
	}
	if _, err := store.Read(now.Add(-callDaysSeed), func(r *Record) { st.calledOn(r.At) }); err != nil {
		return fmt.Errorf("дни вызовов said: %w", err)
	}
	return nil
}

func (st *State) calledOn(at time.Time) {
	day := at.Local().Format(time.DateOnly)
	if slices.Contains(st.CallDays, day) {
		return
	}
	st.CallDays = append(st.CallDays, day)
	slices.Sort(st.CallDays)
	st.CallDays = st.CallDays[max(0, len(st.CallDays)-keptCallDays):]
}

// NoCalls — за день day (до now) модель не звали, поэтому дневного файла журнала нет. Ошибка — почему это не доказано.
func (st *State) NoCalls(day, now time.Time) error {
	y, m, d := day.Local().Date()
	end := time.Date(y, m, d+1, 0, 0, 0, 0, time.Local)
	switch {
	case st.Pass.IsZero() || now.Sub(st.Pass) > passFresh:
		return fmt.Errorf("said не работает: последний проход %s", st.Pass.Local().Format(time.DateTime))
	case !now.Before(end) && st.Pass.Before(end):
		return fmt.Errorf("после конца дня %s прохода said ещё не было", day.Local().Format(time.DateOnly))
	case len(st.CallDays) == 0:
		return errors.New("дни вызовов said неизвестны")
	case slices.Contains(st.CallDays, day.Local().Format(time.DateOnly)):
		return fmt.Errorf("журнал said за %s пропал: вызовы в этот день были", day.Local().Format(time.DateOnly))
	}
	return nil
}
