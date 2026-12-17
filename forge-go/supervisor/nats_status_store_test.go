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

	written, err := store.PutStatusGuarded(ctx, guildID, agentID, &AgentStatusJSON{
		State: "running", NodeID: "node-1", PID: 1234, Timestamp: time.Now(), LaunchID: "L1", Generation: 3,
	}, 30*time.Second)
	require.NoError(t, err)
	require.True(t, written)

	status, err = store.GetStatus(ctx, guildID, agentID)
	require.NoError(t, err)
	require.NotNil(t, status)
	assert.Equal(t, "running", status.State)
	assert.Equal(t, "node-1", status.NodeID)
	assert.Equal(t, 1234, status.PID)
	assert.Equal(t, int64(3), status.Generation)
}

// A bucket an older Forge created has no per-message TTLs; opening the store updates it, and its
// statuses then expire by the store's own clock.
func TestNATSAgentStatusStore_UpdatesAnOlderBucketToPerMessageTTLs(t *testing.T) {
	nc := startNATSForSupervisor(t)
	js, err := nc.JetStream()
	require.NoError(t, err)
	legacy, err := js.CreateKeyValue(&nats.KeyValueConfig{Bucket: agentStatusKVBucket, TTL: 300 * time.Second})
	require.NoError(t, err)
	raw, err := json.Marshal(&AgentStatusJSON{State: "running", Timestamp: time.Now()})
	require.NoError(t, err)
	_, err = legacy.Put(statusKVKey("guild-old", "agent-old"), raw)
	require.NoError(t, err)

	store, err := NewNATSAgentStatusStore(nc)
	require.NoError(t, err)
	ctx := context.Background()

	old, err := store.GetStatus(ctx, "guild-old", "agent-old")
	require.NoError(t, err)
	require.NotNil(t, old, "an entry written before the update is still read")

	written, err := store.PutStatusGuarded(ctx, "guild-old", "agent-old",
		&AgentStatusJSON{State: "running", LaunchID: "L1", Generation: 1, Timestamp: time.Now()}, time.Second)
	require.NoError(t, err)
	require.True(t, written)
	time.Sleep(2500 * time.Millisecond)
	gone, err := store.GetStatus(ctx, "guild-old", "agent-old")
	require.NoError(t, err)
	assert.Nil(t, gone, "a status written after the update expires by its TTL")

	again, err := NewNATSAgentStatusStore(nc)
	require.NoError(t, err, "opening the updated bucket again works")
	_ = again
}

func TestNATSAgentStatusStore_Delete(t *testing.T) {
	nc := startNATSForSupervisor(t)
	store, err := NewNATSAgentStatusStore(nc)
	require.NoError(t, err)

	ctx := context.Background()
	guildID, agentID := "guild-del", "agent-del"

	err = testWriteStatus(ctx, store, guildID, agentID, &AgentStatusJSON{State: "running", Timestamp: time.Now()}, 30*time.Second)
	require.NoError(t, err)

	err = testDeleteStatus(ctx, store, guildID, agentID)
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
	err = testDeleteStatus(ctx, store, "guild-none", "agent-none")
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
	err = testWriteStatus(ctx, store, guildID, agentID, &AgentStatusJSON{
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
	err = testDeleteStatus(ctx, store, guildID, agentID)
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
		err = testWriteStatus(ctx, store, guildID, agentID, &AgentStatusJSON{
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
		require.NoError(t, testWriteStatus(ctx, store, entry[0], entry[1], &AgentStatusJSON{State: "running", Timestamp: time.Now()}, 30*time.Second))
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
	require.NoError(t, testWriteStatus(ctx, store, "guild-1", "todo_agent", &AgentStatusJSON{State: "running", Timestamp: time.Now()}, 30*time.Second))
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
