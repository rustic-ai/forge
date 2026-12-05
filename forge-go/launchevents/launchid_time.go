package launchevents

import (
	"strings"
	"time"
)

// LaunchIDTime returns when a launch id was minted: a ULID starts with its 48-bit millisecond
// timestamp. It returns false for an id that is not a ULID.
func LaunchIDTime(launchID string) (time.Time, bool) {
	if len(launchID) != 26 {
		return time.Time{}, false
	}
	var ms uint64
	for i := 0; i < 10; i++ {
		digit := strings.IndexByte(crockford, upperASCII(launchID[i]))
		if digit < 0 {
			return time.Time{}, false
		}
		ms = ms<<5 | uint64(digit)
	}
	for i := 10; i < 26; i++ {
		if strings.IndexByte(crockford, upperASCII(launchID[i])) < 0 {
			return time.Time{}, false
		}
	}
	if ms >= 1<<48 {
		return time.Time{}, false
	}
	return time.UnixMilli(int64(ms)).UTC(), true
}

// NewLaunchIDAt mints a launch id as if at the given time (tests and tools that need an old one).
func NewLaunchIDAt(at time.Time) string {
	id := []byte(NewLaunchID())
	ms := uint64(at.UnixMilli())
	for i := 9; i >= 0; i-- {
		id[i] = crockford[ms&0x1f]
		ms >>= 5
	}
	return string(id)
}

func upperASCII(c byte) byte {
	if c >= 'a' && c <= 'z' {
		return c - 'a' + 'A'
	}
	return c
}
