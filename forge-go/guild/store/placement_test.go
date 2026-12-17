package store_test

import (
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rustic-ai/forge/forge-go/guild/store"
)

// Placements are durable: the leader's map is a cache of this table (agent-state-authority.md,
// "Placements are durable").

func leaderToken(t *testing.T, db store.Store) int64 {
	t.Helper()
	token, ok, err := db.AcquireLeader("r1", "", 15*time.Second)
	require.NoError(t, err)
	if !ok {
		require.NoError(t, store.ResetLeaderForTest(db))
		token, ok, err = db.AcquireLeader("r1", "", 15*time.Second)
		require.NoError(t, err)
		require.True(t, ok)
	}
	return token
}

func TestPlacements_SaveListAndDelete(t *testing.T) {
	for name, db := range leaderStores(t) {
		t.Run(name, func(t *testing.T) {
			require.NoError(t, store.DeleteAllPlacementsForTest(db))
			token := leaderToken(t, db)
			row := store.PlacementRow{
				OrganizationID: "org", GuildID: "g1", AgentID: "a1", LaunchID: "L1", Generation: 2,
				Attempts: 1, NodeID: "n1", State: "dispatched", Payload: []byte(`{"x":1}`),
				DispatchedAt: time.Now().UTC().Truncate(time.Second),
			}
			require.NoError(t, db.SavePlacement(token, row))
			row.State = "running"
			require.NoError(t, db.SavePlacement(token, row), "saving again updates the row")

			rows, err := db.ListPlacements()
			require.NoError(t, err)
			require.Len(t, rows, 1)
			assert.Equal(t, "running", rows[0].State)
			assert.Equal(t, int64(2), rows[0].Generation)
			assert.JSONEq(t, `{"x":1}`, string(rows[0].Payload))
			assert.False(t, rows[0].UpdatedAt.IsZero(), "the database stamps the write")

			require.NoError(t, db.DeletePlacement(token, "g1", "a1"))
			rows, err = db.ListPlacements()
			require.NoError(t, err)
			assert.Empty(t, rows)
		})
	}
}

// A new launch of an agent replaces the older one's row; the partial unique index refuses a
// second live row should anything try to keep both.
func TestPlacements_OneLiveRowPerAgent(t *testing.T) {
	for name, db := range leaderStores(t) {
		t.Run(name, func(t *testing.T) {
			require.NoError(t, store.DeleteAllPlacementsForTest(db))
			token := leaderToken(t, db)
			require.NoError(t, db.SavePlacement(token, store.PlacementRow{GuildID: "g1", AgentID: "a1", LaunchID: "L1", State: "running"}))
			require.NoError(t, db.SavePlacement(token, store.PlacementRow{GuildID: "g1", AgentID: "a1", LaunchID: "L2", State: "accepted"}))
			rows, err := db.ListPlacements()
			require.NoError(t, err)
			require.Len(t, rows, 1)
			assert.Equal(t, "L2", rows[0].LaunchID)

			err = store.InsertPlacementRowForTest(db, store.PlacementRow{GuildID: "g1", AgentID: "a1", LaunchID: "L3", State: "running"})
			assert.Error(t, err, "a second live row for one agent can't commit")
		})
	}
}

// A stopped launch's tombstone and a new launch of the same agent coexist: the tombstone is not a
// live row, and a new placement doesn't replace it.
func TestPlacements_ATombstoneAndANewLaunchCoexist(t *testing.T) {
	for name, db := range leaderStores(t) {
		t.Run(name, func(t *testing.T) {
			require.NoError(t, store.DeleteAllPlacementsForTest(db))
			token := leaderToken(t, db)
			require.NoError(t, db.SavePlacement(token, store.PlacementRow{GuildID: "g1", AgentID: "a1", LaunchID: "L1", State: store.PlacementStopping}))
			require.NoError(t, db.SavePlacement(token, store.PlacementRow{GuildID: "g1", AgentID: "a1", LaunchID: "L2", State: "running"}))
			require.NoError(t, db.SavePlacement(token, store.PlacementRow{GuildID: "g1", AgentID: "a1", LaunchID: "L3", State: "accepted"}))
			rows, err := db.ListPlacements()
			require.NoError(t, err)
			launches := map[string]string{}
			for _, r := range rows {
				launches[r.LaunchID] = r.State
			}
			assert.Equal(t, map[string]string{"L1": store.PlacementStopping, "L3": "accepted"}, launches)

			require.NoError(t, db.DeletePlacement(token, "g1", "a1"))
			require.NoError(t, db.DeleteTombstone(token, "g1", "a1", "L9"))
			rows, err = db.ListPlacements()
			require.NoError(t, err)
			require.Len(t, rows, 1, "removing the agent's placement keeps its tombstone")
			require.NoError(t, db.DeleteTombstone(token, "g1", "a1", "L1"))
			rows, err = db.ListPlacements()
			require.NoError(t, err)
			assert.Empty(t, rows)
		})
	}
}

func TestPlacements_WritesAreFencedByTheToken(t *testing.T) {
	for name, db := range leaderStores(t) {
		t.Run(name, func(t *testing.T) {
			require.NoError(t, store.DeleteAllPlacementsForTest(db))
			old := leaderToken(t, db)
			require.NoError(t, db.ReleaseLeader(old))
			current := leaderToken(t, db)
			err := db.SavePlacement(old, store.PlacementRow{GuildID: "g1", AgentID: "a1", LaunchID: "L1", State: "accepted"})
			assert.True(t, errors.Is(err, store.ErrNotLeader))
			assert.True(t, errors.Is(db.DeletePlacement(old, "g1", "a1"), store.ErrNotLeader))
			assert.True(t, errors.Is(db.DeleteAllPlacements(old), store.ErrNotLeader))
			require.NoError(t, db.SavePlacement(current, store.PlacementRow{GuildID: "g1", AgentID: "a1", LaunchID: "L1", State: "accepted"}))
			require.NoError(t, db.DeleteAllPlacements(current))
			rows, err := db.ListPlacements()
			require.NoError(t, err)
			assert.Empty(t, rows)
		})
	}
}

// A launch preparation's hold on its node is a reserved row with the database's expiry, so a new
// leader keeps it; the launch's own placement replaces it.
func TestPlacements_ReservationsAreRowsANewLeaderKeeps(t *testing.T) {
	for name, db := range leaderStores(t) {
		t.Run(name, func(t *testing.T) {
			require.NoError(t, store.DeleteAllPlacementsForTest(db))
			token := leaderToken(t, db)
			expires, err := db.SaveReservation(token, store.PlacementRow{
				GuildID: "g1", AgentID: "a1", NodeID: "n1", PreparationID: "p1", Payload: []byte(`{"cpus":1}`),
			}, 15*time.Minute)
			require.NoError(t, err)
			assert.WithinDuration(t, time.Now().Add(15*time.Minute), expires, 2*time.Minute)
			_, err = db.SaveReservation(token, store.PlacementRow{GuildID: "g1", AgentID: "a2", NodeID: "n1", PreparationID: "p1"}, time.Minute)
			require.NoError(t, err)

			rows, err := db.ListPlacements()
			require.NoError(t, err)
			require.Len(t, rows, 2)
			assert.Equal(t, store.PlacementReserved, rows[0].State)
			assert.Equal(t, "p1", rows[0].PreparationID)

			require.NoError(t, db.SavePlacement(token, store.PlacementRow{GuildID: "g1", AgentID: "a1", LaunchID: "L1", State: "accepted"}))
			rows, err = db.ListPlacements()
			require.NoError(t, err)
			require.Len(t, rows, 2)
			assert.Equal(t, "L1", rows[0].LaunchID, "the launch's placement replaced its reservation")

			require.NoError(t, db.DeleteReservations(token, "p1"))
			rows, err = db.ListPlacements()
			require.NoError(t, err)
			require.Len(t, rows, 1)
			assert.Equal(t, "L1", rows[0].LaunchID, "releasing a preparation leaves launched placements")
		})
	}
}

// A generation is minted in the same fenced transaction as the placement row it labels: a refused
// write mints nothing, and the row carries the minted generation and the stamp it was sent under.
func TestPlacements_AGenerationIsMintedWithItsRow(t *testing.T) {
	for name, db := range leaderStores(t) {
		t.Run(name, func(t *testing.T) {
			require.NoError(t, store.DeleteAllPlacementsForTest(db))
			agent := "minted-" + time.Now().Format("150405.000000000")
			old := leaderToken(t, db)
			require.NoError(t, db.ReleaseLeader(old))
			current := leaderToken(t, db)
			build := func(generation int64) store.PlacementRow {
				return store.PlacementRow{GuildID: "g1", AgentID: agent, LaunchID: "L1", Generation: generation, State: "accepted",
					NodeIncarnation: "i1", NodeEpoch: 3}
			}
			_, err := db.SaveMintedPlacement(old, "g1", agent, false, build)
			assert.True(t, errors.Is(err, store.ErrNotLeader))

			row, err := db.SaveMintedPlacement(current, "g1", agent, false, build)
			require.NoError(t, err)
			assert.Equal(t, int64(1), row.Generation, "the refused write minted nothing")
			rows, err := db.ListPlacements()
			require.NoError(t, err)
			require.Len(t, rows, 1)
			assert.Equal(t, int64(1), rows[0].Generation)
			assert.Equal(t, int64(3), rows[0].NodeEpoch)
			next, err := db.NextAgentGenerationFenced(current, "g1", agent)
			require.NoError(t, err)
			assert.Equal(t, int64(2), next)
		})
	}
}

// Accepting a new launch of the guild manager clears the guild's launch error in the same fenced
// transaction (agent-state-authority.md, "Endpoints that decide a placement go to the leader").
func TestPlacements_AcceptingAManagerLaunchClearsTheGuildError(t *testing.T) {
	db := setupTestDB(t)
	defer func() { _ = db.Close() }()
	manager := "g-accept#manager_agent"
	newLaunchGuild(t, db, "g-accept", manager)
	token := leaderToken(t, db)
	applied, err := db.SetGuildLaunchError(token, "g-accept", manager, olderManagerLaunch, managerFailure(olderManagerLaunch))
	require.NoError(t, err)
	require.True(t, applied)

	_, err = db.SaveMintedPlacement(token, "g-accept", manager, true, func(generation int64) store.PlacementRow {
		return store.PlacementRow{GuildID: "g-accept", AgentID: manager, LaunchID: newerManagerLaunch, Generation: generation, State: "accepted"}
	})
	require.NoError(t, err)
	g, err := db.GetGuild("g-accept")
	require.NoError(t, err)
	assert.True(t, g.LastError.IsNull())
	assert.Equal(t, store.GuildStatusPendingLaunch, g.Status)
	row, err := db.GetAgent("g-accept", manager)
	require.NoError(t, err)
	assert.Equal(t, store.AgentStatusPendingLaunch, row.Status)
	assert.True(t, row.LastError.IsNull())
}
