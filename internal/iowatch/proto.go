package iowatch

import (
	"encoding/json"
	"fmt"
	"io"
	"time"

	"github.com/aiseeq/aguard/internal/jsonstream"
)

// Протокол сокета моментального состояния диска (Config.Socket): строка JSON запроса → строка JSON
// ответа, одно соединение — один запрос. Описание для клиентов — docs/design.md, абзац `io`.

// ProtoVersion — версия протокола; запрос другой версии получает ответ с Error.
const ProtoVersion = 1

// Запросы.
const (
	QueryNow      = "now"      // моментальное состояние (Now); kind от старых клиентов не читается
	QuerySeries   = "series"   // посекундный ряд с since
	QueryProfiles = "profiles" // профили вида kind (пусто — все) с концом не раньше since
	QueryCases    = "cases"    // сводки случаев с концом не раньше since и учёт покрытия замера
)

// Request — запрос: `now`, `series`, `profiles` или `cases`; для последних трёх поддерживается `since` в RFC3339.
type Request struct {
	V     int    `json:"v"`
	Q     string `json:"q"`
	Since string `json:"since,omitempty"` // RFC3339; пусто — всё, что есть
	Kind  string `json:"kind,omitempty"`
}

// Answer — ответ: версия, Error или данные запроса. Поля Now — в корне ответа; нет поля series, profiles или
// cases — пусто.
type Answer struct {
	V     int    `json:"v"`
	Error string `json:"error,omitempty"`
	*Now
	Series   []MachineSecondFileRow `json:"series,omitempty"`
	Profiles []Profile              `json:"profiles,omitempty"`
	Cases    []Case                 `json:"cases,omitempty"`
	// Coverage — учёт покрытия замера на момент ответа cases (всегда в ответе cases; нет — служба старее учёта).
	Coverage       *CoverRecord  `json:"coverage,omitempty"`
	SeriesSource   SeriesRows    `json:"-"`
	CasesSource    HistorySource `json:"-"`
	ProfilesSource HistorySource `json:"-"`
}

// CheckRequest — версия и вид запроса; since — разобранное время (ноль — не задано).
func CheckRequest(req Request) (since time.Time, err error) {
	if req.V != ProtoVersion {
		return since, fmt.Errorf("версия протокола %d, служба знает %d", req.V, ProtoVersion)
	}
	switch req.Q {
	case QueryNow, QuerySeries, QueryProfiles, QueryCases:
	default:
		return since, fmt.Errorf("неизвестный запрос %q: now, series, profiles или cases", req.Q)
	}
	if req.Since != "" {
		if since, err = time.Parse(time.RFC3339, req.Since); err != nil {
			return since, fmt.Errorf("since %q: нужно RFC3339", req.Since)
		}
	}
	return since, nil
}

// StreamJSON пишет ответ в w без перевода строки (linesock зовёт его вместо json.Marshal): списки series, profiles
// и cases — по элементу. Ряд и сводки за неделю — десятки МБ JSON, а json.Marshal всего ответа собирал их одним
// буфером — ступени пика памяти демона 32 и 99 МБ (rss-growth-1118). Байты те же, что у json.Marshal(a):
// голова — поля до списков, затем списки и coverage в порядке полей Answer.
func (a Answer) StreamJSON(w io.Writer) error {
	series, profiles, cases, coverage := a.Series, a.Profiles, a.Cases, a.Coverage
	seriesSource := a.SeriesSource
	a.Series, a.Profiles, a.Cases, a.Coverage = nil, nil, nil, nil
	a.SeriesSource = nil
	head, err := json.Marshal(a)
	if err != nil {
		return fmt.Errorf("голова ответа: %w", err)
	}
	sw := jsonstream.New(w)
	sw.Raw(head[:len(head)-1]) // без «}»: в голове всегда есть v
	if err := streamList(sw, "series", series); err != nil {
		return err
	}
	if len(seriesSource) != 0 {
		sw.Raw([]byte(`,"series":[`))
		for i := range seriesSource {
			if i != 0 {
				sw.Raw([]byte(","))
			}
			row := MachineSecondFileRowOf(seriesSource[i].second())
			if err := sw.Value(&row); err != nil {
				return fmt.Errorf("series, строка %d: %w", i, err)
			}
		}
		sw.Raw([]byte("]"))
	}
	if err := streamList(sw, "profiles", profiles); err != nil {
		return err
	}
	if err := streamList(sw, "cases", cases); err != nil {
		return err
	}
	if err := streamHistory(sw, "profiles", a.ProfilesSource); err != nil {
		return err
	}
	if err := streamHistory(sw, "cases", a.CasesSource); err != nil {
		return err
	}
	if coverage != nil && sw.Err() == nil {
		b, err := json.Marshal(coverage)
		if err != nil {
			return fmt.Errorf("учёт покрытия: %w", err)
		}
		sw.Raw([]byte(`,"coverage":`))
		sw.Raw(b)
	}
	sw.Raw([]byte("}"))
	if err := sw.Err(); err != nil {
		return fmt.Errorf("запись ответа: %w", err)
	}
	return nil
}

// streamList пишет непустой список ,"key":[…] по элементу — как поле с omitempty.
func streamList[T any](sw *jsonstream.Writer, key string, list []T) error {
	if len(list) == 0 {
		return nil
	}
	sw.Raw([]byte(`,"` + key + `":`))
	if err := jsonstream.List(sw, list); err != nil {
		return fmt.Errorf("%s: %w", key, err)
	}
	return nil
}

func streamHistory(sw *jsonstream.Writer, key string, source HistorySource) error {
	if source == nil {
		return nil
	}
	started := false
	err := source(func(b []byte) error {
		if !started {
			sw.Raw([]byte(`,"` + key + `":[`))
			started = true
		} else {
			sw.Raw([]byte(","))
		}
		sw.Raw(b)
		return sw.Err()
	})
	if err != nil {
		return fmt.Errorf("%s: %w", key, err)
	}
	if started {
		sw.Raw([]byte("]"))
	}
	return sw.Err()
}
