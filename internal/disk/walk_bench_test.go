package disk

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

func BenchmarkWalkEntry20K(b *testing.B) {
	root := filepath.Join(b.TempDir(), "tree")
	for d := range 100 {
		dir := filepath.Join(root, fmt.Sprintf("dir-%03d", d))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			b.Fatal(err)
		}
		for f := range 200 {
			path := filepath.Join(dir, fmt.Sprintf("file-%03d", f))
			if err := os.WriteFile(path, nil, 0o600); err != nil {
				b.Fatal(err)
			}
		}
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if _, err := walkEntry(context.Background(), root, func(int, string, []byte, uint8, *unix.Stat_t) error { return nil }); err != nil {
			b.Fatal(err)
		}
	}
}
