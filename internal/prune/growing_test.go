package prune

import (
	"fmt"
	"strings"
	"testing"

	"github.com/aiseeq/aguard/internal/testutil"
	"github.com/aiseeq/akit/v2/session"
)

func TestLiveKeysGrowingTranscript(t *testing.T) {
	const id = "00000000-0000-4000-8000-000000000002"
	number := func(n int) string { return strings.Repeat(fmt.Sprint(n), 12) }
	testutil.CheckGrowingReader(t, testutil.GrowingReader{
		Rel: "-fixture/" + id + ".jsonl", Whole: true,
		Line: func(n int) string {
			return `{"scratchpadDirectory":"/cache/claude-1000/s/` + number(n) + `/scratchpad"}` + "\n"
		},
		Open: func(t *testing.T, dir string) func() []int {
			var seen session.NamedScratchpads
			return func() (got []int) {
				keys, err := liveKeys(&seen, dir, map[string]bool{id: true})
				if err != nil {
					t.Fatal(err)
				}
				for n := range 10 {
					if keys["claude-1000/s/"+number(n)] {
						got = append(got, n)
					}
				}
				return got
			}
		},
	})
}
