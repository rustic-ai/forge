package app

import "testing"

func TestNodeForgeVersionAccepted(t *testing.T) {
	for _, c := range []struct {
		node, server string
		want         bool
	}{
		{"", "0.10.1", false},                 // no version: a node older than this rule
		{"0.10.0", "0.10.1", false},           // older
		{"0.9.9", "0.10.1", false},            // older
		{"0.10.1", "0.10.1", true},            // same
		{"0.10.2", "0.10.1", true},            // newer
		{"v0.10.1", "0.10.1", true},           // a "v" prefix is the same version
		{"0.10.1-3-g13c756d", "0.10.1", true}, // a development build is newer than its tag
		{"0.10.1", "0.10.1-3-g13c756d", false},
		{"0.11.0-rc.1", "0.11.0", false}, // a prerelease is older than its release
		{"dev", "0.10.1", true},          // a version that can't be compared is not refused
		{"0.10.0", "dev", true},
	} {
		if got := NodeForgeVersionAccepted(c.node, c.server); got != c.want {
			t.Errorf("NodeForgeVersionAccepted(%q, %q) = %v, want %v", c.node, c.server, got, c.want)
		}
	}
}
