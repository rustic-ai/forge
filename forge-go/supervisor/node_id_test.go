package supervisor

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rustic-ai/forge/forge-go/protocol"
)

// Every status a supervisor writes names the node that runs it, so the node's handler recognises
// its own launches (agent-state-authority.md, "Guarded status": the node's own id in every
// status). They wrote "local-node" or "local-docker", which made a node answer a re-dispatch of
// its own running agent with "agent active on different node" (I-50).
func TestProcessSupervisorRunningStatusNamesItsNode(t *testing.T) {
	store := newMemStatusStore()
	sup := NewProcessSupervisor(store, WithWorkDirBase(t.TempDir()), WithNodeID("desktop-node"))
	agent := NewManagedAgent("guild-node-id", "agent-node-id")
	agent.LaunchID = "launch-1"
	sup.mu.Lock()
	sup.agents[scopedAgentKey("guild-node-id", "agent-node-id")] = agent
	sup.mu.Unlock()

	require.NoError(t, sup.startProcess(context.Background(), "guild-node-id", agent, &protocol.AgentSpec{ID: "agent-node-id"}, getSleepCmd(), nil))
	t.Cleanup(func() { _ = sup.Stop(context.Background(), "guild-node-id", "agent-node-id") })

	require.Eventually(t, func() bool {
		s, _ := store.GetStatus(context.Background(), "guild-node-id", "agent-node-id")
		return s != nil && s.State == "running"
	}, 5*time.Second, 20*time.Millisecond)
	s, err := store.GetStatus(context.Background(), "guild-node-id", "agent-node-id")
	require.NoError(t, err)
	assert.Equal(t, "desktop-node", s.NodeID)
}

func TestProcessSupervisorFailedStatusNamesItsNode(t *testing.T) {
	store := newMemStatusStore()
	sup := NewProcessSupervisor(store, WithWorkDirBase(t.TempDir()), WithNodeID("desktop-node"))
	agent := startResultAgent(t, sup, "guild-node-id", "agent-fails", "launch-2", `{"phase":"failed","reason":"invalid_spec","reported":true}`)

	require.Eventually(t, func() bool { return agent.GetState() == StateFailed }, 5*time.Second, 20*time.Millisecond)
	s, err := store.GetStatus(context.Background(), "guild-node-id", "agent-fails")
	require.NoError(t, err)
	require.NotNil(t, s)
	assert.Equal(t, "desktop-node", s.NodeID)
}

func TestSupervisorReportersNameTheirNode(t *testing.T) {
	assert.Equal(t, "node-7", NewProcessSupervisor(nil, WithNodeID("node-7")).reporter().nodeID)
	assert.Equal(t, "node-7", NewBubblewrapSupervisor(nil, WithBubblewrapNodeID("node-7")).reporter().nodeID)
	d, err := NewDockerSupervisor(nil, WithDockerNodeID("node-7"))
	if err == nil {
		assert.Equal(t, "node-7", d.reporter().nodeID)
	}
}
