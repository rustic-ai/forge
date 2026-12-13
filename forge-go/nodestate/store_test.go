package nodestate

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	natsserver "github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A node's lease and inventory live in one key of its own in the store, with a TTL the store
// enforces (agent-state-authority.md, "The node's lease and inventory, in the store"). The same
// contract holds for NATS and Redis.

type leaseStore struct {
	name    string
	open    func() LeaseStore     // a fresh handle on the same store, as another process has
	advance func(d time.Duration) // lets the store's own clock pass d
}

func leaseStores(t *testing.T) []leaseStore {
	t.Helper()
	mr, err := miniredis.Run()
	require.NoError(t, err)
	t.Cleanup(mr.Close)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })

	nc := startNATS(t)
	return []leaseStore{
		{name: "redis", open: func() LeaseStore { return NewRedisLeaseStore(rdb) }, advance: mr.FastForward},
		{name: "nats", open: func() LeaseStore {
			s, err := NewNATSLeaseStore(nc)
			require.NoError(t, err)
			return s
		}, advance: func(d time.Duration) { time.Sleep(d) }},
	}
}

func forEachLeaseStore(t *testing.T, run func(t *testing.T, s leaseStore)) {
	for _, s := range leaseStores(t) {
		t.Run(s.name, func(t *testing.T) { run(t, s) })
	}
}

func startNATS(t *testing.T) *nats.Conn {
	t.Helper()
	srv, err := natsserver.NewServer(&natsserver.Options{Port: -1, JetStream: true, StoreDir: t.TempDir()})
	require.NoError(t, err)
	go srv.Start()
	if !srv.ReadyForConnections(5 * time.Second) {
		t.Fatal("in-process NATS server not ready within 5s")
	}
	t.Cleanup(srv.Shutdown)
	nc, err := nats.Connect(srv.ClientURL())
	require.NoError(t, err)
	t.Cleanup(nc.Close)
	return nc
}

func rec(node, incarnation string, seq int64, launches ...RunningLaunch) *NodeRecord {
	return &NodeRecord{NodeID: node, Incarnation: incarnation, Seq: seq, ForgeVersion: "test", Running: launches}
}

func TestLease_ClaimThenRenewIsReadByEveryHandle(t *testing.T) {
	forEachLeaseStore(t, func(t *testing.T, s leaseStore) {
		ctx := context.Background()
		node := s.open()
		require.NoError(t, node.Claim(ctx, rec("n1", "i1", 1), time.Minute))
		require.NoError(t, node.Renew(ctx, rec("n1", "i1", 2, RunningLaunch{GuildID: "g", AgentID: "a", LaunchID: "L", Generation: 3, State: "running"}), time.Minute))

		got, err := s.open().List(ctx)
		require.NoError(t, err)
		require.Len(t, got, 1)
		assert.Equal(t, "i1", got[0].Incarnation)
		assert.Equal(t, int64(2), got[0].Seq)
		require.Len(t, got[0].Running, 1)
		assert.Equal(t, int64(3), got[0].Running[0].Generation)
	})
}

func TestLease_ExpiryIsTheStores(t *testing.T) {
	forEachLeaseStore(t, func(t *testing.T, s leaseStore) {
		ctx := context.Background()
		node := s.open()
		require.NoError(t, node.Claim(ctx, rec("n1", "i1", 1), 2*time.Second))
		s.advance(3500 * time.Millisecond)

		got, err := s.open().List(ctx)
		require.NoError(t, err)
		assert.Empty(t, got, "the store removed the record when its TTL passed")
		assert.ErrorIs(t, node.Renew(ctx, rec("n1", "i1", 2), time.Minute), ErrLeaseLost,
			"a node whose lease expired can't silently take it back")
	})
}

func TestLease_AnotherIncarnationTakesTheKey(t *testing.T) {
	forEachLeaseStore(t, func(t *testing.T, s leaseStore) {
		ctx := context.Background()
		old, fresh := s.open(), s.open()
		require.NoError(t, old.Claim(ctx, rec("n1", "i1", 1), time.Minute))
		require.NoError(t, fresh.Claim(ctx, rec("n1", "i2", 1), time.Minute), "a start writes unconditionally")

		assert.ErrorIs(t, old.Renew(ctx, rec("n1", "i1", 2), time.Minute), ErrLeaseLost)
		require.NoError(t, fresh.Renew(ctx, rec("n1", "i2", 2), time.Minute))
		got, err := s.open().List(ctx)
		require.NoError(t, err)
		require.Len(t, got, 1)
		assert.Equal(t, "i2", got[0].Incarnation)
	})
}

// A write whose answer was lost has landed: the node adopts it and carries on.
func TestLease_RenewAfterALostAnswerCarriesOn(t *testing.T) {
	forEachLeaseStore(t, func(t *testing.T, s leaseStore) {
		ctx := context.Background()
		node, sameNode := s.open(), s.open()
		require.NoError(t, node.Claim(ctx, rec("n1", "i1", 1), time.Minute))
		// The same incarnation writes through another handle: to this one, an answer it never got.
		require.NoError(t, sameNode.Renew(ctx, rec("n1", "i1", 2), time.Minute))
		require.NoError(t, node.Renew(ctx, rec("n1", "i1", 3), time.Minute))

		got, err := s.open().List(ctx)
		require.NoError(t, err)
		require.Len(t, got, 1)
		assert.Equal(t, int64(3), got[0].Seq)
	})
}

// Records reach readers in the order the node wrote them: a late write never replaces a later one.
func TestLease_ALateWriteNeverReplacesALaterOne(t *testing.T) {
	forEachLeaseStore(t, func(t *testing.T, s leaseStore) {
		ctx := context.Background()
		node, late := s.open(), s.open()
		require.NoError(t, node.Claim(ctx, rec("n1", "i1", 1), time.Minute))
		require.NoError(t, node.Renew(ctx, rec("n1", "i1", 5), time.Minute))
		require.NoError(t, late.Renew(ctx, rec("n1", "i1", 4), time.Minute), "superseded by the node's own later write")

		got, err := s.open().List(ctx)
		require.NoError(t, err)
		require.Len(t, got, 1)
		assert.Equal(t, int64(5), got[0].Seq)
	})
}

func TestLease_ListsEveryNode(t *testing.T) {
	forEachLeaseStore(t, func(t *testing.T, s leaseStore) {
		ctx := context.Background()
		var wg sync.WaitGroup
		for _, id := range []string{"n1", "n2", "node.with:odd/chars"} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				assert.NoError(t, s.open().Claim(ctx, rec(id, "i", 1), time.Minute))
			}()
		}
		wg.Wait()
		got, err := s.open().List(ctx)
		require.NoError(t, err)
		ids := []string{}
		for _, r := range got {
			ids = append(ids, r.NodeID)
		}
		assert.ElementsMatch(t, []string{"n1", "n2", "node.with:odd/chars"}, ids)

		one, err := s.open().Get(ctx, "node.with:odd/chars")
		require.NoError(t, err)
		require.NotNil(t, one)
		missing, err := s.open().Get(ctx, "nope")
		require.NoError(t, err)
		assert.Nil(t, missing)
	})
}
