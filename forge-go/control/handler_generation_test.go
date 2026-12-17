package control

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/rustic-ai/forge/forge-go/supervisor"
)

// Nodes dedupe spawns by (launch id, generation) (agent-state-authority.md, "One generation per
// launch"). A spawn's first status write is guarded: when a higher generation holds the key, the
// node drops the spawn, so a stale spawn left in its queue never launches. A held lower
// generation is stopped before the new one starts.

func generationSpawn(requestID, launchID string, generation int64) *protocol.SpawnRequest {
	return &protocol.SpawnRequest{
		RequestID: requestID, LaunchID: launchID, Generation: generation, GuildID: "g1",
		AgentSpec: protocol.AgentSpec{ID: "a1", ClassName: "rustic_ai.core.test.Agent"},
	}
}

func TestHandleSpawn_DropsASpawnAHigherGenerationHolds(t *testing.T) {
	f := newLaunchEventFixture(t, binaryRegistry)
	sup := launchTrackingSupervisor{newOrderTrackingSupervisor()}
	h := f.handler(sup)
	current := &supervisor.AgentStatusJSON{State: "running", NodeID: "other-node", LaunchID: "L1", Generation: 5, Timestamp: time.Now()}
	require.NoError(t, f.store.WriteStatus(context.Background(), "g1", "a1", current, time.Minute))

	h.handleSpawn(context.Background(), generationSpawn("stale", "L1", 4))

	assert.Contains(t, f.errorResponse(t, "stale"), "generation")
	assert.Empty(t, sup.launched, "a stale spawn never launches")
	status, err := f.store.GetStatus(context.Background(), "g1", "a1")
	require.NoError(t, err)
	assert.Equal(t, current, status)
	assert.Empty(t, f.events(t, "g1"), "the current launch is not reported failed")
}

func TestHandleSpawn_AHigherGenerationTakesTheKeyFromAnotherNode(t *testing.T) {
	f := newLaunchEventFixture(t, binaryRegistry)
	sup := launchTrackingSupervisor{newOrderTrackingSupervisor()}
	h := f.handler(sup)
	require.NoError(t, f.store.WriteStatus(context.Background(), "g1", "a1",
		&supervisor.AgentStatusJSON{State: "running", NodeID: "other-node", LaunchID: "L1", Generation: 1, Timestamp: time.Now()}, time.Minute))

	h.handleSpawn(context.Background(), generationSpawn("replaced", "L1", 2))

	assert.Contains(t, sup.launched, "g1::a1", "a re-placement launches though another node's status was there")
	status, err := f.store.GetStatus(context.Background(), "g1", "a1")
	require.NoError(t, err)
	assert.Equal(t, int64(2), status.Generation)
	assert.Equal(t, "test-node", status.NodeID)
}

func TestHandleSpawn_StopsAHeldLowerGenerationBeforeStartingTheNew(t *testing.T) {
	f := newLaunchEventFixture(t, binaryRegistry)
	sup := launchTrackingSupervisor{newOrderTrackingSupervisor()}
	h := f.handler(sup)
	ctx := context.Background()
	first := generationSpawn("first", "L1", 1)
	first.ResponseMode = protocol.SpawnResponseModeNone
	h.handleSpawn(ctx, first)

	h.handleSpawn(ctx, generationSpawn("again", "L1", 2))

	assert.Contains(t, sup.stopped, "g1::a1", "the held lower generation is stopped")
	assert.Equal(t, int64(2), sup.generations["g1::a1"], "and the new generation runs")
	assert.Equal(t, []string{"launch:g1::a1", "stop:g1::a1", "launch:g1::a1"}, sup.callOrder)
}

func TestHandleSpawn_DropsASpawnBelowTheGenerationItHolds(t *testing.T) {
	f := newLaunchEventFixture(t, binaryRegistry)
	sup := launchTrackingSupervisor{newOrderTrackingSupervisor()}
	h := f.handler(sup)
	ctx := context.Background()
	first := generationSpawn("first", "L1", 3)
	first.ResponseMode = protocol.SpawnResponseModeNone
	h.handleSpawn(ctx, first)

	h.handleSpawn(ctx, generationSpawn("old", "L1", 2))

	assert.Contains(t, f.errorResponse(t, "old"), "generation")
	assert.Empty(t, sup.stopped, "the running higher generation is left alone")
	assert.Equal(t, int64(3), sup.generations["g1::a1"])
}

// The scheduler answers a failure with a new generation; a resend of the failed generation does
// not start it again.
func TestHandleSpawn_DoesNotRestartAFailedGeneration(t *testing.T) {
	f := newLaunchEventFixture(t, binaryRegistry)
	sup := launchTrackingSupervisor{newOrderTrackingSupervisor()}
	h := f.handler(sup)
	require.NoError(t, f.store.WriteStatus(context.Background(), "g1", "a1",
		&supervisor.AgentStatusJSON{State: "failed", NodeID: "test-node", LaunchID: "L1", Generation: 2, Reason: "crash_loop", Timestamp: time.Now()}, time.Minute))

	h.handleSpawn(context.Background(), generationSpawn("resend", "L1", 2))

	f.errorResponse(t, "resend")
	assert.Empty(t, sup.launched)
}

func TestHandleSpawn_StatusesCarryTheGeneration(t *testing.T) {
	f := newLaunchEventFixture(t, binaryRegistry)
	sup := &scriptedSupervisor{err: assert.AnError}
	h := f.handler(sup)
	h.handleSpawn(context.Background(), generationSpawn("r-gen", "L-gen", 7))
	f.errorResponse(t, "r-gen")

	f.store.mu.Lock()
	defer f.store.mu.Unlock()
	require.NotEmpty(t, f.store.history)
	for _, status := range f.store.history {
		assert.Equal(t, int64(7), status.Generation, status.State)
	}
	require.Len(t, sup.launches, 1)
	assert.Equal(t, int64(7), sup.launches[0].Generation)
}
