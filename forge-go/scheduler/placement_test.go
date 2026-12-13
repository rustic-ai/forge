package scheduler

import (
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rustic-ai/forge/forge-go/protocol"
)

func TestAccept_MintsAGenerationPerLaunch(t *testing.T) {
	pm := NewPlacementMap()
	first, err := pm.Accept("g1", "a1", spawnPayload(t, "g1", "a1", launchA, 0), false)
	require.NoError(t, err)
	assert.Equal(t, SpawnAccepted, first.State)
	assert.Equal(t, int64(1), first.Generation)
	assert.Equal(t, int64(1), spawnGeneration(first.Payload), "the payload carries the generation")

	second, err := pm.Accept("g1", "a1", spawnPayload(t, "g1", "a1", launchB, 0), false)
	require.NoError(t, err)
	assert.Equal(t, int64(2), second.Generation)
	assert.Equal(t, launchB, second.LaunchID)
	assert.Equal(t, 0, second.Attempts, "a new launch starts a fresh budget")
}

func TestMarkDispatched_CountsAttemptsAndRecordsTheStamp(t *testing.T) {
	pm := NewPlacementMap()
	accept(t, pm, "g1", "a1", launchA)
	assert.Equal(t, 1, dispatched(t, pm, "g1", "a1", "node1"))

	entry := mustFind(t, pm, "g1", "a1")
	assert.Equal(t, SpawnDispatched, entry.State)
	assert.Equal(t, "node1", entry.NodeID)
	assert.Equal(t, "inc-node1", entry.NodeIncarnation, "the incarnation the send was stamped with")
	assert.Equal(t, int64(1), entry.NodeEpoch)
	assert.False(t, entry.DispatchedAt.IsZero())
	_, attempt := spawnLaunch(entry.Payload)
	assert.Equal(t, 1, attempt, "the payload carries the attempt")

	assert.Equal(t, 2, dispatched(t, pm, "g1", "a1", "node2"))
	assert.Equal(t, "node2", mustFind(t, pm, "g1", "a1").NodeID)
}

// A resend of row 16a or row 4 keeps the attempt count.
func TestMarkDispatched_AResendCountsNoAttempt(t *testing.T) {
	pm := NewPlacementMap()
	p := accept(t, pm, "g1", "a1", launchA)
	dispatched(t, pm, "g1", "a1", "node1")
	entry, err := pm.MarkDispatched("g1", "a1", launchA, p.Generation, "node1",
		protocol.CommandStamp{NodeIncarnation: "inc-node1", NodeEpoch: 2}, false, SpawnDispatched)
	require.NoError(t, err)
	assert.Equal(t, 1, entry.Attempts)
	assert.Equal(t, int64(2), entry.NodeEpoch)
}

// A dispatch is a compare-and-swap on the placement's launch, generation and state: it can't bring
// back a stopped launch, send a replaced generation, or send one placement twice.
func TestMarkDispatched_RefusesAPlacementThatChanged(t *testing.T) {
	stamp := protocol.CommandStamp{NodeIncarnation: "inc-node1", NodeEpoch: 1}
	t.Run("stopped", func(t *testing.T) {
		pm := NewPlacementMap()
		p := accept(t, pm, "g1", "a1", launchA)
		_, ok, err := pm.Tombstone("g1", "a1", launchA)
		require.NoError(t, err)
		require.True(t, ok)
		_, err = pm.MarkDispatched("g1", "a1", launchA, p.Generation, "node1", stamp, true, SpawnAccepted)
		assert.ErrorIs(t, err, ErrPlacementChanged)
		_, placed := pm.Find("g1", "a1")
		assert.False(t, placed, "the stopped launch stays stopped")
	})
	t.Run("another launch", func(t *testing.T) {
		pm := NewPlacementMap()
		p := accept(t, pm, "g1", "a1", launchA)
		accept(t, pm, "g1", "a1", launchB)
		_, err := pm.MarkDispatched("g1", "a1", launchA, p.Generation, "node1", stamp, true, SpawnAccepted)
		assert.ErrorIs(t, err, ErrPlacementChanged)
	})
	t.Run("another generation", func(t *testing.T) {
		pm := NewPlacementMap()
		p := accept(t, pm, "g1", "a1", launchA)
		_, ok := pm.Replace("g1", "a1", launchA, nil, time.Now(), launchFailure{Reason: "exec_failed"})
		require.True(t, ok)
		_, err := pm.MarkDispatched("g1", "a1", launchA, p.Generation, "node1", stamp, true, SpawnAccepted)
		assert.ErrorIs(t, err, ErrPlacementChanged)
	})
	t.Run("already dispatched", func(t *testing.T) {
		pm := NewPlacementMap()
		p := accept(t, pm, "g1", "a1", launchA)
		_, err := pm.MarkDispatched("g1", "a1", launchA, p.Generation, "node1", stamp, true, SpawnAccepted)
		require.NoError(t, err)
		_, err = pm.MarkDispatched("g1", "a1", launchA, p.Generation, "node2", stamp, true, SpawnAccepted)
		assert.ErrorIs(t, err, ErrPlacementChanged)
		assert.Equal(t, "node1", mustFind(t, pm, "g1", "a1").NodeID)
	})
}

func TestMarkAcknowledgedOnAndRunningOn(t *testing.T) {
	pm := NewPlacementMap()
	accept(t, pm, "g1", "a1", launchA)
	dispatched(t, pm, "g1", "a1", "node1")
	dispatched(t, pm, "g1", "a1", "node1")
	require.NoError(t, pm.MarkAcknowledgedOn("g1", "a1", launchA, "inc", 3, true))
	entry := mustFind(t, pm, "g1", "a1")
	assert.Equal(t, SpawnAcknowledged, entry.State)
	assert.False(t, entry.AckedAt.IsZero())
	assert.False(t, entry.PreparingSince.IsZero(), "this leader's clock times the preparation")

	require.NoError(t, pm.MarkRunningOn("g1", "a1", launchA, "inc", 3))
	entry = mustFind(t, pm, "g1", "a1")
	assert.Equal(t, SpawnRunning, entry.State)
	assert.Equal(t, 0, entry.Attempts, "a launch that ran gets a fresh budget")
	assert.Equal(t, int64(3), entry.NodeEpoch)
	_, carried := spawnLaunch(entry.Payload)
	assert.Equal(t, 0, carried)
}

func TestGetStaleDispatches(t *testing.T) {
	pm := NewPlacementMap()

	// Inject entries with old DispatchedAt via direct map manipulation
	pm.mu.Lock()
	pm.placements["g1:stale"] = AgentPlacement{
		GuildID:      "g1",
		AgentID:      "stale",
		NodeID:       "node1",
		State:        SpawnDispatched,
		DispatchedAt: time.Now().Add(-60 * time.Second),
		Attempts:     1,
	}
	pm.placements["g1:fresh"] = AgentPlacement{
		GuildID:      "g1",
		AgentID:      "fresh",
		NodeID:       "node1",
		State:        SpawnDispatched,
		DispatchedAt: time.Now(),
		Attempts:     1,
	}
	pm.placements["g1:acked"] = AgentPlacement{
		GuildID:      "g1",
		AgentID:      "acked",
		NodeID:       "node1",
		State:        SpawnAcknowledged,
		DispatchedAt: time.Now().Add(-60 * time.Second),
		AckedAt:      time.Now().Add(-60 * time.Second),
		Attempts:     1,
	}
	pm.mu.Unlock()

	stale := pm.GetStaleDispatches(30 * time.Second)
	require.Len(t, stale, 1)
	assert.Equal(t, "stale", stale[0].AgentID)
}

func TestGetStaleAcks(t *testing.T) {
	pm := NewPlacementMap()

	pm.mu.Lock()
	pm.placements["g1:stale-ack"] = AgentPlacement{
		GuildID: "g1",
		AgentID: "stale-ack",
		NodeID:  "node1",
		State:   SpawnAcknowledged,
		AckedAt: time.Now().Add(-120 * time.Second),
	}
	pm.placements["g1:fresh-ack"] = AgentPlacement{
		GuildID: "g1",
		AgentID: "fresh-ack",
		NodeID:  "node1",
		State:   SpawnAcknowledged,
		AckedAt: time.Now(),
	}
	pm.placements["g1:running"] = AgentPlacement{
		GuildID: "g1",
		AgentID: "running",
		NodeID:  "node1",
		State:   SpawnRunning,
	}
	pm.mu.Unlock()

	stale := pm.GetStaleAcks(60 * time.Second)
	require.Len(t, stale, 1)
	assert.Equal(t, "stale-ack", stale[0].AgentID)
}

func TestGetFailedOlderThan(t *testing.T) {
	pm := NewPlacementMap()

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

	old := pm.GetFailedOlderThan(5 * time.Minute)
	require.Len(t, old, 1)
	assert.Equal(t, "old-fail", old[0].AgentID)
}

func TestPlace_BackwardCompat(t *testing.T) {
	pm := NewPlacementMap()
	require.NoError(t, pm.Place("g1", "a1", "node1", []byte(`{}`)))

	entry, ok := pm.Find("g1", "a1")
	require.True(t, ok)
	assert.Equal(t, SpawnDispatched, entry.State)
	assert.False(t, entry.DispatchedAt.IsZero())
	assert.Equal(t, entry.PlacedAt, entry.DispatchedAt)
	assert.Equal(t, 1, entry.Attempts)
}

func TestConcurrentAcceptAndDispatch(t *testing.T) {
	pm := NewPlacementMap()
	var wg sync.WaitGroup

	for i := 0; i < 100; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			agentID := "agent-" + string(rune('a'+idx%26))
			p, err := pm.Accept("g1", agentID, nil, false)
			if err != nil {
				t.Error(err)
				return
			}
			// A concurrent accept of the same agent may replace it first.
			_, _ = pm.MarkDispatched("g1", agentID, p.LaunchID, p.Generation, "node1", protocol.CommandStamp{}, true, SpawnAccepted)
		}(i)
	}

	wg.Wait()
	_, ok := pm.Find("g1", "agent-a")
	assert.True(t, ok)
}

// accept places a new launch of the agent, as intake does.
func accept(t *testing.T, pm *PlacementMap, guildID, agentID, launchID string) AgentPlacement {
	t.Helper()
	p, err := pm.Accept(guildID, agentID, spawnPayload(t, guildID, agentID, launchID, 0), false)
	require.NoError(t, err)
	return p
}

// dispatched sends the agent's placement to nodeID, counting an attempt, stamped as from a record
// of incarnation "inc-<node>" and epoch 1, and returns its attempt count.
func dispatched(t *testing.T, pm *PlacementMap, guildID, agentID, nodeID string) int {
	t.Helper()
	p := mustFind(t, pm, guildID, agentID)
	entry, err := pm.MarkDispatched(guildID, agentID, p.LaunchID, p.Generation, nodeID,
		protocol.CommandStamp{NodeIncarnation: "inc-" + nodeID, NodeEpoch: 1}, true,
		SpawnAccepted, SpawnDispatched, SpawnAcknowledged, SpawnRetryWait)
	require.NoError(t, err)
	return entry.Attempts
}
