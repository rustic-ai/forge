package supervisor

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Every status write and delete goes through one guard (agent-state-authority.md, "Guarded
// status"). The same contract holds for every store.

type guardedStore struct {
	name    string
	store   AgentStatusStore
	advance func(d time.Duration) // lets the store's own clock pass d
}

func guardedStores(t *testing.T) []guardedStore {
	t.Helper()
	mr, err := miniredis.Run()
	require.NoError(t, err)
	t.Cleanup(mr.Close)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })

	natsStore, err := NewNATSAgentStatusStore(startNATSForSupervisor(t))
	require.NoError(t, err)

	return []guardedStore{
		{name: "redis", store: NewRedisAgentStatusStore(rdb), advance: mr.FastForward},
		{name: "nats", store: natsStore, advance: func(d time.Duration) { time.Sleep(d) }},
		{name: "memory", store: newMemStatusStore(), advance: nil},
	}
}

func st(state, launch string, generation int64) *AgentStatusJSON {
	return &AgentStatusJSON{State: state, NodeID: "n1", LaunchID: launch, Generation: generation, Timestamp: time.Now().UTC()}
}

func forEachGuardedStore(t *testing.T, run func(t *testing.T, s guardedStore)) {
	for _, s := range guardedStores(t) {
		t.Run(s.name, func(t *testing.T) { run(t, s) })
	}
}

func get(t *testing.T, s AgentStatusStore) *AgentStatusJSON {
	t.Helper()
	got, err := s.GetStatus(context.Background(), "g1", "a1")
	require.NoError(t, err)
	return got
}

func put(t *testing.T, s AgentStatusStore, status *AgentStatusJSON) bool {
	t.Helper()
	written, err := s.PutStatusGuarded(context.Background(), "g1", "a1", status, time.Minute)
	require.NoError(t, err)
	return written
}

func TestPutStatusGuarded_WritesWhenAbsentOrHigherGeneration(t *testing.T) {
	forEachGuardedStore(t, func(t *testing.T, s guardedStore) {
		assert.True(t, put(t, s.store, st("starting", "L1", 1)), "an absent key is written")
		assert.True(t, put(t, s.store, st("running", "L1", 1)), "the same generation moves on")
		assert.True(t, put(t, s.store, st("starting", "L2", 2)), "a higher generation wins")
		got := get(t, s.store)
		require.NotNil(t, got)
		assert.Equal(t, "L2", got.LaunchID)
		assert.Equal(t, int64(2), got.Generation)
	})
}

func TestPutStatusGuarded_LowerGenerationCannotOverwrite(t *testing.T) {
	forEachGuardedStore(t, func(t *testing.T, s guardedStore) {
		require.True(t, put(t, s.store, st("running", "L2", 2)))
		assert.False(t, put(t, s.store, st("running", "L1", 1)), "a lower generation is refused")
		assert.Equal(t, "L2", get(t, s.store).LaunchID)
	})
}

func TestPutStatusGuarded_FailedIsNotOverwrittenByTheSameGeneration(t *testing.T) {
	forEachGuardedStore(t, func(t *testing.T, s guardedStore) {
		require.True(t, put(t, s.store, st("failed", "L1", 1)))
		assert.False(t, put(t, s.store, st("running", "L1", 1)), "running does not overwrite failed of its generation")
		failedAgain := st("failed", "L1", 1)
		failedAgain.Reason = "crash_loop"
		assert.True(t, put(t, s.store, failedAgain), "a failed status may replace a failed one")
		assert.Equal(t, "failed", get(t, s.store).State)
		assert.True(t, put(t, s.store, st("starting", "L2", 2)), "a higher generation still wins")
	})
}

func TestDeleteStatusGuarded_DeletesOnlyItsOwnLaunchAndGeneration(t *testing.T) {
	forEachGuardedStore(t, func(t *testing.T, s guardedStore) {
		ctx := context.Background()
		require.True(t, put(t, s.store, st("running", "L2", 2)))

		deleted, err := s.store.DeleteStatusGuarded(ctx, "g1", "a1", "L1", 1)
		require.NoError(t, err)
		assert.False(t, deleted, "a stale copy can't delete the current status")
		deleted, err = s.store.DeleteStatusGuarded(ctx, "g1", "a1", "L2", 1)
		require.NoError(t, err)
		assert.False(t, deleted, "the same launch at another generation can't delete it either")
		require.NotNil(t, get(t, s.store))

		deleted, err = s.store.DeleteStatusGuarded(ctx, "g1", "a1", "L2", 2)
		require.NoError(t, err)
		assert.True(t, deleted)
		assert.Nil(t, get(t, s.store))

		deleted, err = s.store.DeleteStatusGuarded(ctx, "g1", "a1", "L2", 2)
		require.NoError(t, err)
		assert.False(t, deleted, "deleting an absent key deletes nothing")
	})
}

// Expiry is the store's own: a reader never judges a present status by its clock, and an entry
// past its TTL is gone.
func TestStatusExpiryIsTheStores(t *testing.T) {
	forEachGuardedStore(t, func(t *testing.T, s guardedStore) {
		if s.advance == nil {
			t.Skip("the in-memory store has no clock")
		}
		ctx := context.Background()
		stale := st("running", "L1", 1)
		stale.Timestamp = time.Now().Add(-time.Hour) // written by a node whose clock is an hour behind
		written, err := s.store.PutStatusGuarded(ctx, "g1", "a1", stale, 2*time.Second)
		require.NoError(t, err)
		require.True(t, written)
		require.NotNil(t, get(t, s.store), "a present status is live whatever its writer's clock says")

		s.advance(3500 * time.Millisecond)
		assert.Nil(t, get(t, s.store), "the store removed the status after its TTL")
		assert.True(t, put(t, s.store, st("running", "L1", 1)), "a lapsed status can be written again")
	})
}

// A store takes whatever TTL its caller gives: NATS counts per-message TTLs in whole seconds, so
// it rounds a shorter one up, never refusing the write.
func TestPutStatusGuarded_TakesASubSecondTTL(t *testing.T) {
	forEachGuardedStore(t, func(t *testing.T, s guardedStore) {
		if s.advance == nil {
			t.Skip("the in-memory store has no clock")
		}
		written, err := s.store.PutStatusGuarded(context.Background(), "g1", "a1", st("running", "L1", 1), 20*time.Millisecond)
		require.NoError(t, err)
		require.True(t, written)
		s.advance(2500 * time.Millisecond)
		assert.Nil(t, get(t, s.store), "the status still expires")
	})
}

// Writers racing on one key: whatever the interleaving, the highest generation is what stays.
func TestPutStatusGuarded_RacingWritersLeaveTheHighestGeneration(t *testing.T) {
	forEachGuardedStore(t, func(t *testing.T, s guardedStore) {
		ctx := context.Background()
		var wg sync.WaitGroup
		for gen := int64(1); gen <= 20; gen++ {
			wg.Add(1)
			go func(gen int64) {
				defer wg.Done()
				for i := 0; i < 5; i++ {
					_, err := s.store.PutStatusGuarded(ctx, "g1", "a1", st("running", "L", gen), time.Minute)
					assert.NoError(t, err)
				}
			}(gen)
		}
		wg.Wait()
		got := get(t, s.store)
		require.NotNil(t, got)
		assert.Equal(t, int64(20), got.Generation)
	})
}
