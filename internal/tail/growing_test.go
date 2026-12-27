package tail

import (
	"strconv"
	"strings"
	"testing"

	"github.com/aiseeq/aguard/internal/testutil"
)

func numbersTail(dir string) *Tail[int] {
	return &Tail[int]{Projects: dir, Lines: true, Stamp: func(*int, Source) {}, Parse: func(line []byte) (int, bool, string, error) {
		n, err := strconv.Atoi(strings.TrimSpace(string(line)))
		return n, err == nil, "", err
	}}
}

func TestReadsGrowingTranscript(t *testing.T) {
	testutil.CheckGrowingReader(t, testutil.GrowingReader{
		Rel: "-fixture/s.jsonl", SameStart: true,
		Line: func(n int) string { return strconv.Itoa(n) + strings.Repeat(" ", 100) + "\n" },
		Open: func(t *testing.T, dir string) func() []int {
			st := &State{Files: map[string]*File{}}
			return func() []int {
				got, err := numbersTail(dir).Pass(st)
				if err != nil {
					t.Fatal(err)
				}
				return got
			}
		},
	})
}
