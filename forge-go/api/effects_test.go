package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rustic-ai/forge/forge-go/dependencies"
	"github.com/rustic-ai/forge/forge-go/dependencies/deptest"
	"github.com/rustic-ai/forge/forge-go/guild/store"
	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/rustic-ai/forge/forge-go/registry"
)

// Effect consent (effect-consent.md): the Forge acceptance tests of its Pack,
// Across versions, Every path and Who agrees sections, on desktop (local
// identity, built-in node) and hosted Forge.

const (
	testBrowserImpl  = "ai.rustic.browser-search"
	testBrowserClass = "rustic_ai.serpapi.agent_ext.LocalBrowserSearchResolver"
	testWebReader    = "rustic_ai.playwright.agent.PlaywrightScraperAgent"
)

var testBrowserEffects = []registry.Effect{
	{ID: registry.EffectOpensWindow, Where: registry.EffectWhereDesktop, When: map[string]interface{}{"headless": false},
		Summary: "Opens a Chrome window on this computer to search the web."},
	{ID: registry.EffectBrowserProfile, Where: registry.EffectWhereDesktop,
		Summary: "Searches in its own browser on this computer, which keeps cookies between chats and accepts cookie banners for you."},
	{ID: registry.EffectBrowserProfile, Where: registry.EffectWhereHosted,
		Summary: "Searches in a browser on the server that runs this chat, which keeps cookies between chats, shared with other chats on that server."},
}

func headlessSchema(defaultValue bool) map[string]interface{} {
	return map[string]interface{}{"type": "object", "properties": map[string]interface{}{
		"headless": map[string]interface{}{"type": "boolean", "default": defaultValue},
	}}
}

// useEffectsRegistry defines test.Searcher, which needs search, and the Web
// Reader. The Web Reader's override tries to change its effects, which
// overrides never do: the platform's class_effects stand.
func useEffectsRegistry(t *testing.T) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "agent-overrides.yaml")
	require.NoError(t, registry.WriteOverrides(path, registry.Overrides{Global: []registry.AgentRegistryEntry{
		{ID: "Searcher", ClassName: testSearcherClass, Runtime: registry.RuntimeUVX, Package: "test-searcher",
			Needs: []registry.Need{{Key: "search", Type: testSearchType, Scopes: []string{"guild", "agent"}}}},
		{ID: "WebReader", ClassName: testWebReader, Runtime: registry.RuntimeUVX, Package: "rusticai-playwright",
			Effects: []registry.Effect{{ID: registry.EffectBrowserProfile, Summary: "An override's wording."}}},
	}}))
	t.Setenv(registry.OverridesEnv, path)
}

type effectsEnv struct {
	srv *Server
	db  store.Store
}

// newEffectsEnv stores the browser search implementation, a profile of it
// (properties as given) and the organization's default binding of search to
// it. desktop runs Forge in local identity mode with its built-in node.
func newEffectsEnv(t *testing.T, desktop bool, properties map[string]interface{}) *effectsEnv {
	t.Helper()
	useEffectsRegistry(t)
	t.Setenv("FORGE_IDENTITY_MODE", "local")
	db := newFixtureStore(t)
	deptest.Implementation(t, db, dependencies.Implementation{
		ID: testBrowserImpl, Version: "1.0.0", DisplayName: "Browser search", ClassName: testBrowserClass, ProvidedType: testSearchType,
		PropertiesSchema: headlessSchema(true), Engines: map[string]string{"forge": ">=0.11.0"}, Effects: testBrowserEffects,
	})
	deptest.Profile(t, db, testOrgID, "browser", testBrowserImpl, properties, nil)
	deptest.OrgDefault(t, db, testOrgID, "search", "", "browser")
	return &effectsEnv{srv: NewServer(db, nil, nil, nil, nil, ":0").WithBuiltInNode(desktop), db: db}
}

func scholarSpec() *protocol.GuildSpec {
	return &protocol.GuildSpec{ID: "g-scholar", Name: "Scholar", Agents: []protocol.AgentSpec{
		{ID: "g-scholar#scholar", Name: "Scholar", ClassName: testSearcherClass},
		{ID: "g-scholar#reader", Name: "Web Reader", ClassName: testWebReader},
	}}
}

func effectRows(requirements []LaunchRequirement) []LaunchRequirement {
	var out []LaunchRequirement
	for _, requirement := range requirements {
		if requirement.Kind == requirementKindEffect {
			out = append(out, requirement)
		}
	}
	return out
}

func findEffect(t *testing.T, rows []LaunchRequirement, sourceID, effectID string) LaunchRequirement {
	t.Helper()
	for _, row := range rows {
		if row.Effect != nil && row.Effect.SourceID == sourceID && row.Effect.ID == effectID {
			return row
		}
	}
	t.Fatalf("no %s effect from %s in %+v", effectID, sourceID, rows)
	return LaunchRequirement{}
}

func (env *effectsEnv) agree(t *testing.T, scope, userID string, row LaunchRequirement) *store.DependencyEffectAgreement {
	t.Helper()
	agreement := &store.DependencyEffectAgreement{
		OrgID: testOrgID, Scope: scope, UserID: userID, SourceKind: row.Effect.SourceKind, SourceID: row.Effect.SourceID,
		EffectID: row.Effect.ID, DeclarationSHA256: row.Effect.DeclarationSHA256, AgreedBy: "admin",
	}
	stored, _, err := env.db.RecordEffectAgreement(agreement)
	require.NoError(t, err)
	return stored
}

func TestPreflightListsEffectsAndAgreementsClearThem(t *testing.T) {
	env := newEffectsEnv(t, true, nil)
	spec := scholarSpec()

	blocked, err := env.srv.evaluateRequirements(spec, nil, testOrgID, effectContext{ownerID: "user-a"})
	require.NoError(t, err)
	require.False(t, blocked.Ready)
	rows := effectRows(blocked.Requirements)
	require.Len(t, rows, 2, "headless unset takes the schema's default (true): no window: %+v", rows)

	search := findEffect(t, rows, testBrowserImpl, registry.EffectBrowserProfile)
	assert.Equal(t, "missing", search.Status)
	assert.Equal(t, EffectNotAgreed, search.Reason)
	assert.Equal(t, testBrowserEffects[1].Summary, search.Label, "the desktop wording")
	assert.Equal(t, "browser", search.Effect.ProfileID)
	assert.Equal(t, []string{"search"}, search.Effect.NeedKeys)
	assert.Equal(t, testSearchType, search.Effect.ProvidedType)
	require.NotNil(t, search.Action)
	assert.Equal(t, "allow_effect", search.Action.Kind)
	assert.Equal(t, http.MethodPost, search.Action.Method)
	assert.Equal(t, "/rustic/api/effect-agreements", search.Action.Href)
	assert.Equal(t, &EffectAgreementRequest{Scope: "user", SourceKind: "implementation", SourceID: testBrowserImpl,
		EffectID: registry.EffectBrowserProfile, DeclarationSHA256: testBrowserEffects[1].DeclarationSHA256()}, search.Action.Body)
	require.Len(t, search.Actions, 2)
	assert.Equal(t, "bind_dependency", search.Actions[1].Kind, "a profile's effect offers Change profile")
	assert.Equal(t, "/rustic/catalog/dependency-bindings", search.Actions[1].Href)

	// The Web Reader's effect comes from the platform's class_effects, never
	// from an override.
	reader := findEffect(t, rows, "platform:"+testWebReader, registry.EffectBrowserProfile)
	assert.Contains(t, reader.Label, "Reads web pages in its own browser on this computer")
	assert.Equal(t, "agent", reader.Effect.SourceKind)
	assert.Equal(t, "Web Reader", reader.Effect.SourceName)
	require.Len(t, reader.Actions, 1, "an agent's effect offers no Change profile")

	// User A's agreement covers A's launch.
	env.agree(t, store.EffectScopeUser, "user-a", search)
	env.agree(t, store.EffectScopeUser, "user-a", reader)
	ready, err := env.srv.evaluateRequirements(spec, nil, testOrgID, effectContext{ownerID: "user-a"})
	require.NoError(t, err)
	require.True(t, ready.Ready, "%+v", ready.Requirements)
	for _, row := range effectRows(ready.Requirements) {
		assert.Equal(t, "configured", row.Status)
		assert.Equal(t, store.EffectScopeUser, row.Effect.AgreementScope)
		assert.Nil(t, row.Action)
	}

	// Not B's.
	other, err := env.srv.evaluateRequirements(spec, nil, testOrgID, effectContext{ownerID: "user-b"})
	require.NoError(t, err)
	require.False(t, other.Ready)

	// The organization's covers both.
	env.agree(t, store.EffectScopeOrg, "", search)
	env.agree(t, store.EffectScopeOrg, "", reader)
	other, err = env.srv.evaluateRequirements(spec, nil, testOrgID, effectContext{ownerID: "user-b"})
	require.NoError(t, err)
	require.True(t, other.Ready, "%+v", other.Requirements)
}

func TestWindowEffectFollowsHeadless(t *testing.T) {
	t.Run("desktop headless false", func(t *testing.T) {
		env := newEffectsEnv(t, true, map[string]interface{}{"headless": false})
		response, err := env.srv.evaluateRequirements(scholarSpec(), nil, testOrgID, effectContext{ownerID: "user-a"})
		require.NoError(t, err)
		window := findEffect(t, effectRows(response.Requirements), testBrowserImpl, registry.EffectOpensWindow)
		assert.Equal(t, EffectNotAgreed, window.Reason)
	})
	t.Run("schema default false", func(t *testing.T) {
		// when: {headless: false} with headless unset uses the schema's
		// typed default.
		useEffectsRegistry(t)
		db := newFixtureStore(t)
		deptest.Implementation(t, db, dependencies.Implementation{
			ID: testBrowserImpl, Version: "1.0.0", ClassName: testBrowserClass, ProvidedType: testSearchType,
			PropertiesSchema: headlessSchema(false), Effects: testBrowserEffects,
		})
		deptest.Profile(t, db, testOrgID, "browser", testBrowserImpl, nil, nil)
		deptest.OrgDefault(t, db, testOrgID, "search", "", "browser")
		srv := NewServer(db, nil, nil, nil, nil, ":0").WithBuiltInNode(true)
		response, err := srv.evaluateRequirements(scholarSpec(), nil, testOrgID, effectContext{ownerID: "user-a"})
		require.NoError(t, err)
		findEffect(t, effectRows(response.Requirements), testBrowserImpl, registry.EffectOpensWindow)
	})
}

func TestHostedForgeListsHostedWordingAndRefusesTheWindow(t *testing.T) {
	// A Forge without its built-in node is hosted, local identity or not:
	// desktop Studio connected to a hosted Forge behaves as hosted.
	env := newEffectsEnv(t, false, nil)
	response, err := env.srv.evaluateRequirements(scholarSpec(), nil, testOrgID, effectContext{ownerID: "user-a"})
	require.NoError(t, err)
	rows := effectRows(response.Requirements)
	require.Len(t, rows, 2)
	search := findEffect(t, rows, testBrowserImpl, registry.EffectBrowserProfile)
	assert.Equal(t, testBrowserEffects[2].Summary, search.Label, "the hosted wording")
	assert.Equal(t, registry.EffectWhereHosted, search.Effect.Where)
	reader := findEffect(t, rows, "platform:"+testWebReader, registry.EffectBrowserProfile)
	assert.Contains(t, reader.Label, "on the server that runs this chat")

	// A headless: false profile is refused, naming the profile.
	windowed := newEffectsEnv(t, false, map[string]interface{}{"headless": false})
	response, err = windowed.srv.evaluateRequirements(scholarSpec(), nil, testOrgID, effectContext{ownerID: "user-a"})
	require.NoError(t, err)
	require.False(t, response.Ready)
	window := findEffect(t, effectRows(response.Requirements), testBrowserImpl, registry.EffectOpensWindow)
	assert.Equal(t, effectStatusUnavailable, window.Status)
	assert.Equal(t, EffectUnavailableHere, window.Reason)
	assert.Equal(t, "browser", window.Effect.ProfileID)
	require.Len(t, window.Actions, 1)
	assert.Equal(t, "bind_dependency", window.Actions[0].Kind, "only Change profile")
	// No agreement allows it.
	windowed.agree(t, store.EffectScopeOrg, "", window)
	response, err = windowed.srv.evaluateRequirements(scholarSpec(), nil, testOrgID, effectContext{ownerID: "user-a"})
	require.NoError(t, err)
	assert.Equal(t, effectStatusUnavailable, findEffect(t, effectRows(response.Requirements), testBrowserImpl, registry.EffectOpensWindow).Status)
}

func TestEffectsComeFromTheNewestVersion(t *testing.T) {
	// A profile pinned to 1.1.3, with no effects, is asked about 1.2.0's.
	useEffectsRegistry(t)
	db := newFixtureStore(t)
	deptest.Implementation(t, db, dependencies.Implementation{ID: testBrowserImpl, Version: "1.0.0", ClassName: testBrowserClass,
		ProvidedType: testSearchType, PropertiesSchema: headlessSchema(true)})
	deptest.Implementation(t, db, dependencies.Implementation{ID: testBrowserImpl, Version: "1.2.0", ClassName: testBrowserClass,
		ProvidedType: testSearchType, PropertiesSchema: headlessSchema(true), Effects: testBrowserEffects})
	deptest.Profile(t, db, testOrgID, "browser", testBrowserImpl, nil, nil)
	deptest.OrgDefault(t, db, testOrgID, "search", "", "browser")
	srv := NewServer(db, nil, nil, nil, nil, ":0").WithBuiltInNode(true)
	response, err := srv.evaluateRequirements(scholarSpec(), nil, testOrgID, effectContext{ownerID: "user-a"})
	require.NoError(t, err)
	row := findEffect(t, effectRows(response.Requirements), testBrowserImpl, registry.EffectBrowserProfile)
	assert.Equal(t, "1.2.0", row.Effect.ImplementationVersion)
}

func TestRawResolverSpecsCannotHideAnEffect(t *testing.T) {
	env := newEffectsEnv(t, true, nil)
	spec := &protocol.GuildSpec{ID: "g", Name: "G",
		DependencyMap: map[string]protocol.DependencySpec{
			// Not the profile's spec: every implementation with the class.
			"search": {ClassName: testBrowserClass, Properties: map[string]interface{}{"headless": false}},
		},
		Agents: []protocol.AgentSpec{{ID: "g#a", Name: "A", ClassName: "rustic_ai.core.test.Plain"}, {ID: "g#b", Name: "B", ClassName: "rustic_ai.core.test.Plain"}},
	}
	response, err := env.srv.evaluateRequirements(spec, nil, testOrgID, effectContext{ownerID: "user-a"})
	require.NoError(t, err)
	rows := effectRows(response.Requirements)
	window := findEffect(t, rows, testBrowserImpl, registry.EffectOpensWindow)
	assert.True(t, window.Effect.Guild, "a guild-map binding is the guild's")
	assert.Len(t, rows, 2, "evaluated once per guild, whichever agents use it")

	// A resolver class no implementation has, named like one that declares
	// effects, is refused; one named like none is ignored.
	spec.DependencyMap = map[string]protocol.DependencySpec{"search": {ClassName: "other.module.LocalBrowserSearchResolver"}}
	response, err = env.srv.evaluateRequirements(spec, nil, testOrgID, effectContext{ownerID: "user-a"})
	require.NoError(t, err)
	rows = effectRows(response.Requirements)
	require.Len(t, rows, 1)
	assert.Equal(t, UnknownResolver, rows[0].Reason)
	assert.False(t, response.Ready)

	spec.DependencyMap = map[string]protocol.DependencySpec{"other": {ClassName: "other.module.UniDBResolver"}}
	response, err = env.srv.evaluateRequirements(spec, nil, testOrgID, effectContext{ownerID: "user-a"})
	require.NoError(t, err)
	assert.Empty(t, effectRows(response.Requirements))
}

// failingAgreements is a store whose agreements can't be read.
type failingAgreements struct{ store.Store }

func (failingAgreements) ListActiveEffectAgreements(string, string) ([]store.DependencyEffectAgreement, error) {
	return nil, errors.New("database unavailable")
}

func TestRelaunchFailsClosedOnlyForEffects(t *testing.T) {
	env := newEffectsEnv(t, true, nil)
	model := store.FromGuildSpec(scholarSpec(), testOrgID, "user-a")

	blocked := env.srv.blockedRequirements(model, nil)
	require.NotNil(t, blocked, "a relaunch with an effect not agreed is refused")
	rows := effectRows(blocked.Requirements)
	require.NotEmpty(t, rows)
	for _, row := range rows {
		for _, action := range row.Actions {
			assert.NotEqual(t, "bind_dependency", action.Kind, "a relaunch keeps its bindings: no Change profile")
		}
	}

	// A relaunch whose credentials fail to resolve (an agent class no
	// longer registered) is still refused for the effect.
	broken := scholarSpec()
	broken.Agents = append(broken.Agents, protocol.AgentSpec{ID: "g-scholar#gone", Name: "Gone", ClassName: "no.such.Agent"})
	blocked = env.srv.blockedRequirements(store.FromGuildSpec(broken, testOrgID, "user-a"), nil)
	require.NotNil(t, blocked)
	assert.NotEmpty(t, effectRows(blocked.Requirements))

	// Agreed, the unregistered class doesn't block the relaunch.
	for _, row := range rows {
		env.agree(t, store.EffectScopeUser, "user-a", row)
	}
	assert.Nil(t, env.srv.blockedRequirements(store.FromGuildSpec(broken, testOrgID, "user-a"), nil))

	// An evaluation that can't read the agreements refuses the relaunch.
	failing := NewServer(failingAgreements{env.db}, nil, nil, nil, nil, ":0").WithBuiltInNode(true)
	blocked = failing.blockedRequirements(model, nil)
	require.NotNil(t, blocked)
	require.Len(t, blocked.Requirements, 1)
	assert.Equal(t, EffectCheckFailed, blocked.Requirements[0].Reason)
	assert.Equal(t, effectStatusCheckFailed, blocked.Requirements[0].Status)

	// So does an implementation row the guild uses that can't be decoded.
	require.NoError(t, env.db.SaveDependencyImplementation(&store.DependencyImplementation{
		ID: "com.example.broken", Version: "1.0.0", DisplayName: "Broken", ClassName: "x.BrokenResolver", ProvidedType: "t.KV",
		Source: dependencies.SourceBuiltin, Effects: store.RawJSON(`{"not": "a list"}`),
	}))
	usesBroken := scholarSpec()
	usesBroken.DependencyMap = map[string]protocol.DependencySpec{"kv": {ClassName: "x.BrokenResolver"}}
	blocked = env.srv.blockedRequirements(store.FromGuildSpec(usesBroken, testOrgID, "user-a"), nil)
	require.NotNil(t, blocked)
	assert.Equal(t, EffectCheckFailed, blocked.Requirements[0].Reason)
	// One it doesn't use is ignored.
	assert.Nil(t, env.srv.blockedRequirements(model, nil))
}

func TestCreateGuildRefusesUnagreedEffectsBeforeBootstrap(t *testing.T) {
	env := newEffectsEnv(t, true, nil)
	body, _ := json.Marshal(CreateGuildRequest{Spec: scholarSpec(), OrganizationID: testOrgID, UserID: "user-a"})
	rr := httptest.NewRecorder()
	env.srv.HandleCreateGuild(rr, httptest.NewRequest(http.MethodPost, "/api/guilds", bytes.NewReader(body)))
	require.Equal(t, http.StatusUnprocessableEntity, rr.Code, rr.Body.String())
	refusal := decodeJSON[effectRefusal](t, rr)
	assert.Equal(t, EffectNotAgreed, refusal.Reason)
	assert.Contains(t, refusal.Detail, "(browser-profile, from browser)", "it names the effect and its source")
	assert.NotEmpty(t, refusal.Requirements)
	_, err := env.db.GetGuild("g-scholar")
	assert.Error(t, err, "nothing was created")

	failing := NewServer(failingAgreements{env.db}, nil, nil, nil, nil, ":0").WithBuiltInNode(true)
	rr = httptest.NewRecorder()
	failing.HandleCreateGuild(rr, httptest.NewRequest(http.MethodPost, "/api/guilds", bytes.NewReader(body)))
	require.Equal(t, http.StatusUnprocessableEntity, rr.Code)
	assert.Equal(t, EffectCheckFailed, decodeJSON[effectRefusal](t, rr).Reason)
}

func TestSpawnEffectRefusalReadsTheStoredGuild(t *testing.T) {
	env := newEffectsEnv(t, true, nil)
	catalog, err := dependencies.LoadCatalog(env.db, testOrgID)
	require.NoError(t, err)
	// As a new launch stores it: the profile's spec in the agent's map.
	spec := scholarSpec()
	spec.Agents[0].DependencyMap = map[string]protocol.DependencySpec{"search": catalog.Profiles["browser"].Spec()}
	model := store.FromGuildSpec(spec, testOrgID, "user-a")
	reg, err := env.srv.agentRegistry()
	require.NoError(t, err)

	// A spawn carrying a spec without the binding is still refused: intake
	// evaluates the stored agent.
	stored := spec.Agents[0]
	refusal, err := SpawnEffectRefusal(env.db, reg, DeploymentDesktop, model, &stored, nil)
	require.NoError(t, err)
	assert.Contains(t, refusal, "(browser-profile, from browser)")

	// The manager is checked for the guild's map only.
	manager := protocol.AgentSpec{ID: model.ID + "#manager_agent", ClassName: "rustic_ai.forge.agents.system.guild_manager_agent.GuildManagerAgent"}
	refusal, err = SpawnEffectRefusal(env.db, reg, DeploymentDesktop, model, &manager, nil)
	require.NoError(t, err)
	assert.Empty(t, refusal)

	// The creator's agreement, from the database, lets it start.
	response, err := env.srv.evaluateRequirements(scholarSpec(), nil, testOrgID, effectContext{ownerID: "user-a"})
	require.NoError(t, err)
	env.agree(t, store.EffectScopeUser, "user-a", findEffect(t, effectRows(response.Requirements), testBrowserImpl, registry.EffectBrowserProfile))
	refusal, err = SpawnEffectRefusal(env.db, reg, DeploymentDesktop, model, &stored, nil)
	require.NoError(t, err)
	assert.Empty(t, refusal)

	// A read error is an error, for redelivery.
	_, err = SpawnEffectRefusal(failingAgreements{env.db}, reg, DeploymentDesktop, model, &stored, nil)
	require.Error(t, err)
}

func TestManagerAddedAgentWithUnagreedEffectIsRefused(t *testing.T) {
	useEffectsRegistry(t)
	ts, db := newManagerTestServer(t)
	deptest.Implementation(t, db, dependencies.Implementation{
		ID: testBrowserImpl, Version: "1.0.0", DisplayName: "Browser search", ClassName: testBrowserClass, ProvidedType: testSearchType,
		PropertiesSchema: headlessSchema(true), Effects: testBrowserEffects,
	})
	deptest.Profile(t, db, testOrgID, "browser", testBrowserImpl, nil, nil)
	deptest.OrgDefault(t, db, testOrgID, "search", "", "browser")
	const guildID = "g-added-effects"
	resp := jsonRequest(t, http.MethodPost, ts.URL+"/manager/guilds/ensure",
		EnsureGuildRequest{GuildSpec: &protocol.GuildSpec{ID: guildID, Name: "G", Description: "d"}, OrganizationID: testOrgID, CreatedBy: "user-a"}, nil)
	_ = resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)

	agent := protocol.AgentSpec{ID: guildID + "#s", Name: "S", Description: "d", ClassName: testSearcherClass}
	refused := jsonRequest(t, http.MethodPost, ts.URL+"/manager/guilds/"+guildID+"/agents/ensure", EnsureAgentRequest{Version: "1", AgentSpec: &agent}, nil)
	var refusal effectRefusal
	require.NoError(t, json.NewDecoder(refused.Body).Decode(&refusal))
	_ = refused.Body.Close()
	require.Equal(t, http.StatusUnprocessableEntity, refused.StatusCode)
	assert.Equal(t, EffectNotAgreed, refusal.Reason)
	_, err := db.GetAgent(guildID, agent.ID)
	assert.Error(t, err, "the agent wasn't created")

	// The creator agrees; the agent is added.
	require.NotEmpty(t, refusal.Requirements)
	row := refusal.Requirements[0]
	_, _, err = db.RecordEffectAgreement(&store.DependencyEffectAgreement{OrgID: testOrgID, Scope: store.EffectScopeUser, UserID: "user-a",
		SourceKind: row.Effect.SourceKind, SourceID: row.Effect.SourceID, EffectID: row.Effect.ID, DeclarationSHA256: row.Effect.DeclarationSHA256, AgreedBy: "user-a"})
	require.NoError(t, err)
	status, _ := ensureAgent(t, ts, guildID, agent)
	assert.Less(t, status, 300)
}

func TestImplementationListingShowsTheEffectsTheEvaluatorReads(t *testing.T) {
	for _, tc := range []struct {
		name     string
		desktop  bool
		expected []registry.Effect
	}{
		{name: "desktop", desktop: true, expected: testBrowserEffects[:2]},
		{name: "hosted", desktop: false, expected: testBrowserEffects[2:]},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newEffectsEnv(t, tc.desktop, nil)
			// An older version declaring nothing lists its id's newest
			// declaration, as the evaluator reads it.
			deptest.Implementation(t, env.db, dependencies.Implementation{ID: testBrowserImpl, Version: "0.9.0", ClassName: testBrowserClass,
				ProvidedType: testSearchType, PropertiesSchema: headlessSchema(true), Engines: map[string]string{"forge": ">=0.11.0"}})

			listed := decodeJSON[[]DependencyImplementationResponse](t, callHandler(t, env.srv.handleListDependencyImplementations(),
				http.MethodGet, "/catalog/dependency-implementations?organization_id="+testOrgID, nil, nil))
			require.Len(t, listed, 2)
			for _, impl := range listed {
				require.Len(t, impl.Effects, len(tc.expected), "version %s: %+v", impl.Version, impl.Effects)
				for i, effect := range tc.expected {
					assert.Equal(t, effect.ID, impl.Effects[i].ID)
					assert.Equal(t, effect.Summary, impl.Effects[i].Summary, "this deployment's wording")
					assert.Equal(t, effect.Where, impl.Effects[i].Where)
					assert.Equal(t, effect.DeclarationSHA256(), impl.Effects[i].DeclarationSHA256)
				}
			}

			// The listed hash is the one the evaluator asks an agreement for,
			// and an agreement naming it covers the launch.
			listedProfile := listed[0].Effects[len(tc.expected)-1]
			require.Equal(t, registry.EffectBrowserProfile, listedProfile.ID)
			response, err := env.srv.evaluateRequirements(scholarSpec(), nil, testOrgID, effectContext{ownerID: "user-a"})
			require.NoError(t, err)
			row := findEffect(t, effectRows(response.Requirements), testBrowserImpl, registry.EffectBrowserProfile)
			assert.Equal(t, row.Effect.DeclarationSHA256, listedProfile.DeclarationSHA256)
			_, _, err = env.db.RecordEffectAgreement(&store.DependencyEffectAgreement{
				OrgID: testOrgID, Scope: store.EffectScopeOrg, SourceKind: registry.EffectSourceImplementation, SourceID: testBrowserImpl,
				EffectID: listedProfile.ID, DeclarationSHA256: listedProfile.DeclarationSHA256, AgreedBy: "admin",
			})
			require.NoError(t, err)
			response, err = env.srv.evaluateRequirements(scholarSpec(), nil, testOrgID, effectContext{ownerID: "user-a"})
			require.NoError(t, err)
			assert.Equal(t, "configured", findEffect(t, effectRows(response.Requirements), testBrowserImpl, registry.EffectBrowserProfile).Status)
		})
	}
}

func TestImplementationListingWithoutEffectsListsNone(t *testing.T) {
	db := newFixtureStore(t)
	deptest.Implementation(t, db, dependencies.Implementation{ID: "com.example.search", ClassName: "search.Resolver", ProvidedType: testSearchType})
	s := NewServer(db, nil, nil, nil, nil, ":0")
	rr := callHandler(t, s.handleListDependencyImplementations(), http.MethodGet, "/catalog/dependency-implementations?organization_id="+testOrgID, nil, nil)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	assert.Contains(t, rr.Body.String(), `"effects":[]`, "effects is always present")
}
