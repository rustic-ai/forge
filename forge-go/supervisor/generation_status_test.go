package supervisor

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rustic-ai/forge/forge-go/protocol"
)

// A supervisor writes and deletes its launch's status only through the guard, with the launch's
// generation (agent-state-authority.md, "Guarded status"). A stale copy can neither overwrite nor
// delete the status of the launch that replaced it.

func startGenerationAgent(t *testing.T, store AgentStatusStore, guildID, agentID string, generation int64) (*ProcessSupervisor, *ManagedAgent) {
	t.Helper()
	sup := NewProcessSupervisor(store, WithWorkDirBase(t.TempDir()), WithNodeID("n1"))
	agent := NewManagedAgent(guildID, agentID)
	agent.LaunchID = "L1"
	agent.Generation = generation
	sup.mu.Lock()
	sup.agents[scopedAgentKey(guildID, agentID)] = agent
	sup.mu.Unlock()
	require.NoError(t, sup.startProcess(context.Background(), guildID, agent, &protocol.AgentSpec{ID: agentID}, getSleepCmd(), nil))
	t.Cleanup(func() { _ = sup.Stop(context.Background(), guildID, agentID) })
	return sup, agent
}

func TestProcessSupervisorStatusCarriesTheGeneration(t *testing.T) {
	store := newMemStatusStore()
	startGenerationAgent(t, store, "g-gen", "a-gen", 3)

	require.Eventually(t, func() bool {
		s, _ := store.GetStatus(context.Background(), "g-gen", "a-gen")
		return s != nil && s.State == "running"
	}, 5*time.Second, 20*time.Millisecond)
	s, _ := store.GetStatus(context.Background(), "g-gen", "a-gen")
	assert.Equal(t, int64(3), s.Generation)
	assert.Equal(t, "L1", s.LaunchID)
}

func TestProcessSupervisorDoesNotOverwriteAHigherGeneration(t *testing.T) {
	store := newMemStatusStore()
	_, err := store.PutStatusGuarded(context.Background(), "g-gen", "a-old", &AgentStatusJSON{
		State: "running", NodeID: "n2", LaunchID: "L1", Generation: 5,
	}, time.Minute)
	require.NoError(t, err)

	_, agent := startGenerationAgent(t, store, "g-gen", "a-old", 4)
	require.Eventually(t, func() bool { return agent.GetState() == StateRunning }, 5*time.Second, 20*time.Millisecond)

	s, _ := store.GetStatus(context.Background(), "g-gen", "a-old")
	assert.Equal(t, int64(5), s.Generation, "the stale copy's running status is refused")
	assert.Equal(t, "n2", s.NodeID)
}

func TestProcessSupervisorStopDeletesOnlyItsOwnStatus(t *testing.T) {
	store := newMemStatusStore()
	sup, agent := startGenerationAgent(t, store, "g-gen", "a-stop", 1)
	require.Eventually(t, func() bool { return agent.GetState() == StateRunning }, 5*time.Second, 20*time.Millisecond)

	// The launch was re-placed elsewhere meanwhile.
	_, err := store.PutStatusGuarded(context.Background(), "g-gen", "a-stop", &AgentStatusJSON{
		State: "starting", NodeID: "n2", LaunchID: "L1", Generation: 2,
	}, time.Minute)
	require.NoError(t, err)

	require.NoError(t, sup.Stop(context.Background(), "g-gen", "a-stop"))
	require.Eventually(t, func() bool { return agent.GetState() == StateStopped }, 5*time.Second, 20*time.Millisecond)
	time.Sleep(100 * time.Millisecond)
	s, _ := store.GetStatus(context.Background(), "g-gen", "a-stop")
	require.NotNil(t, s, "stopping the old copy leaves the new generation's status")
	assert.Equal(t, int64(2), s.Generation)
}
