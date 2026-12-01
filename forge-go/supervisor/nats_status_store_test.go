package supervisor

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	natsserver "github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func startNATSForSupervisor(t *testing.T) *nats.Conn {
	t.Helper()
	opts := &natsserver.Options{
		Port:      -1,
		JetStream: true,
		StoreDir:  t.TempDir(),
	}
	s, err := natsserver.NewServer(opts)
	require.NoError(t, err)
	go s.Start()
	if !s.ReadyForConnections(5 * time.Second) {
		t.Fatal("in-process NATS server not ready within 5s")
	}
	t.Cleanup(func() { s.Shutdown() })

	nc, err := nats.Connect(s.ClientURL())
	require.NoError(t, err)
	t.Cleanup(func() { nc.Close() })
	return nc
}

func TestNATSAgentStatusStore_WriteGet(t *testing.T) {
	nc := startNATSForSupervisor(t)
	store, err := NewNATSAgentStatusStore(nc)
	require.NoError(t, err)

	ctx := context.Background()
	guildID, agentID := "guild-1", "agent-1"

	// Not found returns (nil, nil)
	status, err := store.GetStatus(ctx, guildID, agentID)
	require.NoError(t, err)
	assert.Nil(t, status)

	// Write and get back
	writtenStatus := &AgentStatusJSON{
		State:     "running",
		NodeID:    "node-1",
		PID:       1234,
		Timestamp: time.Now(),
	}
	err = store.WriteStatus(ctx, guildID, agentID, writtenStatus, 30*time.Second)
	require.NoError(t, err)
	assert.Nil(t, writtenStatus.ExpiresAt, "WriteStatus must not mutate its caller's status")

	status, err = store.GetStatus(ctx, guildID, agentID)
	require.NoError(t, err)
	require.NotNil(t, status)
	assert.Equal(t, "running", status.State)
	assert.Equal(t, "node-1", status.NodeID)
	assert.Equal(t, 1234, status.PID)
	require.NotNil(t, status.ExpiresAt)
	assert.WithinDuration(t, time.Now().Add(30*time.Second), *status.ExpiresAt, time.Second)
}

func TestNATSAgentStatusStore_Refresh(t *testing.T) {
	nc := startNATSForSupervisor(t)
	store, err := NewNATSAgentStatusStore(nc)
	require.NoError(t, err)

	ctx := context.Background()
	guildID, agentID := "guild-refresh", "agent-refresh"
	now := time.Now()
	store.now = func() time.Time { return now }

	err = store.WriteStatus(ctx, guildID, agentID, &AgentStatusJSON{State: "running", Timestamp: time.Now()}, 80*time.Millisecond)
	require.NoError(t, err)

	now = now.Add(40 * time.Millisecond)

	// Refresh should renew the lease and status should remain beyond the original expiry.
	err = store.RefreshStatus(ctx, guildID, agentID, 100*time.Millisecond)
	require.NoError(t, err)
	now = now.Add(50 * time.Millisecond)

	status, err := store.GetStatus(ctx, guildID, agentID)
	require.NoError(t, err)
	require.NotNil(t, status)
	assert.Equal(t, "running", status.State)
}

func TestNATSAgentStatusStore_ExpiredLeaseIsAbsent(t *testing.T) {
	nc := startNATSForSupervisor(t)
	store, err := NewNATSAgentStatusStore(nc)
	require.NoError(t, err)

	ctx := context.Background()
	guildID, agentID := "guild-expired", "agent-expired"
	now := time.Now()
	store.now = func() time.Time { return now }
	require.NoError(t, store.WriteStatus(ctx, guildID, agentID, &AgentStatusJSON{
		State: "running", Timestamp: time.Now(),
	}, 20*time.Millisecond))
	now = now.Add(21 * time.Millisecond)
	require.NoError(t, store.RefreshStatus(ctx, guildID, agentID, 30*time.Second))

	status, err := store.GetStatus(ctx, guildID, agentID)
	require.NoError(t, err)
	assert.Nil(t, status)
}

// Forge 0.8.1 and earlier wrote status without a lease in the value. During a
// rolling upgrade those entries must stay live, or the reconciler would spawn
// the agent again; refreshing one gives it a lease.
func TestNATSAgentStatusStore_StatusWithoutLeaseIsLive(t *testing.T) {
	nc := startNATSForSupervisor(t)
	store, err := NewNATSAgentStatusStore(nc)
	require.NoError(t, err)

	ctx := context.Background()
	guildID, agentID := "guild-unleased", "agent-unleased"
	raw, err := json.Marshal(&AgentStatusJSON{State: "running", Timestamp: time.Now()})
	require.NoError(t, err)
	_, err = store.kv.Put(statusKVKey(guildID, agentID), raw)
	require.NoError(t, err)

	status, err := store.GetStatus(ctx, guildID, agentID)
	require.NoError(t, err)
	require.NotNil(t, status)
	assert.Equal(t, "running", status.State)
	assert.Nil(t, status.ExpiresAt)

	require.NoError(t, store.RefreshStatus(ctx, guildID, agentID, 30*time.Second))
	status, err = store.GetStatus(ctx, guildID, agentID)
	require.NoError(t, err)
	require.NotNil(t, status)
	require.NotNil(t, status.ExpiresAt)
}

func TestNATSAgentStatusStore_ExpiredLeaseDoesNotSurviveStoreRestart(t *testing.T) {
	nc := startNATSForSupervisor(t)
	writer, err := NewNATSAgentStatusStore(nc)
	require.NoError(t, err)

	ctx := context.Background()
	guildID, agentID := "guild-restart", "agent-restart"
	now := time.Now()
	writer.now = func() time.Time { return now }
	require.NoError(t, writer.WriteStatus(ctx, guildID, agentID, &AgentStatusJSON{
		State: "running", Timestamp: time.Now(),
	}, 20*time.Millisecond))
	now = now.Add(21 * time.Millisecond)

	reader, err := NewNATSAgentStatusStore(nc)
	require.NoError(t, err)
	reader.now = func() time.Time { return now }
	status, err := reader.GetStatus(ctx, guildID, agentID)
	require.NoError(t, err)
	assert.Nil(t, status)
}

func TestNATSAgentStatusStore_RefreshNotFound(t *testing.T) {
	nc := startNATSForSupervisor(t)
	store, err := NewNATSAgentStatusStore(nc)
	require.NoError(t, err)

	ctx := context.Background()

	// Refreshing a non-existent key should not error
	err = store.RefreshStatus(ctx, "guild-none", "agent-none", 30*time.Second)
	require.NoError(t, err)
}

func TestNATSAgentStatusStore_Delete(t *testing.T) {
	nc := startNATSForSupervisor(t)
	store, err := NewNATSAgentStatusStore(nc)
	require.NoError(t, err)

	ctx := context.Background()
	guildID, agentID := "guild-del", "agent-del"

	err = store.WriteStatus(ctx, guildID, agentID, &AgentStatusJSON{State: "running", Timestamp: time.Now()}, 30*time.Second)
	require.NoError(t, err)

	err = store.DeleteStatus(ctx, guildID, agentID)
	require.NoError(t, err)

	status, err := store.GetStatus(ctx, guildID, agentID)
	require.NoError(t, err)
	assert.Nil(t, status)
}

func TestNATSAgentStatusStore_DeleteNotFound(t *testing.T) {
	nc := startNATSForSupervisor(t)
	store, err := NewNATSAgentStatusStore(nc)
	require.NoError(t, err)

	ctx := context.Background()

	// Deleting a non-existent key should not error
	err = store.DeleteStatus(ctx, "guild-none", "agent-none")
	require.NoError(t, err)
}

// TestNATSAgentStatusStore_AgentIDWithHash is a regression test for the kvSanitize fix:
// agent IDs like "guild123#manager_agent" contain '#' which is invalid in NATS KV keys.
// kvSanitize must replace it with '_' so all store operations succeed.
func TestNATSAgentStatusStore_AgentIDWithHash(t *testing.T) {
	nc := startNATSForSupervisor(t)
	store, err := NewNATSAgentStatusStore(nc)
	require.NoError(t, err)

	ctx := context.Background()
	guildID := "guild-abc123"
	agentID := "guild-abc123#manager_agent" // '#' is invalid in NATS KV keys

	// WriteStatus must succeed without error.
	err = store.WriteStatus(ctx, guildID, agentID, &AgentStatusJSON{
		State:     "running",
		NodeID:    "node-1",
		PID:       9999,
		Timestamp: time.Now(),
	}, 30*time.Second)
	require.NoError(t, err, "WriteStatus must not fail for agent IDs containing '#'")

	// GetStatus must retrieve the entry via the sanitized key.
	status, err := store.GetStatus(ctx, guildID, agentID)
	require.NoError(t, err)
	require.NotNil(t, status, "GetStatus must find entry for agent ID with '#'")
	assert.Equal(t, "running", status.State)
	assert.Equal(t, 9999, status.PID)

	// DeleteStatus must also work correctly.
	err = store.DeleteStatus(ctx, guildID, agentID)
	require.NoError(t, err)

	status, err = store.GetStatus(ctx, guildID, agentID)
	require.NoError(t, err)
	assert.Nil(t, status)
}

// TestNATSAgentStatusStore_StateTransitions verifies running→restarting→failed lifecycle.
func TestNATSAgentStatusStore_StateTransitions(t *testing.T) {
	nc := startNATSForSupervisor(t)
	store, err := NewNATSAgentStatusStore(nc)
	require.NoError(t, err)

	ctx := context.Background()
	guildID, agentID := "guild-trans", "agent-trans"

	for _, state := range []string{"running", "restarting", "failed"} {
		err = store.WriteStatus(ctx, guildID, agentID, &AgentStatusJSON{
			State: state, Timestamp: time.Now(),
		}, 30*time.Second)
		require.NoError(t, err)

		got, err := store.GetStatus(ctx, guildID, agentID)
		require.NoError(t, err)
		require.NotNil(t, got)
		assert.Equal(t, state, got.State)
	}
}

// Statuses left in an embedded NATS by a previous run must not read as live.
func TestNATSAgentStatusStore_ClearRemovesEveryStatus(t *testing.T) {
	nc := startNATSForSupervisor(t)
	store, err := NewNATSAgentStatusStore(nc)
	require.NoError(t, err)
	ctx := context.Background()

	entries := [][2]string{
		{"guild-1", "guild-1#manager_agent"},
		{"guild-1", "todo_agent"},
		{"guild-2", "guild-2#manager_agent"},
	}
	for _, entry := range entries {
		require.NoError(t, store.WriteStatus(ctx, entry[0], entry[1], &AgentStatusJSON{State: "running", Timestamp: time.Now()}, 30*time.Second))
	}

	removed, err := store.Clear(ctx)
	require.NoError(t, err)
	assert.Equal(t, len(entries), removed)
	for _, entry := range entries {
		status, err := store.GetStatus(ctx, entry[0], entry[1])
		require.NoError(t, err)
		assert.Nil(t, status, "%s/%s should be gone", entry[0], entry[1])
	}

	// The store works as before afterwards.
	require.NoError(t, store.WriteStatus(ctx, "guild-1", "todo_agent", &AgentStatusJSON{State: "running", Timestamp: time.Now()}, 30*time.Second))
	status, err := store.GetStatus(ctx, "guild-1", "todo_agent")
	require.NoError(t, err)
	require.NotNil(t, status)
	assert.Equal(t, "running", status.State)
}

func TestNATSAgentStatusStore_ClearEmptyStore(t *testing.T) {
	nc := startNATSForSupervisor(t)
	store, err := NewNATSAgentStatusStore(nc)
	require.NoError(t, err)

	removed, err := store.Clear(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 0, removed)
}
