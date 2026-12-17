//go:build !windows

package supervisor

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rustic-ai/forge/forge-go/helper/envvars"
)

func alive(pid int) bool {
	if syscall.Kill(pid, 0) != nil {
		return false
	}
	out, err := exec.Command("ps", "-o", "stat=", "-p", strconv.Itoa(pid)).Output()
	return err == nil && !strings.HasPrefix(strings.TrimSpace(string(out)), "Z")
}

// startLauncher starts a shell in its own group, as a supervisor does, carrying the launch id; it
// starts a child that outlives it (as uvx's does) and exits. It returns the shell's and child's PIDs.
func startLauncher(t *testing.T, launchID string) (*exec.Cmd, int) {
	t.Helper()
	pidFile := filepath.Join(t.TempDir(), "child.pid")
	cmd := exec.Command("sh", "-c", "sleep 300 & echo $! > "+pidFile+"; sleep 300")
	cmd.Env = append(os.Environ(), envvars.EnvLaunchID+"="+launchID)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	require.NoError(t, cmd.Start())
	t.Cleanup(func() { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); _ = cmd.Wait() })
	var child int
	require.Eventually(t, func() bool {
		data, err := os.ReadFile(pidFile)
		if err != nil {
			return false
		}
		child, err = strconv.Atoi(strings.TrimSpace(string(data)))
		return err == nil && child > 0
	}, 5*time.Second, 20*time.Millisecond)
	return cmd, child
}

func writeLaunchRecord(t *testing.T, dataDir, nodeID string, rec processRecord) string {
	t.Helper()
	files := newLaunchFiles(dataDir, nodeID, "org1")
	dir := filepath.Join(files.nodeDir(), "org1", rec.GuildID, rec.AgentID)
	require.NoError(t, os.MkdirAll(dir, 0o755))
	manifest := filepath.Join(dir, rec.LaunchID+".json")
	require.NoError(t, os.WriteFile(manifest, []byte("{}"), 0o600))
	recordProcess(manifest, rec)
	return manifest
}

// A restarted node kills what its earlier run left: the recorded process and a child of its group
// carrying its launch id, even after the launcher exited; then the files go.
func TestSweepOrphans_KillsTheLeftoverProcessAndItsChild(t *testing.T) {
	dataDir := t.TempDir()
	cmd, child := startLauncher(t, "L1")
	manifest := writeLaunchRecord(t, dataDir, "node-1", processRecord{
		PID: cmd.Process.Pid, PGID: cmd.Process.Pid, LaunchID: "L1", GuildID: "g1", AgentID: "a1",
	})

	require.NoError(t, SweepOrphans(context.Background(), dataDir, "node-1"))
	_ = cmd.Wait()
	assert.Eventually(t, func() bool { return !alive(child) }, 5*time.Second, 20*time.Millisecond,
		"the child that outlived its launcher is killed")
	_, err := os.Stat(manifest)
	assert.True(t, os.IsNotExist(err), "the launch files go")
}

// A PID the OS gave to another process since is never killed: its start time differs.
func TestSweepOrphans_NeverKillsAReusedPID(t *testing.T) {
	dataDir := t.TempDir()
	other := exec.Command("sleep", "300")
	require.NoError(t, other.Start())
	t.Cleanup(func() { _ = other.Process.Kill(); _ = other.Wait() })
	manifest := writeLaunchRecord(t, dataDir, "node-1", processRecord{PID: other.Process.Pid, LaunchID: "L1", GuildID: "g1", AgentID: "a1"})
	// The record names an earlier process with this PID.
	data, err := os.ReadFile(manifest + processRecordSuffix)
	require.NoError(t, err)
	stale := strings.Replace(string(data), `"start_time":`, `"start_time":1`, 1)
	require.NoError(t, os.WriteFile(manifest+processRecordSuffix, []byte(stale), 0o600))

	require.NoError(t, SweepOrphans(context.Background(), dataDir, "node-1"))
	assert.True(t, alive(other.Process.Pid))
}

// Another node's files and processes, in a data directory they share, are left alone.
func TestSweepOrphans_LeavesOtherNodesAlone(t *testing.T) {
	dataDir := t.TempDir()
	cmd, _ := startLauncher(t, "L2")
	manifest := writeLaunchRecord(t, dataDir, "node-2", processRecord{
		PID: cmd.Process.Pid, PGID: cmd.Process.Pid, LaunchID: "L2", GuildID: "g1", AgentID: "a1",
	})
	require.NoError(t, SweepOrphans(context.Background(), dataDir, "node-1"))
	assert.True(t, alive(cmd.Process.Pid))
	_, err := os.Stat(manifest)
	assert.NoError(t, err)
}

// A group whose leader is alive under another start time is a reused PID leading a new group:
// neither it nor its members are killed.
func TestSweepOrphans_SparesAGroupLedByAReusedPID(t *testing.T) {
	dataDir := t.TempDir()
	cmd, child := startLauncher(t, "L1")
	manifest := writeLaunchRecord(t, dataDir, "node-1", processRecord{
		PID: cmd.Process.Pid, PGID: cmd.Process.Pid, LaunchID: "L1", GuildID: "g1", AgentID: "a1",
	})
	data, err := os.ReadFile(manifest + processRecordSuffix)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(manifest+processRecordSuffix,
		[]byte(strings.Replace(string(data), `"start_time":`, `"start_time":1`, 1)), 0o600))

	require.NoError(t, SweepOrphans(context.Background(), dataDir, "node-1"))
	assert.True(t, alive(cmd.Process.Pid))
	assert.True(t, alive(child))
}

// Once the group is proven the launch's, the whole group goes: a member whose environment lacks
// the launch id (a child that cleared it) is killed too (B20).
func TestSweepOrphans_KillsTheWholeProvenGroup(t *testing.T) {
	dataDir := t.TempDir()
	pidFile := filepath.Join(t.TempDir(), "child.pid")
	cmd := exec.Command("sh", "-c", "env -i sleep 300 & echo $! > "+pidFile+"; sleep 300")
	cmd.Env = append(os.Environ(), envvars.EnvLaunchID+"=L1")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	require.NoError(t, cmd.Start())
	t.Cleanup(func() { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); _ = cmd.Wait() })
	var child int
	require.Eventually(t, func() bool {
		data, err := os.ReadFile(pidFile)
		if err != nil {
			return false
		}
		child, err = strconv.Atoi(strings.TrimSpace(string(data)))
		return err == nil && child > 0
	}, 5*time.Second, 20*time.Millisecond)
	writeLaunchRecord(t, dataDir, "node-1", processRecord{
		PID: cmd.Process.Pid, PGID: cmd.Process.Pid, LaunchID: "L1", GuildID: "g1", AgentID: "a1",
	})

	require.NoError(t, SweepOrphans(context.Background(), dataDir, "node-1"))
	_ = cmd.Wait()
	assert.Eventually(t, func() bool { return !alive(child) }, 5*time.Second, 20*time.Millisecond)
}
