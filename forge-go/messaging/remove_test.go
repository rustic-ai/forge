package messaging_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/nats-io/nats.go"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rustic-ai/forge/forge-go/messaging"
	"github.com/rustic-ai/forge/forge-go/protocol"
)

func removeTestIDs(t *testing.T, n int) []uint64 {
	t.Helper()
	gen, err := protocol.NewGemstoneGenerator(1)
	require.NoError(t, err)
	out := make([]uint64, n)
	for i := range out {
		id, err := gen.Generate(protocol.PriorityNormal)
		require.NoError(t, err)
		out[i] = id.ToInt()
	}
	return out
}

func messageIDs(msgs []protocol.Message) []uint64 {
	out := []uint64{}
	for _, m := range msgs {
		out = append(out, m.ID)
	}
	return out
}

func TestRedisRemoveMessage(t *testing.T) {
	mr, err := miniredis.Run()
	require.NoError(t, err)
	defer mr.Close()
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	defer func() { _ = rdb.Close() }()
	backend := messaging.NewClient(rdb)
	ctx := context.Background()

	ids := removeTestIDs(t, 3)
	for _, id := range ids[:2] {
		msg := protocol.NewMessage()
		msg.ID = id
		require.NoError(t, backend.PublishMessage(ctx, "org-1", "guild_inbox:svc", &msg))
	}
	// A message as rustic-ai stores it: its own JSON, a float score.
	gemstone, err := protocol.ParseGemstoneID(ids[2])
	require.NoError(t, err)
	pythonJSON := fmt.Sprintf(`{"id": %d, "sender": {"id": "envoy"}, "format": "x.Request", "payload": {}, "extra_field": 1}`, ids[2])
	require.NoError(t, rdb.ZAdd(ctx, "org-1:guild_inbox:svc", redis.Z{Score: float64(gemstone.Timestamp), Member: pythonJSON}).Err())
	require.NoError(t, rdb.Set(ctx, fmt.Sprintf("msg:org-1:%d", ids[2]), pythonJSON, 0).Err())

	require.NoError(t, backend.RemoveMessage(ctx, "org-1", "guild_inbox:svc", ids[0]))
	require.NoError(t, backend.RemoveMessage(ctx, "org-1", "guild_inbox:svc", ids[2]))

	members, err := rdb.ZRange(ctx, "org-1:guild_inbox:svc", 0, -1).Result()
	require.NoError(t, err)
	require.Len(t, members, 1)
	left, err := backend.GetMessagesForTopic(ctx, "org-1", "guild_inbox:svc")
	require.NoError(t, err)
	assert.Equal(t, []uint64{ids[1]}, messageIDs(left))
	assert.False(t, mr.Exists(fmt.Sprintf("msg:org-1:%d", ids[0])))
	assert.False(t, mr.Exists(fmt.Sprintf("msg:org-1:%d", ids[2])))
	assert.True(t, mr.Exists(fmt.Sprintf("msg:org-1:%d", ids[1])))

	// Removing again, or a message never stored, is no error.
	require.NoError(t, backend.RemoveMessage(ctx, "org-1", "guild_inbox:svc", ids[0]))
	require.NoError(t, backend.RemoveMessage(ctx, "org-1", "guild_inbox:other", ids[1]))
}

func TestNATSRemoveMessage(t *testing.T) {
	s := startInProcessNATSServer(t)
	nc, err := nats.Connect(s.ClientURL())
	require.NoError(t, err)
	defer func() { _ = nc.Drain() }()
	backend, err := messaging.NewNATSBackend(nc)
	require.NoError(t, err)
	ctx := context.Background()

	ids := removeTestIDs(t, 3)
	for _, id := range ids {
		msg := protocol.NewMessage()
		msg.ID = id
		require.NoError(t, backend.PublishMessage(ctx, "org-1", "guild_inbox:svc", &msg))
	}

	require.NoError(t, backend.RemoveMessage(ctx, "org-1", "guild_inbox:svc", ids[1]))

	left, err := backend.GetMessagesForTopic(ctx, "org-1", "guild_inbox:svc")
	require.NoError(t, err)
	assert.ElementsMatch(t, []uint64{ids[0], ids[2]}, messageIDs(left))
	since, err := backend.GetMessagesSince(ctx, "org-1", "guild_inbox:svc", 0)
	require.NoError(t, err)
	assert.ElementsMatch(t, []uint64{ids[0], ids[2]}, messageIDs(since))
	byID, err := backend.GetMessagesByID(ctx, "org-1", []uint64{ids[1]})
	require.NoError(t, err)
	assert.Empty(t, byID)

	require.NoError(t, backend.RemoveMessage(ctx, "org-1", "guild_inbox:svc", ids[1]))
	require.NoError(t, backend.RemoveMessage(ctx, "org-1", "guild_inbox:other", ids[0]))
}
