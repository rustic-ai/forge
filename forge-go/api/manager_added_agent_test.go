package api

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/rustic-ai/forge/forge-go/guild"
	"github.com/rustic-ai/forge/forge-go/guild/store"
	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/rustic-ai/forge/forge-go/registry"
)

// addedAgentGuild sets up a running guild of app com.example.added 1.0.0,
// whose app class needs nothing, and returns the server and store.
func addedAgentGuild(t *testing.T, guildID string, app *protocol.AppRef, appRecord bool) (*httptest.Server, store.Store) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "agent-overrides.yaml")
	require.NoError(t, registry.WriteOverrides(path, registry.Overrides{Global: []registry.AgentRegistryEntry{{
		ID: "Added", ClassName: "com.example.added.Agent", Runtime: registry.RuntimeUVX, Package: "added-agent",
	}}}))
	t.Setenv(registry.OverridesEnv, path)
	ts, db := newManagerTestServer(t)
	resp := jsonRequest(t, http.MethodPost, ts.URL+"/manager/guilds/ensure",
		EnsureGuildRequest{GuildSpec: &protocol.GuildSpec{ID: guildID, Name: "G", Description: "d"}, OrganizationID: testOrgID, CreatedBy: "user-1"}, nil)
	_ = resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	if appRecord {
		model, err := db.GetGuild(guildID)
		require.NoError(t, err)
		if model.Properties == nil {
			model.Properties = store.JSONB{}
		}
		model.Properties[guild.AppRecordKey] = (&guildAppRecord{ID: app.ID, Version: app.Version}).toProperty()
		require.NoError(t, db.UpdateGuild(model))
	}
	return ts, db
}

func TestEnsureAgentTakesTheAppFromTheGuild(t *testing.T) {
	app := &protocol.AppRef{ID: "com.example.added", Version: "1.0.0"}
	agent := protocol.AgentSpec{ID: "g-app#a", Name: "A", Description: "d", ClassName: "com.example.added.Agent"}

	// A guild that runs no app can't take an agent naming one.
	ts, _ := addedAgentGuild(t, "g-noapp", app, false)
	named := agent
	named.ID, named.ForgeApp = "g-noapp#a", app
	status, _ := ensureAgent(t, ts, "g-noapp", named)
	require.Equal(t, http.StatusUnprocessableEntity, status)

	ts, db := addedAgentGuild(t, "g-app", app, true)
	// The app version doesn't define the class.
	status, _ = ensureAgent(t, ts, "g-app", agent)
	require.Equal(t, http.StatusUnprocessableEntity, status)

	require.NoError(t, db.ReplaceAppAgentEntries(app.ID, app.Version, []store.AppAgentEntry{{
		AppID: app.ID, Version: app.Version, ClassName: agent.ClassName, Entry: store.RawJSON(`{}`), Catalog: store.RawJSON(`{}`),
	}}))
	// Another version than the guild's, or a lock of the caller's, is refused.
	other := agent
	other.ForgeApp = &protocol.AppRef{ID: app.ID, Version: "2.0.0"}
	status, _ = ensureAgent(t, ts, "g-app", other)
	require.Equal(t, http.StatusUnprocessableEntity, status)
	locked := agent
	locked.ForgeLock = &protocol.AgentLock{App: app.ID, Version: app.Version, File: "locks/other.txt"}
	status, _ = ensureAgent(t, ts, "g-app", locked)
	require.Equal(t, http.StatusUnprocessableEntity, status)
	// A resolver the agent binds itself is refused.
	own := agent
	own.DependencyMap = map[string]protocol.DependencySpec{"llm": {ClassName: "own.Resolver"}}
	status, _ = ensureAgent(t, ts, "g-app", own)
	require.Equal(t, http.StatusUnprocessableEntity, status)

	// Without them, the agent is pinned to the guild's app, and the stored
	// spec comes back for the manager to launch.
	status, resp := ensureAgent(t, ts, "g-app", agent)
	require.Equal(t, http.StatusCreated, status)
	require.NotNil(t, resp.AgentSpec)
	require.Equal(t, app, resp.AgentSpec.ForgeApp)
	stored, err := db.GetAgent("g-app", agent.ID)
	require.NoError(t, err)
	require.Equal(t, app, store.ToAgentSpec(stored).ForgeApp)
}
