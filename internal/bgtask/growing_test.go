package bgtask

import (
	"fmt"
	"testing"

	"github.com/aiseeq/aguard/internal/testutil"
)

func TestOriginGrowingTranscript(t *testing.T) {
	testutil.CheckGrowingReader(t, testutil.GrowingReader{
		Rel: "project/s1.jsonl", Whole: true,
		Line: func(n int) string { return indexCall(n) + indexResult(n) },
		Open: func(t *testing.T, dir string) func() []int {
			cache := &OriginCache{}
			return func() (got []int) {
				for n := range 10 {
					o, err := FindOrigin(dir, indexTask(n), cache)
					if err != nil {
						t.Fatal(err)
					}
					if o.Found {
						if o.Command != fmt.Sprintf("cmd%d", n) {
							t.Errorf("задача %d: команда %q", n, o.Command)
						}
						got = append(got, n)
					}
				}
				return got
			}
		},
	})
}
