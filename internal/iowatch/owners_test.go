package iowatch

import "testing"

func TestUnitOwnerPrefersExactThenLongestPattern(t *testing.T) {
	owners := map[string]string{"a.service": "exact", "a*": "short", "a.*.service": "long", "b[*": "broken"}
	for name, want := range map[string]string{
		"a.service": "exact", "a.b.service": "long", "ab": "short", "c": "", "a*": "short", "b[*": "broken", "b[x": "",
	} {
		if got := UnitOwner(owners, name); got != want {
			t.Errorf("%s: %q, нужен %q", name, got, want)
		}
	}
}

func TestValidateRejectsBrokenOwnerPattern(t *testing.T) {
	c := Default()
	c.Socket = DefaultSocket("/tmp")
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	c.Owners = map[string]string{"lane-[*": "lead"}
	if err := c.Validate(); err == nil {
		t.Fatal("битый образец принят")
	}
}
