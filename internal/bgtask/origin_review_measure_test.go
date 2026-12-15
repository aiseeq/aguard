package bgtask

import (
	"os"
	"strings"
	"testing"
)

func TestOriginReviewReadPositions(t *testing.T) {
	for _, position := range []string{"early", "late"} {
		t.Run(position, func(t *testing.T) {
			root, file, task, cache := reviewFixture(t)
			padding := strings.Repeat(`{"padding":"`+strings.Repeat("x", 1010)+`"}`+"\n", 2048)
			pair := reviewUse + reviewResult
			data := padding + pair
			if position == "early" {
				data = pair + padding
			}
			if err := os.WriteFile(file, []byte(data), 0600); err != nil {
				t.Fatal(err)
			}
			got, err := FindOrigin(root, task, cache)
			if err != nil || got.Command != "sleep 10" {
				t.Fatalf("origin=%+v err=%v", got, err)
			}
			after := cache.indexes[file].readBytes
			t.Logf("position=%s file=%d read=%d", position, len(data), after)
			if position == "early" && after >= int64(len(data))/2 {
				t.Fatalf("early lookup read %d vs %d", after, len(data))
			}
		})
	}
}
