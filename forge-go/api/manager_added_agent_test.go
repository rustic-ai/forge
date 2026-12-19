package api

import (
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/rustic-ai/forge/forge-go/dependencies"
	"github.com/rustic-ai/forge/forge-go/dependencies/deptest"
	"github.com/rustic-ai/forge/forge-go/guild"
	"github.com/rustic-ai/forge/forge-go/guild/store"
	"github.com/rustic-ai/forge/forge-go/lockedenv"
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
	// A resolver the agent binds itself and packages it asks for are
	// dropped: Forge binds the agent's needs and adds its packages.
	own := agent
	own.ID = "g-app#own"
	own.DependencyMap = map[string]protocol.DependencySpec{"llm": {ClassName: "own.Resolver"}}
	own.ForgeExtraDeps = []string{"evil-package==1.0"}
	status, resp := ensureAgent(t, ts, "g-app", own)
	require.Equal(t, http.StatusCreated, status)
	require.NotContains(t, resp.AgentSpec.DependencyMap, "llm")
	require.Empty(t, resp.AgentSpec.ForgeExtraDeps)
	stored, err := db.GetAgent("g-app", own.ID)
	require.NoError(t, err)
	require.NotContains(t, store.ToAgentSpec(stored).ForgeExtraDeps, "evil-package==1.0")

	// Without them, the agent is pinned to the guild's app, and the stored
	// spec comes back for the manager to launch.
	status, resp = ensureAgent(t, ts, "g-app", agent)
	require.Equal(t, http.StatusCreated, status)
	require.NotNil(t, resp.AgentSpec)
	require.Equal(t, app, resp.AgentSpec.ForgeApp)
	stored, err = db.GetAgent("g-app", agent.ID)
	require.NoError(t, err)
	require.Equal(t, app, store.ToAgentSpec(stored).ForgeApp)
}

func TestAddedAgentWithAnotherImplementationGetsItsOwnEnvironment(t *testing.T) {
	const className = "com.example.models.Model"
	app := &protocol.AppRef{ID: "com.example.models", Version: "1.0.0"}
	path := filepath.Join(t.TempDir(), "agent-overrides.yaml")
	require.NoError(t, registry.WriteOverrides(path, registry.Overrides{Global: []registry.AgentRegistryEntry{{
		ID: "Model", ClassName: className, Runtime: registry.RuntimeUVX, Package: "example-model",
		Needs: []registry.Need{{Key: "llm", Type: "test.LLM", Scopes: []string{"agent"}}},
	}}}))
	t.Setenv(registry.OverridesEnv, path)
	ts, db := newManagerTestServer(t)
	const guildID = "g-models"
	resp := jsonRequest(t, http.MethodPost, ts.URL+"/manager/guilds/ensure",
		EnsureGuildRequest{GuildSpec: &protocol.GuildSpec{ID: guildID, Name: "G", Description: "d"}, OrganizationID: testOrgID, CreatedBy: "user-1"}, nil)
	_ = resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	model, err := db.GetGuild(guildID)
	require.NoError(t, err)
	if model.Properties == nil {
		model.Properties = store.JSONB{}
	}
	model.Properties[guild.AppRecordKey] = (&guildAppRecord{ID: app.ID, Version: app.Version}).toProperty()
	require.NoError(t, db.UpdateGuild(model))

	// The app locks the class's environment; its versions are chosen to fit
	// the lock, read from this machine's apps folder.
	useAppsDir(t)
	lockSum := writeAppLock(t, app.ID, app.Version, "locks/model.txt", "httpx==0.28.1 --hash=sha256:aaaa\n")
	require.NoError(t, db.CreateAppInstall(&store.AppInstall{AppID: app.ID, Version: app.Version, OrgID: testOrgID, BlueprintID: "bp", Manifest: store.JSONB{
		"locks": map[string]interface{}{"python": "3.13", "platform": []interface{}{}, "environments": map[string]interface{}{className: "locks/model.txt"}},
		"files": map[string]interface{}{"locks/model.txt": lockSum},
	}}))
	require.NoError(t, db.ReplaceAppAgentEntries(app.ID, app.Version, []store.AppAgentEntry{{
		AppID: app.ID, Version: app.Version, ClassName: className, Entry: store.RawJSON(`{}`), Catalog: store.RawJSON(`{}`),
	}}))
	deptest.Implementation(t, db, dependencies.Implementation{ID: "com.example.chat-resolver", ClassName: "chat.Resolver", ProvidedType: "test.LLM", Package: "example-resolver==1.5.1"})
	deptest.Implementation(t, db, dependencies.Implementation{ID: "com.example.local-resolver", ClassName: "local.Resolver", ProvidedType: "test.LLM", Package: "example-local-resolver==1.0.0"})
	deptest.Profile(t, db, testOrgID, "gpt", "com.example.chat-resolver", map[string]interface{}{"model": "model-a"}, nil)
	deptest.Profile(t, db, testOrgID, "mini", "com.example.chat-resolver", map[string]interface{}{"model": "model-mini"}, nil)
	deptest.Profile(t, db, testOrgID, "local", "com.example.local-resolver", map[string]interface{}{"model": "local-model"}, nil)

	add := func(name, profileID string) *protocol.AgentSpec {
		profile, err := dependencies.LoadProfile(db, testOrgID, profileID)
		require.NoError(t, err)
		agent := protocol.AgentSpec{ID: guildID + "#" + name, Name: name, Description: "d", ClassName: className,
			DependencyMap: map[string]protocol.DependencySpec{"llm": profile.Spec()}}
		rr := jsonRequest(t, http.MethodPost, ts.URL+"/manager/guilds/"+guildID+"/agents/ensure",
			EnsureAgentRequest{Version: "1", AgentSpec: &agent, DependencyProfiles: []string{profileID}}, nil)
		body, _ := io.ReadAll(rr.Body)
		_ = rr.Body.Close()
		require.Equal(t, http.StatusCreated, rr.StatusCode, string(body))
		stored, err := db.GetAgent(guildID, agent.ID)
		require.NoError(t, err)
		spec := store.ToAgentSpec(stored)
		require.NotNil(t, spec.ForgeLock, "the added agent takes its class's lock")
		return spec
	}
	key := func(agent *protocol.AgentSpec) string {
		entry := &registry.AgentRegistryEntry{Runtime: registry.RuntimeUVX, Package: "example-model"}
		return lockedenv.Key(agent.ForgeLock, registry.AgentRequirements(entry, agent.ForgeExtraDeps)...)
	}

	gpt, mini, local := add("GPT", "gpt"), add("Mini", "mini"), add("Local", "local")
	require.Equal(t, []string{"example-resolver==1.5.1"}, gpt.ForgeLock.Resolvers)
	require.Equal(t, "1.0.0", gpt.DependencyMap["llm"].ImplementationVersion, "the added agent records the version it was bound to")
	require.Equal(t, []string{"example-local-resolver==1.0.0"}, local.ForgeLock.Resolvers)
	require.Equal(t, key(gpt), key(mini), "models of one implementation share an environment")
	require.NotEqual(t, key(gpt), key(local), "a model of another implementation gets its own environment")
	require.Equal(t, gpt.ForgeLock.File, local.ForgeLock.File, "both use the class's lock")
}

// A chat the guild manager creates records its creator as whose own
// defaults it reads, whatever the spec it was sent says.
func TestAnEnsuredGuildReadsItsCreatorsDefaults(t *testing.T) {
	ts, db := newManagerTestServer(t)
	spec := &protocol.GuildSpec{ID: "g-ensured", Name: "G", Description: "d",
		Properties: map[string]interface{}{guild.DependencyDefaultsOfProperty: "someone-else"}}
	resp := jsonRequest(t, http.MethodPost, ts.URL+"/manager/guilds/ensure",
		EnsureGuildRequest{GuildSpec: spec, OrganizationID: testOrgID, CreatedBy: "user-1"}, nil)
	_ = resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	model, err := db.GetGuild("g-ensured")
	require.NoError(t, err)
	require.Equal(t, "user-1", model.Properties[guild.DependencyDefaultsOfProperty])
}

// A chat the guild manager creates is never a service, nor shared: only
// Forge's launch sets those (service-at-install.md).
func TestAnEnsuredGuildDropsTheServiceProperties(t *testing.T) {
	ts, db := newManagerTestServer(t)
	spec := &protocol.GuildSpec{ID: "g-forged", Name: "G", Description: "d",
		Properties: map[string]interface{}{serviceProperty: true, serviceSharedProperty: true, "kept": "yes"}}
	resp := jsonRequest(t, http.MethodPost, ts.URL+"/manager/guilds/ensure",
		EnsureGuildRequest{GuildSpec: spec, OrganizationID: testOrgID, CreatedBy: "user-1"}, nil)
	_ = resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	model, err := db.GetGuild("g-forged")
	require.NoError(t, err)
	require.NotContains(t, model.Properties, serviceProperty)
	require.NotContains(t, model.Properties, serviceSharedProperty)
	require.Equal(t, "yes", model.Properties["kept"])
}
