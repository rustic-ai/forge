package launchevents

import (
	"testing"
	"time"
)

func TestLaunchIDTime(t *testing.T) {
	before := time.Now().Add(-time.Millisecond)
	at, ok := LaunchIDTime(NewLaunchID())
	if !ok || at.Before(before.Truncate(time.Millisecond)) || at.After(time.Now().Add(time.Millisecond)) {
		t.Fatalf("LaunchIDTime(NewLaunchID()) = %v, %v; want about now", at, ok)
	}

	past := time.Date(2025, 1, 2, 3, 4, 5, 6_000_000, time.UTC)
	old := NewLaunchIDAt(past)
	if len(old) != 26 {
		t.Fatalf("NewLaunchIDAt length = %d", len(old))
	}
	if at, ok := LaunchIDTime(old); !ok || !at.Equal(past) {
		t.Fatalf("LaunchIDTime(NewLaunchIDAt(%v)) = %v, %v", past, at, ok)
	}
	if old >= NewLaunchID() {
		t.Fatalf("an older launch id must sort first")
	}

	for _, bad := range []string{"", "not-a-ulid", "OLD-LAUNCH", "UUUUUUUUUUUUUUUUUUUUUUUUUU", "ZZZZZZZZZZZZZZZZZZZZZZZZZZ"} {
		if _, ok := LaunchIDTime(bad); ok {
			t.Fatalf("LaunchIDTime(%q) should not parse", bad)
		}
	}
}
