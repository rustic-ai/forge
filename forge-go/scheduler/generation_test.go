package scheduler

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/rustic-ai/forge/forge-go/supervisor"
)

// One generation per launch, minted by the leader (agent-state-authority.md): a retry after an
// observed failure, a move to an untried node and a re-placement off a dead node each get a new
// generation, written into the placement row in place; a resend after silence keeps the launch
// and the generation and goes only to the placement's node. Nothing goes back through intake.

func generationPayload(t *testing.T, launchID string, generation int64) []byte {
	t.Helper()
	b, err := json.Marshal(protocol.SpawnRequest{
		RequestID: "r", GuildID: "g1", AgentSpec: protocol.AgentSpec{ID: "a1"},
		LaunchID: launchID, Generation: generation,
	})
	require.NoError(t, err)
	return b
}

func newGenerationFixture(t *testing.T, nodes ...string) *launchFixture {
	t.Helper()
	config := DefaultReconcilerConfig()
	config.RetryBackoff = []time.Duration{0}
	f := newLaunchFixture(config)
	for _, n := range nodes {
		f.node(n)
	}
	return f
}

func spawnsTo(t *testing.T, f *launchFixture, queue string) []protocol.SpawnRequest {
	t.Helper()
	var out []protocol.SpawnRequest
	for _, msg := range f.pusher.Messages() {
		require.NotEqual(t, "forge:control:requests", msg.QueueKey, "nothing goes back through intake")
		var wrapper struct {
			Command string `json:"command"`
		}
		require.NoError(t, json.Unmarshal(msg.Payload, &wrapper))
		if msg.QueueKey == queue && wrapper.Command == "spawn" {
			out = append(out, pushedSpawn(t, msg))
		}
	}
	return out
}

func TestObservedFailure_RetriesInItsRowWithANewGeneration(t *testing.T) {
	f := newGenerationFixture(t, "n1")
	f.place(AgentPlacement{GuildID: "g1", AgentID: "a1", NodeID: "n1", State: SpawnAcknowledged, LaunchID: launchA,
		Generation: 1, Attempts: 1, DispatchedAt: time.Now(), AckedAt: time.Now(), Payload: generationPayload(t, launchA, 1)})
	f.status("g1", "a1", supervisor.AgentStatusJSON{State: "failed", NodeID: "n1", LaunchID: launchA, Generation: 1, Reason: "agent_init_failed"})

	f.r.reconcileStatuses(context.Background())
	p, ok := f.pm.Find("g1", "a1")
	require.True(t, ok, "the placement stays in its row")
	assert.Equal(t, int64(2), p.Generation)
	assert.Equal(t, launchA, p.LaunchID)

	f.r.reconcileAccepted(context.Background())
	spawns := spawnsTo(t, f, "forge:control:node:n1")
	require.Len(t, spawns, 1)
	assert.Equal(t, int64(2), spawns[0].Generation)
	assert.Equal(t, launchA, spawns[0].LaunchID)
}

func TestSilence_ResendsTheSameGenerationToTheSameNode(t *testing.T) {
	f := newGenerationFixture(t, "n1", "n2")
	f.place(AgentPlacement{GuildID: "g1", AgentID: "a1", NodeID: "n1", State: SpawnDispatched, LaunchID: launchA,
		Generation: 1, Attempts: 1, DispatchedAt: time.Now().Add(-time.Hour), Payload: generationPayload(t, launchA, 1)})

	f.r.reconcileStaleDispatches(context.Background())
	f.r.processDueRetries(context.Background())

	spawns := spawnsTo(t, f, "forge:control:node:n1")
	require.Len(t, spawns, 1, "the resend goes to the placement's node")
	assert.Equal(t, int64(1), spawns[0].Generation)
	assert.Equal(t, launchA, spawns[0].LaunchID)
	assert.Empty(t, spawnsTo(t, f, "forge:control:node:n2"))
	p, _ := f.pm.Find("g1", "a1")
	assert.Equal(t, int64(1), p.Generation, "no generation was minted")
	assert.Equal(t, 2, p.Attempts, "the resend still counts against the attempt budget")
}

func TestSilence_ResendToANodeThatIsGoneIsReplacedWithANewGeneration(t *testing.T) {
	f := newGenerationFixture(t, "n2")
	f.place(AgentPlacement{GuildID: "g1", AgentID: "a1", NodeID: "n1", State: SpawnDispatched, LaunchID: launchA,
		Generation: 1, Attempts: 1, DispatchedAt: time.Now().Add(-time.Hour), Payload: generationPayload(t, launchA, 1)})

	f.r.reconcileStaleDispatches(context.Background())
	f.r.processDueRetries(context.Background())
	f.r.reconcileAccepted(context.Background())

	spawns := spawnsTo(t, f, "forge:control:node:n2")
	require.Len(t, spawns, 1)
	assert.Equal(t, int64(2), spawns[0].Generation)
}

func TestClassNotFound_MovesToAnUntriedNodeWithANewGeneration(t *testing.T) {
	f := newGenerationFixture(t, "n1", "n2")
	f.place(AgentPlacement{GuildID: "g1", AgentID: "a1", NodeID: "n1", State: SpawnAcknowledged, LaunchID: launchA,
		Generation: 1, Attempts: 1, DispatchedAt: time.Now(), AckedAt: time.Now(), Payload: generationPayload(t, launchA, 1)})
	f.status("g1", "a1", supervisor.AgentStatusJSON{State: "failed", NodeID: "n1", LaunchID: launchA, Generation: 1,
		Reason: "agent_class_not_found", Terminal: true})

	f.r.reconcileStatuses(context.Background())

	spawns := spawnsTo(t, f, "forge:control:node:n2")
	require.Len(t, spawns, 1)
	assert.Equal(t, int64(2), spawns[0].Generation)
}

// A status of another generation of the same launch says nothing about the current placement.
func TestStatusOfAnotherGenerationIsIgnored(t *testing.T) {
	f := newGenerationFixture(t, "n1")
	f.place(AgentPlacement{GuildID: "g1", AgentID: "a1", NodeID: "n1", State: SpawnAcknowledged, LaunchID: launchA,
		Generation: 2, Attempts: 1, DispatchedAt: time.Now(), AckedAt: time.Now(), Payload: generationPayload(t, launchA, 2)})
	f.status("g1", "a1", supervisor.AgentStatusJSON{State: "failed", NodeID: "n1", LaunchID: launchA, Generation: 1, Reason: "crash_loop", Terminal: true})

	f.r.reconcileStatuses(context.Background())
	p, _ := f.pm.Find("g1", "a1")
	assert.Equal(t, SpawnAcknowledged, p.State, "an old generation's failure does not fail the launch")

	f.status("g1", "a1", supervisor.AgentStatusJSON{State: "running", NodeID: "n1", LaunchID: launchA, Generation: 1})
	f.r.reconcileStatuses(context.Background())
	p, _ = f.pm.Find("g1", "a1")
	assert.Equal(t, SpawnAcknowledged, p.State, "an old generation's running status does not mark this one running")
}
