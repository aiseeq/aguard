// Package rates reads subscription capacities and converts API dollars to a
// percentage of one provider's weekly limit for a $100 plan.
package rates

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"time"

	akitRates "github.com/aiseeq/akit/v2/rates"
)

type Rate struct {
	APIWeek float64
	PlanUSD float64
}

func DefaultPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("home: %w", err)
	}
	return filepath.Join(home, ".claude", "improve", "rates.tsv"), nil
}

// Read selects each provider's latest applicable row; equal timestamps select
// the later row in the file.
func Read(path string, at time.Time) (map[string]Rate, error) {
	table, err := akitRates.Read(path, at.In(time.Local)) // дата без времени в rates.tsv — местная, как и прежде
	if err != nil {
		return nil, err
	}
	for _, name := range []string{"plan_usd_month", "api_usd_week"} {
		if !table.HasColumn(name) {
			return nil, fmt.Errorf("%s: шапка без колонки %s", path, name)
		}
	}
	chosenAt := map[string]time.Time{}
	chosen := map[string]Rate{}
	for i := range table.Rows {
		row := &table.Rows[i]
		if latest, ok := chosenAt[row.Provider]; ok && latest.After(row.ValidFrom) {
			continue
		}
		planCell, _ := row.Cell("plan_usd_month")
		plan, err := positive(path, row.Line, "plan_usd_month", planCell)
		if err != nil {
			return nil, err
		}
		weekCell, _ := row.Cell("api_usd_week")
		week, err := positive(path, row.Line, "api_usd_week", weekCell)
		if err != nil {
			return nil, err
		}
		chosenAt[row.Provider] = row.ValidFrom
		chosen[row.Provider] = Rate{APIWeek: week, PlanUSD: plan}
	}
	return chosen, nil
}

func positive(path string, line int, column, value string) (float64, error) {
	n, err := strconv.ParseFloat(value, 64)
	if err != nil || n <= 0 || math.IsInf(n, 0) || math.IsNaN(n) {
		return 0, fmt.Errorf("%s:%d: %s %q должен быть числом больше нуля", path, line, column, value)
	}
	return n, nil
}

func Load(at time.Time) (map[string]Rate, error) {
	path, err := DefaultPath()
	if err != nil {
		return nil, err
	}
	return Read(path, at)
}

func (r Rate) WeekPct(usd float64) float64 {
	return usd * r.PlanUSD / r.APIWeek
}

// FormatPct uses cents below ten percent and whole percentages from ten up.
func FormatPct(pct float64) string {
	rounded := math.Round(pct*100) / 100
	if rounded < 10 && rounded > -10 {
		return fmt.Sprintf("%.2f", rounded)
	}
	return fmt.Sprintf("%.0f", rounded)
}
