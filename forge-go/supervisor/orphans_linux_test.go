//go:build linux

package supervisor

import (
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// On Linux a process's start time is the kernel's raw count of clock ticks since boot, which a
// clock step doesn't move (B20); the wall-clock time derived from it does.
func TestProcessStartTime_IsTheRawTicksOnLinux(t *testing.T) {
	data, err := os.ReadFile("/proc/self/stat")
	require.NoError(t, err)
	fields := strings.Fields(string(data[strings.LastIndexByte(string(data), ')')+1:]))
	want, err := strconv.ParseInt(fields[19], 10, 64)
	require.NoError(t, err)

	got, err := processStartTime(os.Getpid())
	require.NoError(t, err)
	assert.Equal(t, want, got)
}
