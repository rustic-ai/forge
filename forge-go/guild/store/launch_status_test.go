package store_test

import (
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/rustic-ai/forge/forge-go/guild/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newLaunchGuild(t *testing.T, db store.Store, guildID string, agentIDs ...string) {
	t.Helper()
	require.NoError(t, db.CreateGuild(&store.GuildModel{ID: guildID, Name: guildID, OrganizationID: "org", CreatedBy: "u"}))
	for _, id := range agentIDs {
		require.NoError(t, db.CreateAgent(&store.AgentModel{
			ID: id, GuildID: &guildID, Name: id, ClassName: "test.Agent", Status: store.AgentStatusPendingLaunch,
		}))
	}
}

func statusPtr(s store.AgentStatus) *store.AgentStatus      { return &s }
func guildStatusPtr(s store.GuildStatus) *store.GuildStatus { return &s }

const failureJSON = `{"launch_id":"L1","reason":"credential_missing","terminal":true}`

func TestRecordLaunchStatus_SetsAndClearsLastError(t *testing.T) {
	db := setupTestDB(t)
	defer func() { _ = db.Close() }()
	newLaunchGuild(t, db, "g-launch-1", "a")

	status, found, err := db.RecordLaunchStatus("g-launch-1", "a", store.LaunchStatusUpdate{
		AgentStatus:  statusPtr(store.AgentStatusError),
		GuildStatus:  guildStatusPtr(store.GuildStatusError),
		LastError:    store.NullableJSON(failureJSON),
		SetLastError: true,
	})
	require.NoError(t, err)
	assert.True(t, found)
	assert.Equal(t, store.AgentStatusError, status)

	agent, err := db.GetAgent("g-launch-1", "a")
	require.NoError(t, err)
	assert.Equal(t, store.AgentStatusError, agent.Status)
	assert.JSONEq(t, failureJSON, string(agent.LastError))
	guild, err := db.GetGuild("g-launch-1")
	require.NoError(t, err)
	assert.Equal(t, store.GuildStatusError, guild.Status)

	// A new launch clears the failure; the agent in error goes back to pending launch.
	status, _, err = db.RecordLaunchStatus("g-launch-1", "a", store.LaunchStatusUpdate{SetLastError: true})
	require.NoError(t, err)
	assert.Equal(t, store.AgentStatusPendingLaunch, status)
	agent, err = db.GetAgent("g-launch-1", "a")
	require.NoError(t, err)
	assert.True(t, agent.LastError.IsNull())
	assert.Equal(t, store.AgentStatusPendingLaunch, agent.Status)
}

func TestRecordLaunchStatus_LeavesUnsetFields(t *testing.T) {
	db := setupTestDB(t)
	defer func() { _ = db.Close() }()
	newLaunchGuild(t, db, "g-launch-2", "a")
	_, _, err := db.RecordLaunchStatus("g-launch-2", "a", store.LaunchStatusUpdate{
		AgentStatus: statusPtr(store.AgentStatusError), LastError: store.NullableJSON(failureJSON), SetLastError: true,
	})
	require.NoError(t, err)

	// A guild status alone touches neither the agent's status nor its failure.
	_, _, err = db.RecordLaunchStatus("g-launch-2", "a", store.LaunchStatusUpdate{GuildStatus: guildStatusPtr(store.GuildStatusStarting)})
	require.NoError(t, err)
	agent, err := db.GetAgent("g-launch-2", "a")
	require.NoError(t, err)
	assert.Equal(t, store.AgentStatusError, agent.Status)
	assert.JSONEq(t, failureJSON, string(agent.LastError))
}

func TestRecordLaunchStatus_StoppingGuildKeepsItsStatus(t *testing.T) {
	db := setupTestDB(t)
	defer func() { _ = db.Close() }()
	newLaunchGuild(t, db, "g-launch-3", "a")
	require.NoError(t, db.UpdateGuildStatus("g-launch-3", store.GuildStatusStopping))

	_, _, err := db.ProcessHeartbeatStatus("g-launch-3", "a", store.AgentStatusRunning, store.GuildStatusRunning)
	require.NoError(t, err)
	guild, err := db.GetGuild("g-launch-3")
	require.NoError(t, err)
	assert.Equal(t, store.GuildStatusStopping, guild.Status)
}

func TestSetGuildErrorAndClearLaunchFailures(t *testing.T) {
	db := setupTestDB(t)
	defer func() { _ = db.Close() }()
	newLaunchGuild(t, db, "g-launch-4", "a", "b", "c")
	require.NoError(t, db.SetGuildError("g-launch-4", store.NullableJSON(failureJSON)))
	for _, id := range []string{"a", "b"} {
		_, _, err := db.RecordLaunchStatus("g-launch-4", id, store.LaunchStatusUpdate{
			AgentStatus: statusPtr(store.AgentStatusError), LastError: store.NullableJSON(failureJSON), SetLastError: true,
		})
		require.NoError(t, err)
	}

	guild, err := db.GetGuild("g-launch-4")
	require.NoError(t, err)
	assert.Equal(t, store.GuildStatusError, guild.Status)
	assert.JSONEq(t, failureJSON, string(guild.LastError))

	// Only the named agents are cleared.
	require.NoError(t, db.ClearLaunchFailures("g-launch-4", []string{"a"}))
	a, _ := db.GetAgent("g-launch-4", "a")
	b, _ := db.GetAgent("g-launch-4", "b")
	assert.True(t, a.LastError.IsNull())
	assert.Equal(t, store.AgentStatusPendingLaunch, a.Status)
	assert.False(t, b.LastError.IsNull())
	assert.Equal(t, store.AgentStatusError, b.Status)
	guild, _ = db.GetGuild("g-launch-4")
	assert.True(t, guild.LastError.IsNull())
	assert.Equal(t, store.GuildStatusPendingLaunch, guild.Status)

	// nil clears every agent.
	require.NoError(t, db.ClearLaunchFailures("g-launch-4", nil))
	b, _ = db.GetAgent("g-launch-4", "b")
	assert.True(t, b.LastError.IsNull())

	assert.ErrorIs(t, db.SetGuildError("missing", nil), store.ErrNotFound)
	assert.ErrorIs(t, db.ClearLaunchFailures("missing", nil), store.ErrNotFound)
}

func TestGuildLastErrorIsMarshalledAsJSON(t *testing.T) {
	model := store.GuildModel{ID: "g", LastError: store.NullableJSON(failureJSON)}
	raw, err := json.Marshal(model)
	require.NoError(t, err)
	var decoded map[string]interface{}
	require.NoError(t, json.Unmarshal(raw, &decoded))
	assert.Equal(t, "credential_missing", decoded["last_error"].(map[string]interface{})["reason"])

	raw, err = json.Marshal(store.GuildModel{ID: "g"})
	require.NoError(t, err)
	assert.NotContains(t, string(raw), "last_error")
}

func TestOpeningAStoreStripsManagerSpecCopies(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.db")
	db, err := store.NewGormStore(store.DriverSQLite, path)
	require.NoError(t, err)
	guildID := "g-legacy"
	require.NoError(t, db.CreateGuild(&store.GuildModel{ID: guildID, Name: "L", OrganizationID: "org", CreatedBy: "u"}))
	specData, _ := json.Marshal(map[string]interface{}{
		"id":         guildID + "#manager_agent",
		"properties": map[string]interface{}{"guild_spec": map[string]interface{}{"id": guildID}, "organization_id": "org"},
	})
	require.NoError(t, db.CreateAgent(&store.AgentModel{
		ID:         guildID + "#manager_agent",
		GuildID:    &guildID,
		Name:       "manager",
		ClassName:  "rustic_ai.forge.agents.system.guild_manager_agent.GuildManagerAgent",
		Properties: store.JSONB{"guild_spec": map[string]interface{}{"id": guildID}, "organization_id": "org"},
		SpecData:   store.RawJSON(specData),
	}))
	require.NoError(t, db.CreateAgent(&store.AgentModel{
		ID: "member", GuildID: &guildID, Name: "member", ClassName: "x.Y",
		Properties: store.JSONB{"guild_spec": "a member's own property, left alone"},
	}))
	require.NoError(t, db.Close())

	db, err = store.NewGormStore(store.DriverSQLite, path)
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	manager, err := db.GetAgent(guildID, guildID+"#manager_agent")
	require.NoError(t, err)
	assert.NotContains(t, manager.Properties, "guild_spec")
	assert.Equal(t, "org", manager.Properties["organization_id"])
	var spec map[string]interface{}
	require.NoError(t, json.Unmarshal(manager.SpecData, &spec))
	assert.NotContains(t, spec["properties"], "guild_spec")
	member, err := db.GetAgent(guildID, "member")
	require.NoError(t, err)
	assert.Contains(t, member.Properties, "guild_spec")
}
