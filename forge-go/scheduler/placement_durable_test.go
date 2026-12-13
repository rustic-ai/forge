package scheduler

import (
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rustic-ai/forge/forge-go/guild/store"
	"github.com/rustic-ai/forge/forge-go/protocol"
)

type fakeDurable struct {
	mu          sync.Mutex
	rows        map[string]store.PlacementRow
	refuse      error
	tokens      []int64
	deletes     int
	generations map[string]int64
}

// SaveMintedPlacement mints and writes in one step, as the store's one fenced transaction does: a
// refused write mints nothing.
func (f *fakeDurable) SaveMintedPlacement(token int64, guildID, agentID string, _ bool, build func(int64) store.PlacementRow) (store.PlacementRow, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.tokens = append(f.tokens, token)
	if f.refuse != nil {
		return store.PlacementRow{}, f.refuse
	}
	if f.generations == nil {
		f.generations = map[string]int64{}
	}
	key := guildID + ":" + agentID
	row := build(f.generations[key] + 1)
	f.generations[key]++
	f.rows[key] = row
	return row, nil
}

func (f *fakeDurable) SavePlacement(token int64, row store.PlacementRow) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.tokens = append(f.tokens, token)
	if f.refuse != nil {
		return f.refuse
	}
	f.rows[row.GuildID+":"+row.AgentID] = row
	return nil
}

func (f *fakeDurable) DeletePlacement(token int64, guildID, agentID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.tokens = append(f.tokens, token)
	if f.refuse != nil {
		return f.refuse
	}
	f.deletes++
	delete(f.rows, guildID+":"+agentID)
	return nil
}

func (f *fakeDurable) DeleteTombstone(token int64, guildID, agentID, launchID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.tokens = append(f.tokens, token)
	return f.refuse
}

func durableMap() (*PlacementMap, *fakeDurable) {
	pm := NewPlacementMap()
	d := &fakeDurable{rows: map[string]store.PlacementRow{}}
	pm.SetDurable(d, func() int64 { return 7 })
	return pm, d
}

func TestDurablePlacements_EveryChangeIsWrittenUnderTheToken(t *testing.T) {
	pm, d := durableMap()
	accept(t, pm, "g1", "a1", "L1")
	assert.Equal(t, "accepted", d.rows["g1:a1"].State)
	assert.Equal(t, int64(1), d.rows["g1:a1"].Generation, "the row carries the generation minted with it")
	dispatched(t, pm, "g1", "a1", "n1")
	assert.Equal(t, "dispatched", d.rows["g1:a1"].State)
	assert.Equal(t, "n1", d.rows["g1:a1"].NodeID)
	assert.Equal(t, "inc-n1", d.rows["g1:a1"].NodeIncarnation)
	assert.Equal(t, int64(1), d.rows["g1:a1"].NodeEpoch)
	require.NoError(t, pm.MarkRunningOn("g1", "a1", "L1", "inc-n1", 1))
	assert.Equal(t, "running", d.rows["g1:a1"].State)
	_, ok := pm.Replace("g1", "a1", "L1", nil, time.Now(), launchFailure{Reason: "exec_failed"})
	require.True(t, ok)
	assert.Equal(t, int64(2), d.rows["g1:a1"].Generation, "a re-placement mints in its row's write")
	require.NoError(t, pm.Remove("g1", "a1"))
	assert.Empty(t, d.rows)
	for _, token := range d.tokens {
		assert.Equal(t, int64(7), token)
	}
}

// A write the token refuses changes nothing, so nothing follows from it.
func TestDurablePlacements_ARefusedWriteLeavesTheMap(t *testing.T) {
	pm, d := durableMap()
	p := accept(t, pm, "g1", "a1", "L1")
	d.refuse = store.ErrNotLeader

	_, err := pm.MarkDispatched("g1", "a1", "L1", p.Generation, "n1", protocol.CommandStamp{}, true, SpawnAccepted)
	assert.True(t, errors.Is(err, store.ErrNotLeader))
	_, replaced := pm.Replace("g1", "a1", "L1", nil, time.Now(), launchFailure{Reason: "exec_failed"})
	assert.False(t, replaced)
	assert.Equal(t, int64(1), d.generations["g1:a1"], "a refused re-placement mints nothing")
	entry, ok := pm.Find("g1", "a1")
	require.True(t, ok)
	assert.Equal(t, SpawnAccepted, entry.State, "the refused dispatch is not in the map")
	_, failed := pm.FailLaunch("g1", "a1", "L1", launchFailure{Reason: "x", Message: "y"})
	assert.False(t, failed)
	assert.Error(t, pm.Remove("g1", "a1"))
	_, ok = pm.Find("g1", "a1")
	assert.True(t, ok)
}

// A new leader loads the table and restarts every timer from its takeover: a backoff waits its full
// length from then, not its remainder, and is never dropped.
func TestDurablePlacements_LoadRestartsTimersFromTheTakeover(t *testing.T) {
	pm := NewPlacementMap()
	long := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	pm.Load([]store.PlacementRow{
		{GuildID: "g1", AgentID: "a1", LaunchID: "L1", State: "dispatched", Generation: 3, NodeID: "n1",
			NodeIncarnation: "i1", DispatchedAt: long, AcceptedAt: long, TriedNodes: "n0,n2"},
		{GuildID: "g1", AgentID: "a2", LaunchID: "L2", State: "retry_wait", RetryAt: long.Add(time.Hour), Attempts: 2},
	}, now, func(attempts int) time.Duration { return time.Duration(attempts) * time.Minute })
	a1, ok := pm.Find("g1", "a1")
	require.True(t, ok)
	assert.Equal(t, now, a1.DispatchedAt)
	assert.Equal(t, int64(3), a1.Generation)
	assert.Equal(t, "i1", a1.NodeIncarnation)
	assert.Equal(t, []string{"n0", "n2"}, a1.TriedNodes)
	assert.True(t, a1.AckedAt.IsZero())
	a2, _ := pm.Find("g1", "a2")
	assert.Equal(t, now.Add(2*time.Minute), a2.RetryAt)

	pm.Load([]store.PlacementRow{{GuildID: "g1", AgentID: "a1", LaunchID: "L1", State: "dispatched", DispatchedAt: long}}, time.Now(), noBackoff)
	assert.Empty(t, pm.GetStaleDispatches(time.Second), "no dispatch timer fires early after a takeover")
}

type fakeReservations struct {
	saved   []store.PlacementRow
	deleted []string
	refuse  error
	expiry  time.Time
}

func (f *fakeReservations) SaveReservation(_ int64, row store.PlacementRow, _ time.Duration) (time.Time, error) {
	if f.refuse != nil {
		return time.Time{}, f.refuse
	}
	f.saved = append(f.saved, row)
	return f.expiry, nil
}
func (f *fakeReservations) DeleteReservation(_ int64, g, a string) error {
	f.deleted = append(f.deleted, g+":"+a)
	return f.refuse
}
func (f *fakeReservations) DeleteReservations(_ int64, p string) error {
	f.deleted = append(f.deleted, "prep:"+p)
	return f.refuse
}

func TestDurableReservations_HeldInTheTableWithItsExpiry(t *testing.T) {
	m := NewPreparedPlacementMap()
	dbExpiry := time.Date(2026, 12, 12, 11, 0, 0, 0, time.UTC)
	f := &fakeReservations{expiry: dbExpiry}
	m.SetDurable(f, func() int64 { return 3 })
	got, err := m.Reserve(PreparedPlacement{PreparationID: "p1", GuildID: "g1", AgentID: "a1", NodeID: "n1",
		Capacity: ResourceCapacity{CPUs: 2}, ExpiresAt: time.Now().Add(time.Minute)})
	require.NoError(t, err)
	assert.Equal(t, dbExpiry, got.ExpiresAt, "the expiry is the database's")
	require.Len(t, f.saved, 1)
	assert.JSONEq(t, `{"cpus":2,"memory":0,"gpus":0}`, string(f.saved[0].Payload))

	f.refuse = store.ErrNotLeader
	_, err = m.Reserve(PreparedPlacement{PreparationID: "p2", GuildID: "g1", AgentID: "a2"})
	assert.Error(t, err)
	_, held := m.Find("g1", "a2")
	assert.False(t, held, "a refused reservation is not held")
	assert.Empty(t, m.RemovePreparation("p1"), "a refused release keeps the reservation")
	_, held = m.Find("g1", "a1")
	assert.True(t, held)

	// A new leader loads the reserved rows only.
	m2 := NewPreparedPlacementMap()
	m2.Load([]store.PlacementRow{
		{GuildID: "g1", AgentID: "a1", State: store.PlacementReserved, NodeID: "n1", PreparationID: "p1", Payload: []byte(`{"cpus":2}`), ExpiresAt: dbExpiry},
		{GuildID: "g1", AgentID: "a3", LaunchID: "L3", State: "running"},
	})
	r, ok := m2.Find("g1", "a1")
	require.True(t, ok)
	assert.Equal(t, 2, r.Capacity.CPUs)
	_, ok = m2.Find("g1", "a3")
	assert.False(t, ok)
}

// A new leader loads the tombstones beside the placements, so a stopped launch stays stopped
// across a takeover.
func TestDurablePlacements_LoadKeepsTombstones(t *testing.T) {
	pm := NewPlacementMap()
	pm.Load([]store.PlacementRow{
		{GuildID: "g1", AgentID: "a1", LaunchID: "L1", State: store.PlacementStopping, NodeID: "n1", Generation: 1},
		{GuildID: "g1", AgentID: "a1", LaunchID: "L2", State: "running", NodeID: "n1", Generation: 2},
	}, time.Now(), noBackoff)
	p, ok := pm.Find("g1", "a1")
	require.True(t, ok)
	assert.Equal(t, "L2", p.LaunchID)
	tomb, ok := pm.FindTombstone("g1", "a1", "L1")
	require.True(t, ok)
	assert.Equal(t, "n1", tomb.NodeID)
}

func noBackoff(int) time.Duration { return 0 }

// A new leader deletes the reserved rows of preparations it doesn't hold, at the start of its term,
// so they don't hold capacity until they expire; it keeps the ones it holds.
func TestDurableReservations_NewLeaderDropsPreparationsItDoesntHold(t *testing.T) {
	m := NewPreparedPlacementMap()
	f := &fakeReservations{}
	m.SetDurable(f, func() int64 { return 4 })
	m.SetHeld(func(id string) bool { return id == "kept" })
	m.Load([]store.PlacementRow{
		{GuildID: "g1", AgentID: "a1", State: store.PlacementReserved, NodeID: "n1", PreparationID: "lost"},
		{GuildID: "g1", AgentID: "a2", State: store.PlacementReserved, NodeID: "n1", PreparationID: "lost"},
		{GuildID: "g2", AgentID: "a1", State: store.PlacementReserved, NodeID: "n1", PreparationID: "kept"},
	})
	assert.Equal(t, []string{"prep:lost"}, f.deleted, "each lost preparation is deleted once")
	_, ok := m.Find("g1", "a1")
	assert.False(t, ok)
	_, ok = m.Find("g2", "a1")
	assert.True(t, ok)

	// A refused delete keeps the rows, which still hold their capacity.
	f.refuse = store.ErrNotLeader
	m.Load([]store.PlacementRow{{GuildID: "g1", AgentID: "a1", State: store.PlacementReserved, NodeID: "n1", PreparationID: "lost"}})
	_, ok = m.Find("g1", "a1")
	assert.True(t, ok)
}
