package track

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/record"
)

func TestCreateOnlyInstanceListsRootsWithoutReadingChildren(t *testing.T) {
	home := t.TempDir()
	var cfg *Config
	for _, instance := range Instances(home) {
		if instance.Name == "track-agent-writes" {
			cfg = &instance
			break
		}
	}
	if cfg == nil || !cfg.CreateOnly || len(cfg.Roots) != 3 {
		t.Fatalf("слежение за созданием не настроено: %+v", cfg)
	}
	root := t.TempDir()
	child := filepath.Join(root, "large-child")
	if err := os.Mkdir(child, 0700); err != nil {
		t.Fatal(err)
	}
	grandchild := filepath.Join(child, "nested")
	if err := os.Mkdir(grandchild, 0700); err != nil {
		t.Fatal(err)
	}
	tr := &Tracker{
		cfg:      *cfg,
		entries:  map[string]*record.Entry{child: {Path: child, Born: time.Now()}},
		watched:  map[string]string{root: "root-handle"},
		watchKey: map[string]string{"root-handle": root},
	}
	finished := make(chan measureDone, 1)
	tr.startMeasureMode(context.Background(), finished, true, true)
	done := <-finished
	if len(done.job.items) != 0 {
		t.Fatalf("CreateOnly передал записи на замер: %+v", done.job.items)
	}
	if done.err != nil || done.aborted || len(done.usages) != 0 || len(done.listing) != 1 || len(done.listing[root]) != 1 || done.listing[root][0] != "large-child" {
		t.Fatalf("CreateOnly обошёл детей или не перечислил прямые имена: %+v", done)
	}
}
