package version

import "testing"

func TestRangeRequiresAndRaiseFloor(t *testing.T) {
	for _, c := range []struct {
		constraint, floor string
		requires          bool
		raised            string
	}{
		{"", "0.10.1", false, ">=0.10.1"},
		{">=0.5.0", "0.10.1", false, ">=0.10.1"},
		{">=0.5.0 <1.0.0", "0.10.1", false, ">=0.10.1 <1.0.0"},
		{">=0.12.0", "0.10.1", true, ">=0.12.0"},
		{">=0.10.1", "0.10.1", true, ">=0.10.1"},
		{"=0.9.0", "0.10.1", false, ">=0.10.1"},
		{"=0.11.0", "0.10.1", true, "=0.11.0"},
		{"<1.0.0", "0.10.1", false, ">=0.10.1 <1.0.0"},
	} {
		if got := RangeRequires(c.constraint, c.floor); got != c.requires {
			t.Errorf("RangeRequires(%q, %q) = %v", c.constraint, c.floor, got)
		}
		if got := RaiseFloor(c.constraint, c.floor); got != c.raised {
			t.Errorf("RaiseFloor(%q, %q) = %q, want %q", c.constraint, c.floor, got, c.raised)
		}
	}
}
