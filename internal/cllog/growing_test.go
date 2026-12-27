package cllog

import (
	"errors"
	"io/fs"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/testutil"
)

// Перезапуски переживают ротацию журнала, поэтому новые записи видны как прирост их списка.
func TestLogGrowing(t *testing.T) {
	at := time.Date(2026, 12, 16, 19, 0, 0, 0, time.UTC)
	testutil.CheckGrowingReader(t, testutil.GrowingReader{
		Rel:  "restart.log",
		Line: func(n int) string { return Line(at, "a pid=1: "+Restart("s"+strconv.Itoa(n), "2.1")) },
		Open: func(t *testing.T, dir string) func() []int {
			var l Log
			seen := 0
			return func() (got []int) {
				lifts, err := l.Lifts(filepath.Join(dir, "restart.log"), time.Time{})
				if err != nil && !errors.Is(err, fs.ErrNotExist) {
					t.Fatal(err)
				}
				for _, lift := range lifts[seen:] {
					n, err := strconv.Atoi(lift.Session[1:])
					if err != nil {
						t.Fatal(err)
					}
					got = append(got, n)
				}
				seen = len(lifts)
				return got
			}
		},
	})
}
