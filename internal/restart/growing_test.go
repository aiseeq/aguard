package restart

import (
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/aiseeq/aguard/internal/testutil"
)

func TestScanGrowingTranscript(t *testing.T) {
	since := mustTime(t, tsOld)
	testutil.CheckGrowingReader(t, testutil.GrowingReader{
		Rel: "s1.jsonl", Whole: true,
		Line: func(n int) string { return use(tsNew, "t"+strconv.Itoa(n), "Tool"+strconv.Itoa(n), `{}`) + "\n" },
		Open: func(t *testing.T, dir string) func() []int {
			var c scanCache
			file := filepath.Join(dir, "s1.jsonl")
			return func() (got []int) {
				info, err := os.Stat(file)
				if err != nil {
					t.Fatal(err)
				}
				facts, err := c.read(file, info, since, since)
				if err != nil {
					t.Fatal(err)
				}
				for n := range 10 {
					if slices.ContainsFunc(facts.Pending, func(s string) bool { return strings.Contains(s, "Tool"+strconv.Itoa(n)) }) {
						got = append(got, n)
					}
				}
				return got
			}
		},
	})
}
