package remotebroken

import (
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/aiseeq/aguard/internal/testutil"
)

func TestReadNewGrowingJournal(t *testing.T) {
	testutil.CheckGrowingReader(t, testutil.GrowingReader{
		Rel:  "remote.jsonl",
		Line: func(n int) string { return strings.Replace(sample, `"exec"`, `"`+strconv.Itoa(n)+`"`, 1) + "\n" },
		Open: func(t *testing.T, dir string) func() []int {
			var s State
			return func() (got []int) {
				events, err := ReadNew(filepath.Join(dir, "remote.jsonl"), &s, func(err error) { t.Error(err) })
				if err != nil {
					t.Fatal(err)
				}
				for _, e := range events {
					n, err := strconv.Atoi(e.Task)
					if err != nil {
						t.Fatal(err)
					}
					got = append(got, n)
				}
				return got
			}
		},
	})
}
