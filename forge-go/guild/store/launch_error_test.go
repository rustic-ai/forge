package store_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rustic-ai/forge/forge-go/guild/store"
)

const (
	olderManagerLaunch = "01JAAAAAAAAAAAAAAAAAAAAAA1"
	newerManagerLaunch = "01JAAAAAAAAAAAAAAAAAAAAAA2"
)

func managerFailure(launchID string) store.NullableJSON {
	return store.NullableJSON(`{"launch_id":"` + launchID + `","reason":"crash_loop","terminal":true}`)
}

func TestSetGuildLaunchError_PutsGuildInError(t *testing.T) {
	db := setupTestDB(t)
	defer func() { _ = db.Close() }()
	newLaunchGuild(t, db, "g-mgr-1")

	applied, err := db.SetGuildLaunchError(leaderToken(t, db), "g-mgr-1", "g-mgr-1#manager_agent", olderManagerLaunch, managerFailure(olderManagerLaunch))
	require.NoError(t, err)
	assert.True(t, applied)

	guild, err := db.GetGuild("g-mgr-1")
	require.NoError(t, err)
	assert.Equal(t, store.GuildStatusError, guild.Status)
	assert.JSONEq(t, string(managerFailure(olderManagerLaunch)), string(guild.LastError))
}

// A guild error is written only for the launch the manager's placement holds: a failure of any
// other launch, older or newer by its id, leaves the guild alone.
func TestSetGuildLaunchError_OnlyForTheLaunchThePlacementHolds(t *testing.T) {
	db := setupTestDB(t)
	defer func() { _ = db.Close() }()
	manager := "g-mgr-2#manager_agent"
	newLaunchGuild(t, db, "g-mgr-2", manager)
	token := leaderToken(t, db)
	// The placement holds the launch whose id sorts first: ids are names, not order.
	require.NoError(t, db.SavePlacement(token, store.PlacementRow{GuildID: "g-mgr-2", AgentID: manager, LaunchID: olderManagerLaunch, State: "failed"}))

	applied, err := db.SetGuildLaunchError(token, "g-mgr-2", manager, newerManagerLaunch, managerFailure(newerManagerLaunch))
	require.NoError(t, err)
	assert.False(t, applied, "a launch the placement doesn't hold puts nothing in error")

	applied, err = db.SetGuildLaunchError(token, "g-mgr-2", manager, olderManagerLaunch, managerFailure(olderManagerLaunch))
	require.NoError(t, err)
	assert.True(t, applied)
	guild, err := db.GetGuild("g-mgr-2")
	require.NoError(t, err)
	assert.JSONEq(t, string(managerFailure(olderManagerLaunch)), string(guild.LastError))

	// A live placement of another launch wins over a stopped launch's tombstone.
	require.NoError(t, db.SavePlacement(token, store.PlacementRow{GuildID: "g-mgr-2", AgentID: manager, LaunchID: "stopped", State: store.PlacementStopping}))
	applied, err = db.SetGuildLaunchError(token, "g-mgr-2", manager, "stopped", managerFailure("stopped"))
	require.NoError(t, err)
	assert.False(t, applied, "a stopped launch's failure puts nothing in error")
}

func TestSetGuildLaunchError_StoppedGuildKeepsStatus(t *testing.T) {
	db := setupTestDB(t)
	defer func() { _ = db.Close() }()
	newLaunchGuild(t, db, "g-mgr-3")
	require.NoError(t, db.UpdateGuildStatus("g-mgr-3", store.GuildStatusStopped))

	applied, err := db.SetGuildLaunchError(leaderToken(t, db), "g-mgr-3", "g-mgr-3#manager_agent", olderManagerLaunch, managerFailure(olderManagerLaunch))
	require.NoError(t, err)
	assert.False(t, applied)
	guild, err := db.GetGuild("g-mgr-3")
	require.NoError(t, err)
	assert.Equal(t, store.GuildStatusStopped, guild.Status)
}

func TestSetGuildLaunchError_MissingGuild(t *testing.T) {
	db := setupTestDB(t)
	defer func() { _ = db.Close() }()

	_, err := db.SetGuildLaunchError(leaderToken(t, db), "g-missing", "g-missing#manager_agent", olderManagerLaunch, managerFailure(olderManagerLaunch))
	assert.ErrorIs(t, err, store.ErrNotFound)
}

func TestSetGuildLaunchError_PutsManagerRowInError(t *testing.T) {
	db := setupTestDB(t)
	defer func() { _ = db.Close() }()
	manager := "g-mgr-5#manager_agent"
	newLaunchGuild(t, db, "g-mgr-5", manager, "other")
	_, _, err := db.RecordLaunchStatus("g-mgr-5", manager, store.LaunchStatusUpdate{AgentStatus: statusPtr(store.AgentStatusRunning)})
	require.NoError(t, err)

	applied, err := db.SetGuildLaunchError(leaderToken(t, db), "g-mgr-5", manager, newerManagerLaunch, managerFailure(newerManagerLaunch))
	require.NoError(t, err)
	require.True(t, applied)

	row, err := db.GetAgent("g-mgr-5", manager)
	require.NoError(t, err)
	assert.Equal(t, store.AgentStatusError, row.Status)
	assert.JSONEq(t, string(managerFailure(newerManagerLaunch)), string(row.LastError))
	other, err := db.GetAgent("g-mgr-5", "other")
	require.NoError(t, err)
	assert.Equal(t, store.AgentStatusPendingLaunch, other.Status, "only the manager's row changes")

	// The relaunched manager marks itself running and clears the failure.
	status, _, err := db.RecordLaunchStatus("g-mgr-5", manager, store.LaunchStatusUpdate{
		AgentStatus: statusPtr(store.AgentStatusRunning), SetLastError: true,
	})
	require.NoError(t, err)
	assert.Equal(t, store.AgentStatusRunning, status)
}

func TestSetGuildLaunchError_StoppedGuildKeepsManagerRow(t *testing.T) {
	db := setupTestDB(t)
	defer func() { _ = db.Close() }()
	manager := "g-mgr-6#manager_agent"
	newLaunchGuild(t, db, "g-mgr-6", manager)
	require.NoError(t, db.UpdateGuildStatus("g-mgr-6", store.GuildStatusStopped))

	applied, err := db.SetGuildLaunchError(leaderToken(t, db), "g-mgr-6", manager, olderManagerLaunch, managerFailure(olderManagerLaunch))
	require.NoError(t, err)
	assert.False(t, applied)
	row, err := db.GetAgent("g-mgr-6", manager)
	require.NoError(t, err)
	assert.Equal(t, store.AgentStatusPendingLaunch, row.Status)
	assert.True(t, row.LastError.IsNull())
}

func TestSetGuildLaunchError_DeletedManagerRowStaysDeleted(t *testing.T) {
	db := setupTestDB(t)
	defer func() { _ = db.Close() }()
	manager := "g-mgr-7#manager_agent"
	newLaunchGuild(t, db, "g-mgr-7", manager)
	require.NoError(t, db.UpdateAgentStatus("g-mgr-7", manager, store.AgentStatusDeleted))

	applied, err := db.SetGuildLaunchError(leaderToken(t, db), "g-mgr-7", manager, olderManagerLaunch, managerFailure(olderManagerLaunch))
	require.NoError(t, err)
	assert.True(t, applied, "the guild still records the failure")
	row, err := db.GetAgent("g-mgr-7", manager)
	require.NoError(t, err)
	assert.Equal(t, store.AgentStatusDeleted, row.Status)
}

// A guild launch-error write runs under the leader's token: a deposed leader's write is refused.
func TestGuildLaunchError_WritesAreFencedByTheToken(t *testing.T) {
	db := setupTestDB(t)
	defer func() { _ = db.Close() }()
	newLaunchGuild(t, db, "g-mgr-fence")
	old := leaderToken(t, db)
	require.NoError(t, db.ReleaseLeader(old))
	_ = leaderToken(t, db)

	_, err := db.SetGuildLaunchError(old, "g-mgr-fence", "g-mgr-fence#manager_agent", olderManagerLaunch, managerFailure(olderManagerLaunch))
	assert.ErrorIs(t, err, store.ErrNotLeader)
	_, err = db.ClearGuildLaunchError(old, "g-mgr-fence", "g-mgr-fence#manager_agent", olderManagerLaunch)
	assert.ErrorIs(t, err, store.ErrNotLeader)
	g, err := db.GetGuild("g-mgr-fence")
	require.NoError(t, err)
	assert.NotEqual(t, store.GuildStatusError, g.Status)
}

// The leader records a stopping guild stopped under its token, and only while the row still says
// stopping (agent-state-authority.md, "The leader records a stopping guild stopped once nothing of
// it remains").
func TestGuildStopped_OnlyAStoppingGuildUnderTheToken(t *testing.T) {
	db, err := store.NewGormStore(store.DriverSQLite, "file:"+t.TempDir()+"/stopped.db")
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	token := leaderToken(t, db)
	for id, status := range map[string]store.GuildStatus{"g-stopping": store.GuildStatusStopping, "g-running": store.GuildStatusRunning} {
		require.NoError(t, db.CreateGuild(&store.GuildModel{ID: id, Name: id, OrganizationID: "org", Status: status}))
	}

	ids, err := db.ListStoppingGuildIDs()
	require.NoError(t, err)
	assert.Equal(t, []string{"g-stopping"}, ids)

	_, err = db.MarkGuildStopped(token-1, "g-stopping")
	assert.ErrorIs(t, err, store.ErrNotLeader)

	applied, err := db.MarkGuildStopped(token, "g-running")
	require.NoError(t, err)
	assert.False(t, applied, "a guild that isn't stopping keeps its status")

	applied, err = db.MarkGuildStopped(token, "g-stopping")
	require.NoError(t, err)
	assert.True(t, applied)
	g, err := db.GetGuild("g-stopping")
	require.NoError(t, err)
	assert.Equal(t, store.GuildStatusStopped, g.Status)
}
