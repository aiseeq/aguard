package main

import (
	"os"
	"testing"
)

// Кадры сняты с Claude Code 2.1.349 (16.12): строки окна отступают пробелом, а не ESC[nG, и отступ строки под путём
// не должен попасть в путь (cl-trust-window-2-1-349).
func TestTrustWindows2_1_349IndentIsNotPath(t *testing.T) {
	for _, tc := range []struct {
		file, home, key, yes string
		addDirs              map[string]bool
	}{
		{"testdata/trust-adddir-2.1.349.raw", "/var/tmp/cltrust-probe", "add-dir", "Yes, add it",
			map[string]bool{"/var/tmp/cltrust-probe/sr-349": true}},
		{"testdata/trust-workspace-2.1.349.raw", "/var/tmp/cltrust-probe/home-349", "home", "Yes, I trust this folder", nil},
	} {
		raw, err := os.ReadFile(tc.file)
		if err != nil {
			t.Fatal(err)
		}
		wins, _ := scanTrustWindows(raw, tc.home, tc.addDirs)
		if len(wins) != 1 || wins[0].key != tc.key || wins[0].yes != tc.yes || wins[0].ambiguous {
			t.Fatalf("%s: окна %+v, ждали одно %s с «%s»", tc.file, wins, tc.key, tc.yes)
		}
	}
}
