package iowatch

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func BenchmarkFakeProcDetailAllocations(b *testing.B) {
	for _, count := range []int{1, 10, 100} {
		benchmarkFakeProcDetailAllocations(b, count, false)
	}
	benchmarkFakeProcDetailAllocations(b, 100, true)
}

func benchmarkFakeProcDetailAllocations(b *testing.B, count int, growWChar bool) {
	name := fmt.Sprintf("processes=%d/no-delta", count)
	if growWChar {
		name = "processes=100/wchar-growth"
	}
	b.Run(name, func(b *testing.B) {
		root := b.TempDir()
		for pid := 1; pid <= count; pid++ {
			dir := filepath.Join(root, fmt.Sprint(pid))
			if err := os.MkdirAll(dir, 0o755); err != nil {
				b.Fatal(err)
			}
			stat := fmt.Sprintf("%d (worker) S 1 1 1 1 0 0 0 0 0 0 0 0 0 0 0 0 0 0 %d 0\n", pid, pid+100)
			if err := os.WriteFile(filepath.Join(dir, "stat"), []byte(stat), 0o600); err != nil {
				b.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "io"), []byte("rchar: 1\nwchar: 1\nread_bytes: 1\nwrite_bytes: 1\n"), 0o600); err != nil {
				b.Fatal(err)
			}
		}
		r := newProcessReader(root)
		defer r.close()
		var step Step
		if _, err := r.read(&step); err != nil {
			b.Fatal(err)
		}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if growWChar {
				for pid := 1; pid <= count; pid++ {
					path := filepath.Join(root, fmt.Sprint(pid), "io")
					data := fmt.Sprintf("rchar: 1\nwchar: %d\nread_bytes: 1\nwrite_bytes: 1\n", i+2)
					if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
						b.Fatal(err)
					}
				}
			}
			step = Step{}
			if _, err := r.read(&step); err != nil {
				b.Fatal(err)
			}
		}
	})
}
