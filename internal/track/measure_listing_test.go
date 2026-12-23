package track

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/record"
)

func TestMeasureModeListsRootsAndMeasuresEntries(t *testing.T) {
	root := t.TempDir()
	child := filepath.Join(root, "child")
	if err := os.WriteFile(child, []byte("contents"), 0600); err != nil {
		t.Fatal(err)
	}
	tr := &Tracker{
		cfg:      Config{Name: "track-test", Roots: []string{root}},
		entries:  map[string]*record.Entry{child: {Path: child, Born: time.Now()}},
		watched:  map[string]string{root: "root-handle"},
		watchKey: map[string]string{"root-handle": root},
	}
	finished := make(chan measureDone, 1)
	tr.startMeasureMode(context.Background(), finished, true, true)
	done := <-finished
	if done.err != nil || done.aborted {
		t.Fatalf("measure pass failed: %+v", done)
	}
	if len(done.job.items) != 1 || done.job.items[0].path != child {
		t.Fatalf("entry was not scheduled for measurement: %+v", done.job.items)
	}
	if len(done.listing) != 1 || len(done.listing[root]) != 1 || done.listing[root][0] != "child" {
		t.Fatalf("direct child was not listed: %+v", done.listing)
	}
}
