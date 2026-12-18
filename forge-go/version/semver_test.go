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

func TestAppVersionSatisfiesIsStrict(t *testing.T) {
	cases := []struct {
		constraint, version string
		want                bool
	}{
		{">=2.1.0 <3.0.0", "2.1.0", true},
		{">=2.1.0 <3.0.0", "2.9.4", true},
		{">=2.1.0 <3.0.0", "3.0.0", false},
		{">=2.1.0 <3.0.0", "2.0.9", false},
		{">=2.1.0", "dev", false},
		{">=2.1.0", "", false},
		{"", "anything", true},
		{">=2.1.0 <3.0.0", "3.0.0-rc.1", false},
		{">=2.1.0 <3.0.0", "2.5.0-beta.1", false},
		{">=2.1.0", "2.2.0-rc.1", false},
		{">=3.0.0-rc.0", "3.0.0-rc.1", true},
		{">=3.0.0-rc.0", "3.0.1-rc.1", false},
		{">=2.1.0 <3.0.0-rc.2", "3.0.0-rc.1", true},
	}
	for _, c := range cases {
		got, err := AppVersionSatisfies(c.constraint, c.version)
		if err != nil {
			t.Fatalf("%q %q: %v", c.constraint, c.version, err)
		}
		if got != c.want {
			t.Errorf("AppVersionSatisfies(%q, %q) = %v, want %v", c.constraint, c.version, got, c.want)
		}
	}
	if _, err := AppVersionSatisfies("~>2", "2.0.0"); err == nil {
		t.Fatal("an unparseable range was accepted")
	}
}
