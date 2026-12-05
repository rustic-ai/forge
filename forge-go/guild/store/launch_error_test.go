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

	applied, err := db.SetGuildLaunchError("g-mgr-1", olderManagerLaunch, managerFailure(olderManagerLaunch))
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

	applied, err := db.SetGuildLaunchError("g-mgr-2", newerManagerLaunch, managerFailure(newerManagerLaunch))
	require.NoError(t, err)
	require.True(t, applied)

	applied, err = db.SetGuildLaunchError("g-mgr-2", olderManagerLaunch, managerFailure(olderManagerLaunch))
	require.NoError(t, err)
	assert.False(t, applied, "a stale launch's failure must not replace a newer one")

	guild, err := db.GetGuild("g-mgr-2")
	require.NoError(t, err)
	assert.JSONEq(t, string(managerFailure(newerManagerLaunch)), string(guild.LastError))

	// The same launch reported again is idempotent; a newer one replaces it.
	applied, err = db.SetGuildLaunchError("g-mgr-2", newerManagerLaunch, managerFailure(newerManagerLaunch))
	require.NoError(t, err)
	assert.True(t, applied)
}

func TestSetGuildLaunchError_StoppedGuildKeepsStatus(t *testing.T) {
	db := setupTestDB(t)
	defer func() { _ = db.Close() }()
	newLaunchGuild(t, db, "g-mgr-3")
	require.NoError(t, db.UpdateGuildStatus("g-mgr-3", store.GuildStatusStopped))

	applied, err := db.SetGuildLaunchError("g-mgr-3", olderManagerLaunch, managerFailure(olderManagerLaunch))
	require.NoError(t, err)
	assert.False(t, applied)
	guild, err := db.GetGuild("g-mgr-3")
	require.NoError(t, err)
	assert.Equal(t, store.GuildStatusStopped, guild.Status)
}

func TestSetGuildLaunchError_MissingGuild(t *testing.T) {
	db := setupTestDB(t)
	defer func() { _ = db.Close() }()

	_, err := db.SetGuildLaunchError("g-missing", olderManagerLaunch, managerFailure(olderManagerLaunch))
	assert.ErrorIs(t, err, store.ErrNotFound)
}

func TestLaunchIsNewer(t *testing.T) {
	assert.True(t, store.LaunchIsNewer(newerManagerLaunch, olderManagerLaunch))
	assert.False(t, store.LaunchIsNewer(olderManagerLaunch, newerManagerLaunch))
	assert.False(t, store.LaunchIsNewer(olderManagerLaunch, olderManagerLaunch))
	assert.False(t, store.LaunchIsNewer("short", olderManagerLaunch), "only ULIDs are ordered")
}
