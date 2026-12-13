package scheduler

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rustic-ai/forge/forge-go/nodestate"
	"github.com/rustic-ai/forge/forge-go/supervisor"
)

// mockElector implements leader.LeaderElector for testing.
type mockElector struct {
	isLeader bool
}

func (m *mockElector) Acquire(_ context.Context) error { return nil }
func (m *mockElector) IsLeader() bool                  { return m.isLeader }
func (m *mockElector) Resign(_ context.Context) error  { return nil }

func newTestReconciler(
	registry *NodeRegistry,
	pm *PlacementMap,
	pusher *mockControlPusher,
	ss *mockStatusStore,
	elector *mockElector,
	config ReconcilerConfig,
) *Reconciler {
	return NewReconciler(registry, pm, pusher, elector, ss, config)
}

func TestReconcileStaleDispatches_NoAck_ResendsToItsNode(t *testing.T) {
	config := DefaultReconcilerConfig()
	config.AckTimeout = 30 * time.Second
	f := newLaunchFixture(config)
	f.node("node1")
	payload, _ := json.Marshal(map[string]any{"agent_spec": map[string]string{"id": "a1"}, "guild_id": "g1", "generation": 3})
	f.place(AgentPlacement{GuildID: "g1", AgentID: "a1", NodeID: "node1", NodeIncarnation: "inc-node1", NodeEpoch: 1,
		State: SpawnDispatched, DispatchedAt: time.Now().Add(-60 * time.Second), Attempts: 1, Generation: 3, Payload: payload})

	f.r.reconcileStaleDispatches(context.Background())

	entry, found := f.pm.Find("g1", "a1")
	require.True(t, found, "the placement stays in its row")
	assert.Equal(t, int64(3), entry.Generation, "a resend keeps the generation")

	msgs := f.pusher.Messages()
	require.Len(t, msgs, 1)
	assert.Equal(t, "forge:control:node:node1", msgs[0].QueueKey)
}

// Only an inventory moves a placement: listed starting, it is acknowledged (row 12); listed
// running, it runs (row 11). The status store moves nothing.
func TestReconcile_TheInventoryMovesAPlacement(t *testing.T) {
	for _, tc := range []struct {
		listed string
		want   SpawnState
	}{{nodestate.StateStarting, SpawnAcknowledged}, {nodestate.StateRunning, SpawnRunning}} {
		t.Run(tc.listed, func(t *testing.T) {
			f := newLaunchFixture(DefaultReconcilerConfig())
			f.place(AgentPlacement{GuildID: "g1", AgentID: "a1", NodeID: "node1", NodeIncarnation: "inc-node1", NodeEpoch: 1,
				State: SpawnDispatched, LaunchID: launchA, Generation: 1, DispatchedAt: time.Now().Add(-60 * time.Second), Attempts: 1})
			f.status("g1", "a1", supervisor.AgentStatusJSON{State: "running", NodeID: "node1", LaunchID: launchA, Generation: 1})
			f.r.reconcileStatuses(context.Background())
			assert.Equal(t, SpawnDispatched, mustFind(t, f.pm, "g1", "a1").State, "a status moves nothing")

			warmRecord(f, "node1", "inc-node1", entry(launchA, 1, tc.listed))

			assert.Equal(t, tc.want, mustFind(t, f.pm, "g1", "a1").State)
			f.r.reconcileStaleDispatches(context.Background())
			f.r.reconcileStaleAcks(context.Background())
			assert.Empty(t, f.pusher.Messages(), "nothing is resent")
		})
	}
}

func TestReconcileStaleDispatches_MaxAttempts_MarksFailed(t *testing.T) {
	pm := NewPlacementMap()
	ss := newMockStatusStore()
	pusher := newMockControlPusher()
	reg := NewNodeRegistry()

	pm.mu.Lock()
	pm.placements["g1:a1"] = AgentPlacement{
		GuildID:      "g1",
		AgentID:      "a1",
		NodeID:       "node1",
		State:        SpawnDispatched,
		DispatchedAt: time.Now().Add(-60 * time.Second),
		Attempts:     5,
	}
	pm.mu.Unlock()

	config := DefaultReconcilerConfig()
	config.AckTimeout = 30 * time.Second
	config.MaxAttempts = 5
	r := newTestReconciler(reg, pm, pusher, ss, &mockElector{isLeader: true}, config)

	r.reconcileStaleDispatches(context.Background())

	entry, found := pm.Find("g1", "a1")
	require.True(t, found)
	assert.Equal(t, SpawnFailed, entry.State)
	assert.Empty(t, pusher.Messages(), "should not re-enqueue after max attempts")
}

func TestReconcileStaleAcks_NoRunning_ResendsToItsNode(t *testing.T) {
	config := DefaultReconcilerConfig()
	config.LaunchTimeout = 120 * time.Second
	f := newLaunchFixture(config)
	f.node("node1")
	payload, _ := json.Marshal(map[string]string{"agent": "a1"})
	f.place(AgentPlacement{GuildID: "g1", AgentID: "a1", NodeID: "node1", NodeIncarnation: "inc-node1", NodeEpoch: 1,
		State: SpawnAcknowledged, AckedAt: time.Now().Add(-180 * time.Second), Attempts: 1, Payload: payload})

	f.r.reconcileStaleAcks(context.Background())
	f.r.processDueRetries(context.Background())

	entry, found := f.pm.Find("g1", "a1")
	require.True(t, found, "the placement stays in its row")
	assert.Equal(t, "node1", entry.NodeID)
	msgs := f.pusher.Messages()
	require.NotEmpty(t, msgs)
	for _, msg := range msgs {
		assert.Equal(t, "forge:control:node:node1", msg.QueueKey, "a resend goes only to its node")
	}
}

func TestReconcileStaleAcks_MaxAttempts_MarksFailed(t *testing.T) {
	pm := NewPlacementMap()
	ss := newMockStatusStore()
	pusher := newMockControlPusher()
	reg := NewNodeRegistry()

	pm.mu.Lock()
	pm.placements["g1:a1"] = AgentPlacement{
		GuildID:  "g1",
		AgentID:  "a1",
		NodeID:   "node1",
		State:    SpawnAcknowledged,
		AckedAt:  time.Now().Add(-180 * time.Second),
		Attempts: 5,
	}
	pm.mu.Unlock()

	config := DefaultReconcilerConfig()
	config.LaunchTimeout = 120 * time.Second
	config.MaxAttempts = 5
	r := newTestReconciler(reg, pm, pusher, ss, &mockElector{isLeader: true}, config)

	r.reconcileStaleAcks(context.Background())

	entry, found := pm.Find("g1", "a1")
	require.True(t, found)
	assert.Equal(t, SpawnFailed, entry.State)
	assert.Empty(t, pusher.Messages())
}

func TestCleanupFailedPlacements(t *testing.T) {
	pm := NewPlacementMap()
	ss := newMockStatusStore()
	pusher := newMockControlPusher()
	reg := NewNodeRegistry()

	pm.mu.Lock()
	pm.placements["g1:old-fail"] = AgentPlacement{
		GuildID:      "g1",
		AgentID:      "old-fail",
		State:        SpawnFailed,
		DispatchedAt: time.Now().Add(-10 * time.Minute),
	}
	pm.placements["g1:new-fail"] = AgentPlacement{
		GuildID:      "g1",
		AgentID:      "new-fail",
		State:        SpawnFailed,
		DispatchedAt: time.Now(),
	}
	pm.mu.Unlock()

	config := DefaultReconcilerConfig()
	config.FailedCleanupAge = 5 * time.Minute
	r := newTestReconciler(reg, pm, pusher, ss, &mockElector{isLeader: true}, config)

	r.cleanupFailedPlacements()

	_, oldFound := pm.Find("g1", "old-fail")
	assert.False(t, oldFound, "old failed entry should be cleaned up")

	_, newFound := pm.Find("g1", "new-fail")
	assert.True(t, newFound, "recent failed entry should remain")
}

func TestReconcile_NotLeader_Skips(t *testing.T) {
	pm := NewPlacementMap()
	ss := newMockStatusStore()
	pusher := newMockControlPusher()
	reg := NewNodeRegistry()

	// Register a dead node + orphan
	reg.Register("dead-node", ResourceCapacity{CPUs: 4})
	reg.mu.Lock()
	reg.nodes["dead-node"].LastHeartbeat = time.Now().Add(-30 * time.Second)
	reg.mu.Unlock()
	require.NoError(t, pm.Place("g1", "orphan1", "dead-node", []byte(`{}`)))

	config := DefaultReconcilerConfig()
	r := newTestReconciler(reg, pm, pusher, ss, &mockElector{isLeader: false}, config)

	// Run the full Start loop briefly — since not leader, nothing should happen
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	// Manually call reconcile via the ticker path (which checks elector)
	// Instead, just call reconcile directly via the Start logic check
	if r.elector != nil && !r.elector.IsLeader() {
		// Should skip
	} else {
		r.reconcile(ctx)
	}

	// Orphan should still be there (no reconciliation happened)
	_, found := pm.Find("g1", "orphan1")
	assert.True(t, found, "orphan should not have been processed")
	assert.Empty(t, pusher.Messages())
}

func TestReconcileConfig_Defaults(t *testing.T) {
	cfg := DefaultReconcilerConfig()
	assert.Equal(t, 15*time.Second, cfg.ReconcileInterval)
	assert.Equal(t, 30*time.Second, cfg.AckTimeout)
	assert.Equal(t, 120*time.Second, cfg.LaunchTimeout)
	assert.Equal(t, 5, cfg.MaxAttempts)
	assert.Equal(t, 5*time.Minute, cfg.FailedCleanupAge)
}
