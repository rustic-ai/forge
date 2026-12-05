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

	applied, err := db.SetGuildLaunchError("g-mgr-1", "g-mgr-1#manager_agent", olderManagerLaunch, managerFailure(olderManagerLaunch))
	require.NoError(t, err)
	assert.True(t, applied)

	guild, err := db.GetGuild("g-mgr-1")
	require.NoError(t, err)
	assert.Equal(t, store.GuildStatusError, guild.Status)
	assert.JSONEq(t, string(managerFailure(olderManagerLaunch)), string(guild.LastError))
}

func TestSetGuildLaunchError_StaleLaunchDoesNotOverwriteNewer(t *testing.T) {
	db := setupTestDB(t)
	defer func() { _ = db.Close() }()
	newLaunchGuild(t, db, "g-mgr-2")

	applied, err := db.SetGuildLaunchError("g-mgr-2", "g-mgr-2#manager_agent", newerManagerLaunch, managerFailure(newerManagerLaunch))
	require.NoError(t, err)
	require.True(t, applied)

	applied, err = db.SetGuildLaunchError("g-mgr-2", "g-mgr-2#manager_agent", olderManagerLaunch, managerFailure(olderManagerLaunch))
	require.NoError(t, err)
	assert.False(t, applied, "a stale launch's failure must not replace a newer one")

	guild, err := db.GetGuild("g-mgr-2")
	require.NoError(t, err)
	assert.JSONEq(t, string(managerFailure(newerManagerLaunch)), string(guild.LastError))

	// The same launch reported again is idempotent; a newer one replaces it.
	applied, err = db.SetGuildLaunchError("g-mgr-2", "g-mgr-2#manager_agent", newerManagerLaunch, managerFailure(newerManagerLaunch))
	require.NoError(t, err)
	assert.True(t, applied)
}

func TestSetGuildLaunchError_StoppedGuildKeepsStatus(t *testing.T) {
	db := setupTestDB(t)
	defer func() { _ = db.Close() }()
	newLaunchGuild(t, db, "g-mgr-3")
	require.NoError(t, db.UpdateGuildStatus("g-mgr-3", store.GuildStatusStopped))

	applied, err := db.SetGuildLaunchError("g-mgr-3", "g-mgr-3#manager_agent", olderManagerLaunch, managerFailure(olderManagerLaunch))
	require.NoError(t, err)
	assert.False(t, applied)
	guild, err := db.GetGuild("g-mgr-3")
	require.NoError(t, err)
	assert.Equal(t, store.GuildStatusStopped, guild.Status)
}

func TestSetGuildLaunchError_MissingGuild(t *testing.T) {
	db := setupTestDB(t)
	defer func() { _ = db.Close() }()

	_, err := db.SetGuildLaunchError("g-missing", "g-missing#manager_agent", olderManagerLaunch, managerFailure(olderManagerLaunch))
	assert.ErrorIs(t, err, store.ErrNotFound)
}

func TestLaunchIsNewer(t *testing.T) {
	assert.True(t, store.LaunchIsNewer(newerManagerLaunch, olderManagerLaunch))
	assert.False(t, store.LaunchIsNewer(olderManagerLaunch, newerManagerLaunch))
	assert.False(t, store.LaunchIsNewer(olderManagerLaunch, olderManagerLaunch))
	assert.False(t, store.LaunchIsNewer("short", olderManagerLaunch), "only ULIDs are ordered")
}

func TestSetGuildLaunchError_PutsManagerRowInError(t *testing.T) {
	db := setupTestDB(t)
	defer func() { _ = db.Close() }()
	manager := "g-mgr-5#manager_agent"
	newLaunchGuild(t, db, "g-mgr-5", manager, "other")
	_, _, err := db.RecordLaunchStatus("g-mgr-5", manager, store.LaunchStatusUpdate{AgentStatus: statusPtr(store.AgentStatusRunning)})
	require.NoError(t, err)

	applied, err := db.SetGuildLaunchError("g-mgr-5", manager, newerManagerLaunch, managerFailure(newerManagerLaunch))
	require.NoError(t, err)
	require.True(t, applied)

	row, err := db.GetAgent("g-mgr-5", manager)
	require.NoError(t, err)
	assert.Equal(t, store.AgentStatusError, row.Status)
	assert.JSONEq(t, string(managerFailure(newerManagerLaunch)), string(row.LastError))
	other, err := db.GetAgent("g-mgr-5", "other")
	require.NoError(t, err)
	assert.Equal(t, store.AgentStatusPendingLaunch, other.Status, "only the manager's row changes")

	// A stale launch's failure leaves the row with the newer failure.
	applied, err = db.SetGuildLaunchError("g-mgr-5", manager, olderManagerLaunch, managerFailure(olderManagerLaunch))
	require.NoError(t, err)
	assert.False(t, applied)
	row, err = db.GetAgent("g-mgr-5", manager)
	require.NoError(t, err)
	assert.JSONEq(t, string(managerFailure(newerManagerLaunch)), string(row.LastError))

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

	applied, err := db.SetGuildLaunchError("g-mgr-6", manager, olderManagerLaunch, managerFailure(olderManagerLaunch))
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

	applied, err := db.SetGuildLaunchError("g-mgr-7", manager, olderManagerLaunch, managerFailure(olderManagerLaunch))
	require.NoError(t, err)
	assert.True(t, applied, "the guild still records the failure")
	row, err := db.GetAgent("g-mgr-7", manager)
	require.NoError(t, err)
	assert.Equal(t, store.AgentStatusDeleted, row.Status)
}
