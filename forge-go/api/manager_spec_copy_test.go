package api

import (
	"encoding/json"
	"net/http"
	"path/filepath"
	"testing"

	"github.com/rustic-ai/forge/forge-go/forgepath"
	"github.com/rustic-ai/forge/forge-go/guild/store"
	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A manager row stored by an older release holds a copy of the guild spec in its properties and
// spec data. The next ensure-agent from the manager (new or old) rewrites the row without it, and
// keeps the row's place, status and last failure.
func TestManagerEnsureAgent_HealsALegacyManagerRow(t *testing.T) {
	ts, db := newManagerTestServer(t)
	const guildID = "g-manager-heal"
	spec := &protocol.GuildSpec{
		ID: guildID, Name: "G", Description: "d",
		Agents: []protocol.AgentSpec{{ID: guildID + "#a-0", Name: "Echo", Description: "echo", ClassName: "rustic_ai.core.test.Echo"}},
	}
	resp := jsonRequest(t, http.MethodPost, ts.URL+"/manager/guilds/ensure",
		EnsureGuildRequest{GuildSpec: spec, OrganizationID: "org-1", CreatedBy: "user-1"}, nil)
	_ = resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)

	// The legacy row, written after the store's startup migration ran.
	legacy := managerAgentSpec(guildID, "http://127.0.0.1:51313")
	legacy.Properties["guild_spec"] = map[string]interface{}{"id": guildID, "name": "G", "agents": []interface{}{}}
	delete(legacy.Properties, "manager_api_token")
	legacyModel := store.FromAgentSpec(&legacy, guildID)
	require.NoError(t, db.CreateAgent(legacyModel))
	stored, err := db.GetAgent(guildID, guildID+"#manager_agent")
	require.NoError(t, err)
	require.Contains(t, stored.Properties, "guild_spec")
	require.Contains(t, string(stored.SpecData), `"guild_spec"`)
	position := stored.Position
	failure := json.RawMessage(`{"launch_id":"L1","reason":"crashed","terminal":true}`)
	_, _, err = db.RecordLaunchStatus(guildID, stored.ID, store.LaunchStatusUpdate{
		LastError: store.NullableJSON(failure), SetLastError: true,
	})
	require.NoError(t, err)

	// An old manager still sending its copy, then a new one without it: both leave none.
	for _, withCopy := range []bool{true, false} {
		manager := managerAgentSpec(guildID, "http://127.0.0.1:51733")
		if withCopy {
			manager.Properties["guild_spec"] = map[string]interface{}{"id": guildID}
		}
		status, refreshed := ensureAgent(t, ts, guildID, manager)
		require.Equal(t, http.StatusOK, status)
		assert.False(t, refreshed.Created)

		stored, err = db.GetAgent(guildID, guildID+"#manager_agent")
		require.NoError(t, err)
		assert.NotContains(t, stored.Properties, "guild_spec")
		assert.NotContains(t, string(stored.SpecData), `"guild_spec"`)
		assert.Equal(t, "http://127.0.0.1:51733", stored.Properties["manager_api_base_url"])
		assert.Equal(t, position, stored.Position)
		assert.JSONEq(t, string(failure), string(stored.LastError))
	}

	// The guild spec the agents receive holds the manager row, without a nested copy.
	model, err := db.GetGuild(guildID)
	require.NoError(t, err)
	raw, err := json.Marshal(store.ToGuildSpec(model))
	require.NoError(t, err)
	assert.NotContains(t, string(raw), `"guild_spec"`)
}

// A new manager row never stores a copy of the guild spec either.
func TestManagerEnsureAgent_NewManagerRowCarriesNoSpec(t *testing.T) {
	ts, db := newManagerTestServer(t)
	const guildID = "g-manager-new"
	resp := jsonRequest(t, http.MethodPost, ts.URL+"/manager/guilds/ensure",
		EnsureGuildRequest{GuildSpec: &protocol.GuildSpec{ID: guildID, Name: "G", Description: "d"}, OrganizationID: "org-1", CreatedBy: "user-1"}, nil)
	_ = resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)

	manager := managerAgentSpec(guildID, "http://127.0.0.1:51313")
	manager.Properties["guild_spec"] = map[string]interface{}{"id": guildID}
	status, created := ensureAgent(t, ts, guildID, manager)
	require.Equal(t, http.StatusCreated, status)
	require.True(t, created.Created)

	stored, err := db.GetAgent(guildID, guildID+"#manager_agent")
	require.NoError(t, err)
	assert.NotContains(t, stored.Properties, "guild_spec")
	assert.NotContains(t, string(stored.SpecData), `"guild_spec"`)
}

// The manager reads its guild from the manager API instead of a copy in its spawn request, so the
// spec it reads gets the state manager defaults a guild stored before the default lacks.
func TestManagerGuildSpecAppliesStateManagerDefaults(t *testing.T) {
	diskCache := "rustic_ai.core.state.manager.diskcache_state_manager.DiskCacheStateManager"
	t.Setenv("RUSTIC_AI_STATE_MANAGER", "")
	ts, _ := newManagerTestServer(t)
	const guildID = "g-manager-defaults"
	resp := jsonRequest(t, http.MethodPost, ts.URL+"/manager/guilds/ensure",
		EnsureGuildRequest{GuildSpec: &protocol.GuildSpec{ID: guildID, Name: "G", Description: "d"}, OrganizationID: "org-1", CreatedBy: "user-1"}, nil)
	_ = resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)

	t.Setenv("RUSTIC_AI_STATE_MANAGER", diskCache)
	checkDefaults := func(spec *protocol.GuildSpec) {
		t.Helper()
		require.NotNil(t, spec)
		require.Equal(t, diskCache, spec.Properties["state_manager"])
		cfg, ok := spec.Properties["state_manager_config"].(map[string]interface{})
		require.True(t, ok, "state_manager_config should be set")
		require.Equal(t, filepath.Join(forgepath.ForgeHome(), "state_stores", "org-1", guildID), cfg["cache_dir"])
	}

	resp = jsonRequest(t, http.MethodGet, ts.URL+"/manager/guilds/"+guildID+"/spec", nil, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var got GuildSpecWithStatusResponse
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&got))
	_ = resp.Body.Close()
	checkDefaults(got.GuildSpec)

	resp = jsonRequest(t, http.MethodPost, ts.URL+"/manager/guilds/ensure",
		EnsureGuildRequest{GuildSpec: &protocol.GuildSpec{ID: guildID, Name: "G"}, OrganizationID: "org-1", CreatedBy: "user-1"}, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var ensured EnsureGuildResponse
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&ensured))
	_ = resp.Body.Close()
	checkDefaults(ensured.GuildSpec)
}
