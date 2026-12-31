package unitname

import (
	"slices"
	"testing"
)

func TestFighterIDsKeepsFighterUnitFormsNarrow(t *testing.T) {
	for _, tc := range []struct {
		unit string
		want []string
	}{
		{"worker-job-1113-0001-test.service", []string{"1113-0001-test"}},
		{"worker-round-1113-0001-test-2.service", []string{"1113-0001-test"}},
		{"worker-random.service", nil},
		{"worker-round-job.service", nil},
		{"worker-settle.service", nil},
		{"worker-prune.service", nil},
		{"worker-job-1113-0001-test", nil},
		{"worker-1113-0001-test-command.scope", nil},
		{"worker-job-1113-0001-test\\x2dlegacy.service", []string{"1113-0001-test-legacy"}},
	} {
		if got := FighterIDs(tc.unit); !slices.Equal(got, tc.want) {
			t.Errorf("FighterIDs(%q) = %v, want %v", tc.unit, got, tc.want)
		}
	}
}

func TestIsCommandScope(t *testing.T) {
	for _, tc := range []struct {
		unit string
		want bool
	}{
		{"worker-tree.0123456789abcdef-command.scope", true},
		{"worker-42-command.scope", true},
		{"worker-job-1.service", false},
		{"worker-random.scope", false},
	} {
		if got := IsCommandScope(tc.unit); got != tc.want {
			t.Errorf("IsCommandScope(%q) = %v, want %v", tc.unit, got, tc.want)
		}
	}
}

func TestDescription(t *testing.T) {
	for raw, want := range map[string]string{
		"worker pc tree=/h/git/a%%b": "/h/git/a%b", "worker pc tree=/h/%%%%": "/h/%%", "worker pc tree=/h": "/h",
	} {
		if got := Description(raw); got != "worker pc tree="+want {
			t.Errorf("%q: %q", raw, got)
		}
	}
}
