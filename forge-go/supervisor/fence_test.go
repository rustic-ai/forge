//go:build !windows

package supervisor

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rustic-ai/forge/forge-go/helper/envvars"
	"github.com/rustic-ai/forge/forge-go/launchevents"
	"github.com/rustic-ai/forge/forge-go/protocol"
)

// A node lists what its supervisors hold, and fences by killing every launch without the stop
// grace (agent-state-authority.md, "The node's lease and inventory, in the store").

func startHeldLaunch(t *testing.T, sup *ProcessSupervisor, guildID, agentID, launchID string, generation int64) (*ManagedAgent, int) {
	t.Helper()
	agent := NewManagedAgent(guildID, agentID)
	agent.LaunchID, agent.Generation = launchID, generation
	sup.mu.Lock()
	sup.agents[scopedAgentKey(guildID, agentID)] = agent
	sup.mu.Unlock()
	require.NoError(t, sup.startProcess(context.Background(), guildID, agent, &protocol.AgentSpec{}, getStubbornChildTreeCmd(), nil))
	childPIDPath := filepath.Join(sup.resolveAgentWorkDir(guildID, agentID), "child.pid")
	var child int
	require.Eventually(t, func() bool {
		b, err := os.ReadFile(childPIDPath)
		if err != nil {
			return false
		}
		_, scanErr := fmt.Sscan(string(b), &child)
		return scanErr == nil && child > 0
	}, 5*time.Second, 50*time.Millisecond)
	return agent, child
}

func newFenceTestSupervisor(t *testing.T, store AgentStatusStore) *ProcessSupervisor {
	t.Helper()
	sup := NewProcessSupervisor(store, WithWorkDirBase(t.TempDir()), WithAttachedProcessTree(),
		withProcessTerminationTimeouts(10*time.Second, time.Second))
	t.Cleanup(func() { _ = sup.StopAll(context.Background()) })
	return sup
}

func TestProcessSupervisor_ListsWhatItHolds(t *testing.T) {
	sup := newFenceTestSupervisor(t, nil)
	startHeldLaunch(t, sup, "g1", "a1", "L1", 4)

	got := sup.ListManaged()
	require.Len(t, got, 1)
	assert.Equal(t, "g1", got[0].GuildID)
	assert.Equal(t, "a1", got[0].AgentID)
	assert.Equal(t, "L1", got[0].LaunchID)
	assert.Equal(t, int64(4), got[0].Generation)
	assert.Equal(t, StateRunning, got[0].State)
	assert.Positive(t, got[0].PID)
	assert.False(t, got[0].Since.IsZero())

	require.NoError(t, sup.Stop(context.Background(), "g1", "a1"))
	assert.Empty(t, sup.ListManaged(), "a stopped launch is left out")
}

func TestProcessSupervisor_FenceKillsWithoutGraceAndKeepsTheLaunchListed(t *testing.T) {
	store := newMemStatusStore()
	sup := newFenceTestSupervisor(t, store)
	startHeldLaunch(t, sup, "g1", "a1", "L1", 4)
	_, child := startHeldLaunch(t, sup, "g1", "a2", "L2", 1)
	require.Eventually(t, func() bool { return get(t, store) != nil }, 5*time.Second, 20*time.Millisecond)

	started := time.Now()
	sup.Fence(context.Background())
	assert.Less(t, time.Since(started), 3*time.Second, "fencing ignores the 10s stop grace")
	assert.ErrorIs(t, syscall.Kill(child, 0), syscall.ESRCH, "the stubborn child is gone")

	got := sup.ListManaged()
	require.Len(t, got, 2)
	for _, l := range got {
		assert.Equal(t, StateFenced, l.State, "a fenced launch stays listed until its stop")
	}
	_, held := sup.ManagedLaunch("g1", "a1")
	assert.False(t, held, "a fenced launch is not held")

	// A fenced launch writes no status: its status lapses with the store's TTL.
	time.Sleep(200 * time.Millisecond)
	status := get(t, store)
	if status != nil {
		assert.NotEqual(t, "stopped", status.State)
	}

	require.NoError(t, sup.Stop(context.Background(), "g1", "a1"))
	got = sup.ListManaged()
	require.Len(t, got, 1, "the stop of a fenced launch removes it")
	assert.Equal(t, "a2", got[0].AgentID)
}

func TestProcessSupervisor_ListsAFailedLaunchWithItsReason(t *testing.T) {
	sup := newFenceTestSupervisor(t, nil)
	agent := NewManagedAgent("g1", "a1")
	agent.LaunchID, agent.Generation = "L1", 2
	agent.Fail("crash_loop", "", "")
	sup.mu.Lock()
	sup.agents[scopedAgentKey("g1", "a1")] = agent
	sup.mu.Unlock()

	got := sup.ListManaged()
	require.Len(t, got, 1)
	assert.Equal(t, StateFailed, got[0].State)
	assert.Equal(t, "crash_loop", got[0].Reason)
}

// A fence while a launch is still preparing (in the table, no PID yet) can't kill anything; the
// launch kills what it starts after, and stays listed as fenced (B12).
func TestProcessSupervisor_AFenceBeforeTheProcessStartsKillsItAndKeepsTheLaunchFenced(t *testing.T) {
	sup := newFenceTestSupervisor(t, newMemStatusStore())
	agent := NewManagedAgent("g1", "a1")
	agent.LaunchID, agent.Generation = "L1", 1
	sup.mu.Lock()
	sup.agents[scopedAgentKey("g1", "a1")] = agent
	sup.mu.Unlock()

	sup.Fence(context.Background())
	err := sup.startProcess(context.Background(), "g1", agent, &protocol.AgentSpec{}, []string{"sleep", "300"}, nil)

	assert.ErrorIs(t, err, ErrLaunchStopped)
	if pid := agent.GetLaunchPID(); pid > 0 {
		assert.Eventually(t, func() bool { return syscall.Kill(pid, 0) != nil }, 3*time.Second, 20*time.Millisecond,
			"what started after the fence is killed")
	}
	got := sup.ListManaged()
	require.Len(t, got, 1)
	assert.Equal(t, StateFenced, got[0].State, "the launch stays fenced until its stop")
}

// A launch that fails before its process runs is listed failed with its reason (B14).
func TestProcessSupervisor_ListsALaunchFailureWithItsReason(t *testing.T) {
	sup := newFenceTestSupervisor(t, nil)
	reg := loadDispatcherTestRegistry(t, "entries: []\n")
	spec := &protocol.AgentSpec{ID: "a1", ClassName: "rustic_ai.missing.Agent"}

	err := sup.Launch(context.Background(), "g1", spec, reg, envvars.AgentLaunch{LaunchID: "L1", Generation: 2})
	require.Error(t, err)

	got := sup.ListManaged()
	require.Len(t, got, 1)
	assert.Equal(t, StateFailed, got[0].State)
	assert.Equal(t, string(launchevents.ReasonAgentClassNotFound), got[0].Reason)
}

// Bubblewrap's exit path leaves a fenced launch fenced: it is listed until its stop arrives (B16).
func TestBubblewrapSupervisor_AFencedLaunchStaysFencedAfterItsExit(t *testing.T) {
	sup := NewBubblewrapSupervisor(nil)
	agent := NewManagedAgent("g1", "a1")
	agent.LaunchID, agent.Generation = "L1", 1
	sup.mu.Lock()
	sup.agents[scopedAgentKey("g1", "a1")] = agent
	sup.mu.Unlock()
	cmd := exec.Command("sleep", "0.1")
	require.NoError(t, cmd.Start())
	agent.started(cmd.Process.Pid, 0)
	agent.SetState(StateRunning)

	agent.fence()
	sup.monitorProcess("g1", agent, &protocol.AgentSpec{}, cmd, nil, nil)

	got := sup.ListManaged()
	require.Len(t, got, 1)
	assert.Equal(t, StateFenced, got[0].State)
	require.NoError(t, sup.Stop(context.Background(), "g1", "a1"))
	assert.Empty(t, sup.ListManaged(), "its stop removes it")
}
