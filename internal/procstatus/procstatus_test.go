package procstatus

import (
	"os"
	"testing"
)

func TestKB(t *testing.T) {
	data := []byte("Name:\tclaude\nVmRSS:\t  900 kB\nRssAnon:\t     152 kB\nVmSwap:\t0 kB\nVmPin:\t5\nVmLck:\tx kB\n")
	for key, want := range map[string]int64{"RssAnon": 152, "VmSwap": 0} {
		if got, err := KB(data, key); err != nil || got != want {
			t.Errorf("%s = %d, %v; want %d", key, got, err, want)
		}
	}
	for _, key := range []string{"VmPin", "VmLck", "VmPeak", "Rss"} {
		if got, err := KB(data, key); err == nil {
			t.Errorf("%s = %d без ошибки", key, got)
		}
	}
	live, err := os.ReadFile("/proc/self/status")
	if err != nil {
		t.Fatal(err)
	}
	if got, err := KB(live, "RssAnon"); err != nil || got <= 0 {
		t.Errorf("настоящий status: RssAnon = %d, %v", got, err)
	}
}
