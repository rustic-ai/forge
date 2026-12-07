package api

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/rustic-ai/forge/forge-go/guild/store"
	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const launchFailure = `{"launch_id":"L1","reason":"credential_missing","terminal":true,"lifecycle":"launch_failed"}`

func ensureLaunchGuild(t *testing.T, url, guildID string) EnsureGuildResponse {
	t.Helper()
	spec := &protocol.GuildSpec{
		ID: guildID, Name: "Launch", Description: "launch status",
		Agents: []protocol.AgentSpec{
			{ID: "a", Name: "A", Description: "a", ClassName: "rustic_ai.core.test.A"},
			{ID: "b", Name: "B", Description: "b", ClassName: "rustic_ai.core.test.B"},
		},
	}
	resp := jsonRequest(t, http.MethodPost, url+"/manager/guilds/ensure",
		EnsureGuildRequest{GuildSpec: spec, OrganizationID: "org", CreatedBy: "u"}, nil)
	defer func() { _ = resp.Body.Close() }()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var payload EnsureGuildResponse
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&payload))
	return payload
}

func heartbeat(t *testing.T, url, guildID string, req any) (int, HeartbeatStatusUpdateResponse) {
	t.Helper()
	resp := jsonRequest(t, http.MethodPost, url+"/manager/guilds/"+guildID+"/lifecycle/heartbeat", req, nil)
	defer func() { _ = resp.Body.Close() }()
	var payload HeartbeatStatusUpdateResponse
	if resp.StatusCode == http.StatusOK {
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&payload))
	}
	return resp.StatusCode, payload
}

func TestManagerHeartbeat_RecordsAndClearsLaunchFailures(t *testing.T) {
	ts, db := newManagerTestServer(t)
	ensureLaunchGuild(t, ts.URL, "g-hb-1")

	code, payload := heartbeat(t, ts.URL, "g-hb-1", map[string]any{
		"agent_id": "a", "agent_status": "error", "guild_status": "error",
		"last_error": json.RawMessage(launchFailure),
	})
	require.Equal(t, http.StatusOK, code)
	assert.Equal(t, store.AgentStatusError, payload.AgentStatus)
	agent, err := db.GetAgent("g-hb-1", "a")
	require.NoError(t, err)
	assert.JSONEq(t, launchFailure, string(agent.LastError))

	// A restarted manager learns the agent's failure from ensure-guild.
	ensured := ensureLaunchGuild(t, ts.URL, "g-hb-1")
	require.Contains(t, ensured.AgentFailures, "a")
	assert.JSONEq(t, launchFailure, string(ensured.AgentFailures["a"]))
	assert.NotContains(t, ensured.AgentFailures, "b")

	// A status alone leaves the failure where it is.
	code, _ = heartbeat(t, ts.URL, "g-hb-1", map[string]any{"agent_id": "a", "guild_status": "starting"})
	require.Equal(t, http.StatusOK, code)
	agent, _ = db.GetAgent("g-hb-1", "a")
	assert.False(t, agent.LastError.IsNull())

	// A new launch clears it, and the agent goes back to pending launch.
	code, payload = heartbeat(t, ts.URL, "g-hb-1", map[string]any{"agent_id": "a", "clear_last_error": true})
	require.Equal(t, http.StatusOK, code)
	assert.Equal(t, store.AgentStatusPendingLaunch, payload.AgentStatus)
	agent, _ = db.GetAgent("g-hb-1", "a")
	assert.True(t, agent.LastError.IsNull())
}

func TestManagerHeartbeat_KeepsTheOldThreeFieldForm(t *testing.T) {
	ts, db := newManagerTestServer(t)
	ensureLaunchGuild(t, ts.URL, "g-hb-2")
	code, payload := heartbeat(t, ts.URL, "g-hb-2", HeartbeatStatusUpdateRequest{
		AgentID: "a", AgentStatus: store.AgentStatusRunning, GuildStatus: store.GuildStatusRunning,
	})
	require.Equal(t, http.StatusOK, code)
	assert.True(t, payload.AgentFound)
	assert.Equal(t, store.AgentStatusRunning, payload.AgentStatus)
	guild, err := db.GetGuild("g-hb-2")
	require.NoError(t, err)
	assert.Equal(t, store.GuildStatusRunning, guild.Status)
}

func TestManagerHeartbeat_RejectsEmptyAndConflictingUpdates(t *testing.T) {
	ts, _ := newManagerTestServer(t)
	ensureLaunchGuild(t, ts.URL, "g-hb-3")
	for name, req := range map[string]map[string]any{
		"no agent":    {"agent_status": "running"},
		"nothing set": {"agent_id": "a"},
		"null error":  {"agent_id": "a", "last_error": nil},
		"set and clear": {
			"agent_id": "a", "last_error": json.RawMessage(launchFailure), "clear_last_error": true,
		},
	} {
		code, _ := heartbeat(t, ts.URL, "g-hb-3", req)
		assert.Equal(t, http.StatusUnprocessableEntity, code, name)
	}
}

func TestManagerEnsureGuild_StartingManagerClearsTheGuildsOwnFailure(t *testing.T) {
	ts, db := newManagerTestServer(t)
	ensureLaunchGuild(t, ts.URL, "g-hb-4")
	_, _, err := db.RecordLaunchStatus("g-hb-4", "a", store.LaunchStatusUpdate{
		LastError: store.NullableJSON(launchFailure), SetLastError: true,
	})
	require.NoError(t, err)
	require.NoError(t, db.SetGuildError("g-hb-4", store.NullableJSON(launchFailure)))

	resp := jsonRequest(t, http.MethodGet, ts.URL+"/manager/guilds/g-hb-4/spec", nil, nil)
	var spec GuildSpecWithStatusResponse
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&spec))
	_ = resp.Body.Close()
	assert.JSONEq(t, launchFailure, string(spec.LastError))

	ensured := ensureLaunchGuild(t, ts.URL, "g-hb-4")
	assert.Equal(t, store.GuildStatusStarting, ensured.Status)
	guild, err := db.GetGuild("g-hb-4")
	require.NoError(t, err)
	assert.True(t, guild.LastError.IsNull())
	assert.Contains(t, ensured.AgentFailures, "a", "the agents' failures stay")
}
