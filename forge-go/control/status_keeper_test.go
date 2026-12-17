package control

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rustic-ai/forge/forge-go/nodestate"
	"github.com/rustic-ai/forge/forge-go/supervisor"
)

func keeperHandler(t *testing.T) (*ControlQueueHandler, *historyStatusStore) {
	t.Helper()
	f := newLaunchEventFixture(t, binaryRegistry)
	return f.handler(&scriptedSupervisor{}), f.store
}

// A launch in the inventory whose status is gone gets one, built from its listing.
func TestKeepStatuses_WritesTheStatusOfAListedLaunch(t *testing.T) {
	h, store := keeperHandler(t)
	h.KeepStatuses(context.Background(), []nodestate.RunningLaunch{
		{GuildID: "g1", AgentID: "a1", LaunchID: "L1", Generation: 3, State: nodestate.StateRunning, PID: 42},
	})
	st, err := store.GetStatus(context.Background(), "g1", "a1")
	require.NoError(t, err)
	require.NotNil(t, st)
	assert.Equal(t, "running", st.State)
	assert.Equal(t, "L1", st.LaunchID)
	assert.Equal(t, int64(3), st.Generation)
	assert.Equal(t, 42, st.PID)
	assert.Equal(t, "test-node", st.NodeID)
}

// The stored status of the same launch, generation and state is written again as it is, so what
// the inventory doesn't carry (a failure's message and terminal flag) survives.
func TestKeepStatuses_KeepsTheStoredStatusOfTheSameLaunch(t *testing.T) {
	h, store := keeperHandler(t)
	ctx := context.Background()
	failed := &supervisor.AgentStatusJSON{State: "failed", LaunchID: "L1", Generation: 3, Reason: "crash_loop",
		Terminal: true, Message: "exited 3 times", Attempt: 2, Timestamp: time.Now().Add(-time.Minute)}
	_, err := store.PutStatusGuarded(ctx, "g1", "a1", failed, supervisor.StatusTTL)
	require.NoError(t, err)

	h.KeepStatuses(ctx, []nodestate.RunningLaunch{
		{GuildID: "g1", AgentID: "a1", LaunchID: "L1", Generation: 3, State: nodestate.StateFailed, Reason: "crash_loop"},
	})
	st, err := store.GetStatus(ctx, "g1", "a1")
	require.NoError(t, err)
	assert.Equal(t, "exited 3 times", st.Message)
	assert.True(t, st.Terminal)
	assert.Equal(t, 2, st.Attempt)
	assert.True(t, st.Timestamp.After(failed.Timestamp), "the status is written again, not left to lapse")
	assert.Len(t, store.states(), 2)
}

// A fenced launch's status is left to lapse, and a status of a higher generation is never replaced.
func TestKeepStatuses_SkipsFencedLaunchesAndLowerGenerations(t *testing.T) {
	h, store := keeperHandler(t)
	ctx := context.Background()
	_, err := store.PutStatusGuarded(ctx, "g1", "a2", &supervisor.AgentStatusJSON{State: "running", LaunchID: "L9", Generation: 9}, supervisor.StatusTTL)
	require.NoError(t, err)

	h.KeepStatuses(ctx, []nodestate.RunningLaunch{
		{GuildID: "g1", AgentID: "a1", LaunchID: "L1", Generation: 3, State: nodestate.StateFenced},
		{GuildID: "g1", AgentID: "a2", LaunchID: "L2", Generation: 2, State: nodestate.StateRunning},
	})
	st, err := store.GetStatus(ctx, "g1", "a1")
	require.NoError(t, err)
	assert.Nil(t, st)
	st, err = store.GetStatus(ctx, "g1", "a2")
	require.NoError(t, err)
	assert.Equal(t, "L9", st.LaunchID)
}
